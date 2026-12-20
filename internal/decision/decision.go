// SPDX-License-Identifier: AGPL-3.0-or-later

// Package decision implements the v0.2.0 Anti-Hijacking Decision Engine:
// deterministic Go hard constraints (Ruin Avoidance, Anti-Cold-Pruning social
// capital protection, Serendipity Option Value), bounded preference weight
// learning guarded against tainted sessions, explainable recommendations,
// Anti-Accept-Machine autonomy routing, and Cross-Model Devil's Advocate.
package decision

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrTaintedWeightMutation is returned when a tainted session attempts to alter
// user preference weights (anti-cognitive-hijacking invariant).
var ErrTaintedWeightMutation = errors.New("decision: tainted session cannot modify user preference weights")

// Candidate represents one proposed option evaluated by the decision engine.
type Candidate struct {
	ID                             string  `json:"id"`
	Title                          string  `json:"title"`
	Efficiency                     float64 `json:"efficiency"`              // 0..1
	EnergyFriction                 float64 `json:"energy_friction"`         // 0..1 (higher = more exhausting)
	CampaignProgress               float64 `json:"campaign_progress"`       // 0..1
	SocialCapitalImpact            float64 `json:"social_capital_impact"`   // -1..+1
	AsymmetricOptionValue          float64 `json:"asymmetric_option_value"` // 0..1
	CappedDownside                 bool    `json:"capped_downside"`
	RuinRisk                       bool    `json:"ruin_risk"`
	BreaksCommitmentOrRelationship bool    `json:"breaks_commitment_or_relationship"`
	FailureMode                    string  `json:"failure_mode"`
}

// Weights holds the five bounded preference dimensions learned from user outcomes.
type Weights struct {
	Efficiency       float64 `json:"efficiency"`
	EnergyFriction   float64 `json:"energy_friction"`
	CampaignProgress float64 `json:"campaign_progress"`
	SocialCapital    float64 `json:"social_capital"`
	OptionValue      float64 `json:"option_value"`
}

// DefaultWeights returns balanced, human-first starting weights.
func DefaultWeights() Weights {
	return Weights{
		Efficiency:       0.25,
		EnergyFriction:   0.15,
		CampaignProgress: 0.25,
		SocialCapital:    0.30,
		OptionValue:      0.20,
	}
}

// Evaluation is the explainable verdict for one candidate.
type Evaluation struct {
	Candidate      Candidate `json:"candidate"`
	Vetoed         bool      `json:"vetoed"`
	VetoReason     string    `json:"veto_reason,omitempty"`
	Score          float64   `json:"score"`
	WhyRecommended string    `json:"why_recommended"`
	FailureMode    string    `json:"failure_mode"`
}

// Engine combines Go deterministic hard constraints with learned weights.
type Engine struct {
	db  *sql.DB
	now func() time.Time
}

func NewEngine(db *sql.DB) *Engine {
	return &Engine{db: db, now: time.Now}
}

type weightQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadWeightsQ(ctx context.Context, q weightQuerier) Weights {
	w := DefaultWeights()
	if q == nil {
		return w
	}
	rows, err := q.QueryContext(ctx, `SELECT dimension, weight FROM decision_weights`)
	if err != nil {
		return w
	}
	defer rows.Close()
	for rows.Next() {
		var dim string
		var val float64
		if rows.Scan(&dim, &val) == nil {
			switch dim {
			case "efficiency":
				w.Efficiency = val
			case "energy_friction":
				w.EnergyFriction = val
			case "campaign_progress":
				w.CampaignProgress = val
			case "social_capital":
				w.SocialCapital = val
			case "option_value":
				w.OptionValue = val
			}
		}
	}
	// Hard floors so cold-pruning can never emerge through drift.
	if w.SocialCapital < 0.25 {
		w.SocialCapital = 0.25
	}
	if w.OptionValue < 0.15 {
		w.OptionValue = 0.15
	}
	return w
}

func (e *Engine) LoadWeights(ctx context.Context) Weights {
	if e == nil || e.db == nil {
		return DefaultWeights()
	}
	return loadWeightsQ(ctx, e.db)
}

// LearnFromOutcome performs a bounded weight update after a real user choice.
// Tainted sessions are HARD-BLOCKED from mutating weights.
func (e *Engine) LearnFromOutcome(ctx context.Context, chosen, rejected Candidate, tainted bool) error {
	if tainted {
		return ErrTaintedWeightMutation
	}
	if e == nil || e.db == nil {
		return nil
	}
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	w := loadWeightsQ(ctx, tx)
	const lr = 0.03
	clamp := func(v, minV, maxV float64) float64 {
		if v < minV {
			return minV
		}
		if v > maxV {
			return maxV
		}
		return v
	}
	w.Efficiency = clamp(w.Efficiency+lr*(chosen.Efficiency-rejected.Efficiency), 0.10, 0.50)
	// EnergyFriction is subtracted in Rank, so choosing the lower-friction
	// option (rejected.EnergyFriction > chosen.EnergyFriction) raises the
	// sensitivity weight for energy cost.
	w.EnergyFriction = clamp(w.EnergyFriction+lr*(rejected.EnergyFriction-chosen.EnergyFriction), 0.05, 0.45)
	w.CampaignProgress = clamp(w.CampaignProgress+lr*(chosen.CampaignProgress-rejected.CampaignProgress), 0.10, 0.50)
	w.SocialCapital = clamp(w.SocialCapital+lr*(chosen.SocialCapitalImpact-rejected.SocialCapitalImpact), 0.25, 0.60)
	w.OptionValue = clamp(w.OptionValue+lr*(chosen.AsymmetricOptionValue-rejected.AsymmetricOptionValue), 0.15, 0.50)

	now := e.now().Unix()
	pairs := map[string]float64{
		"efficiency":        w.Efficiency,
		"energy_friction":   w.EnergyFriction,
		"campaign_progress": w.CampaignProgress,
		"social_capital":    w.SocialCapital,
		"option_value":      w.OptionValue,
	}
	for dim, val := range pairs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO decision_weights(dimension, weight, samples, updated_at) VALUES(?, ?, 1, ?)
			 ON CONFLICT(dimension) DO UPDATE SET weight=excluded.weight, samples=samples+1, updated_at=excluded.updated_at`,
			dim, val, now,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Rank evaluates candidates with deterministic Go hard constraints FIRST
// (Ruin Avoidance, Anti-Cold-Pruning + user-confirmed Protected Relationships),
// then scores surviving options using DefaultWeights during cold-start (<20
// labeled decisions per v0.2.0 review) or bounded learned weights once calibrated.
func (e *Engine) Rank(ctx context.Context, candidates []Candidate) []Evaluation {
	w, samples, learnedActive := e.LoadEffectiveWeights(ctx)
	protected, _ := e.ListConfirmedProtectedRelationships(ctx)
	out := make([]Evaluation, 0, len(candidates))
	for _, c := range candidates {
		ev := Evaluation{
			Candidate:   c,
			FailureMode: strings.TrimSpace(c.FailureMode),
		}
		if ev.FailureMode == "" {
			ev.FailureMode = "当外部前置条件或个人精力预期发生突变时，该方案收益可能低于预期。"
		}

		// Hard Constraint 1: Ruin Avoidance (anti-Wade veto).
		if c.RuinRisk {
			ev.Vetoed = true
			ev.VetoReason = "ruin_avoidance: 存在不可逆崩盘、重大违约或严重透支健康风险，已被 Go 内核一票否决"
			out = append(out, ev)
			continue
		}
		// Hard Constraint 2: Anti-Cold-Pruning social capital, promise floor & user-confirmed protected people.
		if c.BreaksCommitmentOrRelationship || c.SocialCapitalImpact < -0.5 {
			ev.Vetoed = true
			ev.VetoReason = "anti_cold_pruning: 禁止以短期效率为由擅自推脱已许诺事项或损害关键人情信任"
			out = append(out, ev)
			continue
		}
		if c.SocialCapitalImpact < 0 {
			if person := matchProtectedPerson(c.Title, protected); person != "" {
				ev.Vetoed = true
				ev.VetoReason = fmt.Sprintf("anti_cold_pruning: 命中用户确认的重要关系清单「%s」，禁止以短期效率牺牲该关系", person)
				out = append(out, ev)
				continue
			}
		}

		// Score surviving candidates with protected serendipity option value bonus.
		serendipityBonus := 0.0
		if c.CappedDownside && c.AsymmetricOptionValue >= 0.5 {
			serendipityBonus = 0.12
		}
		score := w.Efficiency*c.Efficiency -
			w.EnergyFriction*c.EnergyFriction +
			w.CampaignProgress*c.CampaignProgress +
			w.SocialCapital*c.SocialCapitalImpact +
			w.OptionValue*c.AsymmetricOptionValue +
			serendipityBonus

		ev.Score = score
		modeTag := "已校准权重"
		if !learnedActive {
			modeTag = fmt.Sprintf("冷启动默认基线(%d/%d样本)", samples, MinSamplesForLearnedWeights)
		}
		ev.WhyRecommended = fmt.Sprintf(
			"综合得分 %.2f [%s]（推进=%.2f，人情/信任=%.2f，非对称期权=%.2f，精力摩擦=%.2f）",
			score, modeTag, c.CampaignProgress, c.SocialCapitalImpact, c.AsymmetricOptionValue, c.EnergyFriction,
		)
		out = append(out, ev)
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Vetoed != out[j].Vetoed {
			return !out[i].Vetoed
		}
		return out[i].Score > out[j].Score
	})
	return out
}
