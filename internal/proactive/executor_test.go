// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type submitterStub struct {
	calls int
	specs []TaskSpec
	id    string
	err   error
	// isolates is what the submitter says about its backend: whether a task
	// it queues is really confined.
	isolates bool
}

func (s *submitterStub) SubmitAutonomous(_ context.Context, spec TaskSpec) (string, error) {
	s.calls++
	s.specs = append(s.specs, spec)
	return s.id, s.err
}

func (s *submitterStub) EnforcesIsolation() bool { return s.isolates }

func executorFixture(t *testing.T) (*Executor, *submitterStub, string) {
	t.Helper()
	db := testdb.Open(t)
	root := filepath.Join(t.TempDir(), "speculative")
	stub := &submitterStub{id: "task-1", isolates: true}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	x := NewExecutor(db, NewLoopStore(db), stub, func() time.Time { return now }).WithSpeculativeRoot(root)
	return x, stub, root
}

func testProposal(level string) WorkProposal {
	return WorkProposal{
		ProposalID: "wp-1234abcd", Purpose: "code_fix", Level: level,
		Goal: "在隔离 worktree 修复 CI 失败", Rationale: "同类失败此前返工",
		Evidence: []string{"CI 构建第三次失败", "ent-1"}, Steps: []string{"复现失败", "跑 make gate"},
		RequiredActions: []string{"fs.write.worktree", "test.run"}, Risks: []string{"可能改动构建脚本"},
		EstimatedTokens: 2400,
	}
}

func cardWhy(t *testing.T, card ProactiveCard) map[string]any {
	t.Helper()
	var why map[string]any
	if err := json.Unmarshal([]byte(card.WhyJSON), &why); err != nil {
		t.Fatalf("WhyJSON is not an object (%v): %s", err, card.WhyJSON)
	}
	return why
}

func TestExecutorDraftWritesFilesAndCard(t *testing.T) {
	x, stub, root := executorFixture(t)
	prop := testProposal("draft")
	card, err := x.Run(context.Background(), prop)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stub.calls != 0 {
		t.Fatalf("submitter called %d times for a draft", stub.calls)
	}
	if card.Kind != "speculative_draft" {
		t.Fatalf("card kind = %q, want speculative_draft", card.Kind)
	}
	dir := filepath.Join(root, prop.ProposalID)
	if card.ArtifactPath != dir {
		t.Fatalf("card artifact path = %q, want %q", card.ArtifactPath, dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "PROPOSAL.md"))
	if err != nil {
		t.Fatalf("read draft: %v", err)
	}
	for _, want := range []string{prop.Goal, prop.Rationale, "复现失败", "可能改动构建脚本", "CI 构建第三次失败"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("PROPOSAL.md is missing %q:\n%s", want, raw)
		}
	}
	why := cardWhy(t, card)
	if why["proposal_id"] != prop.ProposalID || why["level"] != "draft" {
		t.Fatalf("why = %+v", why)
	}
}

func TestExecutorEnqueueSubmitsTask(t *testing.T) {
	x, stub, _ := executorFixture(t)
	prop := testProposal("enqueue")
	prop.RequiredActions = nil
	card, err := x.Run(context.Background(), prop)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stub.calls != 1 || card.Kind != "autonomous_task" {
		t.Fatalf("submitter calls = %d, card kind = %q", stub.calls, card.Kind)
	}
	spec := stub.specs[0]
	if !spec.Isolated || spec.ProposalID != prop.ProposalID || spec.BudgetTokens != prop.EstimatedTokens {
		t.Fatalf("task spec = %+v, want an isolated task for the proposal", spec)
	}
	if !strings.Contains(spec.Prompt, prop.Goal) {
		t.Fatalf("task prompt has no goal:\n%s", spec.Prompt)
	}
	if cardWhy(t, card)["task_id"] != "task-1" {
		t.Fatalf("card does not name the task: %s", card.WhyJSON)
	}
}

func TestExecutorExecuteRequiresGrant(t *testing.T) {
	x, stub, root := executorFixture(t)
	prop := testProposal("execute")
	card, err := x.Run(context.Background(), prop)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stub.calls != 0 {
		t.Fatalf("submitter called %d times without a grant", stub.calls)
	}
	if card.Kind != "speculative_draft" {
		t.Fatalf("card kind = %q, want a draft card", card.Kind)
	}
	if _, err := os.Stat(filepath.Join(root, prop.ProposalID, "PROPOSAL.md")); err != nil {
		t.Fatalf("downgraded run wrote no draft: %v", err)
	}
	why := cardWhy(t, card)
	if why["downgraded"] != "missing_grant" || why["level"] != "draft" {
		t.Fatalf("why = %+v, want downgraded=missing_grant and level=draft", why)
	}

	// With every action granted, the same proposal executes.
	x, stub, _ = executorFixture(t)
	grants := defense.NewGrantStore(x.db)
	for _, action := range prop.RequiredActions {
		if _, err := grants.CreateUserGrant(context.Background(), action, "{}", time.Hour, "user_confirmed"); err != nil {
			t.Fatalf("grant %s: %v", action, err)
		}
	}
	card, err = x.Run(context.Background(), prop)
	if err != nil || stub.calls != 1 || card.Kind != "autonomous_task" {
		t.Fatalf("granted execute: calls=%d kind=%q err=%v", stub.calls, card.Kind, err)
	}
	if got := stub.specs[0].AllowedActions; len(got) != 2 {
		t.Fatalf("task allowed actions = %v", got)
	}
}

func TestExecutorTaintedExecuteStaysSandboxed(t *testing.T) {
	x, stub, root := executorFixture(t)
	prop := testProposal("execute")
	prop.Tainted = true
	card, err := x.Run(context.Background(), prop)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("submitter calls = %d, want the sandboxed task", stub.calls)
	}
	spec := stub.specs[0]
	if !spec.Tainted || !spec.Isolated {
		t.Fatalf("task spec = %+v, want tainted and isolated", spec)
	}
	for _, action := range spec.AllowedActions {
		if isExternal(action) {
			t.Fatalf("sandboxed task carries external action %q", action)
		}
	}
	if cardWhy(t, card)["level"] != "sandbox" {
		t.Fatalf("card level = %+v, want sandbox", cardWhy(t, card)["level"])
	}
	if _, err := os.Stat(filepath.Join(root, prop.ProposalID, "PROPOSAL.md")); err != nil {
		t.Fatalf("sandboxed run wrote no proposal: %v", err)
	}
}

func TestExecutorEvaluateBlocksExternalAction(t *testing.T) {
	x, stub, _ := executorFixture(t)
	prop := testProposal("execute")
	prop.Tainted = true
	prop.RequiredActions = []string{"test.run", "mail.send"}
	if _, err := x.Run(context.Background(), prop); err == nil {
		t.Fatal("a tainted proposal asking for mail.send must be refused")
	}
	if stub.calls != 0 {
		t.Fatalf("submitter called %d times for a refused proposal", stub.calls)
	}
}

func TestExecutorCountsKernelEvaluations(t *testing.T) {
	x, _, _ := executorFixture(t)
	prop := testProposal("execute")
	if _, err := x.Run(context.Background(), prop); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if x.Evaluations() != len(prop.RequiredActions) {
		t.Fatalf("kernel evaluations = %d, want one per required action (%d)", x.Evaluations(), len(prop.RequiredActions))
	}
}

// The kernel is told what the backend really does. A submitter that cannot
// confine a task has no sandbox to offer, so tainted work is refused there
// instead of being run with the user's own access and network.
func TestExecutorTaintedRefusedWhenSubmitterCannotIsolate(t *testing.T) {
	x, stub, _ := executorFixture(t)
	stub.isolates = false
	prop := testProposal("execute")
	prop.Tainted = true
	if _, err := x.Run(context.Background(), prop); err == nil {
		t.Fatal("tainted work was accepted by a submitter that cannot isolate it")
	}
	if stub.calls != 0 {
		t.Fatalf("submitter called %d times for a refused proposal", stub.calls)
	}
}

// A submitter that says nothing about isolation is treated as one that does
// not isolate.
func TestExecutorTaintedRefusedWhenSubmitterIsSilent(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	x := NewExecutor(db, NewLoopStore(db), silentSubmitter{}, func() time.Time { return now }).
		WithSpeculativeRoot(filepath.Join(t.TempDir(), "speculative"))
	prop := testProposal("execute")
	prop.Tainted = true
	if _, err := x.Run(context.Background(), prop); err == nil {
		t.Fatal("tainted work was accepted by a submitter that never claimed isolation")
	}
}

type silentSubmitter struct{}

func (silentSubmitter) SubmitAutonomous(_ context.Context, _ TaskSpec) (string, error) {
	return "task-1", nil
}
