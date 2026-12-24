// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/proactive"
)

const (
	// deliveryReceiptLimit bounds one heartbeat's private section. Receipts
	// merge independently, so a truncated list only delays the tail.
	deliveryReceiptLimit = 64
	// deliveryReceiptWindow keeps an old claim out of every later beat.
	deliveryReceiptWindow = 48 * time.Hour
	// partnerStateEvery re-states the private section periodically even when
	// nothing changed, so a peer that missed a beat converges without a pull.
	partnerStateEvery = 8
	maxReceiptKey     = 100
	receiptKeyPrefix  = "proactive:cal:"
)

// SetPartnerReadHook installs the callback that clears a partner thread's
// unread badge when a peer device reports the user already read a reminder.
func (c *Core) SetPartnerReadHook(fn func(context.Context, []string)) {
	if c == nil {
		return
	}
	c.memSync.mu.Lock()
	c.memSync.partnerRead = fn
	c.memSync.mu.Unlock()
}

// receiptPeer reports whether peer is one of this owner's own devices. The
// schedule and its delivery receipts never travel to a guarded or open peer,
// and never to a client seat that merely borrowed a node row.
func (c *Core) receiptPeer(ctx context.Context, peer string) bool {
	if c == nil || c.db == nil || ledger.SessionRowID(peer) {
		return false
	}
	return c.memorySyncPeerAllowed(ctx, peer)
}

func (c *Core) partnerReceipts(ctx context.Context) []bus.DeliveryReceipt {
	if c == nil || c.db == nil {
		return nil
	}
	c.memSync.mu.Lock()
	after := c.memSync.receiptCursor
	c.memSync.mu.Unlock()
	rows, err := c.db.QueryContext(ctx,
		`SELECT d.bundle_id,d.delivered_by,d.receipt_at>0 FROM delivery_ledger d
 WHERE (d.delivered_by=? OR d.receipt_at>0) AND d.bundle_id GLOB 'proactive:*'
 AND length(d.bundle_id)<=? AND (d.delivered_at>=? OR d.receipt_at>=?) AND d.bundle_id>?
 ORDER BY d.bundle_id LIMIT ?`, c.nodeID, maxReceiptKey, time.Now().Add(-deliveryReceiptWindow).Unix(), time.Now().Add(-deliveryReceiptWindow).Unix(), after, deliveryReceiptLimit+1)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []bus.DeliveryReceipt
	for rows.Next() {
		var r bus.DeliveryReceipt
		if rows.Scan(&r.Key, &r.By, &r.Read) == nil && r.Key != "" {
			if r.By == "" {
				r.By = c.nodeID
			}
			out = append(out, r)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	next := ""
	if len(out) > deliveryReceiptLimit {
		out = out[:deliveryReceiptLimit]
		next = out[len(out)-1].Key
	}
	c.memSync.mu.Lock()
	c.memSync.receiptCursor = next
	c.memSync.mu.Unlock()
	if len(out) == 0 {
		return nil
	}
	active, err := proactive.NewCalendarStore(c.db).ReceiptOccurrences(ctx)
	if err != nil {
		return nil
	}
	allowed := out[:0]
	for _, r := range out {
		if strings.HasPrefix(r.Key, receiptKeyPrefix) {
			if _, ok := active[r.Key]; ok {
				allowed = append(allowed, r)
			}
			continue
		}
		// Non-calendar proactive turns (peer notes, ephemeral check-ins, curiosity)
		// propagate read-acks so unread badges clear across all same-owner devices.
		if r.Read && strings.HasPrefix(r.Key, "proactive:") {
			allowed = append(allowed, r)
		}
	}
	return allowed
}

func (c *Core) partnerCalendar(ctx context.Context) ([]bus.CalendarShare, bool) {
	if c == nil || c.db == nil {
		return nil, false
	}
	c.memSync.mu.Lock()
	after := c.memSync.calendarCursor
	c.memSync.mu.Unlock()
	rows, complete, next, err := proactive.NewCalendarStore(c.db).AuthoredPage(ctx, c.nodeID, after)
	if err == nil {
		c.memSync.mu.Lock()
		c.memSync.calendarCursor = next
		c.memSync.mu.Unlock()
	}
	if err != nil {
		return nil, false
	}
	out := make([]bus.CalendarShare, 0, len(rows))
	for _, ev := range rows {
		out = append(out, bus.CalendarShare{
			EventID: ev.EventID, BundleID: ev.BundleID, OwnerPeerID: ev.OwnerPeerID, Title: ev.Title,
			StartAt: ev.StartAt.Unix(), EndAt: ev.EndAt.Unix(), Kind: ev.Kind, NodeKind: ev.NodeKind,
			Status: ev.Status, PrepState: ev.PrepState, PrepSummary: ev.PrepSummary, Revision: ev.Revision,
		})
	}
	return out, complete
}

// partnerStateChanged reports whether the private section differs from the
// last one sent, or whether the periodic re-statement is due.
func (c *Core) partnerStateChanged(receipts []bus.DeliveryReceipt, calendar []bus.CalendarShare, complete bool) bool {
	raw, err := json.Marshal(struct {
		R []bus.DeliveryReceipt `json:"r"`
		C []bus.CalendarShare   `json:"c"`
		X bool                  `json:"x"`
	}{receipts, calendar, complete})
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	c.memSync.mu.Lock()
	defer c.memSync.mu.Unlock()
	c.memSync.partnerBeat++
	due := c.memSync.partnerBeat%partnerStateEvery == 0
	if c.memSync.partnerDigest == digest && !due {
		return false
	}
	c.memSync.partnerDigest = digest
	return err == nil
}

func (c *Core) mergePartnerReceipts(ctx context.Context, peer string, incoming []bus.DeliveryReceipt) error {
	if c == nil || c.db == nil || len(incoming) == 0 || len(incoming) > deliveryReceiptLimit || !c.receiptPeer(ctx, peer) {
		return nil
	}
	now := time.Now()
	local, err := proactive.NewCalendarStore(c.db).ReceiptOccurrences(ctx)
	if err != nil {
		return err
	}
	var read []string
	for _, r := range incoming {
		if !strings.HasPrefix(r.Key, "proactive:") || len(r.Key) > maxReceiptKey {
			continue
		}
		// Unread delivery claims must come from the claiming peer; read-acks
		// may come from ANY trusted same-owner device (e.g. user read on phone
		// a reminder originally delivered by laptop).
		if !r.Read && r.By != peer {
			continue
		}
		if !strings.HasPrefix(r.Key, receiptKeyPrefix) {
			if r.Read {
				// Never insert unbounded peer-supplied keys into delivery_ledger:
				// only advance read-acks for rows this device already holds.
				res, uerr := c.db.ExecContext(ctx,
					`UPDATE delivery_ledger SET receipt_at=? WHERE bundle_id=? AND receipt_at=0`,
					now.Unix(), r.Key)
				if uerr != nil {
					return uerr
				}
				if n, _ := res.RowsAffected(); n > 0 {
					read = append(read, r.Key)
					continue
				}
				var known bool
				if qerr := c.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM partner_push WHERE turn_key=?)`, r.Key).Scan(&known); qerr == nil && known {
					read = append(read, r.Key)
				}
			}
			continue
		}
		ev, ok := local[r.Key]
		if !ok {
			// A receipt for an occurrence this device does not hold is not
			// evidence about anything local: never record it.
			continue
		}
		var ack int64
		if r.Read {
			ack = now.Unix()
			read = append(read, r.Key)
		}
		claimant := r.By
		if claimant == "" {
			claimant = peer
		}
		// The first durable claimant stays the claimant. A read advances the
		// receipt even when another trusted device originally delivered it.
		if _, err := c.db.ExecContext(ctx,
			`INSERT INTO delivery_ledger(bundle_id,owner_peer_id,delivered_at,delivered_by,receipt_at)
			 SELECT ?,owner_peer_id,?,?,? FROM calendar_events WHERE event_id=? AND revision=? AND status='active'
			 ON CONFLICT(bundle_id) DO UPDATE SET receipt_at=excluded.receipt_at
			 WHERE delivery_ledger.receipt_at=0 AND excluded.receipt_at>0`,
			r.Key, now.Unix(), claimant, ack, ev.EventID, ev.Revision); err != nil {
			return err
		}
	}
	if len(read) == 0 {
		return nil
	}
	c.memSync.mu.Lock()
	hook := c.memSync.partnerRead
	c.memSync.mu.Unlock()
	if hook != nil {
		hook(ctx, read)
	}
	return nil
}

func (c *Core) mergePartnerCalendar(ctx context.Context, peer string, rows []bus.CalendarShare, complete bool) error {
	if c == nil || c.db == nil || len(rows) > proactive.CalendarShareLimit || !c.receiptPeer(ctx, peer) {
		return nil
	}
	if len(rows) == 0 && !complete {
		return nil
	}
	store := proactive.NewCalendarStore(c.db)
	events := make([]proactive.CalendarEvent, 0, len(rows))
	for _, r := range rows {
		ev := proactive.CalendarEvent{
			EventID: r.EventID, BundleID: r.BundleID, OwnerPeerID: r.OwnerPeerID, Title: r.Title,
			StartAt: time.Unix(r.StartAt, 0).UTC(), EndAt: time.Unix(r.EndAt, 0).UTC(),
			Kind: r.Kind, NodeKind: r.NodeKind, Status: r.Status, PrepState: r.PrepState,
			PrepSummary: r.PrepSummary, Revision: r.Revision,
		}
		if strings.TrimSpace(ev.OwnerPeerID) == "" {
			return errors.New("missing calendar owner")
		}
		events = append(events, ev)
	}
	return store.ApplyStatement(ctx, peer, events, complete)
}
