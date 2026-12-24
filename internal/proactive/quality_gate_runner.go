// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"fmt"
	"time"
)

const qualityGateAuditInterval = 6 * time.Hour

// isoWeekKey renders a time exactly as RecordRating does when the caller leaves
// week_key empty: "2026-W50" from the UTC ISO week. Both sides must agree or
// the audit reads a week nobody rated and never raises the bar.
func isoWeekKey(t time.Time) string {
	y, w := t.UTC().ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}

// dueQualityGateAudit throttles the weekly idea quality audit to once per
// interval. The audit is deterministic and spends no tokens.
func (r *InnerMindRunner) dueQualityGateAudit(now time.Time) bool {
	if r == nil {
		return false
	}
	r.commitmentMu.Lock()
	defer r.commitmentMu.Unlock()
	return r.lastQualityGateAudit.IsZero() || now.Sub(r.lastQualityGateAudit) >= qualityGateAuditInterval
}

func (r *InnerMindRunner) markQualityGateAudit(now time.Time) {
	if r == nil {
		return
	}
	r.commitmentMu.Lock()
	r.lastQualityGateAudit = now
	r.commitmentMu.Unlock()
}

// auditIdeaQuality runs EvaluateAndAdjustThreshold for the current and previous
// ISO weeks. It is the production caller the quality gate never had: without
// it weekly ratings are recorded but the expression threshold is never raised,
// so poor ideas keep being pushed at the same rate.
func (r *InnerMindRunner) auditIdeaQuality(ctx context.Context, now time.Time) {
	if r == nil || r.db == nil {
		return
	}
	curKey := isoWeekKey(now)
	prevKey := isoWeekKey(now.AddDate(0, 0, -7))
	rep, err := NewIdeaQualityGate(r.db).EvaluateAndAdjustThreshold(ctx, curKey, prevKey)
	if err == nil && rep.WeeklyNotice != "" {
		_, _ = r.db.ExecContext(ctx,
			`INSERT INTO settings(key, value) VALUES('collider.weekly_notice', ?)
			 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			rep.WeeklyNotice)
	}
}
