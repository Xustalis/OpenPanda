// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"time"

	"github.com/Xustalis/OpenPanda/internal/commitments"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// commitmentExtractPurpose is the autonomy purpose the model-assisted
// commitment pass runs under. It is allowed at tempo=light (the same tier
// that guards the sweep itself) and draws from its slot bucket, so a
// configured daily ceiling, model pool cap and active-hours window still
// bound it.
const commitmentExtractPurpose = "ephemeral_recheck"

// modelExtractCommitments asks the routed model to find implicit commitments
// the deterministic extractor missed. It is strictly optional: with no router,
// a tempo that forbids the purpose, a paused or restricted source, or a
// refused call the deterministic sweep stands and the source is retried later.
func (r *InnerMindRunner) modelExtractCommitments(ctx context.Context, ledger *defense.CommitmentLedger, sources []commitments.Source, now time.Time) {
	if r == nil || r.cfg.ResolveRouter == nil || len(sources) == 0 {
		return
	}
	router := r.cfg.ResolveRouter()
	if router == nil {
		return
	}
	gate := r.activeTempoGate()
	if gate == nil || !gate.Allow(commitmentExtractPurpose) {
		return
	}
	policy := security.NewEgressPolicy(r.db, nil)
	slot := router.SlotFor(commitmentExtractPurpose)
	skip := func(src commitments.Source) bool {
		// A source pinned local_only must not reach a cloud-only model: the
		// entry gate would refuse it too, but skipping here avoids a refusal
		// every sweep for a rule the user set on purpose.
		return policy.TierOf(ctx, src.Kind) == security.TierLocalOnly && router.UsesFallback(slot) && !router.FallbackIsLocal()
	}
	_, _ = commitments.ExtractAndStoreWithModel(ctx, r.db, ledger, sources, now,
		router.PurposeClient(commitmentExtractPurpose), commitments.ModelExtractionOptions{
			SkipSource: skip,
		})
}
