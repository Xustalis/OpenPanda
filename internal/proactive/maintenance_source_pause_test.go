// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestPausedSourceSkipsProactiveMaintenance(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 20, 30, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	journalRoot := t.TempDir()
	spy := &sourceAwareCompleter{reply: "今天很平静"}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		JournalRoot:       journalRoot,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
		ResolveCompleter:  func() memory.PromptCompleter { return spy },
	})
	runner.now = func() time.Time { return now }
	policy := security.NewEgressPolicy(db, nil)
	if err := policy.SetPause(ctx, security.ScopeSource, "journal", true, "private"); err != nil {
		t.Fatalf("pause journal: %v", err)
	}
	if _, err := runner.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if spy.calls != 0 {
		t.Fatalf("paused journal source still called model %d times", spy.calls)
	}
}
