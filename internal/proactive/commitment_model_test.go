// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type commitmentModelSpy struct {
	calls    int
	reply    string
	err      error
	lastUser string
}

func (s *commitmentModelSpy) Complete(_ context.Context, _, user string) (string, error) {
	s.calls++
	s.lastUser = user
	if s.err != nil {
		return "", s.err
	}
	return s.reply, nil
}

func newCommitmentModelRunner(t *testing.T, db *sql.DB, store *sessions.Store, now time.Time, spy *commitmentModelSpy, withSlot bool) *InnerMindRunner {
	t.Helper()
	slots := []config.AutonomySlot{
		{Purpose: "ephemeral_recheck", Model: "cheap", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000},
	}
	if !withSlot {
		slots = nil
	}
	cfg := config.AutonomyConfig{Tempo: config.TempoLight, Slots: slots}
	router := NewModelRouter(db, cfg, map[string]func() memory.PromptCompleter{
		"cheap": func() memory.PromptCompleter { return spy },
	}, nil, func() time.Time { return now })
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		JournalRoot:       filepath.Join(t.TempDir(), "journal"),
		DisableQuietHours: true,
		ResolveRouter:     func() *ModelRouter { return router },
	}).WithTempoGate(NewTempoGate(cfg))
	runner.now = func() time.Time { return now }
	return runner
}

func TestCommitmentSweepUsesModelForImplicitPromise(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	sess, err := store.Create("对话")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "回头记得把报价单发给老李", TS: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	spy := &commitmentModelSpy{reply: `[{"counterparty":"老李","summary":"把报价单发给老李","direction":"i_owe","due":"2026-12-23 18:00","confidence":0.9}]`}
	runner := newCommitmentModelRunner(t, db, store, now, spy, true)

	runner.sweepCommitments(ctx, now)
	if spy.calls != 1 {
		t.Fatalf("model calls = %d, want 1", spy.calls)
	}
	if !strings.Contains(spy.lastUser, "EXCERPT") || !strings.Contains(spy.lastUser, "回头记得把报价单发给老李") {
		t.Fatalf("prompt missing source excerpt: %s", spy.lastUser)
	}
	var n int
	var status, counterparty, summary, dir string
	var due int64
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM commitment_ledger WHERE source_kind='chat' AND source_ref=?`, sess.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("model commitments = %d err=%v", n, err)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT status, counterparty, summary, direction, due_at FROM commitment_ledger WHERE source_ref=?`, sess.ID).
		Scan(&status, &counterparty, &summary, &dir, &due); err != nil {
		t.Fatal(err)
	}
	if status != "proposed" || counterparty != "老李" || summary != "把报价单发给老李" || dir != "i_owe" {
		t.Fatalf("row = status:%s cp:%s summary:%s dir:%s", status, counterparty, summary, dir)
	}
	if due != time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC).Unix() {
		t.Fatalf("due = %d", due)
	}

	// Unchanged conversation text is not billed again.
	runner.sweepCommitments(ctx, now.Add(time.Minute))
	if spy.calls != 1 {
		t.Fatalf("unchanged text sent to model again: calls=%d", spy.calls)
	}
	// A new turn changes the hash; the same model reply must not duplicate.
	if _, err := store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "好的", TS: now.Add(2 * time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	runner.sweepCommitments(ctx, now.Add(3*time.Minute))
	if spy.calls != 2 {
		t.Fatalf("new turn should rescan: calls=%d", spy.calls)
	}
	if !strings.Contains(spy.lastUser, "ALREADY TRACKED") {
		t.Fatalf("rescan prompt missing tracked list: %s", spy.lastUser)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rescan duplicated rows: %d err=%v", n, err)
	}
}

func TestInnerMindRunnerRunOnceRunsModelCommitmentPassAtLightTempo(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	sess, _ := store.Create("对话")
	if _, err := store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "回头记得把报价单发给老李", TS: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	spy := &commitmentModelSpy{reply: `[{"counterparty":"老李","summary":"把报价单发给老李","direction":"i_owe"}]`}
	runner := newCommitmentModelRunner(t, db, store, now, spy, true)
	if _, err := runner.RunOnce(ctx); err != nil && err != ErrTempoOff {
		t.Fatalf("RunOnce: %v", err)
	}
	if spy.calls != 1 {
		t.Fatalf("RunOnce model calls = %d, want 1", spy.calls)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger WHERE status='proposed' AND source_kind='chat'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("proposed commitments = %d err=%v", n, err)
	}
}

func TestCommitmentSweepModelPassSkippedWithoutSlotOrWhenPaused(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	sess, _ := store.Create("对话")
	if _, err := store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "回头记得把报价单发给老李", TS: now.Unix()}); err != nil {
		t.Fatal(err)
	}

	// No ephemeral_recheck slot in the schedule: the router refuses and the
	// sweep stays deterministic without failing.
	spy := &commitmentModelSpy{reply: `[{"counterparty":"老李","summary":"把报价单发给老李","direction":"i_owe"}]`}
	runner := newCommitmentModelRunner(t, db, store, now, spy, false)
	runner.sweepCommitments(ctx, now)
	if spy.calls != 0 {
		t.Fatalf("model called without a slot: %d", spy.calls)
	}

	// A paused chat egress source must not be sent to the model.
	if err := security.NewEgressPolicy(db, nil).SetPause(ctx, security.ScopeSource, "chat", true, "paused"); err != nil {
		t.Fatal(err)
	}
	runner = newCommitmentModelRunner(t, db, store, now, spy, true)
	runner.sweepCommitments(ctx, now)
	if spy.calls != 0 {
		t.Fatalf("paused chat source reached the model: %d", spy.calls)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("paused source wrote %d rows err=%v", n, err)
	}
}

func TestCommitmentSweepLocalOnlySourceUsesDeterministicPathOnly(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	sess, _ := store.Create("对话")
	if _, err := store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "我答应明天把周报发给张教授", TS: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := security.NewEgressPolicy(db, nil).SetTier(ctx, "chat", security.TierLocalOnly); err != nil {
		t.Fatal(err)
	}
	spy := &commitmentModelSpy{reply: `[{"counterparty":"张教授","summary":"把周报发给张教授","direction":"i_owe"}]`}
	// A slot naming no model runs on the fallback; this router's fallback is
	// not local, so a local_only source must skip the model pass.
	cfg := config.AutonomyConfig{
		Tempo: config.TempoLight,
		Slots: []config.AutonomySlot{{Purpose: "ephemeral_recheck", Model: "primary", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000}},
	}
	router := NewModelRouter(db, cfg, nil, func() memory.PromptCompleter { return spy }, func() time.Time { return now })
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		JournalRoot:       filepath.Join(t.TempDir(), "journal"),
		DisableQuietHours: true,
		ResolveRouter:     func() *ModelRouter { return router },
	}).WithTempoGate(NewTempoGate(cfg))
	runner.now = func() time.Time { return now }
	runner.sweepCommitments(ctx, now)
	if spy.calls != 0 {
		t.Fatalf("local_only source reached a non-local model: %d", spy.calls)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger WHERE status='proposed'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("deterministic extraction should still record: %d err=%v", n, err)
	}
}
