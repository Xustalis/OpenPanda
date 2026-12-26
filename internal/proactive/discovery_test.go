// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
)

func TestDiscoveryDispatchesOnceAndRespectsConfig(t *testing.T) {
	x, sub, _ := executorFixture(t)
	ctx := t.Context()
	ledger := defense.NewCommitmentLedger(x.db)
	c, err := ledger.RecordDraft(ctx, "owner", "prepare report", "test.run", x.now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	slot := codeFixSlot()
	slot.Purpose = "research"
	slot.Model = "cheap"
	cfg := config.AutonomyConfig{Tempo: config.TempoBalanced, Slots: []config.AutonomySlot{slot}}
	model := &plannerStub{reply: plannerReply}
	gate := NewLiveTempoGate(func() config.AutonomyConfig { return cfg })
	runner := DiscoveryRunner{DB: x.db, Executor: x, Gate: gate, Router: func() *ModelRouter {
		return NewModelRouter(x.db, cfg, map[string]func() memory.PromptCompleter{"cheap": func() memory.PromptCompleter { return model }}, nil, x.now).WithFallbackLocalCheck(func() bool { return true })
	}}
	check := func(want bool) {
		t.Helper()
		if got, err := runner.RunOnce(ctx); err != nil || got != want {
			t.Fatalf("dispatch %v want %v: %v", got, want, err)
		}
	}
	check(false)
	if err := ledger.Confirm(ctx, c.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}
	cfg.Tempo = config.TempoOff
	check(false)
	cfg.Tempo = config.TempoBalanced
	for _, a := range slot.AllowedActions {
		if _, err := defense.NewGrantStore(x.db).CreateUserGrant(ctx, a, "{}", time.Hour, "user_confirmed"); err != nil {
			t.Fatal(err)
		}
	}
	check(true)
	check(false)
	if sub.calls != 1 || model.calls != 1 || !sub.specs[0].Isolated {
		t.Fatalf("submissions=%d calls=%d", sub.calls, model.calls)
	}
	cards, err := x.loop.ListPendingCards(ctx, 20)
	if err != nil || len(cards) != 1 || cards[0].Kind != "autonomous_task" {
		t.Fatalf("cards %+v %v", cards, err)
	}
}

func TestDiscoveryExternalWithoutIsolationOnlyDrafts(t *testing.T) {
	x, sub, _ := executorFixture(t)
	ctx := t.Context()
	sub.isolates = false
	x.loop.now = x.now
	slot := codeFixSlot()
	slot.Purpose = "sense_summarize"
	cfg := config.AutonomyConfig{Tempo: config.TempoLight, Slots: []config.AutonomySlot{slot}}
	model := &plannerStub{reply: plannerReply}
	router := NewModelRouter(x.db, cfg, nil, func() memory.PromptCompleter { return model }, x.now).WithFallbackLocalCheck(func() bool { return true })
	runner := DiscoveryRunner{DB: x.db, Executor: x, Gate: NewTempoGate(cfg), Router: func() *ModelRouter { return router }}
	source, err := x.loop.CreateCard(ctx, ProactiveCard{Kind: "emergent_discovery", Title: "A new interest", Summary: "collect more sources"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := runner.RunOnce(ctx); !ok || err != nil {
		t.Fatalf("created=%v err=%v", ok, err)
	}
	cards, err := x.loop.ListPendingCards(ctx, 20)
	if err != nil || len(cards) != 1 || sub.calls != 0 {
		t.Fatalf("cards=%v submissions=%d err=%v", cards, sub.calls, err)
	}
	if cards[0].Kind != "speculative_draft" || cardWhy(t, cards[0])["source_card_id"] != source.CardID {
		t.Fatalf("missing source link: %+v", cards[0])
	}
	superseded, err := x.loop.GetCard(ctx, source.CardID)
	if err != nil || superseded.Status != "superseded" {
		t.Fatalf("expected source card superseded, got %+v err=%v", superseded, err)
	}
}

func TestDiscoveryDeadLettersPoisonCandidateAndInfersProject(t *testing.T) {
	x, sub, _ := executorFixture(t)
	ctx := t.Context()
	x.loop.now = x.now

	// Seed an active project memory entry so project inference can resolve it.
	lt := memory.NewLongTermStore(x.db)
	if _, err := lt.UpsertEntry(ctx, memory.Entry{
		Subject:  "project:openpanda",
		Category: "architecture",
		AttrKey:  "stack",
		Content:  "Go 1.26 zero-CGO orchestrator",
		Status:   memory.EntryStatusActive,
	}); err != nil {
		t.Fatal(err)
	}

	slot := codeFixSlot()
	slot.Purpose = "research"
	slot.Model = "cheap"
	slot.DailyLimitTokens = 20000
	cfg := config.AutonomyConfig{Tempo: config.TempoBalanced, Slots: []config.AutonomySlot{slot}}
	for _, a := range slot.AllowedActions {
		if _, err := defense.NewGrantStore(x.db).CreateUserGrant(ctx, a, "{}", time.Hour, "user_confirmed"); err != nil {
			t.Fatal(err)
		}
	}

	ledger := defense.NewCommitmentLedger(x.db)
	bad, err := ledger.RecordDraft(ctx, "owner", "broken json trigger", "test.run", x.now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	_ = ledger.Confirm(ctx, bad.CommitmentID, "")

	// Poison model returns non-JSON 3 times -> candidate is dead-lettered.
	now := x.now()
	badModel := &plannerStub{reply: "not valid json"}
	runner := DiscoveryRunner{DB: x.db, Executor: x, Gate: NewTempoGate(cfg), Router: func() *ModelRouter {
		return NewModelRouter(x.db, cfg, map[string]func() memory.PromptCompleter{"cheap": func() memory.PromptCompleter { return badModel }}, nil, func() time.Time { return now }).WithFallbackLocalCheck(func() bool { return true })
	}}
	for i := 0; i < maxDiscoveryFailures; i++ {
		if _, err := runner.RunOnce(ctx); err == nil {
			t.Fatalf("attempt %d: expected planner parse error", i+1)
		}
		now = now.Add(20 * time.Minute)
	}
	// 4th attempt must skip the dead-lettered poison entry cleanly.
	if ok, err := runner.RunOnce(ctx); err != nil || ok {
		t.Fatalf("expected dead-lettered candidate skipped, ok=%v err=%v", ok, err)
	}

	// A valid commitment mentioning the project infers ProjectKey="openpanda"
	// and uses a bounded task budget (never copying a tiny placeholder).
	good, err := ledger.RecordDraft(ctx, "owner", "Fix OpenPanda release notes", "test.run", now.Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	_ = ledger.Confirm(ctx, good.CommitmentID, "")
	goodModel := &plannerStub{reply: plannerReply}
	runner.Router = func() *ModelRouter {
		return NewModelRouter(x.db, cfg, map[string]func() memory.PromptCompleter{"cheap": func() memory.PromptCompleter { return goodModel }}, nil, func() time.Time { return now }).WithFallbackLocalCheck(func() bool { return true })
	}
	if ok, err := runner.RunOnce(ctx); err != nil || !ok {
		t.Fatalf("expected good commitment dispatched, ok=%v err=%v", ok, err)
	}
	if sub.calls != 1 || sub.specs[0].Project != "openpanda" {
		t.Fatalf("expected inferred project openpanda, got %+v", sub.specs)
	}
	if sub.specs[0].BudgetTokens < minAutonomousTaskBudget || sub.specs[0].BudgetTokens > slot.DailyLimitTokens {
		t.Fatalf("unexpected bounded task budget: %d", sub.specs[0].BudgetTokens)
	}
}

func TestDiscoveryDispatchesDueUserIntentAsUserWish(t *testing.T) {
	x, sub, _ := executorFixture(t)
	ctx := t.Context()
	slot := codeFixSlot()
	slot.Purpose = "research"
	slot.Model = "cheap"
	cfg := config.AutonomyConfig{Tempo: config.TempoBalanced, Slots: []config.AutonomySlot{slot}}
	model := &plannerStub{reply: plannerReply}
	gate := NewTempoGate(cfg)
	runner := DiscoveryRunner{DB: x.db, Executor: x, Gate: gate, Router: func() *ModelRouter {
		return NewModelRouter(x.db, cfg, map[string]func() memory.PromptCompleter{"cheap": func() memory.PromptCompleter { return model }}, nil, x.now).WithFallbackLocalCheck(func() bool { return true })
	}}
	it, err := intent.NewStore(x.db).Create(ctx, intent.Intent{
		Kind: intent.KindCampaign, Owner: "user", Title: "准备比赛资料",
		NorthStarMD: "拿到完整比赛资料", NextReviewAt: x.now().Add(-time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("create intent: %v", err)
	}
	if ok, err := runner.RunOnce(ctx); err != nil || !ok {
		t.Fatalf("expected user_wish dispatch, ok=%v err=%v", ok, err)
	}
	if sub.calls != 0 {
		t.Fatalf("due review must stay a draft without grants, submissions=%d", sub.calls)
	}
	cards, err := x.loop.ListPendingCards(ctx, 20)
	if err != nil || len(cards) != 1 || cards[0].Kind != "speculative_draft" {
		t.Fatalf("cards=%+v err=%v", cards, err)
	}
	if why := cardWhy(t, cards[0]); why["intent_id"] != it.ID {
		t.Fatalf("expected intent linkage on card why_json: %v", why)
	}
	var next int64
	if err := x.db.QueryRowContext(ctx, `SELECT next_review_at FROM intents WHERE intent_id=?`, it.ID).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next <= x.now().Unix() {
		t.Fatalf("next_review_at not advanced: %d", next)
	}
	if ok, err := runner.RunOnce(ctx); err != nil || ok {
		t.Fatalf("expected no immediate replan after review, ok=%v err=%v", ok, err)
	}
}
