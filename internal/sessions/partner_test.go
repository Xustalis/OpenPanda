// SPDX-License-Identifier: AGPL-3.0-or-later

package sessions

import (
	"context"
	"testing"
)

// TestEnsurePrimaryPartnerIsIdempotent: the pinned partner thread is the one
// thread the quiet-presence viewport protects, so exactly one may ever exist.
func TestEnsurePrimaryPartnerIsIdempotent(t *testing.T) {
	store := NewStore(t.TempDir())

	first, err := store.EnsurePrimaryPartner("阿白")
	if err != nil {
		t.Fatalf("EnsurePrimaryPartner: %v", err)
	}
	if first.Kind != SessionKindPrimaryPartner {
		t.Fatalf("kind = %q, want %q", first.Kind, SessionKindPrimaryPartner)
	}
	if first.Title != "阿白" {
		t.Fatalf("title = %q, want 阿白", first.Title)
	}

	second, err := store.EnsurePrimaryPartner("另一个名字")
	if err != nil {
		t.Fatalf("second EnsurePrimaryPartner: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("a second partner thread was created: %s vs %s", second.ID, first.ID)
	}

	list, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	partners := 0
	for _, s := range list {
		if s.Kind == SessionKindPrimaryPartner {
			partners++
		}
	}
	if partners != 1 {
		t.Fatalf("found %d partner threads, want 1", partners)
	}
	if list[0].ID != first.ID {
		t.Fatalf("partner thread is not first in the rail: %s", list[0].ID)
	}
}

// TestProactiveTurnDrivesUnreadCount: UnreadCount is what the quiet-presence
// viewport reads to decide between a blank viewport and a proactive arrival,
// so it must follow the transcript, not a separate write that can drift.
func TestProactiveTurnDrivesUnreadCount(t *testing.T) {
	ctx := context.Background()
	store := NewStore(t.TempDir())
	sess, err := store.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatalf("EnsurePrimaryPartner: %v", err)
	}
	if sess.UnreadCount != 0 {
		t.Fatalf("a fresh partner thread must start read, got %d", sess.UnreadCount)
	}

	if _, err := store.AppendProactiveTurn(sess.ID, Turn{Role: "assistant", Text: "周六 07:40 出发"}); err != nil {
		t.Fatalf("AppendProactiveTurn: %v", err)
	}
	if _, err := store.AppendProactiveTurns(sess.ID,
		Turn{Role: "assistant", Text: "带好球衣"},
		Turn{Role: "assistant", Text: "药在包里"},
	); err != nil {
		t.Fatalf("AppendProactiveTurns: %v", err)
	}

	got, err := store.Get(sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.UnreadCount != 3 {
		t.Fatalf("UnreadCount = %d, want 3", got.UnreadCount)
	}
	if got.InitiatedBy != "panda" {
		t.Fatalf("InitiatedBy = %q, want panda", got.InitiatedBy)
	}

	if err := store.MarkRead(ctx, sess.ID, ""); err != nil {
		t.Fatalf("MarkRead: %v", err)
	}
	got, err = store.Get(sess.ID)
	if err != nil {
		t.Fatalf("Get after MarkRead: %v", err)
	}
	if got.UnreadCount != 0 {
		t.Fatalf("UnreadCount = %d after MarkRead, want 0", got.UnreadCount)
	}
	if len(got.Turns) != 3 {
		t.Fatalf("MarkRead must not touch the transcript: %d turns", len(got.Turns))
	}

	// A plain reply must not resurrect an unread badge.
	if _, err := store.AppendTurn(sess.ID, Turn{Role: "user", Text: "知道了"}); err != nil {
		t.Fatalf("AppendTurn: %v", err)
	}
	got, err = store.Get(sess.ID)
	if err != nil {
		t.Fatalf("Get after reply: %v", err)
	}
	if got.UnreadCount != 0 {
		t.Fatalf("a user reply must not add unread, got %d", got.UnreadCount)
	}
}
