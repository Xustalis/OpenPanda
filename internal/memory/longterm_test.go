// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestEventLogHashChainAndTombstoneHardDelete(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	// S0 secret must be rejected before persistence.
	if _, err := st.AppendEvent(ctx, "note", "user", "user_direct", `{"text":"sk-proj-1234567890abcdefghijklmnop"}`); !errors.Is(err, security.ErrS0Blocked) {
		t.Fatalf("expected ErrS0Blocked, got %v", err)
	}

	ev1, err := st.AppendEvent(ctx, "chat", "user", "user_direct", `{"text":"Started v0.2.0 build"}`)
	if err != nil {
		t.Fatalf("append ev1: %v", err)
	}
	ev2, err := st.AppendEvent(ctx, "decision", "user", "user_direct", `{"text":"Keep zero CGO"}`)
	if err != nil {
		t.Fatalf("append ev2: %v", err)
	}
	if count, err := st.VerifyChain(ctx); err != nil || count != 2 {
		t.Fatalf("VerifyChain before delete: count=%d err=%v", count, err)
	}

	// Hard-delete ev1 via tombstone; chain MUST still verify!
	if err := st.ForgetEvent(ctx, ev1.EventID); err != nil {
		t.Fatalf("ForgetEvent: %v", err)
	}
	if count, err := st.VerifyChain(ctx); err != nil || count != 2 {
		t.Fatalf("VerifyChain after tombstone delete: count=%d err=%v", count, err)
	}
	var payload string
	if err := db.QueryRow(`SELECT payload_json FROM memory_events WHERE event_id = ?`, ev1.EventID).Scan(&payload); err != nil || payload != "" {
		t.Fatalf("expected physical payload wipe, got %q err=%v", payload, err)
	}
	_ = ev2
}

func TestTimeAwareFactsHybridSearchAndExportImport(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	_, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "code.style", Content: "Prefer verbose comments", ShareableToAgents: true,
	})
	if err != nil {
		t.Fatalf("upsert old: %v", err)
	}
	cur, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "code.style", Content: "Prefer concise Go code with zero CGO", ShareableToAgents: true,
	})
	if err != nil {
		t.Fatalf("upsert new: %v", err)
	}
	// Private non-shareable personal fact must NOT appear in ListShareableFacts.
	_, err = st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "personal.diary", Content: "Private health reflection", ShareableToAgents: false,
	})
	if err != nil {
		t.Fatalf("upsert private: %v", err)
	}

	shareable, err := st.ListShareableFacts(ctx, "", 10)
	if err != nil || len(shareable) != 1 || shareable[0].FactID != cur.FactID {
		t.Fatalf("isolation wall check failed: got %+v err=%v", shareable, err)
	}

	// Hybrid search (FTS5 + int8 vector).
	vec, _ := QuantizeInt8([]float32{0.1, 0.2, 0.3, 0.4})
	if err := st.StoreVector(ctx, cur.FactID, "test-4d", vec); err != nil {
		t.Fatalf("StoreVector: %v", err)
	}
	hits, err := st.SearchHybrid(ctx, "concise Go zero CGO", vec, 5)
	if err != nil || len(hits) == 0 || hits[0].DocID != cur.FactID {
		t.Fatalf("SearchHybrid unexpected: %+v err=%v", hits, err)
	}

	// Export -> Import into fresh DB.
	var buf bytes.Buffer
	if err := st.ExportJSON(ctx, &buf); err != nil {
		t.Fatalf("ExportJSON: %v", err)
	}
	db2 := testdb.Open(t)
	st2 := NewLongTermStore(db2)
	nf, _, err := st2.ImportJSON(ctx, &buf)
	if err != nil || nf < 2 {
		t.Fatalf("ImportJSON: facts=%d err=%v", nf, err)
	}
}

func TestVaultScaffoldAndCASConflictPreservation(t *testing.T) {
	v := NewVault(t.TempDir())
	docs, err := v.ListProfiles()
	if err != nil || len(docs) != 5 {
		t.Fatalf("ListProfiles: len=%d err=%v", len(docs), err)
	}
	userDoc, err := v.ReadProfile("USER.md")
	if err != nil {
		t.Fatalf("ReadProfile: %v", err)
	}
	// Simulate concurrent human edit in Obsidian.
	if err := os.WriteFile(userDoc.Path, []byte("# USER\nHuman edit in Obsidian\n"), 0o600); err != nil {
		t.Fatalf("human edit: %v", err)
	}
	// Stale CAS write must preserve human file and create *.conflict-*.md.
	conflictDoc, err := v.WriteProfileCAS("USER.md", userDoc.SHA256, "# USER\nAgent update\n")
	if !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("expected ErrVaultConflict, got %v", err)
	}
	if !strings.Contains(conflictDoc.Name, ".conflict-") {
		t.Fatalf("expected conflict filename, got %s", conflictDoc.Name)
	}
	after, _ := v.ReadProfile("USER.md")
	if !strings.Contains(after.Content, "Human edit in Obsidian") {
		t.Fatalf("human note was overwritten: %q", after.Content)
	}
}
