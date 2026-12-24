// SPDX-License-Identifier: AGPL-3.0-or-later

package commander

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func seedEntry(t *testing.T, st *memory.LongTermStore, subject, key, content string, shareable bool) memory.Entry {
	t.Helper()
	e, err := st.UpsertEntry(context.Background(), memory.Entry{
		Subject: subject, AttrKey: key, Content: content, Status: memory.EntryStatusActive, Shareable: shareable,
	})
	if err != nil {
		t.Fatalf("seed entry %s/%s: %v", subject, key, err)
	}
	return e
}

func briefLines(brief string) []string {
	var out []string
	for _, line := range strings.Split(brief, "\n") {
		if strings.HasPrefix(line, "- [") {
			out = append(out, line)
		}
	}
	return out
}

func TestBriefCompilerMemoryIsolationWall(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	bc := NewBriefCompiler(st)

	// 1. Whitelisted global working habit -> MUST appear.
	seedEntry(t, st, "world", "go.cgo", "Always keep CGO_ENABLED=0 and pure-Go sqlite", true)
	// 2. Private personal memory (shareable=false) -> MUST NOT leak.
	seedEntry(t, st, "user", "personal.secret", "Private family medical note", false)
	// 3. Sibling project memory -> MUST NOT leak into project:alpha.
	seedEntry(t, st, "project:beta", "beta.rule", "Beta-only deploy target", true)
	// 4. Project lesson for project:alpha -> MUST appear for alpha only.
	if _, err := bc.DistillPostTaskLesson(ctx, memory.NewVault(t.TempDir()), "alpha", "ship the router", "done", nil, "Run make eval-assistant before PR"); err != nil {
		t.Fatalf("DistillPostTaskLesson: %v", err)
	}

	brief, _, err := bc.CompileWithAudit(ctx, "", "alpha", "CGO sqlite PR eval")
	if err != nil {
		t.Fatalf("CompileWithAudit: %v", err)
	}
	if !strings.Contains(brief, "<cognitive_proxy_brief>") || !strings.Contains(brief, "CGO_ENABLED=0") || !strings.Contains(brief, "make eval-assistant") {
		t.Fatalf("missing expected whitelisted/project lines in brief:\n%s", brief)
	}
	if strings.Contains(brief, "Private family medical note") {
		t.Fatalf("ISOLATION WALL BREACH: private personal memory leaked into agent brief:\n%s", brief)
	}
	if strings.Contains(brief, "Beta-only deploy target") {
		t.Fatalf("ISOLATION WALL BREACH: sibling project memory leaked into agent brief:\n%s", brief)
	}
}

func TestBriefCompilerSelectsByRelevance(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	bc := NewBriefCompiler(st)

	relevant := []string{
		"网关超时排查：先看 upstream 连接池",
		"网关超时默认阈值是 30 秒",
		"网关超时告警的值班手册",
	}
	for i, content := range relevant {
		seedEntry(t, st, "world", fmt.Sprintf("ops.gateway.%d", i), content, true)
	}
	topics := []string{"咖啡机清洁", "会议室投影", "打印机耗材", "绿植浇水", "健身房开放", "报销流程", "快递收发", "空调温度", "门禁办理", "停车月卡", "饮水机换水", "图书借阅"}
	for i := 0; i < 21; i++ {
		seedEntry(t, st, "world", fmt.Sprintf("admin.note.%02d", i), fmt.Sprintf("第 %d 条行政通知：%s安排", i, topics[i%len(topics)]), true)
	}

	brief, applied, err := bc.CompileWithAudit(ctx, "", "", "修复网关超时")
	if err != nil {
		t.Fatalf("CompileWithAudit: %v", err)
	}
	lines := briefLines(brief)
	if len(lines) != 3 || len(applied) != 3 {
		t.Fatalf("brief has %d lines (applied %d), want 3:\n%s", len(lines), len(applied), brief)
	}
	for _, content := range relevant {
		if !strings.Contains(brief, content) {
			t.Errorf("brief is missing relevant entry %q:\n%s", content, brief)
		}
	}
	if strings.Contains(brief, "行政通知") {
		t.Fatalf("brief carries irrelevant entries:\n%s", brief)
	}
}

func TestBriefAuditRecordsTaskID(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	bc := NewBriefCompiler(st).WithAuditDB(db)
	seedEntry(t, st, "project:demo", "demo.build", "Demo build uses go build ./...", true)

	brief, _, err := bc.CompileWithAudit(ctx, "task-1", "demo", "build")
	if err != nil {
		t.Fatalf("CompileWithAudit: %v", err)
	}
	if !strings.Contains(brief, "go build ./...") {
		t.Fatalf("brief has no project entry:\n%s", brief)
	}
	var taskID string
	if err := db.QueryRowContext(ctx, `SELECT task_id FROM brief_applied_prefs`).Scan(&taskID); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if taskID != "task-1" {
		t.Fatalf("audit task_id = %q, want task-1", taskID)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM brief_applied_prefs`).Scan(&rows); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("audit rows = %d, want 1", rows)
	}
	// Repeating CompileWithAudit for the same task_id (e.g. supervision round 2)
	// must not insert duplicate audit rows.
	if _, _, err := bc.CompileWithAudit(ctx, "task-1", "demo", "build"); err != nil {
		t.Fatalf("second CompileWithAudit: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM brief_applied_prefs WHERE task_id = 'task-1'`).Scan(&rows); err != nil {
		t.Fatalf("recount audit rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("audit rows after repeat = %d, want 1", rows)
	}
}

func TestBriefAuditMergesNewPrefsOnRepeatRound(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	bc := NewBriefCompiler(st).WithAuditDB(db)
	e1 := seedEntry(t, st, "project:demo", "demo.build", "Demo build uses go build ./...", true)
	e2 := seedEntry(t, st, "project:demo", "demo.lint", "Demo lint uses staticcheck ./...", true)

	if _, _, err := bc.CompileWithAudit(ctx, "task-merge", "demo", "build"); err != nil {
		t.Fatalf("round 1 CompileWithAudit: %v", err)
	}
	if _, _, err := bc.CompileWithAudit(ctx, "task-merge", "demo", "lint"); err != nil {
		t.Fatalf("round 2 CompileWithAudit: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM brief_applied_prefs WHERE task_id = 'task-merge'`).Scan(&count); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("audit rows = %d, want 1", count)
	}
	var raw string
	if err := db.QueryRowContext(ctx, `SELECT fact_ids_json FROM brief_applied_prefs WHERE task_id = 'task-merge'`).Scan(&raw); err != nil {
		t.Fatalf("read fact_ids_json: %v", err)
	}
	if !strings.Contains(raw, e1.EntryID) || !strings.Contains(raw, e2.EntryID) {
		t.Fatalf("merged fact_ids_json = %s, want both %s and %s", raw, e1.EntryID, e2.EntryID)
	}
}

func TestFocusedBriefQueryPreservesIntentFromExecutionFrame(t *testing.T) {
	longHeader := "[execution context]\n" +
		"task: Fix gateway timeout\n" +
		"project: demo\n" +
		"workspace: /Users/dev/very/long/path/" + strings.Repeat("nested/", 40) + "\n\n" +
		"[attempt environment baseline — not current verification]\n" +
		strings.Repeat("go version go1.26 darwin/arm64\n", 15) + "\n\n" +
		"[workspace map — orient yourself before acting]\n" +
		strings.Repeat("internal/foo/bar.go\n", 20) + "\n\n" +
		"Fix the 504 gateway timeout in upstream connection pool retries."
	q := focusedBriefQuery(longHeader)
	if !strings.Contains(q, "Fix gateway timeout") && !strings.Contains(q, "504 gateway timeout") {
		t.Fatalf("focusedBriefQuery dropped task intent:\n%s", q)
	}
	if strings.Contains(q, "attempt environment baseline") {
		t.Fatalf("focusedBriefQuery kept environment baseline noise:\n%s", q)
	}
}

func TestBriefCompilerKeepsIsolationWall(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	bc := NewBriefCompiler(st)

	seedEntry(t, st, "world", "ci.gate", "Always run make gate before a PR", true)
	seedEntry(t, st, "world", "private.note", "Private family medical note about the build", false)
	seedEntry(t, st, "project:other", "other.build", "Other project build target for the build", true)
	seedEntry(t, st, "project:demo", "demo.build", "Demo build uses go build ./...", false)

	brief, _, err := bc.CompileWithAudit(ctx, "", "demo", "make gate build")
	if err != nil {
		t.Fatalf("CompileWithAudit: %v", err)
	}
	if !strings.Contains(brief, "Always run make gate") || !strings.Contains(brief, "go build ./...") {
		t.Fatalf("brief is missing shareable world or current-project entries:\n%s", brief)
	}
	if strings.Contains(brief, "Private family medical note") {
		t.Fatalf("ISOLATION WALL BREACH: non-shareable world entry leaked:\n%s", brief)
	}
	if strings.Contains(brief, "Other project build target") {
		t.Fatalf("ISOLATION WALL BREACH: sibling project entry leaked:\n%s", brief)
	}
}

func TestBriefCompilerCarriesShareableSelfEntries(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	bc := NewBriefCompiler(st)

	seedEntry(t, st, "self", "self.taste.architecture", "拒绝浅层壳子，坚持可验证的真实引擎能力", true)
	seedEntry(t, st, "self", "self.belief.private", "PRIVATE_BELIEF 引擎", false)

	brief, _, err := bc.CompileWithAudit(ctx, "", "", "坚持可验证的真实引擎能力")
	if err != nil {
		t.Fatalf("CompileWithAudit: %v", err)
	}
	if !strings.Contains(brief, "拒绝浅层壳子") {
		t.Fatalf("shareable self entry is missing from the brief:\n%s", brief)
	}
	if strings.Contains(brief, "PRIVATE_BELIEF") {
		t.Fatalf("ISOLATION WALL BREACH: non-shareable self entry leaked:\n%s", brief)
	}
}
