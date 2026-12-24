// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/work"
)

func TestWorkspaceWatcherExtractsOfficeDocxAndCalendarICSRoundTrip(t *testing.T) {
	// 1. Drop a real .docx file into a watched folder -> WorkspaceWatcher extracts real text snippet!
	watchDir := t.TempDir()
	docxPath := filepath.Join(watchDir, "contest-notice.docx")
	if err := work.WriteDOCXDeliverable(docxPath, "2027 机器人大赛红头文件", "华东赛区组委会", []work.DeliverableSection{
		{Heading: "报名截止", Body: "所有队伍需于 2027-06-10 前上传完整技术白皮书。"},
	}, nil); err != nil {
		t.Fatalf("WriteDOCXDeliverable: %v", err)
	}

	ww := NewWorkspaceWatcher([]string{watchDir})
	sigs, err := ww.Scan(time.Now())
	if err != nil {
		t.Fatalf("WorkspaceWatcher.Scan: %v", err)
	}
	if len(sigs) != 1 || !strings.Contains(sigs[0].Snippet, "机器人大赛红头文件") || !strings.Contains(sigs[0].Snippet, "技术白皮书") {
		t.Fatalf("expected clean extracted .docx snippet, got %+v", sigs)
	}

	// 2. WriteICSEvent -> ParseICS round-trip + S0 secret block + FindFreeSlots conflict computation.
	calDir := t.TempDir()
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	ev1 := CalendarEvent{
		Summary:     "架构评审会,核心模块",
		Description: "评审 10 年记忆与浏览器共驾",
		Location:    "Room 301",
		Start:       day.Add(10 * time.Hour),
		End:         day.Add(11*time.Hour + 30*time.Minute),
	}
	icsPath, err := WriteICSEvent(calDir, ev1)
	if err != nil {
		t.Fatalf("WriteICSEvent: %v", err)
	}
	raw, err := os.ReadFile(icsPath)
	if err != nil {
		t.Fatalf("read written ics: %v", err)
	}
	parsed := ParseICS(string(raw))
	if len(parsed) != 1 || parsed[0].Summary != ev1.Summary || parsed[0].Description != ev1.Description {
		t.Fatalf("ICS round-trip mismatch: got %+v", parsed)
	}

	// S0 secret in event description must be blocked.
	if _, err := WriteICSEvent(calDir, CalendarEvent{
		Summary:     "API Key Handover",
		Description: "sk-ant-api03-1234567890abcdefghijklmnop1234567890abcd",
		Start:       day.Add(14 * time.Hour),
	}); err != security.ErrS0Blocked {
		t.Fatalf("expected ErrS0Blocked on secret calendar event, got %v", err)
	}

	// FindFreeSlots between 09:00 and 18:00 with two meetings (10:00-11:30 and 14:00-15:00).
	ev2 := CalendarEvent{Summary: "客户同步", Start: day.Add(14 * time.Hour), End: day.Add(15 * time.Hour)}
	slots := FindFreeSlots(day, []CalendarEvent{ev1, ev2}, 9, 18, 45)
	if len(slots) != 3 {
		t.Fatalf("expected 3 free slots (09-10, 11:30-14, 15-18), got %+v", slots)
	}
	if slots[0].DurationMinutes != 60 || slots[1].DurationMinutes != 150 || slots[2].DurationMinutes != 180 {
		t.Fatalf("unexpected slot durations: %+v", slots)
	}
}
