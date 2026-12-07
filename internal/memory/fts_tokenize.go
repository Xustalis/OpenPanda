// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// PreTokenizeFTS converts text into space-separated tokens suitable for SQLite
// FTS5 with its default unicode61 tokenizer. Contiguous Han runs are split into
// adjacent character bigrams (matching retrievalTokens in retrieve.go), while
// Latin/numeric runs are lowercased. Ordering is deterministic so tests and
// index builds are reproducible.
func PreTokenizeFTS(s string) string {
	var tokens []string
	var latin strings.Builder
	var han []rune
	flushLatin := func() {
		if latin.Len() > 0 {
			tokens = append(tokens, strings.ToLower(latin.String()))
			latin.Reset()
		}
	}
	flushHan := func() {
		if len(han) == 1 {
			tokens = append(tokens, string(han[0]))
		} else if len(han) > 1 {
			for i := 1; i < len(han); i++ {
				tokens = append(tokens, string(han[i-1:i+1]))
			}
		}
		han = han[:0]
	}
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			flushLatin()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			latin.WriteRune(r)
		default:
			flushHan()
			flushLatin()
		}
	}
	flushHan()
	flushLatin()
	return strings.Join(tokens, " ")
}

// BuildFTSQuery builds an FTS5 MATCH expression from a user query using the
// same Han-bigram pre-tokenization as PreTokenizeFTS. Tokens are deduplicated
// and joined with OR so multi-term recall works smoothly while BM25 ranks
// higher overlap first.
func BuildFTSQuery(query string) string {
	pre := PreTokenizeFTS(query)
	if pre == "" {
		return ""
	}
	seen := make(map[string]struct{})
	var uniq []string
	for _, tok := range strings.Fields(pre) {
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		// Quote each token so FTS5 operators (AND/OR/NOT/NEAR) or hyphens
		// cannot trigger syntax errors.
		uniq = append(uniq, `"`+strings.ReplaceAll(tok, `"`, `""`)+`"`)
	}
	sort.Strings(uniq)
	return strings.Join(uniq, " OR ")
}

// QuantizeInt8 converts a float32 embedding into a symmetric int8 scalar-quantized
// byte slice (values in [-127, 127]) plus its positive scale factor.
// A 1536-dim vector occupies 1,536 bytes as a SQLite BLOB.
func QuantizeInt8(vec []float32) ([]byte, float32) {
	if len(vec) == 0 {
		return nil, 1
	}
	var maxAbs float32
	for _, v := range vec {
		if a := float32(math.Abs(float64(v))); a > maxAbs {
			maxAbs = a
		}
	}
	if maxAbs == 0 {
		return make([]byte, len(vec)), 1
	}
	scale := maxAbs / 127.0
	invScale := 127.0 / maxAbs
	out := make([]byte, len(vec))
	for i, v := range vec {
		q := math.Round(float64(v * invScale))
		if q > 127 {
			q = 127
		} else if q < -127 {
			q = -127
		}
		out[i] = byte(int8(q))
	}
	return out, scale
}

// CosineInt8 computes the cosine similarity between two int8-quantized vectors
// stored as byte slices (reinterpreted as signed int8). Because scale factors
// cancel out in cosine similarity, only the raw byte slices are needed.
func CosineInt8(a, b []byte) float64 {
	n := len(a)
	if n == 0 || n != len(b) {
		return 0
	}
	var dot, normA, normB int64
	for i := 0; i < n; i++ {
		va := int64(int8(a[i]))
		vb := int64(int8(b[i]))
		dot += va * vb
		normA += va * va
		normB += vb * vb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return float64(dot) / (math.Sqrt(float64(normA)) * math.Sqrt(float64(normB)))
}
