// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestInnerMindRunnerAnnouncesPendingCard(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	loop := NewLoopStore(db)
	loop.now = func() time.Time { return now }
	card, err := loop.CreateCard(ctx, ProactiveCard{
		Kind: "speculative_draft", Title: "准备比赛资料", Summary: "已整理规则与资料清单",
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }

	diag := runner.Diagnose(ctx)
	if diag.Material.PendingCards != 1 || !diag.CanSpeak {
		t.Fatalf("pending card must be speakable material: %+v", diag)
	}
	spoken, err := runner.RunOnce(ctx)
	if err != nil || !spoken {
		t.Fatalf("RunOnce: spoken=%v err=%v", spoken, err)
	}
	sess, err := store.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatal(err)
	}
	var announced bool
	for _, turn := range sess.Turns {
		if turn.IdempotencyKey == "proactive:card:"+card.CardID {
			announced = true
			if !strings.Contains(turn.Text, "准备比赛资料") {
				t.Fatalf("announcement missing card title: %q", turn.Text)
			}
		}
	}
	if !announced {
		t.Fatalf("card announcement turn missing: %+v", sess.Turns)
	}
	if spoken, err := runner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("second sweep must not repeat the announcement: spoken=%v err=%v", spoken, err)
	}
}

func TestInnerMindRunnerSkipsCalendarAgentBlockCard(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	loop := NewLoopStore(db)
	loop.now = func() time.Time { return now }
	if _, err := loop.CreateCard(ctx, ProactiveCard{
		Kind: "speculative_draft", Title: "日程草稿", Summary: "系统日程",
		WhyJSON: `{"event_id":"ev-1","bundle_id":"bnd-1"}`,
	}); err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }
	if spoken, err := runner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("calendar agent-block card must not be announced twice: spoken=%v err=%v", spoken, err)
	}
}

func TestInnerMindRunnerRemindsDueCommitmentAtLightTempo(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	store := sessions.NewStore(t.TempDir())
	ledger := defense.NewCommitmentLedger(db)
	c, err := ledger.RecordDraft(ctx, "张教授", "整理比赛报名材料", "commitment.accept", now.Add(2*time.Hour).Unix())
	if err != nil {
		t.Fatalf("RecordDraft: %v", err)
	}
	if err := ledger.Confirm(ctx, c.CommitmentID, ""); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:          store,
		DisableQuietHours: true,
		ResolveAutonomy:   func() config.AutonomyConfig { return config.AutonomyConfig{Tempo: config.TempoLight} },
	})
	runner.now = func() time.Time { return now }

	diag := runner.Diagnose(ctx)
	if diag.Material.CommitmentsDue != 1 || !diag.CanSpeak {
		t.Fatalf("due commitment must be speakable material: %+v", diag)
	}
	spoken, err := runner.RunOnce(ctx)
	if err != nil || !spoken {
		t.Fatalf("RunOnce: spoken=%v err=%v", spoken, err)
	}
	sess, err := store.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatal(err)
	}
	wantKey := "proactive:commit:" + c.CommitmentID + ":" + strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)
	var reminded bool
	for _, turn := range sess.Turns {
		if turn.IdempotencyKey == wantKey {
			reminded = true
			if !strings.Contains(turn.Text, "整理比赛报名材料") {
				t.Fatalf("commitment reminder missing summary: %q", turn.Text)
			}
		}
	}
	if !reminded {
		t.Fatalf("commitment reminder turn missing (want key %q): %+v", wantKey, sess.Turns)
	}
}
