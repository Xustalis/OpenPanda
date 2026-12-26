// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"strconv"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestReembedQueuedOnDimMismatch(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	e, err := st.UpsertEntry(ctx, Entry{
		Subject: "world", AttrKey: "world.deploy", Content: "deploy the release", Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a row written while a 768-dim endpoint model was configured.
	if _, err := db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, e.EntryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, 'local-http:nomic', 768, ?, 0)`,
		e.EntryID, make([]byte, 768)); err != nil {
		t.Fatal(err)
	}

	if err := st.QueueReembed(ctx, e.EntryID, "local-http:nomic", 768); err != nil {
		t.Fatalf("QueueReembed: %v", err)
	}
	var tag string
	var dims int
	if err := db.QueryRowContext(ctx, `SELECT model_tag, dims FROM memory_vectors WHERE doc_id = ?`, e.EntryID).Scan(&tag, &dims); err != nil {
		t.Fatalf("read vector row: %v", err)
	}
	if tag != st.embedder.ModelTag() || dims != localEmbedDims {
		t.Fatalf("row after QueueReembed = %s/%d, want %s/%d", tag, dims, st.embedder.ModelTag(), localEmbedDims)
	}
}

func TestReembedPendingSweepsMismatchedRows(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	var ids []string
	for _, key := range []string{"world.a", "world.b", "world.c"} {
		e, err := st.UpsertEntry(ctx, Entry{
			Subject: "world", AttrKey: key, Content: "deploy " + key, Status: EntryStatusActive,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.EntryID)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE memory_vectors SET model_tag = 'local-http:nomic', dims = 768, vec = ?`, make([]byte, 768)); err != nil {
		t.Fatal(err)
	}

	n, err := st.ReembedPending(ctx, 2)
	if err != nil {
		t.Fatalf("ReembedPending: %v", err)
	}
	if n != 2 {
		t.Fatalf("re-embedded %d rows, want the limit of 2", n)
	}
	var fixed int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE model_tag = ?`, st.embedder.ModelTag()).Scan(&fixed); err != nil {
		t.Fatal(err)
	}
	if fixed != 2 {
		t.Fatalf("rows under the current model = %d, want 2", fixed)
	}

	if n, err := st.ReembedPending(ctx, 10); err != nil || n != 1 {
		t.Fatalf("second sweep = %d rows (err %v), want the remaining 1", n, err)
	}
	for _, id := range ids {
		var dims int
		if err := db.QueryRowContext(ctx, `SELECT dims FROM memory_vectors WHERE doc_id = ?`, id).Scan(&dims); err != nil {
			t.Fatalf("row %s: %v", id, err)
		}
		if dims != localEmbedDims {
			t.Errorf("row %s dims = %d", id, dims)
		}
	}
}

func TestReembedNeverVectorizesS1(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	e, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", AttrKey: "personal.contact",
		Content: "Reach me at alice.private@example.com", Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A stale vector left by an older build must not survive a re-embed.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, 'local-http:nomic', 768, ?, 0)
		 ON CONFLICT(doc_id) DO UPDATE SET model_tag = excluded.model_tag, dims = excluded.dims, vec = excluded.vec`,
		e.EntryID, make([]byte, 768)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReembedPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, e.EntryID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("S1 content kept a vector row after re-embed: %d", n)
	}
}

// While the embedding endpoint is down the sweep must leave the vectors it
// produced alone. Rewriting them with fallback vectors destroys the semantic
// index for as long as the endpoint stays down.
func TestReembedPendingLeavesVectorsAloneWhileEndpointIsDown(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	emb, err := NewLocalHTTPEmbedder("http://127.0.0.1:1/api/embeddings", "nomic-embed-text")
	if err != nil {
		t.Fatalf("NewLocalHTTPEmbedder: %v", err)
	}
	st.WithEmbedder(emb)

	e, err := st.UpsertEntry(ctx, Entry{
		Subject: "world", AttrKey: "world.deploy", Content: "deploy the release", Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The vector the endpoint produced while it was up.
	if _, err := db.ExecContext(ctx,
		`UPDATE memory_vectors SET model_tag = 'local-http:nomic-embed-text', dims = 768, vec = ? WHERE doc_id = ?`,
		make([]byte, 768), e.EntryID); err != nil {
		t.Fatal(err)
	}

	n, err := st.ReembedPending(ctx, 10)
	if err != nil {
		t.Fatalf("ReembedPending: %v", err)
	}
	if n != 0 {
		t.Fatalf("re-embedded %d rows while the endpoint is down, want 0", n)
	}
	if err := st.QueueReembed(ctx, e.EntryID, "local-http:nomic-embed-text", 768); err != nil {
		t.Fatalf("QueueReembed: %v", err)
	}
	var tag string
	var dims int
	if err := db.QueryRowContext(ctx, `SELECT model_tag, dims FROM memory_vectors WHERE doc_id = ?`, e.EntryID).Scan(&tag, &dims); err != nil {
		t.Fatalf("read vector row: %v", err)
	}
	if tag != "local-http:nomic-embed-text" || dims != 768 {
		t.Fatalf("row after the sweep = %s/%d, want the endpoint vector untouched", tag, dims)
	}
}

func TestReembedPendingBackfillsDeletedVectorsAndSkipsPrivateAndS1(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	pub, err := st.UpsertEntry(ctx, Entry{
		Subject: "world", AttrKey: "world.stack", Content: "Backend uses Go and SQLite",
		Triggers: []string{"golang", "sqlite"}, Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	priv, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", AttrKey: "user.private", Content: "Private family preference",
		Visibility: VisibilityPrivate, Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	s1, err := st.UpsertEntry(ctx, Entry{
		Subject: "user", AttrKey: "personal.email", Content: "Reach me at bob@example.com",
		Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an edit deleting the vector rows.
	if _, err := db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, pub.EntryID, triggerVectorDocID(pub.EntryID)); err != nil {
		t.Fatal(err)
	}

	n, err := st.ReembedPending(ctx, 10)
	if err != nil {
		t.Fatalf("ReembedPending: %v", err)
	}
	if n != 2 {
		t.Fatalf("expected 2 backfilled vectors (entry + trigger), got %d", n)
	}
	for _, docID := range []string{pub.EntryID, triggerVectorDocID(pub.EntryID)} {
		var cnt int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, docID).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("expected vector for %s, got count=%d err=%v", docID, cnt, err)
		}
	}
	for _, docID := range []string{priv.EntryID, s1.EntryID} {
		var cnt int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, docID).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("expected no vector for %s, got count=%d err=%v", docID, cnt, err)
		}
	}
}

func TestReembedPendingBlankTriggersAndPaginatesPastUnembeddable(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	// Older valid entry missing its vector.
	older, err := st.UpsertEntry(ctx, Entry{
		Subject: "world", AttrKey: "world.older", Content: "older valid architecture note",
		Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, older.EntryID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE memory_entries SET updated_at = 100 WHERE entry_id = ?`, older.EntryID); err != nil {
		t.Fatal(err)
	}

	// Blank-trigger entry must return ("", false) from docTextForEmbedding.
	blankTrig, err := st.UpsertEntry(ctx, Entry{
		Subject: "world", AttrKey: "world.blank_trig", Content: "has blank trigger list",
		Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE memory_entries SET triggers = '["", "   "]', updated_at = 200 WHERE entry_id = ?`, blankTrig.EntryID); err != nil {
		t.Fatal(err)
	}
	if text, ok := st.docTextForEmbedding(ctx, triggerVectorDocID(blankTrig.EntryID)); ok || text != "" {
		t.Fatalf("expected blank trigger docTextForEmbedding to return ('', false), got (%q, %v)", text, ok)
	}

	// Seed 105 newer unembeddable entries (S1 in attr_key, S1 in triggers) to
	// exceed the 100-row page size and verify pagination still reaches older.
	for i := 0; i < 105; i++ {
		e, err := st.UpsertEntry(ctx, Entry{
			Subject: "user", AttrKey: "user.s1." + strconv.Itoa(i),
			Content: "clean body text", Status: EntryStatusActive,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE memory_entries SET updated_at = ?, attr_key = ? WHERE entry_id = ?`,
			300+i, "alice."+strconv.Itoa(i)+"@example.com", e.EntryID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, e.EntryID); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := st.ReembedPending(ctx, 10); err != nil {
		t.Fatalf("ReembedPending: %v", err)
	}
	var cnt int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id = ?`, older.EntryID).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("older valid entry was starved by unembeddable newer rows: count=%d err=%v", cnt, err)
	}
}

type flakyDegradingEmbedder struct {
	calls    int
	failFrom int
	degraded bool
}

func (e *flakyDegradingEmbedder) EmbedInt8(_ context.Context, _ string) ([]byte, error) {
	e.calls++
	if e.calls >= e.failFrom {
		e.degraded = true
		return []byte{1, 2, 3, 4}, nil
	}
	e.degraded = false
	return []byte{9, 8, 7, 6, 5, 4, 3, 2}, nil
}

func (e *flakyDegradingEmbedder) ModelTag() string {
	if e.degraded {
		return "local-ngram-int8-v1-4"
	}
	return "local-http:test-8"
}

func (e *flakyDegradingEmbedder) Degraded() bool { return e.degraded }

func TestReembedPendingStopsOnMidSweepDegradationAndPurgesPrivateDocs(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	// Seed a private fact, private episode, and private event with stale vectors.
	f, err := st.UpsertFact(ctx, LongTermFact{
		Scope: "user", AttrKey: "k.priv", Content: "private fact text", Visibility: VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	ep, err := st.RecordEpisode(ctx, Episode{
		Summary: "private episode summary", Visibility: VisibilityPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES (?, 'old', 4, ?, 0), (?, 'old', 4, ?, 0)`,
		f.FactID, []byte{1, 2, 3, 4}, ep.EpisodeID, []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	// Seed a public entry with an old good endpoint vector.
	pub, err := st.UpsertEntry(ctx, Entry{
		Subject: "world", AttrKey: "w.pub", Content: "public architecture note", Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES (?, 'old-good', 8, ?, 0)
		ON CONFLICT(doc_id) DO UPDATE SET model_tag='old-good', dims=8, vec=excluded.vec`,
		pub.EntryID, []byte{7, 7, 7, 7, 7, 7, 7, 7}); err != nil {
		t.Fatal(err)
	}

	// Probe call (#1) succeeds, then call #2 degrades mid-sweep.
	emb := &flakyDegradingEmbedder{failFrom: 2}
	st.WithEmbedder(emb)
	if _, err := st.ReembedPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	var privCount int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_vectors WHERE doc_id IN (?, ?)`, f.FactID, ep.EpisodeID).Scan(&privCount)
	if privCount != 0 {
		t.Fatalf("expected private fact/episode vectors purged, remaining=%d", privCount)
	}
	var pubTag string
	if err := db.QueryRowContext(ctx, `SELECT model_tag FROM memory_vectors WHERE doc_id = ?`, pub.EntryID).Scan(&pubTag); err != nil {
		t.Fatal(err)
	}
	if pubTag != "old-good" {
		t.Fatalf("mid-sweep degradation overwrote good vector: tag=%q, want old-good", pubTag)
	}
}
