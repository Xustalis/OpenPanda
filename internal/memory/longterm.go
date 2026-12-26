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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/util"
	"github.com/google/uuid"
)

// MemoryEvent is one immutable append-only row in memory_events.
type MemoryEvent struct {
	EventID        string     `json:"event_id"`
	Seq            int64      `json:"seq"`
	PrevHash       string     `json:"prev_hash"`
	PayloadHash    string     `json:"payload_hash"`
	ChainHash      string     `json:"chain_hash"`
	Kind           string     `json:"kind"`
	Scope          string     `json:"scope"`
	ProvenanceTier string     `json:"provenance_tier"`
	PayloadJSON    string     `json:"payload_json"`
	DeletedAt      int64      `json:"deleted_at,omitempty"`
	CreatedAt      int64      `json:"created_at"`
	OriginClass    string     `json:"origin_class,omitempty"`
	SessionKind    string     `json:"session_kind,omitempty"`
	Subject        string     `json:"subject,omitempty"`
	Visibility     Visibility `json:"visibility,omitempty"`
}

// LongTermFact is one time-aware structured fact in memory_facts.
type LongTermFact struct {
	FactID            string     `json:"fact_id"`
	Scope             string     `json:"scope"`
	AttrKey           string     `json:"attr_key"`
	Content           string     `json:"content"`
	Confidence        float64    `json:"confidence"`
	ValidFrom         int64      `json:"valid_from"`
	ValidTo           int64      `json:"valid_to,omitempty"`
	SupersededBy      string     `json:"superseded_by,omitempty"`
	ProvenanceTier    string     `json:"provenance_tier"`
	ShareableToAgents bool       `json:"shareable_to_agents"`
	Visibility        Visibility `json:"visibility,omitempty"`
	UpdatedAt         int64      `json:"updated_at"`
}

// Episode is one fractal journal or instant quick-capture entry in memory_episodes.
type Episode struct {
	EpisodeID       string     `json:"episode_id"`
	Granularity     string     `json:"granularity"` // "capture" | "daily" | "weekly" | "monthly" | "yearly"
	PeriodKey       string     `json:"period_key"`
	VaultPath       string     `json:"vault_path,omitempty"`
	Valence         float64    `json:"valence,omitempty"`
	LinkedIntentIDs string     `json:"linked_intent_ids,omitempty"`
	Summary         string     `json:"summary"`
	SourceEventIDs  string     `json:"source_event_ids,omitempty"`
	GeneratorModel  string     `json:"generator_model,omitempty"`
	Visibility      Visibility `json:"visibility,omitempty"`
	CreatedAt       int64      `json:"created_at"`
}

// SearchHit is one ranked retrieval result from the hybrid search.
type SearchHit struct {
	DocID      string  `json:"doc_id"`
	Scope      string  `json:"scope"`
	Content    string  `json:"content"`
	Score      float64 `json:"score"`
	Kind       string  `json:"kind,omitempty"`
	Subject    string  `json:"subject,omitempty"`
	Importance int     `json:"importance,omitempty"`
	AgeDays    float64 `json:"age_days,omitempty"`
	// Rel is relevance before decay and importance; Sem and KW are the
	// semantic and normalized keyword components it was built from.
	Rel float64 `json:"rel,omitempty"`
	Sem float64 `json:"sem,omitempty"`
	KW  float64 `json:"kw,omitempty"`
}

// ImportLineage records where an imported event came from and the chain
// hashes it carried there. An import re-chains events under the importing
// device's own key, so the original hashes are kept as evidence only.
type ImportLineage struct {
	EventID             string `json:"event_id"`
	ImportedFrom        string `json:"imported_from"`
	OriginalChainHash   string `json:"original_chain_hash"`
	OriginalPayloadHash string `json:"original_payload_hash"`
	ImportedAt          int64  `json:"imported_at"`
}

// ExportBundle is the open portable backup format for `panda memory export|import`.
type ExportBundle struct {
	Version    string          `json:"version"`
	ExportedAt int64           `json:"exported_at"`
	Events     []MemoryEvent   `json:"events"`
	Entries    []Entry         `json:"entries,omitempty"`
	Facts      []LongTermFact  `json:"facts"`
	Episodes   []Episode       `json:"episodes"`
	Lineage    []ImportLineage `json:"lineage,omitempty"`
}

// BundleImportReport counts what one bundle import actually added.
type BundleImportReport struct {
	Events   int `json:"events"`
	Entries  int `json:"entries"`
	Episodes int `json:"episodes"`
	Facts    int `json:"facts"`
}

// DeletionReceipt is the auditable proof of a cascaded true deletion.
type DeletionReceipt struct {
	ReceiptID         string   `json:"receipt_id"`
	EventID           string   `json:"event_id"`
	DeletedFacts      int      `json:"deleted_facts"`
	DeletedEntries    int      `json:"deleted_entries"`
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
	// primary overrides the process-wide primary-brain check (see primary.go).
	primary atomic.Value

	// vecCompares counts exact cosine comparisons for the latency budget tests.
	vecCompares atomic.Int64

	externalMu        sync.RWMutex
	externalResolvers map[string]ExternalResolver

	secretMu   sync.Mutex
	hmacSecret []byte
}

var (
	defaultEmbedderMu sync.RWMutex
	defaultEmbedder   Embedder
)

// SetDefaultEmbedder configures the process-wide runtime embedder inherited by
// NewLongTermStore so every store reads and writes one vector space. Passing
// nil restores the deterministic LocalSemanticEmbedder fallback.
func SetDefaultEmbedder(e Embedder) {
	defaultEmbedderMu.Lock()
	defaultEmbedder = e
	defaultEmbedderMu.Unlock()
}

func currentDefaultEmbedder() Embedder {
	defaultEmbedderMu.RLock()
	e := defaultEmbedder
	defaultEmbedderMu.RUnlock()
	if e != nil {
		return e
	}
	return NewLocalSemanticEmbedder()
}

func NewLongTermStore(db *sql.DB) *LongTermStore {
	return &LongTermStore{
		db:       db,
		now:      time.Now,
		embedder: currentDefaultEmbedder(),
	}
}

// WithEmbedder overrides the default local zero-CGO int8 semantic embedder.
func (s *LongTermStore) WithEmbedder(e Embedder) *LongTermStore {
	if e != nil {
		s.embedder = e
	}
	return s
}

// EmbedderModelTag returns the active embedder's model tag, or "" if unset.
func (s *LongTermStore) EmbedderModelTag() string {
	if s == nil || s.embedder == nil {
		return ""
	}
	return s.embedder.ModelTag()
}

// SameDB reports whether this store reads and writes db.
func (s *LongTermStore) SameDB(db *sql.DB) bool {
	return s != nil && db != nil && s.db == db
}

func (s *LongTermStore) deviceHMACSecret(ctx context.Context) ([]byte, error) {
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	if len(s.hmacSecret) > 0 {
		return s.hmacSecret, nil
	}
	key, err := readOrCreateChainKey(ctx, s.db, s.now().Unix())
	if err == nil {
		s.hmacSecret = key
	}
	return key, err
}

type eventWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// A key first written inside an undo transaction must never enter a process
// cache before commit. Always use the winner of the insert race.
func readOrCreateChainKey(ctx context.Context, db eventWriter, now int64) ([]byte, error) {
	const lookup = `SELECT meta_value FROM memory_meta WHERE meta_key = 'device_hmac_secret'`
	var hexKey string
	err := db.QueryRowContext(ctx, lookup).Scan(&hexKey)
	if errors.Is(err, sql.ErrNoRows) {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO memory_meta(meta_key, meta_value, updated_at) VALUES('device_hmac_secret', ?, ?)`, hex.EncodeToString(buf), now); err != nil {
			return nil, err
		}
		err = db.QueryRowContext(ctx, lookup).Scan(&hexKey)
	}
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(key) < 16 {
		return nil, errors.New("memory: invalid event chain key")
	}
	return key, nil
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
func embedEventProvenance(payloadJSON string, origin OriginClass, session SessionKind, subject string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &m); err != nil || m == nil {
		return payloadJSON
	}
	if _, ok := m["origin_class"]; !ok {
		m["origin_class"] = string(origin)
	}
	if _, ok := m["session_kind"]; !ok {
		m["session_kind"] = string(session)
	}
	if strings.TrimSpace(subject) != "" {
		if _, ok := m["subject"]; !ok {
			m["subject"] = subject
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return payloadJSON
	}
	return string(raw)
}

func (s *LongTermStore) AppendEvent(ctx context.Context, kind, scope, provenanceTier, payloadJSON string) (MemoryEvent, error) {
	origin := OriginAgent
	switch kind {
	case "quick_capture", "conversation.turn":
		origin = OriginOwner
	}
	wrapped := embedEventProvenance(payloadJSON, origin, SessionInteractive, "")
	return s.appendEvent(ctx, "", kind, scope, "", provenanceTier, origin, SessionInteractive, wrapped)
}

// AppendEventWithOrigin appends an event whose provenance the caller states.
// Origin, session kind and subject are written into the payload JSON, so the
// HMAC payload hash and therefore the whole hash chain cover them, and are
// also stored as columns for the promotion gate and retrieval.
func (s *LongTermStore) AppendEventWithOrigin(ctx context.Context, in EventInput) (MemoryEvent, error) {
	raw, origin, session, err := eventPayload(in)
	if err != nil {
		return MemoryEvent{}, err
	}
	return s.appendEvent(ctx, "", in.Kind, in.Scope, in.Subject, in.ProvenanceTier, origin, session, raw)
}

// eventPayload renders the payload JSON an event is stored with: the caller's
// fields plus the provenance, which the hash chain therefore covers.
func eventPayload(in EventInput) (string, OriginClass, SessionKind, error) {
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
		return "", "", "", err
	}
	return string(raw), origin, session, nil
}

// EnqueueOutboxEvent queues an episodic write on a replica under an
// idempotency key. The primary applies it through ApplyOutboxOnPrimary. An
// empty key gets a fresh event id.
func (s *LongTermStore) EnqueueOutboxEvent(ctx context.Context, idempotencyKey string, in EventInput) error {
	raw, origin, session, err := eventPayload(in)
	if err != nil {
		return err
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		idempotencyKey = uuid.NewString()
	}
	return enqueueOutboxEvent(ctx, s.db, idempotencyKey, in.Kind, in.Scope, in.Subject, in.ProvenanceTier, origin, session, raw, s.now().Unix())
}

// outboxEvent is the envelope an 'event' outbox row carries: everything the
// primary needs to append the event as its replica wrote it.
type outboxEvent struct {
	EventID        string `json:"event_id"`
	Kind           string `json:"kind"`
	Scope          string `json:"scope"`
	Subject        string `json:"subject"`
	ProvenanceTier string `json:"provenance_tier"`
	OriginClass    string `json:"origin_class"`
	SessionKind    string `json:"session_kind"`
	Payload        string `json:"payload"`
	CreatedAt      int64  `json:"created_at"`
}

func outboxEventKey(eventID string) string { return "ev:" + eventID }

func enqueueOutboxEvent(ctx context.Context, db eventWriter, eventID, kind, scope, subject, provenanceTier string, origin OriginClass, session SessionKind, payloadJSON string, createdAt int64) error {
	row, err := json.Marshal(outboxEvent{
		EventID: eventID, Kind: kind, Scope: scope, Subject: subject, ProvenanceTier: provenanceTier,
		OriginClass: string(origin), SessionKind: string(session), Payload: payloadJSON, CreatedAt: createdAt,
	})
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory_sync_outbox(idempotency_key, op_kind, payload_json, created_at, flushed_at)
		 VALUES(?, 'event', ?, ?, 0)`,
		outboxEventKey(eventID), string(row), createdAt)
	return err
}

func (s *LongTermStore) appendEvent(ctx context.Context, eventID, kind, scope, subject, provenanceTier string, origin OriginClass, session SessionKind, payloadJSON string) (MemoryEvent, error) {
	return s.appendEventAt(ctx, eventID, kind, scope, subject, provenanceTier, origin, session, payloadJSON, 0)
}

// appendEventAt is appendEvent with the event's own time: an outbox event
// applied on the primary keeps the moment its replica recorded it, so a
// capture written offline is not dated to the day the primary woke up.
func (s *LongTermStore) appendEventAt(ctx context.Context, eventID, kind, scope, subject, provenanceTier string, origin OriginClass, session SessionKind, payloadJSON string, createdAt int64) (MemoryEvent, error) {
	if security.ClassifySensitivity(payloadJSON) == security.SensitivityS0 {
		return MemoryEvent{}, security.ErrS0Blocked
	}
	if strings.TrimSpace(scope) == "" {
		scope = "user"
	}
	if strings.TrimSpace(provenanceTier) == "" {
		provenanceTier = "user_direct"
	}
	if strings.TrimSpace(eventID) == "" {
		eventID = uuid.NewString()
	}
	// A replica never appends to the chain: the event is queued in the
	// outbox under its own id and applied by the primary, which is the only
	// writer. The local node can still read it before it is flushed.
	if !s.isPrimary() {
		now := s.now().Unix()
		if createdAt > 0 {
			now = createdAt
		}
		if err := enqueueOutboxEvent(ctx, s.db, eventID, kind, scope, subject, provenanceTier, origin, session, payloadJSON, now); err != nil {
			return MemoryEvent{}, err
		}
		return MemoryEvent{
			EventID: eventID, Kind: strings.TrimSpace(kind), Scope: scope, Subject: subject,
			ProvenanceTier: provenanceTier, PayloadJSON: payloadJSON, CreatedAt: now,
			OriginClass: string(origin), SessionKind: string(session),
		}, nil
	}

	secret, err := s.deviceHMACSecret(ctx)
	if err != nil {
		return MemoryEvent{}, err
	}

	evVec := s.precomputeEventVec(ctx, payloadJSON)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return MemoryEvent{}, err
	}
	defer tx.Rollback()

	ev, err := s.insertEventTx(ctx, tx, secret, eventID, kind, scope, subject, provenanceTier, origin, session, payloadJSON, createdAt, evVec)
	if err != nil {
		return MemoryEvent{}, err
	}
	return ev, tx.Commit()
}

// AppendBundleRestoreTx commits the compensating event (or a replica's
// outbox record) together with the restored rows and consumed undo token.
func (s *LongTermStore) AppendBundleRestoreTx(ctx context.Context, tx *sql.Tx, payload string) error {
	if security.ClassifySensitivity(payload) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	id, now := uuid.NewString(), s.now().Unix()
	if !s.isPrimary() {
		return enqueueOutboxEvent(ctx, tx, id, "bundle.restore", "personal", "", "user_confirmed", OriginAgent, SessionInteractive, payload, now)
	}
	key, err := readOrCreateChainKey(ctx, tx, now)
	if err != nil {
		return err
	}
	// Caller holds an open write transaction: never run HTTP embedding here.
	_, err = s.insertEventTx(ctx, tx, key, id, "bundle.restore", "personal", "", "user_confirmed", OriginAgent, SessionInteractive, payload, now, precomputedVec{})
	return err
}

type precomputedVec struct {
	tag string
	vec []byte
}

func (s *LongTermStore) precomputeEmbed(ctx context.Context, text string) precomputedVec {
	if s == nil || s.embedder == nil || strings.TrimSpace(text) == "" {
		return precomputedVec{}
	}
	if vec, err := s.embedder.EmbedInt8(ctx, text); err == nil && len(vec) > 0 {
		return precomputedVec{tag: s.embedder.ModelTag(), vec: vec}
	}
	return precomputedVec{}
}

func (s *LongTermStore) precomputeEventVec(ctx context.Context, payloadJSON string) precomputedVec {
	if s == nil || s.embedder == nil || strings.TrimSpace(payloadJSON) == "" || hasPrivatePayloadMarker(payloadJSON) {
		return precomputedVec{}
	}
	if security.ClassifySensitivity(payloadJSON) != security.SensitivityS2 {
		return precomputedVec{}
	}
	return s.precomputeEmbed(ctx, truncateRunes(payloadJSON, 2000))
}

func (s *LongTermStore) precomputeFactVec(ctx context.Context, f LongTermFact) precomputedVec {
	if s == nil || s.embedder == nil || NormalizeVisibility(f.Visibility) == VisibilityPrivate {
		return precomputedVec{}
	}
	if security.ClassifySensitivity(f.Content) != security.SensitivityS2 ||
		security.ClassifySensitivity(f.AttrKey) != security.SensitivityS2 {
		return precomputedVec{}
	}
	return s.precomputeEmbed(ctx, f.AttrKey+" "+f.Content)
}

func (s *LongTermStore) precomputeEpisodeVec(ctx context.Context, ep Episode) precomputedVec {
	if s == nil || s.embedder == nil || NormalizeVisibility(ep.Visibility) == VisibilityPrivate {
		return precomputedVec{}
	}
	if security.ClassifySensitivity(ep.Summary) != security.SensitivityS2 {
		return precomputedVec{}
	}
	return s.precomputeEmbed(ctx, ep.Summary)
}

func (s *LongTermStore) insertEventTx(ctx context.Context, tx *sql.Tx, secret []byte, eventID, kind, scope, subject, provenanceTier string, origin OriginClass, session SessionKind, payloadJSON string, createdAt int64, evVec precomputedVec) (MemoryEvent, error) {
	var lastSeq int64
	var prevHash string
	err := tx.QueryRowContext(ctx, `SELECT seq, chain_hash FROM memory_events ORDER BY seq DESC LIMIT 1`).Scan(&lastSeq, &prevHash)
	if errors.Is(err, sql.ErrNoRows) {
		lastSeq = 0
		prevHash = "genesis"
	} else if err != nil {
		return MemoryEvent{}, err
	}

	now := s.now().Unix()
	if createdAt > 0 {
		now = createdAt
	}
	vis := VisibilityPersonalCircle
	if hasPrivatePayloadMarker(payloadJSON) {
		vis = VisibilityPrivate
	}
	ev := MemoryEvent{
		EventID:        eventID,
		Seq:            lastSeq + 1,
		PrevHash:       prevHash,
		PayloadHash:    computeHMACPayloadHash(secret, payloadJSON),
		Kind:           strings.TrimSpace(kind),
		Scope:          scope,
		ProvenanceTier: provenanceTier,
		PayloadJSON:    payloadJSON,
		CreatedAt:      now,
		OriginClass:    string(origin),
		SessionKind:    string(session),
		Subject:        subject,
		Visibility:     vis,
	}
	ev.ChainHash = computeChainHash(ev.EventID, ev.PrevHash, ev.PayloadHash, ev.CreatedAt)

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_events(event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at, origin_class, session_kind, subject, visibility)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?)`,
		ev.EventID, ev.Seq, ev.PrevHash, ev.PayloadHash, ev.ChainHash,
		ev.Kind, ev.Scope, ev.ProvenanceTier, ev.PayloadJSON, ev.CreatedAt,
		string(origin), string(session), subject, string(vis),
	); err != nil {
		return MemoryEvent{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'event', ?, ?)`,
		ev.EventID, ev.Scope, PreTokenizeFTS(payloadJSON),
	); err != nil {
		return MemoryEvent{}, err
	}
	// privacy boundary: only S2 non-private event payloads are vectorized.
	if len(evVec.vec) > 0 {
		_, _ = tx.ExecContext(ctx,
			`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
			ev.EventID, evVec.tag, len(evVec.vec), evVec.vec, now,
		)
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

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DeletionReceipt{}, err
	}
	defer tx.Rollback()

	var evCreated int64
	var evPayload string
	var evSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT created_at, payload_json, seq FROM memory_events WHERE event_id = ?`, eventID).Scan(&evCreated, &evPayload, &evSeq); err != nil {
		return DeletionReceipt{}, err
	}

	res, err := tx.ExecContext(ctx,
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

	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, eventID); err != nil {
		return DeletionReceipt{}, err
	}
	r, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, eventID)
	if err != nil {
		return DeletionReceipt{}, err
	}
	if n, _ := r.RowsAffected(); n > 0 {
		receipt.DeletedVectors += int(n)
	}

	// Cascade to the curated entries derived from this event, and take their
	// lines out of the curated files: a true deletion leaves nothing behind.
	// The consolidator anchors a promoted entry to its events as "ev-<seq>",
	// while a caller forgets an event by its id. Both spellings must match, or
	// the curated line survives the event it was derived from. The list is a
	// JSON array, so the quoted anchor is one whole element and "ev-1" cannot
	// match inside "ev-12".
	escEventID := escapeLike(eventID)
	seqAnchor := `%"ev-` + strconv.FormatInt(evSeq, 10) + `"%`
	var deletedEntries []Entry
	rows, qerr := tx.QueryContext(ctx,
		`SELECT `+entryColumns+` FROM memory_entries WHERE source_ids LIKE ? ESCAPE '\' OR source_ids LIKE ? ESCAPE '\'`,
		"%"+escEventID+"%", seqAnchor)
	if qerr != nil {
		return DeletionReceipt{}, qerr
	}
	for rows.Next() {
		e, serr := scanEntry(rows)
		if serr != nil {
			_ = rows.Close()
			return DeletionReceipt{}, serr
		}
		deletedEntries = append(deletedEntries, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return DeletionReceipt{}, err
	}
	_ = rows.Close()

	for _, e := range deletedEntries {
		dr, derr := tx.ExecContext(ctx, `DELETE FROM memory_entries WHERE entry_id = ?`, e.EntryID)
		if derr != nil {
			return DeletionReceipt{}, derr
		}
		if n, _ := dr.RowsAffected(); n > 0 {
			receipt.DeletedEntries += int(n)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, e.EntryID); err != nil {
			return DeletionReceipt{}, err
		}
		vr, verr := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, e.EntryID, triggerVectorDocID(e.EntryID))
		if verr != nil {
			return DeletionReceipt{}, verr
		}
		if n, _ := vr.RowsAffected(); n > 0 {
			receipt.DeletedVectors += int(n)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES('entry', ?, ?)
			 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = excluded.deleted_at`,
			e.EntryID, now); err != nil {
			return DeletionReceipt{}, err
		}
	}

	// Cascade ONLY to episodes that explicitly reference this event (by eventID or ev-<seq>).
	type epTarget struct {
		id, gran, period, vaultPath string
	}
	var targets []epTarget
	epRows, eerr := tx.QueryContext(ctx,
		`SELECT episode_id, granularity, period_key, vault_path
		 FROM memory_episodes
		 WHERE source_event_ids LIKE ? ESCAPE '\' OR source_event_ids LIKE ? ESCAPE '\'`,
		`%"`+escEventID+`"%`, seqAnchor,
	)
	if eerr != nil {
		return DeletionReceipt{}, eerr
	}
	for epRows.Next() {
		var t epTarget
		if err := epRows.Scan(&t.id, &t.gran, &t.period, &t.vaultPath); err != nil {
			_ = epRows.Close()
			return DeletionReceipt{}, err
		}
		targets = append(targets, t)
	}
	if err := epRows.Err(); err != nil {
		_ = epRows.Close()
		return DeletionReceipt{}, err
	}
	_ = epRows.Close()

	for _, t := range targets {
		dr, err := tx.ExecContext(ctx, `DELETE FROM memory_episodes WHERE episode_id = ?`, t.id)
		if err != nil {
			return DeletionReceipt{}, err
		}
		if n, _ := dr.RowsAffected(); n > 0 {
			receipt.DeletedEpisodes += int(n)
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES('episode', ?, ?)
				 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = excluded.deleted_at`,
				t.id, now); err != nil {
				return DeletionReceipt{}, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, t.id); err != nil {
			return DeletionReceipt{}, err
		}
		vr, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, t.id)
		if err != nil {
			return DeletionReceipt{}, err
		}
		if n, _ := vr.RowsAffected(); n > 0 {
			receipt.DeletedVectors += int(n)
		}
	}

	// Commit DB cascade atomically before touching Vault files or running
	// RebuildPeriod (which opens its own transaction).
	if err := tx.Commit(); err != nil {
		return DeletionReceipt{}, err
	}

	if vault != nil && len(deletedEntries) > 0 {
		removeEntryLines(vault, deletedEntries)
	}

	rebuiltSet := make(map[string]bool)
	for _, t := range targets {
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
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO memory_deletion_receipts(receipt_id, event_id, deleted_facts, deleted_episodes, deleted_vectors, rebuilt_periods, deleted_vault_files, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		receipt.ReceiptID, receipt.EventID, receipt.DeletedFacts+receipt.DeletedEntries, receipt.DeletedEpisodes,
		receipt.DeletedVectors, string(rebuiltJSON), string(filesJSON), receipt.CreatedAt,
	); err != nil {
		return DeletionReceipt{}, err
	}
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

func (s *LongTermStore) readChainKey(ctx context.Context) ([]byte, error) {
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	if len(s.hmacSecret) > 0 {
		return s.hmacSecret, nil
	}
	var hexKey string
	err := s.db.QueryRowContext(ctx, `SELECT meta_value FROM memory_meta WHERE meta_key = 'device_hmac_secret'`).Scan(&hexKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(key) < 16 {
		return nil, errors.New("memory: invalid event chain key")
	}
	s.hmacSecret = key
	return key, nil
}

// VerifyChain validates the entire memory_events hash chain (supporting both
// HMAC-SHA256 payload hashes and legacy plain SHA-256 hashes, plus tombstones)
// without writing to memory_meta when the database is empty or read-only.
func (s *LongTermStore) VerifyChain(ctx context.Context) (int, error) {
	secret, err := s.readChainKey(ctx)
	if err != nil {
		return 0, fmt.Errorf("memory: load hmac secret for chain verification: %w", err)
	}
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
		if ev.Seq != int64(count)+1 || ev.PrevHash != expectedPrev {
			return count, fmt.Errorf("memory_events seq %d prev_hash mismatch", ev.Seq)
		}
		if ev.DeletedAt == 0 {
			if strings.HasPrefix(ev.PayloadHash, "hmac:") {
				if len(secret) == 0 {
					return count, errors.New("memory: empty hmac secret for chain verification")
				}
				if computeHMACPayloadHash(secret, ev.PayloadJSON) != ev.PayloadHash {
					return count, fmt.Errorf("memory_events seq %d hmac payload tampered", ev.Seq)
				}
			} else if computePayloadHash(ev.PayloadJSON) != ev.PayloadHash {
				return count, fmt.Errorf("memory_events seq %d payload tampered", ev.Seq)
			}
		}
		if strings.HasPrefix(ev.EventID, gapPrefix) {
			if len(secret) == 0 {
				return count, errors.New("memory: empty hmac secret for chain verification")
			}
			gap := SyncChainGap{Seq: ev.Seq, Prev: ev.PrevHash, Head: ev.ChainHash, MAC: ev.PayloadHash}
			if ev.EventID != gapPrefix+ev.ChainHash || ev.DeletedAt == 0 || ev.PayloadJSON != "" || !gap.valid(secret) {
				return count, ErrInvalidSyncChain
			}
		} else if computeChainHash(ev.EventID, ev.PrevHash, ev.PayloadHash, ev.CreatedAt) != ev.ChainHash {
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
	factVec := s.precomputeFactVec(ctx, f)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LongTermFact{}, err
	}
	defer tx.Rollback()
	f, err = s.upsertFactTx(ctx, tx, f, factVec)
	if err != nil {
		return LongTermFact{}, err
	}
	return f, tx.Commit()
}

func (s *LongTermStore) upsertFactTx(ctx context.Context, tx *sql.Tx, f LongTermFact, factVec precomputedVec) (LongTermFact, error) {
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
	f.Visibility = NormalizeVisibility(f.Visibility)
	shareable := 0
	if f.ShareableToAgents {
		shareable = 1
	}

	if f.AttrKey != "" {
		// Clean up FTS5 and vector rows for facts being superseded so stale
		// entries do not crowd out top-K retrieval over a 10-year horizon.
		var staleIDs []string
		srows, serr := tx.QueryContext(ctx,
			`SELECT fact_id FROM memory_facts WHERE scope = ? AND attr_key = ? AND valid_to = 0`,
			f.Scope, f.AttrKey,
		)
		if serr != nil {
			return LongTermFact{}, serr
		}
		for srows.Next() {
			var sid string
			if err := srows.Scan(&sid); err != nil {
				_ = srows.Close()
				return LongTermFact{}, err
			}
			staleIDs = append(staleIDs, sid)
		}
		if err := srows.Err(); err != nil {
			_ = srows.Close()
			return LongTermFact{}, err
		}
		_ = srows.Close()
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_facts SET valid_to = ?, superseded_by = ?, updated_at = ?
			 WHERE scope = ? AND attr_key = ? AND valid_to = 0`,
			now, f.FactID, now, f.Scope, f.AttrKey,
		); err != nil {
			return LongTermFact{}, err
		}
		for _, sid := range staleIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, sid); err != nil {
				return LongTermFact{}, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, sid); err != nil {
				return LongTermFact{}, err
			}
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_facts(fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, visibility, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, 0, '', ?, ?, ?, ?)`,
		f.FactID, f.Scope, f.AttrKey, f.Content, f.Confidence, f.ValidFrom, f.ProvenanceTier, shareable, string(f.Visibility), f.UpdatedAt,
	); err != nil {
		return LongTermFact{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'fact', ?, ?)`,
		f.FactID, f.Scope, PreTokenizeFTS(f.AttrKey+" "+f.Content),
	); err != nil {
		return LongTermFact{}, err
	}
	// Privacy boundary: vectorization is enabled strictly for non-private S2 content;
	// S1 PII (phones, emails) stays local in SQLite/FTS5 and NEVER enters memory_vectors.
	if len(factVec.vec) > 0 && f.Visibility != VisibilityPrivate {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
			f.FactID, factVec.tag, len(factVec.vec), factVec.vec, f.UpdatedAt,
		); err != nil {
			return LongTermFact{}, err
		}
	}
	return f, nil
}

// RecordEpisode stores a fractal episode or instant capture and indexes it in FTS5.
func (s *LongTermStore) RecordEpisode(ctx context.Context, ep Episode) (Episode, error) {
	if security.ClassifySensitivity(ep.Summary) == security.SensitivityS0 {
		return Episode{}, security.ErrS0Blocked
	}
	epVec := s.precomputeEpisodeVec(ctx, ep)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Episode{}, err
	}
	defer tx.Rollback()
	ep, err = s.recordEpisodeTx(ctx, tx, ep, epVec)
	if err != nil {
		return Episode{}, err
	}
	if err := tx.Commit(); err != nil {
		return Episode{}, err
	}
	return ep, nil
}

func (s *LongTermStore) recordEpisodeTx(ctx context.Context, tx *sql.Tx, ep Episode, epVec precomputedVec) (Episode, error) {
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

	ep.Visibility = NormalizeVisibility(ep.Visibility)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_episodes(episode_id, granularity, period_key, vault_path, valence, linked_intent_ids, summary, source_event_ids, generator_model, visibility, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ep.EpisodeID, ep.Granularity, ep.PeriodKey, ep.VaultPath, ep.Valence,
		ep.LinkedIntentIDs, ep.Summary, ep.SourceEventIDs, ep.GeneratorModel, string(ep.Visibility), ep.CreatedAt,
	); err != nil {
		return Episode{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'episode', 'episode', ?)`,
		ep.EpisodeID, PreTokenizeFTS(ep.Summary),
	); err != nil {
		return Episode{}, err
	}
	// Privacy boundary: private and S1 PII episodes NEVER enter memory_vectors.
	if len(epVec.vec) > 0 && ep.Visibility != VisibilityPrivate {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
			ep.EpisodeID, epVec.tag, len(epVec.vec), epVec.vec, ep.CreatedAt,
		); err != nil {
			return Episode{}, err
		}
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
		 WHERE valid_to = 0 AND visibility != 'private' AND fact_id NOT IN (SELECT doc_id FROM memory_vectors)`)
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
			if embedderDegraded(s.embedder) {
				return indexed, nil
			}
			if security.ClassifySensitivity(it.text) != security.SensitivityS2 {
				continue
			}
			if vec, err := s.embedder.EmbedInt8(ctx, it.text); err == nil && len(vec) > 0 && !embedderDegraded(s.embedder) {
				if s.StoreVector(ctx, it.id, s.embedder.ModelTag(), vec) == nil {
					indexed++
				}
			}
		}
	}
	epRows, err := s.db.QueryContext(ctx,
		`SELECT episode_id, summary FROM memory_episodes
		 WHERE visibility != 'private' AND episode_id NOT IN (SELECT doc_id FROM memory_vectors)`)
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
			if embedderDegraded(s.embedder) {
				return indexed, nil
			}
			if security.ClassifySensitivity(it.text) != security.SensitivityS2 {
				continue
			}
			if vec, err := s.embedder.EmbedInt8(ctx, it.text); err == nil && len(vec) > 0 && !embedderDegraded(s.embedder) {
				if s.StoreVector(ctx, it.id, s.embedder.ModelTag(), vec) == nil {
					indexed++
				}
			}
		}
	}
	return indexed, nil
}

// SearchHybrid is the compatibility entry point for the v0.1.x call sites; it
// forwards to Search, which owns ranking, decay and diversification.
func (s *LongTermStore) SearchHybrid(ctx context.Context, query string, queryVec []byte, topK int) ([]SearchHit, error) {
	return s.Search(ctx, SearchOptions{Query: query, QueryVec: queryVec, TopK: topK})
}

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
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, visibility, updated_at
			 FROM memory_facts WHERE valid_to = 0 AND visibility != 'private' AND scope = ?
			 ORDER BY updated_at DESC LIMIT ?`, sc, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, visibility, updated_at
			 FROM memory_facts WHERE valid_to = 0 AND visibility != 'private'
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
		var vis string
		if err := rows.Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ProvenanceTier, &sh, &vis, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.ShareableToAgents = sh != 0
		f.Visibility = NormalizeVisibility(Visibility(vis))
		out = append(out, f)
	}
	return out, rows.Err()
}

// GetFact fetches a single active fact by ID.
func (s *LongTermStore) GetFact(ctx context.Context, factID string) (LongTermFact, error) {
	var f LongTermFact
	var sh int
	var vis string
	err := s.db.QueryRowContext(ctx,
		`SELECT fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, visibility, updated_at
		 FROM memory_facts WHERE fact_id = ? AND valid_to = 0`, strings.TrimSpace(factID),
	).Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ValidTo, &f.SupersededBy, &f.ProvenanceTier, &sh, &vis, &f.UpdatedAt)
	f.ShareableToAgents = sh != 0
	f.Visibility = NormalizeVisibility(Visibility(vis))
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
			Visibility:        existing.Visibility,
		})
	}
	// Keyless fact: insert replacement and retire the old row in one transaction.
	replacement := LongTermFact{
		Scope:             existing.Scope,
		AttrKey:           "",
		Content:           content,
		Confidence:        0.95,
		ProvenanceTier:    "user_direct",
		ShareableToAgents: existing.ShareableToAgents,
		Visibility:        existing.Visibility,
	}
	factVec := s.precomputeFactVec(ctx, replacement)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return LongTermFact{}, err
	}
	defer tx.Rollback()
	next, err := s.upsertFactTx(ctx, tx, replacement, factVec)
	if err != nil {
		return LongTermFact{}, err
	}
	now := s.now().Unix()
	if _, err := tx.ExecContext(ctx,
		`UPDATE memory_facts SET valid_to = ?, superseded_by = ?, updated_at = ? WHERE fact_id = ?`,
		now, next.FactID, now, existing.FactID,
	); err != nil {
		return LongTermFact{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, existing.FactID); err != nil {
		return LongTermFact{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, existing.FactID); err != nil {
		return LongTermFact{}, err
	}
	if err := tx.Commit(); err != nil {
		return LongTermFact{}, err
	}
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
	return s.ForgetFactsMatchingInVault(ctx, needle, nil)
}

// ForgetFactsMatchingInVault removes active non-private facts and curated
// entries whose content contains needle. Vault lines are removed when v is
// non-nil so subsequent SyncEntriesFromVault sweeps cannot resurrect them;
// entries with a backing Vault file are only retired when v is provided (or
// their file is empty).
func (s *LongTermStore) ForgetFactsMatchingInVault(ctx context.Context, needle string, v *Vault) (int, error) {
	return s.ForgetFactsMatchingScoped(ctx, needle, v, nil, false)
}

// ForgetFactsMatchingScoped removes active facts and curated entries whose
// content contains needle, constrained to subjects (when non-empty) and
// excluding visibility:private rows unless includePrivate is true. When v is
// non-nil, the node must be the primary brain or ErrNotPrimaryBrain is
// returned before any database or Vault mutation.
func (s *LongTermStore) ForgetFactsMatchingScoped(ctx context.Context, needle string, v *Vault, subjects []string, includePrivate bool) (int, error) {
	if v != nil && !s.isPrimary() {
		return 0, ErrNotPrimaryBrain
	}
	needle = strings.ToLower(strings.TrimSpace(needle))
	if len([]rune(needle)) < 2 {
		return 0, nil
	}
	var cleanSubjects []string
	if len(subjects) > 0 {
		for _, sub := range subjects {
			if sub = strings.TrimSpace(sub); sub != "" {
				cleanSubjects = append(cleanSubjects, sub)
			}
		}
		if len(cleanSubjects) == 0 {
			return 0, nil
		}
	}

	const pageSize = 500
	removed := 0

	// Keyset-paginate active facts so matches beyond 500 rows are retired.
	lastFactID := ""
	for {
		query := `SELECT fact_id, content FROM memory_facts WHERE valid_to = 0 AND fact_id > ?`
		args := []any{lastFactID}
		if !includePrivate {
			query += ` AND visibility != 'private'`
		}
		if len(cleanSubjects) > 0 {
			query += ` AND scope IN (` + strings.TrimSuffix(strings.Repeat("?,", len(cleanSubjects)), ",") + `)`
			for _, sub := range cleanSubjects {
				args = append(args, sub)
			}
		}
		query += ` ORDER BY fact_id ASC LIMIT ?`
		args = append(args, pageSize)

		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return removed, err
		}
		type factRow struct{ id, content string }
		var batch []factRow
		for rows.Next() {
			var r factRow
			if err := rows.Scan(&r.id, &r.content); err != nil {
				_ = rows.Close()
				return removed, err
			}
			batch = append(batch, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return removed, err
		}
		if err := rows.Close(); err != nil {
			return removed, err
		}
		if len(batch) == 0 {
			break
		}
		for _, f := range batch {
			lastFactID = f.id
			if !strings.Contains(strings.ToLower(f.content), needle) {
				continue
			}
			if err := s.ForgetFact(ctx, f.id); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return removed, err
			}
			removed++
		}
		if len(batch) < pageSize {
			break
		}
	}

	// Keyset-paginate active curated entries so skipped Vault-backed rows (when
	// v == nil) cannot stall pagination or cause infinite loops.
	now := s.now().Unix()
	lastEntryID := ""
	for {
		query := `SELECT ` + entryColumns + ` FROM memory_entries WHERE status = ? AND entry_id > ?`
		args := []any{EntryStatusActive, lastEntryID}
		if !includePrivate {
			query += ` AND visibility != 'private'`
		}
		if len(cleanSubjects) > 0 {
			query += ` AND subject IN (` + strings.TrimSuffix(strings.Repeat("?,", len(cleanSubjects)), ",") + `)`
			for _, sub := range cleanSubjects {
				args = append(args, sub)
			}
		}
		query += ` ORDER BY entry_id ASC LIMIT ?`
		args = append(args, pageSize)

		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return removed, err
		}
		var batch []Entry
		for rows.Next() {
			e, err := scanEntry(rows)
			if err != nil {
				_ = rows.Close()
				return removed, err
			}
			batch = append(batch, e)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return removed, err
		}
		if err := rows.Close(); err != nil {
			return removed, err
		}
		if len(batch) == 0 {
			break
		}
		for _, e := range batch {
			lastEntryID = e.EntryID
			if !strings.Contains(strings.ToLower(e.Content), needle) {
				continue
			}
			if v == nil && strings.TrimSpace(e.File) != "" {
				continue
			}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return removed, err
			}
			res, err := tx.ExecContext(ctx,
				`UPDATE memory_entries SET status = ?, valid_to = ?, updated_at = ? WHERE entry_id = ? AND status = ?`,
				EntryStatusSuperseded, now, now, e.EntryID, EntryStatusActive)
			if err != nil {
				_ = tx.Rollback()
				return removed, err
			}
			aff, _ := res.RowsAffected()
			if aff == 0 {
				_ = tx.Rollback()
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, e.EntryID); err != nil {
				_ = tx.Rollback()
				return removed, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, e.EntryID, triggerVectorDocID(e.EntryID)); err != nil {
				_ = tx.Rollback()
				return removed, err
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES('entry', ?, ?)
				 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = excluded.deleted_at`,
				e.EntryID, now); err != nil {
				_ = tx.Rollback()
				return removed, err
			}
			if err := tx.Commit(); err != nil {
				return removed, err
			}
			if v != nil {
				RemoveEntryFromVault(v, e)
			}
			removed++
		}
		if len(batch) < pageSize {
			break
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
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, visibility, updated_at
			 FROM memory_facts
			 WHERE valid_to = 0 AND visibility != 'private' AND ((shareable_to_agents = 1 AND scope NOT LIKE 'project:%') OR scope = ?)
			 ORDER BY updated_at DESC LIMIT ?`, sc, limit)
	} else {
		rows, err = s.db.QueryContext(ctx,
			`SELECT fact_id, scope, attr_key, content, confidence, valid_from, provenance_tier, shareable_to_agents, visibility, updated_at
			 FROM memory_facts
			 WHERE valid_to = 0 AND visibility != 'private' AND shareable_to_agents = 1 AND scope NOT LIKE 'project:%'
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
		var vis string
		if err := rows.Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ProvenanceTier, &sh, &vis, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.ShareableToAgents = sh != 0
		f.Visibility = NormalizeVisibility(Visibility(vis))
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
		 FROM memory_episodes WHERE visibility != 'private' ORDER BY created_at DESC LIMIT ?`, limit)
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

// removeEntryLines takes the given entries' lines out of their curated files.
func removeEntryLines(v *Vault, entries []Entry) {
	if v == nil || len(entries) == 0 {
		return
	}
	byFile := map[string][]Entry{}
	for _, e := range entries {
		if e.File != "" {
			byFile[e.File] = append(byFile[e.File], e)
		}
	}
	if len(byFile) == 0 {
		return
	}
	release, err := lockRoot(v.Root())
	if err != nil {
		return
	}
	defer release()
	root := filepath.Clean(v.Root())
	for rel, es := range byFile {
		path := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
		if !isRealPathConfined(path, root) {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var kept []string
		removed := false
		for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
			drop := false
			if parsed, ok := ParseEntryLine(line); ok {
				for _, e := range es {
					if parsed.Subject == e.Subject && parsed.AttrKey == e.AttrKey && parsed.Content == e.Content {
						drop = true
						removed = true
						break
					}
				}
			}
			if !drop {
				kept = append(kept, line)
			}
		}
		if !removed {
			continue
		}
		_ = util.WriteFileAtomic(path, []byte(strings.Join(kept, "\n")+"\n"), 0o600)
	}
}

const maxImportBundleBytes = 64 << 20 // 64 MiB

// ExportJSON writes an open portable backup of events, curated entries, legacy
// facts, episodes and import lineage. The device HMAC key is never exported.
func (s *LongTermStore) ExportJSON(ctx context.Context, w io.Writer) error {
	bundle := ExportBundle{
		Version:    "openpanda-memory/v0.3.0",
		ExportedAt: s.now().Unix(),
	}
	evRows, err := s.db.QueryContext(ctx,
		`SELECT event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at, origin_class, session_kind, subject, visibility
		 FROM memory_events WHERE visibility != 'private' ORDER BY seq ASC`)
	if err != nil {
		return err
	}
	for evRows.Next() {
		var ev MemoryEvent
		var vis string
		if err := evRows.Scan(&ev.EventID, &ev.Seq, &ev.PrevHash, &ev.PayloadHash, &ev.ChainHash, &ev.Kind, &ev.Scope, &ev.ProvenanceTier, &ev.PayloadJSON, &ev.DeletedAt, &ev.CreatedAt, &ev.OriginClass, &ev.SessionKind, &ev.Subject, &vis); err != nil {
			_ = evRows.Close()
			return err
		}
		ev.Visibility = NormalizeVisibility(Visibility(vis))
		if ev.Visibility == VisibilityPrivate || hasPrivatePayloadMarker(ev.PayloadJSON) || security.ClassifySensitivity(ev.PayloadJSON) == security.SensitivityS0 {
			continue
		}
		bundle.Events = append(bundle.Events, ev)
	}
	if err := evRows.Err(); err != nil {
		_ = evRows.Close()
		return err
	}
	_ = evRows.Close()

	rows, err := s.db.QueryContext(ctx, `SELECT `+entryColumns+` FROM memory_entries WHERE visibility != 'private' ORDER BY updated_at ASC`)
	if err != nil {
		return err
	}
	for rows.Next() {
		e, serr := scanEntry(rows)
		if serr != nil {
			_ = rows.Close()
			return serr
		}
		if e.Visibility == VisibilityPrivate || security.ClassifySensitivity(e.AttrKey+" "+e.Content) == security.SensitivityS0 {
			continue
		}
		bundle.Entries = append(bundle.Entries, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	fRows, err := s.db.QueryContext(ctx,
		`SELECT fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, visibility, updated_at
		 FROM memory_facts WHERE visibility != 'private' ORDER BY updated_at ASC`)
	if err != nil {
		return err
	}
	for fRows.Next() {
		var f LongTermFact
		var sh int
		var vis string
		if err := fRows.Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ValidTo, &f.SupersededBy, &f.ProvenanceTier, &sh, &vis, &f.UpdatedAt); err != nil {
			_ = fRows.Close()
			return err
		}
		f.ShareableToAgents = sh != 0
		f.Visibility = NormalizeVisibility(Visibility(vis))
		if f.Visibility == VisibilityPrivate || security.ClassifySensitivity(f.AttrKey+" "+f.Content) == security.SensitivityS0 {
			continue
		}
		bundle.Facts = append(bundle.Facts, f)
	}
	if err := fRows.Err(); err != nil {
		_ = fRows.Close()
		return err
	}
	_ = fRows.Close()

	epRows, err := s.db.QueryContext(ctx,
		`SELECT episode_id, granularity, period_key, vault_path, valence, linked_intent_ids, summary, source_event_ids, generator_model, visibility, created_at
		 FROM memory_episodes WHERE visibility != 'private' ORDER BY created_at ASC, episode_id ASC`)
	if err != nil {
		return err
	}
	for epRows.Next() {
		var ep Episode
		var vis string
		if err := epRows.Scan(&ep.EpisodeID, &ep.Granularity, &ep.PeriodKey, &ep.VaultPath, &ep.Valence, &ep.LinkedIntentIDs, &ep.Summary, &ep.SourceEventIDs, &ep.GeneratorModel, &vis, &ep.CreatedAt); err != nil {
			_ = epRows.Close()
			return err
		}
		ep.Visibility = NormalizeVisibility(Visibility(vis))
		if ep.Visibility == VisibilityPrivate || security.ClassifySensitivity(ep.Summary) == security.SensitivityS0 {
			continue
		}
		bundle.Episodes = append(bundle.Episodes, ep)
	}
	if err := epRows.Err(); err != nil {
		_ = epRows.Close()
		return err
	}
	_ = epRows.Close()

	lrows, err := s.db.QueryContext(ctx,
		`SELECT event_id, imported_from, original_chain_hash, original_payload_hash, imported_at
		 FROM memory_import_lineage
		 WHERE event_id NOT IN (SELECT event_id FROM memory_events WHERE visibility = 'private')
		 ORDER BY imported_at ASC`)
	if err != nil {
		return err
	}
	for lrows.Next() {
		var l ImportLineage
		if err := lrows.Scan(&l.EventID, &l.ImportedFrom, &l.OriginalChainHash, &l.OriginalPayloadHash, &l.ImportedAt); err != nil {
			_ = lrows.Close()
			return err
		}
		bundle.Lineage = append(bundle.Lineage, l)
	}
	if err := lrows.Err(); err != nil {
		_ = lrows.Close()
		return err
	}
	_ = lrows.Close()

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(bundle)
}

// ImportJSON restores an ExportBundle idempotently. Events are re-chained under
// this device's key and their original hashes recorded as lineage; curated
// entries are written back into the Vault when one is supplied, so the files
// stay the authority.
func (s *LongTermStore) ImportJSON(ctx context.Context, r io.Reader, vault *Vault) (BundleImportReport, error) {
	var rep BundleImportReport
	limited, err := io.ReadAll(io.LimitReader(r, maxImportBundleBytes+1))
	if err != nil {
		return rep, err
	}
	if len(limited) > maxImportBundleBytes {
		return rep, fmt.Errorf("memory: import bundle exceeds maximum size of %d bytes", maxImportBundleBytes)
	}
	var bundle ExportBundle
	if err := json.Unmarshal(limited, &bundle); err != nil {
		return rep, err
	}
	from := strings.TrimSpace(bundle.Version)
	if from == "" {
		from = "unknown"
	}
	now := s.now().Unix()

	for _, ev := range bundle.Events {
		// A tombstone carries no content; skipping it is the same as importing
		// the deletion, and the payload hash stays unverifiable by design.
		if ev.DeletedAt != 0 || strings.TrimSpace(ev.PayloadJSON) == "" {
			continue
		}
		if strings.TrimSpace(ev.EventID) == "" {
			continue
		}
		if ev.Subject != "" && !ValidSubject(ev.Subject) {
			return rep, fmt.Errorf("memory: import event %q has invalid subject %q", ev.EventID, ev.Subject)
		}
		if ev.OriginClass != "" && !ValidOrigin(OriginClass(ev.OriginClass)) {
			return rep, fmt.Errorf("memory: import event %q has invalid origin_class %q", ev.EventID, ev.OriginClass)
		}
		if security.ClassifySensitivity(ev.PayloadJSON) == security.SensitivityS0 {
			continue
		}
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events WHERE event_id = ?`, ev.EventID).Scan(&exists); err != nil {
			return rep, err
		}
		if exists > 0 {
			continue
		}
		origin := OriginClass(ev.OriginClass)
		if origin == "" {
			origin = OriginAgent
		}
		if !s.isPrimary() {
			if _, err := s.appendEventAt(ctx, ev.EventID, ev.Kind, ev.Scope, ev.Subject, ev.ProvenanceTier, origin, SessionImported, ev.PayloadJSON, ev.CreatedAt); err != nil {
				return rep, err
			}
			if _, err := s.db.ExecContext(ctx,
				`INSERT OR REPLACE INTO memory_import_lineage(event_id, imported_from, original_chain_hash, original_payload_hash, imported_at)
				 VALUES(?, ?, ?, ?, ?)`,
				ev.EventID, from, ev.ChainHash, ev.PayloadHash, now); err != nil {
				return rep, err
			}
			rep.Events++
			continue
		}
		secret, err := s.deviceHMACSecret(ctx)
		if err != nil {
			return rep, err
		}
		scope := ev.Scope
		if strings.TrimSpace(scope) == "" {
			scope = "user"
		}
		tier := ev.ProvenanceTier
		if strings.TrimSpace(tier) == "" {
			tier = "user_direct"
		}
		evVec := s.precomputeEventVec(ctx, ev.PayloadJSON)
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return rep, err
		}
		if _, err := s.insertEventTx(ctx, tx, secret, ev.EventID, ev.Kind, scope, ev.Subject, tier, origin, SessionImported, ev.PayloadJSON, ev.CreatedAt, evVec); err != nil {
			_ = tx.Rollback()
			return rep, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR REPLACE INTO memory_import_lineage(event_id, imported_from, original_chain_hash, original_payload_hash, imported_at)
			 VALUES(?, ?, ?, ?, ?)`,
			ev.EventID, from, ev.ChainHash, ev.PayloadHash, now); err != nil {
			_ = tx.Rollback()
			return rep, err
		}
		if err := tx.Commit(); err != nil {
			return rep, err
		}
		rep.Events++
	}

	for _, e := range bundle.Entries {
		if e.Status != EntryStatusActive {
			continue
		}
		if !ValidSubject(e.Subject) {
			return rep, fmt.Errorf("memory: import entry has invalid subject %q", e.Subject)
		}
		if e.OriginClass != "" && !ValidOrigin(OriginClass(e.OriginClass)) {
			e.OriginClass = string(OriginUntrusted)
		}
		e.SessionKind = string(SessionImported)
		var exists int
		if e.AttrKey != "" {
			if err := s.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM memory_entries WHERE subject = ? AND attr_key = ? AND status = 'active'`, e.Subject, e.AttrKey).Scan(&exists); err != nil {
				return rep, err
			}
		} else {
			if err := s.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM memory_entries WHERE subject = ? AND content = ? AND status = 'active'`, e.Subject, e.Content).Scan(&exists); err != nil {
				return rep, err
			}
		}
		if exists > 0 {
			continue
		}
		var err error
		if vault != nil {
			// Imported entries keep SessionImported provenance in the index while
			// writing cleanly through AppendEntryToVault without tripping the
			// unattended-session promotion gate on user backup restores.
			restoreEntry := e
			restoreEntry.SessionKind = string(SessionInteractive)
			if !Promotable(OriginClass(restoreEntry.OriginClass), SessionKind(restoreEntry.SessionKind)) {
				continue
			}
			_, err = s.AppendEntryToVault(ctx, vault, restoreEntry)
		} else {
			_, err = s.UpsertEntry(ctx, e)
		}
		if errors.Is(err, ErrNotPrimaryBrain) {
			return rep, err
		}
		if errors.Is(err, security.ErrS0Blocked) {
			continue
		}
		if err != nil {
			return rep, err
		}
		rep.Entries++
	}

	for _, ep := range bundle.Episodes {
		if s.episodeExists(ctx, ep.EpisodeID) {
			continue
		}
		if ep.VaultPath != "" {
			if vault == nil || !isRealPathConfined(ep.VaultPath, vault.Root()) {
				ep.VaultPath = ""
			}
		}
		if _, err := s.RecordEpisode(ctx, ep); err != nil {
			if errors.Is(err, security.ErrS0Blocked) {
				continue
			}
			return rep, err
		}
		rep.Episodes++
	}

	for _, f := range bundle.Facts {
		if f.ValidTo != 0 {
			continue
		}
		var exists int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM memory_facts WHERE scope = ? AND attr_key = ? AND content = ? AND valid_to = 0`,
			f.Scope, f.AttrKey, f.Content).Scan(&exists); err != nil {
			return rep, err
		}
		if exists > 0 {
			continue
		}
		if _, err := s.UpsertFact(ctx, f); err != nil {
			if errors.Is(err, security.ErrS0Blocked) {
				continue
			}
			return rep, err
		}
		rep.Facts++
	}
	return rep, nil
}
