// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestChineseParaphrasePreferenceClustering(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	eng := memory.NewPreferenceEngine(db)
	if _, err := eng.Observe(ctx, "user", "reply_style", "回复尽量结论先行保持简洁", "chat:1"); err != nil {
		t.Fatalf("observe 1: %v", err)
	}
	if _, err := eng.Observe(ctx, "user", "reply_style", "回复尽量结论先行保持简洁明了", "chat:2"); err != nil {
		t.Fatalf("observe 2: %v", err)
	}
	res, err := eng.Observe(ctx, "user", "reply_style", "回复尽量结论先行保持简洁清晰", "chat:3")
	if err != nil {
		t.Fatalf("observe 3: %v", err)
	}
	if res.Status != "promoted" || res.ObservationCount < 3 {
		t.Fatalf("expected paraphrased Chinese preference to cluster and promote, got %+v", res)
	}
}

func TestBriefPreferenceEffectivenessReadsAuditJoin(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Now().Unix()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO tasks(task_id, title, intent, state, owner_node, attempt_id, created_at, updated_at) VALUES('t-ok', 'build', 'build', 'done', 'local', 'a1', ?, ?), ('t-fail', 'deploy', 'deploy', 'failed', 'local', 'a2', ?, ?)`,
		now, now, now, now); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO brief_applied_prefs(id, task_id, project_id, fact_ids_json, applied_at) VALUES('b1', 't-ok', 'demo', '["pref-a"]', ?), ('b2', 't-fail', 'demo', '["pref-a"]', ?)`,
		now, now); err != nil {
		t.Fatalf("seed brief_applied_prefs: %v", err)
	}
	stats := commander.PreferenceEffectiveness(ctx, db)
	if len(stats) != 1 || stats[0].FactID != "pref-a" || stats[0].Done != 1 || stats[0].Failed != 1 || stats[0].SuccessRate != 0.5 {
		t.Fatalf("unexpected preference effectiveness stats: %+v", stats)
	}
}

func TestAutonomySummaryRespectsChineseLocale(t *testing.T) {
	lines := config.SummarizeAutonomyPolicy(config.AutonomyPolicy{Tempo: config.TempoOff}, nil, nil, nil, "zh-CN")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("empty autonomy summary: %v", lines)
	}
	if lines[0][:9] == "Autonomou" {
		t.Fatalf("expected Chinese autonomy summary for zh-CN, got %q", lines[0])
	}
}
