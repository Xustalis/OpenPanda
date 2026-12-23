// SPDX-License-Identifier: AGPL-3.0-or-later

package doctor

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func doctorCheckPairs(c Check, key, value string) bool {
	for i := 0; i+1 < len(c.Pairs); i += 2 {
		if c.Pairs[i] == key && c.Pairs[i+1] == value {
			return true
		}
	}
	return false
}

func TestCommitmentChecksReportProposedOverdueAndOpen(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Now()
	ledger := defense.NewCommitmentLedger(db).WithNow(func() time.Time { return now })
	find := func(key string) (Check, bool) {
		for _, c := range commitmentChecks(nil, db) {
			if c.Key == key {
				return c, true
			}
		}
		return Check{}, false
	}
	if got := commitmentChecks(nil, db); len(got) != 0 {
		t.Fatalf("empty ledger should add no line: %+v", got)
	}
	if _, err := ledger.RecordExtracted(ctx, defense.Commitment{
		Counterparty: "老李", Summary: "把报价单发给老李", Direction: defense.DirectionIOwe, SourceKind: "chat", SourceRef: "s1",
	}); err != nil {
		t.Fatal(err)
	}
	c, ok := find("doctor.commitments.proposed")
	if !ok || !c.OK || !doctorCheckPairs(c, "count", "1") {
		t.Fatalf("proposed check = %+v ok=%v", c, ok)
	}
	draft, err := ledger.RecordDraft(ctx, "张教授", "提交预算表", "commitment.accept", now.Add(-2*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Confirm(ctx, draft.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.MarkOverdue(ctx, now.Unix()); err != nil {
		t.Fatal(err)
	}
	c, ok = find("doctor.commitments.overdue")
	if !ok || !c.OK || !doctorCheckPairs(c, "count", "1") || !doctorCheckPairs(c, "open", "2") {
		t.Fatalf("overdue check = %+v ok=%v", c, ok)
	}
	if c, ok := find("doctor.commitments.proposed"); !ok || !c.OK {
		t.Fatalf("proposed line should stay alongside overdue: %+v ok=%v", c, ok)
	}
	if _, ok := find("doctor.commitments.open"); ok {
		t.Fatalf("open line should not duplicate the overdue line")
	}
	// A single confirmed, not-yet-due row reports the plain open line.
	db2 := testdb.Open(t)
	ledger2 := defense.NewCommitmentLedger(db2).WithNow(func() time.Time { return now })
	openDraft, err := ledger2.RecordDraft(ctx, "王姐", "回电话确认时间", "commitment.accept", now.Add(24*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger2.Confirm(ctx, openDraft.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range commitmentChecks(nil, db2) {
		if c.Key == "doctor.commitments.open" && c.OK && doctorCheckPairs(c, "count", "1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("open line missing: %+v", commitmentChecks(nil, db2))
	}
}

func TestCommitmentChecksExplainDeterministicOnly(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	ledger := defense.NewCommitmentLedger(db)
	if _, err := ledger.RecordExtracted(ctx, defense.Commitment{
		Counterparty: "老李", Summary: "把报价单发给老李", Direction: defense.DirectionIOwe, SourceKind: "chat", SourceRef: "s1",
	}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Assistant.Autonomy = config.AutonomyConfig{Tempo: config.TempoLight}
	has := func(checks []Check, key string) bool {
		for _, c := range checks {
			if c.Key == key && c.OK {
				return true
			}
		}
		return false
	}
	if !has(commitmentChecks(cfg, db), "doctor.commitments.deterministic_only") {
		t.Fatal("missing deterministic-only note without a slot")
	}
	cfg.Assistant.Autonomy.Slots = []config.AutonomySlot{{Purpose: "ephemeral_recheck", Model: "primary", Bucket: "work"}}
	if has(commitmentChecks(cfg, db), "doctor.commitments.deterministic_only") {
		t.Fatal("deterministic-only note shown with a configured slot")
	}
	cfg.Assistant.Autonomy.Slots = nil
	cfg.Assistant.Autonomy.ModelPools = map[string]config.ModelPool{"fast": {Members: []config.PoolMember{{Model: "primary"}}}}
	if has(commitmentChecks(cfg, db), "doctor.commitments.deterministic_only") {
		t.Fatal("deterministic-only note shown with a fast model pool")
	}
}
