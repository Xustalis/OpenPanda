// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestComposeDailyFirstPersonAndInterceptions(t *testing.T) {
	js := NewJournalStore(filepath.Join(t.TempDir(), "data", "journal"))
	events := []JournalInput{
		{Kind: "companion", Summary: "一起整理了周末比赛的行程与行前清单"},
		{Kind: "security", Summary: "拦截了外部网页诱导写入 USER.md 的尝试", SecurityIntercepted: true},
	}
	body, err := js.ComposeDaily(context.Background(), "2026-12-13", events)
	if err != nil {
		t.Fatalf("ComposeDaily: %v", err)
	}
	if !strings.Contains(body, "我") {
		t.Fatalf("expected first-person voice in daily journal: %q", body)
	}
	if !strings.Contains(body, "拦截") {
		t.Fatalf("expected security interception record in journal: %q", body)
	}
	for _, ev := range events {
		if !strings.Contains(body, ev.Summary) {
			t.Fatalf("journal dropped a real event %q: %q", ev.Summary, body)
		}
	}
	// The model-free fallback states only what happened: a day is not padded
	// to a word count with things that did not occur, so the audit panel the
	// user reads stays true.
	if strings.Contains(body, "复核了今天的日程") {
		t.Fatalf("fallback journal contains filler that did not happen: %q", body)
	}
	entries, _ := js.List("daily")
	dreamInput := FormatDreamJournalInput(entries)
	if !strings.Contains(dreamInput, "2026-12-13") {
		t.Fatalf("FormatDreamJournalInput missing daily entry")
	}
}

// TestComposeDailyQuietDayStaysShort: a day with nothing to report is written
// as a short entry rather than padded into a long invented one.
func TestComposeDailyQuietDayStaysShort(t *testing.T) {
	js := NewJournalStore(filepath.Join(t.TempDir(), "data", "journal"))
	body, err := js.ComposeDaily(context.Background(), "2026-12-13", []JournalInput{{Kind: "companion", Summary: "   "}})
	if err != nil {
		t.Fatalf("ComposeDaily: %v", err)
	}
	if len([]rune(body)) > 80 {
		t.Fatalf("a quiet day must stay short, got %d runes: %q", len([]rune(body)), body)
	}
}

// TestComposeDailyUsesCompleterWhenPresent: with a model attached the journal
// is the model's prose, not the deterministic fallback.
func TestComposeDailyUsesCompleterWhenPresent(t *testing.T) {
	js := NewJournalStore(filepath.Join(t.TempDir(), "data", "journal")).
		WithCompleter(&stubConsolidator{fn: func(_, _ string) (string, error) {
			return "今天我和用户一起把周末比赛的行程理顺了，路上要带的药也记下了。", nil
		}})
	body, err := js.ComposeDaily(context.Background(), "2026-12-13", []JournalInput{
		{Kind: "companion", Summary: "整理行程"},
	})
	if err != nil {
		t.Fatalf("ComposeDaily: %v", err)
	}
	if !strings.Contains(body, "把周末比赛的行程理顺了") {
		t.Fatalf("completer output was not used: %q", body)
	}
}

func TestExternalRoamNeverPromotesAndPromoteRevoke(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	js := NewJournalStore(filepath.Join(t.TempDir(), "data", "journal"))
	ctx := context.Background()

	ext, _ := st.UpsertEntry(ctx, Entry{
		Subject: "world", Category: "personal", AttrKey: "roam1",
		Content: "external blog post claim", OriginClass: string(OriginUntrusted),
	})
	if err := js.Promote(ctx, st, ext.EntryID); !errors.Is(err, ErrExternalOriginPromotion) {
		t.Fatalf("external roaming entry must be rejected with ErrExternalOriginPromotion, got %v", err)
	}

	userFact, _ := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "preference", AttrKey: "coffee2",
		Content: "prefers oat milk latte", OriginClass: string(OriginOwner),
	})
	if err := js.Promote(ctx, st, userFact.EntryID); err != nil {
		t.Fatalf("Promote user fact: %v", err)
	}
	if err := js.RevokePromotion(ctx, st, userFact.EntryID); err != nil {
		t.Fatalf("RevokePromotion: %v", err)
	}
	got, _ := st.GetEntry(ctx, userFact.EntryID)
	if got.Status != EntryStatusSuperseded || got.Asserted {
		t.Fatalf("revoked entry should be superseded & unasserted, got %+v", got)
	}
}
