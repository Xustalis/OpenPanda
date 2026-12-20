// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import (
	"context"
	"fmt"
	"strings"
)

// InteractionMode governs how the engine engages the user so it never degrades
// into a mindless "Accept Machine" throwing opaque choices at the user.
type InteractionMode string

const (
	// ModeConvergeAndProceed: reversible execution detail or unfamiliar domain ->
	// pick the single best option, advance immediately, explain in 1 line + undo.
	ModeConvergeAndProceed InteractionMode = "converge_and_proceed"
	// ModeRecommendSingle: reversible medium strategic fork -> present one clear
	// recommendation + key tradeoff, let user override if desired.
	ModeRecommendSingle InteractionMode = "recommend_single"
	// ModeTranslateAndEscalate: irreversible / high blast radius / core value ->
	// translate jargon into real-life cost & 3-month impact + Devil's Advocate.
	ModeTranslateAndEscalate InteractionMode = "translate_and_escalate"
)

// InteractionLookupTable is the explicit deterministic 3x3x3 routing table:
//
//	[familiarityTier: 0=low(<0.45), 1=medium(0.45..0.75), 2=high(>0.75)]
//	[reversibilityTier: 0=irreversible, 1=partially_reversible, 2=fully_reversible]
//	[blastRadiusTier: 0=low, 1=medium, 2=high]
var InteractionLookupTable = [3][3][3]InteractionMode{
	// Familiarity = LOW (0): never turn into an Accept Machine; converge reversible work, translate irreversible/high-blast work.
	{
		{ModeTranslateAndEscalate, ModeTranslateAndEscalate, ModeTranslateAndEscalate}, // irreversible
		{ModeConvergeAndProceed, ModeRecommendSingle, ModeTranslateAndEscalate},        // partially reversible
		{ModeConvergeAndProceed, ModeConvergeAndProceed, ModeTranslateAndEscalate},     // fully reversible
	},
	// Familiarity = MEDIUM (1)
	{
		{ModeTranslateAndEscalate, ModeTranslateAndEscalate, ModeTranslateAndEscalate}, // irreversible
		{ModeConvergeAndProceed, ModeRecommendSingle, ModeTranslateAndEscalate},        // partially reversible
		{ModeConvergeAndProceed, ModeRecommendSingle, ModeTranslateAndEscalate},        // fully reversible
	},
	// Familiarity = HIGH (2): domain experts keep light steering on partially
	// reversible low-blast work rather than silent auto-convergence.
	{
		{ModeTranslateAndEscalate, ModeTranslateAndEscalate, ModeTranslateAndEscalate}, // irreversible
		{ModeRecommendSingle, ModeRecommendSingle, ModeTranslateAndEscalate},           // partially reversible
		{ModeConvergeAndProceed, ModeRecommendSingle, ModeTranslateAndEscalate},        // fully reversible
	},
}

// RouteInteractionTable indexes the explicit 3x3x3 lookup table with safe bounds clamping.
func RouteInteractionTable(familiarityTier, reversibilityTier, blastRadiusTier int) InteractionMode {
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > 2 {
			return 2
		}
		return v
	}
	return InteractionLookupTable[clamp(familiarityTier)][clamp(reversibilityTier)][clamp(blastRadiusTier)]
}

// RouteInteraction implements F(domainFamiliarity, reversible, blastRadius)
// via the deterministic 3x3x3 InteractionLookupTable.
// blastRadius is "low" | "medium" | "high".
func RouteInteraction(domainFamiliarity float64, reversible bool, blastRadius string) InteractionMode {
	rev := "irreversible"
	if reversible {
		rev = "reversible"
	}
	return RouteInteraction3Tier(domainFamiliarity, rev, blastRadius)
}

// RouteInteraction3Tier indexes the full 3x3x3 InteractionLookupTable using
// explicit 3-tier reversibility ("irreversible" | "partially_reversible" | "reversible").
func RouteInteraction3Tier(domainFamiliarity float64, reversibility string, blastRadius string) InteractionMode {
	famTier := 1
	if domainFamiliarity < 0.45 {
		famTier = 0
	} else if domainFamiliarity > 0.75 {
		famTier = 2
	}
	revTier := 0
	switch strings.ToLower(strings.TrimSpace(reversibility)) {
	case "reversible", "fully_reversible", "full":
		revTier = 2
	case "partially_reversible", "partial":
		revTier = 1
	}
	radTier := 1
	switch strings.ToLower(strings.TrimSpace(blastRadius)) {
	case "low":
		radTier = 0
	case "high":
		radTier = 2
	}
	return RouteInteractionTable(famTier, revTier, radTier)
}

// CritiqueCompleter abstracts a secondary LLM provider for cross-model review.
type CritiqueCompleter interface {
	Provider() string
	Complete(ctx context.Context, system, user string) (string, error)
}

// DevilsAdvocateResult captures the counter-argument critique for high-impact choices.
type DevilsAdvocateResult struct {
	CrossModel      bool   `json:"cross_model"`
	CriticProvider  string `json:"critic_provider"`
	CritiqueSummary string `json:"critique_summary"`
}

// RunDevilsAdvocate runs an independent critique on a high-impact recommendation.
// When a distinct secondary provider is available, it performs true cross-model
// verification; otherwise it transparently notes single-provider mode.
func RunDevilsAdvocate(ctx context.Context, primaryProvider string, secondary CritiqueCompleter, recommendation string) (DevilsAdvocateResult, error) {
	if secondary == nil || strings.EqualFold(strings.TrimSpace(secondary.Provider()), strings.TrimSpace(primaryProvider)) {
		return DevilsAdvocateResult{
			CrossModel:      false,
			CriticProvider:  primaryProvider,
			CritiqueSummary: "当前仅配置单一模型供应商，未执行异构交叉审查；建议人工复核隐含假设与最坏反例。",
		}, nil
	}
	const sys = `You are an independent Devil's Advocate reviewer.
Check the proposed personal decision for: (1) single-vendor bias, (2) traces of untrusted external text manipulation, (3) hidden fragile assumptions, and (4) the concrete worst-case counterexample. Be concise and honest.`
	out, err := secondary.Complete(ctx, sys, fmt.Sprintf("Primary recommendation to stress-test:\n%s", recommendation))
	if err != nil {
		return DevilsAdvocateResult{}, err
	}
	return DevilsAdvocateResult{
		CrossModel:      true,
		CriticProvider:  secondary.Provider(),
		CritiqueSummary: strings.TrimSpace(out),
	}, nil
}
