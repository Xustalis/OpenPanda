// SPDX-License-Identifier: AGPL-3.0-or-later

package cognition

import (
	"context"
	"testing"
	"time"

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

func TestDeriveEnergyRhythmReconcilesFatigueHours(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewTwinStore(db)
	now := time.Now().Local()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	// Seed 24 turns across hours 13 and 22 (both in DefaultEnergyRhythm().FatigueHours).
	seq := 0
	for i := 0; i < 12; i++ {
		ts13 := day.Add(13*time.Hour + time.Duration(i)*time.Minute).Unix()
		ts22 := day.Add(22*time.Hour + time.Duration(i)*time.Minute).Unix()
		seq++
		if _, err := db.ExecContext(ctx,
			`INSERT INTO memory_events (event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at)
			 VALUES (?, ?, '', '', '', 'conversation.turn', 'user', 'owner', '{"text":"hi"}', 0, ?)`,
			"e13-"+time.Unix(ts13, 0).Format(time.RFC3339Nano), seq, ts13); err != nil {
			t.Fatalf("insert turn 13: %v", err)
		}
		seq++
		if _, err := db.ExecContext(ctx,
			`INSERT INTO memory_events (event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at)
			 VALUES (?, ?, '', '', '', 'conversation.turn', 'user', 'owner', '{"text":"hi"}', 0, ?)`,
			"e22-"+time.Unix(ts22, 0).Format(time.RFC3339Nano), seq, ts22); err != nil {
			t.Fatalf("insert turn 22: %v", err)
		}
	}

	rhythm, ok, err := st.DeriveEnergyRhythm(ctx)
	if err != nil || !ok {
		t.Fatalf("DeriveEnergyRhythm: ok=%v err=%v", ok, err)
	}
	peakSet := map[int]bool{}
	for _, h := range rhythm.PeakHours {
		peakSet[h] = true
	}
	if !peakSet[13] || !peakSet[22] {
		t.Fatalf("expected hours 13 and 22 in PeakHours, got %v", rhythm.PeakHours)
	}
	for _, h := range rhythm.FatigueHours {
		if peakSet[h] {
			t.Fatalf("hour %d appears in both PeakHours (%v) and FatigueHours (%v)", h, rhythm.PeakHours, rhythm.FatigueHours)
		}
	}
}
