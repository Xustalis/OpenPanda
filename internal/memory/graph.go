// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

// EdgeKind names why two curated entries are related.
type EdgeKind string

const (
	// EdgeSameKeyPrefix links entries of one subject whose keys share
	// everything up to the last dot: self.work.ci_fix and self.work.dep_bump.
	EdgeSameKeyPrefix EdgeKind = "same_key_prefix"
	// EdgeSharedSource links entries derived from the same event or card.
	EdgeSharedSource EdgeKind = "shared_source"
	// EdgeSameDay links entries of one subject observed on the same day.
	EdgeSameDay EdgeKind = "same_day"
)

// Edge is one relation between two curated entries, weighted by how strong
// the relation is.
type Edge struct {
	From   string
	To     string
	Kind   EdgeKind
	Weight float64
}

const (
	edgeWeightKeyPrefix    = 1.0
	edgeWeightSharedSource = 0.8
	edgeWeightSameDay      = 0.4
	relatedDefaultLimit    = 5
	relatedMaxSeeds        = 32
)

// RelatedEntries returns the entries one hop away from the seeds: what else
// was learned about the same kind of thing, from the same source, or on the
// same day. Seeds themselves and superseded entries never appear, a
// neighbour appears once whatever the number of edges to it, and the list is
// ordered by edge weight, strongest first. now is accepted so callers can
// pass the turn's clock; the edges are computed from observed dates, which
// the entries carry themselves.
func (s *LongTermStore) RelatedEntries(ctx context.Context, seeds []string, limit int, now time.Time) ([]Entry, error) {
	return s.RelatedEntriesWithOptions(ctx, seeds, limit, now, false)
}

// RelatedEntriesWithOptions is RelatedEntries with explicit control over
// whether local owner-private neighbours may be included (default false).
func (s *LongTermStore) RelatedEntriesWithOptions(ctx context.Context, seeds []string, limit int, now time.Time, includePrivate bool) ([]Entry, error) {
	if limit <= 0 {
		limit = relatedDefaultLimit
	}
	seedSet := make(map[string]bool, len(seeds))
	var seedEntries []Entry
	for _, id := range seeds {
		id = strings.TrimSpace(id)
		if id == "" || seedSet[id] {
			continue
		}
		seedSet[id] = true
		if len(seedEntries) >= relatedMaxSeeds {
			break
		}
		e, err := s.GetEntry(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if e.Status != EntryStatusActive || (!includePrivate && e.Visibility == VisibilityPrivate) {
			continue
		}
		seedEntries = append(seedEntries, e)
	}
	if len(seedEntries) == 0 {
		return nil, nil
	}

	edges, err := s.relatedEdges(ctx, seedEntries, includePrivate)
	if err != nil {
		return nil, err
	}
	best := make(map[string]float64, len(edges))
	var order []string
	for _, edge := range edges {
		if seedSet[edge.To] {
			continue
		}
		w, seen := best[edge.To]
		if !seen {
			order = append(order, edge.To)
			best[edge.To] = edge.Weight
			continue
		}
		if edge.Weight > w {
			best[edge.To] = edge.Weight
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		if best[order[i]] != best[order[j]] {
			return best[order[i]] > best[order[j]]
		}
		return order[i] < order[j]
	})
	if len(order) > limit {
		order = order[:limit]
	}

	out := make([]Entry, 0, len(order))
	for _, id := range order {
		e, err := s.GetEntry(ctx, id)
		if err != nil || e.Status != EntryStatusActive || (!includePrivate && e.Visibility == VisibilityPrivate) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// relatedEdges collects the one-hop edges out of the seeds. Each kind is one
// indexed lookup; the three overlap, and the caller merges them.
func (s *LongTermStore) relatedEdges(ctx context.Context, seeds []Entry, includePrivate bool) ([]Edge, error) {
	visClause := ` AND visibility != 'private'`
	if includePrivate {
		visClause = ``
	}
	var edges []Edge
	for _, seed := range seeds {
		if prefix := keyPrefix(seed.AttrKey); prefix != "" {
			rows, err := s.db.QueryContext(ctx,
				`SELECT entry_id FROM memory_entries
				 WHERE status = 'active'`+visClause+` AND subject = ? AND attr_key LIKE ? ESCAPE '\' AND attr_key != ? AND entry_id != ?`,
				seed.Subject, escapeLike(prefix)+"%", seed.AttrKey, seed.EntryID)
			if err != nil {
				return nil, err
			}
			ids, err := scanIDs(rows)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				edges = append(edges, Edge{From: seed.EntryID, To: id, Kind: EdgeSameKeyPrefix, Weight: edgeWeightKeyPrefix})
			}
		}
		for _, source := range seed.SourceIDs {
			source = strings.TrimSpace(source)
			if source == "" {
				continue
			}
			rows, err := s.db.QueryContext(ctx,
				`SELECT entry_id FROM memory_entries
				 WHERE status = 'active'`+visClause+` AND source_ids LIKE ? ESCAPE '\' AND entry_id != ?`,
				`%"`+escapeLike(source)+`"%`, seed.EntryID)
			if err != nil {
				return nil, err
			}
			ids, err := scanIDs(rows)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				edges = append(edges, Edge{From: seed.EntryID, To: id, Kind: EdgeSharedSource, Weight: edgeWeightSharedSource})
			}
		}
		if seed.ObservedAt > 0 {
			day := time.Unix(seed.ObservedAt, 0).UTC()
			start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC).Unix()
			rows, err := s.db.QueryContext(ctx,
				`SELECT entry_id FROM memory_entries
				 WHERE status = 'active'`+visClause+` AND subject = ? AND observed_at >= ? AND observed_at < ? AND entry_id != ?`,
				seed.Subject, start, start+24*60*60, seed.EntryID)
			if err != nil {
				return nil, err
			}
			ids, err := scanIDs(rows)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				edges = append(edges, Edge{From: seed.EntryID, To: id, Kind: EdgeSameDay, Weight: edgeWeightSameDay})
			}
		}
	}
	return edges, nil
}

// keyPrefix returns an attr_key up to and including its last dot, or "" when
// the key has none.
func keyPrefix(key string) string {
	i := strings.LastIndex(key, ".")
	if i <= 0 {
		return ""
	}
	return key[:i+1]
}

// escapeLike makes a literal safe inside a LIKE pattern: a key may contain
// "_", which LIKE would otherwise read as a single-character wildcard.
func escapeLike(literal string) string {
	literal = strings.ReplaceAll(literal, `\`, `\\`)
	literal = strings.ReplaceAll(literal, "%", `\%`)
	return strings.ReplaceAll(literal, "_", `\_`)
}

func scanIDs(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
