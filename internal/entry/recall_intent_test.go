// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import (
	"strings"
	"testing"
)

// The classifier's recall flag is read, never inferred: a directive that
// carries it sets it, one that does not leaves the deep-recall lane closed.
func TestParseOutputCarriesRecallIntent(t *testing.T) {
	out, err := ParseOutput(`{"kind":"answer","answer":"去年我们决定用 Go。","recall_intent":true}`)
	if err != nil {
		t.Fatalf("ParseOutput: %v", err)
	}
	if out.Kind != KindAnswer || !out.RecallIntent {
		t.Fatalf("output = %+v, want an answer with recall intent", out)
	}
	out, err = ParseOutput(`{"kind":"answer","answer":"你好。"}`)
	if err != nil {
		t.Fatalf("ParseOutput: %v", err)
	}
	if out.RecallIntent {
		t.Fatalf("output = %+v, want no recall intent", out)
	}
	if !strings.Contains(coreRules, "recall_intent") {
		t.Fatal("the classification prompt does not ask for the recall flag")
	}
}

func TestRecallIntentLikely(t *testing.T) {
	yes := []string{
		"上周我们决定了什么？",
		"还记得去年那个部署方案吗？",
		"上次你说的那个命令是什么",
		"What did we decide last week?",
		"Do you remember the deployment plan from last month?",
	}
	for _, s := range yes {
		if !RecallIntentLikely(s) {
			t.Errorf("RecallIntentLikely(%q) = false, want true", s)
		}
	}
	no := []string{
		"你好",
		"什么是 goroutine？",
		"What is the latest version of Go?",
		"帮我写一个 Python 排序函数",
		"明天上午九点的日程",
	}
	for _, s := range no {
		if RecallIntentLikely(s) {
			t.Errorf("RecallIntentLikely(%q) = true, want false", s)
		}
	}
}
