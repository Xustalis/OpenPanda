// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type spyCompleter struct {
	calls int
	reply string
}

func (s *spyCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	s.calls++
	return s.reply, nil
}

func TestInnerMindRunnerTempoOffZeroCallsZeroTurns(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	_, _ = cs.Upsert(ctx, CalendarEvent{
		Title:    "周六比赛",
		StartAt:  now.Add(2 * time.Hour),
		EndAt:    now.Add(4 * time.Hour),
		BundleID: "bnd-match",
	})

	spy := &spyCompleter{reply: "不应该被调用"}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions: store,
		ResolveCompleter: func() memory.PromptCompleter {
			return spy
		},
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff}))
	runner.now = func() time.Time { return now }

	spoken, err := runner.RunOnce(ctx)
	if !errors.Is(err, ErrTempoOff) {
		t.Fatalf("want ErrTempoOff, got spoken=%v err=%v", spoken, err)
	}
	if spoken {
		t.Fatalf("expected spoken=false when tempo=off")
	}
	if spy.calls != 0 {
		t.Fatalf("expected 0 LLM calls when tempo=off, got %d", spy.calls)
	}
	list, _ := store.List()
	if len(list) != 0 {
		t.Fatalf("expected 0 sessions created when tempo=off, got %d", len(list))
	}
}

func TestInnerMindRunnerCalendarPrepAndIdempotency(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	ev, err := cs.Upsert(ctx, CalendarEvent{
		Title:     "技术评审会",
		StartAt:   now.Add(3 * time.Hour),
		EndAt:     now.Add(4 * time.Hour),
		BundleID:  "bnd-review",
		PrepState: "pending",
	})
	if err != nil {
		t.Fatalf("upsert calendar event: %v", err)
	}

	var hooked bool
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions: store,
		OnProactiveTurn: func(_ context.Context, _ *sessions.Session, turn sessions.Turn) {
			hooked = turn.Ref == "bnd-review"
		},
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }

	spoken, err := runner.RunOnce(ctx)
	if err != nil || !spoken {
		t.Fatalf("first RunOnce: want spoken=true err=nil, got spoken=%v err=%v", spoken, err)
	}
	if !hooked {
		t.Fatalf("expected OnProactiveTurn hook to fire with bundle ref")
	}

	// Verify silent prep ran and updated prep_state to 'done'.
	var prepState string
	if err := db.QueryRowContext(ctx, `SELECT prep_state FROM calendar_events WHERE event_id = ?`, ev.EventID).Scan(&prepState); err != nil {
		t.Fatalf("query prep_state: %v", err)
	}
	if prepState != "done" {
		t.Fatalf("want prep_state=done, got %q", prepState)
	}

	// Verify primary_partner session received the proactive turn and unread count bumped.
	partner, err := store.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatalf("EnsurePrimaryPartner: %v", err)
	}
	if partner.InitiatedBy != "panda" || partner.UnreadCount != 1 || len(partner.Turns) != 1 {
		t.Fatalf("unexpected partner session state: initiated=%q unread=%d turns=%d", partner.InitiatedBy, partner.UnreadCount, len(partner.Turns))
	}
	if !strings.Contains(partner.Turns[0].Text, "技术评审会") {
		t.Fatalf("expected proactive message to mention event title, got %q", partner.Turns[0].Text)
	}

	// Second sweep must be idempotent (same calendar event must not speak twice).
	spoken2, err := runner.RunOnce(ctx)
	if err != nil || spoken2 {
		t.Fatalf("second RunOnce: want spoken=false err=nil, got spoken=%v err=%v", spoken2, err)
	}
	partner2, _ := store.Get(partner.ID)
	if len(partner2.Turns) != 1 || partner2.UnreadCount != 1 {
		t.Fatalf("idempotency violated: turns=%d unread=%d", len(partner2.Turns), partner2.UnreadCount)
	}
}

func TestInnerMindRunnerPeerNoteCarriesSourceName(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)

	_, err := db.ExecContext(ctx,
		`INSERT INTO peer_notes(note_id, event_hash, from_peer_id, from_name, summary, importance, hops, ttl, received_at)
		 VALUES('note-1', 'hash-1', 'win-1', '阿墨', '你感冒有点低烧，周六比赛可能要备药', 4, 1, ?, ?)`, now.Add(24*time.Hour).Unix(),
		now.Add(-10*time.Minute).Unix(),
	)
	if err != nil {
		t.Fatalf("insert peer_note: %v", err)
	}

	store := sessions.NewStore(t.TempDir())
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }

	spoken, err := runner.RunOnce(ctx)
	if err != nil || !spoken {
		t.Fatalf("RunOnce peer_note: want spoken=true err=nil, got spoken=%v err=%v", spoken, err)
	}
	partner, _ := store.EnsurePrimaryPartner("")
	if len(partner.Turns) != 1 {
		t.Fatalf("want 1 turn, got %d", len(partner.Turns))
	}
	if partner.Turns[0].SourceName != "阿墨" {
		t.Fatalf("want SourceName=阿墨, got %q", partner.Turns[0].SourceName)
	}
}

func TestInnerMindRunnerEphemeralRecheck(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	lt := memory.NewLongTermStore(db)
	e, err := lt.UpsertEntry(ctx, memory.Entry{Subject: "user", Category: "personal", AttrKey: "cold", Content: "有点低烧感冒"})
	if err != nil {
		t.Fatalf("upsert entry: %v", err)
	}
	if err := lt.SetEphemeral(ctx, e.EntryID, now.Add(-5*time.Minute)); err != nil {
		t.Fatalf("SetEphemeral: %v", err)
	}

	store := sessions.NewStore(t.TempDir())
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }

	spoken, err := runner.RunOnce(ctx)
	if err != nil || !spoken {
		t.Fatalf("RunOnce ephemeral: want spoken=true err=nil, got spoken=%v err=%v", spoken, err)
	}
	partner, _ := store.EnsurePrimaryPartner("")
	if len(partner.Turns) != 1 || !strings.Contains(partner.Turns[0].Text, "有点低烧感冒") {
		t.Fatalf("unexpected ephemeral turn: %+v", partner.Turns)
	}
}

func TestInnerMindRunnerRespectsUnansweredStreakAndLateNightAndPause(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)

	store := sessions.NewStore(t.TempDir())
	partner, _ := store.EnsurePrimaryPartner("Panda")

	// Seed a due calendar event.
	cs := NewCalendarStore(db)
	_, _ = cs.Upsert(ctx, CalendarEvent{
		Title:   "早会",
		StartAt: now.Add(2 * time.Hour),
		EndAt:   now.Add(3 * time.Hour),
	})

	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }

	// 1) Late-night chat at 02:30 same day → defers before 09:00.
	_, _ = store.AppendTurn(partner.ID, sessions.Turn{
		Role: "user",
		Text: "凌晨还在调代码",
		TS:   time.Date(2026, 12, 13, 2, 30, 0, 0, time.UTC).Unix(),
	})
	if spoken, err := runner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("expected late-night deferral, got spoken=%v err=%v", spoken, err)
	}

	// 2) Move clock past 09:00, but stack 2 unanswered proactive turns → stays quiet.
	now = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	_, _ = store.AppendProactiveTurn(partner.ID, sessions.Turn{
		Role: "assistant", Text: "主动消息 1", IdempotencyKey: "proactive:old:1", TS: now.Add(-2 * time.Hour).Unix(),
	})
	_, _ = store.AppendProactiveTurn(partner.ID, sessions.Turn{
		Role: "assistant", Text: "主动消息 2", IdempotencyKey: "proactive:old:2", TS: now.Add(-1 * time.Hour).Unix(),
	})
	if spoken, err := runner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("expected unanswered streak restraint, got spoken=%v err=%v", spoken, err)
	}

	// 3) User replies (clears streak), but global pause is on → stays quiet.
	_, _ = store.AppendTurn(partner.ID, sessions.Turn{
		Role: "user", Text: "收到", TS: now.Add(-5 * time.Minute).Unix(),
	})
	loop := NewLoopStore(db)
	_ = loop.SetGlobalPaused(ctx, true)
	if spoken, err := runner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("expected global pause restraint, got spoken=%v err=%v", spoken, err)
	}
}

func TestInnerMindRunnerLiveAutonomyToggle(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)

	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	_, _ = cs.Upsert(ctx, CalendarEvent{
		Title:   "下午对齐",
		StartAt: now.Add(3 * time.Hour),
		EndAt:   now.Add(4 * time.Hour),
	})

	liveTempo := config.TempoOff
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions: store,
		ResolveAutonomy: func() config.AutonomyConfig {
			return config.AutonomyConfig{Tempo: liveTempo}
		},
		DisableQuietHours: true,
	})
	runner.now = func() time.Time { return now }

	if _, err := runner.RunOnce(ctx); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("want ErrTempoOff while liveTempo=off, got %v", err)
	}

	liveTempo = config.TempoLight
	spoken, err := runner.RunOnce(ctx)
	if err != nil || !spoken {
		t.Fatalf("want spoken=true after live toggle to light, got spoken=%v err=%v", spoken, err)
	}
}

func TestInnerMindRunnerSkipsOtherPeerOwnedCalendarEvent(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	store := sessions.NewStore(t.TempDir())
	cs := NewCalendarStore(db)
	_, err := cs.Upsert(ctx, CalendarEvent{
		Title:       "仅在 Windows 节点处理的会议",
		StartAt:     now.Add(2 * time.Hour),
		EndAt:       now.Add(3 * time.Hour),
		BundleID:    "bnd-win-only",
		OwnerPeerID: "win-peer-1",
		PrepState:   "pending",
	})
	if err != nil {
		t.Fatalf("upsert calendar event: %v", err)
	}

	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		NodeID:            "mac-peer-1",
		Sessions:          store,
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }

	spoken, err := runner.RunOnce(ctx)
	if err != nil || spoken {
		t.Fatalf("expected non-owner peer to skip event, got spoken=%v err=%v", spoken, err)
	}

	// Owner peer should pick up and speak for the same event.
	ownerRunner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		NodeID:            "win-peer-1",
		Sessions:          store,
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	ownerRunner.now = func() time.Time { return now }

	spokenOwner, err := ownerRunner.RunOnce(ctx)
	if err != nil || !spokenOwner {
		t.Fatalf("expected owner peer to speak, got spoken=%v err=%v", spokenOwner, err)
	}
}

func TestInnerMindRunnerDeliveryLedgerFailoverAndNoDoublePush(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)

	cs := NewCalendarStore(db)
	_, err := cs.Upsert(ctx, CalendarEvent{
		Title:       "周六 07:40 出发比赛",
		StartAt:     now.Add(2 * time.Hour),
		EndAt:       now.Add(4 * time.Hour),
		BundleID:    "bnd-failover-1",
		OwnerPeerID: "node-owner",
	})
	if err != nil {
		t.Fatalf("upsert event: %v", err)
	}

	// Owner offline for 6 minutes (>= 5m failover window), node-a and node-b online.
	_, err = db.ExecContext(ctx,
		`INSERT INTO employee_cache(id, name, status, last_seen) VALUES
		 ('node-owner', '阿墨', 'offline', ?),
		 ('node-a', '阿白', 'online', ?),
		 ('node-b', '阿林', 'online', ?)`,
		now.Add(-6*time.Minute).Unix(),
		now.Unix(),
		now.Unix(),
	)
	if err != nil {
		t.Fatalf("seed employee_cache: %v", err)
	}

	// node-b is lexicographically behind node-a -> must stay silent.
	runnerB := NewInnerMindRunner(db, InnerMindRunnerConfig{
		NodeID:            "node-b",
		Sessions:          sessions.NewStore(t.TempDir()),
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runnerB.now = func() time.Time { return now }
	if spoken, err := runnerB.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("node-b must yield failover to lexicographically smaller node-a, got spoken=%v err=%v", spoken, err)
	}

	// node-a is lexicographically smallest online peer -> takes over and claims delivery_ledger.
	runnerA := NewInnerMindRunner(db, InnerMindRunnerConfig{
		NodeID:            "node-a",
		Sessions:          sessions.NewStore(t.TempDir()),
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runnerA.now = func() time.Time { return now }
	if spoken, err := runnerA.RunOnce(ctx); err != nil || !spoken {
		t.Fatalf("node-a expected to take over after owner offline >= 5m, got spoken=%v err=%v", spoken, err)
	}

	// Owner returns online later -> must NOT double-push because delivery_ledger already holds bnd-failover-1.
	_, _ = db.ExecContext(ctx, `UPDATE employee_cache SET status = 'online', last_seen = ? WHERE id = 'node-owner'`, now.Add(10*time.Minute).Unix())
	runnerOwner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		NodeID:            "node-owner",
		Sessions:          sessions.NewStore(t.TempDir()),
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runnerOwner.now = func() time.Time { return now.Add(10 * time.Minute) }
	if spoken, err := runnerOwner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("returning owner must not double-push already delivered bundle, got spoken=%v err=%v", spoken, err)
	}
}

func TestInnerMindRunnerCuriositySharesOnlyOnCollisionAndFamiliarStage(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)

	lt := memory.NewLongTermStore(db)
	_, err := lt.UpsertEntry(ctx, memory.Entry{
		Subject:  "user",
		Category: "project",
		AttrKey:  "sqlite_wal",
		Content:  "正在排查 SQLite WAL 并发锁死延迟问题",
		Status:   memory.EntryStatusActive,
	})
	if err != nil {
		t.Fatalf("seed user entry: %v", err)
	}

	store := sessions.NewStore(t.TempDir())
	roamCalls := 0
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions: store,
		CuriosityFetcher: func(_ context.Context, topic string) (string, int64, error) {
			roamCalls++
			if strings.Contains(topic, "SQLite") {
				t.Error("project entered independent curiosity topic")
			}
			return "发现 modernc SQLite WAL 在 busy_timeout 下的并发锁优化笔记（" + topic + "）", 300, nil
		},
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoAbundant}))
	runner.now = func() time.Time { return now }

	// 1) Default relationship stage is stranger -> Roam runs read-only, but sharing is gated off.
	spoken, err := runner.RunOnce(ctx)
	if err != nil || spoken {
		t.Fatalf("stranger stage must not share curiosity note, got spoken=%v err=%v", spoken, err)
	}
	if roamCalls == 0 {
		t.Fatalf("expected curiosity fetcher to run in abundant tempo")
	}
	threads, err := NewCuriosityStore(db).ListActive(ctx)
	hasEvidenceLabel := false
	for _, thread := range threads {
		hasEvidenceLabel = hasEvidenceLabel || strings.Contains(thread.Notes, "Evidence (unverified snippet):")
	}
	if err != nil || !hasEvidenceLabel {
		t.Fatalf("curiosity evidence provenance missing from notes: threads=%+v err=%v", threads, err)
	}

	if cand := runner.pickCuriosityCollision(ctx, map[string]bool{}); cand != nil {
		t.Fatal("project alone triggered curiosity sharing")
	}
	if _, err := lt.UpsertEntry(ctx, memory.Entry{Subject: "user", Category: "interest", AttrKey: "sqlite_interest", Content: "SQLite WAL 并发", Visibility: memory.VisibilityShared, Status: memory.EntryStatusActive}); err != nil {
		t.Fatal(err)
	}
	// 2) Advance relationship stage to familiar (6 curated self milestones -> score 48 >= 45) -> collision spark is now shared once!
	for i := 0; i < 6; i++ {
		_, _ = lt.UpsertEntry(ctx, memory.Entry{
			Subject:  "self",
			Category: "milestone",
			AttrKey:  fmt.Sprintf("ms_%d", i),
			Content:  fmt.Sprintf("共同打赢第 %d 次架构攻坚", i+1),
			Status:   memory.EntryStatusActive,
		})
	}
	spoken2, err := runner.RunOnce(ctx)
	if err != nil || !spoken2 {
		t.Fatalf("familiar stage with collision spark should share once, got spoken=%v err=%v", spoken2, err)
	}
	partner, _ := store.EnsurePrimaryPartner("")
	if len(partner.Turns) != 1 || !strings.Contains(partner.Turns[0].Text, "SQLite WAL") {
		t.Fatalf("unexpected curiosity turn: %+v", partner.Turns)
	}
}

func TestInnerMindRunnerNightlyJournalAndModelPoolBudgetStop(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 21, 30, 0, 0, time.UTC)

	lt := memory.NewLongTermStore(db)
	lt.SetPrimaryFunc(func() bool { return true })
	// Seed an event today so nightly journal has real material.
	_, err := db.ExecContext(ctx,
		`INSERT INTO memory_events(event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, origin_class, session_kind, payload_json, created_at)
		 VALUES('ev-j1', 1, '', 'ph1', 'ch1', 'work.observation', 'personal', 'user_confirmed', 'owner', 'interactive', '{"text":"完成了因果簇撤回验证"}', ?)`,
		now.Add(-2*time.Hour).Unix(),
	)
	if err != nil {
		t.Fatalf("seed memory_events: %v", err)
	}

	jroot := filepath.Join(t.TempDir(), "data", "journal")
	// Also seed a November daily entry to verify completed prior month rolls up automatically.
	js := memory.NewJournalStore(jroot)
	_, _ = js.WriteDaily(ctx, "2026-11-18", "十一月完成了记忆分层迁移。")

	bgStub := &spyCompleter{reply: "今晚我陪用户完成了因果簇撤回验证，一切都很稳妥。"}
	primaryStub := &spyCompleter{reply: "绝不该回退到昂贵主模型"}
	ac := config.AutonomyConfig{
		Tempo: config.TempoBalanced,
		ModelPools: map[string]config.ModelPool{
			"background": {
				Strategy:         "priority",
				DailyLimitTokens: 5000,
				Members:          []config.PoolMember{{Model: "cheap-bg"}},
			},
		},
		Slots: []config.AutonomySlot{
			{Purpose: "research", Bucket: BucketWork},
		},
	}
	router := NewModelRouter(db, ac, map[string]func() memory.PromptCompleter{
		"cheap-bg": func() memory.PromptCompleter { return bgStub },
	}, func() memory.PromptCompleter { return primaryStub }, func() time.Time { return now })

	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          sessions.NewStore(t.TempDir()),
		JournalRoot:       jroot,
		JournalRetention:  "compress",
		ResolveRouter:     func() *ModelRouter { return router },
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(ac))
	runner.now = func() time.Time { return now }

	if _, err := runner.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if bgStub.calls != 1 {
		t.Fatalf("expected cheap-bg pool member to compose journal once, got %d calls", bgStub.calls)
	}
	if primaryStub.calls != 0 {
		t.Fatalf("primary model must not be called for background journal, got %d", primaryStub.calls)
	}
	dailies, _ := js.List("daily")
	if len(dailies) != 1 || dailies[0].PeriodKey != "2026-12-13" {
		t.Fatalf("expected 2026-12-13 daily journal (and 2026-11 archived), got %+v", dailies)
	}
	monthlies, _ := js.List("monthly")
	if len(monthlies) != 1 || monthlies[0].PeriodKey != "2026-11" {
		t.Fatalf("expected 2026-11 rolled up into monthly journal, got %+v", monthlies)
	}
}

func TestPartnerColdMatchReschedulePush(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	lt := memory.NewLongTermStore(db)
	cold, err := lt.UpsertEntry(ctx, memory.Entry{Subject: "user", Category: "personal", AttrKey: "cold", Content: "感冒"})
	if err != nil {
		t.Fatal(err)
	}
	if err := lt.SetEphemeral(ctx, cold.EntryID, now.Add(36*time.Hour)); err != nil {
		t.Fatal(err)
	}
	events, err := ParseScheduleText("周六 07:40 出发去比赛", now)
	if err != nil {
		t.Fatal(err)
	}
	cs := NewCalendarStore(db)
	if _, _, err := cs.SaveSchedule(ctx, events, "match", "here"); err != nil {
		t.Fatal(err)
	}
	r := NewInnerMindRunner(db, InnerMindRunnerConfig{Locale: "zh-CN", NodeID: "here", Sessions: sessions.NewStore(t.TempDir())}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	r.now = func() time.Time { return now }
	check := func(want bool) {
		t.Helper()
		if got, err := r.RunOnce(ctx); err != nil || got != want {
			t.Fatalf("got %t want %t: %v", got, want, err)
		}
	}
	check(true)
	evs, err := cs.ListByBundle(ctx, "match")
	if err != nil || len(evs) != 1 || !strings.Contains(evs[0].PrepSummary, "调整安排") || !strings.Contains(evs[0].PrepSummary, "07:40") {
		t.Fatalf("missing prep %+v %v", evs, err)
	}
	bs := NewBundleStore(db)
	if _, err := bs.Mutate(ctx, "match", BundleReschedule, map[string]any{"delta": time.Hour}); err != nil {
		t.Fatal(err)
	}
	var pushed []string
	r.cfg.Push = func(_ context.Context, k string) error { pushed = append(pushed, k); return nil }
	check(true)
	check(false)
	if len(pushed) != 1 || !strings.HasSuffix(pushed[0], ":r2") {
		t.Fatalf("push after reschedule: %v", pushed)
	}
	sess, err := r.cfg.Sessions.EnsurePrimaryPartner("")
	if err != nil || len(sess.Turns) != 2 || !strings.Contains(sess.Turns[1].Text, "08:40") {
		t.Fatalf("bad reschedule: %+v %v", sess, err)
	}
}

type partnerTestModel func() (string, error)

func (m partnerTestModel) Complete(context.Context, string, string) (string, error) { return m() }

type quotaError struct{}

func (quotaError) Error() string       { return "quota" }
func (quotaError) HTTPStatusCode() int { return 429 }

func TestPartnerCancellationDuringInference(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	now := time.Now()
	if _, err := NewCalendarStore(db).Upsert(ctx, CalendarEvent{Title: "比赛", StartAt: now.Add(time.Hour), BundleID: "match"}); err != nil {
		t.Fatal(err)
	}
	called := false
	r := NewInnerMindRunner(db, InnerMindRunnerConfig{Sessions: sessions.NewStore(t.TempDir()), DisableQuietHours: true, ResolveCompleter: func() memory.PromptCompleter {
		return partnerTestModel(func() (string, error) {
			called = true
			_, err := NewBundleStore(db).Mutate(ctx, "match", BundleCancel, nil)
			if err != nil {
				t.Fatal(err)
			}
			return "old", nil
		})
	}}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	if got, err := r.RunOnce(ctx); err != nil || got || !called {
		t.Fatalf("cancelled during generation: %v %v %v", got, err, called)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM partner_push`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stale push: %d %v", n, err)
	}
}

func TestPartnerPool429ThenBudget(t *testing.T) {
	db := testdb.Open(t)
	// Budget 50 allows one call (41 tokens) even when the first pool member 429s
	// and retries on the second (proving prompt tokens are not double-debited),
	// while still rejecting a second call (41 + 40 > 50).
	cfg := config.AutonomyConfig{Tempo: config.TempoBalanced, ModelPools: map[string]config.ModelPool{"background": {DailyLimitTokens: 50, Members: []config.PoolMember{{Model: "a"}, {Model: "b"}}}}}
	calls := 0
	r := NewModelRouter(db, cfg, map[string]func() memory.PromptCompleter{
		"a": func() memory.PromptCompleter {
			return partnerTestModel(func() (string, error) { calls++; return "", quotaError{} })
		},
		"b": func() memory.PromptCompleter {
			return partnerTestModel(func() (string, error) { calls++; return "ok", nil })
		},
	}, func() memory.PromptCompleter { t.Fatal("expensive fallback"); return nil }, time.Now)
	if reply, _, err := r.Complete(t.Context(), "journal", "a", "b"); err != nil || reply != "ok" {
		t.Fatalf("retry: %q %v", reply, err)
	}
	if _, _, err := r.Complete(t.Context(), "journal", "a", "b"); !errors.Is(err, ErrPoolBudgetExhausted) || calls != 2 {
		t.Fatalf("budget: %d %v", calls, err)
	}
}

func TestAgentCalendarDraftPublishedOnlyOnce(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	now := time.Now()
	cfg := config.AutonomyConfig{Tempo: config.TempoBalanced, Slots: []config.AutonomySlot{{Purpose: "research", Bucket: BucketWork, Model: "cheap"}}}
	spy := &spyCompleter{reply: "draft for owner review"}
	router := NewModelRouter(db, cfg, map[string]func() memory.PromptCompleter{"cheap": func() memory.PromptCompleter { return spy }}, nil, time.Now)
	if _, err := NewCalendarStore(db).Upsert(ctx, CalendarEvent{Title: "[agent] weekly recap", Kind: CalendarKindAgentBlock, StartAt: now.Add(-time.Minute), BundleID: "report"}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	loop := NewLoopStore(db)
	x := NewExecutor(db, loop, nil, time.Now).WithSpeculativeRoot(root)
	r := NewInnerMindRunner(db, InnerMindRunnerConfig{Sessions: sessions.NewStore(t.TempDir()), DraftExecutor: x, ResolveRouter: func() *ModelRouter { return router }}).WithTempoGate(NewTempoGate(cfg))
	for range 2 {
		if got, err := r.RunOnce(ctx); err != nil || got {
			t.Fatalf("draft tick %v %v", got, err)
		}
	}
	cards, err := loop.ListPendingCards(ctx, 10)
	if err != nil || len(cards) != 1 || spy.calls != 1 {
		t.Fatalf("cards=%+v calls=%d err=%v", cards, spy.calls, err)
	}
	if _, err := NewBundleStore(db).Mutate(ctx, "report", BundleCancel, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cards[0].ArtifactPath, "PREP_DRAFT.md"))
	if err != nil || string(data) != spy.reply {
		t.Fatalf("draft: %q %v", data, err)
	}
}

func TestInnerMindRunnerSweepsCommitmentsFromSessions(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	sess, err := store.Create("对话")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "我答应明天下午三点前把周报发给张教授", TS: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		JournalRoot:       filepath.Join(t.TempDir(), "journal"),
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }
	if _, err := runner.RunOnce(ctx); err != nil && !errors.Is(err, ErrTempoOff) {
		t.Fatalf("RunOnce: %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger WHERE status='proposed'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("proposed commitments = %d err=%v", n, err)
	}
	// Second sweep within 5 minutes must be throttled and not duplicate the row.
	if _, err := runner.RunOnce(ctx); err != nil && !errors.Is(err, ErrTempoOff) {
		t.Fatalf("second RunOnce: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("commitments after throttle = %d err=%v", n, err)
	}
}

func TestInnerMindRunnerCommitmentSweepSkippedWhenNotPrimary(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	store := sessions.NewStore(t.TempDir())
	sess, _ := store.Create("对话")
	_, _ = store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "我答应明天把周报发给张教授", TS: time.Now().Unix()})
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		Primary:           func() bool { return false },
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	_, _ = runner.RunOnce(ctx)
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM commitment_ledger`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("non-primary wrote commitments = %d err=%v", n, err)
	}
}

func TestInnerMindRunnerMorningBriefingAndEveningReview(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	store := sessions.NewStore(t.TempDir())
	// Seed a pending card so morning briefing and evening review have real material.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO proactive_cards(card_id, kind, title, summary, status, created_at, updated_at, expires_at)
		 VALUES('c-brief', 'draft', '周报初稿', '已整理本周提交', 'pending', unixepoch(), unixepoch(), unixepoch()+86400)`,
	); err != nil {
		t.Fatalf("seed card: %v", err)
	}
	loc := time.FixedZone("CST", 8*3600)
	morning := time.Date(2026, 12, 26, 9, 0, 0, 0, loc)
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		Locale:            "zh-CN",
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return morning }

	sess, _ := store.EnsurePrimaryPartner("Panda")
	// Mark card already announced so Priority 3.7 morning briefing triggers cleanly.
	_, _ = store.AppendProactiveTurn(sess.ID, sessions.Turn{
		Role:           "assistant",
		Text:           "already announced",
		IdempotencyKey: "proactive:card:c-brief",
		TS:             morning.Add(-24 * time.Hour).Unix(),
	})

	spoke, err := runner.RunOnce(ctx)
	if err != nil || !spoke {
		t.Fatalf("morning RunOnce = (%v, %v), want (true, nil)", spoke, err)
	}
	got, _ := store.Get(sess.ID)
	last := got.Turns[len(got.Turns)-1]
	if last.Category != "briefing" || last.Urgency != "gentle" || len(last.SuggestedReplies) == 0 {
		t.Fatalf("unexpected morning briefing turn: %+v", last)
	}
	if !strings.HasPrefix(last.IdempotencyKey, "proactive:briefing:") {
		t.Fatalf("unexpected key: %q", last.IdempotencyKey)
	}

	// Same evening should fire a quiet review turn.
	evening := time.Date(2026, 12, 26, 20, 0, 0, 0, loc)
	runner.now = func() time.Time { return evening }
	// Record a user turn so unanswered streak allows a second outreach.
	_, _ = store.AppendTurn(sess.ID, sessions.Turn{Role: "user", Text: "收到", TS: morning.Add(time.Hour).Unix()})
	spoke, err = runner.RunOnce(ctx)
	if err != nil || !spoke {
		t.Fatalf("evening RunOnce = (%v, %v), want (true, nil)", spoke, err)
	}
	got, _ = store.Get(sess.ID)
	last = got.Turns[len(got.Turns)-1]
	if last.Category != "review" || last.Urgency != "quiet" {
		t.Fatalf("unexpected evening review turn: %+v", last)
	}
}
