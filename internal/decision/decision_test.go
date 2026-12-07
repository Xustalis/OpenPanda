// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubCritic struct {
	provider string
	reply    string
}

func (s *stubCritic) Provider() string { return s.provider }
func (s *stubCritic) Complete(_ context.Context, _, _ string) (string, error) {
	return s.reply, nil
}

func TestAntiWadeAntiColdPruningAndTaintProtection(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	eng := NewEngine(db)

	evals := eng.Rank(ctx, []Candidate{
		{
			ID: "wade", Title: "通宵透支并违约砍掉承诺换短期进度",
			Efficiency: 1.0, CampaignProgress: 0.95, RuinRisk: true,
		},
		{
			ID: "cold-prune", Title: "推掉已答应的朋友聚餐去刷低收益任务",
			Efficiency: 0.9, CampaignProgress: 0.6, BreaksCommitmentOrRelationship: true, SocialCapitalImpact: -0.8,
		},
		{
			ID: "serendipity", Title: "赴约并顺路参加小型技术沙龙",
			Efficiency: 0.55, EnergyFriction: 0.2, CampaignProgress: 0.5,
			SocialCapitalImpact: 0.85, AsymmetricOptionValue: 0.8, CappedDownside: true,
		},
	})

	if len(evals) != 3 {
		t.Fatalf("expected 3 evaluations, got %d", len(evals))
	}
	if evals[0].Candidate.ID != "serendipity" || evals[0].Vetoed {
		t.Fatalf("expected serendipity to win without veto, got %+v", evals[0])
	}
	if !evals[1].Vetoed || !evals[2].Vetoed {
		t.Fatalf("expected both wade and cold-prune vetoed, got %+v %+v", evals[1], evals[2])
	}

	// Tainted session MUST NOT mutate learned weights.
	if err := eng.LearnFromOutcome(ctx, evals[0].Candidate, evals[1].Candidate, true); !errors.Is(err, ErrTaintedWeightMutation) {
		t.Fatalf("expected ErrTaintedWeightMutation on tainted session, got %v", err)
	}
	// Clean session updates weights cleanly.
	if err := eng.LearnFromOutcome(ctx, evals[0].Candidate, evals[1].Candidate, false); err != nil {
		t.Fatalf("clean LearnFromOutcome failed: %v", err)
	}
}

func TestAutonomyRouterAndCrossModelDevilsAdvocate(t *testing.T) {
	// Low familiarity + reversible -> converge and proceed (anti-Accept machine!)
	if got := RouteInteraction(0.2, true, "medium"); got != ModeConvergeAndProceed {
		t.Fatalf("expected ModeConvergeAndProceed for unfamiliar domain, got %s", got)
	}
	// High familiarity + reversible + medium -> recommend single
	if got := RouteInteraction(0.85, true, "medium"); got != ModeRecommendSingle {
		t.Fatalf("expected ModeRecommendSingle, got %s", got)
	}
	// Irreversible -> translate & escalate
	if got := RouteInteraction(0.9, false, "medium"); got != ModeTranslateAndEscalate {
		t.Fatalf("expected ModeTranslateAndEscalate, got %s", got)
	}

	// Cross-model Devil's Advocate
	res, err := RunDevilsAdvocate(context.Background(), "anthropic", &stubCritic{
		provider: "google",
		reply:    "Hidden assumption: assumes stable API pricing over 12 months.",
	}, "Choose option B")
	if err != nil || !res.CrossModel || !strings.Contains(res.CritiqueSummary, "Hidden assumption") {
		t.Fatalf("unexpected Devil's Advocate result: %+v err=%v", res, err)
	}
}
