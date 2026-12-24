// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// SetEphemeral marks an active curated entry as time-bounded (ephemeral) with
// a recheck timestamp. Active ephemeral entries continue to participate in
// reasoning and retrieval until retired.
func (s *LongTermStore) SetEphemeral(ctx context.Context, entryID string, recheckAt time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE memory_entries SET lifecycle = ?, recheck_at = ?, updated_at = ? WHERE entry_id = ?`,
		LifecycleEphemeral, recheckAt.UTC().Unix(), s.now().Unix(), strings.TrimSpace(entryID))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ListDueRechecks returns all active ephemeral entries whose recheck_at has
// arrived at or before now.
func (s *LongTermStore) ListDueRechecks(ctx context.Context, now time.Time) ([]Entry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+entryColumns+` FROM memory_entries
		 WHERE status = ? AND lifecycle = ? AND recheck_at > 0 AND recheck_at <= ?
		 ORDER BY recheck_at ASC`,
		EntryStatusActive, LifecycleEphemeral, now.UTC().Unix(),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		e, serr := scanEntry(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RetireEphemeral closes out an ephemeral entry once its underlying state ends.
//   - "delete": removes the entry, its FTS row, and its vector rows completely.
//   - "archive": marks status='archived_history' and drops it from active FTS/
//     vector search while keeping it inspectable by ID (e.g. medical history).
//
// Only an entry whose lifecycle really is ephemeral may be retired this way:
// archiving or deleting a durable entry here would take it out of the curated
// tier behind the normal paths' backs.
func (s *LongTermStore) RetireEphemeral(ctx context.Context, entryID, disposition string) error {
	return s.RetireEphemeralWithVault(ctx, nil, entryID, disposition)
}

// RetireEphemeralWithVault closes out an ephemeral entry in SQLite AND removes
// or archives its line in the backing Vault file so SyncEntriesFromVault never
// resurrects it on the next turn.
func (s *LongTermStore) RetireEphemeralWithVault(ctx context.Context, vault *Vault, entryID, disposition string) error {
	id := strings.TrimSpace(entryID)
	disp := strings.ToLower(strings.TrimSpace(disposition))
	if disp != "delete" && disp != "archive" {
		return fmt.Errorf("memory: invalid ephemeral disposition %q (want delete or archive)", disposition)
	}
	entry, err := s.GetEntry(ctx, id)
	if err != nil {
		return err
	}
	if entry.Lifecycle != LifecycleEphemeral {
		return fmt.Errorf("memory: entry %q has lifecycle %q, not %q", id, entry.Lifecycle, LifecycleEphemeral)
	}
	if disp == "delete" {
		if err := s.DeleteEntry(ctx, id); err != nil {
			return err
		}
		RemoveEntryFromVault(vault, entry)
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := s.now().Unix()
	if _, err := tx.ExecContext(ctx,
		`UPDATE memory_entries SET status = ?, valid_to = ?, updated_at = ? WHERE entry_id = ?`,
		EntryStatusArchivedHistory, now, now, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, id, triggerVectorDocID(id)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	entry.Status = EntryStatusArchivedHistory
	_ = UpdateEntryLineInVault(vault, entry)
	return nil
}
