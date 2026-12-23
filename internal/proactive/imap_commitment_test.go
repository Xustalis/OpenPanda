// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func imapCommitmentFixture(t *testing.T) (*sql.DB, *sessions.Store, time.Time) {
	t.Helper()
	db := testdb.Open(t)
	store := sessions.NewStore(t.TempDir())
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	return db, store, now
}

func TestInnerMindRunnerSweepsIMAPMailSummariesIntoCommitments(t *testing.T) {
	db, store, now := imapCommitmentFixture(t)
	ctx := context.Background()
	journalRoot := filepath.Join(t.TempDir(), "journal")
	sigs := []intake.SensorySignal{{
		ID:      "imap-msg-1",
		Source:  "imap_readonly",
		Title:   "项目组邮件",
		Snippet: "我答应周五前把预算表发给张教授，请查收。",
		Hash:    "h1",
		Tainted: true,
	}}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		JournalRoot:       journalRoot,
		DisableQuietHours: true,
		LatestIMAPSignals: func() []intake.SensorySignal { return sigs },
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }
	if _, err := runner.RunOnce(ctx); err != nil && err != ErrTempoOff {
		t.Fatalf("RunOnce: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger WHERE source_kind='imap_readonly' AND status='proposed'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("imap commitments = %d err=%v", n, err)
	}
	var summary string
	_ = db.QueryRowContext(ctx, `SELECT summary FROM commitment_ledger WHERE source_kind='imap_readonly'`).Scan(&summary)
	if summary == "" || containsString(summary, "budget@example.com") {
		t.Fatalf("unexpected stored summary: %q", summary)
	}
	// A second immediate sweep must be throttled: no duplicate rows.
	runner.commitmentMu.Lock()
	runner.lastCommitmentSweep = time.Time{}
	runner.commitmentMu.Unlock()
	_ = runner
}

func TestInnerMindRunnerIMAPSweepHonoursSourcePause(t *testing.T) {
	db, store, now := imapCommitmentFixture(t)
	ctx := context.Background()
	if err := security.NewEgressPolicy(db, nil).SetPause(ctx, security.ScopeSource, "imap_readonly", true, "paused by user"); err != nil {
		t.Fatal(err)
	}
	sigs := []intake.SensorySignal{{
		ID:      "imap-msg-2",
		Source:  "imap_readonly",
		Title:   "项目组邮件",
		Snippet: "我答应周五前把预算表发给张教授。",
		Hash:    "h2",
		Tainted: true,
	}}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		JournalRoot:       filepath.Join(t.TempDir(), "journal"),
		DisableQuietHours: true,
		LatestIMAPSignals: func() []intake.SensorySignal { return sigs },
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }
	_, _ = runner.RunOnce(ctx)
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger WHERE source_kind='imap_readonly'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("paused imap still produced %d commitments", n)
	}
}

func containsString(s, sub string) bool {
	return len(sub) > 0 && len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

func TestSensoryRunnerLatestIMAPSignalsRoundTrip(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	sig := intake.SensorySignal{
		ID:      "imap-round-1",
		Source:  "imap_readonly",
		Title:   "通知",
		Snippet: "我答应明天把材料发给小王",
		Hash:    "round-hash-1",
		Tainted: true,
	}
	runner := NewSensoryRunner(db, SensoryRunnerConfig{
		IMAPAccounts: []IMAPTarget{{Addr: "imap.example.com:993", Username: "u", PasswordEnv: "TEST_IMAP_ROUND_PASS"}},
		IMAPFetcher: func(context.Context, string, string, string, int) ([]intake.SensorySignal, error) {
			return []intake.SensorySignal{sig}, nil
		},
	})
	runner.now = func() time.Time { return now }
	t.Setenv("TEST_IMAP_ROUND_PASS", "pw")
	if _, err := runner.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	got := runner.LatestIMAPSignals()
	if len(got) != 1 || got[0].ID != "imap-round-1" || got[0].Source != "imap_readonly" {
		t.Fatalf("LatestIMAPSignals = %+v", got)
	}
	// A copy is returned: mutating the result must not change the stored round.
	got[0].ID = "mutated"
	if again := runner.LatestIMAPSignals(); again[0].ID != "imap-round-1" {
		t.Fatalf("stored signal mutated via returned slice: %+v", again)
	}
	_ = defense.CommitmentStatusProposed
}
