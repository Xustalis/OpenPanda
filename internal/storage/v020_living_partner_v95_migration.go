// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// V95 adds the Phase 2 & Phase 3 living-partner and peer-society tables atomically:
//   - curiosity_threads: read-only local curiosity threads (2-3 active)
//   - peer_notes: single-hop idempotent social notes from mesh peers
//   - delivery_ledger: atomic owner_peer_id delivery deduplication ledger
func migrateV95(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS curiosity_threads (
			thread_id TEXT PRIMARY KEY,
			topic TEXT NOT NULL,
			notes TEXT NOT NULL DEFAULT '',
			last_visited_at INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'active',
			created_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS peer_notes (
			note_id TEXT PRIMARY KEY,
			event_hash TEXT NOT NULL UNIQUE,
			from_peer_id TEXT NOT NULL,
			from_name TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL,
			importance INTEGER NOT NULL DEFAULT 5,
			hops INTEGER NOT NULL DEFAULT 1,
			ttl INTEGER NOT NULL DEFAULT 0,
			received_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_peer_notes_received ON peer_notes(received_at DESC)`,
		`CREATE TABLE IF NOT EXISTS delivery_ledger (
			bundle_id TEXT PRIMARY KEY,
			owner_peer_id TEXT NOT NULL,
			delivered_at INTEGER NOT NULL,
			delivered_by TEXT NOT NULL,
			receipt_at INTEGER NOT NULL DEFAULT 0
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
