// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestWeeklyIdeaQualityGateRaisesExpressionThresholdOnly(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	qg := NewIdeaQualityGate(db)

	if got := qg.CurrentExpressionThreshold(ctx); got != 0.85 {
		t.Fatalf("expected default expression threshold 0.85, got %v", got)
	}

	// Week 1: 3/10 valuable (30% < 40%).
	for i := 0; i < 10; i++ {
		_, err := qg.RecordRating(ctx, "2026-W49", "card-w49-"+string(rune('a'+i)), 3, i < 3)
		if err != nil {
			t.Fatalf("RecordRating W49: %v", err)
		}
	}
	// Week 2: 2/10 valuable (20% < 40%) -> 2 consecutive weeks below 40% raises bar!
	for i := 0; i < 10; i++ {
		_, err := qg.RecordRating(ctx, "2026-W50", "card-w50-"+string(rune('a'+i)), 2, i < 2)
		if err != nil {
			t.Fatalf("RecordRating W50: %v", err)
		}
	}

	rep, err := qg.EvaluateAndAdjustThreshold(ctx, "2026-W50", "2026-W49")
	if err != nil {
		t.Fatalf("EvaluateAndAdjustThreshold: %v", err)
	}
	if !rep.ThresholdRaised || rep.ExpressionBar <= 0.85 || !strings.Contains(rep.WeeklyNotice, "40%") {
		t.Fatalf("expected expression threshold raised after 2 low-value weeks, got %+v", rep)
	}
	if qg.CurrentExpressionThreshold(ctx) != rep.ExpressionBar {
		t.Fatalf("persisted threshold mismatch: want %v got %v", rep.ExpressionBar, qg.CurrentExpressionThreshold(ctx))
	}

	// Verify strict boundary: action_grants must remain completely untouched.
	var grantCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM action_grants`).Scan(&grantCount)
	if grantCount != 0 {
		t.Fatalf("quality gate must never touch action_grants, got %d", grantCount)
	}
}
