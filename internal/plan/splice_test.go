// SPDX-License-Identifier: AGPL-3.0-or-later

package plan

import (
	"slices"
	"testing"
)

func TestSpliceSubPlanRewiresDownstreamToLeaves(t *testing.T) {
	parent := Plan{
		Goal: "build and deploy",
		Stages: []Stage{
			{ID: "scout", Title: "Scout repo", Intent: "inspect codebase"},
			{ID: "deploy", Title: "Deploy", Needs: []string{"scout"}, Intent: "ship release"},
		},
	}
	sub := Plan{
		Goal: "implement and cross-review",
		Stages: []Stage{
			{ID: "impl", Title: "Implement fix", Intent: "write patch"},
			{ID: "review", Title: "Cross-review", Needs: []string{"impl"}, Intent: "audit patch"},
			{ID: "bench", Title: "Benchmark", Needs: []string{"impl"}, Intent: "run bench"},
		},
	}

	merged, err := SpliceSubPlan(parent, "scout", sub)
	if err != nil {
		t.Fatalf("SpliceSubPlan: %v", err)
	}
	if len(merged.Stages) != 5 {
		t.Fatalf("merged stages = %d, want 5", len(merged.Stages))
	}

	byID := make(map[string]Stage, len(merged.Stages))
	for _, s := range merged.Stages {
		byID[s.ID] = s
	}
	if !slices.Equal(byID["scout__impl"].Needs, []string{"scout"}) {
		t.Fatalf("scout__impl needs = %v, want [scout]", byID["scout__impl"].Needs)
	}
	if !slices.Equal(byID["scout__review"].Needs, []string{"scout__impl"}) {
		t.Fatalf("scout__review needs = %v, want [scout__impl]", byID["scout__review"].Needs)
	}
	// Downstream deploy must now wait on both leaves (review and bench).
	deployNeeds := byID["deploy"].Needs
	if len(deployNeeds) != 2 || !slices.Contains(deployNeeds, "scout__review") || !slices.Contains(deployNeeds, "scout__bench") {
		t.Fatalf("deploy needs = %v, want [scout__review scout__bench]", deployNeeds)
	}
}

func TestSpliceSubPlanRejectsBadAnchorAndCycle(t *testing.T) {
	parent := Plan{
		Goal:   "g",
		Stages: []Stage{{ID: "a", Intent: "do a"}},
	}
	sub := Plan{
		Goal:   "s",
		Stages: []Stage{{ID: "b", Intent: "do b"}},
	}
	if _, err := SpliceSubPlan(parent, "missing", sub); err == nil {
		t.Fatal("expected error for missing anchor")
	}
	cyclic := Plan{
		Goal: "c",
		Stages: []Stage{
			{ID: "x", Needs: []string{"y"}, Intent: "x"},
			{ID: "y", Needs: []string{"x"}, Intent: "y"},
		},
	}
	if _, err := SpliceSubPlan(parent, "a", cyclic); err == nil {
		t.Fatal("expected error for cyclic sub-plan")
	}
}
