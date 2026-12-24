// SPDX-License-Identifier: AGPL-3.0-or-later

package commitments

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestExtractCommitmentsDirectionsAndDueDate(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	text := "我答应明天下午三点前把周报发给张教授。请你在周五前回信确认。今天天气不错。"
	got := ExtractCommitments(text, ExtractOptions{Now: now})
	if len(got) != 2 {
		t.Fatalf("extracted %d commitments, want 2: %+v", len(got), got)
	}
	if got[0].Direction != defense.DirectionIOwe {
		t.Fatalf("first direction = %q, want i_owe", got[0].Direction)
	}
	if got[0].Counterparty != "张教授" {
		t.Fatalf("first counterparty = %q, want 张教授", got[0].Counterparty)
	}
	if got[0].DueAt == 0 {
		t.Fatalf("first commitment missing due date: %+v", got[0])
	}
	if got[1].Direction != defense.DirectionTheyOwe {
		t.Fatalf("second direction = %q, want they_owe", got[1].Direction)
	}
	if len(ExtractCommitments("泄露 {{API_KEY_200dhn3}} 的密钥", ExtractOptions{Now: now})) != 0 {
		t.Fatal("S0 secret text must never yield a commitment")
	}
}

func TestExtractAndStoreDeduplicatesAndDoesNotAutoConfirm(t *testing.T) {
	db := testdb.Open(t)
	ledger := defense.NewCommitmentLedger(db)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	src := Source{Kind: "imap_readonly", Ref: "msg-1", Counterparty: "bob@example.com", Text: "我答应周五前把预算表发给 bob@example.com", Tainted: true}
	out, err := ExtractAndStore(context.Background(), db, ledger, []Source{src}, now)
	if err != nil || len(out) != 1 {
		t.Fatalf("first extract: %+v err=%v", out, err)
	}
	if out[0].Status != defense.CommitmentStatusProposed {
		t.Fatalf("status = %q, want proposed", out[0].Status)
	}
	if strings.Contains(out[0].Summary, "bob@example.com") {
		t.Fatalf("summary leaked email: %q", out[0].Summary)
	}
	assertCount(t, db, "commitment_ledger", 1)
	out2, err := ExtractAndStore(context.Background(), db, ledger, []Source{src}, now.Add(time.Minute))
	if err != nil || len(out2) != 1 || out2[0].CommitmentID != out[0].CommitmentID {
		t.Fatalf("repeat extract: %+v err=%v", out2, err)
	}
	assertCount(t, db, "commitment_ledger", 1)
}

func TestCommitmentStateMachineWaitingOverdueFollowup(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	ledger := defense.NewCommitmentLedger(db).WithNow(func() time.Time { return now })
	ctx := context.Background()
	c, err := ledger.RecordDraft(ctx, "alice", "提交报告", "commitment.accept", now.Add(2*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Confirm(ctx, c.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}
	if err := ledger.MarkWaiting(ctx, c.CommitmentID); err != nil {
		t.Fatal(err)
	}
	got, err := ledger.Get(ctx, c.CommitmentID)
	if err != nil || got.Status != defense.CommitmentStatusWaitingOther || got.WaitingSince == 0 {
		t.Fatalf("waiting state = %+v err=%v", got, err)
	}
	if _, err := ledger.MarkOverdue(ctx, now.Unix()); err != nil {
		t.Fatal(err)
	}
	got, _ = ledger.Get(ctx, c.CommitmentID)
	if got.Status != defense.CommitmentStatusWaitingOther {
		t.Fatalf("prematurely overdue: %+v", got)
	}
	plans, err := DraftFollowups(ctx, db, ledger, now.Add(3*time.Hour))
	if err != nil || len(plans) != 1 {
		t.Fatalf("followups = %+v err=%v", plans, err)
	}
	if !strings.Contains(plans[0].Draft, "提交报告") {
		t.Fatalf("draft missing summary: %q", plans[0].Draft)
	}
	got, _ = ledger.Get(ctx, c.CommitmentID)
	if got.Status != defense.CommitmentStatusOverdue || got.LastFollowupAt == 0 {
		t.Fatalf("overdue state = %+v", got)
	}
	plans2, err := DraftFollowups(ctx, db, ledger, now.Add(4*time.Hour))
	if err != nil || len(plans2) != 0 {
		t.Fatalf("duplicate followups = %+v err=%v", plans2, err)
	}
	if err := ledger.UpdateStatus(ctx, c.CommitmentID, defense.CommitmentStatusFulfilled); err != nil {
		t.Fatal(err)
	}
	if err := ledger.UpdateStatus(ctx, c.CommitmentID, defense.CommitmentStatusConfirmed); err == nil {
		t.Fatal("terminal fulfilled commitment must reject transitions")
	}
}

func TestCommitmentDismissAndCancelByMatch(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	ledger := defense.NewCommitmentLedger(db).WithNow(func() time.Time { return now })
	ctx := context.Background()
	c, err := ledger.RecordExtracted(ctx, defense.Commitment{Counterparty: "王老师", Summary: "请审阅论文", Direction: defense.DirectionTheyOwe, SourceKind: "chat", SourceRef: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.UpdateStatus(ctx, c.CommitmentID, defense.CommitmentStatusDismissed); err != nil {
		t.Fatal(err)
	}
	again, err := ledger.RecordExtracted(ctx, defense.Commitment{Counterparty: "王老师", Summary: "请审阅论文", Direction: defense.DirectionTheyOwe, SourceKind: "chat", SourceRef: "s1"})
	if err != nil || again.CommitmentID != c.CommitmentID || again.Status != defense.CommitmentStatusDismissed {
		t.Fatalf("resurrected dismissed commitment: %+v err=%v", again, err)
	}
}

func TestFollowupDraftFileIsLocalOnly(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	plan := FollowupPlan{Commitment: defense.Commitment{Counterparty: "alice", Summary: "提交报告", Status: defense.CommitmentStatusOverdue}, Draft: "草稿：跟进承诺\n"}
	path, err := WriteDraftFile(context.Background(), dir, plan, now)
	if err != nil {
		t.Fatal(err)
	}
	if path == "" {
		t.Fatal("draft file path empty")
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "跟进承诺") {
		t.Fatalf("draft file content = %q err=%v", raw, err)
	}
}

func assertCount(t *testing.T, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, table string, want int) {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	if n != want {
		t.Fatalf("count %s = %d, want %d", table, n, want)
	}
}
