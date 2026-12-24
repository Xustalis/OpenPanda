// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubCompleter struct {
	resp string
	err  error
}

func (s *stubCompleter) Complete(_ context.Context, _, _ string) (string, error) {
	return s.resp, s.err
}

func TestLLMColliderModelParsingAndFallback(t *testing.T) {
	items := []UnresolvedItem{{ID: "u1", Question: "How to prevent 10-year memory drift?", Weight: 1.0}}
	frags := []string{"Implemented immutable hash-chained event log with tombstone deletion."}

	// Fenced valid JSON clears expression gate.
	m := NewLLMColliderModel(func() PromptCompleter {
		return &stubCompleter{resp: "```json\n{\"silent\":false,\"unresolved_id\":\"u1\",\"trigger_fragment\":\"hash-chained event log\",\"insight_md\":\"Immutable logs separate truth from rebuildable summaries.\",\"confidence\":0.92}\n```"}
	})
	res, err := m.Collide(context.Background(), items, frags)
	if err != nil {
		t.Fatalf("collide: %v", err)
	}
	if res.Silent || res.UnresolvedID != "u1" || res.Confidence != 0.92 {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Malformed output degrades to Silent=true without error.
	bad := NewLLMColliderModel(func() PromptCompleter {
		return &stubCompleter{resp: "not json at all"}
	})
	res2, err := bad.Collide(context.Background(), items, frags)
	if err != nil {
		t.Fatalf("collide bad json: %v", err)
	}
	if !res2.Silent {
		t.Fatalf("expected silent fallback on malformed output, got %+v", res2)
	}

	// Nil model resolver degrades to Silent=true without error.
	nilModel := NewLLMColliderModel(func() PromptCompleter { return nil })
	res3, err := nilModel.Collide(context.Background(), items, frags)
	if err != nil || !res3.Silent {
		t.Fatalf("expected silent on nil completer, got res=%+v err=%v", res3, err)
	}

	// Multi-candidate diverge-then-evaluate payload selects the strongest
	// examined candidate and caps candidates that omit a counterexample.
	multi := NewLLMColliderModel(func() PromptCompleter {
		return &stubCompleter{resp: `{
			"candidates": [
				{"unresolved_id":"u1","trigger_fragment":"a","insight_md":"Unexamined high confidence claim","counterexample":"","novelty":0.95,"relevance":0.95,"falsifiability":0.95,"confidence":0.99},
				{"unresolved_id":"u1","trigger_fragment":"b","insight_md":"Checked cross-domain insight","counterexample":"Fails when schema changes non-monotonically","if_wrong_impact":"Extra rebuild cost","novelty":0.90,"relevance":0.88,"falsifiability":0.92,"confidence":0.90}
			]
		}`}
	})
	resMulti, err := multi.Collide(context.Background(), items, frags)
	if err != nil || resMulti.Silent || resMulti.InsightMD != "Checked cross-domain insight" || resMulti.Confidence < 0.85 {
		t.Fatalf("expected examined multi-candidate winner, got %+v err=%v", resMulti, err)
	}
}

func TestColliderWiredToOnDreamAndDailyFragments(t *testing.T) {
	db := testdb.Open(t)
	dir := t.TempDir()
	daily := NewDaily(filepath.Join(dir, "daily"))
	now := time.Now()
	if err := daily.Append(now, "Completed modernc SQLite FTS5 benchmark: 3.6ms P95."); err != nil {
		t.Fatalf("append daily: %v", err)
	}

	unr := NewUnresolvedStore(dir)
	if _, err := unr.Add("Can pure-Go SQLite sustain 10 years of personal memory?", "user"); err != nil {
		t.Fatalf("add unresolved: %v", err)
	}

	spoke := false
	model := NewLLMColliderModel(func() PromptCompleter {
		return &stubCompleter{resp: `{"silent":false,"unresolved_id":"u1","trigger_fragment":"FTS5 benchmark","insight_md":"Pure-Go FTS5 hits 3.6ms P95 at 10-year scale.","confidence":0.91}`}
	})
	col := NewCollider(db, unr, model, ColliderOptions{
		OnSpeak: func(_ context.Context, _ ColliderProposal) error {
			spoke = true
			return nil
		},
	})

	frags := RecentDailyFragments(daily, now, 3, 20)
	if len(frags) == 0 {
		t.Fatal("expected at least 1 recent daily fragment")
	}
	prop, didSpeak, err := col.RunWindow(context.Background(), frags)
	if err != nil {
		t.Fatalf("RunWindow: %v", err)
	}
	if !didSpeak || !spoke || prop == nil || prop.Status != ColliderStatusPushed {
		t.Fatalf("expected pushed proposal, got prop=%+v didSpeak=%v spoke=%v", prop, didSpeak, spoke)
	}
}
