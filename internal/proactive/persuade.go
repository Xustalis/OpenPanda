// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/google/uuid"
)

var (
	ErrPersuasionNotApplicable = errors.New("proactive/persuade: persuasion applies only to private entries")
	ErrPersuasionNotFound      = errors.New("proactive/persuade: persuasion proposal not found")
)

var (
	redactEmailRe  = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	redactPhoneRe  = regexp.MustCompile(`\b1[3-9]\d{9}\b|\b\d{3}[-.\s]\d{3,4}[-.\s]\d{4}\b`)
	redactAmountRe = regexp.MustCompile(`[¥$€£]\s?\d[\d,]*(?:\.\d+)?|\d[\d,]*(?:\.\d+)?\s?(?:元|万元|美元|USD|CNY)`)
	redactAcctRe   = regexp.MustCompile(`\b\d{10,20}\b`)
)

// Persuasion represents a pending proposal asking the user for explicit consent
// before sharing a deterministically redacted copy of a private matter with a
// helpful mesh peer.
type Persuasion struct {
	PersuasionID    string `json:"persuasion_id"`
	EntryID         string `json:"entry_id"`
	PeerID          string `json:"peer_id"`
	PeerName        string `json:"peer_name"`
	Reason          string `json:"reason"`
	ProposedSummary string `json:"proposed_summary"`
	Redacted        bool   `json:"redacted"`
}

// Persuader manages the consent-first persuasion flow for private entries.
type Persuader struct {
	store  *memory.LongTermStore
	sender func(ctx context.Context, peerID, summary string) error

	mu      sync.Mutex
	pending map[string]Persuasion
}

func NewPersuader(db *sql.DB, sender func(ctx context.Context, peerID, summary string) error) *Persuader {
	return &Persuader{
		store:   memory.NewLongTermStore(db),
		sender:  sender,
		pending: make(map[string]Persuasion),
	}
}

// DeterministicRedact removes emails, phone numbers, currency amounts, and long
// account numbers using deterministic regex rules (zero LLM calls).
func DeterministicRedact(s string) string {
	out := redactEmailRe.ReplaceAllString(s, "[已脱敏邮箱]")
	out = redactPhoneRe.ReplaceAllString(out, "[已脱敏电话]")
	out = redactAmountRe.ReplaceAllString(out, "[已脱敏金额]")
	out = redactAcctRe.ReplaceAllString(out, "[已脱敏账号]")
	return strings.TrimSpace(out)
}

// Propose builds a persuasion proposal for a private entry without sending
// anything over the network. Non-private (e.g. shared) entries are rejected.
func (p *Persuader) Propose(ctx context.Context, entryID, peerID, peerName string) (Persuasion, error) {
	e, err := p.store.GetEntry(ctx, entryID)
	if err != nil {
		return Persuasion{}, err
	}
	if e.Visibility != memory.VisibilityPrivate {
		return Persuasion{}, ErrPersuasionNotApplicable
	}
	if strings.TrimSpace(peerName) == "" {
		peerName = peerID
	}
	redacted := DeterministicRedact(e.Content)
	prop := Persuasion{
		PersuasionID:    "prs-" + uuid.NewString(),
		EntryID:         e.EntryID,
		PeerID:          peerID,
		PeerName:        peerName,
		Reason:          fmt.Sprintf("我知道你让我保密，但这事拉上 @%s 一起查会快很多，我只把脱敏后的技术/摘要部分发给它，可以吗？", peerName),
		ProposedSummary: redacted,
		Redacted:        true,
	}
	p.mu.Lock()
	p.pending[prop.PersuasionID] = prop
	p.mu.Unlock()
	return prop, nil
}

// Confirm sends the deterministically redacted copy ONLY after explicit user
// consent, running AssertNoPrivate right before dispatch.
func (p *Persuader) Confirm(ctx context.Context, persuasionID string) error {
	p.mu.Lock()
	prop, ok := p.pending[persuasionID]
	p.mu.Unlock()
	if !ok {
		return ErrPersuasionNotFound
	}
	if err := memory.AssertNoPrivate([]memory.OutboundRow{{
		Kind:       "persuasion_copy",
		ID:         prop.PersuasionID,
		Visibility: memory.VisibilityPersonalCircle,
		Content:    prop.ProposedSummary,
	}}); err != nil {
		return err
	}
	if p.sender != nil {
		if err := p.sender(ctx, prop.PeerID, prop.ProposedSummary); err != nil {
			// The consent stands until it has been acted on: dropping the
			// proposal on a failed send would lose the user's yes with no way
			// to retry it.
			return err
		}
	}
	p.mu.Lock()
	delete(p.pending, persuasionID)
	p.mu.Unlock()
	return nil
}

// Reject cancels a pending persuasion proposal leaving zero sent trace.
func (p *Persuader) Reject(_ context.Context, persuasionID string) {
	p.mu.Lock()
	delete(p.pending, persuasionID)
	p.mu.Unlock()
}
