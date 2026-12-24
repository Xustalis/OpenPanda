// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/cognition"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestDailyScheduleAndProactiveLoopGC(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)

	// 1. Daily dynamic schedule
	events := []intake.CalendarEvent{
		{UID: "e1", Summary: "团队站会", Start: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)},
	}
	rhythm := cognition.EnergyRhythm{PeakHours: []int{9, 10, 14, 15}, FatigueHours: []int{13, 22}}
	blocks := BuildDailySchedule(now, events, rhythm, []string{"v0.2.0 垂直切片"})
	if len(blocks) < 3 {
		t.Fatalf("expected calendar + deep_work + social_buffer blocks, got %+v", blocks)
	}

	// 2. Speculative card creation, NL correction, global pause, and 7-day TTL GC
	specRoot := t.TempDir()
	ls := NewLoopStore(db).WithSpeculativeRoot(specRoot)
	ls.now = func() time.Time { return now }

	draftDir := filepath.Join(specRoot, "speculative-draft")
	_ = os.MkdirAll(draftDir, 0o700)
	_ = os.WriteFile(filepath.Join(draftDir, "draft.md"), []byte("# Contest Prep"), 0o600)

	card, err := ls.CreateCard(ctx, ProactiveCard{
		Kind:         "speculative_draft",
		Title:        "已预制比赛红头文件准备目录",
		Summary:      "在隔离草稿区创建了报名表草稿与往届资料索引",
		ArtifactPath: draftDir,
		WhyJSON:      `{"trigger":"web_watch","evidence":"2026红头文件更新"}`,
	})
	if err != nil {
		t.Fatalf("CreateCard: %v", err)
	}
	pending, err := ls.ListPendingCards(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].CardID != card.CardID {
		t.Fatalf("ListPendingCards: %+v err=%v", pending, err)
	}

	// 1-line NL correction
	msg, err := ls.ApplyNLCorrection(ctx, "暂停主动提醒")
	if err != nil || msg == "" {
		t.Fatalf("ApplyNLCorrection: msg=%q err=%v", msg, err)
	}
	if paused, _ := ls.IsGlobalPaused(ctx); !paused {
		t.Fatal("expected global pause enabled")
	}

	// Advance 8 days -> GCExpired must expire card AND clean up draftDir.
	now = now.Add(8 * 24 * time.Hour)
	reaped, err := ls.GCExpired(ctx)
	if err != nil || reaped != 1 {
		t.Fatalf("GCExpired: reaped=%d err=%v", reaped, err)
	}
	if _, err := os.Stat(draftDir); !os.IsNotExist(err) {
		t.Fatalf("expected expired draftDir removed, stat err=%v", err)
	}
}
