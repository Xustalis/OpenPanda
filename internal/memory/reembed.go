// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// QueueReembed re-indexes one document whose vector was produced under another
// model or dimension. It is the targeted hook; ReembedPending is the sweep that
// catches everything else (a model change, an endpoint that came back, a crash
// between the two).
func (s *LongTermStore) QueueReembed(ctx context.Context, docID, currentTag string, currentDims int) error {
	if s.embedder == nil || strings.TrimSpace(docID) == "" {
		return nil
	}
	if currentTag == s.embedder.ModelTag() && currentDims > 0 {
		if v, err := s.embedder.EmbedInt8(ctx, ""); err == nil && len(v) == currentDims {
			return nil
		}
	}
	// The probe above may have found the endpoint down. A fallback vector is
	// not a refresh of an endpoint vector: leave the row for the next sweep
	// that reaches the endpoint.
	if embedderDegraded(s.embedder) {
		return nil
	}
	_, err := s.reembedDoc(ctx, docID)
	return err
}

// embedderDegraded reports whether the embedder's last call fell back to a
// local approximation because its endpoint did not answer.
func embedderDegraded(e Embedder) bool {
	d, ok := e.(interface{ Degraded() bool })
	return ok && d.Degraded()
}

// ReembedPending re-indexes up to limit documents whose vector row does not
// match the current embedder's model tag and dimension. It returns how many
// rows it rewrote.
func (s *LongTermStore) ReembedPending(ctx context.Context, limit int) (int, error) {
	if s.embedder == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 100
	}
	// Probe first: it tells whether the endpoint answers. A sweep that runs
	// while it does not must leave the vectors the endpoint produced alone,
	// or every outage rewrites the semantic index in a vector space that
	// cannot be compared with the queries that come back.
	dims := 0
	v, err := s.embedder.EmbedInt8(ctx, "probe")
	if err != nil || len(v) == 0 {
		return 0, nil
	}
	dims = len(v)
	if embedderDegraded(s.embedder) {
		return 0, nil
	}
	tag := s.embedder.ModelTag()
	rows, err := s.db.QueryContext(ctx,
		`SELECT doc_id FROM memory_vectors WHERE model_tag != ? OR dims != ? LIMIT ?`, tag, dims, limit)
	if err != nil {
		return 0, err
	}
	var ids []string
	seen := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	n := 0
	for _, id := range ids {
		if n >= limit || embedderDegraded(s.embedder) {
			break
		}
		rewrote, err := s.reembedDoc(ctx, id)
		if err != nil {
			return n, err
		}
		if rewrote {
			n++
		}
	}
	if embedderDegraded(s.embedder) {
		return n, nil
	}
	// Also backfill active non-private entries (and their trigger vectors) that
	// lost their vector row after an edit or temporary embedder outage. Paginate
	// across the full table so unembeddable (S0/S1/blank-trigger) rows never
	// permanently occupy the newest window and starve older valid entries.
	if n < limit {
		const pageSize = 100
		var hasCursor int
		var cursorUpdatedAt int64
		var cursorID string
		for n < limit {
			missingRows, merr := s.db.QueryContext(ctx,
				`SELECT e.entry_id, e.updated_at, e.attr_key, e.content, e.triggers,
				        EXISTS (SELECT 1 FROM memory_vectors v WHERE v.doc_id = e.entry_id AND v.model_tag = ? AND v.dims = ?),
				        EXISTS (SELECT 1 FROM memory_vectors v WHERE v.doc_id = 'trig:' || e.entry_id AND v.model_tag = ? AND v.dims = ?)
				 FROM memory_entries e
				 WHERE e.status = 'active' AND e.visibility != 'private'
				   AND (
				     NOT EXISTS (SELECT 1 FROM memory_vectors v WHERE v.doc_id = e.entry_id AND v.model_tag = ? AND v.dims = ?)
				     OR (e.triggers != '' AND e.triggers != '[]' AND e.triggers != 'null'
				         AND NOT EXISTS (SELECT 1 FROM memory_vectors v WHERE v.doc_id = 'trig:' || e.entry_id AND v.model_tag = ? AND v.dims = ?))
				   )
				   AND (? = 0 OR e.updated_at < ? OR (e.updated_at = ? AND e.entry_id > ?))
				 ORDER BY e.updated_at DESC, e.entry_id ASC LIMIT ?`,
				tag, dims, tag, dims, tag, dims, tag, dims,
				hasCursor, cursorUpdatedAt, cursorUpdatedAt, cursorID, pageSize)
			if merr != nil {
				break
			}
			type missingItem struct {
				id          string
				updatedAt   int64
				attrKey     string
				content     string
				triggers    string
				hasEntryVec bool
				hasTrigVec  bool
			}
			var batch []missingItem
			for missingRows.Next() {
				var it missingItem
				var hasEntry, hasTrig int
				if missingRows.Scan(&it.id, &it.updatedAt, &it.attrKey, &it.content, &it.triggers, &hasEntry, &hasTrig) == nil {
					it.hasEntryVec = hasEntry != 0
					it.hasTrigVec = hasTrig != 0
					batch = append(batch, it)
				}
			}
			_ = missingRows.Close()
			if len(batch) == 0 {
				break
			}
			last := batch[len(batch)-1]
			hasCursor, cursorUpdatedAt, cursorID = 1, last.updatedAt, last.id
			for _, it := range batch {
				if n >= limit || embedderDegraded(s.embedder) {
					break
				}
				entryText := it.attrKey + " " + it.content
				if !it.hasEntryVec && !seen[it.id] && security.ClassifySensitivity(entryText) == security.SensitivityS2 {
					seen[it.id] = true
					rewrote, rerr := s.reembedDoc(ctx, it.id)
					if rerr != nil {
						return n, rerr
					}
					if rewrote {
						n++
					}
				}
				trigText := strings.TrimSpace(strings.Join(decodeStringList(it.triggers), " "))
				if n < limit && !embedderDegraded(s.embedder) && !it.hasTrigVec && trigText != "" && security.ClassifySensitivity(trigText) == security.SensitivityS2 {
					tid := triggerVectorDocID(it.id)
					if !seen[tid] {
						seen[tid] = true
						rewrote, rerr := s.reembedDoc(ctx, tid)
						if rerr != nil {
							return n, rerr
						}
						if rewrote {
							n++
						}
					}
				}
			}
			if embedderDegraded(s.embedder) || len(batch) < pageSize {
				break
			}
		}
	}
	return n, nil
}

// RefreshEntryVectors updates one curated entry's document and trigger vectors
// immediately after an in-place edit. Private or S1 entries have their vectors
// purged; if the active embedder is degraded (endpoint down), stale vectors are
// deleted and left for the next ReembedPending sweep to backfill.
func (s *LongTermStore) RefreshEntryVectors(ctx context.Context, entryID string) {
	if s == nil || s.db == nil {
		return
	}
	id := strings.TrimSpace(entryID)
	if id == "" {
		return
	}
	tid := triggerVectorDocID(id)
	if s.embedder == nil {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, id, tid)
		return
	}
	var vis, triggers string
	if err := s.db.QueryRowContext(ctx, `SELECT visibility, triggers FROM memory_entries WHERE entry_id = ? AND status = 'active'`, id).Scan(&vis, &triggers); err != nil || Visibility(vis) == VisibilityPrivate {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, id, tid)
		return
	}
	if embedderDegraded(s.embedder) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, id, tid)
		return
	}
	if _, err := s.reembedDoc(ctx, id); err != nil || embedderDegraded(s.embedder) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, id)
	}
	if len(decodeStringList(triggers)) > 0 && !embedderDegraded(s.embedder) {
		if _, err := s.reembedDoc(ctx, tid); err != nil || embedderDegraded(s.embedder) {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, tid)
		}
	} else {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, tid)
	}
}

// reembedDoc recomputes one document's vector with the current embedder. S1
// content is never vectorized, so a stale vector row for it is removed instead
// of refreshed. Returns true when a vector row was written or a stale row removed.
func (s *LongTermStore) reembedDoc(ctx context.Context, docID string) (bool, error) {
	if s.embedder == nil {
		return false, nil
	}
	text, ok := s.docTextForEmbedding(ctx, docID)
	if !ok {
		res, _ := s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, docID)
		if res != nil {
			if aff, _ := res.RowsAffected(); aff > 0 {
				return true, nil
			}
		}
		return false, nil
	}
	if security.ClassifySensitivity(text) != security.SensitivityS2 {
		res, err := s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, docID)
		if err != nil {
			return false, err
		}
		if aff, _ := res.RowsAffected(); aff > 0 {
			return true, nil
		}
		return false, nil
	}
	vec, err := s.embedder.EmbedInt8(ctx, text)
	if err != nil {
		return false, err
	}
	if embedderDegraded(s.embedder) {
		return false, nil
	}
	if len(vec) == 0 {
		return false, errors.New("memory: embedder returned an empty vector")
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
		docID, s.embedder.ModelTag(), len(vec), vec, s.now().Unix())
	return err == nil, err
}

// docTextForEmbedding returns the text one indexed document is embedded from.
func (s *LongTermStore) docTextForEmbedding(ctx context.Context, docID string) (string, bool) {
	if strings.HasPrefix(docID, triggerVectorDocID("")) {
		var triggers, visibility string
		if err := s.db.QueryRowContext(ctx,
			`SELECT triggers, visibility FROM memory_entries WHERE entry_id = ?`, strings.TrimPrefix(docID, triggerVectorDocID(""))).
			Scan(&triggers, &visibility); err != nil || Visibility(visibility) == VisibilityPrivate {
			return "", false
		}
		joined := strings.TrimSpace(strings.Join(decodeStringList(triggers), " "))
		if joined == "" {
			return "", false
		}
		return joined, true
	}
	var kind string
	if err := s.db.QueryRowContext(ctx, `SELECT kind FROM memory_fts WHERE doc_id = ? LIMIT 1`, docID).Scan(&kind); err != nil || kind == "" {
		for _, k := range []string{"entry", "fact", "episode", "event"} {
			if text, ok := s.docTextOfKind(ctx, docID, k); ok {
				return text, true
			}
		}
		return "", false
	}
	return s.docTextOfKind(ctx, docID, kind)
}

func (s *LongTermStore) docTextOfKind(ctx context.Context, docID, kind string) (string, bool) {
	var text string
	var err error
	switch kind {
	case "entry":
		var visibility string
		err = s.db.QueryRowContext(ctx, `SELECT attr_key || ' ' || content, visibility FROM memory_entries WHERE entry_id = ?`, docID).Scan(&text, &visibility)
		if err == nil && NormalizeVisibility(Visibility(visibility)) == VisibilityPrivate {
			return "", false
		}
	case "fact":
		var visibility string
		err = s.db.QueryRowContext(ctx, `SELECT attr_key || ' ' || content, visibility FROM memory_facts WHERE fact_id = ? AND valid_to = 0`, docID).Scan(&text, &visibility)
		if err == nil && NormalizeVisibility(Visibility(visibility)) == VisibilityPrivate {
			return "", false
		}
	case "episode":
		var visibility string
		err = s.db.QueryRowContext(ctx, `SELECT summary, visibility FROM memory_episodes WHERE episode_id = ?`, docID).Scan(&text, &visibility)
		if err == nil && NormalizeVisibility(Visibility(visibility)) == VisibilityPrivate {
			return "", false
		}
	case "event":
		var visibility string
		err = s.db.QueryRowContext(ctx, `SELECT payload_json, visibility FROM memory_events WHERE event_id = ? AND deleted_at = 0`, docID).Scan(&text, &visibility)
		if err == nil && NormalizeVisibility(Visibility(visibility)) == VisibilityPrivate {
			return "", false
		}
		if err == nil {
			text = truncateRunes(text, 2000)
		}
	default:
		return "", false
	}
	if err != nil {
		return "", false
	}
	return text, true
}
