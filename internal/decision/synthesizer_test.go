// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubDecisionLLM struct {
	resp string
}

func (s stubDecisionLLM) Complete(_ context.Context, _, _ string) (string, error) {
	return s.resp, nil
}

type stubSecondaryCritic struct {
	provider string
	critique string
}

func (s stubSecondaryCritic) Provider() string { return s.provider }
func (s stubSecondaryCritic) Complete(_ context.Context, _, _ string) (string, error) {
	return s.critique, nil
}

func TestSynthesizeAndAdviseVetoesColdPruningAndRunsDevilsAdvocate(t *testing.T) {
	db := testdb.Open(t)
	eng := NewEngine(db)

	llm := stubDecisionLLM{resp: `{
		"domain": "career_and_relationships",
		"reversible": false,
		"blast_radius": "high",
		"real_life_impact_3mo": "推掉核心人脉约定会损伤长期信任；采用错峰方案既保住关系又推进项目关键里程碑",
		"undo_or_fallback_path": "若晚间精力不足，次日上午优先补完剩余测试",
		"candidates": [
			{
				"id": "ruthless",
				"title": "直接放朋友鸽子通宵写代码",
				"efficiency": 0.95,
				"energy_friction": 0.85,
				"campaign_progress": 0.95,
				"social_capital_impact": -0.9,
				"asymmetric_option_value": 0.0,
				"capped_downside": false,
				"ruin_risk": false,
				"breaks_commitment_or_relationship": true,
				"failure_mode": "损失重要信任与长期人脉机会"
			},
			{
				"id": "creative_hybrid",
				"title": "按约赴宴2小时，同时让分身在后台跑完调研与测试草稿",
				"efficiency": 0.80,
				"energy_friction": 0.30,
				"campaign_progress": 0.85,
				"social_capital_impact": 0.75,
				"asymmetric_option_value": 0.70,
				"capped_downside": true,
				"ruin_risk": false,
				"breaks_commitment_or_relationship": false,
				"failure_mode": "需要提前把后台任务验收标准写清楚"
			}
		]
	}`}
	critic := stubSecondaryCritic{
		provider: "anthropic",
		critique: "注意赴宴后若饮酒可能影响次日早晨复核质量，建议提前约定只聊正事不熬夜。",
	}

	advice, err := eng.SynthesizeAndAdvise(context.Background(), DilemmaContext{
		Dilemma:           "今晚约了老朋友吃饭，但项目也有重要里程碑，要不要鸽掉？",
		DomainFamiliarity: 0.6,
		ActiveCampaigns:   []string{"OpenPanda v0.2.0 发布"},
		OpenCommitments:   []string{"已答应老朋友今晚见面"},
		PrimaryProvider:   "openai",
	}, llm, critic)
	if err != nil {
		t.Fatalf("SynthesizeAndAdvise failed: %v", err)
	}
	if advice.InteractionMode != ModeTranslateAndEscalate {
		t.Fatalf("expected ModeTranslateAndEscalate for irreversible high-impact dilemma, got %s", advice.InteractionMode)
	}
	if advice.Recommended == nil || advice.Recommended.Candidate.ID != "creative_hybrid" {
		t.Fatalf("expected creative_hybrid to win over cold-pruned ruthless option, got %+v", advice.Recommended)
	}
	if advice.DevilsAdvocate == nil || !advice.DevilsAdvocate.CrossModel || advice.DevilsAdvocate.CriticProvider != "anthropic" {
		t.Fatalf("expected cross-model devil's advocate result, got %+v", advice.DevilsAdvocate)
	}
	if !strings.Contains(advice.SummaryMD, "已被 Go 硬约束直接否决") || !strings.Contains(advice.SummaryMD, "异构魔鬼代言人") {
		t.Fatalf("expected veto notice and devil's advocate in SummaryMD:\n%s", advice.SummaryMD)
	}
}
