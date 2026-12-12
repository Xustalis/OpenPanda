// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// WeeklyReview is the compact 30-second weekly digest summarizing autonomous
// activity, egress usage, active grants, and up to 3 explicit user suggestions.
type WeeklyReview struct {
	WindowStart    int64    `json:"window_start"`
	WindowEnd      int64    `json:"window_end"`
	AcceptedCards  int      `json:"accepted_cards"`
	DismissedCards int      `json:"dismissed_cards"`
	ExpiredCards   int      `json:"expired_cards"`
	EgressCalls    int      `json:"egress_calls"`
	EgressTokens   int64    `json:"egress_tokens"`
	ActiveGrants   int      `json:"active_grants"`
	DueDriftCount  int      `json:"due_drift_count"`
	Suggestions    []string `json:"suggestions"` // capped at 3 concise items
}

// BuildWeeklyReview computes the 7-day 30-second review snapshot directly from SQLite.
func BuildWeeklyReview(ctx context.Context, db *sql.DB, now time.Time) (WeeklyReview, error) {
	end := now.Unix()
	start := now.AddDate(0, 0, -7).Unix()
	rev := WeeklyReview{WindowStart: start, WindowEnd: end, Suggestions: []string{}}
	if db == nil {
		return rev, nil
	}

	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proactive_cards WHERE status='accepted' AND updated_at >= ?`, start).Scan(&rev.AcceptedCards)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proactive_cards WHERE status='dismissed' AND updated_at >= ?`, start).Scan(&rev.DismissedCards)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proactive_cards WHERE status='expired' AND updated_at >= ?`, start).Scan(&rev.ExpiredCards)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(tokens), 0) FROM egress_ledger WHERE at >= ?`, start).Scan(&rev.EgressCalls, &rev.EgressTokens)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM action_grants WHERE revoked_at = 0 AND (expires_at = 0 OR expires_at > ?)`, end).Scan(&rev.ActiveGrants)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM intents WHERE kind = 'campaign' AND status IN ('active','dormant') AND next_review_at > 0 AND next_review_at <= ?`, end).Scan(&rev.DueDriftCount)

	if rev.DismissedCards > rev.AcceptedCards && rev.DismissedCards >= 3 {
		rev.Suggestions = append(rev.Suggestions, fmt.Sprintf("本周忽略了 %d 张主动卡片，建议下调对应主题打扰频率或开启工作日勿扰。", rev.DismissedCards))
	}
	if rev.DueDriftCount > 0 {
		rev.Suggestions = append(rev.Suggestions, fmt.Sprintf("有 %d 条长程战役到达漂移复核期，建议 30 秒确认是否继续、转向或归档。", rev.DueDriftCount))
	}
	if rev.AcceptedCards >= 3 && rev.ActiveGrants == 0 {
		rev.Suggestions = append(rev.Suggestions, "本周连续采纳多条预制草稿；如需放宽某类低风险常设规则，请在此显式确认授权（Grant 不会自动升级）。")
	}
	if len(rev.Suggestions) > 3 {
		rev.Suggestions = rev.Suggestions[:3]
	}
	return rev, nil
}

// BuildWeeklyReviewGated runs BuildWeeklyReview behind a TempoGate.
func BuildWeeklyReviewGated(ctx context.Context, db *sql.DB, now time.Time, gate *TempoGate) (WeeklyReview, error) {
	var rev WeeklyReview
	if gate != nil {
		if err := gate.Wrap("weekly_review", func() error {
			var err error
			rev, err = BuildWeeklyReview(ctx, db, now)
			return err
		}); err != nil {
			return WeeklyReview{}, err
		}
		return rev, nil
	}
	return BuildWeeklyReview(ctx, db, now)
}
