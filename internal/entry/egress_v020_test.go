// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestClientEgressRedactionLedgerAnd429CircuitBreaker(t *testing.T) {
	db := testdb.Open(t)
	ledger := security.NewEgressLedger(db)
	budgets := proactive.NewBudgetManager(db)

	var wireSeen string
	return429 := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if return429 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit"}}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		wireSeen = string(b)
		var req map[string]any
		_ = json.Unmarshal(b, &req)
		w.Header().Set("Content-Type", "application/json")
		// Echo back the placeholder to verify reversible local restoration.
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-1",
			"choices":[{"message":{"role":"assistant","content":"已帮你记下联系方式 〈电话1〉 和 〈邮箱2〉"}}],
			"usage":{"prompt_tokens":120,"completion_tokens":30}
		}`))
	}))
	defer srv.Close()

	client, err := NewClient(config.ModelConfig{
		Provider:   "custom",
		APIType:    config.APITypeOpenAI,
		BaseURL:    srv.URL,
		APIKey:     "test-key",
		Model:      "test-model",
		MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.SetEgressHooks(&EgressHooks{
		Ledger:   ledger,
		Budgets:  budgets,
		Bucket:   proactive.BucketForeground,
		RedactS1: true,
	})

	ctx := context.Background()
	reply, err := client.Complete(ctx, "sys", "请联系 13900139000 或 bob@example.com")
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	// 1. Raw PII must NEVER cross the wire.
	if strings.Contains(wireSeen, "13900139000") || strings.Contains(wireSeen, "bob@example.com") {
		t.Fatalf("S1 PII leaked onto wire payload: %s", wireSeen)
	}
	// 2. Local caller receives restored PII transparently.
	if !strings.Contains(reply, "13900139000") || !strings.Contains(reply, "bob@example.com") {
		t.Fatalf("expected restored PII in reply, got %q", reply)
	}
	// 3. EgressLedger recorded real tokens & redaction flag.
	sum, err := ledger.SummaryLastDays(ctx, 30)
	if err != nil || len(sum) != 1 || sum[0].TotalTokens != 150 || sum[0].RedactedCalls != 1 {
		t.Fatalf("unexpected egress summary: %+v err=%v", sum, err)
	}
	// 4. BudgetManager recorded foreground usage.
	fg, _ := budgets.Status(ctx, proactive.BucketForeground)
	if fg.UsedTodayTokens != 150 {
		t.Fatalf("foreground used=%d, want 150", fg.UsedTodayTokens)
	}

	// 5. Provider 429 immediately silences background organize/work buckets for 24h!
	return429 = true
	_, _ = client.Complete(ctx, "sys", "hello")
	if err := budgets.CanSpend(ctx, proactive.BucketWork, 100); !errors.Is(err, proactive.ErrBucketPaused) {
		t.Fatalf("expected background work bucket paused after foreground 429, got %v", err)
	}
	if err := budgets.CanSpend(ctx, proactive.BucketOrganize, 100); !errors.Is(err, proactive.ErrBucketPaused) {
		t.Fatalf("expected background organize bucket paused after foreground 429, got %v", err)
	}
}

func TestSanitizeOutboundCoversSystemMultiTurnAndBlocks(t *testing.T) {
	c := &Client{}
	c.SetEgressHooks(&EgressHooks{RedactS1: true})
	sys, turns, mapping, meta := c.sanitizeOutboundRequest(
		"Owner contact: owner@example.com",
		[]Turn{
			{Role: "user", Content: "Call 13900139000"},
			{Role: "assistant", Content: "Okay"},
			{Role: "user", Blocks: []ContentBlock{{Type: "tool_result", Content: "Backup phone 13800138000"}}},
		},
	)
	if !meta.redacted || meta.sensitivity != security.SensitivityS1 {
		t.Fatalf("expected S1 redacted meta, got %+v", meta)
	}
	if strings.Contains(sys, "owner@example.com") || strings.Contains(turns[0].Content, "13900139000") || strings.Contains(turns[2].Blocks[0].Content, "13800138000") {
		t.Fatalf("PII leaked: sys=%q t0=%q t2=%q", sys, turns[0].Content, turns[2].Blocks[0].Content)
	}
	if len(mapping) != 3 {
		t.Fatalf("expected 3 unique non-colliding placeholders, got %+v", mapping)
	}
}

func TestClientEgressLedgerRecordsContextSource(t *testing.T) {
	db := testdb.Open(t)
	ledger := security.NewEgressLedger(db)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":2,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	client, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI, BaseURL: srv.URL,
		APIKey: "test-key", Model: "test-model", MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.SetEgressHooks(&EgressHooks{
		Ledger: ledger, Bucket: proactive.BucketForeground,
		Source: "conversation", Purpose: "foreground_ask",
	})

	ctx := security.WithEgressSource(context.Background(), security.EgressSource{Kind: "imap_readonly", ID: "digest"})
	if _, err := client.Complete(ctx, "sys", "hello"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	rows, err := ledger.Recent(context.Background(), 5)
	if err != nil || len(rows) != 1 {
		t.Fatalf("recent rows = %d err=%v, want 1", len(rows), err)
	}
	if rows[0].Source != "imap_readonly" || rows[0].Purpose != "digest" {
		t.Fatalf("ledger row = %+v, want source imap_readonly purpose digest", rows[0])
	}
	// A call without a context source keeps the hook default (conversation).
	if _, err := client.Complete(context.Background(), "sys", "hello"); err != nil {
		t.Fatalf("Complete default: %v", err)
	}
	rows, _ = ledger.Recent(context.Background(), 5)
	for _, row := range rows {
		if row.Purpose == "digest" {
			continue
		}
		if row.Source != "conversation" {
			t.Fatalf("default source = %q, want conversation", row.Source)
		}
	}
}

func TestClientStrictTierRefusesUnredactedS1(t *testing.T) {
	db := testdb.Open(t)
	policy := security.NewEgressPolicy(db, security.NewAudit(db))
	SetDefaultEgressPolicy(policy)
	t.Cleanup(func() { SetDefaultEgressPolicy(nil) })

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	client, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI, BaseURL: srv.URL,
		APIKey: "test-key", Model: "test-model", MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := policy.SetTier(context.Background(), "imap_readonly", security.TierStrict); err != nil {
		t.Fatalf("SetTier: %v", err)
	}

	ctx := security.WithEgressSource(context.Background(), security.EgressSource{Kind: "imap_readonly"})
	// RedactS1 is off: the S1 phone number is not replaced, so a strict source
	// must refuse before the wire.
	if _, err := client.Complete(ctx, "sys", "call "+"13900139000"); !errors.Is(err, security.ErrStrictRequiresRedaction) {
		t.Fatalf("strict unredacted S1: err=%v, want ErrStrictRequiresRedaction", err)
	}
	if requests != 0 {
		t.Fatalf("strict refused call still reached wire: requests=%d", requests)
	}

	// With redaction on, the same payload is scrubbed before egress, so the
	// wire payload is S2 and strict allows it.
	client.SetEgressHooks(&EgressHooks{RedactS1: true})
	if _, err := client.Complete(ctx, "sys", "call "+"13900139000"); err != nil {
		t.Fatalf("strict redacted S1 should be allowed: %v", err)
	}
	if requests != 1 {
		t.Fatalf("requests=%d, want 1 after allowed redacted call", requests)
	}
}

// TestCompleteBoundedStrictRefusesUnredactedS1 closes the path CompleteBounded
// would otherwise leak: it builds its own single-use client and never calls
// sanitizeOutboundRequest, so it cannot claim redaction. A strict source must
// refuse an S1 payload there even with RedactS1 enabled on the parent client.
func TestCompleteBoundedStrictRefusesUnredactedS1(t *testing.T) {
	db := testdb.Open(t)
	policy := security.NewEgressPolicy(db, security.NewAudit(db))
	SetDefaultEgressPolicy(policy)
	t.Cleanup(func() { SetDefaultEgressPolicy(nil) })

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	client, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI, BaseURL: srv.URL,
		APIKey: "test-key", Model: "test-model", MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	client.SetEgressHooks(&EgressHooks{RedactS1: true})
	if err := policy.SetTier(context.Background(), "imap_readonly", security.TierStrict); err != nil {
		t.Fatalf("SetTier: %v", err)
	}
	ctx := security.WithEgressSource(context.Background(), security.EgressSource{Kind: "imap_readonly"})
	if _, err := client.CompleteBounded(ctx, "sys", "email alice@example.com", 100); !errors.Is(err, security.ErrStrictRequiresRedaction) {
		t.Fatalf("CompleteBounded strict unredacted S1: err=%v, want ErrStrictRequiresRedaction", err)
	}
	if requests != 0 {
		t.Fatalf("CompleteBounded strict refusal still reached wire: requests=%d", requests)
	}
}

func TestClientEgressPolicyEnforcedBeforeWire(t *testing.T) {
	db := testdb.Open(t)
	policy := security.NewEgressPolicy(db, security.NewAudit(db))
	SetDefaultEgressPolicy(policy)
	t.Cleanup(func() { SetDefaultEgressPolicy(nil) })

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	client, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI, BaseURL: srv.URL,
		APIKey: "test-key", Model: "test-model", MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Paused provider refuses before any HTTP request is sent.
	if err := policy.SetPause(context.Background(), security.ScopeProvider, "custom", true, "test"); err != nil {
		t.Fatalf("SetPause: %v", err)
	}
	if _, err := client.Complete(context.Background(), "sys", "hello"); !errors.Is(err, security.ErrEgressPaused) {
		t.Fatalf("paused provider: err=%v, want ErrEgressPaused", err)
	}
	if requests != 0 {
		t.Fatalf("paused provider still reached wire: requests=%d", requests)
	}
	_ = policy.SetPause(context.Background(), security.ScopeProvider, "custom", false, "")

	// local_only source refuses a cloud endpoint, allows a loopback endpoint.
	if err := policy.SetTier(context.Background(), "imap_readonly", security.TierLocalOnly); err != nil {
		t.Fatalf("SetTier: %v", err)
	}
	remote, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI, BaseURL: "https://api.example.invalid/v1",
		APIKey: "test-key", Model: "test-model", MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient remote: %v", err)
	}
	ctx := security.WithEgressSource(context.Background(), security.EgressSource{Kind: "imap_readonly"})
	if _, err := remote.Complete(ctx, "sys", "hello"); !errors.Is(err, security.ErrEgressLocalOnly) {
		t.Fatalf("local_only cloud: err=%v, want ErrEgressLocalOnly", err)
	}
	// Loopback httptest endpoint counts as local and is allowed.
	if _, err := client.Complete(ctx, "sys", "hello"); err != nil {
		t.Fatalf("local_only loopback: %v", err)
	}

	// Global pause blocks everything, including a local model.
	if err := policy.SetPause(context.Background(), security.ScopeGlobal, "*", true, "stop"); err != nil {
		t.Fatalf("SetPause global: %v", err)
	}
	if _, err := client.Complete(context.Background(), "sys", "hello"); !errors.Is(err, security.ErrEgressPaused) {
		t.Fatalf("global pause: err=%v, want ErrEgressPaused", err)
	}
}

func TestCompleteBoundedEnforcesEgressGate(t *testing.T) {
	db := testdb.Open(t)
	policy := security.NewEgressPolicy(db, security.NewAudit(db))
	SetDefaultEgressPolicy(policy)
	t.Cleanup(func() { SetDefaultEgressPolicy(nil) })

	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()

	client, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI, BaseURL: srv.URL,
		APIKey: "test-key", Model: "test-model", MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if err := policy.SetPause(context.Background(), security.ScopeProvider, "custom", true, "test"); err != nil {
		t.Fatalf("SetPause: %v", err)
	}
	if _, err := client.CompleteBounded(context.Background(), "sys", "user", 100); !errors.Is(err, security.ErrEgressPaused) {
		t.Fatalf("paused provider: err=%v, want ErrEgressPaused", err)
	}
	if requests != 0 {
		t.Fatalf("CompleteBounded reached wire while paused: requests=%d", requests)
	}
	_ = policy.SetPause(context.Background(), security.ScopeProvider, "custom", false, "")

	if err := policy.SetTier(context.Background(), "imap_readonly", security.TierLocalOnly); err != nil {
		t.Fatalf("SetTier: %v", err)
	}
	remote, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI, BaseURL: "https://api.example.invalid/v1",
		APIKey: "test-key", Model: "test-model", MaxRetries: 0,
	})
	if err != nil {
		t.Fatalf("NewClient remote: %v", err)
	}
	ctx := security.WithEgressSource(context.Background(), security.EgressSource{Kind: "imap_readonly"})
	if _, err := remote.CompleteBounded(ctx, "sys", "user", 100); !errors.Is(err, security.ErrEgressLocalOnly) {
		t.Fatalf("local_only cloud: err=%v, want ErrEgressLocalOnly", err)
	}

	if _, err := client.CompleteBounded(context.Background(), "sys", "user", 100); err != nil {
		t.Fatalf("allowed local CompleteBounded: %v", err)
	}
	if requests != 1 {
		t.Fatalf("allowed CompleteBounded requests=%d, want 1", requests)
	}
}
