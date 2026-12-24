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
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestSearchSessionTranscriptsUsesV105FTSAndSkipsS0(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "openpanda.db")
	db := testdb.OpenFile(t, dbPath)
	sessStore := sessions.NewStore(filepath.Join(dir, "sessions"))
	sess, err := sessStore.Create("部署回顾", "chat")
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	if _, err := sessStore.AppendTurn(sess.ID, sessions.Turn{
		Role: "assistant",
		Text: "上周我们确认了零 CGO 的发布构建流程，并保留了回归测试。",
		TS:   time.Now().Add(-2 * time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("AppendTurn normal turn: %v", err)
	}
	if _, err := sessStore.AppendTurn(sess.ID, sessions.Turn{
		Role: "user",
		Text: "这是密钥 sk-1234567890abcdefghijklmnop 不要泄露部署流程",
		TS:   time.Now().Add(-time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("AppendTurn secret turn: %v", err)
	}

	cfg := &config.Config{}
	cfg.Storage.DBPath = dbPath
	e := &Engine{db: db, cfg: cfg}

	out := e.searchSessionTranscripts(context.Background(), "发布构建流程", 5)
	if !strings.Contains(out, "零 CGO") {
		t.Fatalf("expected FTS recall hit for Chinese query, got: %s", out)
	}
	if strings.Contains(out, "sk-1234567890") {
		t.Fatalf("S0 secret leaked into session_transcript_fts search: %s", out)
	}

	var ftsRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM session_transcript_fts`).Scan(&ftsRows); err != nil || ftsRows != 1 {
		t.Fatalf("expected exactly 1 indexed non-S0 turn in session_transcript_fts, got count=%d err=%v", ftsRows, err)
	}
}

func TestTodoToolsCRUD(t *testing.T) {
	db := testdb.Open(t)
	reg := entry.NewRegistry()
	registerTodoTools(reg, db)

	addTool, ok := reg.Lookup("todo_add")
	if !ok {
		t.Fatal("todo_add not registered")
	}
	msg, err := addTool.Run(context.Background(), map[string]any{
		"title":    "整理季度复盘",
		"priority": "high",
		"due_at":   "2026-12-30 18:00",
	})
	if err != nil || !strings.Contains(msg, "整理季度复盘") {
		t.Fatalf("todo_add failed: msg=%q err=%v", msg, err)
	}

	listTool, _ := reg.Lookup("todo_list")
	listOut, err := listTool.Run(context.Background(), map[string]any{"status": "pending"})
	if err != nil || !strings.Contains(listOut, "整理季度复盘") {
		t.Fatalf("todo_list failed: %q err=%v", listOut, err)
	}

	updTool, _ := reg.Lookup("todo_update")
	updOut, err := updTool.Run(context.Background(), map[string]any{"id": float64(1), "status": "done"})
	if err != nil || !strings.Contains(updOut, "done") {
		t.Fatalf("todo_update failed: %q err=%v", updOut, err)
	}
}

func TestSkillTrackerPersistsAcrossRestarts(t *testing.T) {
	db := testdb.Open(t)
	store := skills.NewStore(t.TempDir())
	t1 := skills.NewTracker(store).WithDB(db)
	for i := 0; i < 2; i++ {
		if sk, err := t1.Record("demo", []string{"go", "test"}, "Run go test", true); err != nil || sk != nil {
			t.Fatalf("record %d: sk=%v err=%v", i, sk, err)
		}
	}
	// Simulate restart with a brand-new Tracker backed by the same DB.
	t2 := skills.NewTracker(store).WithDB(db)
	sk, err := t2.Record("demo", []string{"go", "test"}, "Run go test", true)
	if err != nil || sk == nil {
		t.Fatalf("expected persisted history to trigger pending skill on 3rd run, got sk=%v err=%v", sk, err)
	}
	if sk.Status != skills.StatusPending {
		t.Fatalf("auto-generated skill must be pending approval, got %q", sk.Status)
	}
}

func TestSyncSessionTranscriptFTSPrunesLastSessionAndSkipsS0Title(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "openpanda.db")
	db := testdb.OpenFile(t, dbPath)
	sessStore := sessions.NewStore(filepath.Join(dir, "sessions"))
	cfg := &config.Config{}
	cfg.Storage.DBPath = dbPath
	e := &Engine{db: db, cfg: cfg}

	normal, err := sessStore.Create("正常主题", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessStore.AppendTurn(normal.ID, sessions.Turn{
		Role: "assistant", Text: "讨论了离线同步协议的设计方案", TS: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	secretTitle, err := sessStore.Create("sk-1234567890abcdefghijklmnop", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessStore.AppendTurn(secretTitle.ID, sessions.Turn{
		Role: "assistant", Text: "这段内容因为标题含密钥不应出现在离线同步检索结果中", TS: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	out := e.searchSessionTranscripts(context.Background(), "离线同步", 5)
	if !strings.Contains(out, "离线同步协议") {
		t.Fatalf("expected normal session hit, got: %s", out)
	}
	if strings.Contains(out, "标题含密钥") || strings.Contains(out, "sk-1234567890") {
		t.Fatalf("S0-titled session leaked into FTS search: %s", out)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM session_transcript_fts`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected 1 indexed row, got count=%d err=%v", count, err)
	}

	// Repeat call uses cached stamps cleanly.
	if out2 := e.searchSessionTranscripts(context.Background(), "离线同步", 5); !strings.Contains(out2, "离线同步协议") {
		t.Fatalf("expected cached hit, got: %s", out2)
	}

	// Deleting the last sessions must still prune session_transcript_fts to 0.
	if err := sessStore.Delete(normal.ID); err != nil {
		t.Fatal(err)
	}
	if err := sessStore.Delete(secretTitle.ID); err != nil {
		t.Fatal(err)
	}
	if out3 := e.searchSessionTranscripts(context.Background(), "离线同步", 5); out3 != "[]" {
		t.Fatalf("expected empty result after deleting all sessions, got: %s", out3)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM session_transcript_fts`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected orphan pruning when 0 sessions remain, got count=%d err=%v", count, err)
	}
}

func TestSyncSessionTranscriptFTSHandlesDBSwapAndInPlaceRewrite(t *testing.T) {
	dir := t.TempDir()
	db1 := testdb.OpenFile(t, filepath.Join(dir, "db1.db"))
	db2 := testdb.OpenFile(t, filepath.Join(dir, "db2.db"))
	sessStore := sessions.NewStore(filepath.Join(dir, "sessions"))
	cfg := &config.Config{}
	cfg.Storage.DBPath = filepath.Join(dir, "db1.db")
	e := &Engine{db: db1, cfg: cfg}

	fixedTS := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC).Unix()
	sess, err := sessStore.Create("原地编辑测试", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessStore.AppendTurn(sess.ID, sessions.Turn{
		Role: "assistant", Text: "初始版本的火星登陆计划", TS: fixedTS,
	}); err != nil {
		t.Fatal(err)
	}
	if out := e.searchSessionTranscripts(context.Background(), "火星登陆", 5); !strings.Contains(out, "初始版本") {
		t.Fatalf("initial search failed: %s", out)
	}

	// Swap e.db to a fresh empty DB: stamp cache MUST reset and index into db2.
	e.db = db2
	if out := e.searchSessionTranscripts(context.Background(), "火星登陆", 5); !strings.Contains(out, "初始版本") {
		t.Fatalf("search after DB swap failed: %s", out)
	}
	var db2Count int
	if err := db2.QueryRow(`SELECT COUNT(*) FROM session_transcript_fts`).Scan(&db2Count); err != nil || db2Count != 1 {
		t.Fatalf("expected db2 FTS populated after swap, count=%d err=%v", db2Count, err)
	}

	// In-place rewrite keeping the exact same turn count (1) and maxTS (fixedTS):
	// stale phrase must vanish and new phrase must be searchable.
	time.Sleep(10 * time.Millisecond)
	if _, err := sessStore.Update(sess.ID, func(s *sessions.Session) error {
		s.Turns[0].Text = "修订后的木星轨道方案"
		s.Turns[0].TS = fixedTS
		return nil
	}); err != nil {
		t.Fatalf("Update rewritten session: %v", err)
	}
	if outOld := e.searchSessionTranscripts(context.Background(), "火星登陆", 5); outOld != "[]" {
		t.Fatalf("stale text survived in-place rewrite with same count/maxTS: %s", outOld)
	}
	if outNew := e.searchSessionTranscripts(context.Background(), "木星轨道", 5); !strings.Contains(outNew, "修订后") {
		t.Fatalf("rewritten text missing from FTS index: %s", outNew)
	}
}

func TestTodoToolsRespectPersonalMemoryGate(t *testing.T) {
	db := testdb.Open(t)
	reg := entry.NewRegistry()
	registerTodoTools(reg, db)
	deniedCtx := memory.WithoutPersonalMemory(context.Background())

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"todo_add", map[string]any{"title": "秘密待办"}},
		{"todo_list", map[string]any{}},
		{"todo_update", map[string]any{"id": float64(1), "status": "done"}},
	} {
		tool, ok := reg.Lookup(tc.name)
		if !ok {
			t.Fatalf("%s not registered", tc.name)
		}
		if _, err := tool.Run(deniedCtx, tc.args); err == nil || !strings.Contains(err.Error(), "personal memory") {
			t.Fatalf("%s must fail when personal memory is disallowed, got err=%v", tc.name, err)
		}
	}
}
