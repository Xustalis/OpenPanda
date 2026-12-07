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

	// Trigger foreground 429 -> background buckets silenced for 24h.
	if err := bm.TriggerForeground429(ctx, "http_429"); err != nil {
		t.Fatalf("TriggerForeground429: %v", err)
	}
	if err := bm.CanSpend(ctx, BucketWork, 100); !errors.Is(err, ErrBucketPaused) {
		t.Fatalf("expected ErrBucketPaused on work bucket, got %v", err)
	}

	// After 25h, day rolls over and 429 silence expires.
	now = now.Add(25 * time.Hour)
	if err := bm.Consume(ctx, BucketWork, 500); err != nil {
		t.Fatalf("expected work bucket resumed after 25h, got %v", err)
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
