// SPDX-License-Identifier: AGPL-3.0-or-later

package self

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestV020ConstitutionalCriticalPrefixesAndTaintGuard(t *testing.T) {
	// Every v0.2.0 constitutional directory must trigger TouchesCritical recomputation.
	constitutionalPaths := []string{
		"internal/self/manifest.go",
		"internal/eval/guard.go",
		"internal/proactive/budget.go",
		"internal/decision/decision.go",
		"internal/intent/intent.go",
		"internal/defense/action_class.go",
		"internal/security/privacy.go",
	}
	dir := t.TempDir()
	for i, p := range constitutionalPaths {
		if !IsCriticalPath(p) {
			t.Errorf("constitutional path %q was NOT flagged by IsCriticalPath", p)
		}
		name := "000" + string(rune('1'+i)) + ".patch"
		diff := "diff --git a/" + p + " b/" + p + "\n--- a/" + p + "\n+++ b/" + p + "\n@@ -1 +1 @@\n-old\n+new\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(diff), 0o600); err != nil {
			t.Fatalf("write patch: %v", err)
		}
		crit, _, err := TouchesCritical(dir, []string{name})
		if err != nil || !crit {
			t.Errorf("constitutional path %q was NOT flagged by TouchesCritical: crit=%v err=%v", p, crit, err)
		}
	}

	// Tainted and sensing sessions must be 100% blocked from L3 self proposals.
	if err := CheckProposalEligibility("sensing", false); !errors.Is(err, ErrTaintedSelfProposal) {
		t.Fatalf("expected sensing blocked, got %v", err)
	}
	if err := CheckProposalEligibility("acting", true); !errors.Is(err, ErrTaintedSelfProposal) {
		t.Fatalf("expected tainted acting blocked, got %v", err)
	}
	if err := CheckProposalEligibility("acting", false); err != nil {
		t.Fatalf("clean acting should be allowed, got %v", err)
	}

	// Minimum blast radius ladder check.
	if got := RecommendEvolutionLayer("tone"); got != LayerL1Cognition {
		t.Fatalf("tone -> %s, want L1", got)
	}
	if got := RecommendEvolutionLayer("site_recipe"); got != LayerL2Skill {
		t.Fatalf("site_recipe -> %s, want L2", got)
	}
	if got := RecommendEvolutionLayer("kernel_race_bug"); got != LayerL3Kernel {
		t.Fatalf("kernel_race_bug -> %s, want L3", got)
	}

	// Runtime enforcement inside Manager.Mint blocks tainted sessions before worktree lock.
	mgr := New(dir, dir, nil)
	taintedCtx := WithSessionTaint(context.Background(), "acting", true)
	if _, err := mgr.Mint(taintedCtx, "HEAD", "injected patch", "0.2.0", nil, nil, GateDigest{}); !errors.Is(err, ErrTaintedSelfProposal) {
		t.Fatalf("Manager.Mint did not reject tainted context: got %v", err)
	}
}
