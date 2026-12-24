// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

func TestPresenceRouterOwnerAtomicFailoverAndAck(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 7, 40, 0, 0, time.UTC)

	owner := NewPresenceRouter(db, "node-a")
	owner.now = func() time.Time { return now }
	other := NewPresenceRouter(db, "node-b")
	other.now = func() time.Time { return now }

	// 1. Only owner pushes while online.
	okOther, _, err := other.Claim(ctx, "bnd-1", "node-a", now.Add(-30*time.Second), []string{"node-a", "node-b"})
	if err != nil || okOther {
		t.Fatalf("non-owner must not claim while owner is online: ok=%v err=%v", okOther, err)
	}
	okOwner, winner, err := owner.Claim(ctx, "bnd-1", "node-a", now.Add(-30*time.Second), []string{"node-a", "node-b"})
	if err != nil || !okOwner || winner != "node-a" {
		t.Fatalf("owner must win claim: ok=%v winner=%q err=%v", okOwner, winner, err)
	}

	// 2. Concurrent Claim on same bundle_id: strictly 1 winner.
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _, _ := owner.Claim(ctx, "bnd-race", "node-a", now, []string{"node-a"}); ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("atomic Claim must produce exactly 1 winner, got %d", wins.Load())
	}

	// 3. Failover after owner offline >= 5 minutes: lexicographically smallest peer wins.
	peerC := NewPresenceRouter(db, "node-c")
	peerC.now = func() time.Time { return now }
	if ok, _, _ := peerC.Claim(ctx, "bnd-failover", "node-a", now.Add(-6*time.Minute), []string{"node-c", "node-b"}); ok {
		t.Fatalf("node-c must yield to lexicographically smaller node-b")
	}
	if ok, w, err := other.Claim(ctx, "bnd-failover", "node-a", now.Add(-6*time.Minute), []string{"node-c", "node-b"}); err != nil || !ok || w != "node-b" {
		t.Fatalf("node-b should take over after owner offline 6m: ok=%v winner=%q err=%v", ok, w, err)
	}

	// 4. Owner returns online: must NOT double push.
	if ok, w, err := owner.Claim(ctx, "bnd-failover", "node-a", now, []string{"node-a", "node-b"}); err != nil || ok || w != "node-b" {
		t.Fatalf("returning owner must not double push: ok=%v winner=%q err=%v", ok, w, err)
	}

	// 5. Ack records receipt_at and clears unread across nodes.
	cleared := false
	if err := owner.Ack(ctx, "bnd-1", func(_ context.Context, bid string) error {
		cleared = (bid == "bnd-1")
		return nil
	}); err != nil || !cleared {
		t.Fatalf("Ack failed: cleared=%v err=%v", cleared, err)
	}
	var receiptAt int64
	_ = db.QueryRow(`SELECT receipt_at FROM delivery_ledger WHERE bundle_id = 'bnd-1'`).Scan(&receiptAt)
	if receiptAt == 0 {
		t.Fatalf("expected non-zero receipt_at after Ack")
	}
}

func TestOnlyOwnerPushes(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 13, 7, 40, 0, 0, time.UTC)
	owner, other := NewPresenceRouter(db, "node-a"), NewPresenceRouter(db, "node-b")
	owner.now = func() time.Time { return now }
	other.now = func() time.Time { return now }
	if claimed, _, err := other.Claim(t.Context(), "bnd-owner", "node-a", now, []string{"node-a", "node-b"}); err != nil || claimed {
		t.Fatalf("non-owner claimed=%v err=%v", claimed, err)
	}
	if claimed, winner, err := owner.Claim(t.Context(), "bnd-owner", "node-a", now, []string{"node-a", "node-b"}); err != nil || !claimed || winner != "node-a" {
		t.Fatalf("owner claimed=%v winner=%q err=%v", claimed, winner, err)
	}
}

func TestClaimIsAtomic(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 13, 7, 40, 0, 0, time.UTC)
	router := NewPresenceRouter(db, "node-a")
	router.now = func() time.Time { return now }
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if claimed, _, _ := router.Claim(t.Context(), "bnd-race", "node-a", now, []string{"node-a"}); claimed {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claim winners=%d, want exactly one", wins.Load())
	}
}

func TestFailoverAfterOwnerOffline(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 13, 7, 40, 0, 0, time.UTC)
	backup, later := NewPresenceRouter(db, "node-b"), NewPresenceRouter(db, "node-c")
	backup.now = func() time.Time { return now }
	later.now = func() time.Time { return now }
	offline := now.Add(-OwnerFailoverAfter - time.Minute)
	if claimed, _, err := later.Claim(t.Context(), "bnd-failover", "node-a", offline, []string{"node-c", "node-b"}); err != nil || claimed {
		t.Fatalf("later peer claimed=%v err=%v", claimed, err)
	}
	if claimed, winner, err := backup.Claim(t.Context(), "bnd-failover", "node-a", offline, []string{"node-c", "node-b"}); err != nil || !claimed || winner != "node-b" {
		t.Fatalf("backup claimed=%v winner=%q err=%v", claimed, winner, err)
	}
}

func TestNoDoublePushOnOwnerReturn(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 13, 7, 40, 0, 0, time.UTC)
	owner, backup := NewPresenceRouter(db, "node-a"), NewPresenceRouter(db, "node-b")
	owner.now = func() time.Time { return now }
	backup.now = func() time.Time { return now }
	if claimed, _, err := backup.Claim(t.Context(), "bnd-return", "node-a", now.Add(-6*time.Minute), []string{"node-b"}); err != nil || !claimed {
		t.Fatalf("backup claim=%v err=%v", claimed, err)
	}
	if claimed, winner, err := owner.Claim(t.Context(), "bnd-return", "node-a", now, []string{"node-a", "node-b"}); err != nil || claimed || winner != "node-b" {
		t.Fatalf("returning owner claimed=%v winner=%q err=%v", claimed, winner, err)
	}
}

func TestAckClearsUnreadEverywhere(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	owner, backup := partnerNode(t, "node-a"), partnerNode(t, "node-b")
	for _, node := range []*Core{owner, backup} {
		seedPeer(t, node, "node-a", trust.Mesh, "online", now)
		seedPeer(t, node, "node-b", trust.Mesh, "online", now)
	}
	event := authorEvent(t, owner, "node-a")
	shareTo(t, owner, backup)
	runner, _ := newRunner(t, owner, "node-a", nil)
	if spoken, err := runner.RunOnce(ctx); err != nil || !spoken {
		t.Fatalf("owner delivery spoken=%v err=%v", spoken, err)
	}
	if err := NewPresenceRouter(owner.db, owner.nodeID).Ack(ctx, event.DeliveryKey(), nil); err != nil {
		t.Fatalf("ack: %v", err)
	}
	var acked []string
	backup.SetPartnerReadHook(func(_ context.Context, keys []string) { acked = append(acked, keys...) })
	if err := backup.mergePartnerReceipts(ctx, owner.nodeID, owner.partnerReceipts(ctx)); err != nil {
		t.Fatalf("merge receipts: %v", err)
	}
	if len(acked) != 1 || acked[0] != event.DeliveryKey() {
		t.Fatalf("backup read keys=%v", acked)
	}
	var receiptAt int64
	if err := backup.db.QueryRowContext(ctx, `SELECT receipt_at FROM delivery_ledger WHERE bundle_id=?`, event.DeliveryKey()).Scan(&receiptAt); err != nil || receiptAt == 0 {
		t.Fatalf("backup receipt_at=%d err=%v", receiptAt, err)
	}
}
