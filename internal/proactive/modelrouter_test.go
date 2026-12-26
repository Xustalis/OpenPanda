// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type countingCompleter struct {
	name     string
	calls    int
	reply    string
	lastUser string
}

func (c *countingCompleter) Complete(_ context.Context, _, user string) (string, error) {
	c.calls++
	c.lastUser = user
	return c.reply, nil
}

func routerFixture(t *testing.T, slot config.AutonomySlot, now time.Time) (*ModelRouter, *countingCompleter, *countingCompleter, *sql.DB) {
	t.Helper()
	db := testdb.Open(t)
	light := &countingCompleter{name: "light", reply: "from light"}
	primary := &countingCompleter{name: "primary", reply: "from primary"}
	r := NewModelRouter(db, config.AutonomyConfig{
		Tempo: config.TempoAbundant,
		Slots: []config.AutonomySlot{slot},
	}, map[string]func() memory.PromptCompleter{
		"light": func() memory.PromptCompleter { return light },
	}, func() memory.PromptCompleter { return primary }, func() time.Time { return now })
	return r, light, primary, db
}

func TestModelRouterUsesSlotModel(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	r, light, primary, _ := routerFixture(t, config.AutonomySlot{
		Purpose: "code_fix", Model: "light", Level: "execute", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	got, slot, ok := r.For("code_fix")
	if !ok || got != memory.PromptCompleter(light) || slot.Model != "light" {
		t.Fatalf("For(code_fix) = %v, %+v, %v; want the light completer and the slot", got, slot, ok)
	}
	if got == memory.PromptCompleter(primary) {
		t.Fatal("a slot naming light ran on the primary model")
	}
	// A foreground-class slot without a model may use primary.
	r, _, primary, _ = routerFixture(t, config.AutonomySlot{
		Purpose: "code_fix", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	got, _, ok = r.For("code_fix")
	if !ok || got != memory.PromptCompleter(primary) {
		t.Fatalf("For(code_fix) = %v, %v; want the primary completer", got, ok)
	}
}

func TestModelRouterBackgroundNeverFallsBackToPrimary(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	for _, model := range []string{"", "primary", "unregistered"} {
		r, _, primary, _ := routerFixture(t, config.AutonomySlot{
			Purpose: "research", Model: model, Level: "draft", Bucket: BucketOrganize,
		}, now)
		got, _, ok := r.For("research")
		if ok || got != nil {
			t.Fatalf("background research model %q resolved to %v (available %v), want unavailable", model, got, ok)
		}
		if primary.calls != 0 {
			t.Fatalf("primary model ran %d times for background research", primary.calls)
		}
	}
}

func TestModelRouterBackgroundHasHardDailyBudget(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	r, _, _, _ := routerFixture(t, config.AutonomySlot{
		Purpose: "research", Model: "light", Level: "draft", Bucket: BucketOrganize,
	}, now)
	err := r.canSpend(context.Background(), "background", config.AutonomySlot{
		Purpose: "research", Model: "light", Bucket: BucketOrganize,
	}, nil, MaxBackgroundDailyTokens+1)
	if !errors.Is(err, ErrPoolBudgetExhausted) {
		t.Fatalf("background spend above hard cap error = %v, want ErrPoolBudgetExhausted", err)
	}
}

func TestModelRouterUnknownModelFallsBackAndReports(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	r, _, primary, _ := routerFixture(t, config.AutonomySlot{
		Purpose: "code_fix", Model: "ghost", Level: "execute", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	got, slot, ok := r.For("code_fix")
	if ok {
		t.Fatal("a slot naming a model the registry lacks must not be available")
	}
	if got != memory.PromptCompleter(primary) || slot.Model != "ghost" {
		t.Fatalf("For(code_fix) = %v, %+v; want the fallback completer and the slot", got, slot)
	}
	// A purpose with no slot at all is unavailable too.
	if _, _, ok := r.For("collision"); ok {
		t.Fatal("an unconfigured purpose must not be available")
	}
}

func TestModelRouterRespectsActiveHours(t *testing.T) {
	slot := config.AutonomySlot{
		Purpose: "sense_summarize", Model: "light", Level: "draft", Bucket: BucketOrganize,
		DailyLimitTokens: 20000, ActiveHours: "09:00-23:00",
	}
	r, _, _, _ := routerFixture(t, slot, time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC))
	if _, _, ok := r.For("sense_summarize"); ok {
		t.Fatal("03:00 is outside 09:00-23:00")
	}
	r, _, _, _ = routerFixture(t, slot, time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC))
	if _, _, ok := r.For("sense_summarize"); !ok {
		t.Fatal("09:00 is inside 09:00-23:00")
	}
}

func TestModelRouterRespectsGlobalPause(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	r, light, _, db := routerFixture(t, config.AutonomySlot{
		Purpose: "research", Model: "light", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	if err := NewLoopStore(db).SetGlobalPaused(context.Background(), true); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, _, ok := r.For("research"); ok {
		t.Fatal("a globally paused loop must not be available")
	}
	if _, _, err := r.Complete(context.Background(), "research", "sys", "user"); err == nil {
		t.Fatal("Complete must fail while paused")
	}
	if light.calls != 0 {
		t.Fatalf("completer called %d times while paused", light.calls)
	}
}

func TestModelRouterStopsWhenBucketExhausted(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	r, light, _, db := routerFixture(t, config.AutonomySlot{
		Purpose: "research", Model: "light", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	bm := NewBudgetManager(db).WithNow(func() time.Time { return now })
	if err := bm.Consume(ctx, BucketWork, DefaultWorkDailyTokens); err != nil {
		t.Fatalf("drain bucket: %v", err)
	}
	if _, _, ok := r.For("research"); ok {
		t.Fatal("an exhausted bucket must not be available")
	}
	_, _, err := r.Complete(ctx, "research", "sys", "user")
	if !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("Complete error = %v, want ErrBudgetExhausted", err)
	}
	if light.calls != 0 {
		t.Fatalf("completer called %d times with an exhausted bucket", light.calls)
	}

	// The slot's own daily limit is a second ceiling.
	r, light, _, _ = routerFixture(t, config.AutonomySlot{
		Purpose: "research", Model: "light", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 10,
	}, now)
	if _, _, err := r.Complete(ctx, "research", "sys", "user"); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("Complete over a 10-token slot limit: %v, want ErrBudgetExhausted", err)
	}
	if light.calls != 0 {
		t.Fatalf("completer called %d times over the slot limit", light.calls)
	}
}

func TestModelRouterDebitsBucket(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	r, light, _, db := routerFixture(t, config.AutonomySlot{
		Purpose: "research", Model: "light", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	raw, slot, err := r.Complete(ctx, "research", "system prompt", "user prompt")
	if err != nil || raw != "from light" || slot.Purpose != "research" {
		t.Fatalf("Complete = %q, %+v, %v", raw, slot, err)
	}
	if light.calls != 1 {
		t.Fatalf("completer calls = %d, want 1", light.calls)
	}
	used := func(bucket string) int64 {
		t.Helper()
		var n int64
		if err := db.QueryRow(`SELECT used_today_tokens FROM budget_buckets WHERE bucket = ?`, bucket).Scan(&n); err != nil {
			t.Fatalf("read bucket %s: %v", bucket, err)
		}
		return n
	}
	if used(BucketWork) <= 0 {
		t.Fatalf("shared bucket used_today_tokens = %d, want a debit", used(BucketWork))
	}
	if used(BucketWork+":research") <= 0 {
		t.Fatalf("slot bucket used_today_tokens = %d, want a debit", used(BucketWork+":research"))
	}

	entries, err := security.NewEgressLedger(db).Recent(ctx, 10)
	if err != nil {
		t.Fatalf("read egress ledger: %v", err)
	}
	if len(entries) != 1 || entries[0].ModelSlot != "light" || entries[0].Purpose != "research" || entries[0].Tokens <= 0 {
		t.Fatalf("egress ledger = %+v, want one row for the light slot", entries)
	}
}

func TestModelRouterScrubsSecretsBeforeEgress(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	secret := "sk-" + strings.Repeat("a", 24)
	r, light, _, _ := routerFixture(t, config.AutonomySlot{
		Purpose: "research", Model: "light", Level: "draft", Bucket: BucketWork, DailyLimitTokens: 100000,
	}, now)
	if _, _, err := r.Complete(context.Background(), "research", "sys", "token "+secret); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if light.calls != 1 {
		t.Fatalf("completer calls = %d", light.calls)
	}
	if strings.Contains(light.lastUser, secret) {
		t.Fatalf("the secret reached the model: %q", light.lastUser)
	}
	if !strings.Contains(light.lastUser, "[redacted]") {
		t.Fatalf("the prompt was not scrubbed: %q", light.lastUser)
	}
}

func TestModelRouterDerivesSharedBucketLimitsFromSlotCeilings(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.AutonomyConfig{
		Tempo: config.TempoAbundant,
		Slots: []config.AutonomySlot{
			{Purpose: "research", Bucket: BucketOrganize, DailyLimitTokens: 120_000},
			{Purpose: "dream", Bucket: BucketOrganize, DailyLimitTokens: 80_000},
			{Purpose: "code_fix", Bucket: BucketWork, DailyLimitTokens: 50_000},
		},
	}
	r := NewModelRouter(db, cfg, nil, nil, time.Now)
	ctx := context.Background()
	org, err := r.budgets.Status(ctx, BucketOrganize)
	if err != nil {
		t.Fatalf("organize status: %v", err)
	}
	work, err := r.budgets.Status(ctx, BucketWork)
	if err != nil {
		t.Fatalf("work status: %v", err)
	}
	if org.DailyLimitTokens != 200_000 || work.DailyLimitTokens != 50_000 {
		t.Fatalf("derived shared limits = organize %d / work %d, want 200000 / 50000", org.DailyLimitTokens, work.DailyLimitTokens)
	}
	// The legacy default of 50k must not throttle a schedule that allocates 200k.
	if err := r.budgets.Consume(ctx, BucketOrganize, 60_000); err != nil {
		t.Fatalf("consume 60k of derived 200k organize budget: %v", err)
	}
}

func TestBackgroundFractionCannotRoundUpToUnlimited(t *testing.T) {
	for _, n := range []int64{2, 5, 50, 100000} {
		cfg := config.AutonomyConfig{Tempo: config.TempoAbundant, Slots: []config.AutonomySlot{
			{Purpose: "research", Model: "light", Bucket: BucketOrganize, DailyLimitTokens: n},
			{Purpose: "code_fix", Model: "light", Bucket: BucketWork, DailyLimitTokens: n},
		}}
		r := NewModelRouter(testdb.Open(t), cfg, nil, nil, nil)
		want := min(n*2/5, MaxBackgroundDailyTokens)
		if got := r.slotBudgets.limits[poolBucket("background")]; got != want {
			t.Errorf("budget %d: got %d want %d", n, got, want)
		}
		if err := r.canSpend(context.Background(), "background", cfg.Slots[0], nil, want+1); !errors.Is(err, ErrPoolBudgetExhausted) {
			t.Errorf("budget %d: %v", n, err)
		}
	}
}
