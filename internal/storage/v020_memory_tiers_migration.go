// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// V92 introduces the curated memory tier: memory_entries indexes one line of a
// Vault curated file, memory_events carries provenance columns so the promotion
// gate can be structural, memory_fts gains a kind discriminator so events,
// entries and episodes share one index, and memory_import_lineage keeps the
// original chain hashes of events re-chained by an import.

func migrateV92(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS memory_entries (
			entry_id TEXT PRIMARY KEY,
			file TEXT NOT NULL,
			line_no INTEGER NOT NULL DEFAULT 0,
			subject TEXT NOT NULL,
			category TEXT NOT NULL DEFAULT '',
			attr_key TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			observed_at INTEGER NOT NULL DEFAULT 0,
			superseded_by TEXT NOT NULL DEFAULT '',
			importance INTEGER NOT NULL DEFAULT 0,
			triggers TEXT NOT NULL DEFAULT '[]',
			project_keys TEXT NOT NULL DEFAULT '[]',
			origin_class TEXT NOT NULL DEFAULT 'agent',
			session_kind TEXT NOT NULL DEFAULT 'interactive',
			source_ids TEXT NOT NULL DEFAULT '[]',
			content_sha256 TEXT NOT NULL DEFAULT '',
			confidence REAL NOT NULL DEFAULT 0.85,
			shareable INTEGER NOT NULL DEFAULT 0,
			valid_from INTEGER NOT NULL DEFAULT 0,
			valid_to INTEGER NOT NULL DEFAULT 0,
			asserted INTEGER NOT NULL DEFAULT 0,
			recall_count INTEGER NOT NULL DEFAULT 0,
			last_recalled_at INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_entries_subject ON memory_entries(subject, status)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_entries_key ON memory_entries(subject, attr_key, status)`,

		`CREATE TABLE IF NOT EXISTS memory_import_lineage (
			event_id TEXT PRIMARY KEY,
			imported_from TEXT NOT NULL,
			original_chain_hash TEXT NOT NULL,
			original_payload_hash TEXT NOT NULL,
			imported_at INTEGER NOT NULL
		)`,

		`ALTER TABLE memory_events ADD COLUMN origin_class TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE memory_events ADD COLUMN session_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE memory_events ADD COLUMN subject TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE memory_episodes ADD COLUMN source_entry_ids TEXT NOT NULL DEFAULT '[]'`,

		// FTS5 has no ALTER TABLE ADD COLUMN, so the index is rebuilt with the
		// kind discriminator. RebuildEntriesFTS in internal/memory repopulates it.
		`DROP TABLE IF EXISTS memory_fts`,
		`CREATE VIRTUAL TABLE memory_fts USING fts5(doc_id UNINDEXED, kind UNINDEXED, scope UNINDEXED, tokens, tokenize='unicode61')`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
