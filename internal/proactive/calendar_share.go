// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	// CalendarShareLimit bounds one statement of authored rows. A node with
	// more rows than this in the window reports the list as incomplete, and a
	// receiver never prunes from an incomplete statement.
	CalendarShareLimit = 64
	// CalendarShareAhead is how far ahead an authored row is stated.
	CalendarShareAhead = 48 * time.Hour
	// CalendarShareBehind is how far back a row that already started is kept
	// in the statement, so a cancellation of a past event still converges.
	CalendarShareBehind = 24 * time.Hour
	// CalendarShareRecent keeps rows changed in the last day in the statement
	// even when they moved outside the time window.
	CalendarShareRecent = 24 * time.Hour

	maxSharedTitle       = 200
	maxSharedPrepSummary = 500
	maxSharedID          = 80
	maxSharedSpan        = 24 * time.Hour
	maxSharedPast        = 7 * 24 * time.Hour
	maxSharedFuture      = 2 * 365 * 24 * time.Hour
)

var (
	errShareField = errors.New("proactive/calendar: malformed shared row")

	validShareStatus = map[string]bool{"active": true, "cancelled": true, "completed": true}
	validSharePrep   = map[string]bool{"pending": true, "running": true, "done": true}
)

// Shareable reports whether a row may leave this device. Only ordinary
// schedule text (S2) is shared; a title or prep note carrying a secret (S0)
// or personal identifiers (S1) stays local, so a shared calendar can never
// become an egress path for the redaction the memory wall enforces.
func (e CalendarEvent) Shareable() bool {
	if strings.TrimSpace(e.Title) == "" || !shareTextOK(e.Title, maxSharedTitle) || !shareTextOK(e.PrepSummary, maxSharedPrepSummary) {
		return false
	}
	for _, field := range []string{e.Title, e.PrepSummary, e.BundleID, e.EventID, e.OwnerPeerID} {
		if security.ClassifySensitivity(field) != security.SensitivityS2 || memory.AssertNoPrivate([]memory.OutboundRow{{Kind: "calendar", Visibility: memory.VisibilityPersonalCircle, Content: field}}) != nil {
			return false
		}
	}
	return true
}

func shareTextOK(s string, max int) bool {
	if len([]rune(s)) > max {
		return false
	}
	for _, r := range s {
		if r == '\n' || r == '\t' {
			continue
		}
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// AuthoredRows returns this node's statement of the rows it authored, and
// whether the statement is complete (not truncated by CalendarShareLimit).
func (c *CalendarStore) AuthoredRows(ctx context.Context, origin string) ([]CalendarEvent, bool, error) {
	events, complete, _, err := c.AuthoredPage(ctx, origin, "")
	return events, complete, err
}

// Use the same projection and privacy boundary for calendar pages and receipts.
// Preparation is derived locally and can quote a different private appointment.
const shareCalendarSQL = `SELECT revision, '', event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, 'pending', created_at, updated_at
 FROM calendar_events c
 WHERE origin_peer_id!='' AND owner_peer_id!='' AND kind='human_block' AND node_kind IN ('event','reminder')
 AND NOT EXISTS (SELECT 1 FROM memory_entries m WHERE m.visibility IN ('private','shared') AND m.status='active' AND
 ((m.bundle_id!='' AND m.bundle_id=c.bundle_id) OR (length(m.content)>=6 AND (instr(c.title,m.content)>0 OR instr(c.bundle_id,m.content)>0 OR instr(c.event_id,m.content)>0 OR instr(c.owner_peer_id,m.content)>0))))`

// ReceiptOccurrences indexes only live shareable occurrences. Push queue rows
// may already be gone when a user read the message in the web console.
func (c *CalendarStore) ReceiptOccurrences(ctx context.Context) (map[string]CalendarEvent, error) {
	now := c.now().UTC()
	rows, err := c.db.QueryContext(ctx, shareCalendarSQL+` AND status='active' AND start_at BETWEEN ? AND ?`, now.Add(-CalendarShareBehind).Unix(), now.Add(CalendarShareAhead).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events, err := scanCalendarEvents(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]CalendarEvent, len(events))
	for _, ev := range events {
		if validSharedRow(now, ev) {
			out[ev.DeliveryKey()] = ev
		}
	}
	return out, nil
}

// AuthoredPage only advertises explicitly authored human reminders. Legacy
// rows without provenance, protected bundles, preparation text (which may
// quote other appointments) and executable blocks stay local. Page by event
// ID to give busy calendars a bounded, stable rotation across heartbeats.
func (c *CalendarStore) AuthoredPage(ctx context.Context, origin, after string) ([]CalendarEvent, bool, string, error) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return nil, false, "", errShareField
	}
	now := c.now().UTC()
	rows, err := c.db.QueryContext(ctx,
		shareCalendarSQL+` AND origin_peer_id=? AND event_id>? AND (start_at BETWEEN ? AND ? OR updated_at>=?) ORDER BY event_id LIMIT ?`, origin, after, now.Add(-CalendarShareBehind).Unix(), now.Add(CalendarShareAhead).Unix(), now.Add(-CalendarShareRecent).Unix(), CalendarShareLimit+1)
	if err != nil {
		return nil, false, "", err
	}
	defer rows.Close()
	all, err := scanCalendarEvents(rows)
	if err != nil {
		return nil, false, "", err
	}
	next := ""
	if len(all) > CalendarShareLimit {
		all = all[:CalendarShareLimit]
		next = all[len(all)-1].EventID
	}
	out := make([]CalendarEvent, 0, len(all))
	for _, ev := range all {
		if validSharedRow(now, ev) {
			out = append(out, ev)
		}
	}
	return out, after == "" && next == "", next, nil
}

// ApplyShared stores one row stated by origin. A strictly higher revision
// wins; an equal revision keeps the local row, so two devices that changed
// the same row while partitioned each keep their own edit. No clock is read.
func (c *CalendarStore) ApplyShared(ctx context.Context, origin string, ev CalendarEvent) error {
	return c.ApplyStatement(ctx, origin, []CalendarEvent{ev}, false)
}

// ApplyStatement validates the full page before making any change. A failure
// in the middle of a cancellation must not leave half the bundle live.
func (c *CalendarStore) ApplyStatement(ctx context.Context, origin string, events []CalendarEvent, complete bool) error {
	origin = strings.TrimSpace(origin)
	if origin == "" || len(events) > CalendarShareLimit {
		return errShareField
	}
	keep := make([]string, 0, len(events))
	seen := map[string]bool{}
	for _, ev := range events {
		if seen[ev.EventID] || !validSharedRow(c.now().UTC(), ev) {
			return errShareField
		}
		seen[ev.EventID] = true
		keep = append(keep, ev.EventID)
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ev := range events {
		if err := c.applyShared(ctx, tx, origin, ev); err != nil {
			return err
		}
	}
	if complete {
		if _, err := pruneOrigin(ctx, tx, origin, keep); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (c *CalendarStore) applyShared(ctx context.Context, tx *sql.Tx, origin string, ev CalendarEvent) error {
	now := c.now().UTC().Unix()
	_, err := tx.ExecContext(ctx,
		`INSERT INTO calendar_events(event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, prep_summary, created_at, updated_at, revision, origin_peer_id)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(event_id) DO UPDATE SET
		   title=excluded.title, start_at=excluded.start_at, end_at=excluded.end_at,
		   kind=excluded.kind, bundle_id=excluded.bundle_id, node_kind=excluded.node_kind,
		   owner_peer_id=excluded.owner_peer_id, status=excluded.status, prep_state=excluded.prep_state,
		   prep_summary=excluded.prep_summary, updated_at=excluded.updated_at, revision=excluded.revision,
		   origin_peer_id=excluded.origin_peer_id
		 WHERE calendar_events.origin_peer_id=excluded.origin_peer_id AND calendar_events.revision < excluded.revision`,
		ev.EventID, ev.Title, ev.StartAt.UTC().Unix(), ev.EndAt.UTC().Unix(), ev.Kind, ev.BundleID,
		ev.NodeKind, ev.OwnerPeerID, ev.Status, ev.PrepState, ev.PrepSummary, now, now, ev.Revision, origin,
	)
	return err
}

func validSharedRow(now time.Time, ev CalendarEvent) bool {
	if !shareTextOK(ev.EventID, maxSharedID) || strings.TrimSpace(ev.EventID) == "" ||
		!shareTextOK(ev.OwnerPeerID, maxSharedID) || !shareTextOK(ev.BundleID, maxSharedID) {
		return false
	}
	if ev.Revision < 1 || ev.Kind != CalendarKindHumanBlock || (ev.NodeKind != NodeKindEvent && ev.NodeKind != NodeKindReminder) || ev.PrepSummary != "" ||
		!validShareStatus[ev.Status] || !validSharePrep[ev.PrepState] {
		return false
	}
	if !ev.Shareable() || ev.StartAt.IsZero() || ev.EndAt.Before(ev.StartAt) {
		return false
	}
	if ev.EndAt.Sub(ev.StartAt) > maxSharedSpan {
		return false
	}
	if ev.StartAt.Before(now.Add(-maxSharedPast)) || ev.StartAt.After(now.Add(maxSharedFuture)) {
		return false
	}
	return true
}

// PruneOrigin removes rows this database holds on behalf of origin that the
// origin's complete statement no longer lists. It is only ever called with a
// complete statement, so a truncated list can never delete a live row.
func (c *CalendarStore) PruneOrigin(ctx context.Context, origin string, keep []string) (int, error) {
	return pruneOrigin(ctx, c.db, origin, keep)
}

type calendarExec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func pruneOrigin(ctx context.Context, db calendarExec, origin string, keep []string) (int, error) {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return 0, errShareField
	}
	args := []any{origin}
	stmt := `DELETE FROM calendar_events WHERE origin_peer_id = ?`
	if len(keep) > 0 {
		stmt += ` AND event_id NOT IN (` + strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",") + `)`
		for _, id := range keep {
			args = append(args, id)
		}
	}
	res, err := db.ExecContext(ctx, stmt, args...)
	if err != nil {
		return 0, fmt.Errorf("proactive/calendar: prune origin: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}
