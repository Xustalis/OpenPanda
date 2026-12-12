// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"testing"
	"time"
)

// TestParseScheduleTextHonoursDayTokens: without day tokens "周六 07:40 出发"
// written on a Wednesday lands on Wednesday.
func TestParseScheduleTextHonoursDayTokens(t *testing.T) {
	// 2026-12-16 is a Wednesday.
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		line    string
		wantDay string
	}{
		{"07:40 晨跑", "2026-12-16"},
		{"今天 07:40 晨跑", "2026-12-16"},
		{"明天 07:40 晨跑", "2026-12-17"},
		{"后天 07:40 晨跑", "2026-12-18"},
		{"大后天 07:40 晨跑", "2026-12-19"},
		{"周六 07:40 出发", "2026-12-19"},
		{"星期日 07:40 出发", "2026-12-20"},
		{"3天后 07:40 出发", "2026-12-19"},
		{"12月25日 07:40 出发", "2026-12-25"},
		{"2027-01-02 07:40 出发", "2027-01-02"},
		// A month/day already gone by means next year's, not a past date.
		{"1月2日 07:40 出发", "2027-01-02"},
	}
	for _, tc := range cases {
		events, err := ParseScheduleText(tc.line, now)
		if err != nil {
			t.Fatalf("%q: %v", tc.line, err)
		}
		if len(events) != 1 {
			t.Fatalf("%q: got %d events", tc.line, len(events))
		}
		got := events[0].StartAt.Format("2006-01-02")
		if got != tc.wantDay {
			t.Fatalf("%q landed on %s, want %s", tc.line, got, tc.wantDay)
		}
		if events[0].StartAt.Hour() != 7 || events[0].StartAt.Minute() != 40 {
			t.Fatalf("%q lost its time: %s", tc.line, events[0].StartAt)
		}
	}
}

// TestParseScheduleTextDayTokenKeepsTitle: the day token must not leak into the
// event title, and a range still resolves on the token's day.
func TestParseScheduleTextDayTokenKeepsTitle(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	events, err := ParseScheduleText("周六 07:40-09:00 出发去比赛", now)
	if err != nil {
		t.Fatalf("ParseScheduleText: %v", err)
	}
	if events[0].Title != "出发去比赛" {
		t.Fatalf("title = %q, want 出发去比赛", events[0].Title)
	}
	if events[0].EndAt.Sub(events[0].StartAt) != 80*time.Minute {
		t.Fatalf("range lost: %s → %s", events[0].StartAt, events[0].EndAt)
	}
}
