// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// A replica may read the curated tier and index it; it may not write it.
func TestReplicaCannotWriteCurated(t *testing.T) {
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t))
	st.SetPrimaryFunc(func() bool { return false })
	vault := NewVault(t.TempDir())
	if err := vault.EnsureScaffold(); err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	path := filepath.Join(vault.Root(), "MEMORY.md")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	_, err = st.AppendEntryToVault(ctx, vault, Entry{
		Subject: "world", Category: "environment", AttrKey: "environment.os",
		Content: "The home server runs Debian.", Status: EntryStatusActive,
	})
	if !errors.Is(err, ErrNotPrimaryBrain) {
		t.Fatalf("AppendEntryToVault on a replica = %v, want ErrNotPrimaryBrain", err)
	}
	_, err = st.AppendEntryToVaultCAS(ctx, vault, Entry{
		Subject: "world", AttrKey: "environment.os", Content: "The home server runs Debian.", Status: EntryStatusActive,
	}, "deadbeef")
	if !errors.Is(err, ErrNotPrimaryBrain) {
		t.Fatalf("AppendEntryToVaultCAS on a replica = %v, want ErrNotPrimaryBrain", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatalf("the replica changed a curated file:\n%s", after)
	}
	if entries, _ := st.ListEntries(ctx, EntryFilter{Status: EntryStatusActive}); len(entries) != 0 {
		t.Fatalf("the replica indexed %d entries it was refused", len(entries))
	}

	// Reading is unaffected: a file the primary wrote is still indexed here.
	if err := os.WriteFile(path, append(before, []byte("- 服务器是 Debian <!-- subject:world key:environment.os status:active -->\n")...), 0o600); err != nil {
		t.Fatalf("write pulled file: %v", err)
	}
	if _, err := st.SyncEntriesFromVault(ctx, vault); err != nil {
		t.Fatalf("sync on replica: %v", err)
	}
	if entries, _ := st.ListEntries(ctx, EntryFilter{Status: EntryStatusActive}); len(entries) != 1 {
		t.Fatalf("the replica did not index the pulled file: %+v", entries)
	}
}

// The consolidator is the curated tier's only regular writer. On a replica it
// does nothing at all — no candidates read, no model called.
func TestReplicaConsolidatorIsNoop(t *testing.T) {
	ctx := context.Background()
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		t.Fatal("the consolidation model must not be called on a replica")
		return "", nil
	}}
	c := NewConsolidator(db, NewVault(t.TempDir()), stub, "test-model")
	c.SetPrimaryFunc(func() bool { return false })

	rep, err := c.Sweep(ctx)
	if !errors.Is(err, ErrNotPrimaryBrain) {
		t.Fatalf("Sweep on a replica = %v, want ErrNotPrimaryBrain", err)
	}
	if stub.calls != 0 || rep.Candidates != 0 || len(rep.Promoted) != 0 {
		t.Fatalf("replica sweep did work: calls=%d report=%+v", stub.calls, rep)
	}

	// The same consolidator, told it is the primary, consolidates.
	stub = &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", userFileWith(entryLine("user", "user.style.structure", "Always give the conclusion first."))), nil
	}}
	c = NewConsolidator(db, NewVault(t.TempDir()), stub, "test-model")
	c.SetPrimaryFunc(func() bool { return true })
	if _, err := c.Sweep(ctx); err != nil {
		t.Fatalf("Sweep on the primary: %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("primary sweep called the model %d times, want 1", stub.calls)
	}
}

// A replica that pulled an older version and was edited by hand in between
// takes the primary's version. Only the primary keeps a conflict copy.
func TestReplicaVaultSyncDoesNotCreateConflicts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	remote := "# MEMORY\n\n- The primary's line <!-- subject:world key:world.a status:active -->\n"
	t.Cleanup(func() { SetDefaultPrimaryFunc(nil) })

	apply := func(t *testing.T, replica bool) (root, content string, applied int, conflicts []string) {
		t.Helper()
		db := testdb.Open(t)
		root = t.TempDir()
		target := filepath.Join(root, "MEMORY.md")
		local := "# MEMORY\n\n- a line edited on this machine <!-- subject:world key:world.a status:active -->\n"
		if err := os.WriteFile(target, []byte(local), 0o600); err != nil {
			t.Fatalf("write local: %v", err)
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO vault_sync_state(rel_path, synced_sha256, synced_epoch, updated_at) VALUES(?, ?, 1, ?)`,
			"MEMORY.md", sha256Hex([]byte("# MEMORY\n\n- an older synced version\n")), now.Unix()); err != nil {
			t.Fatalf("seed baseline: %v", err)
		}
		if replica {
			SetDefaultPrimaryFunc(func() bool { return false })
		} else {
			SetDefaultPrimaryFunc(nil)
		}
		applied, conflicts, _, err := ApplyVaultFilesCAS(ctx, db, root, nil, 1,
			[]VaultFilePayload{{RelPath: "MEMORY.md", Content: remote, SHA256: sha256Hex([]byte(remote))}}, nil, now)
		if err != nil {
			t.Fatalf("ApplyVaultFilesCAS: %v", err)
		}
		got, _ := os.ReadFile(target)
		return root, string(got), applied, conflicts
	}

	root, got, applied, conflicts := apply(t, true)
	if got != remote || applied != 1 || len(conflicts) != 0 {
		t.Fatalf("replica: file=%q applied=%d conflicts=%v, want the primary's version", got, applied, conflicts)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".conflict-sync-") {
			t.Fatalf("the replica wrote a conflict copy: %s", e.Name())
		}
	}

	root, got, applied, conflicts = apply(t, false)
	if got == remote || applied != 0 || len(conflicts) != 1 {
		t.Fatalf("primary: file=%q applied=%d conflicts=%v, want the local edit kept and a conflict copy", got, applied, conflicts)
	}
	entries, _ = os.ReadDir(root)
	kept := false
	for _, e := range entries {
		if strings.Contains(e.Name(), ".conflict-sync-") {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("the primary did not keep a conflict copy: %v", entries)
	}
}

// The Hermes migration writes the curated tier too, so it is a no-op on a
// replica rather than a start-up error.
func TestReplicaHermesMigrationIsNoop(t *testing.T) {
	dir := t.TempDir()
	h := NewHermes(dir)
	if err := h.SaveUser(MemFile{Entries: []string{"用户偏好中文回答"}}); err != nil {
		t.Fatalf("save USER.md: %v", err)
	}
	st := NewLongTermStore(testdb.Open(t))
	st.SetPrimaryFunc(func() bool { return false })
	vault := NewVault(t.TempDir())
	n, err := MigrateHermesToVault(context.Background(), st, vault, dir)
	if err != nil || n != 0 {
		t.Fatalf("MigrateHermesToVault on a replica = %d, %v; want 0, nil", n, err)
	}
	if entries, _ := st.ListEntries(context.Background(), EntryFilter{Status: EntryStatusActive}); len(entries) != 0 {
		t.Fatalf("the replica migrated %d entries", len(entries))
	}
}
