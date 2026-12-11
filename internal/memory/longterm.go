// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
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

// DeletionReceipt is the auditable proof of a cascaded true deletion.
type DeletionReceipt struct {
	ReceiptID         string   `json:"receipt_id"`
	EventID           string   `json:"event_id"`
	DeletedFacts      int      `json:"deleted_facts"`
	DeletedEpisodes   int      `json:"deleted_episodes"`
	DeletedVectors    int      `json:"deleted_vectors"`
	RebuiltPeriods    []string `json:"rebuilt_periods"`
	DeletedVaultFiles []string `json:"deleted_vault_files"`
	CreatedAt         int64    `json:"created_at"`
}

// LongTermStore manages the v0.2.0 10-year immutable event log, time-aware facts,
// fractal episodes, and zero-CGO FTS5/int8 hybrid index.
type LongTermStore struct {
	db       *sql.DB
	now      func() time.Time
	embedder Embedder

	secretMu   sync.Mutex
	hmacSecret []byte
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

func (s *LongTermStore) deviceHMACSecret(ctx context.Context) ([]byte, error) {
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	if len(s.hmacSecret) > 0 {
		return s.hmacSecret, nil
	}
	var hexKey string
	err := s.db.QueryRowContext(ctx, `SELECT meta_value FROM memory_meta WHERE meta_key = 'device_hmac_secret'`).Scan(&hexKey)
	if err == nil && hexKey != "" {
		if raw, derr := hex.DecodeString(strings.TrimSpace(hexKey)); derr == nil && len(raw) >= 16 {
			s.hmacSecret = raw
			return raw, nil
		}
	}
	buf := make([]byte, 32)
	if _, rerr := rand.Read(buf); rerr != nil {
		return nil, rerr
	}
	encoded := hex.EncodeToString(buf)
	_, _ = s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory_meta(meta_key, meta_value, updated_at) VALUES('device_hmac_secret', ?, ?)`,
		encoded, s.now().Unix(),
	)
	// Re-read in case another handle won the race.
	if err := s.db.QueryRowContext(ctx, `SELECT meta_value FROM memory_meta WHERE meta_key = 'device_hmac_secret'`).Scan(&hexKey); err == nil && hexKey != "" {
		if raw, derr := hex.DecodeString(strings.TrimSpace(hexKey)); derr == nil && len(raw) >= 16 {
			s.hmacSecret = raw
			return raw, nil
		}
	}
	s.hmacSecret = buf
	return buf, nil
}

// ChainHMACKeyHex returns the hex-encoded device_hmac_secret used to compute
// memory_events HMAC payload hashes. Intended strictly for authenticated
// same-owner brain-to-replica replication, never for portable third-party exports.
func (s *LongTermStore) ChainHMACKeyHex(ctx context.Context) (string, error) {
	raw, err := s.deviceHMACSecret(ctx)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// AdoptChainHMACKeyHex installs the primary brain's HMAC verification key on a
// replica whose local memory_events log is empty (or already holds the same key)
// so VerifyChain can verify every replicated event's HMAC payload hash locally.
func (s *LongTermStore) AdoptChainHMACKeyHex(ctx context.Context, hexKey string) error {
	hexKey = strings.TrimSpace(hexKey)
	if hexKey == "" {
		return nil
	}
	raw, err := hex.DecodeString(hexKey)
	if err != nil || len(raw) < 16 {
		return fmt.Errorf("memory: invalid chain hmac key")
	}
	s.secretMu.Lock()
	defer s.secretMu.Unlock()

	var existing string
	_ = s.db.QueryRowContext(ctx, `SELECT meta_value FROM memory_meta WHERE meta_key = 'device_hmac_secret'`).Scan(&existing)
	if strings.EqualFold(strings.TrimSpace(existing), hexKey) {
		s.hmacSecret = raw
		return nil
	}
	var evCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events`).Scan(&evCount); err != nil {
		return err
	}
	if evCount > 0 && strings.TrimSpace(existing) != "" {
		// Never silently overwrite an existing non-empty local chain's secret;
		// split-brain reconciliation must archive the divergent tail first.
		return fmt.Errorf("memory: cannot replace hmac secret while local memory_events is non-empty")
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO memory_meta(meta_key, meta_value, updated_at) VALUES('device_hmac_secret', ?, ?)
		 ON CONFLICT(meta_key) DO UPDATE SET meta_value = excluded.meta_value, updated_at = excluded.updated_at`,
		hexKey, s.now().Unix(),
	); err != nil {
		return err
	}
	s.hmacSecret = raw
	return nil
}

func computePayloadHash(payload string) string {
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

func computeHMACPayloadHash(secret []byte, payload string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(payload))
	return "hmac:" + hex.EncodeToString(mac.Sum(nil))
}

func computeChainHash(eventID, prevHash, payloadHash string, createdAt int64) string {
	raw := fmt.Sprintf("%s|%s|%s|%d", eventID, prevHash, payloadHash, createdAt)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// EventInput describes one episodic event with explicit provenance.
type EventInput struct {
	Kind           string
	Scope          string
	Subject        string
	ProvenanceTier string
	Origin         OriginClass
	Session        SessionKind
	Payload        map[string]any
}

// AppendEvent appends an immutable hash-chained event using HMAC(device_secret, payload)
// so tombstoned payload hashes cannot be dictionary-reversed. S0 secrets are rejected.
// The origin is inferred from the kind: quick captures and conversation turns carry
// the owner's own words; everything else is agent-derived.
func (s *LongTermStore) AppendEvent(ctx context.Context, kind, scope, provenanceTier, payloadJSON string) (MemoryEvent, error) {
	origin := OriginAgent
	switch kind {
	case "quick_capture", "conversation.turn":
		origin = OriginOwner
	}
	return s.appendEvent(ctx, kind, scope, "", provenanceTier, origin, SessionInteractive, payloadJSON)
}

// AppendEventWithOrigin appends an event whose provenance the caller states.
// Origin, session kind and subject are written into the payload JSON, so the
// HMAC payload hash and therefore the whole hash chain cover them, and are
// also stored as columns for the promotion gate and retrieval.
func (s *LongTermStore) AppendEventWithOrigin(ctx context.Context, in EventInput) (MemoryEvent, error) {
	payload := make(map[string]any, len(in.Payload)+3)
	for k, v := range in.Payload {
		payload[k] = v
	}
	origin := in.Origin
	if origin == "" {
		origin = OriginAgent
	}
	session := in.Session
	if session == "" {
		session = SessionInteractive
	}
	payload["origin_class"] = string(origin)
	payload["session_kind"] = string(session)
	if strings.TrimSpace(in.Subject) != "" {
		payload["subject"] = in.Subject
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return MemoryEvent{}, err
	}
	return s.appendEvent(ctx, in.Kind, in.Scope, in.Subject, in.ProvenanceTier, origin, session, string(raw))
}

func (s *LongTermStore) appendEvent(ctx context.Context, kind, scope, subject, provenanceTier string, origin OriginClass, session SessionKind, payloadJSON string) (MemoryEvent, error) {
	if security.ClassifySensitivity(payloadJSON) == security.SensitivityS0 {
		return MemoryEvent{}, security.ErrS0Blocked
	}
	if strings.TrimSpace(scope) == "" {
		scope = "user"
	}
	if strings.TrimSpace(provenanceTier) == "" {
		provenanceTier = "user_direct"
	}
	secret, err := s.deviceHMACSecret(ctx)
	if err != nil {
		return MemoryEvent{}, err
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
		PayloadHash:    computeHMACPayloadHash(secret, payloadJSON),
		Kind:           strings.TrimSpace(kind),
		Scope:          scope,
		ProvenanceTier: provenanceTier,
		PayloadJSON:    payloadJSON,
		CreatedAt:      now,
	}
	ev.ChainHash = computeChainHash(ev.EventID, ev.PrevHash, ev.PayloadHash, ev.CreatedAt)

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_events(event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at, origin_class, session_kind, subject)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
		ev.EventID, ev.Seq, ev.PrevHash, ev.PayloadHash, ev.ChainHash,
		ev.Kind, ev.Scope, ev.ProvenanceTier, ev.PayloadJSON, ev.CreatedAt,
		string(origin), string(session), subject,
	); err != nil {
		return MemoryEvent{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'event', ?, ?)`,
		ev.EventID, ev.Scope, PreTokenizeFTS(payloadJSON),
	); err != nil {
		return MemoryEvent{}, err
	}
	// privacy boundary: only S2 event payloads are vectorized.
	if s.embedder != nil && security.ClassifySensitivity(payloadJSON) == security.SensitivityS2 {
		if vec, verr := s.embedder.EmbedInt8(ctx, truncateRunes(payloadJSON, 2000)); verr == nil && len(vec) > 0 {
			_, _ = tx.ExecContext(ctx,
				`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
				 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
				ev.EventID, s.embedder.ModelTag(), len(vec), vec, now,
			)
		}
	}
	if err := tx.Commit(); err != nil {
		return MemoryEvent{}, err
	}
	return ev, nil
}

// ForgetEvent performs cascaded true deletion (convenience wrapper over ForgetEventCascade).
func (s *LongTermStore) ForgetEvent(ctx context.Context, eventID string) error {
	_, err := s.ForgetEventCascade(ctx, eventID, nil, nil)
	return err
}

// ForgetEventCascade performs true cryptographic deletion with full cascade:
//   - Wipes payload_json and marks deleted_at while preserving HMAC chain integrity
//   - Removes derived memory_fts and memory_vectors rows
//   - Purges affected episodes, removes engine-authored vault files, and rebuilds
//     affected fractal summaries without the forgotten event
//   - Persists an auditable DeletionReceipt in memory_deletion_receipts.
func (s *LongTermStore) ForgetEventCascade(ctx context.Context, eventID string, vault *Vault, mounts []VaultMount) (DeletionReceipt, error) {
	eventID = strings.TrimSpace(eventID)
	now := s.now().Unix()

	var evCreated int64
	var evPayload string
	if err := s.db.QueryRowContext(ctx, `SELECT created_at, payload_json FROM memory_events WHERE event_id = ?`, eventID).Scan(&evCreated, &evPayload); err != nil {
		return DeletionReceipt{}, err
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE memory_events SET payload_json = '', deleted_at = ? WHERE event_id = ?`, now, eventID)
	if err != nil {
		return DeletionReceipt{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return DeletionReceipt{}, sql.ErrNoRows
	}

	receipt := DeletionReceipt{
		ReceiptID:         "del-" + uuid.NewString(),
		EventID:           eventID,
		RebuiltPeriods:    []string{},
		DeletedVaultFiles: []string{},
		CreatedAt:         now,
	}

	if r, err := s.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, eventID); err == nil {
		_ = r
	}
	if r, err := s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, eventID); err == nil {
		if n, _ := r.RowsAffected(); n > 0 {
			receipt.DeletedVectors += int(n)
		}
	}

	// Cascade to any episodes referencing eventID or covering the event's fractal periods.
	dayKey := time.Unix(evCreated, 0).UTC().Format("2006-01-02")
	type epTarget struct {
		id, gran, period, vaultPath string
	}
	var targets []epTarget
	if rows, qerr := s.db.QueryContext(ctx,
		`SELECT episode_id, granularity, period_key, vault_path
		 FROM memory_episodes
		 WHERE source_event_ids LIKE ? OR (granularity = 'daily' AND period_key = ?)`,
		"%"+eventID+"%", dayKey,
	); qerr == nil {
		for rows.Next() {
			var t epTarget
			if rows.Scan(&t.id, &t.gran, &t.period, &t.vaultPath) == nil {
				targets = append(targets, t)
			}
		}
		_ = rows.Close()
	}

	rebuiltSet := make(map[string]bool)
	for _, t := range targets {
		if r, err := s.db.ExecContext(ctx, `DELETE FROM memory_episodes WHERE episode_id = ?`, t.id); err == nil {
			if n, _ := r.RowsAffected(); n > 0 {
				receipt.DeletedEpisodes += int(n)
			}
		}
		_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, t.id)
		if r, err := s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, t.id); err == nil {
			if n, _ := r.RowsAffected(); n > 0 {
				receipt.DeletedVectors += int(n)
			}
		}
		if vp := strings.TrimSpace(t.vaultPath); vp != "" && s.isEngineManagedPath(vp, vault, mounts) {
			if os.Remove(vp) == nil {
				receipt.DeletedVaultFiles = append(receipt.DeletedVaultFiles, vp)
				if vault != nil {
					RecordVaultDeletionTombstone(ctx, s.db, vault.Root(), vp, now)
				}
			}
		}
		if vault != nil && (t.gran == "daily" || t.gran == "weekly" || t.gran == "monthly" || t.gran == "yearly") {
			key := t.gran + ":" + t.period
			if !rebuiltSet[key] {
				rebuiltSet[key] = true
				fc := NewFractalCompactor(s.db, vault, nil, "")
				if _, rerr := fc.RebuildPeriod(ctx, t.gran, t.period); rerr == nil {
					receipt.RebuiltPeriods = append(receipt.RebuiltPeriods, key)
				}
			}
		}
	}

	// Persist deletion receipt for auditability.
	rebuiltJSON, _ := json.Marshal(receipt.RebuiltPeriods)
	filesJSON, _ := json.Marshal(receipt.DeletedVaultFiles)
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO memory_deletion_receipts(receipt_id, event_id, deleted_facts, deleted_episodes, deleted_vectors, rebuilt_periods, deleted_vault_files, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		receipt.ReceiptID, receipt.EventID, receipt.DeletedFacts, receipt.DeletedEpisodes,
		receipt.DeletedVectors, string(rebuiltJSON), string(filesJSON), receipt.CreatedAt,
	)
	return receipt, nil
}

func (s *LongTermStore) isEngineManagedPath(target string, vault *Vault, mounts []VaultMount) bool {
	absTarget, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return false
	}
	checkUnder := func(root string) bool {
		if strings.TrimSpace(root) == "" {
			return false
		}
		absRoot, err := filepath.Abs(filepath.Clean(root))
		if err != nil {
			return false
		}
		rel, err := filepath.Rel(absRoot, absTarget)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if vault != nil && checkUnder(filepath.Join(vault.Root(), "episodes")) {
		return true
	}
	for _, m := range mounts {
		if m.Mode == "read_write" && checkUnder(m.Path) {
			return true
		}
	}
	return false
}

// VerifyChain validates the entire memory_events hash chain (supporting both
// HMAC-SHA256 payload hashes and legacy plain SHA-256 hashes, plus tombstones).
func (s *LongTermStore) VerifyChain(ctx context.Context) (int, error) {
	secret, _ := s.deviceHMACSecret(ctx)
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
		if ev.DeletedAt == 0 {
			if strings.HasPrefix(ev.PayloadHash, "hmac:") {
				if computeHMACPayloadHash(secret, ev.PayloadJSON) != ev.PayloadHash {
					return count, fmt.Errorf("memory_events seq %d hmac payload tampered", ev.Seq)
				}
			} else if computePayloadHash(ev.PayloadJSON) != ev.PayloadHash {
				return count, fmt.Errorf("memory_events seq %d payload tampered", ev.Seq)
			}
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
		// Clean up FTS5 and vector rows for facts being superseded so stale
		// entries do not crowd out top-K retrieval over a 10-year horizon.
		var staleIDs []string
		if srows, serr := tx.QueryContext(ctx,
			`SELECT fact_id FROM memory_facts WHERE scope = ? AND attr_key = ? AND valid_to = 0`,
			f.Scope, f.AttrKey,
		); serr == nil {
			for srows.Next() {
				var sid string
				if srows.Scan(&sid) == nil {
					staleIDs = append(staleIDs, sid)
				}
			}
			_ = srows.Close()
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_facts SET valid_to = ?, superseded_by = ?, updated_at = ?
			 WHERE scope = ? AND attr_key = ? AND valid_to = 0`,
			now, f.FactID, now, f.Scope, f.AttrKey,
		); err != nil {
			return LongTermFact{}, err
		}
		for _, sid := range staleIDs {
			_, _ = tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, sid)
			_, _ = tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, sid)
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
	// privacy boundary: vectorization is enabled strictly for S2 content;
	// S1 PII (phones, emails) stays local in SQLite/FTS5 and NEVER enters memory_vectors.
	if s.embedder != nil && security.ClassifySensitivity(f.Content) == security.SensitivityS2 {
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
	// privacy boundary: S1 PII episodes NEVER enter memory_vectors.
	if s.embedder != nil && security.ClassifySensitivity(ep.Summary) == security.SensitivityS2 {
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
			if security.ClassifySensitivity(it.text) != security.SensitivityS2 {
				continue
			}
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
			if security.ClassifySensitivity(it.text) != security.SensitivityS2 {
				continue
			}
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

	nowUnix := s.now().Unix()
	hits := make([]SearchHit, 0, len(byID))
	for _, c := range byID {
		content, ts := s.lookupDocContentAndTime(ctx, c.id)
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
		if ts > 0 && nowUnix >= ts {
			ageDays := float64(nowUnix-ts) / 86400.0
			// Gentle recency tie-breaker: newest facts get up to +0.003 without
			// ever overriding strong lexical or semantic matches from years ago.
			score += 0.003 / (1.0 + ageDays/90.0)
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

func (s *LongTermStore) lookupDocContentAndTime(ctx context.Context, docID string) (string, int64) {
	// Since V92 the FTS index says what kind of document an id names; before
	// that every row was a fact or an episode, so the prefix and fact-first
	// fallback below still covers legacy indexes.
	var kind string
	if err := s.db.QueryRowContext(ctx, `SELECT kind FROM memory_fts WHERE doc_id = ? LIMIT 1`, docID).Scan(&kind); err == nil {
		switch kind {
		case "event":
			var content string
			var ts int64
			_ = s.db.QueryRowContext(ctx,
				`SELECT payload_json, created_at FROM memory_events WHERE event_id = ? AND deleted_at = 0`, docID).Scan(&content, &ts)
			return content, ts
		case "entry":
			var content string
			var observed, updated int64
			_ = s.db.QueryRowContext(ctx,
				`SELECT content, observed_at, updated_at FROM memory_entries WHERE entry_id = ? AND status = 'active'`, docID).Scan(&content, &observed, &updated)
			if observed == 0 {
				observed = updated
			}
			return content, observed
		case "episode":
			var content string
			var ts int64
			_ = s.db.QueryRowContext(ctx, `SELECT summary, created_at FROM memory_episodes WHERE episode_id = ?`, docID).Scan(&content, &ts)
			return content, ts
		case "fact":
			var content string
			var ts int64
			_ = s.db.QueryRowContext(ctx, `SELECT content, updated_at FROM memory_facts WHERE fact_id = ? AND valid_to = 0`, docID).Scan(&content, &ts)
			return content, ts
		}
	}

	var content string
	var ts int64
	if strings.HasPrefix(docID, "ep-") {
		_ = s.db.QueryRowContext(ctx, `SELECT summary, created_at FROM memory_episodes WHERE episode_id = ?`, docID).Scan(&content, &ts)
		return content, ts
	}
	_ = s.db.QueryRowContext(ctx, `SELECT content, updated_at FROM memory_facts WHERE fact_id = ? AND valid_to = 0`, docID).Scan(&content, &ts)
	if content == "" {
		// Defensive fallback in case an episode ID did not carry the "ep-" prefix.
		_ = s.db.QueryRowContext(ctx, `SELECT summary, created_at FROM memory_episodes WHERE episode_id = ?`, docID).Scan(&content, &ts)
	}
	return content, ts
}

// FactCategory maps any fact's scope and attribute key into one of the four
// user-facing organized groups: "about", "preferences", "projects", or "events".
func FactCategory(scope, attrKey string) string {
	sc := strings.ToLower(strings.TrimSpace(scope))
	ak := strings.ToLower(strings.TrimSpace(attrKey))
	if strings.HasPrefix(sc, "project:") ||
		strings.HasPrefix(ak, "project:") || strings.HasPrefix(ak, "project.") ||
		strings.HasPrefix(ak, "environment:") || strings.HasPrefix(ak, "environment.") ||
		strings.HasPrefix(ak, "build.") || strings.HasPrefix(ak, "test.") {
		return "projects"
	}
	if strings.HasPrefix(ak, "preference:") || strings.HasPrefix(ak, "preference.") ||
		strings.HasPrefix(ak, "style.") || strings.HasPrefix(ak, "convention:") ||
		strings.HasPrefix(ak, "convention.") || strings.HasPrefix(ak, "taste.") ||
		strings.HasPrefix(ak, "proactive.") || strings.HasPrefix(ak, "code.") ||
		strings.Contains(ak, "preference") {
		return "preferences"
	}
	if strings.HasPrefix(ak, "identity:") || strings.HasPrefix(ak, "identity.") ||
		strings.HasPrefix(ak, "personal:") || strings.HasPrefix(ak, "personal.") ||
		strings.HasPrefix(ak, "user.") {
		return "about"
	}
	return "events"
}

// ListActiveFacts returns currently valid (non-superseded) facts, newest first.
// Empty scope returns facts across all scopes.
func (s *LongTermStore) ListActiveFacts(ctx context.Context, scope string, limit int) ([]LongTermFact, error) {
	if limit <= 0 {
		limit = 200
	}
	var rows *sql.Rows
	var err error
	if sc := strings.TrimSpace(scope); sc != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, updated_at
			 FROM memory_facts WHERE valid_to = 0 AND scope = ?
			 ORDER BY updated_at DESC LIMIT ?`, sc, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, updated_at
			 FROM memory_facts WHERE valid_to = 0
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

// GetFact fetches a single active fact by ID.
func (s *LongTermStore) GetFact(ctx context.Context, factID string) (LongTermFact, error) {
	var f LongTermFact
	var sh int
	err := s.db.QueryRowContext(ctx,
		`SELECT fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, updated_at
		 FROM memory_facts WHERE fact_id = ? AND valid_to = 0`, strings.TrimSpace(factID),
	).Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ValidTo, &f.SupersededBy, &f.ProvenanceTier, &sh, &f.UpdatedAt)
	f.ShareableToAgents = sh != 0
	return f, err
}

// UpdateFactContent replaces an active fact's content cleanly: S0-checked,
// preserving temporal supersede lineage and refreshing FTS5 + vector indices.
func (s *LongTermStore) UpdateFactContent(ctx context.Context, factID, content string) (LongTermFact, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return LongTermFact{}, errors.New("memory: fact content must not be empty")
	}
	if security.ClassifySensitivity(content) == security.SensitivityS0 {
		return LongTermFact{}, security.ErrS0Blocked
	}
	existing, err := s.GetFact(ctx, factID)
	if err != nil {
		return LongTermFact{}, err
	}
	if existing.AttrKey != "" {
		return s.UpsertFact(ctx, LongTermFact{
			Scope:             existing.Scope,
			AttrKey:           existing.AttrKey,
			Content:           content,
			Confidence:        0.95,
			ProvenanceTier:    "user_direct",
			ShareableToAgents: existing.ShareableToAgents,
		})
	}
	// Keyless fact: retire the old row explicitly and insert a replacement.
	next, err := s.UpsertFact(ctx, LongTermFact{
		Scope:             existing.Scope,
		AttrKey:           "",
		Content:           content,
		Confidence:        0.95,
		ProvenanceTier:    "user_direct",
		ShareableToAgents: existing.ShareableToAgents,
	})
	if err != nil {
		return LongTermFact{}, err
	}
	now := s.now().Unix()
	_, _ = s.db.ExecContext(ctx,
		`UPDATE memory_facts SET valid_to = ?, superseded_by = ?, updated_at = ? WHERE fact_id = ?`,
		now, next.FactID, now, existing.FactID,
	)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, existing.FactID)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, existing.FactID)
	return next, nil
}

// ForgetFact permanently deletes a fact and its derived FTS5/vector rows.
func (s *LongTermStore) ForgetFact(ctx context.Context, factID string) error {
	id := strings.TrimSpace(factID)
	if id == "" {
		return sql.ErrNoRows
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM memory_facts WHERE fact_id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	_, _ = tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, id)
	_, _ = tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, id)
	_, _ = tx.ExecContext(ctx,
		`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES('fact', ?, ?)
		 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = excluded.deleted_at`,
		id, s.now().Unix(),
	)
	return tx.Commit()
}

// ForgetFactsMatching removes active facts whose content contains needle
// (case-insensitive substring match). Used to keep Hermes memory_remove and
// SQLite LongTermStore in sync.
func (s *LongTermStore) ForgetFactsMatching(ctx context.Context, needle string) (int, error) {
	needle = strings.ToLower(strings.TrimSpace(needle))
	if len([]rune(needle)) < 2 {
		return 0, nil
	}
	facts, err := s.ListActiveFacts(ctx, "", 500)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, f := range facts {
		if strings.Contains(strings.ToLower(f.Content), needle) {
			if err := s.ForgetFact(ctx, f.FactID); err == nil {
				removed++
			}
		}
	}
	return removed, nil
}

// ForgetEpisode permanently deletes an episode/capture and its derived index rows.
func (s *LongTermStore) ForgetEpisode(ctx context.Context, episodeID string) error {
	id := strings.TrimSpace(episodeID)
	if id == "" {
		return sql.ErrNoRows
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM memory_episodes WHERE episode_id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	_, _ = tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, id)
	_, _ = tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, id)
	_, _ = tx.ExecContext(ctx,
		`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES('episode', ?, ?)
		 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = excluded.deleted_at`,
		id, s.now().Unix(),
	)
	return tx.Commit()
}

// ListShareableFacts returns ONLY active non-project facts explicitly marked
// shareable_to_agents=1 (global working habits/taste) plus active facts belonging
// strictly to projectScope. Private personal facts and sibling project:<other>
// facts NEVER cross this boundary (cross-project memory isolation).
func (s *LongTermStore) ListShareableFacts(ctx context.Context, projectScope string, limit int) ([]LongTermFact, error) {
	if limit <= 0 {
		limit = 20
	}
	var rows *sql.Rows
	var err error
	if sc := strings.TrimSpace(projectScope); sc != "" {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, updated_at
			 FROM memory_facts
			 WHERE valid_to = 0 AND ((shareable_to_agents = 1 AND scope NOT LIKE 'project:%') OR scope = ?)
			 ORDER BY updated_at DESC LIMIT ?`, sc, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, updated_at
			 FROM memory_facts
			 WHERE valid_to = 0 AND shareable_to_agents = 1 AND scope NOT LIKE 'project:%'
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
