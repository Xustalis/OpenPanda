// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

const shortPlannerReply = `{"goal":"准备截止事项","rationale":"明天到期","steps":["整理要点"],"required_actions":[],"risks":[],"needs_user_decision":[],"estimated_tokens":500}`

func TestPlannerSupportsPoolOnlyPurpose(t *testing.T) {
	db := testdb.Open(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	stub := &plannerStub{reply: shortPlannerReply}
	cfg := config.AutonomyConfig{
		Tempo: config.TempoBalanced,
		ModelPools: map[string]config.ModelPool{
			"background": {Members: []config.PoolMember{{Model: "m"}}},
		},
	}
	router := NewModelRouter(db, cfg, map[string]func() memory.PromptCompleter{
		"m": func() memory.PromptCompleter { return stub },
	}, nil, func() time.Time { return now })
	p := NewPlanner(db, memory.NewLongTermStore(db), memory.NewUnresolvedStore(t.TempDir()), router, func() time.Time { return now })
	prop, ok, err := p.Propose(context.Background(), Trigger{Kind: TriggerCommitmentDue, Text: "提交报告"})
	if err != nil || !ok {
		t.Fatalf("pool-only Propose = %+v ok=%v err=%v", prop, ok, err)
	}
	if prop.Purpose != "research" || stub.calls != 1 {
		t.Fatalf("purpose=%q calls=%d", prop.Purpose, stub.calls)
	}
}

func TestDiscoveryAllowsS1RedactsAndSkipsS0(t *testing.T) {
	x, _, _ := executorFixture(t)
	ctx := context.Background()
	now := x.now()
	x.loop.now = x.now

	slot := codeFixSlot()
	slot.Purpose = "research"
	slot.Model = "cheap"
	slot.Level = config.AutonomyLevelDraft
	slot.AllowedActions = nil
	cfg := config.AutonomyConfig{Tempo: config.TempoBalanced, Slots: []config.AutonomySlot{slot}}
	stub := &plannerStub{reply: shortPlannerReply}
	router := NewModelRouter(x.db, cfg, map[string]func() memory.PromptCompleter{"cheap": func() memory.PromptCompleter { return stub }}, nil, func() time.Time { return now }).WithFallbackLocalCheck(func() bool { return true })
	runner := DiscoveryRunner{DB: x.db, Executor: x, Gate: NewTempoGate(cfg), Router: func() *ModelRouter { return router }}

	ledger := defense.NewCommitmentLedger(x.db)
	okC, err := ledger.RecordDraft(ctx, "owner", "给 bob@example.com 准备报告", "test.run", now.Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Confirm(ctx, okC.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}
	secret, err := ledger.RecordDraft(ctx, "owner", "泄露 sk-abcdefghijklmnopqrstuvwx 密钥", "test.run", now.Add(2*time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Confirm(ctx, secret.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}

	got, err := runner.RunOnce(ctx)
	if err != nil || !got {
		t.Fatalf("RunOnce = %v, %v", got, err)
	}
	if stub.calls != 1 {
		t.Fatalf("planner calls = %d, want 1 (S0 must be skipped)", stub.calls)
	}
	cards, err := x.loop.ListPendingCards(ctx, 10)
	if err != nil || len(cards) != 1 {
		t.Fatalf("cards = %+v err=%v", cards, err)
	}
	blob := cards[0].Title + " " + cards[0].Summary + " " + cards[0].WhyJSON
	if strings.Contains(blob, "bob@example.com") {
		t.Fatalf("stored proposal leaked S1 email: %+v", cards[0])
	}
	if strings.Contains(blob, "sk-abcdefghijklmnopqrstuvwx") {
		t.Fatalf("stored proposal leaked S0 secret: %+v", cards[0])
	}
	if cards[0].Kind != "speculative_draft" {
		t.Fatalf("draft slot produced %q", cards[0].Kind)
	}
}

func TestDiscoveryTodoDueAndNewCampaignTrigger(t *testing.T) {
	x, _, _ := executorFixture(t)
	ctx := context.Background()
	now := x.now()
	x.loop.now = x.now

	// A due todo in the window is a first-party trigger under light tempo.
	if _, err := x.db.ExecContext(ctx,
		`INSERT INTO todos(title, description, status, priority, due_at, project, created_at, updated_at)
		 VALUES('整理比赛材料', '报名截止前准备', 'pending', 'high', ?, 'demo', ?, ?)`,
		now.Add(2*time.Hour).Unix(), now.Unix(), now.Unix()); err != nil {
		t.Fatal(err)
	}
	slot := config.AutonomySlot{Purpose: "speculative_prep", Level: config.AutonomyLevelDraft, Bucket: BucketWork}
	cfg := config.AutonomyConfig{Tempo: config.TempoLight, Slots: []config.AutonomySlot{slot}}
	stub := &plannerStub{reply: shortPlannerReply}
	router := NewModelRouter(x.db, cfg, nil, func() memory.PromptCompleter { return stub }, func() time.Time { return now }).WithFallbackLocalCheck(func() bool { return true })
	runner := DiscoveryRunner{DB: x.db, Executor: x, Gate: NewTempoGate(cfg), Router: func() *ModelRouter { return router }}
	got, err := runner.RunOnce(ctx)
	if err != nil || !got {
		t.Fatalf("todo_due RunOnce = %v, %v", got, err)
	}
	cards, _ := x.loop.ListPendingCards(ctx, 10)
	if len(cards) != 1 || !strings.Contains(cards[0].Title, "截止") {
		t.Fatalf("todo_due card = %+v", cards)
	}

	// A freshly created campaign (next_review_at one month out) is visible to
	// Explain immediately via the updated_at window.
	if _, err := intent.NewStore(x.db).Create(ctx, intent.Intent{Kind: intent.KindCampaign, Title: "竞赛冲刺", Owner: "user"}); err != nil {
		t.Fatal(err)
	}
	research := config.AutonomySlot{Purpose: "research", Level: config.AutonomyLevelDraft, Bucket: BucketWork}
	cfg2 := config.AutonomyConfig{Tempo: config.TempoBalanced, Slots: []config.AutonomySlot{research}}
	expl := ExplainAutonomy(ctx, x.db, cfg2, now)
	found := false
	for _, st := range expl.Kinds {
		if st.Kind == TriggerUserWish {
			found = true
			if st.Candidates == 0 {
				t.Fatalf("new campaign not counted as user_wish candidate: %+v", st)
			}
		}
	}
	if !found {
		t.Fatalf("user_wish kind missing from explanation")
	}
}

func TestExplainAutonomyReportsBlockers(t *testing.T) {
	x, _, _ := executorFixture(t)
	ctx := context.Background()
	now := x.now()

	off := ExplainAutonomy(ctx, x.db, config.AutonomyConfig{Tempo: config.TempoOff}, now)
	if off.Enabled {
		t.Fatal("tempo off explained as enabled")
	}
	codeSeen := map[string]bool{}
	for _, b := range off.Blockers {
		codeSeen[b.Code] = true
	}
	if !codeSeen["tempo_off"] {
		t.Fatalf("missing tempo_off blocker: %+v", off.Blockers)
	}

	slot := config.AutonomySlot{Purpose: "speculative_prep", Level: config.AutonomyLevelDraft, Bucket: BucketWork}
	light := ExplainAutonomy(ctx, x.db, config.AutonomyConfig{Tempo: config.TempoLight, Slots: []config.AutonomySlot{slot}}, now)
	codeSeen = map[string]bool{}
	for _, b := range light.Blockers {
		codeSeen[b.Code] = true
	}
	if !codeSeen["no_candidates"] {
		t.Fatalf("light with no candidates should report no_candidates: %+v", light.Blockers)
	}
	if codeSeen["tempo_blocks_purpose"] != true {
		t.Fatalf("light should report blocked research/etc purposes: %+v", light.Blockers)
	}
}
