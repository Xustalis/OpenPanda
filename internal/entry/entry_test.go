// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/ledger"
)

// startModelServer spins up a fake Anthropic-compatible endpoint whose text
// content is the JSON-encoded `text` string.
func startModelServer(t *testing.T, text string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		// The response text must be a JSON string; encode it as the content.
		resp := map[string]any{
			"content": []map[string]string{{"type": "text", "text": text}},
		}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	client, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "deepseek-chat"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}

// TestResolveContextWindow pins the resolution chain: a declared
// context_window wins over the catalogue, a per-model spec row beats the
// provider-level value, and an unknown config resolves to 0.
func TestResolveContextWindow(t *testing.T) {
	if got := ResolveContextWindow(config.ModelConfig{ContextWindow: 4242}); got != 4242 {
		t.Errorf("declared window = %d, want 4242", got)
	}
	// deepseek has no per-model row for its default: the provider-level
	// window (1M) applies.
	if got := ResolveContextWindow(config.ModelConfig{Provider: "deepseek"}); got != 1048576 {
		t.Errorf("deepseek default = %d, want 1048576", got)
	}
	// A per-model spec row beats the provider row (claude-sonnet-4 = 200K,
	// provider = 1M).
	if got := ResolveContextWindow(config.ModelConfig{Provider: "claude", Model: "claude-sonnet-4"}); got != 200000 {
		t.Errorf("claude-sonnet-4 = %d, want 200000", got)
	}
	// A bare custom endpoint nobody knows: detected by neither provider nor
	// model name → 0.
	if got := ResolveContextWindow(config.ModelConfig{BaseURL: "https://example.invalid/v1", Model: "mystery-1"}); got != 0 {
		t.Errorf("unknown endpoint = %d, want 0", got)
	}
}

func TestClassifyTask(t *testing.T) {
	task := TaskSpec{
		Spec:        TaskSpecDetail{Objectives: testObjectivePolicy()},
		Title:       "改导航栏",
		ContextType: "file",
		Requires:    Requires{Abilities: []string{"code:modify"}},
		Complexity:  0.4,
		Risk:        "medium",
	}
	payload, _ := json.Marshal(map[string]any{"kind": "task", "task": task})
	c := startModelServer(t, string(payload))

	out, err := Classify(context.Background(), c, nil, "", "把导航栏改成响应式")
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if out.Kind != KindTask || out.Task == nil || out.Task.Title != "改导航栏" {
		t.Fatalf("out = %+v", out)
	}
}

func TestClassifyRetriesEmptyCompletion(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("content-type", "application/json")
		text := ""
		if calls > 1 {
			text = "late answer"
		}
		resp := map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	out, err := Classify(context.Background(), c, nil, "", "你好")
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (empty completion retried once)", calls)
	}
	if out.Kind != KindAnswer || out.Answer != "late answer" {
		t.Fatalf("out = %+v", out)
	}
}

func TestClassifyEmptyCompletionTwiceFails(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("content-type", "application/json")
		resp := map[string]any{"content": []map[string]string{{"type": "text", "text": ""}}}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	_, err = Classify(context.Background(), c, nil, "", "你好")
	if err == nil || !strings.Contains(err.Error(), "empty model output") {
		t.Fatalf("err = %v, want empty model output", err)
	}
	if calls != 2 {
		t.Fatalf("provider calls = %d, want exactly 2 (one retry, no loop)", calls)
	}
}

func TestClassifyToolCall(t *testing.T) {
	payload, _ := json.Marshal(map[string]any{
		"kind": "tool_call",
		"tool": map[string]any{"tool": "weather.get", "arguments": map[string]any{"location": "济南"}},
	})
	c := startModelServer(t, string(payload))

	out, err := Classify(context.Background(), c, nil, "", "济南天气")
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if out.Kind != KindToolCall || out.Tool == nil || out.Tool.Tool != "weather.get" {
		t.Fatalf("out = %+v", out)
	}
}

func TestClassifyAnswer(t *testing.T) {
	c := startModelServer(t, "今天天气不错，晴。")
	out, err := Classify(context.Background(), c, nil, "", "今天天气怎么样")
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if out.Kind != KindAnswer || out.Answer == "" {
		t.Fatalf("out = %+v", out)
	}
}

func TestParseOutputFencedJSON(t *testing.T) {
	raw := "```json\n{\"kind\":\"task\",\"task\":{\"title\":\"x\",\"context_type\":\"file\",\"requires\":{\"abilities\":[\"a\"]}}}\n```"
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindTask || out.Task.Title != "x" {
		t.Fatalf("out = %+v", out)
	}
}

// TestParseOutputPreservesFencedCodeAnswer guards against treating every
// fence-opened response as a wrapped directive: a normal answer that starts
// with a code block must keep its language tag, closing fence and trailing
// explanation.
func TestParseOutputPreservesFencedCodeAnswer(t *testing.T) {
	raw := "```python\ndef add(a, b):\n    return a + b\n```\n\n调用 add(1, 2) 即可得到 3。"
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindAnswer || out.Answer != raw {
		t.Fatalf("fenced code answer was corrupted: kind=%s answer=%q", out.Kind, out.Answer)
	}
}

// TestParseOutputPreservesComplexity verifies the C-02 MVP chain: a model-emitted
// complexity survives ParseOutput and passes ValidateTaskSpec with the value
// intact (the core persists it; here we assert the entry side records it).
func TestParseOutputPreservesComplexity(t *testing.T) {
	raw := `{"kind":"task","task":{"title":"跑测试","context_type":"file","requires":{"abilities":["lint"]},"complexity":0.7}}`
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindTask || out.Task == nil {
		t.Fatalf("out = %+v", out)
	}
	if out.Task.Complexity != 0.7 {
		t.Fatalf("complexity = %v, want 0.7", out.Task.Complexity)
	}
	if err := ValidateTaskSpec(out.Task); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestParseOutputProseIsAnswer(t *testing.T) {
	out, err := ParseOutput("这是一个普通的回答，不是 JSON。")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindAnswer {
		t.Fatalf("prose should be answer, got %s", out.Kind)
	}
}

// TestParseOutputScalarIsAnswer guards the terse-answer regression: a bare
// JSON scalar ("2") is valid JSON that fails to unmarshal into the envelope
// struct; it used to surface as a validation error instead of falling back
// to an answer (seen live: "1+1等于几" → "2" → unmarshal type error).
func TestParseOutputScalarIsAnswer(t *testing.T) {
	for _, raw := range []string{"2", "true", `"yes"`, "[1, 2]"} {
		out, err := ParseOutput(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if out.Kind != KindAnswer || out.Answer != raw {
			t.Fatalf("scalar %q should be answer verbatim, got kind=%s answer=%q", raw, out.Kind, out.Answer)
		}
	}
}

func TestParseOutputProseThenJSON(t *testing.T) {
	// The model may prefix a structured directive with a sentence. The prose is
	// discarded and the JSON object is authoritative.
	raw := "这是一个需要运行文件操作的请求，应该路由为 task。\n\n```json\n" +
		`{"kind":"task","task":{"title":"跑 ESLint","context_type":"file","requires":{"abilities":["lint"]}}}` +
		"\n```"
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindTask || out.Task == nil || out.Task.Title != "跑 ESLint" {
		t.Fatalf("out = %+v", out)
	}
}

func TestParseOutputJSONWithTrailingProse(t *testing.T) {
	raw := `{"kind":"tool_call","tool":{"tool":"weather.get","arguments":{"location":"济南"}}} 以上是结果。`
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindToolCall || out.Tool == nil || out.Tool.Tool != "weather.get" {
		t.Fatalf("out = %+v", out)
	}
}

// TestParseOutputAnswerEnvelope guards the JSON-leak fix: a model that wraps its
// reply as {"kind":"answer","answer":"…"} must be unwrapped to clean prose
// rather than have the raw JSON envelope printed verbatim to the user.
func TestParseOutputAnswerEnvelope(t *testing.T) {
	raw := `{"kind":"answer","answer":"PPO 是一种策略梯度强化学习算法。"}`
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindAnswer {
		t.Fatalf("answer envelope should be KindAnswer, got %s", out.Kind)
	}
	if out.Answer != "PPO 是一种策略梯度强化学习算法。" {
		t.Fatalf("answer not unwrapped, got %q", out.Answer)
	}
}

// TestParseOutputEmptyAnswerEnvelope verifies a contentless answer envelope is
// surfaced as a model error instead of degrading to prose handling, which
// printed the hollow "{...}" verbatim as the user's answer.
func TestParseOutputEmptyAnswerEnvelope(t *testing.T) {
	if _, err := ParseOutput(`{"kind":"answer","answer":""}`); err == nil {
		t.Fatal("empty answer envelope must surface a validation error, not leak the raw JSON as the answer")
	}
}

func TestParseOutputReasoningPreamble(t *testing.T) {
	// A reasoning model may emit a chain-of-thought preamble before committing to
	// the directive JSON. It is not an illustrative example, so the JSON must be
	// accepted and routed, not degraded to an answer.
	raw := "这个任务需要在远程节点上运行 uname -a 查看系统信息。根据设备列表，" +
		"worker-1 提供 sys:info 能力，最接近这个需求。我会将任务调度到该节点执行。" +
		`{"kind":"task","task":{"title":"查看系统信息","context_type":"command","requires":{"abilities":["sys:info"]}}}`
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindTask || out.Task == nil || out.Task.Title != "查看系统信息" {
		t.Fatalf("reasoning preamble should route to task, got %+v", out)
	}
}

func TestParseOutputFractionalRAM(t *testing.T) {
	// A resource hint may legitimately be fractional (e.g. 0.1 GB RAM for a
	// small task); it must parse, not fail on an int field.
	raw := `{"kind":"task","task":{"title":"查系统","context_type":"command","requires":{"abilities":["sys:info"]},"resource_profile":{"cpu":1,"ram_gb":0.1,"gpu_vram_gb":0.5,"duration_hint":"short"}}}`
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindTask || out.Task == nil {
		t.Fatalf("out = %+v", out)
	}
	if out.Task.Resources.RAMGB != 0.1 || out.Task.Resources.GPUVRAMGB != 0.5 {
		t.Fatalf("resources = %+v", out.Task.Resources)
	}
}

func TestParseOutputTypeErrorSurfaces(t *testing.T) {
	// Valid JSON with a schema mismatch (string where a number belongs) is a
	// model error that must surface, not silently degrade to an answer.
	raw := `{"kind":"task","task":{"title":"x","context_type":"file","requires":{"abilities":["a"]},"complexity":"high"}}`
	if _, err := ParseOutput(raw); err == nil {
		t.Fatalf("expected type error to surface")
	}
}

func TestParseOutputIllustrativeJSONIsAnswer(t *testing.T) {
	// A long prose answer that embeds an illustrative JSON example is not a
	// directive; it must fall back to answer rather than executing the JSON as a
	// real task.
	raw := "如果你想要发起一个任务，可以参考下面这个示例格式。" +
		"任务里需要写清楚标题、上下文类型、所需能力和作用范围，缺少任何一项都会校验失败。" +
		"这里的示例仅供参考，请根据你的实际需求调整字段：" +
		`{"kind":"task","task":{"title":"示例任务","context_type":"file","requires":{"abilities":["lint"]}}}`
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Kind != KindAnswer {
		t.Fatalf("illustrative JSON should fall back to answer, got %s", out.Kind)
	}
}

func TestExtractJSONObject(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", `{"a":1}`, `{"a":1}`},
		{"prose prefix", `here: {"a":1}`, `{"a":1}`},
		{"nested", `x {"a":{"b":[1,{"c":2}]}} y`, `{"a":{"b":[1,{"c":2}]}}`},
		{"brace in string", `x {"a":"}"}`, `{"a":"}"}`},
		{"escaped quote", `x {"a":"\""}`, `{"a":"\""}`},
		{"no object", `no json here`, ""},
		{"array only", `[1,2,3]`, ""},
	}
	for _, tc := range cases {
		if got := extractJSONObject(tc.in); got != tc.want {
			t.Fatalf("%s: extractJSONObject(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestParseOutputInvalidTaskFails(t *testing.T) {
	// Missing title + abilities → validation error, not a silent answer.
	raw := `{"kind":"task","task":{"context_type":"file"}}`
	if _, err := ParseOutput(raw); err == nil {
		t.Fatalf("expected validation error")
	}
}

func TestValidateTaskSpec(t *testing.T) {
	good := &TaskSpec{Title: "t", ContextType: "file", Requires: Requires{Abilities: []string{"a"}}}
	if err := ValidateTaskSpec(good); err != nil {
		t.Fatalf("good task rejected: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*TaskSpec)
	}{
		{"no title", func(s *TaskSpec) { s.Title = "" }},
		{"no context", func(s *TaskSpec) { s.ContextType = "" }},
		{"bad context", func(s *TaskSpec) { s.ContextType = "video" }},
		{"no abilities", func(s *TaskSpec) { s.Requires.Abilities = nil }},
		{"complexity high", func(s *TaskSpec) { s.Complexity = 1.5 }},
		{"bad risk", func(s *TaskSpec) { s.Risk = "nuclear" }},
	}
	for _, tc := range cases {
		s := &TaskSpec{Title: "t", ContextType: "file", Requires: Requires{Abilities: []string{"a"}}}
		tc.mut(s)
		if err := ValidateTaskSpec(s); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}
}

// TestValidateTaskSpecActionSpec vets the actuator dispatch boundary: a valid
// spec passes, and every malformed shape is refused at entry — before the
// task ever persists or routes — instead of failing at the executor where the
// model can no longer fix it.
func TestValidateTaskSpecActionSpec(t *testing.T) {
	base := func() *TaskSpec {
		return &TaskSpec{
			Title:       "turn servo",
			ContextType: "hardware",
			Requires:    Requires{Abilities: []string{"hardware:servo_rotate"}},
			Spec: TaskSpecDetail{ActionSpec: &ledger.ActionSpec{
				TargetActuator: "hardware:servo_rotate",
				Action:         "rotate",
				Parameters:     map[string]any{"angle": 90.0},
			}},
		}
	}
	if err := ValidateTaskSpec(base()); err != nil {
		t.Fatalf("valid action_spec rejected: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*ledger.ActionSpec)
	}{
		{"no target", func(a *ledger.ActionSpec) { a.TargetActuator = "" }},
		{"no action", func(a *ledger.ActionSpec) { a.Action = "" }},
		{"empty param name", func(a *ledger.ActionSpec) { a.Parameters[""] = 1.0 }},
		{"brace in param name", func(a *ledger.ActionSpec) { a.Parameters["x}"] = 1.0 }},
		{"structured param", func(a *ledger.ActionSpec) { a.Parameters["angle"] = map[string]any{"x": 1} }},
		{"array param", func(a *ledger.ActionSpec) { a.Parameters["angle"] = []any{1} }},
	}
	for _, tc := range cases {
		s := base()
		tc.mut(s.Spec.ActionSpec)
		if err := ValidateTaskSpec(s); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}

	over := base()
	over.Spec.ActionSpec.Parameters = map[string]any{}
	for i := 0; i <= maxActionParams; i++ {
		over.Spec.ActionSpec.Parameters["p"+string(rune('a'+i%26))+string(rune('a'+i/26))] = float64(i)
	}
	if err := ValidateTaskSpec(over); err == nil {
		t.Fatalf("parameters over the cap must fail")
	}
}

// TestParseOutputCarriesActionSpec proves the wire path end to end at the
// entry boundary: a task JSON emitted with spec.action_spec unmarshals into
// the Detail — the same object toTaskInput marshals into spec_json for the
// executor.
func TestParseOutputCarriesActionSpec(t *testing.T) {
	raw := `{"kind":"task","task":{"title":"turn servo","context_type":"hardware","requires":{"abilities":["hardware:servo_rotate"]},"spec":{"scope":"","target":"turn the servo to 90 degrees","action_spec":{"target_actuator":"hardware:servo_rotate","action":"rotate","parameters":{"angle":90}}},"complexity":0.1,"risk":"low"}}`
	out, err := ParseOutput(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Task == nil || out.Task.Spec.ActionSpec == nil {
		t.Fatalf("action_spec dropped at parse: %+v", out.Task)
	}
	as := out.Task.Spec.ActionSpec
	if as.TargetActuator != "hardware:servo_rotate" || as.Action != "rotate" {
		t.Fatalf("action_spec mangled: %+v", as)
	}
	if deg, ok := as.Parameters["angle"].(float64); !ok || deg != 90 {
		t.Fatalf("parameters mangled: %+v", as.Parameters)
	}
}

func TestBuildPromptIncludesDevices(t *testing.T) {
	devs := []ledger.Node{
		{Name: "macbook-m1", Chip: "Apple M1", Native: []ledger.NativeAbility{{ID: "build:macos"}}},
	}
	p := BuildPrompt(PromptOptions{Devices: devs})
	if p == "" {
		t.Fatalf("empty prompt")
	}
	if !strings.Contains(p, "macbook-m1") || !strings.Contains(p, "build:macos") {
		t.Fatalf("prompt missing device summary:\n%s", p)
	}
}

// TestBuildPromptCarriesAgentRoster: the thread's team pick reaches the prompt.
// Without it the entry model answered "test the agents I picked" by naming
// agents from the capability card that the thread had excluded — three tasks
// pinned to claude_code, codex and deepseek_harness for a two-agent team.
func TestBuildPromptCarriesAgentRoster(t *testing.T) {
	p := BuildPrompt(PromptOptions{AgentRoster: []string{"deepseek_harness", "opencode"}})
	if !strings.Contains(p, "═══ This Thread's Team ═══") {
		t.Fatalf("prompt missing the team section:\n%s", p)
	}
	if !strings.Contains(p, "deepseek_harness, opencode") {
		t.Fatalf("prompt missing the roster names:\n%s", p)
	}
	if !strings.Contains(p, `requires ["agent:<name>"]`) {
		t.Fatalf("prompt does not say how to test a whole team:\n%s", p)
	}
	for _, want := range []string{"For a request for one employee, emit one task", "explicitly asks for multiple employees", "multiple versions or variants"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing roster guidance %q", want)
		}
	}
	// No pick, no section: a thread without a roster must not be told it has
	// one, or the model would treat an arbitrary agent as authorised.
	if bare := BuildPrompt(PromptOptions{}); strings.Contains(bare, "═══ This Thread's Team ═══") {
		t.Fatalf("team section appeared without a roster:\n%s", bare)
	}
}

// TestAgentRosterChangesClassifyCacheKey: two threads that differ only in team
// must not share a cached classification — one may pin agent:opencode where the
// other must refuse it.
func TestAgentRosterChangesClassifyCacheKey(t *testing.T) {
	base := PromptOptions{Memory: "m"}
	k1a, _ := classifyCacheKey(base, "model-x", nil)
	base.AgentRoster = []string{"opencode"}
	k1b, _ := classifyCacheKey(base, "model-x", nil)
	if k1a == k1b {
		t.Fatalf("roster did not change the classify cache key")
	}
}

func TestClassifyTurnsSendsHistory(t *testing.T) {
	var gotMessages int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		gotMessages = len(req.Messages)
		w.Header().Set("content-type", "application/json")
		resp := map[string]any{"content": []map[string]string{{"type": "text", "text": "plain answer"}}}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	turns := []Turn{
		{Role: "user", Content: "记住我偏好暗色主题"},
		{Role: "assistant", Content: "tool_call: {\"tool\":\"memory_add\"}"},
		{Role: "user", Content: "工具结果：已记住"},
	}
	if _, err := ClassifyTurns(context.Background(), c, nil, "", turns); err != nil {
		t.Fatalf("classify turns: %v", err)
	}
	if gotMessages != 3 {
		t.Errorf("messages sent = %d, want 3", gotMessages)
	}
}

func TestClassifyToolUse(t *testing.T) {
	// A native tool_use response must become a KindToolCall output with the
	// tool_use id preserved so the caller can reply with a tool_result.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		resp := map[string]any{
			"content": []map[string]any{
				{"type": "tool_use", "id": "toolu_1", "name": "memory_add", "input": map[string]any{"target": "user", "entry": "偏好暗色主题"}},
			},
		}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	reg := NewRegistry()
	reg.Register(Tool{Name: "memory_add", Description: "remember", Schema: map[string]any{"type": "object"},
		Run: func(ctx context.Context, args map[string]any) (string, error) { return "ok", nil }})

	out, err := ClassifyTurnsWithTools(context.Background(), c, nil, "", []Turn{{Role: "user", Content: "记住我偏好暗色主题"}}, reg)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if out.Kind != KindToolCall || out.Tool == nil || out.Tool.Tool != "memory_add" || out.Tool.ID != "toolu_1" {
		t.Fatalf("out = %+v", out)
	}
	if out.Tool.Arguments["entry"] != "偏好暗色主题" {
		t.Fatalf("args = %+v", out.Tool.Arguments)
	}
}

// TestClassifyToolUseDropsExtra verifies that text emitted alongside tool
// calls is preserved in Output.Note and that EVERY tool_use the model sent
// comes back in Output.Tools — executing only the first serialized a batch
// intent into one model round per call until the round budget ran out.
func TestClassifyToolUseDropsExtra(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		resp := map[string]any{
			"content": []map[string]any{
				{"type": "text", "text": "先读记忆再合并"},
				{"type": "tool_use", "id": "toolu_1", "name": "memory_read", "input": map[string]any{"target": "user"}},
				{"type": "tool_use", "id": "toolu_2", "name": "memory_add", "input": map[string]any{"target": "memory", "entry": "x"}},
			},
		}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	reg := NewRegistry()

	out, err := ClassifyTurnsWithTools(context.Background(), c, nil, "", []Turn{{Role: "user", Content: "合并记忆"}}, reg)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if out.Kind != KindToolCall || out.Tool == nil || out.Tool.Tool != "memory_read" || out.Tool.ID != "toolu_1" {
		t.Fatalf("out = %+v", out)
	}
	if !strings.Contains(out.Note, "先读记忆再合并") {
		t.Fatalf("note missing accompanying text: %q", out.Note)
	}
	calls := out.ToolCalls()
	if len(calls) != 2 || calls[1].Tool != "memory_add" || calls[1].ID != "toolu_2" {
		t.Fatalf("extra tool_use dropped instead of returned: %+v", calls)
	}
}

func TestCompleteTurnsWithToolsSendsTools(t *testing.T) {
	var gotTools int
	var gotToolChoice string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools      []map[string]any `json:"tools"`
			ToolChoice string           `json:"tool_choice"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		gotTools = len(req.Tools)
		gotToolChoice = req.ToolChoice
		w.Header().Set("content-type", "application/json")
		resp := map[string]any{"content": []map[string]string{{"type": "text", "text": "plain answer"}}}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-test", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	tools := []ToolSpec{{Name: "memory_add", Description: "remember", InputSchema: map[string]any{"type": "object"}}}
	if _, err := c.CompleteTurnsWithTools(context.Background(), "sys", []Turn{{Role: "user", Content: "hi"}}, tools); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if gotTools != 1 {
		t.Errorf("tools sent = %d, want 1", gotTools)
	}
	if gotToolChoice != "" {
		t.Errorf("tool_choice = %q, want empty (omitted; defaults to auto)", gotToolChoice)
	}
}

func TestMessageBlocksMarshal(t *testing.T) {
	// A turn carrying structured blocks must marshal content as an array (not a
	// string), which is what tool_use/tool_result require.
	m := message{Role: "user", Content: []ContentBlock{{Type: "tool_result", ToolUseID: "toolu_1", Content: "ok"}}}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, "tool_result") || !strings.Contains(s, "toolu_1") {
		t.Fatalf("marshal = %s", s)
	}
}

// TestCompleteRetriesServerError verifies a retryable 5xx is retried up to the
// budget and succeeds once the provider recovers (P1-3/P2-19 retry path).
func TestCompleteRetriesServerError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("content-type", "application/json")
		resp := map[string]any{"content": []map[string]string{{"type": "text", "text": "ok"}}}
		b, _ := json.Marshal(resp)
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	c.maxRetry = 2
	c.retryBase = time.Millisecond

	got, err := c.Complete(context.Background(), "sys", "hi")
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got != "ok" {
		t.Fatalf("got %q, want ok", got)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3 (2 failures + success)", calls.Load())
	}
}

// TestCompleteRetriesTransientTransport verifies a weak-network drop (the server
// accepts then closes before responding) is treated as transient and retried
// rather than silently dropped (P1-3).
func TestCompleteRetriesTransientTransport(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	var accepts atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			_ = conn.Close() // reset before any response: a weak-network drop
		}
	}()

	c, err := NewClient(config.ModelConfig{BaseURL: "http://" + ln.Addr().String(), APIKey: "sk", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	c.maxRetry = 1
	c.retryBase = time.Millisecond

	if _, err := c.Complete(context.Background(), "sys", "hi"); err == nil {
		t.Fatal("expected error after transport failures")
	}
	if got := accepts.Load(); got != 2 {
		t.Fatalf("accepts = %d, want 2 (initial + 1 retry)", got)
	}
}

// TestCompleteNoRetryClientError verifies a non-retryable 4xx is not retried:
// the client error is definitive, so retrying would waste a call (P1-3).
func TestCompleteNoRetryClientError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"bad"}}`))
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	c.maxRetry = 2
	c.retryBase = time.Millisecond

	if _, err := c.Complete(context.Background(), "sys", "hi"); err == nil {
		t.Fatal("expected error for 400")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (client error is not retried)", calls.Load())
	}
}

// TestNewClientMaxRetries verifies model.max_retries drives the retry
// budget: unset keeps the built-in default, a positive value sets it, and a
// negative disables retries entirely.
func TestNewClientMaxRetries(t *testing.T) {
	for _, tc := range []struct {
		configured int
		want       int
	}{
		{0, defaultMaxRetries},
		{9, 9},
		{50, 50},
		{-1, 0},
	} {
		c, err := NewClient(config.ModelConfig{BaseURL: "http://127.0.0.1:1", APIKey: "sk", Model: "m", MaxRetries: tc.configured})
		if err != nil {
			t.Fatalf("new client (max_retries=%d): %v", tc.configured, err)
		}
		if c.maxRetry != tc.want {
			t.Errorf("max_retries=%d → maxRetry = %d, want %d", tc.configured, c.maxRetry, tc.want)
		}
	}
}

// TestNewClientMaxTokensCap verifies a configured max_tokens above the
// provider's hard ceiling is clamped to it instead of being sent verbatim
// (MiniMax 400s past 524288), and that a "custom" endpoint pointing at a
// known vendor still picks up the cap via Detect.
func TestNewClientMaxTokensCap(t *testing.T) {
	// Named provider: over-cap is clamped, under/at-cap passes through, and
	// an unset max_tokens falls to the vendor default.
	c, err := NewClient(config.ModelConfig{Provider: "minimax", APIKey: "sk", MaxTokens: 1_000_000})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if c.maxTokens != 524288 || c.maxTokensCap != 524288 {
		t.Fatalf("over-cap maxTokens = %d (cap %d), want 524288", c.maxTokens, c.maxTokensCap)
	}
	if c.model != "MiniMax-M3" || c.contextWindow != 1_000_000 {
		t.Fatalf("catalogue defaults not applied: model=%q ctx=%d", c.model, c.contextWindow)
	}
	c, err = NewClient(config.ModelConfig{Provider: "minimax", APIKey: "sk", MaxTokens: 8192})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if c.maxTokens != 8192 {
		t.Fatalf("under-cap maxTokens = %d, want 8192", c.maxTokens)
	}
	c, err = NewClient(config.ModelConfig{Provider: "minimax", APIKey: "sk"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if c.maxTokens != 131072 {
		t.Fatalf("unset maxTokens = %d, want vendor default 131072", c.maxTokens)
	}
	// Unset on a 1M-window vendor auto-loads an eighth of the context —
	// deepseek's catalogue floor (4096) loses to 131072.
	c, err = NewClient(config.ModelConfig{Provider: "deepseek", APIKey: "sk"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if c.maxTokens != 131072 {
		t.Fatalf("deepseek auto maxTokens = %d, want 131072", c.maxTokens)
	}
	// A per-model spec narrows it again: MiniMax-M2.x is a 204800-window
	// model with a 196608-token completion ceiling.
	c, err = NewClient(config.ModelConfig{Provider: "minimax", APIKey: "sk", Model: "MiniMax-M2.7"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if c.maxTokens != 65536 || c.contextWindow != 204800 || c.maxTokensCap != 196608 {
		t.Fatalf("M2.7: maxTokens=%d ctx=%d cap=%d, want 65536/204800/196608", c.maxTokens, c.contextWindow, c.maxTokensCap)
	}

	// A "custom" row pointing at MiniMax resolves the vendor by Detect, so
	// the same clamp applies without a named provider.
	c, err = NewClient(config.ModelConfig{
		Provider: "custom", APIType: "anthropic",
		BaseURL: "https://api.minimax.cn/anthropic", APIKey: "sk",
		Model: "MiniMax-M3", MaxTokens: 1_000_000,
	})
	if err != nil {
		t.Fatalf("new client (custom→minimax): %v", err)
	}
	if c.maxTokens != 524288 || c.contextWindow != 1_000_000 {
		t.Fatalf("detected tuning not applied: maxTokens=%d ctx=%d", c.maxTokens, c.contextWindow)
	}

	// DeepSeek caps one completion at 384K per its /models metadata — a
	// second capped vendor through the same path.
	c, err = NewClient(config.ModelConfig{Provider: "deepseek", APIKey: "sk", MaxTokens: 1_000_000})
	if err != nil {
		t.Fatalf("new client (deepseek): %v", err)
	}
	if c.maxTokens != 393216 || c.maxTokensCap != 393216 {
		t.Fatalf("deepseek maxTokens = %d (cap %d), want 393216", c.maxTokens, c.maxTokensCap)
	}

	// A provider with no known ceiling leaves an over-sized value
	// untouched (kimi publishes none), while the openai default
	// (gpt-6.1-sol → GPT-6 family spec) clamps to its 128K ceiling — and
	// a gpt-4o model still clamps to 16384 through its own spec.
	c, err = NewClient(config.ModelConfig{Provider: "kimi", APIKey: "sk", MaxTokens: 1_000_000})
	if err != nil {
		t.Fatalf("new client (kimi): %v", err)
	}
	if c.maxTokens != 1_000_000 || c.maxTokensCap != 0 {
		t.Fatalf("uncapped provider: maxTokens=%d cap=%d, want verbatim + no cap", c.maxTokens, c.maxTokensCap)
	}
	c, err = NewClient(config.ModelConfig{Provider: "openai", APIKey: "sk", MaxTokens: 1_000_000})
	if err != nil {
		t.Fatalf("new client (openai): %v", err)
	}
	if c.maxTokens != 128000 || c.contextWindow != 1050000 {
		t.Fatalf("gpt-6.1-sol maxTokens=%d ctx=%d, want 128000/1050000", c.maxTokens, c.contextWindow)
	}
	c, err = NewClient(config.ModelConfig{Provider: "openai", APIKey: "sk", Model: "gpt-4o", MaxTokens: 1_000_000})
	if err != nil {
		t.Fatalf("new client (gpt-4o): %v", err)
	}
	if c.maxTokens != 16384 {
		t.Fatalf("gpt-4o maxTokens = %d, want spec cap 16384", c.maxTokens)
	}
}

// TestRetryDelayCap verifies the backoff grows exponentially and then caps at
// maxRetryDelay, so a deep configured budget (e.g. max_retries: 50) keeps
// waiting longer instead of wrapping the duration into a busy-loop.
func TestRetryDelayCap(t *testing.T) {
	c := &Client{retryBase: 500 * time.Millisecond}
	if got := c.retryDelay(1); got != 500*time.Millisecond {
		t.Fatalf("retryDelay(1) = %v, want 500ms", got)
	}
	if got := c.retryDelay(3); got != 2*time.Second {
		t.Fatalf("retryDelay(3) = %v, want 2s", got)
	}
	if got := c.retryDelay(30); got != maxRetryDelay {
		t.Fatalf("retryDelay(30) = %v, want cap %v", got, maxRetryDelay)
	}
	if got := c.retryDelay(60); got != maxRetryDelay {
		t.Fatalf("retryDelay(60) = %v, want cap %v (no int64 wrap)", got, maxRetryDelay)
	}
}

// TestWrapAPIErrorActionableMessages verifies the error→guidance mapping: a
// rejected key, a wrong endpoint, a rate limit, and an outage each produce a
// distinct user-facing message that names the knob to fix, instead of the
// generic "try again later".
func TestWrapAPIErrorActionableMessages(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantSub string
	}{
		{"unauthorized", &statusError{status: http.StatusUnauthorized, body: "bad key"}, "api_key"},
		{"forbidden", &statusError{status: http.StatusForbidden, body: "denied"}, "api_key"},
		{"not found", &statusError{status: http.StatusNotFound, body: "no route"}, "base_url"},
		{"rate limited after retries", &retryableError{status: http.StatusTooManyRequests, body: "slow down"}, "rate-limiting"},
		{"server down after retries", &retryableError{status: http.StatusBadGateway, body: "boom"}, "temporarily unavailable"},
		{"unreachable", &transientError{err: errors.New("connection refused")}, "cannot reach"},
		{"no key", ErrNoKey, "API key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := WrapAPIError(tc.err)
			var ce *ClassifyError
			if !errors.As(wrapped, &ce) {
				t.Fatalf("WrapAPIError(%v) = %T, want *ClassifyError", tc.err, wrapped)
			}
			if !strings.Contains(ce.UserMsg, tc.wantSub) {
				t.Fatalf("UserMsg = %q, want substring %q", ce.UserMsg, tc.wantSub)
			}
		})
	}
	// The message follows the caller's locale — a zh ask gets the zh guidance,
	// not a Chinese-strings-only build leaking into every front end.
	wrapped := WrapAPIError(&transientError{err: errors.New("connection refused")}, i18n.ChineseSimp)
	var ce *ClassifyError
	if !errors.As(wrapped, &ce) || !strings.Contains(ce.UserMsg, "无法连接") {
		t.Fatalf("zh locale should produce the zh message, got %q", wrapped)
	}
}

// TestClassifySurfacesActionableError runs the full path — a 401 from the
// provider must reach the caller as the "fix your api_key" message, not the
// generic fallback.
func TestClassifySurfacesActionableError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`))
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk-wrong", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	_, err = Classify(context.Background(), c, nil, "", "hi")
	if err == nil {
		t.Fatal("expected error for 401")
	}
	var ce *ClassifyError
	if !errors.As(err, &ce) {
		t.Fatalf("err = %T (%v), want *ClassifyError", err, err)
	}
	if !strings.Contains(ce.Error(), "api_key") {
		t.Fatalf("message = %q, want api_key guidance", ce.Error())
	}
}

// TestNewClientRejectsPlainHTTP verifies the endpoint guard (M2): a remote
// http:// base_url would send the API key cleartext and must be rejected at
// construction, while loopback http stays allowed for a local dev model —
// the same semantics the commander applies to adapter endpoints (D7).
func TestNewClientRejectsPlainHTTP(t *testing.T) {
	if _, err := NewClient(config.ModelConfig{BaseURL: "http://api.deepseek.com/anthropic", APIKey: "sk"}); err == nil {
		t.Fatal("expected error for a non-https remote base_url")
	}
	for _, base := range []string{"http://127.0.0.1:8080", "http://localhost:11434", "https://api.deepseek.com/anthropic"} {
		if _, err := NewClient(config.ModelConfig{BaseURL: base, APIKey: "sk"}); err != nil {
			t.Fatalf("base_url %q should be accepted: %v", base, err)
		}
	}
}

// ---- streaming delta guard ----

// startStreamServer spins up a fake OpenAI-compatible SSE endpoint emitting
// the given text chunks as content deltas, then [DONE].
func startStreamServer(t *testing.T, chunks []string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, c := range chunks {
			b, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]string{"content": c}}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(config.ModelConfig{APIType: "openai", BaseURL: srv.URL, APIKey: "sk", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return c
}

// TestDeltaGuardSuppressesStructuredOutput verifies the guard's core rule: a
// task spec streams as bare JSON, and raw JSON must never reach the user —
// deltas are withheld while still not counting as delivered (so a mid-stream
// transport drop stays retryable).
func TestDeltaGuardSuppressesStructuredOutput(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on(`{"kind":`)
	g.on(`"task":{}}`)
	if len(got) != 0 {
		t.Fatalf("forwarded %q, want structured output fully suppressed", got)
	}
	if g.delivered {
		t.Fatal("suppressed deltas must not count as delivered (stream stays retryable)")
	}
}

// TestDeltaGuardStreamsProseWithBufferedPrefix verifies prose streams live,
// with the whitespace buffered during the decision flushed ahead of it.
func TestDeltaGuardStreamsProseWithBufferedPrefix(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("\n\n") // whitespace-only: buffered, nothing forwarded yet
	g.on("你好")   // decision: prose; the buffered prefix flushes with it
	g.on("，世界")
	if strings.Join(got, "") != "\n\n你好，世界" {
		t.Fatalf("forwarded %q, want the buffered prefix plus live deltas", got)
	}
	if !g.delivered {
		t.Fatal("prose must count as delivered")
	}
}

// TestDeltaGuardSuppressesFencedJSON verifies the ```json fence form of a
// structured output is suppressed too.
func TestDeltaGuardSuppressesFencedJSON(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("```json\n")
	g.on(`{"kind":"task"}`)
	g.on("\n```")
	if len(got) != 0 || g.delivered {
		t.Fatalf("forwarded %q delivered=%v, want fenced JSON fully suppressed", got, g.delivered)
	}
}

// TestDeltaGuardSuppressesJSONAfterProseLeadIn covers the reasoning-preamble
// shape seen live: the model thinks out loud in prose, then emits the task
// JSON on its own line. The prose streams; the JSON must not (the parsed
// Output renders it). The structured start may split across deltas.
func TestDeltaGuardSuppressesJSONAfterProseLeadIn(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("需要查一下状态。\n")
	g.on("\n{") // the newline pair + '{' split right at the boundary
	g.on(`"kind":"task","task":{}}`)
	joined := strings.Join(got, "")
	if joined != "需要查一下状态。\n\n" {
		t.Fatalf("forwarded %q, want the lead-in prose only", joined)
	}
	if g.delivered != true {
		t.Fatal("prose lead-in counts as delivered once forwarded")
	}
	if !g.structured {
		t.Fatal("guard must latch structured once the JSON line starts")
	}
}

// TestDeltaGuardFlushesUnclosedSuspect verifies a '{' candidate whose object
// never closes is released as prose at end-of-stream — the parser takes the
// whole text as an answer then, so the withheld bytes must not vanish.
func TestDeltaGuardFlushesUnclosedSuspect(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("结果是 {未闭合")
	if strings.Join(got, "") != "结果是 " {
		t.Fatalf("premature forward %q, want the '{' still withheld", got)
	}
	g.flush()
	if strings.Join(got, "") != "结果是 {未闭合" {
		t.Fatalf("flush forwarded %q, want the unclosed '{' released as prose", got)
	}
}

// TestDeltaGuardInlineBracesStillStream pins the counter-case: an inline
// '{...}' that fails the envelope check is withheld only until its balanced
// close — then it streams verbatim, and nothing after it is suppressed.
func TestDeltaGuardInlineBracesStillStream(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("格式是 {host} 占位符")
	g.on("，注意 ``code`` 标记。")
	g.flush()
	if strings.Join(got, "") != "格式是 {host} 占位符，注意 ``code`` 标记。" {
		t.Fatalf("inline braces must stream verbatim, got %q", got)
	}
}

// TestDeltaGuardStreamsFencedCodeBlock is the reported regression: a normal
// answer quoting a spec inside a ``` fence must stream in full. A fence is
// not a directive — before the fix everything from the first fence on was
// swallowed as "structured JSON", so the user saw only the lead-in.
func TestDeltaGuardStreamsFencedCodeBlock(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("原样抄给你：\n\n")
	g.on("```\n在 Windows 机器上构建网站\n```\n\n")
	g.on("就这样。")
	g.flush()
	want := "原样抄给你：\n\n```\n在 Windows 机器上构建网站\n```\n\n就这样。"
	if strings.Join(got, "") != want {
		t.Fatalf("fenced answer truncated: %q, want %q", got, want)
	}
}

// TestDeltaGuardStreamsFenceOpenedAnswer covers a response that OPENs on a
// code fence — the fence is answer prose, not a wrapped directive, and must
// stream once the inner content proves not to be a '{' object.
func TestDeltaGuardStreamsFenceOpenedAnswer(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("```python\n")
	g.on("print('hi')\n")
	g.on("```")
	g.flush()
	want := "```python\nprint('hi')\n```"
	if strings.Join(got, "") != want {
		t.Fatalf("fence-opened answer lost: %q, want %q", got, want)
	}
}

// TestDeltaGuardSuppressesFencedTaskDirective pins the mid-prose directive
// case: prose, then a ```json fence whose content IS a valid task envelope.
// The prose streams and the JSON stays hidden — mirroring ParseOutput, whose
// extractJSONObject ignores the fence and takes the object.
func TestDeltaGuardSuppressesFencedTaskDirective(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("马上办：\n")
	g.on("```json\n")
	g.on(`{"kind":"task","task":{"title":"跑测试","context_type":"command","requires":{"abilities":["lint"]}}}`)
	g.on("\n```")
	g.flush()
	want := "马上办：\n```json\n"
	if strings.Join(got, "") != want {
		t.Fatalf("forwarded %q, want prose + the fence line only", got)
	}
	if !g.structured {
		t.Fatal("a fenced task envelope must still count as structured")
	}
}

// TestDeltaGuardReleasesQuotedJSON covers a model showing JSON as part of an
// explanation: a balanced object that is NOT an envelope is released as
// prose, and the parser's first-'{'-wins rule means a later real directive
// shape in the same text stays prose too — ParseOutput takes the whole text
// as an answer in exactly this case.
func TestDeltaGuardReleasesQuotedJSON(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("响应形如 ")
	g.on(`{"a":1}`)
	g.on("，后面跟 ")
	g.on(`{"kind":"task","task":{}}`)
	g.flush()
	want := `响应形如 {"a":1}，后面跟 {"kind":"task","task":{}}`
	if strings.Join(got, "") != want {
		t.Fatalf("quoted JSON truncated: %q, want %q", got, want)
	}
	if g.structured {
		t.Fatal("a non-envelope '{' must not latch structured")
	}
}

// TestDeltaGuardReleasesIllustrativeDirective mirrors the parser's
// illustrative-marker check: '{'…'}' introduced as an example ("示例") is
// prose showing a directive, not committing to one — it must stream.
func TestDeltaGuardReleasesIllustrativeDirective(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("任务格式示例：")
	g.on(`{"kind":"task","task":{"title":"跑测试","context_type":"command","requires":{"abilities":["lint"]}}}`)
	g.flush()
	want := `任务格式示例：{"kind":"task","task":{"title":"跑测试","context_type":"command","requires":{"abilities":["lint"]}}}`
	if strings.Join(got, "") != want {
		t.Fatalf("illustrative JSON swallowed: %q, want %q", got, want)
	}
}

// TestDeltaGuardReleasesLongLeadInDirective mirrors the parser's lead-in
// budget: more than jsonLeadInMax bytes of prose before the '{' means the
// object cannot be a directive, so it streams like any other answer text.
func TestDeltaGuardReleasesLongLeadInDirective(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	lead := strings.Repeat("铺垫。", 800) // 2400 bytes > jsonLeadInMax
	g.on(lead)
	g.on(`{"kind":"task","task":{"title":"跑测试","context_type":"command","requires":{"abilities":["lint"]}}}`)
	g.flush()
	want := lead + `{"kind":"task","task":{"title":"跑测试","context_type":"command","requires":{"abilities":["lint"]}}}`
	if strings.Join(got, "") != want {
		t.Fatalf("long lead-in JSON swallowed: %q, want %q", got, want)
	}
}

// TestDeltaGuardUnwrapsMidStreamAnswerEnvelope covers {"kind":"answer"}: the
// parser unwraps the envelope to its inner answer, so the guard streams that
// text in place of the raw JSON — the model's words must reach the user.
func TestDeltaGuardUnwrapsMidStreamAnswerEnvelope(t *testing.T) {
	var got []string
	g := newDeltaGuard(func(s string) { got = append(got, s) }, nil)
	g.on("结果如下：")
	g.on(`{"kind":"answer","answer":"里面的话"}`)
	g.flush()
	if strings.Join(got, "") != "结果如下：里面的话" {
		t.Fatalf("answer envelope not unwrapped: %q", got)
	}
}

// TestStreamCapturesOpenAIReasoning verifies Phase 1.3 for the OpenAI path:
// chain-of-thought on delta.reasoning_content is surfaced live to the reasoning
// sink and kept entirely out of the answer text (D14). The answer content still
// streams to onDelta and lands in Response.Text.
func TestStreamCapturesOpenAIReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		emit := func(delta map[string]string) {
			b, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": delta}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
		emit(map[string]string{"reasoning_content": "let me "})
		emit(map[string]string{"reasoning_content": "think…"})
		emit(map[string]string{"content": "Hello"})
		emit(map[string]string{"content": " world"})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(config.ModelConfig{APIType: "openai", BaseURL: srv.URL, APIKey: "sk", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	var answer, reasoning []string
	resp, err := c.StreamTurnsWithTools(context.Background(), "", []Turn{{Role: "user", Content: "hi"}}, nil,
		func(s string) { answer = append(answer, s) },
		func(s string) { reasoning = append(reasoning, s) })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got := strings.Join(reasoning, ""); got != "let me think…" {
		t.Fatalf("reasoning sink = %q, want the chain-of-thought delivered live", got)
	}
	if got := strings.Join(answer, ""); got != "Hello world" {
		t.Fatalf("answer sink = %q, want only the answer content", got)
	}
	if resp.Text != "Hello world" {
		t.Fatalf("Response.Text = %q, want the answer with no reasoning folded in", resp.Text)
	}
	if resp.Reasoning != "let me think…" {
		t.Fatalf("Response.Reasoning = %q, want the captured chain-of-thought", resp.Reasoning)
	}
}

// TestStreamCapturesAnthropicReasoning verifies Phase 1.3 for the Anthropic
// path: a thinking block streams thinking_delta events to the reasoning sink
// and is kept out of the answer text (D14).
func TestStreamCapturesAnthropicReasoning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		emit := func(ev map[string]any) {
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
		// A thinking block at index 0, then an answer text block at index 1.
		emit(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking"}})
		emit(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": "weigh "}})
		emit(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": "options"}})
		emit(map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "text"}})
		emit(map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "text_delta", "text": "Answer."}})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(config.ModelConfig{BaseURL: srv.URL, APIKey: "sk", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	var answer, reasoning []string
	resp, err := c.StreamTurnsWithTools(context.Background(), "", []Turn{{Role: "user", Content: "hi"}}, nil,
		func(s string) { answer = append(answer, s) },
		func(s string) { reasoning = append(reasoning, s) })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got := strings.Join(reasoning, ""); got != "weigh options" {
		t.Fatalf("reasoning sink = %q, want the thinking block delivered live", got)
	}
	if got := strings.Join(answer, ""); got != "Answer." {
		t.Fatalf("answer sink = %q, want only the text block", got)
	}
	if resp.Text != "Answer." {
		t.Fatalf("Response.Text = %q, want no thinking folded in", resp.Text)
	}
	if resp.Reasoning != "weigh options" {
		t.Fatalf("Response.Reasoning = %q, want the captured thinking", resp.Reasoning)
	}
}

// TestStreamSuppressesTaskJSONEndToEnd runs the guard through the real
// streaming path: a task-JSON response streams nothing to onDelta while the
// full text still arrives in the Response.
func TestStreamSuppressesTaskJSONEndToEnd(t *testing.T) {
	taskJSON := `{"kind":"task","task":{"title":"跑测试","context_type":"command","requires":{"abilities":["lint"]}}}`
	c := startStreamServer(t, []string{`{"kind":"task",`, `"task":{"title":"跑测试",`, `"context_type":"command","requires":{"abilities":["lint"]}}}`})

	var got []string
	resp, err := c.StreamTurnsWithTools(context.Background(), "", []Turn{{Role: "user", Content: "跑下测试"}}, nil, func(s string) { got = append(got, s) }, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("onDelta got %q, want the task JSON suppressed", got)
	}
	if resp.Text != taskJSON {
		t.Fatalf("text = %q, want the full JSON in the response", resp.Text)
	}
}

// TestStreamFencedAnswerEndToEnd runs the reported regression through the real
// SSE path: an answer that quotes a block inside a ``` fence must reach
// onDelta in full. Before the fix the guard latched "structured" at the first
// fence and dropped every later delta — and because the prefix had been
// delivered, the caller never re-rendered the complete answer either.
func TestStreamFencedAnswerEndToEnd(t *testing.T) {
	chunks := []string{
		"原样抄给你：\n\n",
		"```\n在 Windows 机器上构建网站\n",
		"```\n\n",
		"其余说明。",
	}
	full := strings.Join(chunks, "")
	c := startStreamServer(t, chunks)
	var got []string
	resp, err := c.StreamTurnsWithTools(context.Background(), "", []Turn{{Role: "user", Content: "hi"}}, nil, func(s string) { got = append(got, s) }, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if strings.Join(got, "") != full {
		t.Fatalf("onDelta got %q, want the full fenced answer", got)
	}
	if resp.Text != full {
		t.Fatalf("resp.Text = %q, want %q", resp.Text, full)
	}
}

// TestStreamRetriesThenSuppressesStructured verifies the retry and the guard
// compose: a 429 first attempt is retried (nothing was delivered — the JSON
// was suppressed), and the successful replay still streams nothing raw.
func TestStreamRetriesThenSuppressesStructured(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("rate limited"))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, c := range []string{`{"kind":`, `"task":{}}`} {
			b, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"delta": map[string]string{"content": c}}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(config.ModelConfig{APIType: "openai", BaseURL: srv.URL, APIKey: "sk", Model: "m"})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	c.maxRetry = 2
	c.retryBase = time.Millisecond

	var got []string
	resp, err := c.StreamTurnsWithTools(context.Background(), "", []Turn{{Role: "user", Content: "hi"}}, nil, func(s string) { got = append(got, s) }, nil)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2 (429 then success)", calls.Load())
	}
	if len(got) != 0 {
		t.Fatalf("onDelta got %q, want structured output suppressed", got)
	}
	if resp.Text != `{"kind":"task":{}}` {
		t.Fatalf("text = %q", resp.Text)
	}
}

func TestURLNormalizers(t *testing.T) {
	testsOAI := []struct {
		in   string
		want string
	}{
		{"", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/v1", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/v1/", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/v1/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"https://dashscope.aliyuncs.com/compatible-mode/v1", "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions"},
		{"https://api.siliconflow.cn/v1", "https://api.siliconflow.cn/v1/chat/completions"},
		{"https://open.bigmodel.cn/api/paas/v4", "https://open.bigmodel.cn/api/paas/v4/chat/completions"},
		{"http://localhost:11434", "http://localhost:11434/v1/chat/completions"},
		{"http://localhost:11434/v1", "http://localhost:11434/v1/chat/completions"},
		{"http://127.0.0.1:8000/v1", "http://127.0.0.1:8000/v1/chat/completions"},
	}
	for _, tt := range testsOAI {
		if got := openAIURL(tt.in); got != tt.want {
			t.Errorf("openAIURL(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}

	testsAnth := []struct {
		in   string
		want string
	}{
		{"", "https://api.deepseek.com/anthropic/v1/messages"},
		{"https://api.anthropic.com", "https://api.anthropic.com/v1/messages"},
		{"https://api.anthropic.com/v1", "https://api.anthropic.com/v1/messages"},
		{"https://api.anthropic.com/v1/messages", "https://api.anthropic.com/v1/messages"},
		{"https://api.deepseek.com/anthropic", "https://api.deepseek.com/anthropic/v1/messages"},
		{"https://api.deepseek.com/anthropic/v1", "https://api.deepseek.com/anthropic/v1/messages"},
		// A full messages URL with no /v1 segment is a relay's own mount point:
		// it keeps its exact path, as it did before the base was normalized.
		{"https://relay.example.com/anthropic/messages", "https://relay.example.com/anthropic/messages"},
		{"https://relay.example.com/messages", "https://relay.example.com/messages"},
	}
	for _, tt := range testsAnth {
		if got := anthropicURL(tt.in); got != tt.want {
			t.Errorf("anthropicURL(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestBuildOAIRequestReasoningModels(t *testing.T) {
	reqO1 := buildOAIRequest("o1-mini", 2048, true, nil, nil, "key")
	if reqO1.MaxCompletionTokens != 2048 || reqO1.MaxTokens != 0 {
		t.Fatalf("o1-mini should use MaxCompletionTokens: %+v", reqO1)
	}

	reqO3 := buildOAIRequest("o3-mini", 4096, false, nil, nil, "")
	if reqO3.MaxCompletionTokens != 4096 || reqO3.MaxTokens != 0 {
		t.Fatalf("o3-mini should use MaxCompletionTokens: %+v", reqO3)
	}

	reqGPT4 := buildOAIRequest("gpt-4o", 1024, true, nil, nil, "")
	if reqGPT4.MaxTokens != 1024 || reqGPT4.MaxCompletionTokens != 0 {
		t.Fatalf("gpt-4o should use MaxTokens: %+v", reqGPT4)
	}

	// GPT-5/6 are reasoning models — OpenAI rejects legacy max_tokens on them.
	for _, m := range []string{"gpt-6.1-sol", "gpt-6-astra", "gpt-5.4-mini"} {
		req := buildOAIRequest(m, 2048, true, nil, nil, "")
		if req.MaxCompletionTokens != 2048 || req.MaxTokens != 0 {
			t.Fatalf("%s should use MaxCompletionTokens: %+v", m, req)
		}
	}
}

func TestParseOpenAIReasoningVariants(t *testing.T) {
	// 1. reasoning_content (DeepSeek, SiliconFlow, vLLM)
	r1 := &oaiResponse{
		Choices: []struct {
			Message struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		}{
			{Message: struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			}{Content: "Hello", ReasoningContent: "DeepSeek thinking"}},
		},
	}
	resp1 := parseOpenAIResponse(r1)
	if resp1.Text != "Hello" || resp1.Reasoning != "DeepSeek thinking" {
		t.Fatalf("reasoning_content failed: %+v", resp1)
	}

	// 2. reasoning (Ollama, LM Studio)
	r2 := &oaiResponse{
		Choices: []struct {
			Message struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		}{
			{Message: struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			}{Content: "World", Reasoning: "Ollama reasoning"}},
		},
	}
	resp2 := parseOpenAIResponse(r2)
	if resp2.Text != "World" || resp2.Reasoning != "Ollama reasoning" {
		t.Fatalf("reasoning failed: %+v", resp2)
	}

	// 3. thought (Gemini proxy, OpenRouter)
	r3 := &oaiResponse{
		Choices: []struct {
			Message struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		}{
			{Message: struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			}{Content: "Hi", Thought: "Gemini thought"}},
		},
	}
	resp3 := parseOpenAIResponse(r3)
	if resp3.Text != "Hi" || resp3.Reasoning != "Gemini thought" {
		t.Fatalf("thought failed: %+v", resp3)
	}

	// 4. thinking (Groq/Cloudflare)
	r4 := &oaiResponse{
		Choices: []struct {
			Message struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		}{
			{Message: struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			}{Content: "Yes", Thinking: "Groq thinking"}},
		},
	}
	resp4 := parseOpenAIResponse(r4)
	if resp4.Text != "Yes" || resp4.Reasoning != "Groq thinking" {
		t.Fatalf("thinking failed: %+v", resp4)
	}

	// 5. Inlined <think> block in content
	r5 := &oaiResponse{
		Choices: []struct {
			Message struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		}{
			{Message: struct {
				Content          string        `json:"content"`
				ReasoningContent string        `json:"reasoning_content"`
				Reasoning        string        `json:"reasoning"`
				Thought          string        `json:"thought"`
				Thinking         string        `json:"thinking"`
				ToolCalls        []oaiToolCall `json:"tool_calls"`
			}{Content: "<think>raw thoughts</think>Clean Answer"}},
		},
	}
	resp5 := parseOpenAIResponse(r5)
	if resp5.Text != "Clean Answer" {
		t.Fatalf("inlined think strip failed: %+v", resp5)
	}
}

func TestOAIAccumulatorStreamReasoning(t *testing.T) {
	acc := &oaiAccumulator{}
	var deliveredDelta []string
	var deliveredReasoning []string

	onDelta := func(s string) { deliveredDelta = append(deliveredDelta, s) }
	onReason := func(s string) { deliveredReasoning = append(deliveredReasoning, s) }

	chunks := []string{
		`{"choices":[{"delta":{"thought":"Analyzing step 1. "}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"Step 2 reasoning. "}}]}`,
		`{"choices":[{"delta":{"content":"Answer"}}]}`,
		`{"choices":[{"delta":{"content":" part 2."}}]}`,
	}

	for _, cJSON := range chunks {
		var chunk oaiChunk
		if err := json.Unmarshal([]byte(cJSON), &chunk); err != nil {
			t.Fatalf("unmarshal chunk: %v", err)
		}
		acc.feed(&chunk, onDelta, onReason)
	}

	res := acc.result()
	if res.Text != "Answer part 2." {
		t.Fatalf("text = %q, want 'Answer part 2.'", res.Text)
	}
	if res.Reasoning != "Analyzing step 1. Step 2 reasoning. " {
		t.Fatalf("reasoning = %q", res.Reasoning)
	}
	if len(deliveredDelta) != 2 || len(deliveredReasoning) != 2 {
		t.Fatalf("callbacks delta=%v, reasoning=%v", deliveredDelta, deliveredReasoning)
	}
}

// TestPromptLocaleResolution pins the one resolution both the prompt builder
// and the classification cache key go through: an explicit locale wins,
// ASCII-only output forces English, and an unset locale falls back to the
// process locale. A drift between the two callers keyed verdicts to a
// rendering the model never saw — and, with the single-entry device memo,
// made them rebuild each other's summary on every ask.
func TestPromptLocaleResolution(t *testing.T) {
	if got := promptLocale(PromptOptions{UserLocale: i18n.Japanese}); got != i18n.Japanese {
		t.Fatalf("explicit locale = %q, want ja", got)
	}
	if got := promptLocale(PromptOptions{UserLocale: i18n.Japanese, ASCIIOnly: true}); got != i18n.Japanese {
		t.Fatalf("explicit locale must win over ASCII-only, got %q", got)
	}
	if got := promptLocale(PromptOptions{ASCIIOnly: true}); got != i18n.English {
		t.Fatalf("ASCII-only locale = %q, want en", got)
	}
	if got := promptLocale(PromptOptions{}); got != i18n.Detect() {
		t.Fatalf("unset locale = %q, want the process locale %q", got, i18n.Detect())
	}
}

// TestNewClientOpenCodeEndpoints pins the two OpenCode rows at client
// construction: each model rides its roster's SDK base (Zen /zen/v1, Go
// /zen/go/v1) on the OpenAI dialect, a config still carrying a retired
// /inference URL is migrated onto the current catalogue endpoint, a relay the
// user pointed at is left alone, and the Go row's required session header is
// minted once per client.
func TestNewClientOpenCodeEndpoints(t *testing.T) {
	zen, err := NewClient(config.ModelConfig{
		Provider: "opencode", APIKey: "oc_sk_test", Model: "deepseek-v4.1-flash-free",
	})
	if err != nil {
		t.Fatalf("zen client: %v", err)
	}
	if zen.baseURL != "https://opencode.ai/zen/v1" || zen.apiType != config.APITypeOpenAI {
		t.Fatalf("zen client = %s %s", zen.apiType, zen.baseURL)
	}

	gop, err := NewClient(config.ModelConfig{
		Provider: "opencode-go", APIKey: "oc_sk_test", Model: "claude-haiku-5-5",
	})
	if err != nil {
		t.Fatalf("go client: %v", err)
	}
	if gop.baseURL != "https://opencode.ai/zen/go/v1" || gop.apiType != config.APITypeOpenAI {
		t.Fatalf("go client = %s %s", gop.apiType, gop.baseURL)
	}

	// A config written against the retired /inference surface is a catalogue
	// restatement, not a user relay: it is rebased onto the row's endpoint.
	legacy, err := NewClient(config.ModelConfig{
		Provider: "opencode-go", APIType: config.APITypeOpenAI,
		BaseURL: "https://opencode.ai/inference/openai/v1",
		APIKey:  "oc_sk_test", Model: "deepseek-v4.1-flash",
	})
	if err != nil {
		t.Fatalf("legacy client: %v", err)
	}
	if legacy.baseURL != "https://opencode.ai/zen/go/v1" {
		t.Fatalf("legacy base = %s, want the current Go endpoint", legacy.baseURL)
	}

	// The harness shorthand (no /v1) is rebased onto the API base, and an
	// explicit Anthropic dialect is kept: /zen/go/v1/messages serves both.
	shorthand, err := NewClient(config.ModelConfig{
		Provider: "opencode-go", APIType: config.APITypeAnthropic,
		BaseURL: "https://opencode.ai/zen/go", APIKey: "oc_sk_test",
		Model: "deepseek-v4.1-flash",
	})
	if err != nil {
		t.Fatalf("shorthand client: %v", err)
	}
	if shorthand.baseURL != "https://opencode.ai/zen/go/v1" || shorthand.apiType != config.APITypeAnthropic {
		t.Fatalf("shorthand client = %s %s, want /zen/go/v1 anthropic", shorthand.apiType, shorthand.baseURL)
	}
	if got := shorthand.extraHeaders["x-opencode-session"]; !strings.HasPrefix(got, "ses_") {
		t.Fatalf("shorthand session header = %q", got)
	}

	// The session header is present and stable for the client's lifetime.
	sess := ""
	for k, v := range gop.extraHeaders {
		if strings.EqualFold(k, "x-opencode-session") {
			sess = v
		}
	}
	if !strings.HasPrefix(sess, "ses_") {
		t.Fatalf("session header = %q, want a ses_ id", sess)
	}
	if gop.extraHeaders["x-opencode-session"] != sess {
		t.Fatalf("session id changed between reads")
	}

	// A user-supplied session id wins over the minted one.
	own, err := NewClient(config.ModelConfig{
		Provider: "opencode-go", APIKey: "oc_sk_test", Model: "deepseek-v4.1-flash",
		Headers: map[string]string{"X-OpenCode-Session": "ses_user"},
	})
	if err != nil {
		t.Fatalf("own session client: %v", err)
	}
	if own.extraHeaders["X-OpenCode-Session"] != "ses_user" {
		t.Fatalf("user session id was overwritten: %v", own.extraHeaders)
	}

	// An endpoint the user pointed elsewhere is not rebased.
	relay, err := NewClient(config.ModelConfig{
		Provider: "opencode-go", BaseURL: "https://relay.example.com/v1",
		APIKey: "oc_sk_test", Model: "kimi-k3",
	})
	if err != nil {
		t.Fatalf("relay client: %v", err)
	}
	if relay.baseURL != "https://relay.example.com/v1" {
		t.Fatalf("relay base = %s, want the user's endpoint", relay.baseURL)
	}
}

// TestSessionHeaderIsPerConversation: one client serves a whole node, and the
// console's engine is exactly that — a single client for every thread. The
// session id therefore has to follow the conversation, not the client: with
// one shared id every thread the node served landed in one provider-side
// session, sharing its routing, cache and rate accounting.
func TestSessionHeaderIsPerConversation(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("x-opencode-session"))
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","object":"chat.completion","created":1,"model":"x","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer srv.Close()

	c, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI,
		BaseURL: srv.URL, APIKey: "k", Model: "m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.sessionHeader != "" {
		t.Fatalf("a plain relay minted a session header: %q", c.sessionHeader)
	}

	// The Go gateway is detected by endpoint, so point a custom row at it and
	// only exercise the header decision (the request never leaves the test).
	// Both halves are set the way NewClient leaves them: the minted id rides
	// extraHeaders as well, so a caller that scopes nothing still sends one.
	c.sessionHeader, c.sessionID = "x-opencode-session", "ses_client"
	c.extraHeaders = map[string]string{"x-opencode-session": c.sessionID}

	ctxA := WithSessionID(context.Background(), "console-thread-a")
	ctxB := WithSessionID(context.Background(), "console-thread-b")
	for _, ctx := range []context.Context{ctxA, ctxB} {
		if _, err := c.Complete(ctx, "s", "u"); err != nil {
			t.Fatalf("complete: %v", err)
		}
	}
	// Same conversation twice: the provider-side session must be stable, or
	// its cache and routing reset on every turn.
	if _, err := c.Complete(ctxA, "s", "u"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("requests = %d, want 3", len(got))
	}
	if got[0] == got[1] {
		t.Fatalf("two conversations shared session id %q", got[0])
	}
	if got[0] != got[2] {
		t.Fatalf("one conversation changed session id between turns: %q then %q", got[0], got[2])
	}
	for _, v := range got {
		if !strings.HasPrefix(v, "ses_") || len(v) != len("ses_")+32 {
			t.Fatalf("session id %q is not a minted token", v)
		}
	}

	// No conversation scope: the client's own id stands, so a probe or a
	// one-shot Complete still satisfies the gateway.
	if _, err := c.Complete(context.Background(), "s", "u"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if last := got[len(got)-1]; last != "ses_client" {
		t.Fatalf("unscoped request sent %q, want the client's own id", last)
	}
}

// TestSessionHeaderUserPinWins: an operator who wrote the header into
// model.headers made an explicit choice and it applies to every conversation.
func TestSessionHeaderUserPinWins(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("x-opencode-session")
		w.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","object":"chat.completion","created":1,"model":"x","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer srv.Close()
	c, err := NewClient(config.ModelConfig{
		Provider: "custom", APIType: config.APITypeOpenAI,
		BaseURL: srv.URL, APIKey: "k", Model: "m",
		Headers: map[string]string{"X-OpenCode-Session": "ses_pinned"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// NewClient leaves sessionID empty when the operator pinned the header —
	// the mint is skipped, which is what makes it the pin.
	c.sessionHeader = "x-opencode-session"
	if _, err := c.Complete(WithSessionID(context.Background(), "thread"), "s", "u"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if got != "ses_pinned" {
		t.Fatalf("session header = %q, want the operator's pin", got)
	}
}

// TestNewClientSessionHeaderForCustomOpenCodeEndpoint: a custom row pointed at
// the Go gateway is still the Go gateway. The header must be minted from
// endpoint detection, not only from the named provider row, or the gateway
// answers 400 MissingSessionID. A foreign relay gets no such header.
func TestNewClientSessionHeaderForCustomOpenCodeEndpoint(t *testing.T) {
	c, err := NewClient(config.ModelConfig{
		Provider: "custom",
		BaseURL:  "https://opencode.ai/zen/go",
		APIType:  config.APITypeAnthropic,
		APIKey:   "oc_sk_test",
		Model:    "deepseek-v4.1-flash",
	})
	if err != nil {
		t.Fatalf("custom Go client: %v", err)
	}
	if got := c.extraHeaders["x-opencode-session"]; !strings.HasPrefix(got, "ses_") {
		t.Fatalf("session header = %q, want a ses_ id", got)
	}

	relay, err := NewClient(config.ModelConfig{
		Provider: "custom",
		BaseURL:  "https://relay.example.com/v1",
		APIType:  config.APITypeOpenAI,
		APIKey:   "sk-test",
		Model:    "gpt-test",
	})
	if err != nil {
		t.Fatalf("relay client: %v", err)
	}
	if got := relay.extraHeaders["x-opencode-session"]; got != "" {
		t.Fatalf("foreign relay received a session header: %q", got)
	}
}

// TestThinkingAutoMeansProviderDefault pins the one vocabulary every surface// shares: "auto" (the wizard/web default) and "" both mean "send no thinking
// field", while on/off are explicit requests. Treating "auto" as an enabled
// request silently turned reasoning on for every wizard-added model.
func TestThinkingAutoMeansProviderDefault(t *testing.T) {
	for _, v := range []string{"", "auto", "AUTO", "  auto  "} {
		if got := normalizeThinking(v); got != "" {
			t.Errorf("normalizeThinking(%q) = %q, want empty", v, got)
		}
	}
	for in, want := range map[string]string{
		"on": "on", "enabled": "on", "true": "on", "1": "on",
		"off": "off", "disabled": "off", "false": "off", "0": "off",
	} {
		if got := normalizeThinking(in); got != want {
			t.Errorf("normalizeThinking(%q) = %q, want %q", in, got, want)
		}
	}
}
