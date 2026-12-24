// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestForgetFactsMatchingScopedIsolatesSubjectsAndPrivate(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	// Facts in different scopes with the same needle.
	for _, sc := range []string{"user", "world", "project:alpha", "project:beta"} {
		if _, err := st.UpsertFact(ctx, LongTermFact{
			Scope: sc, AttrKey: "note." + sc, Content: "sharedtoken in " + sc,
			ProvenanceTier: "user_direct", Visibility: VisibilityPersonalCircle,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Private fact in project:alpha must survive includePrivate=false.
	if _, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "project:alpha", AttrKey: "note.priv", Content: "sharedtoken secret diary",
		ProvenanceTier: "user_direct", Visibility: VisibilityPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	// Curated entries across subjects plus private entry in user.
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", AttrKey: "user.pub", Content: "sharedtoken public user pref",
		Status: EntryStatusActive, OriginClass: string(OriginOwner),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", AttrKey: "user.priv", Content: "sharedtoken private user note",
		Status: EntryStatusActive, OriginClass: string(OriginOwner), Visibility: VisibilityPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "world", AttrKey: "world.pub", Content: "sharedtoken world fact",
		Status: EntryStatusActive, OriginClass: string(OriginOwner),
	}); err != nil {
		t.Fatal(err)
	}

	// Remove scoped strictly to project:alpha, includePrivate=false.
	removed, err := st.ForgetFactsMatchingScoped(ctx, "sharedtoken", v, []string{"project:alpha"}, false)
	if err != nil {
		t.Fatalf("ForgetFactsMatchingScoped: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only non-private project:alpha fact)", removed)
	}

	// Verify private fact, other scopes, and curated entries are untouched.
	var alphaPriv, otherFacts, activeEntries int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_facts WHERE valid_to = 0 AND scope = 'project:alpha' AND visibility = 'private'`).Scan(&alphaPriv)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_facts WHERE valid_to = 0 AND scope != 'project:alpha'`).Scan(&otherFacts)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_entries WHERE status = 'active'`).Scan(&activeEntries)
	if alphaPriv != 1 || otherFacts != 3 || activeEntries != 3 {
		t.Fatalf("unexpected remaining rows: alphaPriv=%d otherFacts=%d activeEntries=%d", alphaPriv, otherFacts, activeEntries)
	}

	// Tool.remove targeting user with legacy Hermes store nil must delete only
	// non-private user entries/facts, preserving user private and world entries.
	tool := NewTool(nil, nil).WithLongTerm(st).WithVault(v)
	_, _ = tool.remove(ctx, map[string]any{"target": "user", "old": "sharedtoken"})
	var userPub, userPriv, worldPub int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_entries WHERE status = 'active' AND attr_key = 'user.pub'`).Scan(&userPub)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_entries WHERE status = 'active' AND attr_key = 'user.priv'`).Scan(&userPriv)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_entries WHERE status = 'active' AND attr_key = 'world.pub'`).Scan(&worldPub)
	if userPub != 0 || userPriv != 1 || worldPub != 1 {
		t.Fatalf("Tool.remove violated scope/privacy: userPub=%d userPriv=%d worldPub=%d", userPub, userPriv, worldPub)
	}
}

func TestForgetFactsMatchingScopedRefusesNonPrimaryWithVault(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	e, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", AttrKey: "user.keep", Content: "removable phrase here",
		Status: EntryStatusActive, OriginClass: string(OriginOwner),
	})
	if err != nil {
		t.Fatal(err)
	}
	st.SetPrimaryFunc(func() bool { return false })
	defer st.SetPrimaryFunc(nil)

	removed, err := st.ForgetFactsMatchingScoped(ctx, "removable", v, []string{"user"}, false)
	if !errors.Is(err, ErrNotPrimaryBrain) {
		t.Fatalf("expected ErrNotPrimaryBrain, got removed=%d err=%v", removed, err)
	}
	if removed != 0 {
		t.Fatalf("expected 0 removed on non-primary, got %d", removed)
	}
	var active int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_entries WHERE entry_id = ? AND status = 'active'`, e.EntryID).Scan(&active); err != nil || active != 1 {
		t.Fatalf("non-primary mutated DB entry: active=%d err=%v", active, err)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), filepath.FromSlash(e.File)))
	if !strings.Contains(string(raw), "removable phrase here") {
		t.Fatalf("non-primary mutated Vault file:\n%s", raw)
	}
}

func TestForgetFactsMatchingScopedPaginatesPast500AndSkipsVaultRows(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	// Seed 505 Vault-backed entries (skipped when v == nil) plus 2 DB-only
	// entries matching the needle, ensuring pagination completes without looping.
	for i := 0; i < 505; i++ {
		if _, err := st.UpsertEntry(ctx, Entry{
			EntryID: "ent-a-" + strconv.Itoa(i), File: "MEMORY.md",
			Subject: "world", AttrKey: "w." + strconv.Itoa(i), Content: "pagetarget vault item",
			Status: EntryStatusActive,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := st.UpsertEntry(ctx, Entry{
			EntryID: "ent-z-" + strconv.Itoa(i), File: "",
			Subject: "world", AttrKey: "wz." + strconv.Itoa(i), Content: "pagetarget db-only item",
			Status: EntryStatusActive,
		}); err != nil {
			t.Fatal(err)
		}
	}

	removed, err := st.ForgetFactsMatchingScoped(ctx, "pagetarget", nil, []string{"world"}, false)
	if err != nil {
		t.Fatalf("ForgetFactsMatchingScoped: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2 db-only entries past 500 skipped vault rows", removed)
	}
	_ = v
}
