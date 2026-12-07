// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestUnifiedIntentOpportunityDriftAndGuardrails(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)

	st := NewStore(db)
	st.now = func() time.Time { return now }

	// 1. Create dormant multi-year campaign with OpportunityPatterns.
	camp, err := st.Create(ctx, Intent{
		Kind:                KindCampaign,
		Origin:              OriginUserExplicit,
		Horizon:             "decade",
		Title:               "打造个人开源认知与行动引擎",
		NorthStarMD:         "本地优先、十年不失忆、独立人格",
		DoneCriteria:        "连续自用一年以上且社区落地",
		OpportunityPatterns: []string{"fts5", "ego-browser", "香橙派"},
		Status:              StatusDormant,
	})
	if err != nil {
		t.Fatalf("Create campaign: %v", err)
	}

	// 0-token millisecond opportunity wake-up from a casual daily note!
	hits, err := st.MatchOpportunity(ctx, "今天在香橙派上实测了 FTS5 性能")
	if err != nil || len(hits) != 1 || hits[0].ID != camp.ID {
		t.Fatalf("expected dormant campaign awakened, got %+v err=%v", hits, err)
	}

	// 2. Drift review triggers after NextReviewAt passes.
	now = now.AddDate(0, 2, 0)
	due, err := st.FindDueForDriftReview(ctx)
	if err != nil || len(due) != 1 {
		t.Fatalf("expected 1 campaign due for drift review, got %+v err=%v", due, err)
	}

	// 3. Health & Finance sensitive-domain guardrails.
	healthIntent, err := st.Create(ctx, Intent{Kind: KindCampaign, Title: "2027 科学减脂计划"})
	if err != nil || healthIntent.DomainSafety != SafetyHealthPlanOnly {
		t.Fatalf("expected health_plan_only inferred, got %+v err=%v", healthIntent, err)
	}
	if err := CheckDomainGuardrail(healthIntent, "建议每天晚饭后快走 40 分钟并记录体重"); err != nil {
		t.Fatalf("expected habit plan allowed, got %v", err)
	}
	if err := CheckDomainGuardrail(healthIntent, "你已经确诊代谢综合征，建议直接停药"); !errors.Is(err, ErrDomainGuardrailBlocked) {
		t.Fatalf("expected medical diagnosis blocked, got %v", err)
	}
}
