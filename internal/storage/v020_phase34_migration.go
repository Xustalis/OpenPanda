// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

func migrateV89(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS intents (
			intent_id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			origin TEXT NOT NULL,
			horizon TEXT NOT NULL,
			title TEXT NOT NULL,
			north_star_md TEXT NOT NULL DEFAULT '',
			done_criteria TEXT NOT NULL DEFAULT '',
			owner TEXT NOT NULL DEFAULT 'joint',
			current_phase TEXT NOT NULL DEFAULT '',
			key_bottleneck TEXT NOT NULL DEFAULT '',
			opportunity_patterns TEXT NOT NULL DEFAULT '[]',
			domain_safety TEXT NOT NULL DEFAULT 'general',
			salience REAL NOT NULL DEFAULT 0.8,
			stagnation_days INTEGER NOT NULL DEFAULT 0,
			next_review_at INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'active',
			linked_goal_id TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_intents_status_kind ON intents(status, kind, salience DESC)`,

		`CREATE TABLE IF NOT EXISTS decision_weights (
			dimension TEXT PRIMARY KEY,
			weight REAL NOT NULL,
			samples INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		)`,

		// Frozen V89 column default kept for upgrade compatibility; runtime
		// lease initialization in core.AcquireOrHeartbeat explicitly writes
		// failover_mode = 'manual' as the safe default.
		`CREATE TABLE IF NOT EXISTS brain_lease (
			lease_id TEXT PRIMARY KEY,
			owner_node TEXT NOT NULL,
			epoch INTEGER NOT NULL DEFAULT 1,
			failover_mode TEXT NOT NULL DEFAULT 'auto',
			last_heartbeat_at INTEGER NOT NULL,
			last_sync_seq INTEGER NOT NULL DEFAULT 0,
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
