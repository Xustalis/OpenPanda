// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"errors"
	"testing"
)

func TestPeerGroupEventValidationAndHashing(t *testing.T) {
	event := PeerGroupEvent{
		GroupID: "grp-1", Kind: PeerGroupKindMessage, MessageID: "msg-1",
		FromPeerID: "node-a", FromName: "阿白", Title: "备赛群", Text: "周六 07:40 出发",
		Members: []string{"node-b", "node-a", "node-a"}, Visibility: "shared",
	}
	if err := ValidatePeerGroupEvent(event, 1); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
	event.EventHash = ComputePeerGroupEventHash(event)
	duplicateText := event
	duplicateText.MessageID = "msg-2"
	if ComputePeerGroupEventHash(duplicateText) == event.EventHash {
		t.Fatal("two messages with different ids collapsed into one hash")
	}
	if len(event.EventHash) != 64 {
		t.Fatalf("unexpected hash %q", event.EventHash)
	}

	for name, mutate := range map[string]func(*PeerGroupEvent){
		"private":               func(e *PeerGroupEvent) { e.Visibility = "private" },
		"one member":            func(e *PeerGroupEvent) { e.Members = []string{"node-a"} },
		"empty message":         func(e *PeerGroupEvent) { e.Text = "" },
		"unknown kind":          func(e *PeerGroupEvent) { e.Kind = "relay" },
		"no sender":             func(e *PeerGroupEvent) { e.FromPeerID = "" },
		"sender outside roster": func(e *PeerGroupEvent) { e.FromPeerID = "node-z" },
	} {
		invalid := event
		mutate(&invalid)
		if err := ValidatePeerGroupEvent(invalid, 1); !errors.Is(err, ErrPeerGroupInvalid) && !errors.Is(err, ErrPeerGroupPrivate) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}
