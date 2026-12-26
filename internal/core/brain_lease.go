// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	primaryBrainLeaseID      = "primary"
	FailoverModeAuto         = "auto"
	FailoverModeManual       = "manual"
	DefaultBrainOfflineAfter = 10 * time.Minute
)

var (
	// ErrStaleEpochDemoted indicates a reconnecting old Brain carries an epoch
	// behind the current lease and must demote itself to a read-only replica.
	ErrStaleEpochDemoted = errors.New("core/brain_lease: stale epoch — demote to read-only replica")
	// ErrReplicaTooStale indicates a replica's log sequence or chain hash lags behind
	// the primary; auto failover requires zero lag (docs/design/v0.2.0/intelligence-and-verification.md).
	ErrReplicaTooStale = errors.New("core/brain_lease: replica sync lag exceeds zero-lag auto-failover requirement")
	// ErrManualConfirmRequired indicates manual failover mode is configured (default)
	// and explicit user confirmation has not yet been provided.
	ErrManualConfirmRequired = errors.New("core/brain_lease: manual failover confirmation required")
	// ErrBrainStillHealthy indicates the current primary Brain heartbeat is fresh.
	ErrBrainStillHealthy = errors.New("core/brain_lease: current primary brain is still healthy")
)

// BrainLease represents the single-writer brain authority and monotonic epoch fence.
// Per the 2026-12-09 review (docs/design/v0.2.0/intelligence-and-verification.md), FailoverMode
// defaults to "manual"; opt-in "auto" mode strictly requires zero log lag.
type BrainLease struct {
	LeaseID         string `json:"lease_id"`
	OwnerNode       string `json:"owner_node"`
	Epoch           int64  `json:"epoch"`
	FailoverMode    string `json:"failover_mode"` // "manual" (default) | "auto"
	LastHeartbeatAt int64  `json:"last_heartbeat_at"`
	LastSyncSeq     int64  `json:"last_sync_seq"`
	LastChainHash   string `json:"last_chain_hash,omitempty"`
	UpdatedAt       int64  `json:"updated_at"`
}

// OrphanSegment preserves a lower-epoch split-brain divergent log segment for
// audit without ever auto-merging it into the primary hash chain.
type OrphanSegment struct {
	OrphanID   string `json:"orphan_id"`
	Epoch      int64  `json:"epoch"`
	NodeName   string `json:"node_name"`
	StartSeq   int64  `json:"start_seq"`
	EndSeq     int64  `json:"end_seq"`
	ChainHash  string `json:"chain_hash"`
	Summary    string `json:"summary"`
	RecordedAt int64  `json:"recorded_at"`
}

// BrainLeaseManager coordinates single-brain write authority using SQLite and monotonic epochs.
type BrainLeaseManager struct {
	db  *sql.DB
	now func() time.Time
}

func NewBrainLeaseManager(db *sql.DB) *BrainLeaseManager {
	return &BrainLeaseManager{db: db, now: time.Now}
}

// Status returns the current primary brain lease (or zero value if uninitialized).
func (m *BrainLeaseManager) Status(ctx context.Context) (BrainLease, bool, error) {
	var l BrainLease
	err := m.db.QueryRowContext(ctx,
		`SELECT lease_id, owner_node, epoch, failover_mode, last_heartbeat_at, last_sync_seq, last_chain_hash, updated_at
		 FROM brain_lease WHERE lease_id = ?`, primaryBrainLeaseID,
	).Scan(&l.LeaseID, &l.OwnerNode, &l.Epoch, &l.FailoverMode, &l.LastHeartbeatAt, &l.LastSyncSeq, &l.LastChainHash, &l.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BrainLease{}, false, nil
	}
	if err != nil {
		return BrainLease{}, false, err
	}
	return l, true, nil
}

// AcquireOrHeartbeat initializes the lease on first boot (default failover_mode="manual")
// or refreshes the heartbeat for the active Brain. If a reconnecting node claims
// a stale epoch, ErrStaleEpochDemoted is returned so it demotes to a read-only replica.
func (m *BrainLeaseManager) AcquireOrHeartbeat(ctx context.Context, nodeName string, claimedEpoch, syncSeq int64) (BrainLease, error) {
	nodeName = strings.TrimSpace(nodeName)
	if nodeName == "" {
		return BrainLease{}, fmt.Errorf("core/brain_lease: node name must not be empty")
	}
	now := m.now().Unix()
	localHash := m.LocalChainHeadHash(ctx)
	cur, ok, err := m.Status(ctx)
	if err != nil {
		return BrainLease{}, err
	}
	if !ok {
		l := BrainLease{
			LeaseID:         primaryBrainLeaseID,
			OwnerNode:       nodeName,
			Epoch:           1,
			FailoverMode:    FailoverModeManual,
			LastHeartbeatAt: now,
			LastSyncSeq:     syncSeq,
			LastChainHash:   localHash,
			UpdatedAt:       now,
		}
		_, err := m.db.ExecContext(ctx,
			`INSERT INTO brain_lease(lease_id, owner_node, epoch, failover_mode, last_heartbeat_at, last_sync_seq, last_chain_hash, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
			l.LeaseID, l.OwnerNode, l.Epoch, l.FailoverMode, l.LastHeartbeatAt, l.LastSyncSeq, l.LastChainHash, l.UpdatedAt,
		)
		return l, err
	}
	if claimedEpoch > 0 && claimedEpoch < cur.Epoch {
		return cur, ErrStaleEpochDemoted
	}
	if cur.OwnerNode != nodeName {
		return cur, ErrStaleEpochDemoted
	}
	cur.LastHeartbeatAt = now
	if syncSeq > cur.LastSyncSeq {
		cur.LastSyncSeq = syncSeq
	}
	if localHash != "" {
		cur.LastChainHash = localHash
	}
	cur.UpdatedAt = now
	res, err := m.db.ExecContext(ctx,
		`UPDATE brain_lease SET last_heartbeat_at = ?, last_sync_seq = ?, last_chain_hash = ?, updated_at = ?
		 WHERE lease_id = ? AND epoch = ? AND owner_node = ?`,
		cur.LastHeartbeatAt, cur.LastSyncSeq, cur.LastChainHash, cur.UpdatedAt, primaryBrainLeaseID, cur.Epoch, nodeName,
	)
	if err != nil {
		return BrainLease{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if latest, ok, serr := m.Status(ctx); serr == nil && ok {
			return latest, ErrStaleEpochDemoted
		}
		return cur, ErrStaleEpochDemoted
	}
	return cur, nil
}

// SetFailoverMode switches between "auto" (ADR-001 default) and "manual".
func (m *BrainLeaseManager) SetFailoverMode(ctx context.Context, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != FailoverModeAuto && mode != FailoverModeManual {
		return fmt.Errorf("core/brain_lease: invalid failover mode %q", mode)
	}
	_, err := m.db.ExecContext(ctx,
		`UPDATE brain_lease SET failover_mode = ?, updated_at = ? WHERE lease_id = ?`,
		mode, m.now().Unix(), primaryBrainLeaseID,
	)
	return err
}

// TryFailover promotes candidateNode to Brain with epoch+1 when the current
// owner has been offline longer than offlineThreshold.
// default mode is "manual" (requires manualConfirmed=true). When the
// user explicitly enables "auto", automatic promotion requires ZERO sync lag
// (candidateSyncSeq >= cur.LastSyncSeq) so no split-brain events can be lost.
func (m *BrainLeaseManager) TryFailover(ctx context.Context, candidateNode string, candidateSyncSeq int64, offlineThreshold time.Duration, _ int64, manualConfirmed bool) (BrainLease, error) {
	return m.TryFailoverWithHash(ctx, candidateNode, candidateSyncSeq, "", offlineThreshold, manualConfirmed)
}

// TryFailoverWithHash enforces the strict zero-lag rule including matching
// the primary's last chain hash when both sides report one.
func (m *BrainLeaseManager) TryFailoverWithHash(ctx context.Context, candidateNode string, candidateSyncSeq int64, candidateChainHash string, offlineThreshold time.Duration, manualConfirmed bool) (BrainLease, error) {
	if offlineThreshold <= 0 {
		offlineThreshold = DefaultBrainOfflineAfter
	}
	cur, ok, err := m.Status(ctx)
	if err != nil {
		return BrainLease{}, err
	}
	if !ok {
		return m.AcquireOrHeartbeat(ctx, candidateNode, 0, candidateSyncSeq)
	}
	now := m.now()
	if !manualConfirmed && now.Sub(time.Unix(cur.LastHeartbeatAt, 0)) < offlineThreshold {
		return cur, ErrBrainStillHealthy
	}
	if cur.FailoverMode == FailoverModeManual && !manualConfirmed {
		return cur, ErrManualConfirmRequired
	}
	if !manualConfirmed {
		// strict zero-lag gate: candidate replica must be caught up to exact
		// primary sequence (lag == 0) and matching head chain_hash if recorded.
		if cur.LastSyncSeq-candidateSyncSeq > 0 {
			return cur, ErrReplicaTooStale
		}
		if cur.LastChainHash != "" && (strings.TrimSpace(candidateChainHash) == "" || strings.TrimSpace(candidateChainHash) != cur.LastChainHash) {
			return cur, ErrReplicaTooStale
		}
	}

	nextHash := strings.TrimSpace(candidateChainHash)
	if nextHash == "" {
		nextHash = cur.LastChainHash
	}
	next := BrainLease{
		LeaseID:         primaryBrainLeaseID,
		OwnerNode:       strings.TrimSpace(candidateNode),
		Epoch:           cur.Epoch + 1,
		FailoverMode:    cur.FailoverMode,
		LastHeartbeatAt: now.Unix(),
		LastSyncSeq:     maxInt64(cur.LastSyncSeq, candidateSyncSeq),
		LastChainHash:   nextHash,
		UpdatedAt:       now.Unix(),
	}
	res, err := m.db.ExecContext(ctx,
		`UPDATE brain_lease SET owner_node = ?, epoch = ?, last_heartbeat_at = ?, last_sync_seq = ?, last_chain_hash = ?, updated_at = ?
		 WHERE lease_id = ? AND epoch = ?`,
		next.OwnerNode, next.Epoch, next.LastHeartbeatAt, next.LastSyncSeq, next.LastChainHash, next.UpdatedAt, primaryBrainLeaseID, cur.Epoch,
	)
	if err != nil {
		return BrainLease{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return BrainLease{}, ErrStaleEpochDemoted
	}
	return next, nil
}

// LocalChainHeadHash returns the chain_hash of the latest memory_events row.
func (m *BrainLeaseManager) LocalChainHeadHash(ctx context.Context) string {
	if m == nil || m.db == nil {
		return ""
	}
	var h string
	_ = m.db.QueryRowContext(ctx, `SELECT chain_hash FROM memory_events ORDER BY seq DESC LIMIT 1`).Scan(&h)
	return strings.TrimSpace(h)
}

// RecordOrphanSegment logs a lower-epoch split-brain fork segment strictly as
// an audit-only orphan (NEVER auto-merged). If externalActionsSummary is non-empty,
// it is also recorded as a draft row in commitment_ledger for human reconciliation.
func (m *BrainLeaseManager) RecordOrphanSegment(ctx context.Context, seg OrphanSegment, externalActionsSummary string) (OrphanSegment, error) {
	now := m.now().Unix()
	if strings.TrimSpace(seg.OrphanID) == "" {
		seg.OrphanID = fmt.Sprintf("orphan-ep%d-%d", seg.Epoch, now)
	}
	seg.RecordedAt = now
	if _, err := m.db.ExecContext(ctx,
		`INSERT INTO brain_orphan_segments(orphan_id, epoch, node_name, start_seq, end_seq, chain_hash, summary, recorded_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		seg.OrphanID, seg.Epoch, strings.TrimSpace(seg.NodeName), seg.StartSeq, seg.EndSeq,
		strings.TrimSpace(seg.ChainHash), strings.TrimSpace(seg.Summary), seg.RecordedAt,
	); err != nil {
		return OrphanSegment{}, err
	}
	if ext := strings.TrimSpace(externalActionsSummary); ext != "" {
		cid := "orphan-review-" + seg.OrphanID
		_, _ = m.db.ExecContext(ctx,
			`INSERT OR IGNORE INTO commitment_ledger(commitment_id, counterparty, summary, action_class, grant_id, status, due_at, epoch, created_at, updated_at)
			 VALUES(?, 'split_brain_audit', ?, 'commitment.accept', '', 'draft', 0, ?, ?, ?)`,
			cid, fmt.Sprintf("[分叉孤儿段人工核对 epoch=%d node=%s] %s", seg.Epoch, seg.NodeName, ext), seg.Epoch, now, now,
		)
	}
	return seg, nil
}

// ListOrphanSegments returns recorded split-brain orphan audit entries newest first.
func (m *BrainLeaseManager) ListOrphanSegments(ctx context.Context, limit int) ([]OrphanSegment, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := m.db.QueryContext(ctx,
		`SELECT orphan_id, epoch, node_name, start_seq, end_seq, chain_hash, summary, recorded_at
		 FROM brain_orphan_segments ORDER BY recorded_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrphanSegment
	for rows.Next() {
		var s OrphanSegment
		if err := rows.Scan(&s.OrphanID, &s.Epoch, &s.NodeName, &s.StartSeq, &s.EndSeq, &s.ChainHash, &s.Summary, &s.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// FenceWrite enforces single-writer authority before mutating brain-owned state.
func (m *BrainLeaseManager) FenceWrite(ctx context.Context, nodeName string, claimedEpoch int64) error {
	cur, ok, err := m.Status(ctx)
	if err != nil || !ok {
		return err
	}
	if cur.OwnerNode != nodeName || claimedEpoch < cur.Epoch {
		return ErrStaleEpochDemoted
	}
	return nil
}

// LocalSyncSeq returns the highest monotonic seq present in memory_events.
func (m *BrainLeaseManager) LocalSyncSeq(ctx context.Context) int64 {
	if m == nil || m.db == nil {
		return 0
	}
	var seq sql.NullInt64
	_ = m.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM memory_events`).Scan(&seq)
	if seq.Valid {
		return seq.Int64
	}
	return 0
}

// SyncFromPeer adopts a peer BrainLease when the peer carries a strictly higher
// monotonic epoch (or fresher heartbeat from the SAME owner at the same epoch),
// ensuring a reconnecting former primary observes leadership transfer and demotes
// without letting wall-clock skew steal an active epoch.
func (m *BrainLeaseManager) SyncFromPeer(ctx context.Context, peer BrainLease) (BrainLease, bool, error) {
	if strings.TrimSpace(peer.OwnerNode) == "" || peer.Epoch <= 0 {
		return BrainLease{}, false, nil
	}
	cur, ok, err := m.Status(ctx)
	if err != nil {
		return BrainLease{}, false, err
	}
	if ok && peer.Epoch < cur.Epoch {
		return cur, false, nil
	}
	if ok && peer.Epoch == cur.Epoch && (peer.OwnerNode != cur.OwnerNode || peer.LastHeartbeatAt <= cur.LastHeartbeatAt) {
		return cur, false, nil
	}
	mode := peer.FailoverMode
	if mode != FailoverModeAuto && mode != FailoverModeManual {
		mode = FailoverModeManual
	}
	now := m.now().Unix()
	if !ok {
		res, err := m.db.ExecContext(ctx,
			`INSERT INTO brain_lease(lease_id, owner_node, epoch, failover_mode, last_heartbeat_at, last_sync_seq, last_chain_hash, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(lease_id) DO UPDATE SET
			   owner_node = excluded.owner_node,
			   epoch = excluded.epoch,
			   failover_mode = excluded.failover_mode,
			   last_heartbeat_at = excluded.last_heartbeat_at,
			   last_sync_seq = excluded.last_sync_seq,
			   last_chain_hash = excluded.last_chain_hash,
			   updated_at = excluded.updated_at
			 WHERE brain_lease.epoch < excluded.epoch
			    OR (brain_lease.epoch = excluded.epoch AND brain_lease.owner_node = excluded.owner_node AND brain_lease.last_heartbeat_at < excluded.last_heartbeat_at)`,
			primaryBrainLeaseID, peer.OwnerNode, peer.Epoch, mode, peer.LastHeartbeatAt, peer.LastSyncSeq, peer.LastChainHash, now,
		)
		if err != nil {
			return BrainLease{}, false, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			latest, _, _ := m.Status(ctx)
			return latest, false, nil
		}
	} else {
		res, err := m.db.ExecContext(ctx,
			`UPDATE brain_lease SET owner_node = ?, epoch = ?, failover_mode = ?, last_heartbeat_at = ?, last_sync_seq = ?, last_chain_hash = ?, updated_at = ?
			 WHERE lease_id = ? AND (epoch < ? OR (epoch = ? AND owner_node = ? AND last_heartbeat_at < ?))`,
			peer.OwnerNode, peer.Epoch, mode, peer.LastHeartbeatAt, peer.LastSyncSeq, peer.LastChainHash, now,
			primaryBrainLeaseID, peer.Epoch, peer.Epoch, peer.OwnerNode, peer.LastHeartbeatAt,
		)
		if err != nil {
			return BrainLease{}, false, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			latest, _, _ := m.Status(ctx)
			return latest, false, nil
		}
	}
	peer.LeaseID = primaryBrainLeaseID
	peer.FailoverMode = mode
	peer.UpdatedAt = now
	return peer, true, nil
}

// BrainPeerTarget identifies one remote OpenPanda panel endpoint for HTTP/HTTPS
// cross-subnet lease and memory/Vault replication (Tailscale, WireGuard, VPS, LAN).
type BrainPeerTarget struct {
	Name  string
	URL   string
	Token string // optional explicit Bearer token; X-Panda-Mesh-Auth is always attached when SharedSecret is set
}

// BrainLeaseLoopConfig configures the continuous background single-brain
// heartbeat, incremental cross-subnet replication, and failover watchdog loop.
type BrainLeaseLoopConfig struct {
	NodeName         string
	Interval         time.Duration
	OfflineThreshold time.Duration
	MaxSyncLag       int64
	PeerURLs         []string            // legacy plain peer URLs
	PeerTargets      []BrainPeerTarget   // structured peer URLs with optional per-peer Bearer tokens
	SharedSecret     string              // network.shared_secret for X-Panda-Mesh-Auth HMAC signing
	VaultRoot        string              // Open Vault directory synced alongside SQLite memory
	VaultMounts      []memory.VaultMount // optional opt-in read_write+sync mounted vaults
	MaxSyncPages     int                 // max replication pages pulled per peer per tick (default 8)
	HTTPClient       *http.Client
	OnRoleChange     func(isPrimary bool, epoch int64)
}

func (cfg BrainLeaseLoopConfig) effectiveTargets() []BrainPeerTarget {
	seen := make(map[string]bool)
	var out []BrainPeerTarget
	for _, t := range cfg.PeerTargets {
		u := strings.TrimRight(strings.TrimSpace(t.URL), "/")
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, BrainPeerTarget{
			Name:  strings.TrimSpace(t.Name),
			URL:   u,
			Token: strings.TrimSpace(t.Token),
		})
	}
	for _, raw := range cfg.PeerURLs {
		u := strings.TrimRight(strings.TrimSpace(raw), "/")
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, BrainPeerTarget{URL: u})
	}
	return out
}

func (m *BrainLeaseManager) attachHTTPAuth(req *http.Request, body []byte, token, sharedSecret string) {
	if tok := strings.TrimSpace(token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if secret := strings.TrimSpace(sharedSecret); secret != "" {
		SignBrainHTTPRequest(req, body, secret, m.now())
	}
}

func isLoopbackPeerHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func validateBrainPeerURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return fmt.Errorf("core/brain_lease: invalid peer URL %q", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !isLoopbackPeerHost(parsed.Hostname()) {
			return fmt.Errorf("core/brain_lease: non-loopback peer URL must use https: %q", raw)
		}
	default:
		return fmt.Errorf("core/brain_lease: unsupported peer URL scheme %q", parsed.Scheme)
	}
	if security.ProxyTargetMetadata(raw) {
		return fmt.Errorf("core/brain_lease: metadata endpoint blocked: %q", raw)
	}
	return nil
}

var defaultBrainPeerTransport = &http.Transport{
	Proxy:                 security.ProxyForRequest,
	DialContext:           security.GuardedDialContext(&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}),
	ForceAttemptHTTP2:     true,
	MaxIdleConns:          32,
	MaxIdleConnsPerHost:   8,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
}

func brainPeerHTTPClient(base *http.Client) *http.Client {
	var cl http.Client
	if base != nil {
		cl = *base
	} else {
		cl = http.Client{
			Timeout:   15 * time.Second,
			Transport: defaultBrainPeerTransport,
		}
	}
	prevRedirect := cl.CheckRedirect
	cl.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("core/brain_lease: too many redirects")
		}
		if err := validateBrainPeerURL(req.URL.String()); err != nil {
			return err
		}
		if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			req.Header.Del("Authorization")
			req.Header.Del("X-Panda-Mesh-Auth")
			req.Header.Del("X-Panda-Mesh-Timestamp")
			req.Header.Del("X-Panda-Mesh-Nonce")
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}
	return &cl
}

// SyncFromHTTPPeer polls one remote peer's /api/assistant/brain status and,
// whenever the peer holds authoritative brain state (higher epoch, or active
// primary owner different from this node), pulls paged memory_events, facts,
// episodes, cognitive state, deletion receipts, tombstones, and Open Vault files
// until converged (or MaxSyncPages reached).
func (m *BrainLeaseManager) SyncFromHTTPPeer(ctx context.Context, cfg BrainLeaseLoopConfig, target BrainPeerTarget) (memory.SyncApplyResult, BrainLease, error) {
	u := strings.TrimRight(strings.TrimSpace(target.URL), "/")
	if u == "" {
		return memory.SyncApplyResult{}, BrainLease{}, fmt.Errorf("core/brain_lease: empty peer URL")
	}
	if err := validateBrainPeerURL(u); err != nil {
		return memory.SyncApplyResult{}, BrainLease{}, err
	}
	client := brainPeerHTTPClient(cfg.HTTPClient)
	node := strings.TrimSpace(cfg.NodeName)
	rep := memory.NewReplicator(m.db, cfg.VaultRoot, cfg.VaultMounts)
	peerKey := "http:" + u

	// 1. Fetch remote lease status first.
	statusReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u+"/api/assistant/brain", nil)
	if err != nil {
		return memory.SyncApplyResult{}, BrainLease{}, err
	}
	m.attachHTTPAuth(statusReq, nil, target.Token, cfg.SharedSecret)
	statusResp, err := client.Do(statusReq)
	if err != nil {
		rep.RecordCursorError(ctx, peerKey, target.Name, "http", err.Error())
		return memory.SyncApplyResult{}, BrainLease{}, err
	}
	var statusPayload struct {
		Initialized bool       `json:"initialized"`
		Lease       BrainLease `json:"lease"`
	}
	statusCode := statusResp.StatusCode
	decodeErr := json.NewDecoder(io.LimitReader(statusResp.Body, 1<<20)).Decode(&statusPayload)
	_ = statusResp.Body.Close()
	if statusCode != http.StatusOK || decodeErr != nil {
		errMsg := fmt.Sprintf("peer status HTTP %d", statusCode)
		if decodeErr != nil {
			errMsg = decodeErr.Error()
		}
		rep.RecordCursorError(ctx, peerKey, target.Name, "http", errMsg)
		return memory.SyncApplyResult{}, BrainLease{}, errors.New(errMsg)
	}
	if !statusPayload.Initialized {
		cur, _, _ := m.Status(ctx)
		return memory.SyncApplyResult{PeerKey: peerKey, PeerName: target.Name, Transport: "http"}, cur, nil
	}

	remoteLease := statusPayload.Lease
	localLease, hasLocal, _ := m.Status(ctx)

	// Decide whether remote peer holds authoritative state we should pull from.
	shouldPull := false
	if remoteLease.Epoch > localLease.Epoch {
		shouldPull = true
	} else if (!hasLocal || remoteLease.Epoch == localLease.Epoch) &&
		strings.TrimSpace(remoteLease.OwnerNode) != "" &&
		strings.TrimSpace(remoteLease.OwnerNode) != node {
		shouldPull = true
	}
	if !shouldPull {
		merged, _, _ := m.SyncFromPeer(ctx, remoteLease)
		return memory.SyncApplyResult{PeerKey: peerKey, PeerName: target.Name, Transport: "http"}, merged, nil
	}

	// 2. Pull paged memory + Vault replication bundles until caught up (Lag == 0).
	maxPages := cfg.MaxSyncPages
	if maxPages <= 0 {
		maxPages = 8
	}
	var agg memory.SyncApplyResult
	agg.PeerKey = peerKey
	agg.PeerName = target.Name
	if agg.PeerName == "" {
		agg.PeerName = remoteLease.OwnerNode
	}
	agg.Transport = "http"

	vaultCursor := ""
	afterFactID := ""
	afterEpisodeID := ""
	afterDeletionID := ""
	afterTombstoneKind := ""
	afterTombstoneID := ""
	var stateCursors *memory.SyncStateCursors
	finalLease := remoteLease

	for page := 0; page < maxPages; page++ {
		curLocal, _, _ := m.Status(ctx)
		pullReqBody, berr := rep.BuildPullRequest(ctx, peerKey, leaseToSyncInfo(curLocal), vaultCursor)
		if berr != nil {
			return agg, finalLease, berr
		}
		pullReqBody.RequesterNode = node
		pullReqBody.AfterFactID = afterFactID
		pullReqBody.AfterEpisodeID = afterEpisodeID
		pullReqBody.AfterDeletionID = afterDeletionID
		pullReqBody.AfterTombstoneKind = afterTombstoneKind
		pullReqBody.AfterTombstoneID = afterTombstoneID
		pullReqBody.StateCursors = stateCursors

		rawBody, merr := json.Marshal(pullReqBody)
		if merr != nil {
			return agg, finalLease, merr
		}
		pullReq, rerr := http.NewRequestWithContext(ctx, http.MethodPost, u+"/api/assistant/brain/replicate/pull", bytes.NewReader(rawBody))
		if rerr != nil {
			return agg, finalLease, rerr
		}
		pullReq.Header.Set("Content-Type", "application/json")
		m.attachHTTPAuth(pullReq, rawBody, target.Token, cfg.SharedSecret)

		pullResp, derr := client.Do(pullReq)
		if derr != nil {
			rep.RecordCursorError(ctx, peerKey, agg.PeerName, "http", derr.Error())
			return agg, finalLease, derr
		}
		if pullResp.StatusCode == http.StatusNotFound {
			// Backward compatibility with older peers serving only /api/assistant/brain.
			_ = pullResp.Body.Close()
			merged, _, _ := m.SyncFromPeer(ctx, remoteLease)
			return agg, merged, nil
		}
		if pullResp.StatusCode != http.StatusOK {
			_ = pullResp.Body.Close()
			errMsg := fmt.Sprintf("replicate pull HTTP %d", pullResp.StatusCode)
			rep.RecordCursorError(ctx, peerKey, agg.PeerName, "http", errMsg)
			return agg, finalLease, errors.New(errMsg)
		}
		var bundle memory.SyncPushBundle
		derr = json.NewDecoder(io.LimitReader(pullResp.Body, 32<<20)).Decode(&bundle)
		_ = pullResp.Body.Close()
		if derr != nil {
			rep.RecordCursorError(ctx, peerKey, agg.PeerName, "http", derr.Error())
			return agg, finalLease, derr
		}

		applied, aerr := rep.ApplyPush(ctx, peerKey, agg.PeerName, "http", leaseToSyncInfo(curLocal), bundle)
		if aerr != nil {
			rep.RecordCursorError(ctx, peerKey, agg.PeerName, "http", aerr.Error())
			return agg, finalLease, aerr
		}
		agg.EventsApplied += applied.EventsApplied
		agg.FactsApplied += applied.FactsApplied
		agg.EpisodesApplied += applied.EpisodesApplied
		agg.StateRowsApplied += applied.StateRowsApplied
		agg.DeletionsApplied += applied.DeletionsApplied
		agg.TombstonesApplied += applied.TombstonesApplied
		agg.VaultFilesApplied += applied.VaultFilesApplied
		agg.VaultFilesDeleted += applied.VaultFilesDeleted
		agg.VaultConflicts = append(agg.VaultConflicts, applied.VaultConflicts...)
		if applied.OrphanArchived {
			agg.OrphanArchived = true
			agg.OrphanID = applied.OrphanID
		}
		agg.LocalHeadSeq = applied.LocalHeadSeq
		agg.LocalHeadHash = applied.LocalHeadHash
		agg.PrimaryHeadSeq = applied.PrimaryHeadSeq
		agg.Lag = applied.Lag
		agg.HasMore = applied.HasMore
		agg.AckedOutboxKeys = append(agg.AckedOutboxKeys, applied.AckedOutboxKeys...)

		if bundle.Lease.Epoch > 0 {
			finalLease = syncInfoToLease(bundle.Lease)
			_, _, _ = m.SyncFromPeer(ctx, finalLease)
		}
		if !applied.HasMore {
			break
		}
		vaultCursor = applied.NextVaultCursor
		afterFactID = applied.NextFactID
		afterEpisodeID = applied.NextEpisodeID
		afterDeletionID = applied.NextDeletionID
		afterTombstoneKind = applied.NextTombstoneKind
		afterTombstoneID = applied.NextTombstoneID
		stateCursors = applied.NextStateCursors
	}

	merged, _, _ := m.SyncFromPeer(ctx, finalLease)
	return agg, merged, nil
}

// SyncNow triggers an immediate incremental memory & Open Vault replication cycle
// across all configured HTTP peer targets, returning per-peer results.
func (m *BrainLeaseManager) SyncNow(ctx context.Context, cfg BrainLeaseLoopConfig) ([]memory.SyncApplyResult, error) {
	targets := cfg.effectiveTargets()
	if len(targets) == 0 {
		return nil, nil
	}
	results := make([]memory.SyncApplyResult, 0, len(targets))
	var firstErr error
	for _, t := range targets {
		res, _, err := m.SyncFromHTTPPeer(ctx, cfg, t)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		results = append(results, res)
	}
	return results, firstErr
}

// StepOnce runs one deterministic tick of the single-brain watchdog:
//   - Polls configured HTTP peers to sync higher-epoch leadership AND replicate
//     incremental personal memory, cognitive state, deletions, and Open Vault files.
//   - Refreshes the lease heartbeat if this node is the active Brain.
//   - Attempts automatic failover (in opt-in "auto" mode) only when the current
//     Brain has been offline longer than OfflineThreshold and this replica has zero lag.
func (m *BrainLeaseManager) StepOnce(ctx context.Context, cfg BrainLeaseLoopConfig) (isPrimary bool, lease BrainLease, err error) {
	node := strings.TrimSpace(cfg.NodeName)
	if node == "" {
		return false, BrainLease{}, fmt.Errorf("core/brain_lease: node name required")
	}
	for _, t := range cfg.effectiveTargets() {
		_, _, _ = m.SyncFromHTTPPeer(ctx, cfg, t)
	}

	localSeq := m.LocalSyncSeq(ctx)
	cur, ok, err := m.Status(ctx)
	if err != nil {
		return false, BrainLease{}, err
	}
	if !ok || cur.OwnerNode == node {
		next, aerr := m.AcquireOrHeartbeat(ctx, node, cur.Epoch, localSeq)
		if aerr != nil {
			return false, next, aerr
		}
		return true, next, nil
	}

	// Another node currently owns the lease: attempt auto-failover only if explicitly enabled & zero lag.
	localHash := m.LocalChainHeadHash(ctx)
	promoted, ferr := m.TryFailoverWithHash(ctx, node, localSeq, localHash, cfg.OfflineThreshold, false)
	if ferr == nil {
		return true, promoted, nil
	}
	if errors.Is(ferr, ErrBrainStillHealthy) || errors.Is(ferr, ErrManualConfirmRequired) || errors.Is(ferr, ErrReplicaTooStale) {
		return false, cur, nil
	}
	return false, cur, ferr
}

// RunLeaseLoop continuously maintains single-brain heartbeat and automatic
// failover watchdog checks until ctx is cancelled.
func (m *BrainLeaseManager) RunLeaseLoop(ctx context.Context, cfg BrainLeaseLoopConfig) {
	interval := cfg.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	var haveRole bool
	var wasPrimary bool
	var lastEpoch int64
	runStep := func() {
		primary, lease, err := m.StepOnce(ctx, cfg)
		if err != nil {
			return
		}
		if cfg.OnRoleChange != nil && (!haveRole || primary != wasPrimary || lease.Epoch != lastEpoch) {
			haveRole = true
			wasPrimary = primary
			lastEpoch = lease.Epoch
			cfg.OnRoleChange(primary, lease.Epoch)
		}
	}
	runStep()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runStep()
		}
	}
}

func maxInt64(a, b int64) int64 {
	if a >= b {
		return a
	}
	return b
}
