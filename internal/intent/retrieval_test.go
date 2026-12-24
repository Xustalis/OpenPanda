// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestMatchOpportunityHybridReindexesOnSameSecondSameLengthAndStatusChange(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewStore(db)
	lt := memory.NewLongTermStore(db)

	it, err := st.Create(ctx, Intent{
		Kind:                KindConcern,
		Origin:              OriginUserExplicit,
		Horizon:             "quarter",
		Title:               "alpha beta gamma",
		NorthStarMD:         "ship v1",
		OpportunityPatterns: []string{"alpha"},
		Status:              StatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	if hits, _, err := st.MatchOpportunityHybrid(ctx, lt, "alpha", now); err != nil || len(hits) != 1 {
		t.Fatalf("initial match: hits=%d err=%v", len(hits), err)
	}

	// Same-second, same-length content edit (updated_at unchanged!).
	if _, err := db.ExecContext(ctx,
		`UPDATE intents SET title = 'delta omicron xi', opportunity_patterns = '["delta"]' WHERE intent_id = ?`,
		it.ID); err != nil {
		t.Fatal(err)
	}
	if hits, _, err := st.MatchOpportunityHybrid(ctx, lt, "delta", now); err != nil || len(hits) != 1 {
		t.Fatalf("expected re-index after same-second same-length edit, got hits=%d err=%v", len(hits), err)
	}
	if hits, _, err := st.MatchOpportunityHybrid(ctx, lt, "alpha", now); err != nil || len(hits) != 0 {
		t.Fatalf("stale old term should not match after re-index, got hits=%d err=%v", len(hits), err)
	}

	// Non-archived status change (active -> blocked) changes signature and excludes match.
	sigBefore, ok := intentTableSignature(ctx, db, lt.EmbedderModelTag())
	if !ok {
		t.Fatal("expected valid signature")
	}
	if _, err := db.ExecContext(ctx, `UPDATE intents SET status = 'blocked' WHERE intent_id = ?`, it.ID); err != nil {
		t.Fatal(err)
	}
	sigAfter, ok := intentTableSignature(ctx, db, lt.EmbedderModelTag())
	if !ok || sigBefore == sigAfter {
		t.Fatalf("expected signature change on status active->blocked, before=%q after=%q ok=%v", sigBefore, sigAfter, ok)
	}
	if hits, _, err := st.MatchOpportunityHybrid(ctx, lt, "delta", now); err != nil || len(hits) != 0 {
		t.Fatalf("blocked intent must not match, got hits=%d err=%v", len(hits), err)
	}

	// Embedder tag change must change signature too.
	sigOtherTag, ok := intentTableSignature(ctx, db, "other-embedder:v2")
	if !ok || sigOtherTag == sigAfter {
		t.Fatalf("expected signature change on embedder tag change")
	}
}
