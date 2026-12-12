// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestSituationJoinsFourDimensions(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

	lt := memory.NewLongTermStore(db)
	e, _ := lt.UpsertEntry(ctx, memory.Entry{Subject: "user", Category: "personal", AttrKey: "cold", Content: "mild cold"})
	_ = lt.SetEphemeral(ctx, e.EntryID, now.Add(24*time.Hour))

	cs := NewCalendarStore(db)
	_, _ = cs.Upsert(ctx, CalendarEvent{Title: "Match", StartAt: now.Add(6 * time.Hour), EndAt: now.Add(8 * time.Hour)})

	sit, err := BuildSituation(ctx, db, now,
		[]ExternalSignal{{Kind: "weather", Summary: "rain expected", Source: "open-meteo", ObservedAt: now}},
		RhythmState{BudgetRemaining: 3},
	)
	if err != nil {
		t.Fatalf("BuildSituation: %v", err)
	}
	if len(sit.Ephemeral) != 1 || len(sit.Upcoming) != 1 || len(sit.External) != 1 || sit.Rhythm.BudgetRemaining != 3 {
		t.Fatalf("unexpected 4D situation: %+v", sit)
	}
}

func TestGateStaysSilentWithoutBudget(t *testing.T) {
	gate := NewInitiativeGate()
	dec := gate.Decide(context.Background(), Situation{Rhythm: RhythmState{BudgetRemaining: 0}}, innerlife.StageDeepPartner, innerlife.InitiativeReminderHighConfidence)
	if dec.Speak {
		t.Fatalf("expected Speak=false when budget is 0")
	}
}

func TestGateDefersAfterLateNight(t *testing.T) {
	gate := NewInitiativeGate()
	now := time.Date(2026, 12, 13, 7, 30, 0, 0, time.UTC)
	gate.now = func() time.Time { return now }
	dec := gate.Decide(context.Background(), Situation{Rhythm: RhythmState{BudgetRemaining: 2, LateNightLastNight: true}}, innerlife.StageFamiliar, innerlife.InitiativeScheduleBreakdown)
	if dec.Speak || dec.DeferUntil.IsZero() {
		t.Fatalf("expected late-night deferral with DeferUntil, got %+v", dec)
	}
}

func TestGateRespectsRelationshipStage(t *testing.T) {
	gate := NewInitiativeGate()
	sit := Situation{Rhythm: RhythmState{BudgetRemaining: 2}}
	if gate.Decide(context.Background(), sit, innerlife.StageStranger, innerlife.InitiativeCuriosityShare).Speak {
		t.Fatalf("stranger stage must reject curiosity_share")
	}
	if !gate.Decide(context.Background(), sit, innerlife.StageStranger, innerlife.InitiativeReminderHighConfidence).Speak {
		t.Fatalf("stranger stage must allow reminder_high_confidence")
	}
}

func TestLoopRunsReadOnlyFirstAndSilentWhenTempoOff(t *testing.T) {
	ctx := context.Background()
	gate := NewInitiativeGate()
	sit := Situation{Rhythm: RhythmState{BudgetRemaining: 2}}

	// tempo=off blocks before prep or speak
	offGate := NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff})
	if _, err := RunInnerMindCycle(ctx, offGate, "speculative_prep", gate, sit, innerlife.StageFamiliar, innerlife.InitiativeScheduleBreakdown, nil, nil); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("want ErrTempoOff, got %v", err)
	}

	// prep runs strictly before speak
	lightGate := NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight})
	var prepAt, speakAt time.Time
	dec, err := RunInnerMindCycle(ctx, lightGate, "speculative_prep", gate, sit, innerlife.StageFamiliar, innerlife.InitiativeScheduleBreakdown,
		func(_ context.Context) error {
			prepAt = time.Now()
			time.Sleep(2 * time.Millisecond)
			return nil
		},
		func(_ context.Context) error {
			speakAt = time.Now()
			return nil
		},
	)
	if err != nil || !dec.Speak {
		t.Fatalf("expected cycle to speak, got dec=%+v err=%v", dec, err)
	}
	if !prepAt.Before(speakAt) {
		t.Fatalf("read-only prep must complete before speaking (prep=%v speak=%v)", prepAt, speakAt)
	}
}

type stubImageRecognizer struct{ text string }

func (s stubImageRecognizer) RecognizeSchedule(_ context.Context, _ []byte) (string, error) {
	return s.text, nil
}

func TestParseScheduleImage(t *testing.T) {
	now := time.Date(2026, 12, 13, 7, 0, 0, 0, time.UTC)
	rec := stubImageRecognizer{text: "09:00-10:00 晨会\n13:30-15:00 架构评审\n18:00 锻炼"}
	events, err := ParseScheduleImage(context.Background(), []byte("fake-png-bytes"), now, rec)
	if err != nil || len(events) != 3 {
		t.Fatalf("ParseScheduleImage: want 3 events, got %d err=%v", len(events), err)
	}
}
