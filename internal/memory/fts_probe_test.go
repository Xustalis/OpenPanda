// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"database/sql"
	"math"
	"testing"

	_ "modernc.org/sqlite"
)

func TestModerncSQLiteFTS5AndHanBigrams(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	if _, err := db.Exec(`CREATE VIRTUAL TABLE memory_fts USING fts5(doc_id UNINDEXED, tokens, tokenize='unicode61')`); err != nil {
		t.Fatalf("modernc.org/sqlite FTS5 unavailable: %v", err)
	}

	docs := []struct {
		id   string
		text string
	}{
		{"d1", "2024年准备全国大学生机器人竞赛红头文件与赛区公示"},
		{"d2", "Go 零 CGO 构建约束与 SQLite WAL 性能优化笔记"},
		{"d3", "2026年减脂计划：每天晚饭后散步四十分钟，忌夜宵"},
	}
	for _, d := range docs {
		if _, err := db.Exec(`INSERT INTO memory_fts(doc_id, tokens) VALUES(?, ?)`, d.id, PreTokenizeFTS(d.text)); err != nil {
			t.Fatalf("insert %s: %v", d.id, err)
		}
	}

	q := BuildFTSQuery("机器人竞赛 红头文件")
	if q == "" {
		t.Fatal("expected non-empty FTS query")
	}
	var gotID string
	err = db.QueryRow(`SELECT doc_id FROM memory_fts WHERE memory_fts MATCH ? ORDER BY bm25(memory_fts) LIMIT 1`, q).Scan(&gotID)
	if err != nil {
		t.Fatalf("fts5 query failed: %v", err)
	}
	if gotID != "d1" {
		t.Fatalf("got top doc %q, want d1", gotID)
	}
}

func TestQuantizeInt8CosineAccuracy(t *testing.T) {
	a := make([]float32, 1536)
	b := make([]float32, 1536)
	for i := range a {
		a[i] = float32(math.Sin(float64(i) * 0.13))
		b[i] = float32(math.Sin(float64(i)*0.13 + 0.1))
	}
	qa, _ := QuantizeInt8(a)
	qb, _ := QuantizeInt8(b)
	if len(qa) != 1536 {
		t.Fatalf("quantized length = %d, want 1536", len(qa))
	}

	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	exact := dot / (math.Sqrt(na) * math.Sqrt(nb))
	approx := CosineInt8(qa, qb)
	if math.Abs(exact-approx) > 0.005 {
		t.Fatalf("int8 cosine drift too high: exact=%.6f approx=%.6f", exact, approx)
	}
}
