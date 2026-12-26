// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestBriefClassifiesAndRedactsBeforeTruncating(t *testing.T) {
	s := newSection("test", 1000)
	longWithSecret := strings.Repeat("a", briefLineBytes+10) + " sk-1234567890abcdefghijklmnop"
	if s.add(longWithSecret) {
		t.Fatal("expected line carrying S0 secret past truncation point to be rejected")
	}
}

func TestBudgetFloorEpochFenceAndProviderFailureEpoch(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	bm := NewBudgetManager(db)
	if err := bm.Consume(ctx, BucketWork, 100); err != nil {
		t.Fatal(err)
	}
	if err := debitBudgets(ctx, []charge{{bm, BucketWork}}, -500, true); err != nil {
		t.Fatal(err)
	}
	st, err := bm.Status(ctx, BucketWork)
	if err != nil || st.UsedTodayTokens != 0 {
		t.Fatalf("expected used floored at 0, got %+v err=%v", st, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO brain_lease(lease_id, owner_node, epoch, failover_mode, last_heartbeat_at, last_sync_seq, last_chain_hash, updated_at) VALUES('primary','n1',5,'manual',1,0,'',1)`); err != nil {
		t.Fatal(err)
	}
	if err := bm.RecordProviderFailure(ctx, FailureKindProviderOutage, "502"); err != nil {
		t.Fatal(err)
	}
	st2, _ := bm.Status(ctx, BucketWork)
	if st2.Epoch != 5 {
		t.Fatalf("expected RecordProviderFailure epoch=5, got %d", st2.Epoch)
	}
	stale := NewBudgetManager(db).WithEpoch(3)
	if err := stale.TriggerForeground429(ctx, "429"); err == nil {
		t.Fatal("expected stale epoch rejected in TriggerForeground429")
	}
}

type failingCompleter struct {
	calls int
	err   error
}

func (f *failingCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	f.calls++
	return "", f.err
}

type httpStatusErr struct{ code int }

func (e httpStatusErr) Error() string       { return "http err" }
func (e httpStatusErr) HTTPStatusCode() int { return e.code }

func TestModelRouterGateCheckAndNoPrimaryDoubleRetry(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	cfg := config.AutonomyConfig{
		Enabled: true,
		Tempo:   config.TempoBalanced,
		Slots:   []config.AutonomySlot{{Purpose: "research", Bucket: BucketOrganize, Model: "primary"}},
		ModelPools: map[string]config.ModelPool{
			"background": {Members: []config.PoolMember{{Model: "primary"}}},
		},
	}
	wantErr := httpStatusErr{code: 503}
	prim := &failingCompleter{err: wantErr}
	r := NewModelRouter(db, cfg, nil, func() memory.PromptCompleter { return prim }, time.Now).
		WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff}))
	if _, _, ok := r.For("research"); ok {
		t.Fatal("For() must obey live TempoGate=off")
	}
	r2 := NewModelRouter(db, cfg, nil, func() memory.PromptCompleter { return prim }, time.Now)
	if _, _, err := r2.Complete(ctx, "research", "sys", "user"); !errors.Is(err, ErrSlotUnavailable) || prim.calls != 0 {
		t.Fatalf("primary leaked into research: calls=%d err=%v", prim.calls, err)
	}
	cfg.ModelPools["fast"] = config.ModelPool{Members: []config.PoolMember{{Model: "primary"}}}
	cfg.Slots = []config.AutonomySlot{{Purpose: "sense_summarize", Bucket: BucketOrganize, Model: "primary"}}
	r3 := NewModelRouter(db, cfg, nil, func() memory.PromptCompleter { return prim }, time.Now)
	if _, _, err := r3.Complete(ctx, "sense_summarize", "sys", "user"); !errors.Is(err, wantErr) {
		t.Fatalf("expected error %v from failing primary, got %v", wantErr, err)
	}
	if prim.calls != 1 {
		t.Fatalf("expected primary tried once without double-retry, got %d", prim.calls)
	}
}

func TestDiscoveryRunnerNilGuardsAndPrivateExclusion(t *testing.T) {
	ctx := context.Background()
	if ok, err := (DiscoveryRunner{}).RunOnce(ctx); ok || err != nil {
		t.Fatalf("expected nil DiscoveryRunner to return (false, nil), got ok=%v err=%v", ok, err)
	}
	db := testdb.Open(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO memory_entries(entry_id, file, subject, category, attr_key, content, status, visibility, origin_class, session_kind, observed_at, updated_at) VALUES('e1','p.md','project:secretproj','fact','k','v','active','private','owner','interactive',1,1)`); err != nil {
		t.Fatal(err)
	}
	dr := DiscoveryRunner{DB: db}
	if got := dr.inferProjectKey(ctx, discovery{body: "working on secretproj today"}); got != "" {
		t.Fatalf("expected private project excluded from inferProjectKey, got %q", got)
	}
}

func TestExecutorCalendarDraftFailsClosedAndLoopGCConfined(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	exec := NewExecutor(db, NewLoopStore(db), nil, time.Now).WithSpeculativeRoot(t.TempDir())
	if err := exec.calendarDraft(ctx, CalendarEvent{Title: "meeting"}, nil, func() *TempoGate { return nil }, "en"); err != nil {
		t.Fatalf("nil gate must fail closed cleanly: %v", err)
	}

	specRoot := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(specRoot, "escape-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	ls := NewLoopStore(db).WithSpeculativeRoot(specRoot)
	now := time.Now()
	ls.now = func() time.Time { return now }
	if _, err := ls.CreateCard(ctx, ProactiveCard{Kind: "speculative_draft", Title: "escape", ArtifactPath: link}); err != nil {
		t.Fatal(err)
	}
	ls.now = func() time.Time { return now.Add(8 * 24 * time.Hour) }
	if _, err := ls.GCExpired(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("GCExpired must never remove symlink target outside specRoot: %v", err)
	}

	// S0 title must block calibration episode write.
	c2, _ := ls.CreateCard(ctx, ProactiveCard{Kind: "speculative_draft", Title: "secret sk-1234567890abcdefghijklmnop"})
	out, err := ls.RecordDraftEditFeedback(ctx, c2.CardID, "orig text", "completely rewritten different content here")
	if err != nil || out.EpisodeRecorded {
		t.Fatalf("expected S0 title to prevent episode write: out=%+v err=%v", out, err)
	}
}

func TestSensoryRunnerPassesIMAPFolderAndFlushPushClaimsBeforePush(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	var gotFolder string
	t.Setenv("TEST_C_IMAP_PASS", "pw")
	sr := NewSensoryRunner(db, SensoryRunnerConfig{
		IMAPAccounts: []IMAPTarget{{Addr: "imap.example.com", Username: "u", PasswordEnv: "TEST_C_IMAP_PASS", Folder: "Alerts"}},
		IMAPFolderFetcher: func(_ context.Context, addr, _, _, folder string, _ int) ([]intake.SensorySignal, error) {
			gotFolder = folder
			return nil, nil
		},
	})
	if _, err := sr.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if gotFolder != "Alerts" {
		t.Fatalf("expected IMAP folder Alerts, got %q", gotFolder)
	}

	now := time.Now()
	if _, err := db.ExecContext(ctx, `INSERT INTO partner_push(turn_key, bundle_id, event_id, revision, created_at, sent_at) VALUES('k1','','',0,?,0)`, now.Unix()); err != nil {
		t.Fatal(err)
	}
	pushErr := errors.New("network blip")
	r := NewInnerMindRunner(db, InnerMindRunnerConfig{
		DisableQuietHours: true,
		Push:              func(context.Context, string) error { return pushErr },
	})
	sess := &sessions.Session{UnreadCount: 1}
	if err := r.flushPush(ctx, sess, now); !errors.Is(err, pushErr) {
		t.Fatalf("expected pushErr, got %v", err)
	}
	var sentAt int64
	_ = db.QueryRowContext(ctx, `SELECT sent_at FROM partner_push WHERE turn_key='k1'`).Scan(&sentAt)
	if sentAt == 0 {
		t.Fatal("expected sent_at committed before Push so failures cannot double-send")
	}
}
