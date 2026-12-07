// SPDX-License-Identifier: AGPL-3.0-or-later

package cognition

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestCognitiveTwinStoreAndReset(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewTwinStore(db)

	if err := st.SetDomainFamiliarity(ctx, "distributed_systems", 0.92, 12); err != nil {
		t.Fatalf("SetDomainFamiliarity: %v", err)
	}
	score, ok, err := st.GetDomainFamiliarity(ctx, "distributed_systems")
	if err != nil || !ok || score != 0.92 {
		t.Fatalf("GetDomainFamiliarity: score=%v ok=%v err=%v", score, ok, err)
	}

	if err := st.RecordPreferenceTension(ctx, "sleep_early", "Sleep before 23:30", "Coding at 01:45"); err != nil {
		t.Fatalf("RecordPreferenceTension 1: %v", err)
	}
	if err := st.RecordPreferenceTension(ctx, "sleep_early", "Sleep before 23:30", "Coding at 02:10"); err != nil {
		t.Fatalf("RecordPreferenceTension 2: %v", err)
	}

	snap, err := st.Snapshot(ctx)
	if err != nil || len(snap.Familiarity) != 1 || len(snap.Tensions) != 1 || snap.Tensions[0].Observations != 2 {
		t.Fatalf("unexpected snapshot: %+v err=%v", snap, err)
	}

	if err := st.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	snap2, _ := st.Snapshot(ctx)
	if len(snap2.Familiarity) != 0 || len(snap2.Tensions) != 0 {
		t.Fatalf("expected empty snapshot after reset: %+v", snap2)
	}
}
