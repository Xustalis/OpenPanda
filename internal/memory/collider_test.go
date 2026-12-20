// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type fakeColliderModel struct {
	results []CollisionResult
	calls   int
}

func (m *fakeColliderModel) Collide(_ context.Context, _ []UnresolvedItem, _ []string) (CollisionResult, error) {
	idx := m.calls
	m.calls++
	if idx < len(m.results) {
		return m.results[idx], nil
	}
	return CollisionResult{Silent: true}, nil
}

func TestUnresolvedStoreAddPersistAndDecay(t *testing.T) {
	dir := t.TempDir()
	store := NewUnresolvedStore(dir)

	it, err := store.Add("Why does symmetric NAT stall multi-hop relay?", "failed_task")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if it.Weight != 1.0 {
		t.Fatalf("weight = %v, want 1.0", it.Weight)
	}

	// Duplicate question reinforces instead of duplicating.
	it2, err := store.Add("Why does symmetric NAT stall multi-hop relay?", "failed_task")
	if err != nil || it2.ID != it.ID {
		t.Fatalf("duplicate Add returned %+v (err=%v), want same ID %s", it2, err, it.ID)
	}

	// Repeated decay sinks unhit items below threshold.
	for range 15 {
		if _, err := store.Decay(0.80); err != nil {
			t.Fatalf("Decay: %v", err)
		}
	}
	active, err := store.ListActive(0)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expected decayed item to sink, got %+v", active)
	}
}

func TestColliderSilenceThresholdDailyCapAndSpeak(t *testing.T) {
	db := testdb.Open(t)
	dir := t.TempDir()
	unr := NewUnresolvedStore(dir)
	item, err := unr.Add("How can sub-agents share build caches without leaking project memory?", "dream_theme")
	if err != nil {
		t.Fatalf("Add: %v", err)
	}

	other, err := unr.Add("Unrelated question that should decay", "dream_theme")
	if err != nil {
		t.Fatalf("Add other: %v", err)
	}

	model := &fakeColliderModel{
		results: []CollisionResult{
			// 1st call: low confidence -> stays silent (does NOT burn spoken quota).
			{Silent: false, UnresolvedID: item.ID, InsightMD: "weak idea", Confidence: 0.40},
			// 2nd call: high confidence -> speaks (#1 of 2)!
			{Silent: false, UnresolvedID: item.ID, TriggerFragment: "content-addressed artifact pool", InsightMD: "Reuse content-addressed artifact digests with per-project scope keys.", Confidence: 0.92},
			// 3rd call: high confidence -> speaks (#2 of 2)!
			{Silent: false, UnresolvedID: item.ID, TriggerFragment: "deterministic build hash", InsightMD: "Key shared caches by source tree digest + toolchain version.", Confidence: 0.90},
			// 4th call: should NEVER execute due to MaxDailyCollisions=2 spoken cap.
			{Silent: false, UnresolvedID: item.ID, InsightMD: "over budget", Confidence: 0.99},
		},
	}

	spokeCount := 0
	var lastSpoken ColliderProposal
	col := NewCollider(db, unr, model, ColliderOptions{
		MaxDailyCollisions: 2,
		MinConfidence:      0.85,
		OnSpeak: func(_ context.Context, p ColliderProposal) error {
			spokeCount++
			lastSpoken = p
			return nil
		},
	})

	ctx := context.Background()

	// Call 1: below MinConfidence -> silent.
	p1, spoke1, err := col.RunWindow(ctx, []string{"random log line"})
	if err != nil || spoke1 || p1 == nil || p1.Status != ColliderStatusSilent {
		t.Fatalf("call 1: p=%+v spoke=%v err=%v", p1, spoke1, err)
	}

	// Call 2: clears threshold -> speaks and transitions to pushed.
	p2, spoke2, err := col.RunWindow(ctx, []string{"content-addressed artifact pool"})
	if err != nil || !spoke2 || p2 == nil || p2.Status != ColliderStatusPushed {
		t.Fatalf("call 2: p=%+v spoke=%v err=%v", p2, spoke2, err)
	}
	if spokeCount != 1 || lastSpoken.ProposalID != p2.ProposalID {
		t.Fatalf("OnSpeak count=%d last=%+v", spokeCount, lastSpoken)
	}

	// Verify hit item was reinforced (not decayed) while unhit item decayed.
	hitItem, okHit := unr.Get(item.ID)
	unhitItem, okUnhit := unr.Get(other.ID)
	if !okHit || !okUnhit || hitItem.Weight <= unhitItem.Weight {
		t.Fatalf("expected hit item weight (%v) > unhit item weight (%v)", hitItem.Weight, unhitItem.Weight)
	}

	// Call 3: second spoken insight succeeds because silent call 1 did not burn quota.
	p3, spoke3, err := col.RunWindow(ctx, []string{"deterministic build hash"})
	if err != nil || !spoke3 || p3 == nil || p3.Status != ColliderStatusPushed {
		t.Fatalf("call 3 should speak: p=%+v spoke=%v err=%v", p3, spoke3, err)
	}

	// Call 4: daily spoken quota (2) exhausted -> no model call, no speech.
	p4, spoke4, err := col.RunWindow(ctx, []string{"another fragment"})
	if err != nil || spoke4 || p4 != nil {
		t.Fatalf("call 4 should be skipped by daily spoken cap: p=%+v spoke=%v err=%v", p4, spoke4, err)
	}
	if model.calls != 3 {
		t.Fatalf("model.calls = %d, want 3 (1 silent + 2 spoken)", model.calls)
	}

	// ListProposals excludes silent rows and returns only the 2 spoken proposals.
	list, err := col.ListProposals(ctx, 10)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListProposals = %+v, err=%v", list, err)
	}
	if err := col.UpdateProposalStatus(ctx, p2.ProposalID, ColliderStatusAccepted); err != nil {
		t.Fatalf("UpdateProposalStatus: %v", err)
	}
}
