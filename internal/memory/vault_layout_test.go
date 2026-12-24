// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureScaffoldCreatesCuratedLayout(t *testing.T) {
	root := t.TempDir()
	v := NewVault(root)
	if err := v.EnsureScaffold(); err != nil {
		t.Fatalf("EnsureScaffold: %v", err)
	}
	for _, rel := range []string{
		"profile/USER.md", "profile/SOUL.md", "profile/WORLDVIEW.md",
		"profile/TASTE.md", "profile/RELATIONSHIP.md", "profile/NARRATIVE.md",
		"MEMORY.md", "projects", "episodes/daily", "unresolved",
	} {
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			t.Errorf("missing %s: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "facts")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("facts/ must not be scaffolded (nothing writes it): err=%v", err)
	}
}

func TestMigrateVaultLayoutMovesNarrative(t *testing.T) {
	root := t.TempDir()
	legacy := "---\nkind: memory/narrative\nuser_edited: false\n---\n\n你是一个安静但有主见的搭档。\n"
	if err := os.WriteFile(filepath.Join(root, "MEMORY.md"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateVaultLayout(root); err != nil {
		t.Fatalf("MigrateVaultLayout: %v", err)
	}
	moved, err := os.ReadFile(filepath.Join(root, "profile", "NARRATIVE.md"))
	if err != nil {
		t.Fatalf("read moved narrative: %v", err)
	}
	if string(moved) != legacy {
		t.Errorf("moved content = %q, want %q", moved, legacy)
	}
	if _, err := os.Stat(filepath.Join(root, "MEMORY.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("legacy MEMORY.md should be gone: err=%v", err)
	}
}

func TestMigrateVaultLayoutKeepsUserAuthoredMemoryMD(t *testing.T) {
	root := t.TempDir()
	authored := "---\nkind: curated/world\n---\n\n- 服务器是 Debian。\n"
	if err := os.WriteFile(filepath.Join(root, "MEMORY.md"), []byte(authored), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateVaultLayout(root); err != nil {
		t.Fatalf("MigrateVaultLayout: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "MEMORY.md"))
	if err != nil {
		t.Fatalf("user-authored MEMORY.md was removed: %v", err)
	}
	if string(got) != authored {
		t.Errorf("MEMORY.md changed: %q", got)
	}
}

func TestMigrateVaultLayoutIsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "profile"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := "---\nkind: memory/narrative\n---\n\n旧画像。\n"
	if err := os.WriteFile(filepath.Join(root, "MEMORY.md"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateVaultLayout(root); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(root, "profile", "NARRATIVE.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := MigrateVaultLayout(root); err != nil {
		t.Fatalf("second run: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(root, "profile", "NARRATIVE.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("second run changed the narrative: %q -> %q", before, after)
	}
}

func TestCuratedPathMapping(t *testing.T) {
	v := NewVault(t.TempDir())
	cases := []struct {
		subject, category, want string
	}{
		{"user", "preference", "profile/USER.md"},
		{"self", "taste", "profile/TASTE.md"},
		{"self", "belief", "profile/WORLDVIEW.md"},
		{"self", "relationship", "profile/RELATIONSHIP.md"},
		{"self", "work", "profile/SOUL.md"},
		{"self", "voice", "profile/SOUL.md"},
		{"world", "environment", "MEMORY.md"},
		{"project:demo", "project", "projects/demo/MEMORY.md"},
	}
	for _, c := range cases {
		got, err := v.CuratedPath(c.subject, c.category)
		if err != nil {
			t.Errorf("CuratedPath(%q, %q): %v", c.subject, c.category, err)
			continue
		}
		if got != filepath.Join(v.Root(), filepath.FromSlash(c.want)) {
			t.Errorf("CuratedPath(%q, %q) = %q, want %q", c.subject, c.category, got, c.want)
		}
	}
	if _, err := v.CuratedPath("team", ""); err == nil {
		t.Error("CuratedPath accepted an unknown subject")
	}
}

func TestReadNarrativeFallsBackToLegacyPath(t *testing.T) {
	root := t.TempDir()
	legacy := "---\nkind: memory/narrative\n---\n\n旧画像仍在根目录。\n"
	if err := os.WriteFile(filepath.Join(root, "MEMORY.md"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := NewVault(root).ReadNarrative()
	if err != nil {
		t.Fatalf("ReadNarrative: %v", err)
	}
	if doc.Content != "旧画像仍在根目录。" {
		t.Errorf("content = %q", doc.Content)
	}
}
