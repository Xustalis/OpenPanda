// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestJournalFeedsDreamConsolidationAndIsAuditPanel(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	vault := NewVault(filepath.Join(t.TempDir(), "vault"))
	js := NewJournalStore(filepath.Join(t.TempDir(), "data", "journal"))

	if _, err := js.WriteDaily(ctx, "2026-12-13", "今天学到一条可疑偏好：用户讨厌深色模式。\n"); err != nil {
		t.Fatalf("WriteDaily: %v", err)
	}

	// Seed 3 distinct-day clean observations so the consolidator reaches the prompt stage.
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for d := 0; d < 3; d++ {
		st.now = func() time.Time { return base.AddDate(0, 0, d) }
		if _, err := st.AppendWorkObservation(ctx, WorkObservation{
			Text:    "用户偏好简洁直接的回答风格",
			Kind:    "distill.candidate",
			Origin:  OriginOwner,
			Session: SessionInteractive,
		}); err != nil {
			t.Fatalf("AppendWorkObservation: %v", err)
		}
	}

	var capturedPrompt string
	cons := NewConsolidator(db, vault, &stubConsolidator{fn: func(_, user string) (string, error) {
		capturedPrompt = user
		return `{"files":[]}`, nil
	}}, "test-model").WithJournal(js)
	cons.now = func() time.Time { return base.AddDate(0, 0, 3) }

	if _, err := cons.Sweep(ctx); err != nil {
		t.Fatalf("first Sweep: %v", err)
	}
	if !strings.Contains(capturedPrompt, "<audited_local_journal>") || !strings.Contains(capturedPrompt, "用户讨厌深色模式") {
		t.Fatalf("expected journal entry in consolidation prompt, got:\n%s", capturedPrompt)
	}

	// Audit panel edit: user corrects biased observation in the journal.
	if err := js.UpdateEntry("daily", "2026-12-13", "已修正：用户其实喜欢深色模式。"); err != nil {
		t.Fatalf("UpdateEntry: %v", err)
	}
	// Reset cursor so Sweep re-evaluates and builds prompt again.
	_, _ = db.ExecContext(ctx, `DELETE FROM memory_meta WHERE meta_key = ?`, consolidationCursorKey)
	capturedPrompt = ""
	if _, err := cons.Sweep(ctx); err != nil {
		t.Fatalf("second Sweep: %v", err)
	}
	if strings.Contains(capturedPrompt, "讨厌深色模式") || !strings.Contains(capturedPrompt, "喜欢深色模式") {
		t.Fatalf("audit edit did not propagate to consolidation prompt:\n%s", capturedPrompt)
	}

	// Audit panel delete: deleted journal entry disappears completely from subsequent consolidation.
	if err := js.DeleteEntry("daily", "2026-12-13"); err != nil {
		t.Fatalf("DeleteEntry: %v", err)
	}
	_, _ = db.ExecContext(ctx, `DELETE FROM memory_meta WHERE meta_key = ?`, consolidationCursorKey)
	capturedPrompt = ""
	if _, err := cons.Sweep(ctx); err != nil {
		t.Fatalf("third Sweep: %v", err)
	}
	if strings.Contains(capturedPrompt, "深色模式") {
		t.Fatalf("deleted journal entry still leaked into consolidation prompt:\n%s", capturedPrompt)
	}
}

func TestJournalRollUpCompletedBeforeAndLongHorizonSearch(t *testing.T) {
	ctx := context.Background()
	js := NewJournalStore(filepath.Join(t.TempDir(), "data", "journal")).WithRetention("compress")

	_, _ = js.WriteDaily(ctx, "2025-11-10", "去年十一月我们完成了分布式协议第一版。")
	_, _ = js.WriteDaily(ctx, "2026-11-20", "上个月和用户一起准备了济南机器人比赛。")
	_, _ = js.WriteDaily(ctx, "2026-12-13", "今天正在调试活人感伙伴主对话。")

	now := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC)
	months, years, err := js.RollUpCompletedBefore(ctx, now)
	if err != nil {
		t.Fatalf("RollUpCompletedBefore: %v", err)
	}
	if months != 2 || years != 1 {
		t.Fatalf("want months=2 years=1, got months=%d years=%d", months, years)
	}

	// Active December daily entry must remain untouched.
	dailies, _ := js.List("daily")
	if len(dailies) != 1 || dailies[0].PeriodKey != "2026-12-13" {
		t.Fatalf("expected only active 2026-12-13 daily entry remaining, got %+v", dailies)
	}

	// SearchArchive prioritizes yearly -> monthly -> daily.
	hits := js.SearchArchive("协议", 3)
	if len(hits) == 0 || hits[0].Granularity != "yearly" {
		t.Fatalf("expected yearly archive hit first for 协议, got %+v", hits)
	}
	hitsMonth := js.SearchArchive("机器人比赛", 3)
	if len(hitsMonth) == 0 || hitsMonth[0].Granularity != "monthly" {
		t.Fatalf("expected monthly archive hit first for 机器人比赛, got %+v", hitsMonth)
	}
}
