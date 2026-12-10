// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestDecisionColdStartDeliberateFilterProtectedListAndReplay(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	eng := NewEngine(db)

	cHighEff := Candidate{ID: "eff", Title: "极限赶工", Efficiency: 0.95, CampaignProgress: 0.6, SocialCapitalImpact: 0.1}
	cHighSoc := Candidate{ID: "soc", Title: "维护长期伙伴关系", Efficiency: 0.4, CampaignProgress: 0.5, SocialCapitalImpact: 0.9, AsymmetricOptionValue: 0.6}

	// 1. Rubber-stamp click (dwell 400ms, 0 edit) MUST NOT shift weights.
	learned, err := eng.LearnFromDeliberateOutcome(ctx, "d1", "eff", cHighEff, cHighSoc, AcceptanceSignal{
		DwellMS: 400, EditRatio: 0, Reversed: false,
	}, false)
	if err != nil || learned {
		t.Fatalf("rubber-stamp click must not shift weights: learned=%v err=%v", learned, err)
	}

	// 2. Deliberate choice (<20 samples) records learning but Rank MUST stay on DefaultWeights during cold-start!
	for i := 0; i < 5; i++ {
		ok, err := eng.LearnFromDeliberateOutcome(ctx, "d-delib", "eff", cHighEff, cHighSoc, AcceptanceSignal{
			DwellMS: 8000, EditRatio: 0.2, Reversed: false,
		}, false)
		if err != nil || !ok {
			t.Fatalf("deliberate choice %d failed: ok=%v err=%v", i, ok, err)
		}
	}
	wEff, samples, active := eng.LoadEffectiveWeights(ctx)
	if active || samples != 5 || wEff != DefaultWeights() {
		t.Fatalf("cold-start (<20 samples) must keep DefaultWeights: active=%v samples=%d w=%+v", active, samples, wEff)
	}

	// After 20 deliberate samples, learned weights activate cleanly!
	for i := 0; i < 15; i++ {
		_, _ = eng.LearnFromDeliberateOutcome(ctx, "d-delib", "eff", cHighEff, cHighSoc, AcceptanceSignal{
			DwellMS: 5000, EditRatio: 0.1,
		}, false)
	}
	_, samples2, active2 := eng.LoadEffectiveWeights(ctx)
	if !active2 || samples2 < 20 {
		t.Fatalf("expected learned weights active at >=20 samples, active=%v samples=%d", active2, samples2)
	}

	// 3. Deterministic Protected Relationships: proposed does NOT veto; confirmed DOES veto!
	prop, err := eng.ProposeProtectedRelationship(ctx, "张教授", "导师", "长期科研合作导师")
	if err != nil {
		t.Fatalf("ProposeProtectedRelationship: %v", err)
	}
	skipMentor := Candidate{
		ID: "skip-mentor", Title: "临时放张教授鸽子去赶一个小功能",
		Efficiency: 0.9, CampaignProgress: 0.7, SocialCapitalImpact: -0.2, // mild negative, wouldn't trip -0.5 floor alone
	}
	// Before confirmation -> NOT vetoed by protected list.
	evBefore := eng.Rank(ctx, []Candidate{skipMentor})
	if evBefore[0].Vetoed {
		t.Fatalf("unconfirmed proposed relationship must not trigger hard veto yet: %+v", evBefore[0])
	}
	// After user confirmation -> deterministically VETOED!
	if err := eng.ConfirmProtectedRelationship(ctx, prop.PersonID); err != nil {
		t.Fatalf("ConfirmProtectedRelationship: %v", err)
	}
	evAfter := eng.Rank(ctx, []Candidate{skipMentor})
	if !evAfter[0].Vetoed || !strings.Contains(evAfter[0].VetoReason, "张教授") {
		t.Fatalf("confirmed protected relationship MUST veto candidate: %+v", evAfter[0])
	}

	// 4. 3x3x3 Lookup table boundary verification.
	if got := RouteInteractionTable(0, 2, 0); got != ModeConvergeAndProceed {
		t.Fatalf("table[low,fullRev,low] = %s, want converge_and_proceed", got)
	}
	if got := RouteInteractionTable(2, 0, 0); got != ModeTranslateAndEscalate {
		t.Fatalf("table[high,irrev,low] = %s, want translate_and_escalate", got)
	}

	// 5. Offline Replay Calibration.
	rep := eng.ReplayCalibration(ctx, []ReplayDecisionCase{
		{
			Dilemma:          "是否为了赶工透支通宵",
			Candidates:       []Candidate{{ID: "ruin", Title: "通宵", RuinRisk: true, Efficiency: 1}, cHighSoc},
			ActualChosenID:   "ruin",
			PostSatisfaction: -0.8, // regrettable past choice
		},
		{
			Dilemma:          "选择长期伙伴方案",
			Candidates:       []Candidate{cHighSoc, {ID: "low", Title: "低收益", Efficiency: 0.1}},
			ActualChosenID:   "soc",
			PostSatisfaction: 0.9,
		},
	})
	if rep.TotalCases != 2 || rep.AgreementRate != 0.5 || rep.BetterOutcomeRate != 1.0 {
		t.Fatalf("unexpected ReplayCalibration report: %+v", rep)
	}
}
