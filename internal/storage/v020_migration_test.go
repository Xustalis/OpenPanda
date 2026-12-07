// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMigrateV88AndPreV020Backup(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "openpanda.db")

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	// Simulate an existing v0.1.x database at schema version 87.
	if _, err := db.Exec(`PRAGMA user_version = 87`); err != nil {
		t.Fatalf("set v87: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE legacy_marker (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatalf("create marker: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO legacy_marker(id) VALUES('keep-me')`); err != nil {
		t.Fatalf("insert marker: %v", err)
	}

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate to v88: %v", err)
	}

	// Verify atomic backup was created.
	bakPath := dbPath + ".pre-v0.2.0.bak"
	if st, err := os.Stat(bakPath); err != nil || st.Size() == 0 {
		t.Fatalf("expected non-empty pre-v0.2.0 backup at %s: err=%v", bakPath, err)
	}

	// Verify key v0.2.0 tables and FTS5 exist.
	tables := []string{
		"action_grants", "commitment_ledger", "egress_ledger",
		"proactive_policy", "budget_buckets", "proactive_cards",
		"memory_events", "memory_facts", "memory_episodes",
		"memory_fts", "memory_vectors", "cognitive_twin", "innerlife_state",
		"intents", "decision_weights", "brain_lease",
	}
	for _, tbl := range tables {
		var name string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE name = ?`, tbl).Scan(&name); err != nil {
			t.Errorf("expected table %s after v88: %v", tbl, err)
		}
	}
}
