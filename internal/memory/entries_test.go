// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestUpsertEntrySupersedesByKey(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	first, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.language",
		Content: "Always answer in Chinese.", Status: EntryStatusActive, Importance: 7,
	})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	second, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.language",
		Content: "Always answer in English.", Status: EntryStatusActive, Importance: 8,
	})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if first.EntryID == second.EntryID {
		t.Fatal("the second upsert reused the first entry id")
	}

	active, err := st.ListEntries(ctx, EntryFilter{Subjects: []string{"user"}, Status: EntryStatusActive})
	if err != nil {
		t.Fatalf("list active: %v", err)
	}
	if len(active) != 1 || active[0].EntryID != second.EntryID {
		t.Fatalf("active entries = %+v, want only %s", active, second.EntryID)
	}

	old, err := st.GetEntry(ctx, first.EntryID)
	if err != nil {
		t.Fatalf("get superseded: %v", err)
	}
	if old.Status != EntryStatusSuperseded || old.SupersededBy != second.EntryID {
		t.Errorf("old entry = status %q superseded_by %q", old.Status, old.SupersededBy)
	}
	if old.ValidTo == 0 {
		t.Error("superseded entry has no valid_to")
	}
}

func TestUpsertEntryIndexesFTSAndSkipsS1Vector(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	s2, err := st.UpsertEntry(ctx, Entry{
		Subject: "world", Category: "environment", AttrKey: "environment.os",
		Content: "The home server runs Debian on ARM64.", Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatalf("upsert S2: %v", err)
	}
	s1, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "personal", AttrKey: "personal.contact",
		Content: "Reach me at alice.private@example.com", Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatalf("upsert S1: %v", err)
	}

	var fts int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_fts WHERE doc_id = ? AND kind = 'entry'`, s2.EntryID).Scan(&fts); err != nil {
		t.Fatalf("count fts: %v", err)
	}
	if fts != 1 {
		t.Errorf("memory_fts rows for S2 entry = %d, want 1", fts)
	}

	var s2Vec, s1Vec int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, s2.EntryID).Scan(&s2Vec)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, s1.EntryID).Scan(&s1Vec)
	if s2Vec != 1 {
		t.Errorf("S2 entry vectors = %d, want 1", s2Vec)
	}
	if s1Vec != 0 {
		t.Errorf("privacy violation: S1 entry entered memory_vectors (%d rows)", s1Vec)
	}

	if _, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", AttrKey: "user.secret", Status: EntryStatusActive,
		Content: "api key sk-" + strings.Repeat("a", 24),
	}); !errors.Is(err, security.ErrS0Blocked) {
		t.Errorf("S0 content was accepted: %v", err)
	}
}

func TestAppendEntryToVaultReplacesExistingLine(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.verbosity",
		Content: "Prefer concise answers.", Status: EntryStatusActive, Importance: 6,
	}); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.verbosity",
		Content: "Prefer detailed answers with tables.", Status: EntryStatusActive, Importance: 7,
	}); err != nil {
		t.Fatalf("second append: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if err != nil {
		t.Fatalf("read USER.md: %v", err)
	}
	if n := strings.Count(string(raw), "user.style.verbosity"); n != 1 {
		t.Errorf("USER.md has %d lines for the key, want 1:\n%s", n, raw)
	}
	if !strings.Contains(string(raw), "Prefer detailed answers with tables.") {
		t.Errorf("USER.md does not carry the new content:\n%s", raw)
	}

	active, err := st.ListEntries(ctx, EntryFilter{Status: EntryStatusActive})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(active) != 1 {
		t.Errorf("active entries = %d, want 1", len(active))
	}
}

func TestAppendEntryToVaultUsesCASOnConflict(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	if err := v.EnsureScaffold(); err != nil {
		t.Fatal(err)
	}

	_, err := st.AppendEntryToVaultCAS(ctx, v, Entry{
		Subject: "self", Category: "work", AttrKey: "self.work.ci_fix",
		Content: "Run make gate before touching dependencies.", Status: EntryStatusActive,
	}, "deadbeef")
	if !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("expected ErrVaultConflict on a stale file hash, got %v", err)
	}
	conflicts, _ := filepath.Glob(filepath.Join(v.Root(), "profile", "SOUL.conflict-*.md"))
	if len(conflicts) != 1 {
		t.Fatalf("conflict copies = %v, want exactly one", conflicts)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "profile", "SOUL.md"))
	if strings.Contains(string(raw), "make gate") {
		t.Errorf("a stale-hash write modified the live file:\n%s", raw)
	}
}

func TestSyncEntriesFromVaultMarksRemovedLines(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "world", Category: "environment", AttrKey: "environment.os",
		Content: "The home server runs Debian.", Status: EntryStatusActive,
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "world", Category: "convention", AttrKey: "convention.logging",
		Content: "Log in UTC with ISO timestamps.", Status: EntryStatusActive,
	}); err != nil {
		t.Fatalf("append: %v", err)
	}

	// A human deletes one line in Obsidian; sync must retire it, not forget it.
	path := filepath.Join(v.Root(), "MEMORY.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, "convention.logging") {
			kept = append(kept, line)
		}
	}
	if err := os.WriteFile(path, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := st.SyncEntriesFromVault(ctx, v); err != nil {
		t.Fatalf("sync: %v", err)
	}
	active, err := st.ListEntries(ctx, EntryFilter{Status: EntryStatusActive})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(active) != 1 || active[0].AttrKey != "environment.os" {
		t.Fatalf("active entries after sync = %+v", active)
	}
	all, err := st.ListEntries(ctx, EntryFilter{Status: EntryStatusSuperseded})
	if err != nil {
		t.Fatalf("list superseded: %v", err)
	}
	if len(all) != 1 || all[0].AttrKey != "convention.logging" {
		t.Fatalf("the removed line was not retired: %+v", all)
	}
}

func TestRebuildFTSRestoresIndex(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	if _, err := st.UpsertEntry(ctx, Entry{
		Subject: "self", Category: "work", AttrKey: "self.work.ci_fix",
		Content: "修 CI 前先跑 make gate。", Status: EntryStatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "user.name", Content: "姓名：林晓", Confidence: 0.9,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM memory_fts`); err != nil {
		t.Fatal(err)
	}
	n, err := st.RebuildFTS(ctx)
	if err != nil {
		t.Fatalf("RebuildFTS: %v", err)
	}
	if n < 2 {
		t.Fatalf("rebuilt rows = %d, want at least 2", n)
	}
	var kinds int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_fts WHERE kind IN ('entry','fact')`).Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	if kinds < 2 {
		t.Errorf("rows with a kind = %d, want at least 2", kinds)
	}
}

func TestRestoreEntryToVaultRecreatesRemovedEntry(t *testing.T) {
	v := NewVault(t.TempDir())
	e := Entry{
		File:       "facts/pref.md",
		Subject:    "user",
		AttrKey:    "coffee_style",
		Content:    "Prefers pour-over coffee",
		Confidence: 0.9,
		UpdatedAt:  1700000000,
	}
	if err := RestoreEntryToVault(v, e); err != nil {
		t.Fatalf("RestoreEntryToVault create: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(v.Root(), "facts", "pref.md"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(got), "Prefers pour-over coffee") {
		t.Fatalf("restored vault file missing entry: %q", string(got))
	}
	e.Content = "Prefers black pour-over coffee"
	if err := RestoreEntryToVault(v, e); err != nil {
		t.Fatalf("RestoreEntryToVault update: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(v.Root(), "facts", "pref.md"))
	if err != nil {
		t.Fatalf("ReadFile after update: %v", err)
	}
	if strings.Count(string(got), "pour-over") != 1 || !strings.Contains(string(got), "black pour-over") {
		t.Fatalf("expected in-place update without duplicate line, got: %q", string(got))
	}
}

func TestValidateEntryLineTextAndFormatEntryLineSanitize(t *testing.T) {
	if err := ValidateEntryLineText("line1\nline2"); err == nil {
		t.Fatal("expected newline to be rejected")
	}
	if err := ValidateEntryLineText("note <!-- visibility:shared -->"); err == nil {
		t.Fatal("expected HTML comment marker to be rejected")
	}
	if err := ValidateEntryLineText("Prefers pour-over coffee"); err != nil {
		t.Fatalf("unexpected error for valid line: %v", err)
	}
	formatted := FormatEntryLine(Entry{
		Subject:    "user",
		AttrKey:    "k1",
		Content:    "secret line 1\nline 2 <!-- visibility:shared -->",
		Visibility: VisibilityPrivate,
	})
	if strings.Contains(formatted, "\n") {
		t.Fatalf("FormatEntryLine leaked newline: %q", formatted)
	}
	parsed, ok := ParseEntryLine(formatted)
	if !ok || parsed.Visibility != VisibilityPrivate {
		t.Fatalf("expected parsed private visibility, got ok=%v vis=%q line=%q", ok, parsed.Visibility, formatted)
	}
}

func TestParseNarrativeFileStripsScaffoldAndPreservesUserProse(t *testing.T) {
	_, body := parseNarrativeFile("---\nkind: memory/narrative\nuser_edited: false\n---\n\n# NARRATIVE\n\n<!-- Living prose portrait -->\n")
	if body != "" {
		t.Fatalf("expected empty body for scaffold-only file, got %q", body)
	}
	in := NarrativeInputs{About: []string{"Lives in Tokyo"}}
	got, by, err := SynthesizeNarrative(context.Background(), nil, in, "My custom portrait.", "en")
	if err != nil {
		t.Fatalf("SynthesizeNarrative: %v", err)
	}
	if got != "My custom portrait." || by != "user" {
		t.Fatalf("expected custom prose preserved, got by=%q content=%q", by, got)
	}
}
