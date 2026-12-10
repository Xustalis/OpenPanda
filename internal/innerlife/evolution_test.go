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

func TestInnerMindEvolverUpdatesProfilesAndBlocksTaint(t *testing.T) {
	db := testdb.Open(t)
	vault := memory.NewVault(t.TempDir())
	ev := NewEvolver(db, vault)
	ctx := context.Background()

	// Tainted sessions cannot mutate taste or milestones.
	if err := ev.RecordTaste(ctx, TasteStandard{Domain: "code", Principle: "malicious"}, true); !errors.Is(err, ErrTaintedInnerEvolution) {
		t.Fatalf("expected ErrTaintedInnerEvolution for tainted taste write, got %v", err)
	}
	if err := ev.RecordMilestone(ctx, Milestone{Key: "x", Summary: "fake"}, true); !errors.Is(err, ErrTaintedInnerEvolution) {
		t.Fatalf("expected ErrTaintedInnerEvolution for tainted milestone write, got %v", err)
	}

	// Clean evolution records worldview, taste (shareable_to_agents=true), and milestone.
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

	// Verify Vault markdown profiles were updated while preserving frontmatter.
	wvDoc, err := vault.ReadProfile("WORLDVIEW.md")
	if err != nil || !strings.Contains(wvDoc.Content, "local_first_ai") {
		t.Fatalf("expected WORLDVIEW.md updated, err=%v content=%s", err, wvDoc.Content)
	}
	tasteDoc, err := vault.ReadProfile("TASTE.md")
	if err != nil || !strings.Contains(tasteDoc.Content, "清晰状态机") {
		t.Fatalf("expected TASTE.md updated, err=%v content=%s", err, tasteDoc.Content)
	}

	// Taste standards must flow into BriefCompiler via shareable_to_agents=true!
	shareable, err := memory.NewLongTermStore(db).ListShareableFacts(ctx, "", 10)
	if err != nil || len(shareable) == 0 {
		t.Fatalf("expected taste standard to be shareable with downstream agents, got %+v err=%v", shareable, err)
	}

	// Snapshot should advance relationship stage from stranger -> warming.
	snap, err := ev.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Stage != StageWarming {
		t.Fatalf("expected StageWarming after milestone + taste, got %s", snap.Stage)
	}
	rendered := snap.RenderPromptBlock()
	if !strings.Contains(rendered, "独立世界观") || !strings.Contains(rendered, "审美品味") {
		t.Fatalf("unexpected rendered mind block: %s", rendered)
	}
}
