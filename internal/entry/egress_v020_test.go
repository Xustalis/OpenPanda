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
