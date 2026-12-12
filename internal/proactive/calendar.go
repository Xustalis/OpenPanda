// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	CalendarKindHumanBlock = "human_block"
	CalendarKindAgentBlock = "agent_block"

	NodeKindEvent             = "event"
	NodeKindReminder          = "reminder"
	NodeKindPrepTask          = "prep_task"
	NodeKindEphemeralWatch    = "ephemeral_watch"
	NodeKindKnowledgeArtifact = "knowledge_artifact"
)

// CalendarEvent is one scheduled block bound to a causal bundle_id and an
// owner_peer_id for cross-device delivery deduplication.
type CalendarEvent struct {
	EventID     string    `json:"event_id"`
	Title       string    `json:"title"`
	StartAt     time.Time `json:"start_at"`
	EndAt       time.Time `json:"end_at"`
	Kind        string    `json:"kind"`      // human_block | agent_block
	BundleID    string    `json:"bundle_id"` // causal bundle identifier
	NodeKind    string    `json:"node_kind"` // event | reminder | prep_task | ephemeral_watch | knowledge_artifact
	OwnerPeerID string    `json:"owner_peer_id"`
	Status      string    `json:"status"`     // active | cancelled | completed
	PrepState   string    `json:"prep_state"` // pending | running | done
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// CalendarStore manages calendar_events in SQLite.
type CalendarStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewCalendarStore(db *sql.DB) *CalendarStore {
	return &CalendarStore{db: db, now: time.Now}
}

// Upsert inserts or updates a calendar event.
func (c *CalendarStore) Upsert(ctx context.Context, e CalendarEvent) (CalendarEvent, error) {
	if strings.TrimSpace(e.Title) == "" {
		return CalendarEvent{}, errors.New("proactive/calendar: title must not be empty")
	}
	if e.StartAt.IsZero() {
		return CalendarEvent{}, errors.New("proactive/calendar: start_at must not be zero")
	}
	if e.EndAt.IsZero() || e.EndAt.Before(e.StartAt) {
		e.EndAt = e.StartAt.Add(time.Hour)
	}
	if e.EventID == "" {
		e.EventID = "cal-" + uuid.NewString()
	}
	if e.Kind == "" {
		e.Kind = CalendarKindHumanBlock
	}
	if e.NodeKind == "" {
		e.NodeKind = NodeKindEvent
	}
	if e.Status == "" {
		e.Status = "active"
	}
	if e.PrepState == "" {
		e.PrepState = "pending"
	}
	now := c.now().UTC()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = now
	}
	e.UpdatedAt = now

	_, err := c.db.ExecContext(ctx,
		`INSERT INTO calendar_events(event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(event_id) DO UPDATE SET
		   title=excluded.title, start_at=excluded.start_at, end_at=excluded.end_at,
		   kind=excluded.kind, bundle_id=excluded.bundle_id, node_kind=excluded.node_kind,
		   owner_peer_id=excluded.owner_peer_id, status=excluded.status, prep_state=excluded.prep_state,
		   updated_at=excluded.updated_at`,
		e.EventID, e.Title, e.StartAt.UTC().Unix(), e.EndAt.UTC().Unix(),
		e.Kind, e.BundleID, e.NodeKind, e.OwnerPeerID, e.Status, e.PrepState,
		e.CreatedAt.UTC().Unix(), e.UpdatedAt.UTC().Unix(),
	)
	return e, err
}

// ListRange returns active calendar events overlapping [from, to], ordered by start_at.
func (c *CalendarStore) ListRange(ctx context.Context, from, to time.Time) ([]CalendarEvent, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
		 FROM calendar_events
		 WHERE status = 'active' AND end_at >= ? AND start_at <= ?
		 ORDER BY start_at ASC`,
		from.UTC().Unix(), to.UTC().Unix(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCalendarEvents(rows)
}

// ListByBundle returns all calendar events belonging to bundleID (any status).
func (c *CalendarStore) ListByBundle(ctx context.Context, bundleID string) ([]CalendarEvent, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
		 FROM calendar_events
		 WHERE bundle_id = ?
		 ORDER BY start_at ASC`,
		strings.TrimSpace(bundleID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCalendarEvents(rows)
}

// DetectConflict checks pure SQL time-interval overlap against active events
// (excluding e.EventID itself and non-blocking artifacts).
func (c *CalendarStore) DetectConflict(ctx context.Context, e CalendarEvent) ([]CalendarEvent, error) {
	end := e.EndAt
	if end.IsZero() || !end.After(e.StartAt) {
		end = e.StartAt.Add(time.Hour)
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
		 FROM calendar_events
		 WHERE status = 'active' AND node_kind = 'event' AND event_id != ?
		   AND start_at < ? AND end_at > ?
		 ORDER BY start_at ASC`,
		e.EventID, end.UTC().Unix(), e.StartAt.UTC().Unix(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCalendarEvents(rows)
}

func scanCalendarEvents(rows *sql.Rows) ([]CalendarEvent, error) {
	var out []CalendarEvent
	for rows.Next() {
		var e CalendarEvent
		var startUnix, endUnix, createdUnix, updatedUnix int64
		if err := rows.Scan(&e.EventID, &e.Title, &startUnix, &endUnix, &e.Kind, &e.BundleID, &e.NodeKind, &e.OwnerPeerID, &e.Status, &e.PrepState, &createdUnix, &updatedUnix); err != nil {
			return nil, err
		}
		e.StartAt = time.Unix(startUnix, 0).UTC()
		e.EndAt = time.Unix(endUnix, 0).UTC()
		e.CreatedAt = time.Unix(createdUnix, 0).UTC()
		e.UpdatedAt = time.Unix(updatedUnix, 0).UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

var scheduleLineRe = regexp.MustCompile(`(\d{1,2}):(\d{2})(?:\s*[-–~]\s*(\d{1,2}):(\d{2}))?\s+(.+)`)

// scheduleDateRe matches a leading day token: a relative word, a weekday, an
// explicit date, or "N 天后". Without it "周六 07:40 出发" written on a
// Wednesday lands on Wednesday, which is worse than not parsing the line.
var scheduleDateRe = regexp.MustCompile(`^(今天|今日|明天|明日|后天|大后天|(?:周|星期|礼拜)[一二三四五六日天]|\d{4}-\d{1,2}-\d{1,2}|\d{1,2}月\d{1,2}[日号]|\d+\s*天后)`)

var (
	scheduleWeekdayRe   = regexp.MustCompile(`^(?:周|星期|礼拜)([一二三四五六日天])`)
	scheduleISODateRe   = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})`)
	scheduleMonthDayRe  = regexp.MustCompile(`^(\d{1,2})月(\d{1,2})[日号]`)
	scheduleDaysLaterRe = regexp.MustCompile(`^(\d+)\s*天后`)
)

// scheduleWeekdayIndex maps a weekday character to its offset from Monday, so
// target = (offset+1)%7 is Go's time.Weekday. A map rather than IndexRune:
// IndexRune answers in bytes, and every character here is three of them.
var scheduleWeekdayIndex = map[rune]int{'一': 0, '二': 1, '三': 2, '四': 3, '五': 4, '六': 5, '日': 6, '天': 6}

// scheduleDay resolves a leading day token against now's calendar day. It
// returns the day to anchor the line's times on and whether a token was found
// at all; a line with no token is anchored on today.
func scheduleDay(line string, now time.Time) (time.Time, bool) {
	tok := scheduleDateRe.FindString(line)
	if tok == "" {
		return now, false
	}
	y, m, d := now.Date()
	loc := now.Location()
	today := time.Date(y, m, d, 0, 0, 0, 0, loc)
	switch {
	case strings.HasPrefix(tok, "今天"), strings.HasPrefix(tok, "今日"):
		return today, true
	case strings.HasPrefix(tok, "明天"), strings.HasPrefix(tok, "明日"):
		return today.AddDate(0, 0, 1), true
	case strings.HasPrefix(tok, "大后天"):
		return today.AddDate(0, 0, 3), true
	case strings.HasPrefix(tok, "后天"):
		return today.AddDate(0, 0, 2), true
	}
	if wm := scheduleWeekdayRe.FindStringSubmatch(tok); wm != nil {
		idx, known := scheduleWeekdayIndex[[]rune(wm[1])[0]]
		if !known {
			return today, true
		}
		target := time.Weekday((idx + 1) % 7)
		delta := (int(target) - int(now.Weekday()) + 7) % 7
		return today.AddDate(0, 0, delta), true
	}
	if im := scheduleISODateRe.FindStringSubmatch(tok); im != nil {
		yy, _ := strconv.Atoi(im[1])
		mm, _ := strconv.Atoi(im[2])
		dd, _ := strconv.Atoi(im[3])
		return time.Date(yy, time.Month(mm), dd, 0, 0, 0, 0, loc), true
	}
	if mm := scheduleMonthDayRe.FindStringSubmatch(tok); mm != nil {
		mon, _ := strconv.Atoi(mm[1])
		day, _ := strconv.Atoi(mm[2])
		cand := time.Date(y, time.Month(mon), day, 0, 0, 0, 0, loc)
		// A month/day already gone by means next year's, not a date in the past.
		if cand.Before(today.AddDate(0, 0, -1)) {
			cand = cand.AddDate(1, 0, 0)
		}
		return cand, true
	}
	if dm := scheduleDaysLaterRe.FindStringSubmatch(tok); dm != nil {
		n, _ := strconv.Atoi(dm[1])
		return today.AddDate(0, 0, n), true
	}
	return today, true
}

// ParseScheduleText parses plain-text or bulleted schedule lines (Chinese or
// English) into CalendarEvent items. A line may open with a day token
// ("周六", "明天", "3天后", "12月20日", "2026-12-20"); without one it is
// anchored on now's date. Returns an error when no valid schedule lines are
// found (never guesses).
func ParseScheduleText(text string, now time.Time) ([]CalendarEvent, error) {
	if now.IsZero() {
		now = time.Now()
	}
	loc := now.Location()
	var events []CalendarEvent
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(rawLine), "-*• "))
		if line == "" {
			continue
		}
		matches := scheduleLineRe.FindStringSubmatch(line)
		if matches == nil {
			continue
		}
		sh, _ := strconv.Atoi(matches[1])
		sm, _ := strconv.Atoi(matches[2])
		if sh < 0 || sh > 23 || sm < 0 || sm > 59 {
			continue
		}
		day, _ := scheduleDay(line, now)
		y, m, d := day.Date()
		start := time.Date(y, m, d, sh, sm, 0, 0, loc)
		end := start.Add(time.Hour)
		if matches[3] != "" && matches[4] != "" {
			eh, _ := strconv.Atoi(matches[3])
			em, _ := strconv.Atoi(matches[4])
			if eh >= 0 && eh <= 23 && em >= 0 && em <= 59 {
				cand := time.Date(y, m, d, eh, em, 0, 0, loc)
				if cand.After(start) {
					end = cand
				}
			}
		}
		title := strings.TrimSpace(matches[5])
		kind := CalendarKindHumanBlock
		if strings.Contains(title, "[agent]") || strings.Contains(title, "自动") || strings.Contains(title, "整理") || strings.Contains(title, "调研") {
			kind = CalendarKindAgentBlock
		}
		events = append(events, CalendarEvent{
			EventID:  "cal-" + uuid.NewString(),
			Title:    title,
			StartAt:  start,
			EndAt:    end,
			Kind:     kind,
			NodeKind: NodeKindEvent,
			Status:   "active",
		})
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("proactive/calendar: no schedule items parsed from text")
	}
	return events, nil
}

// ImageScheduleRecognizer abstracts the multimodal slot used to extract
// schedule text from a screenshot image.
type ImageScheduleRecognizer interface {
	RecognizeSchedule(ctx context.Context, img []byte) (string, error)
}

// ParseScheduleImage runs the multimodal recognizer over img and parses the
// extracted text through ParseScheduleText so screenshot and text inputs share
// one canonical CalendarEvent representation.
func ParseScheduleImage(ctx context.Context, img []byte, now time.Time, rec ImageScheduleRecognizer) ([]CalendarEvent, error) {
	if len(img) == 0 {
		return nil, errors.New("proactive/calendar: image payload is empty")
	}
	if rec == nil {
		return nil, errors.New("proactive/calendar: multimodal recognizer is nil")
	}
	extracted, err := rec.RecognizeSchedule(ctx, img)
	if err != nil {
		return nil, err
	}
	return ParseScheduleText(extracted, now)
}
