// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func unresolvedEngine(t *testing.T) (*Engine, *memory.UnresolvedStore) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Storage.MemoryPath = dir
	return &Engine{cfg: cfg, db: testdb.Open(t)}, memory.NewUnresolvedStore(dir)
}

func openQuestions(out string) string {
	start := strings.Index(out, "<open_questions")
	end := strings.Index(out, "</open_questions>")
	if start < 0 || end < start {
		return ""
	}
	return out[start : end+len("</open_questions>")]
}

func TestUnresolvedInjectionPicksRelevant(t *testing.T) {
	e, store := unresolvedEngine(t)
	ctx := context.Background()
	if _, err := store.Add("怎么让碰撞机不变成调度器", memory.UnresolvedSourceDreamTheme); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := store.Add("香橙派 3B 能不能当主脑", memory.UnresolvedSourceFailedTask); err != nil {
		t.Fatalf("add: %v", err)
	}
	out := e.enrichCognitiveMemory(ctx, "碰撞机最近怎么老是在空转", "")
	block := openQuestions(out)
	if !strings.Contains(block, "怎么让碰撞机不变成调度器") {
		t.Fatalf("the relevant open question was not injected:\n%s", out)
	}
	if strings.Contains(block, "香橙派") {
		t.Fatalf("an unrelated open question was injected:\n%s", block)
	}
}

func TestUnresolvedInjectionEmptyWhenNone(t *testing.T) {
	e, _ := unresolvedEngine(t)
	out := e.enrichCognitiveMemory(context.Background(), "碰撞机最近怎么老是在空转", "")
	if block := openQuestions(out); block != "" {
		t.Fatalf("an empty list produced a section:\n%s", block)
	}
}

func TestUnresolvedInjectionCappedAtThree(t *testing.T) {
	e, store := unresolvedEngine(t)
	ctx := context.Background()
	for _, q := range []string{
		"碰撞机为什么空转", "碰撞机的输入从哪来", "碰撞机该不该写进提示", "碰撞机的产物谁来读", "碰撞机多久跑一次",
	} {
		if _, err := store.Add(q, memory.UnresolvedSourceDreamTheme); err != nil {
			t.Fatalf("add: %v", err)
		}
	}
	block := openQuestions(e.enrichCognitiveMemory(ctx, "说说碰撞机", ""))
	if block == "" {
		t.Fatal("no open questions were injected")
	}
	if n := strings.Count(block, "\n- "); n != 3 {
		t.Fatalf("injected %d open questions, want 3:\n%s", n, block)
	}
}
