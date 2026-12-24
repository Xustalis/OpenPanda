// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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

	// Verify atomic backup was created with restrictive permissions.
	bakPath := dbPath + ".pre-v0.2.0.bak"
	st, err := os.Stat(bakPath)
	if err != nil || st.Size() == 0 {
		t.Fatalf("expected non-empty pre-v0.2.0 backup at %s: err=%v", bakPath, err)
	}
	if runtime.GOOS != "windows" {
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected backup mode 0600, got %o", perm)
		}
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

func TestMigrateV93BackfillsPreUpgradeRowsToPrivate(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v92.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()

	for _, m := range migrations {
		if m.Version > 92 {
			break
		}
		if err := m.Apply(db); err != nil {
			t.Fatalf("apply v%d: %v", m.Version, err)
		}
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, m.Version)); err != nil {
			t.Fatalf("set user_version=%d: %v", m.Version, err)
		}
	}

	if _, err := db.Exec(`INSERT INTO memory_entries(entry_id, file, line_no, subject, category, attr_key, content, status, shareable, updated_at)
		VALUES('ent-pre-0', 'user.md', 1, 'user', 'personal', 'k0', 'secret', 'active', 0, 100),
		      ('ent-pre-1', 'user.md', 2, 'user', 'personal', 'k1', 'shared?', 'active', 1, 101)`); err != nil {
		t.Fatalf("seed memory_entries: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO memory_events(event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, created_at)
		VALUES('ev-pre', 1, 'genesis', 'h', 'c', 'note', 'user', 'user_direct', '{"text":"legacy"}', 100)`); err != nil {
		t.Fatalf("seed memory_events: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO memory_facts(fact_id, scope, attr_key, content, valid_from, shareable_to_agents, updated_at)
		VALUES('fact-pre', 'user', 'k', 'legacy fact', 100, 0, 100)`); err != nil {
		t.Fatalf("seed memory_facts: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO memory_episodes(episode_id, granularity, period_key, summary, created_at)
		VALUES('ep-pre', 'daily', '2026-01-01', 'legacy ep', 100)`); err != nil {
		t.Fatalf("seed memory_episodes: %v", err)
	}

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate from v92: %v", err)
	}

	for _, q := range []string{
		`SELECT visibility FROM memory_entries WHERE entry_id = 'ent-pre-0'`,
		`SELECT visibility FROM memory_entries WHERE entry_id = 'ent-pre-1'`,
		`SELECT visibility FROM memory_events WHERE event_id = 'ev-pre'`,
		`SELECT visibility FROM memory_facts WHERE fact_id = 'fact-pre'`,
		`SELECT visibility FROM memory_episodes WHERE episode_id = 'ep-pre'`,
	} {
		var vis string
		if err := db.QueryRow(q).Scan(&vis); err != nil {
			t.Fatalf("query %q: %v", q, err)
		}
		if vis != "private" {
			t.Fatalf("%q: want private, got %q", q, vis)
		}
	}
}

func TestMigrateV100CreatesHotPathIndexes(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "v100.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	want := []string{
		"idx_peer_consents_entry_peer",
		"idx_peer_consents_expires",
		"idx_partner_push_sent_created",
		"idx_partner_push_event_rev",
		"idx_partner_jobs_expires",
		"idx_delivery_ledger_by_at",
		"idx_peer_notes_ttl",
		"idx_curiosity_threads_status",
	}
	for _, idx := range want {
		var name string
		if err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&name); err != nil {
			t.Errorf("expected V100 index %s: %v", idx, err)
		}
	}
	// Idempotency check.
	if err := migrateV100(db); err != nil {
		t.Fatalf("re-running migrateV100 failed: %v", err)
	}
}
