// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type sourceAwareCompleter struct {
	source string
	calls  int
	reply  string
}

func (s *sourceAwareCompleter) Complete(ctx context.Context, _, _ string) (string, error) {
	s.calls++
	s.source = security.EgressSourceFrom(ctx).Kind
	return s.reply, nil
}

func TestModelRouterPreservesCallerEgressSourceInLedger(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	r, light, _, db := routerFixture(t, config.AutonomySlot{
		Purpose: "research", Model: "light", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	ctx := security.WithEgressSource(context.Background(), security.EgressSource{Kind: "calendar_ics", ID: "evt-1"})
	if _, _, err := r.Complete(ctx, "research", "sys", "user"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if light.calls != 1 {
		t.Fatalf("completer calls = %d, want 1", light.calls)
	}
	entries, err := security.NewEgressLedger(db).Recent(context.Background(), 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("egress ledger = %+v, err=%v", entries, err)
	}
	if entries[0].Source != "calendar_ics" {
		t.Fatalf("ledger source = %q, want calendar_ics", entries[0].Source)
	}
}

func TestInnerMindRunnerSkipsPausedCalendarSource(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	if _, err := cs.Upsert(ctx, CalendarEvent{
		Title: "技术评审会", StartAt: now.Add(3 * time.Hour), EndAt: now.Add(4 * time.Hour),
		BundleID: "bnd-paused", PrepState: "pending",
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := security.NewEgressPolicy(db, nil).SetPause(ctx, security.ScopeSource, "calendar_ics", true, "secret calendar"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{Sessions: store, DisableQuietHours: true}).
		WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }
	spoken, err := runner.RunOnce(ctx)
	if err != nil || spoken {
		t.Fatalf("RunOnce paused calendar: spoken=%v err=%v, want false nil", spoken, err)
	}
	var prepState string
	if err := db.QueryRowContext(ctx, "SELECT prep_state FROM calendar_events WHERE bundle_id='bnd-paused'").Scan(&prepState); err != nil {
		t.Fatalf("query prep_state: %v", err)
	}
	if prepState == "done" {
		t.Fatal("paused calendar source still ran silent prep")
	}
}

func TestComposeMessageCarriesCandidateSourceIntoEgress(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		DisableQuietHours: true,
		ResolveAutonomy: func() config.AutonomyConfig {
			return config.AutonomyConfig{Tempo: config.TempoLight, Slots: []config.AutonomySlot{{Purpose: "ephemeral_recheck", Bucket: BucketWork, DailyLimitTokens: 100000}}}
		},
	})
	runner.now = func() time.Time { return now }
	spy := &sourceAwareCompleter{reply: "你好"}
	runner.cfg.ResolveCompleter = func() memory.PromptCompleter { return spy }
	cand := &outreachCandidate{idempotencyKey: "k", purpose: "ephemeral_recheck", sourceKind: "commitment", promptContext: "提醒", fallbackText: "提醒"}
	ctx := security.WithEgressSource(context.Background(), security.EgressSource{Kind: "commitment", ID: "ephemeral_recheck"})
	if got := runner.composeMessage(ctx, "Panda", cand); !strings.Contains(got, "你好") {
		t.Fatalf("composeMessage = %q", got)
	}
	if spy.calls != 1 || spy.source != "commitment" {
		t.Fatalf("completer calls=%d source=%q, want 1 commitment", spy.calls, spy.source)
	}
}
