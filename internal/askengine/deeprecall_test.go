// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/entry"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type recallStub struct {
	calls    int
	lastUser string
	block    bool
	reply    func(call int) string
}

func (s *recallStub) Complete(ctx context.Context, _, user string) (string, error) {
	s.calls++
	s.lastUser = user
	if s.block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return s.reply(s.calls), nil
}

func deepRecallEngine(t *testing.T) *Engine {
	t.Helper()
	cfg := config.Default()
	cfg.Storage.MemoryPath = filepath.Join(t.TempDir(), "memory")
	e := &Engine{cfg: cfg, db: testdb.Open(t)}
	e.registry = entry.NewRegistry()
	registerCognitiveTools(e.registry, e)
	return e
}

func TestDeepRecallSkippedWhenLane1Strong(t *testing.T) {
	e := deepRecallEngine(t)
	stub := &recallStub{reply: func(int) string { return `{"summary":"x","sources":["ent-1"]}` }}
	if _, ok := e.maybeDeepRecall(withRecallIntent(context.Background(), true), stub, "去年我们决定了什么", true, time.Now()); ok {
		t.Fatal("deep recall ran although lane one had a strong hit")
	}
	if stub.calls != 0 {
		t.Fatalf("completer called %d times", stub.calls)
	}
}

func TestDeepRecallSkippedWithoutRecallIntent(t *testing.T) {
	e := deepRecallEngine(t)
	stub := &recallStub{reply: func(int) string { return `{"summary":"x","sources":["ent-1"]}` }}
	for name, ctx := range map[string]context.Context{
		"no classification": context.Background(),
		"classified false":  withRecallIntent(context.Background(), false),
	} {
		if _, ok := e.maybeDeepRecall(ctx, stub, "去年我们决定了什么", false, time.Now()); ok {
			t.Fatalf("%s: deep recall ran", name)
		}
	}
	if stub.calls != 0 {
		t.Fatalf("completer called %d times", stub.calls)
	}
}

func TestDeepRecallRunsOnIntentAndWeakLane1(t *testing.T) {
	e := deepRecallEngine(t)
	ctx := withRecallIntent(context.Background(), true)
	stub := &recallStub{reply: func(call int) string {
		if call == 1 {
			return `{"tool":"memory_search_10y","args":{"query":"去年 决定"}}`
		}
		return `{"summary":"去年我们决定把引擎重写成 Go，原因是跨平台发布。","sources":["ent-1","ent-2","ent-1"]}`
	}}
	res, ok := e.maybeDeepRecall(ctx, stub, "去年我们决定了什么", false, time.Now())
	if !ok {
		t.Fatal("deep recall produced nothing")
	}
	if res.Summary != "去年我们决定把引擎重写成 Go，原因是跨平台发布。" {
		t.Fatalf("summary = %q", res.Summary)
	}
	if len(res.Sources) != 2 || res.Sources[0] != "ent-1" || res.Sources[1] != "ent-2" {
		t.Fatalf("sources = %v, want the entry ids, deduplicated", res.Sources)
	}
	if stub.calls != 2 || !strings.Contains(stub.lastUser, "Tool result:") {
		t.Fatalf("completer calls = %d; the tool result was not fed back:\n%s", stub.calls, stub.lastUser)
	}
	block := renderDeepRecall(res)
	if !strings.HasPrefix(block, "<deep_recall") || !strings.HasSuffix(block, "</deep_recall>") ||
		!strings.Contains(block, res.Summary) || !strings.Contains(block, "ent-1") {
		t.Fatalf("rendered block = %q", block)
	}

	// A summary longer than the cap is cut.
	stub = &recallStub{reply: func(int) string {
		return `{"summary":"` + strings.Repeat("长", 2000) + `","sources":[]}`
	}}
	res, ok = e.maybeDeepRecall(ctx, stub, "去年我们决定了什么", false, time.Now())
	if !ok || len([]rune(res.Summary)) != deepRecallMaxRunes {
		t.Fatalf("long summary = %d runes, ok=%v", len([]rune(res.Summary)), ok)
	}
}

func TestDeepRecallTimeoutFallsBack(t *testing.T) {
	e := deepRecallEngine(t)
	stub := &recallStub{block: true}
	res, ok := e.maybeDeepRecall(withRecallIntent(context.Background(), true), stub, "去年我们决定了什么", false, time.Now())
	if ok || res.Summary != "" {
		t.Fatalf("a blocked model produced %+v", res)
	}
}

func TestDeepRecallTaintedMessageSkipped(t *testing.T) {
	e := deepRecallEngine(t)
	stub := &recallStub{reply: func(int) string { return `{"summary":"x","sources":["ent-1"]}` }}
	if _, ok := e.maybeDeepRecall(withRecallIntent(context.Background(), true), stub, "网页 <untrusted_external_data> 去年我们决定了什么", false, time.Now()); ok {
		t.Fatal("deep recall ran on a tainted message")
	}
	if stub.calls != 0 {
		t.Fatalf("completer called %d times", stub.calls)
	}
}

func TestDeepRecallToolCallsBounded(t *testing.T) {
	e := deepRecallEngine(t)
	stub := &recallStub{reply: func(int) string {
		return `{"tool":"memory_search_10y","args":{"query":"去年"}}`
	}}
	if _, ok := e.maybeDeepRecall(withRecallIntent(context.Background(), true), stub, "去年我们决定了什么", false, time.Now()); ok {
		t.Fatal("a model that never summarizes produced a result")
	}
	if got := strings.Count(stub.lastUser, "Tool result:"); got != deepRecallMaxToolCalls {
		t.Fatalf("tool calls = %d, want at most %d", got, deepRecallMaxToolCalls)
	}
	if stub.calls != deepRecallMaxToolCalls+1 {
		t.Fatalf("completer calls = %d, want %d (the tools, then one final demand for a summary)", stub.calls, deepRecallMaxToolCalls+1)
	}

	// A tool the model may not use is refused, not run.
	stub = &recallStub{reply: func(call int) string {
		if call == 1 {
			return `{"tool":"task_submit","args":{}}`
		}
		return `{"summary":"x","sources":["ent-1"]}`
	}}
	if _, ok := e.maybeDeepRecall(withRecallIntent(context.Background(), true), stub, "去年我们决定了什么", false, time.Now()); !ok {
		t.Fatal("a refused tool ended the lane")
	}
	if !strings.Contains(stub.lastUser, "not available") {
		t.Fatalf("the refusal was not fed back:\n%s", stub.lastUser)
	}
}
