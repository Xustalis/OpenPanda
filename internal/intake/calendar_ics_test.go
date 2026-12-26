// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"testing"
	"time"
)

// A TZID-qualified DTSTART must be interpreted in that zone, not in UTC: the
// old parser ran every value through time.Parse, whose default zone is UTC,
// so a 09:00 New York event surfaced as 09:00 UTC (14:00 EST in December).
func TestParseICSTZID(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:tz-1\r\nSUMMARY:ny meeting\r\n" +
		"DTSTART;TZID=America/New_York:20260115T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICS(ics)
	if len(evts) != 1 {
		t.Fatalf("events = %d, want 1", len(evts))
	}
	want := time.Date(2026, 1, 15, 9, 0, 0, 0, ny)
	if !evts[0].Start.Equal(want) {
		t.Fatalf("start = %v, want %v (09:00 in America/New_York, not UTC)", evts[0].Start, want)
	}
}

// Floating DATE-TIME (no Z, no TZID) means the feed's local zone — here the
// process zone via the ParseICS default — never UTC.
func TestParseICSFloatingTime(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:fl-1\r\nSUMMARY:floating\r\n" +
		"DTSTART:20260115T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICS(ics)
	if len(evts) != 1 {
		t.Fatalf("events = %d, want 1", len(evts))
	}
	want := time.Date(2026, 1, 15, 9, 0, 0, 0, time.Local)
	if !evts[0].Start.Equal(want) {
		t.Fatalf("start = %v, want %v (floating time in the local zone)", evts[0].Start, want)
	}
}

// An explicit feed zone overrides the process zone for floating and all-day
// values: ParseICSInLocation exists so a CalDAV/ICS feed parsed on a UTC host
// can still be read in the calendar owner's zone.
func TestParseICSInLocationOverridesProcessZone(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:al-1\r\nSUMMARY:all day\r\n" +
		"DTSTART;VALUE=DATE:20260201\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICSInLocation(ics, shanghai)
	if len(evts) != 1 {
		t.Fatalf("events = %d, want 1", len(evts))
	}
	want := time.Date(2026, 2, 1, 0, 0, 0, 0, shanghai)
	if !evts[0].Start.Equal(want) {
		t.Fatalf("start = %v, want %v (Feb 1 midnight in Asia/Shanghai)", evts[0].Start, want)
	}
	// The same feed on a UTC-8 host used to place the all-day busy block on
	// Jan 31: FindFreeSlots must now see Feb 1 in the feed's zone.
	slots := FindFreeSlots(time.Date(2026, 2, 1, 0, 0, 0, 0, shanghai), evts, 9, 21, 30)
	if len(slots) != 0 {
		t.Fatalf("slots = %+v, want none — the all-day event must block Feb 1 in its own zone", slots)
	}
}

// UTC form keeps working and stays an exact instant.
func TestParseICSUTCForm(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:u-1\r\nSUMMARY:utc\r\n" +
		"DTSTART:20260115T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICS(ics)
	if len(evts) != 1 {
		t.Fatalf("events = %d, want 1", len(evts))
	}
	want := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	if !evts[0].Start.Equal(want) {
		t.Fatalf("start = %v, want %v", evts[0].Start, want)
	}
}

// An unresolvable TZID must not drop the property: the value falls back to
// the feed zone. A wrong-but-local instant beats losing the event.
func TestParseICSUnknownTZIDFallsBack(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x-1\r\nSUMMARY:odd tz\r\n" +
		"DTSTART;TZID=/mozilla.org/20070129_1/Europe/Nowhere:20260115T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICSInLocation(ics, time.UTC)
	if len(evts) != 1 {
		t.Fatalf("events = %d, want 1 — an unresolvable TZID must not discard the DTSTART", len(evts))
	}
	want := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	if !evts[0].Start.Equal(want) {
		t.Fatalf("start = %v, want %v (fallback zone)", evts[0].Start, want)
	}
}

// RFC 5545 §3.3.11 unescaping is a single left-to-right pass with \\
// collapsed first. The previous ReplaceAll order turned the escaped Windows
// path "C:\\new" into "C:<LF>ew" because its \n substring was consumed as a
// line break before \\ could protect it.
func TestUnescapeICSBackslashSequences(t *testing.T) {
	cases := []struct{ in, want string }{
		{`C:\\new`, `C:\new`},
		{`a\\nb`, "a\\nb"}, // literal backslash then letter n, no newline
		{`line1\nline2`, "line1\nline2"},
		{`a\,b\;c`, "a,b;c"},
		{`trailing\`, `trailing\`},
		{`plain`, `plain`},
	}
	for _, c := range cases {
		if got := unescapeICSText(c.in); got != c.want {
			t.Errorf("unescapeICSText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// escapeICSText then unescapeICSText must be an inverse for the characters
// the escaper actually escapes. Line endings are the documented exception:
// escapeICSText folds CRLF and LF to the same \n sequence, so a CRLF string
// round-trips to LF — RFC-normalized, not byte-identical.
func TestICSRoundTripInverse(t *testing.T) {
	texts := []string{
		`C:\new\folder`,
		"multi\nline\ntext",
		`comma, semicolon; backslash\`,
		`backslash-n literal: \n`,
		"plain",
	}
	for _, txt := range texts {
		rt := unescapeICSText(escapeICSText(txt))
		if rt != txt {
			t.Errorf("round-trip: %q -> %q -> %q", txt, escapeICSText(txt), rt)
		}
	}
	// CRLF normalizes to LF through the pair, never to a mangled mix.
	crlf := "multi\r\nline"
	if rt := unescapeICSText(escapeICSText(crlf)); rt != "multi\nline" {
		t.Errorf("CRLF round-trip = %q, want %q", rt, "multi\nline")
	}
}

// An all-day event (DATE-valued DTSTART, no DTEND) must block its whole day
// in FindFreeSlots, not just its first hour: RFC 5545 §3.6.1. The old parser
// additionally placed that midnight in UTC, which on a UTC-8 host put the
// busy block on the previous day entirely.
func TestFindFreeSlotsAllDayBlocks(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, shanghai)
	allDay := CalendarEvent{Summary: "trip", Start: time.Date(2026, 2, 1, 0, 0, 0, 0, shanghai), AllDay: true}
	if slots := FindFreeSlots(day, []CalendarEvent{allDay}, 9, 21, 30); len(slots) != 0 {
		t.Fatalf("slots = %+v, want none — an all-day event blocks the day", slots)
	}
	// A one-hour timed meeting still leaves the rest of the day free.
	meeting := CalendarEvent{Summary: "sync", Start: day.Add(10 * time.Hour), End: day.Add(11 * time.Hour)}
	slots := FindFreeSlots(day, []CalendarEvent{meeting}, 9, 21, 30)
	if len(slots) != 2 {
		t.Fatalf("slots = %+v, want 2 (09-10 and 11-21)", slots)
	}
}

// A DATE-valued DTSTART is recorded explicitly, from either the VALUE=DATE
// parameter or a bare eight-digit value — the parser is the only place that
// can tell, so FindFreeSlots no longer guesses from "starts at midnight".
func TestParseICSMarksAllDayExplicitly(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\n" +
		"BEGIN:VEVENT\r\nUID:d-1\r\nSUMMARY:param date\r\nDTSTART;VALUE=DATE:20260201\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:d-2\r\nSUMMARY:bare date\r\nDTSTART:20260201\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:d-3\r\nSUMMARY:timed\r\nDTSTART:20260201T000000\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	evts := ParseICSInLocation(ics, time.UTC)
	if len(evts) != 3 {
		t.Fatalf("events = %d, want 3", len(evts))
	}
	if !evts[0].AllDay || !evts[1].AllDay {
		t.Fatalf("DATE-valued DTSTARTs must be marked all-day: %+v %+v", evts[0], evts[1])
	}
	if evts[2].AllDay {
		t.Fatalf("a timed DTSTART at midnight is not all-day: %+v", evts[2])
	}
}

// The midnight heuristic used to turn a timed 00:00 event — or a 16:00 UTC
// event read in Asia/Shanghai, which lands on local midnight — into a 24-hour
// blocker.
func TestTimedMidnightEventIsNotAllDay(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Skipf("tz database unavailable: %v", err)
	}
	day := time.Date(2026, 2, 1, 0, 0, 0, 0, shanghai)
	// 2026-01-31T16:00Z is 2026-02-01T00:00 in Asia/Shanghai.
	crossZone := CalendarEvent{Summary: "call", Start: time.Date(2026, 1, 31, 16, 0, 0, 0, time.UTC)}
	// It occupies local 00:00-01:00, which is outside the 09:00-21:00 window,
	// so the whole window stays free. Under the old heuristic the day was
	// blocked outright and this returned no slots at all.
	slots := FindFreeSlots(day, []CalendarEvent{crossZone}, 9, 21, 30)
	if len(slots) != 1 || !slots[0].Start.Equal(day.Add(9*time.Hour)) || !slots[0].End.Equal(day.Add(21*time.Hour)) {
		t.Fatalf("slots = %+v, want the whole 09:00-21:00 window free — a timed event must block an hour, not the day", slots)
	}
	local := CalendarEvent{Summary: "local midnight", Start: day}
	if slots := FindFreeSlots(day, []CalendarEvent{local}, 9, 21, 30); len(slots) != 1 {
		t.Fatalf("slots = %+v, want the window free — a timed midnight event blocks one hour, not the day", slots)
	}
}

// ParseICSInLocation is exported, and time.ParseInLocation panics on a nil
// location.
func TestParseICSInLocationNilLocation(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:n-1\r\nSUMMARY:nil zone\r\n" +
		"DTSTART:20260115T090000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICSInLocation(ics, nil)
	if len(evts) != 1 {
		t.Fatalf("events = %d, want 1", len(evts))
	}
	want := time.Date(2026, 1, 15, 9, 0, 0, 0, time.Local)
	if !evts[0].Start.Equal(want) {
		t.Fatalf("start = %v, want %v (nil location falls back to the host zone)", evts[0].Start, want)
	}
}

// The parameter index used to be taken on the UPPERCASED key and applied to
// the original line. Uppercasing does not preserve byte length — "ȿ" (U+023F,
// two bytes) uppercases to "Ȿ" (U+2C7E, three) — so a malformed property name
// could push the slice past the end of the line and panic the parser on
// fetched feed content.
func TestParseICSOddPropertyNameDoesNotPanic(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:o-1\r\nSUMMARY:odd name\r\n" +
		"ȿȿȿȿȿ;A:20260115T090000\r\n" +
		"DTSTART:20260115T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	evts := ParseICSInLocation(ics, time.UTC)
	if len(evts) != 1 {
		t.Fatalf("events = %d, want 1", len(evts))
	}
	want := time.Date(2026, 1, 15, 9, 0, 0, 0, time.UTC)
	if !evts[0].Start.Equal(want) {
		t.Fatalf("start = %v, want %v — the following DTSTART must still parse", evts[0].Start, want)
	}
}

// A parsed all-day event must survive a BuildICS round trip as an all-day
// event, or the flag the parser preserves is lost on write.
func TestAllDayRoundTripsThroughBuildICS(t *testing.T) {
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:r-1\r\nSUMMARY:trip\r\n" +
		"DTSTART;VALUE=DATE:20260201\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	parsed := ParseICSInLocation(ics, time.UTC)
	if len(parsed) != 1 || !parsed[0].AllDay {
		t.Fatalf("parsed = %+v, want one all-day event", parsed)
	}
	again := ParseICSInLocation(BuildICS(parsed), time.UTC)
	if len(again) != 1 || !again[0].AllDay {
		t.Fatalf("round trip = %+v, want the event to stay all-day", again)
	}
	if !again[0].Start.Equal(parsed[0].Start) {
		t.Fatalf("round-trip start = %v, want %v", again[0].Start, parsed[0].Start)
	}
}
