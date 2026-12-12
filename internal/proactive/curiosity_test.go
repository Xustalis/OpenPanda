// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestCuriosityKeepsTwoToThreeThreads(t *testing.T) {
	db := testdb.Open(t)
	cs := NewCuriosityStore(db)
	ctx := context.Background()

	if err := cs.Seed(ctx, []string{"sqlite wal", "go 1.26", "p2p nat", "extra topic", "fifth topic"}); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	active, err := cs.ListActive(ctx)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(active) < CuriosityMinThreads || len(active) > CuriosityMaxThreads {
		t.Fatalf("active curiosity threads = %d, want 2-3", len(active))
	}
}

func TestCuriositySilentWhenTempoOffAndRespectsBudget(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()

	csOff := NewCuriosityStore(db).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff}))
	_ = csOff.Seed(ctx, []string{"topic a", "topic b"})
	if _, err := csOff.Roam(ctx, 500); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("want ErrTempoOff when tempo=off, got %v", err)
	}

	csOn := NewCuriosityStore(db).
		WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoAbundant})).
		WithReadOnlyFetcher(func(_ context.Context, topic string) (string, int64, error) {
			return "found article on " + topic, 150, nil
		})
	rep, err := csOn.Roam(ctx, 200)
	if err != nil {
		t.Fatalf("Roam: %v", err)
	}
	if rep.VisitedThreads != 1 || !rep.BudgetStopped {
		t.Fatalf("expected budget cap to stop after 1 thread, got %+v", rep)
	}
}

func TestCuriositySharesOnlyOnCollision(t *testing.T) {
	db := testdb.Open(t)
	cs := NewCuriosityStore(db)
	userEntry := memory.Entry{Content: "investigating sqlite wal lock contention during sync"}

	if ok, _ := cs.ShouldShare(context.Background(), "new coffee grinder review", userEntry); ok {
		t.Fatalf("unrelated note must not trigger share")
	}
	if ok, msg := cs.ShouldShare(context.Background(), "article on fixing sqlite wal lock contention", userEntry); !ok || msg == "" {
		t.Fatalf("colliding note should trigger share")
	}
}

// TestCuriosityRefusesToInventNotes: with no read-only fetcher there is
// nothing to record, and the old default wrote a synthetic "read-only
// observation on <topic>" line into the thread as if it had happened.
func TestCuriosityRefusesToInventNotes(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	cs := NewCuriosityStore(db)
	if err := cs.Seed(ctx, []string{"sqlite wal"}); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	if _, err := cs.Roam(ctx, 500); !errors.Is(err, ErrCuriosityNoFetcher) {
		t.Fatalf("want ErrCuriosityNoFetcher, got %v", err)
	}
	active, err := cs.ListActive(ctx)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	for _, th := range active {
		if strings.TrimSpace(th.Notes) != "" {
			t.Fatalf("thread %q got invented notes: %q", th.Topic, th.Notes)
		}
	}
}

// TestCuriosityCountsFetchFailures: a cycle where every fetch failed must be
// distinguishable from a clean one.
func TestCuriosityCountsFetchFailures(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	cs := NewCuriosityStore(db).
		WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoAbundant})).
		WithReadOnlyFetcher(func(_ context.Context, _ string) (string, int64, error) {
			return "", 0, errors.New("network down")
		})
	if err := cs.Seed(ctx, []string{"topic a", "topic b"}); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	rep, err := cs.Roam(ctx, 1000)
	if err != nil {
		t.Fatalf("Roam: %v", err)
	}
	if rep.VisitedThreads != 0 || rep.FetchErrors != 2 {
		t.Fatalf("want 0 visited / 2 fetch errors, got %+v", rep)
	}
}

// TestCuriosityCollisionWorksForChinese: whitespace tokenization made a
// Chinese note one giant token, so the sharing gate could never fire.
func TestCuriosityCollisionWorksForChinese(t *testing.T) {
	db := testdb.Open(t)
	cs := NewCuriosityStore(db)
	entry := memory.Entry{Content: "在排查同步时 sqlite 锁竞争的问题"}

	if ok, _ := cs.ShouldShare(context.Background(), "新买的咖啡磨豆机评测", entry); ok {
		t.Fatalf("unrelated Chinese note must not trigger share")
	}
	if ok, msg := cs.ShouldShare(context.Background(), "一篇讲同步时 sqlite 锁竞争的排查文章", entry); !ok || msg == "" {
		t.Fatalf("colliding Chinese note should trigger share")
	}
}
