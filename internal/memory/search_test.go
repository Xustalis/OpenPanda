// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// conceptEmbedder projects text onto a handful of concept dimensions so
// synonyms share a direction while unrelated text stays orthogonal. It makes
// vector behaviour deterministic without a real embedding model.
type conceptEmbedder struct {
	dims     int
	concepts map[string]int
}

func newConceptEmbedder() *conceptEmbedder {
	return &conceptEmbedder{
		dims: 8,
		concepts: map[string]int{
			"gateway": 0, "host": 0, "machine": 0, "openpanda": 0,
			"deadline": 1, "due": 1,
			"coffee": 2,
			"deploy": 3, "release": 3,
			"sleep": 4, "early": 4,
		},
	}
}

func (e *conceptEmbedder) ModelTag() string { return "concept-test-embedder" }

func (e *conceptEmbedder) EmbedInt8(_ context.Context, text string) ([]byte, error) {
	acc := make([]float64, e.dims)
	for _, tok := range strings.Fields(strings.ToLower(text)) {
		tok = strings.Trim(tok, ".,:;\"'{}[]()")
		if d, ok := e.concepts[tok]; ok {
			acc[d] += 1
		}
	}
	return QuantizeFloat64ToInt8(acc), nil
}

func newSearchStore(t *testing.T) *LongTermStore {
	t.Helper()
	st := NewLongTermStore(testdb.Open(t))
	st.WithEmbedder(newConceptEmbedder())
	return st
}

func mustEntry(t *testing.T, st *LongTermStore, subject, key, content string) Entry {
	t.Helper()
	e, err := st.UpsertEntry(context.Background(), Entry{
		Subject: subject, AttrKey: key, Content: content, Status: EntryStatusActive,
	})
	if err != nil {
		t.Fatalf("upsert entry %s: %v", key, err)
	}
	return e
}

func hitByID(hits []SearchHit, id string) (SearchHit, bool) {
	for _, h := range hits {
		if h.DocID == id {
			return h, true
		}
	}
	return SearchHit{}, false
}

func TestSearchMergesKeywordAndVector(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	vecOnly := mustEntry(t, st, "world", "world.box", "the machine running openpanda")
	kwOnly := mustEntry(t, st, "world", "world.note", "xyzzy configuration note")

	hits, err := st.Search(ctx, SearchOptions{Query: "gateway xyzzy", TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	a, okA := hitByID(hits, vecOnly.EntryID)
	b, okB := hitByID(hits, kwOnly.EntryID)
	if !okA || !okB {
		t.Fatalf("both the vector-only and the keyword-only document must rank: %+v", hits)
	}
	if a.Sem < 0.9 {
		t.Errorf("vector-only semantic score = %v, want >= 0.9", a.Sem)
	}
	if a.KW != 0 {
		t.Errorf("vector-only keyword score = %v, want 0", a.KW)
	}
	if b.Sem != 0 {
		t.Errorf("keyword-only semantic score = %v, want 0", b.Sem)
	}
	if b.KW <= 0 || b.KW >= 1 {
		t.Errorf("the keyword match must carry an absolute normalized score in (0,1), got %v", b.KW)
	}
	if want := semanticWeight*a.Sem + keywordWeight*a.KW; absDiff(a.Rel, want) > 1e-9 {
		t.Errorf("vector-only Rel = %v, want %v", a.Rel, want)
	}
	if want := semanticWeight*b.Sem + keywordWeight*b.KW; absDiff(b.Rel, want) > 1e-9 {
		t.Errorf("keyword-only Rel = %v, want %v", b.Rel, want)
	}
	if a.Score <= b.Score {
		t.Errorf("the semantic hit must outrank the keyword-only hit: %v vs %v", a.Score, b.Score)
	}
}

func absDiff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

func TestSearchAppliesTieredDecay(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	entry := mustEntry(t, st, "world", "world.deploy", "deploy the release")
	old := now.Add(-180 * 24 * time.Hour)
	st.now = func() time.Time { return old }
	ev, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionInteractive,
		Payload: map[string]any{"text": "deploy the release"},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.now = func() time.Time { return now }

	hits, err := st.Search(ctx, SearchOptions{Query: "deploy release", TopK: 5, Now: now})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) < 2 || hits[0].DocID != entry.EntryID {
		t.Fatalf("the evergreen entry must rank first: %+v", hits)
	}
	evHit, ok := hitByID(hits, ev.EventID)
	if !ok {
		t.Fatalf("the 180-day-old event must still be eligible: %+v", hits)
	}
	if evHit.Kind != "event" {
		t.Errorf("event hit kind = %q", evHit.Kind)
	}
	if absDiff(evHit.AgeDays, 180) > 1 {
		t.Errorf("event age = %v days, want 180", evHit.AgeDays)
	}
	if absDiff(evHit.Score, evHit.Rel*0.5) > 0.02 {
		t.Errorf("event score = %v, want about half of rel %v (180-day half-life)", evHit.Score, evHit.Rel)
	}

	// A two-year-old event is still findable: decay changes ordering, not eligibility.
	ancient := now.Add(-730 * 24 * time.Hour)
	st.now = func() time.Time { return ancient }
	ev2, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionInteractive,
		Payload: map[string]any{"text": "coffee beans arrived"},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.now = func() time.Time { return now }
	old2, err := st.Search(ctx, SearchOptions{Query: "coffee", TopK: 5, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := hitByID(old2, ev2.EventID); !ok {
		t.Fatalf("a two-year-old event must remain eligible: %+v", old2)
	}
}

func TestSearchMMRDiversifies(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	for _, key := range []string{"world.a", "world.b", "world.c"} {
		mustEntry(t, st, "world", key, "deploy the release now")
	}
	odd := mustEntry(t, st, "world", "world.sleep", "sleep early")

	hits, err := st.Search(ctx, SearchOptions{Query: "deploy release sleep early now", TopK: 3})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 3 {
		t.Fatalf("hits = %d, want 3", len(hits))
	}
	if _, ok := hitByID(hits, odd.EntryID); !ok {
		t.Fatalf("MMR must surface the different-topic entry in the top 3: %+v", hits)
	}
}

func TestSearchFiltersByModelTag(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	mine := mustEntry(t, st, "world", "world.mine", "deploy the release")
	foreign := mustEntry(t, st, "world", "world.foreign", "deploy the release")
	wrongDims := mustEntry(t, st, "world", "world.dims", "deploy the release")

	// Replace the foreign document's vector with one under another model tag.
	if _, err := st.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, foreign.EntryID); err != nil {
		t.Fatal(err)
	}
	vec, _ := st.embedder.EmbedInt8(ctx, "deploy the release")
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, 'other-model', ?, ?, 0)`,
		foreign.EntryID, len(vec), vec); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, wrongDims.EntryID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx,
		`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, 4, ?, 0)`,
		wrongDims.EntryID, st.embedder.ModelTag(), vec[:4]); err != nil {
		t.Fatal(err)
	}

	hits, err := st.Search(ctx, SearchOptions{Query: "deploy release", TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	m, ok := hitByID(hits, mine.EntryID)
	if !ok || m.Sem < 0.9 {
		t.Fatalf("the document indexed under the current model must score semantically: %+v", m)
	}
	if f, ok := hitByID(hits, foreign.EntryID); !ok || f.Sem != 0 {
		t.Errorf("a vector under another model tag must be ignored: %+v", f)
	}
	if d, ok := hitByID(hits, wrongDims.EntryID); !ok || d.Sem != 0 {
		t.Errorf("a vector of another dimension must be ignored: %+v", d)
	}
}

func TestSearchTwoStageCandidateCap(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	for i := 0; i < 1000; i++ {
		mustEntry(t, st, "world", "world.n"+itoa(i), "alpha "+itoa(i))
	}

	st.ResetVectorCompares()
	if _, err := st.Search(ctx, SearchOptions{Query: "alpha", TopK: 5}); err != nil {
		t.Fatal(err)
	}
	if n := st.VectorCompares(); n > ftsCandidateLimit {
		t.Errorf("vector comparisons = %d, want at most %d (two-stage recall)", n, ftsCandidateLimit)
	}

	st.ResetVectorCompares()
	if _, err := st.Search(ctx, SearchOptions{Query: "zzzznomatch", TopK: 5}); err != nil {
		t.Fatal(err)
	}
	if n := st.VectorCompares(); n != 1000 {
		t.Errorf("with no lexical candidate the full scan must run: %d comparisons, want 1000", n)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestSearchBumpsRecallCount(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return now }
	e := mustEntry(t, st, "self", "self.work.ci", "deploy the release")

	if _, err := st.Search(ctx, SearchOptions{Query: "deploy release", TopK: 5, Now: now}); err != nil {
		t.Fatal(err)
	}
	if got := entryRecallCount(t, st, e.EntryID); got != 1 {
		t.Fatalf("recall_count = %d, want 1", got)
	}
	if _, err := st.Search(ctx, SearchOptions{Query: "deploy release", TopK: 5, Now: now.Add(30 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if got := entryRecallCount(t, st, e.EntryID); got != 1 {
		t.Fatalf("recall_count = %d after a hit within 60s, want 1", got)
	}
	if _, err := st.Search(ctx, SearchOptions{Query: "deploy release", TopK: 5, Now: now.Add(61 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if got := entryRecallCount(t, st, e.EntryID); got != 2 {
		t.Fatalf("recall_count = %d after a hit past the throttle, want 2", got)
	}
}

func entryRecallCount(t *testing.T, st *LongTermStore, id string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRow(`SELECT recall_count FROM memory_entries WHERE entry_id = ?`, id).Scan(&n); err != nil {
		t.Fatalf("read recall_count: %v", err)
	}
	return n
}

func TestSearchFiltersByKindAndSubject(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	self := mustEntry(t, st, "self", "self.work.ci", "deploy the release")
	user := mustEntry(t, st, "user", "user.style.x", "deploy the release")

	hits, err := st.Search(ctx, SearchOptions{Query: "deploy release", TopK: 5, Subjects: []string{"self"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].DocID != self.EntryID {
		t.Fatalf("subject filter failed: %+v", hits)
	}
	if _, ok := hitByID(hits, user.EntryID); ok {
		t.Error("a user-subject entry leaked into a self-only search")
	}

	hits, err = st.Search(ctx, SearchOptions{Query: "deploy release", TopK: 5, Kinds: []string{"event"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("kind filter returned entries for an event-only search: %+v", hits)
	}
}

// A document with no vector of the query's model and dimension has an unknown
// semantic score, not a zero one. It is scored on its lexical match alone, so
// a search still answers while the embedding endpoint is down.
func TestSearchScoresLexicallyWhenVectorsAreNotComparable(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	best := mustEntry(t, st, "world", "world.best", "alpha beta gamma delta")
	mid := mustEntry(t, st, "world", "world.mid", "alpha beta gamma")
	weak := mustEntry(t, st, "world", "world.weak", "alpha")

	// The endpoint went away: the query vector now comes from the fallback
	// embedder, whose tag and dimension match none of the stored vectors.
	st.WithEmbedder(NewLocalSemanticEmbedder())
	hits, err := st.Search(ctx, SearchOptions{Query: "alpha", TopK: 5})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	for _, e := range []Entry{best, mid, weak} {
		h, ok := hitByID(hits, e.EntryID)
		if !ok {
			t.Fatalf("entry %q dropped although it matches lexically: %+v", e.AttrKey, hits)
		}
		if absDiff(h.Rel, h.KW) > 1e-9 {
			t.Errorf("entry %q: Rel = %v, want the lexical score alone %v", e.AttrKey, h.Rel, h.KW)
		}
	}
	top := 0.0
	for _, h := range hits {
		if h.KW > top {
			top = h.KW
		}
	}
	if top <= 0 || top > 1 {
		t.Errorf("the strongest lexical match normalizes to %v, want a value in (0,1]: %+v", top, hits)
	}
}

// The rerank pass reads the vectors of the lexical candidates, not the whole
// table: the statement carries the candidate ids and the query vector's model
// and dimension.
func TestVectorRowsSQLBoundsTheRerankRead(t *testing.T) {
	rerank, args := vectorRowsSQL(false, []string{"doc-a", "doc-b"}, 8, "model-x")
	if !strings.Contains(rerank, "doc_id IN (?,?)") {
		t.Fatalf("rerank statement has no candidate bound: %s", rerank)
	}
	if !strings.Contains(rerank, "dims = ?") || !strings.Contains(rerank, "model_tag = ?") {
		t.Fatalf("rerank statement does not filter by model and dimension: %s", rerank)
	}
	if len(args) != 5 {
		t.Fatalf("rerank args = %d, want dimension, tag twice and two ids: %v", len(args), args)
	}
	if got := args[len(args)-2:]; got[0] != "doc-a" || got[1] != "doc-b" {
		t.Fatalf("rerank ids = %v", got)
	}

	full, fullArgs := vectorRowsSQL(true, nil, 8, "model-x")
	if strings.Contains(full, "doc_id IN") {
		t.Fatalf("the full scan must not carry a candidate list: %s", full)
	}
	if len(fullArgs) != 3 {
		t.Fatalf("full-scan args = %d, want dimension and tag twice: %v", len(fullArgs), fullArgs)
	}
}

// An unflushed local event is scored by the share of query tokens it carries,
// on a scale of its own. Mixing that count into the BM25 normalization would
// push every indexed document under the threshold.
func TestSearchOutboxCandidateDoesNotRescaleIndexedScores(t *testing.T) {
	st, _ := replicaStore(t)
	ctx := context.Background()
	indexed := mustEntry(t, st, "world", "world.indexed", "alpha beta")
	if err := st.EnqueueOutboxEvent(ctx, "ev-pending", EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionInteractive,
		Payload: map[string]any{"text": "alpha beta gamma delta epsilon"},
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	hits, err := st.Search(ctx, SearchOptions{Query: "alpha beta gamma delta epsilon", TopK: 5, IncludeOutbox: true})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	h, ok := hitByID(hits, indexed.EntryID)
	if !ok {
		t.Fatalf("the indexed match was dropped by an unflushed event's token count: %+v", hits)
	}
	if h.KW <= 0 || h.KW >= 1 {
		t.Fatalf("the indexed lexical match normalizes to %v, want a value in (0,1)", h.KW)
	}
	if _, ok := hitByID(hits, "ev-pending"); !ok {
		t.Fatalf("the unflushed event itself is missing: %+v", hits)
	}
}

// Events carry importance: the user's own words and the work the user acted on
// outrank a passive observation of the same age, so decay does not bury them
// first.
func TestSearchEventsCarryProvenanceImportance(t *testing.T) {
	st := newSearchStore(t)
	ctx := context.Background()
	now := time.Now()
	st.now = func() time.Time { return now.Add(-365 * 24 * time.Hour) }
	owner, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "conversation.turn", Scope: "user", Subject: "user",
		Origin: OriginOwner, Session: SessionInteractive,
		Payload: map[string]any{"prompt": "gateway host deadline"},
	})
	if err != nil {
		t.Fatal(err)
	}
	acted, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "work.card_outcome", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionBackground,
		Payload: map[string]any{"text": "gateway host deadline", "user_acted": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "work.observation", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionInteractive,
		Payload: map[string]any{"text": "gateway host deadline"},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.now = time.Now

	hits, err := st.Search(ctx, SearchOptions{Query: "gateway host deadline", TopK: 5, Now: now})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	multiplier := func(id string) float64 {
		h, ok := hitByID(hits, id)
		if !ok {
			t.Fatalf("event %s missing from hits: %+v", id, hits)
		}
		if h.Rel <= 0 {
			t.Fatalf("event %s has no relevance: %+v", id, h)
		}
		return h.Score / h.Rel
	}
	decay := multiplier(agent.EventID)
	if want := decay * 8 / 5; absDiff(multiplier(owner.EventID), want) > 1e-9 {
		t.Errorf("owner event multiplier = %v, want %v", multiplier(owner.EventID), want)
	}
	if want := decay * 7 / 5; absDiff(multiplier(acted.EventID), want) > 1e-9 {
		t.Errorf("acted-on event multiplier = %v, want %v", multiplier(acted.EventID), want)
	}
}
