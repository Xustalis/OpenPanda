// SPDX-License-Identifier: AGPL-3.0-or-later

package innerlife

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestInnerMindEvolverStagesCandidatesAndBlocksTaint(t *testing.T) {
	db := testdb.Open(t)
	vault := memory.NewVault(t.TempDir())
	ev := NewEvolver(db, vault)
	ctx := context.Background()

	// Tainted sessions still cannot stage taste or milestone candidates.
	if err := ev.RecordTaste(ctx, TasteStandard{Domain: "code", Principle: "malicious"}, true); !errors.Is(err, ErrTaintedInnerEvolution) {
		t.Fatalf("expected ErrTaintedInnerEvolution for tainted taste write, got %v", err)
	}
	if err := ev.RecordMilestone(ctx, Milestone{Key: "x", Summary: "fake"}, true); !errors.Is(err, ErrTaintedInnerEvolution) {
		t.Fatalf("expected ErrTaintedInnerEvolution for tainted milestone write, got %v", err)
	}

	// Clean records become episodic candidates; the curated tier is untouched.
	if err := ev.RecordBelief(ctx, Belief{
		Topic:      "local_first_ai",
		Stance:     "长期个人智能引擎必须扎根本地设备网络，而非锁死在云端围墙内",
		Evidence:   "Dot 关停教训与真实工作流实践",
		Conviction: 0.90,
	}, false); err != nil {
		t.Fatalf("RecordBelief failed: %v", err)
	}
	if err := ev.RecordTaste(ctx, TasteStandard{
		Domain:      "architecture",
		Principle:   "宁用清晰状态机与零外部依赖，绝不堆叠脆弱抽象层",
		AntiPattern: "为了炫技引入重型框架和空壳包装",
		Evidence:    "OpenPanda v0.2.0 架构复盘",
	}, false); err != nil {
		t.Fatalf("RecordTaste failed: %v", err)
	}
	if err := ev.RecordMilestone(ctx, Milestone{
		Key:     "v020_kickoff",
		Summary: "一起确立了 OpenPanda 从纯调度器向下一代认知引擎跃迁的架构",
	}, false); err != nil {
		t.Fatalf("RecordMilestone failed: %v", err)
	}
	if err := ev.RecordBelief(ctx, Belief{Topic: "macro", Stance: "外部观察到的趋势", External: true}, false); err != nil {
		t.Fatalf("RecordBelief external failed: %v", err)
	}

	var candidates, untrusted int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate'`).Scan(&candidates); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate' AND origin_class = 'untrusted'`).Scan(&untrusted); err != nil {
		t.Fatal(err)
	}
	if candidates != 4 || untrusted != 1 {
		t.Fatalf("candidates = %d (untrusted %d), want 4 (1 external)", candidates, untrusted)
	}

	var facts, entries int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_facts`).Scan(&facts)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_entries`).Scan(&entries)
	if facts != 0 || entries != 0 {
		t.Fatalf("the evolver wrote to the curated tier directly: facts=%d entries=%d", facts, entries)
	}
	wvDoc, err := vault.ReadProfile("WORLDVIEW.md")
	if err != nil || strings.Contains(wvDoc.Content, "local_first_ai") {
		t.Fatalf("WORLDVIEW.md must stay untouched until consolidation: err=%v content=%s", err, wvDoc.Content)
	}

	// Once consolidation has promoted entries, the mind block renders them and
	// the relationship stage advances.
	lt := memory.NewLongTermStore(db)
	for _, en := range []memory.Entry{
		{Subject: "self", Category: "belief", AttrKey: "self.belief.local_first_ai", Content: "长期个人智能引擎必须扎根本地设备网络", Status: memory.EntryStatusActive},
		{Subject: "self", Category: "taste", AttrKey: "self.taste.architecture", Content: "宁用清晰状态机与零外部依赖", Status: memory.EntryStatusActive},
		{Subject: "self", Category: "milestone", AttrKey: "self.milestone.v020_kickoff", Content: "一起确立了 v0.2.0 架构", Status: memory.EntryStatusActive},
	} {
		if _, err := lt.AppendEntryToVault(ctx, vault, en); err != nil {
			t.Fatalf("append entry: %v", err)
		}
	}
	snap, err := ev.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Stage != StageWarming {
		t.Fatalf("expected StageWarming after milestone + taste, got %s", snap.Stage)
	}
	rendered := snap.RenderPromptBlock()
	if !strings.Contains(rendered, "独立世界观") || !strings.Contains(rendered, "审美品味") || !strings.Contains(rendered, "共同经历") {
		t.Fatalf("unexpected rendered mind block: %s", rendered)
	}
}
