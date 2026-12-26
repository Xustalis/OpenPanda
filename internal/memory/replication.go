// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	// DefaultSyncMaxEvents caps memory_events rows shipped per replication page.
	DefaultSyncMaxEvents = 128
	// DefaultSyncMaxBytes keeps each replication page safely below P2P transitMaxInner (2 MiB).
	DefaultSyncMaxBytes = 512 * 1024
	// DefaultSyncMaxStateRows caps secondary table rows per page.
	DefaultSyncMaxStateRows = 200
	// vaultPathWirePrefix makes episode vault_path portable across OSes.
	vaultPathWirePrefix = "@vault/"
)

var (
	// ErrStaleSyncEpoch indicates a sync bundle came from a lower epoch than the local lease.
	ErrStaleSyncEpoch = errors.New("memory/replication: incoming sync bundle has stale epoch")
	// ErrSameEpochFork indicates two nodes diverged at the exact same epoch without failover.
	ErrSameEpochFork = errors.New("memory/replication: hash chain fork detected at identical epoch")
	// ErrInvalidSyncChain indicates an incoming event failed hash-chain or HMAC verification.
	ErrInvalidSyncChain = errors.New("memory/replication: incoming event failed chain verification")
)

// SyncLeaseInfo mirrors core.BrainLease on the replication wire without creating
// a circular import between internal/memory and internal/core.
type SyncLeaseInfo struct {
	LeaseID         string `json:"lease_id,omitempty"`
	OwnerNode       string `json:"owner_node"`
	Epoch           int64  `json:"epoch"`
	FailoverMode    string `json:"failover_mode,omitempty"`
	LastHeartbeatAt int64  `json:"last_heartbeat_at"`
	LastSyncSeq     int64  `json:"last_sync_seq"`
	LastChainHash   string `json:"last_chain_hash,omitempty"`
	UpdatedAt       int64  `json:"updated_at,omitempty"`
}

// SeqHashAnchor identifies one historical checkpoint in a node's memory_events
// chain so the primary can locate the exact common ancestor on a split-brain fork.
type SeqHashAnchor struct {
	Seq       int64  `json:"seq"`
	ChainHash string `json:"chain_hash"`
}

// SyncOutboxItem is one idempotent offline write (e.g. quick capture recorded
// on a secondary/mobile replica while the primary Brain was unreachable).
type SyncOutboxItem struct {
	IdempotencyKey string `json:"idempotency_key"`
	OpKind         string `json:"op_kind"` // "quick_capture" | "upsert_fact"
	PayloadJSON    string `json:"payload_json"`
	CreatedAt      int64  `json:"created_at"`
}

// SyncTombstone propagates explicit deletions of facts, episodes, or vault files.
type SyncTombstone struct {
	Kind      string `json:"kind"` // "fact" | "episode" | "vault_file"
	ItemID    string `json:"item_id"`
	DeletedAt int64  `json:"deleted_at"`
}

// SyncPullRequest asks the primary Brain for all memory, cognitive state,
// deletion receipts, tombstones, and Open Vault diffs past the requester's cursor.
// SyncStateCursors tracks per-table (Since, PK) continuation watermarks across
// paginated cognitive-state replication pulls so same-timestamp rows never loop
// and cross-table timestamp skew never skips rows.
type SyncStateCursors struct {
	IntentSince       int64  `json:"intent_since,omitempty"`
	IntentID          string `json:"intent_id,omitempty"`
	TwinSince         int64  `json:"twin_since,omitempty"`
	TwinAspect        string `json:"twin_aspect,omitempty"`
	TwinKey           string `json:"twin_key,omitempty"`
	InnerLifeSince    int64  `json:"innerlife_since,omitempty"`
	InnerLifeEmotion  string `json:"innerlife_emotion,omitempty"`
	PersonSince       int64  `json:"person_since,omitempty"`
	PersonID          string `json:"person_id,omitempty"`
	ConflictSince     int64  `json:"conflict_since,omitempty"`
	ConflictID        string `json:"conflict_id,omitempty"`
	DecisionSince     int64  `json:"decision_since,omitempty"`
	DecisionDimension string `json:"decision_dimension,omitempty"`
	PolicySince       int64  `json:"policy_since,omitempty"`
	PolicyKey         string `json:"policy_key,omitempty"`
	GrantSince        int64  `json:"grant_since,omitempty"`
	GrantID           string `json:"grant_id,omitempty"`
	CommitmentSince   int64  `json:"commitment_since,omitempty"`
	CommitmentID      string `json:"commitment_id,omitempty"`
}

type SyncPullRequest struct {
	RequesterNode      string            `json:"requester_node"`
	RequesterEpoch     int64             `json:"requester_epoch"`
	AfterSeq           int64             `json:"after_seq"`
	KnownChainHash     string            `json:"known_chain_hash,omitempty"`
	AnchorHashes       []SeqHashAnchor   `json:"anchor_hashes,omitempty"`
	FactsSince         int64             `json:"facts_since"`
	AfterFactID        string            `json:"after_fact_id,omitempty"`
	EpisodesSince      int64             `json:"episodes_since"`
	AfterEpisodeID     string            `json:"after_episode_id,omitempty"`
	StateSince         int64             `json:"state_since"`
	StateCursors       *SyncStateCursors `json:"state_cursors,omitempty"`
	TombstonesSince    int64             `json:"tombstones_since"`
	AfterTombstoneKind string            `json:"after_tombstone_kind,omitempty"`
	AfterTombstoneID   string            `json:"after_tombstone_id,omitempty"`
	DeletionsSince     int64             `json:"deletions_since"`
	AfterDeletionID    string            `json:"after_deletion_id,omitempty"`
	VaultStamps        map[string]string `json:"vault_stamps,omitempty"`
	VaultCursor        string            `json:"vault_cursor,omitempty"`
	IncludeHMACKey     bool              `json:"include_hmac_key,omitempty"`
	MaxEvents          int               `json:"max_events,omitempty"`
	MaxBytes           int               `json:"max_bytes,omitempty"`
	Outbox             []SyncOutboxItem  `json:"outbox,omitempty"`
}

type SyncIntentRow struct {
	IntentID            string  `json:"intent_id"`
	Kind                string  `json:"kind"`
	Origin              string  `json:"origin"`
	Horizon             string  `json:"horizon"`
	Title               string  `json:"title"`
	NorthStarMD         string  `json:"north_star_md"`
	DoneCriteria        string  `json:"done_criteria"`
	Owner               string  `json:"owner"`
	CurrentPhase        string  `json:"current_phase"`
	KeyBottleneck       string  `json:"key_bottleneck"`
	OpportunityPatterns string  `json:"opportunity_patterns"`
	DomainSafety        string  `json:"domain_safety"`
	Salience            float64 `json:"salience"`
	StagnationDays      int     `json:"stagnation_days"`
	NextReviewAt        int64   `json:"next_review_at"`
	Status              string  `json:"status"`
	LinkedGoalID        string  `json:"linked_goal_id"`
	CreatedAt           int64   `json:"created_at"`
	UpdatedAt           int64   `json:"updated_at"`
}

type SyncTwinRow struct {
	Aspect     string  `json:"aspect"`
	Key        string  `json:"key"`
	ValueJSON  string  `json:"value_json"`
	Confidence float64 `json:"confidence"`
	UpdatedAt  int64   `json:"updated_at"`
}

type SyncInnerLifeRow struct {
	Emotion     string  `json:"emotion"`
	Level       float64 `json:"level"`
	LastTrigger string  `json:"last_trigger"`
	Enabled     int     `json:"enabled"`
	UpdatedAt   int64   `json:"updated_at"`
}

type SyncProtectedRelRow struct {
	PersonID  string `json:"person_id"`
	Name      string `json:"name"`
	Relation  string `json:"relation"`
	Status    string `json:"status"`
	Note      string `json:"note"`
	UpdatedAt int64  `json:"updated_at"`
}

type SyncPrefConflictRow struct {
	ConflictID      string `json:"conflict_id"`
	Scope           string `json:"scope"`
	AttrKey         string `json:"attr_key"`
	ExistingFactID  string `json:"existing_fact_id"`
	ExistingContent string `json:"existing_content"`
	ProposedContent string `json:"proposed_content"`
	Status          string `json:"status"`
	CreatedAt       int64  `json:"created_at"`
	ResolvedAt      int64  `json:"resolved_at"`
}

type SyncDecisionWeightRow struct {
	Dimension string  `json:"dimension"`
	Weight    float64 `json:"weight"`
	Samples   int     `json:"samples"`
	UpdatedAt int64   `json:"updated_at"`
}

type SyncPolicyRow struct {
	PolicyKey   string  `json:"policy_key"`
	Dimension   string  `json:"dimension"`
	ValueJSON   string  `json:"value_json"`
	Weight      float64 `json:"weight"`
	SampleCount int     `json:"sample_count"`
	Paused      int     `json:"paused"`
	UpdatedAt   int64   `json:"updated_at"`
}

type SyncGrantRow struct {
	GrantID     string `json:"grant_id"`
	ActionClass string `json:"action_class"`
	ScopeJSON   string `json:"scope_json"`
	ExpiresAt   int64  `json:"expires_at"`
	RevokedAt   int64  `json:"revoked_at"`
	Source      string `json:"source"`
	Epoch       int64  `json:"epoch"`
	CreatedAt   int64  `json:"created_at"`
}

type SyncCommitmentRow struct {
	CommitmentID string `json:"commitment_id"`
	Counterparty string `json:"counterparty"`
	Summary      string `json:"summary"`
	ActionClass  string `json:"action_class"`
	GrantID      string `json:"grant_id"`
	Status       string `json:"status"`
	DueAt        int64  `json:"due_at"`
	Epoch        int64  `json:"epoch"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
	// V104 state carried across nodes so a replicated commitment keeps its
	// direction, provenance and waiting/follow-up tracking instead of falling
	// back to defaults.
	Direction      string  `json:"direction,omitempty"`
	SourceKind     string  `json:"source_kind,omitempty"`
	SourceRef      string  `json:"source_ref,omitempty"`
	EvidenceRef    string  `json:"evidence_ref,omitempty"`
	Confidence     float64 `json:"confidence,omitempty"`
	DedupeHash     string  `json:"dedupe_hash,omitempty"`
	WaitingSince   int64   `json:"waiting_since,omitempty"`
	LastFollowupAt int64   `json:"last_followup_at,omitempty"`
}

// SyncPushBundle is one paged incremental replication payload returned by the primary Brain.
type SyncPushBundle struct {
	Lease                  SyncLeaseInfo           `json:"lease"`
	ChainHMACKey           string                  `json:"chain_hmac_key,omitempty"`
	ForkDetected           bool                    `json:"fork_detected,omitempty"`
	CommonAncestorSeq      int64                   `json:"common_ancestor_seq,omitempty"`
	PrimaryHeadSeq         int64                   `json:"primary_head_seq"`
	PrimaryHeadHash        string                  `json:"primary_head_hash,omitempty"`
	Gaps                   []SyncChainGap          `json:"chain_gaps,omitempty"`
	Events                 []MemoryEvent           `json:"events,omitempty"`
	Facts                  []LongTermFact          `json:"facts,omitempty"`
	Episodes               []Episode               `json:"episodes,omitempty"`
	Intents                []SyncIntentRow         `json:"intents,omitempty"`
	CognitiveTwin          []SyncTwinRow           `json:"cognitive_twin,omitempty"`
	InnerLife              []SyncInnerLifeRow      `json:"innerlife,omitempty"`
	ProtectedRelationships []SyncProtectedRelRow   `json:"protected_relationships,omitempty"`
	PrefConflicts          []SyncPrefConflictRow   `json:"pref_conflicts,omitempty"`
	DecisionWeights        []SyncDecisionWeightRow `json:"decision_weights,omitempty"`
	ProactivePolicies      []SyncPolicyRow         `json:"proactive_policies,omitempty"`
	ActionGrants           []SyncGrantRow          `json:"action_grants,omitempty"`
	Commitments            []SyncCommitmentRow     `json:"commitments,omitempty"`
	DeletionReceipts       []DeletionReceipt       `json:"deletion_receipts,omitempty"`
	Tombstones             []SyncTombstone         `json:"tombstones,omitempty"`
	VaultDigest            string                  `json:"vault_digest,omitempty"`
	VaultFiles             []VaultFilePayload      `json:"vault_files,omitempty"`
	VaultCursor            string                  `json:"vault_cursor,omitempty"`
	NextFactID             string                  `json:"next_fact_id,omitempty"`
	NextEpisodeID          string                  `json:"next_episode_id,omitempty"`
	NextDeletionID         string                  `json:"next_deletion_id,omitempty"`
	NextTombstoneKind      string                  `json:"next_tombstone_kind,omitempty"`
	NextTombstoneID        string                  `json:"next_tombstone_id,omitempty"`
	NextStateCursors       *SyncStateCursors       `json:"next_state_cursors,omitempty"`
	HasMore                bool                    `json:"has_more,omitempty"`
	AckedOutboxKeys        []string                `json:"acked_outbox_keys,omitempty"`
}

// SyncApplyResult summarizes one applied replication bundle on a replica.
type SyncApplyResult struct {
	PeerKey           string            `json:"peer_key"`
	PeerName          string            `json:"peer_name,omitempty"`
	Transport         string            `json:"transport,omitempty"`
	EventsApplied     int               `json:"events_applied"`
	FactsApplied      int               `json:"facts_applied"`
	EpisodesApplied   int               `json:"episodes_applied"`
	StateRowsApplied  int               `json:"state_rows_applied"`
	DeletionsApplied  int               `json:"deletions_applied"`
	TombstonesApplied int               `json:"tombstones_applied"`
	VaultFilesApplied int               `json:"vault_files_applied"`
	VaultFilesDeleted int               `json:"vault_files_deleted"`
	VaultConflicts    []string          `json:"vault_conflicts,omitempty"`
	OrphanArchived    bool              `json:"orphan_archived,omitempty"`
	OrphanID          string            `json:"orphan_id,omitempty"`
	LocalHeadSeq      int64             `json:"local_head_seq"`
	LocalHeadHash     string            `json:"local_head_hash,omitempty"`
	PrimaryHeadSeq    int64             `json:"primary_head_seq"`
	Lag               int64             `json:"lag"`
	HasMore           bool              `json:"has_more"`
	NextVaultCursor   string            `json:"next_vault_cursor,omitempty"`
	NextFactID        string            `json:"next_fact_id,omitempty"`
	NextEpisodeID     string            `json:"next_episode_id,omitempty"`
	NextDeletionID    string            `json:"next_deletion_id,omitempty"`
	NextTombstoneKind string            `json:"next_tombstone_kind,omitempty"`
	NextTombstoneID   string            `json:"next_tombstone_id,omitempty"`
	NextStateCursors  *SyncStateCursors `json:"next_state_cursors,omitempty"`
	AckedOutboxKeys   []string          `json:"acked_outbox_keys,omitempty"`
}

// SyncCursorRecord persists per-peer incremental replication state in SQLite.
type SyncCursorRecord struct {
	PeerKey         string `json:"peer_key"`
	PeerName        string `json:"peer_name"`
	Transport       string `json:"transport"`
	LastEpoch       int64  `json:"last_epoch"`
	LastSeq         int64  `json:"last_seq"`
	LastChainHash   string `json:"last_chain_hash"`
	FactsSince      int64  `json:"facts_since"`
	EpisodesSince   int64  `json:"episodes_since"`
	StateSince      int64  `json:"state_since"`
	TombstonesSince int64  `json:"tombstones_since"`
	DeletionsSince  int64  `json:"deletions_since"`
	LastVaultDigest string `json:"last_vault_digest"`
	LastSyncedAt    int64  `json:"last_synced_at"`
	LastError       string `json:"last_error,omitempty"`
}

// LocalSyncSummary provides lightweight observability for status/CLI/WebUI/heartbeats.
type LocalSyncSummary struct {
	LocalSeq       int64              `json:"local_seq"`
	LocalChainHash string             `json:"local_chain_hash"`
	VaultDigest    string             `json:"vault_digest"`
	VaultFileCount int                `json:"vault_file_count"`
	PendingOutbox  int                `json:"pending_outbox"`
	OrphanCount    int                `json:"orphan_count"`
	Cursors        []SyncCursorRecord `json:"cursors,omitempty"`
}

// Replicator orchestrates incremental, hash-chain-verified, S0-safe, conflict-preserving
// replication of personal long-term memory and the Open Vault across subnets.
type Replicator struct {
	db        *sql.DB
	vaultRoot string
	mounts    []VaultMount
	store     *LongTermStore
	now       func() time.Time
}

func NewReplicator(db *sql.DB, vaultRoot string, mounts []VaultMount) *Replicator {
	return &Replicator{
		db:        db,
		vaultRoot: strings.TrimSpace(vaultRoot),
		mounts:    mounts,
		store:     NewLongTermStore(db),
		now:       time.Now,
	}
}

// LocalHead returns the local memory_events head sequence and chain hash.
func (r *Replicator) LocalHead(ctx context.Context) (seq int64, chainHash string) {
	if r == nil || r.db == nil {
		return 0, ""
	}
	_ = r.db.QueryRowContext(ctx, `SELECT seq, chain_hash FROM memory_events ORDER BY seq DESC LIMIT 1`).Scan(&seq, &chainHash)
	return seq, strings.TrimSpace(chainHash)
}

// VaultDigest computes the current folded SHA-256 digest of the local Open Vault.
func (r *Replicator) VaultDigest() string {
	digest, _, err := ScanVaultManifest(r.vaultRoot, r.mounts)
	if err != nil {
		return ""
	}
	return digest
}

// LocalSummary returns current sync telemetry (local seq, head hash, vault digest,
// pending offline outbox items, orphan audit segments, and peer cursors).
func (r *Replicator) LocalSummary(ctx context.Context) LocalSyncSummary {
	seq, hash := r.LocalHead(ctx)
	digest, stamps, _ := ScanVaultManifest(r.vaultRoot, r.mounts)
	cursors, _ := r.ListCursors(ctx)
	var orphans int
	if r.db != nil {
		_ = r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM brain_orphan_segments`).Scan(&orphans)
	}
	return LocalSyncSummary{
		LocalSeq:       seq,
		LocalChainHash: hash,
		VaultDigest:    digest,
		VaultFileCount: len(stamps),
		PendingOutbox:  r.PendingOutboxCount(ctx),
		OrphanCount:    orphans,
		Cursors:        cursors,
	}
}

// LocalAnchorHashes builds a compact logarithmic list of recent (seq, chain_hash)
// checkpoints so a primary can locate the exact common ancestor on a split-brain fork.
func (r *Replicator) LocalAnchorHashes(ctx context.Context) []SeqHashAnchor {
	headSeq, _ := r.LocalHead(ctx)
	if headSeq <= 0 || r.db == nil {
		return nil
	}
	wantSeqs := make([]int64, 0, 24)
	seen := make(map[int64]bool)
	addSeq := func(s int64) {
		if s >= 1 && s <= headSeq && !seen[s] {
			seen[s] = true
			wantSeqs = append(wantSeqs, s)
		}
	}
	// Exact last 12 entries + exponential backoff checkpoints back to seq 1.
	for i := int64(0); i < 12; i++ {
		addSeq(headSeq - i)
	}
	for step := int64(16); headSeq-step >= 1; step *= 2 {
		addSeq(headSeq - step)
	}
	addSeq(1)

	anchors := make([]SeqHashAnchor, 0, len(wantSeqs))
	for _, s := range wantSeqs {
		var h string
		if err := r.db.QueryRowContext(ctx, `SELECT chain_hash FROM memory_events WHERE seq = ?`, s).Scan(&h); err == nil && h != "" {
			anchors = append(anchors, SeqHashAnchor{Seq: s, ChainHash: h})
		}
	}
	return anchors
}

// BuildPullRequest constructs a pull request from this node's persisted cursor
// for peerKey, local hash-chain anchors, current vault stamps, and pending outbox items.
func (r *Replicator) BuildPullRequest(ctx context.Context, peerKey string, localLease SyncLeaseInfo, vaultCursor string) (SyncPullRequest, error) {
	localSeq, localHash := r.LocalHead(ctx)
	cur := r.LoadCursor(ctx, peerKey)

	_, stamps, err := ScanVaultManifest(r.vaultRoot, r.mounts)
	if err != nil {
		return SyncPullRequest{}, err
	}
	flatStamps := make(map[string]string, len(stamps))
	for k, st := range stamps {
		flatStamps[k] = st.SHA256
	}
	outbox, _ := r.ListPendingOutbox(ctx, 32)

	return SyncPullRequest{
		RequesterNode:   localLease.OwnerNode,
		RequesterEpoch:  localLease.Epoch,
		AfterSeq:        localSeq,
		KnownChainHash:  localHash,
		AnchorHashes:    r.LocalAnchorHashes(ctx),
		FactsSince:      cur.FactsSince,
		EpisodesSince:   cur.EpisodesSince,
		StateSince:      cur.StateSince,
		TombstonesSince: cur.TombstonesSince,
		DeletionsSince:  cur.DeletionsSince,
		VaultStamps:     flatStamps,
		VaultCursor:     vaultCursor,
		IncludeHMACKey:  localSeq == 0,
		MaxEvents:       DefaultSyncMaxEvents,
		MaxBytes:        DefaultSyncMaxBytes,
		Outbox:          outbox,
	}, nil
}

// ServePull serves one bounded incremental SyncPushBundle from this node (as Primary).
// If req.Outbox contains idempotent offline captures from a replica, they are applied
// first so the returned event slice immediately reflects them.
func (r *Replicator) ServePull(ctx context.Context, localLease SyncLeaseInfo, req SyncPullRequest, allowHMACKey bool) (SyncPushBundle, error) {
	if r == nil || r.db == nil {
		return SyncPushBundle{}, errors.New("memory/replication: database not initialized")
	}
	maxEvents := req.MaxEvents
	if maxEvents <= 0 || maxEvents > DefaultSyncMaxEvents {
		maxEvents = DefaultSyncMaxEvents
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 || maxBytes > DefaultSyncMaxBytes {
		maxBytes = DefaultSyncMaxBytes
	}

	// 1. Apply any idempotent replica outbox captures on primary first.
	var acked []string
	if len(req.Outbox) > 0 {
		acked = r.ApplyOutboxOnPrimary(ctx, req.Outbox)
	}

	headSeq, headHash := r.LocalHead(ctx)
	localLease.LastSyncSeq = headSeq
	localLease.LastChainHash = headHash

	bundle := SyncPushBundle{
		Lease:           localLease,
		PrimaryHeadSeq:  headSeq,
		PrimaryHeadHash: headHash,
		AckedOutboxKeys: acked,
	}

	// 2. Detect hash-chain divergence / split-brain fork against requester's head.
	afterSeq := req.AfterSeq
	if afterSeq > 0 {
		if afterSeq > headSeq {
			bundle.ForkDetected = true
			bundle.CommonAncestorSeq = r.findCommonAncestor(ctx, req.AnchorHashes)
			afterSeq = bundle.CommonAncestorSeq
		} else if req.KnownChainHash != "" {
			var primaryHashAtSeq string
			if err := r.db.QueryRowContext(ctx, `SELECT chain_hash FROM memory_events WHERE seq = ?`, afterSeq).Scan(&primaryHashAtSeq); err == nil {
				if strings.TrimSpace(primaryHashAtSeq) != strings.TrimSpace(req.KnownChainHash) {
					bundle.ForkDetected = true
					bundle.CommonAncestorSeq = r.findCommonAncestor(ctx, req.AnchorHashes)
					afterSeq = bundle.CommonAncestorSeq
				}
			}
		}
	}

	if allowHMACKey && (req.IncludeHMACKey || (bundle.ForkDetected && bundle.CommonAncestorSeq == 0)) {
		if keyHex, err := r.store.ChainHMACKeyHex(ctx); err == nil {
			bundle.ChainHMACKey = keyHex
		}
	}

	// 3. Page memory_events strictly past afterSeq, bounded by maxEvents and maxBytes.
	usedBytes := 0
	var outboundCheck []OutboundRow
	secret, err := r.store.deviceHMACSecret(ctx)
	if err != nil {
		return SyncPushBundle{}, err
	}
	evRows, err := r.db.QueryContext(ctx,
		`SELECT event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier,
 CASE WHEN visibility='private' THEN '' ELSE payload_json END, deleted_at, created_at, visibility, origin_class, session_kind, subject
 FROM memory_events WHERE seq > ? ORDER BY seq ASC LIMIT ?`,
		afterSeq, maxEvents+1,
	)
	if err != nil {
		return SyncPushBundle{}, err
	}
	for evRows.Next() {
		var ev MemoryEvent
		var vis string
		if scanErr := evRows.Scan(&ev.EventID, &ev.Seq, &ev.PrevHash, &ev.PayloadHash, &ev.ChainHash,
			&ev.Kind, &ev.Scope, &ev.ProvenanceTier, &ev.PayloadJSON, &ev.DeletedAt, &ev.CreatedAt, &vis, &ev.OriginClass, &ev.SessionKind, &ev.Subject); scanErr != nil {
			_ = evRows.Close()
			return SyncPushBundle{}, scanErr
		}
		ev.Visibility = NormalizeVisibility(Visibility(vis))
		hidden := ev.Visibility == VisibilityPrivate || hasPrivatePayloadMarker(ev.PayloadJSON) || payloadContainsS0(ev.PayloadJSON) || strings.HasPrefix(ev.EventID, gapPrefix)
		rowSize := len(ev.PayloadJSON) + 256
		if hidden {
			rowSize = 320
		}
		count := len(bundle.Gaps) + len(bundle.Events)
		if count >= maxEvents || (count > 0 && usedBytes+rowSize > maxBytes/2) {
			bundle.HasMore = true
			break
		}
		if hidden {
			// Never replicate even the id, payload digest, timestamp or kind of a hidden event.
			g := SyncChainGap{Seq: ev.Seq, Prev: ev.PrevHash, Head: ev.ChainHash}
			g.MAC = g.mac(secret)
			bundle.Gaps = append(bundle.Gaps, g)
			usedBytes += rowSize
			continue
		}
		bundle.Events = append(bundle.Events, ev)
		outboundCheck = append(outboundCheck, OutboundRow{Kind: "event", ID: ev.EventID, Visibility: ev.Visibility, Content: ev.PayloadJSON})
		usedBytes += rowSize
	}
	if err := evRows.Err(); err != nil {
		_ = evRows.Close()
		return SyncPushBundle{}, err
	}
	_ = evRows.Close()

	// 4. Incremental facts with keyset pagination (updated_at, fact_id), S0 & private filtered.
	fRows, ferr := r.db.QueryContext(ctx,
		`SELECT fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, updated_at, visibility
		 FROM memory_facts
		 WHERE (updated_at > ? OR (updated_at = ? AND fact_id > ?)) AND visibility != 'private'
		 ORDER BY updated_at ASC, fact_id ASC LIMIT ?`,
		req.FactsSince, req.FactsSince, req.AfterFactID, DefaultSyncMaxStateRows+1,
	)
	if ferr != nil {
		return SyncPushBundle{}, ferr
	}
	for fRows.Next() {
		var f LongTermFact
		var sh int
		var vis string
		if scanErr := fRows.Scan(&f.FactID, &f.Scope, &f.AttrKey, &f.Content, &f.Confidence, &f.ValidFrom, &f.ValidTo, &f.SupersededBy, &f.ProvenanceTier, &sh, &f.UpdatedAt, &vis); scanErr != nil {
			_ = fRows.Close()
			return SyncPushBundle{}, scanErr
		}
		f.ShareableToAgents = sh != 0
		f.Visibility = NormalizeVisibility(Visibility(vis))
		if f.Visibility == VisibilityPrivate || anyS0(f.AttrKey, f.Content) {
			continue
		}
		if len(bundle.Facts) >= DefaultSyncMaxStateRows {
			bundle.HasMore = true
			bundle.NextFactID = bundle.Facts[len(bundle.Facts)-1].FactID
			break
		}
		bundle.Facts = append(bundle.Facts, f)
		outboundCheck = append(outboundCheck, OutboundRow{Kind: "fact", ID: f.FactID, Visibility: f.Visibility, Content: f.Content})
		usedBytes += len(f.Content) + 160
	}
	if err := fRows.Err(); err != nil {
		_ = fRows.Close()
		return SyncPushBundle{}, err
	}
	_ = fRows.Close()

	// 5. Incremental episodes with keyset pagination (created_at, episode_id), portable vault_path, S0 & private filtered.
	epRows, eerr := r.db.QueryContext(ctx,
		`SELECT episode_id, granularity, period_key, vault_path, valence, linked_intent_ids, summary, source_event_ids, generator_model, created_at, visibility
		 FROM memory_episodes
		 WHERE (created_at > ? OR (created_at = ? AND episode_id > ?)) AND visibility != 'private'
		 ORDER BY created_at ASC, episode_id ASC LIMIT ?`,
		req.EpisodesSince, req.EpisodesSince, req.AfterEpisodeID, DefaultSyncMaxStateRows+1,
	)
	if eerr != nil {
		return SyncPushBundle{}, eerr
	}
	for epRows.Next() {
		var ep Episode
		var vis string
		if scanErr := epRows.Scan(&ep.EpisodeID, &ep.Granularity, &ep.PeriodKey, &ep.VaultPath, &ep.Valence, &ep.LinkedIntentIDs, &ep.Summary, &ep.SourceEventIDs, &ep.GeneratorModel, &ep.CreatedAt, &vis); scanErr != nil {
			_ = epRows.Close()
			return SyncPushBundle{}, scanErr
		}
		ep.Visibility = NormalizeVisibility(Visibility(vis))
		if ep.Visibility == VisibilityPrivate || payloadContainsS0(ep.Summary) {
			continue
		}
		if len(bundle.Episodes) >= DefaultSyncMaxStateRows {
			bundle.HasMore = true
			bundle.NextEpisodeID = bundle.Episodes[len(bundle.Episodes)-1].EpisodeID
			break
		}
		ep.VaultPath = r.encodeWireVaultPath(ep.VaultPath)
		bundle.Episodes = append(bundle.Episodes, ep)
		outboundCheck = append(outboundCheck, OutboundRow{Kind: "episode", ID: ep.EpisodeID, Visibility: ep.Visibility, Content: ep.Summary})
		usedBytes += len(ep.Summary) + 160
	}
	if err := epRows.Err(); err != nil {
		_ = epRows.Close()
		return SyncPushBundle{}, err
	}
	_ = epRows.Close()

	// 6. Cognitive & governance state tables with keyset tie-breaker pagination.
	if err := r.collectCognitiveStatePaged(ctx, req.StateSince, req.StateCursors, &bundle); err != nil {
		return SyncPushBundle{}, err
	}

	// 7. Deletion receipts and tombstones with keyset tie-breaker pagination.
	const maxDeletionPage = 200
	dRows, derr := r.db.QueryContext(ctx,
		`SELECT receipt_id, event_id, deleted_facts, deleted_episodes, deleted_vectors, rebuilt_periods, deleted_vault_files, created_at
		 FROM memory_deletion_receipts
		 WHERE (created_at > ? OR (created_at = ? AND receipt_id > ?))
		 ORDER BY created_at ASC, receipt_id ASC LIMIT ?`,
		req.DeletionsSince, req.DeletionsSince, req.AfterDeletionID, maxDeletionPage+1,
	)
	if derr != nil {
		return SyncPushBundle{}, derr
	}
	for dRows.Next() {
		var dr DeletionReceipt
		var rebuiltJSON, filesJSON string
		if scanErr := dRows.Scan(&dr.ReceiptID, &dr.EventID, &dr.DeletedFacts, &dr.DeletedEpisodes, &dr.DeletedVectors, &rebuiltJSON, &filesJSON, &dr.CreatedAt); scanErr != nil {
			_ = dRows.Close()
			return SyncPushBundle{}, scanErr
		}
		if err := json.Unmarshal([]byte(rebuiltJSON), &dr.RebuiltPeriods); err != nil && strings.TrimSpace(rebuiltJSON) != "" {
			log.Printf("memory/replication: invalid rebuilt_periods JSON on receipt %s: %v", dr.ReceiptID, err)
		}
		if err := json.Unmarshal([]byte(filesJSON), &dr.DeletedVaultFiles); err != nil && strings.TrimSpace(filesJSON) != "" {
			log.Printf("memory/replication: invalid deleted_vault_files JSON on receipt %s: %v", dr.ReceiptID, err)
		}
		if len(bundle.DeletionReceipts) >= maxDeletionPage {
			bundle.HasMore = true
			bundle.NextDeletionID = bundle.DeletionReceipts[len(bundle.DeletionReceipts)-1].ReceiptID
			break
		}
		bundle.DeletionReceipts = append(bundle.DeletionReceipts, dr)
	}
	if err := dRows.Err(); err != nil {
		_ = dRows.Close()
		return SyncPushBundle{}, err
	}
	_ = dRows.Close()

	const maxTombstonePage = 500
	tRows, terr := r.db.QueryContext(ctx,
		`SELECT kind, item_id, deleted_at FROM memory_sync_tombstones
		 WHERE (deleted_at > ? OR (deleted_at = ? AND (kind > ? OR (kind = ? AND item_id > ?))))
		 ORDER BY deleted_at ASC, kind ASC, item_id ASC LIMIT ?`,
		req.TombstonesSince, req.TombstonesSince, req.AfterTombstoneKind, req.AfterTombstoneKind, req.AfterTombstoneID, maxTombstonePage+1,
	)
	if terr != nil {
		return SyncPushBundle{}, terr
	}
	for tRows.Next() {
		var ts SyncTombstone
		if scanErr := tRows.Scan(&ts.Kind, &ts.ItemID, &ts.DeletedAt); scanErr != nil {
			_ = tRows.Close()
			return SyncPushBundle{}, scanErr
		}
		if len(bundle.Tombstones) >= maxTombstonePage {
			bundle.HasMore = true
			last := bundle.Tombstones[len(bundle.Tombstones)-1]
			bundle.NextTombstoneKind = last.Kind
			bundle.NextTombstoneID = last.ItemID
			break
		}
		bundle.Tombstones = append(bundle.Tombstones, ts)
	}
	if err := tRows.Err(); err != nil {
		_ = tRows.Close()
		return SyncPushBundle{}, err
	}
	_ = tRows.Close()

	// 8. Open Vault (+ opt-in sync mounts) incremental diff bounded to remaining byte budget.
	vaultBudget := maxBytes - usedBytes
	if vaultBudget < 64*1024 {
		vaultBudget = 64 * 1024
	}
	vDigest, vFiles, vCursor, vMore, verr := DiffVaultFiles(r.vaultRoot, r.mounts, req.VaultStamps, req.VaultCursor, DefaultVaultSyncBatchFiles, vaultBudget)
	if verr == nil {
		bundle.VaultDigest = vDigest
		bundle.VaultFiles = vFiles
		bundle.VaultCursor = vCursor
		if vMore {
			bundle.HasMore = true
		}
		for _, vf := range vFiles {
			if isPrivateVaultContent(vf.Content) {
				outboundCheck = append(outboundCheck, OutboundRow{Kind: "vault_file", ID: vf.RelPath, Visibility: VisibilityPrivate, Content: vf.Content})
			}
		}
	}

	if err := r.assertNoPrivate(outboundCheck); err != nil {
		return SyncPushBundle{}, err
	}

	return bundle, nil
}

// OutboundRow represents one record about to leave the local device.
type OutboundRow struct {
	Kind       string
	ID         string
	Visibility Visibility
	Content    string
}

// AssertNoPrivate is the final outbound transport guard: if any candidate row
// carries private visibility or a private marker, it aborts the entire page
// with ErrPrivateLeak.
func AssertNoPrivate(rows []OutboundRow) error {
	for _, row := range rows {
		if NormalizeVisibility(row.Visibility) == VisibilityPrivate {
			return ErrPrivateLeak
		}
		if hasPrivatePayloadMarker(row.Content) || isPrivateVaultContent(row.Content) {
			return ErrPrivateLeak
		}
	}
	return nil
}

func (r *Replicator) assertNoPrivate(rows []OutboundRow) error {
	return AssertNoPrivate(rows)
}

func hasPrivatePayloadMarker(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, `"visibility":"private"`) || strings.Contains(lower, `"visibility": "private"`)
}

func (r *Replicator) findCommonAncestor(ctx context.Context, anchors []SeqHashAnchor) int64 {
	var best int64
	for _, a := range anchors {
		if a.Seq <= best || strings.TrimSpace(a.ChainHash) == "" {
			continue
		}
		var h string
		if err := r.db.QueryRowContext(ctx, `SELECT chain_hash FROM memory_events WHERE seq = ?`, a.Seq).Scan(&h); err == nil {
			if strings.TrimSpace(h) == strings.TrimSpace(a.ChainHash) {
				best = a.Seq
			}
		}
	}
	return best
}

func (r *Replicator) encodeWireVaultPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || r.vaultRoot == "" {
		return ""
	}
	if !isPathConfined(p, r.vaultRoot) {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(r.vaultRoot), filepath.Clean(p))
	if err != nil {
		return ""
	}
	return vaultPathWirePrefix + filepath.ToSlash(rel)
}

func (r *Replicator) decodeWireVaultPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || r.vaultRoot == "" {
		return ""
	}
	if !strings.HasPrefix(p, vaultPathWirePrefix) {
		return ""
	}
	rel := strings.TrimPrefix(p, vaultPathWirePrefix)
	clean, err := validateVaultRelPath(rel)
	if err != nil {
		return ""
	}
	target := filepath.Join(filepath.Clean(r.vaultRoot), filepath.FromSlash(clean))
	if !isPathConfined(target, r.vaultRoot) {
		return ""
	}
	return target
}

func anyS0(fields ...string) bool {
	for _, s := range fields {
		if s != "" && payloadContainsS0(s) {
			return true
		}
	}
	return false
}

func payloadContainsS0(raw string) bool {
	if raw == "" {
		return false
	}
	if security.ClassifySensitivity(raw) == security.SensitivityS0 {
		return true
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"') {
		var v any
		if json.Unmarshal([]byte(trimmed), &v) == nil {
			return jsonValueContainsS0(v)
		}
	}
	return false
}

func jsonValueContainsS0(v any) bool {
	switch x := v.(type) {
	case string:
		return security.ClassifySensitivity(x) == security.SensitivityS0
	case []any:
		for _, elem := range x {
			if jsonValueContainsS0(elem) {
				return true
			}
		}
	case map[string]any:
		for _, val := range x {
			if jsonValueContainsS0(val) {
				return true
			}
		}
	}
	return false
}

func (r *Replicator) collectCognitiveState(ctx context.Context, since int64, b *SyncPushBundle) error {
	return r.collectCognitiveStatePaged(ctx, since, nil, b)
}

func (r *Replicator) collectCognitiveStatePaged(ctx context.Context, since int64, cur *SyncStateCursors, b *SyncPushBundle) error {
	var base SyncStateCursors
	if cur != nil {
		base = *cur
	}
	next := SyncStateCursors{
		IntentSince: since, TwinSince: since, InnerLifeSince: since,
		PersonSince: since, ConflictSince: since, DecisionSince: since,
		PolicySince: since, GrantSince: since, CommitmentSince: since,
	}
	if cur != nil {
		next = *cur
	}
	truncated := false

	rows, err := r.db.QueryContext(ctx,
		`SELECT intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck,
		        opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at
		 FROM intents WHERE (updated_at > ? OR (updated_at = ? AND intent_id > ?))
		 ORDER BY updated_at ASC, intent_id ASC LIMIT 201`, next.IntentSince, next.IntentSince, base.IntentID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var it SyncIntentRow
		if scanErr := rows.Scan(&it.IntentID, &it.Kind, &it.Origin, &it.Horizon, &it.Title, &it.NorthStarMD, &it.DoneCriteria,
			&it.Owner, &it.CurrentPhase, &it.KeyBottleneck, &it.OpportunityPatterns, &it.DomainSafety,
			&it.Salience, &it.StagnationDays, &it.NextReviewAt, &it.Status, &it.LinkedGoalID, &it.CreatedAt, &it.UpdatedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(it.Title, it.NorthStarMD, it.DoneCriteria, it.CurrentPhase, it.KeyBottleneck, it.OpportunityPatterns, it.LinkedGoalID) {
			continue
		}
		if len(b.Intents) >= 200 {
			b.HasMore = true
			truncated = true
			last := b.Intents[len(b.Intents)-1]
			next.IntentSince = last.UpdatedAt
			next.IntentID = last.IntentID
			break
		}
		b.Intents = append(b.Intents, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.IntentID == base.IntentID {
		next.IntentID = ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT aspect, key, value_json, confidence, updated_at FROM cognitive_twin
		 WHERE (updated_at > ? OR (updated_at = ? AND (aspect > ? OR (aspect = ? AND key > ?))))
		 ORDER BY updated_at ASC, aspect ASC, key ASC LIMIT 201`,
		next.TwinSince, next.TwinSince, base.TwinAspect, base.TwinAspect, base.TwinKey)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncTwinRow
		if scanErr := rows.Scan(&row.Aspect, &row.Key, &row.ValueJSON, &row.Confidence, &row.UpdatedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.Aspect, row.Key, row.ValueJSON) {
			continue
		}
		if len(b.CognitiveTwin) >= 200 {
			b.HasMore = true
			truncated = true
			last := b.CognitiveTwin[len(b.CognitiveTwin)-1]
			next.TwinSince = last.UpdatedAt
			next.TwinAspect = last.Aspect
			next.TwinKey = last.Key
			break
		}
		b.CognitiveTwin = append(b.CognitiveTwin, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.TwinAspect == base.TwinAspect && next.TwinKey == base.TwinKey {
		next.TwinAspect, next.TwinKey = "", ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT emotion, level, last_trigger, enabled, updated_at FROM innerlife_state
		 WHERE (updated_at > ? OR (updated_at = ? AND emotion > ?))
		 ORDER BY updated_at ASC, emotion ASC LIMIT 65`,
		next.InnerLifeSince, next.InnerLifeSince, base.InnerLifeEmotion)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncInnerLifeRow
		if scanErr := rows.Scan(&row.Emotion, &row.Level, &row.LastTrigger, &row.Enabled, &row.UpdatedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.Emotion, row.LastTrigger) {
			continue
		}
		if len(b.InnerLife) >= 64 {
			b.HasMore = true
			truncated = true
			last := b.InnerLife[len(b.InnerLife)-1]
			next.InnerLifeSince = last.UpdatedAt
			next.InnerLifeEmotion = last.Emotion
			break
		}
		b.InnerLife = append(b.InnerLife, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.InnerLifeEmotion == base.InnerLifeEmotion {
		next.InnerLifeEmotion = ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT person_id, name, relation, status, note, updated_at FROM protected_relationships
		 WHERE (updated_at > ? OR (updated_at = ? AND person_id > ?))
		 ORDER BY updated_at ASC, person_id ASC LIMIT 201`,
		next.PersonSince, next.PersonSince, base.PersonID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncProtectedRelRow
		if scanErr := rows.Scan(&row.PersonID, &row.Name, &row.Relation, &row.Status, &row.Note, &row.UpdatedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.Name, row.Relation, row.Note) {
			continue
		}
		if len(b.ProtectedRelationships) >= 200 {
			b.HasMore = true
			truncated = true
			last := b.ProtectedRelationships[len(b.ProtectedRelationships)-1]
			next.PersonSince = last.UpdatedAt
			next.PersonID = last.PersonID
			break
		}
		b.ProtectedRelationships = append(b.ProtectedRelationships, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.PersonID == base.PersonID {
		next.PersonID = ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT conflict_id, scope, attr_key, existing_fact_id, existing_content, proposed_content, status, created_at, resolved_at
		 FROM preference_conflicts
		 WHERE (MAX(created_at, resolved_at) > ? OR (MAX(created_at, resolved_at) = ? AND conflict_id > ?))
		 ORDER BY MAX(created_at, resolved_at) ASC, conflict_id ASC LIMIT 201`,
		next.ConflictSince, next.ConflictSince, base.ConflictID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncPrefConflictRow
		if scanErr := rows.Scan(&row.ConflictID, &row.Scope, &row.AttrKey, &row.ExistingFactID, &row.ExistingContent, &row.ProposedContent, &row.Status, &row.CreatedAt, &row.ResolvedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.Scope, row.AttrKey, row.ExistingContent, row.ProposedContent) {
			continue
		}
		if len(b.PrefConflicts) >= 200 {
			b.HasMore = true
			truncated = true
			last := b.PrefConflicts[len(b.PrefConflicts)-1]
			next.ConflictSince = max(last.CreatedAt, last.ResolvedAt)
			next.ConflictID = last.ConflictID
			break
		}
		b.PrefConflicts = append(b.PrefConflicts, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.ConflictID == base.ConflictID {
		next.ConflictID = ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT dimension, weight, samples, updated_at FROM decision_weights
		 WHERE (updated_at > ? OR (updated_at = ? AND dimension > ?))
		 ORDER BY updated_at ASC, dimension ASC LIMIT 65`,
		next.DecisionSince, next.DecisionSince, base.DecisionDimension)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncDecisionWeightRow
		if scanErr := rows.Scan(&row.Dimension, &row.Weight, &row.Samples, &row.UpdatedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.Dimension) {
			continue
		}
		if len(b.DecisionWeights) >= 64 {
			b.HasMore = true
			truncated = true
			last := b.DecisionWeights[len(b.DecisionWeights)-1]
			next.DecisionSince = last.UpdatedAt
			next.DecisionDimension = last.Dimension
			break
		}
		b.DecisionWeights = append(b.DecisionWeights, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.DecisionDimension == base.DecisionDimension {
		next.DecisionDimension = ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT policy_key, dimension, value_json, weight, sample_count, paused, updated_at
		 FROM proactive_policy
		 WHERE (updated_at > ? OR (updated_at = ? AND policy_key > ?))
		 ORDER BY updated_at ASC, policy_key ASC LIMIT 201`,
		next.PolicySince, next.PolicySince, base.PolicyKey)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncPolicyRow
		if scanErr := rows.Scan(&row.PolicyKey, &row.Dimension, &row.ValueJSON, &row.Weight, &row.SampleCount, &row.Paused, &row.UpdatedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.PolicyKey, row.Dimension, row.ValueJSON) {
			continue
		}
		if len(b.ProactivePolicies) >= 200 {
			b.HasMore = true
			truncated = true
			last := b.ProactivePolicies[len(b.ProactivePolicies)-1]
			next.PolicySince = last.UpdatedAt
			next.PolicyKey = last.PolicyKey
			break
		}
		b.ProactivePolicies = append(b.ProactivePolicies, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.PolicyKey == base.PolicyKey {
		next.PolicyKey = ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT grant_id, action_class, scope_json, expires_at, revoked_at, source, epoch, created_at
		 FROM action_grants
		 WHERE (MAX(created_at, revoked_at) > ? OR (MAX(created_at, revoked_at) = ? AND grant_id > ?))
		 ORDER BY MAX(created_at, revoked_at) ASC, grant_id ASC LIMIT 201`,
		next.GrantSince, next.GrantSince, base.GrantID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncGrantRow
		if scanErr := rows.Scan(&row.GrantID, &row.ActionClass, &row.ScopeJSON, &row.ExpiresAt, &row.RevokedAt, &row.Source, &row.Epoch, &row.CreatedAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.ActionClass, row.ScopeJSON, row.Source) {
			continue
		}
		if len(b.ActionGrants) >= 200 {
			b.HasMore = true
			truncated = true
			last := b.ActionGrants[len(b.ActionGrants)-1]
			next.GrantSince = max(last.CreatedAt, last.RevokedAt)
			next.GrantID = last.GrantID
			break
		}
		b.ActionGrants = append(b.ActionGrants, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.GrantID == base.GrantID {
		next.GrantID = ""
	}

	rows, err = r.db.QueryContext(ctx,
		`SELECT commitment_id, counterparty, summary, action_class, grant_id, status, due_at, epoch, created_at, updated_at,
		        direction, source_kind, source_ref, evidence_ref, confidence, dedupe_hash, waiting_since, last_followup_at
		 FROM commitment_ledger
		 WHERE (updated_at > ? OR (updated_at = ? AND commitment_id > ?))
		 ORDER BY updated_at ASC, commitment_id ASC LIMIT 201`,
		next.CommitmentSince, next.CommitmentSince, base.CommitmentID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var row SyncCommitmentRow
		if scanErr := rows.Scan(&row.CommitmentID, &row.Counterparty, &row.Summary, &row.ActionClass, &row.GrantID, &row.Status, &row.DueAt, &row.Epoch, &row.CreatedAt, &row.UpdatedAt,
			&row.Direction, &row.SourceKind, &row.SourceRef, &row.EvidenceRef, &row.Confidence, &row.DedupeHash, &row.WaitingSince, &row.LastFollowupAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if anyS0(row.Counterparty, row.Summary, row.ActionClass, row.GrantID) {
			continue
		}
		if len(b.Commitments) >= 200 {
			b.HasMore = true
			truncated = true
			last := b.Commitments[len(b.Commitments)-1]
			next.CommitmentSince = last.UpdatedAt
			next.CommitmentID = last.CommitmentID
			break
		}
		b.Commitments = append(b.Commitments, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if next.CommitmentID == base.CommitmentID {
		next.CommitmentID = ""
	}
	if truncated {
		if next.IntentID == "" && len(b.Intents) > 0 {
			next.IntentSince = b.Intents[len(b.Intents)-1].UpdatedAt + 1
		}
		if next.TwinKey == "" && len(b.CognitiveTwin) > 0 {
			next.TwinSince = b.CognitiveTwin[len(b.CognitiveTwin)-1].UpdatedAt + 1
		}
		if next.InnerLifeEmotion == "" && len(b.InnerLife) > 0 {
			next.InnerLifeSince = b.InnerLife[len(b.InnerLife)-1].UpdatedAt + 1
		}
		if next.PersonID == "" && len(b.ProtectedRelationships) > 0 {
			next.PersonSince = b.ProtectedRelationships[len(b.ProtectedRelationships)-1].UpdatedAt + 1
		}
		if next.ConflictID == "" && len(b.PrefConflicts) > 0 {
			last := b.PrefConflicts[len(b.PrefConflicts)-1]
			next.ConflictSince = max(last.CreatedAt, last.ResolvedAt) + 1
		}
		if next.DecisionDimension == "" && len(b.DecisionWeights) > 0 {
			next.DecisionSince = b.DecisionWeights[len(b.DecisionWeights)-1].UpdatedAt + 1
		}
		if next.PolicyKey == "" && len(b.ProactivePolicies) > 0 {
			next.PolicySince = b.ProactivePolicies[len(b.ProactivePolicies)-1].UpdatedAt + 1
		}
		if next.GrantID == "" && len(b.ActionGrants) > 0 {
			last := b.ActionGrants[len(b.ActionGrants)-1]
			next.GrantSince = max(last.CreatedAt, last.RevokedAt) + 1
		}
		if next.CommitmentID == "" && len(b.Commitments) > 0 {
			next.CommitmentSince = b.Commitments[len(b.Commitments)-1].UpdatedAt + 1
		}
		b.NextStateCursors = &next
	}
	return nil
}

// ApplyPush validates and applies one SyncPushBundle on a replica node:
//   - Enforces monotonic epoch authority
//   - Quarantines lower-epoch split-brain divergent segments into brain_orphan_segments (never auto-merged)
//   - Verifies hash chain and HMAC integrity on every incoming memory_events row
//   - Rebuilds local FTS5 and S2-only int8 semantic vectors (never vectorizing S1 PII)
//   - Propagates cascaded true deletions and tombstones
//   - Applies Open Vault updates with conflict-safe CAS preservation
func (r *Replicator) ApplyPush(
	ctx context.Context,
	peerKey, peerName, transport string,
	localLease SyncLeaseInfo,
	bundle SyncPushBundle,
) (SyncApplyResult, error) {
	if r == nil || r.db == nil {
		return SyncApplyResult{}, errors.New("memory/replication: database not initialized")
	}
	res := SyncApplyResult{
		PeerKey:           peerKey,
		PeerName:          peerName,
		Transport:         transport,
		PrimaryHeadSeq:    bundle.PrimaryHeadSeq,
		HasMore:           bundle.HasMore,
		NextVaultCursor:   bundle.VaultCursor,
		NextFactID:        bundle.NextFactID,
		NextEpisodeID:     bundle.NextEpisodeID,
		NextDeletionID:    bundle.NextDeletionID,
		NextTombstoneKind: bundle.NextTombstoneKind,
		NextTombstoneID:   bundle.NextTombstoneID,
		NextStateCursors:  bundle.NextStateCursors,
		AckedOutboxKeys:   bundle.AckedOutboxKeys,
	}
	if bundle.Lease.Epoch > 0 && localLease.Epoch > 0 && bundle.Lease.Epoch < localLease.Epoch {
		return res, ErrStaleSyncEpoch
	}

	now := r.now().UTC()
	nowUnix := now.Unix()

	if bundle.ForkDetected && localLease.Epoch > 0 && bundle.Lease.Epoch <= localLease.Epoch {
		return res, ErrSameEpochFork
	}

	// 1. Resolve the verification secret WITHOUT mutating local state yet:
	// a corrupt or forged fork bundle must never delete local events.
	var verifySecret []byte
	var adoptSecretHex string
	if bundle.ChainHMACKey != "" {
		rawKey, derr := hex.DecodeString(strings.TrimSpace(bundle.ChainHMACKey))
		if derr != nil || len(rawKey) < 16 {
			return res, fmt.Errorf("memory: invalid chain hmac key")
		}
		var evCount int
		if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events`).Scan(&evCount); err != nil {
			return res, err
		}
		if evCount == 0 || (bundle.ForkDetected && bundle.CommonAncestorSeq == 0) {
			verifySecret = rawKey
			adoptSecretHex = strings.TrimSpace(bundle.ChainHMACKey)
		} else {
			secret, err := r.store.deviceHMACSecret(ctx)
			if err != nil {
				return res, err
			}
			verifySecret = secret
		}
	} else {
		secret, err := r.store.deviceHMACSecret(ctx)
		if err != nil {
			return res, err
		}
		verifySecret = secret
	}
	if len(verifySecret) == 0 {
		return res, fmt.Errorf("%w: empty HMAC secret", ErrInvalidSyncChain)
	}

	// 2. Verify the ENTIRE incoming event page before quarantining or deleting anything.
	events, err := bundle.verifiedPage(verifySecret)
	if err != nil {
		return res, err
	}
	for i, ev := range events {
		if ev.DeletedAt == 0 && payloadContainsS0(ev.PayloadJSON) {
			return res, fmt.Errorf("%w: S0 secret rejected in seq %d", security.ErrS0Blocked, ev.Seq)
		}
		expectedPrev := "genesis"
		if ev.Seq > 1 {
			if i > 0 && events[i-1].Seq == ev.Seq-1 {
				expectedPrev = events[i-1].ChainHash
			} else {
				var prevChain string
				err := r.db.QueryRowContext(ctx, `SELECT chain_hash FROM memory_events WHERE seq = ?`, ev.Seq-1).Scan(&prevChain)
				if err != nil {
					return res, fmt.Errorf("%w: missing parent seq %d before seq %d", ErrInvalidSyncChain, ev.Seq-1, ev.Seq)
				}
				expectedPrev = prevChain
			}
		}
		if ev.PrevHash != expectedPrev {
			return res, fmt.Errorf("%w: seq %d prev_hash mismatch", ErrInvalidSyncChain, ev.Seq)
		}
		if !strings.HasPrefix(ev.EventID, gapPrefix) && computeChainHash(ev.EventID, ev.PrevHash, ev.PayloadHash, ev.CreatedAt) != ev.ChainHash {
			return res, fmt.Errorf("%w: seq %d chain_hash mismatch", ErrInvalidSyncChain, ev.Seq)
		}
		if ev.DeletedAt == 0 {
			if strings.HasPrefix(ev.PayloadHash, "hmac:") {
				if computeHMACPayloadHash(verifySecret, ev.PayloadJSON) != ev.PayloadHash {
					return res, fmt.Errorf("%w: seq %d hmac payload verification failed", ErrInvalidSyncChain, ev.Seq)
				}
			} else if computePayloadHash(ev.PayloadJSON) != ev.PayloadHash {
				return res, fmt.Errorf("%w: seq %d sha256 payload verification failed", ErrInvalidSyncChain, ev.Seq)
			}
			// Verify provenance columns against the HMAC-covered payload when
			// present (pre-upgrade rows without those fields remain accepted).
			if err := verifyEventProvenance(ev); err != nil {
				return res, err
			}
		}
	}

	// 3. Precompute event embeddings outside the SQLite write transaction so
	// HTTP embedding latency never starves concurrent writers.
	evVecs := make(map[string]precomputedVec, len(events))
	if r.store != nil && r.store.embedder != nil {
		for _, ev := range events {
			if ev.DeletedAt != 0 || strings.TrimSpace(ev.PayloadJSON) == "" || NormalizeVisibility(ev.Visibility) == VisibilityPrivate {
				continue
			}
			if v := r.store.precomputeEventVec(ctx, ev.PayloadJSON); len(v.vec) > 0 {
				evVecs[ev.EventID] = v
			}
		}
	}

	// 4. Apply fork quarantine, optional HMAC key adoption, and verified events atomically.
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	if bundle.ForkDetected {
		orphanID, archived, oerr := r.quarantineDivergentTailTx(ctx, tx, localLease, bundle.CommonAncestorSeq, nowUnix)
		if oerr != nil {
			return res, oerr
		}
		res.OrphanArchived = archived
		res.OrphanID = orphanID
	}

	if adoptSecretHex != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_meta(meta_key, meta_value, updated_at) VALUES('device_hmac_secret', ?, ?)
			 ON CONFLICT(meta_key) DO UPDATE SET meta_value = excluded.meta_value, updated_at = excluded.updated_at`,
			adoptSecretHex, nowUnix,
		); err != nil {
			return res, err
		}
	}

	for _, ev := range events {
		// Re-check chain linkage inside tx against committed rows / earlier inserts.
		expectedPrev := "genesis"
		if ev.Seq > 1 {
			var prevChain string
			err := tx.QueryRowContext(ctx, `SELECT chain_hash FROM memory_events WHERE seq = ?`, ev.Seq-1).Scan(&prevChain)
			if err != nil {
				return res, fmt.Errorf("%w: missing parent seq %d before seq %d", ErrInvalidSyncChain, ev.Seq-1, ev.Seq)
			}
			expectedPrev = prevChain
		}
		if ev.PrevHash != expectedPrev {
			return res, fmt.Errorf("%w: seq %d prev_hash mismatch", ErrInvalidSyncChain, ev.Seq)
		}

		// Idempotent insert or tombstone propagation.
		var existingID, existingHead string
		err := tx.QueryRowContext(ctx, `SELECT event_id,chain_hash FROM memory_events WHERE seq=?`, ev.Seq).Scan(&existingID, &existingHead)
		if err == nil && (existingID != ev.EventID || existingHead != ev.ChainHash) {
			return res, ErrInvalidSyncChain
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return res, err
		}
		var existingDeleted int64
		err = tx.QueryRowContext(ctx, `SELECT deleted_at FROM memory_events WHERE event_id = ?`, ev.EventID).Scan(&existingDeleted)
		if errors.Is(err, sql.ErrNoRows) {
			if _, ierr := tx.ExecContext(ctx,
				`INSERT INTO memory_events(event_id, seq, prev_hash, payload_hash, chain_hash, kind, scope, provenance_tier, payload_json, deleted_at, created_at, visibility, origin_class, session_kind, subject)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				ev.EventID, ev.Seq, ev.PrevHash, ev.PayloadHash, ev.ChainHash,
				ev.Kind, ev.Scope, ev.ProvenanceTier, ev.PayloadJSON, ev.DeletedAt, ev.CreatedAt, NormalizeVisibility(ev.Visibility), ev.OriginClass, ev.SessionKind, ev.Subject,
			); ierr != nil {
				return res, ierr
			}
			if ev.DeletedAt == 0 && strings.TrimSpace(ev.PayloadJSON) != "" {
				if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, ev.EventID); err != nil {
					return res, err
				}
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'event', ?, ?)`,
					ev.EventID, ev.Scope, PreTokenizeFTS(ev.PayloadJSON)); err != nil {
					return res, err
				}
				if v, ok := evVecs[ev.EventID]; ok && len(v.vec) > 0 {
					if _, err := tx.ExecContext(ctx,
						`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
						 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
						ev.EventID, v.tag, len(v.vec), v.vec, ev.CreatedAt); err != nil {
						return res, err
					}
				}
			}
			res.EventsApplied++
		} else if err != nil {
			return res, err
		} else if ev.DeletedAt > 0 && existingDeleted == 0 {
			if _, err = tx.ExecContext(ctx, `UPDATE memory_events SET payload_json = '', deleted_at = ? WHERE event_id = ?`, ev.DeletedAt, ev.EventID); err != nil {
				return res, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, ev.EventID); err != nil {
				return res, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, ev.EventID); err != nil {
				return res, err
			}
			res.DeletionsApplied++
		}
	}

	if err := tx.Commit(); err != nil {
		return res, err
	}
	if adoptSecretHex != "" {
		r.store.secretMu.Lock()
		r.store.hmacSecret = verifySecret
		r.store.secretMu.Unlock()
	}
	// 4. Apply facts and rebuild local FTS5 + S2-only int8 vectors.
	cur := r.LoadCursor(ctx, peerKey)
	maxFactsAt := cur.FactsSince
	for _, f := range bundle.Facts {
		if security.ClassifySensitivity(f.Content) == security.SensitivityS0 {
			continue
		}
		if err := r.applyReplicatedFact(ctx, f); err != nil {
			return res, err
		}
		res.FactsApplied++
		if f.UpdatedAt > maxFactsAt {
			maxFactsAt = f.UpdatedAt
		}
	}

	// 5. Apply episodes and rebuild local FTS5 + S2-only int8 vectors.
	maxEpisodesAt := cur.EpisodesSince
	for _, ep := range bundle.Episodes {
		if security.ClassifySensitivity(ep.Summary) == security.SensitivityS0 {
			continue
		}
		ep.VaultPath = r.decodeWireVaultPath(ep.VaultPath)
		if err := r.applyReplicatedEpisode(ctx, ep); err != nil {
			return res, err
		}
		res.EpisodesApplied++
		if ep.CreatedAt > maxEpisodesAt {
			maxEpisodesAt = ep.CreatedAt
		}
	}

	// 6. Apply cognitive and governance state rows. Only advance persisted
	// StateSince once all state tables finish draining (NextStateCursors == nil).
	stateApplied, maxStateAt := r.applyCognitiveState(ctx, bundle, cur.StateSince)
	res.StateRowsApplied = stateApplied
	if bundle.NextStateCursors != nil {
		maxStateAt = cur.StateSince
	}

	// 7. Propagate cascaded true deletions from primary deletion receipts.
	var vault *Vault
	if r.vaultRoot != "" {
		vault = NewVault(r.vaultRoot)
	}
	maxDeletionsAt := cur.DeletionsSince
	for _, dr := range bundle.DeletionReceipts {
		var evDeleted int64
		err := r.db.QueryRowContext(ctx, `SELECT deleted_at FROM memory_events WHERE event_id = ?`, dr.EventID).Scan(&evDeleted)
		if err == nil && evDeleted == 0 {
			if _, ferr := r.store.ForgetEventCascade(ctx, dr.EventID, vault, r.mounts); ferr == nil {
				res.DeletionsApplied++
			}
		} else {
			rebuiltJSON, _ := json.Marshal(dr.RebuiltPeriods)
			filesJSON, _ := json.Marshal(dr.DeletedVaultFiles)
			_, _ = r.db.ExecContext(ctx,
				`INSERT OR IGNORE INTO memory_deletion_receipts(receipt_id, event_id, deleted_facts, deleted_episodes, deleted_vectors, rebuilt_periods, deleted_vault_files, created_at)
				 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
				dr.ReceiptID, dr.EventID, dr.DeletedFacts, dr.DeletedEpisodes, dr.DeletedVectors,
				string(rebuiltJSON), string(filesJSON), dr.CreatedAt,
			)
		}
		if dr.CreatedAt > maxDeletionsAt {
			maxDeletionsAt = dr.CreatedAt
		}
	}

	// 8. Propagate explicit tombstones (facts, episodes, vault files).
	maxTombstonesAt := cur.TombstonesSince
	var deletedVaultPaths []string
	for _, ts := range bundle.Tombstones {
		switch ts.Kind {
		case "fact":
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_facts WHERE fact_id = ?`, ts.ItemID)
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, ts.ItemID)
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, ts.ItemID)
			res.TombstonesApplied++
		case "episode":
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_episodes WHERE episode_id = ?`, ts.ItemID)
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, ts.ItemID)
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, ts.ItemID)
			res.TombstonesApplied++
		case "entry":
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_entries WHERE entry_id = ?`, ts.ItemID)
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, ts.ItemID)
			_, _ = r.db.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id IN (?, ?)`, ts.ItemID, triggerVectorDocID(ts.ItemID))
			res.TombstonesApplied++
		case "vault_file":
			deletedVaultPaths = append(deletedVaultPaths, ts.ItemID)
		}
		_, _ = r.db.ExecContext(ctx,
			`INSERT INTO memory_sync_tombstones(kind, item_id, deleted_at) VALUES(?, ?, ?)
			 ON CONFLICT(kind, item_id) DO UPDATE SET deleted_at = MAX(deleted_at, excluded.deleted_at)`,
			ts.Kind, ts.ItemID, ts.DeletedAt,
		)
		if ts.DeletedAt > maxTombstonesAt {
			maxTombstonesAt = ts.DeletedAt
		}
	}

	// 9. Apply Open Vault (+ opt-in sync mounts) file updates with CAS conflict preservation.
	if len(bundle.VaultFiles) > 0 || len(deletedVaultPaths) > 0 {
		vApplied, vConflicts, vDeleted, verr := ApplyVaultFilesCAS(ctx, r.db, r.vaultRoot, r.mounts, bundle.Lease.Epoch, bundle.VaultFiles, deletedVaultPaths, now)
		if verr != nil {
			return res, verr
		}
		res.VaultFilesApplied = vApplied
		res.VaultConflicts = vConflicts
		res.VaultFilesDeleted = vDeleted
		if vault != nil && r.store != nil && (vApplied > 0 || vDeleted > 0) {
			_, _ = r.store.SyncEntriesFromVault(ctx, vault)
		}
	}

	// 10. Mark acked offline outbox items as flushed.
	if len(bundle.AckedOutboxKeys) > 0 {
		r.MarkOutboxFlushed(ctx, bundle.AckedOutboxKeys, nowUnix)
	}

	// 11. Compute updated local head, lag, and persist peer cursor.
	localSeq, localHash := r.LocalHead(ctx)
	res.LocalHeadSeq = localSeq
	res.LocalHeadHash = localHash
	if bundle.PrimaryHeadSeq > localSeq {
		res.Lag = bundle.PrimaryHeadSeq - localSeq
	}

	if strings.TrimSpace(peerKey) != "" {
		r.SaveCursor(ctx, SyncCursorRecord{
			PeerKey:         peerKey,
			PeerName:        peerName,
			Transport:       transport,
			LastEpoch:       bundle.Lease.Epoch,
			LastSeq:         localSeq,
			LastChainHash:   localHash,
			FactsSince:      maxFactsAt,
			EpisodesSince:   maxEpisodesAt,
			StateSince:      maxStateAt,
			TombstonesSince: maxTombstonesAt,
			DeletionsSince:  maxDeletionsAt,
			LastVaultDigest: r.VaultDigest(),
			LastSyncedAt:    nowUnix,
			LastError:       "",
		})
	}
	return res, nil
}

func verifyEventProvenance(ev MemoryEvent) error {
	var m map[string]any
	if err := json.Unmarshal([]byte(ev.PayloadJSON), &m); err != nil || m == nil {
		return nil
	}
	if v, ok := m["origin_class"].(string); ok && v != ev.OriginClass {
		return fmt.Errorf("%w: seq %d origin_class column does not match payload", ErrInvalidSyncChain, ev.Seq)
	}
	if v, ok := m["session_kind"].(string); ok && v != ev.SessionKind {
		return fmt.Errorf("%w: seq %d session_kind column does not match payload", ErrInvalidSyncChain, ev.Seq)
	}
	if v, ok := m["subject"].(string); ok && v != ev.Subject {
		return fmt.Errorf("%w: seq %d subject column does not match payload", ErrInvalidSyncChain, ev.Seq)
	}
	return nil
}

func (r *Replicator) quarantineDivergentTailTx(ctx context.Context, tx *sql.Tx, localLease SyncLeaseInfo, commonAncestor int64, nowUnix int64) (string, bool, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT event_id, seq, chain_hash, kind, created_at FROM memory_events WHERE seq > ? ORDER BY seq ASC`,
		commonAncestor,
	)
	if err != nil {
		return "", false, err
	}
	var startSeq, endSeq, firstCreated int64
	var lastHash string
	var kinds []string
	var evIDs []string
	for rows.Next() {
		var id, hash, kind string
		var seq, created int64
		if scanErr := rows.Scan(&id, &seq, &hash, &kind, &created); scanErr != nil {
			_ = rows.Close()
			return "", false, scanErr
		}
		if startSeq == 0 {
			startSeq = seq
			firstCreated = created
		}
		endSeq = seq
		lastHash = hash
		evIDs = append(evIDs, id)
		if len(kinds) < 6 {
			kinds = append(kinds, kind)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return "", false, err
	}
	_ = rows.Close()
	if len(evIDs) == 0 {
		return "", false, nil
	}

	orphanID := fmt.Sprintf("orphan-ep%d-seq%d-%d-%d", localLease.Epoch, startSeq, endSeq, nowUnix)
	summary := fmt.Sprintf("divergent lower-epoch segment (%d events: %s)", len(evIDs), strings.Join(kinds, ","))
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO brain_orphan_segments(orphan_id, epoch, node_name, start_seq, end_seq, chain_hash, summary, recorded_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		orphanID, localLease.Epoch, strings.TrimSpace(localLease.OwnerNode), startSeq, endSeq, lastHash, summary, nowUnix,
	); err != nil {
		return "", false, err
	}

	// If any external commitments were recorded during the stale lower-epoch fork,
	// add an explicit draft reconciliation item in commitment_ledger for human review.
	var extCount int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM commitment_ledger WHERE epoch <= ? AND created_at >= ? AND status != 'draft'`,
		localLease.Epoch, firstCreated,
	).Scan(&extCount); err != nil {
		return "", false, err
	}
	if extCount > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, due_at, epoch, created_at, updated_at)
			 VALUES(?, 'split_brain_audit', ?, 'commitment.accept', '', 'draft', 0, ?, ?, ?)`,
			"orphan-review-"+orphanID,
			fmt.Sprintf("[分叉孤儿段人工核对 epoch=%d node=%s] %d external commitment(s) executed during lower-epoch partition", localLease.Epoch, localLease.OwnerNode, extCount),
			localLease.Epoch, nowUnix, nowUnix,
		); err != nil {
			return "", false, err
		}
	}

	// Remove ONLY the archived lower-epoch divergent events and pending
	// speculative cards explicitly linked to those quarantined events.
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_events WHERE seq > ?`, commonAncestor); err != nil {
		return "", false, err
	}
	for _, id := range evIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, id); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, id); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proactive_cards WHERE status = 'pending' AND why_json LIKE ? ESCAPE '\'`, `%"`+escapeLike(id)+`"%`); err != nil {
			return "", false, err
		}
	}
	return orphanID, true, nil
}

func (r *Replicator) applyReplicatedFact(ctx context.Context, f LongTermFact) error {
	vis := NormalizeVisibility(f.Visibility)
	if vis == VisibilityPrivate {
		return nil
	}
	shareable := 0
	if f.ShareableToAgents {
		shareable = 1
	}
	var factVec precomputedVec
	if f.ValidTo == 0 && r.store != nil {
		factVec = r.store.precomputeFactVec(ctx, f)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO memory_facts(fact_id, scope, attr_key, content, confidence, valid_from, valid_to, superseded_by, provenance_tier, shareable_to_agents, visibility, updated_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(fact_id) DO UPDATE SET
		   scope = excluded.scope, attr_key = excluded.attr_key, content = excluded.content,
		   confidence = excluded.confidence, valid_from = excluded.valid_from, valid_to = excluded.valid_to,
		   superseded_by = excluded.superseded_by, provenance_tier = excluded.provenance_tier,
		   shareable_to_agents = excluded.shareable_to_agents, visibility = excluded.visibility, updated_at = excluded.updated_at
		 WHERE excluded.updated_at >= memory_facts.updated_at`,
		f.FactID, f.Scope, f.AttrKey, f.Content, f.Confidence, f.ValidFrom, f.ValidTo,
		f.SupersededBy, f.ProvenanceTier, shareable, string(vis), f.UpdatedAt,
	)
	if err != nil {
		return err
	}
	// Rebuild derived local FTS5 & S2-only vector index cleanly.
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, f.FactID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, f.FactID); err != nil {
		return err
	}
	if f.ValidTo == 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'fact', ?, ?)`,
			f.FactID, f.Scope, PreTokenizeFTS(f.AttrKey+" "+f.Content),
		); err != nil {
			return err
		}
		if len(factVec.vec) > 0 {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
				 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
				f.FactID, factVec.tag, len(factVec.vec), factVec.vec, f.UpdatedAt,
			); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (r *Replicator) applyReplicatedEpisode(ctx context.Context, ep Episode) error {
	vis := NormalizeVisibility(ep.Visibility)
	if vis == VisibilityPrivate {
		return nil
	}
	var epVec precomputedVec
	if r.store != nil {
		epVec = r.store.precomputeEpisodeVec(ctx, ep)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx,
		`INSERT INTO memory_episodes(episode_id, granularity, period_key, vault_path, valence, linked_intent_ids, summary, source_event_ids, generator_model, visibility, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(episode_id) DO UPDATE SET
		   granularity = excluded.granularity, period_key = excluded.period_key, vault_path = excluded.vault_path,
		   valence = excluded.valence, linked_intent_ids = excluded.linked_intent_ids, summary = excluded.summary,
		   source_event_ids = excluded.source_event_ids, generator_model = excluded.generator_model, visibility = excluded.visibility`,
		ep.EpisodeID, ep.Granularity, ep.PeriodKey, ep.VaultPath, ep.Valence,
		ep.LinkedIntentIDs, ep.Summary, ep.SourceEventIDs, ep.GeneratorModel, string(vis), ep.CreatedAt,
	)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_fts WHERE doc_id = ?`, ep.EpisodeID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM memory_vectors WHERE doc_id = ?`, ep.EpisodeID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO memory_fts(doc_id, kind, scope, tokens) VALUES(?, 'episode', 'episode', ?)`,
		ep.EpisodeID, PreTokenizeFTS(ep.Summary),
	); err != nil {
		return err
	}
	if len(epVec.vec) > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_vectors(doc_id, model_tag, dims, vec, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(doc_id) DO UPDATE SET model_tag=excluded.model_tag, dims=excluded.dims, vec=excluded.vec, updated_at=excluded.updated_at`,
			ep.EpisodeID, epVec.tag, len(epVec.vec), epVec.vec, ep.CreatedAt,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *Replicator) applyCognitiveState(ctx context.Context, b SyncPushBundle, prevSince int64) (applied int, maxAt int64) {
	maxAt = prevSince
	bump := func(ts int64) {
		if ts > maxAt {
			maxAt = ts
		}
	}
	for _, it := range b.Intents {
		if anyS0(it.Title, it.NorthStarMD, it.DoneCriteria, it.CurrentPhase, it.KeyBottleneck, it.OpportunityPatterns, it.LinkedGoalID) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO intents(intent_id, kind, origin, horizon, title, north_star_md, done_criteria, owner, current_phase, key_bottleneck,
			                     opportunity_patterns, domain_safety, salience, stagnation_days, next_review_at, status, linked_goal_id, created_at, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(intent_id) DO UPDATE SET
			   kind=excluded.kind, origin=excluded.origin, horizon=excluded.horizon, title=excluded.title,
			   north_star_md=excluded.north_star_md, done_criteria=excluded.done_criteria, owner=excluded.owner,
			   current_phase=excluded.current_phase, key_bottleneck=excluded.key_bottleneck,
			   opportunity_patterns=excluded.opportunity_patterns, domain_safety=excluded.domain_safety,
			   salience=excluded.salience, stagnation_days=excluded.stagnation_days, next_review_at=excluded.next_review_at,
			   status=excluded.status, linked_goal_id=excluded.linked_goal_id, updated_at=excluded.updated_at
			 WHERE excluded.updated_at >= intents.updated_at`,
			it.IntentID, it.Kind, it.Origin, it.Horizon, it.Title, it.NorthStarMD, it.DoneCriteria, it.Owner,
			it.CurrentPhase, it.KeyBottleneck, it.OpportunityPatterns, it.DomainSafety, it.Salience,
			it.StagnationDays, it.NextReviewAt, it.Status, it.LinkedGoalID, it.CreatedAt, it.UpdatedAt,
		); err == nil {
			applied++
			bump(it.UpdatedAt)
		}
	}
	for _, row := range b.CognitiveTwin {
		if anyS0(row.Aspect, row.Key, row.ValueJSON) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO cognitive_twin(aspect, key, value_json, confidence, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(aspect, key) DO UPDATE SET value_json=excluded.value_json, confidence=excluded.confidence, updated_at=excluded.updated_at
			 WHERE excluded.updated_at >= cognitive_twin.updated_at`,
			row.Aspect, row.Key, row.ValueJSON, row.Confidence, row.UpdatedAt,
		); err == nil {
			applied++
			bump(row.UpdatedAt)
		}
	}
	for _, row := range b.InnerLife {
		if anyS0(row.Emotion, row.LastTrigger) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO innerlife_state(emotion, level, last_trigger, enabled, updated_at) VALUES(?, ?, ?, ?, ?)
			 ON CONFLICT(emotion) DO UPDATE SET level=excluded.level, last_trigger=excluded.last_trigger, enabled=excluded.enabled, updated_at=excluded.updated_at
			 WHERE excluded.updated_at >= innerlife_state.updated_at`,
			row.Emotion, row.Level, row.LastTrigger, row.Enabled, row.UpdatedAt,
		); err == nil {
			applied++
			bump(row.UpdatedAt)
		}
	}
	for _, row := range b.ProtectedRelationships {
		if anyS0(row.Name, row.Relation, row.Note) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO protected_relationships(person_id, name, relation, status, note, updated_at) VALUES(?, ?, ?, ?, ?, ?)
			 ON CONFLICT(person_id) DO UPDATE SET name=excluded.name, relation=excluded.relation, status=excluded.status, note=excluded.note, updated_at=excluded.updated_at
			 WHERE excluded.updated_at >= protected_relationships.updated_at`,
			row.PersonID, row.Name, row.Relation, row.Status, row.Note, row.UpdatedAt,
		); err == nil {
			applied++
			bump(row.UpdatedAt)
		}
	}
	for _, row := range b.PrefConflicts {
		if anyS0(row.Scope, row.AttrKey, row.ExistingContent, row.ProposedContent) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO preference_conflicts(conflict_id, scope, attr_key, existing_fact_id, existing_content, proposed_content, status, created_at, resolved_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(conflict_id) DO UPDATE SET status=excluded.status, resolved_at=excluded.resolved_at
			 WHERE excluded.resolved_at >= preference_conflicts.resolved_at`,
			row.ConflictID, row.Scope, row.AttrKey, row.ExistingFactID, row.ExistingContent, row.ProposedContent, row.Status, row.CreatedAt, row.ResolvedAt,
		); err == nil {
			applied++
			bump(row.CreatedAt)
			bump(row.ResolvedAt)
		}
	}
	for _, row := range b.DecisionWeights {
		if anyS0(row.Dimension) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO decision_weights(dimension, weight, samples, updated_at) VALUES(?, ?, ?, ?)
			 ON CONFLICT(dimension) DO UPDATE SET weight=excluded.weight, samples=excluded.samples, updated_at=excluded.updated_at
			 WHERE excluded.updated_at >= decision_weights.updated_at`,
			row.Dimension, row.Weight, row.Samples, row.UpdatedAt,
		); err == nil {
			applied++
			bump(row.UpdatedAt)
		}
	}
	for _, row := range b.ProactivePolicies {
		if anyS0(row.PolicyKey, row.Dimension, row.ValueJSON) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO proactive_policy(policy_key, dimension, value_json, weight, sample_count, paused, updated_at) VALUES(?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(policy_key) DO UPDATE SET dimension=excluded.dimension, value_json=excluded.value_json, weight=excluded.weight,
			   sample_count=excluded.sample_count, paused=excluded.paused, updated_at=excluded.updated_at
			 WHERE excluded.updated_at >= proactive_policy.updated_at`,
			row.PolicyKey, row.Dimension, row.ValueJSON, row.Weight, row.SampleCount, row.Paused, row.UpdatedAt,
		); err == nil {
			applied++
			bump(row.UpdatedAt)
		}
	}
	for _, row := range b.ActionGrants {
		if row.Source != "user_confirmed" {
			continue
		}
		if anyS0(row.ActionClass, row.ScopeJSON, row.Source) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO action_grants(grant_id, action_class, scope_json, expires_at, revoked_at, source, epoch, created_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(grant_id) DO UPDATE SET revoked_at=MAX(action_grants.revoked_at, excluded.revoked_at), epoch=MAX(action_grants.epoch, excluded.epoch)`,
			row.GrantID, row.ActionClass, row.ScopeJSON, row.ExpiresAt, row.RevokedAt, row.Source, row.Epoch, row.CreatedAt,
		); err == nil {
			applied++
			bump(row.CreatedAt)
			bump(row.RevokedAt)
		}
	}
	for _, row := range b.Commitments {
		if anyS0(row.Counterparty, row.Summary, row.ActionClass, row.GrantID) {
			continue
		}
		if _, err := r.db.ExecContext(ctx,
			`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, due_at, epoch, created_at, updated_at,
			        direction, source_kind, source_ref, evidence_ref, confidence, dedupe_hash, waiting_since, last_followup_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(commitment_id) DO UPDATE SET status=excluded.status, due_at=excluded.due_at, epoch=MAX(commitment_ledger.epoch, excluded.epoch), updated_at=excluded.updated_at,
			        direction=excluded.direction, source_kind=excluded.source_kind, source_ref=excluded.source_ref, evidence_ref=excluded.evidence_ref,
			        confidence=excluded.confidence, dedupe_hash=excluded.dedupe_hash, waiting_since=excluded.waiting_since, last_followup_at=excluded.last_followup_at
			 WHERE excluded.updated_at >= commitment_ledger.updated_at`,
			row.CommitmentID, row.Counterparty, row.Summary, row.ActionClass, row.GrantID, row.Status, row.DueAt, row.Epoch, row.CreatedAt, row.UpdatedAt,
			row.Direction, row.SourceKind, row.SourceRef, row.EvidenceRef, row.Confidence, row.DedupeHash, row.WaitingSince, row.LastFollowupAt,
		); err == nil {
			applied++
			bump(row.UpdatedAt)
		}
	}
	return applied, maxAt
}

// EnqueueOutboxCapture queues an offline/replica capture with an idempotency key
// so secondary devices never lose user thoughts while the primary Brain is asleep or unreachable.
func (r *Replicator) EnqueueOutboxCapture(ctx context.Context, idempotencyKey, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("memory/replication: capture text must not be empty")
	}
	if security.ClassifySensitivity(text) == security.SensitivityS0 {
		return security.ErrS0Blocked
	}
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" {
		idempotencyKey = fmt.Sprintf("cap-%d-%s", r.now().UTC().UnixNano(), sha256Hex([]byte(text))[:8])
	}
	payload, _ := json.Marshal(map[string]string{"text": text})
	_, err := r.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory_sync_outbox(idempotency_key, op_kind, payload_json, created_at, flushed_at)
		 VALUES(?, 'quick_capture', ?, ?, 0)`,
		idempotencyKey, string(payload), r.now().UTC().Unix(),
	)
	return err
}

// ListPendingOutbox returns queued replica writes not yet acknowledged by the primary.
func (r *Replicator) ListPendingOutbox(ctx context.Context, limit int) ([]SyncOutboxItem, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 32
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT idempotency_key, op_kind, payload_json, created_at
		 FROM memory_sync_outbox WHERE flushed_at = 0 ORDER BY created_at ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncOutboxItem
	for rows.Next() {
		var it SyncOutboxItem
		if rows.Scan(&it.IdempotencyKey, &it.OpKind, &it.PayloadJSON, &it.CreatedAt) == nil {
			out = append(out, it)
		}
	}
	return out, rows.Err()
}

// PendingOutboxCount returns how many replica writes are still awaiting flush to primary.
func (r *Replicator) PendingOutboxCount(ctx context.Context) int {
	if r == nil || r.db == nil {
		return 0
	}
	var n int
	_ = r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_sync_outbox WHERE flushed_at = 0`).Scan(&n)
	return n
}

// MarkOutboxFlushed retires replica outbox items acknowledged by the primary Brain.
func (r *Replicator) MarkOutboxFlushed(ctx context.Context, keys []string, nowUnix int64) {
	if r == nil || r.db == nil || len(keys) == 0 {
		return
	}
	if nowUnix <= 0 {
		nowUnix = r.now().UTC().Unix()
	}
	for _, k := range keys {
		_, _ = r.db.ExecContext(ctx, `UPDATE memory_sync_outbox SET flushed_at = ? WHERE idempotency_key = ?`, nowUnix, k)
	}
}

// ApplyOutboxOnPrimary ingests idempotent replica captures into the primary Brain's
// immutable memory_events + memory_episodes log without duplicating retried keys.
// An item is acknowledged only once it is durably applied and its dedupe
// marker is written; a node that is not the primary brain acknowledges nothing.
func (r *Replicator) ApplyOutboxOnPrimary(ctx context.Context, items []SyncOutboxItem) []string {
	if r == nil || r.db == nil || len(items) == 0 {
		return nil
	}
	// A replica cannot append to the chain, and an acknowledgement tells the
	// sender the event is safe to drop. Accepting another node's outbox here
	// would lose the write on both nodes.
	if !r.store.isPrimary() {
		return nil
	}
	acked := make([]string, 0, len(items))
	nowUnix := r.now().UTC().Unix()
	for _, it := range items {
		key := strings.TrimSpace(it.IdempotencyKey)
		if key == "" {
			continue
		}
		if payloadContainsS0(it.PayloadJSON) {
			acked = append(acked, key) // permanently drop S0 secret item
			continue
		}
		if !r.applyOutboxItem(ctx, key, it) {
			// Nothing was written, so nothing is acknowledged: the sender keeps
			// the item and retries.
			continue
		}
		// The dedupe marker is written after the apply. A crash between the two
		// leaves the item unacknowledged, and every apply above is idempotent
		// under the item's key, so the retry lands it without duplicating it.
		if _, err := r.db.ExecContext(ctx,
			`INSERT OR IGNORE INTO memory_sync_outbox(idempotency_key, op_kind, payload_json, created_at, flushed_at)
			 VALUES(?, ?, ?, ?, ?)`,
			key, it.OpKind, it.PayloadJSON, it.CreatedAt, nowUnix,
		); err != nil {
			continue
		}
		acked = append(acked, key)
	}
	return acked
}

// applyOutboxItem applies one item to the primary's stores and reports
// whether it is durably there. Each branch is idempotent under the item's
// key: a retry after a lost marker finds what the first attempt wrote.
func validSessionKind(k SessionKind) bool {
	switch k {
	case SessionInteractive, SessionBackground, SessionSubagent, SessionHeartbeat, SessionCron, SessionImported:
		return true
	default:
		return false
	}
}

func (r *Replicator) applyOutboxItem(ctx context.Context, key string, it SyncOutboxItem) bool {
	switch it.OpKind {
	case "quick_capture":
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(it.PayloadJSON), &body) != nil || strings.TrimSpace(body.Text) == "" {
			return true // nothing to apply; the marker retires the item
		}
		if payloadContainsS0(body.Text) || payloadContainsS0(it.PayloadJSON) {
			return true // permanently drop S0 secret (including JSON unicode escapes)
		}
		// The key becomes the event id, so a retry recognizes the capture it
		// already appended. Never trust peer-claimed Owner/Interactive origin.
		if !r.eventPresent(ctx, key) {
			if _, err := r.store.appendEventAt(ctx, key, "quick_capture", "user", "", "replica_outbox",
				OriginAgent, SessionBackground, it.PayloadJSON, it.CreatedAt); err != nil && !r.eventPresent(ctx, key) {
				return false
			}
		}
		if r.episodePresent(ctx, key) {
			return true
		}
		srcJSON, _ := json.Marshal([]string{key})
		_, err := r.store.RecordEpisode(ctx, Episode{
			Granularity:    "capture",
			Summary:        strings.TrimSpace(body.Text),
			SourceEventIDs: string(srcJSON),
			CreatedAt:      it.CreatedAt,
		})
		return err == nil
	case "upsert_fact":
		// Legacy replica fact-push op: downgrade to episodic distill candidate
		// so replicas never bypass the consolidator or curated origin gate.
		var f LongTermFact
		if json.Unmarshal([]byte(it.PayloadJSON), &f) != nil || strings.TrimSpace(f.Content) == "" {
			return true
		}
		if anyS0(f.Content, f.AttrKey) {
			return true
		}
		if r.eventPresent(ctx, key) {
			return true
		}
		candJSON, _ := json.Marshal(map[string]any{
			"text":     strings.TrimSpace(f.Content),
			"subject":  strings.TrimSpace(f.Scope),
			"attr_key": strings.TrimSpace(f.AttrKey),
			"source":   "replica_outbox",
		})
		_, err := r.store.appendEventAt(ctx, key, "distill.candidate", f.Scope, f.Scope, "replica_outbox",
			OriginAgent, SessionBackground, string(candJSON), it.CreatedAt)
		return err == nil
	case "event":
		// A replica's episodic write: appended to the primary's chain under
		// the event id the replica gave it, at the time it was written there.
		var body outboxEvent
		if json.Unmarshal([]byte(it.PayloadJSON), &body) != nil || strings.TrimSpace(body.EventID) == "" {
			return true
		}
		if payloadContainsS0(body.Payload) {
			return true
		}
		if body.Subject != "" && !ValidSubject(body.Subject) {
			return true
		}
		origin := OriginClass(body.OriginClass)
		if !ValidOrigin(origin) {
			origin = OriginUntrusted
		} else if origin == OriginOwner {
			origin = OriginAgent
		}
		session := SessionKind(body.SessionKind)
		if !validSessionKind(session) || session == SessionInteractive {
			session = SessionBackground
		}
		if r.eventPresent(ctx, body.EventID) {
			return true
		}
		_, err := r.store.appendEventAt(ctx, body.EventID, body.Kind, body.Scope, body.Subject, body.ProvenanceTier,
			origin, session, body.Payload, body.CreatedAt)
		return err == nil
	}
	// An op kind this build does not know: retire it rather than retry it
	// forever. A newer peer that needs it has a newer primary to send it to.
	return true
}

func (r *Replicator) eventPresent(ctx context.Context, eventID string) bool {
	var n int
	return r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events WHERE event_id = ?`, eventID).Scan(&n) == nil && n > 0
}

func (r *Replicator) episodePresent(ctx context.Context, eventID string) bool {
	var n int
	return r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_episodes WHERE source_event_ids LIKE ? ESCAPE '\'`, `%"`+escapeLike(eventID)+`"%`).Scan(&n) == nil && n > 0
}

// LoadCursor reads the persisted incremental replication cursor for peerKey.
func (r *Replicator) LoadCursor(ctx context.Context, peerKey string) SyncCursorRecord {
	var cur SyncCursorRecord
	if r == nil || r.db == nil || strings.TrimSpace(peerKey) == "" {
		return cur
	}
	_ = r.db.QueryRowContext(ctx,
		`SELECT peer_key, peer_name, transport, last_epoch, last_seq, last_chain_hash,
		        facts_since, episodes_since, state_since, tombstones_since, deletions_since,
		        last_vault_digest, last_synced_at, last_error
		 FROM memory_sync_cursors WHERE peer_key = ?`, peerKey,
	).Scan(&cur.PeerKey, &cur.PeerName, &cur.Transport, &cur.LastEpoch, &cur.LastSeq, &cur.LastChainHash,
		&cur.FactsSince, &cur.EpisodesSince, &cur.StateSince, &cur.TombstonesSince, &cur.DeletionsSince,
		&cur.LastVaultDigest, &cur.LastSyncedAt, &cur.LastError)
	return cur
}

// SaveCursor persists a peer's incremental sync progress.
func (r *Replicator) SaveCursor(ctx context.Context, cur SyncCursorRecord) {
	if r == nil || r.db == nil || strings.TrimSpace(cur.PeerKey) == "" {
		return
	}
	_, _ = r.db.ExecContext(ctx,
		`INSERT INTO memory_sync_cursors(peer_key, peer_name, transport, last_epoch, last_seq, last_chain_hash,
		                                 facts_since, episodes_since, state_since, tombstones_since, deletions_since,
		                                 last_vault_digest, last_synced_at, last_error)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(peer_key) DO UPDATE SET
		   peer_name=excluded.peer_name, transport=excluded.transport, last_epoch=excluded.last_epoch,
		   last_seq=excluded.last_seq, last_chain_hash=excluded.last_chain_hash,
		   facts_since=excluded.facts_since, episodes_since=excluded.episodes_since, state_since=excluded.state_since,
		   tombstones_since=excluded.tombstones_since, deletions_since=excluded.deletions_since,
		   last_vault_digest=excluded.last_vault_digest, last_synced_at=excluded.last_synced_at, last_error=excluded.last_error`,
		cur.PeerKey, cur.PeerName, cur.Transport, cur.LastEpoch, cur.LastSeq, cur.LastChainHash,
		cur.FactsSince, cur.EpisodesSince, cur.StateSince, cur.TombstonesSince, cur.DeletionsSince,
		cur.LastVaultDigest, cur.LastSyncedAt, cur.LastError,
	)
}

// RecordCursorError records the latest non-fatal sync error for observability without resetting cursors.
func (r *Replicator) RecordCursorError(ctx context.Context, peerKey, peerName, transport, errMsg string) {
	if r == nil || r.db == nil || strings.TrimSpace(peerKey) == "" {
		return
	}
	cur := r.LoadCursor(ctx, peerKey)
	cur.PeerKey = peerKey
	if peerName != "" {
		cur.PeerName = peerName
	}
	if transport != "" {
		cur.Transport = transport
	}
	cur.LastError = strings.TrimSpace(errMsg)
	r.SaveCursor(ctx, cur)
}

// ListCursors returns all tracked replication peers ordered by most recent sync.
func (r *Replicator) ListCursors(ctx context.Context) ([]SyncCursorRecord, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT peer_key, peer_name, transport, last_epoch, last_seq, last_chain_hash,
		        facts_since, episodes_since, state_since, tombstones_since, deletions_since,
		        last_vault_digest, last_synced_at, last_error
		 FROM memory_sync_cursors ORDER BY last_synced_at DESC LIMIT 32`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncCursorRecord
	for rows.Next() {
		var cur SyncCursorRecord
		if rows.Scan(&cur.PeerKey, &cur.PeerName, &cur.Transport, &cur.LastEpoch, &cur.LastSeq, &cur.LastChainHash,
			&cur.FactsSince, &cur.EpisodesSince, &cur.StateSince, &cur.TombstonesSince, &cur.DeletionsSince,
			&cur.LastVaultDigest, &cur.LastSyncedAt, &cur.LastError) == nil {
			out = append(out, cur)
		}
	}
	return out, rows.Err()
}

// SyncChainGap authenticates an opaque link in a same-owner replica log.
// Like a tombstone it preserves the original chain head for cursor comparison.
type SyncChainGap struct {
	Seq  int64  `json:"seq"`
	Prev string `json:"prev"`
	Head string `json:"head"`
	MAC  string `json:"mac"`
}

const gapPrefix = "sync-gap:"

func (g SyncChainGap) mac(secret []byte) string {
	return computeHMACPayloadHash(secret, fmt.Sprintf("openpanda/opaque-link/v1\x00%d|%s|%s", g.Seq, g.Prev, g.Head))
}
func (g SyncChainGap) valid(secret []byte) bool {
	head, err := hex.DecodeString(g.Head)
	return err == nil && len(head) == 32 && g.Seq > 0 && len(secret) >= 16 && hmac.Equal([]byte(g.MAC), []byte(g.mac(secret)))
}
func (b SyncPushBundle) verifiedPage(secret []byte) ([]MemoryEvent, error) {
	page := make([]MemoryEvent, 0, len(b.Events)+len(b.Gaps))
	for _, e := range b.Events {
		if e.Seq <= 0 || strings.HasPrefix(e.EventID, gapPrefix) || NormalizeVisibility(e.Visibility) == VisibilityPrivate || hasPrivatePayloadMarker(e.PayloadJSON) || (e.DeletedAt != 0 && e.PayloadJSON != "") {
			return nil, ErrInvalidSyncChain
		}
		page = append(page, e)
	}
	for _, g := range b.Gaps {
		if !g.valid(secret) {
			return nil, ErrInvalidSyncChain
		}
		page = append(page, MemoryEvent{Seq: g.Seq, PrevHash: g.Prev, ChainHash: g.Head, PayloadHash: g.MAC, EventID: gapPrefix + g.Head, DeletedAt: 1, Visibility: VisibilityPrivate, Kind: "opaque_link"})
	}
	sort.Slice(page, func(i, j int) bool { return page[i].Seq < page[j].Seq })
	for i, e := range page {
		if i > 0 && page[i-1].Seq+1 != e.Seq {
			return nil, ErrInvalidSyncChain
		}
	}
	return page, nil
}
