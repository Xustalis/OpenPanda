// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

const (
	// memSyncPullEvery rate-limits fresh heartbeat-triggered memory sync pulls per peer.
	memSyncPullEvery = 15 * time.Second
	// memSyncMaxPages caps continuation pages per sync conversation to avoid loops.
	memSyncMaxPages = 16
	// memSyncDigestTTL caches the local vault manifest digest across heartbeats.
	memSyncDigestTTL = 5 * time.Second
)

type memSyncState struct {
	mu          sync.Mutex
	vaultRoot   string
	vaultMounts []memory.VaultMount
	pullAt      map[string]time.Time
	pullPages   map[string]int
	recvAt      map[string]time.Time
	recvPages   map[string]int
	digest      string
	digestAt    time.Time
}

// SetVaultSyncConfig configures the Open Vault root and optional opt-in
// read_write+sync mounted vaults replicated over the P2P mesh bus.
func (c *Core) SetVaultSyncConfig(vaultRoot string, mounts []memory.VaultMount) {
	c.memSync.mu.Lock()
	defer c.memSync.mu.Unlock()
	c.memSync.vaultRoot = strings.TrimSpace(vaultRoot)
	c.memSync.vaultMounts = append([]memory.VaultMount(nil), mounts...)
	c.memSync.digest = ""
	c.memSync.digestAt = time.Time{}
}

func (c *Core) replicator() *memory.Replicator {
	c.memSync.mu.Lock()
	root := c.memSync.vaultRoot
	mounts := append([]memory.VaultMount(nil), c.memSync.vaultMounts...)
	c.memSync.mu.Unlock()
	return memory.NewReplicator(c.db, root, mounts)
}

func (c *Core) cachedVaultDigest() string {
	c.memSync.mu.Lock()
	if c.memSync.digest != "" && time.Since(c.memSync.digestAt) < memSyncDigestTTL {
		d := c.memSync.digest
		c.memSync.mu.Unlock()
		return d
	}
	root := c.memSync.vaultRoot
	mounts := append([]memory.VaultMount(nil), c.memSync.vaultMounts...)
	c.memSync.mu.Unlock()

	if root == "" && len(mounts) == 0 {
		return ""
	}
	d, _, err := memory.ScanVaultManifest(root, mounts)
	if err != nil {
		return ""
	}
	c.memSync.mu.Lock()
	c.memSync.digest = d
	c.memSync.digestAt = time.Now()
	c.memSync.mu.Unlock()
	return d
}

// memorySyncPeerAllowed enforces the strict privacy boundary: personal long-term
// memory and Open Vault files ONLY replicate with same-owner mesh-tier peers
// (never guarded or open peers).
func (c *Core) memorySyncPeerAllowed(ctx context.Context, peerID string) bool {
	if strings.TrimSpace(peerID) == "" || peerID == c.nodeID {
		return false
	}
	return c.peerTrustOf(ctx, peerID) == trust.Mesh
}

func (c *Core) memSyncPullAllowed(peer string, continuation bool) bool {
	c.memSync.mu.Lock()
	defer c.memSync.mu.Unlock()
	if c.memSync.pullAt == nil {
		c.memSync.pullAt = make(map[string]time.Time)
		c.memSync.pullPages = make(map[string]int)
	}
	if !continuation {
		if last, ok := c.memSync.pullAt[peer]; ok && time.Since(last) < memSyncPullEvery {
			return false
		}
		c.memSync.pullAt[peer] = time.Now()
		c.memSync.pullPages[peer] = 0
		return true
	}
	if c.memSync.pullPages[peer] >= memSyncMaxPages {
		return false
	}
	c.memSync.pullPages[peer]++
	return true
}

func (c *Core) memSyncAnswerAllowed(peer string, continuation bool) bool {
	c.memSync.mu.Lock()
	defer c.memSync.mu.Unlock()
	if c.memSync.recvAt == nil {
		c.memSync.recvAt = make(map[string]time.Time)
		c.memSync.recvPages = make(map[string]int)
	}
	if !continuation {
		if last, ok := c.memSync.recvAt[peer]; ok && time.Since(last) < memSyncPullEvery/2 {
			return false
		}
		c.memSync.recvAt[peer] = time.Now()
		c.memSync.recvPages[peer] = 0
		return true
	}
	if c.memSync.recvPages[peer] >= memSyncMaxPages {
		return false
	}
	c.memSync.recvPages[peer]++
	return true
}

func leaseToSyncInfo(l BrainLease) memory.SyncLeaseInfo {
	return memory.SyncLeaseInfo{
		LeaseID:         l.LeaseID,
		OwnerNode:       l.OwnerNode,
		Epoch:           l.Epoch,
		FailoverMode:    l.FailoverMode,
		LastHeartbeatAt: l.LastHeartbeatAt,
		LastSyncSeq:     l.LastSyncSeq,
		LastChainHash:   l.LastChainHash,
		UpdatedAt:       l.UpdatedAt,
	}
}

func syncInfoToLease(s memory.SyncLeaseInfo) BrainLease {
	return BrainLease{
		LeaseID:         s.LeaseID,
		OwnerNode:       s.OwnerNode,
		Epoch:           s.Epoch,
		FailoverMode:    s.FailoverMode,
		LastHeartbeatAt: s.LastHeartbeatAt,
		LastSyncSeq:     s.LastSyncSeq,
		LastChainHash:   s.LastChainHash,
		UpdatedAt:       s.UpdatedAt,
	}
}

// brainSyncHeartbeatMeta computes lightweight brain/vault metadata stamped into
// outgoing P2P heartbeats so replicas detect drift in zero extra round trips.
func (c *Core) brainSyncHeartbeatMeta(ctx context.Context) (epoch int64, owner string, seq int64, hash, vaultDigest string) {
	if c.db == nil {
		return 0, "", 0, "", ""
	}
	mgr := NewBrainLeaseManager(c.db)
	lease, ok, err := mgr.Status(ctx)
	if err == nil && ok {
		epoch = lease.Epoch
		owner = lease.OwnerNode
	}
	seq, hash = c.replicator().LocalHead(ctx)
	vaultDigest = c.cachedVaultDigest()
	return epoch, owner, seq, hash, vaultDigest
}

// maybeMemorySyncPull compares a trusted mesh peer's heartbeat brain/vault state
// against our local state and initiates a cross-subnet pull when needed.
func (c *Core) maybeMemorySyncPull(ctx context.Context, peerID string, p bus.HeartbeatPayload) {
	if c.db == nil || !c.memorySyncPeerAllowed(ctx, peerID) {
		return
	}
	if p.BrainEpoch == 0 && p.BrainSeq == 0 && p.VaultDigest == "" {
		return
	}
	mgr := NewBrainLeaseManager(c.db)
	localLease, hasLease, _ := mgr.Status(ctx)
	rep := c.replicator()
	localSeq, localHash := rep.LocalHead(ctx)
	localVault := c.cachedVaultDigest()
	pendingOutbox := rep.PendingOutboxCount(ctx)

	// Decide whether peer holds newer/authoritative brain state we should pull from:
	//  1. Peer advertises strictly higher epoch.
	//  2. Peer holds equal (or initial) epoch AND is the primary owner (or we have no lease)
	//     and either has newer seq, mismatched hash, mismatched vault digest, or we have queued outbox items.
	peerIsAuthoritative := false
	if p.BrainEpoch > localLease.Epoch {
		peerIsAuthoritative = true
	} else if (!hasLease || p.BrainEpoch == localLease.Epoch) && (p.BrainOwner == "" || p.BrainOwner != c.nodeID) {
		if p.BrainOwner != "" && (localLease.OwnerNode == "" || localLease.OwnerNode == p.BrainOwner) {
			peerIsAuthoritative = true
		}
	}
	if !peerIsAuthoritative {
		return
	}
	needsSync := p.BrainEpoch > localLease.Epoch ||
		p.BrainSeq > localSeq ||
		(p.BrainSeq == localSeq && p.BrainHash != "" && p.BrainHash != localHash) ||
		(p.VaultDigest != "" && p.VaultDigest != localVault) ||
		pendingOutbox > 0
	if !needsSync {
		return
	}
	if !c.memSyncPullAllowed(peerID, false) {
		return
	}
	_ = c.sendMemorySyncPull(ctx, peerID, "", "", "", false)
}

// SyncMemoryFromMeshPeer triggers an immediate pull request to a specific mesh peer.
func (c *Core) SyncMemoryFromMeshPeer(ctx context.Context, peerID string) error {
	if c.db == nil {
		return fmt.Errorf("core/memsync: database unavailable")
	}
	if !c.memorySyncPeerAllowed(ctx, peerID) {
		return fmt.Errorf("core/memsync: peer %s is not in trusted mesh tier", peerID)
	}
	return c.sendMemorySyncPull(ctx, peerID, "", "", "", false)
}

// SyncMemoryFromAllMeshPeers kicks an immediate pull to every currently connected
// trusted mesh peer and returns how many pulls were dispatched.
func (c *Core) SyncMemoryFromAllMeshPeers(ctx context.Context) int {
	sent := 0
	for _, peerID := range c.livePeerIDs() {
		if c.SyncMemoryFromMeshPeer(ctx, peerID) == nil {
			sent++
		}
	}
	return sent
}

func (c *Core) sendMemorySyncPull(ctx context.Context, peerID, vaultCursor, afterFactID, afterEpisodeID string, continuation bool) error {
	mgr := NewBrainLeaseManager(c.db)
	localLease, ok, _ := mgr.Status(ctx)
	if !ok {
		localLease.OwnerNode = c.nodeID
	}
	rep := c.replicator()
	req, err := rep.BuildPullRequest(ctx, "mesh:"+peerID, leaseToSyncInfo(localLease), vaultCursor)
	if err != nil {
		return err
	}
	req.RequesterNode = c.nodeID
	req.AfterFactID = afterFactID
	req.AfterEpisodeID = afterEpisodeID

	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	msgID, err := newUUID()
	if err != nil {
		return err
	}
	env, err := bus.NewEnvelope(bus.MsgMemorySyncPull, c.nodeID, msgID, bus.MemorySyncPullPayload{
		Continuation: continuation,
		Data:         raw,
	})
	if err != nil {
		return err
	}
	env.To = peerID
	return c.sendTo(peerID, env)
}

// handleMemorySyncPull serves an incremental memory + Open Vault replication bundle
// over the P2P mesh (direct WS, punched UDP, or E2E-sealed blind transit relay).
func (c *Core) handleMemorySyncPull(ctx context.Context, env bus.Envelope) {
	if c.db == nil || !c.memorySyncPeerAllowed(ctx, env.From) {
		return
	}
	var p bus.MemorySyncPullPayload
	if err := env.PayloadInto(&p); err != nil || len(p.Data) == 0 {
		return
	}
	if !c.memSyncAnswerAllowed(env.From, p.Continuation) {
		return
	}
	var req memory.SyncPullRequest
	if err := json.Unmarshal(p.Data, &req); err != nil {
		return
	}

	mgr := NewBrainLeaseManager(c.db)
	localLease, ok, err := mgr.Status(ctx)
	if err != nil {
		return
	}
	if !ok {
		// Initialize local primary lease lazily if this node already holds memory.
		localSeq := mgr.LocalSyncSeq(ctx)
		localLease, err = mgr.AcquireOrHeartbeat(ctx, c.nodeID, 0, localSeq)
		if err != nil {
			return
		}
	}
	// Do not serve stale lower-epoch state if requester already has a strictly higher epoch.
	if req.RequesterEpoch > localLease.Epoch {
		return
	}

	rep := c.replicator()
	bundle, err := rep.ServePull(ctx, leaseToSyncInfo(localLease), req, true)
	if err != nil {
		c.logger.Warn("memory sync serve pull failed", "peer", env.From, "err", err)
		return
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		return
	}
	msgID, err := newUUID()
	if err != nil {
		return
	}
	outEnv, err := bus.NewEnvelope(bus.MsgMemorySyncPush, c.nodeID, msgID, bus.MemorySyncPushPayload{Data: raw})
	if err != nil {
		return
	}
	outEnv.To = env.From
	if err := c.sendTo(env.From, outEnv); err != nil {
		c.logger.Debug("memory sync push send failed", "peer", env.From, "err", err)
	}
}

// handleMemorySyncPush validates and applies an incoming P2P mesh replication bundle,
// updating local FTS5/S2 vectors, Open Vault CAS files, and BrainLease epoch metadata.
func (c *Core) handleMemorySyncPush(ctx context.Context, env bus.Envelope) {
	if c.db == nil || !c.memorySyncPeerAllowed(ctx, env.From) {
		return
	}
	var p bus.MemorySyncPushPayload
	if err := env.PayloadInto(&p); err != nil || len(p.Data) == 0 {
		return
	}
	var bundle memory.SyncPushBundle
	if err := json.Unmarshal(p.Data, &bundle); err != nil {
		return
	}

	mgr := NewBrainLeaseManager(c.db)
	localLease, _, _ := mgr.Status(ctx)
	rep := c.replicator()
	peerKey := "mesh:" + env.From
	peerName := bundle.Lease.OwnerNode
	if peerName == "" {
		peerName = env.From
	}

	res, err := rep.ApplyPush(ctx, peerKey, peerName, "mesh", leaseToSyncInfo(localLease), bundle)
	if err != nil {
		rep.RecordCursorError(ctx, peerKey, peerName, "mesh", err.Error())
		c.logger.Warn("memory sync apply failed", "peer", env.From, "err", err)
		return
	}
	if bundle.Lease.Epoch > 0 {
		_, _, _ = mgr.SyncFromPeer(ctx, syncInfoToLease(bundle.Lease))
	}
	// Invalidate cached vault digest so the next heartbeat reflects newly synced files.
	c.memSync.mu.Lock()
	c.memSync.digest = ""
	c.memSync.digestAt = time.Time{}
	c.memSync.mu.Unlock()

	if res.HasMore && c.memSyncPullAllowed(env.From, true) {
		_ = c.sendMemorySyncPull(ctx, env.From, res.NextVaultCursor, res.NextFactID, res.NextEpisodeID, true)
	}
}
