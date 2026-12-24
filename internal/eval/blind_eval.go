// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// BlindEvalWinThreshold is the Phase 1 falsifiable bar: OpenPanda engine
// outputs must beat direct raw coding-agent invocation in >= 60% of blind comparisons.
const BlindEvalWinThreshold = 0.60

// BlindEvalRun is one paired blind comparison ("engine" vs "direct" raw agent).
type BlindEvalRun struct {
	RunID       string `json:"run_id"`
	TaskSummary string `json:"task_summary"`
	Winner      string `json:"winner"` // "engine" | "direct" | "tie"
	Notes       string `json:"notes,omitempty"`
	// LeftSource and RightSource record what the two sides of the pair
	// actually were, so a later reader can tell a real A/B run from a
	// self-test row.
	LeftSource  string `json:"left_source,omitempty"`
	RightSource string `json:"right_source,omitempty"`
	Synthetic   bool   `json:"synthetic,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

// BlindEvalSummary aggregates blind A/B comparison outcomes. The winner split
// and the win rate are computed over real runs only: a self-test row is
// counted, reported, and never allowed to move the gate.
type BlindEvalSummary struct {
	TotalRuns     int `json:"total_runs"`
	RealRuns      int `json:"real_runs"`
	SyntheticRuns int `json:"synthetic_runs"`
	EngineWins    int `json:"engine_wins"`
	DirectWins    int `json:"direct_wins"`
	Ties          int `json:"ties"`
	// The same split over the self-test rows alone.
	SyntheticEngineWins int     `json:"synthetic_engine_wins"`
	SyntheticDirectWins int     `json:"synthetic_direct_wins"`
	SyntheticTies       int     `json:"synthetic_ties"`
	DecisiveRuns        int     `json:"decisive_runs"`
	EngineWinRate       float64 `json:"engine_win_rate"`
	Threshold           float64 `json:"threshold"`
	// Measured is false when no real decisive run exists; MeetsGate is then
	// false too, and Gate says unmeasured rather than passed.
	Measured  bool   `json:"measured"`
	MeetsGate bool   `json:"meets_gate"`
	Gate      string `json:"gate"`
}

// BlindEvalStore records paired blind evaluations in SQLite (blind_eval_runs).
type BlindEvalStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewBlindEvalStore(db *sql.DB) *BlindEvalStore {
	return &BlindEvalStore{db: db, now: time.Now}
}

// Record stores one real paired comparison: engine against a direct raw agent.
func (s *BlindEvalStore) Record(ctx context.Context, taskSummary, winner, notes string) (BlindEvalRun, error) {
	return s.RecordPair(ctx, taskSummary, winner, notes, "engine", "direct", false)
}

// RecordSynthetic stores one self-test row. It is labelled synthetic in the
// row itself (the synthetic column, both side sources, and the notes), so no
// reader can mistake it for a real comparison.
func (s *BlindEvalStore) RecordSynthetic(ctx context.Context, taskSummary, winner, notes string) (BlindEvalRun, error) {
	return s.RecordPair(ctx, taskSummary, winner, notes, SyntheticSource, SyntheticSource, true)
}

// RecordPair stores one paired comparison with the sides it actually compared.
func (s *BlindEvalStore) RecordPair(ctx context.Context, taskSummary, winner, notes, leftSource, rightSource string, synthetic bool) (BlindEvalRun, error) {
	w := strings.ToLower(strings.TrimSpace(winner))
	if w != "engine" && w != "direct" && w != "tie" {
		return BlindEvalRun{}, fmt.Errorf("eval/blind: invalid winner %q (expected engine, direct, or tie)", winner)
	}
	notes = strings.TrimSpace(notes)
	if synthetic && !strings.Contains(notes, "synthetic") {
		notes = strings.TrimSpace("[synthetic] " + notes)
	}
	flag := 0
	if synthetic {
		flag = 1
	}
	run := BlindEvalRun{
		RunID:       "be-" + uuid.NewString(),
		TaskSummary: strings.TrimSpace(taskSummary),
		Winner:      w,
		Notes:       notes,
		LeftSource:  strings.TrimSpace(leftSource),
		RightSource: strings.TrimSpace(rightSource),
		Synthetic:   synthetic,
		CreatedAt:   s.now().Unix(),
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO blind_eval_runs(run_id, task_summary, winner, notes, created_at, left_source, right_source, synthetic)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		run.RunID, run.TaskSummary, run.Winner, run.Notes, run.CreatedAt, run.LeftSource, run.RightSource, flag,
	)
	return run, err
}

// DeleteSynthetic removes every self-test row and reports how many went. Real
// comparisons are never touched.
func (s *BlindEvalStore) DeleteSynthetic(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM blind_eval_runs WHERE synthetic <> 0`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *BlindEvalStore) Summary(ctx context.Context) (BlindEvalSummary, error) {
	rep := BlindEvalSummary{Threshold: BlindEvalWinThreshold, Gate: GateUnmeasured}
	rows, err := s.db.QueryContext(ctx,
		`SELECT winner, synthetic, COUNT(*) FROM blind_eval_runs GROUP BY winner, synthetic`)
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	for rows.Next() {
		var w string
		var synth int
		var cnt int
		if err := rows.Scan(&w, &synth, &cnt); err != nil {
			return rep, err
		}
		rep.TotalRuns += cnt
		if synth != 0 {
			rep.SyntheticRuns += cnt
			switch w {
			case "engine":
				rep.SyntheticEngineWins = cnt
			case "direct":
				rep.SyntheticDirectWins = cnt
			case "tie":
				rep.SyntheticTies = cnt
			}
			continue
		}
		rep.RealRuns += cnt
		switch w {
		case "engine":
			rep.EngineWins = cnt
		case "direct":
			rep.DirectWins = cnt
		case "tie":
			rep.Ties = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return rep, err
	}
	rep.DecisiveRuns = rep.EngineWins + rep.DirectWins
	if rep.DecisiveRuns > 0 {
		rep.EngineWinRate = float64(rep.EngineWins) / float64(rep.DecisiveRuns)
		rep.Measured = true
		rep.MeetsGate = rep.EngineWinRate >= BlindEvalWinThreshold
		rep.Gate = gateStatus(true, rep.MeetsGate)
	}
	return rep, nil
}

// Text renders the summary for a terminal: the winner split, the sample size
// it came from, and how many rows are synthetic. A rate is never printed
// without its sample, and an unmeasured gate says so instead of claiming a
// pass.
func (s BlindEvalSummary) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "blind eval: engine=%d direct=%d tie=%d (n=%d real runs, %d synthetic)\n",
		s.EngineWins, s.DirectWins, s.Ties, s.RealRuns, s.SyntheticRuns)
	if !s.Measured {
		b.WriteString("  engine win rate: unmeasured (no real decisive runs)\n")
		b.WriteString("  gate: unmeasured (a synthetic or empty sample cannot satisfy the gate)\n")
		return b.String()
	}
	fmt.Fprintf(&b, "  engine win rate %.1f%% over n=%d decisive real runs (threshold %.1f%%)\n",
		s.EngineWinRate*100, s.DecisiveRuns, s.Threshold*100)
	fmt.Fprintf(&b, "  gate: %s\n", s.Gate)
	return b.String()
}
