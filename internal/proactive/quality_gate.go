// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	ideaThresholdPolicyKey = "collider.expression_threshold"
	defaultIdeaThreshold   = 0.85
	maxIdeaThreshold       = 0.96
	qualityFloorRate       = 0.40 // <40% for 2 consecutive weeks raises expression threshold
)

// IdeaSample represents one rated weekly sample from pushed Collider/thought ideas.
type IdeaSample struct {
	SampleID      string `json:"sample_id"`
	WeekKey       string `json:"week_key"` // ISO week e.g. "2026-W50"
	CardID        string `json:"card_id"`
	NoveltyRating int    `json:"novelty_rating"` // 1..5 cross-domain novelty
	Valuable      bool   `json:"valuable"`
	RatedAt       int64  `json:"rated_at"`
}

// QualityGateReport summarizes the weekly idea quality audit.
// Crucial constraint: ONLY raises the expression/push threshold; NEVER
// modifies Collider inputs, UNRESOLVED.md, Grant permissions, or raises frequency.
type QualityGateReport struct {
	CurrentWeek       string  `json:"current_week"`
	PreviousWeek      string  `json:"previous_week"`
	CurrentSamples    int     `json:"current_samples"`
	CurrentValueRate  float64 `json:"current_value_rate"`
	PreviousSamples   int     `json:"previous_samples"`
	PreviousValueRate float64 `json:"previous_value_rate"`
	ThresholdRaised   bool    `json:"threshold_raised"`
	ExpressionBar     float64 `json:"expression_bar"`
	WeeklyNotice      string  `json:"weekly_notice,omitempty"`
}

// IdeaQualityGate implements the explicit minimal quality gate:
// weekly 10-sample audit -> if 2 consecutive weeks fall below 40% valuable,
// automatically raise the expression threshold and notify the user in weekly review.
type IdeaQualityGate struct {
	db  *sql.DB
	now func() time.Time
}

func NewIdeaQualityGate(db *sql.DB) *IdeaQualityGate {
	return &IdeaQualityGate{db: db, now: time.Now}
}

// CurrentExpressionThreshold reads the active push threshold (default 0.85).
func (g *IdeaQualityGate) CurrentExpressionThreshold(ctx context.Context) float64 {
	var w float64
	err := g.db.QueryRowContext(ctx, `SELECT weight FROM proactive_policy WHERE policy_key = ?`, ideaThresholdPolicyKey).Scan(&w)
	if err != nil || w < defaultIdeaThreshold || w > maxIdeaThreshold {
		return defaultIdeaThreshold
	}
	return w
}

// RecordRating logs one user rating ("valuable" + optional 1..5 cross-domain novelty).
func (g *IdeaQualityGate) RecordRating(ctx context.Context, weekKey, cardID string, noveltyRating int, valuable bool) (IdeaSample, error) {
	if strings.TrimSpace(weekKey) == "" {
		y, w := g.now().UTC().ISOWeek()
		weekKey = fmt.Sprintf("%04d-W%02d", y, w)
	}
	if noveltyRating < 0 {
		noveltyRating = 0
	} else if noveltyRating > 5 {
		noveltyRating = 5
	}
	valInt := 0
	if valuable {
		valInt = 1
	}
	s := IdeaSample{
		SampleID:      "iq-" + uuid.NewString(),
		WeekKey:       strings.TrimSpace(weekKey),
		CardID:        strings.TrimSpace(cardID),
		NoveltyRating: noveltyRating,
		Valuable:      valuable,
		RatedAt:       g.now().Unix(),
	}
	_, err := g.db.ExecContext(ctx,
		`INSERT INTO idea_quality_samples(sample_id, week_key, card_id, novelty_rating, valuable, rated_at)
		 VALUES(?, ?, ?, ?, ?, ?)`,
		s.SampleID, s.WeekKey, s.CardID, s.NoveltyRating, valInt, s.RatedAt,
	)
	return s, err
}

// EvaluateAndAdjustThreshold evaluates two consecutive weeks; if both have
// valuable rate < 40%, raises ONLY the expression threshold (+0.04, capped at 0.96).
func (g *IdeaQualityGate) EvaluateAndAdjustThreshold(ctx context.Context, currentWeek, prevWeek string) (QualityGateReport, error) {
	curTotal, curVal, err := g.weekStats(ctx, currentWeek)
	if err != nil {
		return QualityGateReport{}, err
	}
	prevTotal, prevVal, err := g.weekStats(ctx, prevWeek)
	if err != nil {
		return QualityGateReport{}, err
	}
	curRate := 0.0
	if curTotal > 0 {
		curRate = float64(curVal) / float64(curTotal)
	}
	prevRate := 0.0
	if prevTotal > 0 {
		prevRate = float64(prevVal) / float64(prevTotal)
	}

	bar := g.CurrentExpressionThreshold(ctx)
	rep := QualityGateReport{
		CurrentWeek:       currentWeek,
		PreviousWeek:      prevWeek,
		CurrentSamples:    curTotal,
		CurrentValueRate:  curRate,
		PreviousSamples:   prevTotal,
		PreviousValueRate: prevRate,
		ExpressionBar:     bar,
	}

	if curTotal > 0 && prevTotal > 0 && curRate < qualityFloorRate && prevRate < qualityFloorRate {
		nextBar := bar + 0.04
		if nextBar > maxIdeaThreshold {
			nextBar = maxIdeaThreshold
		}
		if nextBar > bar {
			if _, err := g.db.ExecContext(ctx,
				`INSERT INTO proactive_policy(policy_key, dimension, value_json, weight, sample_count, paused, updated_at)
				 VALUES(?, 'idea_quality_gate', '{}', ?, ?, 0, ?)
				 ON CONFLICT(policy_key) DO UPDATE SET weight=excluded.weight, sample_count=sample_count+1, updated_at=excluded.updated_at`,
				ideaThresholdPolicyKey, nextBar, curTotal+prevTotal, g.now().Unix(),
			); err != nil {
				return QualityGateReport{}, err
			}
			rep.ThresholdRaised = true
			rep.ExpressionBar = nextBar
			rep.WeeklyNotice = fmt.Sprintf("连续两周想法抽检有价值率低于 40%%（上周 %.0f%%、本周 %.0f%%），已自动将推送表达门槛从 %.2f 调高至 %.2f（不影响碰撞机思考内容与频率上限）。",
				prevRate*100, curRate*100, bar, nextBar)
		}
	}
	return rep, nil
}

func (g *IdeaQualityGate) weekStats(ctx context.Context, weekKey string) (total, valuable int, err error) {
	err = g.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(valuable), 0) FROM idea_quality_samples WHERE week_key = ?`,
		strings.TrimSpace(weekKey),
	).Scan(&total, &valuable)
	return total, valuable, err
}
