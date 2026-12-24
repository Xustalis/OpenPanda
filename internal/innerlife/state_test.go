// SPDX-License-Identifier: AGPL-3.0-or-later

package innerlife

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestInnerLifeImpulseDecayAndToggle(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)

	st := NewStore(db)
	st.now = func() time.Time { return now }

	lv, err := st.ApplyImpulse(ctx, EmotionPride, 0.8, "Passed full v0.2.0 make gate")
	if err != nil || lv.Level != 0.8 {
		t.Fatalf("ApplyImpulse: lv=%+v err=%v", lv, err)
	}

	// After one half-life (48h), level decays to ~0.4.
	now = now.Add(48 * time.Hour)
	after, err := st.Get(ctx, EmotionPride)
	if err != nil || math.Abs(after.Level-0.4) > 0.02 {
		t.Fatalf("expected ~0.4 after 48h, got %+v err=%v", after, err)
	}

	// User can disable emotional expression anytime.
	if err := st.SetEnabled(ctx, false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	snap, err := st.Snapshot(ctx)
	if err != nil || len(snap) != 4 || snap[0].Enabled {
		t.Fatalf("expected all emotions disabled: %+v err=%v", snap, err)
	}
}
