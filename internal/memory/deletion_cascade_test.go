// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestForgetEventCascadesToEntries(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	ev, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "conversation.turn", Scope: "user", Subject: "user",
		Origin: OriginOwner, Session: SessionInteractive,
		Payload: map[string]any{"prompt": "我不吃香菜"},
	})
	if err != nil {
		t.Fatal(err)
	}
	e, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", AttrKey: "user.food.avoid", Content: "不吃香菜",
		Status: EntryStatusActive, SourceIDs: []string{ev.EventID},
	})
	if err != nil {
		t.Fatal(err)
	}

	receipt, err := st.ForgetEventCascade(ctx, ev.EventID, v, nil)
	if err != nil {
		t.Fatalf("ForgetEventCascade: %v", err)
	}
	if receipt.DeletedEntries != 1 {
		t.Fatalf("deleted entries = %d, want 1", receipt.DeletedEntries)
	}

	var rows, fts, vecs int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_entries WHERE entry_id = ?`, e.EntryID).Scan(&rows)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_fts WHERE doc_id = ?`, e.EntryID).Scan(&fts)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, e.EntryID).Scan(&vecs)
	if rows != 0 || fts != 0 || vecs != 0 {
		t.Fatalf("entry index rows survived deletion: entries=%d fts=%d vectors=%d", rows, fts, vecs)
	}

	raw, err := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "不吃香菜") {
		t.Fatalf("the curated file still carries the forgotten entry:\n%s", raw)
	}

	var payload string
	var deletedAt int64
	if err := db.QueryRow(`SELECT payload_json, deleted_at FROM memory_events WHERE event_id = ?`, ev.EventID).Scan(&payload, &deletedAt); err != nil {
		t.Fatal(err)
	}
	if payload != "" || deletedAt == 0 {
		t.Fatalf("event not tombstoned: payload=%q deleted_at=%d", payload, deletedAt)
	}
	if n, err := st.VerifyChain(ctx); err != nil || n != 1 {
		t.Fatalf("chain must still verify after a tombstone: n=%d err=%v", n, err)
	}
}

func TestForgetEventRebuildsFractalPeriods(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	day := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return day }

	ev, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionInteractive,
		Payload: map[string]any{"text": "写了不该留的笔记"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordEpisode(ctx, Episode{
		Granularity: "daily", PeriodKey: "2026-12-01",
		Summary: "写了不该留的笔记", SourceEventIDs: `["` + ev.EventID + `"]`,
	}); err != nil {
		t.Fatal(err)
	}

	receipt, err := st.ForgetEventCascade(ctx, ev.EventID, v, nil)
	if err != nil {
		t.Fatalf("ForgetEventCascade: %v", err)
	}
	if receipt.DeletedEpisodes < 1 {
		t.Fatalf("deleted episodes = %d, want at least the daily summary", receipt.DeletedEpisodes)
	}
	var left int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_episodes WHERE summary LIKE '%不该留的笔记%'`).Scan(&left)
	if left != 0 {
		t.Fatalf("a derived episode survived the deletion: %d rows", left)
	}
}
