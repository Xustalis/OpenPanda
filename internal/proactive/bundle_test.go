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

	// 4. Undo within 24h restores all entities cleanly and keeps hash chain valid.
	undoRec, err := bs.Undo(ctx, cancelRec.UndoID)
	if err != nil || undoRec.AffectedEvents != 3 {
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
