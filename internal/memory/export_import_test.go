// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func seedExportStore(t *testing.T) (*LongTermStore, *Vault, string) {
	t.Helper()
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	for _, text := range []string{"第一轮对话", "第二轮对话"} {
		if _, err := st.AppendEventWithOrigin(ctx, EventInput{
			Kind: "conversation.turn", Scope: "user", Subject: "user",
			Origin: OriginOwner, Session: SessionInteractive,
			Payload: map[string]any{"prompt": text},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", AttrKey: "user.style.language", Content: "Always answer in Chinese.",
		Status: EntryStatusActive, Importance: 8,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordEpisode(ctx, Episode{Granularity: "capture", Summary: "一次速记"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertFact(ctx, LongTermFact{Scope: "user", AttrKey: "user.name", Content: "姓名：林晓"}); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := st.ExportJSON(ctx, &buf); err != nil {
		t.Fatalf("ExportJSON: %v", err)
	}
	return st, v, buf.String()
}

func TestExportImportRoundTripWithEvents(t *testing.T) {
	ctx := context.Background()
	_, _, exported := seedExportStore(t)

	dbB := testdb.Open(t)
	b := NewLongTermStore(dbB)
	vaultB := NewVault(t.TempDir())
	rep, err := b.ImportJSON(ctx, strings.NewReader(exported), vaultB)
	if err != nil {
		t.Fatalf("ImportJSON: %v", err)
	}
	if rep.Events != 2 || rep.Entries != 1 || rep.Episodes != 1 || rep.Facts != 1 {
		t.Fatalf("import report = %+v, want 2 events / 1 entry / 1 episode / 1 fact", rep)
	}
	if n, err := b.VerifyChain(ctx); err != nil || n != 2 {
		t.Fatalf("imported chain must verify: n=%d err=%v", n, err)
	}
	entries, err := b.ListEntries(ctx, EntryFilter{Status: EntryStatusActive})
	if err != nil || len(entries) != 1 || entries[0].AttrKey != "user.style.language" {
		t.Fatalf("imported entries = %+v err=%v", entries, err)
	}

	// A second import of the same bundle changes nothing.
	rep2, err := b.ImportJSON(ctx, strings.NewReader(exported), vaultB)
	if err != nil {
		t.Fatalf("second ImportJSON: %v", err)
	}
	if rep2.Events != 0 || rep2.Entries != 0 || rep2.Episodes != 0 || rep2.Facts != 0 {
		t.Fatalf("second import was not idempotent: %+v", rep2)
	}
	if n, err := b.VerifyChain(ctx); err != nil || n != 2 {
		t.Fatalf("chain after the second import: n=%d err=%v", n, err)
	}
}

func TestImportDoesNotCarryHMACKey(t *testing.T) {
	ctx := context.Background()
	a, _, exported := seedExportStore(t)
	keyA, err := a.ChainHMACKeyHex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(exported, keyA) {
		t.Fatal("the export bundle carries the device HMAC key")
	}

	b := NewLongTermStore(testdb.Open(t))
	if _, err := b.ImportJSON(ctx, strings.NewReader(exported), NewVault(t.TempDir())); err != nil {
		t.Fatal(err)
	}
	keyB, err := b.ChainHMACKeyHex(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if keyB == keyA {
		t.Fatal("the importing device must keep its own HMAC key")
	}
}

func TestImportRecordsLineage(t *testing.T) {
	ctx := context.Background()
	a, _, exported := seedExportStore(t)
	dbA := a.db
	rows, err := dbA.QueryContext(ctx, `SELECT event_id, chain_hash FROM memory_events ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	original := map[string]string{}
	for rows.Next() {
		var id, hash string
		if err := rows.Scan(&id, &hash); err != nil {
			t.Fatal(err)
		}
		original[id] = hash
	}
	_ = rows.Close()

	dbB := testdb.Open(t)
	b := NewLongTermStore(dbB)
	if _, err := b.ImportJSON(ctx, strings.NewReader(exported), NewVault(t.TempDir())); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := dbB.QueryRow(`SELECT COUNT(*) FROM memory_import_lineage`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(original) {
		t.Fatalf("lineage rows = %d, want %d", n, len(original))
	}
	for id, hash := range original {
		var got string
		if err := dbB.QueryRow(`SELECT original_chain_hash FROM memory_import_lineage WHERE event_id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("lineage for %s: %v", id, err)
		}
		if got != hash {
			t.Errorf("lineage hash for %s = %q, want %q", id, got, hash)
		}
	}
}
