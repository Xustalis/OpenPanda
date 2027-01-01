// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/ledger"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func newSnapCore(t *testing.T, db *sql.DB, id string) *Core {
	t.Helper()
	return NewCore(db, id, ledger.Card{}, 1, slog.Default(), config.ModelConfig{})
}

func TestMeshSnapshotRoundTrip(t *testing.T) {
	db := testdb.Open(t)
	c := newSnapCore(t, db, "node-a")
	c.mesh.transitTxBytes.Add(123)

	now := time.Unix(1_700_000_000, 0)
	if err := c.writeMeshSnapshot(now); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, ok, err := ReadMeshSnapshot(db, "node-a")
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if got.NodeID != "node-a" {
		t.Fatalf("node id = %q, want node-a", got.NodeID)
	}
	if got.Epoch == "" {
		t.Fatal("epoch is empty")
	}
	if got.ObservedAt != now.Unix() {
		t.Fatalf("observed_at = %d, want %d", got.ObservedAt, now.Unix())
	}
	if got.Counters.TransitBytesTx != 123 {
		t.Fatalf("transit_bytes_tx = %d, want 123", got.Counters.TransitBytesTx)
	}
}

func TestMeshSnapshotSkipsUnchangedWrite(t *testing.T) {
	db := testdb.Open(t)
	c := newSnapCore(t, db, "node-a")
	c.mesh.transitTxBytes.Add(7)

	first := time.Unix(1_700_000_000, 0)
	if err := c.writeMeshSnapshot(first); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := c.writeMeshSnapshot(first.Add(5 * time.Second)); err != nil {
		t.Fatalf("second write: %v", err)
	}

	got, ok, err := ReadMeshSnapshot(db, "node-a")
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if got.ObservedAt != first.Unix() {
		t.Fatalf("observed_at = %d, want the first write's %d — an unchanged snapshot must not be rewritten",
			got.ObservedAt, first.Unix())
	}
}

func TestMeshSnapshotRefreshesLivenessWhenUnchanged(t *testing.T) {
	db := testdb.Open(t)
	c := newSnapCore(t, db, "node-a")
	c.mesh.transitTxBytes.Add(7)

	first := time.Unix(1_700_000_000, 0)
	if err := c.writeMeshSnapshot(first); err != nil {
		t.Fatalf("first write: %v", err)
	}
	later := first.Add(20 * time.Second)
	if err := c.writeMeshSnapshot(later); err != nil {
		t.Fatalf("second write: %v", err)
	}

	got, ok, err := ReadMeshSnapshot(db, "node-a")
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if got.ObservedAt != later.Unix() {
		t.Fatalf("observed_at = %d, want %d — an idle owner must stay visible as alive",
			got.ObservedAt, later.Unix())
	}
}

func TestMeshSnapshotBorrowedRowWritesNothing(t *testing.T) {
	db := testdb.Open(t)
	c := newSnapCore(t, db, "node-a")
	c.SetOwnsNodeRow(false)
	c.mesh.transitTxBytes.Add(5)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	c.RunMeshMetricsSnapshot(ctx)

	if _, ok, err := ReadMeshSnapshot(db, "node-a"); ok || err != nil {
		t.Fatalf("borrowed core published a snapshot: ok=%v err=%v", ok, err)
	}
}

func TestMeshSnapshotEpochChangeKeepsPrevious(t *testing.T) {
	db := testdb.Open(t)
	a := newSnapCore(t, db, "node-a")
	a.mesh.transitTxBytes.Add(10)
	if err := a.writeMeshSnapshot(time.Unix(1_700_000_000, 0)); err != nil {
		t.Fatalf("write a: %v", err)
	}

	b := newSnapCore(t, db, "node-a")
	b.mesh.transitTxBytes.Add(3)
	if err := b.writeMeshSnapshot(time.Unix(1_700_000_100, 0)); err != nil {
		t.Fatalf("write b: %v", err)
	}

	cur, ok, err := ReadMeshSnapshot(db, "node-a")
	if err != nil || !ok {
		t.Fatalf("read current: ok=%v err=%v", ok, err)
	}
	prev, ok, err := ReadPrevMeshSnapshot(db, "node-a")
	if err != nil || !ok {
		t.Fatalf("read previous: ok=%v err=%v", ok, err)
	}
	if cur.Epoch == prev.Epoch {
		t.Fatalf("epoch did not change across cores: %q", cur.Epoch)
	}
	if cur.Counters.TransitBytesTx != 3 {
		t.Fatalf("current transit_bytes_tx = %d, want 3", cur.Counters.TransitBytesTx)
	}
	if prev.Counters.TransitBytesTx != 10 {
		t.Fatalf("previous transit_bytes_tx = %d, want 10", prev.Counters.TransitBytesTx)
	}
}

func TestMeshSnapshotLoopWritesOnTick(t *testing.T) {
	old := meshSnapshotInterval
	meshSnapshotInterval = 10 * time.Millisecond
	defer func() { meshSnapshotInterval = old }()

	db := testdb.Open(t)
	c := newSnapCore(t, db, "node-a")
	c.mesh.dirPulls.Add(2)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	c.RunMeshMetricsSnapshot(ctx)

	got, ok, err := ReadMeshSnapshot(db, "node-a")
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if got.Counters.DirPulls != 2 {
		t.Fatalf("dir_pulls = %d, want 2", got.Counters.DirPulls)
	}
}

func TestReadMeshSnapshotMalformedRowIsAbsent(t *testing.T) {
	db := testdb.Open(t)
	if _, err := db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`, "mesh_metrics:node-a", "not json"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, ok, err := ReadMeshSnapshot(db, "node-a"); ok || err != nil {
		t.Fatalf("malformed row: ok=%v err=%v, want absent without error", ok, err)
	}
}

// A snapshot that cannot be written leaves the console saying "no mesh owner
// on this node" with nothing in the daemon log at the default level, so the
// operator sees the symptom and never the cause. One warning per outage is
// enough: a locked store or a full disk fails on every tick.
func TestMeshSnapshotWriteFailureIsWarnedOnce(t *testing.T) {
	old := meshSnapshotInterval
	meshSnapshotInterval = 10 * time.Millisecond
	defer func() { meshSnapshotInterval = old }()

	db := testdb.Open(t)
	c := newSnapCore(t, db, "node-a")
	var buf bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	c.RunMeshMetricsSnapshot(ctx)

	out := buf.String()
	if !strings.Contains(out, "level=WARN") {
		t.Fatalf("no WARN record for a failing snapshot write:\n%s", out)
	}
	if n := strings.Count(out, "level=WARN"); n != 1 {
		t.Fatalf("%d WARN records, want exactly one per outage:\n%s", n, out)
	}
}
