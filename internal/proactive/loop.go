// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/google/uuid"
)

const DefaultSpeculativeTTL = 7 * 24 * time.Hour

// ProactiveCard represents one speculative work draft, hand-off, or suggestion
// surfaced through the unified Interruption Policy.
type ProactiveCard struct {
	CardID         string `json:"card_id"`
	Kind           string `json:"kind"` // "speculative_draft" | "handoff" | "schedule_nudge" | "collider"
	Title          string `json:"title"`
	Summary        string `json:"summary"`
	ArtifactPath   string `json:"artifact_path,omitempty"`
	HandOffSpaceID string `json:"handoff_space_id,omitempty"`
	WhyJSON        string `json:"why_json,omitempty"`
	Status         string `json:"status"` // "pending" | "accepted" | "dismissed" | "expired"
	SnoozedUntil   int64  `json:"snoozed_until,omitempty"`
	ExpiresAt      int64  `json:"expires_at"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
}

// LoopStore manages proactive cards, Speculative Workspace GC, and the
// Interruption Policy (global pause + bounded implicit feedback + 1-line NL correction).
type LoopStore struct {
	db       *sql.DB
	gate     *TempoGate
	specRoot string
	now      func() time.Time
}

func NewLoopStore(db *sql.DB) *LoopStore {
	return &LoopStore{db: db, now: time.Now}
}

// WithSpeculativeRoot confines GCExpired removals strictly inside root.
func (s *LoopStore) WithSpeculativeRoot(root string) *LoopStore {
	s.specRoot = strings.TrimSpace(root)
	return s
}

// WithTempoGate attaches a background tempo gate to the loop store.
func (s *LoopStore) WithTempoGate(g *TempoGate) *LoopStore {
	s.gate = g
	return s
}

// RunTick invokes fn behind the loop's TempoGate when one is configured.
func (s *LoopStore) RunTick(purpose string, fn func() error) error {
	if s.gate != nil {
		return s.gate.Wrap(purpose, fn)
	}
	if fn == nil {
		return nil
	}
	return fn()
}

func (s *LoopStore) CreateCard(ctx context.Context, c ProactiveCard) (ProactiveCard, error) {
	return s.createCard(ctx, s.db, c)
}

func (s *LoopStore) createCard(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, c ProactiveCard) (ProactiveCard, error) {
	now := s.now()
	if c.CardID == "" {
		c.CardID = "card-" + uuid.NewString()
	}
	if c.Status == "" {
		c.Status = "pending"
	}
	if c.WhyJSON == "" {
		c.WhyJSON = "{}"
	}
	if c.ExpiresAt == 0 {
		c.ExpiresAt = now.Add(DefaultSpeculativeTTL).Unix()
	}
	c.CreatedAt = now.Unix()
	c.UpdatedAt = now.Unix()

	_, err := db.ExecContext(ctx,
		`INSERT INTO proactive_cards(card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, expires_at, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.CardID, c.Kind, c.Title, c.Summary, c.ArtifactPath, c.HandOffSpaceID, c.WhyJSON, c.Status, c.ExpiresAt, c.CreatedAt, c.UpdatedAt,
	)
	return c, err
}

var (
	// ErrCardNotFound is returned when resolving a proactive card ID that does not exist.
	ErrCardNotFound = errors.New("proactive/loop: card not found")
	// ErrCardAlreadyResolved is returned when resolving a card that is no longer pending.
	ErrCardAlreadyResolved = errors.New("proactive/loop: card already resolved")
)

// cardPolicyKey resolves the proactive policy bucket key for a card, preferring
// origin_trigger_kind from why_json routed through discoveryPolicyKind so
// feedback adjusts the exact policy bucket that discovery reads.
func cardPolicyKey(kind, whyJSON string) string {
	policyKey := "kind:" + kind
	if strings.TrimSpace(whyJSON) != "" {
		var meta struct {
			OriginTriggerKind string `json:"origin_trigger_kind"`
		}
		if json.Unmarshal([]byte(whyJSON), &meta) == nil && strings.TrimSpace(meta.OriginTriggerKind) != "" {
			policyKey = "kind:" + discoveryPolicyKind(TriggerKind(strings.TrimSpace(meta.OriginTriggerKind)))
		}
	}
	return policyKey
}

func scanProactiveCards(rows *sql.Rows) ([]ProactiveCard, error) {
	defer rows.Close()
	var out []ProactiveCard
	for rows.Next() {
		var c ProactiveCard
		if err := rows.Scan(&c.CardID, &c.Kind, &c.Title, &c.Summary, &c.ArtifactPath, &c.HandOffSpaceID, &c.WhyJSON, &c.Status, &c.SnoozedUntil, &c.ExpiresAt, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *LoopStore) ListPendingCards(ctx context.Context, limit int) ([]ProactiveCard, error) {
	if limit <= 0 {
		limit = 20
	}
	now := s.now().Unix()
	rows, err := s.db.QueryContext(ctx,
		`SELECT card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, snoozed_until, expires_at, created_at, updated_at
		 FROM proactive_cards WHERE status = 'pending' AND (snoozed_until = 0 OR snoozed_until <= ?) ORDER BY created_at DESC LIMIT ?`, now, limit)
	if err != nil {
		return nil, err
	}
	return scanProactiveCards(rows)
}

// ListAllPendingCards returns pending cards regardless of snooze window,
// used for deduplication so snoozed cards are not recreated by background sweeps.
func (s *LoopStore) ListAllPendingCards(ctx context.Context, limit int) ([]ProactiveCard, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, snoozed_until, expires_at, created_at, updated_at
		 FROM proactive_cards WHERE status = 'pending' ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanProactiveCards(rows)
}

// SnoozeCard defers a pending proactive card until untilUnix without applying
// any negative policy weight penalty. If the card would expire before waking,
// expires_at is extended past the snooze window.
func (s *LoopStore) SnoozeCard(ctx context.Context, cardID string, untilUnix int64) error {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return ErrCardNotFound
	}
	now := s.now().Unix()
	if untilUnix <= now {
		untilUnix = now + 3600
	}
	newExpiry := untilUnix + int64(24*time.Hour/time.Second)
	res, err := s.db.ExecContext(ctx,
		`UPDATE proactive_cards
		 SET snoozed_until = ?, updated_at = ?,
		     expires_at = CASE WHEN expires_at > 0 AND expires_at < ? THEN ? ELSE expires_at END
		 WHERE card_id = ? AND status = 'pending'`,
		untilUnix, now, newExpiry, newExpiry, cardID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var st string
		if qerr := s.db.QueryRowContext(ctx, `SELECT status FROM proactive_cards WHERE card_id = ?`, cardID).Scan(&st); qerr != nil {
			return ErrCardNotFound
		}
		return ErrCardAlreadyResolved
	}
	return nil
}

// ListResolvedCards returns recently accepted or dismissed proactive cards so
// the console's Decided section reflects real history after reload.
func (s *LoopStore) ListResolvedCards(ctx context.Context, limit int) ([]ProactiveCard, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, snoozed_until, expires_at, created_at, updated_at
		 FROM proactive_cards WHERE status IN ('accepted', 'dismissed') ORDER BY updated_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanProactiveCards(rows)
}

// GetCard fetches a single proactive card by ID.
func (s *LoopStore) GetCard(ctx context.Context, cardID string) (ProactiveCard, error) {
	var c ProactiveCard
	err := s.db.QueryRowContext(ctx,
		`SELECT card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, snoozed_until, expires_at, created_at, updated_at
		 FROM proactive_cards WHERE card_id = ?`, strings.TrimSpace(cardID),
	).Scan(&c.CardID, &c.Kind, &c.Title, &c.Summary, &c.ArtifactPath, &c.HandOffSpaceID, &c.WhyJSON, &c.Status, &c.SnoozedUntil, &c.ExpiresAt, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

// ResolveCard marks a pending card accepted or dismissed idempotently and feeds
// bounded implicit feedback into proactive_policy (asymmetric red line: never
// raises ActionClass Grant).
func (s *LoopStore) ResolveCard(ctx context.Context, cardID, status string) error {
	return s.resolveWithDelivery(ctx, cardID, status, nil)
}

// resolveWithDelivery commits the decision only after publishing a staged
// result. The callback must only perform a short local rename, never call
// back into SQLite or run network I/O while the write lock is held.
func (s *LoopStore) resolveWithDelivery(ctx context.Context, cardID, status string, publish func() error) error {
	cardID = strings.TrimSpace(cardID)
	if status != "accepted" && status != "dismissed" {
		status = "dismissed"
	}
	now := s.now().Unix()
	var kind, whyJSON, currentStatus string
	if err := s.db.QueryRowContext(ctx, `SELECT kind, why_json, status FROM proactive_cards WHERE card_id = ?`, cardID).Scan(&kind, &whyJSON, &currentStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCardNotFound
		}
		return err
	}
	if currentStatus != "pending" {
		return ErrCardAlreadyResolved
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE proactive_cards SET status = ?, updated_at = ? WHERE card_id = ? AND status = 'pending'`, status, now, cardID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrCardAlreadyResolved
	}
	if status == "accepted" && publish != nil {
		if err := publish(); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if status == "accepted" && kind == "emergent_discovery" && strings.TrimSpace(whyJSON) != "" {
		s.materializeProposedIntent(ctx, whyJSON)
	}
	if kind != "" {
		policyKey := cardPolicyKey(kind, whyJSON)
		delta := -0.08
		if status == "accepted" {
			delta = 0.05
		}
		if err := s.RecordImplicitFeedback(ctx, policyKey, "kind", delta); err != nil {
			slog.Default().Warn("proactive: record card implicit feedback", "card_id", cardID, "err", err)
		}
		action := eval.ActionDismissed
		if status == "accepted" {
			action = eval.ActionAdopted
		}
		s.appendFeedbackEvent(ctx, cardID, eval.SourceCardResolve, action, 0)
	}
	// The episodic write is best-effort, like the implicit feedback above: the
	// card is already resolved, and a title that carries a secret must not make
	// the resolution look failed.
	if err := s.RecordCardOutcome(ctx, memory.NewLongTermStore(s.db), cardID, status); err != nil {
		slog.Default().Warn("proactive: record card outcome", "card_id", cardID, "err", err)
	}
	return nil
}

// materializeProposedIntent promotes an emergent_discovery proposal card into
// an active Intent only after explicit user acceptance.
func (s *LoopStore) materializeProposedIntent(ctx context.Context, whyJSON string) {
	var payload struct {
		ProposedTitle    string   `json:"proposed_title"`
		ProposedHorizon  string   `json:"proposed_horizon"`
		ProposedNorth    string   `json:"proposed_north_star"`
		ProposedPatterns []string `json:"proposed_patterns"`
		Confidence       float64  `json:"confidence"`
	}
	if json.Unmarshal([]byte(whyJSON), &payload) != nil {
		return
	}
	title := strings.TrimSpace(payload.ProposedTitle)
	if title == "" {
		return
	}
	store := intent.NewStore(s.db)
	if existing, err := store.List(ctx, intent.StatusActive, 50); err == nil {
		for _, it := range existing {
			if strings.EqualFold(strings.TrimSpace(it.Title), title) {
				return
			}
		}
	}
	horizon := strings.TrimSpace(payload.ProposedHorizon)
	if horizon == "" {
		horizon = "quarter"
	}
	if _, err := store.Create(ctx, intent.Intent{
		Kind:                intent.KindConcern,
		Origin:              intent.OriginEmergent,
		Horizon:             horizon,
		Title:               title,
		NorthStarMD:         strings.TrimSpace(payload.ProposedNorth),
		OpportunityPatterns: payload.ProposedPatterns,
		Salience:            payload.Confidence,
		Status:              intent.StatusActive,
	}); err != nil {
		slog.Default().Warn("proactive: materialize proposed intent", "title", title, "err", err)
	}
}

// RecordCardOutcome writes what the user did with a card into the episodic
// log as a self observation. accepted and edited carry user_acted=true: that
// is the evidence the consolidator needs before experience from unattended
// work may be considered for the curated tier. dismissed carries false.
func (s *LoopStore) RecordCardOutcome(ctx context.Context, lt *memory.LongTermStore, cardID, outcome string) error {
	outcome = strings.ToLower(strings.TrimSpace(outcome))
	acted := false
	switch outcome {
	case "accepted", "edited":
		acted = true
	case "dismissed":
	default:
		return fmt.Errorf("proactive: unknown card outcome %q", outcome)
	}
	card, err := s.GetCard(ctx, cardID)
	if err != nil {
		return err
	}
	text := strings.TrimSpace(card.Title)
	if summary := strings.TrimSpace(card.Summary); summary != "" {
		text += "：" + summary
	}
	if text == "" {
		text = card.Kind
	}
	_, err = lt.AppendEventWithOrigin(ctx, memory.EventInput{
		Kind: "work.card_outcome", Scope: "user", Subject: "self",
		ProvenanceTier: "agent_observed", Origin: memory.OriginAgent, Session: memory.SessionBackground,
		Payload: map[string]any{"text": text, "user_acted": acted, "outcome": outcome, "card_id": card.CardID},
	})
	return err
}

func isConfinedSpeculativeSubdir(target, root string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(root) == "" {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(filepath.Clean(root))
	if err != nil {
		return false
	}
	realTarget, err := filepath.EvalSymlinks(filepath.Clean(target))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(realRoot, realTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// GCExpired archives expired speculative cards and removes their temporary
// artifact directories when confined under the configured speculative root.
func (s *LoopStore) GCExpired(ctx context.Context) (int, error) {
	now := s.now().Unix()
	rows, err := s.db.QueryContext(ctx,
		`SELECT card_id, kind, why_json, artifact_path FROM proactive_cards WHERE status = 'pending' AND expires_at > 0 AND expires_at <= ?`, now)
	if err != nil {
		return 0, err
	}
	type item struct{ id, kind, why, path string }
	var expired []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.kind, &it.why, &it.path); err == nil {
			expired = append(expired, it)
		}
	}
	_ = rows.Close()

	paused, perr := s.IsGlobalPaused(ctx)
	count := 0
	for _, it := range expired {
		res, err := s.db.ExecContext(ctx, `UPDATE proactive_cards SET status = 'expired', updated_at = ? WHERE card_id = ? AND status = 'pending' AND expires_at > 0 AND expires_at <= ?`, now, it.id, now)
		if err != nil {
			slog.Default().Warn("proactive: expire card", "card_id", it.id, "err", err)
			continue
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			continue
		}
		count++
		// Ignored-until-expiry carries a very gentle negative decay so noisy
		// triggers slowly quiet down without treating silence as hard rejection.
		// Never mutate policy weights while proactive actions are paused.
		if it.kind != "" && perr == nil && !paused {
			policyKey := cardPolicyKey(it.kind, it.why)
			_ = s.RecordImplicitFeedback(ctx, policyKey, "kind", -0.02)
		}
		if strings.TrimSpace(it.path) != "" && isConfinedSpeculativeSubdir(it.path, s.specRoot) {
			if err := os.RemoveAll(it.path); err != nil {
				slog.Default().Warn("proactive: remove expired draft", "card_id", it.id, "path", it.path, "err", err)
			}
		}
	}
	return count, nil
}

// SetGlobalPaused toggles the one-click "Pause all proactive actions" switch.
func (s *LoopStore) SetGlobalPaused(ctx context.Context, paused bool) error {
	p := 0
	if paused {
		p = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO proactive_policy(policy_key, dimension, value_json, weight, sample_count, paused, updated_at)
		 VALUES('global.pause', 'global', '{}', 0.5, 1, ?, ?)
		 ON CONFLICT(policy_key) DO UPDATE SET paused=excluded.paused, updated_at=excluded.updated_at`,
		p, s.now().Unix(),
	)
	return err
}

func (s *LoopStore) IsGlobalPaused(ctx context.Context) (bool, error) {
	var p int
	err := s.db.QueryRowContext(ctx, `SELECT paused FROM proactive_policy WHERE policy_key = 'global.pause'`).Scan(&p)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return p != 0, err
}

// appendFeedbackEvent records one proactive_feedback_events row beside the
// implicit feedback the loop already writes. It is best-effort, like the
// implicit feedback itself: the policy weight is the behaviour this path
// exists for, and a per-event write must never make a resolved card look
// failed. proactive_policy keeps aggregated weights only, so without this row
// no adoption rate over a time window can be derived. The row carries an
// opaque card id and numbers only — never draft or user text.
func (s *LoopStore) appendFeedbackEvent(ctx context.Context, cardID, source, action string, editDistance float64) {
	if s == nil || s.db == nil {
		return
	}
	if _, err := eval.NewAdoptionStore(s.db).Record(ctx, cardID, source, action, editDistance); err != nil {
		slog.Default().Warn("proactive: append feedback event", "card_id", cardID, "action", action, "err", err)
	}
}

// RecordImplicitFeedback updates a bounded presentation/frequency weight in [0.1, 0.9].
// Asymmetric red line: implicit feedback can only tune restraint/presentation,
// NEVER create or widen an ActionClass Grant.
func (s *LoopStore) RecordImplicitFeedback(ctx context.Context, key, dimension string, delta float64) error {
	var weight float64 = 0.5
	var samples int
	_ = s.db.QueryRowContext(ctx, `SELECT weight, sample_count FROM proactive_policy WHERE policy_key = ?`, key).Scan(&weight, &samples)
	next := weight + delta
	if next < 0.1 {
		next = 0.1
	} else if next > 0.9 {
		next = 0.9
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO proactive_policy(policy_key, dimension, value_json, weight, sample_count, paused, updated_at)
		 VALUES(?, ?, '{}', ?, ?, 0, ?)
		 ON CONFLICT(policy_key) DO UPDATE SET weight=excluded.weight, sample_count=excluded.sample_count, updated_at=excluded.updated_at`,
		key, dimension, next, samples+1, s.now().Unix(),
	)
	return err
}

// PolicySuppressThreshold is the PolicyWeight floor below which a proactive
// kind is suppressed (e.g. after repeated user dismissals or an NL correction).
const PolicySuppressThreshold = 0.25

// PolicyWeight returns the current bounded weight in [0.1, 0.9] for a policy key
// (defaulting to 0.5 when no samples exist yet).
func (s *LoopStore) PolicyWeight(ctx context.Context, key string) float64 {
	if s == nil || s.db == nil {
		return 0.5
	}
	var w float64 = 0.5
	_ = s.db.QueryRowContext(ctx, `SELECT weight FROM proactive_policy WHERE policy_key = ?`, strings.TrimSpace(key)).Scan(&w)
	return w
}

// PolicySuppressed reports whether a policy key's learned weight sits below
// the suppression floor.
func (s *LoopStore) PolicySuppressed(ctx context.Context, key string) bool {
	return s.PolicyWeight(ctx, key) < PolicySuppressThreshold
}

// SourceAllowed reports whether a sensory source (imap_readonly, workspace_watch,
// web_watch, rss_macro...) may still drive proactive work.
func (s *LoopStore) SourceAllowed(ctx context.Context, source string) bool {
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		return true
	}
	// The privacy page's per-source/global egress pause is the same switch the
	// sensory loop must honour; without this check pausing IMAP in the UI only
	// stopped future model calls, not the polling itself.
	if s.db != nil && security.NewEgressPolicy(s.db, nil).PausedForSource(ctx, source) {
		return false
	}
	return !s.PolicySuppressed(ctx, "source:"+source)
}

// DraftAlignmentHint renders the learned draft-alignment weight as a short
// instruction for the draft writer; the neutral weight produces no hint.
func (s *LoopStore) DraftAlignmentHint(ctx context.Context) string {
	w := s.PolicyWeight(ctx, "style:draft_alignment")
	switch {
	case w <= 0.45:
		return "The user has recently rewritten drafts heavily: stay minimal, follow the user's own wording and structure, and avoid adding style or extra sections."
	case w >= 0.55:
		return "The user usually adopts drafts nearly verbatim: keep the current structure and expression conventions."
	default:
		return ""
	}
}

func (s *LoopStore) inWorkdayDaytime() bool {
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	if wd := now.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return false
	}
	h := now.Hour()
	return h >= 9 && h < 18
}

// KindAllowed reports whether implicit user feedback still permits surfacing
// proactive output of the given kind. Natural-language corrections land in
// the same table: nl.restraint suppresses everything, timing:workday_daytime
// suppresses during weekday daytime, and source:imap_readonly suppresses
// mail-sourced work.
func (s *LoopStore) KindAllowed(ctx context.Context, kind string) bool {
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return true
	}
	if s.PolicySuppressed(ctx, "nl.restraint") {
		return false
	}
	if s.inWorkdayDaytime() && s.PolicySuppressed(ctx, "timing:workday_daytime") {
		return false
	}
	lower := strings.ToLower(kind)
	if (strings.Contains(lower, "mail") || strings.Contains(lower, "email")) && !s.SourceAllowed(ctx, "imap_readonly") {
		return false
	}
	return s.PolicyWeight(ctx, "kind:"+kind) >= PolicySuppressThreshold
}

// AdjustedConfidenceThreshold modulates a base confidence threshold using the
// learned PolicyWeight for kind. At the neutral default (0.5) it returns base
// unchanged; dismissals raise the bar aggressively while acceptances lower it
// conservatively. Missed-opportunity feedback (perception:<kind>) lifts
// sensitivity by lowering the bar.
func (s *LoopStore) AdjustedConfidenceThreshold(ctx context.Context, kind string, base float64) float64 {
	kind = strings.TrimSpace(kind)
	w := s.PolicyWeight(ctx, "kind:"+kind)
	threshold := base
	if w < 0.5 {
		threshold = base + (0.5-w)*0.4
		if threshold > 0.98 {
			threshold = 0.98
		}
	} else if w > 0.5 {
		threshold = base - (w-0.5)*0.15
		if threshold < 0.55 {
			threshold = 0.55
		}
	}
	if pw := s.PolicyWeight(ctx, "perception:"+kind); pw > 0.5 {
		threshold -= (pw - 0.5) * 0.4
		if threshold < 0.4 {
			threshold = 0.4
		}
	}
	return threshold
}

// AdjustedCooldown scales a base cooldown duration by learned PolicyWeight for
// kind: dismissed kinds back off up to 2.6x while accepted kinds gently tighten
// down to 0.75x.
func (s *LoopStore) AdjustedCooldown(ctx context.Context, kind string, base time.Duration) time.Duration {
	if base <= 0 {
		return base
	}
	w := s.PolicyWeight(ctx, "kind:"+strings.TrimSpace(kind))
	mult := 1.0
	if w < 0.5 {
		mult = 1.0 + (0.5-w)*4.0
	} else if w > 0.5 {
		mult = 1.0 - (w-0.5)*0.625
		if mult < 0.75 {
			mult = 0.75
		}
	}
	return time.Duration(float64(base) * mult)
}

// DraftEditOutcome summarizes the implicit learning derived from comparing an
// original speculative draft against the user's edited version.
type DraftEditOutcome struct {
	CardID          string  `json:"card_id"`
	EditRatio       float64 `json:"edit_ratio"` // 0.0 (verbatim) .. 1.0 (completely rewritten)
	Classification  string  `json:"classification"`
	EpisodeRecorded bool    `json:"episode_recorded"`
}

// RecordDraftEditFeedback implements implicit-first learning from real draft
// edits (diffing original speculative prose vs. user-edited text).
// Asymmetric red line: ONLY adjusts presentation/restraint weights and logs an
// L1 memory calibration episode; NEVER widens or creates any ActionClass Grant.
func (s *LoopStore) RecordDraftEditFeedback(ctx context.Context, cardID, originalText, editedText string) (DraftEditOutcome, error) {
	ratio := computeTextEditRatio(originalText, editedText)
	out := DraftEditOutcome{
		CardID:    strings.TrimSpace(cardID),
		EditRatio: ratio,
	}

	var kind, title string
	_ = s.db.QueryRowContext(ctx, `SELECT kind, title FROM proactive_cards WHERE card_id = ?`, out.CardID).Scan(&kind, &title)
	if kind == "" {
		kind = "speculative_draft"
	}

	switch {
	case ratio < 0.15:
		out.Classification = "adopted_verbatim"
		if err := s.RecordImplicitFeedback(ctx, "kind:"+kind, "kind", 0.06); err != nil {
			slog.Default().Warn("proactive: record draft edit feedback", "card_id", out.CardID, "err", err)
		}
		if err := s.RecordImplicitFeedback(ctx, "style:draft_alignment", "style", 0.05); err != nil {
			slog.Default().Warn("proactive: record draft style feedback", "card_id", out.CardID, "err", err)
		}
	case ratio <= 0.55:
		out.Classification = "moderately_edited"
		if err := s.RecordImplicitFeedback(ctx, "kind:"+kind, "kind", 0.02); err != nil {
			slog.Default().Warn("proactive: record draft edit feedback", "card_id", out.CardID, "err", err)
		}
		if err := s.RecordImplicitFeedback(ctx, "style:draft_alignment", "style", -0.02); err != nil {
			slog.Default().Warn("proactive: record draft style feedback", "card_id", out.CardID, "err", err)
		}
	default:
		out.Classification = "heavily_rewritten"
		if err := s.RecordImplicitFeedback(ctx, "kind:"+kind, "kind", -0.07); err != nil {
			slog.Default().Warn("proactive: record draft edit feedback", "card_id", out.CardID, "err", err)
		}
		if err := s.RecordImplicitFeedback(ctx, "style:draft_alignment", "style", -0.08); err != nil {
			slog.Default().Warn("proactive: record draft style feedback", "card_id", out.CardID, "err", err)
		}
	}

	// The policy weights above stay exactly as they were; this row is the
	// per-event record that makes an adoption rate over a window derivable.
	action := eval.ActionAdopted
	if out.Classification != "adopted_verbatim" {
		action = eval.ActionEdited
	}
	s.appendFeedbackEvent(ctx, out.CardID, eval.SourceDraftEdit, action, ratio)

	// Record an L1 calibration episode when the user made meaningful edits,
	// strictly dropping S0 secrets in either title or edited text.
	if ratio >= 0.15 &&
		security.ClassifySensitivity(title) != security.SensitivityS0 &&
		security.ClassifySensitivity(editedText) != security.SensitivityS0 {
		lt := memory.NewLongTermStore(s.db)
		summary := fmt.Sprintf("[隐式草稿改写学习] 卡片「%s」用户改写幅度 %.0f%%（%s）。偏好校准摘录：%s",
			strings.TrimSpace(title), ratio*100, out.Classification, truncateUTF8(strings.TrimSpace(editedText), 240))
		if _, err := lt.RecordEpisode(ctx, memory.Episode{
			Granularity: "capture",
			Valence:     -ratio,
			Summary:     summary,
		}); err == nil {
			out.EpisodeRecorded = true
		} else {
			slog.Default().Warn("proactive: record draft edit episode", "card_id", out.CardID, "err", err)
		}
		// An edit is the user acting on the draft: the same evidence an
		// accepted card leaves.
		if err := s.RecordCardOutcome(ctx, lt, out.CardID, "edited"); err != nil {
			slog.Default().Warn("proactive: record draft edit card outcome", "card_id", out.CardID, "err", err)
		}
	}
	return out, nil
}

// RecordMissedOpportunity captures a missed proactive cue (漏报检测) — e.g. when
// the user had to manually handle or remind OpenPanda about an event or deadline
// that passive sensing failed to surface in time.
// Asymmetric red line: gently lifts perception sensitivity in proactive_policy
// ONLY; NEVER modifies ActionClass Grants.
func (s *LoopStore) RecordMissedOpportunity(ctx context.Context, topic, kind string) error {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return nil
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" {
		kind = "general"
	}
	if err := s.RecordImplicitFeedback(ctx, "perception:"+kind, "perception", 0.06); err != nil {
		return err
	}
	// A missed opportunity is a perception failure, not a decision about a
	// card: it is recorded, and the adoption rate leaves it out of its
	// denominator.
	s.appendFeedbackEvent(ctx, "", eval.SourceMissedOpportunity, eval.ActionMissed, 0)
	if security.ClassifySensitivity(topic) != security.SensitivityS0 {
		lt := memory.NewLongTermStore(s.db)
		if _, err := lt.RecordEpisode(ctx, memory.Episode{
			Granularity: "capture",
			Valence:     -0.4,
			Summary:     fmt.Sprintf("[漏报信号校准:%s] 主动感知未能提前捕捉：%s", kind, truncateUTF8(topic, 220)),
		}); err != nil {
			slog.Default().Warn("proactive: record missed opportunity episode", "kind", kind, "err", err)
		}
	}
	return nil
}

// computeTextEditRatio computes a fast, Unicode/CJK-safe multiset rune-bigram
// Dice distance in [0.0, 1.0].
func computeTextEditRatio(a, b string) float64 {
	na := strings.Join(strings.Fields(strings.TrimSpace(a)), " ")
	nb := strings.Join(strings.Fields(strings.TrimSpace(b)), " ")
	if na == nb {
		return 0.0
	}
	if na == "" || nb == "" {
		return 1.0
	}
	ga := runeBigramCounts([]rune(na))
	gb := runeBigramCounts([]rune(nb))
	totalA, totalB, shared := 0, 0, 0
	for k, ca := range ga {
		totalA += ca
		if cb, ok := gb[k]; ok {
			if ca < cb {
				shared += ca
			} else {
				shared += cb
			}
		}
	}
	for _, cb := range gb {
		totalB += cb
	}
	if totalA+totalB == 0 {
		return 0.0
	}
	sim := (2.0 * float64(shared)) / float64(totalA+totalB)
	dist := 1.0 - sim
	if dist < 0 {
		return 0
	}
	if dist > 1 {
		return 1
	}
	return dist
}

func runeBigramCounts(r []rune) map[string]int {
	m := make(map[string]int)
	if len(r) == 1 {
		m[string(r)] = 1
		return m
	}
	for i := 0; i+1 < len(r); i++ {
		m[string(r[i:i+2])]++
	}
	return m
}

// ApplyNLCorrection parses a low-friction 1-line user correction (e.g.
// "工作日白天别提邮件" or "暂停主动提醒") into a durable proactive_policy rule.
func (s *LoopStore) ApplyNLCorrection(ctx context.Context, text string) (string, error) {
	low := strings.ToLower(strings.TrimSpace(text))
	if strings.Contains(low, "暂停") || strings.Contains(low, "pause all") {
		if err := s.SetGlobalPaused(ctx, true); err != nil {
			return "", err
		}
		return "已开启全局暂停主动行为，随时可一键恢复。", nil
	}
	if strings.Contains(low, "恢复") || strings.Contains(low, "resume") {
		if err := s.SetGlobalPaused(ctx, false); err != nil {
			return "", err
		}
		return "已恢复主动整理与预制干活。", nil
	}
	dim := "topic"
	key := "nl.restraint"
	if strings.Contains(low, "邮件") || strings.Contains(low, "mail") || strings.Contains(low, "email") {
		dim = "source"
		key = "source:imap_readonly"
	} else if strings.Contains(low, "白天") || strings.Contains(low, "工作日") || strings.Contains(low, "workday") {
		dim = "timing"
		key = "timing:workday_daytime"
	} else if !isExplicitRestraintCue(low) {
		return "未识别要调整的具体对象，请说明想减少哪一类主动提醒（如“邮件”“工作日白天”或“少提醒我一点”）。", nil
	}
	if err := s.RecordImplicitFeedback(ctx, key, dim, -0.35); err != nil {
		return "", err
	}
	return "已记住你的偏好并下调对应场景的主动打扰频率（" + key + "）。", nil
}

func isExplicitRestraintCue(low string) bool {
	for _, cue := range []string{
		"少提醒", "别打扰", "不要打扰", "安静", "少推", "太吵", "少说", "别老",
		"less", "fewer", "quiet", "mute", "too many", "stop bothering", "dial back",
	} {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}
