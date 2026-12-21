// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// MinSamplesForLearnedWeights is the cold-start threshold: below 20
// deliberate labeled decisions, Rank uses DefaultWeights() and never activates
// immature learned weights.
const MinSamplesForLearnedWeights = 20

// AcceptanceSignal distinguishes deliberate human choices from rubber-stamp clicks.
type AcceptanceSignal struct {
	DwellMS   int64   `json:"dwell_ms"`
	EditRatio float64 `json:"edit_ratio"`
	Reversed  bool    `json:"reversed"`
}

// IsDeliberate returns true only when the choice was NOT later reversed and
// shows real deliberation (>=3s dwell or meaningful edit effort >=5%).
func (s AcceptanceSignal) IsDeliberate() bool {
	if s.Reversed {
		return false
	}
	return s.DwellMS >= 3000 || s.EditRatio >= 0.05
}

// ProtectedRelationship is one entry in the user-confirmed protected-people
// whitelist. LLMs may only Propose; only explicit user confirmation
// activates deterministic hard-constraint protection.
type ProtectedRelationship struct {
	PersonID  string `json:"person_id"`
	Name      string `json:"name"`
	Relation  string `json:"relation"`
	Status    string `json:"status"` // "proposed" | "confirmed" | "removed"
	Note      string `json:"note,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
}

// ReplayDecisionCase represents one historical user decision for offline calibration.
type ReplayDecisionCase struct {
	Dilemma          string      `json:"dilemma"`
	Candidates       []Candidate `json:"candidates"`
	ActualChosenID   string      `json:"actual_chosen_id"`
	PostSatisfaction float64     `json:"post_satisfaction"` // -1..+1 retrospective user rating of actual choice
}

// ReplayCalibrationReport summarizes offline replay alignment.
type ReplayCalibrationReport struct {
	TotalCases        int     `json:"total_cases"`
	AgreementCount    int     `json:"agreement_count"`
	AgreementRate     float64 `json:"agreement_rate"`
	BetterOutcomeRate float64 `json:"better_outcome_rate"` // fraction of regrettable actual choices where engine recommended a different non-vetoed option
	ColdStartActive   bool    `json:"cold_start_active"`
}

// LoadEffectiveWeights returns the active weights for scoring: during cold-start
// (< 20 deliberate labeled samples), DefaultWeights() is strictly returned.
func (e *Engine) LoadEffectiveWeights(ctx context.Context) (w Weights, samples int, learnedActive bool) {
	if e == nil || e.db == nil {
		return DefaultWeights(), 0, false
	}
	// All five preference dimensions must exist and each meet the cold-start floor.
	err := e.db.QueryRowContext(ctx,
		`SELECT CASE WHEN COUNT(*) < 5 THEN 0 ELSE COALESCE(MIN(samples), 0) END
		 FROM decision_weights
		 WHERE dimension IN ('efficiency', 'energy_friction', 'campaign_progress', 'social_capital', 'option_value')`,
	).Scan(&samples)
	if err != nil || samples < MinSamplesForLearnedWeights {
		return DefaultWeights(), samples, false
	}
	return e.LoadWeights(ctx), samples, true
}

// LearnFromDeliberateOutcome records a decision into decision_records and updates
// preference weights ONLY when the session is untainted AND the acceptance signal
// passes the deliberate-choice filter (blocking rubber-stamp clicks).
func (e *Engine) LearnFromDeliberateOutcome(
	ctx context.Context,
	dilemma, recommendedID string,
	chosen, rejected Candidate,
	sig AcceptanceSignal,
	tainted bool,
) (learned bool, err error) {
	if tainted {
		return false, ErrTaintedWeightMutation
	}
	delib := sig.IsDeliberate()
	if e != nil && e.db != nil {
		delibInt := 0
		if delib {
			delibInt = 1
		}
		revInt := 0
		if sig.Reversed {
			revInt = 1
		}
		_, _ = e.db.ExecContext(ctx,
			`INSERT INTO decision_records(decision_id, dilemma, recommended_id, chosen_id, deliberate, dwell_ms, edit_ratio, reversed, post_eval, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
			"dec-"+uuid.NewString(), strings.TrimSpace(dilemma), strings.TrimSpace(recommendedID),
			chosen.ID, delibInt, sig.DwellMS, sig.EditRatio, revInt, e.now().Unix(),
		)
	}
	if !delib {
		return false, nil
	}
	if err := e.LearnFromOutcome(ctx, chosen, rejected, false); err != nil {
		return false, err
	}
	return true, nil
}

// ProposeProtectedRelationship records an LLM/system proposal for a protected
// relationship with status="proposed". It does NOT take effect in Rank until
// the user calls ConfirmProtectedRelationship.
func (e *Engine) ProposeProtectedRelationship(ctx context.Context, name, relation, note string) (ProtectedRelationship, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ProtectedRelationship{}, fmt.Errorf("decision: protected relationship name is required")
	}
	pr := ProtectedRelationship{
		PersonID:  "rel-" + uuid.NewString(),
		Name:      name,
		Relation:  strings.TrimSpace(relation),
		Status:    "proposed",
		Note:      strings.TrimSpace(note),
		UpdatedAt: e.now().Unix(),
	}
	_, err := e.db.ExecContext(ctx,
		`INSERT INTO protected_relationships(person_id, name, relation, status, note, updated_at)
		 VALUES(?, ?, ?, 'proposed', ?, ?)`,
		pr.PersonID, pr.Name, pr.Relation, pr.Note, pr.UpdatedAt,
	)
	return pr, err
}

// ConfirmProtectedRelationship activates deterministic hard-constraint protection
// for a proposed relationship after explicit user confirmation. When personID
// is not already known, it registers a confirmed entry for that ID so the
// console's manual confirmation form works without a prior proposal.
func (e *Engine) ConfirmProtectedRelationship(ctx context.Context, personID string) error {
	personID = strings.TrimSpace(personID)
	if personID == "" {
		return fmt.Errorf("decision: protected relationship person id is required")
	}
	_, err := e.db.ExecContext(ctx,
		`INSERT INTO protected_relationships(person_id, name, relation, status, note, updated_at)
		 VALUES(?, ?, '', 'confirmed', '', ?)
		 ON CONFLICT(person_id) DO UPDATE SET status = 'confirmed', updated_at = excluded.updated_at`,
		personID, personID, e.now().Unix(),
	)
	return err
}

// ListProtectedRelationships returns proposed and confirmed protected people so
// the console can surface proposals for explicit confirmation. Ranking still
// uses ListConfirmedProtectedRelationships and never honors unconfirmed rows.
func (e *Engine) ListProtectedRelationships(ctx context.Context) ([]ProtectedRelationship, error) {
	if e == nil || e.db == nil {
		return nil, nil
	}
	rows, err := e.db.QueryContext(ctx,
		`SELECT person_id, name, relation, status, note, updated_at
		 FROM protected_relationships
		 WHERE status IN ('proposed', 'confirmed')
		 ORDER BY CASE status WHEN 'proposed' THEN 0 ELSE 1 END, name ASC, person_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProtectedRelationship
	for rows.Next() {
		var pr ProtectedRelationship
		if err := rows.Scan(&pr.PersonID, &pr.Name, &pr.Relation, &pr.Status, &pr.Note, &pr.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, rows.Err()
}

// ListConfirmedProtectedRelationships returns all user-confirmed protected people.
func (e *Engine) ListConfirmedProtectedRelationships(ctx context.Context) ([]ProtectedRelationship, error) {
	if e == nil || e.db == nil {
		return nil, nil
	}
	rows, err := e.db.QueryContext(ctx,
		`SELECT person_id, name, relation, status, note, updated_at
		 FROM protected_relationships WHERE status = 'confirmed' ORDER BY name ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProtectedRelationship
	for rows.Next() {
		var pr ProtectedRelationship
		if err := rows.Scan(&pr.PersonID, &pr.Name, &pr.Relation, &pr.Status, &pr.Note, &pr.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, rows.Err()
}

func matchProtectedPerson(title string, list []ProtectedRelationship) string {
	low := strings.ToLower(title)
	for _, pr := range list {
		n := strings.ToLower(strings.TrimSpace(pr.Name))
		if n != "" && strings.Contains(low, n) {
			return pr.Name
		}
	}
	return ""
}

// ReplayCalibration evaluates historical user decisions offline and computes
// agreement rate and retrospective better-outcome rate.
func (e *Engine) ReplayCalibration(ctx context.Context, cases []ReplayDecisionCase) ReplayCalibrationReport {
	_, _, learnedActive := e.LoadEffectiveWeights(ctx)
	rep := ReplayCalibrationReport{
		TotalCases:      len(cases),
		ColdStartActive: !learnedActive,
	}
	if len(cases) == 0 {
		return rep
	}
	regrettable := 0
	avoidedRegret := 0
	for _, tc := range cases {
		evals := e.Rank(ctx, tc.Candidates)
		if len(evals) == 0 || evals[0].Vetoed {
			continue
		}
		topID := evals[0].Candidate.ID
		if topID == tc.ActualChosenID {
			rep.AgreementCount++
		}
		if tc.PostSatisfaction < 0 {
			regrettable++
			if topID != tc.ActualChosenID {
				avoidedRegret++
			}
		}
	}
	rep.AgreementRate = float64(rep.AgreementCount) / float64(rep.TotalCases)
	if regrettable > 0 {
		rep.BetterOutcomeRate = float64(avoidedRegret) / float64(regrettable)
	}
	return rep
}
