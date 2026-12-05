// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/plan"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestSubPlanStoreProposeApproveSpliceAndReject(t *testing.T) {
	db := testdb.Open(t)
	store := NewSubPlanStore(db)
	ctx := context.Background()

	parent := plan.Plan{
		Goal: "ship feature",
		Stages: []plan.Stage{
			{ID: "scout", Intent: "inspect"},
			{ID: "verify", Needs: []string{"scout"}, Intent: "verify"},
		},
	}

	prop, err := store.Propose(ctx, SubPlanProposal{
		ParentPlanID: "plan_1",
		AnchorStage:  "scout",
		SourceTaskID: "task_scout",
		ProposerNode: "build-box",
		Rationale:    "split implementation and codex review",
		SubPlan: plan.Plan{
			Goal: "implement + review",
			Stages: []plan.Stage{
				{ID: "code", Intent: "write code"},
				{ID: "audit", Needs: []string{"code"}, Intent: "review code"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}

	pending, err := store.ListPending(ctx, "plan_1")
	if err != nil || len(pending) != 1 || pending[0].ProposalID != prop.ProposalID {
		t.Fatalf("ListPending = %+v, err=%v", pending, err)
	}

	merged, err := store.ApproveAndSplice(ctx, prop.ProposalID, parent)
	if err != nil {
		t.Fatalf("ApproveAndSplice: %v", err)
	}
	if len(merged.Stages) != 4 {
		t.Fatalf("merged stages = %d, want 4", len(merged.Stages))
	}

	// Re-approving an already spliced proposal must fail.
	if _, err := store.ApproveAndSplice(ctx, prop.ProposalID, parent); err == nil {
		t.Fatal("expected error re-approving spliced proposal")
	}

	// Test reject path.
	prop2, err := store.Propose(ctx, SubPlanProposal{
		ParentPlanID: "plan_2",
		AnchorStage:  "scout",
		SubPlan: plan.Plan{
			Goal:   "extra",
			Stages: []plan.Stage{{ID: "x", Intent: "x"}},
		},
	})
	if err != nil {
		t.Fatalf("Propose 2: %v", err)
	}
	if err := store.Reject(ctx, prop2.ProposalID); err != nil {
		t.Fatalf("Reject: %v", err)
	}
	got, err := store.Get(ctx, prop2.ProposalID)
	if err != nil || got.Status != SubPlanStatusRejected {
		t.Fatalf("got status = %q, err=%v", got.Status, err)
	}
}
