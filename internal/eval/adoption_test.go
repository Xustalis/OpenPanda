// SPDX-License-Identifier: AGPL-3.0-or-later

// External test package: this file imports proactive, which imports eval.
package eval_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestAdoptionRateExcludesMissedFromDenominator pins the definition:
// adopted / (adopted + edited + dismissed + undone). A missed opportunity is
// a perception failure, not a decision about a card, so it never enters the
// denominator.
func TestAdoptionRateExcludesMissedFromDenominator(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	as := eval.NewAdoptionStore(db)

	record := func(action string, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if _, err := as.Record(ctx, "card-1", eval.SourceCardResolve, action, 0); err != nil {
				t.Fatalf("Record %s: %v", action, err)
			}
		}
	}
	record(eval.ActionAdopted, 3)
	record(eval.ActionEdited, 1)
	record(eval.ActionDismissed, 1)
	record(eval.ActionUndone, 1)
	record(eval.ActionMissed, 5)

	sum, err := as.Summary(ctx, eval.DefaultAdoptionWindow)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.Adopted != 3 || sum.Edited != 1 || sum.Dismissed != 1 || sum.Undone != 1 || sum.Missed != 5 {
		t.Fatalf("raw counts = %+v, want 3/1/1/1 and 5 missed", sum)
	}
	if sum.Denominator != 6 {
		t.Fatalf("denominator = %d, want 6 (missed must stay out)", sum.Denominator)
	}
	if sum.Rate < 0.49 || sum.Rate > 0.51 {
		t.Fatalf("rate = %v, want 0.5", sum.Rate)
	}
	if !sum.Measured || !sum.MeetsGate || sum.Gate != eval.GatePassed {
		t.Fatalf("gate = measured %v meets %v status %q, want a measured pass", sum.Measured, sum.MeetsGate, sum.Gate)
	}

	text := sum.Text()
	for _, want := range []string{"adopted=3", "edited=1", "dismissed=1", "undone=1", "missed=5", "n=6", "14d"} {
		if !strings.Contains(text, want) {
			t.Fatalf("summary text %q does not carry %q", text, want)
		}
	}
}

// TestAdoptionWindowBoundsTheSample proves the rate is derived per event over
// a time window, which is exactly what proactive_policy's aggregated weights
// could not answer.
func TestAdoptionWindowBoundsTheSample(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	as := eval.NewAdoptionStore(db)

	for i := 0; i < 2; i++ {
		if _, err := as.Record(ctx, "card-1", eval.SourceCardResolve, eval.ActionAdopted, 0); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	old := time.Now().Add(-40 * 24 * time.Hour).Unix()
	if _, err := db.Exec(
		`INSERT INTO proactive_feedback_events(id, card_id, source, action, edit_distance, created_at)
		 VALUES('old-1', 'card-0', 'card_resolve', 'adopted', 0, ?)`, old); err != nil {
		t.Fatalf("insert old row: %v", err)
	}

	narrow, err := as.Summary(ctx, 14*24*time.Hour)
	if err != nil {
		t.Fatalf("Summary (14d): %v", err)
	}
	if narrow.Adopted != 2 || narrow.Denominator != 2 {
		t.Fatalf("14d window = %+v, want only the 2 recent events", narrow)
	}

	wide, err := as.Summary(ctx, 90*24*time.Hour)
	if err != nil {
		t.Fatalf("Summary (90d): %v", err)
	}
	if wide.Adopted != 3 || wide.Denominator != 3 {
		t.Fatalf("90d window = %+v, want all 3 events", wide)
	}
}

// TestAdoptionGateUnmeasuredWithoutRealEvents keeps an empty or self-test-only
// window from reading as a passing gate.
func TestAdoptionGateUnmeasuredWithoutRealEvents(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	as := eval.NewAdoptionStore(db)

	empty, err := as.Summary(ctx, eval.DefaultAdoptionWindow)
	if err != nil {
		t.Fatalf("Summary (empty): %v", err)
	}
	if empty.Denominator != 0 || empty.Measured || empty.MeetsGate || empty.Gate != eval.GateUnmeasured {
		t.Fatalf("empty summary = %+v, want an unmeasured gate", empty)
	}
	if !strings.Contains(empty.Text(), "unmeasured") || strings.Contains(empty.Text(), "gate: passed") {
		t.Fatalf("empty text %q must say unmeasured and never passed", empty.Text())
	}

	for i := 0; i < 3; i++ {
		if _, err := as.RecordSynthetic(ctx, "card-selftest", eval.ActionAdopted, 0); err != nil {
			t.Fatalf("RecordSynthetic: %v", err)
		}
	}
	only, err := as.Summary(ctx, eval.DefaultAdoptionWindow)
	if err != nil {
		t.Fatalf("Summary (synthetic only): %v", err)
	}
	if only.Adopted != 0 || only.Denominator != 0 || only.SyntheticRows != 3 {
		t.Fatalf("synthetic-only summary = %+v, want no real counts and 3 synthetic rows", only)
	}
	if only.Measured || only.MeetsGate || only.Gate != eval.GateUnmeasured {
		t.Fatalf("synthetic-only summary = %+v, want an unmeasured gate", only)
	}
	text := only.Text()
	if !strings.Contains(text, "unmeasured") || strings.Contains(text, "gate: passed") {
		t.Fatalf("synthetic-only text %q must say unmeasured and never passed", text)
	}
}

// TestAdoptionSyntheticRowsAreLabelledAndRemovable keeps the self-test path
// honest and reversible.
func TestAdoptionSyntheticRowsAreLabelledAndRemovable(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	as := eval.NewAdoptionStore(db)

	if _, err := as.Record(ctx, "card-real", eval.SourceCardResolve, eval.ActionAdopted, 0); err != nil {
		t.Fatalf("Record: %v", err)
	}
	ev, err := as.RecordSynthetic(ctx, "card-selftest", eval.ActionDismissed, 0)
	if err != nil {
		t.Fatalf("RecordSynthetic: %v", err)
	}
	if ev.Source != eval.SyntheticSource {
		t.Fatalf("synthetic event source = %q, want %q", ev.Source, eval.SyntheticSource)
	}

	var source string
	if err := db.QueryRow(`SELECT source FROM proactive_feedback_events WHERE id = ?`, ev.ID).Scan(&source); err != nil {
		t.Fatalf("read synthetic row: %v", err)
	}
	if source != eval.SyntheticSource {
		t.Fatalf("stored source = %q, want %q", source, eval.SyntheticSource)
	}

	deleted, err := as.DeleteSynthetic(ctx)
	if err != nil {
		t.Fatalf("DeleteSynthetic: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted %d rows, want 1", deleted)
	}
	sum, err := as.Summary(ctx, eval.DefaultAdoptionWindow)
	if err != nil {
		t.Fatalf("Summary after cleanup: %v", err)
	}
	if sum.Adopted != 1 || sum.SyntheticRows != 0 {
		t.Fatalf("after cleanup = %+v, want the real event to survive", sum)
	}
}

// TestAdoptionRecordRejectsUnknownAction keeps the closed action vocabulary
// from drifting into the rate.
func TestAdoptionRecordRejectsUnknownAction(t *testing.T) {
	db := testdb.Open(t)
	as := eval.NewAdoptionStore(db)
	if _, err := as.Record(context.Background(), "card-1", eval.SourceCardResolve, "maybe", 0); err == nil {
		t.Fatal("an unknown action was accepted")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM proactive_feedback_events`).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != 0 {
		t.Fatalf("a rejected action still wrote %d rows", n)
	}
}

// TestProactiveLoopAppendsFeedbackEvents proves the production path feeds the
// per-event table wherever implicit feedback was already recorded, without
// changing what the policy weights do.
func TestProactiveLoopAppendsFeedbackEvents(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := proactive.NewLoopStore(db)

	accepted, err := loop.CreateCard(ctx, proactive.ProactiveCard{Kind: "speculative_draft", Title: "报名表草稿", Summary: "已预制"})
	if err != nil {
		t.Fatalf("CreateCard accepted: %v", err)
	}
	if err := loop.ResolveCard(ctx, accepted.CardID, "accepted"); err != nil {
		t.Fatalf("ResolveCard accepted: %v", err)
	}

	dismissed, err := loop.CreateCard(ctx, proactive.ProactiveCard{Kind: "speculative_draft", Title: "另一张草稿"})
	if err != nil {
		t.Fatalf("CreateCard dismissed: %v", err)
	}
	if err := loop.ResolveCard(ctx, dismissed.CardID, "dismissed"); err != nil {
		t.Fatalf("ResolveCard dismissed: %v", err)
	}

	original := "请于周五前提交华东赛区机器人竞赛技术方案，重点突出本地零依赖与端侧实时控制闭环优势。"
	verbatim := "请于周五前提交华东赛区机器人竞赛技术方案，重点突出本地零依赖与端侧实时控制闭环。"
	heavy := "完全改成英文双栏学术摘要风格，先列实验指标再写架构图，不要废话。"

	keptCard, err := loop.CreateCard(ctx, proactive.ProactiveCard{Kind: "speculative_draft", Title: "保留草稿"})
	if err != nil {
		t.Fatalf("CreateCard kept: %v", err)
	}
	kept, err := loop.RecordDraftEditFeedback(ctx, keptCard.CardID, original, verbatim)
	if err != nil {
		t.Fatalf("RecordDraftEditFeedback verbatim: %v", err)
	}
	if kept.Classification != "adopted_verbatim" {
		t.Fatalf("verbatim classification = %q", kept.Classification)
	}

	editedCard, err := loop.CreateCard(ctx, proactive.ProactiveCard{Kind: "speculative_draft", Title: "改写草稿"})
	if err != nil {
		t.Fatalf("CreateCard edited: %v", err)
	}
	edited, err := loop.RecordDraftEditFeedback(ctx, editedCard.CardID, original, heavy)
	if err != nil {
		t.Fatalf("RecordDraftEditFeedback heavy: %v", err)
	}
	if edited.Classification != "heavily_rewritten" {
		t.Fatalf("heavy classification = %q", edited.Classification)
	}

	if err := loop.RecordMissedOpportunity(ctx, "差点错过赛区答疑截止邮件", "email_deadline"); err != nil {
		t.Fatalf("RecordMissedOpportunity: %v", err)
	}

	sum, err := eval.NewAdoptionStore(db).Summary(ctx, eval.DefaultAdoptionWindow)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.Adopted != 2 || sum.Edited != 1 || sum.Dismissed != 1 || sum.Missed != 1 {
		t.Fatalf("loop events = %+v, want 2 adopted / 1 edited / 1 dismissed / 1 missed", sum)
	}
	if sum.Denominator != 4 || sum.Rate < 0.49 || sum.Rate > 0.51 {
		t.Fatalf("loop rate = %d denominator, %v rate, want 4 and 0.5", sum.Denominator, sum.Rate)
	}

	// The stored edit distance is the measured ratio, not a placeholder.
	var keptDist, editedDist float64
	if err := db.QueryRow(`SELECT edit_distance FROM proactive_feedback_events WHERE card_id = ?`, keptCard.CardID).Scan(&keptDist); err != nil {
		t.Fatalf("read kept distance: %v", err)
	}
	if err := db.QueryRow(`SELECT edit_distance FROM proactive_feedback_events WHERE card_id = ?`, editedCard.CardID).Scan(&editedDist); err != nil {
		t.Fatalf("read edited distance: %v", err)
	}
	if keptDist >= 0.15 || editedDist <= 0.55 {
		t.Fatalf("edit distances = kept %v edited %v, want the measured ratios", keptDist, editedDist)
	}

	// No synthetic label may appear on a production write.
	var synth int
	if err := db.QueryRow(`SELECT COUNT(*) FROM proactive_feedback_events WHERE source = ?`, eval.SyntheticSource).Scan(&synth); err != nil {
		t.Fatalf("count synthetic: %v", err)
	}
	if synth != 0 {
		t.Fatalf("%d production rows were labelled synthetic", synth)
	}
}
