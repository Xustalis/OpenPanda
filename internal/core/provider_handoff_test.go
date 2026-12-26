// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/commander"
)

func TestLocalProviderRefusalHandsOffToPeer(t *testing.T) {
	// The peer advertises only installed, configured agents during hello.
	// Execution itself uses the adapter runners below.
	bin := t.TempDir()
	name := "claude"
	if runtime.GOOS == "windows" {
		name += ".cmd"
	}
	if err := os.WriteFile(filepath.Join(bin, name), nil, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_API_KEY", "native-test-key")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	origin := newSuperviseCore(t, "origin", 1)
	worker := newSuperviseCore(t, "worker", 1)
	var local, remote atomic.Int32
	origin.router.SetAdapterRunner(func(context.Context, string, string, string) commander.AgentResult {
		local.Add(1)
		return commander.AgentResult{ExitCode: 1, Result: "authentication failed"}
	})
	worker.router.SetAdapterRunner(func(context.Context, string, string, string) commander.AgentResult {
		remote.Add(1)
		return commander.AgentResult{OK: true, Result: "remote execution succeeded"}
	})
	startPair(t, ctx, origin, worker)
	task, result, err := origin.Submit(ctx, TaskInput{Title: "analyze", Intent: "report findings", ContextType: "command", Requires: []string{"agent:claude_code"}, PreferredNode: origin.nodeID, Authorized: true})
	if err != nil || task.State != StateDone || !result.OK || result.Executor != worker.nodeID || local.Load() != 1 || remote.Load() != 1 {
		t.Fatalf("state=%s result=%+v local=%d remote=%d err=%v", task.State, result, local.Load(), remote.Load(), err)
	}
}

func TestExplicitDeviceHandoff(t *testing.T) {
	for _, tc := range []struct {
		name           string
		correction     string
		attachments    []string
		dirty, blocked bool
	}{
		{name: "readonly moves once"},
		{name: "correction travels once", correction: "summarize in three bullets"},
		{name: "changes stay local", dirty: true, blocked: true},
		{name: "attachment stays local", correction: "inspect this", attachments: []string{"draft.txt"}, blocked: true},
		{name: "sensitive text stays local", correction: "contact test@example.com", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := "claude"
			if runtime.GOOS == "windows" {
				bin += ".cmd"
			}
			if err := os.WriteFile(filepath.Join(dir, bin), nil, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("ANTHROPIC_API_KEY", "test-native")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			origin := newSuperviseCore(t, "device-origin", 1)
			worker := newSuperviseCore(t, "device-worker", 1)
			var local, remote atomic.Int32
			var id, oldAttempt string
			origin.router.SetAdapterRunner(func(_ context.Context, _, _, cwd string) commander.AgentResult {
				local.Add(1)
				if tc.dirty {
					if err := os.WriteFile(filepath.Join(cwd, "partial"), []byte("partial"), 0600); err != nil {
						t.Error(err)
					}
				}
				if _, err := origin.InjectUserMessage(ctx, id, "让另一台电脑接手"); err != nil {
					t.Error(err)
				}
				if tc.correction != "" {
					if _, _, err := origin.InjectUserNote(ctx, id, tc.correction, tc.attachments); err != nil {
						t.Error(err)
					}
				}
				return commander.AgentResult{ExitCode: 1, Result: "unverified old report", SessionID: "local-session", Tokens: 70}
			})
			worker.router.SetAdapterRunner(func(runCtx context.Context, _ string, prompt, _ string) commander.AgentResult {
				remote.Add(1)
				if tc.correction != "" && strings.Count(prompt, tc.correction) != 1 {
					t.Error("correction did not arrive exactly once")
				}
				if !commander.Restricted(runCtx) || commander.ResumeID(runCtx) != "" || !strings.Contains(prompt, "check this report") || strings.Contains(prompt, "unverified old report") {
					t.Error("unsafe peer prompt or permissions")
				}
				return commander.AgentResult{OK: true, Result: "read-only result"}
			})
			startPair(t, ctx, origin, worker)
			ctx = WithTaskObserver(ctx, func(tk Task) { id = tk.TaskID; oldAttempt = tk.AttemptID })
			task, result, err := origin.Submit(ctx, TaskInput{Title: "analyze", Intent: "check this report", ContextType: "command", SpecJSON: `{"permission_mode":"plan","allow_agents":["claude_code"]}`, Requires: []string{"agent:claude_code"}, PreferredNode: origin.nodeID})
			if err != nil || local.Load() != 1 {
				t.Fatalf("local=%d remote=%d state=%s err=%v", local.Load(), remote.Load(), task.State, err)
			}
			if tc.blocked {
				if task.State != StateReview || remote.Load() != 0 {
					t.Fatalf("changed files transferred: %+v", result)
				}
				return
			}
			if !result.OK || task.State != StateDone || result.Executor != worker.nodeID || remote.Load() != 1 || task.AttemptID == oldAttempt {
				t.Fatalf("remote=%d state=%s result=%+v", remote.Load(), task.State, result)
			}
			notes, err := origin.store.TaskMessages(ctx, "task:"+id)
			want := 1
			if tc.correction != "" {
				want++
			}
			if err != nil || len(notes) != want || notes[0].ConsumedAt == 0 || notes[want-1].ConsumedAt == 0 {
				t.Fatalf("unconsumed request: %+v %v", notes, err)
			}
		})
	}
}

func TestDeviceHandoffFencesLateCorrection(t *testing.T) {
	ctx := t.Context()
	c := newSuperviseCore(t, "device-origin", 1)
	task := createTask(t, c.store, "", "read report", c.nodeID)
	id := task.TaskID
	if err := c.store.Queue(ctx, id, c.nodeID); err != nil {
		t.Fatal(err)
	}
	if err := c.store.Dispatch(ctx, id, c.nodeID, c.nodeID); err != nil {
		t.Fatal(err)
	}
	if err := c.store.Accept(ctx, id, c.nodeID); err != nil {
		t.Fatal(err)
	}
	task, err := c.store.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	req, _, err := c.InjectUserNote(ctx, id, "/switch-device", nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &providerHandoff{task: task, requests: []TaskMessage{req}}
	if _, err := c.InjectUserMessage(ctx, id, "hold this task"); err != nil {
		t.Fatal(err)
	}
	result, err := c.handoffUnstartedTask(ctx, h)
	if err != nil || result.State != StateReview {
		t.Fatalf("late correction: %+v %v", result, err)
	}
	current, err := c.store.Get(ctx, id)
	if err != nil || current.State != StateReview || current.AttemptID != task.AttemptID {
		t.Fatalf("stale transfer changed identity or stranded task: %+v %v", current, err)
	}
	if notes, err := c.store.UserNotes(ctx, id); err != nil || len(notes) != 2 {
		t.Fatalf("lost directives: %+v %v", notes, err)
	}
}
