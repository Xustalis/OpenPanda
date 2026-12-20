// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestDraftEditDiffFeedbackAndMissedOpportunityAsymmetry(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)

	card, err := loop.CreateCard(ctx, ProactiveCard{
		Kind:    "speculative_draft",
		Title:   "华东赛区报名表草稿",
		Summary: "已预制草稿",
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}

	// 1. Nearly verbatim adoption (<15% edit) -> raises weight, no correction episode needed.
	orig := "请于周五前提交华东赛区机器人竞赛技术方案，重点突出本地零依赖与端侧实时控制闭环优势。"
	minor := "请于周五前提交华东赛区机器人竞赛技术方案，重点突出本地零依赖与端侧实时控制闭环。"
	out1, err := loop.RecordDraftEditFeedback(ctx, card.CardID, orig, minor)
	if err != nil {
		t.Fatalf("RecordDraftEditFeedback minor: %v", err)
	}
	if out1.Classification != "adopted_verbatim" || out1.EditRatio >= 0.15 {
		t.Fatalf("expected adopted_verbatim, got %+v", out1)
	}
	wAfterAdopt := loop.PolicyWeight(ctx, "style:draft_alignment")
	if wAfterAdopt <= 0.5 {
		t.Fatalf("expected draft_alignment weight > 0.5 after verbatim adoption, got %v", wAfterAdopt)
	}

	// 2. Heavy rewrite (>55% edit) -> lowers weight & records L1 preference episode.
	heavy := "完全改成英文双栏学术摘要风格，先列实验指标再写架构图，不要废话。"
	out2, err := loop.RecordDraftEditFeedback(ctx, card.CardID, orig, heavy)
	if err != nil {
		t.Fatalf("RecordDraftEditFeedback heavy: %v", err)
	}
	if out2.Classification != "heavily_rewritten" || !out2.EpisodeRecorded {
		t.Fatalf("expected heavily_rewritten with episode recorded, got %+v", out2)
	}
	if loop.PolicyWeight(ctx, "style:draft_alignment") >= wAfterAdopt {
		t.Fatalf("expected draft_alignment weight lowered after heavy rewrite")
	}

	// 3. S0 secret in edited text MUST NOT be persisted into episodes.
	secretEdit := "完全重写并包含密钥 sk-ant-api03-1234567890abcdefghijklmnop1234567890abcd 不要保存"
	outSecret, err := loop.RecordDraftEditFeedback(ctx, card.CardID, orig, secretEdit)
	if err != nil {
		t.Fatalf("RecordDraftEditFeedback secret: %v", err)
	}
	if outSecret.EpisodeRecorded {
		t.Fatalf("S0 secret edit must NEVER record an episode, got %+v", outSecret)
	}

	// 4. Missed-opportunity (漏报) detection gently raises perception sensitivity.
	if err := loop.RecordMissedOpportunity(ctx, "昨天发来的赛区答疑截止邮件我差点错过", "email_deadline"); err != nil {
		t.Fatalf("RecordMissedOpportunity: %v", err)
	}
	if w := loop.PolicyWeight(ctx, "perception:email_deadline"); w <= 0.5 {
		t.Fatalf("expected perception weight bumped > 0.5, got %v", w)
	}

	// Verify calibration episodes exist and contain zero leaked S0 secrets.
	eps, err := memory.NewLongTermStore(db).RecentEpisodes(ctx, 10)
	if err != nil {
		t.Fatalf("RecentEpisodes: %v", err)
	}
	foundHeavy, foundMissed := false, false
	for _, ep := range eps {
		if strings.Contains(ep.Summary, "sk-ant-api03") {
			t.Fatalf("S0 secret leaked into episode: %+v", ep)
		}
		if strings.Contains(ep.Summary, "隐式草稿改写学习") {
			foundHeavy = true
		}
		if strings.Contains(ep.Summary, "漏报信号校准") {
			foundMissed = true
		}
	}
	if !foundHeavy || !foundMissed {
		t.Fatalf("expected both draft-edit and missed-opportunity episodes, foundHeavy=%v foundMissed=%v", foundHeavy, foundMissed)
	}

	// 5. Strict asymmetric red line: implicit feedback MUST NEVER create or raise any ActionClass Grant.
	var grantCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM action_grants`).Scan(&grantCount); err != nil {
		t.Fatalf("query action_grants: %v", err)
	}
	if grantCount != 0 {
		t.Fatalf("asymmetric red line violated: implicit feedback created %d action_grants", grantCount)
	}
}

func TestPolicyWeightModulationAndSuppression(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)

	// Neutral default (0.5) leaves base threshold and cooldown unchanged.
	if !loop.KindAllowed(ctx, "campaign_pave") {
		t.Fatal("expected default kind allowed")
	}
	if got := loop.AdjustedConfidenceThreshold(ctx, "campaign_pave", 0.78); got != 0.78 {
		t.Fatalf("default threshold = %v, want 0.78", got)
	}
	if got := loop.AdjustedCooldown(ctx, "campaign_pave", 14*24*time.Hour); got != 14*24*time.Hour {
		t.Fatalf("default cooldown = %v, want 14d", got)
	}

	// Dismissals raise confidence threshold and lengthen cooldown.
	_ = loop.RecordImplicitFeedback(ctx, "kind:campaign_pave", "kind", -0.15)
	if got := loop.AdjustedConfidenceThreshold(ctx, "campaign_pave", 0.78); got <= 0.78 {
		t.Fatalf("dismissed threshold should rise above 0.78, got %v", got)
	}
	if got := loop.AdjustedCooldown(ctx, "campaign_pave", 14*24*time.Hour); got <= 14*24*time.Hour {
		t.Fatalf("dismissed cooldown should lengthen above 14d, got %v", got)
	}

	// Pushing below PolicySuppressThreshold suppresses the kind.
	_ = loop.RecordImplicitFeedback(ctx, "kind:campaign_pave", "kind", -0.20)
	if loop.KindAllowed(ctx, "campaign_pave") {
		t.Fatalf("expected kind suppressed at weight %v", loop.PolicyWeight(ctx, "kind:campaign_pave"))
	}

	// Acceptances gently lower threshold and shorten cooldown without exceeding bounds.
	_ = loop.RecordImplicitFeedback(ctx, "kind:strategic_horizon", "kind", 0.30)
	if got := loop.AdjustedConfidenceThreshold(ctx, "strategic_horizon", 0.78); got >= 0.78 || got < 0.55 {
		t.Fatalf("accepted threshold = %v, want in [0.55, 0.78)", got)
	}
	if got := loop.AdjustedCooldown(ctx, "strategic_horizon", 14*24*time.Hour); got >= 14*24*time.Hour || got < 10*24*time.Hour {
		t.Fatalf("accepted cooldown = %v, want gently tightened", got)
	}
}
