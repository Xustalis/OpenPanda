// SPDX-License-Identifier: AGPL-3.0-or-later

package intent

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

type intentIndexCacheEntry struct {
	db  weak.Pointer[sql.DB]
	sig string
}

var (
	intentIndexMu    sync.Mutex
	intentIndexCache []intentIndexCacheEntry
)

const maxIntentIndexCache = 64

func lookupIntentIndexSig(db *sql.DB) (string, bool) {
	if db == nil {
		return "", false
	}
	target := weak.Make(db)
	intentIndexMu.Lock()
	defer intentIndexMu.Unlock()
	kept := intentIndexCache[:0]
	var found string
	var ok bool
	for _, entry := range intentIndexCache {
		if entry.db.Value() == nil {
			continue
		}
		if entry.db == target {
			found, ok = entry.sig, true
		}
		kept = append(kept, entry)
	}
	intentIndexCache = kept
	return found, ok
}

func storeIntentIndexSig(db *sql.DB, sig string) {
	if db == nil {
		return
	}
	target := weak.Make(db)
	intentIndexMu.Lock()
	defer intentIndexMu.Unlock()
	kept := intentIndexCache[:0]
	for _, entry := range intentIndexCache {
		if entry.db.Value() == nil || entry.db == target {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) >= maxIntentIndexCache {
		copy(kept, kept[len(kept)-(maxIntentIndexCache-1):])
		kept = kept[:maxIntentIndexCache-1]
	}
	intentIndexCache = append(kept, intentIndexCacheEntry{db: target, sig: sig})
}

func intentTableSignature(ctx context.Context, db *sql.DB, embedderTag string) (string, bool) {
	if db == nil {
		return "", false
	}
	rows, err := db.QueryContext(ctx,
		`SELECT intent_id, status, kind, updated_at, COALESCE(title,''), COALESCE(north_star_md,''), COALESCE(done_criteria,''), COALESCE(opportunity_patterns,'')
		 FROM intents ORDER BY intent_id ASC`)
	if err != nil {
		return "", false
	}
	defer rows.Close()
	h := sha256.New()
	_, _ = io.WriteString(h, embedderTag)
	_, _ = h.Write([]byte{0})
	for rows.Next() {
		var id, status, kind, title, north, done, patterns string
		var upd int64
		if err := rows.Scan(&id, &status, &kind, &upd, &title, &north, &done, &patterns); err != nil {
			return "", false
		}
		for _, field := range []string{id, status, kind, strconv.FormatInt(upd, 10), title, north, done, patterns} {
			_, _ = io.WriteString(h, strconv.Itoa(len(field)))
			_, _ = h.Write([]byte{':'})
			_, _ = io.WriteString(h, field)
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte{'\n'})
	}
	if err := rows.Err(); err != nil {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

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
	if it.Status == StatusArchived {
		return lt.RemoveExternal(ctx, intentDocID(it.ID))
	}
	text := retrievalText(it)
	if security.ClassifySensitivity(text) == security.SensitivityS0 {
		_ = lt.RemoveExternal(ctx, intentDocID(it.ID))
		return security.ErrS0Blocked
	}
	return lt.IndexExternal(ctx, intentDocID(it.ID), retrievalKind, it.Kind, text)
}

// IndexAll (re)indexes every non-archived, non-S0 intent and drops archived
// intents from the shared index. It is cheap and idempotent, so callers
// refresh the index before a match instead of tracking writes.
func IndexAll(ctx context.Context, db *sql.DB, lt *memory.LongTermStore) error {
	if lt == nil {
		return errors.New("intent: no memory index")
	}
	st := NewStore(db)
	if archived, err := st.List(ctx, StatusArchived, 500); err == nil {
		for _, it := range archived {
			_ = lt.RemoveExternal(ctx, intentDocID(it.ID))
		}
	}
	items, err := st.List(ctx, "", 500)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := st.IndexForRetrieval(ctx, lt, it); err != nil {
			if errors.Is(err, security.ErrS0Blocked) {
				continue
			}
			return err
		}
	}
	return nil
}

func (s *Store) resolveForSearch(ctx context.Context, docID string) (string, string, int64, bool) {
	it, ok, err := s.Get(ctx, strings.TrimPrefix(docID, intentDocID("")))
	if err != nil || !ok || it.Status == StatusArchived {
		return "", "", 0, false
	}
	text := retrievalText(it)
	if security.ClassifySensitivity(text) == security.SensitivityS0 {
		return "", "", 0, false
	}
	return it.Kind, text, it.UpdatedAt, true
}

// MatchOpportunityHybrid wakes intents whose retrievable text matches the
// signal semantically, not by literal pattern. It returns the matching
// intents and their relevance before decay.
func (s *Store) MatchOpportunityHybrid(ctx context.Context, lt *memory.LongTermStore, text string, now time.Time) ([]Intent, []float64, error) {
	if lt == nil {
		return nil, nil, errors.New("intent: no memory index")
	}
	var sig string
	haveSig := false
	if lt.SameDB(s.db) {
		sig, haveSig = intentTableSignature(ctx, s.db, lt.EmbedderModelTag())
	}
	needIndex := true
	if haveSig {
		if prev, ok := lookupIntentIndexSig(s.db); ok && prev == sig {
			needIndex = false
		}
	}
	if needIndex {
		if err := IndexAll(ctx, s.db, lt); err != nil {
			return nil, nil, err
		}
		if haveSig {
			storeIntentIndexSig(s.db, sig)
		}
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
		case StatusActive, StatusDormant, StatusAdvancing, StatusReviewDue:
		default:
			continue
		}
		out = append(out, it)
		scores = append(scores, h.Rel)
	}
	return out, scores, nil
}
