// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
	"github.com/Xustalis/OpenPanda/internal/trust"
)

func seedPeer(t *testing.T, c *Core, id string, level trust.Level, status string, lastSeen time.Time) {
	t.Helper()
	if _, err := c.db.ExecContext(context.Background(),
		`INSERT INTO employee_cache(id, name, trust, status, last_seen) VALUES(?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET trust=excluded.trust, status=excluded.status, last_seen=excluded.last_seen`,
		id, id, string(level), status, lastSeen.Unix()); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

func partnerNode(t *testing.T, id string) *Core {
	t.Helper()
	return &Core{db: testdb.Open(t), nodeID: id}
}

func newRunner(t *testing.T, c *Core, node string, pushed *[]string) (*proactive.InnerMindRunner, *sessions.Store) {
	t.Helper()
	store := sessions.NewStore(t.TempDir())
	cfg := proactive.InnerMindRunnerConfig{
		NodeID: node, Sessions: store, DisableQuietHours: true,
	}
	if pushed != nil {
		cfg.Push = func(_ context.Context, key string) error { *pushed = append(*pushed, key); return nil }
	}
	return proactive.NewInnerMindRunner(c.db, cfg).WithTempoGate(proactive.NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight})), store
}

func authorEvent(t *testing.T, c *Core, owner string) proactive.CalendarEvent {
	t.Helper()
	now := time.Now().UTC()
	saved, _, err := proactive.NewCalendarStore(c.db).WithOrigin(c.nodeID).SaveSchedule(context.Background(),
		[]proactive.CalendarEvent{{Title: "出发去比赛", StartAt: now.Add(2 * time.Hour), EndAt: now.Add(3 * time.Hour)}},
		"bnd-shared", owner)
	if err != nil || len(saved) != 1 {
		t.Fatalf("author event: %v %v", saved, err)
	}
	return saved[0]
}

func shareTo(t *testing.T, from, to *Core) {
	t.Helper()
	rows, complete := from.partnerCalendar(context.Background())
	if !complete {
		t.Fatalf("statement must be complete for this fixture")
	}
	if err := to.mergePartnerCalendar(context.Background(), from.nodeID, rows, complete); err != nil {
		t.Fatalf("merge statement: %v", err)
	}
}

func TestOwnerOfflineBackupDeliversOnceAcrossDatabases(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	owner, backup := partnerNode(t, "node-a"), partnerNode(t, "node-b")
	for _, c := range []*Core{owner, backup} {
		seedPeer(t, c, "node-a", trust.Mesh, "online", now)
		seedPeer(t, c, "node-b", trust.Mesh, "online", now)
	}
	authorEvent(t, owner, "node-a")
	shareTo(t, owner, backup)

	// The owner goes dark for longer than the failover window, as the backup
	// sees it in its own directory.
	seedPeer(t, backup, "node-a", trust.Mesh, "offline", now.Add(-6*time.Minute))

	var backupPushes []string
	backupRunner, _ := newRunner(t, backup, "node-b", &backupPushes)
	if spoken, err := backupRunner.RunOnce(ctx); err != nil || !spoken {
		t.Fatalf("backup must take over after the owner is offline: spoken=%v err=%v", spoken, err)
	}
	if len(backupPushes) != 1 {
		t.Fatalf("backup must push exactly once, got %v", backupPushes)
	}

	// The owner comes back and learns the claim from the backup's receipts.
	seedPeer(t, owner, "node-a", trust.Mesh, "online", now)
	if err := owner.mergePartnerReceipts(ctx, "node-b", backup.partnerReceipts(ctx)); err != nil {
		t.Fatalf("merge receipts: %v", err)
	}
	var ownerPushes []string
	ownerRunner, _ := newRunner(t, owner, "node-a", &ownerPushes)
	if spoken, err := ownerRunner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("returning owner must not deliver again: spoken=%v err=%v", spoken, err)
	}
	if len(ownerPushes) != 0 {
		t.Fatalf("returning owner must not push again, got %v", ownerPushes)
	}
}

func TestOwnerOnlineBackupStaysSilentAndReadClearsEverywhere(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	owner, backup := partnerNode(t, "node-a"), partnerNode(t, "node-b")
	for _, c := range []*Core{owner, backup} {
		seedPeer(t, c, "node-a", trust.Mesh, "online", now)
		seedPeer(t, c, "node-b", trust.Mesh, "online", now)
	}
	ev := authorEvent(t, owner, "node-a")
	shareTo(t, owner, backup)

	var ownerPushes, backupPushes []string
	ownerRunner, ownerSessions := newRunner(t, owner, "node-a", &ownerPushes)
	if spoken, err := ownerRunner.RunOnce(ctx); err != nil || !spoken {
		t.Fatalf("owner must deliver: spoken=%v err=%v", spoken, err)
	}
	backupRunner, _ := newRunner(t, backup, "node-b", &backupPushes)
	if spoken, err := backupRunner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("backup must stay silent while the owner is online: spoken=%v err=%v", spoken, err)
	}
	if len(backupPushes) != 0 {
		t.Fatalf("backup must not push while the owner is online, got %v", backupPushes)
	}

	// The user reads the reminder on the owner device.
	sess, err := ownerSessions.EnsurePrimaryPartner("")
	if err != nil {
		t.Fatalf("partner session: %v", err)
	}
	if err := ownerSessions.MarkRead(ctx, sess.ID, ""); err != nil {
		t.Fatalf("mark read: %v", err)
	}
	if err := NewPresenceRouter(owner.db, "node-a").Ack(ctx, ev.DeliveryKey(), nil); err != nil {
		t.Fatalf("ack: %v", err)
	}

	var acked []string
	backup.SetPartnerReadHook(func(_ context.Context, keys []string) { acked = append(acked, keys...) })
	if err := backup.mergePartnerReceipts(ctx, "node-a", owner.partnerReceipts(ctx)); err != nil {
		t.Fatalf("merge receipts: %v", err)
	}
	if len(acked) != 1 || acked[0] != ev.DeliveryKey() {
		t.Fatalf("backup must learn the read: %v", acked)
	}
	var receiptAt int64
	if err := backup.db.QueryRowContext(ctx, `SELECT receipt_at FROM delivery_ledger WHERE bundle_id=?`, ev.DeliveryKey()).Scan(&receiptAt); err != nil || receiptAt == 0 {
		t.Fatalf("backup must record the receipt: at=%d err=%v", receiptAt, err)
	}
}

func TestCancelledEventNeverReachesTheBackupAsAReminder(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	owner, backup := partnerNode(t, "node-a"), partnerNode(t, "node-b")
	for _, c := range []*Core{owner, backup} {
		seedPeer(t, c, "node-a", trust.Mesh, "online", now)
		seedPeer(t, c, "node-b", trust.Mesh, "online", now)
	}
	authorEvent(t, owner, "node-a")
	shareTo(t, owner, backup)
	if got, _ := proactive.NewCalendarStore(backup.db).ListRange(ctx, now, now.Add(4*time.Hour)); len(got) != 1 {
		t.Fatalf("the backup must hold the live event before the cancel, got %+v", got)
	}

	if _, err := proactive.NewBundleStore(owner.db).Mutate(ctx, "bnd-shared", proactive.BundleCancel, nil); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	shareTo(t, owner, backup)
	if got, _ := proactive.NewCalendarStore(backup.db).ListRange(ctx, now, now.Add(4*time.Hour)); len(got) != 0 {
		t.Fatalf("the cancel must reach the backup, got %+v", got)
	}

	seedPeer(t, backup, "node-a", trust.Mesh, "offline", now.Add(-6*time.Minute))
	var pushes []string
	backupRunner, _ := newRunner(t, backup, "node-b", &pushes)
	if spoken, err := backupRunner.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("a cancelled event must never be delivered by the backup: spoken=%v err=%v", spoken, err)
	}
	if len(pushes) != 0 {
		t.Fatalf("a cancelled event must never be pushed, got %v", pushes)
	}
}

func TestScheduleAndReceiptsNeverReachANonMeshPeer(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	owner, guest := partnerNode(t, "node-a"), partnerNode(t, "node-guest")
	seedPeer(t, owner, "node-guest", trust.Guarded, "online", now)
	seedPeer(t, guest, "node-a", trust.Guarded, "online", now)
	authorEvent(t, owner, "node-a")

	rows, complete := owner.partnerCalendar(ctx)
	if len(rows) != 1 {
		t.Fatalf("statement: %v", rows)
	}
	if err := guest.mergePartnerCalendar(ctx, "node-a", rows, complete); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if got, _ := proactive.NewCalendarStore(guest.db).ListRange(ctx, now, now.Add(4*time.Hour)); len(got) != 0 {
		t.Fatalf("a guarded peer must receive no schedule, got %+v", got)
	}
	if err := guest.mergePartnerReceipts(ctx, "node-a", []bus.DeliveryReceipt{{Key: "proactive:cal:x", By: "node-a", Read: true}}); err != nil {
		t.Fatalf("merge receipts: %v", err)
	}
	var n int
	if err := guest.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM delivery_ledger`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a guarded peer must receive no receipts, n=%d err=%v", n, err)
	}
}

func TestPartnerReadBeforeWebPushSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	owner, backup := partnerNode(t, "node-a"), partnerNode(t, "node-b")
	seedPeer(t, backup, owner.nodeID, trust.Mesh, "offline", time.Now().Add(-6*time.Minute))
	ev := authorEvent(t, owner, owner.nodeID)
	shareTo(t, owner, backup)
	runner, _ := newRunner(t, owner, owner.nodeID, nil)
	if spoken, err := runner.RunOnce(ctx); err != nil || !spoken {
		t.Fatalf("daemon delivery = %v, %v", spoken, err)
	}
	if err := NewPresenceRouter(owner.db, owner.nodeID).AckTurns(ctx, []string{ev.DeliveryKey()}); err != nil {
		t.Fatal(err)
	}
	restarted := &Core{db: owner.db, nodeID: owner.nodeID}
	receipts := restarted.partnerReceipts(ctx)
	if len(receipts) != 1 || !receipts[0].Read || receipts[0].Key != ev.DeliveryKey() {
		t.Fatalf("lost receipt after read before push: %+v", receipts)
	}
	if err := backup.mergePartnerReceipts(ctx, owner.nodeID, receipts); err != nil {
		t.Fatal(err)
	}
	takeover, _ := newRunner(t, backup, backup.nodeID, nil)
	if spoken, err := takeover.RunOnce(ctx); err != nil || spoken {
		t.Fatalf("backup after read = %v, %v", spoken, err)
	}
}
