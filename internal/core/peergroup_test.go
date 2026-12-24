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

func TestPeerGroupDirectRosterTrustAuthAndIdempotency(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	sender := &Core{db: db, nodeID: "node-a"}
	_, err := db.ExecContext(ctx,
		`INSERT INTO employee_cache(id, name, trust, last_seen)
		 VALUES('node-b', '阿林', ?, ?), ('node-open', 'Guest', ?, ?), ('node-z', ' outsider', ?, ?)`,
		string(trust.Mesh), time.Now().Unix(), string(trust.Open), time.Now().Unix(), string(trust.Mesh), time.Now().Unix())
	if err != nil {
		t.Fatalf("seed peers: %v", err)
	}
	event := bus.PeerGroupEvent{
		GroupID: "grp-race", Kind: bus.PeerGroupKindMessage, MessageID: "msg-1",
		FromName: "阿白", Title: "备赛群", Text: "周六 07:40 出发", Visibility: "shared",
		Members: []string{"node-a", "node-b", "node-open"},
	}

	if _, err := sender.SendPeerGroupEvent(ctx, event, []string{"node-b"}, func(context.Context, bus.PeerGroupEvent, []string) error { return errors.New("denied") }, func(context.Context, string, bus.PeerGroupEvent) error { return nil }); !errors.Is(err, ErrPeerGroupUnauthorized) {
		t.Fatalf("authorization denial = %v", err)
	}

	var delivered []string
	var wire bus.PeerGroupEvent
	sent, err := sender.SendPeerGroupEvent(ctx, event, []string{"node-b", "node-open", "node-z"}, func(context.Context, bus.PeerGroupEvent, []string) error { return nil }, func(_ context.Context, peerID string, got bus.PeerGroupEvent) error {
		delivered = append(delivered, peerID)
		wire = got
		return nil
	})
	if err != nil || sent != 1 || len(delivered) != 1 || delivered[0] != "node-b" {
		t.Fatalf("fan-out sent=%d delivered=%v err=%v", sent, delivered, err)
	}
	if wire.FromPeerID != "node-a" || wire.EventHash == "" || wire.SentAt <= 0 {
		t.Fatalf("wire event missing identity: %+v", wire)
	}

	receiver := &Core{db: db, nodeID: "node-b"}
	inserted, err := receiver.HandlePeerGroupEvent(ctx, wire)
	if err != nil || !inserted {
		t.Fatalf("first receive inserted=%v err=%v", inserted, err)
	}
	inserted, err = receiver.HandlePeerGroupEvent(ctx, wire)
	if err != nil || inserted {
		t.Fatalf("duplicate receive inserted=%v err=%v", inserted, err)
	}
	outsider := &Core{db: db, nodeID: "node-z"}
	if _, err := outsider.HandlePeerGroupEvent(ctx, wire); !errors.Is(err, bus.ErrPeerGroupInvalid) {
		t.Fatalf("outsider receive = %v", err)
	}
	private := wire
	private.Visibility = "private"
	if _, err := receiver.HandlePeerGroupEvent(ctx, private); !errors.Is(err, bus.ErrPeerGroupPrivate) {
		t.Fatalf("private group event = %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM peer_group_events`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("stored events=%d err=%v", count, err)
	}
}

func TestPeerGroupOfflineCatchUpIsAuthorDirectAndRosterBound(t *testing.T) {
	authorDB, receiverDB := testdb.Open(t), testdb.Open(t)
	ctx := context.Background()
	author := &Core{db: authorDB, nodeID: "node-a"}
	receiver := &Core{db: receiverDB, nodeID: "node-b"}

	for _, event := range []bus.PeerGroupEvent{
		{GroupID: "grp-race", Kind: bus.PeerGroupKindCreate, MessageID: "create", FromPeerID: "node-a", Title: "备赛群", Members: []string{"node-a", "node-b"}, SentAt: 10, Visibility: "shared"},
		{GroupID: "grp-race", Kind: bus.PeerGroupKindMessage, MessageID: "msg-1", FromPeerID: "node-a", Title: "备赛群", Text: "周六 07:40 出发", Members: []string{"node-a", "node-b"}, SentAt: 11, Visibility: "shared"},
		{GroupID: "grp-other", Kind: bus.PeerGroupKindMessage, MessageID: "msg-2", FromPeerID: "node-a", Title: "其他群", Text: "不应外传", Members: []string{"node-a", "node-z"}, SentAt: 12, Visibility: "shared"},
	} {
		if inserted, err := author.HandlePeerGroupEvent(ctx, event); err != nil || !inserted {
			t.Fatalf("author event %+v inserted=%v err=%v", event, inserted, err)
		}
	}
	resp, err := author.handleSocialSyncPull(ctx, "node-b", SocialSyncRequest{Kind: memSyncKindSocial, RequesterNode: "node-b", SinceTS: 1, Limit: SocialSyncDefaultLimit})
	if err != nil || len(resp.GroupEvents) != 2 {
		t.Fatalf("catch-up response %+v err=%v", resp, err)
	}
	accepted, err := receiver.ApplySocialSyncResponse(ctx, "node-a", resp)
	if err != nil || accepted != 2 {
		t.Fatalf("accepted=%d err=%v", accepted, err)
	}
	var count int
	if err := receiverDB.QueryRow(`SELECT COUNT(*) FROM peer_group_events`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("receiver events=%d err=%v", count, err)
	}
}
