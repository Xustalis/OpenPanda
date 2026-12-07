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

func TestLogProjectTaskDistillsProjectScopedFactOnly(t *testing.T) {
	db := testdb.Open(t)
	tmp := t.TempDir()
	projectsRoot := filepath.Join(tmp, "projects")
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
		db:           db,
		projectsRoot: projectsRoot,
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	c.logProjectTask("Upgrade alpha SQLite indexes", true, "alpha")

	// Project fact must exist inside scope="project:alpha".
	hits, err := lt.SearchHybrid(ctx, "Upgrade alpha SQLite", nil, 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("expected project:alpha post-task distilled fact, got hits=%v err=%v", hits, err)
	}
	foundProject := false
	for _, h := range hits {
		if h.Scope == "project:alpha" {
			foundProject = true
		}
		if strings.Contains(h.Content, "PRIVATE_OWNER_MEDICAL_NOTE") {
			t.Fatalf("isolation wall violation in project search hit: %+v", h)
		}
	}
	if !foundProject {
		t.Fatalf("expected at least one project:alpha fact hit, got %+v", hits)
	}

	// Failed tasks must not pollute distilled project continuity.
	c.logProjectTask("Broken failed attempt xyz999", false, "alpha")
	badHits, err := lt.SearchHybrid(ctx, "xyz999", nil, 5)
	if err != nil || len(badHits) != 0 {
		t.Fatalf("failed task should not distill into project facts, got %v err=%v", badHits, err)
	}
}
