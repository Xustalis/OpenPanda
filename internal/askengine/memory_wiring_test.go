// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// The owner's conversation block comes from the curated tier and the event
// log. Hermes files are migrated into the Vault once and are no longer read
// into the prompt; Injector.Conversation stays for callers outside the ask
// path only.
func TestInjectorNoLongerReadsHermes(t *testing.T) {
	memDir := filepath.Join(t.TempDir(), "memory")
	hermes := memory.NewHermes(memDir)
	if err := hermes.SaveUser(memory.MemFile{Entries: []string{"HERMES-USER-MARKER"}}); err != nil {
		t.Fatalf("save USER.md: %v", err)
	}
	if err := hermes.SaveMemory(memory.MemFile{Entries: []string{"HERMES-MEMORY-MARKER"}}); err != nil {
		t.Fatalf("save MEMORY.md: %v", err)
	}
	cfg := config.Default()
	cfg.Storage.MemoryPath = memDir
	e := &Engine{
		cfg:      cfg,
		db:       testdb.Open(t),
		injector: memory.NewInjector(hermes, memory.NewProjects(filepath.Join(t.TempDir(), "projects"))),
	}

	block, _ := e.personalMemoryBlock(context.Background(), "你好")
	if strings.Contains(block, "HERMES-USER-MARKER") || strings.Contains(block, "HERMES-MEMORY-MARKER") {
		t.Fatalf("owner conversation still injects Hermes memory:\n%s", block)
	}
}

// A correction the owner makes in a clean turn opens a question in the
// unresolved list, next to the episodic candidate it already writes.
func TestDistillCorrectionsOpenUnresolvedQuestion(t *testing.T) {
	db := testdb.Open(t)
	cfg := config.Default()
	cfg.Storage.MemoryPath = t.TempDir()
	e := &Engine{cfg: cfg, db: db}

	if err := e.distillOwnerTurnSemantic(context.Background(), stubSemanticCompleter{
		reply: `{"corrections":["先给结论再给依据"]}`,
	}, "你刚才太啰嗦了", "好的"); err != nil {
		t.Fatalf("distill: %v", err)
	}
	items, err := memory.NewUnresolvedStore(cfg.Storage.MemoryPath).ListActive(0)
	if err != nil {
		t.Fatalf("list unresolved: %v", err)
	}
	if len(items) != 1 || items[0].Source != "correction" || !strings.Contains(items[0].Question, "先给结论再给依据") {
		t.Fatalf("correction did not open a question: %+v", items)
	}
}

// With a light slot and query expansion on, one message is searched from the
// angles the light model derives, so a memory the message's own words do not
// reach is still recalled. Without either, the single-query search is used.
func TestQueryAnglesExpandRecall(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	cfg := config.Default()
	cfg.Storage.MemoryPath = filepath.Join(t.TempDir(), "memory")
	const message = "帮我准备一下比赛"

	// The curated file is the authority: seed through the Vault, or the
	// engine's sync retires the entry as a line that no longer exists.
	e := &Engine{cfg: cfg, db: db}
	lt := memory.NewLongTermStore(db)
	if _, err := lt.AppendEntryToVault(ctx, memory.NewVault(e.vaultDir()), memory.Entry{
		Subject: "world", AttrKey: "world.deadline", Content: "报名截止是五月一日", Status: memory.EntryStatusActive,
	}); err != nil {
		t.Fatalf("seed entry: %v", err)
	}

	// The recall block is what the search produced; the bootstrap block lists
	// every world entry and says nothing about the search.
	recall := func(out string) string {
		start := strings.Index(out, "<long_term_memory_recall>")
		end := strings.Index(out, "</long_term_memory_recall>")
		if start < 0 || end < start {
			return ""
		}
		return out[start:end]
	}

	if out := e.enrichCognitiveMemory(ctx, message, ""); strings.Contains(recall(out), "报名截止是五月一日") {
		t.Fatalf("the single-query search recalled it without a light slot:\n%s", recall(out))
	}

	e.semanticDistiller = stubSemanticCompleter{reply: `["报名截止"]`}
	out := e.enrichCognitiveMemory(ctx, message, "")
	if !strings.Contains(recall(out), "报名截止是五月一日") {
		t.Fatalf("the expanded search did not recall it:\n%s", out)
	}

	off := false
	cfg.Assistant.QueryExpansion = &off
	if out := e.enrichCognitiveMemory(ctx, message, ""); strings.Contains(recall(out), "报名截止是五月一日") {
		t.Fatalf("query expansion ran with the setting off:\n%s", recall(out))
	}
}
