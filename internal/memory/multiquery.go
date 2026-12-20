// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
)

// rrfK is the reciprocal-rank-fusion constant: a document found at rank r by
// one query contributes 1/(rrfK+r), so a document several angles agree on
// outranks one only a single angle found, without any angle's raw score
// having to be comparable to another's.
const rrfK = 60

const (
	expandDefaultAngles   = 5
	expandMaxAngleRunes   = 40
	expandMaxMessageRunes = 600
	// taintedMarker opens the fence around external content. A message that
	// carries it is derived from untrusted input, and its "angles" would be
	// an untrusted model's idea of what to retrieve.
	taintedMarker = "<untrusted_external_data"
	// multiQueryMaxPerAngle bounds how deep each angle is searched.
	multiQueryMaxPerAngle = 50
)

// SearchMulti runs one retrieval per query and merges the results by
// reciprocal rank. The queries share one vector — the first query's — so the
// per-turn embedding budget is unchanged; the merged list is cut to
// opts.TopK. An empty query list is the single-query search.
func (s *LongTermStore) SearchMulti(ctx context.Context, queries []string, opts SearchOptions) ([]SearchHit, error) {
	var cleaned []string
	for _, q := range queries {
		if t := strings.TrimSpace(q); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	if len(cleaned) == 0 {
		return s.Search(ctx, opts)
	}
	if opts.TopK <= 0 {
		opts.TopK = 5
	}
	queryVec := opts.QueryVec
	if len(queryVec) == 0 {
		if v, _, err := s.EmbedQuery(ctx, cleaned[0]); err == nil {
			queryVec = v
		}
	}
	// Each angle is searched deeper than the caller asked for: an angle's
	// own top few may be thin, and the fusion is what decides the order.
	perQuery := opts.TopK * len(cleaned)
	if perQuery > multiQueryMaxPerAngle {
		perQuery = multiQueryMaxPerAngle
	}

	// Embed distinct expanded angles in parallel (reusing opts.QueryVec for
	// angle 0) so each angle drives both lexical and semantic recall.
	type angleResult struct {
		hits []SearchHit
		err  error
	}
	results := make([]angleResult, len(cleaned))
	var wg sync.WaitGroup
	for idx, q := range cleaned {
		wg.Add(1)
		go func(i int, query string) {
			defer wg.Done()
			o := opts
			o.Query = query
			o.TopK = perQuery
			if i == 0 {
				o.QueryVec = queryVec
			} else {
				o.QueryVec = nil
				if v, _, verr := s.EmbedQuery(ctx, query); verr == nil && len(v) > 0 {
					o.QueryVec = v
				} else {
					o.QueryVec = queryVec
				}
			}
			res, rerr := s.Search(ctx, o)
			results[i] = angleResult{hits: res, err: rerr}
		}(idx, q)
	}
	wg.Wait()

	scores := make(map[string]float64)
	hits := make(map[string]SearchHit)
	var order []string
	for _, r := range results {
		if r.err != nil {
			return nil, r.err
		}
		for i, h := range r.hits {
			if _, seen := hits[h.DocID]; !seen {
				hits[h.DocID] = h
				order = append(order, h.DocID)
			}
			scores[h.DocID] += 1.0 / float64(rrfK+i+1)
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return scores[order[i]] > scores[order[j]] })
	if len(order) > opts.TopK {
		order = order[:opts.TopK]
	}
	out := make([]SearchHit, 0, len(order))
	for _, id := range order {
		h := hits[id]
		h.Score = scores[id]
		out = append(out, h)
	}
	return out, nil
}

// ExpandQuery turns one message into retrieval angles with a light model:
// the project, the people, the deadlines, the past decisions, the open
// questions, the related campaigns. It returns nil when there is nothing to
// expand with — no completer, a tainted message, or a reply that is not the
// requested array — and the caller keeps the single-query search.
func ExpandQuery(ctx context.Context, c PromptCompleter, message string, maxAngles int) ([]string, error) {
	if c == nil {
		return nil, nil
	}
	msg := strings.TrimSpace(message)
	if msg == "" || strings.Contains(msg, taintedMarker) {
		return nil, nil
	}
	if maxAngles <= 0 {
		maxAngles = expandDefaultAngles
	}
	const sys = `You turn one message into retrieval angles for a personal memory index. Return STRICT JSON only: an array of short strings, each one an angle to search from.
Rules:
- Each angle is a noun phrase of at most 40 characters, in the language of the message.
- Cover different facets: the project, the people involved, deadlines, past decisions, open questions, related campaigns.
- No duplicates, no sentences, no instructions.`
	raw, err := c.Complete(ctx, sys, truncateRunes(msg, expandMaxMessageRunes))
	if err != nil {
		return nil, err
	}
	return parseAngles(raw, maxAngles), nil
}

// parseAngles reads the strict array the expansion prompt asks for. Anything
// else — prose, an object, a list of numbers — yields no angles.
func parseAngles(raw string, maxAngles int) []string {
	var items []any
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &items) != nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			continue
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if r := []rune(s); len(r) > expandMaxAngleRunes {
			s = string(r[:expandMaxAngleRunes])
		}
		key := strings.ToLower(s)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s)
		if len(out) >= maxAngles {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
