// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV91 adds durable tables for v0.2.0 cross-subnet personal memory and
// Open Vault automatic replication:
//   - memory_sync_tombstones: propagates fact, episode, and vault file deletions
//   - vault_sync_state: tracks last-synced SHA-256 per vault file for CAS conflict detection
//   - memory_sync_cursors: persists per-peer incremental sync progress and last status
//   - memory_sync_outbox: queues idempotent offline/replica captures until primary is reachable
func migrateV91(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS memory_sync_tombstones (
			kind TEXT NOT NULL,
			item_id TEXT NOT NULL,
			deleted_at INTEGER NOT NULL,
			PRIMARY KEY (kind, item_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_sync_tombstones_at ON memory_sync_tombstones(deleted_at ASC)`,

		`CREATE TABLE IF NOT EXISTS vault_sync_state (
			rel_path TEXT PRIMARY KEY,
			synced_sha256 TEXT NOT NULL,
			synced_epoch INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		)`,

		`CREATE TABLE IF NOT EXISTS memory_sync_cursors (
			peer_key TEXT PRIMARY KEY,
			peer_name TEXT NOT NULL DEFAULT '',
			transport TEXT NOT NULL DEFAULT '',
			last_epoch INTEGER NOT NULL DEFAULT 0,
			last_seq INTEGER NOT NULL DEFAULT 0,
			last_chain_hash TEXT NOT NULL DEFAULT '',
			facts_since INTEGER NOT NULL DEFAULT 0,
			episodes_since INTEGER NOT NULL DEFAULT 0,
			state_since INTEGER NOT NULL DEFAULT 0,
			tombstones_since INTEGER NOT NULL DEFAULT 0,
			deletions_since INTEGER NOT NULL DEFAULT 0,
			last_vault_digest TEXT NOT NULL DEFAULT '',
			last_synced_at INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT ''
		)`,

		`CREATE TABLE IF NOT EXISTS memory_sync_outbox (
			idempotency_key TEXT PRIMARY KEY,
			op_kind TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			flushed_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_sync_outbox_pending ON memory_sync_outbox(flushed_at, created_at ASC)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
