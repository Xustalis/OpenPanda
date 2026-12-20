// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

const (
	// MsgPeerGroup carries one direct, single-hop group event over the same
	// per-peer AEAD connection used by PeerNote. A receiver never relays it.
	MsgPeerGroup = "peer_group"

	PeerGroupKindCreate  = "create"
	PeerGroupKindMessage = "message"

	PeerGroupMaxMembers = 32
	PeerGroupMaxText    = 4096
)

var (
	ErrPeerGroupInvalid = errors.New("bus/peergroup: invalid group event")
	ErrPeerGroupPrivate = errors.New("bus/peergroup: private content cannot enter a group")
)

// PeerGroupEvent is one persistent multi-Panda group event. Every event carries
// the complete member set so a member that receives a message before a create
// frame can still materialize the group, and so a node outside the roster can
// reject the event without trusting the sender's routing metadata.
type PeerGroupEvent struct {
	EventHash  string   `json:"event_hash"`
	GroupID    string   `json:"group_id"`
	Kind       string   `json:"kind"`
	MessageID  string   `json:"message_id"`
	FromPeerID string   `json:"from_peer_id"`
	FromName   string   `json:"from_name"`
	Title      string   `json:"title"`
	Text       string   `json:"text"`
	Members    []string `json:"members"`
	SentAt     int64    `json:"sent_at"`
	TTL        int64    `json:"ttl"`
	Visibility string   `json:"visibility"`
}

func normalizedPeerGroupMembers(in []string) []string {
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
	sort.Strings(out)
	return out
}

// ComputePeerGroupEventHash returns the idempotency hash for one event. The
// message id is part of the canonical input, so two identical sentences in the
// same group remain two messages instead of collapsing into one.
func ComputePeerGroupEventHash(event PeerGroupEvent) string {
	canonical := struct {
		GroupID    string   `json:"group_id"`
		Kind       string   `json:"kind"`
		MessageID  string   `json:"message_id"`
		FromPeerID string   `json:"from_peer_id"`
		Title      string   `json:"title"`
		Text       string   `json:"text"`
		Members    []string `json:"members"`
	}{
		GroupID:    strings.TrimSpace(event.GroupID),
		Kind:       strings.TrimSpace(event.Kind),
		MessageID:  strings.TrimSpace(event.MessageID),
		FromPeerID: strings.TrimSpace(event.FromPeerID),
		Title:      strings.TrimSpace(event.Title),
		Text:       strings.TrimSpace(event.Text),
		Members:    normalizedPeerGroupMembers(event.Members),
	}
	payload, _ := json.Marshal(canonical)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// ValidatePeerGroupEvent enforces the group roster, content and visibility
// bounds shared by send and receive. Callers set FromPeerID before validation.
func ValidatePeerGroupEvent(event PeerGroupEvent, nowUnix int64) error {
	if strings.EqualFold(strings.TrimSpace(event.Visibility), "private") {
		return ErrPeerGroupPrivate
	}
	if strings.TrimSpace(event.Visibility) != "shared" {
		return ErrPeerGroupInvalid
	}
	if event.TTL > 0 && nowUnix >= event.TTL {
		return ErrPeerGroupInvalid
	}
	if strings.TrimSpace(event.GroupID) == "" || len(event.GroupID) > 128 ||
		strings.TrimSpace(event.MessageID) == "" || len(event.MessageID) > 128 ||
		strings.TrimSpace(event.FromPeerID) == "" || len(event.FromPeerID) > 256 ||
		len(event.FromName) > 256 || len(event.Title) > 128 || len(event.Text) > PeerGroupMaxText ||
		event.TTL < 0 {
		return ErrPeerGroupInvalid
	}
	members := normalizedPeerGroupMembers(event.Members)
	if len(members) < 2 || len(members) > PeerGroupMaxMembers {
		return ErrPeerGroupInvalid
	}
	for _, member := range members {
		if len(member) > 256 {
			return ErrPeerGroupInvalid
		}
	}
	if !containsPeerGroupMember(members, strings.TrimSpace(event.FromPeerID)) {
		return ErrPeerGroupInvalid
	}
	switch strings.TrimSpace(event.Kind) {
	case PeerGroupKindCreate:
		if strings.TrimSpace(event.Title) == "" {
			return ErrPeerGroupInvalid
		}
	case PeerGroupKindMessage:
		if strings.TrimSpace(event.Text) == "" {
			return ErrPeerGroupInvalid
		}
	default:
		return ErrPeerGroupInvalid
	}
	return nil
}

func containsPeerGroupMember(members []string, want string) bool {
	for _, member := range members {
		if member == want {
			return true
		}
	}
	return false
}
