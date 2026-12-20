// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

// ErrPeerGroupUnauthorized is returned when the authorization kernel rejects
// an outbound group event.
var ErrPeerGroupUnauthorized = errors.New("core/peergroup: outbound group event denied by authorization kernel")

// PeerGroupTransport abstracts direct outbound delivery for tests and bus dispatch.
type PeerGroupTransport func(ctx context.Context, peerID string, event bus.PeerGroupEvent) error

// PeerGroupAuthorizer checks one fan-out against the authorization kernel.
type PeerGroupAuthorizer func(ctx context.Context, event bus.PeerGroupEvent, peers []string) error

// SendPeerGroupEvent validates one group event, restricts the fan-out to its
// roster and trust:mesh peers, and sends it directly to every reachable member.
// Events are never relayed: a receiver persists the event but does not forward it.
func (c *Core) SendPeerGroupEvent(
	ctx context.Context,
	event bus.PeerGroupEvent,
	peers []string,
	auth PeerGroupAuthorizer,
	send PeerGroupTransport,
) (int, error) {
	if c == nil || c.db == nil || send == nil || auth == nil {
		return 0, ErrPeerGroupUnauthorized
	}
	now := time.Now().UTC().Unix()
	event.FromPeerID = c.nodeID
	if event.FromName == "" {
		event.FromName = c.nodeName()
	}
	if event.SentAt <= 0 {
		event.SentAt = now
	}
	if strings.TrimSpace(event.Visibility) == "" {
		event.Visibility = "shared"
	}
	event.Members = normalizedGroupMembers(event.Members)
	event.EventHash = bus.ComputePeerGroupEventHash(event)
	if err := bus.ValidatePeerGroupEvent(event, now); err != nil {
		return 0, err
	}
	if err := memory.AssertNoPrivate([]memory.OutboundRow{{
		Kind: "peer_group", ID: event.EventHash, Visibility: memory.VisibilityShared, Content: event.Title + "\n" + event.Text,
	}}); err != nil {
		return 0, err
	}

	memberSet := map[string]bool{}
	for _, member := range event.Members {
		memberSet[member] = true
	}
	meshPeers := make([]string, 0, len(peers))
	seen := map[string]bool{}
	for _, peer := range peers {
		peer = strings.TrimSpace(peer)
		if peer == "" || peer == c.nodeID || seen[peer] || !memberSet[peer] {
			continue
		}
		if c.peerTrustOf(ctx, peer) != trust.Mesh {
			continue
		}
		seen[peer] = true
		meshPeers = append(meshPeers, peer)
	}
	if len(meshPeers) == 0 {
		return 0, nil
	}
	if err := auth(ctx, event, meshPeers); err != nil {
		return 0, ErrPeerGroupUnauthorized
	}

	sent := 0
	var firstErr error
	for _, peer := range meshPeers {
		if err := send(ctx, peer, event); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sent++
	}
	return sent, firstErr
}

// HandlePeerGroupEvent persists one inbound or locally-authored event
// idempotently. A node outside the roster rejects the event, so membership is
// enforced by the event itself rather than by a sender-controlled session id.
func (c *Core) HandlePeerGroupEvent(ctx context.Context, event bus.PeerGroupEvent) (bool, error) {
	if c == nil || c.db == nil {
		return false, errors.New("core/peergroup: nil db")
	}
	now := time.Now().UTC().Unix()
	event.Members = normalizedGroupMembers(event.Members)
	event.EventHash = bus.ComputePeerGroupEventHash(event)
	if err := bus.ValidatePeerGroupEvent(event, now); err != nil {
		return false, err
	}
	if !containsGroupMember(event.Members, c.nodeID) {
		return false, bus.ErrPeerGroupInvalid
	}
	if security.ClassifySensitivity(event.Title) == security.SensitivityS0 ||
		security.ClassifySensitivity(event.Text) == security.SensitivityS0 ||
		security.ClassifySensitivity(event.FromName) == security.SensitivityS0 {
		return false, security.ErrS0Blocked
	}
	members, err := json.Marshal(event.Members)
	if err != nil {
		return false, err
	}
	res, err := c.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO peer_group_events(
			event_hash, group_id, kind, message_id, from_peer_id, from_name,
			title, text, members_json, sent_at, received_at, visibility
		) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.EventHash, event.GroupID, event.Kind, event.MessageID, event.FromPeerID, event.FromName,
		event.Title, event.Text, string(members), event.SentAt, now, event.Visibility,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (c *Core) handlePeerGroupEnvelope(ctx context.Context, env bus.Envelope) {
	if c == nil || !c.memorySyncPeerAllowed(ctx, env.From) {
		return
	}
	var event bus.PeerGroupEvent
	if err := json.Unmarshal(env.Payload, &event); err != nil {
		return
	}
	if event.FromPeerID != "" && event.FromPeerID != env.From {
		return
	}
	event.FromPeerID = env.From
	_, _ = c.HandlePeerGroupEvent(ctx, event)
}

// BroadcastPeerGroupEvent sends one event to a single target or every known
// mesh peer. SendPeerGroupEvent still intersects the target list with the
// event's own roster and trust:mesh membership.
func (c *Core) BroadcastPeerGroupEvent(ctx context.Context, event bus.PeerGroupEvent, targetPeerID string) (int, error) {
	if c == nil {
		return 0, errors.New("core/peergroup: nil core")
	}
	var peers []string
	if target := strings.TrimSpace(targetPeerID); target != "" {
		peers = []string{target}
	} else if c.db != nil {
		rows, err := c.db.QueryContext(ctx, `SELECT id FROM employee_cache WHERE id != ?`, c.nodeID)
		if err == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil && strings.TrimSpace(id) != "" {
					peers = append(peers, strings.TrimSpace(id))
				}
			}
			_ = rows.Close()
		}
	}
	return c.SendPeerGroupEvent(ctx, event, peers, func(_ context.Context, event bus.PeerGroupEvent, peers []string) error {
		for _, peer := range peers {
			if err := proactive.CheckConfirmedPeerGroup(peer, event.Title+"\n"+event.Text); err != nil {
				return err
			}
		}
		return nil
	}, func(_ context.Context, peerID string, event bus.PeerGroupEvent) error {
		msgID, err := newUUID()
		if err != nil {
			return err
		}
		env, err := bus.NewEnvelope(bus.MsgPeerGroup, c.nodeID, msgID, event)
		if err != nil {
			return err
		}
		env.To = peerID
		conn := c.connFor(peerID)
		if conn == nil || !conn.Encrypted() || !c.receiptPeer(ctx, peerID) {
			return proactive.ErrPeerUnavailable
		}
		return conn.Send(env)
	})
}

func normalizedGroupMembers(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, member := range in {
		member = strings.TrimSpace(member)
		if member == "" || seen[member] {
			continue
		}
		seen[member] = true
		out = append(out, member)
	}
	return out
}

func containsGroupMember(members []string, want string) bool {
	for _, member := range members {
		if member == want {
			return true
		}
	}
	return false
}
