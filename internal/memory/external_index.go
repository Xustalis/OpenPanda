// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"strings"

	"github.com/Xustalis/OpenPanda/internal/security"
)

// ExternalResolver loads the content of a document owned by another package
// (an intent, a card) so Search can rank it without memory importing that
// package.
type ExternalResolver func(ctx context.Context, docID string) (subject, content string, ts int64, ok bool)

// RegisterExternalResolver teaches this store how to resolve one external
// kind. It is idempotent: registering the same kind again replaces the resolver.
func (s *LongTermStore) RegisterExternalResolver(kind string, fn ExternalResolver) {
	if s == nil || strings.TrimSpace(kind) == "" || fn == nil {
		return
	}
	s.externalMu.Lock()
	defer s.externalMu.Unlock()
	if s.externalResolvers == nil {
		s.externalResolvers = map[string]ExternalResolver{}
	}
	s.externalResolvers[kind] = fn
}

func (s *LongTermStore) externalResolver(kind string) (ExternalResolver, bool) {
	s.externalMu.RLock()
	defer s.externalMu.RUnlock()
	fn, ok := s.externalResolvers[kind]
	return fn, ok
}

// IndexExternal indexes a document owned by another package under an explicit
// kind. S0 content is refused; S1 content is searchable lexically but never
// vectorized.
func (s *LongTermStore) IndexExternal(ctx context.Context, docID, kind, scope, text string) error {
	if strings.TrimSpace(docID) == "" || strings.TrimSpace(kind) == "" {
		return nil
	}
	if strings.TrimSpace(text) == "" {
		return s.RemoveExternal(ctx, docID)
	}
	if security.ClassifySensitivity(text) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, docID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, ?, ?, ?)`,
		docID, kind, scope, PreTokenizeFTS(text)); err != nil {
		return err
	}
	if s.embedder != nil && security.ClassifySensitivity(text) == security.SensitivityS2 {
		if vec, verr := s.embedder.EmbedInt8(ctx, text); verr == nil && len(vec) > 0 {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
				 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
				docID, s.embedder.ModelTag(), len(vec), vec, s.now().Unix()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// RemoveExternal drops an externally owned document from the shared index.
func (s *LongTermStore) RemoveExternal(ctx context.Context, docID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, docID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, docID)
	return err
}
