// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestCalendarUpsertAndList(t *testing.T) {
	db := testdb.Open(t)
	cs := NewCalendarStore(db)
	ctx := context.Background()
	base := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)

	for i := 0; i < 3; i++ {
		_, err := cs.Upsert(ctx, CalendarEvent{
			Title:       "Event",
			StartAt:     base.Add(time.Duration(i*2) * time.Hour),
			EndAt:       base.Add(time.Duration(i*2+1) * time.Hour),
			BundleID:    "bnd-1",
			OwnerPeerID: "node-a",
		})
		if err != nil {
			t.Fatalf("Upsert %d: %v", i, err)
		}
	}
	got, err := cs.ListRange(ctx, base, base.Add(8*time.Hour))
	if err != nil || len(got) != 3 {
		t.Fatalf("ListRange: len=%d err=%v", len(got), err)
	}
	if got[0].BundleID != "bnd-1" || got[0].OwnerPeerID != "node-a" {
		t.Fatalf("expected bundle_id and owner_peer_id preserved, got %+v", got[0])
	}
}

func TestConflictDetection(t *testing.T) {
	db := testdb.Open(t)
	cs := NewCalendarStore(db)
	ctx := context.Background()
	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	_, _ = cs.Upsert(ctx, CalendarEvent{Title: "Existing", StartAt: base, EndAt: base.Add(time.Hour)})
	conflicts, err := cs.DetectConflict(ctx, CalendarEvent{
		EventID: "new-1",
		Title:   "Overlap",
		StartAt: base.Add(30 * time.Minute),
		EndAt:   base.Add(90 * time.Minute),
	})
	if err != nil || len(conflicts) != 1 {
		t.Fatalf("expected 1 conflict, got %d (err=%v)", len(conflicts), err)
	}
}

func TestParseScheduleText(t *testing.T) {
	now := time.Date(2026, 12, 13, 7, 0, 0, 0, time.UTC)
	text := "- 09:00-10:30 团队周会\n- 14:00 自动整理调研报告\n- 19:00-20:00 跑步"
	events, err := ParseScheduleText(text, now)
	if err != nil {
		t.Fatalf("ParseScheduleText: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("want 3 events, got %d", len(events))
	}
	if events[1].Kind != CalendarKindAgentBlock {
		t.Fatalf("expected agent_block for 自动整理, got %q", events[1].Kind)
	}
}

func TestBundleRescheduleAndConflictAndCancelAndUndo(t *testing.T) {
	db := testdb.Open(t)
	cs := NewCalendarStore(db)
	bs := NewBundleStore(db)
	lt := memory.NewLongTermStore(db)
	ctx := context.Background()

	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	bs.now = func() time.Time { return now }

	evMain, _ := cs.Upsert(ctx, CalendarEvent{
		Title: "Saturday Match", StartAt: now.Add(2 * time.Hour), EndAt: now.Add(4 * time.Hour),
		BundleID: "bnd-match", NodeKind: NodeKindEvent, OwnerPeerID: "node-a",
	})
	evRem, _ := cs.Upsert(ctx, CalendarEvent{
		Title: "Leave Reminder", StartAt: now.Add(1 * time.Hour), EndAt: now.Add(90 * time.Minute),
		BundleID: "bnd-match", NodeKind: NodeKindReminder, OwnerPeerID: "node-a",
	})
	evArt, _ := cs.Upsert(ctx, CalendarEvent{
		Title: "Opponent Notes", StartAt: now, EndAt: now.Add(30 * time.Minute),
		BundleID: "bnd-match", NodeKind: NodeKindKnowledgeArtifact, OwnerPeerID: "node-a",
	})
	// Another unrelated event at +5h to test conflict detection.
	_, _ = cs.Upsert(ctx, CalendarEvent{
		Title: "Dentist", StartAt: now.Add(5 * time.Hour), EndAt: now.Add(6 * time.Hour),
		BundleID: "bnd-other", NodeKind: NodeKindEvent,
	})

	// 1. Conflict check on reschedule (+3h collides with Dentist at +5h..+6h).
	conflictRec, err := bs.Mutate(ctx, "bnd-match", BundleReschedule, map[string]any{"delta": 3 * time.Hour})
	if err != nil {
		t.Fatalf("Mutate conflict: %v", err)
	}
	if len(conflictRec.Conflicts) != 1 {
		t.Fatalf("expected 1 conflict on reschedule, got %d", len(conflictRec.Conflicts))
	}

	// 2. Clean reschedule (+24h shifts both main event and reminder relatively).
	resRec, err := bs.Mutate(ctx, "bnd-match", BundleReschedule, map[string]any{"delta": 24 * time.Hour})
	if err != nil || len(resRec.Conflicts) != 0 || resRec.AffectedEvents != 2 {
		t.Fatalf("clean reschedule failed: %+v err=%v", resRec, err)
	}
	shifted, _ := cs.ListByBundle(ctx, "bnd-match")
	for _, e := range shifted {
		if e.EventID == evMain.EventID && !e.StartAt.Equal(evMain.StartAt.Add(24*time.Hour)) {
			t.Fatalf("main event not shifted by +24h")
		}
		if e.EventID == evRem.EventID && !e.StartAt.Equal(evRem.StartAt.Add(24*time.Hour)) {
			t.Fatalf("reminder not shifted by +24h")
		}
	}

	// 3. Cancel preserves knowledge_artifact and cancels event/reminder.
	cancelRec, err := bs.Mutate(ctx, "bnd-match", BundleCancel, nil)
	if err != nil {
		t.Fatalf("Mutate cancel: %v", err)
	}
	if cancelRec.PreservedArtifacts != 1 || cancelRec.AffectedEvents != 2 {
		t.Fatalf("cancel receipt mismatch: %+v", cancelRec)
	}
	afterCancel, _ := cs.ListByBundle(ctx, "bnd-match")
	for _, e := range afterCancel {
		if e.EventID == evArt.EventID && e.Status != "active" {
			t.Fatalf("knowledge_artifact must stay active on cancel")
		}
		if e.EventID == evMain.EventID && e.Status != "cancelled" {
			t.Fatalf("main event must be cancelled")
		}
	}

	// 4. Undo touches only the two changed rows, never rewriting the artifact.
	undoRec, err := bs.Undo(ctx, cancelRec.UndoID)
	if err != nil || undoRec.AffectedEvents != 2 {
		t.Fatalf("Undo failed: %+v err=%v", undoRec, err)
	}
	if _, err := lt.VerifyChain(ctx); err != nil {
		t.Fatalf("VerifyChain failed after bundle undo: %v", err)
	}

	// 5. Undo after 24h expires.
	cancelRec2, _ := bs.Mutate(ctx, "bnd-match", BundleCancel, nil)
	bs.now = func() time.Time { return now.Add(25 * time.Hour) }
	if _, err := bs.Undo(ctx, cancelRec2.UndoID); !errors.Is(err, ErrBundleUndoExpired) {
		t.Fatalf("want ErrBundleUndoExpired after 25h, got %v", err)
	}
}

func TestBundleWatchAndDraftSurviveAtomicUndo(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	cs := NewCalendarStore(db)
	bs := NewBundleStore(db)
	st := memory.NewLongTermStore(db)
	now := time.Now().UTC().Truncate(time.Second)
	main, err := cs.Upsert(ctx, CalendarEvent{Title: "visit", BundleID: "outing", StartAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Upsert(ctx, CalendarEvent{Title: "draft", BundleID: "outing", StartAt: now.Add(3 * time.Hour), Kind: CalendarKindAgentBlock, PrepState: "done"}); err != nil {
		t.Fatal(err)
	}
	watch, err := st.UpsertEntry(ctx, memory.Entry{Content: "check again", Subject: "user", BundleID: "outing", Lifecycle: "ephemeral", RecheckAt: now.Unix() + 500})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertEntry(ctx, memory.Entry{Content: "useful result", Subject: "user", BundleID: "outing"}); err != nil {
		t.Fatal(err)
	}
	single, err := bs.Mutate(ctx, "outing", BundleReschedule, map[string]any{"delta": time.Hour, "event_id": main.EventID})
	if err != nil || single.AffectedEntries != 0 || single.AffectedEvents != 1 {
		t.Fatalf("single %+v %v", single, err)
	}
	moved, err := bs.Mutate(ctx, "outing", BundleReschedule, map[string]any{"delta": time.Hour})
	if err != nil || moved.AffectedEntries != 1 || moved.AffectedEvents != 1 {
		t.Fatalf("move %+v %v", moved, err)
	}
	check := func(at int64) {
		t.Helper()
		var got int64
		if err := db.QueryRow(`SELECT recheck_at FROM memory_entries WHERE entry_id=?`, watch.EntryID).Scan(&got); err != nil || got != at {
			t.Fatalf("watch at %d want %d: %v", got, at, err)
		}
	}
	check(watch.RecheckAt + 3600)
	if _, err := db.Exec(`CREATE TRIGGER reject_audit BEFORE INSERT ON memory_events BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Undo(ctx, moved.UndoID); err == nil {
		t.Fatal("undo succeeded without audit")
	}
	check(watch.RecheckAt + 3600)
	if _, err := db.Exec(`DROP TRIGGER reject_audit`); err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Undo(ctx, moved.UndoID); err != nil {
		t.Fatal(err)
	}
	check(watch.RecheckAt)
	rec, err := bs.Mutate(ctx, "outing", BundleCancel, nil)
	if err != nil || rec.PreservedArtifacts != 1 || rec.AffectedEntries != 1 {
		t.Fatalf("cancel %+v %v", rec, err)
	}
	if _, err := bs.Undo(ctx, rec.UndoID); err != nil {
		t.Fatal(err)
	}
	rows, err := cs.ListByBundle(ctx, "outing")
	if err != nil || len(rows) != 2 || rows[1].Revision != 1 || rows[1].PrepState != "done" {
		t.Fatalf("draft overwritten: %+v %v", rows, err)
	}
	if _, err := st.VerifyChain(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestBundleUndoKeepsWorkFinishedDuringUndoWindow(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	cs, bs := NewCalendarStore(db), NewBundleStore(db)
	start := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	for i, kind := range []string{CalendarKindHumanBlock, CalendarKindAgentBlock} {
		if _, err := cs.Upsert(ctx, CalendarEvent{BundleID: "plan", Title: kind, Kind: kind, StartAt: start.Add(time.Duration(i) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	moved, err := bs.Mutate(ctx, "plan", BundleReschedule, map[string]any{"delta": time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE calendar_events SET prep_state='done', prep_summary='draft' WHERE kind='agent_block'"); err != nil {
		t.Fatal(err)
	}
	rec, err := bs.Undo(ctx, moved.UndoID)
	if err != nil || rec.PreservedArtifacts != 1 || rec.AffectedEvents != 1 {
		t.Fatalf("unexpected undo %+v: %v", rec, err)
	}
	rows, err := cs.ListByBundle(ctx, "plan")
	if err != nil || len(rows) != 2 || !rows[0].StartAt.Equal(start) || rows[1].PrepState != "done" || rows[1].PrepSummary != "draft" {
		t.Fatalf("draft overwritten: %+v %v", rows, err)
	}
}

func TestBundleUndoPreservesConcurrentEventAndEntryEdits(t *testing.T) {
	db := testdb.Open(t)
	ctx := t.Context()
	cs, bs := NewCalendarStore(db), NewBundleStore(db)
	st := memory.NewLongTermStore(db)
	now := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	bs.now = func() time.Time { return now }
	start := now.Add(2 * time.Hour)

	first, err := cs.Upsert(ctx, CalendarEvent{BundleID: "concurrent", Title: "first", StartAt: start})
	if err != nil {
		t.Fatal(err)
	}
	second, err := cs.Upsert(ctx, CalendarEvent{BundleID: "concurrent", Title: "second", StartAt: start.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	watch, err := st.UpsertEntry(ctx, memory.Entry{
		Content: "watch", Subject: "user", BundleID: "concurrent", Lifecycle: "ephemeral", RecheckAt: now.Unix() + 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := bs.Mutate(ctx, "concurrent", BundleReschedule, map[string]any{"delta": time.Hour})
	if err != nil || moved.AffectedEvents != 2 || moved.AffectedEntries != 1 {
		t.Fatalf("move %+v: %v", moved, err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE calendar_events SET title='edited later', revision=revision+1, updated_at=updated_at+1 WHERE event_id=?`, first.EventID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE memory_entries SET content='finished later', updated_at=updated_at+1 WHERE entry_id=?`, watch.EntryID); err != nil {
		t.Fatal(err)
	}

	rec, err := bs.Undo(ctx, moved.UndoID)
	if err != nil || rec.AffectedEvents != 1 || rec.AffectedEntries != 0 || rec.PreservedArtifacts != 2 {
		t.Fatalf("undo %+v: %v", rec, err)
	}
	rows, err := cs.ListByBundle(ctx, "concurrent")
	if err != nil || len(rows) != 2 {
		t.Fatalf("events %+v: %v", rows, err)
	}
	byID := map[string]CalendarEvent{}
	for _, row := range rows {
		byID[row.EventID] = row
	}
	if got := byID[first.EventID]; got.Title != "edited later" || !got.StartAt.Equal(start.Add(time.Hour)) {
		t.Fatalf("later event edit was overwritten: %+v", got)
	}
	if got := byID[second.EventID]; got.Title != "second" || !got.StartAt.Equal(start.Add(time.Hour)) {
		t.Fatalf("unchanged event was not restored: %+v", got)
	}
	var content string
	var recheck int64
	if err := db.QueryRowContext(ctx, `SELECT content,recheck_at FROM memory_entries WHERE entry_id=?`, watch.EntryID).Scan(&content, &recheck); err != nil {
		t.Fatal(err)
	}
	if content != "finished later" || recheck != watch.RecheckAt+3600 {
		t.Fatalf("later entry work was overwritten: content=%q recheck=%d", content, recheck)
	}
}
