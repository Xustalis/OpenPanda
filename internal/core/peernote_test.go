// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

func TestPeerNoteSingleHopIdempotentTTLPrivateTrustAuth(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db, nodeID: "node-a"}

	// Seed peer-mesh (mesh) and peer-open (open) in employee_cache.
	_, err := db.ExecContext(ctx,
		`INSERT INTO employee_cache(id, name, trust, last_seen)
		 VALUES('peer-mesh', '阿墨', ?, ?), ('peer-open', 'Guest', ?, ?)`,
		string(trust.Mesh), time.Now().Unix(), string(trust.Open), time.Now().Unix())
	if err != nil {
		t.Fatalf("seed employee_cache: %v", err)
	}

	// 1. max_hops = 1 blocks re-broadcast.
	if _, err := c.SendPeerNote(ctx, bus.PeerNote{Summary: "re-broadcast", Hops: 1}, []string{"peer-mesh"}, nil, nil); !errors.Is(err, bus.ErrPeerNoteMaxHops) {
		t.Fatalf("want ErrPeerNoteMaxHops, got %v", err)
	}

	// 2. private note never sent.
	if _, err := c.SendPeerNote(ctx, bus.PeerNote{Summary: "secret", Visibility: "private"}, []string{"peer-mesh"}, nil, nil); !errors.Is(err, bus.ErrPeerNotePrivate) {
		t.Fatalf("want ErrPeerNotePrivate, got %v", err)
	}

	// 3. authorization denial stops send.
	deniedAuth := func(_ context.Context, _ bus.PeerNote, _ []string) error { return errors.New("denied") }
	if _, err := c.SendPeerNote(ctx, bus.PeerNote{Summary: "match Saturday"}, []string{"peer-mesh"}, deniedAuth, nil); !errors.Is(err, ErrPeerNoteUnauthorized) {
		t.Fatalf("want ErrPeerNoteUnauthorized, got %v", err)
	}

	// 4. only trust:mesh peer receives note, carrying from_name and hops=1.
	var delivered []string
	var deliveredNote bus.PeerNote
	sent, err := c.SendPeerNote(ctx, bus.PeerNote{
		FromName: "阿白",
		Summary:  "周六有比赛",
		TTL:      time.Now().Add(time.Hour).Unix(),
	}, []string{"peer-mesh", "peer-open"}, func(context.Context, bus.PeerNote, []string) error { return nil }, func(_ context.Context, peerID string, note bus.PeerNote) error {
		delivered = append(delivered, peerID)
		deliveredNote = note
		return nil
	})
	if err != nil || sent != 1 || len(delivered) != 1 || delivered[0] != "peer-mesh" {
		t.Fatalf("only mesh peer should receive note: sent=%d delivered=%v err=%v", sent, delivered, err)
	}
	if deliveredNote.Hops != bus.PeerNoteMaxHops || deliveredNote.FromName != "阿白" {
		t.Fatalf("unexpected delivered note: %+v", deliveredNote)
	}

	// 5. Idempotent receive by event_hash + expired TTL drop.
	inserted1, err := c.HandlePeerNote(ctx, deliveredNote)
	if err != nil || !inserted1 {
		t.Fatalf("first HandlePeerNote: inserted=%v err=%v", inserted1, err)
	}
	inserted2, err := c.HandlePeerNote(ctx, deliveredNote)
	if err != nil || inserted2 {
		t.Fatalf("duplicate HandlePeerNote should be idempotent: inserted=%v err=%v", inserted2, err)
	}
	expired := deliveredNote
	expired.EventHash = "expired-hash"
	expired.TTL = time.Now().Add(-time.Minute).Unix()
	if ok, err := c.HandlePeerNote(ctx, expired); err != nil || ok {
		t.Fatalf("expired PeerNote must be dropped: ok=%v err=%v", ok, err)
	}

	var count int
	_ = db.QueryRow(`SELECT COUNT(*) FROM peer_notes`).Scan(&count)
	if count != 1 {
		t.Fatalf("want 1 row in peer_notes, got %d", count)
	}
}
