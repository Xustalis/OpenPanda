// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type tempoTestCompleter struct {
	calls atomic.Int64
	reply string
}

func (c *tempoTestCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	c.calls.Add(1)
	if c.reply != "" {
		return c.reply, nil
	}
	return "ok", nil
}

func TestTempoOffBlocksAllBackgroundEntries(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	gate := NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff})
	stub := &tempoTestCompleter{}

	// 1. SensoryRunner
	sr := NewSensoryRunner(db, SensoryRunnerConfig{
		ResolveCompleter: func() memory.PromptCompleter { return stub },
	}).WithTempoGate(gate)
	if _, err := sr.RunOnce(ctx); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("SensoryRunner: want ErrTempoOff, got %v", err)
	}

	// 2. Planner
	router := NewModelRouter(db, config.AutonomyConfig{Tempo: config.TempoOff}, nil, func() memory.PromptCompleter { return stub }, time.Now)
	planner := NewPlanner(db, memory.NewLongTermStore(db), memory.NewUnresolvedStore(t.TempDir()), router, time.Now).WithTempoGate(gate)
	if _, _, err := planner.Propose(ctx, Trigger{Kind: TriggerUserWish, Text: "check"}); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("Planner: want ErrTempoOff, got %v", err)
	}

	// 3. Executor
	loop := NewLoopStore(db).WithTempoGate(gate)
	exec := NewExecutor(db, loop, nil, time.Now).WithTempoGate(gate)
	if _, err := exec.Run(ctx, WorkProposal{Purpose: "research", Goal: "draft"}); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("Executor: want ErrTempoOff, got %v", err)
	}

	// 4. LoopStore tick
	if err := loop.RunTick("collision", func() error {
		_, _ = stub.Complete(ctx, "", "")
		return nil
	}); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("LoopStore.RunTick: want ErrTempoOff, got %v", err)
	}

	// 5. Weekly review
	if _, err := BuildWeeklyReviewGated(ctx, db, time.Now(), gate); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("BuildWeeklyReviewGated: want ErrTempoOff, got %v", err)
	}

	// 6. Schedule
	if _, err := BuildDailyScheduleGated(time.Now(), nil, DefaultEnergyRhythm(), nil, gate); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("BuildDailyScheduleGated: want ErrTempoOff, got %v", err)
	}

	if stub.calls.Load() != 0 {
		t.Fatalf("tempo=off must make 0 LLM calls, got %d", stub.calls.Load())
	}
}

func TestTempoLightAllowsOnlyPrep(t *testing.T) {
	gate := NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight})
	if !gate.Allow("speculative_prep") {
		t.Fatalf("TempoLight must allow speculative_prep")
	}
	if gate.Allow("research") {
		t.Fatalf("TempoLight must reject research")
	}
}

func TestTempoOffBlocksInnerLifeEvolution(t *testing.T) {
	db := testdb.Open(t)
	gate := NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff})
	stub := &tempoTestCompleter{}
	ev := innerlife.NewEvolver(db, nil).WithTempoAllow(gate.Allow)

	err := ev.RunBackgroundEvolution("collision", func() error {
		_, _ = stub.Complete(context.Background(), "", "")
		return nil
	})
	if !errors.Is(err, innerlife.ErrBackgroundTempoOff) {
		t.Fatalf("want ErrBackgroundTempoOff, got %v", err)
	}
	if stub.calls.Load() != 0 {
		t.Fatalf("expected 0 calls when tempo=off, got %d", stub.calls.Load())
	}
}

func TestGateDoesNotAffectForeground(t *testing.T) {
	db := testdb.Open(t)
	gate := NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff})
	if !gate.Allow("primary") {
		t.Fatalf("foreground primary must never be blocked by tempo=off")
	}

	primaryStub := &tempoTestCompleter{reply: "hello"}
	router := NewModelRouter(db, config.AutonomyConfig{Tempo: config.TempoOff}, nil, func() memory.PromptCompleter { return primaryStub }, time.Now)
	comp, _, ok := router.For("primary")
	if !ok || comp == nil {
		t.Fatalf("primary slot must remain available when tempo=off")
	}
}

func TestPoolBackgroundStopsWithoutFallback(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	primaryStub := &tempoTestCompleter{reply: "expensive"}
	cheapStub := &tempoTestCompleter{reply: "cheap"}

	cfg := config.AutonomyConfig{
		Tempo: config.TempoBalanced,
		ModelPools: map[string]config.ModelPool{
			"background": {
				Strategy:         "priority",
				Members:          []config.PoolMember{{Model: "cheap"}},
				DailyLimitTokens: 50,
			},
		},
		Slots: []config.AutonomySlot{{
			Purpose: "research",
			Level:   config.AutonomyLevelDraft,
			Bucket:  "organize",
		}},
	}
	router := NewModelRouter(db, cfg, map[string]func() memory.PromptCompleter{
		"cheap": func() memory.PromptCompleter { return cheapStub },
	}, func() memory.PromptCompleter { return primaryStub }, time.Now)

	// Exhaust the 50-token background pool budget.
	if err := router.slotBudgets.Consume(ctx, poolBucket("background"), 50); err != nil {
		t.Fatalf("seed consume: %v", err)
	}

	_, _, err := router.Complete(ctx, "research", "sys", "user")
	if !errors.Is(err, ErrPoolBudgetExhausted) {
		t.Fatalf("want ErrPoolBudgetExhausted, got %v", err)
	}
	if primaryStub.calls.Load() != 0 {
		t.Fatalf("background budget exhaustion must NEVER fall back to primary; primary calls=%d", primaryStub.calls.Load())
	}
}

func TestPoolPrimaryNeverBudgetCut(t *testing.T) {
	db := testdb.Open(t)
	primaryStub := &tempoTestCompleter{reply: "ok"}
	cfg := config.AutonomyConfig{
		Tempo: config.TempoOff,
		ModelPools: map[string]config.ModelPool{
			"primary": {
				Strategy:         "priority",
				Members:          []config.PoolMember{{Model: "primary"}},
				DailyLimitTokens: 0,
			},
		},
	}
	router := NewModelRouter(db, cfg, nil, func() memory.PromptCompleter { return primaryStub }, time.Now)
	if _, _, ok := router.For("primary"); !ok {
		t.Fatalf("primary pool must never be budget-cut")
	}
}
