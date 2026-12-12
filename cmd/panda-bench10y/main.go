// SPDX-License-Identifier: AGPL-3.0-or-later

// Command panda-bench10y is the v0.2.0 Phase 0 empirical benchmark for 10-year
// memory storage and retrieval using pure-Go modernc.org/sqlite (CGO_ENABLED=0).
// It synthesizes 3,650 daily episodes + 20,000 time-aware facts + 50 campaigns,
// populates FTS5 (Han bigram pre-tokenized) and int8 quantized vectors, and
// measures disk footprint, heap/RSS delta, query latency (P50/P95/P99),
// Top-5 recall, and temporal-awareness accuracy.
//
// Vectors come from a real embedding model when OPENPANDA_EVAL_EMBED_ENDPOINT
// names a loopback endpoint; without it the n-gram fallback embedder is used,
// which measures the storage and retrieval machinery and not semantic quality.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	_ "modernc.org/sqlite"
)

type benchReport struct {
	GOOS                 string  `json:"goos"`
	GOARCH               string  `json:"goarch"`
	NumCPU               int     `json:"num_cpu"`
	GoVersion            string  `json:"go_version"`
	FTS5Supported        bool    `json:"fts5_supported"`
	Episodes             int     `json:"episodes"`
	Facts                int     `json:"facts"`
	Campaigns            int     `json:"campaigns"`
	VectorDims           int     `json:"vector_dims"`
	ModelTag             string  `json:"model_tag"`
	SeedDurationMS       int64   `json:"seed_duration_ms"`
	DBBytes              int64   `json:"db_bytes"`
	DBSizeMB             float64 `json:"db_size_mb"`
	HeapBeforeMB         float64 `json:"heap_before_mb"`
	HeapAfterQueryMB     float64 `json:"heap_after_query_mb"`
	HeapDeltaMB          float64 `json:"heap_delta_mb"`
	FTSOnlyP50MS         float64 `json:"fts_only_p50_ms"`
	FTSOnlyP95MS         float64 `json:"fts_only_p95_ms"`
	FTSOnlyP99MS         float64 `json:"fts_only_p99_ms"`
	HybridTopKP50MS      float64 `json:"hybrid_topk_p50_ms"`
	HybridTopKP95MS      float64 `json:"hybrid_topk_p95_ms"`
	HybridTopKP99MS      float64 `json:"hybrid_topk_p99_ms"`
	HybridTop5RecallRate float64 `json:"hybrid_top5_recall_rate"`
	FullScanVecP50MS     float64 `json:"full_scan_vec_p50_ms"`
	FullScanVecP95MS     float64 `json:"full_scan_vec_p95_ms"`
	Top5RecallRate       float64 `json:"top5_recall_rate"`
	TemporalAccuracyRate float64 `json:"temporal_accuracy_rate"`
}

func main() {
	var (
		episodes  = flag.Int("episodes", 3650, "number of daily episodes (10 years)")
		facts     = flag.Int("facts", 20000, "number of time-aware facts")
		campaigns = flag.Int("campaigns", 50, "number of long-horizon campaigns")
		queries   = flag.Int("queries", 100, "number of timed queries per mode")
		dbDir     = flag.String("dir", "", "optional directory for benchmark sqlite file (defaults to temp dir)")
		jsonOut   = flag.Bool("json", false, "print JSON report")
	)
	flag.Parse()

	ctx := context.Background()
	embedder, err := benchEmbedder()
	if err != nil {
		fatal("embedding endpoint: %v", err)
	}
	probe, err := embedder.EmbedInt8(ctx, "probe")
	if err != nil || len(probe) == 0 {
		fatal("embed probe: %v", err)
	}
	dims := len(probe)

	workDir := *dbDir
	cleanup := false
	if workDir == "" {
		var err error
		workDir, err = os.MkdirTemp("", "panda-bench10y-*")
		if err != nil {
			fatal("mkdirtemp: %v", err)
		}
		cleanup = true
	}
	if cleanup {
		defer os.RemoveAll(workDir)
	}
	dbPath := filepath.Join(workDir, "bench10y.db")
	_ = os.Remove(dbPath)

	runtime.GC()
	var memBefore runtime.MemStats
	runtime.ReadMemStats(&memBefore)

	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)")
	if err != nil {
		fatal("open db: %v", err)
	}
	defer db.Close()

	if err := initSchema(db); err != nil {
		fatal("init schema: %v", err)
	}

	startSeed := time.Now()
	needleQueries, temporalChecks, err := seedData(ctx, db, embedder, *episodes, *facts, *campaigns)
	if err != nil {
		fatal("seed data: %v", err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		fatal("wal checkpoint: %v", err)
	}
	seedDur := time.Since(startSeed)

	st, err := os.Stat(dbPath)
	if err != nil {
		fatal("stat db: %v", err)
	}

	// Benchmark 1: FTS5-only retrieval (top-50 candidates -> top-5)
	ftsLat := make([]float64, 0, *queries)
	hits := 0
	for i := 0; i < *queries; i++ {
		nq := needleQueries[i%len(needleQueries)]
		t0 := time.Now()
		ids, err := queryFTS(db, nq.query, 50)
		if err != nil {
			fatal("fts query: %v", err)
		}
		ftsLat = append(ftsLat, float64(time.Since(t0).Microseconds())/1000.0)
		for k := 0; k < len(ids) && k < 5; k++ {
			if ids[k] == nq.wantID {
				hits++
				break
			}
		}
	}

	// Benchmark 2: Two-stage Hybrid (FTS5 top-50 candidates -> int8 cosine rerank + RRF)
	hybridLat := make([]float64, 0, *queries)
	hybridHits := 0
	for i := 0; i < *queries; i++ {
		nq := needleQueries[i%len(needleQueries)]
		qVec, err := embedder.EmbedInt8(ctx, nq.query)
		if err != nil {
			fatal("embed query: %v", err)
		}
		t0 := time.Now()
		ids, err := queryHybridTwoStage(db, nq.query, qVec, 50, 5)
		if err != nil {
			fatal("hybrid query: %v", err)
		}
		hybridLat = append(hybridLat, float64(time.Since(t0).Microseconds())/1000.0)
		for _, id := range ids {
			if id == nq.wantID {
				hybridHits++
				break
			}
		}
	}

	// Benchmark 3: Pure brute-force int8 vector scan across all 20,000 facts (10 samples)
	scanSamples := 10
	fullScanLat := make([]float64, 0, scanSamples)
	for i := 0; i < scanSamples; i++ {
		nq := needleQueries[i%len(needleQueries)]
		qVec, err := embedder.EmbedInt8(ctx, nq.query)
		if err != nil {
			fatal("embed query: %v", err)
		}
		t0 := time.Now()
		if _, err := queryFullVectorScan(db, qVec, 5); err != nil {
			fatal("full vector scan: %v", err)
		}
		fullScanLat = append(fullScanLat, float64(time.Since(t0).Microseconds())/1000.0)
	}

	// Temporal awareness check: active fact (valid_to IS NULL) must win over superseded historical values.
	tempOK := 0
	for _, tc := range temporalChecks {
		var gotContent string
		err := db.QueryRow(
			`SELECT content FROM memory_facts WHERE attr_key = ? AND valid_to IS NULL ORDER BY valid_from DESC LIMIT 1`,
			tc.attrKey,
		).Scan(&gotContent)
		if err == nil && strings.Contains(gotContent, tc.wantCurrent) {
			tempOK++
		}
	}

	runtime.GC()
	var memAfter runtime.MemStats
	runtime.ReadMemStats(&memAfter)

	rep := benchReport{
		GOOS:                 runtime.GOOS,
		GOARCH:               runtime.GOARCH,
		NumCPU:               runtime.NumCPU(),
		GoVersion:            runtime.Version(),
		FTS5Supported:        true,
		Episodes:             *episodes,
		Facts:                *facts,
		Campaigns:            *campaigns,
		VectorDims:           dims,
		ModelTag:             embedder.ModelTag(),
		SeedDurationMS:       seedDur.Milliseconds(),
		DBBytes:              st.Size(),
		DBSizeMB:             round2(float64(st.Size()) / (1024 * 1024)),
		HeapBeforeMB:         round2(float64(memBefore.HeapAlloc) / (1024 * 1024)),
		HeapAfterQueryMB:     round2(float64(memAfter.HeapAlloc) / (1024 * 1024)),
		HeapDeltaMB:          round2(float64(int64(memAfter.HeapAlloc)-int64(memBefore.HeapAlloc)) / (1024 * 1024)),
		FTSOnlyP50MS:         round2(percentile(ftsLat, 50)),
		FTSOnlyP95MS:         round2(percentile(ftsLat, 95)),
		FTSOnlyP99MS:         round2(percentile(ftsLat, 99)),
		HybridTopKP50MS:      round2(percentile(hybridLat, 50)),
		HybridTopKP95MS:      round2(percentile(hybridLat, 95)),
		HybridTopKP99MS:      round2(percentile(hybridLat, 99)),
		HybridTop5RecallRate: round2(float64(hybridHits) / float64(*queries)),
		FullScanVecP50MS:     round2(percentile(fullScanLat, 50)),
		FullScanVecP95MS:     round2(percentile(fullScanLat, 95)),
		Top5RecallRate:       round2(float64(hits) / float64(*queries)),
		TemporalAccuracyRate: round2(float64(tempOK) / float64(len(temporalChecks))),
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return
	}
	fmt.Printf("OpenPanda v0.2.0 10-Year Memory Benchmark (%s/%s, %d CPU, %s)\n", rep.GOOS, rep.GOARCH, rep.NumCPU, rep.GoVersion)
	fmt.Printf("  Dataset:   %d episodes + %d facts + %d campaigns (%d-dim int8 vectors, model %s)\n", rep.Episodes, rep.Facts, rep.Campaigns, rep.VectorDims, rep.ModelTag)
	fmt.Printf("  Seed time: %d ms | DB size: %.2f MB (target < 150 MB)\n", rep.SeedDurationMS, rep.DBSizeMB)
	fmt.Printf("  Heap:      before=%.2f MB after=%.2f MB delta=%.2f MB (target < 25 MB)\n", rep.HeapBeforeMB, rep.HeapAfterQueryMB, rep.HeapDeltaMB)
	fmt.Printf("  FTS5 only: P50=%.2f ms  P95=%.2f ms  P99=%.2f ms (target P95 < 50 ms)\n", rep.FTSOnlyP50MS, rep.FTSOnlyP95MS, rep.FTSOnlyP99MS)
	fmt.Printf("  Hybrid:    P50=%.2f ms  P95=%.2f ms  P99=%.2f ms (FTS5 top-50 + int8 rerank)\n", rep.HybridTopKP50MS, rep.HybridTopKP95MS, rep.HybridTopKP99MS)
	fmt.Printf("  Full scan: P50=%.2f ms  P95=%.2f ms (%d x %d int8 brute-force)\n", rep.FullScanVecP50MS, rep.FullScanVecP95MS, rep.Facts, rep.VectorDims)
	fmt.Printf("  Quality:   Top-5 Recall=%.0f%% (target >= 90%%) | Hybrid Top-5=%.0f%% | Temporal=%.0f%% (target >= 85%%)\n", rep.Top5RecallRate*100, rep.HybridTop5RecallRate*100, rep.TemporalAccuracyRate*100)
}

// benchEmbedder picks the vector source: the loopback endpoint named by
// OPENPANDA_EVAL_EMBED_ENDPOINT when it is set, the zero-dependency n-gram
// fallback otherwise.
func benchEmbedder() (memory.Embedder, error) {
	endpoint := strings.TrimSpace(os.Getenv("OPENPANDA_EVAL_EMBED_ENDPOINT"))
	if endpoint == "" {
		return memory.NewLocalSemanticEmbedder(), nil
	}
	return memory.NewLocalHTTPEmbedder(endpoint, strings.TrimSpace(os.Getenv("OPENPANDA_EVAL_EMBED_MODEL")))
}

func initSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE memory_facts (
			fact_id TEXT PRIMARY KEY,
			scope TEXT NOT NULL,
			attr_key TEXT NOT NULL,
			content TEXT NOT NULL,
			confidence REAL NOT NULL,
			valid_from INTEGER NOT NULL,
			valid_to INTEGER,
			superseded_by TEXT,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX idx_facts_attr_active ON memory_facts(attr_key, valid_to, valid_from DESC)`,
		`CREATE TABLE memory_episodes (
			episode_id TEXT PRIMARY KEY,
			granularity TEXT NOT NULL,
			period_key TEXT NOT NULL,
			summary TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE memory_vectors (
			doc_id TEXT PRIMARY KEY,
			model_tag TEXT NOT NULL,
			vec BLOB NOT NULL
		)`,
		`CREATE VIRTUAL TABLE memory_fts USING fts5(doc_id UNINDEXED, tokens, tokenize='unicode61')`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return err
		}
	}
	return nil
}

type needleQuery struct {
	query  string
	wantID string
}

type temporalCheck struct {
	attrKey     string
	wantCurrent string
}

func seedData(ctx context.Context, db *sql.DB, embedder memory.Embedder, episodes, facts, campaigns int) ([]needleQuery, []temporalCheck, error) {
	topics := []string{
		"机器人竞赛红头文件与赛区确认",
		"分布式系统共识与单主脑租约设计",
		"减脂饮食与晚间散步节律记录",
		"开源项目发布门禁与交叉编译优化",
		"朋友聚餐人情往来与周末徒步安排",
		"论文阅读笔记与实验消融结果整理",
		"家用香橙派低功耗部署与内网穿透",
		"桌面效率工具快捷键与审美偏好",
	}

	tx, err := db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	stmtEp, err := tx.Prepare(`INSERT INTO memory_episodes(episode_id, granularity, period_key, summary, created_at) VALUES(?, 'daily', ?, ?, ?)`)
	if err != nil {
		return nil, nil, err
	}
	defer stmtEp.Close()

	stmtFact, err := tx.Prepare(`INSERT INTO memory_facts(fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, updated_at) VALUES(?, ?, ?, ?, 0.9, ?, ?, ?, ?)`)
	if err != nil {
		return nil, nil, err
	}
	defer stmtFact.Close()

	stmtVec, err := tx.Prepare(`INSERT INTO memory_vectors(doc_id, model_tag, vec) VALUES(?, ?, ?)`)
	if err != nil {
		return nil, nil, err
	}
	defer stmtVec.Close()

	stmtFTS, err := tx.Prepare(`INSERT INTO memory_fts(doc_id, tokens) VALUES(?, ?)`)
	if err != nil {
		return nil, nil, err
	}
	defer stmtFTS.Close()

	baseTime := time.Date(2016, 1, 1, 9, 0, 0, 0, time.UTC)
	for i := 0; i < episodes; i++ {
		day := baseTime.AddDate(0, 0, i)
		id := fmt.Sprintf("ep-%04d", i)
		summary := fmt.Sprintf("%s 日记：推进%s，同步更新阶段进度第 %d 天。", day.Format("2006-01-02"), topics[i%len(topics)], i)
		if _, err := stmtEp.Exec(id, day.Format("2006-01-02"), summary, day.Unix()); err != nil {
			return nil, nil, err
		}
		if _, err := stmtFTS.Exec(id, memory.PreTokenizeFTS(summary)); err != nil {
			return nil, nil, err
		}
	}

	// Plant 25 distinct needles + 25 temporal evolution chains inside the 20,000 facts.
	needles := make([]needleQuery, 0, 25)
	temporals := make([]temporalCheck, 0, 25)
	for i := 0; i < facts; i++ {
		id := fmt.Sprintf("fact-%05d", i)
		ts := baseTime.AddDate(0, 0, i%3650).Unix()
		scope := "user"
		attrKey := fmt.Sprintf("pref.topic_%03d", i%500)
		content := fmt.Sprintf("长期记录 #%d：围绕%s 形成的工作规则与偏好要点 alpha%d。", i, topics[i%len(topics)], i%97)
		var validTo any = nil
		var supersededBy any = nil

		if i < 25 {
			uniqueTag := fmt.Sprintf("北极星专案%d号蓝图", i+100)
			content = fmt.Sprintf("关键决策档案：%s 要求在华东赛区截止前提交完整测试报告与双域审计证据。", uniqueTag)
			needles = append(needles, needleQuery{
				query:  uniqueTag + " 华东赛区 审计证据",
				wantID: id,
			})
		} else if i >= 25 && i < 75 {
			// 25 pairs of (old superseded fact, current active fact)
			pair := (i - 25) / 2
			attrKey = fmt.Sprintf("user.preference.evolving_%02d", pair)
			if (i-25)%2 == 0 {
				content = fmt.Sprintf("2019年旧偏好：习惯偏好方案旧版-%02d", pair)
				validTo = baseTime.AddDate(5, 0, 0).Unix()
				supersededBy = fmt.Sprintf("fact-%05d", i+1)
			} else {
				cur := fmt.Sprintf("2025年新版偏好-%02d", pair)
				content = fmt.Sprintf("最新确认偏好：已切换为 %s，替代旧习惯", cur)
				ts = baseTime.AddDate(9, 0, 0).Unix()
				temporals = append(temporals, temporalCheck{attrKey: attrKey, wantCurrent: cur})
			}
		}

		if _, err := stmtFact.Exec(id, scope, attrKey, content, ts, validTo, supersededBy, ts); err != nil {
			return nil, nil, err
		}
		if _, err := stmtFTS.Exec(id, memory.PreTokenizeFTS(content)); err != nil {
			return nil, nil, err
		}
		vec, err := embedder.EmbedInt8(ctx, content)
		if err != nil {
			return nil, nil, err
		}
		if _, err := stmtVec.Exec(id, embedder.ModelTag(), vec); err != nil {
			return nil, nil, err
		}
	}

	// Add 50 long-horizon campaigns into FTS index as well.
	for i := 0; i < campaigns; i++ {
		id := fmt.Sprintf("camp-%03d", i)
		text := fmt.Sprintf("十年长程战役 #%d：持续推进 %s 的阶段性里程碑与机会捕获。", i, topics[i%len(topics)])
		if _, err := stmtFTS.Exec(id, memory.PreTokenizeFTS(text)); err != nil {
			return nil, nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return needles, temporals, nil
}

func queryFTS(db *sql.DB, query string, limit int) ([]string, error) {
	q := memory.BuildFTSQuery(query)
	rows, err := db.Query(`SELECT doc_id FROM memory_fts WHERE memory_fts MATCH ? ORDER BY bm25(memory_fts) LIMIT ?`, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func queryHybridTwoStage(db *sql.DB, query string, qVec []byte, candLimit, topK int) ([]string, error) {
	ids, err := queryFTS(db, query, candLimit)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(ids))
	ftsRank := make(map[string]int, len(ids))
	for i, id := range ids {
		args[i] = id
		ftsRank[id] = i + 1
	}
	rows, err := db.Query(`SELECT doc_id, vec FROM memory_vectors WHERE doc_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type scored struct {
		id    string
		score float64
	}
	vecScores := make(map[string]float64, len(ids))
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		vecScores[id] = memory.CosineInt8(qVec, blob)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	res := make([]scored, 0, len(ids))
	for _, id := range ids {
		// RRF-style fusion: FTS rank + bounded cosine boost
		s := 1.0/float64(60+ftsRank[id]) + 0.01*vecScores[id]
		res = append(res, scored{id: id, score: s})
	}
	sort.Slice(res, func(i, j int) bool { return res[i].score > res[j].score })
	if len(res) > topK {
		res = res[:topK]
	}
	out := make([]string, len(res))
	for i, r := range res {
		out[i] = r.id
	}
	return out, nil
}

func queryFullVectorScan(db *sql.DB, qVec []byte, topK int) ([]string, error) {
	rows, err := db.Query(`SELECT doc_id, vec FROM memory_vectors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type scored struct {
		id    string
		score float64
	}
	top := make([]scored, 0, topK+1)
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		s := memory.CosineInt8(qVec, blob)
		if len(top) < topK || s > top[len(top)-1].score {
			top = append(top, scored{id: id, score: s})
			sort.Slice(top, func(i, j int) bool { return top[i].score > top[j].score })
			if len(top) > topK {
				top = top[:topK]
			}
		}
	}
	out := make([]string, len(top))
	for i, r := range top {
		out[i] = r.id
	}
	return out, rows.Err()
}

func percentile(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	idx := int(math.Ceil(p/100.0*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
