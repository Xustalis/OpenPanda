// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/core"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestSchemaFloorFailsClosed pins the rollback guard's input: an unreadable
// store must be an error, never the zero floor that means "nothing to
// protect". Turning a failed read into 0 was a fail-open rollback.
func TestSchemaFloorFailsClosed(t *testing.T) {
	db := testdb.Open(t)
	floor, err := schemaFloor(db)
	if err != nil || floor <= 0 {
		t.Fatalf("schemaFloor = %d, %v; want a positive floor", floor, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := schemaFloor(db); err == nil {
		t.Fatal("a closed store must report an error, not a zero floor")
	}
}

func TestSelfSessionTaintedChecksTaskStore(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	store := core.NewTaskStore(db, nil)

	parent, err := store.Create(ctx, "", "", "tainted parent", "node", []string{"node"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET spec_json = '{"tainted":true}' WHERE task_id = ?`, parent.TaskID); err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(ctx, parent.TaskID, "", "child", "node", []string{"node"})
	if err != nil {
		t.Fatal(err)
	}
	clean, err := store.Create(ctx, "", "", "clean", "node", []string{"node"})
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("OPENPANDA_SESSION_TAINTED", "")
	t.Setenv("PANDA_TASK_ID", child.TaskID)
	if !selfSessionTainted(ctx, db) {
		t.Fatal("child of tainted parent task must remain tainted even if env flag is unset")
	}
	t.Setenv("PANDA_TASK_ID", clean.TaskID)
	if selfSessionTainted(ctx, db) {
		t.Fatal("clean task should not be reported tainted")
	}
	t.Setenv("PANDA_TASK_ID", "nonexistent-task")
	if !selfSessionTainted(ctx, db) {
		t.Fatal("unknown PANDA_TASK_ID must fail closed as tainted")
	}
}
