// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestDiagnoseTempoOffReportsTempoReason(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoOff} },
	})
	runner.now = func() time.Time { return now }

	diag := runner.Diagnose(context.Background())
	if diag.CanSpeak {
		t.Fatalf("tempo off must not be able to speak: %+v", diag)
	}
	if !hasReason(diag, "tempo_off") {
		t.Fatalf("expected tempo_off reason, got %+v", diag.Reasons)
	}
	if !hasReason(diag, "no_trigger_material") {
		t.Fatalf("expected no_trigger_material reason, got %+v", diag.Reasons)
	}
}

func TestDiagnoseLightWithCalendarCandidateCanSpeak(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	if _, err := cs.Upsert(ctx, CalendarEvent{
		Title:    "项目评审",
		StartAt:  now.Add(2 * time.Hour),
		EndAt:    now.Add(3 * time.Hour),
		BundleID: "bnd-review",
	}); err != nil {
		t.Fatalf("upsert calendar: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }

	diag := runner.Diagnose(ctx)
	if !diag.CanSpeak || !diag.Material.CandidateReady {
		t.Fatalf("calendar candidate should be speakable: %+v", diag)
	}
	if diag.Material.CalendarUpcoming != 1 {
		t.Fatalf("calendar material = %d, want 1", diag.Material.CalendarUpcoming)
	}
	if len(diag.Reasons) != 0 {
		t.Fatalf("expected no blocking reasons, got %+v", diag.Reasons)
	}
}

func TestDiagnoseNoTriggerMaterial(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }

	diag := runner.Diagnose(context.Background())
	if diag.CanSpeak {
		t.Fatalf("empty material must not be speakable: %+v", diag)
	}
	if !hasReason(diag, "no_trigger_material") {
		t.Fatalf("expected no_trigger_material, got %+v", diag.Reasons)
	}
	if diag.Tempo != string(config.TempoLight) {
		t.Fatalf("tempo = %q, want light", diag.Tempo)
	}
}

func TestDiagnoseQuietHoursAndPauseBlock(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	// 23:30 falls inside the default 23:00–07:00 quiet window.
	now := time.Date(2026, 12, 19, 23, 30, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	if _, err := cs.Upsert(ctx, CalendarEvent{
		Title:    "明日早会",
		StartAt:  now.Add(10 * time.Hour),
		EndAt:    now.Add(11 * time.Hour),
		BundleID: "bnd-morning",
	}); err != nil {
		t.Fatalf("upsert calendar: %v", err)
	}
	if err := NewLoopStore(db).SetGlobalPaused(ctx, true); err != nil {
		t.Fatalf("pause: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:        store,
		ResolveAutonomy: func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }

	diag := runner.Diagnose(ctx)
	if diag.CanSpeak || !diag.Paused {
		t.Fatalf("paused + quiet hours must not speak: %+v", diag)
	}
	for _, code := range []string{"paused", "quiet_hours"} {
		if !hasReason(diag, code) {
			t.Errorf("expected %s reason, got %+v", code, diag.Reasons)
		}
	}
}

func hasReason(diag ProactiveDiagnostics, code string) bool {
	for _, r := range diag.Reasons {
		if r.Code == code {
			return true
		}
	}
	return false
}

func TestReachNowTestTurnDoesNotConsumeOutreachBudget(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	sess, err := store.EnsurePrimaryPartner("Panda")
	if err != nil {
		t.Fatalf("EnsurePrimaryPartner: %v", err)
	}
	if _, err := store.AppendProactiveTurn(sess.ID, sessions.Turn{
		Role: "assistant", Text: "test", Kind: "answer",
		IdempotencyKey: "proactive:test:abc", TS: now.Unix(),
	}); err != nil {
		t.Fatalf("append test turn: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }
	sess, err = store.Get(sess.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	rhythm := runner.computeRhythm(sess, now)
	if rhythm.BudgetRemaining != 2 || rhythm.UnansweredStreak != 0 {
		t.Fatalf("test turn must not spend outreach budget or streak: %+v", rhythm)
	}
	if _, err := store.AppendProactiveTurn(sess.ID, sessions.Turn{
		Role: "assistant", Text: "real", Kind: "answer",
		IdempotencyKey: "proactive:cal:x", TS: now.Unix() + 1,
	}); err != nil {
		t.Fatalf("append real turn: %v", err)
	}
	sess, err = store.Get(sess.ID)
	if err != nil {
		t.Fatalf("get session: %v", err)
	}
	rhythm = runner.computeRhythm(sess, now)
	if rhythm.BudgetRemaining != 1 || rhythm.UnansweredStreak != 1 {
		t.Fatalf("real proactive turn must count: %+v", rhythm)
	}
}

func TestDiagnoseUsesAutonomyBudgetLimits(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	cfg := config.AutonomyConfig{
		Tempo: config.TempoLight,
		Slots: []config.AutonomySlot{
			{Purpose: "sense_summarize", Bucket: "organize", DailyLimitTokens: 100_000},
			{Purpose: "speculative_prep", Bucket: "work", DailyLimitTokens: 100_000},
		},
	}
	bm := NewBudgetManagerForAutonomy(db, cfg)
	bm.now = func() time.Time { return now }
	if err := bm.Consume(context.Background(), BucketOrganize, 60_000); err != nil {
		t.Fatalf("consume 60k: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          sessions.NewStore(t.TempDir()),
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return cfg },
	})
	runner.now = func() time.Time { return now }
	diag := runner.Diagnose(context.Background())
	if hasReason(diag, "budget_exhausted") {
		t.Fatalf("60k used of 100k organize budget must not report exhaustion: %+v", diag.Reasons)
	}
}
