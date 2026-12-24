// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"errors"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestIndexAllSkipsS0AndRemovesArchived(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewStore(db)
	lt := memory.NewLongTermStore(db)

	okIntent, err := st.Create(ctx, Intent{Title: "Build local RAG index", NorthStarMD: "Fast offline search"})
	if err != nil {
		t.Fatalf("create ok intent: %v", err)
	}
	if _, err := st.Create(ctx, Intent{Title: "Rotate token sk-1234567890abcdefghijklmnop"}); err != nil {
		t.Fatalf("create s0 intent: %v", err)
	}
	archIntent, err := st.Create(ctx, Intent{Title: "Deprecated migration tracker"})
	if err != nil {
		t.Fatalf("create arch intent: %v", err)
	}
	if err := st.IndexForRetrieval(ctx, lt, archIntent); err != nil {
		t.Fatalf("index arch intent: %v", err)
	}
	if err := st.UpdateStatus(ctx, archIntent.ID, StatusArchived); err != nil {
		t.Fatalf("archive intent: %v", err)
	}

	if err := IndexAll(ctx, db, lt); err != nil {
		t.Fatalf("IndexAll should skip S0 instead of failing: %v", err)
	}
	var okCount, archCount int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, intentDocID(okIntent.ID)).Scan(&okCount)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, intentDocID(archIntent.ID)).Scan(&archCount)
	if okCount != 1 || archCount != 0 {
		t.Fatalf("expected okCount=1 archCount=0, got ok=%d arch=%d", okCount, archCount)
	}
}

func TestCreateAndPromoteEnforceDomainGuardrailAndRecomputeSafety(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewStore(db)

	if _, err := st.Create(ctx, Intent{Title: "健康减脂计划", NorthStarMD: "自己开处方并停药"}); !errors.Is(err, ErrDomainGuardrailBlocked) {
		t.Fatalf("expected Create to block health prescription, got %v", err)
	}
	it, err := st.Create(ctx, Intent{Title: "Q2 personal routine", NorthStarMD: "Stay organized"})
	if err != nil {
		t.Fatalf("create general intent: %v", err)
	}
	if err := st.PromoteToCampaign(ctx, it.ID, "year", "健康减脂并自己开处方", "done"); !errors.Is(err, ErrDomainGuardrailBlocked) {
		t.Fatalf("expected PromoteToCampaign to recompute domain_safety and block, got %v", err)
	}
	if err := st.PromoteToCampaign(ctx, it.ID, "year", "健康睡眠打卡", "规律作息"); err != nil {
		t.Fatalf("safe health promote failed: %v", err)
	}
	got, ok, err := st.Get(ctx, it.ID)
	if err != nil || !ok || got.DomainSafety != SafetyHealthPlanOnly {
		t.Fatalf("expected recomputed domain_safety=%s, got %q ok=%v err=%v", SafetyHealthPlanOnly, got.DomainSafety, ok, err)
	}
}
