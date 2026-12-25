// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	// Embedded tz database: time.LoadLocation resolves through $GOROOT/lib/
	// time or the system zoneinfo, and a static binary on a bare host has
	// neither — TZID-qualified DTSTARTs would then always take the fallback
	// zone. ~450KB once, per RFC 5545 calendar correctness on such hosts.
	_ "time/tzdata"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// CalendarEvent is one parsed or generated RFC 5545 VEVENT from an ICS / CalDAV feed.
type CalendarEvent struct {
	UID         string    `json:"uid"`
	Summary     string    `json:"summary"`
	Description string    `json:"description,omitempty"`
	Location    string    `json:"location,omitempty"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end,omitempty"`
}

// TimeSlot represents one open, conflict-free calendar window on a given day.
type TimeSlot struct {
	Start           time.Time `json:"start"`
	End             time.Time `json:"end"`
	DurationMinutes int       `json:"duration_minutes"`
}

// ParseICS parses a standard RFC 5545 iCalendar (ICS) payload into CalendarEvents
// using pure Go stdlib with zero CGO or external dependencies.
func ParseICS(raw string) []CalendarEvent {
	return ParseICSInLocation(raw, time.Local)
}

// ParseICSInLocation is ParseICS with an explicit zone for the feed's local
// times: TZID-qualified and floating DATE-TIME values, and all-day DATEs, are
// interpreted there instead of UTC (RFC 5545 §3.3.4/§3.3.5). Callers that know
// the feed's zone pass it; the default is the host's local zone.
func ParseICSInLocation(raw string, loc *time.Location) []CalendarEvent {
	// Unfold RFC 5545 folded lines (CRLF/LF followed by space or tab).
	raw = strings.ReplaceAll(raw, "\r\n ", "")
	raw = strings.ReplaceAll(raw, "\r\n\t", "")
	raw = strings.ReplaceAll(raw, "\n ", "")
	raw = strings.ReplaceAll(raw, "\n\t", "")

	var events []CalendarEvent
	var cur *CalendarEvent
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		switch line {
		case "BEGIN:VEVENT":
			cur = &CalendarEvent{}
			continue
		case "END:VEVENT":
			if cur != nil && cur.Summary != "" {
				events = append(events, *cur)
			}
			cur = nil
			continue
		}
		if cur == nil {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.ToUpper(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		tzid := ""
		if semi := strings.IndexByte(key, ';'); semi != -1 {
			// RFC 5545 params are semicolon-separated KEY=VALUE pairs; the TZID
			// value may itself contain no colon unquoted, so the first-colon
			// split above already kept this intact for the common
			// DTSTART;TZID=Area/City form. Quoted param values containing a
			// colon are an edge this parser still does not split correctly —
			// the value before the colon then fails to parse and the property
			// is skipped, which is the pre-existing behavior for such lines.
			params := line[:colon][semi+1:]
			key = key[:semi]
			for _, p := range strings.Split(params, ";") {
				if kv := strings.SplitN(p, "=", 2); len(kv) == 2 && strings.EqualFold(strings.Trim(kv[0], `"`), "TZID") {
					tzid = strings.Trim(kv[1], `"`)
				}
			}
		}
		switch key {
		case "UID":
			cur.UID = val
		case "SUMMARY":
			cur.Summary = unescapeICSText(val)
		case "DESCRIPTION":
			cur.Description = unescapeICSText(val)
		case "LOCATION":
			cur.Location = unescapeICSText(val)
		case "DTSTART":
			if ts, ok := parseICSTimeIn(val, tzid, loc); ok {
				cur.Start = ts
			}
		case "DTEND":
			if ts, ok := parseICSTimeIn(val, tzid, loc); ok {
				cur.End = ts
			}
		}
	}
	return events
}

// CalendarEventsToSignals converts parsed ICS events into tainted Sensing signals.
func CalendarEventsToSignals(events []CalendarEvent, now time.Time) []SensorySignal {
	out := make([]SensorySignal, 0, len(events))
	for _, ev := range events {
		snippet := ev.Summary
		if ev.Location != "" {
			snippet += " @ " + ev.Location
		}
		sum := sha256.Sum256([]byte(ev.UID + "|" + ev.Summary + "|" + ev.Start.UTC().Format(time.RFC3339)))
		out = append(out, SensorySignal{
			ID:         "cal-" + hex.EncodeToString(sum[:8]),
			Source:     "calendar_ics",
			Title:      ev.Summary,
			Snippet:    snippet,
			DueAt:      ev.Start.Unix(),
			Hash:       hex.EncodeToString(sum[:]),
			Tainted:    true,
			ObservedAt: now,
		})
	}
	return out
}

// parseICSTimeIn parses one RFC 5545 §3.3.5 DATE-TIME (or §3.3.4 DATE) value.
// A trailing Z is UTC. Otherwise the time is interpreted in tz when the
// property carried a TZID the loader can resolve, and in loc (the feed's
// zone) for floating values and all-day DATEs — never in UTC, which shifted
// every downstream instant (DueAt, FindFreeSlots day placement) by the zone
// offset. An unresolvable TZID falls back to loc rather than failing the
// property: a wrong-but-local instant beats dropping the event.
func parseICSTimeIn(v, tzid string, loc *time.Location) (time.Time, bool) {
	zone := loc
	if tzid != "" {
		if z, err := time.LoadLocation(tzid); err == nil {
			zone = z
		}
	}
	if ts, err := time.Parse("20060102T150405Z", v); err == nil {
		return ts.UTC(), true
	}
	for _, layout := range []string{"20060102T150405", "20060102"} {
		if ts, err := time.ParseInLocation(layout, v, zone); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

// BuildICS renders one or more CalendarEvents into a standards-compliant RFC 5545
// iCalendar (.ics) file readable by Apple Calendar, Google Calendar, Outlook, and OpenPanda.
func BuildICS(events []CalendarEvent) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\n")
	b.WriteString("VERSION:2.0\r\n")
	b.WriteString("PRODID:-//OpenPanda//Personal Cognitive Engine v0.2.0//EN\r\n")
	b.WriteString("CALSCALE:GREGORIAN\r\n")
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for _, ev := range events {
		if strings.TrimSpace(ev.Summary) == "" || ev.Start.IsZero() {
			continue
		}
		uid := strings.TrimSpace(ev.UID)
		if uid == "" {
			sum := sha256.Sum256([]byte(ev.Summary + "|" + ev.Start.UTC().Format(time.RFC3339)))
			uid = "openpanda-" + hex.EncodeToString(sum[:8]) + "@local"
		}
		end := ev.End
		if end.IsZero() || !end.After(ev.Start) {
			end = ev.Start.Add(time.Hour)
		}
		b.WriteString("BEGIN:VEVENT\r\n")
		fmt.Fprintf(&b, "UID:%s\r\n", escapeICSText(uid))
		fmt.Fprintf(&b, "DTSTAMP:%s\r\n", stamp)
		fmt.Fprintf(&b, "DTSTART:%s\r\n", ev.Start.UTC().Format("20060102T150405Z"))
		fmt.Fprintf(&b, "DTEND:%s\r\n", end.UTC().Format("20060102T150405Z"))
		fmt.Fprintf(&b, "SUMMARY:%s\r\n", escapeICSText(ev.Summary))
		if strings.TrimSpace(ev.Location) != "" {
			fmt.Fprintf(&b, "LOCATION:%s\r\n", escapeICSText(ev.Location))
		}
		if strings.TrimSpace(ev.Description) != "" {
			fmt.Fprintf(&b, "DESCRIPTION:%s\r\n", escapeICSText(ev.Description))
		}
		b.WriteString("END:VEVENT\r\n")
	}
	b.WriteString("END:VCALENDAR\r\n")
	return b.String()
}

// WriteICSEvent writes a new RFC 5545 .ics calendar event into calendarDir so
// OpenPanda's daily schedule and external calendar apps pick it up immediately.
// Hard-blocks S0 secret material.
func WriteICSEvent(calendarDir string, ev CalendarEvent) (string, error) {
	if strings.TrimSpace(calendarDir) == "" {
		return "", fmt.Errorf("intake/ics: calendar directory is required")
	}
	if strings.TrimSpace(ev.Summary) == "" || ev.Start.IsZero() {
		return "", fmt.Errorf("intake/ics: event summary and start time are required")
	}
	if security.ClassifySensitivity(ev.Summary+" "+ev.Description+" "+ev.Location) == security.SensitivityS0 {
		return "", security.ErrS0Blocked
	}
	if err := os.MkdirAll(calendarDir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(ev.Summary + "|" + ev.Start.UTC().Format(time.RFC3339)))
	filename := fmt.Sprintf("%s-%s.ics", ev.Start.UTC().Format("20060102-1504"), hex.EncodeToString(sum[:4]))
	path := filepath.Join(calendarDir, filename)
	if err := os.WriteFile(path, []byte(BuildICS([]CalendarEvent{ev})), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// FindFreeSlots computes all open conflict-free windows on day within
// [startHour, endHour) that are at least minMinutes long.
func FindFreeSlots(day time.Time, events []CalendarEvent, startHour, endHour, minMinutes int) []TimeSlot {
	if startHour < 0 || startHour >= 24 {
		startHour = 9
	}
	if endHour <= startHour || endHour > 24 {
		endHour = 21
	}
	if minMinutes <= 0 {
		minMinutes = 30
	}
	loc := day.Location()
	winStart := time.Date(day.Year(), day.Month(), day.Day(), startHour, 0, 0, 0, loc)
	winEnd := time.Date(day.Year(), day.Month(), day.Day(), endHour, 0, 0, 0, loc)

	type interval struct{ s, e time.Time }
	var busy []interval
	for _, ev := range events {
		if ev.Start.IsZero() {
			continue
		}
		es := ev.Start.In(loc)
		ee := ev.End.In(loc)
		if ev.End.IsZero() || !ee.After(es) {
			// RFC 5545 §3.6.1: a DATE-valued DTSTART (all-day) has no DTEND
			// and occupies the whole day — midnight at the window's zone marks
			// that. Everything else defaults to one hour of busy time.
			allDay := es.Hour() == 0 && es.Minute() == 0 && ev.End.IsZero()
			if allDay {
				ee = time.Date(es.Year(), es.Month(), es.Day(), 24, 0, 0, 0, loc)
			} else {
				ee = es.Add(time.Hour)
			}
		}
		if !ee.After(winStart) || !es.Before(winEnd) {
			continue
		}
		if es.Before(winStart) {
			es = winStart
		}
		if ee.After(winEnd) {
			ee = winEnd
		}
		busy = append(busy, interval{s: es, e: ee})
	}
	sort.Slice(busy, func(i, j int) bool { return busy[i].s.Before(busy[j].s) })

	// Merge overlapping or touching busy intervals.
	var merged []interval
	for _, b := range busy {
		if len(merged) == 0 || b.s.After(merged[len(merged)-1].e) {
			merged = append(merged, b)
		} else if b.e.After(merged[len(merged)-1].e) {
			merged[len(merged)-1].e = b.e
		}
	}

	minDur := time.Duration(minMinutes) * time.Minute
	var slots []TimeSlot
	cursor := winStart
	for _, b := range merged {
		if b.s.Sub(cursor) >= minDur {
			slots = append(slots, TimeSlot{
				Start:           cursor,
				End:             b.s,
				DurationMinutes: int(b.s.Sub(cursor) / time.Minute),
			})
		}
		if b.e.After(cursor) {
			cursor = b.e
		}
	}
	if winEnd.Sub(cursor) >= minDur {
		slots = append(slots, TimeSlot{
			Start:           cursor,
			End:             winEnd,
			DurationMinutes: int(winEnd.Sub(cursor) / time.Minute),
		})
	}
	return slots
}

func escapeICSText(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\r\n", `\n`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, ",", `\,`)
	s = strings.ReplaceAll(s, ";", `\;`)
	return strings.TrimSpace(s)
}

func unescapeICSText(s string) string {
	// RFC 5545 §3.3.11 is a single left-to-right pass: \\ collapses first,
	// then \n \, \;. The previous order (\n before \\) corrupted any text
	// containing a literal backslash before n/,/; — "C:\\new" (an escaped
	// Windows path) became "C:<LF>ew" because its \n substring was consumed
	// as a line break before the \\ collapse could protect it, and the
	// escape/unescape pair was no longer an inverse.
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '\\':
			b.WriteByte('\\')
			i++
		case 'n', 'N':
			b.WriteByte('\n')
			i++
		case ',':
			b.WriteByte(',')
			i++
		case ';':
			b.WriteByte(';')
			i++
		default:
			b.WriteByte('\\')
		}
	}
	return strings.TrimSpace(b.String())
}
