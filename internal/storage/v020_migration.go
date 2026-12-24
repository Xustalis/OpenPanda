// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const v020MigrationVersion = 88

// backupBeforeV020 creates an atomic *.pre-v0.2.0.bak snapshot for existing
// file-backed v0.1.x databases before applying Migration V88. Brand-new or
// in-memory databases skip the backup.
func backupBeforeV020(db *sql.DB, currentVersion int) error {
	if currentVersion <= 0 || currentVersion >= v020MigrationVersion {
		return nil
	}
	var dbPath string
	rows, err := db.Query(`PRAGMA database_list`)
	if err != nil {
		return fmt.Errorf("query database_list before pre-v0.2.0 snapshot: %w", err)
	}
	for rows.Next() {
		var seq int
		var name, file string
		if scanErr := rows.Scan(&seq, &name, &file); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan database_list before pre-v0.2.0 snapshot: %w", scanErr)
		}
		if name == "main" {
			dbPath = file
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate database_list before pre-v0.2.0 snapshot: %w", err)
	}
	_ = rows.Close()
	if dbPath == "" || dbPath == ":memory:" {
		return nil
	}
	bakPath := dbPath + ".pre-v0.2.0.bak"
	if _, err := os.Stat(bakPath); err == nil {
		return nil
	}
	// Create the temp snapshot inside a private 0700 directory so VACUUM INTO
	// never briefly exposes a world-readable copy before chmod runs.
	tmpDir, err := os.MkdirTemp(filepath.Dir(bakPath), ".pre-v0.2.0-*")
	if err != nil {
		return fmt.Errorf("create temp dir for pre-v0.2.0 snapshot: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return fmt.Errorf("chmod temp dir for pre-v0.2.0 snapshot: %w", err)
	}
	tmpPath := filepath.Join(tmpDir, "snapshot.bak")
	escaped := strings.ReplaceAll(tmpPath, "'", "''")
	if _, err := db.Exec(fmt.Sprintf(`VACUUM INTO '%s'`, escaped)); err != nil {
		return fmt.Errorf("backup pre-v0.2.0 snapshot: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("chmod pre-v0.2.0 snapshot: %w", err)
	}
	if err := os.Rename(tmpPath, bakPath); err != nil {
		return fmt.Errorf("commit pre-v0.2.0 snapshot: %w", err)
	}
	return nil
}

func migrateV88(tx MigrationExec) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS action_grants (
			grant_id TEXT PRIMARY KEY,
			action_class TEXT NOT NULL,
			scope_json TEXT NOT NULL DEFAULT '{}',
			expires_at INTEGER NOT NULL DEFAULT 0,
			revoked_at INTEGER NOT NULL DEFAULT 0,
			source TEXT NOT NULL DEFAULT 'user_confirmed',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_action_grants_class ON action_grants(action_class, revoked_at, expires_at)`,

		`CREATE TABLE IF NOT EXISTS commitment_ledger (
			commitment_id TEXT PRIMARY KEY,
			counterparty TEXT NOT NULL,
			summary TEXT NOT NULL,
			action_class TEXT NOT NULL,
			grant_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'draft',
			due_at INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_commitment_ledger_status ON commitment_ledger(status, due_at)`,

		`CREATE TABLE IF NOT EXISTS egress_ledger (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			sensitivity TEXT NOT NULL,
			model_slot TEXT NOT NULL,
			provider TEXT NOT NULL,
			tokens INTEGER NOT NULL,
			redaction_applied INTEGER NOT NULL DEFAULT 0,
			purpose TEXT NOT NULL,
			at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_egress_ledger_at ON egress_ledger(at DESC)`,

		`CREATE TABLE IF NOT EXISTS proactive_policy (
			policy_key TEXT PRIMARY KEY,
			dimension TEXT NOT NULL,
			value_json TEXT NOT NULL DEFAULT '{}',
			weight REAL NOT NULL DEFAULT 0.5,
			sample_count INTEGER NOT NULL DEFAULT 0,
			paused INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		)`,

		`CREATE TABLE IF NOT EXISTS budget_buckets (
			bucket TEXT PRIMARY KEY,
			daily_limit_tokens INTEGER NOT NULL,
			used_today_tokens INTEGER NOT NULL DEFAULT 0,
			window_day TEXT NOT NULL,
			paused_until INTEGER NOT NULL DEFAULT 0,
			pause_reason TEXT NOT NULL DEFAULT '',
			updated_at INTEGER NOT NULL
		)`,

		`CREATE TABLE IF NOT EXISTS proactive_cards (
			card_id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			title TEXT NOT NULL,
			summary TEXT NOT NULL,
			artifact_path TEXT NOT NULL DEFAULT '',
			handoff_space_id TEXT NOT NULL DEFAULT '',
			why_json TEXT NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'pending',
			expires_at INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_proactive_cards_status ON proactive_cards(status, created_at DESC)`,

		`CREATE TABLE IF NOT EXISTS memory_events (
			event_id TEXT PRIMARY KEY,
			seq INTEGER NOT NULL,
			prev_hash TEXT NOT NULL,
			payload_hash TEXT NOT NULL,
			chain_hash TEXT NOT NULL,
			kind TEXT NOT NULL,
			scope TEXT NOT NULL,
			provenance_tier TEXT NOT NULL,
			payload_json TEXT NOT NULL,
			deleted_at INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_events_seq ON memory_events(seq ASC)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_events_scope ON memory_events(scope, created_at DESC)`,

		`CREATE TABLE IF NOT EXISTS memory_facts (
			fact_id TEXT PRIMARY KEY,
			scope TEXT NOT NULL,
			attr_key TEXT NOT NULL,
			content TEXT NOT NULL,
			confidence REAL NOT NULL DEFAULT 0.8,
			valid_from INTEGER NOT NULL,
			valid_to INTEGER NOT NULL DEFAULT 0,
			superseded_by TEXT NOT NULL DEFAULT '',
			provenance_tier TEXT NOT NULL DEFAULT 'user_direct',
			shareable_to_agents INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_facts_active ON memory_facts(scope, attr_key, valid_to, valid_from DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_facts_shareable ON memory_facts(shareable_to_agents, valid_to)`,

		`CREATE TABLE IF NOT EXISTS memory_episodes (
			episode_id TEXT PRIMARY KEY,
			granularity TEXT NOT NULL,
			period_key TEXT NOT NULL,
			vault_path TEXT NOT NULL DEFAULT '',
			valence REAL NOT NULL DEFAULT 0,
			linked_intent_ids TEXT NOT NULL DEFAULT '[]',
			summary TEXT NOT NULL,
			source_event_ids TEXT NOT NULL DEFAULT '[]',
			generator_model TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_memory_episodes_period ON memory_episodes(granularity, period_key DESC)`,

		`CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts USING fts5(doc_id UNINDEXED, scope UNINDEXED, tokens, tokenize='unicode61')`,

		`CREATE TABLE IF NOT EXISTS memory_vectors (
			doc_id TEXT PRIMARY KEY,
			model_tag TEXT NOT NULL,
			dims INTEGER NOT NULL,
			vec BLOB NOT NULL,
			updated_at INTEGER NOT NULL
		)`,

		`CREATE TABLE IF NOT EXISTS cognitive_twin (
			aspect TEXT NOT NULL,
			key TEXT NOT NULL,
			value_json TEXT NOT NULL DEFAULT '{}',
			confidence REAL NOT NULL DEFAULT 0.5,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY(aspect, key)
		)`,

		`CREATE TABLE IF NOT EXISTS innerlife_state (
			emotion TEXT PRIMARY KEY,
			level REAL NOT NULL DEFAULT 0,
			last_trigger TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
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
