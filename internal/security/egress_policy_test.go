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

// TestEgressPolicyChatAliasCoversConversation locks the source-name fold:
// the entry hook books foreground calls as "conversation" while the policy
// vocabulary (and the console) calls the same origin "chat". Pausing either
// name must stop both.
func TestEgressPolicyChatAliasCoversConversation(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	p := NewEgressPolicy(db, nil)
	if err := p.SetPause(ctx, ScopeSource, "chat", true, "private"); err != nil {
		t.Fatalf("pause chat: %v", err)
	}
	dec, err := p.Decide(ctx, EgressCall{Source: "conversation", Provider: "deepseek"})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if dec.Allowed || dec.Err() != ErrEgressPaused {
		t.Fatalf("pausing chat left conversation egress allowed: %+v", dec)
	}
	if !p.PausedForSource(ctx, "conversation") {
		t.Fatal("PausedForSource(conversation) = false while chat is paused")
	}
	// A tier set for either name is read by the other.
	if err := p.SetTier(ctx, "chat", TierStrict); err != nil {
		t.Fatalf("set tier chat: %v", err)
	}
	if got := p.TierOf(ctx, "conversation"); got != TierStrict {
		t.Fatalf("TierOf(conversation) = %q, want strict", got)
	}
	// Writing the pause under the legacy name must reach the canonical one.
	if err := p.SetPause(ctx, ScopeSource, "conversation", true, "legacy"); err != nil {
		t.Fatalf("pause conversation: %v", err)
	}
	if dec, _ := p.Decide(ctx, EgressCall{Source: "chat", Provider: "deepseek"}); dec.Allowed {
		t.Fatalf("SetPause(conversation) left chat egress allowed: %+v", dec)
	}
}

// TestEgressPolicyStrictTierRequiresRedaction locks what `strict` means:
// the source may still use the cloud, but only when the payload left the host
// already redacted. An S1 payload that was not redacted is refused with the
// strict sentinel (and audited), an S2 payload passes, a local model is not
// restricted, and an S0 payload is refused even to a local model.
func TestEgressPolicyStrictTierRequiresRedaction(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	audit := NewAudit(db)
	p := NewEgressPolicy(db, audit)
	if err := p.SetTier(ctx, "imap_readonly", TierStrict); err != nil {
		t.Fatalf("set tier: %v", err)
	}

	unredacted, err := p.Decide(ctx, EgressCall{
		Source: "imap_readonly", Provider: "openai", Sensitivity: SensitivityS1,
	})
	if err != nil {
		t.Fatalf("decide unredacted: %v", err)
	}
	if unredacted.Allowed || unredacted.Tier != TierStrict || unredacted.Err() != ErrStrictRequiresRedaction {
		t.Fatalf("strict unredacted S1 = %+v, want refused with ErrStrictRequiresRedaction", unredacted)
	}

	clean, err := p.Decide(ctx, EgressCall{
		Source: "imap_readonly", Provider: "openai", Sensitivity: SensitivityS2,
	})
	if err != nil || !clean.Allowed {
		t.Fatalf("strict S2 refused: %+v err=%v", clean, err)
	}

	// An unredacted S1 payload is refused regardless of the target: strict
	// means "leaves the machine with redaction applied", and the gate cannot
	// tell a loopback endpoint from a cloud one to relax that.
	local, err := p.Decide(ctx, EgressCall{
		Source: "imap_readonly", Provider: "ollama", Sensitivity: SensitivityS1, LocalModel: true,
	})
	if err != nil || local.Allowed || local.Err() != ErrStrictRequiresRedaction {
		t.Fatalf("strict S1 local = %+v err=%v, want ErrStrictRequiresRedaction", local, err)
	}

	secret, err := p.Decide(ctx, EgressCall{
		Source: "imap_readonly", Provider: "ollama", Sensitivity: SensitivityS0, LocalModel: true,
	})
	if err != nil || secret.Allowed || secret.Err() != ErrS0Blocked {
		t.Fatalf("strict S0 local = %+v err=%v, want ErrS0Blocked", secret, err)
	}

	entries, _ := audit.Entries(ctx)
	if len(entries) != 3 {
		t.Fatalf("audit rows = %d, want 3 (strict S1 cloud + strict S1 local + strict S0 refusals)", len(entries))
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

func TestEgressPolicyFailClosedAndS0AllTiers(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	audit := NewAudit(db)
	p := NewEgressPolicy(db, audit)

	// S0 must be refused for cloud calls across all tiers, while local model
	// calls stay on the host under standard/local_only (strict still refuses).
	if err := p.SetTier(ctx, "local_src", TierLocalOnly); err != nil {
		t.Fatalf("set tier: %v", err)
	}
	for _, tc := range []EgressCall{
		{Source: "chat", Provider: "openai", Sensitivity: SensitivityS0, LocalModel: false},
		{Source: "local_src", Provider: "openai", Sensitivity: SensitivityS0, LocalModel: false},
	} {
		dec, err := p.Decide(ctx, tc)
		if err != nil {
			t.Fatalf("Decide(%+v) err = %v", tc, err)
		}
		if dec.Allowed || dec.Err() != ErrS0Blocked {
			t.Fatalf("Decide(%+v) = %+v, want refused ErrS0Blocked", tc, dec)
		}
	}
	for _, tc := range []EgressCall{
		{Source: "chat", Provider: "ollama", Sensitivity: SensitivityS0, LocalModel: true},
		{Source: "local_src", Provider: "ollama", Sensitivity: SensitivityS0, LocalModel: true},
	} {
		dec, err := p.Decide(ctx, tc)
		if err != nil {
			t.Fatalf("Decide(%+v) err = %v", tc, err)
		}
		if !dec.Allowed {
			t.Fatalf("Decide(%+v) = %+v, want allowed for local model", tc, dec)
		}
	}

	// DB error must fail closed in TierOf and Decide.
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	if got := p.TierOf(ctx, "chat"); got != TierLocalOnly {
		t.Fatalf("TierOf on DB error = %q, want %q", got, TierLocalOnly)
	}
	dec, err := p.Decide(ctx, EgressCall{Source: "chat", Provider: "openai"})
	if err == nil || dec.Allowed || dec.Tier != TierLocalOnly {
		t.Fatalf("Decide on DB error = (%+v, %v), want refused local_only + error", dec, err)
	}
}
