// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestEventLogHashChainAndTombstoneHardDelete(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	// S0 secret must be rejected before persistence.
	if _, err := st.AppendEvent(ctx, "note", "user", "user_direct", `{"text":"sk-proj-1234567890abcdefghijklmnop"}`); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked, got %v", err)
	}

	ev1, err := st.AppendEvent(ctx, "chat", "user", "user_direct", `{"text":"Started v0.2.0 build"}`)
	if err != nil {
		t.Fatalf("append ev1: %v", err)
	}
	ev2, err := st.AppendEvent(ctx, "decision", "user", "user_direct", `{"text":"Keep zero CGO"}`)
	if err != nil {
		t.Fatalf("append ev2: %v", err)
	}
	if count, err := st.VerifyChain(ctx); err != nil || count != 2 {
		t.Fatalf("VerifyChain before delete: count=%d err=%v", count, err)
	}

	// Hard-delete ev1 via tombstone; chain MUST still verify!
	if err := st.ForgetEvent(ctx, ev1.EventID); err != nil {
		t.Fatalf("ForgetEvent: %v", err)
	}
	if count, err := st.VerifyChain(ctx); err != nil || count != 2 {
		t.Fatalf("VerifyChain after tombstone delete: count=%d err=%v", count, err)
	}
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM memory_events WHERE event_id = ?`, ev1.EventID).Scan(&payload); err != nil || payload != "" {
		t.Fatalf("expected physical payload wipe, got %q err=%v", payload, err)
	}
	_ = ev2
}

func TestTimeAwareFactsHybridSearchAndExportImport(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	_, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "code.style", Content: "Prefer verbose comments", ShareableToAgents: true,
	})
	if err != nil {
		t.Fatalf("upsert old: %v", err)
	}
	cur, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "code.style", Content: "Prefer concise Go code with zero CGO", ShareableToAgents: true,
	})
	if err != nil {
		t.Fatalf("upsert new: %v", err)
	}
	// Private non-shareable personal fact must NOT appear in ListShareableFacts.
	_, err = st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "personal.diary", Content: "Private health reflection", ShareableToAgents: false,
	})
	if err != nil {
		t.Fatalf("upsert private: %v", err)
	}

	shareable, err := st.ListShareableFacts(ctx, "", 10)
	if err != nil || len(shareable) != 1 || shareable[0].FactID != cur.FactID {
		t.Fatalf("isolation wall check failed: got %+v err=%v", shareable, err)
	}

	// Hybrid search (FTS5 + int8 vector).
	vec, _ := QuantizeInt8([]float32{0.1, 0.2, 0.3, 0.4})
	if err := st.StoreVector(ctx, cur.FactID, "test-4d", vec); err != nil {
		t.Fatalf("StoreVector: %v", err)
	}
	hits, err := st.SearchHybrid(ctx, "concise Go zero CGO", vec, 5)
	if err != nil || len(hits) == 0 || hits[0].DocID != cur.FactID {
		t.Fatalf("SearchHybrid unexpected: %+v err=%v", hits, err)
	}

	// Export -> Import into fresh DB.
	var buf bytes.Buffer
	if err := st.ExportJSON(ctx, &buf); err != nil {
		t.Fatalf("ExportJSON: %v", err)
	}
	db2 := testdb.Open(t)
	st2 := NewLongTermStore(db2)
	rep, err := st2.ImportJSON(ctx, &buf, NewVault(t.TempDir()))
	if err != nil || rep.Facts < 2 {
		t.Fatalf("ImportJSON: facts=%d err=%v", rep.Facts, err)
	}
}

func TestVaultScaffoldAndCASConflictPreservation(t *testing.T) {
	v := NewVault(t.TempDir())
	docs, err := v.ListProfiles()
	if err != nil || len(docs) != 5 {
		t.Fatalf("ListProfiles: len=%d err=%v", len(docs), err)
	}
	userDoc, err := v.ReadProfile("USER.md")
	if err != nil {
		t.Fatalf("ReadProfile: %v", err)
	}
	// Simulate concurrent human edit in Obsidian.
	if err := os.WriteFile(userDoc.Path, []byte("# USER\nHuman edit in Obsidian\n"), 0o600); err != nil {
		t.Fatalf("human edit: %v", err)
	}
	// Stale CAS write must preserve human file and create *.conflict-*.md.
	conflictDoc, err := v.WriteProfileCAS("USER.md", userDoc.SHA256, "# USER\nAgent update\n")
	if !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("expected ErrVaultConflict, got %v", err)
	}
	if !strings.Contains(conflictDoc.Name, ".conflict-") {
		t.Fatalf("expected conflict filename, got %s", conflictDoc.Name)
	}
	after, _ := v.ReadProfile("USER.md")
	if !strings.Contains(after.Content, "Human edit in Obsidian") {
		t.Fatalf("human note was overwritten: %q", after.Content)
	}
}

func TestLongTermFactCRUDCategoriesAndToolBridge(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	if got := FactCategory("user", "identity:user.name"); got != "about" {
		t.Fatalf("FactCategory(about) = %q", got)
	}
	if got := FactCategory("user", "style.verbosity"); got != "preferences" {
		t.Fatalf("FactCategory(preferences) = %q", got)
	}
	if got := FactCategory("project:demo", "build.cmd"); got != "projects" {
		t.Fatalf("FactCategory(projects) = %q", got)
	}
	if got := FactCategory("user", "misc.note"); got != "events" {
		t.Fatalf("FactCategory(events) = %q", got)
	}

	// Tool bridge: memory_add mirrors into LongTermStore, detects superseding,
	// and memory_remove forgets from both stores (including SQLite-only facts).
	hermes := NewHermes(t.TempDir())
	tool := NewTool(hermes, nil).WithLongTerm(st)

	out1, err := tool.ExecuteCtx(ctx, ToolAdd, map[string]any{
		"target":   "user",
		"entry":    "我住在上海",
		"category": "personal",
		"key":      "user.location",
	})
	if err != nil || !strings.Contains(out1, "已记住") {
		t.Fatalf("first add failed: out=%q err=%v", out1, err)
	}
	out2, err := tool.ExecuteCtx(ctx, ToolAdd, map[string]any{
		"target":   "user",
		"entry":    "我住在杭州",
		"category": "personal",
		"key":      "user.location",
	})
	if err != nil || !strings.Contains(out2, "替换了") || !strings.Contains(out2, "上海") {
		t.Fatalf("supersede add should report prior value: out=%q err=%v", out2, err)
	}

	facts, err := st.ListActiveFacts(ctx, "", 20)
	if err != nil || len(facts) != 1 || !strings.Contains(facts[0].Content, "杭州") {
		t.Fatalf("expected 1 active mirrored fact (杭州), got %+v err=%v", facts, err)
	}

	// UpdateFactContent cleanly replaces content and refreshes search index.
	updated, err := st.UpdateFactContent(ctx, facts[0].FactID, "我常住深圳")
	if err != nil || updated.Content != "我常住深圳" {
		t.Fatalf("UpdateFactContent: %+v err=%v", updated, err)
	}
	if hits, err := st.SearchHybrid(ctx, "深圳", nil, 5); err != nil || len(hits) == 0 {
		t.Fatalf("updated fact not searchable: %+v err=%v", hits, err)
	}
	if hits, _ := st.SearchHybrid(ctx, "上海", nil, 5); len(hits) != 0 {
		t.Fatalf("superseded fact should be purged from FTS index, got %+v", hits)
	}

	// SQLite-only distilled fact can be forgotten via memory_remove fallback.
	if _, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "style.coffee", Content: "只喝美式咖啡不加糖",
	}); err != nil {
		t.Fatalf("seed sqlite-only fact: %v", err)
	}
	if _, err := tool.ExecuteCtx(ctx, ToolRemove, map[string]any{"target": "user", "old": "美式咖啡"}); err != nil {
		t.Fatalf("memory_remove fallback to LongTermStore failed: %v", err)
	}
	if hits, _ := st.SearchHybrid(ctx, "美式咖啡", nil, 5); len(hits) != 0 {
		t.Fatalf("forgotten sqlite fact still returned: %+v", hits)
	}

	// Episode forget works cleanly.
	ep, err := st.RecordEpisode(ctx, Episode{Summary: "临时记个测试灵感"})
	if err != nil {
		t.Fatalf("RecordEpisode: %v", err)
	}
	if err := st.ForgetEpisode(ctx, ep.EpisodeID); err != nil {
		t.Fatalf("ForgetEpisode: %v", err)
	}
	if hits, _ := st.SearchHybrid(ctx, "临时记个测试灵感", nil, 5); len(hits) != 0 {
		t.Fatalf("forgotten episode still returned: %+v", hits)
	}
}

func TestVaultWriteCASNoScaffoldOnConflictAndReadOnlyVerifyChain(t *testing.T) {
	// 1. WriteProfileCAS / WriteDocCAS conflict on missing file must NOT create scaffold files.
	root := t.TempDir()
	v := NewVault(root)
	if _, err := v.WriteProfileCAS("USER.md", "deadbeef", "# USER\nupdate\n"); !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("WriteProfileCAS expected ErrVaultConflict, got %v", err)
	}
	if _, err := os.Stat(root + "/profile/USER.md"); !os.IsNotExist(err) {
		t.Fatalf("WriteProfileCAS must not create starter USER.md on conflict, stat err=%v", err)
	}
	if _, err := os.Stat(root + "/MEMORY.md"); !os.IsNotExist(err) {
		t.Fatalf("WriteProfileCAS must not create scaffold MEMORY.md on conflict, stat err=%v", err)
	}

	rootDoc := t.TempDir()
	vd := NewVault(rootDoc)
	if _, err := vd.WriteDocCAS("projects/gone/MEMORY.md", "# gone\n", "deadbeef"); !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("WriteDocCAS expected ErrVaultConflict, got %v", err)
	}
	if _, err := os.Stat(rootDoc + "/profile/USER.md"); !os.IsNotExist(err) {
		t.Fatalf("WriteDocCAS must not create scaffold profile/USER.md on conflict, stat err=%v", err)
	}
	if _, err := os.Stat(rootDoc + "/projects/gone/MEMORY.md"); !os.IsNotExist(err) {
		t.Fatalf("WriteDocCAS must not recreate deleted doc on conflict, stat err=%v", err)
	}
	// Symlink parent rejected by WriteDocCAS.
	outside := t.TempDir()
	if err := os.MkdirAll(rootDoc+"/projects", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, rootDoc+"/projects/link"); err != nil {
		t.Fatal(err)
	}
	if _, err := vd.WriteDocCAS("projects/link/MEMORY.md", "escape", ""); !errors.Is(err, ErrVaultSymlink) {
		t.Fatalf("WriteDocCAS expected ErrVaultSymlink, got %v", err)
	}

	// 2. VerifyChain on an empty DB must NOT insert device_hmac_secret into memory_meta.
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	if count, err := st.VerifyChain(ctx); err != nil || count != 0 {
		t.Fatalf("VerifyChain empty DB: count=%d err=%v", count, err)
	}
	var metaCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_meta WHERE meta_key = 'device_hmac_secret'`).Scan(&metaCount); err != nil || metaCount != 0 {
		t.Fatalf("VerifyChain must not write device_hmac_secret on empty DB, count=%d err=%v", metaCount, err)
	}
}
