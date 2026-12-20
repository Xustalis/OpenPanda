// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func validAutonomy() AutonomyConfig {
	return AutonomyConfig{
		Enabled: true,
		Slots: []AutonomySlot{{
			Purpose:          "code_fix",
			Model:            "light",
			Level:            "execute",
			AllowedActions:   []string{"fs.write.worktree", "test.run"},
			Bucket:           "work",
			DailyLimitTokens: 100000,
			ActiveHours:      "09:00-23:00",
		}},
	}
}

func TestAutonomyConfigValidate(t *testing.T) {
	if err := validAutonomy().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for name, mutate := range map[string]func(*AutonomyConfig){
		"unknown purpose":     func(a *AutonomyConfig) { a.Slots[0].Purpose = "do_everything" },
		"unknown level":       func(a *AutonomyConfig) { a.Slots[0].Level = "auto" },
		"derived level":       func(a *AutonomyConfig) { a.Slots[0].Level = "sandbox" },
		"unknown bucket":      func(a *AutonomyConfig) { a.Slots[0].Bucket = "play" },
		"foreground bucket":   func(a *AutonomyConfig) { a.Slots[0].Bucket = "foreground" },
		"unregistered action": func(a *AutonomyConfig) { a.Slots[0].AllowedActions = []string{"fs.write.worktree", "rm.rf"} },
		"bad active hours":    func(a *AutonomyConfig) { a.Slots[0].ActiveHours = "9am-11pm" },
		"impossible hours":    func(a *AutonomyConfig) { a.Slots[0].ActiveHours = "25:00-26:00" },
		"negative limit":      func(a *AutonomyConfig) { a.Slots[0].DailyLimitTokens = -1 },
	} {
		cfg := validAutonomy()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: Validate accepted the config", name)
		}
	}
	// An omitted level is the safe floor, not an error.
	cfg := validAutonomy()
	cfg.Slots[0].Level = ""
	cfg.Slots[0].ActiveHours = ""
	if err := cfg.Validate(); err != nil {
		t.Fatalf("omitted level and hours rejected: %v", err)
	}
	if got := cfg.Slots[0].EffectiveLevel(true, false); got != "draft" {
		t.Fatalf("omitted level = %q, want draft", got)
	}
}

func TestAutonomyEffectiveLevel(t *testing.T) {
	execute := AutonomySlot{Level: "execute"}
	for _, tc := range []struct {
		hasGrant, tainted bool
		want              string
	}{
		{true, false, "execute"},
		{false, false, "draft"},
		{true, true, "sandbox"},
		{false, true, "sandbox"},
	} {
		if got := execute.EffectiveLevel(tc.hasGrant, tc.tainted); got != tc.want {
			t.Errorf("execute(hasGrant=%v, tainted=%v) = %q, want %q", tc.hasGrant, tc.tainted, got, tc.want)
		}
	}
	draft := AutonomySlot{Level: "draft"}
	for _, tc := range []struct{ hasGrant, tainted bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		if got := draft.EffectiveLevel(tc.hasGrant, tc.tainted); got != "draft" {
			t.Errorf("draft(hasGrant=%v, tainted=%v) = %q, want draft", tc.hasGrant, tc.tainted, got)
		}
	}
	enqueue := AutonomySlot{Level: "enqueue"}
	if got := enqueue.EffectiveLevel(false, false); got != "enqueue" {
		t.Errorf("enqueue without grant = %q, want enqueue", got)
	}
	if got := enqueue.EffectiveLevel(true, true); got != "sandbox" {
		t.Errorf("enqueue tainted = %q, want sandbox", got)
	}
}

func TestAutonomySlotLookup(t *testing.T) {
	cfg := validAutonomy()
	slot, ok := cfg.Slot("code_fix")
	if !ok || slot.Model != "light" {
		t.Fatalf("Slot(code_fix) = %+v, %v", slot, ok)
	}
	if _, ok := cfg.Slot("research"); ok {
		t.Fatal("Slot(research) reported a slot that is not configured")
	}
	if _, ok := (AutonomyConfig{}).Slot("code_fix"); ok {
		t.Fatal("an empty config reported a slot")
	}
}

func TestAutonomyPurposes(t *testing.T) {
	want := map[string]bool{
		"sense_summarize": true, "speculative_prep": true, "campaign_pave": true, "collision": true,
		"code_fix": true, "research": true, "weekly_review": true, "dream": true, "ephemeral_recheck": true, "journal": true, "curiosity": true,
	}
	if len(AutonomyPurposes) != len(want) {
		t.Fatalf("AutonomyPurposes = %v", AutonomyPurposes)
	}
	for _, p := range AutonomyPurposes {
		if !want[p] {
			t.Errorf("unexpected purpose %q", p)
		}
	}
}

func TestAutonomyActiveHours(t *testing.T) {
	slot := AutonomySlot{ActiveHours: "09:00-23:00"}
	for _, tc := range []struct {
		hour, minute int
		want         bool
	}{{9, 0, true}, {12, 30, true}, {22, 59, true}, {23, 0, false}, {3, 0, false}, {8, 59, false}} {
		now := time.Date(2026, 12, 12, tc.hour, tc.minute, 0, 0, time.UTC)
		if got := slot.WithinActiveHours(now); got != tc.want {
			t.Errorf("WithinActiveHours(%02d:%02d) = %v, want %v", tc.hour, tc.minute, got, tc.want)
		}
	}
	if !(AutonomySlot{}).WithinActiveHours(time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)) {
		t.Error("a slot without active hours must always be active")
	}
	// A window that wraps past midnight covers its two halves.
	night := AutonomySlot{ActiveHours: "22:00-06:00"}
	for _, tc := range []struct {
		hour int
		want bool
	}{{23, true}, {2, true}, {5, true}, {6, false}, {12, false}, {21, false}} {
		now := time.Date(2026, 12, 12, tc.hour, 0, 0, 0, time.UTC)
		if got := night.WithinActiveHours(now); got != tc.want {
			t.Errorf("night window at %02d:00 = %v, want %v", tc.hour, got, tc.want)
		}
	}
}

// The YAML keys are the contract with config.yaml.
func TestAutonomyYAMLKeys(t *testing.T) {
	var cfg AutonomyConfig
	if err := yaml.Unmarshal([]byte(`
enabled: true
slots:
  - purpose: sense_summarize
    model: light
    level: draft
    allowed_actions: []
    bucket: organize
    daily_limit_tokens: 20000
    active_hours: "09:00-23:00"
`), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !cfg.Enabled || len(cfg.Slots) != 1 {
		t.Fatalf("cfg = %+v", cfg)
	}
	s := cfg.Slots[0]
	if s.Purpose != "sense_summarize" || s.Model != "light" || s.Level != "draft" ||
		s.Bucket != "organize" || s.DailyLimitTokens != 20000 || s.ActiveHours != "09:00-23:00" || s.AllowedActions == nil {
		t.Fatalf("slot = %+v", s)
	}
}

func TestAutonomyTempoCadenceAndContactBudget(t *testing.T) {
	off := AutonomyConfig{Tempo: TempoOff}
	light := AutonomyConfig{Tempo: TempoLight}
	balanced := AutonomyConfig{Tempo: TempoBalanced}
	abundant := AutonomyConfig{Tempo: TempoAbundant}

	if off.SweepInterval() != 0 || off.DailyContactBudget() != 0 {
		t.Fatalf("off cadence=%v budget=%d, want 0/0", off.SweepInterval(), off.DailyContactBudget())
	}
	if !(light.SweepInterval() > balanced.SweepInterval() && balanced.SweepInterval() > abundant.SweepInterval() && abundant.SweepInterval() > 0) {
		t.Fatalf("expected strictly faster cadence from light->balanced->abundant, got %v / %v / %v",
			light.SweepInterval(), balanced.SweepInterval(), abundant.SweepInterval())
	}
	if !(light.DailyContactBudget() < balanced.DailyContactBudget() && balanced.DailyContactBudget() < abundant.DailyContactBudget()) {
		t.Fatalf("expected strictly higher contact budget from light->balanced->abundant, got %d / %d / %d",
			light.DailyContactBudget(), balanced.DailyContactBudget(), abundant.DailyContactBudget())
	}
}
