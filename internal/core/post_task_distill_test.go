// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestLogProjectTaskDistillsProjectScopedFactOnly pins the isolation half of
// post-task distillation: a settled task leaves a fact inside its own project
// scope, a failed one leaves none, and a private personal fact never appears
// in any project row. (Task 15 replaces the status-line "lesson" with a real
// bounded extraction; the scope rules stay.)
func TestLogProjectTaskDistillsProjectScopedFactOnly(t *testing.T) {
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
		`SELECT COUNT(*) FROM memory_facts WHERE scope = 'project:alpha' AND valid_to = 0 AND content LIKE ?`,
		"%Upgrade alpha SQLite%").Scan(&projectFacts); err != nil {
		t.Fatalf("count project facts: %v", err)
	}
	if projectFacts != 1 {
		t.Fatalf("project:alpha distilled facts = %d, want 1", projectFacts)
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

	// Failed tasks must not pollute distilled project continuity.
	c.logProjectTask("Broken failed attempt xyz999", false, "alpha")
	var failedFacts int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM memory_facts WHERE content LIKE ?`, "%xyz999%").Scan(&failedFacts); err != nil {
		t.Fatalf("count failed-task facts: %v", err)
	}
	if failedFacts != 0 {
		t.Fatalf("failed task distilled into facts: %d rows", failedFacts)
	}

	// The failed outcome is still recorded as an untrusted episodic event.
	var origin string
	if err := db.QueryRowContext(ctx,
		`SELECT origin_class FROM memory_events WHERE payload_json LIKE ? LIMIT 1`, "%xyz999%").Scan(&origin); err != nil {
		t.Fatalf("read failed-task event: %v", err)
	}
	if origin != "untrusted" {
		t.Fatalf("failed-task event origin = %q, want untrusted", origin)
	}
}
