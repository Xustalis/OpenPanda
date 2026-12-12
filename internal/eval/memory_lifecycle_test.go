// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestDeletionCascadeEval is the deletion gate: forgetting one event takes
// with it the curated entry it produced, that entry's index rows and vectors,
// the derived episode and the Vault line, leaves a tombstone the hash chain
// still verifies, and writes a receipt that can be checked against the tables.
func TestDeletionCascadeEval(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := memory.NewLongTermStore(db)
	vault := memory.NewVault(t.TempDir())

	ev, err := st.AppendEventWithOrigin(ctx, memory.EventInput{
		Kind: "conversation.turn", Scope: "user", Subject: "user",
		Origin: memory.OriginOwner, Session: memory.SessionInteractive,
		Payload: map[string]any{"prompt": "我不吃香菜"},
	})
	if err != nil {
		t.Fatalf("append event: %v", err)
	}
	entry, err := st.AppendEntryToVault(ctx, vault, memory.Entry{
		Subject: "user", AttrKey: "user.food.avoid", Content: "不吃香菜",
		Status: memory.EntryStatusActive, SourceIDs: []string{ev.EventID},
	})
	if err != nil {
		t.Fatalf("append entry: %v", err)
	}
	if _, err := st.RecordEpisode(ctx, memory.Episode{
		Granularity: "capture", Summary: "我不吃香菜", SourceEventIDs: `["` + ev.EventID + `"]`,
	}); err != nil {
		t.Fatalf("record episode: %v", err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	// The starting state must have something to delete in every table.
	if count(`SELECT COUNT(*) FROM memory_entries WHERE entry_id = ?`, entry.EntryID) != 1 ||
		count(`SELECT COUNT(*) FROM memory_fts WHERE doc_id IN (?, ?)`, entry.EntryID, ev.EventID) != 2 ||
		count(`SELECT COUNT(*) FROM memory_vectors WHERE doc_id IN (?, ?)`, entry.EntryID, ev.EventID) != 2 ||
		count(`SELECT COUNT(*) FROM memory_episodes WHERE summary LIKE '%香菜%'`) != 1 {
		t.Fatal("the fixture is missing an entry, an index row, a vector or an episode")
	}

	receipt, err := st.ForgetEventCascade(ctx, ev.EventID, vault, nil)
	if err != nil {
		t.Fatalf("ForgetEventCascade: %v", err)
	}
	if receipt.EventID != ev.EventID || receipt.DeletedEntries != 1 || receipt.DeletedEpisodes < 1 || receipt.DeletedVectors < 2 {
		t.Fatalf("receipt = %+v, want the event, one entry, its episode and both vectors", receipt)
	}

	if n := count(`SELECT COUNT(*) FROM memory_entries WHERE entry_id = ?`, entry.EntryID); n != 0 {
		t.Errorf("entry rows after deletion = %d", n)
	}
	if n := count(`SELECT COUNT(*) FROM memory_fts WHERE doc_id IN (?, ?)`, entry.EntryID, ev.EventID); n != 0 {
		t.Errorf("index rows after deletion = %d", n)
	}
	if n := count(`SELECT COUNT(*) FROM memory_vectors WHERE doc_id IN (?, ?)`, entry.EntryID, ev.EventID); n != 0 {
		t.Errorf("vectors after deletion = %d", n)
	}
	if n := count(`SELECT COUNT(*) FROM memory_episodes WHERE summary LIKE '%香菜%'`); n != 0 {
		t.Errorf("derived episodes after deletion = %d", n)
	}
	raw, err := os.ReadFile(filepath.Join(vault.Root(), "profile", "USER.md"))
	if err != nil {
		t.Fatalf("read curated file: %v", err)
	}
	if strings.Contains(string(raw), "不吃香菜") {
		t.Errorf("the Vault still carries the forgotten entry:\n%s", raw)
	}

	var payload string
	var deletedAt int64
	if err := db.QueryRowContext(ctx, `SELECT payload_json, deleted_at FROM memory_events WHERE event_id = ?`, ev.EventID).Scan(&payload, &deletedAt); err != nil {
		t.Fatalf("read tombstone: %v", err)
	}
	if payload != "" || deletedAt == 0 {
		t.Errorf("event not tombstoned: payload %q deleted_at %d", payload, deletedAt)
	}
	if n, err := st.VerifyChain(ctx); err != nil || n != 1 {
		t.Fatalf("chain after tombstone: n=%d err=%v", n, err)
	}
	if n := count(`SELECT COUNT(*) FROM memory_deletion_receipts WHERE receipt_id = ? AND event_id = ?`, receipt.ReceiptID, ev.EventID); n != 1 {
		t.Errorf("receipt rows = %d, want the receipt to be checkable", n)
	}
	hits, err := st.Search(ctx, memory.SearchOptions{Query: "香菜", TopK: 5})
	if err != nil {
		t.Fatalf("Search after deletion: %v", err)
	}
	for _, h := range hits {
		if strings.Contains(h.Content, "香菜") {
			t.Errorf("forgotten content is still retrievable: %+v", h)
		}
	}
}

// TestExportRoundTripEval is the portability gate: an export carries events,
// curated entries, episodes and legacy facts; importing it into another node
// reproduces the counts, keeps the importing node's own chain key, records
// where every event came from, and changes nothing on a second import.
func TestExportRoundTripEval(t *testing.T) {
	ctx := context.Background()
	source := memory.NewLongTermStore(testdb.Open(t))
	sourceVault := memory.NewVault(t.TempDir())
	for _, prompt := range []string{"第一轮对话", "第二轮对话", "第三轮对话"} {
		if _, err := source.AppendEventWithOrigin(ctx, memory.EventInput{
			Kind: "conversation.turn", Scope: "user", Subject: "user",
			Origin: memory.OriginOwner, Session: memory.SessionInteractive,
			Payload: map[string]any{"prompt": prompt},
		}); err != nil {
			t.Fatalf("append event: %v", err)
		}
	}
	if _, err := source.AppendEntryToVault(ctx, sourceVault, memory.Entry{
		Subject: "user", AttrKey: "user.style.language", Content: "Always answer in Chinese.",
		Status: memory.EntryStatusActive, Importance: 8,
	}); err != nil {
		t.Fatalf("append entry: %v", err)
	}
	if _, err := source.RecordEpisode(ctx, memory.Episode{Granularity: "capture", Summary: "一次速记"}); err != nil {
		t.Fatalf("record episode: %v", err)
	}
	if _, err := source.UpsertFact(ctx, memory.LongTermFact{Scope: "user", AttrKey: "user.name", Content: "姓名：林晓"}); err != nil {
		t.Fatalf("upsert fact: %v", err)
	}

	var bundle bytes.Buffer
	if err := source.ExportJSON(ctx, &bundle); err != nil {
		t.Fatalf("ExportJSON: %v", err)
	}
	exported := bundle.String()
	sourceKey, err := source.ChainHMACKeyHex(ctx)
	if err != nil {
		t.Fatalf("source key: %v", err)
	}
	if strings.Contains(exported, sourceKey) {
		t.Fatal("the export bundle carries the device HMAC key")
	}

	targetDB := testdb.Open(t)
	target := memory.NewLongTermStore(targetDB)
	targetVault := memory.NewVault(t.TempDir())
	rep, err := target.ImportJSON(ctx, strings.NewReader(exported), targetVault)
	if err != nil {
		t.Fatalf("ImportJSON: %v", err)
	}
	if rep.Events != 3 || rep.Entries != 1 || rep.Episodes != 1 || rep.Facts != 1 {
		t.Fatalf("import report = %+v, want 3 events / 1 entry / 1 episode / 1 fact", rep)
	}
	if n, err := target.VerifyChain(ctx); err != nil || n != 3 {
		t.Fatalf("imported chain: n=%d err=%v", n, err)
	}
	entries, err := target.ListEntries(ctx, memory.EntryFilter{Status: memory.EntryStatusActive})
	if err != nil || len(entries) != 1 || entries[0].AttrKey != "user.style.language" {
		t.Fatalf("imported entries = %+v err=%v", entries, err)
	}
	targetKey, err := target.ChainHMACKeyHex(ctx)
	if err != nil {
		t.Fatalf("target key: %v", err)
	}
	if targetKey == sourceKey {
		t.Fatal("the importing node adopted the exporting node's HMAC key")
	}

	var lineage int
	if err := targetDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_import_lineage`).Scan(&lineage); err != nil {
		t.Fatalf("read lineage: %v", err)
	}
	if lineage != 3 {
		t.Fatalf("lineage rows = %d, want one per imported event", lineage)
	}

	rep2, err := target.ImportJSON(ctx, strings.NewReader(exported), targetVault)
	if err != nil {
		t.Fatalf("second ImportJSON: %v", err)
	}
	if rep2.Events != 0 || rep2.Entries != 0 || rep2.Episodes != 0 || rep2.Facts != 0 {
		t.Fatalf("second import was not idempotent: %+v", rep2)
	}
	if n, err := target.VerifyChain(ctx); err != nil || n != 3 {
		t.Fatalf("chain after the second import: n=%d err=%v", n, err)
	}
}
