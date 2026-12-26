// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestForegroundPreemptsCuriosity(t *testing.T) {
	parent := context.Background()
	ctx, release, started := BeginCuriosity(parent)
	if !started {
		t.Fatal("first curiosity run should acquire the shared slot")
	}
	defer release()
	if _, _, second := BeginCuriosity(parent); second {
		t.Fatal("concurrent curiosity run should be rejected")
	}
	finish := BeginForeground()
	defer finish()
	other := BeginForeground()
	defer other()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("foreground preemption did not cancel active curiosity context")
	}
	if _, _, restarted := BeginCuriosity(parent); restarted {
		t.Fatal("cancelled curiosity should retain slot until its run releases")
	}
	release()
	finish()
	if _, stop, ok := BeginCuriosity(parent); ok {
		stop()
		t.Fatal("second foreground request is still active")
	}
	other()
	if _, nextRelease, restarted := BeginCuriosity(parent); !restarted {
		t.Fatal("curiosity slot did not reopen after cancelled run exited")
	} else {
		nextRelease()
	}
}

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

func TestSeedTopicsFromMemoryExcludesPrivateEntries(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	store := memory.NewLongTermStore(db)
	for _, entry := range []memory.Entry{
		{Subject: "user", AttrKey: "internal-topic", Category: "interest", Content: "confidential project", Visibility: memory.VisibilityPersonalCircle, Status: memory.EntryStatusActive},
		{Subject: "user", Category: "interest", AttrKey: "private-topic", Content: "private topic: medical treatment details", Visibility: memory.VisibilityPrivate, Status: memory.EntryStatusActive},
		{Subject: "user", AttrKey: "public-topic", Category: "interest", Content: "public interest in distributed systems", Visibility: memory.VisibilityShared, Status: memory.EntryStatusActive},
	} {
		if _, err := store.UpsertEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	r := NewInnerMindRunner(db, InnerMindRunnerConfig{})
	topics := r.seedTopicsFromMemory(ctx, nil, map[string]string{})
	joined := strings.Join(topics, "\n")
	if strings.Contains(joined, "confidential project") || strings.Contains(joined, "medical treatment") {
		t.Fatalf("private memory seeded curiosity topics: %v", topics)
	}
	if !strings.Contains(joined, "distributed systems") {
		t.Fatalf("public user interest was not available for topic seeding: %v", topics)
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

func TestCuriosityFeedLocalOnly(t *testing.T) {
	r := NewSensoryRunner(testdb.Open(t), SensoryRunnerConfig{})
	r.rememberFeedNotes([]intake.SensorySignal{{Source: "imap_readonly", Title: "private sqlite wal"}, {Source: "rss_macro", Title: "sqlite wal", Snippet: "new approach"}})
	for _, want := range []string{"sqlite wal new approach", ""} {
		note, cost, err := r.CuriosityNote(t.Context(), "sqlite wal")
		if err != nil || cost != 0 || note != want {
			t.Fatalf("feed returned %q %d %v", note, cost, err)
		}
	}
}

func TestCuriosityRejectsEchoAndGenericStopwordsAndRotatesStale(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	cs := NewCuriosityStore(db)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	cs.now = func() time.Time { return now }

	// 1. Verbatim echo must not count as a collision spark.
	entry := memory.Entry{Content: "正在排查 SQLite WAL 并发锁死延迟"}
	if ok, _ := cs.ShouldShare(ctx, entry.Content, entry); ok {
		t.Fatal("verbatim echo must not trigger collision share")
	}

	// 2. Generic high-frequency words alone ("项目", "时间", "工作", "问题") must not collide.
	genericEntry := memory.Entry{Content: "最近项目工作时间安排有问题"}
	if ok, _ := cs.ShouldShare(ctx, "关于项目时间与工作问题的一些信息", genericEntry); ok {
		t.Fatal("generic stopwords must not trigger false-positive collision")
	}

	// 3. Stale threads rotate out after maxAge once visited.
	if err := cs.Seed(ctx, []string{"old topic one", "old topic two"}); err != nil {
		t.Fatal(err)
	}
	cs.WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoAbundant})).
		WithReadOnlyFetcher(func(_ context.Context, topic string) (string, int64, error) {
			return "fresh insight on " + topic, 100, nil
		})
	if _, err := cs.Roam(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	cs.now = func() time.Time { return now.Add(8 * 24 * time.Hour) }
	archived, err := cs.RotateStale(ctx, 7*24*time.Hour, 10)
	if err != nil || archived != 2 {
		t.Fatalf("expected 2 stale threads archived, got %d err=%v", archived, err)
	}
	active, _ := cs.ListActive(ctx)
	if len(active) != 0 {
		t.Fatalf("expected 0 active threads after rotation, got %d", len(active))
	}
}

type countingEmbedder struct {
	calls int
	seen  []string
}

func (e *countingEmbedder) EmbedInt8(_ context.Context, text string) ([]byte, error) {
	e.calls++
	e.seen = append(e.seen, text)
	return []byte{10, 20, 30, 40}, nil
}

func (e *countingEmbedder) ModelTag() string { return "test-embed-v1" }

func TestCuriosityEmbedderPrivacyAndBatching(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	emb := &countingEmbedder{}
	cs := NewCuriosityStore(db).WithEmbedder(emb)

	// S1 PII must never reach the embedder even when an embedder is configured.
	s1Entry := memory.Entry{Content: "contact me at secret@example.com about sqlite wal sync", Visibility: memory.VisibilityPersonalCircle}
	_ = cs.CollisionScore(ctx, "article on sqlite wal sync improvements", s1Entry)
	if emb.calls != 0 {
		t.Fatalf("S1 PII entry triggered %d embedder calls (%v), want 0", emb.calls, emb.seen)
	}

	// Private entry must never reach the embedder either.
	privEntry := memory.Entry{Content: "investigating sqlite wal lock contention", Visibility: memory.VisibilityPrivate}
	_ = cs.CollisionScore(ctx, "article on sqlite wal lock fixes", privEntry)
	if emb.calls != 0 {
		t.Fatalf("private entry triggered %d embedder calls, want 0", emb.calls)
	}

	// InnerMindRunner.pickCuriosityCollision must embed each thread note at most once
	// and never call EmbedInt8 per (thread x entry) pair.
	if err := cs.Seed(ctx, []string{"alpha topic", "beta topic"}); err != nil {
		t.Fatal(err)
	}
	_, _ = db.ExecContext(ctx, `UPDATE curiosity_threads SET notes = 'Evidence (unverified snippet): fresh note about distributed consensus' WHERE topic = 'alpha topic'`)
	_, _ = db.ExecContext(ctx, `UPDATE curiosity_threads SET notes = 'Evidence (unverified snippet): fresh note about memory consolidation' WHERE topic = 'beta topic'`)
	store := memory.NewLongTermStore(db)
	for i := 0; i < 5; i++ {
		if _, err := store.UpsertEntry(ctx, memory.Entry{
			Subject: "user", Category: "interest", Visibility: memory.VisibilityShared, AttrKey: "k" + strings.Repeat("a", i+1), Content: "user entry about distributed systems", Status: memory.EntryStatusActive,
		}); err != nil {
			t.Fatal(err)
		}
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{Embedder: emb})
	_ = runner.pickCuriosityCollision(ctx, map[string]bool{})
	if emb.calls != 2 {
		t.Fatalf("expected O(T)=2 embed calls for 2 threads x 5 entries, got %d", emb.calls)
	}
}

func TestCuriosityRevokedInterestAndRepeatedHypotheses(t *testing.T) {
	ctx := t.Context()
	db := testdb.Open(t)
	m := memory.NewLongTermStore(db)
	e, err := m.UpsertEntry(ctx, memory.Entry{Subject: "user", Category: "interest", AttrKey: "birds", Content: "migrating birds", Visibility: memory.VisibilityShared, Status: memory.EntryStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	cs := NewCuriosityStore(db).WithReadOnlyFetcher(func(context.Context, string) (string, int64, error) {
		calls++
		return observationLabel + "migrating birds and magnetic fields\nHypothesis: " + strings.Repeat("?", calls), 10, nil
	})
	if err := cs.seed(ctx, []string{e.Content}, map[string]string{e.Content: e.EntryID}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := cs.Roam(ctx, 200); err != nil {
			t.Fatal(err)
		}
	}
	th, err := cs.ListActive(ctx)
	if err != nil || len(th) != 1 || strings.Count(th[0].Notes, "Hypothesis:") != 1 || lastObservation(th[0].Notes) != "migrating birds and magnetic fields" {
		t.Fatalf("unexpected notes: %+v, %v", th, err)
	}
	if err := m.SetVisibility(ctx, e.EntryID, memory.VisibilityPrivate); err != nil {
		t.Fatal(err)
	}
	if updated, err := cs.updateTopicVisit(ctx, th[0], "stale", time.Now().Unix()); err != nil || updated {
		t.Fatalf("stale write after revocation: updated=%v, err=%v", updated, err)
	}
	if got, err := cs.ListActive(ctx); err != nil || len(got) != 0 {
		t.Fatalf("revoked interest visible before next sweep: %+v, %v", got, err)
	}
	if _, err := cs.Roam(ctx, 200); err != nil {
		t.Fatal(err)
	}
	th, err = cs.ListActive(ctx)
	if err != nil || len(th) != 0 || calls != 2 {
		t.Fatalf("revoked interest still active: %v calls=%d err=%v", th, calls, err)
	}
}

func TestRoamDueAndExplorationSnapshot(t *testing.T) {
	ctx, db := t.Context(), testdb.Open(t)
	now := time.Now().UTC().Truncate(time.Second)
	cs := NewCuriosityStore(db)
	cs.now = func() time.Time { return now }
	var calls []string
	cs.WithReadOnlyFetcher(func(_ context.Context, topic string) (string, int64, error) {
		calls = append(calls, topic)
		return observationLabel + "Field report on " + topic + "\nHypothesis: Needs more evidence", 0, nil
	})
	if err := cs.Seed(ctx, []string{"migration"}); err != nil {
		t.Fatal(err)
	}
	if rep, err := cs.Roam(ctx, 100); err != nil || rep.VisitedThreads != 1 {
		t.Fatalf("initial observation: %+v %v", rep, err)
	}
	now = now.Add(time.Hour)
	if err := cs.Seed(ctx, []string{"urban heat"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := cs.RoamDue(ctx, 100, 4*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(3 * time.Hour)
	if _, err := cs.RoamDue(ctx, 100, 4*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, ","); got != "migration,urban heat,migration" {
		t.Fatal(got)
	}
	cfg := config.AutonomyConfig{Tempo: config.TempoBalanced}
	r := NewInnerMindRunner(db, InnerMindRunnerConfig{ResolveAutonomy: func() config.AutonomyConfig { return cfg }})
	r.now = cs.now
	if err := NewBudgetManager(db).WithNow(cs.now).Consume(ctx, poolBucket("background"), 321); err != nil {
		t.Fatal(err)
	}
	snap := r.explorationSnapshot(ctx, NewTempoGate(cfg), false)
	if snap == nil || !snap.Allowed || len(snap.Topics) != 2 || snap.Topics[0].Hypothesis != "Needs more evidence" || snap.Topics[0].Observation != "Field report on migration" || snap.Background == nil || snap.Background.Used != 321 || snap.Background.Limit > 20000 {
		t.Fatalf("bad snapshot %+v", snap)
	}
	if fragments := cs.ObservationFragments(ctx); len(fragments) != 2 || strings.Contains(strings.Join(fragments, ""), "Needs more evidence") {
		t.Fatalf("hypothesis reused: %v", fragments)
	}
	if err := security.NewEgressPolicy(db, nil).SetPause(ctx, security.ScopeSource, "curiosity", true, "private"); err != nil {
		t.Fatal(err)
	}
	if len(cs.ObservationFragments(ctx)) != 0 {
		t.Fatal("paused topic in collider")
	}
	if snap := r.explorationSnapshot(ctx, NewTempoGate(cfg), false); snap.Allowed || !snap.SourcePaused || len(snap.Topics) != 0 {
		t.Fatalf("paused snapshot %+v", snap)
	}
}
