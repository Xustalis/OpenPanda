// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// V93 adds three-tier visibility (private | personal_circle | shared),
// ephemeral lifecycle columns (lifecycle, recheck_at), and causal bundle /
// peer provenance columns on memory_entries, plus visibility columns on
// memory_events, memory_facts, and memory_episodes so every outbound
// replication and export query can enforce the private hard lock in SQLite.
// Existing pre-V93 rows are backfilled to 'private' so upgrading never
// silently makes legacy records (especially shareable=0 / shareable_to_agents=0)
// peer-circle replicable, while keeping the column default 'personal_circle'
// for post-upgrade inserts that do not specify visibility.
func migrateV93(tx MigrationExec) error {
	stmts := []string{
		`ALTER TABLE memory_entries ADD COLUMN visibility TEXT NOT NULL DEFAULT 'personal_circle'`,
		`UPDATE memory_entries SET visibility = 'private'`,
		`ALTER TABLE memory_entries ADD COLUMN lifecycle TEXT NOT NULL DEFAULT 'durable'`,
		`ALTER TABLE memory_entries ADD COLUMN recheck_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE memory_entries ADD COLUMN source_peer_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE memory_entries ADD COLUMN bundle_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_memory_entries_visibility ON memory_entries(visibility, status)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_entries_lifecycle ON memory_entries(lifecycle, recheck_at)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_entries_bundle ON memory_entries(bundle_id)`,
		`ALTER TABLE memory_events ADD COLUMN visibility TEXT NOT NULL DEFAULT 'personal_circle'`,
		`UPDATE memory_events SET visibility = 'private'`,
		`ALTER TABLE memory_facts ADD COLUMN visibility TEXT NOT NULL DEFAULT 'personal_circle'`,
		`UPDATE memory_facts SET visibility = 'private'`,
		`ALTER TABLE memory_episodes ADD COLUMN visibility TEXT NOT NULL DEFAULT 'personal_circle'`,
		`UPDATE memory_episodes SET visibility = 'private'`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
