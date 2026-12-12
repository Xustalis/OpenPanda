// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubThoughtLLM struct {
	resp string
}

func (s stubThoughtLLM) Complete(_ context.Context, _, _ string) (string, error) {
	return s.resp, nil
}

func TestThoughtFrameEmergentDiscoveryAndStrategicHorizon(t *testing.T) {
	db := testdb.Open(t)
	vault := memory.NewVault(t.TempDir())
	ctx := context.Background()

	tf := NewThoughtFrameEngine(db, vault)

	// 1. Emergent discovery from unmatched Obsidian/email signals (no pre-registered Intent!).
	discovered, ok, err := tf.DiscoverEmergentIntent(ctx, []intake.SensorySignal{
		{
			Source:     "workspace",
			Title:      "2026全国机器人创新大赛笔记.md",
			Snippet:    "准备报名 2026 全国机器人大赛，需关注官网红头文件与华东赛区确认通知。",
			URL:        "/vault/competition.md",
			Tainted:    true,
			ObservedAt: time.Now(),
		},
	}, stubThoughtLLM{resp: `{
		"action": "discover_concern",
		"title": "2026全国机器人创新大赛筹备",
		"horizon": "quarter",
		"north_star": "按期完成报名、技术方案与赛区现场答辩",
		"opportunity_patterns": ["机器人大赛", "红头文件", "华东赛区"],
		"suggested_watch_url": "https://contest.example.org/notices",
		"confidence": 0.89
	}`})
	if err != nil || !ok || discovered == nil {
		t.Fatalf("expected emergent intent discovered, ok=%v err=%v", ok, err)
	}
	if discovered.Origin != intent.OriginEmergent || len(discovered.OpportunityPatterns) != 3 {
		t.Fatalf("unexpected discovered intent: %+v", discovered)
	}

	// 2. Strategic Horizon digestion from RSS macro feed updates WORLDVIEW.md and emits alert card.
	acted, err := tf.DigestMacroSignals(ctx, []intake.SensorySignal{
		{
			Source:  "rss_macro",
			Title:   "[AIWeekly] On-device WebGPU & Local Agent Runtime Breakthrough",
			Snippet: "Major shift toward local-first personal agents with shared browser spaces.",
			URL:     "https://example.com/breakthrough",
			Tainted: true,
		},
	}, stubThoughtLLM{resp: `{
		"action": "strategic_alert",
		"affected_campaign_id": "` + discovered.ID + `",
		"strategic_insight": "端侧本地智能体运行时成为今年赛道焦点，建议在比赛方案中突出本地零依赖与人机共驾优势。",
		"worldview_topic": "edge_agent_shift",
		"worldview_stance": "端侧本地优先运行时正成为个人智能体主战场",
		"confidence": 0.86
	}`})
	if err != nil || !acted {
		t.Fatalf("expected strategic horizon action, acted=%v err=%v", acted, err)
	}

	// An external macro observation is staged as an untrusted candidate: it can
	// be read as an observation, never promoted into the curated worldview.
	var staged int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate' AND origin_class = 'untrusted' AND payload_json LIKE '%edge_agent_shift%'`).Scan(&staged); err != nil {
		t.Fatal(err)
	}
	if staged != 1 {
		t.Fatalf("expected one untrusted worldview candidate, got %d", staged)
	}
	wvDoc, err := vault.ReadProfile("WORLDVIEW.md")
	if err != nil || strings.Contains(wvDoc.Content, "edge_agent_shift") {
		t.Fatalf("WORLDVIEW.md must stay untouched until consolidation: err=%v content=%s", err, wvDoc.Content)
	}
	cards, err := NewLoopStore(db).ListPendingCards(ctx, 10)
	if err != nil || len(cards) < 2 {
		t.Fatalf("expected both emergent_discovery and strategic_horizon cards, got %+v", cards)
	}
}
