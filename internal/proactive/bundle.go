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
	RippleWarnings     []string        `json:"ripple_warnings,omitempty"`
}

type bundleSnapshot struct {
	BundleID     string            `json:"bundle_id"`
	Action       BundleAction      `json:"action,omitempty"`
	DeltaSeconds int64             `json:"delta_seconds,omitempty"`
	Events       []CalendarEvent   `json:"events"`
	Entries      []bundleEntrySnap `json:"entries"`
}

type bundleEntrySnap struct {
	EntryID   string `json:"entry_id"`
	Status    string `json:"status"`
	ValidTo   int64  `json:"valid_to"`
	RecheckAt *int64 `json:"recheck_at,omitempty"`
}

// BundleUndoToken is the safe, snapshot-free view of one pending Soft-Undo.
// SnapshotJSON deliberately has no representation here: calendar titles and
// preparation summaries are private content and must never ride along with a
// list response merely so the console can draw an Undo button.
type BundleUndoToken struct {
	UndoID    string    `json:"undo_id"`
	BundleID  string    `json:"bundle_id"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// BundleStore performs single-transaction causal bundle mutations and 24-hour
// snapshot-based Soft-Undo (preserving the immutable memory_events hash chain
// by emitting a compensating bundle.restore event instead of deleting rows).
type BundleStore struct {
	db          *sql.DB
	now         func() time.Time
	vault       *memory.Vault
	rippleCheck func(context.Context, []CalendarEvent) []string
}

func NewBundleStore(db *sql.DB) *BundleStore {
	return &BundleStore{db: db, now: time.Now}
}

// WithVault attaches the Open Vault so ephemeral entry shifts/cancellations
// stay synchronized with backing markdown lines and never resurrect on sync.
func (b *BundleStore) WithVault(v *memory.Vault) *BundleStore {
	b.vault = v
	return b
}

// WithRippleCheck attaches an optional non-blocking external ripple checker
// (e.g. weather advisory) evaluated after a reschedule commits.
func (b *BundleStore) WithRippleCheck(fn func(context.Context, []CalendarEvent) []string) *BundleStore {
	b.rippleCheck = fn
	return b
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
	snap := bundleSnapshot{BundleID: bundleID, Action: action}
	target, _ := params["event_id"].(string)
	if key, _ := params["delivery_key"].(string); key != "" {
		match := false
		for _, ev := range events {
			if ev.Status == "active" && ev.DeliveryKey() == key && (target == "" || target == ev.EventID) {
				match = true
				break
			}
		}
		if !match {
			return BundleReceipt{}, errors.New("proactive/bundle: this occurrence has changed")
		}
	}
	if target != "" && action != BundleReschedule {
		return BundleReceipt{}, errors.New("proactive/bundle: event selection requires reschedule")
	}
	if target != "" {
		found := false
		for _, ev := range events {
			if ev.EventID == target && ev.Status == "active" && ev.Kind == CalendarKindHumanBlock && ev.NodeKind == NodeKindEvent {
				found = true
				break
			}
		}
		if !found {
			return BundleReceipt{}, errors.New("proactive/bundle: no active main event")
		}
	}
	// Existing drafts and running work must never be reset by a later undo.
	mutable := func(ev CalendarEvent) bool {
		return ev.Status == "active" && ev.NodeKind != NodeKindKnowledgeArtifact && !((ev.Kind == CalendarKindAgentBlock || ev.NodeKind == NodeKindPrepTask) && ev.PrepState != "pending")
	}

	now := b.now().UTC()
	receipt := BundleReceipt{BundleID: bundleID, Action: action}

	switch action {
	case BundleReschedule:
		delta, derr := parseRescheduleDelta(params)
		if derr != nil {
			return BundleReceipt{}, derr
		}
		if delta == 0 || delta%time.Second != 0 {
			return BundleReceipt{}, errors.New("proactive/bundle: nonzero whole seconds required")
		}
		snap.DeltaSeconds = int64(delta / time.Second)
		// Ripple Check: detect conflicts against active events outside this bundle.
		for _, ev := range events {
			if !mutable(ev) || ev.NodeKind != NodeKindEvent || (target != "" && ev.EventID != target) {
				continue
			}
			newStart := ev.StartAt.Add(delta)
			newEnd := ev.EndAt.Add(delta)
			conflicts, cerr := detectConflictsOutsideBundleTx(ctx, tx, bundleID, newStart, newEnd)
			if cerr != nil {
				return BundleReceipt{}, cerr
			}
			if target != "" {
				for _, sibling := range events {
					if sibling.EventID != target && sibling.Status == "active" && sibling.NodeKind == NodeKindEvent && sibling.StartAt.Before(newEnd) && sibling.EndAt.After(newStart) {
						conflicts = append(conflicts, sibling)
					}
				}
			}
			if len(conflicts) > 0 {
				receipt.Conflicts = conflicts
				return receipt, nil // rollback via defer; do not persist conflicting shift
			}
		}
		for _, ev := range events {
			if target != "" && ev.EventID != target {
				continue
			}
			if !mutable(ev) {
				if ev.Status == "active" {
					receipt.PreservedArtifacts++
				}
				continue
			}
			snap.Events = append(snap.Events, ev)
			if _, err := tx.ExecContext(ctx,
				`UPDATE calendar_events SET revision=revision+1, prep_state='pending', prep_summary='', start_at = ?, end_at = ?, updated_at = ? WHERE event_id = ?`,
				ev.StartAt.Add(delta).UTC().Unix(), ev.EndAt.Add(delta).UTC().Unix(), now.Unix(), ev.EventID); err != nil {
				return BundleReceipt{}, err
			}
			receipt.AffectedEvents++
		}

		if target == "" {
			for _, ent := range entries {
				if ent.Status != memory.EntryStatusActive || ent.RecheckAt == nil || *ent.RecheckAt == 0 {
					continue
				}
				shift := int64(delta / time.Second)
				if _, err := tx.ExecContext(ctx, `UPDATE memory_entries SET recheck_at=recheck_at+?,valid_to=CASE WHEN valid_to>0 THEN valid_to+? ELSE 0 END, updated_at=? WHERE entry_id=?`, shift, shift, now.Unix(), ent.EntryID); err != nil {
					return BundleReceipt{}, err
				}
				snap.Entries = append(snap.Entries, ent)
				receipt.AffectedEntries++
			}
		}
	case BundleCancel:
		for _, ev := range events {
			if !mutable(ev) {
				if ev.Status == "active" {
					receipt.PreservedArtifacts++
				}
				continue
			}
			snap.Events = append(snap.Events, ev)
			if _, err := tx.ExecContext(ctx,
				`UPDATE calendar_events SET revision=revision+1, status = 'cancelled', updated_at = ? WHERE event_id = ?`,
				now.Unix(), ev.EventID); err != nil {
				return BundleReceipt{}, err
			}
			receipt.AffectedEvents++
		}
		for _, ent := range entries {
			if ent.Status != memory.EntryStatusActive {
				continue
			}
			snap.Entries = append(snap.Entries, ent)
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

	if len(snap.Events) == 0 && len(snap.Entries) == 0 {
		if receipt.PreservedArtifacts > 0 && action == BundleCancel {
			return receipt, nil
		}
		return BundleReceipt{}, errors.New("proactive/bundle: no active schedule or watch to change")
	}
	snapBytes, err := json.Marshal(snap)
	if err != nil {
		return BundleReceipt{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bundle_undo_log WHERE expires_at<=?`, now.Unix()); err != nil {
		return BundleReceipt{}, err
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
	b.syncMutatedEntriesToVault(ctx, snap.Entries, action)
	if action == BundleReschedule && b.rippleCheck != nil && len(snap.Events) > 0 {
		moved := make([]CalendarEvent, 0, len(snap.Events))
		delta := time.Duration(snap.DeltaSeconds) * time.Second
		for _, ev := range snap.Events {
			ev.StartAt = ev.StartAt.Add(delta)
			ev.EndAt = ev.EndAt.Add(delta)
			moved = append(moved, ev)
		}
		receipt.RippleWarnings = b.rippleCheck(ctx, moved)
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
	var createdAt, expiresAt int64
	err = tx.QueryRowContext(ctx,
		`SELECT bundle_id, snapshot_json, created_at, expires_at FROM bundle_undo_log WHERE undo_id = ?`,
		strings.TrimSpace(undoID),
	).Scan(&bundleID, &snapJSON, &createdAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BundleReceipt{}, fmt.Errorf("proactive/bundle: undo record %q not found", undoID)
	}
	if err != nil {
		return BundleReceipt{}, err
	}
	now := b.now().UTC()
	if now.Unix() >= expiresAt {
		return BundleReceipt{}, ErrBundleUndoExpired
	}

	var latest string
	if err := tx.QueryRowContext(ctx, `SELECT undo_id FROM bundle_undo_log WHERE bundle_id=? ORDER BY rowid DESC LIMIT 1`, bundleID).Scan(&latest); err != nil {
		return BundleReceipt{}, err
	}
	if latest != strings.TrimSpace(undoID) {
		return BundleReceipt{}, errors.New("proactive/bundle: newer changes must be undone first")
	}
	var snap bundleSnapshot
	if err := json.Unmarshal([]byte(snapJSON), &snap); err != nil {
		return BundleReceipt{}, err
	}

	receipt := BundleReceipt{BundleID: bundleID, Action: BundleRestore, UndoID: undoID}
	for _, ev := range snap.Events {
		current, found, loadErr := loadCalendarEventTx(ctx, tx, ev.EventID)
		if loadErr != nil {
			return BundleReceipt{}, loadErr
		}
		if !found || !undoEventStillOwned(snap, ev, current, createdAt) {
			// Work finished after the mutation, or another writer changed the
			// row, is newer than the snapshot. Soft-Undo restores the user's
			// schedule decision; it never rolls generated work backwards.
			receipt.PreservedArtifacts++
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE calendar_events SET revision=revision+1, prep_summary=?, start_at = ?, end_at = ?, status = ?, prep_state = ?, updated_at = ? WHERE event_id = ?`,
			ev.PrepSummary, ev.StartAt.UTC().Unix(), ev.EndAt.UTC().Unix(), ev.Status, ev.PrepState, now.Unix(), ev.EventID); err != nil {
			return BundleReceipt{}, err
		}
		receipt.AffectedEvents++
	}
	for _, ent := range snap.Entries {
		current, found, loadErr := loadBundleEntryTx(ctx, tx, ent.EntryID)
		if loadErr != nil {
			return BundleReceipt{}, loadErr
		}
		if !found || !undoEntryStillOwned(snap, ent, current, createdAt) {
			receipt.PreservedArtifacts++
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_entries SET status = ?, valid_to = ?, recheck_at=coalesce(?,recheck_at), updated_at = ? WHERE entry_id = ?`,
			ent.Status, ent.ValidTo, ent.RecheckAt, now.Unix(), ent.EntryID); err != nil {
			return BundleReceipt{}, err
		}
		receipt.AffectedEntries++
	}
	if receipt.AffectedEvents == 0 && receipt.AffectedEntries == 0 {
		return BundleReceipt{}, errors.New("proactive/bundle: nothing to restore; schedule was modified or preparation already completed")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bundle_undo_log WHERE undo_id = ?`, strings.TrimSpace(undoID)); err != nil {
		return BundleReceipt{}, err
	}
	// Use opaque identifiers in the audit so a user-supplied private bundle
	// label cannot be re-exported by the event chain.
	payload, _ := json.Marshal(map[string]any{"undo_id": undoID, "restored_events": receipt.AffectedEvents, "restored_entries": receipt.AffectedEntries})
	if err := memory.NewLongTermStore(b.db).AppendBundleRestoreTx(ctx, tx, string(payload)); err != nil {
		return BundleReceipt{}, fmt.Errorf("proactive/bundle: record restore: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return BundleReceipt{}, err
	}
	b.syncMutatedEntriesToVault(ctx, snap.Entries, BundleRestore)
	return receipt, nil
}

func (b *BundleStore) syncMutatedEntriesToVault(ctx context.Context, snaps []bundleEntrySnap, action BundleAction) {
	if b == nil || b.vault == nil || len(snaps) == 0 {
		return
	}
	lt := memory.NewLongTermStore(b.db)
	for _, sn := range snaps {
		ent, err := lt.GetEntry(ctx, sn.EntryID)
		if err != nil || strings.TrimSpace(ent.File) == "" {
			continue
		}
		switch action {
		case BundleCancel:
			memory.RemoveEntryFromVault(b.vault, ent)
		case BundleRestore:
			_ = memory.RestoreEntryToVault(b.vault, ent)
		default:
			_ = memory.UpdateEntryLineInVault(b.vault, ent)
		}
	}
}

// ListUndoTokens returns the newest unexpired undo token for every bundle.
// It never selects snapshot_json, so callers cannot accidentally serialize a
// private schedule or a generated preparation summary.
func (b *BundleStore) ListUndoTokens(ctx context.Context) ([]BundleUndoToken, error) {
	now := b.now().UTC().Unix()
	rows, err := b.db.QueryContext(ctx, `
		SELECT u.undo_id, u.bundle_id, u.created_at, u.expires_at
		FROM bundle_undo_log AS u
		WHERE u.expires_at > ?
		  AND NOT EXISTS (
		    SELECT 1 FROM bundle_undo_log AS newer
		    WHERE newer.bundle_id = u.bundle_id
		      AND newer.rowid > u.rowid
		  )
		ORDER BY u.rowid DESC`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BundleUndoToken{}
	for rows.Next() {
		var token BundleUndoToken
		var createdAt, expiresAt int64
		if err := rows.Scan(&token.UndoID, &token.BundleID, &createdAt, &expiresAt); err != nil {
			return nil, err
		}
		token.CreatedAt = time.Unix(createdAt, 0).UTC()
		token.ExpiresAt = time.Unix(expiresAt, 0).UTC()
		out = append(out, token)
	}
	return out, rows.Err()
}

// undoEventStillOwned reports whether current is exactly the state produced by
// the mutation being undone. A later revision, an edited schedule field, or a
// preparation task that started/finished in the undo window all make the row
// newer than the snapshot and therefore untouchable.
func undoEventStillOwned(snap bundleSnapshot, before, current CalendarEvent, createdAt int64) bool {
	if current.Revision != before.Revision+1 {
		return false
	}
	if current.EventID != before.EventID || current.Title != before.Title ||
		current.Kind != before.Kind || current.BundleID != before.BundleID ||
		current.NodeKind != before.NodeKind || current.OwnerPeerID != before.OwnerPeerID {
		return false
	}
	if isPreparationEvent(current) {
		if current.UpdatedAt.Unix() != createdAt || current.PrepState != "pending" || current.PrepSummary != "" {
			return false
		}
	}
	switch snap.Action {
	case BundleReschedule:
		delta := time.Duration(snap.DeltaSeconds) * time.Second
		if !isPreparationEvent(current) {
			// Routine background reminder pre-checks on a human_block/reminder
			// record prep_state='done' without bumping revision; they must NOT
			// invalidate the user's 24h Soft-Undo window.
			return current.Status == before.Status &&
				current.StartAt.Equal(before.StartAt.Add(delta)) &&
				current.EndAt.Equal(before.EndAt.Add(delta))
		}
		return current.Status == before.Status &&
			current.StartAt.Equal(before.StartAt.Add(delta)) &&
			current.EndAt.Equal(before.EndAt.Add(delta)) &&
			current.PrepState == "pending" && current.PrepSummary == ""
	case BundleCancel:
		return current.Status == "cancelled" &&
			current.StartAt.Equal(before.StartAt) && current.EndAt.Equal(before.EndAt) &&
			current.PrepState == before.PrepState && current.PrepSummary == before.PrepSummary
	default:
		// Snapshots written before action/delta were recorded still get the
		// two protections that need no action metadata: revision ownership
		// and never overwriting completed preparation work.
		return current.Status != "completed"
	}
}

func isPreparationEvent(ev CalendarEvent) bool {
	return ev.Kind == CalendarKindAgentBlock || ev.NodeKind == NodeKindPrepTask || ev.NodeKind == NodeKindEphemeralWatch
}

type currentBundleEntry struct {
	Status    string
	ValidTo   int64
	RecheckAt int64
	UpdatedAt int64
}

func loadBundleEntryTx(ctx context.Context, tx *sql.Tx, entryID string) (currentBundleEntry, bool, error) {
	var current currentBundleEntry
	err := tx.QueryRowContext(ctx,
		`SELECT status, valid_to, recheck_at, updated_at FROM memory_entries WHERE entry_id = ?`, entryID,
	).Scan(&current.Status, &current.ValidTo, &current.RecheckAt, &current.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return currentBundleEntry{}, false, nil
	}
	if err != nil {
		return currentBundleEntry{}, false, err
	}
	return current, true, nil
}

func undoEntryStillOwned(snap bundleSnapshot, before bundleEntrySnap, current currentBundleEntry, createdAt int64) bool {
	if current.UpdatedAt != createdAt {
		return false
	}
	recheck := int64(0)
	if before.RecheckAt != nil {
		recheck = *before.RecheckAt
	}
	switch snap.Action {
	case BundleReschedule:
		shift := snap.DeltaSeconds
		expectedValidTo := before.ValidTo
		if expectedValidTo > 0 {
			expectedValidTo += shift
		}
		if recheck > 0 {
			recheck += shift
		}
		return current.Status == before.Status && current.ValidTo == expectedValidTo && current.RecheckAt == recheck
	case BundleCancel:
		return current.Status == memory.EntryStatusArchivedHistory && current.ValidTo == createdAt && current.RecheckAt == recheck
	default:
		return false
	}
}

func loadCalendarEventTx(ctx context.Context, tx *sql.Tx, eventID string) (CalendarEvent, bool, error) {
	var e CalendarEvent
	var startUnix, endUnix, createdUnix, updatedUnix int64
	err := tx.QueryRowContext(ctx,
		`SELECT revision, prep_summary, event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
		 FROM calendar_events WHERE event_id = ?`, eventID,
	).Scan(&e.Revision, &e.PrepSummary, &e.EventID, &e.Title, &startUnix, &endUnix, &e.Kind, &e.BundleID,
		&e.NodeKind, &e.OwnerPeerID, &e.Status, &e.PrepState, &createdUnix, &updatedUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return CalendarEvent{}, false, nil
	}
	if err != nil {
		return CalendarEvent{}, false, err
	}
	e.StartAt = time.Unix(startUnix, 0).UTC()
	e.EndAt = time.Unix(endUnix, 0).UTC()
	e.CreatedAt = time.Unix(createdUnix, 0).UTC()
	e.UpdatedAt = time.Unix(updatedUnix, 0).UTC()
	return e, true, nil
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
		`SELECT revision, prep_summary, event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
		 FROM calendar_events WHERE bundle_id = ? ORDER BY start_at ASC`, bundleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanCalendarEvents(rows)
}

func loadBundleEntriesTx(ctx context.Context, tx *sql.Tx, bundleID string) ([]bundleEntrySnap, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT entry_id, status, valid_to, recheck_at FROM memory_entries WHERE bundle_id = ? AND lifecycle='ephemeral'`, bundleID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bundleEntrySnap
	for rows.Next() {
		var s bundleEntrySnap
		if err := rows.Scan(&s.EntryID, &s.Status, &s.ValidTo, &s.RecheckAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func detectConflictsOutsideBundleTx(ctx context.Context, tx *sql.Tx, bundleID string, start, end time.Time) ([]CalendarEvent, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT revision, prep_summary, event_id, title, start_at, end_at, kind, bundle_id, node_kind, owner_peer_id, status, prep_state, created_at, updated_at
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
