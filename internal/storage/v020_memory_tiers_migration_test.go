// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func tableColumns(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		t.Fatalf("table_info(%s): %v", table, err)
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("table_info(%s) rows: %v", table, err)
	}
	return cols
}

func TestMigrateV92CreatesEntriesAndOriginColumns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "openpanda.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	if err := Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version < 92 {
		t.Fatalf("user_version = %d, want >= 92", version)
	}

	entries := tableColumns(t, db, "memory_entries")
	for _, col := range []string{
		"entry_id", "file", "line_no", "subject", "category", "attr_key", "content",
		"status", "observed_at", "superseded_by", "importance", "triggers",
		"project_keys", "origin_class", "session_kind", "source_ids", "content_sha256",
		"confidence", "shareable", "valid_from", "valid_to", "asserted",
		"recall_count", "last_recalled_at", "updated_at",
	} {
		if !entries[col] {
			t.Errorf("memory_entries is missing column %q", col)
		}
	}

	events := tableColumns(t, db, "memory_events")
	for _, col := range []string{"origin_class", "session_kind", "subject"} {
		if !events[col] {
			t.Errorf("memory_events is missing column %q", col)
		}
	}

	if !tableColumns(t, db, "memory_episodes")["source_entry_ids"] {
		t.Error("memory_episodes is missing column source_entry_ids")
	}

	lineage := tableColumns(t, db, "memory_import_lineage")
	for _, col := range []string{"event_id", "imported_from", "original_chain_hash", "original_payload_hash", "imported_at"} {
		if !lineage[col] {
			t.Errorf("memory_import_lineage is missing column %q", col)
		}
	}

	if !tableColumns(t, db, "memory_fts")["kind"] {
		t.Error("memory_fts is missing the kind column")
	}
}
