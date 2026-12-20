// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// V98 persists direct multi-Panda group events. Group history is social state,
// not curated memory: it never enters memory_entries, FTS, vectors, Vault or
// the memory replication bundle.
func migrateV98(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS peer_group_events (
			event_hash TEXT PRIMARY KEY,
			group_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			message_id TEXT NOT NULL,
			from_peer_id TEXT NOT NULL,
			from_name TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			text TEXT NOT NULL DEFAULT '',
			members_json TEXT NOT NULL DEFAULT '[]',
			sent_at INTEGER NOT NULL DEFAULT 0,
			received_at INTEGER NOT NULL DEFAULT 0,
			visibility TEXT NOT NULL DEFAULT 'shared',
			UNIQUE(group_id, message_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_peer_group_events_group ON peer_group_events(group_id, sent_at)`,
		`CREATE INDEX IF NOT EXISTS idx_peer_group_events_author ON peer_group_events(from_peer_id, received_at)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
