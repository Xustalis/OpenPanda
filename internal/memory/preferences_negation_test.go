// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestPreferenceNegationDoesNotMergeOrPromote(t *testing.T) {
	db := testdb.Open(t)
	pe := NewPreferenceEngine(db)
	ctx := context.Background()

	// Chinese polarity flip with high bigram overlap.
	for i := 0; i < 2; i++ {
		if _, err := pe.Observe(ctx, "user", "reply.style", "写代码时回复尽量结论先行保持简洁明了", "implicit"); err != nil {
			t.Fatalf("Observe positive %d: %v", i, err)
		}
	}
	res, err := pe.Observe(ctx, "user", "reply.style", "写代码时回复不要结论先行保持简洁明了", "implicit")
	if err != nil {
		t.Fatalf("Observe negated: %v", err)
	}
	if res.Status == "promoted" {
		t.Fatalf("negated Chinese preference must not merge and promote, got %+v", res)
	}

	// English polarity flip with high bigram overlap.
	for i := 0; i < 2; i++ {
		if _, err := pe.Observe(ctx, "user", "code.tabs", "always use tabs in go code here", "implicit"); err != nil {
			t.Fatalf("Observe EN positive %d: %v", i, err)
		}
	}
	resEN, err := pe.Observe(ctx, "user", "code.tabs", "never use tabs in go code here", "implicit")
	if err != nil {
		t.Fatalf("Observe EN negated: %v", err)
	}
	if resEN.Status == "promoted" {
		t.Fatalf("negated English preference must not merge and promote, got %+v", resEN)
	}
}

func TestPreferenceParaphraseAfterPromoteDoesNotSelfConflict(t *testing.T) {
	db := testdb.Open(t)
	pe := NewPreferenceEngine(db)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		res, err := pe.Observe(ctx, "user", "summary.style", "汇报任务时尽量先给结论再列细节", "implicit")
		if err != nil {
			t.Fatalf("Observe %d: %v", i, err)
		}
		if i == 2 && res.Status != "promoted" {
			t.Fatalf("expected promoted on 3rd observation, got %+v", res)
		}
	}
	res4, err := pe.Observe(ctx, "user", "summary.style", "汇报任务时尽量先给结论再列关键细节", "implicit")
	if err != nil {
		t.Fatalf("Observe 4th paraphrase: %v", err)
	}
	if res4.Status != "unchanged" {
		t.Fatalf("paraphrase matching promoted preference must stay unchanged, got %+v", res4)
	}
}

func TestPrefHasNegationCommonChineseMarkers(t *testing.T) {
	markers := []string{
		"先不开启自动总结",
		"别用深色主题",
		"别加表情符号",
		"别写长篇前言",
		"别输出原始日志",
		"不给默认值",
		"不放临时文件",
		"不留调试代码",
		"不希望频繁打扰",
		"不喜欢冗余解释",
		"不推荐直接强推",
	}
	for _, s := range markers {
		if !prefHasNegation(normalizePrefText(s)) {
			t.Errorf("prefHasNegation(%q) = false, want true", s)
		}
	}
	for _, benign := range []string{"不同场景用不同策略", "这个方案不错", "保持简洁明了"} {
		if prefHasNegation(normalizePrefText(benign)) {
			t.Errorf("prefHasNegation(%q) = true, want false", benign)
		}
	}
}
