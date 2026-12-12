// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestBrainHTTPAuthSignVerifyAndReplayGuard(t *testing.T) {
	verifier := NewBrainHTTPAuthVerifier()
	now := time.Unix(1760000000, 0).UTC()
	verifier.now = func() time.Time { return now }

	body := []byte(`{"after_seq":10}`)
	req := httptest.NewRequest(http.MethodPost, "https://brain.home.ts.net/api/assistant/brain/replicate/pull", bytes.NewReader(body))
	SignBrainHTTPRequest(req, body, "mesh-shared-secret-xyz", now)

	if !verifier.Verify(req, body, "mesh-shared-secret-xyz") {
		t.Fatal("valid signed request should verify")
	}
	// Replay of identical nonce MUST be rejected.
	if verifier.Verify(req, body, "mesh-shared-secret-xyz") {
		t.Fatal("replayed nonce must be rejected")
	}
	// Wrong secret MUST be rejected.
	req2 := httptest.NewRequest(http.MethodPost, "https://brain.home.ts.net/api/assistant/brain/replicate/pull", bytes.NewReader(body))
	SignBrainHTTPRequest(req2, body, "mesh-shared-secret-xyz", now)
	if verifier.Verify(req2, body, "wrong-secret") {
		t.Fatal("wrong secret must be rejected")
	}
	// Tampered body MUST be rejected.
	if verifier.Verify(req2, []byte(`{"after_seq":999}`), "mesh-shared-secret-xyz") {
		t.Fatal("tampered body must be rejected")
	}
	// Expired timestamp MUST be rejected.
	reqOld := httptest.NewRequest(http.MethodGet, "https://brain.home.ts.net/api/assistant/brain", nil)
	SignBrainHTTPRequest(reqOld, nil, "mesh-shared-secret-xyz", now.Add(-10*time.Minute))
	if verifier.Verify(reqOld, nil, "mesh-shared-secret-xyz") {
		t.Fatal("expired request timestamp must be rejected")
	}
}

func TestHTTPPeerSyncEndToEndAndZeroLagAutoFailover(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	replicaDB := testdb.Open(t)
	primaryVault := filepath.Join(t.TempDir(), "vp")
	replicaVault := filepath.Join(t.TempDir(), "vr")

	const sharedSecret = "cross-subnet-test-secret-01"
	pMgr := NewBrainLeaseManager(primaryDB)
	baseNow := time.Unix(1760000000, 0).UTC()
	pMgr.now = func() time.Time { return baseNow }

	// Seed primary Brain with lease (auto mode), events, fact, and Vault profile.
	pStore := memory.NewLongTermStore(primaryDB)
	_, _ = pStore.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"Server Brain recorded note 1"}`)
	_, _ = pStore.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"Server Brain recorded note 2"}`)
	_, _ = pStore.UpsertFact(ctx, memory.LongTermFact{
		Scope:   "user",
		AttrKey: "preference.sync",
		Content: "Sync personal memory and Open Vault across subnets automatically",
	})
	_, _ = memory.NewVault(primaryVault).WriteProfileCAS("USER.md", "", "# USER\nSynced from home VPS.\n")

	if _, err := pMgr.AcquireOrHeartbeat(ctx, "home-vps", 0, pMgr.LocalSyncSeq(ctx)); err != nil {
		t.Fatalf("primary AcquireOrHeartbeat: %v", err)
	}
	if err := pMgr.SetFailoverMode(ctx, FailoverModeAuto); err != nil {
		t.Fatalf("SetFailoverMode: %v", err)
	}

	// Build an in-memory authenticated HTTP handler representing the remote primary's panel.
	verifier := NewBrainHTTPAuthVerifier()
	verifier.now = func() time.Time { return baseNow }
	primaryOnline := true
	primaryHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !primaryOnline {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var rawBody []byte
		if r.Body != nil {
			rawBody, _ = io.ReadAll(r.Body)
		}
		if !verifier.Verify(r, rawBody, sharedSecret) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/assistant/brain":
			lease, ok, _ := pMgr.Status(r.Context())
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "initialized": ok, "lease": lease})
		case "/api/assistant/brain/replicate/pull":
			var req memory.SyncPullRequest
			_ = json.Unmarshal(rawBody, &req)
			lease, _, _ := pMgr.Status(r.Context())
			bundle, err := memory.NewReplicator(primaryDB, primaryVault, nil).ServePull(r.Context(), leaseToSyncInfo(lease), req, true)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(bundle)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	inMemClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			primaryHandler.ServeHTTP(rec, req)
			return rec.Result(), nil
		}),
	}

	rMgr := NewBrainLeaseManager(replicaDB)
	rMgr.now = func() time.Time { return baseNow }
	rCfg := BrainLeaseLoopConfig{
		NodeName:         "laptop",
		OfflineThreshold: 10 * time.Minute,
		PeerTargets:      []BrainPeerTarget{{Name: "home-vps", URL: "https://home-vps.ts.net:7788"}},
		SharedSecret:     sharedSecret,
		VaultRoot:        replicaVault,
		HTTPClient:       inMemClient,
	}

	// Tick 1: Replica authenticates via X-Panda-Mesh-Auth, syncs to zero lag, and stays replica.
	isPrimary, lease, err := rMgr.StepOnce(ctx, rCfg)
	if err != nil {
		t.Fatalf("replica StepOnce 1: %v", err)
	}
	if isPrimary || lease.OwnerNode != "home-vps" || lease.Epoch != 1 {
		t.Fatalf("expected synced replica under home-vps epoch 1, got primary=%v lease=%+v", isPrimary, lease)
	}
	if rMgr.LocalSyncSeq(ctx) != 2 || rMgr.LocalChainHeadHash(ctx) != pMgr.LocalChainHeadHash(ctx) {
		t.Fatalf("replica did not reach zero lag: seq=%d hash=%s vs primary seq=%d hash=%s",
			rMgr.LocalSyncSeq(ctx), rMgr.LocalChainHeadHash(ctx), pMgr.LocalSyncSeq(ctx), pMgr.LocalChainHeadHash(ctx))
	}
	doc, err := memory.NewVault(replicaVault).ReadProfile("USER.md")
	if err != nil || !strings.Contains(doc.Content, "Synced from home VPS") {
		t.Fatalf("replica Vault USER.md not synced: %v %q", err, doc.Content)
	}

	// Primary goes offline for 15 minutes; because replica achieved zero lag + matching chain hash,
	// opt-in auto failover succeeds cleanly to epoch 2!
	primaryOnline = false
	rMgr.now = func() time.Time { return baseNow.Add(15 * time.Minute) }
	isPrimary, promoted, err := rMgr.StepOnce(ctx, rCfg)
	if err != nil {
		t.Fatalf("replica StepOnce failover: %v", err)
	}
	if !isPrimary || promoted.OwnerNode != "laptop" || promoted.Epoch != 2 {
		t.Fatalf("expected zero-lag auto failover to laptop epoch 2, got primary=%v lease=%+v", isPrimary, promoted)
	}
}

func TestMeshMemorySyncTrustGate(t *testing.T) {
	ctx := context.Background()
	primaryDB := testdb.Open(t)
	replicaDB := testdb.Open(t)
	primaryVault := filepath.Join(t.TempDir(), "mesh-vp")
	replicaVault := filepath.Join(t.TempDir(), "mesh-vr")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	primary := NewCore(primaryDB, "node-primary", ledger.Card{Device: "primary"}, 3, logger, config.ModelConfig{})
	replica := NewCore(replicaDB, "node-replica", ledger.Card{Device: "replica"}, 3, logger, config.ModelConfig{})
	primary.SetVaultSyncConfig(primaryVault, nil)
	replica.SetVaultSyncConfig(replicaVault, nil)

	// Seed primary memory & Vault.
	pStore := memory.NewLongTermStore(primaryDB)
	_, _ = pStore.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"mesh replicated event"}`)
	_, _ = memory.NewVault(primaryVault).WriteProfileCAS("SOUL.md", "", "# SOUL\nIndependent thinking partner.\n")

	// Mark stranger as guarded/open: MUST be denied memory replication!
	if err := ledger.UpsertRemote(primaryDB, "node-stranger", ledger.CapabilitySummary{Device: "stranger"}); err != nil {
		t.Fatalf("UpsertRemote stranger: %v", err)
	}
	if err := ledger.SetPeerTrust(primaryDB, "node-stranger", string(trust.Guarded)); err != nil {
		t.Fatalf("SetPeerTrust guarded: %v", err)
	}
	if primary.memorySyncPeerAllowed(ctx, "node-stranger") {
		t.Fatal("guarded peer must NEVER be allowed personal memory sync")
	}

	// Mark replica as mesh tier: allowed!
	if err := ledger.UpsertRemote(primaryDB, "node-replica", ledger.CapabilitySummary{Device: "replica"}); err != nil {
		t.Fatalf("UpsertRemote replica: %v", err)
	}
	if err := ledger.SetPeerTrust(primaryDB, "node-replica", string(trust.Mesh)); err != nil {
		t.Fatalf("SetPeerTrust mesh: %v", err)
	}
	if !primary.memorySyncPeerAllowed(ctx, "node-replica") {
		t.Fatal("mesh peer should be allowed personal memory sync")
	}

	// Exercise direct pull/push payload serialization & handleMemorySyncPush on replica.
	req, err := replica.replicator().BuildPullRequest(ctx, "mesh:node-primary", memory.SyncLeaseInfo{OwnerNode: "node-replica"}, "")
	if err != nil {
		t.Fatalf("BuildPullRequest: %v", err)
	}
	lease, err := NewBrainLeaseManager(primaryDB).AcquireOrHeartbeat(ctx, "node-primary", 0, 1)
	if err != nil {
		t.Fatalf("AcquireOrHeartbeat: %v", err)
	}
	bundle, err := primary.replicator().ServePull(ctx, leaseToSyncInfo(lease), req, true)
	if err != nil {
		t.Fatalf("ServePull: %v", err)
	}
	rawBundle, _ := json.Marshal(bundle)
	pushEnv, err := bus.NewEnvelope(bus.MsgMemorySyncPush, "node-primary", "msg-sync-1", bus.MemorySyncPushPayload{Data: rawBundle})
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	replica.handleMemorySyncPush(ctx, pushEnv)

	if NewBrainLeaseManager(replicaDB).LocalSyncSeq(ctx) != 1 {
		t.Fatalf("replica did not apply mesh memory_sync_push event")
	}
	soul, err := memory.NewVault(replicaVault).ReadProfile("SOUL.md")
	if err != nil || !strings.Contains(soul.Content, "Independent thinking partner") {
		t.Fatalf("replica SOUL.md not synced over mesh: %v %q", err, soul.Content)
	}
}

// Only the node that holds the brain lease answers for the chain. A replica
// reporting the same owner has a copy of it, and handing it our outbox would
// lose the writes: it cannot append, and it would acknowledge them.
func TestPeerIsAuthoritativeOnlyForTheLeaseOwner(t *testing.T) {
	lease := BrainLease{OwnerNode: "A", Epoch: 7}
	cases := []struct {
		name     string
		peer     string
		p        bus.HeartbeatPayload
		lease    BrainLease
		hasLease bool
		want     bool
	}{
		{"the owner itself", "A", bus.HeartbeatPayload{BrainOwner: "A", BrainEpoch: 7}, lease, true, true},
		{"a replica reporting the same owner", "B", bus.HeartbeatPayload{BrainOwner: "A", BrainEpoch: 7}, lease, true, false},
		{"a replica in a newer term", "B", bus.HeartbeatPayload{BrainOwner: "A", BrainEpoch: 8}, lease, true, false},
		{"the owner of an older term", "A", bus.HeartbeatPayload{BrainOwner: "A", BrainEpoch: 6}, lease, true, false},
		{"no owner advertised", "B", bus.HeartbeatPayload{BrainEpoch: 7}, lease, true, false},
		{"a peer that names us as the owner", "B", bus.HeartbeatPayload{BrainOwner: "C", BrainEpoch: 7}, lease, true, false},
		{"no local lease, the peer is the owner", "A", bus.HeartbeatPayload{BrainOwner: "A", BrainEpoch: 3}, BrainLease{}, false, true},
		{"no local lease, the peer is a replica", "B", bus.HeartbeatPayload{BrainOwner: "A", BrainEpoch: 3}, BrainLease{}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := peerIsAuthoritative(tc.p, tc.peer, tc.lease, tc.hasLease, "C"); got != tc.want {
				t.Fatalf("peerIsAuthoritative = %v, want %v", got, tc.want)
			}
		})
	}
}
