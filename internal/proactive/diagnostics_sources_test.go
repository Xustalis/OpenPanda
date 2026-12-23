// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestDiagnoseReportsPausedSourcesAndWithholdsMaterial(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	if _, err := cs.Upsert(ctx, CalendarEvent{
		Title: "技术评审会", StartAt: now.Add(2 * time.Hour), EndAt: now.Add(3 * time.Hour), BundleID: "bnd-diag",
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := security.NewEgressPolicy(db, nil).SetPause(ctx, security.ScopeSource, "calendar_ics", true, "private"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }

	diag := runner.Diagnose(ctx)
	if hasReason(diag, "source_paused") == false {
		t.Fatalf("expected source_paused reason, got %+v", diag.Reasons)
	}
	for _, reason := range diag.Reasons {
		if reason.Code != "source_paused" {
			continue
		}
		src, _ := reason.Params["sources"].(string)
		if !strings.Contains(src, "calendar_ics") {
			t.Fatalf("source_paused param = %q, want calendar_ics", src)
		}
	}
	if diag.Material.CalendarUpcoming != 0 {
		t.Fatalf("paused calendar source still reported %d upcoming events", diag.Material.CalendarUpcoming)
	}
	if diag.Material.CandidateReady {
		t.Fatal("paused calendar source produced a candidate")
	}
}
