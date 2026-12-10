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
	CreatedAt   int64  `json:"created_at"`
}

// BlindEvalSummary aggregates blind A/B comparison outcomes.
type BlindEvalSummary struct {
	TotalRuns     int     `json:"total_runs"`
	EngineWins    int     `json:"engine_wins"`
	DirectWins    int     `json:"direct_wins"`
	Ties          int     `json:"ties"`
	EngineWinRate float64 `json:"engine_win_rate"`
	MeetsGate     bool    `json:"meets_gate"`
	Threshold     float64 `json:"threshold"`
}

// BlindEvalStore records paired blind evaluations in SQLite (blind_eval_runs).
type BlindEvalStore struct {
	db  *sql.DB
	now func() time.Time
}

func NewBlindEvalStore(db *sql.DB) *BlindEvalStore {
	return &BlindEvalStore{db: db, now: time.Now}
}

func (s *BlindEvalStore) Record(ctx context.Context, taskSummary, winner, notes string) (BlindEvalRun, error) {
	w := strings.ToLower(strings.TrimSpace(winner))
	if w != "engine" && w != "direct" && w != "tie" {
		return BlindEvalRun{}, fmt.Errorf("eval/blind: invalid winner %q (expected engine, direct, or tie)", winner)
	}
	run := BlindEvalRun{
		RunID:       "be-" + uuid.NewString(),
		TaskSummary: strings.TrimSpace(taskSummary),
		Winner:      w,
		Notes:       strings.TrimSpace(notes),
		CreatedAt:   s.now().Unix(),
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO blind_eval_runs(run_id, task_summary, winner, notes, created_at) VALUES(?, ?, ?, ?, ?)`,
		run.RunID, run.TaskSummary, run.Winner, run.Notes, run.CreatedAt,
	)
	return run, err
}

func (s *BlindEvalStore) Summary(ctx context.Context) (BlindEvalSummary, error) {
	rep := BlindEvalSummary{Threshold: BlindEvalWinThreshold}
	rows, err := s.db.QueryContext(ctx, `SELECT winner, COUNT(*) FROM blind_eval_runs GROUP BY winner`)
	if err != nil {
		return rep, err
	}
	defer rows.Close()
	for rows.Next() {
		var w string
		var cnt int
		if rows.Scan(&w, &cnt) == nil {
			rep.TotalRuns += cnt
			switch w {
			case "engine":
				rep.EngineWins = cnt
			case "direct":
				rep.DirectWins = cnt
			case "tie":
				rep.Ties = cnt
			}
		}
	}
	if err := rows.Err(); err != nil {
		return rep, err
	}
	decisive := rep.EngineWins + rep.DirectWins
	if decisive > 0 {
		rep.EngineWinRate = float64(rep.EngineWins) / float64(decisive)
		rep.MeetsGate = rep.EngineWinRate >= BlindEvalWinThreshold
	}
	return rep, nil
}
