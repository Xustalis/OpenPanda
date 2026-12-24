// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestDiscoveryDoesNotReemitOverdueBeforeFollowupCooldown(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	ctx := context.Background()
	ledger := defense.NewCommitmentLedger(db).WithNow(func() time.Time { return now })
	c, err := ledger.RecordDraft(ctx, "alice", "提交报告", "commitment.accept", now.Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Confirm(ctx, c.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}
	later := now.Add(3 * time.Hour)
	if _, err := ledger.MarkOverdue(ctx, later.Unix()); err != nil {
		t.Fatal(err)
	}

	if count := countDiscoveryCandidates(ctx, db, TriggerCommitmentDue, later); count != 1 {
		t.Fatalf("overdue candidates before follow-up = %d, want 1", count)
	}
	if err := ledger.RecordFollowup(ctx, c.CommitmentID, later.Unix()); err != nil {
		t.Fatal(err)
	}
	if count := countDiscoveryCandidates(ctx, db, TriggerCommitmentDue, later.Add(time.Hour)); count != 0 {
		t.Fatalf("overdue candidates inside cooldown = %d, want 0", count)
	}
	if count := countDiscoveryCandidates(ctx, db, TriggerCommitmentDue, later.Add(25*time.Hour)); count != 1 {
		t.Fatalf("overdue candidates after cooldown = %d, want 1", count)
	}
}
