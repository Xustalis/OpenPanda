// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

// migrateV90 adds durable backing tables and columns required by the 2026-12-09
// v0.2.0 architecture review (docs/design/v0.2.0/intelligence-and-verification.md):
//   - Brain failover zero-lag chain-hash check + split-brain orphan audit + epoch fencing
//   - 429 exponential backoff steps & provider auth/outage failure separation
//   - True cryptographic deletion HMAC secret store + deletion receipts
//   - Preference induction observations, conflict queue & BriefCompiler audit log
//   - Protected relationships whitelist + decision replay calibration log
//   - Weekly idea quality gate samples + blind A/B evaluation log
func migrateV90(tx MigrationExec) error {
	// 1. Add review columns to existing v0.2.0 tables safely.
	colAdds := [][3]string{
		{"brain_lease", "last_chain_hash", "TEXT NOT NULL DEFAULT ''"},
		{"action_grants", "epoch", "INTEGER NOT NULL DEFAULT 0"},
		{"commitment_ledger", "epoch", "INTEGER NOT NULL DEFAULT 0"},
		{"budget_buckets", "epoch", "INTEGER NOT NULL DEFAULT 0"},
		{"budget_buckets", "backoff_step", "INTEGER NOT NULL DEFAULT 0"},
		{"budget_buckets", "last_failure_kind", "TEXT NOT NULL DEFAULT ''"},
		{"budget_buckets", "last_probe_at", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range colAdds {
		exists, err := tableExistsTx(tx, c[0])
		if err != nil {
			return err
		}
		if exists {
			if err := addColumnIfMissingTx(tx, c[0], c[1], c[2]); err != nil {
				return err
			}
		}
	}

	// 2. Create new review-hardening & falsifiable verification tables.
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS brain_orphan_segments (
			orphan_id TEXT PRIMARY KEY,
			epoch INTEGER NOT NULL,
			node_name TEXT NOT NULL,
			start_seq INTEGER NOT NULL,
			end_seq INTEGER NOT NULL,
			chain_hash TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			recorded_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_orphan_epoch ON brain_orphan_segments(epoch DESC, recorded_at DESC)`,

		`CREATE TABLE IF NOT EXISTS memory_meta (
			meta_key TEXT PRIMARY KEY,
			meta_value TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		)`,

		`CREATE TABLE IF NOT EXISTS memory_deletion_receipts (
			receipt_id TEXT PRIMARY KEY,
			event_id TEXT NOT NULL,
			deleted_facts INTEGER NOT NULL DEFAULT 0,
			deleted_episodes INTEGER NOT NULL DEFAULT 0,
			deleted_vectors INTEGER NOT NULL DEFAULT 0,
			rebuilt_periods TEXT NOT NULL DEFAULT '[]',
			deleted_vault_files TEXT NOT NULL DEFAULT '[]',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_deletion_event ON memory_deletion_receipts(event_id)`,

		`CREATE TABLE IF NOT EXISTS preference_observations (
			obs_id TEXT PRIMARY KEY,
			scope TEXT NOT NULL,
			attr_key TEXT NOT NULL,
			content TEXT NOT NULL,
			source_kind TEXT NOT NULL DEFAULT 'implicit',
			project_id TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pref_obs_key ON preference_observations(scope, attr_key, created_at DESC)`,

		`CREATE TABLE IF NOT EXISTS preference_conflicts (
			conflict_id TEXT PRIMARY KEY,
			scope TEXT NOT NULL,
			attr_key TEXT NOT NULL,
			existing_fact_id TEXT NOT NULL,
			existing_content TEXT NOT NULL,
			proposed_content TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending_confirm',
			created_at INTEGER NOT NULL,
			resolved_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pref_conflicts_status ON preference_conflicts(status, created_at DESC)`,

		`CREATE TABLE IF NOT EXISTS brief_applied_prefs (
			id TEXT PRIMARY KEY,
			task_id TEXT NOT NULL DEFAULT '',
			project_id TEXT NOT NULL DEFAULT '',
			fact_ids_json TEXT NOT NULL DEFAULT '[]',
			applied_at INTEGER NOT NULL
		)`,

		`CREATE TABLE IF NOT EXISTS protected_relationships (
			person_id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			relation TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'proposed',
			note TEXT NOT NULL DEFAULT '',
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_protected_rel_status ON protected_relationships(status, name)`,

		`CREATE TABLE IF NOT EXISTS decision_records (
			decision_id TEXT PRIMARY KEY,
			dilemma TEXT NOT NULL DEFAULT '',
			recommended_id TEXT NOT NULL DEFAULT '',
			chosen_id TEXT NOT NULL DEFAULT '',
			deliberate INTEGER NOT NULL DEFAULT 0,
			dwell_ms INTEGER NOT NULL DEFAULT 0,
			edit_ratio REAL NOT NULL DEFAULT 0,
			reversed INTEGER NOT NULL DEFAULT 0,
			post_eval REAL NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_decision_records_at ON decision_records(created_at DESC)`,

		`CREATE TABLE IF NOT EXISTS idea_quality_samples (
			sample_id TEXT PRIMARY KEY,
			week_key TEXT NOT NULL,
			card_id TEXT NOT NULL,
			novelty_rating INTEGER NOT NULL DEFAULT 0,
			valuable INTEGER NOT NULL DEFAULT 0,
			rated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_idea_quality_week ON idea_quality_samples(week_key DESC, rated_at DESC)`,

		`CREATE TABLE IF NOT EXISTS blind_eval_runs (
			run_id TEXT PRIMARY KEY,
			task_summary TEXT NOT NULL,
			winner TEXT NOT NULL,
			notes TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_blind_eval_at ON blind_eval_runs(created_at DESC)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}
