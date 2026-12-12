// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/google/uuid"
)

// BundleUndoTTL is the 24-hour Soft-Undo retention window for bundle mutations.
const BundleUndoTTL = 24 * time.Hour

// ErrBundleUndoExpired is returned when an undo token has passed its 24h TTL.
var ErrBundleUndoExpired = errors.New("proactive/bundle: undo window expired")

// BundleAction names an atomic causal bundle mutation.
type BundleAction string

const (
	BundleReschedule BundleAction = "reschedule"
	BundleCancel     BundleAction = "cancel"
	BundleRestore    BundleAction = "restore"
)

// BundleReceipt summarizes the result of Mutate or Undo.
type BundleReceipt struct {
	BundleID           string          `json:"bundle_id"`
	Action             BundleAction    `json:"action"`
	UndoID             string          `json:"undo_id,omitempty"`
	AffectedEvents     int             `json:"affected_events"`
	AffectedEntries    int             `json:"affected_entries"`
	PreservedArtifacts int             `json:"preserved_artifacts"`
	Conflicts          []CalendarEvent `json:"conflicts,omitempty"`
}

type bundleSnapshot struct {
	BundleID string            `json:"bundle_id"`
	Events   []CalendarEvent   `json:"events"`
	Entries  []bundleEntrySnap `json:"entries"`
}

type bundleEntrySnap struct {
	EntryID string `json:"entry_id"`
	Status  string `json:"status"`
	ValidTo int64  `json:"valid_to"`
}

// BundleStore performs single-transaction causal bundle mutations and 24-hour
// snapshot-based Soft-Undo (preserving the immutable memory_events hash chain
// by emitting a compensating bundle.restore event instead of deleting rows).
type BundleStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewBundleStore(db *sql.DB) *BundleStore {
	return &BundleStore{db: db, now: time.Now}
}

// Mutate applies action (reschedule | cancel) to all entities bound to bundleID
// in a single SQLite transaction and records a 24h undo snapshot.
func (b *BundleStore) Mutate(ctx context.Context, bundleID string, action BundleAction, params map[string]any) (BundleReceipt, error) {
	bundleID = strings.TrimSpace(bundleID)
	if bundleID == "" {
		return BundleReceipt{}, errors.New("proactive/bundle: bundle_id is required")
	}

	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return BundleReceipt{}, err
	}
	defer tx.Rollback()

	events, err := loadBundleEventsTx(ctx, tx, bundleID)
	if err != nil {
		return BundleReceipt{}, err
	}
	entries, err := loadBundleEntriesTx(ctx, tx, bundleID)
	if err != nil {
		return BundleReceipt{}, err
	}
	snap := bundleSnapshot{BundleID: bundleID, Events: events, Entries: entries}
	snapBytes, err := json.Marshal(snap)
	if err != nil {
		return BundleReceipt{}, err
	}

	now := b.now().UTC()
	receipt := BundleReceipt{BundleID: bundleID, Action: action}

	switch action {
	case BundleReschedule:
		delta, derr := parseRescheduleDelta(params)
		if derr != nil {
			return BundleReceipt{}, derr
		}
		// Ripple Check: detect conflicts against active events outside this bundle.
		for _, ev := range events {
			if ev.Status != "active" || ev.NodeKind != NodeKindEvent {
				continue
			}
			newStart := ev.StartAt.Add(delta)
			newEnd := ev.EndAt.Add(delta)
			conflicts, cerr := detectConflictsOutsideBundleTx(ctx, tx, bundleID, newStart, newEnd)
			if cerr != nil {
				return BundleReceipt{}, cerr
			}
			if len(conflicts) > 0 {
				receipt.Conflicts = conflicts
				return receipt, nil // rollback via defer; do not persist conflicting shift
			}
		}
		for _, ev := range events {
			if ev.Status != "active" || ev.NodeKind == NodeKindKnowledgeArtifact {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE calendar_events SET start_at = ?, end_at = ?, updated_at = ? WHERE event_id = ?`,
				ev.StartAt.Add(delta).UTC().Unix(), ev.EndAt.Add(delta).UTC().Unix(), now.Unix(), ev.EventID); err != nil {
				return BundleReceipt{}, err
			}
			receipt.AffectedEvents++
		}

	case BundleCancel:
		for _, ev := range events {
			if ev.NodeKind == NodeKindKnowledgeArtifact {
				receipt.PreservedArtifacts++
				continue
			}
			if ev.NodeKind == NodeKindPrepTask && ev.PrepState == "running" {
				receipt.PreservedArtifacts++
				continue
			}
			if ev.Status == "cancelled" {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE calendar_events SET status = 'cancelled', updated_at = ? WHERE event_id = ?`,
				now.Unix(), ev.EventID); err != nil {
				return BundleReceipt{}, err
			}
			receipt.AffectedEvents++
		}
		for _, ent := range entries {
			if ent.Status != memory.EntryStatusActive {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE memory_entries SET status = ?, valid_to = ?, updated_at = ? WHERE entry_id = ?`,
				memory.EntryStatusArchivedHistory, now.Unix(), now.Unix(), ent.EntryID); err != nil {
				return BundleReceipt{}, err
			}
			receipt.AffectedEntries++
		}

	default:
		return BundleReceipt{}, fmt.Errorf("proactive/bundle: unsupported action %q", action)
	}

	undoID := "undo-" + uuid.NewString()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO bundle_undo_log(undo_id, bundle_id, snapshot_json, created_at, expires_at) VALUES(?, ?, ?, ?, ?)`,
		undoID, bundleID, string(snapBytes), now.Unix(), now.Add(BundleUndoTTL).Unix(),
	); err != nil {
		return BundleReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return BundleReceipt{}, err
	}
	receipt.UndoID = undoID
	return receipt, nil
}

// Undo restores all snapshotted entities from undoID within the 24h TTL inside
// a single SQLite transaction and emits a compensating bundle.restore event.
func (b *BundleStore) Undo(ctx context.Context, undoID string) (BundleReceipt, error) {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return BundleReceipt{}, err
	}
	defer tx.Rollback()

	var bundleID, snapJSON string
	var expiresAt int64
	err = tx.QueryRowContext(ctx,
		`SELECT bundle_id, snapshot_json, expires_at FROM bundle_undo_log WHERE undo_id = ?`,
		strings.TrimSpace(undoID),
	).Scan(&bundleID, &snapJSON, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BundleReceipt{}, fmt.Errorf("proactive/bundle: undo record %q not found", undoID)
	}
	if err != nil {
		return BundleReceipt{}, err
	}
	now := b.now().UTC()
	if now.Unix() > expiresAt {
		return BundleReceipt{}, ErrBundleUndoExpired
	}

	var snap bundleSnapshot
	if err := json.Unmarshal([]byte(snapJSON), &snap); err != nil {
		return BundleReceipt{}, err
	}

	receipt := BundleReceipt{BundleID: bundleID, Action: BundleRestore, UndoID: undoID}
	for _, ev := range snap.Events {
		if _, err := tx.ExecContext(ctx,
			`UPDATE calendar_events SET start_at = ?, end_at = ?, status = ?, prep_state = ?, updated_at = ? WHERE event_id = ?`,
			ev.StartAt.UTC().Unix(), ev.EndAt.UTC().Unix(), ev.Status, ev.PrepState, now.Unix(), ev.EventID); err != nil {
			return BundleReceipt{}, err
		}
		receipt.AffectedEvents++
	}
	for _, ent := range snap.Entries {
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_entries SET status = ?, valid_to = ?, updated_at = ? WHERE entry_id = ?`,
			ent.Status, ent.ValidTo, now.Unix(), ent.EntryID); err != nil {
			return BundleReceipt{}, err
		}
		receipt.AffectedEntries++
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bundle_undo_log WHERE undo_id = ?`, strings.TrimSpace(undoID)); err != nil {
		return BundleReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return BundleReceipt{}, err
	}

	// Emit compensating bundle.restore event without mutating existing hash-chain rows.
	// The restore is already committed, so a failed append is reported with the
	// receipt rather than swallowed: a restore with no audit row is exactly the
	// kind of gap the immutable chain exists to prevent.
	payload, _ := json.Marshal(map[string]any{"bundle_id": bundleID, "undo_id": undoID, "restored_events": receipt.AffectedEvents})
	if _, err := memory.NewLongTermStore(b.db).AppendEvent(ctx, "bundle.restore", "personal", "user_confirmed", string(payload)); err != nil {
		return receipt, fmt.Errorf("proactive/bundle: restored %s but the compensating event failed: %w", bundleID, err)
	}
	return receipt, nil
}

func parseRescheduleDelta(params map[string]any) (time.Duration, error) {
	if params == nil {
		return 0, errors.New("proactive/bundle: reschedule requires delta or delta_seconds")
	}
	if d, ok := params["delta"].(time.Duration); ok {
		return d, nil
	}
	if secs, ok := params["delta_seconds"].(int64); ok {
		return time.Duration(secs) * time.Second, nil
	}
	if secs, ok := params["delta_seconds"].(int); ok {
		return time.Duration(secs) * time.Second, nil
	}
	if secs, ok := params["delta_seconds"].(float64); ok {
		return time.Duration(int64(secs)) * time.Second, nil
	}
	return 0, errors.New("proactive/bundle: invalid reschedule delta")
}

func loadBundleEventsTx(ctx context.Context, tx *sql.Tx, bundleID string) ([]CalendarEvent, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
		 FROM calendar_events WHERE bundle_id = ? ORDER BY start_at ASC`, bundleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCalendarEvents(rows)
}

func loadBundleEntriesTx(ctx context.Context, tx *sql.Tx, bundleID string) ([]bundleEntrySnap, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT entry_id, status, valid_to FROM memory_entries WHERE bundle_id = ?`, bundleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bundleEntrySnap
	for rows.Next() {
		var s bundleEntrySnap
		if err := rows.Scan(&s.EntryID, &s.Status, &s.ValidTo); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func detectConflictsOutsideBundleTx(ctx context.Context, tx *sql.Tx, bundleID string, start, end time.Time) ([]CalendarEvent, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
		 FROM calendar_events
		 WHERE status = 'active' AND node_kind = 'event' AND bundle_id != ?
		   AND start_at < ? AND end_at > ?`,
		bundleID, end.UTC().Unix(), start.UTC().Unix(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCalendarEvents(rows)
}
