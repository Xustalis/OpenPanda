// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	primaryBrainLeaseID      = "primary"
	FailoverModeAuto         = "auto"
	FailoverModeManual       = "manual"
	DefaultBrainOfflineAfter = 10 * time.Minute
)

var (
	// ErrStaleEpochDemoted indicates a reconnecting old Brain carries an epoch
	// behind the current lease and must demote itself to a read-only replica.
	ErrStaleEpochDemoted = errors.New("core/brain_lease: stale epoch — demote to read-only replica")
	// ErrReplicaTooStale indicates a replica's log sequence lags too far behind
	// the primary to qualify for automatic failover.
	ErrReplicaTooStale = errors.New("core/brain_lease: replica sync lag exceeds auto-failover threshold")
	// ErrManualConfirmRequired indicates manual failover mode is configured and
	// explicit user confirmation has not yet been provided.
	ErrManualConfirmRequired = errors.New("core/brain_lease: manual failover confirmation required")
	// ErrBrainStillHealthy indicates the current primary Brain heartbeat is fresh.
	ErrBrainStillHealthy = errors.New("core/brain_lease: current primary brain is still healthy")
)

// BrainLease represents the single-writer brain authority and monotonic epoch fence.
// Per ADR-001 Decision C, FailoverMode defaults to "auto" (automatic failover
// after offlineThreshold when replica sync lag is within bounds), while keeping
// "manual" available for zero-split-brain strictness.
type BrainLease struct {
	LeaseID         string `json:"lease_id"`
	OwnerNode       string `json:"owner_node"`
	Epoch           int64  `json:"epoch"`
	FailoverMode    string `json:"failover_mode"` // "auto" | "manual"
	LastHeartbeatAt int64  `json:"last_heartbeat_at"`
	LastSyncSeq     int64  `json:"last_sync_seq"`
	UpdatedAt       int64  `json:"updated_at"`
}

// BrainLeaseManager coordinates single-brain write authority using SQLite and monotonic epochs.
type BrainLeaseManager struct {
	db  *sql.DB
	now func() time.Time
}

func NewBrainLeaseManager(db *sql.DB) *BrainLeaseManager {
	return &BrainLeaseManager{db: db, now: time.Now}
}

// Status returns the current primary brain lease (or zero value if uninitialized).
func (m *BrainLeaseManager) Status(ctx context.Context) (BrainLease, bool, error) {
	var l BrainLease
	err := m.db.QueryRowContext(ctx,
		`SELECT lease_id, owner_node, epoch, failover_mode, last_heartbeat_at, last_sync_seq, updated_at
		 FROM brain_lease WHERE lease_id = ?`, primaryBrainLeaseID,
	).Scan(&l.LeaseID, &l.OwnerNode, &l.Epoch, &l.FailoverMode, &l.LastHeartbeatAt, &l.LastSyncSeq, &l.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return BrainLease{}, false, nil
	}
	if err != nil {
		return BrainLease{}, false, err
	}
	return l, true, nil
}

// AcquireOrHeartbeat initializes the lease on first boot or refreshes the
// heartbeat for the active Brain. If a reconnecting node claims a stale epoch,
// ErrStaleEpochDemoted is returned so it demotes to a read-only replica.
func (m *BrainLeaseManager) AcquireOrHeartbeat(ctx context.Context, nodeName string, claimedEpoch, syncSeq int64) (BrainLease, error) {
	nodeName = strings.TrimSpace(nodeName)
	if nodeName == "" {
		return BrainLease{}, fmt.Errorf("core/brain_lease: node name must not be empty")
	}
	now := m.now().Unix()
	cur, ok, err := m.Status(ctx)
	if err != nil {
		return BrainLease{}, err
	}
	if !ok {
		l := BrainLease{
			LeaseID:         primaryBrainLeaseID,
			OwnerNode:       nodeName,
			Epoch:           1,
			FailoverMode:    FailoverModeAuto,
			LastHeartbeatAt: now,
			LastSyncSeq:     syncSeq,
			UpdatedAt:       now,
		}
		_, err := m.db.ExecContext(ctx,
			`INSERT INTO brain_lease(lease_id, owner_node, epoch, failover_mode, last_heartbeat_at, last_sync_seq, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?)`,
			l.LeaseID, l.OwnerNode, l.Epoch, l.FailoverMode, l.LastHeartbeatAt, l.LastSyncSeq, l.UpdatedAt,
		)
		return l, err
	}
	if claimedEpoch > 0 && claimedEpoch < cur.Epoch {
		return cur, ErrStaleEpochDemoted
	}
	if cur.OwnerNode != nodeName {
		return cur, ErrStaleEpochDemoted
	}
	cur.LastHeartbeatAt = now
	if syncSeq > cur.LastSyncSeq {
		cur.LastSyncSeq = syncSeq
	}
	cur.UpdatedAt = now
	_, err = m.db.ExecContext(ctx,
		`UPDATE brain_lease SET last_heartbeat_at = ?, last_sync_seq = ?, updated_at = ? WHERE lease_id = ? AND epoch = ?`,
		cur.LastHeartbeatAt, cur.LastSyncSeq, cur.UpdatedAt, primaryBrainLeaseID, cur.Epoch,
	)
	return cur, err
}

// SetFailoverMode switches between "auto" (ADR-001 default) and "manual".
func (m *BrainLeaseManager) SetFailoverMode(ctx context.Context, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != FailoverModeAuto && mode != FailoverModeManual {
		return fmt.Errorf("core/brain_lease: invalid failover mode %q", mode)
	}
	_, err := m.db.ExecContext(ctx,
		`UPDATE brain_lease SET failover_mode = ?, updated_at = ? WHERE lease_id = ?`,
		mode, m.now().Unix(), primaryBrainLeaseID,
	)
	return err
}

// TryFailover promotes candidateNode to Brain with epoch+1 when the current
// owner has been offline longer than offlineThreshold.
// In "auto" mode (default), promotion succeeds automatically if sync lag <= maxSyncLag.
// In "manual" mode, explicit manualConfirmed=true is required.
func (m *BrainLeaseManager) TryFailover(ctx context.Context, candidateNode string, candidateSyncSeq int64, offlineThreshold time.Duration, maxSyncLag int64, manualConfirmed bool) (BrainLease, error) {
	if offlineThreshold <= 0 {
		offlineThreshold = DefaultBrainOfflineAfter
	}
	cur, ok, err := m.Status(ctx)
	if err != nil {
		return BrainLease{}, err
	}
	if !ok {
		return m.AcquireOrHeartbeat(ctx, candidateNode, 0, candidateSyncSeq)
	}
	now := m.now()
	if !manualConfirmed && now.Sub(time.Unix(cur.LastHeartbeatAt, 0)) < offlineThreshold {
		return cur, ErrBrainStillHealthy
	}
	if cur.FailoverMode == FailoverModeManual && !manualConfirmed {
		return cur, ErrManualConfirmRequired
	}
	if !manualConfirmed && maxSyncLag >= 0 && cur.LastSyncSeq-candidateSyncSeq > maxSyncLag {
		return cur, ErrReplicaTooStale
	}

	next := BrainLease{
		LeaseID:         primaryBrainLeaseID,
		OwnerNode:       strings.TrimSpace(candidateNode),
		Epoch:           cur.Epoch + 1,
		FailoverMode:    cur.FailoverMode,
		LastHeartbeatAt: now.Unix(),
		LastSyncSeq:     maxInt64(cur.LastSyncSeq, candidateSyncSeq),
		UpdatedAt:       now.Unix(),
	}
	res, err := m.db.ExecContext(ctx,
		`UPDATE brain_lease SET owner_node = ?, epoch = ?, last_heartbeat_at = ?, last_sync_seq = ?, updated_at = ?
		 WHERE lease_id = ? AND epoch = ?`,
		next.OwnerNode, next.Epoch, next.LastHeartbeatAt, next.LastSyncSeq, next.UpdatedAt, primaryBrainLeaseID, cur.Epoch,
	)
	if err != nil {
		return BrainLease{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return BrainLease{}, ErrStaleEpochDemoted
	}
	return next, nil
}

// FenceWrite enforces single-writer authority before mutating brain-owned state.
func (m *BrainLeaseManager) FenceWrite(ctx context.Context, nodeName string, claimedEpoch int64) error {
	cur, ok, err := m.Status(ctx)
	if err != nil || !ok {
		return err
	}
	if cur.OwnerNode != nodeName || claimedEpoch < cur.Epoch {
		return ErrStaleEpochDemoted
	}
	return nil
}

func maxInt64(a, b int64) int64 {
	if a >= b {
		return a
	}
	return b
}
