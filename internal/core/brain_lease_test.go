// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestBrainLeaseAutoFailoverAndEpochDemotion(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)

	mgr := NewBrainLeaseManager(db)
	mgr.now = func() time.Time { return now }

	// 1. First node acquires Brain at epoch 1 with default failover_mode="manual".
	l1, err := mgr.AcquireOrHeartbeat(ctx, "orangepi-brain", 0, 100)
	if err != nil || l1.Epoch != 1 || l1.FailoverMode != FailoverModeManual {
		t.Fatalf("AcquireOrHeartbeat: %+v err=%v", l1, err)
	}

	// 2. While healthy, failover is refused.
	if _, err := mgr.TryFailover(ctx, "macbook-replica", 100, 10*time.Minute, 0, false); !errors.Is(err, ErrBrainStillHealthy) {
		t.Fatalf("expected ErrBrainStillHealthy, got %v", err)
	}

	// 3. In default manual mode, offline > 10m still requires explicit confirmation.
	now = now.Add(11 * time.Minute)
	if _, err := mgr.TryFailover(ctx, "macbook-replica", 100, 10*time.Minute, 0, false); !errors.Is(err, ErrManualConfirmRequired) {
		t.Fatalf("expected ErrManualConfirmRequired in default manual mode, got %v", err)
	}

	// 4. Opt into "auto" mode: ANY non-zero lag is rejected (zero-lag rule); exact lag=0 promotes to epoch 2!
	if err := mgr.SetFailoverMode(ctx, FailoverModeAuto); err != nil {
		t.Fatalf("SetFailoverMode auto: %v", err)
	}
	if _, err := mgr.TryFailover(ctx, "lagging-replica", 99, 10*time.Minute, 0, false); !errors.Is(err, ErrReplicaTooStale) {
		t.Fatalf("expected ErrReplicaTooStale for 1-seq lag in strict zero-lag auto mode, got %v", err)
	}
	l2, err := mgr.TryFailover(ctx, "macbook-replica", 100, 10*time.Minute, 0, false)
	if err != nil || l2.Epoch != 2 || l2.OwnerNode != "macbook-replica" {
		t.Fatalf("zero-lag auto failover failed: %+v err=%v", l2, err)
	}

	// 5. Old brain reconnects with epoch 1 -> fenced and auto-demoted; split-brain fork recorded as orphan audit (never auto-merged)!
	if _, err := mgr.AcquireOrHeartbeat(ctx, "orangepi-brain", 1, 101); !errors.Is(err, ErrStaleEpochDemoted) {
		t.Fatalf("expected ErrStaleEpochDemoted for old brain heartbeat, got %v", err)
	}
	if err := mgr.FenceWrite(ctx, "orangepi-brain", 1); !errors.Is(err, ErrStaleEpochDemoted) {
		t.Fatalf("expected ErrStaleEpochDemoted for old brain write, got %v", err)
	}
	if _, err := mgr.RecordOrphanSegment(ctx, OrphanSegment{
		Epoch:     1,
		NodeName:  "orangepi-brain",
		StartSeq:  101,
		EndSeq:    102,
		ChainHash: "deadbeef",
		Summary:   "stale primary wrote 2 offline events",
	}, "sent reminder email draft during partition"); err != nil {
		t.Fatalf("RecordOrphanSegment: %v", err)
	}
	orphans, err := mgr.ListOrphanSegments(ctx, 10)
	if err != nil || len(orphans) != 1 || orphans[0].Epoch != 1 {
		t.Fatalf("expected 1 orphan segment audit row, got %+v err=%v", orphans, err)
	}

	// 6. Manual promote advances to epoch 3 cleanly.
	if err := mgr.SetFailoverMode(ctx, FailoverModeManual); err != nil {
		t.Fatalf("SetFailoverMode manual: %v", err)
	}
	l3, err := mgr.TryFailover(ctx, "orangepi-brain", 100, 10*time.Minute, 0, true)
	if err != nil || l3.Epoch != 3 || l3.OwnerNode != "orangepi-brain" {
		t.Fatalf("manual promote failed: %+v err=%v", l3, err)
	}
}

func TestBrainLeaseWatchdogStepOnceAndPeerSyncDemotion(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)

	mgr := NewBrainLeaseManager(db)
	mgr.now = func() time.Time { return now }

	// Step 1: node-a acquires leadership (default manual mode).
	isPrim, l1, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-a", OfflineThreshold: 10 * time.Minute})
	if err != nil || !isPrim || l1.OwnerNode != "node-a" || l1.Epoch != 1 || l1.FailoverMode != FailoverModeManual {
		t.Fatalf("StepOnce node-a acquire: isPrim=%v lease=%+v err=%v", isPrim, l1, err)
	}

	// Step 2: node-b stays standby while node-a is offline in default manual mode.
	now = now.Add(12 * time.Minute)
	isPrimB0, _, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-b", OfflineThreshold: 10 * time.Minute})
	if err != nil || isPrimB0 {
		t.Fatalf("node-b must NOT auto-promote in default manual mode: isPrim=%v err=%v", isPrimB0, err)
	}

	// Step 3: User explicitly opts into auto mode -> zero-lag node-b promotes to epoch 2!
	if err := mgr.SetFailoverMode(ctx, FailoverModeAuto); err != nil {
		t.Fatalf("SetFailoverMode: %v", err)
	}
	isPrimB, l2, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-b", OfflineThreshold: 10 * time.Minute})
	if err != nil || !isPrimB || l2.OwnerNode != "node-b" || l2.Epoch != 2 {
		t.Fatalf("expected node-b zero-lag auto-failover to epoch 2: isPrim=%v lease=%+v err=%v", isPrimB, l2, err)
	}

	// Step 4: SyncFromPeer propagates epoch 3 from a remote peer -> node-b auto-demotes!
	merged, updated, err := mgr.SyncFromPeer(ctx, BrainLease{
		OwnerNode:       "node-c",
		Epoch:           3,
		FailoverMode:    FailoverModeManual,
		LastHeartbeatAt: now.Unix(),
		LastSyncSeq:     42,
	})
	if err != nil || !updated || merged.Epoch != 3 || merged.OwnerNode != "node-c" {
		t.Fatalf("SyncFromPeer failed: merged=%+v updated=%v err=%v", merged, updated, err)
	}
	isPrimB2, _, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-b", OfflineThreshold: 10 * time.Minute})
	if err != nil || isPrimB2 {
		t.Fatalf("node-b should demote after peer epoch 3 sync: isPrim=%v err=%v", isPrimB2, err)
	}
}

func TestBrainHTTPAuthFloodPreservesRecentNonces(t *testing.T) {
	v := &BrainHTTPAuthVerifier{}
	now := time.Now().UTC()
	for i := 0; i < brainAuthMaxNonce-1; i++ {
		if !v.claimNonce("old-"+time.Duration(i).String(), now.Add(-time.Minute)) {
			t.Fatalf("unexpected dup at %d", i)
		}
	}
	recent := "recent-nonce"
	if !v.claimNonce(recent, now) {
		t.Fatal("recent nonce rejected on first use")
	}
	// Trigger cap eviction with one more valid nonce.
	if !v.claimNonce("trigger-evict", now.Add(time.Second)) {
		t.Fatal("trigger nonce rejected")
	}
	if v.claimNonce(recent, now.Add(2*time.Second)) {
		t.Fatal("recent nonce accepted after replay-map flood eviction")
	}
}

func TestBrainLeaseAutoFailoverRejectsEmptyHashAndSyncCAS(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)
	mgr := NewBrainLeaseManager(db)
	mgr.now = func() time.Time { return now }

	if _, err := mgr.AcquireOrHeartbeat(ctx, "node-a", 0, 10); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetFailoverMode(ctx, FailoverModeAuto); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE brain_lease SET last_chain_hash = 'abc123' WHERE lease_id = 'primary'`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Minute)
	if _, err := mgr.TryFailoverWithHash(ctx, "node-b", 10, "", 5*time.Minute, false); !errors.Is(err, ErrReplicaTooStale) {
		t.Fatalf("expected ErrReplicaTooStale on empty candidate hash, got %v", err)
	}
	// Stale peer sync must never roll back epoch.
	if _, updated, err := mgr.SyncFromPeer(ctx, BrainLease{OwnerNode: "node-x", Epoch: 2, LastHeartbeatAt: now.Unix()}); err != nil || !updated {
		t.Fatalf("promote via SyncFromPeer failed: updated=%v err=%v", updated, err)
	}
	if cur, updated, err := mgr.SyncFromPeer(ctx, BrainLease{OwnerNode: "node-a", Epoch: 1, LastHeartbeatAt: now.Add(time.Hour).Unix()}); err != nil || updated || cur.Epoch != 2 {
		t.Fatalf("stale SyncFromPeer overwrote epoch 2: cur=%+v updated=%v err=%v", cur, updated, err)
	}
}
