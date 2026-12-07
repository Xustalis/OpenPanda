// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestHybridSemanticVectorRecallWithoutLiteralOverlap(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	lt := NewLongTermStore(db)

	// Store Chinese memory about deadline & competition with ZERO English words.
	if _, err := lt.RecordEpisode(ctx, Episode{
		Granularity: "capture",
		Summary:     "华东赛区大赛报名材料最晚下周五截止提交",
	}); err != nil {
		t.Fatalf("RecordEpisode: %v", err)
	}
	if _, err := lt.UpsertFact(ctx, LongTermFact{
		Scope:   "user",
		AttrKey: "finance.tax_reminder",
		Content: "每年三月需要核对个人所得税发票抵扣",
	}); err != nil {
		t.Fatalf("UpsertFact: %v", err)
	}

	// Verify memory_vectors rows were populated automatically during writes!
	var vecCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors`).Scan(&vecCount); err != nil || vecCount < 2 {
		t.Fatalf("expected >=2 auto-indexed memory_vectors rows, got %d err=%v", vecCount, err)
	}

	// Query in English ("competition deadline") with ZERO literal FTS5 overlap -> semantic vector MUST recall the Chinese episode!
	hits, err := lt.SearchHybrid(ctx, "competition deadline", nil, 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("expected semantic vector hit for 'competition deadline', got hits=%v err=%v", hits, err)
	}
	if !strings.Contains(hits[0].Content, "报名材料") {
		t.Fatalf("expected top semantic hit to be competition deadline episode, got %+v", hits[0])
	}

	// Query in English ("tax invoice") -> semantic vector MUST recall the Chinese tax fact!
	taxHits, err := lt.SearchHybrid(ctx, "tax invoice", nil, 5)
	if err != nil || len(taxHits) == 0 || !strings.Contains(taxHits[0].Content, "发票抵扣") {
		t.Fatalf("expected semantic vector hit for 'tax invoice', got hits=%+v err=%v", taxHits, err)
	}

	// Loopback enforcement on LocalHTTPEmbedder blocks remote cloud hosts for S1 safety.
	if _, err := NewLocalHTTPEmbedder("https://api.openai.com/v1/embeddings", "text-embedding-3-small"); err == nil {
		t.Fatalf("expected non-loopback embedding endpoint to be rejected")
	}
	if _, err := NewLocalHTTPEmbedder("http://127.0.0.1:11434/api/embeddings", "nomic-embed-text"); err != nil {
		t.Fatalf("expected loopback ollama endpoint to be allowed: %v", err)
	}
}
