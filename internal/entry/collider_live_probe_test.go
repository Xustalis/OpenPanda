// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

// TestLiveColliderProbe runs two controlled LLMColliderModel calls against the
// local user's configured model when OPENPANDA_LIVE_PROBE=1 is set, recording
// real latency, silence behavior, and token usage for Phase 0 cost calibration.
func TestLiveColliderProbe(t *testing.T) {
	if os.Getenv("OPENPANDA_LIVE_PROBE") != "1" {
		t.Skip("set OPENPANDA_LIVE_PROBE=1 to run live LLM collider probe")
	}
	security.SanitizeLocalProxyEnv()
	cfgPath := os.Getenv("OPENPANDA_CONFIG")
	if cfgPath == "" {
		home, _ := os.UserHomeDir()
		cfgPath = filepath.Join(home, "Library", "Application Support", "openpanda", "config.yaml")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	client, err := NewClient(cfg.Model)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Logf("Provider=%s Model=%s", client.Provider(), client.ModelName())

	m := memory.NewLLMColliderModel(func() memory.PromptCompleter { return client })
	unresolved := []memory.UnresolvedItem{
		{ID: "u-memory", Question: "Can pure-Go SQLite FTS5 + int8 vectors sustain 10 years of personal memory on a 2GB edge node?", Weight: 1.0},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Case 1: Unrelated fragments -> expect silence
	t0 := time.Now()
	u0 := client.Usage()
	r1, err := m.Collide(ctx, unresolved, []string{
		"Bought groceries and walked 30 minutes after dinner.",
		"Fixed a CSS button alignment issue in the sidebar.",
	})
	u1 := client.Usage()
	if err != nil {
		t.Fatalf("case1 collide: %v", err)
	}
	t.Logf("Case1 (unrelated): latency=%dms silent=%v conf=%.2f in=%d out=%d est_usd=%.6f",
		time.Since(t0).Milliseconds(), r1.Silent, r1.Confidence,
		u1.InputTokens-u0.InputTokens, u1.OutputTokens-u0.OutputTokens,
		client.EstimateCost(u1.InputTokens-u0.InputTokens, u1.OutputTokens-u0.OutputTokens))

	// Case 2: Relevant fragment -> expect structured insight
	t1 := time.Now()
	r2, err := m.Collide(ctx, unresolved, []string{
		"Ran modernc.org/sqlite FTS5 + 1536-dim int8 benchmark at 10-year scale: DB 55.17MB, heap delta 0.03MB, two-stage hybrid P95 3.79ms.",
	})
	u2 := client.Usage()
	if err != nil {
		t.Fatalf("case2 collide: %v", err)
	}
	t.Logf("Case2 (relevant):  latency=%dms silent=%v conf=%.2f in=%d out=%d est_usd=%.6f insight=%q",
		time.Since(t1).Milliseconds(), r2.Silent, r2.Confidence,
		u2.InputTokens-u1.InputTokens, u2.OutputTokens-u1.OutputTokens,
		client.EstimateCost(u2.InputTokens-u1.InputTokens, u2.OutputTokens-u1.OutputTokens),
		r2.InsightMD)
}
