// SPDX-License-Identifier: AGPL-3.0-or-later

package taskflow

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/taskproviders"
)

func TestPolicyPresetsAndMixedApprovalMode(t *testing.T) {
	s, _, c, _, wire := automationTest(t, true)
	p, err := s.ApplyPolicyPreset(context.Background(), "c", "s", PresetAssist)
	if err != nil {
		t.Fatalf("apply assist preset: %v", err)
	}
	if !p.Research || !p.Execute || p.FinalAction || p.Mode != ApprovalAuto || p.MaxConcurrent != 2 {
		t.Fatalf("unexpected assist preset: %+v", p)
	}
	for _, mode := range []taskproviders.ApprovalMode{taskproviders.BeforeSubmit, taskproviders.AfterExecution} {
		wire.ApprovalMode = mode
		snap, err := wire.Snapshot(1, "Space")
		if err != nil {
			t.Fatal(err)
		}
		if err := eligible(c, p, snap, s.now()); err != nil {
			t.Fatalf("assist preset rejected %s task: %v", mode, err)
		}
		if ok, reason := ExplainEligibility(c, p, true, snap, s.now()); !ok || reason != "" {
			t.Fatalf("expected eligible for %s, got ok=%v reason=%q", mode, ok, reason)
		}
	}
	if _, err := s.ApplyPolicyPreset(context.Background(), "c", "s", PresetOff); err != nil {
		t.Fatalf("apply off preset: %v", err)
	}
	got, configured, err := s.LookupPolicy(context.Background(), "c", "s")
	if err != nil || !configured || got.Execute || got.Research {
		t.Fatalf("expected disabled policy, got configured=%v policy=%+v err=%v", configured, got, err)
	}
	snap, _ := wire.Snapshot(1, "Space")
	if ok, reason := ExplainEligibility(c, got, true, snap, s.now()); ok || reason != "policy_disabled" {
		t.Fatalf("expected policy_disabled, got ok=%v reason=%q", ok, reason)
	}
}

func TestOverviewAggregatesTasksSpacesAndAttention(t *testing.T) {
	s, _, _, _, wire := automationTest(t, true)
	// Set policy expiring within 24h so policy_expiring attention is surfaced.
	expiring := Policy{
		Research:          true,
		Execute:           true,
		Mode:              ApprovalAuto,
		ExpiresAt:         time.Now().Add(12 * time.Hour).UnixMilli(),
		MaxConcurrent:     1,
		DailyTokens:       20000,
		PreparationTokens: 512,
		Capabilities:      []string{"draft"},
	}
	if err := s.SetPolicy(context.Background(), "c", "s", expiring); err != nil {
		t.Fatal(err)
	}
	ov, err := s.Overview(context.Background())
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if ov.Counts.Todo != 1 {
		t.Fatalf("expected 1 todo task, got %+v", ov.Counts)
	}
	if len(ov.Spaces) != 1 || !ov.Spaces[0].ExpiringSoon || !ov.Spaces[0].CanAssist {
		t.Fatalf("unexpected space status: %+v", ov.Spaces)
	}
	sig, ok := ov.Signals["c:"+wire.Key.String()]
	if !ok || sig.Bucket != "todo" || sig.EligibilityReason != "" {
		t.Fatalf("unexpected task signal: ok=%v sig=%+v", ok, sig)
	}
	if len(ov.Attention) != 1 || ov.Attention[0].Kind != "policy_expiring" {
		t.Fatalf("expected policy_expiring attention, got %+v", ov.Attention)
	}
}
