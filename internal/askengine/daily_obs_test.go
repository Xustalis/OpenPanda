// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestNoteDailyObservationRecordsEpisodicEvent pins the V92 write path: a work
// observation is an episodic event carrying its provenance, not a Hermes daily
// log line, and blank text is dropped.
func TestNoteDailyObservationRecordsEpisodicEvent(t *testing.T) {
	db := testdb.Open(t)
	e := &Engine{db: db, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	e.noteDailyObservation(context.Background(), "任务总结：巡检脚本构建成功")
	e.noteDailyObservation(context.Background(), "   ")
	e.noteDailyObservation(context.Background(), "")

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_events`).Scan(&count); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if count != 1 {
		t.Fatalf("events = %d, want 1 (blank observations dropped)", count)
	}

	var origin, session, subject, payload string
	if err := db.QueryRow(`SELECT origin_class, session_kind, subject, payload_json FROM memory_events LIMIT 1`).
		Scan(&origin, &session, &subject, &payload); err != nil {
		t.Fatalf("read event: %v", err)
	}
	if origin != "agent" || session != "interactive" || subject != "self" {
		t.Errorf("provenance = %q/%q/%q", origin, session, subject)
	}
	if !strings.Contains(payload, "任务总结：巡检脚本构建成功") {
		t.Errorf("payload = %q", payload)
	}

	// A hand-built engine without a database must not panic.
	(&Engine{}).noteDailyObservation(context.Background(), "x")
}

// TestProjectObservationKeepsProjectScope pins the isolation half: a
// project-scoped observation stays inside that project's scope and never
// lands in the personal one.
func TestProjectObservationKeepsProjectScope(t *testing.T) {
	db := testdb.Open(t)
	e := &Engine{db: db}
	ctx := memory.WithScopeProject(context.Background(), "alpha")

	e.noteDailyObservation(ctx, "用户偏好中文回答")

	var scope string
	if err := db.QueryRow(`SELECT scope FROM memory_events LIMIT 1`).Scan(&scope); err != nil {
		t.Fatalf("read scope: %v", err)
	}
	if scope != "project:alpha" {
		t.Fatalf("scope = %q, want project:alpha", scope)
	}
}
