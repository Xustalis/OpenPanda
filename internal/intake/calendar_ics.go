// SPDX-License-Identifier: AGPL-3.0-or-later

package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// CalendarEvent is one parsed read-only VEVENT from an ICS / CalDAV feed.
type CalendarEvent struct {
	UID      string    `json:"uid"`
	Summary  string    `json:"summary"`
	Location string    `json:"location,omitempty"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end,omitempty"`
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
			cur.Summary = val
		case "LOCATION":
			cur.Location = val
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
