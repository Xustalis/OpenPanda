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

func TestDay0ImportersHermesChatGPTAndClaude(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	// 1. Hermes v0.1.x directory import (USER.md, MEMORY.md, topics/*.md) with S0 secret filtering.
	hermesDir := t.TempDir()
	h := NewHermes(hermesDir)
	uFile, _ := h.LoadUser()
	_ = uFile.Add("热爱机器人与端侧智能体架构")
	_ = uFile.Add("我的密钥是 sk-ant-api03-1234567890abcdefghijklmnop1234567890abcd 不要泄露")
	if err := h.SaveUser(uFile); err != nil {
		t.Fatalf("SaveUser: %v", err)
	}
	mFile, _ := h.LoadMemory()
	_ = mFile.Add("代码回复偏好直给结论并附带单元测试")
	if err := h.SaveMemory(mFile); err != nil {
		t.Fatalf("SaveMemory: %v", err)
	}
	_ = os.MkdirAll(filepath.Join(hermesDir, "topics"), 0o700)
	tFile, _ := h.LoadTopic("robotics")
	_ = tFile.Add("FOC 电机控制环路频率目标 20kHz")
	if err := h.SaveTopic("robotics", tFile); err != nil {
		t.Fatalf("SaveTopic: %v", err)
	}

	hRep, err := st.ImportHermes(ctx, hermesDir)
	if err != nil {
		t.Fatalf("ImportHermes: %v", err)
	}
	if hRep.ImportedFacts != 3 || hRep.SkippedSecrets != 1 {
		t.Fatalf("unexpected Hermes report: %+v", hRep)
	}

	// 2. ChatGPT conversations.json import (mapping tree + S0 secret filter + idempotent dedup).
	chatGPTPayload := `[
		{
			"id": "conv-gpt-1",
			"title": "端侧 SQLite FTS5 中文检索优化",
			"create_time": 1733500800,
			"mapping": {
				"n1": {
					"id": "n1",
					"message": {
						"author": {"role": "user"},
						"create_time": 1733500801,
						"content": {"parts": ["怎么在零 CGO 的 Go 项目里做好中文 FTS5 分词？"]}
					}
				},
				"n2": {
					"id": "n2",
					"message": {
						"author": {"role": "assistant"},
						"create_time": 1733500805,
						"content": {"parts": ["建议对连续汉字做 bigram 预分词再配合 int8 语义向量做 RRF 融合。"]}
					}
				}
			}
		},
		{
			"id": "conv-gpt-secret",
			"title": "AWS Key 调试",
			"create_time": 1733500900,
			"mapping": {
				"s1": {
					"id": "s1",
					"message": {
						"author": {"role": "user"},
						"create_time": 1733500901,
						"content": {"parts": ["AKIAIOSFODNN7EXAMPLE 这是我的密钥"]}
					}
				}
			}
		}
	]`
	gRep, err := st.ImportChatGPTJSON(ctx, strings.NewReader(chatGPTPayload))
	if err != nil {
		t.Fatalf("ImportChatGPTJSON: %v", err)
	}
	if gRep.ImportedEpisodes != 1 || gRep.SkippedSecrets != 1 {
		t.Fatalf("unexpected ChatGPT report: %+v", gRep)
	}
	// Re-importing the exact same ChatGPT export must skip duplicates idempotently!
	gRep2, err := st.ImportChatGPTJSON(ctx, strings.NewReader(chatGPTPayload))
	if err != nil || gRep2.ImportedEpisodes != 0 || gRep2.SkippedDuplicates != 1 {
		t.Fatalf("expected idempotent dedup on ChatGPT re-import, got %+v err=%v", gRep2, err)
	}

	// 3. Claude conversations.json import (chat_messages + content blocks + summary).
	claudePayload := `[
		{
			"uuid": "claude-uuid-1",
			"name": "十年个人数字资产架构探讨",
			"summary": "讨论本地 SQLite + Markdown Vault 作为十年主干存储方案",
			"created_at": "2026-11-12T08:30:00Z",
			"chat_messages": [
				{"sender": "human", "text": "我希望个人数据完全在本地可迁移且十年后仍可读。"},
				{"sender": "assistant", "content": [{"type": "text", "text": "使用纯 Markdown Vault + append-only 事件日志是最抗衰减的方案。"}]}
			]
		}
	]`
	cRep, err := st.ImportClaudeJSON(ctx, strings.NewReader(claudePayload))
	if err != nil {
		t.Fatalf("ImportClaudeJSON: %v", err)
	}
	if cRep.ImportedEpisodes != 1 {
		t.Fatalf("unexpected Claude report: %+v", cRep)
	}

	// 4. Verify all imported sources are immediately recallable via SearchHybrid!
	hits1, err := st.SearchHybrid(ctx, "FOC 电机控制", nil, 5)
	if err != nil || len(hits1) == 0 {
		t.Fatalf("expected Hermes topic fact searchable, hits=%+v err=%v", hits1, err)
	}
	hits2, err := st.SearchHybrid(ctx, "中文 FTS5 分词", nil, 5)
	if err != nil || len(hits2) == 0 || !strings.Contains(hits2[0].Content, "ChatGPT历史导入") {
		t.Fatalf("expected ChatGPT episode searchable, hits=%+v err=%v", hits2, err)
	}
	hits3, err := st.SearchHybrid(ctx, "十年个人数字资产", nil, 5)
	if err != nil || len(hits3) == 0 || !strings.Contains(hits3[0].Content, "Claude历史导入") {
		t.Fatalf("expected Claude episode searchable, hits=%+v err=%v", hits3, err)
	}
}
