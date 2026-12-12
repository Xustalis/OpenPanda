// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestSocialPullDoesNotTouchMemoryTables(t *testing.T) {
	db := testdb.Open(t)
	c := &Core{db: db, nodeID: "node-a"}
	ctx := context.Background()

	var evBefore, factBefore, epBefore int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_events`).Scan(&evBefore)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_facts`).Scan(&factBefore)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_episodes`).Scan(&epBefore)

	accepted, err := c.ApplySocialSyncResponse(ctx, "peer-b", SocialSyncResponse{
		Kind: memSyncKindSocial,
		Notes: []SocialSyncNote{
			{EventHash: "h1", FromPeerID: "peer-b", FromName: "阿墨", Summary: "周六有比赛", Importance: 8, Visibility: memory.VisibilityPersonalCircle},
		},
	})
	if err != nil {
		t.Fatalf("ApplySocialSyncResponse: %v", err)
	}
	if accepted != 1 {
		t.Fatalf("want 1 accepted social note, got %d", accepted)
	}

	var evAfter, factAfter, epAfter int
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_events`).Scan(&evAfter)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_facts`).Scan(&factAfter)
	_ = db.QueryRow(`SELECT COUNT(*) FROM memory_episodes`).Scan(&epAfter)
	if evAfter != evBefore || factAfter != factBefore || epAfter != epBefore {
		t.Fatalf("social sync must never touch memory tables: events %d->%d facts %d->%d episodes %d->%d",
			evBefore, evAfter, factBefore, factAfter, epBefore, epAfter)
	}
}

func TestSocialPullExcludesPrivate(t *testing.T) {
	db := testdb.Open(t)
	c := &Core{db: db, nodeID: "node-a"}
	ctx := context.Background()

	accepted, err := c.ApplySocialSyncResponse(ctx, "peer-b", SocialSyncResponse{
		Kind: memSyncKindSocial,
		Notes: []SocialSyncNote{
			{EventHash: "h-priv", FromPeerID: "peer-b", FromName: "阿墨", Summary: "secret", Visibility: memory.VisibilityPrivate},
			{EventHash: "h-pub", FromPeerID: "peer-b", FromName: "阿墨", Summary: "normal update", Visibility: memory.VisibilityPersonalCircle},
		},
	})
	if err != nil {
		t.Fatalf("ApplySocialSyncResponse: %v", err)
	}
	if accepted != 1 {
		t.Fatalf("private note must be dropped, want 1 accepted, got %d", accepted)
	}
}

func TestSocialPullRateLimitedByOfflineWindow(t *testing.T) {
	c := &Core{nodeID: "node-a"}
	now := time.Now()
	if c.ShouldSocialSyncPull("peer-b", now.Add(-15*time.Second), now) {
		t.Fatalf("15s heartbeat window must NOT trigger social sync pull")
	}
	if !c.ShouldSocialSyncPull("peer-b", now.Add(-6*time.Hour), now) {
		t.Fatalf("6h offline window MUST trigger social sync pull")
	}
}

func TestSocialPullLimitTen(t *testing.T) {
	db := testdb.Open(t)
	c := &Core{db: db, nodeID: "node-a"}
	st := memory.NewLongTermStore(db)
	ctx := context.Background()

	for i := 0; i < 25; i++ {
		_, err := st.UpsertEntry(ctx, memory.Entry{
			Subject:    "user",
			Category:   "personal",
			AttrKey:    fmt.Sprintf("item-%d", i),
			Content:    fmt.Sprintf("summary %d", i),
			Importance: 5,
			Visibility: memory.VisibilityPersonalCircle,
		})
		if err != nil {
			t.Fatalf("seed entry %d: %v", i, err)
		}
	}

	resp, err := c.handleSocialSyncPull(ctx, "peer-b", SocialSyncRequest{
		Kind:          memSyncKindSocial,
		RequesterNode: "peer-b",
		Limit:         50,
	})
	if err != nil {
		t.Fatalf("handleSocialSyncPull: %v", err)
	}
	if len(resp.Notes) != SocialSyncDefaultLimit {
		t.Fatalf("want capped limit %d, got %d", SocialSyncDefaultLimit, len(resp.Notes))
	}
}
