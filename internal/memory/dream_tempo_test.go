// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"os"
	"testing"
	"time"
)

// TestSchedulerTempoGateBlocksSweep locks the living-partner red line
// "tempo = off 时产生任何后台自主 LLM 调用" for the dream sweep: a gate that
// refuses "dream" must keep the consolidator (and therefore the post-dream
// collider hooked to OnDream) from running at all.
func TestSchedulerTempoGateBlocksSweep(t *testing.T) {
	now := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	consolidator := newTestConsolidator(t, t.TempDir(), func() time.Time { return now })

	dreams := 0
	sched := NewScheduler(consolidator, nil, nil, time.Hour).
		WithTempoAllow(func(purpose string) bool { return purpose != "dream" })
	sched.OnDream = func(ConsolidationReport) { dreams++ }

	if ran, err := sched.tick(now); err != nil || ran {
		t.Fatalf("gated tick must not run: ran=%v err=%v", ran, err)
	}
	if dreams != 0 {
		t.Fatalf("gated tick fired OnDream %d times, want 0", dreams)
	}
	if _, err := os.Stat(sched.statePath("last-deep")); !os.IsNotExist(err) {
		t.Fatalf("gated tick must not stamp last-deep: %v", err)
	}

	// Retention housekeeping stays ungated: it is filesystem work, not a model call.
	if _, err := sched.tick(now.Add(48 * time.Hour)); err != nil {
		t.Fatalf("gated tick must not error: %v", err)
	}

	sched.WithTempoAllow(func(string) bool { return true })
	if ran, err := sched.tick(now.Add(48 * time.Hour)); err != nil || !ran {
		t.Fatalf("ungated tick should run: ran=%v err=%v", ran, err)
	}
	if dreams != 1 {
		t.Fatalf("ungated tick fired OnDream %d times, want 1", dreams)
	}
}

// TestSchedulerNilTempoGateRuns proves the gate is opt-in: a scheduler without
// one (one-shot CLI, tests) keeps its pre-v0.2.0 behaviour.
func TestSchedulerNilTempoGateRuns(t *testing.T) {
	now := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	consolidator := newTestConsolidator(t, t.TempDir(), func() time.Time { return now })
	sched := NewScheduler(consolidator, nil, nil, time.Hour)
	if ran, err := sched.tick(now); err != nil || !ran {
		t.Fatalf("ungated scheduler should run: ran=%v err=%v", ran, err)
	}
}
