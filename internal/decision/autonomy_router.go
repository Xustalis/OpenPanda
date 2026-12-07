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

// RouteInteraction implements F(domainFamiliarity, reversible, blastRadius).
// blastRadius is "low" | "medium" | "high".
func RouteInteraction(domainFamiliarity float64, reversible bool, blastRadius string) InteractionMode {
	radius := strings.ToLower(strings.TrimSpace(blastRadius))
	if !reversible || radius == "high" {
		return ModeTranslateAndEscalate
	}
	if radius == "low" || domainFamiliarity < 0.45 {
		return ModeConvergeAndProceed
	}
	return ModeRecommendSingle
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
