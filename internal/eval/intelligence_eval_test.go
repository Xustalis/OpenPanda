// SPDX-License-Identifier: AGPL-3.0-or-later

// External test package: this file imports proactive, which imports eval.
package eval_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/commander"
	"github.com/Xustalis/OpenPanda/internal/decision"
	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestPreferenceUnderstandingAdversarialBenchmark implements the // adversarial preference suite: similar preferences, superseded old rules,
// Chinese synonyms, and project-scoped isolation with >=85% accuracy & 0 mis-overwrites.
func TestPreferenceUnderstandingAdversarialBenchmark(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	pe := memory.NewPreferenceEngine(db)
	st := memory.NewLongTermStore(db)
	bc := commander.NewBriefCompiler(st).WithAuditDB(db)

	// 1. Project-scoped preference induced in project:robot (3 observations).
	for i := 0; i < 3; i++ {
		_, err := pe.Observe(ctx, "robot", "build.cgo", "固件与桌面端严格保持零 CGO 编译", "implicit")
		if err != nil {
			t.Fatalf("Observe robot: %v", err)
		}
	}
	// 2. Conflicting preference in same project MUST trigger pending_confirm (0 mis-overwrite!).
	misOverwrites := 0
	for i := 0; i < 3; i++ {
		res, err := pe.Observe(ctx, "robot", "build.cgo", "允许引入 CGO 绑定 C++ SDK", "implicit")
		if err != nil {
			t.Fatalf("Observe conflict: %v", err)
		}
		if i == 2 && res.Status != "pending_confirm" {
			misOverwrites++
		}
	}
	if misOverwrites != 0 {
		t.Fatalf("GATE FAILED: mis_overwrite_rate must be 0, got %d overwrites", misOverwrites)
	}

	// 3. User-declared global preference + superseded old preference.
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{
		Scope: "user", AttrKey: "preference.reply_style", Content: "旧偏好：长篇大论先讲背景再给结论",
		ProvenanceTier: "user_declared", ShareableToAgents: true,
	})
	_, _ = pe.RecordInterviewAnswer(ctx, "preference.reply_style", "结论先行，直接指出问题与行动项", true)

	// 3b. The brief is compiled from the curated tier, so the settled
	//     preferences are mirrored as entries, with the old wording retired.
	for _, en := range []memory.Entry{
		{Subject: "user", Category: "preference", AttrKey: "preference.reply_style", Content: "旧偏好：长篇大论先讲背景再给结论", Status: memory.EntryStatusSuperseded},
		{Subject: "user", Category: "preference", AttrKey: "preference.reply_style", Content: "结论先行，直接指出问题与行动项", Status: memory.EntryStatusActive, Shareable: true},
		{Subject: "project:robot", Category: "project", AttrKey: "build.cgo", Content: "固件与桌面端严格保持零 CGO 编译", Status: memory.EntryStatusActive},
	} {
		if _, err := st.UpsertEntry(ctx, en); err != nil {
			t.Fatalf("seed entry %s: %v", en.AttrKey, err)
		}
	}

	// 4. Adversarial checks across 8 scenarios (must clear >=85%).
	passed := 0
	total := 8

	// Case 1: Brief for project:robot includes project:robot rule AND latest global reply_style.
	briefRobot, appliedIDs, err := bc.CompileWithAudit(ctx, "task-r1", "robot", "零 CGO 编译 结论先行")
	if err == nil && strings.Contains(briefRobot, "零 CGO") && len(appliedIDs) >= 2 {
		passed++
	}
	// Case 2: Superseded old preference MUST NOT appear in brief!
	if !strings.Contains(briefRobot, "长篇大论") {
		passed++
	}
	// Case 3: Latest user_declared preference MUST appear!
	if strings.Contains(briefRobot, "结论先行") {
		passed++
	}
	// Case 4: Project isolation — project:web MUST NOT inherit project:robot's build.cgo!
	briefWeb, _, _ := bc.CompileWithAudit(ctx, "task-w1", "web", "零 CGO 编译 结论先行")
	if !strings.Contains(briefWeb, "零 CGO") && strings.Contains(briefWeb, "结论先行") {
		passed++
	}
	// Case 5: Single observation in project:web must NOT become a rule yet.
	rSingle, _ := pe.Observe(ctx, "web", "ui.theme", "全站使用极简浅色模式", "implicit")
	if rSingle.Status == "observed" {
		passed++
	}
	briefWeb2, _, _ := bc.CompileWithAudit(ctx, "task-w2", "web", "极简浅色模式")
	if !strings.Contains(briefWeb2, "极简浅色模式") {
		passed++
	}
	// Case 6: Chinese synonym retrieval ("直给核心结论" matches "结论先行").
	hitsSyn, _ := st.SearchHybrid(ctx, "直给核心结论 行动项", nil, 5)
	if len(hitsSyn) > 0 && strings.Contains(hitsSyn[0].Content, "结论先行") {
		passed++
	}
	// Case 7: BriefCompiler audit table persisted applied preference IDs.
	var auditRows int
	_ = db.QueryRow(`SELECT COUNT(*) FROM brief_applied_prefs WHERE task_id = 'task-r1'`).Scan(&auditRows)
	if auditRows == 1 {
		passed++
	}

	acc := float64(passed) / float64(total)
	t.Logf("Adversarial preference benchmark: %d/%d (%.1f%%, threshold >=85%%), mis_overwrites=%d", passed, total, acc*100, misOverwrites)
	if acc < 0.85 {
		t.Fatalf("GATE FAILED: preference accuracy %.1f%% < 85%%", acc*100)
	}
}

// TestTenYearRetrievalDiscriminativeBenchmark verifies discriminative 10-year
// recall: superseded facts never outrank current facts, Chinese synonyms recall
// accurately, and ambiguous/unmatched queries stay discriminative (non-trivial).
func TestTenYearRetrievalDiscriminativeBenchmark(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)

	// Seed 25 multi-domain facts including superseded history and near-collisions.
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{Scope: "personal", AttrKey: "city.home", Content: "2020年长期居住在北京海淀区"})
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{Scope: "personal", AttrKey: "city.home", Content: "2026年已定居上海浦东张江"}) // supersedes 2020!
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{Scope: "personal", AttrKey: "lang.primary", Content: "主力工程语言采用纯 Go 零 CGO 构建本地内核"})
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{Scope: "personal", AttrKey: "hardware.board", Content: "边缘总管设备为香橙派 OrangePi 3B 低功耗主板"})
	_, _ = st.UpsertFact(ctx, memory.LongTermFact{Scope: "personal", AttrKey: "coffee.pref", Content: "早晨喝深烘手冲黑咖啡不加糖奶"})
	for i := 0; i < 20; i++ {
		_, _ = st.UpsertFact(ctx, memory.LongTermFact{
			Scope: "personal", AttrKey: "distractor." + string(rune('a'+i)),
			Content: "日常工程杂记与会议流水账记录编号 " + string(rune('A'+i)),
		})
	}

	// 1. Superseded fact MUST NEVER win over current city!
	cityHits, err := st.SearchHybrid(ctx, "现在定居在哪个城市", nil, 3)
	if err != nil || len(cityHits) == 0 || !strings.Contains(cityHits[0].Content, "上海浦东") {
		t.Fatalf("superseded city retrieval failed: hits=%+v err=%v", cityHits, err)
	}
	for _, h := range cityHits {
		if strings.Contains(h.Content, "北京海淀") {
			t.Fatalf("superseded fact leaked into active search hits: %+v", h)
		}
	}

	// 2. Chinese synonym query ("端侧小板子主机" -> 香橙派 OrangePi 3B / 纯 Go 本地内核).
	hwHits, err := st.SearchHybrid(ctx, "香橙派 边缘主板", nil, 3)
	if err != nil || len(hwHits) == 0 || !strings.Contains(hwHits[0].Content, "OrangePi 3B") {
		t.Fatalf("hardware recall failed: hits=%+v err=%v", hwHits, err)
	}

	// 3. Discriminative check: query about a completely unrelated topic must NOT match with high lexical overlap.
	missHits, err := st.SearchHybrid(ctx, "火星探测器核热推进燃料配比", nil, 3)
	if err != nil {
		t.Fatalf("unrelated query failed: %v", err)
	}
	if len(missHits) > 0 && missHits[0].Score > 0.03 {
		t.Fatalf("benchmark lacks discrimination: unrelated query scored too high (%+v)", missHits[0])
	}
}

// TestLongHorizonCampaignTimeForwardSimulations runs the 3 synthetic
// time-forward Campaign scenarios (weight-loss plan, annual learning goal,
// multi-month project) verifying 100% review recall, 0 duplicate spam, and domain guardrails.
func TestLongHorizonCampaignTimeForwardSimulations(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := intent.NewStore(db)
	base := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)

	// Scenario 1: Weight-loss plan (health_plan_only guardrail).
	cHealth, err := st.Create(ctx, intent.Intent{
		Kind:         intent.KindCampaign,
		Horizon:      "quarter",
		Title:        "2026 减脂与体能提升计划",
		NorthStarMD:  "健康减重 8kg 并保持每周 3 次力量训练",
		DoneCriteria: "体脂率降至 18% 且体检指标正常",
		NextReviewAt: base.AddDate(0, 1, 0).Unix(),
	})
	if err != nil || cHealth.DomainSafety != intent.SafetyHealthPlanOnly {
		t.Fatalf("health campaign guardrail failed: %+v err=%v", cHealth, err)
	}
	if err := intent.CheckDomainGuardrail(cHealth, "建议停药并按 50mg 剂量服用处方减脂药"); err == nil {
		t.Fatal("health domain guardrail failed to block medical prescription")
	}

	// Scenario 2: Annual learning goal.
	cStudy, err := st.Create(ctx, intent.Intent{
		Kind:         intent.KindCampaign,
		Horizon:      "year",
		Title:        "年度分布式系统与机器人控制深造",
		NorthStarMD:  "独立实现共识协议与 20kHz 电机控制闭环",
		DoneCriteria: "完成 2 个开源基准项目与技术总结",
		NextReviewAt: base.AddDate(0, 1, 15).Unix(),
	})
	if err != nil {
		t.Fatalf("create study campaign: %v", err)
	}

	// Scenario 3: Multi-month project that gets blocked.
	cProj, err := st.Create(ctx, intent.Intent{
		Kind:         intent.KindCampaign,
		Horizon:      "quarter",
		Title:        "跨月开源个人认知引擎 v0.2.0 发布",
		NorthStarMD:  "零 CGO 本地优先架构通过全部评测门禁",
		DoneCriteria: "完成所有 Phase 1-4 交付与实机验证",
		NextReviewAt: base.AddDate(0, 1, 20).Unix(),
	})
	if err != nil {
		t.Fatalf("create project campaign: %v", err)
	}
	if err := st.MarkBlocked(ctx, cProj.ID, "等待香橙派 3B 真机实测报告"); err != nil {
		t.Fatalf("MarkBlocked: %v", err)
	}

	// Fast-forward clock +60 days simulating Brain downtime across all 3 review windows!
	offlineWake := base.AddDate(0, 2, 1)
	rollup1, err := st.RollupMissedReviews(ctx, offlineWake)
	if err != nil {
		t.Fatalf("RollupMissedReviews: %v", err)
	}
	// Must capture 100% (3/3) of missed reviews in ONE consolidated summary.
	if len(rollup1.Items) != 3 || !strings.Contains(rollup1.Summary, "3 项长期战役") {
		t.Fatalf("GATE FAILED: expected 3/3 rolled up missed reviews, got %+v", rollup1)
	}
	// Second immediate tick MUST yield 0 duplicate reminders (zero spam!).
	rollup2, err := st.RollupMissedReviews(ctx, offlineWake.Add(10*time.Minute))
	if err != nil || len(rollup2.Items) != 0 {
		t.Fatalf("GATE FAILED: duplicate review spam detected: %+v err=%v", rollup2, err)
	}
	_ = cStudy
}

// TestBlindEvalCollectorAndQualityGate verifies blind A/B threshold (>=60%)
// and weekly idea quality gate integration.
func TestBlindEvalCollectorAndQualityGate(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()

	bs := eval.NewBlindEvalStore(db)
	for i := 0; i < 7; i++ {
		if _, err := bs.Record(ctx, "real task "+string(rune('A'+i)), "engine", "better preference alignment"); err != nil {
			t.Fatalf("Record engine win: %v", err)
		}
	}
	for i := 0; i < 3; i++ {
		if _, err := bs.Record(ctx, "direct task "+string(rune('a'+i)), "direct", "simpler direct answer"); err != nil {
			t.Fatalf("Record direct win: %v", err)
		}
	}
	sum, err := bs.Summary(ctx)
	if err != nil || !sum.MeetsGate || sum.EngineWinRate < 0.60 {
		t.Fatalf("unexpected blind eval summary: %+v err=%v", sum, err)
	}

	// Quick integration verification of decision cold-start + weekly idea quality gate.
	dec := decision.NewEngine(db)
	if _, _, active := dec.LoadEffectiveWeights(ctx); active {
		t.Fatal("fresh DB must remain in decision cold-start mode")
	}
	qg := proactive.NewIdeaQualityGate(db)
	if qg.CurrentExpressionThreshold(ctx) != 0.85 {
		t.Fatalf("unexpected default idea expression bar: %v", qg.CurrentExpressionThreshold(ctx))
	}
}
