// SPDX-License-Identifier: AGPL-3.0-or-later

package defense

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestCommitmentOverdueAndFollowupHonourBrainEpochFence(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `INSERT INTO brain_lease(lease_id, owner_node, epoch, last_heartbeat_at, updated_at) VALUES('primary', 'h', 5, ?, ?)`, now.Unix(), now.Unix()); err != nil {
		t.Fatalf("seed brain lease: %v", err)
	}
	ledger := NewCommitmentLedger(db).WithNow(func() time.Time { return now })
	c, err := ledger.RecordDraft(ctx, "alice", "提交报告", "commitment.accept", now.Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Confirm(ctx, c.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}

	// A stale epoch handle must not mark overdue.
	stale := ledger.WithEpoch(1)
	later := now.Add(3 * time.Hour)
	if _, err := stale.MarkOverdue(ctx, later.Unix()); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("stale MarkOverdue err=%v, want ErrStaleEpoch", err)
	}
	got, _ := ledger.Get(ctx, c.CommitmentID)
	if got.Status != CommitmentStatusConfirmed {
		t.Fatalf("stale MarkOverdue mutated status to %q", got.Status)
	}
	if err := stale.RecordFollowup(ctx, c.CommitmentID, later.Unix()); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("stale RecordFollowup err=%v, want ErrStaleEpoch", err)
	}
	got, _ = ledger.Get(ctx, c.CommitmentID)
	if got.LastFollowupAt != 0 {
		t.Fatalf("stale RecordFollowup mutated last_followup_at to %d", got.LastFollowupAt)
	}
	// The current epoch handle still works.
	if _, err := ledger.WithEpoch(5).MarkOverdue(ctx, later.Unix()); err != nil {
		t.Fatalf("current-epoch MarkOverdue: %v", err)
	}
	got, _ = ledger.Get(ctx, c.CommitmentID)
	if got.Status != CommitmentStatusOverdue {
		t.Fatalf("status=%q, want overdue", got.Status)
	}
}
