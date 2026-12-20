// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestBrainLeaseSyncFromPeerRejectsSameEpochOwnerTakeover(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	mgr := NewBrainLeaseManager(db)
	mgr.now = func() time.Time { return now }

	if _, err := mgr.AcquireOrHeartbeat(ctx, "node-a", 0, 1); err != nil {
		t.Fatal(err)
	}
	cur, updated, err := mgr.SyncFromPeer(ctx, BrainLease{
		OwnerNode: "node-evil", Epoch: 1, LastHeartbeatAt: now.Add(time.Hour).Unix(),
	})
	if err != nil || updated || cur.OwnerNode != "node-a" {
		t.Fatalf("different owner must not take over at same epoch: cur=%+v updated=%v err=%v", cur, updated, err)
	}
	if _, updated, err := mgr.SyncFromPeer(ctx, BrainLease{
		OwnerNode: "node-b", Epoch: 2, LastHeartbeatAt: now.Unix(),
	}); err != nil || !updated {
		t.Fatalf("strictly higher epoch should take over: updated=%v err=%v", updated, err)
	}
}

func TestBrainLeaseSyncFromHTTPPeerRejectsPlaintextRemote(t *testing.T) {
	db := testdb.Open(t)
	mgr := NewBrainLeaseManager(db)
	_, _, err := mgr.SyncFromHTTPPeer(context.Background(), BrainLeaseLoopConfig{
		NodeName:   "node-a",
		HTTPClient: &http.Client{},
	}, BrainPeerTarget{URL: "http://remote.example.com:8080"})
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("expected non-loopback http peer rejected, got %v", err)
	}
}

func TestMemorySyncPullRejectsUninitializedLease(t *testing.T) {
	db := testdb.Open(t)
	c := &Core{db: db, nodeID: "node-a"}
	c.handleMemorySyncPull(context.Background(), bus.Envelope{From: "peer-b", Payload: []byte(`{"data":"e30="}`)})
	if _, ok, err := NewBrainLeaseManager(db).Status(context.Background()); err != nil || ok {
		t.Fatalf("handleMemorySyncPull must not auto-init lease: ok=%v err=%v", ok, err)
	}
}

func TestSocialSyncPullNoStarvationAndReceivedAtCursor(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db, nodeID: "node-a"}
	st := memory.NewLongTermStore(db)
	for i := 0; i < 30; i++ {
		if _, err := st.UpsertEntry(ctx, memory.Entry{
			Subject: "user", Category: "personal", AttrKey: fmt.Sprintf("low-%d", i),
			Content: fmt.Sprintf("low %d", i), Importance: 1, Visibility: memory.VisibilityPersonalCircle,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.UpsertEntry(ctx, memory.Entry{
		Subject: "user", Category: "personal", AttrKey: "high-1",
		Content: "important update", Importance: 8, Visibility: memory.VisibilityPersonalCircle,
	}); err != nil {
		t.Fatal(err)
	}
	resp, err := c.handleSocialSyncPull(ctx, "peer-b", SocialSyncRequest{Kind: memSyncKindSocial, RequesterNode: "peer-b", Limit: 5})
	if err != nil || len(resp.Notes) != 1 || resp.Notes[0].Summary != "important update" {
		t.Fatalf("expected eligible entry despite >limit*2 low-importance rows, got %+v err=%v", resp.Notes, err)
	}

	if _, err := c.ApplySocialSyncResponse(ctx, "peer-b", SocialSyncResponse{
		Kind: memSyncKindSocial, CursorReceivedAt: 12345, CursorEventHash: "ev-hash-1",
	}); err != nil {
		t.Fatal(err)
	}
	var seen int64
	if err := db.QueryRowContext(ctx, `SELECT seen_at FROM social_seen WHERE peer_id='peer-b'`).Scan(&seen); err != nil || seen != 12345 {
		t.Fatalf("expected watermark=12345 from sender cursor, got %d err=%v", seen, err)
	}
}

func TestPeerNoteHashScopedBySenderAndFromNameS0(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db, nodeID: "node-a"}
	ttl := time.Now().Add(time.Hour).Unix()

	ok1, err := c.HandlePeerNote(ctx, bus.PeerNote{FromPeerID: "peer-1", FromName: "One", Summary: "same text", Hops: 1, TTL: ttl})
	ok2, err2 := c.HandlePeerNote(ctx, bus.PeerNote{FromPeerID: "peer-2", FromName: "Two", Summary: "same text", Hops: 1, TTL: ttl})
	if err != nil || err2 != nil || !ok1 || !ok2 {
		t.Fatalf("distinct peers must not collide: ok1=%v err=%v ok2=%v err2=%v", ok1, err, ok2, err2)
	}
	if _, err := c.HandlePeerNote(ctx, bus.PeerNote{FromPeerID: "peer-3", FromName: "sk-1234567890abcdefghijklmnop", Summary: "ok", Hops: 1, TTL: ttl}); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected S0 FromName rejected on HandlePeerNote, got %v", err)
	}
	if _, err := c.HandlePeerGroupEvent(ctx, bus.PeerGroupEvent{
		GroupID: "g1", Kind: bus.PeerGroupKindMessage, MessageID: "m1",
		FromPeerID: "peer-3", FromName: "sk-1234567890abcdefghijklmnop",
		Title: "t", Text: "x", Members: []string{"node-a", "peer-3"}, SentAt: time.Now().Unix(), Visibility: "shared",
	}); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected S0 FromName rejected on HandlePeerGroupEvent, got %v", err)
	}
}

func TestMergePartnerReceiptsSkipsUnknownKeysAndPairInsertConflict(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db, nodeID: "node-a"}
	if _, err := db.ExecContext(ctx, `INSERT INTO employee_cache(id, name, trust, status, last_seen) VALUES('node-b','b','mesh','online',?)`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := c.mergePartnerReceipts(ctx, "node-b", []bus.DeliveryReceipt{{Key: "proactive:peer:forged", By: "node-b", Read: true}}); err != nil {
		t.Fatal(err)
	}
	var count int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM delivery_ledger WHERE bundle_id='proactive:peer:forged'`).Scan(&count)
	if count != 0 {
		t.Fatalf("must not insert unknown peer-supplied proactive:* key into delivery_ledger, got %d", count)
	}

	s1 := &pairSession{id: "sid-1", initAddr: "1.2.3.4:1", initName: "A", initPub: []byte("pub-a"), expires: time.Now().Add(time.Minute)}
	s2 := &pairSession{id: "sid-1", initAddr: "5.6.7.8:2", initName: "B", initPub: []byte("pub-b"), expires: time.Now().Add(time.Minute)}
	if err := c.pairSessionInsert(ctx, s1, "111-222"); err != nil {
		t.Fatal(err)
	}
	if err := c.pairSessionInsert(ctx, s2, "333-444"); err == nil {
		t.Fatal("expected active session id conflict with different peer_pub")
	}
	c.pairing.rate = map[string][]time.Time{"old": {time.Now().Add(-2 * pairRateWindow)}}
	c.prunePairRates()
	if len(c.pairing.rate) != 0 {
		t.Fatalf("expected stale rate entries pruned, got %+v", c.pairing.rate)
	}
}
