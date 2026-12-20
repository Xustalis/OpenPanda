// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

const (
	// MsgPeerNote carries a single-hop social note between same-owner mesh peers.
	MsgPeerNote   = "peer_note"
	MsgSocialPull = "social_pull"
	MsgSocialPush = "social_push"
	// PeerNoteMaxHops prevents echo chambers and broadcast storms: a received
	// PeerNote (hops == 1) is never re-broadcast.
	PeerNoteMaxHops = 1
)

var (
	ErrPeerNoteMaxHops = errors.New("bus/peernote: max_hops exceeded; re-broadcast refused")
	ErrPeerNoteExpired = errors.New("bus/peernote: note TTL expired")
	ErrPeerNotePrivate = errors.New("bus/peernote: private memory cannot be sent as a peer note")
)

// PeerNote is one single-hop social notification shared across same-owner mesh
// peers over the existing per-session AEAD bus.
type PeerNote struct {
	EventHash  string `json:"event_hash"`
	FromPeerID string `json:"from_peer_id"`
	FromName   string `json:"from_name"`
	Summary    string `json:"summary"`
	Importance int    `json:"importance"`
	Hops       int    `json:"hops"`
	TTL        int64  `json:"ttl"`
	Visibility string `json:"visibility,omitempty"`
}

// ComputePeerNoteHash returns a canonical SHA-256 hex hash of normalized
// summary text for idempotent delivery deduplication.
func ComputePeerNoteHash(summary string) string {
	norm := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(summary))), " ")
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// ValidatePeerNoteForSend enforces single-hop, TTL, and private-visibility rules
// before a PeerNote is placed on the wire.
func ValidatePeerNoteForSend(n PeerNote, nowUnix int64) error {
	if strings.EqualFold(strings.TrimSpace(n.Visibility), "private") {
		return ErrPeerNotePrivate
	}
	if n.Hops != 0 {
		return ErrPeerNoteMaxHops
	}
	if n.TTL > 0 && nowUnix >= n.TTL {
		return ErrPeerNoteExpired
	}
	if len(n.Summary) > 4096 || len(n.FromName) > 256 || n.TTL < 0 || (n.Visibility != "" && n.Visibility != "shared" && n.Visibility != "personal_circle") {
		return errors.New("bus/peernote: invalid fields")
	}
	if strings.TrimSpace(n.Summary) == "" {
		return errors.New("bus/peernote: summary must not be empty")
	}
	return nil
}
