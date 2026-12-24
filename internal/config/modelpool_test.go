// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"testing"
)

func TestTempoDefaultsLight(t *testing.T) {
	var a AutonomyConfig
	a.Normalize()
	if a.Tempo != TempoLight {
		t.Fatalf("want TempoLight, got %q", a.Tempo)
	}
	if !a.Enabled || !a.IsEnabled() {
		t.Fatalf("empty AutonomyConfig must default to enabled/light")
	}
	// An explicit off still means zero background work.
	off := AutonomyConfig{Tempo: TempoOff}
	off.Normalize()
	if off.IsEnabled() || off.Tempo != TempoOff {
		t.Fatalf("explicit off must stay off, got %q enabled=%v", off.Tempo, off.IsEnabled())
	}
}

func TestLegacyEnabledMapsToBalanced(t *testing.T) {
	a := AutonomyConfig{Enabled: true, Slots: []AutonomySlot{{Purpose: "code_fix"}}}
	a.Normalize()
	if a.Tempo != TempoBalanced {
		t.Fatalf("want TempoBalanced for legacy enabled:true, got %q", a.Tempo)
	}
	if !a.LegacyEnabled {
		t.Fatalf("expected LegacyEnabled flag to be set")
	}
	if a.TempoAllows("code_fix") {
		t.Fatal("legacy enabled must not bypass the balanced tier allowlist")
	}
}

func TestTempoAllowsPurpose(t *testing.T) {
	off := AutonomyConfig{Tempo: TempoOff}
	for _, p := range AutonomyPurposes {
		if off.TempoAllows(p) {
			t.Fatalf("TempoOff must reject %q", p)
		}
	}

	light := AutonomyConfig{Tempo: TempoLight}
	if !light.TempoAllows("speculative_prep") || !light.TempoAllows("sense_summarize") {
		t.Fatalf("TempoLight must allow speculative_prep and sense_summarize")
	}
	if !light.TempoAllows("ephemeral_recheck") {
		t.Fatalf("TempoLight must allow the ephemeral state recheck required by the living-partner light tier")
	}
	if light.TempoAllows("research") || light.TempoAllows("weekly_review") || light.TempoAllows("dream") {
		t.Fatalf("TempoLight must reject research, weekly_review and dream")
	}

	bal := AutonomyConfig{Tempo: TempoBalanced}
	if !bal.TempoAllows("weekly_review") || !bal.TempoAllows("research") || !bal.TempoAllows("collision") {
		t.Fatalf("TempoBalanced must allow weekly_review, research, and collision")
	}

	ab := AutonomyConfig{Tempo: TempoAbundant}
	for _, p := range AutonomyPurposes {
		if !ab.TempoAllows(p) {
			t.Fatalf("TempoAbundant must allow %q", p)
		}
	}
}

func TestTempoUnknownRejected(t *testing.T) {
	a := AutonomyConfig{Tempo: Tempo("hyperdrive")}
	if err := a.Validate(); err == nil {
		t.Fatalf("expected Validate to reject unknown tempo")
	}
}

func TestSlotForPurposeCoversAllPurposes(t *testing.T) {
	valid := make(map[string]bool, len(ModelSlots))
	for _, s := range ModelSlots {
		valid[s] = true
	}
	for _, p := range AutonomyPurposes {
		slot := SlotForPurpose(p)
		if !valid[slot] {
			t.Fatalf("SlotForPurpose(%q) = %q, not in ModelSlots", p, slot)
		}
	}
}

func TestPoolPriorityPicksFirstAvailable(t *testing.T) {
	pool := ModelPool{
		Strategy: "priority",
		Members:  []PoolMember{{Model: "a"}, {Model: "b"}},
	}
	got, ok := pool.Pick([]string{"b"}, nil)
	if !ok || got != "b" {
		t.Fatalf("want b, got %q (ok=%v)", got, ok)
	}
}

func TestPoolWeightedRespectsWeights(t *testing.T) {
	pool := ModelPool{
		Strategy: "weighted",
		Members:  []PoolMember{{Model: "a", Weight: 80}, {Model: "b", Weight: 20}},
	}
	var seed int64 = 1
	hitsA := 0
	for i := 0; i < 1000; i++ {
		got, ok := pool.Pick([]string{"a", "b"}, func() int64 {
			seed++
			return seed
		})
		if !ok {
			t.Fatalf("Pick failed at iteration %d", i)
		}
		if got == "a" {
			hitsA++
		}
	}
	if hitsA < 700 || hitsA > 900 {
		t.Fatalf("weighted pool 80/20 hit a %d/1000 times, want 700-900", hitsA)
	}
}

func TestSlotModelAndPoolMutuallyExclusive(t *testing.T) {
	a := AutonomyConfig{
		Tempo: TempoBalanced,
		Slots: []AutonomySlot{{
			Purpose: "research",
			Model:   "cheap-a",
			Pool:    &ModelPool{Members: []PoolMember{{Model: "cheap-b"}}},
			Level:   AutonomyLevelDraft,
			Bucket:  "organize",
		}},
	}
	if err := a.Validate(); err == nil {
		t.Fatalf("expected error when both model and pool are configured on a slot")
	}
}

func TestSimpleModeClampsToLight(t *testing.T) {
	a := AutonomyConfig{Tempo: TempoBalanced}
	a.NormalizeForModels([]ModelConfig{{Name: "solo", Model: "solo-model"}})
	if a.Tempo != TempoLight || !a.IsEnabled() {
		t.Fatalf("single-model simple mode must clamp to light, got %q", a.Tempo)
	}

	light := AutonomyConfig{Tempo: TempoLight}
	light.NormalizeForModels([]ModelConfig{{Name: "solo", Model: "solo-model"}})
	if light.Tempo != TempoLight {
		t.Fatalf("single-model light must stay light, got %q", light.Tempo)
	}

	off := AutonomyConfig{Tempo: TempoOff}
	off.NormalizeForModels([]ModelConfig{{Name: "solo", Model: "solo-model"}})
	if off.Tempo != TempoOff || off.IsEnabled() {
		t.Fatalf("single-model off must stay off, got %q", off.Tempo)
	}
}

func TestNoModelsForcesOff(t *testing.T) {
	a := AutonomyConfig{Tempo: TempoLight}
	a.NormalizeForModels(nil)
	if a.Tempo != TempoOff || a.IsEnabled() {
		t.Fatalf("no-model config must force tempo=off, got %q", a.Tempo)
	}
}

func TestConfigNormalizeAppliesSimpleMode(t *testing.T) {
	cfg := Default()
	cfg.Models = []ModelConfig{{Name: "solo", Model: "solo-model"}}
	cfg.Assistant.Autonomy.Tempo = TempoAbundant
	cfg.normalize()
	if cfg.Assistant.Autonomy.Tempo != TempoLight || !cfg.Assistant.Autonomy.IsEnabled() {
		t.Fatalf("config normalize kept single-model autonomy at abundant: %+v", cfg.Assistant.Autonomy)
	}
}
