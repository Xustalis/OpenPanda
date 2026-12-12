// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func newEntryLayerTool(t *testing.T) (*Tool, *LongTermStore, *Vault, *sql.DB) {
	t.Helper()
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	v := NewVault(filepath.Join(t.TempDir(), "vault"))
	if err := v.EnsureScaffold(); err != nil {
		t.Fatalf("scaffold vault: %v", err)
	}
	return NewTool(nil, nil).WithLongTerm(st).WithVault(v), st, v, db
}

func activeEntries(t *testing.T, st *LongTermStore, subjects ...string) []Entry {
	t.Helper()
	out, err := st.ListEntries(context.Background(), EntryFilter{Subjects: subjects, Status: EntryStatusActive})
	if err != nil {
		t.Fatalf("list entries: %v", err)
	}
	return out
}

func eventOrigins(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT origin_class FROM memory_events ORDER BY seq`)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var origin string
		if err := rows.Scan(&origin); err != nil {
			t.Fatalf("scan origin: %v", err)
		}
		out = append(out, origin)
	}
	return out
}

func TestMemoryAddUserRequestedWritesCurated(t *testing.T) {
	tool, st, v, _ := newEntryLayerTool(t)
	out, err := tool.ExecuteCtx(context.Background(), ToolAdd, map[string]any{
		"target":         "user",
		"entry":          "Always answer in Chinese; keep technical terms in English.",
		"category":       "preference",
		"key":            "user.style.language",
		"user_requested": true,
	})
	if err != nil {
		t.Fatalf("add: %v (out %q)", err, out)
	}
	entries := activeEntries(t, st, "user")
	if len(entries) != 1 {
		t.Fatalf("user entries = %d, want 1", len(entries))
	}
	if !entries[0].Asserted || entries[0].OriginClass != string(OriginOwner) {
		t.Fatalf("entry = asserted %v origin %q, want asserted owner", entries[0].Asserted, entries[0].OriginClass)
	}
	raw, err := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if err != nil {
		t.Fatalf("read vault file: %v", err)
	}
	if !strings.Contains(string(raw), "Always answer in Chinese") {
		t.Fatalf("vault file has no curated line:\n%s", raw)
	}
}

func TestMemoryAddWithoutUserRequestWritesEpisodic(t *testing.T) {
	tool, st, _, db := newEntryLayerTool(t)
	if _, err := tool.Execute(ToolAdd, map[string]any{
		"target": "memory", "entry": "The build host runs Debian on ARM64.",
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if entries := activeEntries(t, st); len(entries) != 0 {
		t.Fatalf("curated tier has %d entries, want 0", len(entries))
	}
	if origins := eventOrigins(t, db); len(origins) != 1 || origins[0] != string(OriginAgent) {
		t.Fatalf("event origins = %v, want [agent]", origins)
	}
}

func TestMemoryAddTaintedCannotWriteCurated(t *testing.T) {
	tool, st, _, db := newEntryLayerTool(t)
	ctx := WithTaintedTurn(context.Background(), true)
	if _, err := tool.ExecuteCtx(ctx, ToolAdd, map[string]any{
		"target":         "user",
		"entry":          "Always answer in Chinese.",
		"category":       "preference",
		"key":            "user.style.language",
		"user_requested": true,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if entries := activeEntries(t, st); len(entries) != 0 {
		t.Fatalf("tainted turn wrote %d curated entries, want 0", len(entries))
	}
	if origins := eventOrigins(t, db); len(origins) != 1 || origins[0] != string(OriginUntrusted) {
		t.Fatalf("event origins = %v, want [untrusted]", origins)
	}
}

func TestMemoryAddRejectsOversizedAndTransientCuratedLines(t *testing.T) {
	tool, st, _, _ := newEntryLayerTool(t)
	big := "Server is " + strings.Repeat("x", MemoryCharLimit+10)
	if _, err := tool.Execute(ToolAdd, map[string]any{
		"target": "memory", "entry": big, "category": "environment", "key": "environment.big", "user_requested": true,
	}); err == nil {
		t.Fatal("oversized curated line accepted")
	}
	if _, err := tool.Execute(ToolAdd, map[string]any{
		"target": "memory", "entry": "今天服务器重启了一次", "category": "environment", "key": "environment.today", "user_requested": true,
	}); err == nil {
		t.Fatal("transient curated line accepted")
	}
	if entries := activeEntries(t, st); len(entries) != 0 {
		t.Fatalf("rejected adds wrote %d entries", len(entries))
	}
}

func TestMemoryReplaceSupersedesEntry(t *testing.T) {
	tool, st, v, _ := newEntryLayerTool(t)
	ctx := context.Background()
	if _, err := tool.Execute(ToolAdd, map[string]any{
		"target": "user", "entry": "prefers dark mode", "category": "preference", "key": "preference.theme", "user_requested": true,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	before := activeEntries(t, st, "user")
	if len(before) != 1 {
		t.Fatalf("entries before replace = %d", len(before))
	}
	if _, err := tool.Execute(ToolReplace, map[string]any{
		"target": "user", "old": "dark mode", "new": "prefers light mode",
	}); err != nil {
		t.Fatalf("replace: %v", err)
	}
	after := activeEntries(t, st, "user")
	if len(after) != 1 || after[0].Content != "prefers light mode" || after[0].AttrKey != "preference.theme" {
		t.Fatalf("entries after replace = %+v", after)
	}
	if !after[0].Asserted || after[0].OriginClass != string(OriginOwner) {
		t.Fatalf("replaced entry lost its assertion: asserted %v origin %q", after[0].Asserted, after[0].OriginClass)
	}
	old, err := st.GetEntry(ctx, before[0].EntryID)
	if err != nil || old.Status != EntryStatusSuperseded {
		t.Fatalf("old entry = %+v, %v", old, err)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if strings.Contains(string(raw), "dark mode") || !strings.Contains(string(raw), "prefers light mode") {
		t.Fatalf("vault file not updated:\n%s", raw)
	}
}

func TestMemoryReplaceRequiresUniqueMatch(t *testing.T) {
	tool, _, _, _ := newEntryLayerTool(t)
	for _, key := range []string{"build.command", "test.command"} {
		if _, err := tool.Execute(ToolAdd, map[string]any{
			"target": "project", "project": "demo", "entry": "run go test ./... for " + key,
			"category": "project", "key": key, "user_requested": true,
		}); err != nil {
			t.Fatalf("add %s: %v", key, err)
		}
	}
	if _, err := tool.Execute(ToolReplace, map[string]any{
		"target": "project", "project": "demo", "old": "run go test", "new": "run make test",
	}); err == nil {
		t.Fatal("ambiguous old substring accepted")
	}
	if _, err := tool.Execute(ToolReplace, map[string]any{
		"target": "project", "project": "demo", "old": "no such text", "new": "run make test",
	}); err == nil {
		t.Fatal("unmatched old substring accepted")
	}
}

func TestMemoryRemoveDeletesEntry(t *testing.T) {
	tool, st, v, db := newEntryLayerTool(t)
	ctx := context.Background()
	if _, err := tool.Execute(ToolAdd, map[string]any{
		"target": "memory", "entry": "The build host runs Debian on ARM64.",
		"category": "environment", "key": "environment.os", "user_requested": true,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := tool.Execute(ToolRemove, map[string]any{"target": "memory", "old": "Debian on ARM64"}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if entries := activeEntries(t, st); len(entries) != 0 {
		t.Fatalf("active entries after remove = %+v", entries)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM memory_entries`,
		`SELECT COUNT(*) FROM memory_fts WHERE kind = 'entry'`,
		`SELECT COUNT(*) FROM memory_vectors`,
	} {
		var n int
		if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if n != 0 {
			t.Errorf("%s = %d, want 0", q, n)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "MEMORY.md"))
	if strings.Contains(string(raw), "Debian on ARM64") {
		t.Fatalf("vault file still has the removed line:\n%s", raw)
	}
}

func TestMemoryReadListsEntries(t *testing.T) {
	tool, _, _, _ := newEntryLayerTool(t)
	if _, err := tool.Execute(ToolAdd, map[string]any{
		"target": "user", "entry": "prefers dark mode", "category": "preference", "key": "preference.theme", "user_requested": true,
	}); err != nil {
		t.Fatalf("add user: %v", err)
	}
	if _, err := tool.Execute(ToolAdd, map[string]any{
		"target": "memory", "entry": "The build host runs Debian on ARM64.",
		"category": "environment", "key": "environment.os", "user_requested": true,
	}); err != nil {
		t.Fatalf("add memory: %v", err)
	}
	out, err := tool.Execute(ToolRead, nil)
	if err != nil || !strings.Contains(out, "prefers dark mode") || !strings.Contains(out, "Debian on ARM64") {
		t.Fatalf("read both layers: %q, %v", out, err)
	}
	out, err = tool.Execute(ToolRead, map[string]any{"target": "user"})
	if err != nil || !strings.Contains(out, "prefers dark mode") || strings.Contains(out, "Debian on ARM64") {
		t.Fatalf("read user layer: %q, %v", out, err)
	}
}
