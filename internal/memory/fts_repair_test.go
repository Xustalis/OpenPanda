// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// The V92 migration drops memory_fts to add the kind column. What was indexed
// before the drop — facts, episodes and events — must come back, once, without
// anyone having to know that the index was emptied.
func TestEnsureFTSIndexRebuildsWhatTheV92DropRemoved(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	if _, err := st.UpsertFact(ctx, LongTermFact{Scope: "user", AttrKey: "user.name", Content: "林晓"}); err != nil {
		t.Fatalf("upsert fact: %v", err)
	}
	if _, err := st.RecordEpisode(ctx, Episode{Granularity: "daily", PeriodKey: "2026-12-01", Summary: "续期了网关证书"}); err != nil {
		t.Fatalf("record episode: %v", err)
	}
	if _, err := st.AppendEvent(ctx, "quick_capture", "user", "user_direct", `{"text":"网关证书下周到期"}`); err != nil {
		t.Fatalf("append event: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM memory_fts`); err != nil {
		t.Fatalf("empty the index: %v", err)
	}
	if rows, err := st.ftsRecall(ctx, "网关证书", nil, 10); err != nil || len(rows) != 0 {
		t.Fatalf("lexical recall before the repair = %+v, %v; want nothing", rows, err)
	}

	n, err := st.EnsureFTSIndex(ctx)
	if err != nil {
		t.Fatalf("EnsureFTSIndex: %v", err)
	}
	if n != 3 {
		t.Fatalf("rebuilt %d rows, want the fact, the episode and the event", n)
	}
	rows, err := st.ftsRecall(ctx, "网关证书", nil, 10)
	if err != nil {
		t.Fatalf("ftsRecall: %v", err)
	}
	kinds := map[string]bool{}
	for _, r := range rows {
		kinds[r.kind] = true
	}
	if !kinds["event"] || !kinds["episode"] {
		t.Fatalf("lexical recall after the repair = %+v, want the event and the episode", rows)
	}

	if n, err := st.EnsureFTSIndex(ctx); err != nil || n != 0 {
		t.Fatalf("second EnsureFTSIndex = %d, %v; want a no-op", n, err)
	}
}
