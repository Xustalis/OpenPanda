// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func newTestChannelSink(t *testing.T) (*daemonChannelSink, *core.Core) {
	t.Helper()
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.Node.Name = "unit-node"
	node := core.NewCore(db, "unit-node", ledger.Card{Device: "unit-node"}, 0, nil, cfg.Model)
	sink := &daemonChannelSink{
		baseCtx: context.Background(),
		cfg:     cfg,
		node:    node,
		db:      db,
	}
	return sink, node
}

func TestDaemonChannelSinkResolveApproval(t *testing.T) {
	sink, node := newTestChannelSink(t)
	ctx := context.Background()
	store := node.TaskStore()

	// Unsupported scope must be refused explicitly rather than silently ignored.
	if _, err := sink.ResolveApproval(ctx, "t-any", "approve", "session"); err == nil || !strings.Contains(err.Error(), "unsupported approval scope") {
		t.Fatalf("expected unsupported scope error, got %v", err)
	}

	// Non-review task surfaces conflict/illegal cleanly.
	queued, err := store.Create(ctx, "", "", "queued task", "unit-node", []string{"unit-node"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Queue(ctx, queued.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.ResolveApproval(ctx, queued.TaskID, "approve", "once"); err == nil || (!errors.Is(err, core.ErrConflict) && !errors.Is(err, core.ErrIllegal)) {
		t.Fatalf("expected conflict/illegal error approving queued task, got %v", err)
	}

	// Accept-work review task approves through core.Core.ResumeApproved.
	acceptTask, err := store.Create(ctx, "", "", "accept task", "unit-node", []string{"unit-node"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Queue(ctx, acceptTask.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.Dispatch(ctx, acceptTask.TaskID, "unit-node", "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.Accept(ctx, acceptTask.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.PauseWithDisposition(ctx, acceptTask.TaskID, "unit-node", "ready", core.ApprovalAcceptWork); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.ResolveApproval(ctx, acceptTask.TaskID, "approve", "once"); err != nil {
		t.Fatalf("ResolveApproval(accept) failed: %v", err)
	}
	got, err := store.Get(ctx, acceptTask.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.StateDone {
		t.Fatalf("approved accept_work task state = %q, want %q", got.State, core.StateDone)
	}

	// Needs-changed-input review task surfaces typed error.
	needsTask, err := store.Create(ctx, "", "", "needs input", "unit-node", []string{"unit-node"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Queue(ctx, needsTask.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.Dispatch(ctx, needsTask.TaskID, "unit-node", "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.Accept(ctx, needsTask.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.PauseWithDisposition(ctx, needsTask.TaskID, "unit-node", "missing arg", core.ApprovalNeedsChangedInput); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.ResolveApproval(ctx, needsTask.TaskID, "approve", "once"); !errors.Is(err, core.ErrApprovalNeedsChangedInput) {
		t.Fatalf("expected ErrApprovalNeedsChangedInput, got %v", err)
	}

	// Reject routes through RejectTree.
	rejectTask, err := store.Create(ctx, "", "", "reject task", "unit-node", []string{"unit-node"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Queue(ctx, rejectTask.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.Dispatch(ctx, rejectTask.TaskID, "unit-node", "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.Accept(ctx, rejectTask.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.PauseWithDisposition(ctx, rejectTask.TaskID, "unit-node", "review me", core.ApprovalAcceptWork); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.ResolveApproval(ctx, rejectTask.TaskID, "reject", "once"); err != nil {
		t.Fatalf("ResolveApproval(reject) failed: %v", err)
	}
	rejected, err := store.Get(ctx, rejectTask.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if rejected.State != core.StateFailed {
		t.Fatalf("rejected task state = %q, want %q", rejected.State, core.StateFailed)
	}
}

func TestDaemonChannelSinkNodesSummaryAndCancelSession(t *testing.T) {
	sink, node := newTestChannelSink(t)
	ctx := context.Background()

	if err := ledger.Register(sink.db, ledger.Card{Device: "alpha"}, "alpha-1", 10); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Register(sink.db, ledger.Card{Device: "beta"}, "beta-1", 10); err != nil {
		t.Fatal(err)
	}
	summary, err := sink.NodesSummary(ctx)
	if err != nil {
		t.Fatalf("NodesSummary: %v", err)
	}
	if !strings.Contains(summary, "alpha-1") || !strings.Contains(summary, "beta-1") {
		t.Fatalf("NodesSummary missing registered nodes: %q", summary)
	}

	store := node.TaskStore()
	parent, err := store.Create(ctx, "", "", "parent", "unit-node", []string{"unit-node"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Queue(ctx, parent.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSessionID(ctx, parent.TaskID, "im-sess-1"); err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(ctx, parent.TaskID, "", "child", "unit-node", []string{"unit-node"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Queue(ctx, child.TaskID, "unit-node"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSessionID(ctx, child.TaskID, "im-sess-1"); err != nil {
		t.Fatal(err)
	}

	msg, err := sink.CancelSession(ctx, "im-sess-1")
	if err != nil {
		t.Fatalf("CancelSession: %v", err)
	}
	if !strings.Contains(msg, "2 个活动任务") {
		t.Fatalf("CancelSession message = %q, want 2 cancelled tasks", msg)
	}
	for _, id := range []string{parent.TaskID, child.TaskID} {
		got, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != core.StateCancelled {
			t.Fatalf("task %s state = %q, want %q", id, got.State, core.StateCancelled)
		}
	}

	sink.Close()
	if _, err := sink.ensureEngine(); err == nil {
		t.Fatal("expected ensureEngine to fail after Close")
	}
}
