// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"time"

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
	ExpiresAt      int64  `json:"expires_at"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`
}

// LoopStore manages proactive cards, Speculative Workspace GC, and the
// Interruption Policy (global pause + bounded implicit feedback + 1-line NL correction).
type LoopStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewLoopStore(db *sql.DB) *LoopStore {
	return &LoopStore{db: db, now: time.Now}
}

func (s *LoopStore) CreateCard(ctx context.Context, c ProactiveCard) (ProactiveCard, error) {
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

	_, err := s.db.ExecContext(ctx,
		`INSERT INTO proactive_cards(card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, expires_at, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.CardID, c.Kind, c.Title, c.Summary, c.ArtifactPath, c.HandOffSpaceID, c.WhyJSON, c.Status, c.ExpiresAt, c.CreatedAt, c.UpdatedAt,
	)
	return c, err
}

func (s *LoopStore) ListPendingCards(ctx context.Context, limit int) ([]ProactiveCard, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, expires_at, created_at, updated_at
		 FROM proactive_cards WHERE status = 'pending' ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProactiveCard
	for rows.Next() {
		var c ProactiveCard
		if err := rows.Scan(&c.CardID, &c.Kind, &c.Title, &c.Summary, &c.ArtifactPath, &c.HandOffSpaceID, &c.WhyJSON, &c.Status, &c.ExpiresAt, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCard fetches a single proactive card by ID.
func (s *LoopStore) GetCard(ctx context.Context, cardID string) (ProactiveCard, error) {
	var c ProactiveCard
	err := s.db.QueryRowContext(ctx,
		`SELECT card_id, kind, title, summary, artifact_path, handoff_space_id, why_json, status, expires_at, created_at, updated_at
		 FROM proactive_cards WHERE card_id = ?`, strings.TrimSpace(cardID),
	).Scan(&c.CardID, &c.Kind, &c.Title, &c.Summary, &c.ArtifactPath, &c.HandOffSpaceID, &c.WhyJSON, &c.Status, &c.ExpiresAt, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

// ResolveCard marks a card accepted or dismissed and feeds bounded implicit
// feedback into proactive_policy (asymmetric red line: never raises ActionClass Grant).
func (s *LoopStore) ResolveCard(ctx context.Context, cardID, status string) error {
	if status != "accepted" && status != "dismissed" {
		status = "dismissed"
	}
	now := s.now().Unix()
	var kind string
	_ = s.db.QueryRowContext(ctx, `SELECT kind FROM proactive_cards WHERE card_id = ?`, cardID).Scan(&kind)
	if _, err := s.db.ExecContext(ctx, `UPDATE proactive_cards SET status = ?, updated_at = ? WHERE card_id = ?`, status, now, cardID); err != nil {
		return err
	}
	if kind != "" {
		delta := -0.08
		if status == "accepted" {
			delta = 0.05
		}
		_ = s.RecordImplicitFeedback(ctx, "kind:"+kind, "kind", delta)
	}
	return nil
}

// GCExpired archives expired speculative cards and removes their temporary
// artifact files/directories when present (7-day TTL Speculative Workspace GC).
func (s *LoopStore) GCExpired(ctx context.Context) (int, error) {
	now := s.now().Unix()
	rows, err := s.db.QueryContext(ctx,
		`SELECT card_id, artifact_path FROM proactive_cards WHERE status = 'pending' AND expires_at > 0 AND expires_at <= ?`, now)
	if err != nil {
		return 0, err
	}
	type item struct{ id, path string }
	var expired []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.path); err == nil {
			expired = append(expired, it)
		}
	}
	_ = rows.Close()

	for _, it := range expired {
		_, _ = s.db.ExecContext(ctx, `UPDATE proactive_cards SET status = 'expired', updated_at = ? WHERE card_id = ?`, now, it.id)
		if strings.TrimSpace(it.path) != "" {
			_ = os.RemoveAll(it.path)
		}
	}
	return len(expired), nil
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
	}
	if err := s.RecordImplicitFeedback(ctx, key, dim, -0.25); err != nil {
		return "", err
	}
	return "已记住你的偏好并下调对应场景的主动打扰频率（" + key + "）。", nil
}
