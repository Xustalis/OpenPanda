// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestReplicationCarriesCommitmentV104Fields: a commitment read from the
// primary's sync bundle must keep its V104 direction, provenance and
// waiting/follow-up tracking when applied onto a replica.
func TestReplicationCarriesCommitmentV104Fields(t *testing.T) {
	ctx := context.Background()
	primary := testdb.Open(t)
	now := time.Now().Unix()
	// Seed one rich commitment on the primary.
	_, err := primary.ExecContext(ctx,
		`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, due_at, epoch, created_at, updated_at,
		        direction, source_kind, source_ref, evidence_ref, confidence, dedupe_hash, waiting_since, last_followup_at)
		 VALUES('c-rich', '张教授', '提交周报', 'commitment.accept', '', 'waiting_other', ?, 1, ?, ?,
		        'they_owe', 'imap_readonly', 'msg-9', 'msg-9', 0.8, 'dedupe-9', ?, ?)`,
		now+3600, now, now, now-120, now-60,
	)
	if err != nil {
		t.Fatalf("seed primary commitment: %v", err)
	}
	primaryRep := NewReplicator(primary, "", nil)
	replica := testdb.Open(t)
	replicaRep := NewReplicator(replica, "", nil)

	req, err := primaryRep.BuildPullRequest(ctx, "http:replica", SyncLeaseInfo{OwnerNode: "replica", Epoch: 1}, "")
	if err != nil {
		t.Fatalf("BuildPullRequest: %v", err)
	}
	bundle, err := primaryRep.ServePull(ctx, SyncLeaseInfo{OwnerNode: "primary", Epoch: 2}, req, false)
	if err != nil {
		t.Fatalf("ServePull: %v", err)
	}
	if _, err := replicaRep.ApplyPush(ctx, "http:primary", "primary", "http", SyncLeaseInfo{OwnerNode: "replica", Epoch: 1}, bundle); err != nil {
		t.Fatalf("ApplyPush: %v", err)
	}

	var direction, sourceKind, sourceRef, evidenceRef, dedupe string
	var waitingSince, lastFollowup int64
	var confidence float64
	err = replica.QueryRowContext(ctx,
		`SELECT direction, source_kind, source_ref, evidence_ref, confidence, dedupe_hash, waiting_since, last_followup_at
		 FROM commitment_ledger WHERE commitment_id = 'c-rich'`,
	).Scan(&direction, &sourceKind, &sourceRef, &evidenceRef, &confidence, &dedupe, &waitingSince, &lastFollowup)
	if err != nil {
		t.Fatalf("read replicated commitment: %v", err)
	}
	if direction != "they_owe" || sourceKind != "imap_readonly" || sourceRef != "msg-9" || evidenceRef != "msg-9" {
		t.Fatalf("replicated provenance lost: direction=%q kind=%q ref=%q evidence=%q", direction, sourceKind, sourceRef, evidenceRef)
	}
	if confidence != 0.8 || waitingSince != now-120 || lastFollowup != now-60 {
		t.Fatalf("replicated tracking lost: confidence=%v waiting=%d followup=%d", confidence, waitingSince, lastFollowup)
	}
}
