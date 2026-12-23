// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// The weekly quality gate had no production caller: ratings were recorded but
// EvaluateAndAdjustThreshold was only ever reached from tests. This pins the
// runner path: two low-value weeks in a row must raise the expression bar
// through RunOnce, and the audit must be throttled so a 60s loop does not
// re-run the evaluation every sweep.
func TestInnerMindRunnerAuditsIdeaQualityAndThrottles(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	cur := isoWeekKey(now)
	prev := isoWeekKey(now.AddDate(0, 0, -7))
	qg := NewIdeaQualityGate(db)
	for i := 0; i < 10; i++ {
		if _, err := qg.RecordRating(ctx, prev, "p"+string(rune('a'+i)), 2, i < 2); err != nil {
			t.Fatalf("RecordRating prev: %v", err)
		}
		if _, err := qg.RecordRating(ctx, cur, "c"+string(rune('a'+i)), 2, i < 3); err != nil {
			t.Fatalf("RecordRating cur: %v", err)
		}
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }
	if !runner.dueQualityGateAudit(now) {
		t.Fatal("first audit must be due")
	}
	runner.auditIdeaQuality(ctx, now)
	if got := qg.CurrentExpressionThreshold(ctx); got <= 0.85 {
		t.Fatalf("audit did not raise expression threshold: %v", got)
	}
	runner.markQualityGateAudit(now)
	if runner.dueQualityGateAudit(now.Add(time.Minute)) {
		t.Fatal("audit must be throttled inside the interval")
	}
	if !runner.dueQualityGateAudit(now.Add(qualityGateAuditInterval)) {
		t.Fatal("audit must become due after the interval")
	}
}
