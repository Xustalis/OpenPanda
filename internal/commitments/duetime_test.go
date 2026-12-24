// SPDX-License-Identifier: AGPL-3.0-or-later

package commitments

import (
	"testing"
	"time"
)

// 2026-12-22 is a Tuesday. Every case is anchored at that moment so the
// weekday math is deterministic.
var dueNow = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

func at(y int, m time.Month, d, hh, mm int) int64 {
	return time.Date(y, m, d, hh, mm, 0, 0, dueNow.Location()).Unix()
}

func TestParseDueRelativeDeadlines(t *testing.T) {
	cases := []struct {
		name string
		text string
		want int64
	}{
		{"tomorrow date", "我答应明天把周报发给张教授", at(2026, 12, 23, 0, 0)},
		{"tomorrow afternoon clock", "我答应明天下午三点前把周报发给张教授", at(2026, 12, 23, 15, 0)},
		{"bare weekday from Tuesday", "我答应周五前把周报发给张教授", at(2026, 12, 25, 0, 0)},
		{"this week weekday", "我答应本周五前把周报发给张教授", at(2026, 12, 25, 0, 0)},
		{"next week weekday", "我答应下周三前把周报发给张教授", at(2026, 12, 30, 0, 0)},
		{"week after next", "我答应下下周一前把周报发给张教授", at(2027, 1, 4, 0, 0)},
		{"weekend", "我答应周末前把材料发给老师", at(2026, 12, 26, 0, 0)},
		{"this weekend", "我答应这周末前把材料发给老师", at(2026, 12, 26, 0, 0)},
		{"next weekend", "我答应下周末前把材料发给老师", at(2027, 1, 2, 0, 0)},
		{"end of month", "月底前把报告发给老师", at(2026, 12, 31, 0, 0)},
		{"days within", "我答应三天内把预算表发给 Bob", at(2026, 12, 25, 0, 0)},
		{"english weekday", "I will send the report by Friday", at(2026, 12, 25, 0, 0)},
		{"english next weekday", "I will send the report by next Monday", at(2026, 12, 28, 0, 0)},
		{"tomorrow evening with clock", "我答应明晚八点半前回复张老师", at(2026, 12, 23, 20, 30)},
		{"tomorrow evening default", "我答应明晚回复张老师", at(2026, 12, 23, 20, 0)},
		{"colon clock with period", "我答应今天下午2:30前把周报发给张教授", at(2026, 12, 22, 14, 30)},
		{"monday from Tuesday", "我答应周一前回复确认", at(2026, 12, 28, 0, 0)},
		{"thursday from Tuesday", "我答应周四前回复确认", at(2026, 12, 24, 0, 0)},
		{"cn clock with minutes", "我答应明天三点四十五分前发给张教授", at(2026, 12, 23, 3, 45)},
		{"bare one dian is not a clock", "我有一点忙，我答应明天把周报发给张教授", at(2026, 12, 23, 0, 0)},
		{"eod gets end of day clock", "I will send the deck by eod", at(2026, 12, 22, 23, 59)},
		{"end of day gets end of day clock", "I will send the deck by end of day", at(2026, 12, 22, 23, 59)},
		{"eow resolves to Friday", "I will send the deck by eow", at(2026, 12, 25, 0, 0)},
		{"homeowner does not match eow", "I will call the homeowner about the lease", 0},
		{"deodorant does not match eod", "I will buy deodorant after work", 0},
		{"no deadline", "我答应把周报发给张教授", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseDue(tc.text, dueNow); got != tc.want {
				t.Fatalf("parseDue(%q) = %d (%s), want %d (%s)", tc.text, got,
					time.Unix(got, 0).UTC().Format("2006-01-02 15:04"),
					tc.want, time.Unix(tc.want, 0).UTC().Format("2006-01-02 15:04"))
			}
		})
	}
}

func TestExtractCommitmentWeekdaySetsDeadline(t *testing.T) {
	got := ExtractCommitments("请你在周五前回信确认。", ExtractOptions{Now: dueNow})
	if len(got) != 1 {
		t.Fatalf("extracted %d commitments, want 1: %+v", len(got), got)
	}
	if got[0].DueAt != at(2026, 12, 25, 0, 0) {
		t.Fatalf("weekday deadline = %s, want 2026-12-25", time.Unix(got[0].DueAt, 0).UTC().Format("2006-01-02 15:04"))
	}
}
