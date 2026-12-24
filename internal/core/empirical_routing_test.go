// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/skills"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestEmpiricalAgentMultiplierReadsHarnessAttemptResults(t *testing.T) {
	db := testdb.Open(t)
	fn := empiricalAgentMultiplier(db)

	if got := fn("claude_code"); got != 1.0 {
		t.Fatalf("cold-start multiplier = %v, want 1.0", got)
	}

	insert := func(ts int64, payload map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(payload)
		if _, err := db.ExecContext(context.Background(),
			`INSERT INTO task_events (task_id, ts, type, data_json) VALUES ('t1', ?, 'harness_attempt_result', ?)`,
			ts, string(raw)); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}

	now := time.Now().Unix()
	for i := 0; i < 4; i++ {
		insert(now, map[string]any{"agent": "claude_code", "ok": true})
		insert(now, map[string]any{"agent": "flaky_agent", "ok": false})
	}
	// Non-agent-fault failures must be excluded from the denominator.
	insert(now, map[string]any{"agent": "excused_agent", "ok": false, "cancelled": true, "reason": "aborted"})
	insert(now, map[string]any{"agent": "excused_agent", "ok": false, "exit_code": 124, "reason": "adapter timed out (hard limit)"})
	insert(now, map[string]any{"agent": "excused_agent", "ok": false, "reason": "error_max_turns"})
	insert(now, map[string]any{"agent": "excused_agent", "ok": false, "reason": "hit turn cap"})
	insert(now, map[string]any{"agent": "excused_agent", "ok": false, "reason": "max_turns reached"})
	insert(now, map[string]any{"agent": "excused_agent", "ok": false, "reason": "context canceled"})
	insert(now, map[string]any{"agent": "excused_agent", "ok": false, "reason": "context deadline exceeded"})
	// Tool-call fuse exhaustion (exit 124 with the fuse message) IS an agent fault.
	for i := 0; i < 4; i++ {
		insert(now, map[string]any{
			"agent":     "loop_agent",
			"ok":        false,
			"exit_code": 124,
			"reason":    "agent tool-call budget exhausted: the run kept calling tools past its fuse and was killed before it could loop indefinitely",
		})
	}

	// Re-instantiate after seeding to bypass the 5s snapshot cache used during
	// a single rankAgents pass.
	fn = empiricalAgentMultiplier(db)
	if got := fn("claude_code"); got <= 1.0 {
		t.Fatalf("reliable agent multiplier = %v, want > 1.0", got)
	}
	if got := fn("flaky_agent"); got >= 1.0 {
		t.Fatalf("flaky agent multiplier = %v, want < 1.0", got)
	}
	if got := fn("excused_agent"); got != 1.0 {
		t.Fatalf("non-agent-fault attempts must be excluded, got multiplier %v, want 1.0", got)
	}
	if got := fn("loop_agent"); got >= 1.0 {
		t.Fatalf("tool-call fuse exhaustion must count as agent fault, got %v, want < 1.0", got)
	}
}

func TestEmpiricalAgentMultiplierTSFilterBeforeLimitAndErrorBackoff(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Now().Unix()
	oldTS := time.Now().AddDate(0, 0, -45).Unix()

	// Insert 4 recent wins BEFORE 510 newer-id stale (>30d) rows so pushing
	// ts >= ? inside the subquery is required to keep the recent wins visible.
	for i := 0; i < 4; i++ {
		raw, _ := json.Marshal(map[string]any{"agent": "recent_agent", "ok": true})
		if _, err := db.ExecContext(ctx,
			`INSERT INTO task_events (task_id, ts, type, data_json) VALUES ('t1', ?, 'harness_attempt_result', ?)`,
			now, string(raw)); err != nil {
			t.Fatalf("insert recent: %v", err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 510; i++ {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO task_events (task_id, ts, type, data_json) VALUES ('t1', ?, 'harness_attempt_result', '{"agent":"old_agent","ok":false}')`,
			oldTS); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert old: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	fn := empiricalAgentMultiplier(db)
	if got := fn("recent_agent"); got <= 1.0 {
		t.Fatalf("recent agent multiplier = %v, want > 1.0 (old rows must not crowd out LIMIT 500)", got)
	}

	// Verify closed DB triggers error backoff cleanly without panicking.
	closedDB := testdb.Open(t)
	_ = closedDB.Close()
	broken := empiricalAgentMultiplier(closedDB)
	if got := broken("a"); got != 1.0 {
		t.Fatalf("closed db multiplier = %v, want 1.0", got)
	}
	if got := broken("b"); got != 1.0 {
		t.Fatalf("backoff db multiplier = %v, want 1.0", got)
	}
}

func TestStagnationDistinguishesNumbersAndCJK(t *testing.T) {
	cases := []struct {
		name string
		a, b string
	}{
		{
			name: "HTTP error codes 404 vs 500",
			a:    "运行集成测试失败：返回错误状态码 404，请检查路由配置",
			b:    "运行集成测试失败：返回错误状态码 500，请检查路由配置",
		},
		{
			name: "test counts 3/5 vs 5/5",
			a:    "Test suite completed with 3/5 tests passing after patch one",
			b:    "Test suite completed with 5/5 tests passing after patch two",
		},
		{
			name: "single digit 0 vs 1",
			a:    "Finished checking module integration report with exit code 0 after rebuild",
			b:    "Finished checking module integration report with exit code 1 after rebuild",
		},
		{
			name: "PASS vs FAIL flip",
			a:    "Integration suite verification finished cleanly with final status PASS across components",
			b:    "Integration suite verification finished cleanly with final status FAIL across components",
		},
		{
			name: "ok vs error flip",
			a:    "Verification pipeline executed against staging cluster and reported result ok overall",
			b:    "Verification pipeline executed against staging cluster and reported result error overall",
		},
		{
			name: "true vs false flip",
			a:    "Contract validation summary confirmed assertion flag converged to true right now",
			b:    "Contract validation summary confirmed assertion flag converged to false right now",
		},
	}
	for _, tc := range cases {
		if isOutputStagnant(tc.a, tc.b, "", "") {
			t.Fatalf("%s must not be classified as stagnant", tc.name)
		}
	}
	same := "已完成模块编译并检查全部边界条件，但仍有部分依赖需要进一步验证"
	if !isOutputStagnant(same, same, "", "") {
		t.Fatal("identical output must be classified as stagnant")
	}
}

func TestTier2ApprovalRecordsOutcomeAndSkillHistory(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := NewTaskStore(db, logger)
	tracker := skills.NewTracker(skills.NewStore(t.TempDir())).WithDB(db)
	c := &Core{
		nodeID:  "node-a",
		db:      db,
		store:   store,
		tracker: tracker,
		logger:  logger,
	}

	task, err := store.Create(ctx, "", "alpha", "Deploy migration", "node-a", nil)
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE tasks SET state=?, requires_json=? WHERE task_id=?`,
		StateRunning, `["build","deploy"]`, task.TaskID); err != nil {
		t.Fatalf("prepare running task: %v", err)
	}
	if err := store.PauseWithResultAttempt(ctx, task.TaskID, "node-a", task.AttemptID, map[string]any{
		"ok": true, "exit_code": 0, "stdout": "ready", "files_changed": []string{"schema.sql"},
	}); err != nil {
		t.Fatalf("pause for approval: %v", err)
	}

	var obsBefore, histBefore int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events WHERE kind = 'task.outcome'`).Scan(&obsBefore)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM skill_task_history`).Scan(&histBefore)
	if obsBefore != 0 || histBefore != 0 {
		t.Fatalf("parking must not record outcome or skill history: obs=%d hist=%d", obsBefore, histBefore)
	}

	if _, _, err := c.ResumeApproved(ctx, task.TaskID); err != nil {
		t.Fatalf("ResumeApproved: %v", err)
	}

	var obsAfter, histAfter int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events WHERE kind = 'task.outcome'`).Scan(&obsAfter)
	var outcome, sig string
	err = db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(outcome),''), COALESCE(MAX(signature),'') FROM skill_task_history`).Scan(&histAfter, &outcome, &sig)
	if err != nil {
		t.Fatalf("query skill_task_history: %v", err)
	}
	if obsAfter != 1 {
		t.Fatalf("memory_events task.outcome count = %d, want 1", obsAfter)
	}
	if histAfter != 1 || outcome != "success" || sig != "build+deploy" {
		t.Fatalf("skill_task_history = count=%d outcome=%q sig=%q, want 1 success build+deploy", histAfter, outcome, sig)
	}
}
