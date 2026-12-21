// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV103 adds the per-event record that makes the design's adoption and
// undo-rate gates measurable. proactive_policy keeps aggregated weights only,
// so a rate over a time window cannot be derived from it.
//
// action is one of 'adopted', 'edited', 'dismissed', 'undone' or 'missed'.
// edit_distance is the normalised distance between the prefab draft and what
// the user kept (0 for a verbatim adoption). The two extra blind_eval_runs
// columns record what the two sides of a blind pair actually were, so a later
// reader can tell a real A/B run from a self-test row.
func migrateV103(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS proactive_feedback_events (
			id TEXT PRIMARY KEY,
			card_id TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL,
			edit_distance REAL NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_feedback_events_at ON proactive_feedback_events(created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_feedback_events_source ON proactive_feedback_events(source, created_at DESC)`,
		`ALTER TABLE blind_eval_runs ADD COLUMN left_source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE blind_eval_runs ADD COLUMN right_source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE blind_eval_runs ADD COLUMN synthetic INTEGER NOT NULL DEFAULT 0`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
