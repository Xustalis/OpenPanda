// SPDX-License-Identifier: AGPL-3.0-or-later

package innerlife

import "testing"

func TestRelationshipStageAllowsMatrix(t *testing.T) {
	if !StageAllows(StageStranger, InitiativeReminderHighConfidence) {
		t.Fatalf("stranger must allow reminder_high_confidence")
	}
	if StageAllows(StageStranger, InitiativeScheduleBreakdown) || StageAllows(StageStranger, InitiativeCuriosityShare) {
		t.Fatalf("stranger must reject schedule_breakdown and curiosity_share")
	}

	if !StageAllows(StageWarming, InitiativeScheduleBreakdown) {
		t.Fatalf("warming must allow schedule_breakdown")
	}
	if StageAllows(StageWarming, InitiativeCuriosityShare) {
		t.Fatalf("warming must reject curiosity_share")
	}

	for _, kind := range []string{
		InitiativeReminderHighConfidence,
		InitiativeScheduleBreakdown,
		InitiativeCuriosityShare,
		InitiativeGentlePushback,
		InitiativeShorthand,
	} {
		if !StageAllows(StageDeepPartner, kind) {
			t.Fatalf("deep_partner must allow %q", kind)
		}
	}
}
