// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// `panda eval` — reporting over the two design gates that only real use
// can satisfy: the blind A/B win rate (blind_eval_runs) and the proactive
// adoption rate (proactive_feedback_events).
//
// Both summaries print their raw counts, their sample size and their window,
// and both refuse to call a gate passed when the sample is empty or holds
// nothing but self-test rows: an unmeasured gate is reported as unmeasured.
//
// `panda eval selftest` writes a handful of rows that are labelled synthetic
// in the rows themselves, prints the summary, and with --cleanup deletes them
// again. Synthetic rows are excluded from every rate, so a self-test can
// exercise the collection path without ever looking like a satisfied gate.
//
// This runner is deliberately NOT wired into dispatchSub (cmd/panda/dispatch.go)
// or the internal/nodecli catalog yet; the registration rows are reported to
// the main session instead of being added here.

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/eval"
)

const evalUsage = "usage: panda eval [summary|selftest] [--days N] [--cleanup]"

// runEval implements `panda eval [summary|selftest]`.
func runEval(args []string) {
	fs := flag.NewFlagSet("eval", flag.ExitOnError)
	configPath := fs.String("config", cliConfigPath, "path to config.yaml")
	days := fs.Int("days", 14, "window in days for the adoption rate")
	cleanup := fs.Bool("cleanup", false, "with selftest: delete the synthetic rows after printing the summary")
	fs.Parse(reorderFlags(fs, args))

	verb := "summary"
	if fs.NArg() > 0 {
		verb = fs.Arg(0)
	}
	if fs.NArg() > 1 {
		fail(2, "panda eval: unexpected argument "+fs.Arg(1)+"\n"+evalUsage)
	}
	if *days <= 0 {
		fail(2, "panda eval: --days must be positive\n"+evalUsage)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config", err)
	}
	db, err := openStore(cfg)
	if err != nil {
		fatal("open store", err)
	}
	defer db.Close()

	ctx := context.Background()
	window := time.Duration(*days) * 24 * time.Hour

	switch verb {
	case "summary":
		blind, adopt, err := evalSummaries(ctx, db, window)
		if err != nil {
			fatal("summarize eval gates", err)
		}
		printEvalSummaries(blind, adopt)
	case "selftest":
		runEvalSelfTest(ctx, db, window, *cleanup)
	default:
		fail(2, "panda eval: unknown verb "+verb+"\n"+evalUsage)
	}
}

// evalSummaries reads both gates from the same database handle.
func evalSummaries(ctx context.Context, db *sql.DB, window time.Duration) (eval.BlindEvalSummary, eval.AdoptionSummary, error) {
	blind, err := eval.NewBlindEvalStore(db).Summary(ctx)
	if err != nil {
		return eval.BlindEvalSummary{}, eval.AdoptionSummary{}, err
	}
	adopt, err := eval.NewAdoptionStore(db).Summary(ctx, window)
	if err != nil {
		return eval.BlindEvalSummary{}, eval.AdoptionSummary{}, err
	}
	return blind, adopt, nil
}

func printEvalSummaries(blind eval.BlindEvalSummary, adopt eval.AdoptionSummary) {
	if jsonOutput {
		emitJSON(map[string]any{"blind_eval": blind, "adoption": adopt})
		return
	}
	fmt.Print(blind.Text())
	fmt.Print(adopt.Text())
}

// runEvalSelfTest writes a few labelled synthetic rows, prints the summary,
// and optionally removes them again. It never writes a real row.
func runEvalSelfTest(ctx context.Context, db *sql.DB, window time.Duration, cleanup bool) {
	bs := eval.NewBlindEvalStore(db)
	as := eval.NewAdoptionStore(db)

	pairs := []struct{ task, winner string }{
		{"selftest pair 1", "engine"},
		{"selftest pair 2", "engine"},
		{"selftest pair 3", "direct"},
	}
	for _, p := range pairs {
		if _, err := bs.RecordSynthetic(ctx, p.task, p.winner, "written by panda eval selftest"); err != nil {
			fatal("write synthetic blind eval row", err)
		}
	}
	events := []struct {
		card   string
		action string
		dist   float64
	}{
		{"selftest-card-1", eval.ActionAdopted, 0},
		{"selftest-card-2", eval.ActionAdopted, 0},
		{"selftest-card-3", eval.ActionEdited, 0.4},
		{"selftest-card-4", eval.ActionDismissed, 0},
	}
	for _, e := range events {
		if _, err := as.RecordSynthetic(ctx, e.card, e.action, e.dist); err != nil {
			fatal("write synthetic feedback event", err)
		}
	}

	blind, adopt, err := evalSummaries(ctx, db, window)
	if err != nil {
		fatal("summarize eval gates", err)
	}

	var deletedBlind, deletedEvents int64
	if cleanup {
		if deletedBlind, err = bs.DeleteSynthetic(ctx); err != nil {
			fatal("delete synthetic blind eval rows", err)
		}
		if deletedEvents, err = as.DeleteSynthetic(ctx); err != nil {
			fatal("delete synthetic feedback events", err)
		}
	}

	if jsonOutput {
		emitJSON(map[string]any{
			"selftest":       true,
			"synthetic":      true,
			"blind_eval":     blind,
			"adoption":       adopt,
			"deleted_blind":  deletedBlind,
			"deleted_events": deletedEvents,
		})
		return
	}
	fmt.Printf("panda eval selftest: wrote %d synthetic blind-eval rows and %d synthetic feedback events\n", len(pairs), len(events))
	fmt.Println("panda eval selftest: these rows are labelled synthetic and can never satisfy a gate")
	fmt.Print(blind.Text())
	fmt.Print(adopt.Text())
	if cleanup {
		fmt.Printf("panda eval selftest: removed %d synthetic blind-eval rows and %d synthetic feedback events\n", deletedBlind, deletedEvents)
		return
	}
	fmt.Println("panda eval selftest: rows kept; rerun with --cleanup to delete them")
}
