// SPDX-License-Identifier: AGPL-3.0-or-later

package eval_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/eval"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestBlindEvalSummaryReportsSplitSampleAndSynthetic pins the reporting
// contract: the winner split, the sample size it was computed from, and how
// many of the rows are self-test rows rather than real comparisons.
func TestBlindEvalSummaryReportsSplitSampleAndSynthetic(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	bs := eval.NewBlindEvalStore(db)

	for i := 0; i < 3; i++ {
		if _, err := bs.Record(ctx, "real engine task", "engine", "better preference alignment"); err != nil {
			t.Fatalf("Record engine: %v", err)
		}
	}
	if _, err := bs.Record(ctx, "real direct task", "direct", "simpler direct answer"); err != nil {
		t.Fatalf("Record direct: %v", err)
	}
	if _, err := bs.Record(ctx, "real tie task", "tie", ""); err != nil {
		t.Fatalf("Record tie: %v", err)
	}
	if _, err := bs.RecordSynthetic(ctx, "selftest task", "engine", "self-test row"); err != nil {
		t.Fatalf("RecordSynthetic: %v", err)
	}

	sum, err := bs.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.TotalRuns != 6 || sum.RealRuns != 5 || sum.SyntheticRuns != 1 {
		t.Fatalf("sample sizes = total %d real %d synthetic %d, want 6/5/1", sum.TotalRuns, sum.RealRuns, sum.SyntheticRuns)
	}
	if sum.EngineWins != 3 || sum.DirectWins != 1 || sum.Ties != 1 {
		t.Fatalf("real winner split = %d/%d/%d, want 3/1/1", sum.EngineWins, sum.DirectWins, sum.Ties)
	}
	if sum.SyntheticEngineWins != 1 {
		t.Fatalf("synthetic split = %d engine wins, want 1", sum.SyntheticEngineWins)
	}
	if sum.DecisiveRuns != 4 {
		t.Fatalf("decisive real runs = %d, want 4", sum.DecisiveRuns)
	}
	if sum.EngineWinRate < 0.74 || sum.EngineWinRate > 0.76 {
		t.Fatalf("engine win rate = %v, want 0.75", sum.EngineWinRate)
	}
	if !sum.Measured || !sum.MeetsGate || sum.Gate != eval.GatePassed {
		t.Fatalf("gate = measured %v meets %v status %q, want a measured pass", sum.Measured, sum.MeetsGate, sum.Gate)
	}

	text := sum.Text()
	for _, want := range []string{"n=5 real runs", "n=4 decisive real runs", "1 synthetic", "gate: passed"} {
		if !strings.Contains(text, want) {
			t.Fatalf("summary text %q does not carry %q", text, want)
		}
	}
}

// TestBlindEvalGateUnmeasuredWithoutRealRuns is the honesty bar: an empty
// machine and a machine holding only self-test rows must both report the gate
// as unmeasured, never as passed.
func TestBlindEvalGateUnmeasuredWithoutRealRuns(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	bs := eval.NewBlindEvalStore(db)

	empty, err := bs.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary (empty): %v", err)
	}
	if empty.TotalRuns != 0 || empty.Measured || empty.MeetsGate || empty.Gate != eval.GateUnmeasured {
		t.Fatalf("empty summary = %+v, want an unmeasured gate", empty)
	}
	if !strings.Contains(empty.Text(), "unmeasured") || strings.Contains(empty.Text(), "gate: passed") {
		t.Fatalf("empty summary text %q must say unmeasured and never passed", empty.Text())
	}

	for i := 0; i < 4; i++ {
		if _, err := bs.RecordSynthetic(ctx, "selftest task", "engine", "self-test row"); err != nil {
			t.Fatalf("RecordSynthetic: %v", err)
		}
	}
	only, err := bs.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary (synthetic only): %v", err)
	}
	if only.TotalRuns != 4 || only.RealRuns != 0 || only.SyntheticRuns != 4 {
		t.Fatalf("synthetic-only sizes = %+v, want 4 total / 0 real / 4 synthetic", only)
	}
	if only.Measured || only.MeetsGate || only.Gate != eval.GateUnmeasured {
		t.Fatalf("synthetic-only summary = %+v, want an unmeasured gate", only)
	}
	text := only.Text()
	if !strings.Contains(text, "unmeasured") || strings.Contains(text, "gate: passed") {
		t.Fatalf("synthetic-only text %q must say unmeasured and never passed", text)
	}
	if !strings.Contains(text, "4 synthetic") {
		t.Fatalf("synthetic-only text %q must report the synthetic row count", text)
	}
}

// TestBlindEvalSyntheticRowsAreLabelledAndRemovable keeps the self-test path
// reversible: a synthetic row is marked in the row itself, and deleting the
// synthetic rows must leave real comparisons untouched.
func TestBlindEvalSyntheticRowsAreLabelledAndRemovable(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	bs := eval.NewBlindEvalStore(db)

	if _, err := bs.Record(ctx, "real task", "engine", ""); err != nil {
		t.Fatalf("Record: %v", err)
	}
	run, err := bs.RecordSynthetic(ctx, "selftest task", "direct", "self-test row")
	if err != nil {
		t.Fatalf("RecordSynthetic: %v", err)
	}
	if !run.Synthetic {
		t.Fatalf("returned run is not labelled synthetic: %+v", run)
	}

	var synthetic int
	var left, right string
	if err := db.QueryRow(`SELECT synthetic, left_source, right_source FROM blind_eval_runs WHERE run_id = ?`, run.RunID).
		Scan(&synthetic, &left, &right); err != nil {
		t.Fatalf("read synthetic row: %v", err)
	}
	if synthetic != 1 {
		t.Fatalf("synthetic column = %d, want 1", synthetic)
	}
	if !strings.Contains(left, eval.SyntheticSource) || !strings.Contains(right, eval.SyntheticSource) {
		t.Fatalf("side sources %q/%q do not label the row as self-test", left, right)
	}

	var realSynthetic int
	if err := db.QueryRow(`SELECT synthetic FROM blind_eval_runs WHERE task_summary = 'real task'`).Scan(&realSynthetic); err != nil {
		t.Fatalf("read real row: %v", err)
	}
	if realSynthetic != 0 {
		t.Fatalf("a real run was stored as synthetic")
	}

	deleted, err := bs.DeleteSynthetic(ctx)
	if err != nil {
		t.Fatalf("DeleteSynthetic: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted %d synthetic rows, want 1", deleted)
	}
	sum, err := bs.Summary(ctx)
	if err != nil {
		t.Fatalf("Summary after cleanup: %v", err)
	}
	if sum.TotalRuns != 1 || sum.SyntheticRuns != 0 || sum.RealRuns != 1 {
		t.Fatalf("after cleanup = %+v, want the single real run to survive", sum)
	}
}
