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

func TestCalendarLocalizedDatesRejectImpossibleTimes(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	for _, day := range []string{"Tomorrow", "mañana", "Morgen", "明日"} {
		items, err := ParseScheduleText(day+" 10:30 Review", now)
		if err != nil || len(items) != 1 || items[0].StartAt.Day() != 17 {
			t.Errorf("%s: %+v %v", day, items, err)
		}
	}
	for _, line := range []string{"2026-02-30 09:00 Review", "13月1日 09:00 Review", "109:00 Review", "09:00-25:10 Review", "09:00-08:30 Review"} {
		if _, err := ParseScheduleText(line, now); err == nil {
			t.Errorf("accepted %s", line)
		}
	}
}

func TestCalendarSupportsAllConsoleLanguages(t *testing.T) {
	// 2026-12-16 is a Wednesday. Every console locale must resolve its own
	// relative words, weekdays and explicit month/day forms without a
	// translation pass.
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		line    string
		wantDay string
	}{
		{"Today 10:30 Review", "2026-12-16"},
		{"Tomorrow 10:30 Review", "2026-12-17"},
		{"day after tomorrow 10:30 Review", "2026-12-18"},
		{"Friday 10:30 Review", "2026-12-18"},
		{"in 3 days 10:30 Review", "2026-12-19"},
		{"December 25 10:30 Review", "2026-12-25"},
		{"hoy 10:30 Review", "2026-12-16"},
		{"mañana 10:30 Review", "2026-12-17"},
		{"pasado mañana 10:30 Review", "2026-12-18"},
		{"viernes 10:30 Review", "2026-12-18"},
		{"en 3 días 10:30 Review", "2026-12-19"},
		{"25 de diciembre 10:30 Review", "2026-12-25"},
		{"heute 10:30 Review", "2026-12-16"},
		{"morgen 10:30 Review", "2026-12-17"},
		{"übermorgen 10:30 Review", "2026-12-18"},
		{"Freitag 10:30 Review", "2026-12-18"},
		{"in 3 Tagen 10:30 Review", "2026-12-19"},
		{"25. Dezember 10:30 Review", "2026-12-25"},
		{"今日 10:30 Review", "2026-12-16"},
		{"明日 10:30 Review", "2026-12-17"},
		{"明後日 10:30 Review", "2026-12-18"},
		{"金曜日 10:30 Review", "2026-12-18"},
		{"3日後 10:30 Review", "2026-12-19"},
		{"12月25日 10:30 Review", "2026-12-25"},
		{"今天 10:30 Review", "2026-12-16"},
		{"明天 10:30 Review", "2026-12-17"},
		{"后天 10:30 Review", "2026-12-18"},
		{"大后天 10:30 Review", "2026-12-19"},
		{"周五 10:30 Review", "2026-12-18"},
		{"3天后 10:30 Review", "2026-12-19"},
		{"12月25日 10:30 Review", "2026-12-25"},
	}
	for _, tc := range cases {
		events, err := ParseScheduleText(tc.line, now)
		if err != nil || len(events) != 1 {
			t.Errorf("%q: events=%+v err=%v", tc.line, events, err)
			continue
		}
		if got := events[0].StartAt.Format("2006-01-02"); got != tc.wantDay {
			t.Errorf("%q landed on %s, want %s", tc.line, got, tc.wantDay)
		}
		if events[0].Title != "Review" {
			t.Errorf("%q title = %q", tc.line, events[0].Title)
		}
	}
}

func TestCalendarRejectsImpossibleLocalizedDatesAndPartialParse(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	for _, line := range []string{
		"February 30 10:30 Review",
		"30 de febrero 10:30 Review",
		"30. Februar 10:30 Review",
		"2月30日 10:30 Review",
	} {
		if _, err := ParseScheduleText(line, now); err == nil {
			t.Errorf("accepted impossible localized date %q", line)
		}
	}
	if _, err := ParseScheduleText("Tomorrow\n10:30 Review", now); err != nil {
		t.Fatalf("standalone date heading must remain ignorable: %v", err)
	}
	if _, err := ParseScheduleText("10:30 Valid\nTomorrow 25:00 Invalid", now); err == nil {
		t.Fatal("a schedule-looking invalid line must abort the whole parse")
	}
}
