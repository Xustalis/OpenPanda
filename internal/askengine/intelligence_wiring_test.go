// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestDeepRecallCompleterFallsBackToPrimary pins the fallback that keeps lane
// two alive on a single-model install, while query expansion / collision stay
// behind a dedicated light slot.
func TestDeepRecallCompleterFallsBackToPrimary(t *testing.T) {
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()

	cfg := &config.Config{}
	cfg.Storage.DBPath = filepath.Join(root, "test.db")
	cfg.Storage.MemoryPath = filepath.Join(root, "memory")
	cfg.Storage.ProjectsPath = filepath.Join(root, "projects")
	cfg.Model = config.ModelConfig{APIType: "openai", BaseURL: srv.URL, Model: "only-model", APIKey: "sk-test"}
	e, err := New(context.Background(), cfg, Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer e.Close()

	if e.deepRecallCompleter() == nil {
		t.Fatal("single-model engine has no deep recall completer")
	}
	if e.associationCompleter() != nil {
		t.Fatal("collision/query expansion must stay behind a dedicated light slot")
	}
}

func TestWantsDeepRecallAcceptsPlainTextRecallQuestion(t *testing.T) {
	plain := entry.Output{Kind: entry.KindAnswer, Answer: "我记不清了。"}
	if !wantsDeepRecall(plain, "去年我们决定了什么？") {
		t.Fatal("a plain-text answer to a recall question must still allow lane two")
	}
	if wantsDeepRecall(plain, "今天午饭吃什么？") {
		t.Fatal("a non-recall question must not trigger lane two")
	}
	if !wantsDeepRecall(entry.Output{Kind: entry.KindAnswer, RecallIntent: true}, "hello") {
		t.Fatal("classifier recall_intent must still trigger lane two")
	}
}

func TestFormatRecallLineIncludesAge(t *testing.T) {
	line := formatRecallLine("entry", "world", "部署窗口固定在周六凌晨", 3.2)
	if !strings.Contains(line, "3d ago") || !strings.Contains(line, "部署窗口固定在周六凌晨") {
		t.Fatalf("recall line missing age or content: %q", line)
	}
	fresh := formatRecallLine("event", "user", "今天说的事", 0.2)
	if !strings.Contains(fresh, "today") {
		t.Fatalf("fresh recall line not marked today: %q", fresh)
	}
}

func TestTranscriptMatchUsesChineseTokenization(t *testing.T) {
	if scoreTranscriptMatch("上次部署方案", "上次我们讨论的部署方案是零 CGO。") == 0 {
		t.Fatal("Chinese query without whitespace must match across bigrams")
	}
	if scoreTranscriptMatch("量子计算", "上次我们讨论的部署方案是零 CGO。") != 0 {
		t.Fatal("unrelated Chinese query matched")
	}
}

func TestDiscoveryEssentialToolsIncludeAdvertisedOperations(t *testing.T) {
	for _, name := range []string{
		"memory_add", "memory_read", "memory_search_10y", "taskq_list",
		"time_now", "system_status", "model_list", "reminder_list",
		"assistant_manage", "intent_manage", "commitment_manage", "decision_evaluate",
		"calendar_manage", "web_fetch_extract", "document_read", "workspace_workbench",
		"skill_manage", "ego_browser_inspect", entry.ToolNameTaskSubmit,
	} {
		if !discoveryEssentialTool(name) {
			t.Errorf("advertised core tool %s is hidden behind tool_search", name)
		}
	}
	if discoveryEssentialTool("card_manual_remove") {
		t.Error("a destructive administrative tool should not be exposed by default")
	}
}

func TestProjectScopePinnedBeforeMemoryBlock(t *testing.T) {
	root := t.TempDir()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"project context received"}}]}`)
	}))
	defer srv.Close()

	cfg := &config.Config{}
	cfg.Storage.DBPath = filepath.Join(root, "test.db")
	cfg.Storage.MemoryPath = filepath.Join(root, "memory")
	cfg.Storage.ProjectsPath = filepath.Join(root, "projects")
	cfg.Storage.WorkPath = root
	cfg.Model = config.ModelConfig{APIType: "openai", BaseURL: srv.URL, Model: "test-model", APIKey: "sk-test"}
	qp, sd := false, false
	cfg.Assistant.QueryExpansion = &qp
	cfg.Assistant.SemanticDistillation = &sd

	e, err := New(context.Background(), cfg, Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer e.Close()

	// Seed the project's curated memory through the Vault, the only writer the
	// engine keeps on sync.
	vaultRoot := filepath.Join(root, "vault")
	if err := os.MkdirAll(filepath.Join(vaultRoot, "projects", "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := memory.FormatEntryLine(memory.Entry{
		Subject: "project:demo", Category: "project", AttrKey: "build.command",
		Content: "project demo uses uv and zero CGO", Status: memory.EntryStatusActive,
		ObservedAt: time.Now().Unix(), Importance: 8,
	})
	if err := os.WriteFile(filepath.Join(vaultRoot, "projects", "demo", "MEMORY.md"), []byte("# demo\n"+line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := e.AskTurnsScoped(context.Background(), nil, "请说明一下当前项目的约定", AskScope{Project: "demo", PersonalMemory: true}, false, StreamCallbacks{})
	if err != nil || res == nil {
		t.Fatalf("AskTurnsScoped: res=%+v err=%v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(bodies, "\n")
	if !strings.Contains(joined, "project_memory") || !strings.Contains(joined, "project demo uses uv and zero CGO") {
		t.Fatalf("project memory missing from classification prompt (bodies=%d): %.600s", len(bodies), joined)
	}
}

func TestShouldSemanticDistillDecoupledFromTempo(t *testing.T) {
	cfg := &config.Config{} // tempo defaults to off
	e := &Engine{cfg: cfg}
	loop, err := entry.NewClient(config.ModelConfig{APIType: "openai", BaseURL: "http://127.0.0.1:11434/v1", Model: "local", APIKey: "x"})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := entry.NewClient(config.ModelConfig{APIType: "openai", BaseURL: "https://api.example.com/v1", Model: "m", APIKey: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if !e.shouldSemanticDistill(remote) {
		t.Fatal("tempo:off must not disable foreground semantic learning for a remote model")
	}
	if e.shouldSemanticDistill(loop) {
		t.Fatal("the test binary must skip an implicit loopback mock endpoint")
	}
	off := false
	cfg.Assistant.SemanticDistillation = &off
	if e.shouldSemanticDistill(remote) {
		t.Fatal("explicit semantic_distillation:false must disable learning")
	}
	on := true
	cfg.Assistant.SemanticDistillation = &on
	if !e.shouldSemanticDistill(loop) {
		t.Fatal("explicit semantic_distillation:true must allow the configured loopback model")
	}
}

func TestSemanticDistillFeedsPreferenceEngine(t *testing.T) {
	e := &Engine{db: testdb.Open(t), cfg: config.Default()}
	stub := stubSemanticCompleter{reply: `{"facts":[{"attr_key":"user.food.avoid","content":"不吃香菜"}]}`}
	for i := 0; i < 3; i++ {
		if err := e.distillOwnerTurnSemantic(context.Background(), stub, "我真的不吃香菜，这一点请务必记住", "好的"); err != nil {
			t.Fatalf("distill %d: %v", i, err)
		}
	}
	var obs, facts int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM preference_observations WHERE attr_key = 'user.food.avoid'`).Scan(&obs); err != nil {
		t.Fatal(err)
	}
	if obs != 3 {
		t.Fatalf("preference observations = %d, want 3", obs)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM memory_facts WHERE attr_key = 'user.food.avoid' AND valid_to = 0`).Scan(&facts); err != nil {
		t.Fatal(err)
	}
	if facts != 1 {
		t.Fatalf("promoted preference facts = %d, want 1", facts)
	}
}

func TestDecisionOutcomeRequiresTelemetry(t *testing.T) {
	e := deepRecallEngine(t)
	tool, ok := e.registry.Lookup("decision_evaluate")
	if !ok {
		t.Fatal("decision_evaluate missing")
	}
	ctx := context.Background()
	before := decision.NewEngine(e.db).LoadWeights(ctx)
	out, err := tool.Run(ctx, map[string]any{
		"action":   "record_outcome",
		"chosen":   map[string]any{"id": "a", "title": "A", "social_capital_impact": 0.9},
		"rejected": map[string]any{"id": "b", "title": "B", "social_capital_impact": 0.1},
	})
	if err != nil {
		t.Fatalf("record_outcome: %v", err)
	}
	if !strings.Contains(out, `"learned":false`) {
		t.Fatalf("missing telemetry must not learn: %s", out)
	}
	if after := decision.NewEngine(e.db).LoadWeights(ctx); after != before {
		t.Fatalf("weights changed without telemetry: before=%+v after=%+v", before, after)
	}
	out, err = tool.Run(ctx, map[string]any{
		"action":   "record_outcome",
		"dwell_ms": float64(4000),
		"chosen":   map[string]any{"id": "a", "title": "A", "social_capital_impact": 0.9},
		"rejected": map[string]any{"id": "b", "title": "B", "social_capital_impact": 0.1},
	})
	if err != nil || !strings.Contains(out, `"learned":true`) {
		t.Fatalf("explicit telemetry should learn: out=%s err=%v", out, err)
	}
}

func TestMemorySearchDescriptionReflectsEmbedder(t *testing.T) {
	e := &Engine{cfg: &config.Config{}}
	reg := entry.NewRegistry()
	registerCognitiveTools(reg, e)
	tool, ok := reg.Lookup("memory_search_10y")
	if !ok {
		t.Fatal("memory_search_10y missing")
	}
	if !strings.Contains(tool.Description, "No embedding endpoint") {
		t.Fatalf("degraded mode not disclosed in the tool description: %s", tool.Description)
	}
	e2 := &Engine{cfg: &config.Config{}}
	e2.cfg.Assistant.EmbeddingEndpoint = "http://127.0.0.1:11434/api/embeddings"
	reg2 := entry.NewRegistry()
	registerCognitiveTools(reg2, e2)
	tool2, _ := reg2.Lookup("memory_search_10y")
	if strings.Contains(tool2.Description, "No embedding endpoint") {
		t.Fatalf("configured embedder still advertises degraded mode: %s", tool2.Description)
	}
}

func TestFilterProjectScopedHitsEnforcesIsolation(t *testing.T) {
	hits := []memory.SearchHit{
		{Subject: "project:other", Content: "other project secret"},
		{Subject: "world", Content: "shared world fact"},
		{Subject: "project:demo", Content: "demo project fact"},
	}
	got := filterProjectScopedHits(hits, "demo")
	if len(got) != 2 {
		t.Fatalf("project conversation hits = %+v, want world + project:demo", got)
	}
	for _, h := range got {
		if h.Subject == "project:other" {
			t.Fatalf("another project's entry leaked: %+v", h)
		}
	}
	personal := filterProjectScopedHits(hits, "")
	if len(personal) != 1 || personal[0].Subject != "world" {
		t.Fatalf("project-free conversation hits = %+v, want only world", personal)
	}
}

func TestDistillOwnerTurnKeepsLongDetail(t *testing.T) {
	e := &Engine{db: testdb.Open(t), cfg: config.Default()}
	longPrompt := strings.Repeat("长", 600) + "关键决定：部署窗口改为周六"
	longReply := strings.Repeat("答", 600) + "命令是 make gate"
	e.distillOwnerTurn(context.Background(), longPrompt, longReply)
	var payload string
	if err := e.db.QueryRow(`SELECT payload_json FROM memory_events WHERE kind = 'conversation.turn' ORDER BY seq DESC LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "关键决定") || !strings.Contains(payload, "make gate") {
		t.Fatalf("long conversation detail was truncated out of the stored event: %.300s", payload)
	}
}
