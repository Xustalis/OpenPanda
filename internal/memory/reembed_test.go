// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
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
