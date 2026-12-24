// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV105 adds the minimal schema additions for the intelligence upgrade:
//   - proactive_cards.snoozed_until so users can defer proactive cards without
//     triggering negative policy weight decay
//   - skill_task_history so automatic workflow clustering survives restarts
//   - session_transcript_fts (FTS5, Han-bigram pre-tokenized on write) so
//     lane-two deep recall searches past conversations without full-disk scans
func migrateV105(tx MigrationExec) error {
	if exists, err := tableExistsTx(tx, "proactive_cards"); err != nil {
		return err
	} else if exists {
		if err := addColumnIfMissingTx(tx, "proactive_cards", "snoozed_until", "INTEGER NOT NULL DEFAULT 0"); err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_proactive_cards_snoozed ON proactive_cards(status, snoozed_until, expires_at)`); err != nil {
			return err
		}
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS skill_task_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project TEXT NOT NULL DEFAULT '',
			signature TEXT NOT NULL,
			abilities TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL,
			outcome TEXT NOT NULL,
			evidence_json TEXT NOT NULL DEFAULT '{}',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_skill_task_history_sig ON skill_task_history(signature, outcome, created_at)`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS session_transcript_fts USING fts5(
			session_id UNINDEXED,
			turn_key UNINDEXED,
			role UNINDEXED,
			ts UNINDEXED,
			body,
			tokenize = 'unicode61'
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
