// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"time"

	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
)

// ExternalSignal represents one read-only real-world observation (weather,
// traffic, tournament updates, or roaming discovery).
type ExternalSignal struct {
	Kind       string    `json:"kind"`
	Summary    string    `json:"summary"`
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at"`
}

// RhythmState captures recent user interaction cadence and interruption budget.
type RhythmState struct {
	LateNightLastNight bool `json:"late_night_last_night"`
	UnansweredStreak   int  `json:"unanswered_streak"`
	BudgetRemaining    int  `json:"budget_remaining"`
	QuietHours         bool `json:"quiet_hours"`
}

// Situation joins the four zero-token context dimensions used by the Inner Mind Loop.
type Situation struct {
	Ephemeral     []memory.Entry   `json:"ephemeral"`
	Upcoming      []CalendarEvent  `json:"upcoming"`
	ActiveIntents []intent.Intent  `json:"active_intents,omitempty"`
	External      []ExternalSignal `json:"external"`
	Rhythm        RhythmState      `json:"rhythm"`
}

// BuildSituation reads active ephemeral states (including local private
// entries for local-only owner awareness), the next 48 hours of calendar
// events, and active intents directly from SQLite and combines them with
// external signals and interaction rhythm (zero LLM calls).
func BuildSituation(ctx context.Context, db *sql.DB, now time.Time, external []ExternalSignal, rhythm RhythmState) (Situation, error) {
	if now.IsZero() {
		now = time.Now()
	}
	sit := Situation{
		External: external,
		Rhythm:   rhythm,
	}
	if db == nil {
		return sit, nil
	}
	lt := memory.NewLongTermStore(db)
	ephs, err := lt.ListEntries(ctx, memory.EntryFilter{
		Status:     memory.EntryStatusActive,
		Lifecycle:  memory.LifecycleEphemeral,
		Visibility: []memory.Visibility{memory.VisibilityPersonalCircle, memory.VisibilityShared, memory.VisibilityPrivate},
		Limit:      50,
	})
	if err != nil {
		return Situation{}, err
	}
	sit.Ephemeral = ephs

	cs := NewCalendarStore(db)
	upcoming, err := cs.ListRange(ctx, now, now.Add(48*time.Hour))
	if err != nil {
		return Situation{}, err
	}
	sit.Upcoming = upcoming

	if activeIntents, ierr := intent.NewStore(db).List(ctx, "", 12); ierr == nil {
		sit.ActiveIntents = activeIntents
	}
	return sit, nil
}

// GateDecision is the deterministic output of InitiativeGate.Decide.
type GateDecision struct {
	Speak      bool      `json:"speak"`
	Reason     string    `json:"reason"`
	DeferUntil time.Time `json:"defer_until,omitempty"`
}

// InitiativeGate decides whether Panda should initiate contact without spending
// any LLM tokens.
type InitiativeGate struct {
	now func() time.Time
}

func NewInitiativeGate() *InitiativeGate {
	return &InitiativeGate{now: time.Now}
}

// Decide evaluates interruption budget, late-night courtesy deferral, unanswered
// streak restraint, and relationship stage gating.
func (g *InitiativeGate) Decide(_ context.Context, s Situation, rel innerlife.RelationshipStage, kind string) GateDecision {
	now := time.Now()
	if g != nil && g.now != nil {
		now = g.now()
	}
	if s.Rhythm.BudgetRemaining <= 0 {
		return GateDecision{Speak: false, Reason: "budget_exhausted"}
	}
	if s.Rhythm.LateNightLastNight {
		nextMorning := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, now.Location())
		if !nextMorning.After(now) {
			nextMorning = nextMorning.Add(24 * time.Hour)
		}
		return GateDecision{Speak: false, Reason: "late_night_defer", DeferUntil: nextMorning}
	}
	if s.Rhythm.UnansweredStreak >= 2 {
		return GateDecision{Speak: false, Reason: "unanswered_streak"}
	}
	if s.Rhythm.QuietHours {
		return GateDecision{Speak: false, Reason: "quiet_hours"}
	}
	if !innerlife.StageAllows(rel, kind) {
		return GateDecision{Speak: false, Reason: "relationship_stage"}
	}
	return GateDecision{Speak: true, Reason: "ready"}
}

// RunInnerMindCycle enforces the "act silently first, then speak" invariant
// behind a TempoGate: if tempo is off it returns ErrTempoOff immediately; if
// InitiativeGate approves, read-only prepFn finishes before speakFn runs.
func RunInnerMindCycle(
	ctx context.Context,
	tempoGate *TempoGate,
	purpose string,
	gate *InitiativeGate,
	sit Situation,
	rel innerlife.RelationshipStage,
	kind string,
	prepFn func(context.Context) error,
	speakFn func(context.Context) error,
) (GateDecision, error) {
	if tempoGate != nil && !tempoGate.Allow(purpose) {
		return GateDecision{Speak: false, Reason: "tempo_off"}, ErrTempoOff
	}
	dec := gate.Decide(ctx, sit, rel, kind)
	if !dec.Speak {
		return dec, nil
	}
	if prepFn != nil {
		if err := prepFn(ctx); err != nil {
			return dec, err
		}
	}
	if speakFn != nil {
		if err := speakFn(ctx); err != nil {
			return dec, err
		}
	}
	return dec, nil
}
