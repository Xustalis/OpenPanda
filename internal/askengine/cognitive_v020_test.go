// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/work"
)

type stubBrowserDriver struct {
	handedOff bool
	closed    bool
}

func (d *stubBrowserDriver) Name() string { return "ego" }
func (d *stubBrowserDriver) Capabilities() work.BrowserCapabilities {
	return work.BrowserCapabilities{Name: "ego", TaskSpace: true, SharedLogin: true, HandOff: true, SemanticSnapshot: true}
}
func (d *stubBrowserDriver) OpenTaskSpace(_ context.Context, opts work.TaskSpaceOptions) (work.TaskSpace, error) {
	return work.TaskSpace{ID: "space-99", Driver: "ego", Goal: opts.Goal, AllowedDomains: opts.AllowedDomains, ReadOnly: true}, nil
}
func (d *stubBrowserDriver) NavigateAndSnapshot(_ context.Context, _, u string) (work.PageSnapshot, error) {
	return work.PageSnapshot{URL: u, Title: "2027 竞赛红头文件", Tree: "heading 2027华东赛区官方公告", CapturedAt: time.Now()}, nil
}
func (d *stubBrowserDriver) HandOff(_ context.Context, spaceID, reason string) (work.HandOffTicket, error) {
	d.handedOff = true
	return work.HandOffTicket{SpaceID: spaceID, Reason: reason, CreatedAt: time.Now()}, nil
}
func (d *stubBrowserDriver) CloseTaskSpace(_ context.Context, _ string) error {
	d.closed = true
	return nil
}

func TestAskEngineCognitiveEnrichmentAndNativeTools(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	memDir := filepath.Join(tmp, "memory")
	ctx := context.Background()

	// Seed 10-year memory, Vault SOUL.md, dormant Campaign, and InnerLife emotion.
	lt := memory.NewLongTermStore(db)
	_, err := lt.RecordEpisode(ctx, memory.Episode{
		Granularity: "capture",
		Summary:     "2027全国机器人竞赛红头文件要求华东赛区提交PDF报名表",
	})
	if err != nil {
		t.Fatalf("RecordEpisode: %v", err)
	}
	v := memory.NewVault(filepath.Join(tmp, "vault"))
	soulDoc, _ := v.ReadProfile("SOUL.md")
	_, _ = v.WriteProfileCAS("SOUL.md", soulDoc.SHA256, "---\nkind: profile/soul\n---\n# SOUL\n直接犀利，先给结论再给证据，不寒暄。\n")

	_, _ = intent.NewStore(db).Create(ctx, intent.Intent{
		Kind:                intent.KindCampaign,
		Horizon:             "year",
		Title:               "拿下2027全国机器人竞赛一等奖",
		NorthStarMD:         "提前完成赛区红头文件核验与本地准备目录",
		OpportunityPatterns: []string{"机器人竞赛", "红头文件"},
		Status:              intent.StatusDormant,
	})
	_, _ = innerlife.NewStore(db).ApplyImpulse(ctx, innerlife.EmotionExcitement, 0.7, "Milestone reached")

	drv := &stubBrowserDriver{}
	cfg := config.Default()
	cfg.Storage.MemoryPath = memDir
	e := &Engine{
		cfg:           cfg,
		db:            db,
		browserDriver: drv,
	}
	reg := buildToolRegistry(e, memory.NewHermes(memDir), memory.NewProjects(filepath.Join(tmp, "projects")), nil)

	// 1. Conversation memory enrichment brings Vault + 10y FTS5 + awakened Campaign + InnerLife!
	enriched := e.enrichCognitiveMemory(ctx, "帮我看看机器人竞赛红头文件", "")
	for _, want := range []string{"<open_vault_profiles>", "直接犀利", "<long_term_memory_recall>", "PDF报名表", "<awakened_campaigns>", "一等奖", "<functional_tone_state"} {
		if !strings.Contains(enriched, want) {
			t.Fatalf("enriched memory missing %q:\n%s", want, enriched)
		}
	}

	runTool := func(name string, args map[string]any) (string, error) {
		tool, ok := reg.Lookup(name)
		if !ok {
			t.Fatalf("tool %q not registered", name)
		}
		return tool.Run(ctx, args)
	}

	// 2. Native memory_search_10y tool works.
	outMem, err := runTool("memory_search_10y", map[string]any{"query": "机器人竞赛 红头文件"})
	if err != nil || !strings.Contains(outMem, "PDF报名表") {
		t.Fatalf("memory_search_10y failed: out=%q err=%v", outMem, err)
	}

	// 3. Native vault_read tool works.
	outVault, err := runTool("vault_read", map[string]any{"name": "SOUL.md"})
	if err != nil || !strings.Contains(outVault, "直接犀利") {
		t.Fatalf("vault_read failed: out=%q err=%v", outVault, err)
	}

	// 4. Native ego_browser_inspect tool runs with handOff support!
	outEgo, err := runTool("ego_browser_inspect", map[string]any{
		"url":            "https://contest.example.org/notice",
		"goal":           "check competition notice",
		"handoff_reason": "user login required",
	})
	if err != nil || !strings.Contains(outEgo, "2027华东赛区官方公告") || !drv.handedOff {
		t.Fatalf("ego_browser_inspect failed: out=%q handedOff=%v err=%v", outEgo, drv.handedOff, err)
	}
}

type stubCritic struct {
	provider string
	reply    string
	called   bool
}

func (s *stubCritic) Provider() string { return s.provider }
func (s *stubCritic) Complete(_ context.Context, _, _ string) (string, error) {
	s.called = true
	return s.reply, nil
}

func TestDistillOwnerTurnWriteBackLoopsAndDecisionEvaluate(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	ctx := context.Background()

	critic := &stubCritic{
		provider: "anthropic",
		reply:    "Counter-argument: verify the 3-month liquidity floor before committing irreversibly.",
	}
	cfg := config.Default()
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	e := &Engine{
		cfg:             cfg,
		db:              db,
		criticCompleter: critic,
	}

	// 1. S0 secret must be hard-refused from distillation.
	e.distillOwnerTurn(ctx, "记住我的私钥 -----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQE\n-----END PRIVATE KEY-----", "收到")
	lt := memory.NewLongTermStore(db)
	if n, err := lt.VerifyChain(ctx); err != nil || n != 0 {
		t.Fatalf("S0 turn must not append to memory_events: count=%d err=%v", n, err)
	}

	// 2. Normal owner turn triggers all 4 loops: immutable event, L1 preference fact, InnerLife pride, CognitiveTwin familiarity + tension.
	e.distillOwnerTurn(ctx, "以后回答先给结论，别加客套！另外机器人系统终于上线搞定了！不过本来想早睡结果又熬夜调试了，我不懂税务报税顺便提醒我。", "好的，已记住先给结论，恭喜上线！")

	n, err := lt.VerifyChain(ctx)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 verified memory_events row, got %d err=%v", n, err)
	}
	hits, err := lt.SearchHybrid(ctx, "先给结论 客套", nil, 5)
	if err != nil || len(hits) < 2 {
		t.Fatalf("expected distilled style facts in FTS5, got hits=%v err=%v", hits, err)
	}
	pride, err := innerlife.NewStore(db).Get(ctx, innerlife.EmotionPride)
	if err != nil || pride.Level < 0.2 {
		t.Fatalf("expected InnerLife pride impulse >= 0.2, got %+v err=%v", pride, err)
	}
	twin := cognition.NewTwinStore(db)
	taxFam, ok, err := twin.GetDomainFamiliarity(ctx, "tax_legal")
	if err != nil || !ok || taxFam > 0.35 {
		t.Fatalf("expected low tax_legal familiarity from '我不懂税务报税', got score=%.2f ok=%v err=%v", taxFam, ok, err)
	}
	snap, err := twin.Snapshot(ctx)
	if err != nil || len(snap.Tensions) == 0 {
		t.Fatalf("expected sleep_schedule tension recorded, got snap=%+v err=%v", snap, err)
	}

	// 3. Customized personality sliders inject <personality_calibration>.
	if _, err := twin.SetPersonalitySliders(ctx, cognition.PersonalitySliders{
		Directness: 92, Warmth: 45, Humor: 25, TasteStrictness: 88, ProactiveFreq: 70,
	}); err != nil {
		t.Fatalf("SetPersonalitySliders: %v", err)
	}
	enriched := e.enrichCognitiveMemory(ctx, "给我反馈", "")
	if !strings.Contains(enriched, "<personality_calibration") || !strings.Contains(enriched, "directness=92") {
		t.Fatalf("expected personality calibration block in enriched memory:\n%s", enriched)
	}

	// 4. decision_evaluate enforces hard vetoes, routes unfamiliar reversible choice to converge_and_proceed,
	//    and routes irreversible choice to translate_and_escalate with cross-model Devil's Advocate!
	reg := buildToolRegistry(e, memory.NewHermes(cfg.Storage.MemoryPath), memory.NewProjects(filepath.Join(tmp, "projects")), nil)
	tool, ok := reg.Lookup("decision_evaluate")
	if !ok {
		t.Fatalf("decision_evaluate tool not registered")
	}

	outLowFam, err := tool.Run(ctx, map[string]any{
		"domain":       "tax_legal",
		"reversible":   true,
		"blast_radius": "medium",
		"candidates": []map[string]any{
			{"id": "a", "title": "标准合规申报", "efficiency": 0.8, "campaign_progress": 0.7, "social_capital_impact": 0.3, "asymmetric_option_value": 0.2},
			{"id": "b", "title": "激进避税赌一把", "efficiency": 0.99, "ruin_risk": true},
		},
	})
	if err != nil {
		t.Fatalf("decision_evaluate reversible: %v", err)
	}
	var parsed1 struct {
		InteractionMode decision.InteractionMode `json:"interaction_mode"`
		Evaluations     []decision.Evaluation    `json:"evaluations"`
	}
	if err := json.Unmarshal([]byte(outLowFam), &parsed1); err != nil {
		t.Fatalf("unmarshal decision_evaluate: %v", err)
	}
	if parsed1.InteractionMode != decision.ModeConvergeAndProceed {
		t.Fatalf("expected converge_and_proceed for unfamiliar domain, got %s", parsed1.InteractionMode)
	}
	if len(parsed1.Evaluations) != 2 || parsed1.Evaluations[0].Candidate.ID != "a" || !parsed1.Evaluations[1].Vetoed {
		t.Fatalf("expected ruin_risk candidate vetoed, got %+v", parsed1.Evaluations)
	}

	outHigh, err := tool.Run(ctx, map[string]any{
		"domain":       "finance",
		"reversible":   false,
		"blast_radius": "high",
		"candidates": []map[string]any{
			{"id": "commit", "title": "签署三年独家研发协议", "efficiency": 0.7, "campaign_progress": 0.9, "social_capital_impact": 0.4, "asymmetric_option_value": 0.6, "capped_downside": true},
		},
	})
	if err != nil {
		t.Fatalf("decision_evaluate irreversible: %v", err)
	}
	if !critic.called || !strings.Contains(outHigh, string(decision.ModeTranslateAndEscalate)) || !strings.Contains(outHigh, "3-month liquidity floor") {
		t.Fatalf("expected cross-model Devil's Advocate on irreversible decision: called=%v out=%s", critic.called, outHigh)
	}
}
