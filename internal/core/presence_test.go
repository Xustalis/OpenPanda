// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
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
