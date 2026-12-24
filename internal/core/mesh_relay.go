// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/google/uuid"
)

const (
	meshRelayOpPeerNote  = "mesh_peernote"
	meshRelayOpPeerGroup = "mesh_peergroup"
	meshRelayOpSyncNow   = "mesh_sync_now"

	meshRelayMaxAttempts = 5
	meshRelayTTLSeconds  = int64(2 * 60 * 60)
)

// ErrRelayQueued indicates an outbound social event was durably queued for the
// daemon process (which owns live P2P sockets) and has not been delivered yet.
var ErrRelayQueued = errors.New("core/relay: queued for daemon delivery")

var meshRelayAttempts sync.Map

func isPermanentRelayErr(err error) bool {
	return errors.Is(err, ErrPeerNoteUnauthorized) ||
		errors.Is(err, bus.ErrPeerNotePrivate) ||
		errors.Is(err, security.ErrS0Blocked)
}

type meshPeerNoteRelay struct {
	Note         bus.PeerNote `json:"note"`
	TargetPeerID string       `json:"target_peer_id,omitempty"`
}

type meshPeerGroupRelay struct {
	Event        bus.PeerGroupEvent `json:"event"`
	TargetPeerID string             `json:"target_peer_id,omitempty"`
}

// EnqueuePeerNoteRelay queues an outbound PeerNote in SQLite so the daemon
// process (which holds the live P2P mesh connections) delivers it when the
// console runs in borrowed/sidecar mode.
func EnqueuePeerNoteRelay(ctx context.Context, db *sql.DB, note bus.PeerNote, targetPeerID string) error {
	if db == nil {
		return nil
	}
	raw, err := json.Marshal(meshPeerNoteRelay{Note: note, TargetPeerID: strings.TrimSpace(targetPeerID)})
	if err != nil {
		return err
	}
	key := "relay:pn:" + uuid.NewString()
	_, err = db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory_sync_outbox(idempotency_key, op_kind, payload_json, created_at, flushed_at)
		 VALUES(?, ?, ?, ?, 0)`,
		key, meshRelayOpPeerNote, string(raw), time.Now().UTC().Unix())
	return err
}

// EnqueuePeerGroupRelay queues an outbound PeerGroupEvent for daemon delivery.
func EnqueuePeerGroupRelay(ctx context.Context, db *sql.DB, event bus.PeerGroupEvent, targetPeerID string) error {
	if db == nil {
		return nil
	}
	raw, err := json.Marshal(meshPeerGroupRelay{Event: event, TargetPeerID: strings.TrimSpace(targetPeerID)})
	if err != nil {
		return err
	}
	key := "relay:pg:" + uuid.NewString()
	_, err = db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory_sync_outbox(idempotency_key, op_kind, payload_json, created_at, flushed_at)
		 VALUES(?, ?, ?, ?, 0)`,
		key, meshRelayOpPeerGroup, string(raw), time.Now().UTC().Unix())
	return err
}

// EnqueueMeshSyncRelay requests the daemon process to trigger an immediate
// memory sync across all live mesh peers.
func EnqueueMeshSyncRelay(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return nil
	}
	key := "relay:sync:" + uuid.NewString()
	_, err := db.ExecContext(ctx,
		`INSERT OR IGNORE INTO memory_sync_outbox(idempotency_key, op_kind, payload_json, created_at, flushed_at)
		 VALUES(?, ?, '{}', ?, 0)`,
		key, meshRelayOpSyncNow, time.Now().UTC().Unix())
	return err
}

// DrainMeshRelayOnce delivers any queued console/sidecar P2P social or sync
// requests over this Core's live AEAD mesh connections.
func (c *Core) DrainMeshRelayOnce(ctx context.Context) int {
	if c == nil || c.db == nil {
		return 0
	}
	rows, err := c.db.QueryContext(ctx,
		`SELECT idempotency_key, op_kind, payload_json, created_at FROM memory_sync_outbox
		 WHERE op_kind IN (?, ?, ?) AND flushed_at = 0
		 ORDER BY created_at ASC LIMIT 32`,
		meshRelayOpPeerNote, meshRelayOpPeerGroup, meshRelayOpSyncNow)
	if err != nil {
		return 0
	}
	type item struct {
		key, op, payload string
		createdAt        int64
	}
	var pending []item
	for rows.Next() {
		var it item
		if rows.Scan(&it.key, &it.op, &it.payload, &it.createdAt) == nil {
			pending = append(pending, it)
		}
	}
	_ = rows.Close()
	if len(pending) == 0 {
		return 0
	}
	now := time.Now().UTC().Unix()
	flushed := 0
	for _, it := range pending {
		expired := it.createdAt > 0 && now-it.createdAt >= meshRelayTTLSeconds
		done := expired
		if !expired {
			switch it.op {
			case meshRelayOpPeerNote:
				var req meshPeerNoteRelay
				if json.Unmarshal([]byte(it.payload), &req) == nil {
					if n, err := c.BroadcastPeerNote(ctx, req.Note, req.TargetPeerID); (err == nil && n > 0) || isPermanentRelayErr(err) {
						done = true
					}
				} else {
					done = true
				}
			case meshRelayOpPeerGroup:
				var req meshPeerGroupRelay
				if json.Unmarshal([]byte(it.payload), &req) == nil {
					if n, err := c.BroadcastPeerGroupEvent(ctx, req.Event, req.TargetPeerID); (err == nil && n > 0) || isPermanentRelayErr(err) {
						done = true
					}
				} else {
					done = true
				}
			case meshRelayOpSyncNow:
				_ = c.SyncMemoryFromAllMeshPeers(ctx)
				done = true
			}
		}
		if !done {
			prev, _ := meshRelayAttempts.LoadOrStore(it.key, 0)
			attempts := prev.(int) + 1
			if attempts >= meshRelayMaxAttempts {
				done = true
			} else {
				meshRelayAttempts.Store(it.key, attempts)
			}
		}
		if done {
			meshRelayAttempts.Delete(it.key)
			_, _ = c.db.ExecContext(ctx, `UPDATE memory_sync_outbox SET flushed_at = ? WHERE idempotency_key = ?`, now, it.key)
			flushed++
		}
	}
	return flushed
}
