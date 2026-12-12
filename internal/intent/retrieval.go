// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
)

// retrievalKind is the kind these documents carry in the shared memory index.
const retrievalKind = "intent"

func intentDocID(id string) string { return "intent:" + id }

func retrievalText(it Intent) string {
	parts := make([]string, 0, 3+len(it.OpportunityPatterns))
	parts = append(parts, it.Title, it.NorthStarMD, it.DoneCriteria)
	parts = append(parts, it.OpportunityPatterns...)
	return strings.TrimSpace(strings.Join(parts, " "))
}

// Get loads one intent by id.
func (s *Store) Get(ctx context.Context, id string) (Intent, bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck, opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at
		 FROM intents WHERE intent_id = ?`, strings.TrimSpace(id))
	if err != nil {
		return Intent{}, false, err
	}
	defer rows.Close()
	items, err := scanIntents(rows)
	if err != nil {
		return Intent{}, false, err
	}
	if len(items) == 0 {
		return Intent{}, false, nil
	}
	return items[0], true, nil
}

// IndexForRetrieval writes one intent's title, north star, done criteria and
// opportunity patterns into the shared lexical/vector index.
func (s *Store) IndexForRetrieval(ctx context.Context, lt *memory.LongTermStore, it Intent) error {
	if lt == nil {
		return errors.New("intent: no memory index")
	}
	return lt.IndexExternal(ctx, intentDocID(it.ID), retrievalKind, it.Kind, retrievalText(it))
}

// IndexAll (re)indexes every non-archived intent. It is cheap and idempotent,
// so callers refresh the index before a match instead of tracking writes.
func IndexAll(ctx context.Context, db *sql.DB, lt *memory.LongTermStore) error {
	if lt == nil {
		return errors.New("intent: no memory index")
	}
	items, err := NewStore(db).List(ctx, "", 500)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := NewStore(db).IndexForRetrieval(ctx, lt, it); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) resolveForSearch(ctx context.Context, docID string) (string, string, int64, bool) {
	it, ok, err := s.Get(ctx, strings.TrimPrefix(docID, intentDocID("")))
	if err != nil || !ok {
		return "", "", 0, false
	}
	return it.Kind, retrievalText(it), it.UpdatedAt, true
}

// MatchOpportunityHybrid wakes intents whose retrievable text matches the
// signal semantically, not by literal pattern. It returns the matching
// intents and their relevance before decay.
func (s *Store) MatchOpportunityHybrid(ctx context.Context, lt *memory.LongTermStore, text string, now time.Time) ([]Intent, []float64, error) {
	if lt == nil {
		return nil, nil, errors.New("intent: no memory index")
	}
	if err := IndexAll(ctx, s.db, lt); err != nil {
		return nil, nil, err
	}
	lt.RegisterExternalResolver(retrievalKind, s.resolveForSearch)
	hits, err := lt.Search(ctx, memory.SearchOptions{
		Query: text,
		TopK:  8,
		Kinds: []string{retrievalKind},
		Now:   now,
	})
	if err != nil {
		return nil, nil, err
	}
	var out []Intent
	var scores []float64
	for _, h := range hits {
		it, ok, err := s.Get(ctx, strings.TrimPrefix(h.DocID, intentDocID("")))
		if err != nil || !ok {
			continue
		}
		switch it.Status {
		case StatusActive, StatusDormant, StatusAdvancing:
		default:
			continue
		}
		out = append(out, it)
		scores = append(scores, h.Rel)
	}
	return out, scores, nil
}
