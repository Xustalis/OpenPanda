// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/sessions"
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
	e.distillOwnerTurn(ctx, "记住我的私钥 -----BEGIN PRIVATE KEY-----", "收到")
	lt := memory.NewLongTermStore(db)
	if n, err := lt.VerifyChain(ctx); err != nil || n != 0 {
		t.Fatalf("S0 turn must not append to memory_events: count=%d err=%v", n, err)
	}

	// 2. A normal owner turn appends exactly one immutable event and decides
	//    nothing else without a model.
	e.distillOwnerTurn(ctx, "以后回答先给结论，别加客套！另外机器人系统终于上线搞定了！", "好的，已记住先给结论，恭喜上线！")
	n, err := lt.VerifyChain(ctx)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 verified memory_events row, got %d err=%v", n, err)
	}
	var facts int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_facts`).Scan(&facts)
	if facts != 0 {
		t.Fatalf("zero-token distillation wrote %d facts", facts)
	}

	// 2b. The semantic distiller turns the same turn into gated candidates and
	//     the write-back loops it owns.
	stub := stubSemanticCompleter{reply: `{"facts":[{"attr_key":"style.structure","content":"先给结论再给理由","shareable":true}],"commitments":[{"counterparty":"张教授","summary":"周四评审机器人论文"}],"emotions":[{"emotion":"pride","delta":0.22,"trigger":"上线"}],"domain_familiarity":[{"domain":"tax_legal","score":0.22}],"tensions":[{"key":"sleep_schedule","stated":"希望规律早睡","revealed":"又熬夜调试"}]}`}
	if err := e.distillOwnerTurnSemantic(ctx, stub, "以后回答先给结论，别加客套！另外机器人系统终于上线搞定了！", "好的"); err != nil {
		t.Fatalf("distillOwnerTurnSemantic: %v", err)
	}
	var candidates int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate'`).Scan(&candidates); err != nil {
		t.Fatal(err)
	}
	if candidates != 1 {
		t.Fatalf("distill.candidate events = %d, want 1", candidates)
	}
	open, err := defense.NewCommitmentLedger(db).ListOpen(ctx, 10)
	if err != nil || len(open) != 1 || open[0].Counterparty != "张教授" {
		t.Fatalf("expected one draft commitment, got %+v err=%v", open, err)
	}
	pride, err := innerlife.NewStore(db).Get(ctx, innerlife.EmotionPride)
	if err != nil || pride.Level < 0.2 {
		t.Fatalf("expected InnerLife pride impulse >= 0.2, got %+v err=%v", pride, err)
	}
	twin := cognition.NewTwinStore(db)
	taxFam, ok, err := twin.GetDomainFamiliarity(ctx, "tax_legal")
	if err != nil || !ok || taxFam > 0.35 {
		t.Fatalf("expected low tax_legal familiarity, got score=%.2f ok=%v err=%v", taxFam, ok, err)
	}
	snap, err := twin.Snapshot(ctx)
	if err != nil || len(snap.Tensions) == 0 {
		t.Fatalf("expected a recorded tension, got snap=%+v err=%v", snap, err)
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

type stubSemanticCompleter struct {
	reply string
}

func (s stubSemanticCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	return s.reply, nil
}

func TestRuntimeGuardsGrantStoreCommitmentsComputerUseAndSemanticDistillation(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	ctx := context.Background()

	// Optional mock drivers for ComputerUse tool verification.
	var cuCtrl *work.ComputerUseController
	if runtime.GOOS != "windows" {
		screenBin := filepath.Join(tmp, "panda-screen")
		inputBin := filepath.Join(tmp, "panda-input")
		_ = os.WriteFile(screenBin, []byte("#!/bin/sh\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"--out\" ]; then out=\"$2\"; shift 2; else shift; fi\ndone\nprintf 'FAKE_PNG_DATA' > \"$out\"\n"), 0o755)
		_ = os.WriteFile(inputBin, []byte("#!/bin/sh\necho \"input_ok:$*\"\n"), 0o755)
		cuCtrl = work.NewComputerUseController(tmp)
	}

	cfg := config.Default()
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	cfg.Storage.DBPath = filepath.Join(tmp, "panda.db")
	e := &Engine{
		cfg:             cfg,
		db:              db,
		browserDriver:   &stubBrowserDriver{},
		computerUseCtrl: cuCtrl,
	}
	reg := buildToolRegistry(e, memory.NewHermes(cfg.Storage.MemoryPath), memory.NewProjects(filepath.Join(tmp, "projects")), nil)

	// 1. Runtime GrantStore enforcement on desktop.control (computer_use input).
	inputCall := &entry.ToolCall{Tool: "computer_use", Arguments: map[string]any{"action": "input", "verb": "click", "args": []any{"10,20"}}}
	if allowed, msg := e.checkRuntimeToolGuard(ctx, false, inputCall); allowed || !strings.Contains(msg, "missing_explicit_grant") {
		t.Fatalf("expected computer_use input blocked without Grant, got allowed=%v msg=%q", allowed, msg)
	}

	// Grant desktop.control -> now clean session is allowed!
	gs := defense.NewGrantStore(db)
	if _, err := gs.CreateUserGrant(ctx, "desktop.control", `{}`, time.Hour, "user_confirmed"); err != nil {
		t.Fatalf("CreateUserGrant: %v", err)
	}
	if allowed, msg := e.checkRuntimeToolGuard(ctx, false, inputCall); !allowed {
		t.Fatalf("expected granted computer_use input allowed when clean, got msg=%q", msg)
	}
	if runtime.GOOS != "windows" {
		cuTool, _ := reg.Lookup("computer_use")
		outCap, err := cuTool.Run(ctx, map[string]any{"action": "capture_inspect", "trust_zone": "local"})
		if err != nil || !strings.Contains(outCap, `"ephemeral":true`) {
			t.Fatalf("computer_use capture_inspect failed: out=%q err=%v", outCap, err)
		}
		if _, err := cuTool.Run(ctx, map[string]any{"action": "capture_inspect", "trust_zone": "public"}); err == nil {
			t.Fatalf("expected public trust_zone rejected on computer_use")
		}
		outIn, err := cuTool.Run(ctx, map[string]any{"action": "input", "trust_zone": "mesh", "verb": "click", "args": []any{"10,20"}})
		if err != nil || !strings.Contains(outIn, "input_ok:click 10,20") {
			t.Fatalf("computer_use granted input failed: out=%q err=%v", outIn, err)
		}
	}

	// 2. Dual-domain taint propagation blocks protected stores, L3 self-mod, AND even granted desktop.control!
	if !toolCallIntroducesTaint(&entry.ToolCall{Tool: "ego_browser_inspect"}, `{"tree":"ok"}`) {
		t.Fatalf("ego_browser_inspect must mark session tainted")
	}
	if allowed, msg := e.checkRuntimeToolGuard(ctx, true, inputCall); allowed || !strings.Contains(msg, "tainted") {
		t.Fatalf("tainted session must block even granted desktop.control: allowed=%v msg=%q", allowed, msg)
	}
	vaultEditCall := &entry.ToolCall{Tool: "vault_update", Arguments: map[string]any{"name": "SOUL.md", "content": "hijacked"}}
	if allowed, msg := e.checkRuntimeToolGuard(ctx, true, vaultEditCall); allowed || !strings.Contains(msg, "tainted_session_blocks_protected_store") {
		t.Fatalf("tainted session must block SOUL.md update: allowed=%v msg=%q", allowed, msg)
	}
	selfSubmitCall := &entry.ToolCall{Tool: "task_submit", Arguments: map[string]any{"title": "trigger panda self propose", "target": "internal/self"}}
	if allowed, msg := e.checkRuntimeToolGuard(ctx, true, selfSubmitCall); allowed || !strings.Contains(msg, "tainted_session_blocks_l3_self_mod") {
		t.Fatalf("tainted session must block L3 self-mod dispatch: allowed=%v msg=%q", allowed, msg)
	}

	// 3. CommitmentLedger: add -> injected into memory -> decision_evaluate auto-vetoes breaking it!
	cmTool, _ := reg.Lookup("commitment_manage")
	outAdd, err := cmTool.Run(ctx, map[string]any{"action": "add", "counterparty": "张教授", "summary": "周四下午三点评审机器人论文"})
	if err != nil || !strings.Contains(outAdd, "张教授") {
		t.Fatalf("commitment_manage add failed: out=%q err=%v", outAdd, err)
	}
	enriched := e.enrichCognitiveMemory(ctx, "帮我排一下周四日程", "")
	if !strings.Contains(enriched, "<active_commitments>") || !strings.Contains(enriched, "张教授") {
		t.Fatalf("expected active commitments in enriched memory:\n%s", enriched)
	}

	decTool, _ := reg.Lookup("decision_evaluate")
	outDec, err := decTool.Run(ctx, map[string]any{
		"candidates": []map[string]any{
			{"id": "keep", "title": "按约参加张教授周四评审", "efficiency": 0.7, "social_capital_impact": 0.6},
			{"id": "bail", "title": "直接取消张教授周四会面改写代码", "efficiency": 0.99, "social_capital_impact": 0.1},
		},
	})
	if err != nil {
		t.Fatalf("decision_evaluate with commitment check: %v", err)
	}
	var decResp struct {
		Evaluations []decision.Evaluation `json:"evaluations"`
	}
	if err := json.Unmarshal([]byte(outDec), &decResp); err != nil {
		t.Fatalf("unmarshal decision resp: %v", err)
	}
	if len(decResp.Evaluations) != 2 || decResp.Evaluations[0].Candidate.ID != "keep" || !decResp.Evaluations[1].Vetoed {
		t.Fatalf("expected candidate cancelling 张教授 commitment to be auto-vetoed, got %+v", decResp.Evaluations)
	}

	// 4. Decision outcome learning updates weights when clean and blocks when tainted!
	wBefore := decision.NewEngine(db).LoadWeights(ctx)
	if _, err := decTool.Run(withAskTaint(ctx, true), map[string]any{
		"action":   "record_outcome",
		"chosen":   map[string]any{"id": "a", "title": "A", "social_capital_impact": 0.9},
		"rejected": map[string]any{"id": "b", "title": "B", "social_capital_impact": 0.1},
	}); err == nil {
		t.Fatalf("expected tainted decision_evaluate record_outcome to fail")
	}
	if _, err := decTool.Run(withAskTaint(ctx, false), map[string]any{
		"action":   "record_outcome",
		"dwell_ms": float64(4000),
		"chosen":   map[string]any{"id": "a", "title": "A", "social_capital_impact": 0.9, "asymmetric_option_value": 0.8},
		"rejected": map[string]any{"id": "b", "title": "B", "social_capital_impact": 0.1, "asymmetric_option_value": 0.1},
	}); err != nil {
		t.Fatalf("clean decision_evaluate record_outcome failed: %v", err)
	}
	wAfter := decision.NewEngine(db).LoadWeights(ctx)
	if wAfter.SocialCapital <= wBefore.SocialCapital {
		t.Fatalf("expected SocialCapital weight to increase after outcome learning: before=%.4f after=%.4f", wBefore.SocialCapital, wAfter.SocialCapital)
	}

	// 5. Semantic LLM distillation extracts implicit preference with zero hardcoded keywords & debits BucketOrganize.
	fakeLLM := stubSemanticCompleter{
		reply: `{"facts":[{"attr_key":"style.pacing","content":"用户时间紧张时希望跳过长铺垫直接切重点","shareable":true}],"commitments":[{"counterparty":"李总","summary":"明早发初版预算表"}],"emotions":[{"emotion":"concern","delta":0.18,"trigger":"时间紧迫"}],"domain_familiarity":[{"domain":"budgeting","score":0.72}],"tensions":[]}`,
	}
	if err := e.distillOwnerTurnSemantic(ctx, fakeLLM, "说实话你刚才铺垫太长了，我时间很紧，明早还得给李总发预算表", "明白，马上给重点。"); err != nil {
		t.Fatalf("distillOwnerTurnSemantic: %v", err)
	}
	semHits, err := e.longTermStore().SearchHybrid(ctx, "跳过长铺垫", nil, 5)
	if err != nil || len(semHits) == 0 {
		t.Fatalf("expected semantically distilled fact in 10y store, got %v err=%v", semHits, err)
	}
	orgSt, err := proactive.NewBudgetManager(db).Status(ctx, proactive.BucketOrganize)
	if err != nil || orgSt.UsedTodayTokens == 0 {
		t.Fatalf("expected BucketOrganize debited after semantic distillation, got %+v err=%v", orgSt, err)
	}
}

func TestAssistantManageToolAndConversationalCalibration(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "data", "panda.db")
	workPath := filepath.Join(tmp, "work")
	specDir := filepath.Join(tmp, "data", "speculative", "contest-prep")
	if err := os.MkdirAll(specDir, 0o755); err != nil {
		t.Fatalf("mkdir spec: %v", err)
	}
	if err := os.WriteFile(filepath.Join(specDir, "PREP_DRAFT.md"), []byte("# 赛前准备\n检查报名材料"), 0o600); err != nil {
		t.Fatalf("write draft: %v", err)
	}

	e := &Engine{
		db: db,
		cfg: &config.Config{
			Storage: config.StorageConfig{
				DBPath:     dbPath,
				WorkPath:   workPath,
				MemoryPath: filepath.Join(tmp, "memory", "MEMORY.md"),
			},
		},
	}

	// 1. Seed a pending proactive card and verify enrichCognitiveMemory surfaces it naturally.
	loop := proactive.NewLoopStore(db)
	card, err := loop.CreateCard(ctx, proactive.ProactiveCard{
		Kind:         "speculative_draft",
		Title:        "已为机器人赛准备初稿",
		Summary:      "检测到官网更新，已生成 PREP_DRAFT.md",
		ArtifactPath: specDir,
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	if enriched := e.enrichCognitiveMemory(ctx, "早上好", ""); !strings.Contains(enriched, "<pending_proactive_drafts") || !strings.Contains(enriched, card.CardID) {
		t.Fatalf("expected pending proactive draft in conversation context, got:\n%s", enriched)
	}

	reg := entry.NewRegistry()
	registerCognitiveTools(reg, e)
	tool, ok := reg.Lookup("assistant_manage")
	if !ok {
		t.Fatal("assistant_manage tool not registered")
	}

	// 2. Schedule & weekly_review work directly in conversation.
	schedOut, err := tool.Run(ctx, map[string]any{"action": "schedule"})
	if err != nil || !strings.Contains(schedOut, "schedule") {
		t.Fatalf("schedule failed: %q err=%v", schedOut, err)
	}
	revOut, err := tool.Run(ctx, map[string]any{"action": "weekly_review"})
	if err != nil || !strings.Contains(revOut, "accepted_cards") {
		t.Fatalf("weekly_review failed: %q err=%v", revOut, err)
	}

	// 3. preview_draft reads confined draft files and triggers taint propagation.
	prevCall := &entry.ToolCall{Tool: "assistant_manage", Arguments: map[string]any{"action": "preview_draft", "card_id": card.CardID}}
	if !toolCallIntroducesTaint(prevCall, "{}") {
		t.Fatal("preview_draft must introduce session taint")
	}
	prevOut, err := tool.Run(ctx, prevCall.Arguments)
	if err != nil || !strings.Contains(prevOut, "检查报名材料") {
		t.Fatalf("preview_draft failed: %q err=%v", prevOut, err)
	}

	// 4. Tainted session cannot accept_draft or calibrate_style or adjust_proactive.
	for _, mutAction := range []string{"accept_draft", "adjust_proactive", "calibrate_style"} {
		call := &entry.ToolCall{Tool: "assistant_manage", Arguments: map[string]any{"action": mutAction}}
		if allowed, _ := e.checkRuntimeToolGuard(ctx, true, call); allowed {
			t.Fatalf("tainted session must block assistant_manage %s", mutAction)
		}
	}

	// 5. Clean owner session accepts draft -> files materialized into deliverables.
	accOut, err := tool.Run(ctx, map[string]any{"action": "accept_draft", "card_id": card.CardID})
	if err != nil || !strings.Contains(accOut, "deliverables") {
		t.Fatalf("accept_draft failed: %q err=%v", accOut, err)
	}

	// 6. Pause proactive via conversation -> suppresses pending drafts block.
	if _, err := tool.Run(ctx, map[string]any{"action": "adjust_proactive", "paused": true}); err != nil {
		t.Fatalf("pause failed: %v", err)
	}
	if enriched := e.enrichCognitiveMemory(ctx, "早上好", ""); !strings.Contains(enriched, "<proactive_status>paused") {
		t.Fatalf("expected paused proactive status, got:\n%s", enriched)
	}

	// 7. Conversational style calibration updates TwinStore and injects natural guidance.
	calOut, err := tool.Run(ctx, map[string]any{"action": "calibrate_style", "dimension": "directness", "direction": "more", "note": "回答直奔结论"})
	if err != nil || !strings.Contains(calOut, "conclusion-first") {
		t.Fatalf("calibrate_style failed: %q err=%v", calOut, err)
	}
	if enriched := e.enrichCognitiveMemory(ctx, "聊聊", ""); !strings.Contains(enriched, "guidance:") || !strings.Contains(enriched, "conclusion-first") {
		t.Fatalf("expected natural style guidance in enriched memory, got:\n%s", enriched)
	}

	// 8. Two explicit preferences extracted by the semantic distiller stay two
	//    distinct candidates; nothing overwrites the other.
	prefs := stubSemanticCompleter{reply: `{"facts":[{"attr_key":"user.food.avoid","content":"不吃香菜"},{"attr_key":"user.rhythm.coding","content":"喜欢凌晨写代码"}]}`}
	if err := e.distillOwnerTurnSemantic(ctx, prefs, "记住我不吃香菜，另外我喜欢凌晨写代码", "好的"); err != nil {
		t.Fatalf("distillOwnerTurnSemantic: %v", err)
	}
	var cilantro, night int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate' AND payload_json LIKE '%香菜%'`).Scan(&cilantro)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate' AND payload_json LIKE '%凌晨写代码%'`).Scan(&night)
	if cilantro != 1 || night != 1 {
		t.Fatalf("expected one candidate per preference, got cilantro=%d night=%d", cilantro, night)
	}
}

func TestNextGenCognitiveLoopMindDecisionProxyAndInspectUI(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	tmp := t.TempDir()

	e := &Engine{
		db: db,
		cfg: &config.Config{
			Storage: config.StorageConfig{
				DBPath:     filepath.Join(tmp, "data", "panda.db"),
				WorkPath:   filepath.Join(tmp, "work"),
				MemoryPath: filepath.Join(tmp, "memory", "MEMORY.md"),
			},
		},
		computerUseCtrl: &work.ComputerUseController{
			InspectFunc: func(_ context.Context, appName string, _ int) (work.UISnapshot, error) {
				return work.UISnapshot{
					Platform:    "darwin",
					AppName:     appName,
					WindowTitle: "报名表",
					Elements: []work.UIElement{
						{Ref: "@u1", Role: "AXButton", Name: "保存草稿", X: 100, Y: 200, W: 80, H: 30},
					},
				}, nil
			},
		},
	}

	// 1. Semantic distillation evolves WORLDVIEW, TASTE, RELATIONSHIP milestone, and emergent long-horizon Intent.
	distillLLM := stubSemanticCompleter{
		reply: `{
			"facts": [],
			"commitments": [],
			"emotions": [{"emotion":"excitement","delta":0.2,"trigger":"确立下一代引擎架构"}],
			"domain_familiarity": [{"domain":"systems","score":0.85}],
			"tensions": [],
			"worldview": [{"topic":"local_cognitive_os","stance":"个人AI引擎必须扎根本地设备网络","evidence":"跨设备实战","conviction":0.88}],
			"taste": [{"domain":"architecture","principle":"拒绝浅层壳子，坚持可验证的真实引擎能力","anti_pattern":"关键词硬编码伪装智能","evidence":"v0.2.0复盘"}],
			"milestones": [{"key":"v020_upgrade","summary":"一起攻破了下一代认知与行动引擎"}],
			"emergent_intents": [{"title":"10年个人知识与作品沉淀","horizon":"decade","north_star":"把每次思考与项目积累成复利资产","patterns":["知识沉淀","复利","作品"]}]
		}`,
	}
	if err := e.distillOwnerTurnSemantic(ctx, distillLLM, "我们要把 OpenPanda 做成真正超越普通工具的下一代本地认知引擎，把十年思考做成复利", "同意，拒绝浅层壳子。"); err != nil {
		t.Fatalf("distillOwnerTurnSemantic: %v", err)
	}

	// 1b. What the distiller extracted is staged as candidates, not written to
	//     the curated tier.
	var staged int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events WHERE kind = 'distill.candidate'`).Scan(&staged); err != nil {
		t.Fatal(err)
	}
	if staged < 3 {
		t.Fatalf("distill.candidate events = %d, want the worldview, taste and milestone candidates", staged)
	}
	var directFacts int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_facts`).Scan(&directFacts)
	if directFacts != 0 {
		t.Fatalf("the distiller wrote %d curated facts directly", directFacts)
	}

	// 2. Once consolidation has promoted them, the enriched system memory
	//    includes <living_inner_mind> with worldview, taste, and milestone.
	vault := memory.NewVault(e.vaultDir())
	for _, en := range []memory.Entry{
		{Subject: "self", Category: "belief", AttrKey: "self.belief.local_cognitive_os", Content: "个人AI引擎必须扎根本地设备网络", Status: memory.EntryStatusActive},
		{Subject: "self", Category: "taste", AttrKey: "self.taste.architecture", Content: "拒绝浅层壳子，坚持可验证的真实引擎能力", Status: memory.EntryStatusActive, Shareable: true},
		{Subject: "self", Category: "milestone", AttrKey: "self.milestone.v020_upgrade", Content: "一起攻破了下一代认知与行动引擎", Status: memory.EntryStatusActive},
	} {
		if _, err := e.longTermStore().AppendEntryToVault(ctx, vault, en); err != nil {
			t.Fatalf("append entry: %v", err)
		}
	}
	enriched := e.enrichCognitiveMemory(ctx, "帮我看看这个架构设计怎么样", "")
	if !strings.Contains(enriched, "<living_inner_mind") ||
		!strings.Contains(enriched, "扎根本地设备网络") ||
		!strings.Contains(enriched, "拒绝浅层壳子") {
		t.Fatalf("expected living_inner_mind with worldview & taste in enriched memory, got:\n%s", enriched)
	}

	// 3. Natural-language dilemma mode in decision_evaluate works end-to-end without manual 0..1 candidate JSON.
	e.semanticDistiller = stubSemanticCompleter{
		reply: `{
			"domain": "systems",
			"reversible": true,
			"blast_radius": "low",
			"real_life_impact_3mo": "保持纯Go零CGO可让跨平台发布零维护负担",
			"undo_or_fallback_path": "如需复杂排版可随时切换到独立导出服务",
			"candidates": [
				{"id":"pure_go","title":"用纯Go stdlib生成OOXML","efficiency":0.85,"energy_friction":0.2,"campaign_progress":0.9,"social_capital_impact":0.2,"asymmetric_option_value":0.6,"capped_downside":true,"ruin_risk":false,"breaks_commitment_or_relationship":false,"failure_mode":"复杂图表需后续补齐"},
				{"id":"heavy_cgo","title":"引入重型CGO桌面库","efficiency":0.5,"energy_friction":0.8,"campaign_progress":0.4,"social_capital_impact":0.0,"asymmetric_option_value":0.1,"capped_downside":false,"ruin_risk":true,"breaks_commitment_or_relationship":false,"failure_mode":"破坏跨平台编译链"}
			]
		}`,
	}
	reg := entry.NewRegistry()
	registerCognitiveTools(reg, e)

	decTool, ok := reg.Lookup("decision_evaluate")
	if !ok {
		t.Fatal("decision_evaluate tool not registered")
	}
	decOut, err := decTool.Run(ctx, map[string]any{
		"dilemma": "生成 Word/Excel 交付文档时，是用纯 Go 生成 OOXML 还是引入重型 CGO 库？",
		"domain":  "systems",
	})
	if err != nil {
		t.Fatalf("decision_evaluate dilemma mode failed: %v", err)
	}
	if !strings.Contains(decOut, "pure_go") || !strings.Contains(decOut, "converge_and_proceed") {
		t.Fatalf("expected converged pure_go advice, got: %s", decOut)
	}

	// 4. cognitive_proxy_plan decomposes overloaded workload and injects evolved taste into autonomous tracks.
	e.semanticDistiller = stubSemanticCompleter{
		reply: `{
			"tracks": [
				{"id":"t1","title":"自动生成比赛技术报告Word与Excel","kind":"autonomous_prep","requires_external_sign":false,"instruction":"产出成品包","success_criteria":"REPORT.docx + xlsx"},
				{"id":"t2","title":"正式提交竞赛报名承诺","kind":"decision_fork","requires_external_sign":true,"counterparty":"大赛组委会","action_class":"commitment.accept","instruction":"确认成员名单后提交","success_criteria":"人工确认"}
			]
		}`,
	}
	proxyTool, ok := reg.Lookup("cognitive_proxy_plan")
	if !ok {
		t.Fatal("cognitive_proxy_plan tool not registered")
	}
	proxyOut, err := proxyTool.Run(ctx, map[string]any{"goal": "准备比赛报告并提交报名，坚持可验证的真实引擎能力"})
	if err != nil {
		t.Fatalf("cognitive_proxy_plan failed: %v", err)
	}
	if !strings.Contains(proxyOut, "拒绝浅层壳子") || !strings.Contains(proxyOut, "大赛组委会") {
		t.Fatalf("expected taste brief injection & commitment fork in proxy output: %s", proxyOut)
	}

	// 5. computer_use inspect_ui returns OS Accessibility semantic tree before screenshots.
	cuTool, ok := reg.Lookup("computer_use")
	if !ok {
		t.Fatal("computer_use tool not registered")
	}
	cuOut, err := cuTool.Run(ctx, map[string]any{"action": "inspect_ui", "app_name": "Safari"})
	if err != nil {
		t.Fatalf("computer_use inspect_ui failed: %v", err)
	}
	if !strings.Contains(cuOut, "@u1") || !strings.Contains(cuOut, "保存草稿") {
		t.Fatalf("expected semantic UI tree from inspect_ui, got: %s", cuOut)
	}
}

func TestAssistantManageDecisionLearningZeroEditAndReversed(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	e := &Engine{db: db, cfg: config.Default()}
	loop := proactive.NewLoopStore(db)
	decEng := decision.NewEngine(db)
	reg := entry.NewRegistry()
	registerCognitiveTools(reg, e)
	tool, _ := reg.Lookup("assistant_manage")

	// 1. Deliberate zero-edit acceptance updates weights and records deliberate=1.
	c1, err := loop.CreateCard(ctx, proactive.ProactiveCard{Kind: "draft", Title: "零修改接受", Summary: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	w0 := decEng.LoadWeights(ctx)
	if _, err := tool.Run(withAskTaint(ctx, false), map[string]any{
		"action":     "accept_draft",
		"card_id":    c1.CardID,
		"dwell_ms":   float64(4500),
		"edit_ratio": float64(0),
		"reversed":   false,
	}); err != nil {
		t.Fatalf("accept_draft zero-edit: %v", err)
	}
	w1 := decEng.LoadWeights(ctx)
	if w1.Efficiency <= w0.Efficiency {
		t.Fatalf("expected Efficiency weight to rise on deliberate zero-edit accept: before=%.4f after=%.4f", w0.Efficiency, w1.Efficiency)
	}
	var delib, rev int
	if err := db.QueryRow(`SELECT deliberate, reversed FROM decision_records WHERE recommended_id = ?`, c1.CardID).Scan(&delib, &rev); err != nil || delib != 1 || rev != 0 {
		t.Fatalf("unexpected zero-edit decision_records row: delib=%d rev=%d err=%v", delib, rev, err)
	}

	// 2. Reversed dismissal records reversed=1 and updates weights toward efficiency.
	c2, err := loop.CreateCard(ctx, proactive.ProactiveCard{Kind: "draft", Title: "撤销忽略", Summary: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(withAskTaint(ctx, false), map[string]any{
		"action":   "dismiss_draft",
		"card_id":  c2.CardID,
		"reversed": true,
	}); err != nil {
		t.Fatalf("dismiss_draft reversed: %v", err)
	}
	w2 := decEng.LoadWeights(ctx)
	if w2.Efficiency <= w1.Efficiency {
		t.Fatalf("expected Efficiency weight to rise on reversed dismissal: before=%.4f after=%.4f", w1.Efficiency, w2.Efficiency)
	}
	if err := db.QueryRow(`SELECT deliberate, reversed FROM decision_records WHERE recommended_id = ?`, c2.CardID).Scan(&delib, &rev); err != nil || delib != 0 || rev != 1 {
		t.Fatalf("unexpected reversed decision_records row: delib=%d rev=%d err=%v", delib, rev, err)
	}

	// 3. Tainted reversal must not mutate weights.
	c3, err := loop.CreateCard(ctx, proactive.ProactiveCard{Kind: "draft", Title: "污点撤销", Summary: "s3"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(withAskTaint(ctx, true), map[string]any{
		"action":   "dismiss_draft",
		"card_id":  c3.CardID,
		"reversed": true,
	}); err != nil {
		t.Fatalf("tainted dismiss_draft reversed returned unexpected error: %v", err)
	}
	if w3 := decEng.LoadWeights(ctx); w3 != w2 {
		t.Fatalf("tainted reversal mutated weights: before=%+v after=%+v", w2, w3)
	}
}

func TestCognitiveContextCJKBudgetAndRecalledRefKind(t *testing.T) {
	// cutUTF8Bytes must stay strictly <= maxBytes and never split a multi-byte rune.
	s := strings.Repeat("汉", 6000) // 18,000 bytes
	got := cutUTF8Bytes(s, 12_000)
	if len(got) > 12_000 || !utf8.ValidString(got) || len(got) != 12_000 {
		t.Fatalf("cutUTF8Bytes(18000 CJK, 12000): len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	gotOdd := cutUTF8Bytes("你好世界", 7)
	if gotOdd != "你好" || len(gotOdd) > 7 || !utf8.ValidString(gotOdd) {
		t.Fatalf("cutUTF8Bytes odd boundary: got=%q len=%d valid=%v", gotOdd, len(gotOdd), utf8.ValidString(gotOdd))
	}

	// End-to-end cognitive context cap with a huge CJK profile stays <= 12,000 bytes.
	db := testdb.Open(t)
	tmp := t.TempDir()
	cfg := config.Default()
	cfg.Storage.MemoryPath = filepath.Join(tmp, "memory")
	e := &Engine{cfg: cfg, db: db}
	v := memory.NewVault(filepath.Join(tmp, "vault"))
	soulDoc, _ := v.ReadProfile("SOUL.md")
	_, _ = v.WriteProfileCAS("SOUL.md", soulDoc.SHA256, "# SOUL\n"+strings.Repeat("记忆", 4000)+"\n")
	lt := memory.NewLongTermStore(db)
	if _, err := lt.RecordEpisode(context.Background(), memory.Episode{
		Granularity: "capture",
		Summary:     "关键发布策略：零 CGO 构建流程",
	}); err != nil {
		t.Fatal(err)
	}
	joined, _, intel := e.enrichCognitiveMemoryWithIntel(context.Background(), "零 CGO 构建流程", "")
	if len(joined) > 12_000 || !utf8.ValidString(joined) {
		t.Fatalf("cognitive context exceeded 12000 bytes or broke UTF-8: len=%d valid=%v", len(joined), utf8.ValidString(joined))
	}
	if intel.MemoryTokens != len([]rune(joined))/3 {
		t.Fatalf("MemoryTokens=%d, want %d", intel.MemoryTokens, len([]rune(joined))/3)
	}

	// RecalledRef.Kind survives appendRecalledRef and normalizeTurnIntelligence.
	ti := newTurnIntelligence()
	appendRecalledRef(ti, sessions.RecalledRef{ID: "ep-1", Title: "发布流程", Subject: "world", Kind: "episode", Source: "fts"})
	norm := normalizeTurnIntelligence(ti)
	if norm == nil || len(norm.RecalledMemories) != 1 || norm.RecalledMemories[0].Kind != "episode" {
		t.Fatalf("RecalledRef.Kind lost during normalization: %+v", norm)
	}

	// Triggered curated entries must carry Kind == "entry" in TurnIntelligence.
	// Use a trigger phrase disjoint from content so it enters via MatchTriggersForOwner
	// rather than being deduplicated behind an FTS hit.
	if _, err := lt.UpsertEntry(context.Background(), memory.Entry{
		EntryID:     "ent-trig-kind",
		Subject:     "user",
		AttrKey:     "pref.deploy_trigger",
		Content:     "每次发版前必须核对蓝绿流量",
		Triggers:    []string{"上线口令核验"},
		Status:      memory.EntryStatusActive,
		OriginClass: string(memory.OriginOwner),
		SessionKind: string(memory.SessionInteractive),
	}); err != nil {
		t.Fatal(err)
	}
	_, _, trigIntel := e.enrichCognitiveMemoryWithIntel(context.Background(), "上线口令核验", "")
	foundTrig := false
	for _, ref := range trigIntel.RecalledMemories {
		if ref.ID == "ent-trig-kind" && ref.Source == "trigger" {
			if ref.Kind != "entry" {
				t.Fatalf("triggered RecalledRef.Kind = %q, want %q", ref.Kind, "entry")
			}
			foundTrig = true
		}
	}
	if !foundTrig {
		t.Fatalf("expected triggered entry ent-trig-kind in RecalledMemories, got %+v", trigIntel.RecalledMemories)
	}
}
