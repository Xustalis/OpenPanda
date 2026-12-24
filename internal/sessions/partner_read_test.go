// SPDX-License-Identifier: AGPL-3.0-or-later

package sessions

import (
	"testing"
)

func TestMarkKeysReadClearsUpToTheAcknowledgedTurnOnly(t *testing.T) {
	store := NewStore(t.TempDir())
	sess, err := store.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatalf("ensure partner: %v", err)
	}
	if _, err := store.AppendProactiveTurns(sess.ID,
		Turn{Role: "assistant", Text: "周六 07:40 出发", IdempotencyKey: "proactive:cal:a"},
		Turn{Role: "assistant", Text: "带好球衣", IdempotencyKey: "proactive:cal:b"},
		Turn{Role: "assistant", Text: "药在包里", IdempotencyKey: "proactive:cal:c"},
	); err != nil {
		t.Fatalf("append: %v", err)
	}

	if err := store.MarkKeysRead(sess.ID, []string{"proactive:cal:a", "proactive:cal:unknown"}); err != nil {
		t.Fatalf("mark keys read: %v", err)
	}
	got, err := store.Get(sess.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.UnreadCount != 2 || got.LastReadTurnID != "proactive:cal:a" || len(got.Turns) != 3 {
		t.Fatalf("a read of the first turn must leave the later two unread: unread=%d last=%q turns=%d", got.UnreadCount, got.LastReadTurnID, len(got.Turns))
	}

	if err := store.MarkKeysRead(sess.ID, []string{"proactive:cal:c"}); err != nil {
		t.Fatalf("mark keys read: %v", err)
	}
	if got, _ = store.Get(sess.ID); got.UnreadCount != 0 {
		t.Fatalf("a read of the newest turn must clear the badge, got %d", got.UnreadCount)
	}

	before := got.UpdatedAt
	if err := store.MarkKeysRead(sess.ID, []string{"proactive:cal:a"}); err != nil {
		t.Fatal(err)
	}
	if got, _ = store.Get(sess.ID); got.UnreadCount != 0 || got.LastReadTurnID != "proactive:cal:c" || !got.UpdatedAt.Equal(before) {
		t.Fatal("stale receipt moved read boundary")
	}
	// An unknown key changes nothing, and an empty list is a no-op.
	if err := store.MarkKeysRead(sess.ID, []string{"proactive:cal:zzz"}); err != nil {
		t.Fatalf("unknown key: %v", err)
	}
	if err := store.MarkKeysRead(sess.ID, nil); err != nil {
		t.Fatalf("empty keys: %v", err)
	}
	if got, _ = store.Get(sess.ID); got.UnreadCount != 0 || len(got.Turns) != 3 {
		t.Fatalf("unknown keys must not touch the thread: %+v", got)
	}
}

func TestMixedProactiveReplayCountsOnlyNewTurns(t *testing.T) {
	store := NewStore(t.TempDir())
	s, err := store.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatal(err)
	}
	a, b := Turn{Role: "assistant", IdempotencyKey: "proactive:cal:a"}, Turn{Role: "assistant", IdempotencyKey: "proactive:cal:b"}
	if _, err = store.AppendProactiveTurn(s.ID, a); err != nil {
		t.Fatal(err)
	}
	s, err = store.AppendProactiveTurns(s.ID, a, b, b)
	if err != nil || s.UnreadCount != 2 || len(s.Turns) != 2 {
		t.Fatalf("mixed replay: %+v %v", s, err)
	}
}
