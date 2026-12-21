// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestNLCorrectionReachesRealConsumers(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)
	mondayMorning := time.Date(2026, 12, 21, 10, 0, 0, 0, time.Local)
	loop.now = func() time.Time { return mondayMorning }

	msg, err := loop.ApplyNLCorrection(ctx, "工作日白天别提邮件")
	if err != nil {
		t.Fatalf("ApplyNLCorrection mail: %v", err)
	}
	if !strings.Contains(msg, "imap_readonly") {
		t.Fatalf("message does not name the applied rule: %q", msg)
	}
	if loop.SourceAllowed(ctx, "imap_readonly") {
		t.Fatal("mail source is still allowed after a mail correction")
	}
	if !loop.KindAllowed(ctx, "speculative_draft") {
		t.Fatal("a mail-only correction must not silence every proactive kind")
	}

	if _, err := loop.ApplyNLCorrection(ctx, "工作日白天别打扰我"); err != nil {
		t.Fatalf("ApplyNLCorrection timing: %v", err)
	}
	if loop.KindAllowed(ctx, "speculative_draft") {
		t.Fatal("weekday daytime correction did not suppress proactive kinds at 10:00 Monday")
	}
	loop.now = func() time.Time { return time.Date(2026, 12, 21, 20, 0, 0, 0, time.Local) }
	if !loop.KindAllowed(ctx, "speculative_draft") {
		t.Fatal("weekday daytime suppression leaked into 20:00")
	}
	loop.now = func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 0, time.Local) }
	if !loop.KindAllowed(ctx, "speculative_draft") {
		t.Fatal("workday suppression leaked into Sunday")
	}

	if _, err := loop.ApplyNLCorrection(ctx, "少提醒我一点"); err != nil {
		t.Fatalf("ApplyNLCorrection restraint: %v", err)
	}
	if loop.KindAllowed(ctx, "emergent_discovery") {
		t.Fatal("generic restraint correction did not suppress proactive kinds")
	}
}

func TestRecordMissedOpportunityLowersConfidenceThreshold(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)
	before := loop.AdjustedConfidenceThreshold(ctx, "email_deadline", 0.78)
	if err := loop.RecordMissedOpportunity(ctx, "差点错过赛区答疑截止邮件", "email_deadline"); err != nil {
		t.Fatal(err)
	}
	after := loop.AdjustedConfidenceThreshold(ctx, "email_deadline", 0.78)
	if after >= before {
		t.Fatalf("missed-opportunity feedback did not lower the threshold: before=%v after=%v", before, after)
	}
}

func TestDraftAlignmentWeightProducesPromptHint(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)
	if got := loop.DraftAlignmentHint(ctx); got != "" {
		t.Fatalf("neutral weight produced a hint: %q", got)
	}
	card, err := loop.CreateCard(ctx, ProactiveCard{Kind: "speculative_draft", Title: "草稿", Summary: "summary"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loop.RecordDraftEditFeedback(ctx, card.CardID,
		"请于周五前提交华东赛区机器人竞赛技术方案，重点突出本地零依赖与端侧实时控制闭环优势。",
		"完全改成英文双栏学术摘要风格，先列实验指标再写架构图，不要废话。"); err != nil {
		t.Fatal(err)
	}
	got := loop.DraftAlignmentHint(ctx)
	if got == "" || !strings.Contains(strings.ToLower(got), "rewritten") {
		t.Fatalf("heavy rewrite feedback produced no draft hint: %q", got)
	}
}
