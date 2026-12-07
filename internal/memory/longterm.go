// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/google/uuid"
)

// MemoryEvent is one immutable append-only row in memory_events.
type MemoryEvent struct {
	EventID        string `json:"event_id"`
	Seq            int64  `json:"seq"`
	PrevHash       string `json:"prev_hash"`
	PayloadHash    string `json:"payload_hash"`
	ChainHash      string `json:"chain_hash"`
	Kind           string `json:"kind"`
	Scope          string `json:"scope"`
	ProvenanceTier string `json:"provenance_tier"`
	PayloadJSON    string `json:"payload_json"`
	DeletedAt      int64  `json:"deleted_at,omitempty"`
	CreatedAt      int64  `json:"created_at"`
}

// LongTermFact is one time-aware structured fact in memory_facts.
type LongTermFact struct {
	FactID            string  `json:"fact_id"`
	Scope             string  `json:"scope"`
	AttrKey           string  `json:"attr_key"`
	Content           string  `json:"content"`
	Confidence        float64 `json:"confidence"`
	ValidFrom         int64   `json:"valid_from"`
	ValidTo           int64   `json:"valid_to,omitempty"`
	SupersededBy      string  `json:"superseded_by,omitempty"`
	ProvenanceTier    string  `json:"provenance_tier"`
	ShareableToAgents bool    `json:"shareable_to_agents"`
	UpdatedAt         int64   `json:"updated_at"`
}

// Episode is one fractal journal or instant quick-capture entry in memory_episodes.
type Episode struct {
	EpisodeID       string  `json:"episode_id"`
	Granularity     string  `json:"granularity"` // "capture" | "daily" | "weekly" | "monthly" | "yearly"
	PeriodKey       string  `json:"period_key"`
	VaultPath       string  `json:"vault_path,omitempty"`
	Valence         float64 `json:"valence,omitempty"`
	LinkedIntentIDs string  `json:"linked_intent_ids,omitempty"`
	Summary         string  `json:"summary"`
	SourceEventIDs  string  `json:"source_event_ids,omitempty"`
	GeneratorModel  string  `json:"generator_model,omitempty"`
	CreatedAt       int64   `json:"created_at"`
}

// SearchHit is one ranked retrieval result from FTS5 / int8 hybrid search.
type SearchHit struct {
	DocID   string  `json:"doc_id"`
	Scope   string  `json:"scope"`
	Content string  `json:"content"`
	Score   float64 `json:"score"`
}

// ExportBundle is the open portable backup format for `panda memory export|import`.
type ExportBundle struct {
	Version    string         `json:"version"`
	ExportedAt int64          `json:"exported_at"`
	Events     []MemoryEvent  `json:"events"`
	Facts      []LongTermFact `json:"facts"`
	Episodes   []Episode      `json:"episodes"`
}

// LongTermStore manages the v0.2.0 10-year immutable event log, time-aware facts,
// fractal episodes, and zero-CGO FTS5/int8 hybrid index.
type LongTermStore struct {
	db       *sql.DB
	now      func() time.Time
	embedder Embedder
}

func NewLongTermStore(db *sql.DB) *LongTermStore {
	return &LongTermStore{
		db:       db,
		now:      time.Now,
		embedder: NewLocalSemanticEmbedder(),
	}
}

// WithEmbedder overrides the default local zero-CGO int8 semantic embedder.
func (s *LongTermStore) WithEmbedder(e Embedder) *LongTermStore {
	if e != nil {
		s.embedder = e
	}
	return s
}

func computePayloadHash(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func computeChainHash(eventID, prevHash, payloadHash string, createdAt int64) string {
	raw := fmt.Sprintf("%s|%s|%s|%d", eventID, prevHash, payloadHash, createdAt)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// AppendEvent appends an immutable hash-chained event. S0 secrets are rejected.
func (s *LongTermStore) AppendEvent(ctx context.Context, kind, scope, provenanceTier, payloadJSON string) (MemoryEvent, error) {
	if security.ClassifySensitivity(payloadJSON) == security.SensitivityS0 {
		return MemoryEvent{}, security.ErrS0Blocked
	}
	if strings.TrimSpace(scope) == "" {
		scope = "user"
	}
	if strings.TrimSpace(provenanceTier) == "" {
		provenanceTier = "user_direct"
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MemoryEvent{}, err
	}
	defer tx.Rollback()

	var lastSeq int64
	var prevHash string
	err = tx.QueryRowContext(ctx, `SELECT seq, chain_hash FROM memory_events ORDER BY seq DESC LIMIT 1`).Scan(&lastSeq, &prevHash)
	if errors.Is(err, sql.ErrNoRows) {
		lastSeq = 0
		prevHash = "genesis"
	} else if err != nil {
		return MemoryEvent{}, err
	}

	now := s.now().Unix()
	ev := MemoryEvent{
		EventID:        uuid.NewString(),
		Seq:            lastSeq + 1,
		PrevHash:       prevHash,
		PayloadHash:    computePayloadHash(payloadJSON),
		Kind:           strings.TrimSpace(kind),
		Scope:          scope,
		ProvenanceTier: provenanceTier,
		PayloadJSON:    payloadJSON,
		CreatedAt:      now,
	}
	ev.ChainHash = computeChainHash(ev.EventID, ev.PrevHash, ev.PayloadHash, ev.CreatedAt)

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_events(event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		ev.EventID, ev.Seq, ev.PrevHash, ev.PayloadHash, ev.ChainHash,
		ev.Kind, ev.Scope, ev.ProvenanceTier, ev.PayloadJSON, ev.CreatedAt,
	); err != nil {
		return MemoryEvent{}, err
	}
	if err := tx.Commit(); err != nil {
		return MemoryEvent{}, err
	}
	return ev, nil
}

// ForgetEvent performs tombstone-compatible hard deletion: wipes payload_json
// and removes derived FTS5/vector rows while keeping payload_hash intact so
// VerifyChain still passes across 10 years of history.
func (s *LongTermStore) ForgetEvent(ctx context.Context, eventID string) error {
	now := s.now().Unix()
	res, err := s.db.ExecContext(ctx,
		`UPDATE memory_events SET payload_json = '', deleted_at = ? WHERE event_id = ?`, now, eventID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, eventID)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, eventID)
	return nil
}

// VerifyChain validates the entire memory_events hash chain (compatible with tombstones).
func (s *LongTermStore) VerifyChain(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT event_id, seq, prev_hash, payload_hash, chain_hash, payload_json, deleted_at, created_at
		 FROM memory_events ORDER BY seq ASC`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	expectedPrev := "genesis"
	count := 0
	for rows.Next() {
		var ev MemoryEvent
		if err := rows.Scan(&ev.EventID, &ev.Seq, &ev.PrevHash, &ev.PayloadHash, &ev.ChainHash, &ev.PayloadJSON, &ev.DeletedAt, &ev.CreatedAt); err != nil {
			return count, err
		}
		if ev.PrevHash != expectedPrev {
			return count, fmt.Errorf("memory_events seq %d prev_hash mismatch", ev.Seq)
		}
		if ev.DeletedAt == 0 && computePayloadHash(ev.PayloadJSON) != ev.PayloadHash {
			return count, fmt.Errorf("memory_events seq %d payload tampered", ev.Seq)
		}
		if computeChainHash(ev.EventID, ev.PrevHash, ev.PayloadHash, ev.CreatedAt) != ev.ChainHash {
			return count, fmt.Errorf("memory_events seq %d chain_hash mismatch", ev.Seq)
		}
		expectedPrev = ev.ChainHash
		count++
	}
	return count, rows.Err()
}

// UpsertFact inserts a new time-aware fact and marks any previous active fact
// with the same (scope, attr_key) as superseded rather than overwriting history.
func (s *LongTermStore) UpsertFact(ctx context.Context, f LongTermFact) (LongTermFact, error) {
	if security.ClassifySensitivity(f.Content) == security.SensitivityS0 {
		return LongTermFact{}, security.ErrS0Blocked
	}
	now := s.now().Unix()
	if f.FactID == "" {
		f.FactID = "fact-" + uuid.NewString()
	}
	if f.Scope == "" {
		f.Scope = "user"
	}
	if f.ProvenanceTier == "" {
		f.ProvenanceTier = "user_direct"
	}
	if f.Confidence <= 0 {
		f.Confidence = 0.85
	}
	if f.ValidFrom == 0 {
		f.ValidFrom = now
	}
	f.UpdatedAt = now
	shareable := 0
	if f.ShareableToAgents {
		shareable = 1
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LongTermFact{}, err
	}
	defer tx.Rollback()

	if f.AttrKey != "" {
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_facts SET valid_to = ?, superseded_by = ?, updated_at = ?
			 WHERE scope = ? AND attr_key = ? AND valid_to = 0`,
			now, f.FactID, now, f.Scope, f.AttrKey,
		); err != nil {
			return LongTermFact{}, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_facts(fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, 0, '', ?, ?, ?)`,
		f.FactID, f.Scope, f.AttrKey, f.Content, f.Confidence, f.ValidFrom, f.ProvenanceTier, shareable, f.UpdatedAt,
	); err != nil {
		return LongTermFact{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, scope, tokens) VALUES(?, ?, ?)`,
		f.FactID, f.Scope, PreTokenizeFTS(f.AttrKey+" "+f.Content),
	); err != nil {
		return LongTermFact{}, err
	}
	if s.embedder != nil {
		if vec, err := s.embedder.EmbedInt8(ctx, f.AttrKey+" "+f.Content); err == nil && len(vec) > 0 {
			_, _ = tx.ExecContext(ctx,
				`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
				 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
				f.FactID, s.embedder.ModelTag(), len(vec), vec, f.UpdatedAt,
			)
		}
	}
	if err := tx.Commit(); err != nil {
		return LongTermFact{}, err
	}
	return f, nil
}

// RecordEpisode stores a fractal episode or instant capture and indexes it in FTS5.
func (s *LongTermStore) RecordEpisode(ctx context.Context, ep Episode) (Episode, error) {
	if security.ClassifySensitivity(ep.Summary) == security.SensitivityS0 {
		return Episode{}, security.ErrS0Blocked
	}
	now := s.now()
	if ep.EpisodeID == "" {
		ep.EpisodeID = "ep-" + uuid.NewString()
	}
	if ep.Granularity == "" {
		ep.Granularity = "capture"
	}
	if ep.PeriodKey == "" {
		ep.PeriodKey = now.Format("2006-01-02")
	}
	if ep.LinkedIntentIDs == "" {
		ep.LinkedIntentIDs = "[]"
	}
	if ep.SourceEventIDs == "" {
		ep.SourceEventIDs = "[]"
	}
	if ep.CreatedAt == 0 {
		ep.CreatedAt = now.Unix()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Episode{}, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_episodes(episode_id, granularity, period_key, vault_path, valence, linked_intent_ids, summary, source_event_ids, generator_model, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ep.EpisodeID, ep.Granularity, ep.PeriodKey, ep.VaultPath, ep.Valence,
		ep.LinkedIntentIDs, ep.Summary, ep.SourceEventIDs, ep.GeneratorModel, ep.CreatedAt,
	); err != nil {
		return Episode{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, scope, tokens) VALUES(?, 'episode', ?)`,
		ep.EpisodeID, PreTokenizeFTS(ep.Summary),
	); err != nil {
		return Episode{}, err
	}
	if s.embedder != nil {
		if vec, err := s.embedder.EmbedInt8(ctx, ep.Summary); err == nil && len(vec) > 0 {
			_, _ = tx.ExecContext(ctx,
				`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
				 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
				ep.EpisodeID, s.embedder.ModelTag(), len(vec), vec, ep.CreatedAt,
			)
		}
	}
	if err := tx.Commit(); err != nil {
		return Episode{}, err
	}
	return ep, nil
}

// StoreVector stores an int8-quantized embedding for a document ID.
func (s *LongTermStore) StoreVector(ctx context.Context, docID, modelTag string, vec []byte) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
		docID, modelTag, len(vec), vec, s.now().Unix(),
	)
	return err
}

// BackfillVectors embeds any existing active facts or episodes that do not yet
// have an int8 vector row in memory_vectors.
func (s *LongTermStore) BackfillVectors(ctx context.Context) (int, error) {
	if s.embedder == nil {
		return 0, nil
	}
	indexed := 0
	rows, err := s.db.QueryContext(ctx,
		`SELECT fact_id, attr_key, content FROM memory_facts
		 WHERE valid_to = 0 AND fact_id NOT IN (SELECT doc_id FROM memory_vectors)`)
	if err == nil {
		type item struct{ id, text string }
		var pending []item
		for rows.Next() {
			var id, key, content string
			if rows.Scan(&id, &key, &content) == nil {
				pending = append(pending, item{id: id, text: key + " " + content})
			}
		}
		_ = rows.Close()
		for _, it := range pending {
			if vec, err := s.embedder.EmbedInt8(ctx, it.text); err == nil && len(vec) > 0 {
				if s.StoreVector(ctx, it.id, s.embedder.ModelTag(), vec) == nil {
					indexed++
				}
			}
		}
	}
	epRows, err := s.db.QueryContext(ctx,
		`SELECT episode_id, summary FROM memory_episodes
		 WHERE episode_id NOT IN (SELECT doc_id FROM memory_vectors)`)
	if err == nil {
		type item struct{ id, text string }
		var pending []item
		for epRows.Next() {
			var id, sum string
			if epRows.Scan(&id, &sum) == nil {
				pending = append(pending, item{id: id, text: sum})
			}
		}
		_ = epRows.Close()
		for _, it := range pending {
			if vec, err := s.embedder.EmbedInt8(ctx, it.text); err == nil && len(vec) > 0 {
				if s.StoreVector(ctx, it.id, s.embedder.ModelTag(), vec) == nil {
					indexed++
				}
			}
		}
	}
	return indexed, nil
}

// SearchHybrid executes true two-stage hybrid retrieval:
//  1. FTS5 BM25 top-50 lexical recall
//  2. Local int8 semantic vector cosine scan + Reciprocal Rank Fusion (RRF)
//
// When queryVec is nil, the store automatically computes it using its local
// zero-CGO Embedder so every production caller benefits from semantic recall
// even when literal keywords do not overlap.
func (s *LongTermStore) SearchHybrid(ctx context.Context, query string, queryVec []byte, topK int) ([]SearchHit, error) {
	if topK <= 0 {
		topK = 5
	}
	if len(queryVec) == 0 && s.embedder != nil && strings.TrimSpace(query) != "" {
		if v, err := s.embedder.EmbedInt8(ctx, query); err == nil && len(v) > 0 {
			queryVec = v
		}
	}

	type cand struct {
		id      string
		scope   string
		ftsRank int
		vecRank int
		cosine  float64
	}
	byID := make(map[string]*cand)

	// Stage 1: FTS5 lexical recall (top-50).
	if ftsQ := BuildFTSQuery(query); ftsQ != "" {
		rows, err := s.db.QueryContext(ctx,
			`SELECT doc_id, scope FROM memory_fts WHERE memory_fts MATCH ? ORDER BY bm25(memory_fts) LIMIT 50`, ftsQ)
		if err != nil {
			return nil, err
		}
		rank := 0
		for rows.Next() {
			rank++
			var id, scope string
			if err := rows.Scan(&id, &scope); err != nil {
				_ = rows.Close()
				return nil, err
			}
			byID[id] = &cand{id: id, scope: scope, ftsRank: rank}
		}
		_ = rows.Close()
	}

	// Stage 2: int8 semantic vector cosine recall & reranking.
	if len(queryVec) > 0 {
		type vecHit struct {
			id  string
			cos float64
		}
		var vecHits []vecHit
		vrows, err := s.db.QueryContext(ctx, `SELECT doc_id, vec FROM memory_vectors`)
		if err == nil {
			for vrows.Next() {
				var id string
				var blob []byte
				if scanErr := vrows.Scan(&id, &blob); scanErr == nil && len(blob) == len(queryVec) {
					cos := CosineInt8(queryVec, blob)
					if c, exists := byID[id]; exists {
						c.cosine = cos
					}
					if cos >= 0.30 {
						vecHits = append(vecHits, vecHit{id: id, cos: cos})
					}
				}
			}
			_ = vrows.Close()
		}
		sort.Slice(vecHits, func(i, j int) bool { return vecHits[i].cos > vecHits[j].cos })
		if len(vecHits) > 50 {
			vecHits = vecHits[:50]
		}
		for idx, vh := range vecHits {
			if c, exists := byID[vh.id]; exists {
				c.vecRank = idx + 1
				c.cosine = vh.cos
			} else {
				byID[vh.id] = &cand{
					id:      vh.id,
					scope:   s.lookupDocScope(ctx, vh.id),
					vecRank: idx + 1,
					cosine:  vh.cos,
				}
			}
		}
	}

	if len(byID) == 0 {
		return nil, nil
	}

	hits := make([]SearchHit, 0, len(byID))
	for _, c := range byID {
		content := s.lookupDocContent(ctx, c.id)
		if content == "" {
			continue
		}
		var score float64
		if c.ftsRank > 0 {
			score += 1.0 / float64(60+c.ftsRank)
		}
		if c.vecRank > 0 {
			score += 0.85 / float64(60+c.vecRank)
		}
		if c.cosine > 0 {
			score += 0.02 * c.cosine
		}
		hits = append(hits, SearchHit{DocID: c.id, Scope: c.scope, Content: content, Score: score})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits, nil
}

func (s *LongTermStore) lookupDocScope(ctx context.Context, docID string) string {
	var scope string
	if err := s.db.QueryRowContext(ctx, `SELECT scope FROM memory_facts WHERE fact_id = ?`, docID).Scan(&scope); err == nil && scope != "" {
		return scope
	}
	return "episode"
}

func (s *LongTermStore) lookupDocContent(ctx context.Context, docID string) string {
	var content string
	if strings.HasPrefix(docID, "ep-") {
		_ = s.db.QueryRowContext(ctx, `SELECT summary FROM memory_episodes WHERE episode_id = ?`, docID).Scan(&content)
		return content
	}
	_ = s.db.QueryRowContext(ctx, `SELECT content FROM memory_facts WHERE fact_id = ? AND valid_to = 0`, docID).Scan(&content)
	return content
}

// ListShareableFacts returns ONLY active facts explicitly marked shareable_to_agents=1
// (global working habits/taste) plus active facts belonging to projectScope.
// Private non-shareable personal facts NEVER cross this boundary.
func (s *LongTermStore) ListShareableFacts(ctx context.Context, projectScope string, limit int) ([]LongTermFact, error) {
	if limit <= 0 {
		limit = 20
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(projectScope) != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, updated_at
			 FROM memory_facts
			 WHERE valid_to = 0 AND (shareable_to_agents = 1 OR scope = ?)
			 ORDER BY updated_at DESC LIMIT ?`, projectScope, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, updated_at
			 FROM memory_facts
			 WHERE valid_to = 0 AND shareable_to_agents = 1
			 ORDER BY updated_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LongTermFact
	for rows.Next() {
		var f LongTermFact
		var sh int
		if err := rows.Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ProvenanceTier, &sh, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.ShareableToAgents = sh != 0
		out = append(out, f)
	}
	return out, rows.Err()
}

// RecentEpisodes returns the most recent episodes/captures for UI and schedule context.
func (s *LongTermStore) RecentEpisodes(ctx context.Context, limit int) ([]Episode, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT episode_id, granularity, period_key, vault_path, valence, linked_intent_ids, summary, source_event_ids, generator_model, created_at
		 FROM memory_episodes ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Episode
	for rows.Next() {
		var ep Episode
		if err := rows.Scan(&ep.EpisodeID, &ep.Granularity, &ep.PeriodKey, &ep.VaultPath, &ep.Valence, &ep.LinkedIntentIDs, &ep.Summary, &ep.SourceEventIDs, &ep.GeneratorModel, &ep.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

// ExportJSON writes an open portable backup of events, facts, and episodes.
func (s *LongTermStore) ExportJSON(ctx context.Context, w io.Writer) error {
	bundle := ExportBundle{
		Version:    "openpanda-memory/v0.2.0",
		ExportedAt: s.now().Unix(),
	}
	evRows, err := s.db.QueryContext(ctx,
		`SELECT event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at
		 FROM memory_events ORDER BY seq ASC`)
	if err != nil {
		return err
	}
	for evRows.Next() {
		var ev MemoryEvent
		if err := evRows.Scan(&ev.EventID, &ev.Seq, &ev.PrevHash, &ev.PayloadHash, &ev.ChainHash, &ev.Kind, &ev.Scope, &ev.ProvenanceTier, &ev.PayloadJSON, &ev.DeletedAt, &ev.CreatedAt); err != nil {
			_ = evRows.Close()
			return err
		}
		bundle.Events = append(bundle.Events, ev)
	}
	_ = evRows.Close()

	fRows, err := s.db.QueryContext(ctx,
		`SELECT fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, updated_at
		 FROM memory_facts ORDER BY updated_at ASC`)
	if err != nil {
		return err
	}
	for fRows.Next() {
		var f LongTermFact
		var sh int
		if err := fRows.Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ValidTo, &f.SupersededBy, &f.ProvenanceTier, &sh, &f.UpdatedAt); err != nil {
			_ = fRows.Close()
			return err
		}
		f.ShareableToAgents = sh != 0
		bundle.Facts = append(bundle.Facts, f)
	}
	_ = fRows.Close()

	eps, err := s.RecentEpisodes(ctx, 10000)
	if err != nil {
		return err
	}
	bundle.Episodes = eps

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(bundle)
}

// ImportJSON restores facts and episodes from an ExportBundle idempotently.
func (s *LongTermStore) ImportJSON(ctx context.Context, r io.Reader) (importedFacts, importedEpisodes int, err error) {
	var bundle ExportBundle
	if err := json.NewDecoder(r).Decode(&bundle); err != nil {
		return 0, 0, err
	}
	for _, f := range bundle.Facts {
		if f.ValidTo != 0 {
			continue
		}
		if _, err := s.UpsertFact(ctx, f); err == nil {
			importedFacts++
		}
	}
	for _, ep := range bundle.Episodes {
		if _, err := s.RecordEpisode(ctx, ep); err == nil {
			importedEpisodes++
		}
	}
	return importedFacts, importedEpisodes, nil
}
