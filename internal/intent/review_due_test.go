// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// A campaign rolled to review_due after missed offline reviews must stay
// matchable by hybrid opportunity retrieval (and thus discovery/schedule)
// instead of disappearing until its next review window.
func TestReviewDueCampaignRemainsMatchable(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewStore(db)
	base := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	it, err := st.Create(ctx, Intent{
		Kind:         KindCampaign,
		Horizon:      "quarter",
		Title:        "跨月开源个人认知引擎发布",
		NorthStarMD:  "零 CGO 本地优先架构通过全部评测门禁",
		DoneCriteria: "完成所有 Phase 1-4 交付与实机验证",
		NextReviewAt: base.AddDate(0, 1, 0).Unix(),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	rollup, err := st.RollupMissedReviews(ctx, base.AddDate(0, 2, 1))
	if err != nil || len(rollup.Items) != 1 {
		t.Fatalf("RollupMissedReviews: %+v err=%v", rollup, err)
	}
	cur, ok, err := st.Get(ctx, it.ID)
	if err != nil || !ok || cur.Status != StatusReviewDue {
		t.Fatalf("campaign status = %+v ok=%v err=%v, want review_due", cur, ok, err)
	}
	lt := memory.NewLongTermStore(db)
	matched, _, err := st.MatchOpportunityHybrid(ctx, lt, "开源个人认知引擎发布下一步怎么推进", base.AddDate(0, 2, 1))
	if err != nil {
		t.Fatalf("MatchOpportunityHybrid: %v", err)
	}
	if len(matched) != 1 || matched[0].ID != it.ID {
		t.Fatalf("review_due campaign vanished from hybrid matching: %+v", matched)
	}
}
