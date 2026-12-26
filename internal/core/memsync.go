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
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

const (
	// memSyncPullEvery rate-limits fresh heartbeat-triggered memory sync pulls per peer.
	memSyncPullEvery = 15 * time.Second
	// memSyncMaxPages caps continuation pages per sync conversation to avoid loops.
	memSyncMaxPages = 16
	// memSyncDigestTTL caches the local vault manifest digest across heartbeats.
	memSyncDigestTTL = 5 * time.Second

	// memSyncKindSocial identifies lightweight offline-catchup social sync pulls.
	// Full-state replication needs no kind tag: its request and response shapes
	// (memory.SyncPullRequest / SyncPushBundle) are already distinct from the
	// social ones, and ApplySocialSyncResponse refuses any response that does
	// not carry this kind.
	memSyncKindSocial = "social"

	// SocialSyncOfflineThreshold is how long a peer must have been offline
	// before an automatic lightweight SocialSyncPull is issued on reconnect.
	SocialSyncOfflineThreshold = 6 * time.Hour
	// SocialSyncDefaultLimit caps the number of high-importance summaries returned.
	SocialSyncDefaultLimit = 10
	// SocialGroupDefaultLimit caps group events returned by one offline catch-up.
	SocialGroupDefaultLimit = 200
)

// SocialSyncRequest is the dedicated payload for lightweight post-offline
// social catchup (strictly separate from memory.SyncPullRequest).
type SocialSyncRequest struct {
	Kind           string `json:"kind"`
	RequesterNode  string `json:"requester_node"`
	SinceTS        int64  `json:"since_ts"`
	AfterEventHash string `json:"after_event_hash,omitempty"`
	Limit          int    `json:"limit"`
}

// SocialSyncNote is one high-importance, non-private user summary returned by
// a mesh peer during SocialSyncPull.
type SocialSyncNote struct {
	EventHash  string            `json:"event_hash"`
	FromPeerID string            `json:"from_peer_id"`
	FromName   string            `json:"from_name"`
	Summary    string            `json:"summary"`
	Importance int               `json:"importance"`
	TTL        int64             `json:"ttl"`
	Visibility memory.Visibility `json:"visibility"`
}

// SocialSyncResponse carries bounded social catchup notes that land only in
// peer_notes (never touching memory_events, memory_facts, or memory_episodes).
type SocialSyncResponse struct {
	Kind             string               `json:"kind"`
	Notes            []SocialSyncNote     `json:"notes"`
	GroupEvents      []bus.PeerGroupEvent `json:"group_events,omitempty"`
	CursorReceivedAt int64                `json:"cursor_received_at,omitempty"`
	CursorEventHash  string               `json:"cursor_event_hash,omitempty"`
}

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
	// partner* carry the private partner section of the heartbeat: the last
	// digest sent, the beat counter behind the periodic re-statement, and the
	// hook that clears a partner thread's unread badge on a peer's read.
	partnerConns     map[string]*bus.Conn
	receiptCursor    string
	calendarCursor   string
	socialCursorHash map[string]string
	partnerDigest    string
	partnerBeat      uint64
	partnerRead      func(context.Context, []string)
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

// peerIsAuthoritative reports whether a peer's heartbeat makes it a source to
// pull brain state from. Only the node that holds the lease answers for the
// chain: a replica reporting the same owner has a copy of it, and the pull
// hands it our outbox — it cannot append, so an acknowledgement from it would
// lose the writes. A peer in a newer term is followed only when it is the
// owner of that term.
func peerIsAuthoritative(p bus.HeartbeatPayload, peerID string, local BrainLease, hasLease bool, self string) bool {
	owner := strings.TrimSpace(p.BrainOwner)
	if owner == "" || owner == self || owner != peerID {
		return false
	}
	if !hasLease {
		return true
	}
	if p.BrainEpoch > local.Epoch {
		return true
	}
	return p.BrainEpoch == local.Epoch && (local.OwnerNode == "" || local.OwnerNode == owner)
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

	if !peerIsAuthoritative(p, peerID, localLease, hasLease, c.nodeID) {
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
	_ = c.sendMemorySyncPull(ctx, peerID, memSyncContinuation{}, false)
}

// SyncMemoryFromMeshPeer triggers an immediate pull request to a specific mesh peer.
func (c *Core) SyncMemoryFromMeshPeer(ctx context.Context, peerID string) error {
	if c.db == nil {
		return fmt.Errorf("core/memsync: database unavailable")
	}
	if !c.memorySyncPeerAllowed(ctx, peerID) {
		return fmt.Errorf("core/memsync: peer %s is not in trusted mesh tier", peerID)
	}
	return c.sendMemorySyncPull(ctx, peerID, memSyncContinuation{}, false)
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

type memSyncContinuation struct {
	vaultCursor        string
	afterFactID        string
	afterEpisodeID     string
	afterDeletionID    string
	afterTombstoneKind string
	afterTombstoneID   string
	stateCursors       *memory.SyncStateCursors
}

func (c *Core) sendMemorySyncPull(ctx context.Context, peerID string, cont memSyncContinuation, continuation bool) error {
	mgr := NewBrainLeaseManager(c.db)
	localLease, ok, _ := mgr.Status(ctx)
	if !ok {
		localLease.OwnerNode = c.nodeID
	}
	rep := c.replicator()
	req, err := rep.BuildPullRequest(ctx, "mesh:"+peerID, leaseToSyncInfo(localLease), cont.vaultCursor)
	if err != nil {
		return err
	}
	req.RequesterNode = c.nodeID
	req.AfterFactID = cont.afterFactID
	req.AfterEpisodeID = cont.afterEpisodeID
	req.AfterDeletionID = cont.afterDeletionID
	req.AfterTombstoneKind = cont.afterTombstoneKind
	req.AfterTombstoneID = cont.afterTombstoneID
	req.StateCursors = cont.stateCursors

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
	if err != nil || !ok || localLease.OwnerNode != c.nodeID {
		return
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
		_ = c.sendMemorySyncPull(ctx, env.From, memSyncContinuation{
			vaultCursor:        res.NextVaultCursor,
			afterFactID:        res.NextFactID,
			afterEpisodeID:     res.NextEpisodeID,
			afterDeletionID:    res.NextDeletionID,
			afterTombstoneKind: res.NextTombstoneKind,
			afterTombstoneID:   res.NextTombstoneID,
			stateCursors:       res.NextStateCursors,
		}, true)
	}
}

// ShouldSocialSyncPull reports whether enough offline time has elapsed since
// lastSeen to warrant one lightweight post-offline social catchup pull.
func (c *Core) ShouldSocialSyncPull(_ string, lastSeen time.Time, now time.Time) bool {
	if lastSeen.IsZero() {
		return false
	}
	return now.Sub(lastSeen) >= SocialSyncOfflineThreshold
}

// handleSocialSyncPull constructs a bounded, private-free list of high-importance
// user summaries without invoking the full memory Replicator.
func (c *Core) handleSocialSyncPull(ctx context.Context, _ string, req SocialSyncRequest) (SocialSyncResponse, error) {
	limit := req.Limit
	if limit <= 0 || limit > SocialSyncDefaultLimit {
		limit = SocialSyncDefaultLimit
	}
	resp := SocialSyncResponse{Kind: memSyncKindSocial}
	if c == nil || c.db == nil {
		return resp, nil
	}
	nowUnix := time.Now().Unix()
	fromName := c.nodeName()
	var outbound []memory.OutboundRow
	const pageSize = 100
	const maxPages = 10
	for page := 0; page < maxPages && len(resp.Notes) < limit; page++ {
		erows, qerr := c.db.QueryContext(ctx, `
			SELECT entry_id, content, importance, visibility, origin_class, source_peer_id, valid_to, updated_at
			FROM memory_entries
			WHERE subject = 'user' AND status = 'active' AND visibility = 'personal_circle'
			  AND importance >= 5 AND source_peer_id = '' AND origin_class != ?
			  AND (valid_to = 0 OR valid_to > ?) AND length(content) <= 4096
			  AND updated_at >= ?
			ORDER BY updated_at DESC, entry_id ASC
			LIMIT ? OFFSET ?`,
			string(memory.OriginUntrusted), nowUnix, req.SinceTS, pageSize, page*pageSize)
		if qerr != nil {
			return resp, qerr
		}
		scanned := 0
		for erows.Next() {
			scanned++
			var e memory.Entry
			var vis string
			if serr := erows.Scan(&e.EntryID, &e.Content, &e.Importance, &vis, &e.OriginClass, &e.SourcePeerID, &e.ValidTo, &e.UpdatedAt); serr != nil {
				_ = erows.Close()
				return resp, serr
			}
			e.Visibility = memory.Visibility(vis)
			if e.Visibility == memory.VisibilityPrivate || security.ClassifySensitivity(e.Content) != security.SensitivityS2 {
				continue
			}
			outbound = append(outbound, memory.OutboundRow{
				Kind:       "social_note",
				ID:         e.EntryID,
				Visibility: e.Visibility,
				Content:    e.Content,
			})
			resp.Notes = append(resp.Notes, SocialSyncNote{
				EventHash:  peerNoteHash(c.nodeID, e.Content),
				FromPeerID: c.nodeID,
				FromName:   fromName,
				Summary:    e.Content,
				Importance: e.Importance,
				TTL:        time.Now().Add(7 * 24 * time.Hour).Unix(),
				Visibility: e.Visibility,
			})
			if len(resp.Notes) >= limit {
				break
			}
		}
		if rerr := erows.Err(); rerr != nil {
			_ = erows.Close()
			return resp, rerr
		}
		_ = erows.Close()
		if scanned < pageSize {
			break
		}
	}
	if err := memory.AssertNoPrivate(outbound); err != nil {
		return SocialSyncResponse{Kind: memSyncKindSocial}, err
	}
	// Group catch-up is served only by the event's author and only to a node
	// named in that event's roster. Pre-filter membership in SQL so LIMIT does
	// not hide rows from groups the requester belongs to.
	quotedMember, _ := json.Marshal(req.RequesterNode)
	rows, err := c.db.QueryContext(ctx, `
		SELECT event_hash, group_id, kind, message_id, from_peer_id, from_name,
		       title, text, members_json, sent_at, received_at, visibility
		FROM peer_group_events
		WHERE from_peer_id = ? AND (received_at > ? OR (received_at = ? AND event_hash > ?))
		  AND instr(members_json, ?) > 0
		ORDER BY received_at ASC, event_hash ASC
		LIMIT ?`, c.nodeID, req.SinceTS, req.SinceTS, req.AfterEventHash, string(quotedMember), SocialGroupDefaultLimit)
	if err != nil {
		return SocialSyncResponse{Kind: memSyncKindSocial}, err
	}
	defer rows.Close()
	for rows.Next() {
		var event bus.PeerGroupEvent
		var members string
		var receivedAt int64
		if err := rows.Scan(&event.EventHash, &event.GroupID, &event.Kind, &event.MessageID,
			&event.FromPeerID, &event.FromName, &event.Title, &event.Text, &members,
			&event.SentAt, &receivedAt, &event.Visibility); err != nil {
			return SocialSyncResponse{Kind: memSyncKindSocial}, err
		}
		if receivedAt > resp.CursorReceivedAt || (receivedAt == resp.CursorReceivedAt && event.EventHash > resp.CursorEventHash) {
			resp.CursorReceivedAt = receivedAt
			resp.CursorEventHash = event.EventHash
		}
		if json.Unmarshal([]byte(members), &event.Members) != nil || !containsGroupMember(event.Members, req.RequesterNode) {
			continue
		}
		resp.GroupEvents = append(resp.GroupEvents, event)
	}
	if err := rows.Err(); err != nil {
		return SocialSyncResponse{Kind: memSyncKindSocial}, err
	}
	return resp, nil
}

// ApplySocialSyncResponse filters out any private notes and records surviving
// summaries into the social channel (never touching memory_events, memory_facts,
// or memory_episodes). Returns the accepted notes count.
func (c *Core) ApplySocialSyncResponse(ctx context.Context, peerID string, resp SocialSyncResponse) (int, error) {
	if resp.Kind != memSyncKindSocial || len(resp.Notes) > SocialSyncDefaultLimit || len(resp.GroupEvents) > SocialGroupDefaultLimit {
		return 0, fmt.Errorf("core/memsync: unexpected social sync kind %q", resp.Kind)
	}
	now := time.Now().Unix()
	accepted := 0
	for _, n := range resp.Notes {
		if memory.NormalizeVisibility(n.Visibility) == memory.VisibilityPrivate {
			continue
		}
		if n.TTL > 0 && n.TTL < now {
			continue
		}
		if err := memory.AssertNoPrivate([]memory.OutboundRow{{
			Kind: "social_note", ID: n.EventHash, Visibility: n.Visibility, Content: n.Summary,
		}}); err != nil {
			continue
		}
		if n.FromPeerID != peerID {
			continue
		}
		inserted, err := c.HandlePeerNote(ctx, bus.PeerNote{FromPeerID: peerID, FromName: n.FromName, Summary: n.Summary, Importance: n.Importance, Hops: 1, TTL: n.TTL, Visibility: string(n.Visibility)})
		if err != nil {
			return accepted, err
		}
		if inserted {
			accepted++
		}
	}
	for _, event := range resp.GroupEvents {
		if event.FromPeerID != peerID {
			continue
		}
		inserted, err := c.HandlePeerGroupEvent(ctx, event)
		if err != nil {
			return accepted, err
		}
		if inserted {
			accepted++
		}
	}
	// Advance the receiver watermark solely from the sender-returned
	// received_at cursor (plus event_hash tie-breaker) so receiver clock skew
	// or partial pages never skip unseen events.
	watermark := resp.CursorReceivedAt
	if watermark > 0 {
		c.memSync.mu.Lock()
		if c.memSync.socialCursorHash == nil {
			c.memSync.socialCursorHash = make(map[string]string)
		}
		c.memSync.socialCursorHash[peerID] = resp.CursorEventHash
		c.memSync.mu.Unlock()
		_, _ = c.db.ExecContext(ctx,
			`INSERT INTO social_seen(peer_id, seen_at) VALUES(?, ?)
			 ON CONFLICT(peer_id) DO UPDATE SET seen_at = MAX(social_seen.seen_at, excluded.seen_at)`,
			peerID, watermark)
	}
	return accepted, nil
}

func (c *Core) nodeName() string {
	if c != nil && c.db != nil {
		if p, err := c.GetNodeProfile(context.Background()); err == nil && p.DisplayName != "" {
			return p.DisplayName
		}
	}
	if c == nil {
		return "Panda"
	}
	if c.nodeID != "" {
		return c.nodeID
	}
	return "Panda"
}

// Keep the social clock independent from the directory (hello refreshes the
// directory before the first heartbeat) and from replication cursors.
func (c *Core) maybeSocialPull(ctx context.Context, peer string, now time.Time) {
	if c.db == nil || !c.memorySyncPeerAllowed(ctx, peer) {
		return
	}
	var last int64
	err := c.db.QueryRowContext(ctx, `SELECT seen_at FROM social_seen WHERE peer_id=?`, peer).Scan(&last)
	since := last
	if err != nil || last == 0 {
		// On first contact, pull a bounded 7-day window so newly joined group
		// members catch up instead of dropping all prior history.
		since = now.Add(-7 * 24 * time.Hour).Unix()
	} else if !c.ShouldSocialSyncPull(peer, time.Unix(last, 0), now) {
		return
	}
	// Rate-limit pull attempts without advancing social_seen prior to receipt.
	if !c.memSyncPullAllowed("social:"+peer, false) {
		return
	}
	c.memSync.mu.Lock()
	afterHash := c.memSync.socialCursorHash[peer]
	c.memSync.mu.Unlock()
	_ = c.sendSocial(peer, bus.MsgSocialPull, SocialSyncRequest{Kind: memSyncKindSocial, RequesterNode: c.nodeID, SinceTS: since, AfterEventHash: afterHash, Limit: SocialSyncDefaultLimit})
}

func (c *Core) sendSocial(peer, kind string, payload any) bool {
	id, err := newUUID()
	if err != nil {
		return false
	}
	env, err := bus.NewEnvelope(kind, c.nodeID, id, payload)
	if err != nil {
		return false
	}
	env.To = peer
	if conn := c.connFor(peer); conn != nil && conn.Encrypted() && c.receiptPeer(context.Background(), peer) {
		return conn.Send(env) == nil
	}
	return false
}

func (c *Core) handleSocialEnvelope(ctx context.Context, env bus.Envelope) {
	if c.db == nil || env.To != c.nodeID || !c.memorySyncPeerAllowed(ctx, env.From) {
		return
	}
	switch env.Type {
	case bus.MsgSocialPull:
		var req SocialSyncRequest
		if env.PayloadInto(&req) != nil || req.Kind != memSyncKindSocial || req.RequesterNode != env.From || req.SinceTS <= 0 || !c.memSyncAnswerAllowed("social:"+env.From, false) {
			return
		}
		if resp, err := c.handleSocialSyncPull(ctx, env.From, req); err == nil {
			c.sendSocial(env.From, bus.MsgSocialPush, resp)
		}
	case bus.MsgSocialPush:
		var resp SocialSyncResponse
		if env.PayloadInto(&resp) == nil {
			_, _ = c.ApplySocialSyncResponse(ctx, env.From, resp)
		}
	}
}
