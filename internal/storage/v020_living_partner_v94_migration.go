// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// V94 adds the Phase 1 living-partner tables atomically:
//   - node_profile: per-node display_name (default 'Panda') and one-line bio
//   - calendar_events: human_block / agent_block events bound to causal bundles
//   - bundle_undo_log: 24h TTL snapshots for lossless Soft-Undo of bundle mutations
func migrateV94(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS node_profile (
			node_id TEXT PRIMARY KEY,
			display_name TEXT NOT NULL DEFAULT 'Panda',
			bio TEXT NOT NULL DEFAULT '',
			updated_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS calendar_events (
			event_id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			start_at INTEGER NOT NULL,
			end_at INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'human_block',
			bundle_id TEXT NOT NULL DEFAULT '',
			node_kind TEXT NOT NULL DEFAULT 'event',
			owner_peer_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active',
			prep_state TEXT NOT NULL DEFAULT 'pending',
			created_at INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_calendar_events_range ON calendar_events(start_at, end_at, status)`,
		`CREATE INDEX IF NOT EXISTS idx_calendar_events_bundle ON calendar_events(bundle_id, status)`,
		`CREATE TABLE IF NOT EXISTS bundle_undo_log (
			undo_id TEXT PRIMARY KEY,
			bundle_id TEXT NOT NULL,
			snapshot_json TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_bundle_undo_bundle ON bundle_undo_log(bundle_id, expires_at)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
