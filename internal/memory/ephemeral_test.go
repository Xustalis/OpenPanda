// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestEphemeralParticipatesInReasoning(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()

	e, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "personal", AttrKey: "health_cold",
		Content: "catching a mild cold this week, remember medicine",
	})
	if err != nil {
		t.Fatalf("UpsertEntry: %v", err)
	}
	if err := st.SetEphemeral(ctx, e.EntryID, time.Now().Add(48*time.Hour)); err != nil {
		t.Fatalf("SetEphemeral: %v", err)
	}

	active, err := st.ListEntries(ctx, EntryFilter{Subjects: []string{"user"}})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if len(active) != 1 || active[0].Lifecycle != LifecycleEphemeral {
		t.Fatalf("ephemeral entry should participate in active queries, got %+v", active)
	}
}

func TestDueRecheckListed(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	due, _ := st.UpsertEntry(ctx, Entry{Subject: "user", Category: "personal", AttrKey: "k1", Content: "due state"})
	future, _ := st.UpsertEntry(ctx, Entry{Subject: "user", Category: "personal", AttrKey: "k2", Content: "future state"})
	_ = st.SetEphemeral(ctx, due.EntryID, now.Add(-1*time.Hour))
	_ = st.SetEphemeral(ctx, future.EntryID, now.Add(24*time.Hour))

	got, err := st.ListDueRechecks(ctx, now)
	if err != nil {
		t.Fatalf("ListDueRechecks: %v", err)
	}
	if len(got) != 1 || got[0].EntryID != due.EntryID {
		t.Fatalf("want only due entry %s, got %+v", due.EntryID, got)
	}
}

func TestRetireDeleteRemovesRow(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()

	e, _ := st.UpsertEntry(ctx, Entry{Subject: "user", Category: "personal", AttrKey: "trip", Content: "short business trip"})
	_ = st.SetEphemeral(ctx, e.EntryID, time.Now().Add(time.Hour))

	if err := st.RetireEphemeral(ctx, e.EntryID, "delete"); err != nil {
		t.Fatalf("RetireEphemeral delete: %v", err)
	}
	if _, err := st.GetEntry(ctx, e.EntryID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted ephemeral entry should return ErrNoRows, got %v", err)
	}
	var ftsCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_fts WHERE doc_id = ?`, e.EntryID).Scan(&ftsCount)
	if ftsCount != 0 {
		t.Fatalf("FTS row not deleted for retired ephemeral entry")
	}
}

func TestRetireArchiveKeepsQueryable(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()

	e, _ := st.UpsertEntry(ctx, Entry{Subject: "user", Category: "personal", AttrKey: "allergy_flare", Content: "seasonal allergy flare"})
	_ = st.SetEphemeral(ctx, e.EntryID, time.Now().Add(time.Hour))

	if err := st.RetireEphemeral(ctx, e.EntryID, "archive"); err != nil {
		t.Fatalf("RetireEphemeral archive: %v", err)
	}
	active, _ := st.ListEntries(ctx, EntryFilter{Subjects: []string{"user"}})
	if len(active) != 0 {
		t.Fatalf("archived ephemeral entry must not appear in default active list")
	}
	got, err := st.GetEntry(ctx, e.EntryID)
	if err != nil {
		t.Fatalf("archived entry should still be queryable by ID: %v", err)
	}
	if got.Status != EntryStatusArchivedHistory {
		t.Fatalf("want status archived_history, got %q", got.Status)
	}
}

// TestRetireRefusesDurableEntries: RetireEphemeral must not become a back
// door around the normal curated-tier paths — a durable entry archived or
// deleted here would leave the Vault file still naming it.
func TestRetireRefusesDurableEntries(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()

	e, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "preference", AttrKey: "coffee3",
		Content: "prefers oat milk latte", OriginClass: string(OriginOwner),
	})
	if err != nil {
		t.Fatalf("UpsertEntry: %v", err)
	}
	for _, disp := range []string{"delete", "archive"} {
		if err := st.RetireEphemeral(ctx, e.EntryID, disp); err == nil {
			t.Fatalf("RetireEphemeral(%q) on a durable entry must fail", disp)
		}
	}
	got, err := st.GetEntry(ctx, e.EntryID)
	if err != nil {
		t.Fatalf("GetEntry: %v", err)
	}
	if got.Status != EntryStatusActive {
		t.Fatalf("durable entry was retired: status %q", got.Status)
	}

	if err := st.SetEphemeral(ctx, e.EntryID, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("SetEphemeral: %v", err)
	}
	if err := st.RetireEphemeral(ctx, e.EntryID, "archive"); err != nil {
		t.Fatalf("RetireEphemeral after SetEphemeral: %v", err)
	}
}

// TestRetireUnknownEntry: a missing entry is reported, not silently accepted.
func TestRetireUnknownEntry(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	if err := st.RetireEphemeral(context.Background(), "no-such-entry", "archive"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("want sql.ErrNoRows for a missing entry, got %v", err)
	}
}
