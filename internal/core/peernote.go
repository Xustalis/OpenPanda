// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// ErrPeerNoteUnauthorized is returned when the authorization kernel rejects
// sending an outbound PeerNote.
var ErrPeerNoteUnauthorized = errors.New("core/peernote: outbound peer note denied by authorization kernel")

// PeerNoteTransport abstracts outbound delivery for tests and bus dispatch.
type PeerNoteTransport func(ctx context.Context, peerID string, note bus.PeerNote) error

// PeerNoteAuthorizer checks outbound PeerNote sends against the authorization kernel.
type PeerNoteAuthorizer func(ctx context.Context, note bus.PeerNote, peers []string) error

// peerNoteHash binds the canonical summary hash to the sending peer ID so
// distinct peers sending identical summary text never collide on event_hash.
func peerNoteHash(fromPeerID, summary string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(fromPeerID) + "\x00" + bus.ComputePeerNoteHash(summary)))
	return hex.EncodeToString(sum[:])
}

// SendPeerNote validates hops, visibility (private hard lock), authorization,
// and trust:mesh membership before sending a single-hop PeerNote.
func (c *Core) SendPeerNote(
	ctx context.Context,
	note bus.PeerNote,
	peers []string,
	auth PeerNoteAuthorizer,
	send PeerNoteTransport,
) (int, error) {
	now := time.Now().UTC().Unix()
	if err := bus.ValidatePeerNoteForSend(note, now); err != nil {
		return 0, err
	}
	if err := memory.AssertNoPrivate([]memory.OutboundRow{{
		Kind:       "peer_note",
		ID:         note.EventHash,
		Visibility: memory.Visibility(note.Visibility),
		Content:    note.Summary,
	}}); err != nil {
		return 0, err
	}
	if c == nil || c.db == nil || send == nil || auth == nil {
		return 0, ErrPeerNoteUnauthorized
	}
	if security.ClassifySensitivity(note.Summary) == security.SensitivityS0 ||
		security.ClassifySensitivity(note.FromName) == security.SensitivityS0 {
		return 0, security.ErrS0Blocked
	}
	note.FromPeerID = c.nodeID
	note.EventHash = peerNoteHash(note.FromPeerID, note.Summary)
	if note.FromName == "" && c != nil {
		if prof, err := c.GetNodeProfile(ctx); err == nil && prof.DisplayName != "" {
			note.FromName = prof.DisplayName
		}
	}

	var meshPeers []string
	for _, p := range peers {
		p = strings.TrimSpace(p)
		if p == "" || (c != nil && p == c.nodeID) {
			continue
		}
		if c != nil && c.db != nil && c.peerTrustOf(ctx, p) != trust.Mesh {
			continue
		}
		meshPeers = append(meshPeers, p)
	}
	if len(meshPeers) == 0 {
		return 0, nil
	}
	if err := auth(ctx, note, meshPeers); err != nil {
		return 0, ErrPeerNoteUnauthorized
	}

	// Mark hops = 1 on the wire so receivers never re-broadcast.
	note.Hops = bus.PeerNoteMaxHops
	sent := 0
	for _, p := range meshPeers {
		if err := send(ctx, p, note); err != nil {
			return sent, err
		}
		sent++
	}
	return sent, nil
}

// HandlePeerNote persists an inbound PeerNote idempotently by event_hash,
// dropping expired or private notes and never re-broadcasting (hops=1).
func (c *Core) HandlePeerNote(ctx context.Context, note bus.PeerNote) (bool, error) {
	now := time.Now().UTC().Unix()
	if strings.EqualFold(strings.TrimSpace(note.Visibility), "private") {
		return false, bus.ErrPeerNotePrivate
	}
	if note.TTL > 0 && now >= note.TTL {
		return false, nil // drop expired silently
	}
	if note.Hops != bus.PeerNoteMaxHops || strings.TrimSpace(note.FromPeerID) == "" {
		return false, ErrPeerNoteUnauthorized
	}
	check := note
	check.Hops = 0
	if err := bus.ValidatePeerNoteForSend(check, now); err != nil {
		return false, err
	}
	if security.ClassifySensitivity(note.Summary) == security.SensitivityS0 ||
		security.ClassifySensitivity(note.FromName) == security.SensitivityS0 {
		return false, security.ErrS0Blocked
	}
	note.EventHash = peerNoteHash(note.FromPeerID, note.Summary)
	if c == nil || c.db == nil {
		return false, errors.New("core/peernote: nil db")
	}
	res, err := c.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO peer_notes(note_id, event_hash, from_peer_id, from_name, summary, importance, hops, ttl, received_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"pn-"+note.EventHash, note.EventHash, note.FromPeerID, note.FromName, note.Summary, note.Importance, bus.PeerNoteMaxHops, note.TTL, now,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// handlePeerNoteEnvelope decodes an inbound bus.MsgPeerNote frame from a
// trust:mesh peer and passes it to HandlePeerNote.
func (c *Core) handlePeerNoteEnvelope(ctx context.Context, env bus.Envelope) {
	if c == nil || !c.memorySyncPeerAllowed(ctx, env.From) {
		return
	}
	var note bus.PeerNote
	if err := json.Unmarshal(env.Payload, &note); err != nil {
		return
	}
	if note.FromPeerID != "" && note.FromPeerID != env.From {
		return
	}
	note.FromPeerID = env.From
	_, _ = c.HandlePeerNote(ctx, note)
}

// BroadcastPeerNote sends a validated single-hop PeerNote to one target mesh
// peer (when targetPeerID is non-empty) or all known trust:mesh peers.
// All visibility (private hard lock), hops=1, and trust:mesh invariants are
// enforced via SendPeerNote.
func (c *Core) BroadcastPeerNote(ctx context.Context, note bus.PeerNote, targetPeerID string) (int, error) {
	if c == nil {
		return 0, errors.New("core/peernote: nil core")
	}
	var peers []string
	if tid := strings.TrimSpace(targetPeerID); tid != "" {
		peers = []string{tid}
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
	return c.SendPeerNote(ctx, note, peers, func(_ context.Context, n bus.PeerNote, peers []string) error {
		for _, peer := range peers {
			if err := proactive.CheckConfirmedPeerNote(peer, n.Summary); err != nil {
				return err
			}
		}
		return nil
	}, func(_ context.Context, peerID string, n bus.PeerNote) error {
		msgID, err := newUUID()
		if err != nil {
			return err
		}
		env, err := bus.NewEnvelope(bus.MsgPeerNote, c.nodeID, msgID, n)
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
