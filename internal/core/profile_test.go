// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestNodeProfileDefaultsToPanda(t *testing.T) {
	db := testdb.Open(t)
	c := &Core{db: db, nodeID: "node-a"}
	p, err := c.GetNodeProfile(context.Background())
	if err != nil {
		t.Fatalf("GetNodeProfile: %v", err)
	}
	if p.DisplayName != "Panda" {
		t.Fatalf("want default display_name Panda, got %q", p.DisplayName)
	}
	if p.Bio != "" {
		t.Fatalf("want empty default bio, got %q", p.Bio)
	}
}

func TestNodeProfileRenamePersists(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c1 := &Core{db: db, nodeID: "node-a"}
	if err := c1.SetNodeProfile(ctx, NodeProfile{DisplayName: "阿墨", Bio: "住在台式机上，擅长跑重编译。"}); err != nil {
		t.Fatalf("SetNodeProfile: %v", err)
	}
	// Simulate restart with a fresh Core over the same DB.
	c2 := &Core{db: db, nodeID: "node-a"}
	got, err := c2.GetNodeProfile(ctx)
	if err != nil {
		t.Fatalf("GetNodeProfile after restart: %v", err)
	}
	if got.DisplayName != "阿墨" || got.Bio != "住在台式机上，擅长跑重编译。" {
		t.Fatalf("profile did not persist: %+v", got)
	}
}

func TestNodeProfileRenameViaConversation(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db, nodeID: "node-a"}
	name, ok, err := c.TryRenameFromConversation(ctx, "以后叫你阿白吧")
	if err != nil || !ok || name != "阿白" {
		t.Fatalf("TryRenameFromConversation: got (%q, %v, %v)", name, ok, err)
	}
	got, err := c.GetNodeProfile(ctx)
	if err != nil {
		t.Fatalf("GetNodeProfile: %v", err)
	}
	if got.DisplayName != "阿白" {
		t.Fatalf("want display_name 阿白, got %q", got.DisplayName)
	}
}

func TestBioGeneratedFromCapabilities(t *testing.T) {
	bio := GenerateBioFromCapabilities("MacBook Pro", []string{"code"}, []string{"claude_code"})
	if !strings.Contains(bio, "写代码") || !strings.Contains(bio, "Claude Code") {
		t.Fatalf("expected bio to mention 写代码 and Claude Code, got %q", bio)
	}
	if utf8.RuneCountInString(bio) > 60 {
		t.Fatalf("bio exceeds 60 runes (%d): %q", utf8.RuneCountInString(bio), bio)
	}
}

// TestRenameIgnoresNonNamingSentences: an unanchored "以后叫你…" / "call you…"
// pattern used to turn the rest of an ordinary sentence into the node's name.
func TestRenameIgnoresNonNamingSentences(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db, nodeID: "node-a"}
	for _, text := range []string{
		"以后叫你的时候别那么慢",
		"以后叫你起床",
		"我叫你别动",
		"I'll call you tomorrow",
		"以后叫你的名字",
	} {
		if name, ok, err := c.TryRenameFromConversation(ctx, text); ok || name != "" || err != nil {
			t.Fatalf("%q must not rename: got (%q, %v, %v)", text, name, ok, err)
		}
	}
	got, err := c.GetNodeProfile(ctx)
	if err != nil {
		t.Fatalf("GetNodeProfile: %v", err)
	}
	if got.DisplayName != DefaultDisplayName {
		t.Fatalf("display_name changed to %q after non-naming sentences", got.DisplayName)
	}
}

func TestRenameAcceptsExplicitFrames(t *testing.T) {
	for text, want := range map[string]string{
		"以后叫你阿白吧":               "阿白",
		"以后你就叫小墨吧":              "小墨",
		"给你起名叫阿林":               "阿林",
		"your name is Mochi":    "Mochi",
		`I'll call you "Mochi"`: "Mochi",
	} {
		db := testdb.Open(t)
		c := &Core{db: db, nodeID: "node-a"}
		name, ok, err := c.TryRenameFromConversation(context.Background(), text)
		if err != nil || !ok || name != want {
			t.Fatalf("%q: want %q, got (%q, %v, %v)", text, want, name, ok, err)
		}
	}
}

// TestRenameIsIdempotent: repeating the same request must not report a change.
func TestRenameIsIdempotent(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db, nodeID: "node-a"}
	if _, ok, err := c.TryRenameFromConversation(ctx, "以后叫你阿白吧"); !ok || err != nil {
		t.Fatalf("first rename: ok=%v err=%v", ok, err)
	}
	if name, ok, err := c.TryRenameFromConversation(ctx, "以后叫你阿白吧"); ok || name != "阿白" || err != nil {
		t.Fatalf("repeat rename must be a no-op: got (%q, %v, %v)", name, ok, err)
	}
}

// TestSyncSoulNameLeavesProseAlone: a SOUL.md without frontmatter must not get
// a YAML name line prepended — that would turn its first paragraph into YAML.
func TestSyncSoulNameLeavesProseAlone(t *testing.T) {
	dir := t.TempDir()
	prose := "# SOUL\n\n我是一个安静、克制的伙伴。\n"
	path := filepath.Join(dir, "SOUL.md")
	if err := os.WriteFile(path, []byte(prose), 0o600); err != nil {
		t.Fatal(err)
	}
	SyncSoulName(dir, "阿白")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != prose {
		t.Fatalf("prose SOUL.md was rewritten:\n%s", raw)
	}

	front := "---\nkind: soul\n---\n# SOUL\n"
	if err := os.WriteFile(path, []byte(front), 0o600); err != nil {
		t.Fatal(err)
	}
	SyncSoulName(dir, "阿白")
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "name: 阿白") || !strings.HasPrefix(string(raw), "---\n") {
		t.Fatalf("frontmatter SOUL.md did not get a name line:\n%s", raw)
	}

	// Body lines starting with "name:" outside frontmatter must stay untouched.
	bodyName := "---\nkind: soul\n---\n# SOUL\nname: example-in-body\n"
	if err := os.WriteFile(path, []byte(bodyName), 0o600); err != nil {
		t.Fatal(err)
	}
	SyncSoulName(dir, "阿白")
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "name: example-in-body") {
		t.Fatalf("body name line was overwritten:\n%s", raw)
	}
}

func TestRenameRejectsEnglishStopWords(t *testing.T) {
	db := testdb.Open(t)
	c := &Core{db: db, nodeID: "node-a"}
	for _, text := range []string{"Your name is NOT Bob", "Your name is never Bob"} {
		if name, ok, err := c.TryRenameFromConversation(context.Background(), text); err != nil || ok || name != "" {
			t.Fatalf("%q: expected rejected stop word, got (%q, %v, %v)", text, name, ok, err)
		}
	}
}
