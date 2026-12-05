// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV86 adds durable storage for sub-main dynamic sub-plan proposals
// (scout -> plan two-phase graph topology).
func migrateV86(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS subplan_proposals (
			proposal_id    TEXT PRIMARY KEY,
			parent_plan_id TEXT NOT NULL,
			anchor_stage   TEXT NOT NULL,
			source_task_id TEXT NOT NULL DEFAULT '',
			proposer_node  TEXT NOT NULL DEFAULT '',
			plan_json      TEXT NOT NULL,
			rationale      TEXT NOT NULL DEFAULT '',
			status         TEXT NOT NULL DEFAULT 'pending',
			created_at     INTEGER NOT NULL,
			resolved_at    INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS subplan_proposals_plan
			ON subplan_proposals(parent_plan_id, status)`,
	}
	for _, q := range stmts {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}
