// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV87 adds durable storage for the minimal honest presence Collider:
// both silent observations (for cost accounting & tuning) and high-threshold
// proposals surfaced to WebUI / paired mobile channels (never auto-executed).
func migrateV87(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS collider_proposals (
			proposal_id      TEXT PRIMARY KEY,
			unresolved_id    TEXT NOT NULL DEFAULT '',
			trigger_fragment TEXT NOT NULL DEFAULT '',
			insight_md       TEXT NOT NULL DEFAULT '',
			confidence       REAL NOT NULL DEFAULT 0,
			status           TEXT NOT NULL DEFAULT 'silent',
			pushed_at        INTEGER NOT NULL DEFAULT 0,
			created_at       INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS collider_proposals_status_age
			ON collider_proposals(status, created_at DESC)`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
