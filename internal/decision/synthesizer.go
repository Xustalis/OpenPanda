// SPDX-License-Identifier: AGPL-3.0-or-later

package decision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// PromptCompleter abstracts a text completion model without importing internal/entry.
type PromptCompleter interface {
	Complete(ctx context.Context, system, user string) (string, error)
}

// DilemmaContext carries the owner's real cognitive context into decision synthesis.
type DilemmaContext struct {
	Dilemma           string
	DomainHint        string
	DomainFamiliarity float64  // 0..1 from Cognitive Twin (default 0.5 when unknown)
	ActiveCampaigns   []string // from unified Intent store
	OpenCommitments   []string // from CommitmentLedger (protects social promises)
	WorldviewAndTaste []string // from InnerMind Evolver
	PrimaryProvider   string
}

// DecisionAdvice is the converged, human-centric verdict produced by the engine.
type DecisionAdvice struct {
	Domain             string                `json:"domain"`
	DomainFamiliarity  float64               `json:"domain_familiarity"`
	Reversible         bool                  `json:"reversible"`
	BlastRadius        string                `json:"blast_radius"`
	InteractionMode    InteractionMode       `json:"interaction_mode"`
	Recommended        *Evaluation           `json:"recommended,omitempty"`
	Evaluations        []Evaluation          `json:"evaluations"`
	RealLifeImpact3Mo  string                `json:"real_life_impact_3mo,omitempty"`
	UndoOrFallbackPath string                `json:"undo_or_fallback_path,omitempty"`
	DevilsAdvocate     *DevilsAdvocateResult `json:"devils_advocate,omitempty"`
	SummaryMD          string                `json:"summary_md"`
}

// SynthesizeAndAdvise upgrades decision evaluation from a manual numeric calculator
// into an end-to-end cognitive decision engine:
//  1. Primary LLM extracts explicit options AND synthesizes a creative third option
//     preserving both long-term campaigns and human social capital.
//  2. Deterministic Go hard constraints (Ruin Avoidance, Anti-Cold-Pruning social
//     capital floor, Serendipity Option Value) veto bad paths and rank survivors.
//  3. Anti-Accept-Machine autonomy routing adapts presentation to user familiarity
//     and reversibility, triggering Cross-Model Devil's Advocate on high-impact forks.
func (e *Engine) SynthesizeAndAdvise(
	ctx context.Context,
	dctx DilemmaContext,
	primary PromptCompleter,
	secondary CritiqueCompleter,
) (DecisionAdvice, error) {
	if strings.TrimSpace(dctx.Dilemma) == "" {
		return DecisionAdvice{}, fmt.Errorf("decision: dilemma text is required")
	}
	if primary == nil {
		return DecisionAdvice{}, fmt.Errorf("decision: primary completer is required")
	}

	const sys = `You are OpenPanda's Personal Decision Synthesizer.
Given a user's real-life or engineering dilemma and their personal context (long-term campaigns, open commitments, worldview/taste), analyze the situation and propose 2-4 concrete options — ALWAYS try to synthesize at least one non-obvious creative option that avoids false binary trade-offs (e.g. protecting human relationships while advancing long-term goals).
Return STRICT JSON ONLY (no markdown fences):
{
  "domain": "short_domain_name",
  "reversible": true,
  "reversibility": "irreversible|partially_reversible|reversible",
  "blast_radius": "low|medium|high",
  "real_life_impact_3mo": "plain-language 3-month real-life impact without jargon",
  "undo_or_fallback_path": "concrete 1-line way to revert or pivot if wrong",
  "candidates": [
    {
      "id": "opt_a",
      "title": "concrete option title",
      "efficiency": 0.7,
      "energy_friction": 0.4,
      "campaign_progress": 0.8,
      "social_capital_impact": 0.2,
      "asymmetric_option_value": 0.5,
      "capped_downside": true,
      "ruin_risk": false,
      "breaks_commitment_or_relationship": false,
      "failure_mode": "most concrete way this option could backfire"
    }
  ]
}
Be brutally honest on ruin_risk and breaks_commitment_or_relationship. Never ignore human promises or weak-tie serendipity.`

	var userPrompt strings.Builder
	fmt.Fprintf(&userPrompt, "Dilemma:\n%s\n", strings.TrimSpace(dctx.Dilemma))
	if len(dctx.ActiveCampaigns) > 0 {
		userPrompt.WriteString("\nActive Long-Horizon Campaigns:\n- " + strings.Join(dctx.ActiveCampaigns, "\n- ") + "\n")
	}
	if len(dctx.OpenCommitments) > 0 {
		userPrompt.WriteString("\nOpen Human Commitments (must not be cold-pruned):\n- " + strings.Join(dctx.OpenCommitments, "\n- ") + "\n")
	}
	if len(dctx.WorldviewAndTaste) > 0 {
		userPrompt.WriteString("\nWorldview & Taste Standards:\n- " + strings.Join(dctx.WorldviewAndTaste, "\n- ") + "\n")
	}

	raw, err := primary.Complete(ctx, sys, userPrompt.String())
	if err != nil {
		return DecisionAdvice{}, fmt.Errorf("decision: synthesize options: %w", err)
	}
	cleaned := extractJSONObject(raw)
	var synth struct {
		Domain             string      `json:"domain"`
		Reversible         bool        `json:"reversible"`
		Reversibility      string      `json:"reversibility"`
		BlastRadius        string      `json:"blast_radius"`
		RealLifeImpact3Mo  string      `json:"real_life_impact_3mo"`
		UndoOrFallbackPath string      `json:"undo_or_fallback_path"`
		Candidates         []Candidate `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(cleaned), &synth); err != nil {
		return DecisionAdvice{}, fmt.Errorf("decision: parse synthesis JSON: %w", err)
	}
	if len(synth.Candidates) == 0 {
		return DecisionAdvice{}, fmt.Errorf("decision: synthesizer returned no candidates")
	}

	domain := strings.TrimSpace(synth.Domain)
	if domain == "" {
		domain = strings.TrimSpace(dctx.DomainHint)
	}
	if domain == "" {
		domain = "general"
	}
	familiarity := dctx.DomainFamiliarity
	if familiarity <= 0 {
		familiarity = 0.50
	}

	// Deterministic commitment-breach guard: even if the LLM forgot to flag
	// BreaksCommitmentOrRelationship, detect breach verbs paired with an open
	// commitment counterparty before ranking.
	if len(dctx.OpenCommitments) > 0 {
		for i := range synth.Candidates {
			if !synth.Candidates[i].BreaksCommitmentOrRelationship &&
				FlagsCommitmentBreach(synth.Candidates[i].Title+" "+synth.Candidates[i].FailureMode, dctx.OpenCommitments) {
				synth.Candidates[i].BreaksCommitmentOrRelationship = true
			}
		}
	}

	// Deterministic Go Hard Constraints + Learned Weights override raw LLM preferences.
	evals := e.Rank(ctx, synth.Candidates)
	revTier := strings.ToLower(strings.TrimSpace(synth.Reversibility))
	if revTier == "" {
		if synth.Reversible {
			revTier = "reversible"
		} else {
			revTier = "irreversible"
		}
	}
	mode := RouteInteraction3Tier(familiarity, revTier, synth.BlastRadius)
	isReversible := revTier == "reversible" || revTier == "fully_reversible" || revTier == "full"

	advice := DecisionAdvice{
		Domain:             domain,
		DomainFamiliarity:  familiarity,
		Reversible:         isReversible,
		BlastRadius:        synth.BlastRadius,
		InteractionMode:    mode,
		Evaluations:        evals,
		RealLifeImpact3Mo:  strings.TrimSpace(synth.RealLifeImpact3Mo),
		UndoOrFallbackPath: strings.TrimSpace(synth.UndoOrFallbackPath),
	}
	for i := range evals {
		if !evals[i].Vetoed {
			cp := evals[i]
			advice.Recommended = &cp
			break
		}
	}

	// High-impact / irreversible forks automatically engage Cross-Model Devil's Advocate.
	if mode == ModeTranslateAndEscalate && advice.Recommended != nil {
		recSummary := fmt.Sprintf("Dilemma: %s\nRecommended: %s\nWhy: %s\nFailure mode: %s\n3-month impact: %s",
			dctx.Dilemma, advice.Recommended.Candidate.Title, advice.Recommended.WhyRecommended,
			advice.Recommended.FailureMode, advice.RealLifeImpact3Mo)
		if da, daErr := RunDevilsAdvocate(ctx, dctx.PrimaryProvider, secondary, recSummary); daErr == nil {
			advice.DevilsAdvocate = &da
		}
	}

	advice.SummaryMD = formatDecisionAdviceMD(advice)
	return advice, nil
}

func formatDecisionAdviceMD(a DecisionAdvice) string {
	var b strings.Builder
	if a.Recommended == nil {
		b.WriteString("⚠️ **所有候选方案均触发硬约束一票否决（存在不可逆崩盘或破坏核心承诺风险）**，建议重新设计低风险替代路径：\n")
		for _, ev := range a.Evaluations {
			fmt.Fprintf(&b, "- ❌ `%s`：%s\n", ev.Candidate.Title, ev.VetoReason)
		}
		return strings.TrimSpace(b.String())
	}

	rec := a.Recommended
	switch a.InteractionMode {
	case ModeConvergeAndProceed:
		fmt.Fprintf(&b, "✅ **直接收敛建议**：选 **%s**（该项可逆/细节负担低，不必浪费精力纠结多选项）。\n", rec.Candidate.Title)
		fmt.Fprintf(&b, "- **核心理由**：%s\n", rec.WhyRecommended)
		if a.UndoOrFallbackPath != "" {
			fmt.Fprintf(&b, "- **一键回退/换路**：%s\n", a.UndoOrFallbackPath)
		}
	case ModeRecommendSingle:
		fmt.Fprintf(&b, "🎯 **主推单一方案**：**%s**\n", rec.Candidate.Title)
		fmt.Fprintf(&b, "- **为什么适合你**：%s\n", rec.WhyRecommended)
		fmt.Fprintf(&b, "- **最可能的翻车点**：%s\n", rec.FailureMode)
		if a.UndoOrFallbackPath != "" {
			fmt.Fprintf(&b, "- **退路**：%s\n", a.UndoOrFallbackPath)
		}
	default: // ModeTranslateAndEscalate
		fmt.Fprintf(&b, "⚖️ **关键不可逆/高影响决策（已翻译为真实生活代价）**\n")
		fmt.Fprintf(&b, "- **主推方向**：**%s**\n", rec.Candidate.Title)
		fmt.Fprintf(&b, "- **为什么适合你**：%s\n", rec.WhyRecommended)
		if a.RealLifeImpact3Mo != "" {
			fmt.Fprintf(&b, "- **3 个月后的真实影响**：%s\n", a.RealLifeImpact3Mo)
		}
		fmt.Fprintf(&b, "- **最坏反例**：%s\n", rec.FailureMode)
		if a.DevilsAdvocate != nil {
			label := "单模型自查提示"
			if a.DevilsAdvocate.CrossModel {
				label = fmt.Sprintf("异构魔鬼代言人交叉质询（%s）", a.DevilsAdvocate.CriticProvider)
			}
			fmt.Fprintf(&b, "- **%s**：%s\n", label, a.DevilsAdvocate.CritiqueSummary)
		}
	}

	var vetoed []string
	for _, ev := range a.Evaluations {
		if ev.Vetoed {
			vetoed = append(vetoed, fmt.Sprintf("`%s`（%s）", ev.Candidate.Title, ev.VetoReason))
		}
	}
	if len(vetoed) > 0 {
		fmt.Fprintf(&b, "\n🛡️ **已被 Go 硬约束直接否决**：%s\n", strings.Join(vetoed, "；"))
	}
	return strings.TrimSpace(b.String())
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "{"); idx >= 0 {
		if end := strings.LastIndex(s, "}"); end > idx {
			return s[idx : end+1]
		}
	}
	return s
}
