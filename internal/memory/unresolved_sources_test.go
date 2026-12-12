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

func TestUnresolvedSources(t *testing.T) {
	store := NewUnresolvedStore(t.TempDir())
	ctx := context.Background()

	if err := AddFromFailedTask(ctx, store, "修构建", "make gate 失败：staticcheck 报 SA4006"); err != nil {
		t.Fatalf("failed task: %v", err)
	}
	if err := AddFromUserCorrection(ctx, store, "先给结论再给依据"); err != nil {
		t.Fatalf("correction: %v", err)
	}
	if err := AddFromContradiction(ctx, store, "部署在周六凌晨", "部署在周日凌晨"); err != nil {
		t.Fatalf("contradiction: %v", err)
	}
	if err := AddFromRecurringTheme(ctx, store, "网关超时", 3); err != nil {
		t.Fatalf("theme: %v", err)
	}

	items, err := store.ListActive(0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("active items = %d, want 4: %+v", len(items), items)
	}
	sources := map[string]bool{}
	for _, it := range items {
		sources[it.Source] = true
	}
	for _, want := range []string{"failed_task", "correction", "contradiction", "dream_theme"} {
		if !sources[want] {
			t.Errorf("no item from source %q: %+v", want, items)
		}
	}

	// The same source twice is still one item.
	if err := AddFromUserCorrection(ctx, store, "先给结论再给依据"); err != nil {
		t.Fatalf("repeat correction: %v", err)
	}
	items, _ = store.ListActive(0)
	if len(items) != 4 {
		t.Fatalf("repeated correction produced %d items, want 4: %+v", len(items), items)
	}

	// The same text from another source is its own question.
	if err := AddFromRecurringTheme(ctx, store, "先给结论再给依据", 3); err != nil {
		t.Fatalf("theme with correction text: %v", err)
	}
	items, _ = store.ListActive(0)
	if len(items) != 5 {
		t.Fatalf("same text from two sources = %d items, want 5: %+v", len(items), items)
	}

	// A theme seen fewer than three times is not recurring.
	if err := AddFromRecurringTheme(ctx, store, "偶发主题", 2); err != nil {
		t.Fatalf("theme below threshold: %v", err)
	}
	items, _ = store.ListActive(0)
	if len(items) != 5 {
		t.Fatalf("theme below threshold was recorded: %+v", items)
	}
}

func TestUnresolvedFromFailedTaskIsRedacted(t *testing.T) {
	store := NewUnresolvedStore(t.TempDir())
	secret := "sk-" + strings.Repeat("a", 24)
	if err := AddFromFailedTask(context.Background(), store, "部署密钥 "+secret, "鉴权失败 "+secret); err != nil {
		t.Fatalf("failed task: %v", err)
	}
	items, err := store.ListActive(0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if strings.Contains(items[0].Question, secret) {
		t.Fatalf("unresolved item carries the secret: %q", items[0].Question)
	}
	if !strings.Contains(items[0].Question, "部署密钥") {
		t.Fatalf("redaction ate the whole question: %q", items[0].Question)
	}
}

func TestSweepRecordsRecurringThemes(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	for _, text := range []string{
		"4060 gateway timeout on deploy host",
		"4060 gateway timeout during release",
		"4060 gateway timeout alert fired",
	} {
		if _, err := st.AppendWorkObservation(ctx, WorkObservation{Text: text, Kind: "work.observation"}); err != nil {
			t.Fatalf("append observation: %v", err)
		}
	}
	unr := NewUnresolvedStore(t.TempDir())
	c := NewConsolidator(db, NewVault(t.TempDir()), nil, "test").WithUnresolved(unr)
	if _, err := c.Sweep(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	items, err := unr.ListActive(0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 || items[0].Source != "dream_theme" || !strings.Contains(items[0].Question, "4060") {
		t.Fatalf("recurring theme not recorded: %+v", items)
	}
}

func TestSweepRecordsSameDayContradictions(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	vault := NewVault(t.TempDir())
	if err := vault.EnsureScaffold(); err != nil {
		t.Fatalf("scaffold: %v", err)
	}
	body := "- 部署窗口是周六凌晨 <!-- subject:world key:deploy.window status:active observed:2026-12-10 -->\n" +
		"- 部署窗口是周日凌晨 <!-- subject:world key:deploy.window status:active observed:2026-12-10 -->\n"
	if err := os.WriteFile(filepath.Join(vault.Root(), "MEMORY.md"), []byte(body), 0o600); err != nil {
		t.Fatalf("write world file: %v", err)
	}
	unr := NewUnresolvedStore(t.TempDir())
	c := NewConsolidator(db, vault, nil, "test").WithUnresolved(unr)
	if _, err := c.Sweep(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	items, err := unr.ListActive(0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 1 || items[0].Source != "contradiction" ||
		!strings.Contains(items[0].Question, "周六凌晨") || !strings.Contains(items[0].Question, "周日凌晨") {
		t.Fatalf("same-day contradiction not recorded: %+v", items)
	}

	// A second sweep over the same files adds nothing.
	if _, err := c.Sweep(ctx); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	items, _ = unr.ListActive(0)
	if len(items) != 1 {
		t.Fatalf("second sweep duplicated the contradiction: %+v", items)
	}
}

// The unresolved list is searchable through the shared index: an item is
// indexed when it is added, a list written before the index was attached is
// caught up, and an item the list no longer holds is not returned.
func TestUnresolvedIndexFollowsStore(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t))

	// Written before any index is attached.
	pre, err := NewUnresolvedStore(dir).Add("碰撞机为什么空转", UnresolvedSourceDreamTheme)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	store := NewUnresolvedStore(dir).WithIndex(st)
	if _, err := store.Add("香橙派 3B 能不能当主脑", UnresolvedSourceFailedTask); err != nil {
		t.Fatalf("add: %v", err)
	}

	hits, err := st.Search(ctx, SearchOptions{Query: "碰撞机为什么空转", TopK: 5, Kinds: []string{UnresolvedKind}})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].Content != pre.Question || hits[0].Subject != string(UnresolvedSourceDreamTheme) {
		t.Fatalf("hits = %+v, want the item written before the index was attached", hits)
	}

	// A second attach indexes nothing again.
	if _, err := NewUnresolvedStore(dir).WithIndex(st).Add("第三个问题", UnresolvedSourceCorrection); err != nil {
		t.Fatalf("add: %v", err)
	}
	var indexed int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_fts WHERE kind = ?`, UnresolvedKind).Scan(&indexed); err != nil {
		t.Fatalf("count indexed: %v", err)
	}
	if indexed != 3 {
		t.Fatalf("indexed rows = %d, want one per item", indexed)
	}

	// Decayed out of the list: the index row stays, the item is gone.
	if _, err := store.Decay(0.01); err != nil {
		t.Fatalf("decay: %v", err)
	}
	hits, err = st.Search(ctx, SearchOptions{Query: "碰撞机为什么空转", TopK: 5, Kinds: []string{UnresolvedKind}})
	if err != nil {
		t.Fatalf("Search after decay: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("a decayed item is still returned: %+v", hits)
	}
}
