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
		if semi := strings.IndexByte(key, ';'); semi != -1 {
			key = key[:semi]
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
			if ts, ok := parseICSTime(val); ok {
				cur.Start = ts
			}
		case "DTEND":
			if ts, ok := parseICSTime(val); ok {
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

func parseICSTime(v string) (time.Time, bool) {
	layouts := []string{
		"20060102T150405Z",
		"20060102T150405",
		"20060102",
	}
	for _, layout := range layouts {
		if ts, err := time.Parse(layout, v); err == nil {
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
			ee = es.Add(time.Hour)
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
	s = strings.ReplaceAll(s, `\n`, "\n")
	s = strings.ReplaceAll(s, `\,`, ",")
	s = strings.ReplaceAll(s, `\;`, ";")
	s = strings.ReplaceAll(s, `\\`, `\`)
	return strings.TrimSpace(s)
}
