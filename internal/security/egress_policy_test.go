// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestEgressPolicyPauseRefusesAndAudits locks the pause contract: a paused
// provider, source or the global switch refuses the call and leaves an audit
// row. Nothing is ever silently sent.
func TestEgressPolicyPauseRefusesAndAudits(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	audit := NewAudit(db)
	p := NewEgressPolicy(db, audit)

	if err := p.SetPause(ctx, ScopeProvider, "deepseek", true, "user paused"); err != nil {
		t.Fatalf("pause provider: %v", err)
	}
	if err := p.SetPause(ctx, ScopeSource, "imap_mail", true, "noisy"); err != nil {
		t.Fatalf("pause source: %v", err)
	}

	tests := []struct {
		name      string
		call      EgressCall
		wantScope string
	}{
		{"paused provider", EgressCall{Source: "chat", Provider: "deepseek", Purpose: "reply"}, ScopeProvider},
		{"paused source", EgressCall{Source: "imap_mail", Provider: "openai", Purpose: "digest"}, ScopeSource},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := p.Decide(ctx, tc.call)
			if err != nil {
				t.Fatalf("decide: %v", err)
			}
			if dec.Allowed {
				t.Fatalf("call was allowed, want refused")
			}
			if dec.Scope != tc.wantScope {
				t.Fatalf("scope = %q, want %q", dec.Scope, tc.wantScope)
			}
			if dec.Err() == nil {
				t.Fatalf("refusal carried no sentinel error")
			}
		})
	}

	entries, err := audit.Entries(ctx)
	if err != nil {
		t.Fatalf("audit entries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("audit rows = %d, want 2 (one per refusal)", len(entries))
	}
	for _, e := range entries {
		if e.Result != "denied" {
			t.Fatalf("audit result = %q, want denied", e.Result)
		}
	}

	// Resuming clears the refusal without touching the audit trail.
	if err := p.SetPause(ctx, ScopeProvider, "deepseek", false, ""); err != nil {
		t.Fatalf("resume provider: %v", err)
	}
	dec, err := p.Decide(ctx, EgressCall{Source: "chat", Provider: "deepseek"})
	if err != nil || !dec.Allowed {
		t.Fatalf("resumed provider: allowed=%v err=%v", dec.Allowed, err)
	}
}

// TestEgressPolicyGlobalPauseRefusesEverything covers the one-click global
// switch, which outranks every per-scope row.
func TestEgressPolicyGlobalPauseRefusesEverything(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	p := NewEgressPolicy(db, NewAudit(db))

	if err := p.SetPause(ctx, ScopeGlobal, ScopeGlobalValue, true, "incident"); err != nil {
		t.Fatalf("global pause: %v", err)
	}
	dec, err := p.Decide(ctx, EgressCall{Source: "chat", Provider: "openai", LocalModel: true})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if dec.Allowed || dec.Scope != ScopeGlobal {
		t.Fatalf("global pause: allowed=%v scope=%q, want refused/global", dec.Allowed, dec.Scope)
	}
}

// TestEgressPolicyLocalOnlyTier pins the local_only rule: a cloud model is
// refused and audited, a local model is allowed and still carries the
// capability-downgrade note.
func TestEgressPolicyLocalOnlyTier(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	audit := NewAudit(db)
	p := NewEgressPolicy(db, audit)

	if err := p.SetTier(ctx, "imap_mail", TierLocalOnly); err != nil {
		t.Fatalf("set tier: %v", err)
	}
	if got := p.TierOf(ctx, "imap_mail"); got != TierLocalOnly {
		t.Fatalf("tier = %q, want %q", got, TierLocalOnly)
	}

	dec, err := p.Decide(ctx, EgressCall{Source: "imap_mail", Provider: "openai", LocalModel: false})
	if err != nil {
		t.Fatalf("decide cloud: %v", err)
	}
	if dec.Allowed {
		t.Fatalf("local_only source reached a cloud model")
	}
	if dec.Tier != TierLocalOnly {
		t.Fatalf("decision tier = %q, want %q", dec.Tier, TierLocalOnly)
	}
	entries, err := audit.Entries(ctx)
	if err != nil || len(entries) != 1 {
		t.Fatalf("audit rows = %d err=%v, want 1", len(entries), err)
	}

	local, err := p.Decide(ctx, EgressCall{Source: "imap_mail", Provider: "ollama", LocalModel: true})
	if err != nil {
		t.Fatalf("decide local: %v", err)
	}
	if !local.Allowed {
		t.Fatalf("local_only source refused a local model: %s", local.Reason)
	}
	if local.Note == "" {
		t.Fatalf("local_only decision carried no capability-downgrade note")
	}

	// An unlisted source keeps the default tier and is unaffected.
	if got := p.TierOf(ctx, "chat"); got != TierStandard {
		t.Fatalf("default tier = %q, want %q", got, TierStandard)
	}
	if err := p.SetTier(ctx, "imap_mail", "bogus"); err == nil {
		t.Fatalf("invalid tier was accepted")
	}
}

// TestEgressPolicySummaryAggregatesLedger locks the 30-day read path over
// egress_ledger: row counts, tokens and whether redaction was applied, per
// provider and per source, with rows outside the window excluded.
func TestEgressPolicySummaryAggregatesLedger(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	led := NewEgressLedger(db)
	now := time.Now()

	rows := []EgressEntry{
		{Source: "imap_mail", Provider: "deepseek", Tokens: 100, RedactionApplied: true, At: now.Add(-24 * time.Hour).Unix()},
		{Source: "imap_mail", Provider: "deepseek", Tokens: 50, RedactionApplied: false, At: now.Add(-2 * time.Hour).Unix()},
		{Source: "chat", Provider: "openai", Tokens: 900, RedactionApplied: true, At: now.Add(-time.Hour).Unix()},
		{Source: "chat", Provider: "openai", Tokens: 9999, RedactionApplied: false, At: now.Add(-40 * 24 * time.Hour).Unix()},
	}
	for i, e := range rows {
		if err := led.Record(ctx, e); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}

	p := NewEgressPolicy(db, NewAudit(db))
	sum, err := p.Summary(ctx, 30)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if sum.Days != 30 {
		t.Fatalf("days = %d, want 30", sum.Days)
	}

	prov := map[string]EgressScopeSummary{}
	for _, s := range sum.Providers {
		prov[s.Name] = s
	}
	if got := prov["deepseek"]; got.Rows != 2 || got.Tokens != 150 || got.RedactedRows != 1 || !got.RedactionApplied {
		t.Fatalf("deepseek provider summary = %+v, want rows=2 tokens=150 redacted=1", got)
	}
	if got := prov["openai"]; got.Rows != 1 || got.Tokens != 900 || got.RedactedRows != 1 {
		t.Fatalf("openai provider summary = %+v, want rows=1 tokens=900 redacted=1 (40-day row must be excluded)", got)
	}

	src := map[string]EgressScopeSummary{}
	for _, s := range sum.Sources {
		src[s.Name] = s
	}
	if got := src["imap_mail"]; got.Rows != 2 || got.Tokens != 150 || got.RedactedRows != 1 {
		t.Fatalf("imap_mail source summary = %+v, want rows=2 tokens=150 redacted=1", got)
	}
	if got := src["chat"]; got.Rows != 1 || got.Tokens != 900 {
		t.Fatalf("chat source summary = %+v, want rows=1 tokens=900", got)
	}
}
