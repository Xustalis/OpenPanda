// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestLogProjectTaskRecordsOutcomeWithoutStatusFacts pins the split: a task
// outcome is an untrusted episodic event, and a status line never becomes a
// project fact. The reusable lesson comes from the model (see
// TestPostTaskDistillationWritesLessonNotStatusLine), not from the log line.
func TestLogProjectTaskRecordsOutcomeWithoutStatusFacts(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()

	// Seed a private personal fact to confirm it stays isolated and untouched.
	lt := memory.NewLongTermStore(db)
	if _, err := lt.UpsertFact(ctx, memory.LongTermFact{
		Scope:             "user",
		AttrKey:           "health.note",
		Content:           "PRIVATE_OWNER_MEDICAL_NOTE",
		ShareableToAgents: false,
	}); err != nil {
		t.Fatalf("seed private fact: %v", err)
	}

	c := &Core{
		db:     db,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	c.logProjectTask("Upgrade alpha SQLite indexes", true, "alpha")

	var projectFacts int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_facts WHERE scope = 'project:alpha'`).Scan(&projectFacts); err != nil {
		t.Fatalf("count project facts: %v", err)
	}
	if projectFacts != 0 {
		t.Fatalf("a status line became %d project facts", projectFacts)
	}

	var leaked int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_facts WHERE scope LIKE 'project:%' AND content LIKE ?`,
		"%PRIVATE_OWNER_MEDICAL_NOTE%").Scan(&leaked); err != nil {
		t.Fatalf("count leaked facts: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("isolation wall violation: private fact in project scope (%d rows)", leaked)
	}

	var scope, origin string
	if err := db.QueryRowContext(ctx,
		`SELECT scope, origin_class FROM memory_events WHERE payload_json LIKE '%Upgrade alpha SQLite indexes%' LIMIT 1`).Scan(&scope, &origin); err != nil {
		t.Fatalf("read task outcome event: %v", err)
	}
	if scope != "project:alpha" || origin != "untrusted" {
		t.Fatalf("event scope/origin = %q/%q, want project:alpha/untrusted", scope, origin)
	}

	// A failed outcome is recorded the same way and distills nothing.
	c.logProjectTask("Broken failed attempt xyz999", false, "alpha")
	var failedFacts int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_facts WHERE content LIKE ?`, "%xyz999%").Scan(&failedFacts); err != nil {
		t.Fatalf("count failed-task facts: %v", err)
	}
	if failedFacts != 0 {
		t.Fatalf("failed task distilled into facts: %d rows", failedFacts)
	}
}

type stubLessonCompleter struct {
	reply string
	calls int
}

func (s *stubLessonCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	s.calls++
	return s.reply, nil
}

func newLessonCore(t *testing.T, completer *stubLessonCompleter) *Core {
	t.Helper()
	tmp := t.TempDir()
	c := &Core{
		db:     testdb.Open(t),
		logger: testLogger(),
		daily:  memory.NewDaily(filepath.Join(tmp, "memory", "daily")),
	}
	if completer != nil {
		c.postTaskCompleter = func() memory.PromptCompleter { return completer }
	}
	return c
}

func TestPostTaskDistillationWritesLessonNotStatusLine(t *testing.T) {
	stub := &stubLessonCompleter{reply: `{"lesson":"先跑 make gate 再动依赖"}`}
	c := newLessonCore(t, stub)

	c.logProjectTask("修构建", true, "alpha")
	c.WaitPostTaskDistillation()

	lt := memory.NewLongTermStore(c.db)
	entries, err := lt.ListEntries(context.Background(), memory.EntryFilter{Subjects: []string{"project:alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("project entries = %+v, want one lesson", entries)
	}
	if entries[0].Content != "先跑 make gate 再动依赖" {
		t.Fatalf("entry content = %q, want the extracted lesson", entries[0].Content)
	}
	if strings.Contains(entries[0].Content, "成功") || strings.Contains(entries[0].Content, "修构建") {
		t.Fatalf("entry is a status line, not a lesson: %q", entries[0].Content)
	}
	if stub.calls != 1 {
		t.Fatalf("model calls = %d, want 1", stub.calls)
	}
}

func TestPostTaskDistillationSkipsEmptyLesson(t *testing.T) {
	stub := &stubLessonCompleter{reply: `{"lesson":""}`}
	c := newLessonCore(t, stub)

	c.logProjectTask("修构建", true, "alpha")
	c.WaitPostTaskDistillation()

	entries, err := memory.NewLongTermStore(c.db).ListEntries(context.Background(), memory.EntryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("an empty lesson must write nothing, got %+v", entries)
	}
}

func TestPostTaskDistillationStaysInsideProject(t *testing.T) {
	stub := &stubLessonCompleter{reply: `{"lesson":"构建前先同步依赖"}`}
	c := newLessonCore(t, stub)

	c.logProjectTask("修构建", true, "alpha")
	c.WaitPostTaskDistillation()

	lt := memory.NewLongTermStore(c.db)
	user, err := lt.ListEntries(context.Background(), memory.EntryFilter{Subjects: []string{"user", "self", "world"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(user) != 0 {
		t.Fatalf("a project lesson leaked into personal memory: %+v", user)
	}
	other, err := lt.ListEntries(context.Background(), memory.EntryFilter{Subjects: []string{"project:beta"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("a project lesson leaked into a sibling project: %+v", other)
	}
}

func TestPostTaskDistillationSkipsFailedTasksAndMissingModel(t *testing.T) {
	stub := &stubLessonCompleter{reply: `{"lesson":"不该出现"}`}
	c := newLessonCore(t, stub)
	c.logProjectTask("修构建", false, "alpha")
	c.WaitPostTaskDistillation()
	if stub.calls != 0 {
		t.Fatalf("a failed task must not call the model: %d calls", stub.calls)
	}

	noModel := newLessonCore(t, nil)
	noModel.postTaskCompleter = func() memory.PromptCompleter { return nil }
	noModel.logProjectTask("修构建", true, "alpha")
	noModel.WaitPostTaskDistillation()
	entries, err := memory.NewLongTermStore(noModel.db).ListEntries(context.Background(), memory.EntryFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("without a model nothing may be written: %+v", entries)
	}
}

// A failed task opens a question in the unresolved list; the episodic log
// keeps the outcome, the gravity field keeps the "why".
func TestLogFailedTaskOpensUnresolvedQuestion(t *testing.T) {
	db := testdb.Open(t)
	dir := t.TempDir()
	c := &Core{
		db:     db,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		daily:  memory.NewDaily(filepath.Join(dir, "daily")),
	}
	c.logFailedTask("修构建", "alpha", "staticcheck 报 SA4006")

	items, err := memory.NewUnresolvedStore(dir).ListActive(0)
	if err != nil {
		t.Fatalf("list unresolved: %v", err)
	}
	if len(items) != 1 || items[0].Source != "failed_task" ||
		!strings.Contains(items[0].Question, "修构建") || !strings.Contains(items[0].Question, "SA4006") {
		t.Fatalf("failed task did not open a question: %+v", items)
	}
}
