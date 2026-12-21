// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV101 adds the egress pause list and the per-source privacy tier that
// back the design's "一键按信源或供应商暂停" and local_only requirements
// (docs/design/v0.2.0/security-brain-and-clients.md, privacy model). Both
// tables are additive: a node that
// never pauses anything and never raises a source to local_only reads empty
// sets and behaves exactly as before.
//
// scope_kind is one of 'source', 'provider' or 'global'; scope_value is the
// intake source name, the provider name, or '*' for the global switch. The
// tier is 'standard' | 'strict' | 'local_only'.
func migrateV101(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS egress_pauses (
			scope_kind TEXT NOT NULL,
			scope_value TEXT NOT NULL,
			paused INTEGER NOT NULL DEFAULT 1,
			reason TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (scope_kind, scope_value)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_egress_pauses_active ON egress_pauses(paused, scope_kind)`,
		`CREATE TABLE IF NOT EXISTS source_privacy_tiers (
			source TEXT PRIMARY KEY,
			tier TEXT NOT NULL DEFAULT 'standard',
			updated_at INTEGER NOT NULL
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
