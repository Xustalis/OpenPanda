// SPDX-License-Identifier: AGPL-3.0-or-later

package eval

import (
	"context"
	"hash/fnv"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/memory"
)

// evalEmbedder is a deterministic stand-in for a real embedding model: every
// token is projected onto the dimension of the concept group that contains it,
// and a token in no group lands on a hashed dimension, so unrelated texts stay
// apart. It makes the ranking algorithm testable without an endpoint; it says
// nothing about semantic quality.
type evalEmbedder struct {
	tag    string
	dims   int
	groups [][]string
}

func (e evalEmbedder) ModelTag() string { return e.tag }

func (e evalEmbedder) EmbedInt8(_ context.Context, text string) ([]byte, error) {
	acc := make([]float64, e.dims)
	hashDims := e.dims - len(e.groups)
	for _, tok := range evalTokens(text) {
		placed := false
		for gi, group := range e.groups {
			for _, word := range group {
				if word == tok {
					acc[gi]++
					placed = true
					break
				}
			}
		}
		if placed || hashDims <= 0 {
			continue
		}
		h := fnv.New32a()
		_, _ = h.Write([]byte(tok))
		acc[len(e.groups)+int(h.Sum32()%uint32(hashDims))] += 0.5
	}
	return memory.QuantizeFloat64ToInt8(acc), nil
}

// evalTokens splits text the way the embedder's vocabulary is written: Latin
// words, and adjacent bigrams inside each run of Han characters.
func evalTokens(text string) []string {
	var out []string
	var han []rune
	flush := func() {
		switch len(han) {
		case 0:
		case 1:
			out = append(out, string(han))
		default:
			for i := 0; i+1 < len(han); i++ {
				out = append(out, string(han[i:i+2]))
			}
		}
		han = han[:0]
	}
	var latin strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= 0x4e00 && r <= 0x9fff:
			if latin.Len() > 0 {
				out = append(out, latin.String())
				latin.Reset()
			}
			han = append(han, r)
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			flush()
			latin.WriteRune(r)
		default:
			flush()
			if latin.Len() > 0 {
				out = append(out, latin.String())
				latin.Reset()
			}
		}
	}
	flush()
	if latin.Len() > 0 {
		out = append(out, latin.String())
	}
	return out
}
