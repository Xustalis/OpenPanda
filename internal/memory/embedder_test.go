// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// TestFallbackEmbedderHasNoConceptClusters pins the "no keyword tables" rule:
// the zero-dependency fallback is a pure n-gram projection. Cross-lingual and
// synonym recall is the job of a real embedding endpoint, not of a hand-written
// cue list.
func TestFallbackEmbedderHasNoConceptClusters(t *testing.T) {
	src, err := os.ReadFile("embedder.go")
	if err != nil {
		t.Fatalf("read embedder.go: %v", err)
	}
	if strings.Contains(string(src), "semanticConceptClusters") {
		t.Error("embedder.go still carries a hand-written concept cluster table")
	}
	if got := NewLocalSemanticEmbedder().ModelTag(); got != "local-ngram-int8-v1-256" {
		t.Errorf("fallback model tag = %q, want local-ngram-int8-v1-256", got)
	}
}

// TestFallbackEmbedderRecallsMorphologicalVariants keeps the one property the
// fallback does have: character n-grams recall a near-miss spelling that FTS5
// cannot match.
func TestFallbackEmbedderRecallsMorphologicalVariants(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	lt := NewLongTermStore(db)

	if _, err := lt.RecordEpisode(ctx, Episode{
		Granularity: "capture",
		Summary:     "competition deadline submission",
	}); err != nil {
		t.Fatalf("RecordEpisode: %v", err)
	}

	hits, err := lt.Search(ctx, SearchOptions{Query: "competiton deadline", TopK: 5})
	if err != nil || len(hits) == 0 {
		t.Fatalf("expected a fuzzy lexical hit for a misspelled query, got %v err=%v", hits, err)
	}
	if !strings.Contains(hits[0].Content, "competition") {
		t.Fatalf("top hit = %+v", hits[0])
	}
}

func TestLocalHTTPEmbedderRejectsRemoteAndAllowsLoopback(t *testing.T) {
	if _, err := NewLocalHTTPEmbedder("https://api.openai.com/v1/embeddings", "text-embedding-3-small"); err == nil {
		t.Fatal("expected a non-loopback embedding endpoint to be rejected")
	}
	if _, err := NewLocalHTTPEmbedder("http://127.0.0.1:11434/api/embeddings", "nomic-embed-text"); err != nil {
		t.Fatalf("expected a loopback ollama endpoint to be allowed: %v", err)
	}
}

// TestHTTPEmbedderFallbackUsesOwnModelTag pins the anti-impersonation rule: a
// vector produced by the fallback must never be labelled as the endpoint
// model, or a later search compares it against real embeddings.
func TestHTTPEmbedderFallbackUsesOwnModelTag(t *testing.T) {
	// Port 1 on loopback refuses connections, so the endpoint path fails.
	emb, err := NewLocalHTTPEmbedder("http://127.0.0.1:1/api/embeddings", "nomic-embed-text")
	if err != nil {
		t.Fatalf("NewLocalHTTPEmbedder: %v", err)
	}
	if got := emb.ModelTag(); got != "local-http:nomic-embed-text" {
		t.Errorf("model tag before any call = %q", got)
	}
	vec, err := emb.EmbedInt8(context.Background(), "hello world")
	if err != nil {
		t.Fatalf("EmbedInt8: %v", err)
	}
	if len(vec) != localEmbedDims {
		t.Fatalf("fallback vector dims = %d, want %d", len(vec), localEmbedDims)
	}
	if got := emb.ModelTag(); got == "local-http:nomic-embed-text" {
		t.Errorf("after a fallback the tag must not claim the endpoint model: %q", got)
	}
	if got := emb.ModelTag(); got != "local-ngram-int8-v1-256" {
		t.Errorf("fallback tag = %q", got)
	}
}
