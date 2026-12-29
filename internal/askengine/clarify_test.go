// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/ledger"
)

const clarifyJSON = `{"kind":"clarify","clarify":{"plan":"先确认范围与验证方式。","questions":[{"id":"scope","header":"范围","question":"改哪个目录？","options":[{"label":"internal","description":"核心逻辑"},{"label":"cmd","description":"命令行"}],"recommended":"internal"},{"id":"verify","header":"验证","question":"用哪个命令验证？","options":[{"label":"make test"},{"label":"make gate"}],"recommended":"make test"}]}}`

const clarifyTaskJSON = `{"kind":"task","task":{"title":"改一处代码","context_type":"file","requires":{"abilities":["agent:codex"]},"spec":{"objectives":{"version":1,"revision":1,"dimensions":[{"dimension":"delivery","weight":1,"priority":"NORMAL","requirement":"Complete the fixture task","reason":"The fixture requests a task","criteria":["Observe the expected fixture result"]}]},"scope":"internal","target":"改一处代码","constraints":[],"success_definition":"改完并通过检查"},"complexity":0.3,"risk":"low","resource_profile":{"cpu":1,"ram_mb":512,"duration_hint":"short"}}}`

func TestClarifyInlineAnswersContinue(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	var secondBody string
	e, _ := newBoundaryTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		n := calls
		if n == 2 {
			secondBody = string(body)
		}
		mu.Unlock()
		text := clarifyTaskJSON
		if n == 1 {
			text = clarifyJSON
		}
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(anthropicText(text))
		_, _ = w.Write(b)
	})

	var asked int
	res, err := e.AskTurnsScoped(context.Background(), nil, "把核心逻辑改一下", AskScope{
		WorkDir: t.TempDir(),
	}, false, StreamCallbacks{
		OnQuestion: func(spec entry.ClarifySpec) ([]entry.ClarifyAnswer, bool) {
			asked++
			if len(spec.Questions) != 2 {
				t.Fatalf("questions = %d, want 2", len(spec.Questions))
			}
			return []entry.ClarifyAnswer{
				{ID: "scope", Selected: []string{"internal"}},
				{ID: "verify", Selected: []string{"make test"}},
			}, true
		},
	})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if asked != 1 {
		t.Fatalf("OnQuestion called %d times, want 1", asked)
	}
	if res.Kind != "task" || res.TaskID == "" {
		t.Fatalf("res = %+v, want the task created after the answers", res)
	}
	mu.Lock()
	n := calls
	body := secondBody
	mu.Unlock()
	if n < 2 {
		t.Fatalf("model called %d times, want at least 2 (clarify then task)", n)
	}
	// The answers must be in the second classification's conversation, not
	// just in the UI: that user turn is what makes the model act on them.
	if !strings.Contains(body, "make test") || !strings.Contains(body, "internal") {
		t.Fatal("answers did not reach the second classification request")
	}
}

func TestClarifyWithoutCallbackReturnsQuestion(t *testing.T) {
	e, _ := newBoundaryTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(anthropicText(clarifyJSON))
		_, _ = w.Write(b)
	})
	res, err := e.AskTurnsScoped(context.Background(), nil, "把这个仓库改好", AskScope{
		WorkDir: t.TempDir(),
	}, false, StreamCallbacks{})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if !res.NeedsClarification || res.Clarification == nil {
		t.Fatalf("res = %+v, want NeedsClarification with the question set", res)
	}
	if len(res.Clarification.Questions) != 2 {
		t.Fatalf("questions = %d, want 2", len(res.Clarification.Questions))
	}
	if res.Answer == "" {
		t.Fatal("a headless clarify result must render its questions")
	}
}

const planConfirmTaskJSON = `{"kind":"task","task":{"title":"重构核心","context_type":"file","requires":{"abilities":["agent:codex"]},"spec":{"objectives":{"version":1,"revision":1,"dimensions":[{"dimension":"delivery","weight":1,"priority":"NORMAL","requirement":"Complete the fixture task","reason":"The fixture requests a task","criteria":["Observe the expected fixture result"]}]},"scope":"internal","target":"重构 internal/core 的错误处理","constraints":[],"success_definition":"make test 通过"},"complexity":0.9,"risk":"high","resource_profile":{"cpu":1,"ram_mb":512,"duration_hint":"long"}}}`

// runPlanConfirm drives one ask over a high-complexity task and answers the
// synthesized plan card with the option at choiceIndex (0 run, 1 read-only,
// 2 cancel).
func runPlanConfirm(t *testing.T, choiceIndex int, perm string) (*Engine, *Result, int, entry.ClarifySpec) {
	t.Helper()
	var asked int
	var seen entry.ClarifySpec
	e, _ := newBoundaryTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(anthropicText(planConfirmTaskJSON))
		_, _ = w.Write(b)
	})
	res, err := e.AskTurnsScoped(context.Background(), nil, "重构一下核心错误处理", AskScope{
		WorkDir:        t.TempDir(),
		PermissionMode: perm,
	}, false, StreamCallbacks{
		OnQuestion: func(spec entry.ClarifySpec) ([]entry.ClarifyAnswer, bool) {
			asked++
			seen = spec
			return []entry.ClarifyAnswer{{
				ID:       "go",
				Selected: []string{spec.Questions[0].Options[choiceIndex].Label},
			}}, true
		},
	})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	return e, res, asked, seen
}

func TestPlanConfirmCancelSkipsExecution(t *testing.T) {
	e, res, asked, seen := runPlanConfirm(t, 2, "")
	if asked != 1 {
		t.Fatalf("confirm card shown %d times, want 1", asked)
	}
	if seen.Plan == "" || len(seen.Questions[0].Options) != 3 {
		t.Fatalf("confirm card = %+v, want a plan and three choices", seen)
	}
	if res.Kind != "answer" || res.TaskID != "" {
		t.Fatalf("res = %+v, want cancellation without a task", res)
	}
	_ = e
}

func TestPlanConfirmReadOnlyPinsPlanMode(t *testing.T) {
	// The thread is in manual mode; the card's read-only choice must still
	// pin plan mode for this task — the user just picked it.
	e, res, _, _ := runPlanConfirm(t, 1, "manual")
	if res.Kind != "task" || res.TaskID == "" {
		t.Fatalf("res = %+v, want the task created", res)
	}
	task, err := core.NewTaskStore(e.db, nil).Get(context.Background(), res.TaskID)
	if err != nil {
		t.Fatalf("load task: %v", err)
	}
	var spec entry.TaskSpecDetail
	if err := json.Unmarshal([]byte(task.SpecJSON), &spec); err != nil {
		t.Fatalf("spec json %q: %v", task.SpecJSON, err)
	}
	if spec.PermissionMode != "plan" {
		t.Fatalf("permission_mode = %q, want plan", spec.PermissionMode)
	}
	if len(spec.Constraints) == 0 || !strings.Contains(spec.Constraints[len(spec.Constraints)-1], "read-only") && !strings.Contains(spec.Constraints[len(spec.Constraints)-1], "只读") {
		t.Fatalf("constraints = %v, want the read-only note", spec.Constraints)
	}
}

func TestPlanConfirmExecCreatesTask(t *testing.T) {
	_, res, _, _ := runPlanConfirm(t, 0, "")
	if res.Kind != "task" || res.TaskID == "" {
		t.Fatalf("res = %+v, want the task created after approval", res)
	}
}

func TestPlanConfirmNeededForSideEffects(t *testing.T) {
	cases := []struct {
		name string
		spec entry.TaskSpec
		want bool
	}{
		{"edit", entry.TaskSpec{Spec: entry.TaskSpecDetail{Kind: entry.TaskEdit}}, true},
		{"operations", entry.TaskSpec{Spec: entry.TaskSpecDetail{Kind: entry.TaskOperations}}, true},
		{"hardware action", entry.TaskSpec{Spec: entry.TaskSpecDetail{ActionSpec: &ledger.ActionSpec{TargetActuator: "hardware:servo", Action: "move"}}}, true},
		{"read-only investigation", entry.TaskSpec{Spec: entry.TaskSpecDetail{Kind: entry.TaskInvestigation}, Complexity: 0.2}, false},
		{"high complexity", entry.TaskSpec{Spec: entry.TaskSpecDetail{Kind: entry.TaskCodeQuestion}, Complexity: 0.7}, true},
	}
	for _, tc := range cases {
		if got := planConfirmNeeded(&tc.spec); got != tc.want {
			t.Errorf("%s: planConfirmNeeded = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPlanConfirmSpecShowsPlanAndAssignment(t *testing.T) {
	task := &entry.TaskSpec{
		Title:    "重构核心",
		Requires: entry.Requires{Abilities: []string{"coding"}},
		Spec: entry.TaskSpecDetail{
			Kind:              entry.TaskEdit,
			Target:            "重构 internal/core 的错误处理",
			Scope:             "internal/core",
			Constraints:       []string{"不改公开 API"},
			SuccessDefinition: "make test 通过",
			PreferredAgent:    "codex",
		},
		Complexity: 0.9,
	}
	spec, _, _, _ := planConfirmSpec(task, i18n.English)
	for _, want := range []string{
		"重构核心", "重构 internal/core 的错误处理", "Scope: internal/core",
		"不改公开 API", "make test 通过", "coding", "codex", "routed automatically",
	} {
		if !strings.Contains(spec.Plan, want) {
			t.Errorf("task confirm plan missing %q:\n%s", want, spec.Plan)
		}
	}
	if spec.Questions[0].Question != i18n.T(i18n.English, "confirm.question") {
		t.Errorf("question = %q", spec.Questions[0].Question)
	}

	plan := &entry.PlanSpec{
		Goal: "交付报告",
		Stages: []entry.PlanStageSpec{
			{ID: "inspect", Title: "检查代码", Intent: "读取实现", Requires: []string{"coding"}, PreferredAgent: "codex"},
			{ID: "report", Title: "写报告", Intent: "汇总结果", Needs: []string{"inspect"}, Requires: []string{"coding"}, Node: "mac"},
		},
	}
	pspec, _, _ := planStartConfirmSpec(plan, i18n.English)
	for _, want := range []string{
		"交付报告", "1. 检查代码", "读取实现", "2. 写报告", "after inspect", "node mac", "codex",
	} {
		if !strings.Contains(pspec.Plan, want) {
			t.Errorf("plan confirm missing %q:\n%s", want, pspec.Plan)
		}
	}
	if pspec.Questions[0].Question != i18n.T(i18n.English, "confirm.planQuestion") {
		t.Errorf("plan question = %q", pspec.Questions[0].Question)
	}
}

const confirmPlanJSON = `{"kind":"plan","plan":{"goal":"交付报告","objectives":{"version":1,"revision":1,"dimensions":[{"dimension":"result","weight":1,"priority":"NORMAL","requirement":"交付报告","reason":"fixture","criteria":["报告生成"]}]},"stages":[{"id":"inspect","title":"检查代码","intent":"读取实现","requires":["coding"],"preferred_agent":"codex"},{"id":"report","title":"写报告","intent":"汇总结果","needs":["inspect"],"requires":["coding"]}]}}`

func TestPlanStartConfirmCancelSkipsDispatch(t *testing.T) {
	e, _ := newBoundaryTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(anthropicText(confirmPlanJSON))
		_, _ = w.Write(b)
	})
	var asked int
	var seen entry.ClarifySpec
	res, err := e.AskTurnsScoped(context.Background(), nil, "做一份报告", AskScope{WorkDir: t.TempDir()}, false, StreamCallbacks{
		OnQuestion: func(spec entry.ClarifySpec) ([]entry.ClarifyAnswer, bool) {
			asked++
			seen = spec
			return []entry.ClarifyAnswer{{ID: "go", Selected: []string{spec.Questions[0].Options[1].Label}}}, true
		},
	})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if asked != 1 {
		t.Fatalf("plan confirm shown %d times, want 1", asked)
	}
	if res.Kind != "answer" || res.PlanID != "" {
		t.Fatalf("res = %+v, want cancellation without a plan", res)
	}
	if !strings.Contains(seen.Plan, "检查代码") || !strings.Contains(seen.Plan, "inspect") {
		t.Fatalf("plan card missing stage details:\n%s", seen.Plan)
	}
}

func TestPlanStartConfirmExecStartsPlan(t *testing.T) {
	e, _ := newBoundaryTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(anthropicText(confirmPlanJSON))
		_, _ = w.Write(b)
	})
	var asked int
	res, err := e.AskTurnsScoped(context.Background(), nil, "做一份报告", AskScope{}, false, StreamCallbacks{
		OnQuestion: func(spec entry.ClarifySpec) ([]entry.ClarifyAnswer, bool) {
			asked++
			return []entry.ClarifyAnswer{{ID: "go", Selected: []string{spec.Questions[0].Options[0].Label}}}, true
		},
	})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if asked != 1 {
		t.Fatalf("plan confirm shown %d times, want 1", asked)
	}
	if res.Kind != "plan" || res.PlanID == "" {
		t.Fatalf("res = %+v, want the plan started after approval", res)
	}
}

func TestTaskSubmitToolConfirmsBeforeDispatch(t *testing.T) {
	e, _ := newBoundaryTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(anthropicText("ok"))
		_, _ = w.Write(b)
	})
	var asked int
	tool := e.dispatchTaskTool("改配置", AskScope{}, false, StreamCallbacks{
		OnQuestion: func(spec entry.ClarifySpec) ([]entry.ClarifyAnswer, bool) {
			asked++
			if !strings.Contains(spec.Plan, "改配置") || !strings.Contains(spec.Plan, "coding") {
				t.Errorf("tool plan card missing plan details:\n%s", spec.Plan)
			}
			return []entry.ClarifyAnswer{{ID: "go", Selected: []string{spec.Questions[0].Options[2].Label}}}, true
		},
	}, &taskDispatchCapture{})
	out, err := tool.Run(context.Background(), map[string]any{
		"title": "改配置", "target": "把端口改成 8080", "abilities": []any{"coding"},
		"task_kind": "edit", "scope": "config.yaml", "success_definition": "端口已修改",
	})
	if err != nil {
		t.Fatalf("task_submit: %v", err)
	}
	if asked != 1 {
		t.Fatalf("task_submit confirm shown %d times, want 1", asked)
	}
	if !strings.Contains(out, i18n.T(i18n.ChineseSimp, "confirm.cancelled")) {
		t.Fatalf("task_submit returned %q, want the cancellation note", out)
	}
	var count int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE title = '改配置'`).Scan(&count); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if count != 0 {
		t.Fatalf("tasks created after cancel = %d, want 0", count)
	}
}

func TestClarifyAsksOnlyOnce(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	e, _ := newBoundaryTestEngine(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("content-type", "application/json")
		b, _ := json.Marshal(anthropicText(clarifyJSON))
		_, _ = w.Write(b)
	})
	var asked int
	res, err := e.AskTurnsScoped(context.Background(), nil, "改一下", AskScope{
		WorkDir: t.TempDir(),
	}, false, StreamCallbacks{
		OnQuestion: func(spec entry.ClarifySpec) ([]entry.ClarifyAnswer, bool) {
			asked++
			return []entry.ClarifyAnswer{{ID: "scope", Selected: []string{"internal"}}}, true
		},
	})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if asked != 1 {
		t.Fatalf("OnQuestion called %d times, want 1 (one clarify per ask)", asked)
	}
	if !res.NeedsClarification {
		t.Fatalf("res = %+v, want the second question handed back", res)
	}
}
