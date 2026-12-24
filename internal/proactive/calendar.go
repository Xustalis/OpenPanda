// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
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
	OccurrenceKey string    `json:"delivery_key,omitempty"`
	Revision      int64     `json:"revision"`
	PrepSummary   string    `json:"prep_summary,omitempty"`
	EventID       string    `json:"event_id"`
	Title         string    `json:"title"`
	StartAt       time.Time `json:"start_at"`
	EndAt         time.Time `json:"end_at"`
	Kind          string    `json:"kind"`      // human_block | agent_block
	BundleID      string    `json:"bundle_id"` // causal bundle identifier
	NodeKind      string    `json:"node_kind"` // event | reminder | prep_task | ephemeral_watch | knowledge_artifact
	OwnerPeerID   string    `json:"owner_peer_id"`
	Status        string    `json:"status"`     // active | cancelled | completed
	PrepState     string    `json:"prep_state"` // pending | running | done
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CalendarStore manages calendar_events in SQLite.
type CalendarStore struct {
	db     *sql.DB
	now    func() time.Time
	origin string
}

func NewCalendarStore(db *sql.DB) *CalendarStore {
	return &CalendarStore{db: db, now: time.Now}
}

// WithOrigin names the node that authors rows written through this store, so
// a peer can tell whose statement a later change belongs to. An empty origin
// keeps newly created rows local.
func (c *CalendarStore) WithOrigin(nodeID string) *CalendarStore {
	c.origin = strings.TrimSpace(nodeID)
	return c
}

// Upsert inserts or updates a calendar event.
func (c *CalendarStore) Upsert(ctx context.Context, e CalendarEvent) (CalendarEvent, error) {
	return c.upsert(ctx, c.db, e)
}

type calendarWriter interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// SaveSchedule commits the complete parse and checks for overlaps in the same snapshot.
func (c *CalendarStore) SaveSchedule(ctx context.Context, events []CalendarEvent, bundleID, owner string) ([]CalendarEvent, []CalendarEvent, error) {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	saved := make([]CalendarEvent, 0, len(events))
	conflicts := []CalendarEvent{}
	seen := map[string]bool{}
	for _, ev := range events {
		ev.BundleID, ev.OwnerPeerID = bundleID, owner
		up, err := c.upsert(ctx, tx, ev)
		if err != nil {
			return nil, nil, err
		}
		saved = append(saved, up)
		found, err := detectConflictsOutsideBundleTx(ctx, tx, bundleID, up.StartAt, up.EndAt)
		if err != nil {
			return nil, nil, err
		}
		for _, other := range found {
			if !seen[other.EventID] {
				conflicts = append(conflicts, other)
				seen[other.EventID] = true
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return saved, conflicts, nil
}

func (c *CalendarStore) upsert(ctx context.Context, db calendarWriter, e CalendarEvent) (CalendarEvent, error) {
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

	err := db.QueryRowContext(ctx,
		`INSERT INTO calendar_events(event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at, origin_peer_id)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(event_id) DO UPDATE SET
		   title=excluded.title, start_at=excluded.start_at, end_at=excluded.end_at,
		   kind=excluded.kind, bundle_id=excluded.bundle_id, node_kind=excluded.node_kind,
		   owner_peer_id=excluded.owner_peer_id, status=excluded.status, prep_state='pending', prep_summary='', revision=revision+1,
		   updated_at=excluded.updated_at,
		   origin_peer_id=CASE WHEN excluded.origin_peer_id != '' THEN excluded.origin_peer_id ELSE calendar_events.origin_peer_id END
		   RETURNING revision,prep_state,prep_summary`,
		e.EventID, e.Title, e.StartAt.UTC().Unix(), e.EndAt.UTC().Unix(),
		e.Kind, e.BundleID, e.NodeKind, e.OwnerPeerID, e.Status, e.PrepState,
		e.CreatedAt.UTC().Unix(), e.UpdatedAt.UTC().Unix(), c.origin,
	).Scan(&e.Revision, &e.PrepState, &e.PrepSummary)
	return e, err
}

// ListRange returns active calendar events overlapping [from, to], ordered by start_at.
func (c *CalendarStore) ListRange(ctx context.Context, from, to time.Time) ([]CalendarEvent, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT revision, prep_summary, event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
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
		`SELECT revision, prep_summary, event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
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
		`SELECT revision, prep_summary, event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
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
		if err := rows.Scan(&e.Revision, &e.PrepSummary, &e.EventID, &e.Title, &startUnix, &endUnix, &e.Kind, &e.BundleID, &e.NodeKind, &e.OwnerPeerID, &e.Status, &e.PrepState, &createdUnix, &updatedUnix); err != nil {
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

var scheduleLineRe = regexp.MustCompile(`^(\d{1,2}):(\d{2})(?:[ \t]*[-–~〜至到][ \t]*(\d{1,2}):(\d{2}))?[ \t]+(.+)$`)
var scheduleTimeLikeRe = regexp.MustCompile(`^\d{1,3}:\d{2}`)

var (
	scheduleISODateRe  = regexp.MustCompile(`^(\d{4})[-/](\d{1,2})[-/](\d{1,2})`)
	scheduleMonthDayRe = regexp.MustCompile(`^(\d{1,2})月(\d{1,2})[日号]`)
	// Localized month/day forms. The UI ships five languages, so a schedule
	// pasted from any of them must resolve without first being translated.
	scheduleEnglishMonthFirstRe = regexp.MustCompile(`(?i)^(january|february|march|april|may|june|july|august|september|october|november|december)[ \t]+(\d{1,2})(?:st|nd|rd|th)?`)
	scheduleEnglishDayFirstRe   = regexp.MustCompile(`(?i)^(\d{1,2})(?:st|nd|rd|th)?[ \t]+(january|february|march|april|may|june|july|august|september|october|november|december)`)
	scheduleSpanishMonthFirstRe = regexp.MustCompile(`(?i)^(enero|febrero|marzo|abril|mayo|junio|julio|agosto|septiembre|octubre|noviembre|diciembre)[ \t]+(\d{1,2})`)
	scheduleSpanishDayFirstRe   = regexp.MustCompile(`(?i)^(\d{1,2})[ \t]+de[ \t]+(enero|febrero|marzo|abril|mayo|junio|julio|agosto|septiembre|octubre|noviembre|diciembre)`)
	scheduleGermanMonthFirstRe  = regexp.MustCompile(`(?i)^(januar|februar|märz|maerz|april|mai|juni|juli|august|september|oktober|november|dezember)[ \t]+(\d{1,2})`)
	scheduleGermanDayFirstRe    = regexp.MustCompile(`(?i)^(\d{1,2})\.?[ \t]+(januar|februar|märz|maerz|april|mai|juni|juli|august|september|oktober|november|dezember)`)
	scheduleDaysLaterRe         = regexp.MustCompile(`(?i)^(?:(?:in[ \t]+)?(\d+)[ \t]+days?(?:[ \t]+later)?|en[ \t]+(\d+)[ \t]+d[ií]as(?:[ \t]+despu[eé]s)?|in[ \t]+(\d+)[ \t]+tagen(?:[ \t]+sp[aä]ter)?|(\d+)[ \t]*天后|(\d+)[ \t]*日後)`)
	scheduleRelativeDayRe       = regexp.MustCompile(`(?i)^(day[ \t]+after[ \t]+tomorrow|pasado[ \t]+mañana|übermorgen|明後日|大后天|后天|明天|明日|今天|今日|tomorrow|today|mañana|hoy|morgen|heute)`)
	scheduleWeekdayRe           = regexp.MustCompile(`(?i)^((?:周|星期|礼拜)[一二三四五六日天]|monday|tuesday|wednesday|thursday|friday|saturday|sunday|lunes|martes|miércoles|miercoles|jueves|viernes|sábado|sabado|domingo|montag|dienstag|mittwoch|donnerstag|freitag|samstag|sonntag|月曜日|火曜日|水曜日|木曜日|金曜日|土曜日|日曜日)`)
)

// scheduleWeekdayIndex maps every supported weekday spelling to its offset
// from Monday. Keeping one table avoids a second set of locale-specific
// arithmetic paths that could drift apart.
var scheduleWeekdayIndex = map[string]int{
	"一": 0, "二": 1, "三": 2, "四": 3, "五": 4, "六": 5, "日": 6, "天": 6,
	"monday": 0, "tuesday": 1, "wednesday": 2, "thursday": 3, "friday": 4, "saturday": 5, "sunday": 6,
	"lunes": 0, "martes": 1, "miércoles": 2, "miercoles": 2, "jueves": 3, "viernes": 4, "sábado": 5, "sabado": 5, "domingo": 6,
	"montag": 0, "dienstag": 1, "mittwoch": 2, "donnerstag": 3, "freitag": 4, "samstag": 5, "sonntag": 6,
	"月曜日": 0, "火曜日": 1, "水曜日": 2, "木曜日": 3, "金曜日": 4, "土曜日": 5, "日曜日": 6,
}

var scheduleMonthIndex = map[string]int{
	"january": 1, "february": 2, "march": 3, "april": 4, "may": 5, "june": 6,
	"july": 7, "august": 8, "september": 9, "october": 10, "november": 11, "december": 12,
	"enero": 1, "febrero": 2, "marzo": 3, "abril": 4, "mayo": 5, "junio": 6,
	"julio": 7, "agosto": 8, "septiembre": 9, "octubre": 10, "noviembre": 11, "diciembre": 12,
	"januar": 1, "februar": 2, "märz": 3, "maerz": 3, "mai": 5, "juni": 6,
	"juli": 7, "oktober": 10, "dezember": 12,
}

func validScheduleDate(year, month, day int, loc *time.Location) (time.Time, bool) {
	candidate := time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc)
	return candidate, candidate.Year() == year && int(candidate.Month()) == month && candidate.Day() == day
}

func scheduleMonthDay(now time.Time, month, day int) (time.Time, error) {
	year, _, _ := now.Date()
	candidate, ok := validScheduleDate(year, month, day, now.Location())
	if !ok {
		return time.Time{}, fmt.Errorf("proactive/calendar: impossible date %02d-%02d", month, day)
	}
	today := time.Date(year, now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	// A month/day already gone by means next year's, not a date in the past.
	if candidate.Before(today.AddDate(0, 0, -1)) {
		candidate, ok = validScheduleDate(year+1, month, day, now.Location())
		if !ok {
			return time.Time{}, fmt.Errorf("proactive/calendar: impossible date %02d-%02d", month, day)
		}
	}
	return candidate, nil
}

func scheduleMonthDayFromName(now time.Time, name string, day int) (time.Time, error) {
	month, ok := scheduleMonthIndex[strings.ToLower(name)]
	if !ok {
		return time.Time{}, fmt.Errorf("proactive/calendar: unknown month %q", name)
	}
	return scheduleMonthDay(now, month, day)
}

func scheduleDaysFromMatch(match []string) int {
	for _, raw := range match[1:] {
		if raw != "" {
			n, _ := strconv.Atoi(raw)
			return n
		}
	}
	return 0
}

func scheduleRelativeOffset(token string) (int, bool) {
	normalized := strings.ToLower(strings.Join(strings.Fields(token), " "))
	switch normalized {
	case "今天", "今日", "today", "hoy", "heute":
		return 0, true
	case "明天", "明日", "tomorrow", "mañana", "morgen":
		return 1, true
	case "后天", "明後日", "day after tomorrow", "pasado mañana", "übermorgen":
		return 2, true
	case "大后天":
		return 3, true
	default:
		return 0, false
	}
}

// scheduleDay resolves a leading day token against now's calendar day and
// returns the remainder of the line. A line without a token is anchored on
// today. Recognized but impossible dates fail instead of being normalized by
// time.Date into a different month.
func scheduleDay(line string, now time.Time) (time.Time, string, bool, error) {
	year, month, day := now.Date()
	loc := now.Location()
	today := time.Date(year, month, day, 0, 0, 0, 0, loc)
	rest := func(token string) string {
		return strings.TrimLeft(line[len(token):], " \t,，、")
	}
	monthDay := func(monthName string, rawDay string) (time.Time, error) {
		parsedDay, err := strconv.Atoi(rawDay)
		if err != nil {
			return time.Time{}, err
		}
		return scheduleMonthDayFromName(now, monthName, parsedDay)
	}

	if match := scheduleISODateRe.FindStringSubmatch(line); match != nil {
		yy, _ := strconv.Atoi(match[1])
		mm, _ := strconv.Atoi(match[2])
		dd, _ := strconv.Atoi(match[3])
		candidate, ok := validScheduleDate(yy, mm, dd, loc)
		if !ok {
			return time.Time{}, "", true, fmt.Errorf("proactive/calendar: impossible date %s", match[0])
		}
		return candidate, rest(match[0]), true, nil
	}
	if match := scheduleMonthDayRe.FindStringSubmatch(line); match != nil {
		mm, _ := strconv.Atoi(match[1])
		dd, _ := strconv.Atoi(match[2])
		candidate, err := scheduleMonthDay(now, mm, dd)
		return candidate, rest(match[0]), true, err
	}
	for _, matcher := range []struct {
		re         *regexp.Regexp
		monthFirst bool
	}{
		{scheduleEnglishMonthFirstRe, true}, {scheduleEnglishDayFirstRe, false},
		{scheduleSpanishMonthFirstRe, true}, {scheduleSpanishDayFirstRe, false},
		{scheduleGermanMonthFirstRe, true}, {scheduleGermanDayFirstRe, false},
	} {
		if match := matcher.re.FindStringSubmatch(line); match != nil {
			monthName, rawDay := match[1], match[2]
			if !matcher.monthFirst {
				rawDay, monthName = match[1], match[2]
			}
			candidate, err := monthDay(monthName, rawDay)
			return candidate, rest(match[0]), true, err
		}
	}
	if match := scheduleDaysLaterRe.FindStringSubmatch(line); match != nil {
		return today.AddDate(0, 0, scheduleDaysFromMatch(match)), rest(match[0]), true, nil
	}
	if match := scheduleRelativeDayRe.FindStringSubmatch(line); match != nil {
		offset, ok := scheduleRelativeOffset(match[0])
		if !ok {
			return time.Time{}, "", true, fmt.Errorf("proactive/calendar: unknown relative date %q", match[0])
		}
		return today.AddDate(0, 0, offset), rest(match[0]), true, nil
	}
	if match := scheduleWeekdayRe.FindStringSubmatch(line); match != nil {
		token := strings.ToLower(match[0])
		key := token
		if strings.HasPrefix(token, "周") || strings.HasPrefix(token, "星期") || strings.HasPrefix(token, "礼拜") {
			key = string([]rune(token)[len([]rune(token))-1:])
		}
		idx, known := scheduleWeekdayIndex[key]
		if !known {
			return time.Time{}, "", true, fmt.Errorf("proactive/calendar: unknown weekday %q", match[0])
		}
		target := time.Weekday((idx + 1) % 7)
		delta := (int(target) - int(now.Weekday()) + 7) % 7
		return today.AddDate(0, 0, delta), rest(match[0]), true, nil
	}
	return today, line, false, nil
}

// ParseScheduleText parses plain-text or bulleted schedule lines into
// CalendarEvent items. Date and time tokens must start the line, dates must
// exist, and an explicit range must end after it starts. A schedule-looking
// line that fails any of those rules aborts the whole parse: dropping one
// line silently is worse than asking the user to correct it.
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
		day, rest, _, err := scheduleDay(line, now)
		if err != nil {
			return nil, fmt.Errorf("proactive/calendar: invalid schedule line %q: %w", line, err)
		}
		matches := scheduleLineRe.FindStringSubmatch(rest)
		if matches == nil {
			// Keep ignoring prose and standalone date headings. A leading
			// clock-shaped token makes this a schedule attempt, so its failure
			// is visible instead of silently dropping the line.
			if scheduleTimeLikeRe.MatchString(rest) {
				return nil, fmt.Errorf("proactive/calendar: invalid schedule line %q", line)
			}
			continue
		}
		sh, _ := strconv.Atoi(matches[1])
		sm, _ := strconv.Atoi(matches[2])
		if sh < 0 || sh > 23 || sm < 0 || sm > 59 {
			return nil, fmt.Errorf("proactive/calendar: invalid start time in %q", line)
		}
		y, m, d := day.Date()
		start := time.Date(y, m, d, sh, sm, 0, 0, loc)
		end := start.Add(time.Hour)
		if matches[3] != "" || matches[4] != "" {
			eh, _ := strconv.Atoi(matches[3])
			em, _ := strconv.Atoi(matches[4])
			if eh < 0 || eh > 23 || em < 0 || em > 59 {
				return nil, fmt.Errorf("proactive/calendar: invalid end time in %q", line)
			}
			end = time.Date(y, m, d, eh, em, 0, 0, loc)
			if !end.After(start) {
				return nil, fmt.Errorf("proactive/calendar: end time must follow start time in %q", line)
			}
		}
		title := strings.TrimSpace(matches[5])
		if title == "" {
			return nil, fmt.Errorf("proactive/calendar: title is required in %q", line)
		}
		kind := CalendarKindHumanBlock
		if isAgentBlockCue(title) {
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

func isAgentBlockCue(title string) bool {
	low := strings.ToLower(strings.TrimSpace(title))
	for _, cue := range []string{
		"[agent]", "自动", "整理", "调研", "汇总", "起草", "准备资料",
		"auto:", "auto ", "draft ", "research ", "summarize ", "compile ", "prepare ", "prep ",
	} {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

// ParseScheduleTextWithLLM parses free-form natural language schedules using an
// optional fast-slot LLM into a multi-node causal bundle (event + paired
// reminder + optional agent_block), falling back cleanly to deterministic
// ParseScheduleText when completer is nil or returns unusable output.
func ParseScheduleTextWithLLM(ctx context.Context, text string, now time.Time, completer memory.PromptCompleter) ([]CalendarEvent, error) {
	if now.IsZero() {
		now = time.Now()
	}
	// Try fast deterministic parse first if it already looks structured, OR let
	// the LLM decompose free-form natural language into structured nodes.
	if completer != nil && strings.TrimSpace(text) != "" {
		sys := fmt.Sprintf(
			"Current local time: %s. Extract schedule items from the user text as a JSON array ONLY (no markdown fences). "+
				"Each item: {\"title\":string,\"start\":\"YYYY-MM-DD HH:MM\",\"end\":\"YYYY-MM-DD HH:MM\",\"kind\":\"human_block\"|\"agent_block\",\"node_kind\":\"event\"|\"reminder\"|\"prep_task\"}. "+
				"For major human events, you may also include a paired reminder 30 minutes earlier if appropriate.",
			now.Format("2006-01-02 15:04 -0700 (Monday)"),
		)
		lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out, err := completer.Complete(lctx, sys, text)
		cancel()
		if err == nil {
			if parsed := decodeLLMScheduleJSON(out, now.Location()); len(parsed) > 0 {
				return parsed, nil
			}
		}
	}
	base, err := ParseScheduleText(text, now)
	if err != nil {
		return nil, err
	}
	// Pair a reminder node 30m before each future human_block event when room allows.
	out := make([]CalendarEvent, 0, len(base)*2)
	for _, ev := range base {
		out = append(out, ev)
		if ev.Kind == CalendarKindHumanBlock && ev.NodeKind == NodeKindEvent {
			remAt := ev.StartAt.Add(-30 * time.Minute)
			if remAt.After(now) {
				out = append(out, CalendarEvent{
					EventID:  "cal-" + uuid.NewString(),
					Title:    ev.Title,
					StartAt:  remAt,
					EndAt:    ev.StartAt,
					Kind:     CalendarKindHumanBlock,
					NodeKind: NodeKindReminder,
					Status:   "active",
				})
			}
		}
	}
	return out, nil
}

func decodeLLMScheduleJSON(raw string, loc *time.Location) []CalendarEvent {
	s := strings.TrimSpace(raw)
	if start := strings.Index(s, "["); start >= 0 {
		if end := strings.LastIndex(s, "]"); end > start {
			s = s[start : end+1]
		}
	}
	var items []struct {
		Title    string `json:"title"`
		Start    string `json:"start"`
		End      string `json:"end"`
		Kind     string `json:"kind"`
		NodeKind string `json:"node_kind"`
	}
	if json.Unmarshal([]byte(s), &items) != nil || len(items) == 0 {
		return nil
	}
	var out []CalendarEvent
	layouts := []string{"2006-01-02 15:04", "2006-01-02T15:04", time.RFC3339}
	parseTime := func(v string) (time.Time, bool) {
		v = strings.TrimSpace(v)
		for _, lay := range layouts {
			if t, err := time.ParseInLocation(lay, v, loc); err == nil {
				return t, true
			}
		}
		return time.Time{}, false
	}
	for _, it := range items {
		title := strings.TrimSpace(it.Title)
		st, ok := parseTime(it.Start)
		if title == "" || !ok {
			continue
		}
		et, ok := parseTime(it.End)
		if !ok || !et.After(st) {
			et = st.Add(time.Hour)
		}
		kind := CalendarKindHumanBlock
		if strings.EqualFold(strings.TrimSpace(it.Kind), CalendarKindAgentBlock) || isAgentBlockCue(title) {
			kind = CalendarKindAgentBlock
		}
		nk := strings.ToLower(strings.TrimSpace(it.NodeKind))
		switch nk {
		case NodeKindEvent, NodeKindReminder, NodeKindPrepTask:
		default:
			nk = NodeKindEvent
		}
		out = append(out, CalendarEvent{
			EventID:  "cal-" + uuid.NewString(),
			Title:    title,
			StartAt:  st,
			EndAt:    et,
			Kind:     kind,
			NodeKind: nk,
			Status:   "active",
		})
	}
	return out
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

// DeliveryKey groups the same occurrence across databases, where random
// event IDs differ. Calendar metadata stays local. A later revision may alert again.
func (e CalendarEvent) DeliveryKey() string {
	id := e.BundleID
	if id == "" {
		id = e.EventID
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%d/%q", e.OwnerPeerID, id, e.StartAt.Unix(), e.NodeKind)))
	key := fmt.Sprintf("proactive:cal:%x", digest)
	if e.Revision > 1 {
		key += fmt.Sprintf(":r%d", e.Revision)
	}
	return key
}
