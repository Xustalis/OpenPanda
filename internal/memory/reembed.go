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
	return s.reembedDoc(ctx, docID)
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
	if v, err := s.embedder.EmbedInt8(ctx, "probe"); err == nil {
		dims = len(v)
	}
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
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	n := 0
	for _, id := range ids {
		if err := s.reembedDoc(ctx, id); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// reembedDoc recomputes one document's vector with the current embedder. S1
// content is never vectorized, so a stale vector row for it is removed instead
// of refreshed.
func (s *LongTermStore) reembedDoc(ctx context.Context, docID string) error {
	if s.embedder == nil {
		return nil
	}
	text, ok := s.docTextForEmbedding(ctx, docID)
	if !ok {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, docID)
		return nil
	}
	if security.ClassifySensitivity(text) != security.SensitivityS2 {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, docID); err != nil {
			return err
		}
		return nil
	}
	vec, err := s.embedder.EmbedInt8(ctx, text)
	if err != nil {
		return err
	}
	if len(vec) == 0 {
		return errors.New("memory: embedder returned an empty vector")
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
		docID, s.embedder.ModelTag(), len(vec), vec, s.now().Unix())
	return err
}

// docTextForEmbedding returns the text one indexed document is embedded from.
func (s *LongTermStore) docTextForEmbedding(ctx context.Context, docID string) (string, bool) {
	if strings.HasPrefix(docID, triggerVectorDocID("")) {
		var triggers string
		if err := s.db.QueryRowContext(ctx,
			`SELECT triggers FROM memory_entries WHERE entry_id = ?`, strings.TrimPrefix(docID, triggerVectorDocID(""))).
			Scan(&triggers); err != nil {
			return "", false
		}
		return strings.Join(decodeStringList(triggers), " "), true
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
		err = s.db.QueryRowContext(ctx, `SELECT attr_key || ' ' || content FROM memory_entries WHERE entry_id = ?`, docID).Scan(&text)
	case "fact":
		err = s.db.QueryRowContext(ctx, `SELECT attr_key || ' ' || content FROM memory_facts WHERE fact_id = ?`, docID).Scan(&text)
	case "episode":
		err = s.db.QueryRowContext(ctx, `SELECT summary FROM memory_episodes WHERE episode_id = ?`, docID).Scan(&text)
	case "event":
		err = s.db.QueryRowContext(ctx, `SELECT payload_json FROM memory_events WHERE event_id = ? AND deleted_at = 0`, docID).Scan(&text)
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
