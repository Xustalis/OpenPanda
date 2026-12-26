// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/i18n"
	"github.com/Xustalis/OpenPanda/internal/innerlife"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/google/uuid"
)

func (r *InnerMindRunner) locale() i18n.Locale {
	if loc := i18n.Parse(r.cfg.Locale); loc != "" {
		return loc
	}
	return i18n.Detect()
}

// Web and daemon share a local store. Serialize sweeps without holding a DB
// transaction across inference. An abandoned lease expires after a crash.
func (r *InnerMindRunner) acquireSweep(ctx context.Context, now time.Time) (func(), error) {
	id := uuid.NewString()
	res, err := r.db.ExecContext(ctx, `INSERT INTO partner_jobs VALUES('sweep',?,?) ON CONFLICT(job_key) DO UPDATE SET holder=excluded.holder,expires_at=excluded.expires_at WHERE expires_at<=?`, id, now.Add(5*time.Minute).Unix(), now.Unix())
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	return func() {
		_, _ = r.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM partner_jobs WHERE job_key='sweep' AND holder=?`, id)
	}, nil
}

func (r *InnerMindRunner) calendarCandidate(ev CalendarEvent, key string, sit Situation, now time.Time) *outreachCandidate {
	loc := r.locale()
	summary := i18n.Tf(loc, "partner.prep", "time", ev.StartAt.In(now.Location()).Format("2006-01-02 15:04"), "title", ev.Title)
	for _, other := range sit.Upcoming {
		if other.EventID != ev.EventID && other.NodeKind == NodeKindEvent && other.StartAt.Before(ev.EndAt) && other.EndAt.After(ev.StartAt) {
			summary += " " + i18n.Tf(loc, "partner.overlap", "title", other.Title)
			break
		}
	}
	for _, entry := range sit.Ephemeral {
		if entry.Subject == "user" && (entry.BundleID == "" || entry.BundleID == ev.BundleID) && (entry.ValidTo == 0 || entry.ValidTo > now.Unix()) {
			summary += " " + i18n.T(loc, "partner.adjust")
			break
		}
	}
	for _, sig := range sit.External {
		if sig.Kind == "weather" && IsAdverseWeather(sig.Summary) {
			summary += " (" + sig.Summary + ")"
			break
		}
	}
	return &outreachCandidate{event: &ev, idempotencyKey: key, purpose: "speculative_prep", initiativeKind: innerlife.InitiativeReminderHighConfidence, ref: ev.BundleID, sourceKind: "calendar_ics", urgency: "gentle", category: "calendar", suggestedReplies: localizedReplies(loc, "calendar"), promptContext: summary, fallbackText: summary,
		prepFn: func(ctx context.Context) error {
			// Record reminder pre-check without mutating updated_at or revision
			// so the user's 24h Soft-Undo window on rescheduled human blocks
			// stays intact after InnerMindRunner runs.
			_, err := r.db.ExecContext(ctx, `UPDATE calendar_events SET prep_state='done',prep_summary=? WHERE event_id=? AND revision=? AND status='active'`, summary, ev.EventID, ev.Revision)
			return err
		}}
}

// Revalidate under a write lock after inference. A failed transcript write
// rolls back both the delivery claim and the notification queue entry.
func (r *InnerMindRunner) deliver(ctx context.Context, id string, turn sessions.Turn, c *outreachCandidate) (*sessions.Session, error) {
	if !r.activeTempoGate().Allow(c.purpose) {
		return nil, ErrTempoOff
	}
	if paused, err := NewLoopStore(r.db).IsGlobalPaused(ctx); err != nil || paused {
		return nil, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var ev CalendarEvent
	if c.event != nil {
		ev = *c.event
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO partner_push(turn_key,bundle_id,event_id,revision,created_at) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`, turn.IdempotencyKey, turn.Ref, ev.EventID, ev.Revision, turn.TS)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	if c.event != nil {
		if !r.eligibleForBundleDelivery(ctx, tx, ev, turn.IdempotencyKey, r.now()) {
			return nil, nil
		}
		actor := strings.TrimSpace(r.cfg.NodeID)
		if actor == "" {
			actor = "local"
		}
		res, err = tx.ExecContext(ctx, `INSERT INTO delivery_ledger(bundle_id,owner_peer_id,delivered_at,delivered_by,receipt_at)
 SELECT ?,owner_peer_id,?,?,0 FROM calendar_events WHERE event_id=? AND revision=? AND status='active' AND start_at>? AND prep_state='done' AND prep_summary!='' ON CONFLICT DO NOTHING`, turn.IdempotencyKey, turn.TS, actor, ev.EventID, ev.Revision, r.now().Unix())
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return nil, err
		}
	}
	if c.entryID != "" {
		// Local owner delivery only (never broadcast over P2P): include private
		// ephemeral check-ins so local personal reminders work as promised.
		var ok bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memory_entries WHERE entry_id=? AND lifecycle='ephemeral' AND status='active' AND recheck_at<=? AND (valid_to=0 OR valid_to>?))`, c.entryID, r.now().Unix(), r.now().Unix()).Scan(&ok)
		if err != nil || !ok {
			return nil, err
		}
	}
	// Commit the durable claim before external session append so concurrent
	// web and daemon workers can never deliver the same proactive turn twice.
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.cfg.Sessions.AppendProactiveTurn(id, turn)
}

// Only the web process has a push service. Never replay a read, expired,
// cancelled or superseded reminder when it starts later than the daemon.
func (r *InnerMindRunner) flushPush(ctx context.Context, sess *sessions.Session, now time.Time) error {
	// Queue hygiene runs on every node, with or without a push service: a
	// read, cancelled or superseded reminder must leave the queue on the
	// daemon too, so a console that starts later never replays it.
	if _, err := r.db.ExecContext(ctx, `DELETE FROM partner_push WHERE created_at<? OR (sent_at=0 AND event_id!='' AND (
 NOT EXISTS(SELECT 1 FROM calendar_events e WHERE e.event_id=partner_push.event_id AND e.revision=partner_push.revision AND e.status='active' AND e.start_at>?)
 OR EXISTS(SELECT 1 FROM delivery_ledger d WHERE d.bundle_id=turn_key AND d.receipt_at>0)))`, now.Add(-24*time.Hour).Unix(), now.Unix()); err != nil {
		return err
	}
	if r.cfg.Push == nil || sess.UnreadCount == 0 || r.computeRhythm(sess, now).QuietHours {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var key string
	err = tx.QueryRowContext(ctx, `SELECT turn_key FROM partner_push WHERE sent_at=0 ORDER BY created_at DESC LIMIT 1`).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE partner_push SET sent_at=? WHERE turn_key=? AND sent_at=0`, now.Unix(), key)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return r.cfg.Push(ctx, key)
}
