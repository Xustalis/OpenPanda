// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cognition maintains the transparent Cognitive Twin model:
// energy rhythm curves, domain familiarity map, and stated-vs-revealed
// preference tensions, persisted in SQLite cognitive_twin.
package cognition

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

const (
	AspectEnergy      = "energy_rhythm"
	AspectFamiliarity = "domain_familiarity"
	AspectTension     = "preference_tension"
)

// EnergyRhythm records peak focus and quiet/fatigue hours (0-23).
type EnergyRhythm struct {
	PeakHours    []int `json:"peak_hours"`
	FatigueHours []int `json:"fatigue_hours"`
	QuietStart   int   `json:"quiet_start"`
	QuietEnd     int   `json:"quiet_end"`
}

// FamiliarityEntry tracks how familiar the user is with a given domain (0..1).
type FamiliarityEntry struct {
	Domain    string  `json:"domain"`
	Score     float64 `json:"score"`
	Samples   int     `json:"samples"`
	UpdatedAt int64   `json:"updated_at"`
}

// PreferenceTension records a gentle observation where stated goals diverge from revealed behavior.
type PreferenceTension struct {
	Key          string `json:"key"`
	Stated       string `json:"stated"`
	Revealed     string `json:"revealed"`
	Observations int    `json:"observations"`
	UpdatedAt    int64  `json:"updated_at"`
}

// TwinSnapshot is the transparent user-inspectable view of the Cognitive Twin.
type TwinSnapshot struct {
	Energy      EnergyRhythm        `json:"energy"`
	Familiarity []FamiliarityEntry  `json:"familiarity"`
	Tensions    []PreferenceTension `json:"tensions"`
}

// TwinStore persists Cognitive Twin state in SQLite with full transparency and reset support.
type TwinStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewTwinStore(db *sql.DB) *TwinStore {
	return &TwinStore{db: db, now: time.Now}
}

func (s *TwinStore) SetEnergyRhythm(ctx context.Context, r EnergyRhythm) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.upsert(ctx, AspectEnergy, "default", string(b), 0.8)
}

func (s *TwinStore) GetEnergyRhythm(ctx context.Context) (EnergyRhythm, error) {
	def := EnergyRhythm{PeakHours: []int{9, 10, 11, 14, 15}, FatigueHours: []int{13, 22, 23}, QuietStart: 23, QuietEnd: 8}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cognitive_twin WHERE aspect = ? AND key = 'default'`, AspectEnergy).Scan(&raw)
	if err == sql.ErrNoRows {
		return def, nil
	}
	if err != nil {
		return def, err
	}
	if err := json.Unmarshal([]byte(raw), &def); err != nil {
		return def, err
	}
	return def, nil
}

func (s *TwinStore) SetDomainFamiliarity(ctx context.Context, domain string, score float64, samples int) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if score < 0 {
		score = 0
	} else if score > 1 {
		score = 1
	}
	entry := FamiliarityEntry{Domain: domain, Score: score, Samples: samples, UpdatedAt: s.now().Unix()}
	b, _ := json.Marshal(entry)
	return s.upsert(ctx, AspectFamiliarity, domain, string(b), score)
}

func (s *TwinStore) GetDomainFamiliarity(ctx context.Context, domain string) (float64, bool, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cognitive_twin WHERE aspect = ? AND key = ?`, AspectFamiliarity, domain).Scan(&raw)
	if err == sql.ErrNoRows {
		return 0.5, false, nil
	}
	if err != nil {
		return 0.5, false, err
	}
	var e FamiliarityEntry
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return 0.5, false, err
	}
	return e.Score, true, nil
}

func (s *TwinStore) RecordPreferenceTension(ctx context.Context, key, stated, revealed string) error {
	key = strings.TrimSpace(key)
	obs := 1
	var existingRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cognitive_twin WHERE aspect = ? AND key = ?`, AspectTension, key).Scan(&existingRaw); err == nil {
		var prev PreferenceTension
		if json.Unmarshal([]byte(existingRaw), &prev) == nil {
			obs = prev.Observations + 1
		}
	}
	t := PreferenceTension{Key: key, Stated: stated, Revealed: revealed, Observations: obs, UpdatedAt: s.now().Unix()}
	b, _ := json.Marshal(t)
	return s.upsert(ctx, AspectTension, key, string(b), 0.7)
}

func (s *TwinStore) Snapshot(ctx context.Context) (TwinSnapshot, error) {
	energy, err := s.GetEnergyRhythm(ctx)
	if err != nil {
		return TwinSnapshot{}, err
	}
	snap := TwinSnapshot{Energy: energy}
	rows, err := s.db.QueryContext(ctx, `SELECT aspect, value_json FROM cognitive_twin ORDER BY updated_at DESC`)
	if err != nil {
		return TwinSnapshot{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var aspect, raw string
		if err := rows.Scan(&aspect, &raw); err != nil {
			return TwinSnapshot{}, err
		}
		switch aspect {
		case AspectFamiliarity:
			var e FamiliarityEntry
			if json.Unmarshal([]byte(raw), &e) == nil {
				snap.Familiarity = append(snap.Familiarity, e)
			}
		case AspectTension:
			var t PreferenceTension
			if json.Unmarshal([]byte(raw), &t) == nil {
				snap.Tensions = append(snap.Tensions, t)
			}
		}
	}
	return snap, rows.Err()
}

// Reset clears all learned Cognitive Twin rows upon explicit user request.
func (s *TwinStore) Reset(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM cognitive_twin`)
	return err
}

func (s *TwinStore) upsert(ctx context.Context, aspect, key, valueJSON string, conf float64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO cognitive_twin(aspect, key, value_json, confidence, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(aspect, key) DO UPDATE SET value_json=excluded.value_json, confidence=excluded.confidence, updated_at=excluded.updated_at`,
		aspect, key, valueJSON, conf, s.now().Unix(),
	)
	return err
}
