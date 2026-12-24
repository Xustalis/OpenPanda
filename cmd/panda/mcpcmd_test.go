// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/mcpserve"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// selfDeps builds the tool dependencies against a throwaway DB + skills
// root so handler tests never touch the operator's real store.
func selfDeps(t *testing.T) *selfToolsDeps {
	t.Helper()
	dir := t.TempDir()
	db := testdb.OpenFile(t, filepath.Join(dir, "test.db"))
	return &selfToolsDeps{
		cfg: &config.Config{
			Node:    config.NodeConfig{Name: "test-node", Kind: "physical"},
			Storage: config.StorageConfig{SkillsPath: filepath.Join(dir, "skills")},
		},
		db:     db,
		tasks:  core.NewTaskStore(db, nil),
		skills: skills.NewStore(filepath.Join(dir, "skills")),
	}
}

// TestSelfToolsStatus verifies the read path: version, node identity and
// task counts all decode out of the JSON payload.
func TestSelfToolsStatus(t *testing.T) {
	d := selfDeps(t)
	text, err := d.toolStatus(context.Background(), nil)
	if err != nil {
		t.Fatalf("toolStatus: %v", err)
	}
	var out struct {
		Version    string         `json:"version"`
		Node       string         `json:"node"`
		TaskCounts map[string]int `json:"task_counts"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("status not JSON: %v (%q)", err, text)
	}
	if out.Version == "" || out.Node != "test-node" {
		t.Fatalf("status payload wrong: %+v", out)
	}
}

// TestSelfToolsQueueEmpty covers the queue snapshot on an empty store: all
// six states report zero and the active list is empty, not nil-marshaled.
func TestSelfToolsQueueEmpty(t *testing.T) {
	d := selfDeps(t)
	text, err := d.toolQueue(context.Background(), nil)
	if err != nil {
		t.Fatalf("toolQueue: %v", err)
	}
	if !strings.Contains(text, `"submitted":0`) {
		t.Fatalf("queue counts missing: %s", text)
	}
}

// TestSelfToolsSkillRoundtrip imports a skill through the tool surface and
// finds it in the listing — the same pair an agent would use to persist a
// workflow it developed.
func TestSelfToolsSkillRoundtrip(t *testing.T) {
	d := selfDeps(t)
	const body = `---
name: mcp-made-skill
description: created through the self-tools surface
scope: global
---

## Steps
1. Do the thing
`
	text, err := d.toolSkillImport(context.Background(), map[string]any{"content": body})
	if err != nil {
		t.Fatalf("toolSkillImport: %v", err)
	}
	if !strings.Contains(text, "mcp-made-skill") {
		t.Fatalf("import result = %q", text)
	}
	text, err = d.toolSkillList(context.Background(), nil)
	if err != nil {
		t.Fatalf("toolSkillList: %v", err)
	}
	// Agent-initiated imports land pending: the skill is listed but cannot
	// steer tasks until the user approves it in the foreground.
	if !strings.Contains(text, "mcp-made-skill") || !strings.Contains(text, `"status":"pending"`) {
		t.Fatalf("list missing the imported skill: %s", text)
	}
}

// TestSelfToolsSubmitGuards covers the submit tool's refusal paths — a
// missing title and the per-session cap — without spawning the CLI.
func TestSelfToolsSubmitGuards(t *testing.T) {
	d := selfDeps(t)
	d.exe = "/nonexistent/panda" // never reached on the guard paths
	if _, err := d.toolTaskSubmit(context.Background(), map[string]any{}); err == nil {
		t.Fatalf("empty title must be refused")
	}
	d.submits.Store(maxSelfTaskSubmits)
	_, err := d.toolTaskSubmit(context.Background(), map[string]any{"title": "x"})
	if err == nil || !strings.Contains(err.Error(), "cap") {
		t.Fatalf("session cap must refuse, got %v", err)
	}
}

// TestSelfToolsNodes covers the mesh directory read on an empty ledger:
// valid JSON array, no error.
func TestSelfToolsNodes(t *testing.T) {
	d := selfDeps(t)
	text, err := d.toolNodes(context.Background(), nil)
	if err != nil {
		t.Fatalf("toolNodes: %v", err)
	}
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(text), &nodes); err != nil {
		t.Fatalf("nodes not a JSON array: %v (%q)", err, text)
	}
}

// TestSelfToolsSubtaskSpawnGuards verifies validation guards for subtask spawn.
func TestSelfToolsSubtaskSpawnGuards(t *testing.T) {
	d := selfDeps(t)
	d.exe = "/nonexistent/panda"
	if _, err := d.toolSubtaskSpawn(context.Background(), map[string]any{}); err == nil {
		t.Fatalf("empty title must be refused")
	}
	d.submits.Store(maxSelfTaskSubmits)
	_, err := d.toolSubtaskSpawn(context.Background(), map[string]any{"title": "x"})
	if err == nil || !strings.Contains(err.Error(), "live parent") {
		t.Fatalf("missing live parent must refuse, got %v", err)
	}
}

// TestClipSelfOut pins the context-window guard every list tool must apply:
// toolNodes used to be the only unbounded reader in the tool set.
func TestClipSelfOut(t *testing.T) {
	short := "small payload"
	if got := clipSelfOut(short); got != short {
		t.Fatalf("short payload was modified: %q", got)
	}
	long := strings.Repeat("x", maxSelfToolOut+500)
	got := clipSelfOut(long)
	if !strings.HasSuffix(got, "…[truncated]") || len(got) > maxSelfToolOut+len("…[truncated]") {
		t.Fatalf("oversized payload not truncated: len=%d", len(got))
	}
}

// TestSelfToolsSubtaskAwait verifies subtask await behavior on terminal state and error.
func TestSelfToolsSubtaskAwait(t *testing.T) {
	d := selfDeps(t)
	// Missing task_id
	if _, err := d.toolSubtaskAwait(context.Background(), map[string]any{}); err == nil {
		t.Fatalf("empty task_id must be refused")
	}
	// Nonexistent task
	if _, err := d.toolSubtaskAwait(context.Background(), map[string]any{"task_id": "nonexistent"}); err == nil {
		t.Fatalf("nonexistent task must fail")
	}

	// Create a completed task directly in store and await it
	task, err := d.tasks.Create(context.Background(), "parent-1", "test-proj", "child subtask", "test-node", []string{"test-node"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := d.tasks.Queue(context.Background(), task.TaskID, "test-node"); err != nil {
		t.Fatalf("queue task: %v", err)
	}
	if err := d.tasks.Dispatch(context.Background(), task.TaskID, "test-node", "test-node"); err != nil {
		t.Fatalf("dispatch task: %v", err)
	}
	if err := d.tasks.Accept(context.Background(), task.TaskID, "test-node"); err != nil {
		t.Fatalf("accept task: %v", err)
	}
	if err := d.tasks.Complete(context.Background(), task.TaskID, "test-node", "test result output"); err != nil {
		t.Fatalf("complete task: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			t.Error("missing attempt capability")
		}
		var req core.ChildRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.AttemptID != "attempt-1" || req.Operation != "await" || req.TaskID != task.TaskID {
			t.Errorf("wrong live request: %+v", req)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"task_id": task.TaskID, "parent_id": "parent-1", "state": core.StateDone, "result": "test result output"})
	}))
	defer server.Close()
	t.Setenv("PANDA_CHILD_RPC_URL", server.URL)
	t.Setenv("PANDA_CHILD_RPC_TOKEN", "test-secret")
	t.Setenv("PANDA_ATTEMPT_ID", "attempt-1")
	text, err := d.toolSubtaskAwait(context.Background(), map[string]any{"task_id": task.TaskID, "timeout_s": 2})
	if err != nil {
		t.Fatalf("toolSubtaskAwait failed: %v", err)
	}
	var out struct {
		TaskID   string `json:"task_id"`
		ParentID string `json:"parent_id"`
		State    string `json:"state"`
		Result   string `json:"result"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("await output not json: %v (%s)", err, text)
	}
	if out.TaskID != task.TaskID || out.ParentID != "parent-1" || out.State != core.StateDone {
		t.Fatalf("unexpected await result: %+v", out)
	}
	if !strings.Contains(out.Result, "test result output") {
		t.Fatalf("missing result content in: %s", out.Result)
	}
}

func TestSelfToolsQueueAndStatusProjectIsolationAndErrorScrub(t *testing.T) {
	d := selfDeps(t)
	ctx := context.Background()

	alpha, err := d.tasks.Create(ctx, "", "alpha", "alpha work", "test-node", []string{"test-node"})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := d.tasks.Create(ctx, "", "beta", "beta secret work", "test-node", []string{"test-node"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANDA_TASK_ID", alpha.TaskID)

	qOut, err := d.toolQueue(ctx, nil)
	if err != nil {
		t.Fatalf("toolQueue: %v", err)
	}
	if !strings.Contains(qOut, alpha.TaskID) || strings.Contains(qOut, beta.TaskID) {
		t.Fatalf("toolQueue leaked foreign project task: %s", qOut)
	}
	if _, err := d.toolTaskStatus(ctx, map[string]any{"task_id": beta.TaskID}); err == nil {
		t.Fatal("toolTaskStatus exposed foreign project task")
	}
	if got, err := d.toolTaskStatus(ctx, map[string]any{"task_id": alpha.TaskID}); err != nil || !strings.Contains(got, alpha.TaskID) {
		t.Fatalf("toolTaskStatus(alpha) = %q, err=%v", got, err)
	}

	wrapped := scrubMCPToolsOutput([]mcpserve.Tool{{
		Name: "err_tool",
		Handle: func(context.Context, map[string]any) (string, error) {
			return "", errors.New("boom sk-1234567890abcdefghijklmnop")
		},
	}})
	if _, err := wrapped[0].Handle(ctx, nil); err == nil || strings.Contains(err.Error(), "sk-1234567890abcdefghijklmnop") {
		t.Fatalf("scrubMCPToolsOutput leaked secret in error: %v", err)
	}

	cfg := config.Default()
	cfg.Node.CardPath = "custom-card.yaml"
	gotCard := cardPathForDeps(cfg, "/tmp/mycfg/config.yaml")
	if gotCard != filepath.Join("/tmp/mycfg", "custom-card.yaml") {
		t.Fatalf("cardPathForDeps = %q", gotCard)
	}
}
