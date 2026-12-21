// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type zeroVecEmbedder struct{}

func (zeroVecEmbedder) ModelTag() string { return "zero-test-v1" }
func (zeroVecEmbedder) EmbedInt8(context.Context, string) ([]byte, error) {
	return make([]byte, 8), nil
}

func TestFTSTokensDropStopwords(t *testing.T) {
	tokens := ftsQueryTokens("what did we decide about the database")
	joined := strings.Join(tokens, " ")
	for _, stop := range []string{`"what"`, `"did"`, `"we"`, `"the"`} {
		if strings.Contains(joined, stop) {
			t.Errorf("FTS query tokens kept stopword %s: %s", stop, joined)
		}
	}
	for _, want := range []string{`"decide"`, `"database"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("FTS query tokens dropped content word %s: %s", want, joined)
		}
	}
	zh := ftsQueryTokens("我们是不是要部署")
	if strings.Contains(strings.Join(zh, " "), `"我们"`) {
		t.Errorf("FTS query tokens kept Chinese function bigram: %v", zh)
	}
}

func TestKeywordNormalizationIsAbsolute(t *testing.T) {
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t)).WithEmbedder(zeroVecEmbedder{})
	id, err := st.UpsertEntry(ctx, Entry{Subject: "world", AttrKey: "k1", Content: "the quick brown fox jumps over the lazy dog", Status: EntryStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	seedSearchFillers(t, st, 20)
	hits, err := st.Search(ctx, SearchOptions{Query: "quick fox", TopK: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].DocID != id.EntryID {
		t.Fatalf("hits = %+v, want the matching entry", hits)
	}
	fullKW := hits[0].KW
	if fullKW <= 0 || fullKW > 1 {
		t.Fatalf("top keyword component = %v, want an absolute value in (0,1]", fullKW)
	}
	partial, err := st.Search(ctx, SearchOptions{Query: "quick fox quokka", TopK: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(partial) != 1 || partial[0].DocID != id.EntryID {
		t.Fatalf("partial hits = %+v, want the matching entry", partial)
	}
	if partial[0].KW <= 0 || partial[0].KW >= fullKW {
		t.Fatalf("partial coverage keyword score = %v, want inside (0, %v)", partial[0].KW, fullKW)
	}
}

func seedSearchFillers(t *testing.T, st *LongTermStore, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		content := "filler record " + strings.Repeat("x", i%7+1) + " zebra garden " + string(rune('a'+i%26))
		if _, err := st.UpsertEntry(context.Background(), Entry{Subject: "world", AttrKey: "filler." + string(rune('a'+i)), Content: content, Status: EntryStatusActive}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStopwordOnlyOverlapReturnsNothing(t *testing.T) {
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t)).WithEmbedder(zeroVecEmbedder{})
	if _, err := st.UpsertEntry(ctx, Entry{Subject: "world", AttrKey: "k1", Content: "the quick brown fox jumps over the lazy dog", Status: EntryStatusActive}); err != nil {
		t.Fatal(err)
	}
	seedSearchFillers(t, st, 20)
	hits, err := st.Search(ctx, SearchOptions{Query: "what is the weather like", TopK: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("stopword-only overlap injected %d hits: %+v", len(hits), hits)
	}
}

func TestFTSOrKeepsPartialMatches(t *testing.T) {
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t)).WithEmbedder(zeroVecEmbedder{})
	full, err := st.UpsertEntry(ctx, Entry{Subject: "world", AttrKey: "k1", Content: "alpha beta gamma", Status: EntryStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	partial, err := st.UpsertEntry(ctx, Entry{Subject: "world", AttrKey: "k2", Content: "alpha delta epsilon", Status: EntryStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	seedSearchFillers(t, st, 20)
	hits, err := st.Search(ctx, SearchOptions{Query: "alpha beta", TopK: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("hits = %+v, want both the all-token and partial matches", hits)
	}
	if hits[0].DocID != full.EntryID {
		t.Fatalf("top hit = %s, want the all-token match %s", hits[0].DocID, full.EntryID)
	}
	found := false
	for _, h := range hits {
		if h.DocID == partial.EntryID {
			found = true
		}
	}
	if !found {
		t.Fatalf("partial lexical match was dropped: %+v", hits)
	}
}

func TestDegradedEmbedderUsesLexicalDominantWeights(t *testing.T) {
	ctx := context.Background()
	st := NewLongTermStore(testdb.Open(t)).WithEmbedder(NewLocalSemanticEmbedder())
	if _, err := st.UpsertEntry(ctx, Entry{Subject: "world", AttrKey: "k1", Content: "The home server runs Debian on ARM64", Status: EntryStatusActive}); err != nil {
		t.Fatal(err)
	}
	hits, err := st.Search(ctx, SearchOptions{Query: "The home server runs Debain on ARM64", TopK: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %+v, want the typo-near-miss entry via the fallback embedder", hits)
	}
	h := hits[0]
	want := degradedSemanticWeight*h.Sem + degradedKeywordWeight*h.KW
	if math.Abs(h.Rel-want) > 1e-9 {
		t.Fatalf("degraded rel = %v, want %v (sem=%v kw=%v)", h.Rel, want, h.Sem, h.KW)
	}
	if h.Sem < 0.5 {
		t.Fatalf("typo semantic similarity = %v, want a strong n-gram match", h.Sem)
	}
}
