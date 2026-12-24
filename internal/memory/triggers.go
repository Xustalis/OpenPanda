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
	return s.matchTriggers(ctx, message, queryVec, now, nil)
}

// MatchTriggersForOwner matches curated triggers for a local owner turn,
// including local private entries.
func (s *LongTermStore) MatchTriggersForOwner(ctx context.Context, message string, queryVec []byte, now time.Time) ([]Entry, error) {
	return s.matchTriggers(ctx, message, queryVec, now, []Visibility{VisibilityPrivate, VisibilityPersonalCircle, VisibilityShared})
}

func (s *LongTermStore) matchTriggers(ctx context.Context, message string, queryVec []byte, now time.Time, vis []Visibility) ([]Entry, error) {
	entries, err := s.ListEntries(ctx, EntryFilter{Status: EntryStatusActive, Visibility: vis, Limit: 500})
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 || strings.TrimSpace(message) == "" {
		return nil, nil
	}
	lower := strings.ToLower(message)
	words := latinWordSet(lower)

	// Preload trigger vectors in one query instead of N+1 per-entry lookups.
	var triggerVecs map[string]triggerVecRow
	if len(queryVec) > 0 {
		triggerVecs = s.loadTriggerVectors(ctx, entries)
	}
	type scored struct {
		entry Entry
		score float64
	}
	var hits []scored
	for _, e := range entries {
		if len(e.Triggers) == 0 {
			continue
		}
		score := math.Max(triggerLexicalScore(e.Triggers, lower, words), s.scoreTriggerVector(triggerVecs[triggerVectorDocID(e.EntryID)], queryVec))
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

type triggerVecRow struct {
	tag  string
	dims int
	blob []byte
}

func (s *LongTermStore) loadTriggerVectors(ctx context.Context, entries []Entry) map[string]triggerVecRow {
	ids := make([]any, 0, len(entries))
	placeholders := make([]string, 0, len(entries))
	for _, e := range entries {
		if len(e.Triggers) == 0 {
			continue
		}
		ids = append(ids, triggerVectorDocID(e.EntryID))
		placeholders = append(placeholders, "?")
	}
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]triggerVecRow, len(ids))
	rows, err := s.db.QueryContext(ctx,
		`SELECT doc_id, model_tag, dims, vec FROM memory_vectors WHERE doc_id IN (`+strings.Join(placeholders, ",")+`)`,
		ids...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var docID, tag string
		var dims int
		var blob []byte
		if rows.Scan(&docID, &tag, &dims, &blob) == nil {
			out[docID] = triggerVecRow{tag: tag, dims: dims, blob: blob}
		}
	}
	return out
}

func (s *LongTermStore) scoreTriggerVector(vr triggerVecRow, queryVec []byte) float64 {
	if len(queryVec) == 0 || vr.dims != len(queryVec) || len(vr.blob) != len(queryVec) {
		return 0
	}
	if s.embedder != nil && vr.tag != s.embedder.ModelTag() {
		return 0
	}
	return CosineInt8(queryVec, vr.blob)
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
