// SPDX-License-Identifier: AGPL-3.0-or-later

// Package innerlife implements interpretable, event-driven functional emotional
// state with bounded scalar values and natural exponential decay.
// Ethical & safety boundary: functional emotions ONLY shape tone warmth and
// conversational pacing — they NEVER enter task correctness checks, security
// gates, or decision hard constraints, and can be toggled off at any time.
package innerlife

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"time"
)

const (
	EmotionExcitement = "excitement"
	EmotionConcern    = "concern"
	EmotionAmusement  = "amusement"
	EmotionPride      = "pride"

	defaultHalfLifeHours = 48.0
)

// EmotionLevel represents one interpretable, decayed scalar emotion state.
type EmotionLevel struct {
	Emotion     string  `json:"emotion"`
	Level       float64 `json:"level"`
	LastTrigger string  `json:"last_trigger,omitempty"`
	Enabled     bool    `json:"enabled"`
	UpdatedAt   int64   `json:"updated_at"`
}

// Store persists functional emotions in SQLite innerlife_state.
type Store struct {
	db            *sql.DB
	now           func() time.Time
	halfLifeHours float64
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now, halfLifeHours: defaultHalfLifeHours}
}

// ApplyImpulse adds a bounded event-driven impulse to an emotion (clamped to [0, 1]).
func (s *Store) ApplyImpulse(ctx context.Context, emotion string, delta float64, trigger string) (EmotionLevel, error) {
	emotion = strings.ToLower(strings.TrimSpace(emotion))
	cur, err := s.Get(ctx, emotion)
	if err != nil {
		return EmotionLevel{}, err
	}
	next := cur.Level + delta
	if next < 0 {
		next = 0
	} else if next > 1 {
		next = 1
	}
	now := s.now().Unix()
	enabledInt := 1
	if !cur.Enabled {
		enabledInt = 0
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO innerlife_state(emotion, level, last_trigger, enabled, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(emotion) DO UPDATE SET level=excluded.level, last_trigger=excluded.last_trigger, updated_at=excluded.updated_at`,
		emotion, next, strings.TrimSpace(trigger), enabledInt, now,
	)
	if err != nil {
		return EmotionLevel{}, err
	}
	return EmotionLevel{Emotion: emotion, Level: next, LastTrigger: strings.TrimSpace(trigger), Enabled: cur.Enabled, UpdatedAt: now}, nil
}

// Get returns the current time-decayed level for one emotion.
func (s *Store) Get(ctx context.Context, emotion string) (EmotionLevel, error) {
	emotion = strings.ToLower(strings.TrimSpace(emotion))
	var rawLevel float64
	var trigger string
	var enabled int
	var updatedAt int64
	err := s.db.QueryRowContext(ctx,
		`SELECT level, last_trigger, enabled, updated_at FROM innerlife_state WHERE emotion = ?`, emotion,
	).Scan(&rawLevel, &trigger, &enabled, &updatedAt)
	if err == sql.ErrNoRows {
		return EmotionLevel{Emotion: emotion, Level: 0, Enabled: true}, nil
	}
	if err != nil {
		return EmotionLevel{}, err
	}
	decayed := s.decay(rawLevel, updatedAt)
	return EmotionLevel{
		Emotion:     emotion,
		Level:       decayed,
		LastTrigger: trigger,
		Enabled:     enabled != 0,
		UpdatedAt:   updatedAt,
	}, nil
}

// SetEnabled toggles functional emotional expression on or off globally.
func (s *Store) SetEnabled(ctx context.Context, enabled bool) error {
	val := 0
	if enabled {
		val = 1
	}
	now := s.now().Unix()
	for _, em := range []string{EmotionExcitement, EmotionConcern, EmotionAmusement, EmotionPride} {
		if _, err := s.db.ExecContext(ctx,
			`INSERT INTO innerlife_state(emotion, level, last_trigger, enabled, updated_at) VALUES(?, 0, '', ?, ?)
			 ON CONFLICT(emotion) DO UPDATE SET enabled=excluded.enabled, updated_at=excluded.updated_at`,
			em, val, now,
		); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot returns all four decayed emotion states for transparent UI display.
func (s *Store) Snapshot(ctx context.Context) ([]EmotionLevel, error) {
	emotions := []string{EmotionExcitement, EmotionConcern, EmotionAmusement, EmotionPride}
	out := make([]EmotionLevel, 0, len(emotions))
	for _, em := range emotions {
		lv, err := s.Get(ctx, em)
		if err != nil {
			return nil, err
		}
		out = append(out, lv)
	}
	return out, nil
}

func (s *Store) decay(level float64, updatedAt int64) float64 {
	if level <= 0 || updatedAt <= 0 {
		return 0
	}
	elapsedHours := s.now().Sub(time.Unix(updatedAt, 0)).Hours()
	if elapsedHours <= 0 {
		return level
	}
	factor := math.Pow(0.5, elapsedHours/s.halfLifeHours)
	v := level * factor
	if v < 0.01 {
		return 0
	}
	return v
}
