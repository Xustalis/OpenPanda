// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

// A daily digest summarizes partner-shared content, so it must obey the same
// multi-device arbitration as a calendar bundle: a node that does not own the
// content stays silent while the owning device is still reachable.
func TestDigestStaysSilentWhileForeignOwnerIsOnline(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, loc)

	if _, err := NewCalendarStore(db).Upsert(ctx, CalendarEvent{
		Title:       "出发去比赛",
		StartAt:     now.Add(2 * time.Hour),
		EndAt:       now.Add(3 * time.Hour),
		BundleID:    "bnd-owner-online",
		OwnerPeerID: "node-owner",
	}); err != nil {
		t.Fatalf("upsert event: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO employee_cache(id, name, status, last_seen) VALUES('node-owner','阿墨','online',?)`,
		now.Unix()); err != nil {
		t.Fatalf("seed employee_cache: %v", err)
	}

	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		NodeID:            "node-backup",
		Sessions:          sessions.NewStore(t.TempDir()),
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }

	if spoken, err := runner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("a node that does not own the content must stay silent in the briefing window: spoken=%v err=%v", spoken, err)
	}
}

// A device that already holds another device's delivery claim for today must
// not add a second proactive contact of its own.
func TestDigestStaysSilentAfterPeerDeliveredToday(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, loc)
	store := sessions.NewStore(t.TempDir())

	if _, err := db.ExecContext(ctx,
		`INSERT INTO proactive_cards(card_id, kind, title, summary, status, created_at, updated_at, expires_at)
		 VALUES('c-digest','draft','周报初稿','已整理本周提交','pending',?,?,?)`,
		now.Unix(), now.Unix(), now.Add(24*time.Hour).Unix()); err != nil {
		t.Fatalf("seed card: %v", err)
	}
	sess, err := store.EnsurePrimaryPartner("Panda")
	if err != nil {
		t.Fatalf("partner session: %v", err)
	}
	if _, err := store.AppendProactiveTurn(sess.ID, sessions.Turn{
		Role:           "assistant",
		Text:           "already announced",
		IdempotencyKey: "proactive:card:c-digest",
		TS:             now.Add(-24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatalf("mark card announced: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO delivery_ledger(bundle_id, owner_peer_id, delivered_at, delivered_by, receipt_at)
		 VALUES('proactive:cal:peer-today','node-peer',?,'node-peer',0)`,
		now.Add(-time.Hour).Unix()); err != nil {
		t.Fatalf("seed peer claim: %v", err)
	}

	runner := NewInnerMindRunner(db, InnerMindRunnerConfig{
		NodeID:            "node-local",
		Sessions:          store,
		DisableQuietHours: true,
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	runner.now = func() time.Time { return now }

	if spoken, err := runner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("a device that already saw a peer delivery today must stay silent: spoken=%v err=%v", spoken, err)
	}
}
