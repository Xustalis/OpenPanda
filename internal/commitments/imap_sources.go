// SPDX-License-Identifier: AGPL-3.0-or-later

package commitments

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intake"
)

// SourcesFromIMAPSignals converts one IMAP summary round into commitment
// extraction sources. Every non-empty imap_readonly summary becomes a tainted
// source. Counterparty is left empty so the extractor derives it from the
// message text (or falls back to 对方); the Title is preserved in the text so
// subject-line promises are scanned too.
func SourcesFromIMAPSignals(signals []intake.SensorySignal, now time.Time) []Source {
	out := make([]Source, 0, len(signals))
	seen := make(map[string]bool, len(signals))
	for _, sig := range signals {
		if !strings.EqualFold(strings.TrimSpace(sig.Source), "imap_readonly") {
			continue
		}
		text := strings.TrimSpace(sig.Title + "\n" + sig.Snippet)
		if text == "" {
			continue
		}
		ref := strings.TrimSpace(sig.ID)
		if ref == "" {
			ref = strings.TrimSpace(sig.Hash)
		}
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, Source{
			Kind:      "imap_readonly",
			Ref:       ref,
			Text:      text,
			Tainted:   true,
			Timestamp: now,
		})
	}
	return out
}

// ExtractAndStoreIMAP runs one commitment extraction sweep for the given IMAP
// summary signals and then drafts follow-ups for overdue/waiting commitments,
// honouring the imap_readonly pause switch. It is the single reusable entry
// point for daemon/web wiring and tests.
func ExtractAndStoreIMAP(ctx context.Context, db *sql.DB, ledger *defense.CommitmentLedger, signals []intake.SensorySignal, journalRoot string, now time.Time) ([]defense.Commitment, []FollowupPlan, error) {
	srcs := SourcesFromIMAPSignals(signals, now)
	var recorded []defense.Commitment
	if len(srcs) > 0 {
		out, err := ExtractAndStore(ctx, db, ledger, srcs, now)
		if err != nil {
			return recorded, nil, err
		}
		recorded = out
	}
	plans, derr := DraftFollowups(ctx, db, ledger, now)
	if derr != nil {
		return recorded, nil, derr
	}
	for _, plan := range plans {
		if strings.TrimSpace(journalRoot) == "" {
			break
		}
		_, _ = WriteDraftFile(ctx, journalRoot, plan, now)
	}
	return recorded, plans, nil
}
