// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestLegacyRowsDefaultToPersonalCircle(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()

	// Insert directly without specifying visibility (simulating V92 legacy row upgraded to V93).
	_, err := db.ExecContext(ctx,
		`INSERT INTO memory_entries(entry_id, file, line_no, subject, category, attr_key, content, status, shareable, updated_at)
		 VALUES('ent-legacy-1', 'user.md', 1, 'user', 'preference', 'editor', 'uses neovim', 'active', 1, 1000),
		       ('ent-legacy-2', 'user.md', 2, 'user', 'preference', 'shell', 'uses zsh', 'active', 0, 1001)`)
	if err != nil {
		t.Fatalf("insert legacy rows: %v", err)
	}

	e1, err := st.GetEntry(ctx, "ent-legacy-1")
	if err != nil {
		t.Fatalf("GetEntry 1: %v", err)
	}
	if e1.Visibility != VisibilityPersonalCircle || !e1.Shareable {
		t.Fatalf("legacy row 1: want personal_circle & shareable=true, got %q & %v", e1.Visibility, e1.Shareable)
	}
	e2, err := st.GetEntry(ctx, "ent-legacy-2")
	if err != nil {
		t.Fatalf("GetEntry 2: %v", err)
	}
	if e2.Visibility != VisibilityPersonalCircle || e2.Shareable {
		t.Fatalf("legacy row 2: want personal_circle & shareable=false, got %q & %v", e2.Visibility, e2.Shareable)
	}
	if VisibilityFromShareable(true) != VisibilityPersonalCircle || VisibilityFromShareable(false) != VisibilityPersonalCircle {
		t.Fatalf("VisibilityFromShareable must map both booleans to personal_circle")
	}
}

func TestListEntriesExcludesPrivateByDefault(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()

	priv, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "personal", AttrKey: "k1", Content: "private note", Visibility: VisibilityPrivate,
	})
	if err != nil {
		t.Fatalf("upsert private: %v", err)
	}
	pub, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "personal", AttrKey: "k2", Content: "circle note", Visibility: VisibilityPersonalCircle,
	})
	if err != nil {
		t.Fatalf("upsert circle: %v", err)
	}

	defaultList, err := st.ListEntries(ctx, EntryFilter{Subjects: []string{"user"}})
	if err != nil {
		t.Fatalf("ListEntries default: %v", err)
	}
	if len(defaultList) != 1 || defaultList[0].EntryID != pub.EntryID {
		t.Fatalf("default ListEntries should exclude private; got %+v", defaultList)
	}

	privList, err := st.ListEntries(ctx, EntryFilter{Subjects: []string{"user"}, Visibility: []Visibility{VisibilityPrivate}})
	if err != nil {
		t.Fatalf("ListEntries private: %v", err)
	}
	if len(privList) != 1 || privList[0].EntryID != priv.EntryID {
		t.Fatalf("private ListEntries should return only private; got %+v", privList)
	}
}

func TestSetVisibilityUpdatesIndex(t *testing.T) {
	db := testdb.Open(t)
	st := NewLongTermStore(db)
	ctx := context.Background()

	e, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", Category: "personal", AttrKey: "k3", Content: "mutable visibility note", Visibility: VisibilityPersonalCircle,
	})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	origSHA := e.ContentSHA256

	if err := st.SetVisibility(ctx, e.EntryID, VisibilityPrivate); err != nil {
		t.Fatalf("SetVisibility: %v", err)
	}
	after, err := st.GetEntry(ctx, e.EntryID)
	if err != nil {
		t.Fatalf("GetEntry: %v", err)
	}
	if after.Visibility != VisibilityPrivate {
		t.Fatalf("want private, got %s", after.Visibility)
	}
	if after.ContentSHA256 != origSHA {
		t.Fatalf("SetVisibility must not mutate content_sha256")
	}

	defList, err := st.ListEntries(ctx, EntryFilter{Subjects: []string{"user"}})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if len(defList) != 0 {
		t.Fatalf("expected 0 entries in default list after setting private, got %d", len(defList))
	}
}
