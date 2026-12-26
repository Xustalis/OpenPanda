// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/taskhub"
	"github.com/Xustalis/OpenPanda/internal/taskproviders"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func tsyncTask(conn, title, status string, due time.Time, assignees ...string) taskhub.Task {
	var dt *taskproviders.TypedTime
	if !due.IsZero() {
		dt = &taskproviders.TypedTime{Kind: "zoned_datetime", Value: due.UTC().Format(time.RFC3339)}
	}
	return taskhub.Task{ConnectionID: conn, AccountID: "me", Snapshot: taskproviders.Snapshot{
		Title: title, Status: status, DueAt: dt, AssigneeAccountIDs: assignees,
		Key: taskproviders.Key{InstanceID: "i", WorkspaceID: "w", SpaceID: "s", TaskID: title},
	}}
}

func TestTsyncClassifyAndEmitOnce(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	tasks := []taskhub.Task{
		{ConnectionID: "local", AccountID: "local", Snapshot: taskproviders.Snapshot{Title: "local todo"}},
		tsyncTask("c1", "Due soon", "open", now.Add(2*time.Hour)),
		tsyncTask("c1", "Overdue", "open", now.Add(-time.Hour)),
		tsyncTask("c1", "Assigned", "open", time.Time{}, "me", "other"),
		tsyncTask("c1", "Blocked", "blocked", time.Time{}),
		tsyncTask("c1", "Draft ready", "draft_ready", time.Time{}),
		tsyncTask("c1", "Needs decision", "needs_decision", time.Time{}),
		tsyncTask("c1", "Closed", "done", time.Time{}),
	}
	first := tsyncSignalsSince(ctx, db, tasks, now)
	if len(first) != 6 {
		t.Fatalf("first sweep signals = %d, want 6: %+v", len(first), first)
	}
	byTitle := map[string]string{}
	for _, s := range first {
		byTitle[s.Title] = s.Kind
		if !s.Tainted || s.Source != "tsync" {
			t.Fatalf("bad signal: %+v", s)
		}
	}
	if byTitle["Due soon"] != "task_due_soon" || byTitle["Overdue"] != "task_overdue" || byTitle["Assigned"] != "task_assigned" ||
		byTitle["Blocked"] != "task_blocked" || byTitle["Draft ready"] != "task_draft_ready" || byTitle["Needs decision"] != "task_needs_decision" {
		t.Fatalf("kinds = %+v", byTitle)
	}
	// Second sweep with unchanged state must emit nothing (no replay on restart).
	if second := tsyncSignalsSince(ctx, db, tasks, now.Add(time.Minute)); len(second) != 0 {
		t.Fatalf("unchanged sweep emitted %d signals: %+v", len(second), second)
	}
	// A status change on Assigned -> blocked must emit exactly once with the new kind.
	tasks[3] = tsyncTask("c1", "Assigned", "blocked", time.Time{}, "me", "other")
	changed := tsyncSignalsSince(ctx, db, tasks, now.Add(2*time.Minute))
	if len(changed) != 1 || changed[0].Title != "Assigned" || changed[0].Kind != "task_blocked" {
		t.Fatalf("changed sweep = %+v, want one task_blocked for Assigned", changed)
	}
}

func TestTsyncClosedDateOnlyAndReopened(t *testing.T) {
	ctx, db := t.Context(), testdb.Open(t)
	now := time.Date(2026, 12, 26, 18, 0, 0, 0, time.FixedZone("UTC+8", 8*3600))
	task := tsyncTask("remote", "report", "open", time.Time{}, "me")
	task.Snapshot.DueAt = &taskproviders.TypedTime{Kind: "date", Value: "2026-12-26"}
	emit := func(status string, want int) {
		t.Helper()
		task.Snapshot.Status = status
		got := tsyncSignalsSince(ctx, db, []taskhub.Task{task}, now)
		if len(got) != want || want > 0 && got[0].Kind != "task_due_soon" {
			t.Fatalf("%s: %+v", status, got)
		}
	}
	emit("open", 1)
	emit("open", 0)
	task.Snapshot.Title = "different title"
	emit("open", 1)
	emit("open", 0)
	task.Snapshot.Priority = 4
	emit("open", 1)
	emit("done", 0)
	emit("cancelled", 0)
	emit("open", 1)
}
