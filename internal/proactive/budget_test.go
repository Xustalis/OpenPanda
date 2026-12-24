// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestBudgetBucketsAnd429CircuitBreaker(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	bm := NewBudgetManager(db)
	bm.now = func() time.Time { return now }
	bm.SetDailyLimit(BucketOrganize, 1000)
	bm.SetDailyLimit(BucketWork, 2000)

	if err := bm.Consume(ctx, BucketOrganize, 600); err != nil {
		t.Fatalf("consume 600: %v", err)
	}
	if err := bm.Consume(ctx, BucketOrganize, 500); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("expected ErrBudgetExhausted, got %v", err)
	}
	// Foreground remains unaffected when organize is exhausted.
	if err := bm.Consume(ctx, BucketForeground, 5000); err != nil {
		t.Fatalf("foreground should remain uncapped: %v", err)
	}

	// Trigger 1st foreground 429 -> exponential backoff starts at 15m.
	if err := bm.TriggerForeground429(ctx, "http_429"); err != nil {
		t.Fatalf("TriggerForeground429 #1: %v", err)
	}
	if err := bm.CanSpend(ctx, BucketWork, 100); !errors.Is(err, ErrBucketPaused) {
		t.Fatalf("expected ErrBucketPaused on work bucket, got %v", err)
	}
	st1, _ := bm.Status(ctx, BucketWork)
	if st1.BackoffStep != 1 || st1.PausedUntil != now.Add(15*time.Minute).Unix() {
		t.Fatalf("expected step=1 and +15m pause, got %+v", st1)
	}

	// 2nd consecutive 429 -> doubles to 30m!
	if err := bm.TriggerForeground429(ctx, "http_429"); err != nil {
		t.Fatalf("TriggerForeground429 #2: %v", err)
	}
	st2, _ := bm.Status(ctx, BucketWork)
	if st2.BackoffStep != 2 || st2.PausedUntil != now.Add(30*time.Minute).Unix() {
		t.Fatalf("expected step=2 and +30m pause, got %+v", st2)
	}

	// Probe recovery lifts backoff immediately and resets step to 0.
	if err := bm.RecordProbeSuccess(ctx); err != nil {
		t.Fatalf("RecordProbeSuccess: %v", err)
	}
	if err := bm.Consume(ctx, BucketWork, 500); err != nil {
		t.Fatalf("expected work bucket resumed after probe recovery, got %v", err)
	}

	// Auth failure (401/403) must NOT enter 429 quota silence!
	if err := bm.RecordProviderFailure(ctx, FailureKindAuthInvalid, "invalid_api_key"); err != nil {
		t.Fatalf("RecordProviderFailure: %v", err)
	}
	stAuth, _ := bm.Status(ctx, BucketWork)
	if stAuth.LastFailureKind != FailureKindAuthInvalid || stAuth.PausedUntil != 0 {
		t.Fatalf("auth failure must not trigger quota pause: %+v", stAuth)
	}
}

func TestNoveltyGateAndModelSlotFallback(t *testing.T) {
	ng := NewNoveltyGate(2)
	if ng.Record("c1", false) {
		t.Fatal("1st no-delta should not sleep yet")
	}
	if !ng.Record("c1", false) {
		t.Fatal("2nd consecutive no-delta should sleep")
	}
	if ng.Record("c1", true) {
		t.Fatal("novelty resets streak")
	}
	if got := ResolveModelSlot("claude-sonnet", ""); got != "claude-sonnet" {
		t.Fatalf("fallback = %q, want claude-sonnet", got)
	}
	if got := ResolveModelSlot("claude-sonnet", "deepseek-flash"); got != "deepseek-flash" {
		t.Fatalf("light slot = %q, want deepseek-flash", got)
	}
}
