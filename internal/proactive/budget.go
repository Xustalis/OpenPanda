// SPDX-License-Identifier: AGPL-3.0-or-later

// Package proactive implements v0.2.0 independent budget buckets, foreground
// 429 circuit breaking, Novelty Gate, daily dynamic scheduling, and speculative
// proactive work loops with Interruption Policy.
package proactive

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	BucketForeground = "foreground"
	BucketOrganize   = "organize"
	BucketWork       = "work"

	DefaultOrganizeDailyTokens int64 = 50_000
	DefaultWorkDailyTokens     int64 = 100_000
	Default429SilenceDuration        = 24 * time.Hour
)

var (
	ErrBudgetExhausted = errors.New("proactive: daily token budget exhausted")
	ErrBucketPaused    = errors.New("proactive: background bucket paused by foreground 429 circuit breaker")
)

// BucketStatus reports current daily usage and pause state for diagnostics and UI.
type BucketStatus struct {
	Bucket           string `json:"bucket"`
	DailyLimitTokens int64  `json:"daily_limit_tokens"`
	UsedTodayTokens  int64  `json:"used_today_tokens"`
	WindowDay        string `json:"window_day"`
	PausedUntil      int64  `json:"paused_until"`
	PauseReason      string `json:"pause_reason,omitempty"`
}

// BudgetManager enforces three independent token buckets backed by SQLite.
type BudgetManager struct {
	db     *sql.DB
	now    func() time.Time
	limits map[string]int64
}

func NewBudgetManager(db *sql.DB) *BudgetManager {
	return &BudgetManager{
		db:  db,
		now: time.Now,
		limits: map[string]int64{
			BucketForeground: 0, // 0 = uncapped foreground priority
			BucketOrganize:   DefaultOrganizeDailyTokens,
			BucketWork:       DefaultWorkDailyTokens,
		},
	}
}

// SetDailyLimit overrides the daily token ceiling for a bucket.
func (m *BudgetManager) SetDailyLimit(bucket string, limit int64) {
	m.limits[bucket] = limit
}

// ResolveModelSlot returns lightModel when configured, otherwise gracefully
// falls back to primaryModel (single-model compatibility).
func ResolveModelSlot(primaryModel, lightModel string) string {
	if s := strings.TrimSpace(lightModel); s != "" {
		return s
	}
	return strings.TrimSpace(primaryModel)
}

// CanSpend checks whether a bucket is unpaused and has sufficient daily budget.
func (m *BudgetManager) CanSpend(ctx context.Context, bucket string, tokens int64) error {
	st, err := m.Status(ctx, bucket)
	if err != nil {
		return err
	}
	nowUnix := m.now().Unix()
	if st.PausedUntil > nowUnix {
		return ErrBucketPaused
	}
	if st.DailyLimitTokens > 0 && st.UsedTodayTokens+tokens > st.DailyLimitTokens {
		return ErrBudgetExhausted
	}
	return nil
}

// Consume atomically checks and debits tokens from the specified bucket.
func (m *BudgetManager) Consume(ctx context.Context, bucket string, tokens int64) error {
	if tokens < 0 {
		tokens = 0
	}
	if err := m.CanSpend(ctx, bucket, tokens); err != nil {
		return err
	}
	st, err := m.Status(ctx, bucket)
	if err != nil {
		return err
	}
	now := m.now()
	day := now.UTC().Format("2006-01-02")
	_, err = m.db.ExecContext(ctx,
		`INSERT INTO budget_buckets(bucket, daily_limit_tokens, used_today_tokens, window_day, paused_until, pause_reason, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(bucket) DO UPDATE SET
		   daily_limit_tokens = excluded.daily_limit_tokens,
		   used_today_tokens = excluded.used_today_tokens,
		   window_day = excluded.window_day,
		   updated_at = excluded.updated_at`,
		bucket, st.DailyLimitTokens, st.UsedTodayTokens+tokens, day, st.PausedUntil, st.PauseReason, now.Unix(),
	)
	return err
}

// TriggerForeground429 immediately silences background organize & work buckets
// for 24 hours so foreground work is never starved.
func (m *BudgetManager) TriggerForeground429(ctx context.Context, reason string) error {
	now := m.now()
	until := now.Add(Default429SilenceDuration).Unix()
	day := now.UTC().Format("2006-01-02")
	if strings.TrimSpace(reason) == "" {
		reason = "foreground_429_rate_limit"
	}
	for _, b := range []string{BucketOrganize, BucketWork} {
		lim := m.limits[b]
		if _, err := m.db.ExecContext(ctx,
			`INSERT INTO budget_buckets(bucket, daily_limit_tokens, used_today_tokens, window_day, paused_until, pause_reason, updated_at)
			 VALUES(?, ?, 0, ?, ?, ?, ?)
			 ON CONFLICT(bucket) DO UPDATE SET
			   paused_until = excluded.paused_until,
			   pause_reason = excluded.pause_reason,
			   updated_at = excluded.updated_at`,
			b, lim, day, until, reason, now.Unix(),
		); err != nil {
			return err
		}
	}
	return nil
}

func (m *BudgetManager) Status(ctx context.Context, bucket string) (BucketStatus, error) {
	now := m.now()
	today := now.UTC().Format("2006-01-02")
	st := BucketStatus{
		Bucket:           bucket,
		DailyLimitTokens: m.limits[bucket],
		WindowDay:        today,
	}
	var dbLimit, used, pausedUntil int64
	var winDay, reason string
	err := m.db.QueryRowContext(ctx,
		`SELECT daily_limit_tokens, used_today_tokens, window_day, paused_until, pause_reason
		 FROM budget_buckets WHERE bucket = ?`, bucket,
	).Scan(&dbLimit, &used, &winDay, &pausedUntil, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return BucketStatus{}, err
	}
	if st.DailyLimitTokens == 0 && dbLimit > 0 {
		st.DailyLimitTokens = dbLimit
	}
	if winDay == today {
		st.UsedTodayTokens = used
	}
	st.PausedUntil = pausedUntil
	st.PauseReason = reason
	return st, nil
}

// NoveltyGate puts a concern to sleep after maxNoDelta (default 2) consecutive
// autonomous explorations produce no meaningful new information.
type NoveltyGate struct {
	mu         sync.Mutex
	maxNoDelta int
	streaks    map[string]int
}

func NewNoveltyGate(maxNoDelta int) *NoveltyGate {
	if maxNoDelta <= 0 {
		maxNoDelta = 2
	}
	return &NoveltyGate{maxNoDelta: maxNoDelta, streaks: make(map[string]int)}
}

// Record records whether an exploration yielded new information and returns
// true if the concern should now enter dormancy.
func (g *NoveltyGate) Record(concernID string, hasNovelty bool) (dormant bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if hasNovelty {
		g.streaks[concernID] = 0
		return false
	}
	g.streaks[concernID]++
	return g.streaks[concernID] >= g.maxNoDelta
}
