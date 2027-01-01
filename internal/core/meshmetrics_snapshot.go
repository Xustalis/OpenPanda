// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"time"
)

// MeshSnapshot is the persisted form of the mesh counters. The daemon holds
// the counters in memory (meshmetrics.go); the web console is a separate
// process that shares the SQLite store, not that memory, so the owner of the
// node row publishes this row and the panel reads it back.
//
// Epoch identifies one run of one owner: it changes when the owner restarts,
// which is what lets a reader tell "counters restarted from zero" apart from
// "traffic stopped". ObservedAt is the wall clock at the write, so a reader
// can tell a live owner from a dead one.
type MeshSnapshot struct {
	NodeID     string      `json:"node_id"`
	Epoch      string      `json:"epoch"`
	PID        int         `json:"pid"`
	StartedAt  int64       `json:"started_at"`
	ObservedAt int64       `json:"observed_at"`
	Counters   MeshMetrics `json:"counters"`
}

const (
	// meshMetricsKeyPrefix namespaces the snapshot rows in the settings
	// key/value table: mesh_metrics:<node id> holds the current run,
	// mesh_metrics:<node id>:prev the final totals of the run before it.
	meshMetricsKeyPrefix = "mesh_metrics:"

	// meshSnapshotRefresh bounds how long an unchanged snapshot may go
	// without a write. Skipping unchanged writes keeps an idle node off the
	// WAL, but ObservedAt is also the liveness signal a reader has: a row
	// that only moves when traffic moves would age into "stale" while its
	// owner sits idle. The refresh matches the heartbeat cadence.
	meshSnapshotRefresh = 15 * time.Second
)

// meshSnapshotInterval is how often the owner looks at the counters. A var so
// tests can shorten it.
var meshSnapshotInterval = 5 * time.Second

func meshSnapshotKey(nodeID string) string { return meshMetricsKeyPrefix + nodeID }

func prevMeshSnapshotKey(nodeID string) string { return meshMetricsKeyPrefix + nodeID + ":prev" }

// SaveMeshSnapshot writes s as the node's current snapshot row.
func SaveMeshSnapshot(db *sql.DB, s MeshSnapshot) error {
	return saveMeshSnapshotKey(db, meshSnapshotKey(s.NodeID), s)
}

func saveMeshSnapshotKey(db *sql.DB, key string, s MeshSnapshot) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, string(raw))
	return err
}

// ReadMeshSnapshot returns the node's current snapshot. A missing row and a
// row that does not parse both read as absent: a hand-edited or truncated
// value must not turn a status endpoint into an error.
func ReadMeshSnapshot(db *sql.DB, nodeID string) (MeshSnapshot, bool, error) {
	return readMeshSnapshotKey(db, meshSnapshotKey(nodeID))
}

// ReadPrevMeshSnapshot returns the final totals of the run before the current
// one, when the owner has restarted at least once.
func ReadPrevMeshSnapshot(db *sql.DB, nodeID string) (MeshSnapshot, bool, error) {
	return readMeshSnapshotKey(db, prevMeshSnapshotKey(nodeID))
}

func readMeshSnapshotKey(db *sql.DB, key string) (MeshSnapshot, bool, error) {
	var raw string
	err := db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return MeshSnapshot{}, false, nil
	}
	if err != nil {
		return MeshSnapshot{}, false, err
	}
	var s MeshSnapshot
	if json.Unmarshal([]byte(raw), &s) != nil {
		return MeshSnapshot{}, false, nil
	}
	return s, true, nil
}

// writeMeshSnapshot publishes the counters as of now, unless nothing changed
// since the last write and that write is still fresh.
func (c *Core) writeMeshSnapshot(now time.Time) error {
	c.meshSnapMu.Lock()
	defer c.meshSnapMu.Unlock()

	counters := c.MeshMetrics()
	if c.meshSnapWrote && counters == c.meshLastWritten && now.Sub(c.meshLastWrittenAt) < meshSnapshotRefresh {
		return nil
	}
	if c.meshEpoch == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return err
		}
		c.meshEpoch = hex.EncodeToString(b[:])
	}
	if !c.meshSnapWrote {
		// First write of this owner: keep the previous run's final totals
		// under :prev so a restart does not erase what came before it.
		prev, ok, err := ReadMeshSnapshot(c.db, c.nodeID)
		if err != nil {
			return err
		}
		if ok && prev.Epoch != c.meshEpoch {
			if err := saveMeshSnapshotKey(c.db, prevMeshSnapshotKey(c.nodeID), prev); err != nil {
				return err
			}
		}
	}
	s := MeshSnapshot{
		NodeID:     c.nodeID,
		Epoch:      c.meshEpoch,
		PID:        os.Getpid(),
		StartedAt:  c.meshStartedAt,
		ObservedAt: now.Unix(),
		Counters:   counters,
	}
	if err := SaveMeshSnapshot(c.db, s); err != nil {
		return err
	}
	c.meshLastWritten = counters
	c.meshLastWrittenAt = now
	c.meshSnapWrote = true
	return nil
}

// RunMeshMetricsSnapshot publishes the mesh counters until ctx is done. Only
// the process that owns the node row may run it: a borrowed engine carries no
// mesh traffic, so its counters are structurally zero and a row from it would
// read as a healthy mesh with no traffic.
func (c *Core) RunMeshMetricsSnapshot(ctx context.Context) {
	if !c.OwnsNodeRow() {
		return
	}
	failing := false
	write := func() {
		err := c.writeMeshSnapshot(time.Now())
		switch {
		case err == nil:
			failing = false
		case !failing:
			// While this keeps failing the console answers "no mesh owner on
			// this node", and at the default log level nothing else would say
			// why. One warning per outage: a locked store or a full disk fails
			// on every tick and would drown the log.
			failing = true
			c.logger.Warn("mesh metrics snapshot unavailable; the console will show no mesh counters", "err", err)
		default:
			c.logger.Debug("mesh metrics snapshot", "err", err)
		}
	}
	write()
	t := time.NewTicker(meshSnapshotInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			write()
		}
	}
}
