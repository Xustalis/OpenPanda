// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"strings"
	"testing"
)

func TestSynthesizeAutonomySlotsAutoSelectsFastModelAndRespectsGrants(t *testing.T) {
	models := []ModelConfig{
		{Name: "claude-opus", Model: "claude-opus-5", Provider: "claude", BaseURL: "https://api.anthropic.com"},
		{Name: "mimo-ultraspeed", Model: "mimo-v2.6-pro-ultraspeed", Provider: "custom", BaseURL: "https://api.example.com/v1"},
	}
	pol := AutonomyPolicy{
		Tempo:           TempoBalanced,
		Capabilities:    AutonomyCapabilities{Sensing: true, Thinking: true, Sandbox: true, Research: true},
		ActiveHours:     "09:00-23:00",
		DailyBudgetTier: BudgetTierStandard,
		DailyBudget:     200_000,
		ModelStrategy:   ModelStrategyAuto,
	}

	// Without grants, code_fix must stay at draft.
	slotsNoGrant := SynthesizeAutonomySlots(pol, models, nil)
	if len(slotsNoGrant) != 11 {
		t.Fatalf("expected 11 synthesized slots across all 4 capability groups, got %d", len(slotsNoGrant))
	}
	var sum int64
	for _, s := range slotsNoGrant {
		if s.Model != "mimo-ultraspeed" {
			t.Fatalf("expected auto model strategy to pick fast model mimo-ultraspeed, got %q", s.Model)
		}
		if s.ActiveHours != "09:00-23:00" {
			t.Fatalf("expected uniform active hours 09:00-23:00, got %q", s.ActiveHours)
		}
		if s.Purpose == "code_fix" && s.Level != AutonomyLevelDraft {
			t.Fatalf("code_fix without grants must stay draft, got %q", s.Level)
		}
		sum += s.DailyLimitTokens
	}
	if sum < 180_000 || sum > 220_000 {
		t.Fatalf("expected total allocated daily budget ~200k, got %d", sum)
	}

	// With fs.write.worktree + test.run granted, code_fix upgrades to execute.
	slotsGranted := SynthesizeAutonomySlots(pol, models, []string{"fs.write.worktree", "test.run"})
	foundExec := false
	for _, s := range slotsGranted {
		if s.Purpose == "code_fix" && s.Level == AutonomyLevelExecute {
			foundExec = true
		}
	}
	if !foundExec {
		t.Fatal("expected code_fix to upgrade to execute when sandbox grants exist")
	}

	// Round-trip inference preserves capabilities, hours, and auto strategy.
	inferred := InferAutonomyPolicy(AutonomyConfig{Tempo: TempoBalanced, Slots: slotsGranted}, models)
	if !inferred.Capabilities.Sensing || !inferred.Capabilities.Thinking || !inferred.Capabilities.Sandbox || !inferred.Capabilities.Research {
		t.Fatalf("inferred capabilities mismatch: %+v", inferred.Capabilities)
	}
	if inferred.ActiveHours != "09:00-23:00" || inferred.ModelStrategy != ModelStrategyAuto {
		t.Fatalf("inferred policy mismatch: %+v", inferred)
	}
}

func TestInterpretAutonomyNL(t *testing.T) {
	base := AutonomyPolicy{
		Tempo:           TempoOff,
		Capabilities:    AutonomyCapabilities{Sensing: true},
		DailyBudgetTier: BudgetTierStandard,
		DailyBudget:     200_000,
		ModelStrategy:   ModelStrategyAuto,
	}
	next, changes := InterpretAutonomyNL(base, "晚上11点后别打扰，每天最多10万token，允许发散思考和跑测试，关闭调研，别发邮件", nil)
	if next.Tempo != TempoBalanced {
		t.Fatalf("expected tempo auto-enabled to balanced, got %s", next.Tempo)
	}
	if next.ActiveHours != "08:00-23:00" {
		t.Fatalf("expected active hours 08:00-23:00, got %q", next.ActiveHours)
	}
	if next.DailyBudget != 100_000 {
		t.Fatalf("expected daily budget 100000, got %d", next.DailyBudget)
	}
	if !next.Capabilities.Thinking || !next.Capabilities.Sandbox || next.Capabilities.Research {
		t.Fatalf("unexpected capabilities: %+v", next.Capabilities)
	}
	if next.ExternalActions {
		t.Fatal("external actions must remain disabled")
	}
	if len(changes) < 4 {
		t.Fatalf("expected human-readable change list, got %v", changes)
	}

	lines := SummarizeAutonomyPolicy(next, nil, nil, nil, "zh-CN")
	if len(lines) != 3 || !strings.Contains(lines[0], "10万") {
		t.Fatalf("unexpected summary lines: %v", lines)
	}
}
