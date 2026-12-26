// SPDX-License-Identifier: AGPL-3.0-or-later

package defense

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// docs/design/execution-and-defense.md: only files under the declared scope roots are parked — the shadow
// preserves what arbitration fought over, not the whole machine.
func TestSaveShadowScopedOnly(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "src/a.go", "agent edit")
	write(t, dir, "src/b.go", "agent edit")
	write(t, dir, "docs/readme.md", "unrelated")
	write(t, dir, "node_modules/pkg/x.js", "vendored")
	if err := SaveShadow(dir, "t1", []string{"src"}); err != nil {
		t.Fatalf("SaveShadow: %v", err)
	}
	root := ShadowRoot(dir, "t1")
	if got := read(t, root, "src/a.go"); got != "agent edit" {
		t.Fatalf("shadow a.go = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "docs")); !os.IsNotExist(err) {
		t.Fatal("unscoped docs/ leaked into shadow")
	}
	if _, err := os.Stat(filepath.Join(root, "node_modules")); !os.IsNotExist(err) {
		t.Fatal("pruned dir leaked into shadow")
	}
}

// Merge: untouched paths return verbatim; paths the winner rewrote stay with
// the winner and are reported as conflicts.
func TestMergeShadowRestoresAndConflicts(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "src/ours.go", "ours v1")
	write(t, dir, "src/mine.go", "mine v1")
	write(t, dir, "src/deleted.go", "winner will delete")
	if err := SaveShadow(dir, "t1", []string{"src"}); err != nil {
		t.Fatalf("SaveShadow: %v", err)
	}
	// The winner's turn: rewrite ours.go, leave mine.go, delete deleted.go.
	write(t, dir, "src/ours.go", "winner v2")
	if err := os.Remove(filepath.Join(dir, "src", "deleted.go")); err != nil {
		t.Fatal(err)
	}
	restored, conflicts, err := MergeShadow(dir, "t1")
	if err != nil {
		t.Fatalf("MergeShadow: %v", err)
	}
	if len(restored) != 1 || restored[0] != "src/deleted.go" {
		t.Fatalf("restored = %v, want [src/deleted.go]", restored)
	}
	if len(conflicts) != 1 || conflicts[0] != "src/ours.go" {
		t.Fatalf("conflicts = %v, want [src/ours.go]", conflicts)
	}
	if got := read(t, dir, "src/ours.go"); got != "winner v2" {
		t.Fatalf("conflicted file = %q, want winner's bytes kept", got)
	}
	if got := read(t, dir, "src/mine.go"); got != "mine v1" {
		t.Fatalf("untouched file = %q", got)
	}
	// Conflicts must preserve the shadow dir so conflicted bytes are not lost.
	if _, err := os.Stat(ShadowRoot(dir, "t1")); err != nil {
		t.Fatalf("shadow dir must survive conflict merge, stat err=%v", err)
	}
}

func TestMergeShadowDeletesWhenClean(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "src/clean.go", "clean v1")
	if err := SaveShadow(dir, "t-clean", []string{"src"}); err != nil {
		t.Fatalf("SaveShadow: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "src", "clean.go")); err != nil {
		t.Fatal(err)
	}
	restored, conflicts, err := MergeShadow(dir, "t-clean")
	if err != nil {
		t.Fatalf("MergeShadow: %v", err)
	}
	if len(conflicts) != 0 || len(restored) != 1 || restored[0] != "src/clean.go" {
		t.Fatalf("unexpected clean merge: restored=%v conflicts=%v", restored, conflicts)
	}
	if _, err := os.Stat(ShadowRoot(dir, "t-clean")); !os.IsNotExist(err) {
		t.Fatal("shadow dir not deleted after clean merge")
	}
}

func TestMergeShadowNoShadowIsNoop(t *testing.T) {
	dir := t.TempDir()
	restored, conflicts, err := MergeShadow(dir, "ghost")
	if err != nil || len(restored) != 0 || len(conflicts) != 0 {
		t.Fatalf("empty merge = %v %v %v", restored, conflicts, err)
	}
}

func TestSaveShadowNoScopeIsNoop(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.txt", "x")
	if err := SaveShadow(dir, "t1", nil); err != nil {
		t.Fatalf("SaveShadow: %v", err)
	}
	if _, err := os.Stat(ShadowRoot(dir, "t1")); !os.IsNotExist(err) {
		t.Fatal("scope-less task parked a shadow anyway")
	}
}

func TestMergeShadowRejectsSymlinks(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "escape.txt")
	write(t, dir, "sub/file.txt", "saved")
	if err := SaveShadow(dir, "t1", []string{"sub"}); err != nil {
		t.Fatalf("SaveShadow: %v", err)
	}
	// Replace live file with dangling symlink pointing outside workDir.
	if err := os.Remove(filepath.Join(dir, "sub", "file.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "sub", "file.txt")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := MergeShadow(dir, "t1"); err == nil {
		t.Fatal("MergeShadow followed dangling symlink at live path")
	}
	if _, err := os.Lstat(target); err == nil {
		t.Fatal("MergeShadow wrote outside workDir via dangling symlink")
	}
	// Replace parent dir with symlink pointing outside workDir.
	if err := os.RemoveAll(filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := MergeShadow(dir, "t1"); err == nil {
		t.Fatal("MergeShadow followed symlinked parent dir")
	}
	// Symlinked .panda-shadow directory must be rejected too.
	dir2 := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir2, shadowDir)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := MergeShadow(dir2, "t1"); err == nil {
		t.Fatal("MergeShadow accepted symlinked .panda-shadow")
	}
}
