// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubDecisionCompleter struct{ reply string }

func (s stubDecisionCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	return s.reply, nil
}

func TestSynthesizeAndAdvise3TierReversibility(t *testing.T) {
	db := testdb.Open(t)
	eng := NewEngine(db)
	advice, err := eng.SynthesizeAndAdvise(context.Background(), DilemmaContext{
		Dilemma:           "Refactor storage index layout",
		DomainFamiliarity: 0.9,
	}, stubDecisionCompleter{
		reply: `{"domain":"db","reversible":true,"reversibility":"partially_reversible","blast_radius":"low","candidates":[{"id":"a","title":"Add index","efficiency":0.8,"campaign_progress":0.7,"social_capital_impact":0.2}]}`,
	}, nil)
	if err != nil {
		t.Fatalf("SynthesizeAndAdvise: %v", err)
	}
	// Table[high=2][partially_reversible=1][low=0] == ModeRecommendSingle
	// (fully_reversible would have been ModeConvergeAndProceed).
	if advice.InteractionMode != ModeRecommendSingle {
		t.Fatalf("expected ModeRecommendSingle for partially_reversible high-fam low-blast, got %s", advice.InteractionMode)
	}
}

func TestLoadEffectiveWeightsRequiresAllDimensions(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO decision_weights(dimension, weight, samples, updated_at) VALUES('efficiency', 0.4, 30, 1)`); err != nil {
		t.Fatal(err)
	}
	eng := NewEngine(db)
	w, samples, active := eng.LoadEffectiveWeights(ctx)
	if active || samples != 0 || w != DefaultWeights() {
		t.Fatalf("single dimension row must stay in cold-start: active=%v samples=%d w=%+v", active, samples, w)
	}
}
