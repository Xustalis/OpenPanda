// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"time"

	"github.com/Xustalis/OpenPanda/internal/commitments"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/security"
)

const commitmentSweepInterval = 5 * time.Minute

// sweepCommitments extracts commitment candidates from recent conversation
// turns, marks overdue items, and writes local follow-up drafts under the
// journal root. Deterministic extraction always runs; when a routed model is
// available and the tempo allows ephemeral_recheck, modelExtractCommitments
// adds implicit promises the regexes miss for conversations whose text
// changed since the last scan. It makes no outbound mail calls and is a no-op
// when sessions are nil; callers still honour tempo/primary guards upstream.
func (r *InnerMindRunner) sweepCommitments(ctx context.Context, now time.Time) {
	if r == nil || r.db == nil || r.cfg.Sessions == nil {
		return
	}
	loop := NewLoopStore(r.db)
	loop.now = r.now
	if paused, err := loop.IsGlobalPaused(ctx); err != nil || paused {
		return
	}
	ledger := defense.NewCommitmentLedger(r.db).WithAudit(func(ctx context.Context, what, target, result, detail string) {
		_ = security.NewAudit(r.db).Record(ctx, security.Entry{
			Who: "commitments", What: what, Target: target, Result: result, Detail: detail,
		})
	})
	sources := commitments.SourcesFromSessions(r.cfg.Sessions, now, 40)
	// Mail summaries arrive as imap_readonly sensory signals collected by
	// SensoryRunner; the latest non-empty round is snapshotted here and turned
	// into extraction sources so promises in mail are captured without a
	// second mailbox poll. Explicit CommitmentSources hooks append afterwards.
	if r.cfg.LatestIMAPSignals != nil {
		if imapSigs := r.cfg.LatestIMAPSignals(); len(imapSigs) > 0 {
			sources = append(sources, commitments.SourcesFromIMAPSignals(imapSigs, now)...)
		}
	}
	if r.cfg.CommitmentSources != nil {
		sources = append(sources, r.cfg.CommitmentSources(ctx, now)...)
	}
	if len(sources) > 0 {
		_, _ = commitments.ExtractAndStore(ctx, r.db, ledger, sources, now)
		r.modelExtractCommitments(ctx, ledger, sources, now)
	}
	loc := r.locale()
	tr := commitments.DraftTranslator(func(key string, pairs ...string) string { return i18n.Tf(loc, key, pairs...) })
	plans, err := commitments.DraftFollowups(ctx, r.db, ledger, now, tr)
	if err != nil || len(plans) == 0 {
		return
	}
	for _, plan := range plans {
		if r.cfg.JournalRoot == "" {
			break
		}
		_, _ = commitments.WriteDraftFile(ctx, r.cfg.JournalRoot, plan, now)
	}
}
