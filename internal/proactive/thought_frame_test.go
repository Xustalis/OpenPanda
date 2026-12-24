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
		t.Fatalf("expected emergent intent proposed, ok=%v err=%v", ok, err)
	}
	if discovered.Origin != intent.OriginEmergent || discovered.Status != "proposed" || len(discovered.OpportunityPatterns) != 3 {
		t.Fatalf("unexpected proposed intent: %+v", discovered)
	}
	// Untrusted signals must NOT auto-create an active intent before user acceptance.
	if activeBefore, err := intent.NewStore(db).List(ctx, intent.StatusActive, 10); err != nil || len(activeBefore) != 0 {
		t.Fatalf("expected 0 active intents before user confirmation, got %+v err=%v", activeBefore, err)
	}

	// Accepting the emergent_discovery card materializes the proposed intent.
	pendingAfterDiscover, err := NewLoopStore(db).ListPendingCards(ctx, 10)
	if err != nil || len(pendingAfterDiscover) != 1 || pendingAfterDiscover[0].Kind != "emergent_discovery" {
		t.Fatalf("expected 1 emergent_discovery card, got %+v err=%v", pendingAfterDiscover, err)
	}
	if err := NewLoopStore(db).ResolveCard(ctx, pendingAfterDiscover[0].CardID, "accepted"); err != nil {
		t.Fatalf("ResolveCard accept: %v", err)
	}
	activeAfter, err := intent.NewStore(db).List(ctx, intent.StatusActive, 10)
	if err != nil || len(activeAfter) != 1 || activeAfter[0].Title != discovered.Title {
		t.Fatalf("expected proposed intent materialized after accept, got %+v err=%v", activeAfter, err)
	}

	// 2. Strategic Horizon digestion from RSS macro feed emits an alert card
	// without mutating WORLDVIEW.md or staging worldview beliefs automatically.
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
		"affected_campaign_id": "` + activeAfter[0].ID + `",
		"strategic_insight": "端侧本地智能体运行时成为今年赛道焦点，建议在比赛方案中突出本地零依赖与人机共驾优势。",
		"worldview_topic": "edge_agent_shift",
		"worldview_stance": "端侧本地优先运行时正成为个人智能体主战场",
		"confidence": 0.86
	}`})
	if err != nil || !acted {
		t.Fatalf("expected strategic horizon action, acted=%v err=%v", acted, err)
	}

	var staged int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate' AND payload_json LIKE '%edge_agent_shift%'`).Scan(&staged); err != nil {
		t.Fatal(err)
	}
	if staged != 0 {
		t.Fatalf("untrusted RSS must not stage worldview candidates, got %d", staged)
	}
	wvDoc, err := vault.ReadProfile("WORLDVIEW.md")
	if err != nil || strings.Contains(wvDoc.Content, "edge_agent_shift") {
		t.Fatalf("WORLDVIEW.md must stay untouched by untrusted RSS: err=%v content=%s", err, wvDoc.Content)
	}
	cards, err := NewLoopStore(db).ListPendingCards(ctx, 10)
	if err != nil || len(cards) != 1 || cards[0].Kind != "strategic_horizon" {
		t.Fatalf("expected strategic_horizon card, got %+v", cards)
	}
}

func TestThoughtFrameSleepDoesNotActAndPolicyFeedbackSuppresses(t *testing.T) {
	db := testdb.Open(t)
	vault := memory.NewVault(t.TempDir())
	ctx := context.Background()
	tf := NewThoughtFrameEngine(db, vault)

	// action=sleep with worldview fields must do nothing at all.
	acted, err := tf.DigestMacroSignals(ctx, []intake.SensorySignal{
		{Source: "rss_macro", Title: "Noise", Snippet: "Routine update", URL: "https://example.com/n", Tainted: true},
	}, stubThoughtLLM{resp: `{"action":"sleep","worldview_topic":"noise","worldview_stance":"should not write","confidence":0.95}`})
	if err != nil || acted {
		t.Fatalf("expected sleep to take no action, acted=%v err=%v", acted, err)
	}
	var staged int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate'`).Scan(&staged); err != nil {
		t.Fatal(err)
	}
	if staged != 0 {
		t.Fatalf("sleep action must not stage worldview events, got %d", staged)
	}

	// Repeated dismissals push PolicyWeight("kind:emergent_discovery") below
	// PolicySuppressThreshold, suppressing further emergent discovery calls.
	loop := NewLoopStore(db)
	for i := 0; i < 4; i++ {
		if err := loop.RecordImplicitFeedback(ctx, "kind:emergent_discovery", "kind", -0.08); err != nil {
			t.Fatal(err)
		}
	}
	if loop.KindAllowed(ctx, "emergent_discovery") {
		t.Fatalf("expected emergent_discovery suppressed at weight %.2f", loop.PolicyWeight(ctx, "kind:emergent_discovery"))
	}
	_, _, discovered, err := tf.DiscoverEmergent(ctx, []intake.SensorySignal{
		{Source: "workspace", Title: "Note", Snippet: "New project idea", URL: "/tmp/a.md", Tainted: true},
	}, stubThoughtLLM{resp: `{"action":"discover_concern","title":"Should Be Suppressed","confidence":0.99}`})
	if err != nil || discovered {
		t.Fatalf("expected suppressed kind not to discover, discovered=%v err=%v", discovered, err)
	}
}
