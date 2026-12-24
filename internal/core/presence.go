// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

// OwnerFailoverAfter is how long owner_peer_id must be offline before the
// lexicographically smallest online mesh peer takes over delivery.
const OwnerFailoverAfter = 5 * time.Minute

// PresenceRouter arbitrates high-priority reminder delivery across mesh nodes
// using an atomic delivery_ledger insert (never clock-comparison races).
type PresenceRouter struct {
	db     *sql.DB
	nodeID string
	now    func() time.Time
}

func NewPresenceRouter(db *sql.DB, nodeID string) *PresenceRouter {
	return &PresenceRouter{
		db:     db,
		nodeID: strings.TrimSpace(nodeID),
		now:    time.Now,
	}
}

// Claim atomically attempts to claim delivery responsibility for bundleID.
//   - While ownerPeerID is online (or offline < OwnerFailoverAfter), only
//     ownerPeerID may claim.
//   - Once ownerPeerID has been offline >= OwnerFailoverAfter, the
//     lexicographically smallest peer in onlineMeshPeers takes over.
//   - Atomic persistence via INSERT ... ON CONFLICT(bundle_id) DO NOTHING
//     guarantees at most one node ever pushes, even across restarts or races.
func (r *PresenceRouter) Claim(
	ctx context.Context,
	bundleID string,
	ownerPeerID string,
	ownerLastSeen time.Time,
	onlineMeshPeers []string,
) (claimed bool, winner string, err error) {
	if r == nil || r.db == nil {
		return false, "", errors.New("core/presence: nil db")
	}
	bundleID = strings.TrimSpace(bundleID)
	ownerPeerID = strings.TrimSpace(ownerPeerID)
	if bundleID == "" {
		return false, "", errors.New("core/presence: bundle_id is required")
	}

	now := r.now().UTC()
	eligible := false
	ownerOffline := !ownerLastSeen.IsZero() && now.Sub(ownerLastSeen) >= OwnerFailoverAfter
	if !ownerOffline {
		eligible = (r.nodeID == ownerPeerID)
	} else {
		peers := make([]string, 0, len(onlineMeshPeers))
		for _, p := range onlineMeshPeers {
			if p = strings.TrimSpace(p); p != "" && p != ownerPeerID {
				peers = append(peers, p)
			}
		}
		sort.Strings(peers)
		if len(peers) > 0 && peers[0] == r.nodeID {
			eligible = true
		}
	}
	if !eligible {
		var existing string
		_ = r.db.QueryRowContext(ctx, `SELECT delivered_by FROM delivery_ledger WHERE bundle_id = ?`, bundleID).Scan(&existing)
		return false, existing, nil
	}

	res, err := r.db.ExecContext(ctx,
		`INSERT INTO delivery_ledger(bundle_id, owner_peer_id, delivered_at, delivered_by, receipt_at)
		 VALUES(?, ?, ?, ?, 0)
		 ON CONFLICT(bundle_id) DO NOTHING`,
		bundleID, ownerPeerID, now.Unix(), r.nodeID,
	)
	if err != nil {
		return false, "", err
	}
	n, _ := res.RowsAffected()
	if n == 1 {
		return true, r.nodeID, nil
	}
	var existing string
	_ = r.db.QueryRowContext(ctx, `SELECT delivered_by FROM delivery_ledger WHERE bundle_id = ?`, bundleID).Scan(&existing)
	return false, existing, nil
}

// Ack records the user's reply receipt in delivery_ledger and invokes
// clearUnread on every participating node/session so unread badges clear mesh-wide.
func (r *PresenceRouter) Ack(ctx context.Context, bundleID string, clearUnread func(context.Context, string) error) error {
	if r == nil || r.db == nil {
		return errors.New("core/presence: nil db")
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE delivery_ledger SET receipt_at = ? WHERE bundle_id = ? AND receipt_at=0`,
		r.now().UTC().Unix(), strings.TrimSpace(bundleID),
	)
	if err != nil {
		return err
	}
	if clearUnread != nil {
		return clearUnread(ctx, strings.TrimSpace(bundleID))
	}
	return nil
}

// AckTurns retires queued notifications and advances the ledger together.
// Keep the transaction independent of session file locks. A repeated call
// can complete the session update after a crash without changing receipts.
func (r *PresenceRouter) AckTurns(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := r.now().Unix()
	for len(keys) > 0 {
		n := min(len(keys), 256)
		args := make([]any, 0, n+1)
		args = append(args, now)
		for _, key := range keys[:n] {
			args = append(args, key)
		}
		params := strings.TrimSuffix(strings.Repeat("?,", n), ",")
		if _, err := tx.ExecContext(ctx, `UPDATE delivery_ledger SET receipt_at=? WHERE receipt_at=0 AND bundle_id IN (`+params+")", args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM partner_push WHERE sent_at=0 AND turn_key IN (`+params+")", args[1:]...); err != nil {
			return err
		}
		keys = keys[n:]
	}
	return tx.Commit()
}
