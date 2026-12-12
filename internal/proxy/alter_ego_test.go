// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubProxyLLM struct {
	resp string
}

func (s stubProxyLLM) Complete(_ context.Context, _, _ string) (string, error) {
	return s.resp, nil
}

func TestAlterEgoPlanDelegationEnrichesTracksAndGuardsCommitments(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()

	// Seed a shareable taste standard + private secret entry to verify memory isolation wall.
	lt := memory.NewLongTermStore(db)
	if _, err := lt.UpsertEntry(ctx, memory.Entry{
		Subject: "self", Category: "taste", AttrKey: "taste.code.concise",
		Content: "机器人比赛报名材料保持纯 Go 零 CGO，拒绝冗余抽象层", Status: memory.EntryStatusActive, Shareable: true,
	}); err != nil {
		t.Fatalf("seed shareable taste: %v", err)
	}
	if _, err := lt.UpsertEntry(ctx, memory.Entry{
		Subject: "user", Category: "personal", AttrKey: "personal.private_note",
		Content: "PRIVATE_NON_SHAREABLE_FACT 机器人", Status: memory.EntryStatusActive,
	}); err != nil {
		t.Fatalf("seed private entry: %v", err)
	}

	ae := NewAlterEgo(db)
	plan, err := ae.PlanDelegation(ctx, "同时准备机器人比赛报名、跑 4060 消融实验、给合作方报价确认", "robo-cup", []string{"macbook", "win-4060"}, stubProxyLLM{resp: `{
		"tracks": [
			{
				"id": "t1",
				"title": "收集比赛红头文件并整理报名材料草稿",
				"kind": "autonomous_research",
				"requires_external_sign": false,
				"requires_abilities": ["browser"],
				"instruction": "抓取官方赛区通知并生成报名材料目录",
				"success_criteria": "产出含官方条款与填报清单的草稿目录"
			},
			{
				"id": "t2",
				"title": "在 Windows 4060 运行模型消融实验",
				"kind": "autonomous_code",
				"requires_external_sign": false,
				"target_node_hint": "win-4060",
				"requires_abilities": ["coding", "gpu"],
				"instruction": "在隔离 worktree 运行 3 组消融实验并输出指标表",
				"success_criteria": "完整指标 CSV 与对比报告"
			},
			{
				"id": "t3",
				"title": "向合作方发送最终报价并确认工期",
				"kind": "decision_fork",
				"requires_external_sign": true,
				"counterparty": "合作方A",
				"action_class": "commitment.accept",
				"instruction": "确认报价金额与交付日期后再对外发出",
				"success_criteria": "用户确认后登记承诺"
			}
		]
	}`})
	if err != nil {
		t.Fatalf("PlanDelegation failed: %v", err)
	}
	if len(plan.AutonomousTracks) != 2 || len(plan.DecisionForks) != 1 {
		t.Fatalf("expected 2 autonomous tracks + 1 decision fork, got %d / %d", len(plan.AutonomousTracks), len(plan.DecisionForks))
	}
	if plan.AbsorbedRatioPct != 66 {
		t.Fatalf("expected 66%% absorbed ratio, got %d%%", plan.AbsorbedRatioPct)
	}
	// Verify taste standard was injected and private fact did NOT leak!
	p0 := plan.AutonomousTracks[0].PreparedPrompt
	if !strings.Contains(p0, "<cognitive_proxy_brief>") || !strings.Contains(p0, "零 CGO") {
		t.Fatalf("expected compiled brief with shareable taste in track prompt: %s", p0)
	}
	if strings.Contains(p0, "PRIVATE_NON_SHAREABLE_FACT") {
		t.Fatalf("private non-shareable memory leaked into proxy track prompt!")
	}
	// Verify decision fork was persisted as a CommitmentLedger draft.
	if plan.DecisionForks[0].CommitmentDraftID == "" {
		t.Fatalf("expected CommitmentDraftID recorded for external decision fork")
	}
	open, err := defense.NewCommitmentLedger(db).ListOpen(ctx, 10)
	if err != nil || len(open) != 1 {
		t.Fatalf("expected 1 open commitment draft, got %+v err=%v", open, err)
	}
}
