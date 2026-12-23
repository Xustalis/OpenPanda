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

func TestInterpretAutonomyNLNoChangesReturnsNonNilSlice(t *testing.T) {
	base := AutonomyPolicy{
		Tempo:           TempoBalanced,
		Capabilities:    AutonomyCapabilities{Sensing: true},
		DailyBudgetTier: BudgetTierStandard,
		DailyBudget:     200_000,
		ModelStrategy:   ModelStrategyAuto,
	}
	for _, text := range []string{"", "随便说点什么"} {
		next, changes := InterpretAutonomyNL(base, text, nil)
		if changes == nil {
			t.Fatalf("InterpretAutonomyNL(%q) returned nil changes", text)
		}
		if len(changes) != 0 {
			t.Fatalf("InterpretAutonomyNL(%q) changes = %v, want empty", text, changes)
		}
		if next != base {
			t.Fatalf("InterpretAutonomyNL(%q) mutated policy: %+v", text, next)
		}
	}
}

func TestInterpretAutonomyNLPlaceholderInstruction(t *testing.T) {
	base := AutonomyPolicy{
		Tempo:           TempoBalanced,
		Capabilities:    AutonomyCapabilities{Sensing: true},
		DailyBudgetTier: BudgetTierStandard,
		DailyBudget:     200_000,
		ModelStrategy:   ModelStrategyAuto,
	}
	next, changes := InterpretAutonomyNL(base, "23点后勿扰，每天10万token，可跑测试，勿发邮件", nil)
	if next.ActiveHours != "08:00-23:00" {
		t.Fatalf("active hours = %q, want 08:00-23:00", next.ActiveHours)
	}
	if next.DailyBudget != 100_000 || next.DailyBudgetTier != BudgetTierStandard {
		t.Fatalf("budget = %d (%s), want 100000 standard", next.DailyBudget, next.DailyBudgetTier)
	}
	if !next.Capabilities.Sandbox {
		t.Fatal("可跑测试 must enable the sandbox capability")
	}
	if next.ExternalActions {
		t.Fatal("external actions must remain disabled")
	}
	joined := strings.Join(changes, "|")
	if !strings.Contains(joined, "隔离区实干") || !strings.Contains(joined, "安全护栏") {
		t.Fatalf("changes missing capability/guardrail notes: %v", changes)
	}
}

func TestInterpretAutonomyNLChineseTimeRanges(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"晚上9点到早上7点", "21:00-07:00"},
		{"下午2点到5点", "14:00-17:00"},
		{"晚上9点到11点", "21:00-23:00"},
		{"晚上11点到1点", "23:00-01:00"},
		{"晚上12点后别打扰", "08:00-00:00"},
		{"晚上11点以后别打扰", "08:00-23:00"},
		{"23:30到06:30", "23:30-06:30"},
	}
	for _, tc := range cases {
		next, _ := InterpretAutonomyNL(AutonomyPolicy{Tempo: TempoBalanced}, tc.text, nil)
		if next.ActiveHours != tc.want {
			t.Errorf("%q active hours = %q, want %q", tc.text, next.ActiveHours, tc.want)
		}
	}
}

func TestInterpretAutonomyNLNegatedModelStrategy(t *testing.T) {
	models := []ModelConfig{
		{Name: "local", Model: "llama3", Provider: "ollama"},
		{Name: "cloud", Model: "cloud-model", Provider: "custom"},
	}
	next, _ := InterpretAutonomyNL(AutonomyPolicy{ModelStrategy: ModelStrategyAuto}, "仅本地模型", models)
	if next.ModelStrategy != ModelStrategyLocalOnly {
		t.Fatalf("仅本地模型 strategy = %q, want local_only", next.ModelStrategy)
	}
	next, changes := InterpretAutonomyNL(AutonomyPolicy{ModelStrategy: ModelStrategyLocalOnly}, "不要本地模型", models)
	if next.ModelStrategy != ModelStrategyAuto {
		t.Fatalf("不要本地模型 strategy = %q, want auto (changes=%v)", next.ModelStrategy, changes)
	}
	next, changes = InterpretAutonomyNL(AutonomyPolicy{ModelStrategy: ModelStrategyAuto}, "不要用 local 模型", models)
	if next.ModelStrategy != ModelStrategyAuto || strings.Contains(strings.Join(changes, "|"), "指定") {
		t.Fatalf("negated model pin must not take effect: strategy=%q changes=%v", next.ModelStrategy, changes)
	}
}

func TestSynthesizeAutonomySlotsBudgetMatchesPolicyExactly(t *testing.T) {
	models := []ModelConfig{
		{Name: "fast", Model: "fast-model"},
		{Name: "primary", Model: "primary-model"},
	}
	for _, budget := range []int64{5_000, 50_000, 100_000, 200_000, 800_000} {
		pol := AutonomyPolicy{
			Tempo:         TempoAbundant,
			Capabilities:  AutonomyCapabilities{Sensing: true, Thinking: true, Sandbox: true, Research: true},
			DailyBudget:   budget,
			ModelStrategy: ModelStrategyAuto,
		}
		slots := SynthesizeAutonomySlots(pol, models, nil)
		if len(slots) != 11 {
			t.Fatalf("budget %d synthesized %d slots, want 11", budget, len(slots))
		}
		var sum int64
		for _, s := range slots {
			if s.DailyLimitTokens <= 0 {
				t.Fatalf("budget %d left %s with no ceiling", budget, s.Purpose)
			}
			sum += s.DailyLimitTokens
		}
		if sum != budget {
			t.Fatalf("budget %d allocated %d, want exact match", budget, sum)
		}
		inferred := InferAutonomyPolicy(AutonomyConfig{Tempo: TempoAbundant, Slots: slots}, models)
		if inferred.DailyBudget != budget {
			t.Fatalf("budget %d inferred as %d", budget, inferred.DailyBudget)
		}
	}
}

func TestInterpretAutonomyNLAutoEnablesFromCapabilityRequestWhenOff(t *testing.T) {
	models := []ModelConfig{
		{Name: "fast", Model: "fast-model"},
		{Name: "primary", Model: "primary-model"},
	}
	base := AutonomyPolicy{
		Tempo:           TempoOff,
		Capabilities:    AutonomyCapabilities{Sensing: true, Thinking: true},
		DailyBudgetTier: BudgetTierStandard,
		DailyBudget:     200_000,
		ModelStrategy:   ModelStrategyAuto,
	}
	next, changes := InterpretAutonomyNL(base, "23点后勿扰，每天10万token，可跑测试，勿发邮件", models)
	if next.Tempo != TempoBalanced {
		t.Fatalf("tempo = %q, want balanced auto-enabled (changes=%v)", next.Tempo, changes)
	}
	if !next.Capabilities.Sandbox || next.ExternalActions {
		t.Fatalf("capabilities/guardrails mismatch: %+v", next)
	}
	if !strings.Contains(strings.Join(changes, "|"), "自动启用") {
		t.Fatalf("changes missing auto-enable note: %v", changes)
	}

	// Explicitly turning autonomy off wins over a capability mention.
	next, _ = InterpretAutonomyNL(base, "关闭自主，允许跑测试", models)
	if next.Tempo != TempoOff {
		t.Fatalf("explicit off was overridden: %q", next.Tempo)
	}

	// A negated English enable cue must not turn autonomy on.
	next, _ = InterpretAutonomyNL(base, "don't allow background tests", models)
	if next.Tempo != TempoOff {
		t.Fatalf("negated allow enabled tempo: %q", next.Tempo)
	}

	// A zero-model node cannot enable background work.
	next, _ = InterpretAutonomyNL(base, "可跑测试", nil)
	if next.Tempo != TempoOff {
		t.Fatalf("zero-model node tempo = %q, want off", next.Tempo)
	}

	// A single-model node auto-enables light rather than balanced.
	next, _ = InterpretAutonomyNL(base, "可跑测试", models[:1])
	if next.Tempo != TempoLight {
		t.Fatalf("single-model tempo = %q, want light", next.Tempo)
	}
}

func TestSynthesizeAutoEnqueuePolicy(t *testing.T) {
	pol := AutonomyPolicy{
		Tempo:           TempoBalanced,
		Capabilities:    AutonomyCapabilities{Sensing: true, Thinking: true, Research: true},
		DailyBudgetTier: BudgetTierStandard,
		ModelStrategy:   ModelStrategyAuto,
		AutoEnqueue:     true,
	}
	models := []ModelConfig{{Name: "work", Model: "m", Provider: "custom"}}
	slots := SynthesizeAutonomySlots(pol, models, nil)
	if len(slots) == 0 {
		t.Fatal("expected synthesized slots")
	}
	for _, s := range slots {
		if s.Purpose == "research" || s.Purpose == "speculative_prep" {
			if s.Level != AutonomyLevelEnqueue {
				t.Fatalf("%s level=%q, want enqueue when AutoEnqueue is set", s.Purpose, s.Level)
			}
		}
	}
}
