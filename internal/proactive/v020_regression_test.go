// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestCuriositySeedArchivesOldest(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	now := time.Unix(1700000000, 0)
	cs := NewCuriosityStore(db)
	cs.now = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	if err := cs.Seed(ctx, []string{"oldest", "second", "third", "newest"}); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	active, err := cs.ListActive(ctx)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(active) != CuriosityMaxThreads {
		t.Fatalf("active len = %d, want %d", len(active), CuriosityMaxThreads)
	}
	for _, th := range active {
		if th.Topic == "oldest" {
			t.Fatalf("expected oldest topic to be archived, but it is still active: %+v", active)
		}
	}
	foundNewest := false
	for _, th := range active {
		if th.Topic == "newest" {
			foundNewest = true
		}
	}
	if !foundNewest {
		t.Fatalf("expected newest topic to remain active: %+v", active)
	}
}

func TestResolveCardIdempotentAndNotFound(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	loop := NewLoopStore(db)
	if err := loop.ResolveCard(ctx, "does-not-exist", "accepted"); !errors.Is(err, ErrCardNotFound) {
		t.Fatalf("want ErrCardNotFound, got %v", err)
	}
	card, err := loop.CreateCard(ctx, ProactiveCard{CardID: "c1", Kind: "collider", Title: "T", Summary: "S"})
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.ResolveCard(ctx, card.CardID, "accepted"); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if err := loop.ResolveCard(ctx, card.CardID, "dismissed"); !errors.Is(err, ErrCardAlreadyResolved) {
		t.Fatalf("second resolve: want ErrCardAlreadyResolved, got %v", err)
	}
}
