// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/commander"
)

func TestAutonomousTaintedTaskRunsRestricted(t *testing.T) {
	ctx := context.Background()
	c := newCoreWithTwoAgents(t)
	dir := t.TempDir()
	c.SetWorkDir(dir)
	var restricted bool
	c.router.SetAdapterRunner(func(ctx context.Context, adapter, p, cwd string) commander.AgentResult {
		restricted = commander.Restricted(ctx)
		return commander.AgentResult{OK: true, Result: "done", ExitCode: 0}
	})
	_, _, err := c.SubmitLocal(ctx, TaskInput{
		Title: "autonomous harden", WorkDir: dir, Project: "autonomy-check",
		Intent: "polish the autonomous task", Requires: []string{"agent:claude_code"},
		SpecJSON: `{"autonomous":true,"tainted":true,"allowed_actions":["test.run"]}`,
	})
	if err != nil {
		t.Fatalf("SubmitLocal: %v", err)
	}
	if !restricted {
		t.Fatal("autonomous tainted task did not receive a restricted execution context")
	}
}

func TestTaskSpecEnvelopeCarriesAutonomousActions(t *testing.T) {
	got := taskSpecEnvelope(`{"autonomous":true,"tainted":true,"allowed_actions":["fs.write.worktree","test.run"]}`)
	for _, want := range []string{"allowed autonomous actions", "fs.write.worktree", "test.run", "isolated sandbox"} {
		if !strings.Contains(got, want) {
			t.Fatalf("envelope missing %q:\n%s", want, got)
		}
	}
}
