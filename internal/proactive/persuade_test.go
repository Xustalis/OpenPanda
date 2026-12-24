// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestPersuasionConsentRedactionAndRejection(t *testing.T) {
	db := testdb.Open(t)
	st := memory.NewLongTermStore(db)
	ctx := context.Background()

	priv, err := st.UpsertEntry(ctx, memory.Entry{
		Subject:    "user",
		Category:   "personal",
		AttrKey:    "billing_issue",
		Content:    "账单异常 ¥12800，联系 alice@example.com 或 13812345678 查账",
		Visibility: memory.VisibilityPrivate,
	})
	if err != nil {
		t.Fatalf("upsert private: %v", err)
	}
	shared, _ := st.UpsertEntry(ctx, memory.Entry{
		Subject:    "user",
		Category:   "personal",
		AttrKey:    "shared_item",
		Content:    "team shared note",
		Visibility: memory.VisibilityShared,
	})

	var sentMsgs []string
	p := NewPersuader(db, func(_ context.Context, peerID, summary string) error {
		sentMsgs = append(sentMsgs, peerID+":"+summary)
		return nil
	})

	// Shared entry does not trigger persuasion.
	if _, err := p.Propose(ctx, shared.EntryID, "peer-lin", "阿林"); !errors.Is(err, ErrPersuasionNotApplicable) {
		t.Fatalf("shared entry should return ErrPersuasionNotApplicable, got %v", err)
	}

	// Propose sends nothing and explains benefit.
	prop, err := p.Propose(ctx, priv.EntryID, "peer-lin", "阿林")
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}
	if len(sentMsgs) != 0 {
		t.Fatalf("Propose must NEVER send without consent")
	}
	if !strings.Contains(prop.Reason, "阿林") || !prop.Redacted {
		t.Fatalf("proposal should explain benefit with peer name and be redacted: %+v", prop)
	}
	if strings.Contains(prop.ProposedSummary, "alice@example.com") ||
		strings.Contains(prop.ProposedSummary, "13812345678") ||
		strings.Contains(prop.ProposedSummary, "12800") {
		t.Fatalf("deterministic redaction leaked PII: %q", prop.ProposedSummary)
	}

	// Reject leaves zero trace.
	p.Reject(ctx, prop.PersuasionID)
	if err := p.Confirm(ctx, prop.PersuasionID, prop.Digest); !errors.Is(err, ErrPersuasionNotFound) {
		t.Fatalf("rejected persuasion must not be confirmable, got %v", err)
	}
	if len(sentMsgs) != 0 {
		t.Fatalf("rejected persuasion must leave zero sent records")
	}

	// Explicit confirm sends redacted copy only.
	prop2, _ := p.Propose(ctx, priv.EntryID, "peer-lin", "阿林")
	if err := p.Confirm(ctx, prop2.PersuasionID, prop2.Digest); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if len(sentMsgs) != 1 || strings.Contains(sentMsgs[0], "alice@example.com") {
		t.Fatalf("expected 1 redacted message after Confirm, got %v", sentMsgs)
	}
}
