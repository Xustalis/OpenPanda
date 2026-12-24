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

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
)

const (
	BucketForeground = "foreground"
	BucketOrganize   = "organize"
	BucketWork       = "work"

	DefaultOrganizeDailyTokens int64 = 50_000
	DefaultWorkDailyTokens     int64 = 100_000

	// exponential 429 backoff bounds (15m -> 30m -> 1h -> ... -> 24h cap).
	Initial429Backoff         = 15 * time.Minute
	Max429Backoff             = 24 * time.Hour
	Default429SilenceDuration = Initial429Backoff

	FailureKindRateLimit429   = "rate_limit_429"
	FailureKindAuthInvalid    = "auth_invalid"
	FailureKindProviderOutage = "provider_outage"
)

var (
	ErrBudgetExhausted = errors.New("proactive: daily token budget exhausted")
	ErrBucketPaused    = errors.New("proactive: background bucket paused by foreground 429 backoff")
)

// BucketStatus reports current daily usage, backoff step, provider failure
// classification, and pause state for diagnostics and UI.
type BucketStatus struct {
	Bucket           string `json:"bucket"`
	DailyLimitTokens int64  `json:"daily_limit_tokens"`
	UsedTodayTokens  int64  `json:"used_today_tokens"`
	WindowDay        string `json:"window_day"`
	PausedUntil      int64  `json:"paused_until"`
	PauseReason      string `json:"pause_reason,omitempty"`
	BackoffStep      int    `json:"backoff_step,omitempty"`
	LastFailureKind  string `json:"last_failure_kind,omitempty"`
	LastProbeAt      int64  `json:"last_probe_at,omitempty"`
	Epoch            int64  `json:"epoch,omitempty"`
}

// BudgetManager enforces three independent token buckets backed by SQLite
// with epoch fencing and exponential 429 backoff.
type BudgetManager struct {
	db     *sql.DB
	now    func() time.Time
	limits map[string]int64
	epoch  int64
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

// autonomyBucketLimits sums the per-slot ceilings by shared bucket. Buckets
// without explicit slot ceilings keep BudgetManager's defaults.
func autonomyBucketLimits(slots []config.AutonomySlot) map[string]int64 {
	totals := map[string]int64{}
	for _, slot := range slots {
		if slot.DailyLimitTokens <= 0 {
			continue
		}
		bucket := strings.TrimSpace(slot.Bucket)
		if bucket == "" {
			bucket = defaultSlotBucket(slot.Purpose)
		}
		if bucket != BucketOrganize && bucket != BucketWork {
			continue
		}
		totals[bucket] += slot.DailyLimitTokens
	}
	return totals
}

// NewBudgetManagerForAutonomy derives the shared organize/work ceilings from
// the schedule so a user's daily autonomy budget is not silently throttled by
// the legacy 50k/100k default bucket caps.
func NewBudgetManagerForAutonomy(db *sql.DB, cfg config.AutonomyConfig) *BudgetManager {
	bm := NewBudgetManager(db)
	cfg.Normalize()
	for bucket, total := range autonomyBucketLimits(cfg.Slots) {
		if total > 0 {
			bm.SetDailyLimit(bucket, total)
		}
	}
	return bm
}

// WithEpoch pins budget mutations to the monotonic Brain epoch fence.
func (m *BudgetManager) WithEpoch(epoch int64) *BudgetManager {
	m.epoch = epoch
	return m
}

// WithNow overrides the clock used for daily window comparison and backoff
// deadlines, keeping deterministic tests stable across UTC date rollovers.
func (m *BudgetManager) WithNow(now func() time.Time) *BudgetManager {
	if now != nil {
		m.now = now
	}
	return m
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

// Consume atomically checks epoch fence, pause/quota state, and debits tokens.
func (m *BudgetManager) Consume(ctx context.Context, bucket string, tokens int64) error {
	return debitBudgets(ctx, []charge{{m, bucket}}, max(tokens, 0), false)
}

type charge struct {
	manager *BudgetManager
	bucket  string
}

func checkBrainEpochFenceTx(ctx context.Context, tx *sql.Tx, claimedEpoch int64) (int64, error) {
	var curEpoch int64
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM brain_lease WHERE lease_id = 'primary'`).Scan(&curEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return claimedEpoch, nil
	}
	if err != nil {
		return 0, err
	}
	if claimedEpoch > 0 && claimedEpoch < curEpoch {
		return curEpoch, defense.ErrStaleEpoch
	}
	if claimedEpoch == 0 {
		return curEpoch, nil
	}
	return claimedEpoch, nil
}

// Reserve prompt costs before egress. Reply costs already incurred must be
// recorded even when they cross the cap, so the next call cannot repeat it.
func debitBudgets(ctx context.Context, charges []charge, tokens int64, incurred bool) error {
	if len(charges) == 0 || tokens == 0 {
		return nil
	}
	m := charges[0].manager
	now := m.now()
	day := now.UTC().Format("2006-01-02")
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	epoch, err := checkBrainEpochFenceTx(ctx, tx, m.epoch)
	if err != nil {
		return err
	}
	for _, c := range charges {
		limit := c.manager.limits[c.bucket]
		_, err := tx.ExecContext(ctx, `INSERT INTO budget_buckets(bucket,daily_limit_tokens,used_today_tokens,window_day,epoch,updated_at) VALUES(?,?,0,?,?,?) ON CONFLICT DO NOTHING`, c.bucket, limit, day, epoch, now.Unix())
		if err != nil {
			return err
		}
		var used, paused, prevLimit int64
		var prevDay string
		if err := tx.QueryRowContext(ctx, `SELECT daily_limit_tokens,used_today_tokens,window_day,paused_until FROM budget_buckets WHERE bucket=?`, c.bucket).Scan(&prevLimit, &used, &prevDay, &paused); err != nil {
			return err
		}
		if limit == 0 {
			limit = prevLimit
		}
		if prevDay != day {
			used = 0
		}
		if !incurred {
			if paused > now.Unix() {
				return ErrBucketPaused
			}
			if limit > 0 && tokens > limit-used {
				if strings.HasPrefix(c.bucket, "pool:") {
					return ErrPoolBudgetExhausted
				}
				return ErrBudgetExhausted
			}
		}
		nextUsed := used + tokens
		if nextUsed < 0 {
			nextUsed = 0
		}
		if _, err := tx.ExecContext(ctx, `UPDATE budget_buckets SET daily_limit_tokens=?,used_today_tokens=?,window_day=?,epoch=?,updated_at=? WHERE bucket=?`, limit, nextUsed, day, epoch, now.Unix(), c.bucket); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Compute429Backoff returns the exponential backoff duration for step >= 1:
// 15m -> 30m -> 1h -> 2h -> 4h -> 8h -> 16h -> capped at 24h.
func Compute429Backoff(step int) time.Duration {
	if step <= 1 {
		return Initial429Backoff
	}
	d := Initial429Backoff
	for i := 1; i < step; i++ {
		d *= 2
		if d >= Max429Backoff {
			return Max429Backoff
		}
	}
	return d
}

// TriggerForeground429 pauses background organize & work buckets using
// exponential backoff (15 minutes up to 24 hours cap) instead of fixed 24h silence.
func (m *BudgetManager) TriggerForeground429(ctx context.Context, reason string) error {
	now := m.now()
	day := now.UTC().Format("2006-01-02")
	if strings.TrimSpace(reason) == "" {
		reason = "foreground_429_rate_limit"
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	effEpoch, err := checkBrainEpochFenceTx(ctx, tx, m.epoch)
	if err != nil {
		return err
	}
	for _, b := range []string{BucketOrganize, BucketWork} {
		var curStep int
		var lastProbe int64
		err := tx.QueryRowContext(ctx, `SELECT backoff_step, last_probe_at FROM budget_buckets WHERE bucket = ?`, b).Scan(&curStep, &lastProbe)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		nextStep := curStep + 1
		dur := Compute429Backoff(nextStep)
		until := now.Add(dur).Unix()
		lim := m.limits[b]
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO budget_buckets(bucket, daily_limit_tokens, used_today_tokens, window_day, paused_until, pause_reason, epoch, backoff_step, last_failure_kind, last_probe_at, updated_at)
			 VALUES(?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(bucket) DO UPDATE SET
			   paused_until = excluded.paused_until,
			   pause_reason = excluded.pause_reason,
			   epoch = excluded.epoch,
			   backoff_step = excluded.backoff_step,
			   last_failure_kind = excluded.last_failure_kind,
			   updated_at = excluded.updated_at`,
			b, lim, day, until, reason, effEpoch, nextStep, FailureKindRateLimit429, lastProbe, now.Unix(),
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecordProbeSuccess marks a successful provider probe / foreground recovery,
// immediately lifting any 429 backoff silence and resetting backoff_step to 0.
func (m *BudgetManager) RecordProbeSuccess(ctx context.Context) error {
	now := m.now().Unix()
	_, err := m.db.ExecContext(ctx,
		`UPDATE budget_buckets
		 SET paused_until = 0, pause_reason = '', backoff_step = 0, last_failure_kind = '', last_probe_at = ?, updated_at = ?
		 WHERE bucket IN (?, ?)`,
		now, now, BucketOrganize, BucketWork,
	)
	return err
}

// RecordProviderFailure records non-quota failures (auth_invalid 401/403 or
// provider_outage 5xx/network) for diagnostics WITHOUT entering 429 quota silence.
func (m *BudgetManager) RecordProviderFailure(ctx context.Context, kind, reason string) error {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != FailureKindAuthInvalid && kind != FailureKindProviderOutage {
		kind = FailureKindProviderOutage
	}
	now := m.now()
	day := now.UTC().Format("2006-01-02")
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	effEpoch, err := checkBrainEpochFenceTx(ctx, tx, m.epoch)
	if err != nil {
		return err
	}
	for _, b := range []string{BucketOrganize, BucketWork} {
		lim := m.limits[b]
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO budget_buckets(bucket, daily_limit_tokens, used_today_tokens, window_day, paused_until, pause_reason, epoch, last_failure_kind, updated_at)
			 VALUES(?, ?, 0, ?, 0, ?, ?, ?, ?)
			 ON CONFLICT(bucket) DO UPDATE SET
			   pause_reason = CASE WHEN budget_buckets.paused_until > ? THEN budget_buckets.pause_reason ELSE excluded.pause_reason END,
			   epoch = excluded.epoch,
			   last_failure_kind = excluded.last_failure_kind,
			   updated_at = excluded.updated_at`,
			b, lim, day, strings.TrimSpace(reason), effEpoch, kind, now.Unix(), now.Unix(),
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (m *BudgetManager) Status(ctx context.Context, bucket string) (BucketStatus, error) {
	now := m.now()
	today := now.UTC().Format("2006-01-02")
	st := BucketStatus{
		Bucket:           bucket,
		DailyLimitTokens: m.limits[bucket],
		WindowDay:        today,
	}
	var dbLimit, used, pausedUntil, lastProbe, epoch int64
	var backoffStep int
	var winDay, reason, failKind string
	err := m.db.QueryRowContext(ctx,
		`SELECT daily_limit_tokens, used_today_tokens, window_day, paused_until, pause_reason, backoff_step, last_failure_kind, last_probe_at, epoch
		 FROM budget_buckets WHERE bucket = ?`, bucket,
	).Scan(&dbLimit, &used, &winDay, &pausedUntil, &reason, &backoffStep, &failKind, &lastProbe, &epoch)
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
	st.BackoffStep = backoffStep
	st.LastFailureKind = failKind
	st.LastProbeAt = lastProbe
	st.Epoch = epoch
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
