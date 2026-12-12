// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Trigger injection (memory-and-autonomy-redesign.md, "两车道"): a curated entry can carry short phrases
// describing when it is relevant. Each inbound message runs a cheap lexical and
// vector prefilter against them; only strong matches are injected, at most
// three per turn, and only from the curated tier.
const (
	triggerMinScore   = 0.65
	triggerMaxPerTurn = 3
)

// triggerVectorDocID is the memory_vectors doc id under which an entry's
// trigger phrases are embedded.
func triggerVectorDocID(entryID string) string { return "trig:" + entryID }

// MatchTriggers returns the curated entries whose trigger phrases strongly
// match the message. The score is the larger of the lexical share of matched
// trigger words and the cosine between the message vector and the entry's
// trigger vector.
func (s *LongTermStore) MatchTriggers(ctx context.Context, message string, queryVec []byte, now time.Time) ([]Entry, error) {
	entries, err := s.ListEntries(ctx, EntryFilter{Status: EntryStatusActive, Limit: 500})
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 || strings.TrimSpace(message) == "" {
		return nil, nil
	}
	lower := strings.ToLower(message)
	words := latinWordSet(lower)

	type scored struct {
		entry Entry
		score float64
	}
	var hits []scored
	for _, e := range entries {
		if len(e.Triggers) == 0 {
			continue
		}
		score := math.Max(triggerLexicalScore(e.Triggers, lower, words), s.triggerVectorScore(ctx, e.EntryID, queryVec))
		if score >= triggerMinScore {
			hits = append(hits, scored{entry: e, score: score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].entry.Importance > hits[j].entry.Importance
	})
	if len(hits) > triggerMaxPerTurn {
		hits = hits[:triggerMaxPerTurn]
	}
	out := make([]Entry, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.entry)
	}
	return out, nil
}

// triggerLexicalScore is the share of an entry's trigger words present in the
// message. A word containing CJK matches anywhere, because Chinese does not
// separate words with spaces; a Latin word must match a whole message word, so
// "gateway" does not fire on "gateways". Single-character words are ignored.
func triggerLexicalScore(triggers []string, lower string, words map[string]bool) float64 {
	total, matched := 0, 0
	for _, raw := range triggers {
		for _, w := range strings.Fields(strings.ToLower(strings.TrimSpace(raw))) {
			if len([]rune(w)) < 2 {
				continue
			}
			total++
			if containsHan(w) {
				if strings.Contains(lower, w) {
					matched++
				}
				continue
			}
			if words[w] {
				matched++
			}
		}
	}
	if total == 0 {
		return 0
	}
	return float64(matched) / float64(total)
}

func (s *LongTermStore) triggerVectorScore(ctx context.Context, entryID string, queryVec []byte) float64 {
	if len(queryVec) == 0 {
		return 0
	}
	var tag string
	var dims int
	var blob []byte
	if err := s.db.QueryRowContext(ctx,
		`SELECT model_tag, dims, vec FROM memory_vectors WHERE doc_id = ?`, triggerVectorDocID(entryID)).
		Scan(&tag, &dims, &blob); err != nil {
		return 0
	}
	if dims != len(queryVec) || len(blob) != len(queryVec) {
		return 0
	}
	if s.embedder != nil && tag != s.embedder.ModelTag() {
		return 0
	}
	return CosineInt8(queryVec, blob)
}

func latinWordSet(lower string) map[string]bool {
	out := map[string]bool{}
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out[cur.String()] = true
			cur.Reset()
		}
	}
	for _, r := range lower {
		switch {
		case unicode.Is(unicode.Han, r):
			flush()
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			cur.WriteRune(r)
		default:
			flush()
		}
	}
	flush()
	return out
}

func containsHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
