// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestMigrateHermesToVaultMovesEntries(t *testing.T) {
	dir := t.TempDir()
	h := NewHermes(dir)
	if err := h.SaveUser(MemFile{Entries: []string{"用户偏好中文回答", "姓名：张三", "我住在上海"}}); err != nil {
		t.Fatalf("save USER.md: %v", err)
	}
	if err := h.SaveMemory(MemFile{Entries: []string{"Server is Debian on ARM64", "全局约定：提交信息用英文祈使句"}}); err != nil {
		t.Fatalf("save MEMORY.md: %v", err)
	}
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t))
	v := NewVault(filepath.Join(t.TempDir(), "vault"))

	n, err := MigrateHermesToVault(ctx, st, v, dir)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if n != 5 {
		t.Fatalf("migrated %d entries, want 5", n)
	}
	if got := activeEntries(t, st, "user"); len(got) != 3 {
		t.Fatalf("user entries = %d, want 3: %+v", len(got), got)
	}
	if got := activeEntries(t, st, "world"); len(got) != 2 {
		t.Fatalf("world entries = %d, want 2: %+v", len(got), got)
	}
	raw, err := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if err != nil {
		t.Fatalf("read profile/USER.md: %v", err)
	}
	lines := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if parsed, ok := ParseEntryLine(line); ok && parsed.Subject == "user" {
			lines++
		}
	}
	if lines != 3 {
		t.Fatalf("profile/USER.md has %d curated lines, want 3:\n%s", lines, raw)
	}
	for _, e := range activeEntries(t, st) {
		if e.OriginClass != string(OriginOwner) || e.Asserted {
			t.Errorf("migrated entry %q = origin %q asserted %v, want owner and unasserted", e.Content, e.OriginClass, e.Asserted)
		}
	}

	again, err := MigrateHermesToVault(ctx, st, v, dir)
	if err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if again != 0 {
		t.Fatalf("second run migrated %d entries, want 0", again)
	}
	if got := activeEntries(t, st); len(got) != 5 {
		t.Fatalf("entries after second run = %d, want 5", len(got))
	}
}

func TestMigrateHermesKeepsUnclassifiedLinesVerbatim(t *testing.T) {
	dir := t.TempDir()
	h := NewHermes(dir)
	if err := h.SaveMemory(MemFile{Entries: []string{"今天想喝奶茶", "这是一段没有分类的自由文字"}}); err != nil {
		t.Fatalf("save MEMORY.md: %v", err)
	}
	if err := h.SaveTopic("misc", MemFile{Entries: []string{"另一段无法归类的笔记"}}); err != nil {
		t.Fatalf("save topic: %v", err)
	}
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t))
	v := NewVault(filepath.Join(t.TempDir(), "vault"))

	if _, err := MigrateHermesToVault(ctx, st, v, dir); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(v.Root(), "MEMORY.md"))
	if err != nil {
		t.Fatalf("read MEMORY.md: %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, "## 未分类") {
		t.Fatalf("no unclassified section:\n%s", body)
	}
	for _, want := range []string{"今天想喝奶茶", "这是一段没有分类的自由文字", "另一段无法归类的笔记"} {
		if strings.Count(body, want) != 1 {
			t.Errorf("unclassified line %q appears %d times, want 1", want, strings.Count(body, want))
		}
	}
	if got := activeEntries(t, st); len(got) != 0 {
		t.Fatalf("unclassified lines were indexed as entries: %+v", got)
	}

	if _, err := MigrateHermesToVault(ctx, st, v, dir); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	raw, _ = os.ReadFile(filepath.Join(v.Root(), "MEMORY.md"))
	for _, want := range []string{"今天想喝奶茶", "这是一段没有分类的自由文字", "另一段无法归类的笔记"} {
		if strings.Count(string(raw), want) != 1 {
			t.Errorf("second run duplicated %q", want)
		}
	}
}

func TestMigrateHermesKeepsNewerCuratedValue(t *testing.T) {
	dir := t.TempDir()
	h := NewHermes(dir)
	if err := h.SaveUser(MemFile{Entries: []string{"姓名：张三"}}); err != nil {
		t.Fatalf("save USER.md: %v", err)
	}
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t))
	v := NewVault(filepath.Join(t.TempDir(), "vault"))
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", Category: "identity", AttrKey: "user.name", Content: "姓名：李四", Status: EntryStatusActive,
	}); err != nil {
		t.Fatalf("seed curated entry: %v", err)
	}
	n, err := MigrateHermesToVault(ctx, st, v, dir)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if n != 0 {
		t.Fatalf("migrated %d entries over a newer curated value, want 0", n)
	}
	got := activeEntries(t, st, "user")
	if len(got) != 1 || got[0].Content != "姓名：李四" {
		t.Fatalf("curated value was overwritten: %+v", got)
	}
}
