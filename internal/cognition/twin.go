// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cognition maintains the transparent Cognitive Twin model:
// energy rhythm curves, domain familiarity map, and stated-vs-revealed
// preference tensions, persisted in SQLite cognitive_twin.
package cognition

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

const (
	AspectEnergy      = "energy_rhythm"
	AspectFamiliarity = "domain_familiarity"
	AspectTension     = "preference_tension"
	AspectPersonality = "personality_sliders"
)

// PersonalitySliders captures the user's "关于你 & 我们" three-in-one personality
// calibration sliders (each bounded 0..100, neutral default 50).
type PersonalitySliders struct {
	Directness      int `json:"directness"`       // 0=tactful .. 100=razor-direct
	Warmth          int `json:"warmth"`           // 0=cool/detached .. 100=warm/companionate
	Humor           int `json:"humor"`            // 0=strict/serious .. 100=playful/witty
	TasteStrictness int `json:"taste_strictness"` // 0=accepting .. 100=high-bar critic
	ProactiveFreq   int `json:"proactive_freq"`   // 0=quiet/on-demand .. 100=proactive partner
}

// DefaultPersonalitySliders returns balanced neutral starting points.
func DefaultPersonalitySliders() PersonalitySliders {
	return PersonalitySliders{
		Directness:      65,
		Warmth:          55,
		Humor:           40,
		TasteStrictness: 60,
		ProactiveFreq:   50,
	}
}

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
	Personality PersonalitySliders  `json:"personality"`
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

// DefaultEnergyRhythm returns balanced default focus/quiet hours before any
// user-configured or learned rhythm is available.
func DefaultEnergyRhythm() EnergyRhythm {
	return EnergyRhythm{PeakHours: []int{9, 10, 11, 14, 15}, FatigueHours: []int{13, 22, 23}, QuietStart: 23, QuietEnd: 8}
}

func (s *TwinStore) GetEnergyRhythm(ctx context.Context) (EnergyRhythm, error) {
	def := DefaultEnergyRhythm()
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cognitive_twin WHERE aspect = ? AND key = 'default'`, AspectEnergy).Scan(&raw)
	if err == sql.ErrNoRows {
		if learned, ok, derr := s.DeriveEnergyRhythm(ctx); derr == nil && ok {
			return learned, nil
		}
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

// BumpDomainFamiliarity updates a domain's familiarity score smoothly using a
// bounded running average so repeated interaction gently calibrates autonomy routing.
func (s *TwinStore) BumpDomainFamiliarity(ctx context.Context, domain string, observed float64) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return nil
	}
	if observed < 0 {
		observed = 0
	} else if observed > 1 {
		observed = 1
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cognitive_twin WHERE aspect = ? AND key = ?`, AspectFamiliarity, domain).Scan(&raw)
	if err == sql.ErrNoRows {
		return s.SetDomainFamiliarity(ctx, domain, observed, 1)
	}
	if err != nil {
		return err
	}
	var prev FamiliarityEntry
	if json.Unmarshal([]byte(raw), &prev) != nil {
		return s.SetDomainFamiliarity(ctx, domain, observed, 1)
	}
	samples := prev.Samples + 1
	weight := 0.25
	if samples <= 2 {
		weight = 0.5
	}
	next := prev.Score*(1-weight) + observed*weight
	return s.SetDomainFamiliarity(ctx, domain, next, samples)
}

func clampSlider(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// GetPersonalitySliders returns the persisted personality calibration sliders,
// falling back to balanced defaults when unset.
func (s *TwinStore) GetPersonalitySliders(ctx context.Context) (PersonalitySliders, error) {
	def := DefaultPersonalitySliders()
	if s == nil || s.db == nil {
		return def, nil
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cognitive_twin WHERE aspect = ? AND key = 'default'`, AspectPersonality).Scan(&raw)
	if err == sql.ErrNoRows {
		return def, nil
	}
	if err != nil {
		return def, err
	}
	if err := json.Unmarshal([]byte(raw), &def); err != nil {
		return DefaultPersonalitySliders(), err
	}
	def.Directness = clampSlider(def.Directness)
	def.Warmth = clampSlider(def.Warmth)
	def.Humor = clampSlider(def.Humor)
	def.TasteStrictness = clampSlider(def.TasteStrictness)
	def.ProactiveFreq = clampSlider(def.ProactiveFreq)
	return def, nil
}

// SetPersonalitySliders persists user-tuned personality sliders (0..100).
func (s *TwinStore) SetPersonalitySliders(ctx context.Context, p PersonalitySliders) (PersonalitySliders, error) {
	p.Directness = clampSlider(p.Directness)
	p.Warmth = clampSlider(p.Warmth)
	p.Humor = clampSlider(p.Humor)
	p.TasteStrictness = clampSlider(p.TasteStrictness)
	p.ProactiveFreq = clampSlider(p.ProactiveFreq)
	b, err := json.Marshal(p)
	if err != nil {
		return p, err
	}
	if err := s.upsert(ctx, AspectPersonality, "default", string(b), 1.0); err != nil {
		return p, err
	}
	return p, nil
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

// ResolvePreferenceTension dismisses or clears a resolved stated-vs-revealed
// tension so it stops appearing in future cognitive twin prompts and UI lists.
func (s *TwinStore) ResolvePreferenceTension(ctx context.Context, key string) error {
	if s == nil || s.db == nil {
		return nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM cognitive_twin WHERE aspect = ? AND key = ?`, AspectTension, key)
	return err
}

// DeriveEnergyRhythm learns peak and fatigue hours from real owner turn
// timestamps once at least 20 interactive turns exist, falling back cleanly to
// the configured or default rhythm on cold start.
func (s *TwinStore) DeriveEnergyRhythm(ctx context.Context) (EnergyRhythm, bool, error) {
	if s == nil || s.db == nil {
		return DefaultEnergyRhythm(), false, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT created_at FROM memory_events WHERE kind = 'conversation.turn' AND deleted_at = 0 ORDER BY created_at DESC LIMIT 500`)
	if err != nil {
		return DefaultEnergyRhythm(), false, err
	}
	defer rows.Close()
	var counts [24]int
	total := 0
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return DefaultEnergyRhythm(), false, err
		}
		if ts > 0 {
			h := time.Unix(ts, 0).Local().Hour()
			counts[h]++
			total++
		}
	}
	if err := rows.Err(); err != nil {
		return DefaultEnergyRhythm(), false, err
	}
	if total < 20 {
		return DefaultEnergyRhythm(), false, nil
	}
	type hourBucket struct{ h, c int }
	buckets := make([]hourBucket, 0, 24)
	for h := 0; h < 24; h++ {
		if counts[h] > 0 {
			buckets = append(buckets, hourBucket{h: h, c: counts[h]})
		}
	}
	sort.Slice(buckets, func(i, j int) bool {
		if buckets[i].c != buckets[j].c {
			return buckets[i].c > buckets[j].c
		}
		return buckets[i].h < buckets[j].h
	})
	peak := make([]int, 0, 4)
	for i := 0; i < len(buckets) && i < 4; i++ {
		peak = append(peak, buckets[i].h)
	}
	sort.Ints(peak)
	peakSet := make(map[int]bool, len(peak))
	for _, h := range peak {
		peakSet[h] = true
	}
	rhythm := DefaultEnergyRhythm()
	rhythm.PeakHours = peak
	fatigue := make([]int, 0, len(rhythm.FatigueHours))
	for _, h := range rhythm.FatigueHours {
		if !peakSet[h] {
			fatigue = append(fatigue, h)
		}
	}
	rhythm.FatigueHours = fatigue
	// QuietStart/QuietEnd keep the user's default quiet window as a conservative
	// baseline even if some learned peak hours fall inside it.
	return rhythm, true, nil
}

func (s *TwinStore) Snapshot(ctx context.Context) (TwinSnapshot, error) {
	energy, err := s.GetEnergyRhythm(ctx)
	if err != nil {
		return TwinSnapshot{}, err
	}
	personality, err := s.GetPersonalitySliders(ctx)
	if err != nil {
		return TwinSnapshot{}, err
	}
	snap := TwinSnapshot{Energy: energy, Personality: personality}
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
