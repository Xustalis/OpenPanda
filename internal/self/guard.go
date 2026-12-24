// SPDX-License-Identifier: AGPL-3.0-or-later

package self

import (
	"context"
	"errors"
	"strings"
)

type sessionTaintKey struct{}

type sessionTaintState struct {
	domain  string
	tainted bool
}

// WithSessionTaint attaches dual-domain execution taint state onto ctx so
// L3 kernel self-modification (Manager.Mint) enforces anti-hijacking at runtime.
func WithSessionTaint(ctx context.Context, domain string, tainted bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionTaintKey{}, sessionTaintState{
		domain:  strings.TrimSpace(domain),
		tainted: tainted,
	})
}

// SessionTaintFromContext reads the dual-domain taint state attached to ctx.
func SessionTaintFromContext(ctx context.Context) (domain string, tainted bool) {
	if ctx == nil {
		return "acting", false
	}
	if st, ok := ctx.Value(sessionTaintKey{}).(sessionTaintState); ok {
		return st.domain, st.tainted
	}
	return "acting", false
}

// ErrTaintedSelfProposal is returned when a sensing or tainted session attempts
// to invoke L3 kernel self-modification (`panda self propose` or queue writes).
var ErrTaintedSelfProposal = errors.New("self: tainted or sensing session is hard-blocked from proposing L3 kernel patches")

// EvolutionLayer classifies a change along the minimum-blast-radius ladder.
type EvolutionLayer string

const (
	LayerL1Cognition EvolutionLayer = "L1" // Memory, 5 profiles, Cognitive Twin, proactive_policy
	LayerL2Skill     EvolutionLayer = "L2" // SKILL.md workflows, templates, adapters (zero recompile)
	LayerL3Kernel    EvolutionLayer = "L3" // Go/Web source patch sets via internal/self
)

// CheckProposalEligibility enforces the v0.2.0 L3 anti-hijacking rule:
// any session in the sensing domain or carrying untrusted external taint is
// strictly forbidden from proposing or queueing kernel self-modification patches.
func CheckProposalEligibility(domain string, tainted bool) error {
	if tainted || strings.EqualFold(strings.TrimSpace(domain), "sensing") {
		return ErrTaintedSelfProposal
	}
	return nil
}

// RecommendEvolutionLayer applies the Minimum Blast Radius Principle:
// prefer L1 over L2, and L2 over L3; only genuine kernel/protocol/concurrency
// defects justify L3 self-modification.
func RecommendEvolutionLayer(needKind string) EvolutionLayer {
	switch strings.ToLower(strings.TrimSpace(needKind)) {
	case "preference", "tone", "style", "timing", "memory", "decision_weight":
		return LayerL1Cognition
	case "workflow", "site_recipe", "template", "adapter", "skill":
		return LayerL2Skill
	default:
		return LayerL3Kernel
	}
}
