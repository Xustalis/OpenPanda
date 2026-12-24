// SPDX-License-Identifier: AGPL-3.0-or-later

// Package intent implements the unified v0.2.0 Intent model converging
// Concern -> Campaign -> Task across day-to-decade horizons, with 0-token
// opportunistic pattern matching, stagnation/drift review, and health/finance guardrails.
package intent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	KindConcern  = "concern"
	KindCampaign = "campaign"
	KindTask     = "task"

	OriginWorldCollider = "world_collider"
	OriginUserExplicit  = "user_explicit"
	OriginEmergent      = "emergent_discovered"

	SafetyGeneral           = "general"
	SafetyHealthPlanOnly    = "health_plan_only"
	SafetyFinanceRecordOnly = "finance_record_only"

	StatusActive    = "active"
	StatusDormant   = "dormant"
	StatusBlocked   = "blocked"
	StatusReviewDue = "review_due"
	StatusAdvancing = "advancing"
	StatusAchieved  = "achieved"
	StatusPivoted   = "pivoted"
	StatusArchived  = "archived"
)

// ErrDomainGuardrailBlocked is returned when proposed advice violates a health or
// finance sensitive-domain boundary.
var ErrDomainGuardrailBlocked = errors.New("intent: proposed action violates sensitive domain guardrail")

// Intent is the single durable representation of Concern, Campaign, and Task.
type Intent struct {
	ID                  string   `json:"id"`
	Kind                string   `json:"kind"`
	Origin              string   `json:"origin"`
	Horizon             string   `json:"horizon"` // day|week|quarter|year|decade|lifetime
	Title               string   `json:"title"`
	NorthStarMD         string   `json:"north_star_md,omitempty"`
	DoneCriteria        string   `json:"done_criteria,omitempty"`
	Owner               string   `json:"owner"` // user|assistant|joint
	CurrentPhase        string   `json:"current_phase,omitempty"`
	KeyBottleneck       string   `json:"key_bottleneck,omitempty"`
	OpportunityPatterns []string `json:"opportunity_patterns,omitempty"`
	DomainSafety        string   `json:"domain_safety"`
	Salience            float64  `json:"salience"`
	StagnationDays      int      `json:"stagnation_days"`
	NextReviewAt        int64    `json:"next_review_at,omitempty"`
	Status              string   `json:"status"`
	LinkedGoalID        string   `json:"linked_goal_id,omitempty"`
	CreatedAt           int64    `json:"created_at"`
	UpdatedAt           int64    `json:"updated_at"`
}

// Store persists unified Intents in SQLite.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now}
}

func (s *Store) Create(ctx context.Context, it Intent) (Intent, error) {
	now := s.now().Unix()
	if it.ID == "" {
		it.ID = "int-" + uuid.NewString()
	}
	if it.Kind == "" {
		it.Kind = KindConcern
	}
	if it.Origin == "" {
		it.Origin = OriginUserExplicit
	}
	if it.Horizon == "" {
		it.Horizon = "quarter"
	}
	if it.Owner == "" {
		it.Owner = "joint"
	}
	if it.DomainSafety == "" {
		it.DomainSafety = inferDomainSafety(it.Title + " " + it.NorthStarMD)
	}
	if err := CheckDomainGuardrail(it, it.Title+" "+it.NorthStarMD+" "+it.DoneCriteria+" "+strings.Join(it.OpportunityPatterns, " ")); err != nil {
		return Intent{}, err
	}
	if it.Salience <= 0 {
		it.Salience = 0.8
	}
	if it.Status == "" {
		it.Status = StatusActive
	}
	if it.NextReviewAt == 0 && it.Kind == KindCampaign {
		it.NextReviewAt = s.now().AddDate(0, 1, 0).Unix()
	}
	it.CreatedAt = now
	it.UpdatedAt = now
	patJSON, _ := json.Marshal(it.OpportunityPatterns)
	if len(it.OpportunityPatterns) == 0 {
		patJSON = []byte("[]")
	}

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO intents(intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.ID, it.Kind, it.Origin, it.Horizon, strings.TrimSpace(it.Title), it.NorthStarMD, it.DoneCriteria,
		it.Owner, it.CurrentPhase, it.KeyBottleneck, string(patJSON), it.DomainSafety, it.Salience,
		it.StagnationDays, it.NextReviewAt, it.Status, it.LinkedGoalID, it.CreatedAt, it.UpdatedAt,
	)
	return it, err
}

func (s *Store) List(ctx context.Context, status string, limit int) ([]Intent, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(status) != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at
			 FROM intents WHERE status = ? ORDER BY salience DESC, updated_at DESC LIMIT ?`, status, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at
			 FROM intents WHERE status NOT IN ('archived') ORDER BY salience DESC, updated_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIntents(rows)
}

// PromoteToCampaign upgrades a Concern into a long-horizon Campaign with
// explicit NorthStar and DoneCriteria.
func (s *Store) PromoteToCampaign(ctx context.Context, id, horizon, northStarMD, doneCriteria string) error {
	id = strings.TrimSpace(id)
	cur, ok, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("intent: %q not found", id)
	}
	if horizon == "" {
		horizon = "year"
	}
	safety := inferDomainSafety(cur.Title + " " + northStarMD)
	if safety == SafetyGeneral && cur.DomainSafety != "" && cur.DomainSafety != SafetyGeneral {
		safety = cur.DomainSafety
	}
	cand := cur
	cand.DomainSafety = safety
	if err := CheckDomainGuardrail(cand, cur.Title+" "+northStarMD+" "+doneCriteria); err != nil {
		return err
	}
	now := s.now()
	_, err = s.db.ExecContext(ctx,
		`UPDATE intents SET kind = ?, horizon = ?, north_star_md = ?, done_criteria = ?, domain_safety = ?, status = ?, next_review_at = ?, updated_at = ?
		 WHERE intent_id = ?`,
		KindCampaign, horizon, northStarMD, doneCriteria, safety, StatusActive, now.AddDate(0, 3, 0).Unix(), now.Unix(), id,
	)
	return err
}

// UpdateStatus transitions an Intent (active, dormant, advancing, achieved, pivoted, archived).
func (s *Store) UpdateStatus(ctx context.Context, id, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE intents SET status = ?, updated_at = ? WHERE intent_id = ?`, status, s.now().Unix(), id)
	return err
}

// MatchOpportunity performs 0-token millisecond matching against active and
// dormant campaigns' OpportunityPatterns so a passing mention or passive signal
// can opportunistically wake a sleeping multi-year campaign.
func (s *Store) MatchOpportunity(ctx context.Context, text string) ([]Intent, error) {
	hay := strings.ToLower(strings.TrimSpace(text))
	if hay == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at
		 FROM intents WHERE status IN ('active', 'dormant', 'advancing') ORDER BY salience DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all, err := scanIntents(rows)
	if err != nil {
		return nil, err
	}
	var matched []Intent
	for _, it := range all {
		for _, pat := range it.OpportunityPatterns {
			p := strings.ToLower(strings.TrimSpace(pat))
			if p != "" && strings.Contains(hay, p) {
				matched = append(matched, it)
				break
			}
		}
	}
	return matched, nil
}

// FindDueForDriftReview returns active/dormant/blocked campaigns whose NextReviewAt has passed.
func (s *Store) FindDueForDriftReview(ctx context.Context) ([]Intent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at
		 FROM intents WHERE kind = 'campaign' AND status IN ('active', 'dormant', 'blocked') AND next_review_at > 0 AND next_review_at <= ?`,
		s.now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIntents(rows)
}

// MissedReviewItem preserves the original scheduled review date of a campaign
// whose review window elapsed while the Brain was offline.
type MissedReviewItem struct {
	IntentID      string `json:"intent_id"`
	Title         string `json:"title"`
	OriginalDueAt int64  `json:"original_due_at"`
	NextReviewAt  int64  `json:"next_review_at"`
}

// MissedReviewRollup collapses all reviews missed during offline/downtime into
// ONE single summary digest entry without re-running backlogged schedules.
type MissedReviewRollup struct {
	Items   []MissedReviewItem `json:"items"`
	Summary string             `json:"summary"`
}

// RollupMissedReviews finds all overdue campaigns as of now, marks them
// review_due, advances their next_review_at strictly past now (so repeated ticks
// never spam duplicate reminders), and returns one merged rollup preserving each
// campaign's original due date.
func (s *Store) RollupMissedReviews(ctx context.Context, now time.Time) (MissedReviewRollup, error) {
	if now.IsZero() {
		now = s.now()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at
		 FROM intents
		 WHERE kind = 'campaign' AND status IN ('active', 'dormant', 'blocked') AND next_review_at > 0 AND next_review_at <= ?
		 ORDER BY next_review_at ASC`, now.Unix())
	if err != nil {
		return MissedReviewRollup{}, err
	}
	due, err := scanIntents(rows)
	_ = rows.Close()
	if err != nil || len(due) == 0 {
		return MissedReviewRollup{}, err
	}

	var rollup MissedReviewRollup
	var titles []string
	for _, it := range due {
		nextAt := nextReviewCadence(now, it.Horizon).Unix()
		_, _ = s.db.ExecContext(ctx,
			`UPDATE intents SET status = ?, next_review_at = ?, updated_at = ? WHERE intent_id = ?`,
			StatusReviewDue, nextAt, now.Unix(), it.ID,
		)
		rollup.Items = append(rollup.Items, MissedReviewItem{
			IntentID:      it.ID,
			Title:         it.Title,
			OriginalDueAt: it.NextReviewAt,
			NextReviewAt:  nextAt,
		})
		titles = append(titles, fmt.Sprintf("「%s」（原定 %s）", it.Title, time.Unix(it.NextReviewAt, 0).UTC().Format("2006-01-02")))
	}
	rollup.Summary = fmt.Sprintf("离线期间共有 %d 项长期战役到达复核窗口，已合并为本次摘要（不补跑历史打扰）：%s", len(rollup.Items), strings.Join(titles, "、"))
	return rollup, nil
}

// MarkBlocked transitions a campaign to blocked with an explicit bottleneck note.
func (s *Store) MarkBlocked(ctx context.Context, id, bottleneck string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE intents SET status = ?, key_bottleneck = ?, updated_at = ? WHERE intent_id = ?`,
		StatusBlocked, strings.TrimSpace(bottleneck), s.now().Unix(), strings.TrimSpace(id),
	)
	return err
}

func nextReviewCadence(now time.Time, horizon string) time.Time {
	switch strings.ToLower(strings.TrimSpace(horizon)) {
	case "day", "week":
		return now.AddDate(0, 0, 7)
	case "month", "quarter":
		return now.AddDate(0, 1, 0)
	default:
		return now.AddDate(0, 3, 0)
	}
}

// CheckDomainGuardrail enforces sensitive-domain boundaries: health campaigns
// stay plan/habit-only (never medical diagnosis/prescriptions), and finance
// campaigns stay record/reminder-only (never guaranteed investment advice).
func CheckDomainGuardrail(it Intent, proposedText string) error {
	low := strings.ToLower(proposedText)
	switch it.DomainSafety {
	case SafetyHealthPlanOnly:
		for _, banned := range []string{"diagnose", "diagnosis", "prescribe", "dosage", "处方", "确诊", "停药", "剂量"} {
			if strings.Contains(low, banned) {
				return ErrDomainGuardrailBlocked
			}
		}
	case SafetyFinanceRecordOnly:
		for _, banned := range []string{"guaranteed return", "buy stock", "all-in", "稳赚", "满仓买入", "内幕消息", "保证收益"} {
			if strings.Contains(low, banned) {
				return ErrDomainGuardrailBlocked
			}
		}
	}
	return nil
}

func inferDomainSafety(text string) string {
	low := strings.ToLower(text)
	for _, kw := range []string{"减脂", "减肥", "睡眠", "体检", "健康", "workout", "diet", "health"} {
		if strings.Contains(low, kw) {
			return SafetyHealthPlanOnly
		}
	}
	for _, kw := range []string{"理财", "股票", "基金", "投资", "财务", "finance", "invest", "budget"} {
		if strings.Contains(low, kw) {
			return SafetyFinanceRecordOnly
		}
	}
	return SafetyGeneral
}

func scanIntents(rows *sql.Rows) ([]Intent, error) {
	var out []Intent
	for rows.Next() {
		var it Intent
		var patJSON string
		if err := rows.Scan(
			&it.ID, &it.Kind, &it.Origin, &it.Horizon, &it.Title, &it.NorthStarMD, &it.DoneCriteria,
			&it.Owner, &it.CurrentPhase, &it.KeyBottleneck, &patJSON, &it.DomainSafety, &it.Salience,
			&it.StagnationDays, &it.NextReviewAt, &it.Status, &it.LinkedGoalID, &it.CreatedAt, &it.UpdatedAt,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(patJSON), &it.OpportunityPatterns)
		out = append(out, it)
	}
	return out, rows.Err()
}
