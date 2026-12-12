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

	block := e.personalMemoryBlock(context.Background(), "你好")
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
