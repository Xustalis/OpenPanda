// SPDX-License-Identifier: AGPL-3.0-or-later

package skills

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestClassKey(t *testing.T) {
	if got := ClassKey([]string{"build:macos", "lint"}); got != "build:macos+lint" {
		t.Errorf("ClassKey = %q, want sorted join", got)
	}
}

func TestGenerate(t *testing.T) {
	records := []Record{
		{Title: "build the core", Success: true},
		{Title: "build the core again", Success: false},
	}
	sk := Generate(ScopeGlobal, "", "lint+build", "build the core", records)
	if sk.Name == "" || sk.Status != StatusPending || sk.Description != "build the core" {
		t.Errorf("generate fields: %+v", sk)
	}
	if !strings.Contains(sk.Body, "1 次成功 / 共 2 次执行") {
		t.Errorf("body should carry the success summary, got %q", sk.Body)
	}
}

func TestTrackerGeneratesSkill(t *testing.T) {
	store := NewStore(t.TempDir())
	tracker := NewTracker(store)
	abilities := []string{"lint", "build"}

	// Below the >=3 gate: no skill yet.
	for i := 0; i < 2; i++ {
		sk, err := tracker.Record("panda", abilities, "build panda", true)
		if err != nil || sk != nil {
			t.Fatalf("run %d: sk=%v err=%v, want nil nil", i, sk, err)
		}
	}
	// Third success clears the gate and generates a pending project skill.
	sk, err := tracker.Record("panda", abilities, "build panda", true)
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if sk == nil || sk.Status != StatusPending || sk.Scope != ScopeProject || sk.Project != "panda" {
		t.Fatalf("want pending project skill, got %+v", sk)
	}
	got, _ := store.Load(ScopeProject, "panda", sk.Name)
	if got == nil || got.Status != StatusPending {
		t.Errorf("generated skill not persisted: %+v", got)
	}
}

func TestTrackerNoDuplicate(t *testing.T) {
	store := NewStore(t.TempDir())
	tracker := NewTracker(store)
	for i := 0; i < 3; i++ {
		if _, err := tracker.Record("", []string{"a"}, "t", true); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	// The class already has a pending skill: no duplicate.
	sk, err := tracker.Record("", []string{"a"}, "t", true)
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if sk != nil {
		t.Errorf("existing skill should suppress duplicate generation")
	}
}

func TestTrackerBelowSuccessRate(t *testing.T) {
	store := NewStore(t.TempDir())
	tracker := NewTracker(store)
	// 4 runs, 1 success = 25% — below the 70% gate.
	for i, ok := range []bool{true, false, false, false} {
		sk, err := tracker.Record("", []string{"x"}, "t", ok)
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
		if sk != nil {
			t.Errorf("run %d should not generate (low success rate)", i)
		}
	}
}

// TestTrackerSameClassDifferentProjects verifies a project-scoped skill in one
// project does not suppress the same-named skill in another (P1-4): dedup is
// scoped by (scope, key), not global name.
func TestTrackerSameClassDifferentProjects(t *testing.T) {
	store := NewStore(t.TempDir())
	tracker := NewTracker(store)
	abilities := []string{"lint", "build"}

	var skillA *Skill
	for i := 0; i < 3; i++ {
		sk, err := tracker.Record("proj-a", abilities, "build a", true)
		if err != nil {
			t.Fatalf("record A: %v", err)
		}
		if sk != nil {
			skillA = sk
		}
	}
	if skillA == nil {
		t.Fatal("project A did not generate a skill")
	}

	var skillB *Skill
	for i := 0; i < 3; i++ {
		sk, err := tracker.Record("proj-b", abilities, "build b", true)
		if err != nil {
			t.Fatalf("record B: %v", err)
		}
		if sk != nil {
			skillB = sk
		}
	}
	if skillB == nil {
		t.Fatal("project B did not generate its own skill")
	}

	if skillA.Name != skillB.Name {
		t.Fatalf("same class must yield the same name, got %q vs %q", skillA.Name, skillB.Name)
	}
	if skillA.Scope != ScopeProject || skillB.Scope != ScopeProject {
		t.Fatalf("scopes = %s/%s, want project", skillA.Scope, skillB.Scope)
	}
	if skillA.Project == skillB.Project {
		t.Fatalf("projects must differ, both %q", skillA.Project)
	}
	if got, _ := store.Load(ScopeProject, "proj-a", skillA.Name); got == nil {
		t.Error("skill A not persisted")
	}
	if got, _ := store.Load(ScopeProject, "proj-b", skillB.Name); got == nil {
		t.Error("skill B not persisted")
	}
}

func TestTrackerGlobalProjectIsolation(t *testing.T) {
	store := NewStore(t.TempDir())
	tracker := NewTracker(store)
	abilities := []string{"lint", "build"}

	for i := 0; i < 3; i++ {
		if _, err := tracker.Record("proj-a", abilities, "private proj-a task", true); err != nil {
			t.Fatalf("record proj-a %d: %v", i, err)
		}
	}
	// A single global task must NOT inherit proj-a's 3 successes or title.
	sk, err := tracker.Record("", abilities, "global task one", true)
	if err != nil {
		t.Fatalf("record global 1: %v", err)
	}
	if sk != nil {
		t.Fatalf("global skill must not trigger from project history, got %+v", sk)
	}
	if _, err := tracker.Record("", abilities, "global task two", true); err != nil {
		t.Fatalf("record global 2: %v", err)
	}
	sk, err = tracker.Record("", abilities, "global task three", true)
	if err != nil || sk == nil {
		t.Fatalf("global skill did not trigger after 3 global runs: sk=%v err=%v", sk, err)
	}
	if strings.Contains(sk.Body, "private proj-a task") || strings.Contains(sk.Description, "private proj-a task") {
		t.Fatalf("project task title leaked into global skill: desc=%q body=%q", sk.Description, sk.Body)
	}
}

func TestTrackerPreservesPendingAcrossHydrationFailure(t *testing.T) {
	db := testdb.Open(t)
	if _, err := db.Exec(`DROP TABLE skill_task_history`); err != nil {
		t.Fatalf("drop table: %v", err)
	}
	store := NewStore(t.TempDir())
	tracker := NewTracker(store).WithDB(db)
	abilities := []string{"deploy"}

	// While table is missing, hydration and INSERT both fail; pending records must survive.
	for i := 0; i < 2; i++ {
		sk, err := tracker.Record("alpha", abilities, "deploy alpha", true)
		if err != nil || sk != nil {
			t.Fatalf("run %d: sk=%v err=%v, want nil nil", i, sk, err)
		}
	}
	tracker.mu.Lock()
	hydrated := tracker.hydrated
	pendingCount := len(tracker.pending[ClassKey(abilities)])
	tracker.mu.Unlock()
	if hydrated {
		t.Fatal("tracker must not mark hydrated after query failure")
	}
	if pendingCount != 2 {
		t.Fatalf("pending count = %d, want 2", pendingCount)
	}

	// Restore table: next call hydrates successfully AND still includes pending records.
	if _, err := db.Exec(`CREATE TABLE skill_task_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		project TEXT NOT NULL DEFAULT '',
		signature TEXT NOT NULL,
		abilities TEXT NOT NULL DEFAULT '',
		title TEXT NOT NULL,
		outcome TEXT NOT NULL,
		evidence_json TEXT NOT NULL DEFAULT '{}',
		created_at INTEGER NOT NULL
	)`); err != nil {
		t.Fatalf("recreate table: %v", err)
	}
	sk, err := tracker.Record("alpha", abilities, "deploy alpha final", true)
	if err != nil || sk == nil {
		t.Fatalf("3rd run should preserve pending records and generate skill: sk=%v err=%v", sk, err)
	}
	tracker.mu.Lock()
	hydrated = tracker.hydrated
	remainingPending := len(tracker.pending[ClassKey(abilities)])
	tracker.mu.Unlock()
	if !hydrated {
		t.Fatal("tracker should be hydrated once table query succeeds")
	}
	if remainingPending != 0 {
		t.Fatalf("pending records were not cleared after DB flush: remaining=%d", remainingPending)
	}
	var dbRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM skill_task_history WHERE signature = ?`, ClassKey(abilities)).Scan(&dbRows); err != nil || dbRows != 3 {
		t.Fatalf("expected 3 flushed+new rows in skill_task_history, got %d err=%v", dbRows, err)
	}
}

func TestTrackerRedactsSecretsAndSkipsS0Distiller(t *testing.T) {
	db := testdb.Open(t)
	store := NewStore(t.TempDir())
	called := 0
	tracker := NewTracker(store).WithDB(db).WithDistiller(func(ctx context.Context, system, user string) (string, error) {
		called++
		return "should not run", nil
	})
	const secret = "sk-ant-api03-1234567890abcdef1234567890"
	const cnID = "110101199001011234"
	abilities := []string{"sec", "check"}
	var sk *Skill
	var err error
	for i := 0; i < 3; i++ {
		sk, err = tracker.Record("alpha", abilities, "rotate "+secret+" for "+cnID, true)
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	if sk == nil {
		t.Fatal("expected generated skill")
	}
	if strings.Contains(sk.Description, secret) || strings.Contains(sk.Body, secret) {
		t.Fatalf("secret leaked into generated skill: desc=%q body=%q", sk.Description, sk.Body)
	}
	if called != 0 {
		t.Fatalf("distiller must be skipped when skill body contains S0 material, called %d times", called)
	}
	var storedTitle, evidence string
	if err := db.QueryRow(`SELECT title, evidence_json FROM skill_task_history ORDER BY id DESC LIMIT 1`).Scan(&storedTitle, &evidence); err != nil {
		t.Fatalf("query history row: %v", err)
	}
	if strings.Contains(storedTitle, secret) {
		t.Fatalf("secret leaked into skill_task_history title: %q", storedTitle)
	}
	if !strings.Contains(evidence, `"outcome":"success"`) || !strings.Contains(evidence, `"sec"`) {
		t.Fatalf("evidence_json missing expected metadata: %q", evidence)
	}
}
