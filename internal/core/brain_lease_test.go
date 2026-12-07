// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestBrainLeaseAutoFailoverAndEpochDemotion(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 22, 0, 0, 0, time.UTC)

	mgr := NewBrainLeaseManager(db)
	mgr.now = func() time.Time { return now }

	// 1. First node acquires Brain at epoch 1 with ADR-001 default failover_mode="auto".
	l1, err := mgr.AcquireOrHeartbeat(ctx, "orangepi-brain", 0, 100)
	if err != nil || l1.Epoch != 1 || l1.FailoverMode != FailoverModeAuto {
		t.Fatalf("AcquireOrHeartbeat: %+v err=%v", l1, err)
	}

	// 2. While healthy, failover is refused.
	if _, err := mgr.TryFailover(ctx, "macbook-replica", 100, 10*time.Minute, 5, false); !errors.Is(err, ErrBrainStillHealthy) {
		t.Fatalf("expected ErrBrainStillHealthy, got %v", err)
	}

	// 3. After offline threshold (11m), stale replica is blocked, fresh replica auto-promotes to epoch 2!
	now = now.Add(11 * time.Minute)
	if _, err := mgr.TryFailover(ctx, "lagging-replica", 80, 10*time.Minute, 5, false); !errors.Is(err, ErrReplicaTooStale) {
		t.Fatalf("expected ErrReplicaTooStale, got %v", err)
	}
	l2, err := mgr.TryFailover(ctx, "macbook-replica", 98, 10*time.Minute, 5, false)
	if err != nil || l2.Epoch != 2 || l2.OwnerNode != "macbook-replica" {
		t.Fatalf("auto failover failed: %+v err=%v", l2, err)
	}

	// 4. Old brain reconnects with epoch 1 -> fenced and auto-demoted!
	if _, err := mgr.AcquireOrHeartbeat(ctx, "orangepi-brain", 1, 101); !errors.Is(err, ErrStaleEpochDemoted) {
		t.Fatalf("expected ErrStaleEpochDemoted for old brain heartbeat, got %v", err)
	}
	if err := mgr.FenceWrite(ctx, "orangepi-brain", 1); !errors.Is(err, ErrStaleEpochDemoted) {
		t.Fatalf("expected ErrStaleEpochDemoted for old brain write, got %v", err)
	}

	// 5. Manual mode respects explicit confirmation gate.
	if err := mgr.SetFailoverMode(ctx, FailoverModeManual); err != nil {
		t.Fatalf("SetFailoverMode: %v", err)
	}
	now = now.Add(15 * time.Minute)
	if _, err := mgr.TryFailover(ctx, "orangepi-brain", 100, 10*time.Minute, 5, false); !errors.Is(err, ErrManualConfirmRequired) {
		t.Fatalf("expected ErrManualConfirmRequired in manual mode, got %v", err)
	}
	l3, err := mgr.TryFailover(ctx, "orangepi-brain", 100, 10*time.Minute, 5, true)
	if err != nil || l3.Epoch != 3 || l3.OwnerNode != "orangepi-brain" {
		t.Fatalf("manual promote failed: %+v err=%v", l3, err)
	}
}

func TestBrainLeaseWatchdogStepOnceAndPeerSyncDemotion(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)

	mgr := NewBrainLeaseManager(db)
	mgr.now = func() time.Time { return now }

	// Step 1: node-a acquires leadership automatically.
	isPrim, l1, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-a", OfflineThreshold: 10 * time.Minute, MaxSyncLag: 10})
	if err != nil || !isPrim || l1.OwnerNode != "node-a" || l1.Epoch != 1 {
		t.Fatalf("StepOnce node-a acquire: isPrim=%v lease=%+v err=%v", isPrim, l1, err)
	}

	// Step 2: node-b sees healthy node-a -> stays standby replica.
	isPrimB, _, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-b", OfflineThreshold: 10 * time.Minute, MaxSyncLag: 10})
	if err != nil || isPrimB {
		t.Fatalf("node-b should remain standby while node-a is healthy: isPrim=%v err=%v", isPrimB, err)
	}

	// Step 3: node-a goes offline > 10m -> node-b auto-promotes to epoch 2!
	now = now.Add(12 * time.Minute)
	isPrimB, l2, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-b", OfflineThreshold: 10 * time.Minute, MaxSyncLag: 10})
	if err != nil || !isPrimB || l2.OwnerNode != "node-b" || l2.Epoch != 2 {
		t.Fatalf("expected node-b auto-failover to epoch 2: isPrim=%v lease=%+v err=%v", isPrimB, l2, err)
	}

	// Step 4: SyncFromPeer propagates epoch 3 from a remote peer -> node-b auto-demotes!
	merged, updated, err := mgr.SyncFromPeer(ctx, BrainLease{
		OwnerNode:       "node-c",
		Epoch:           3,
		FailoverMode:    FailoverModeAuto,
		LastHeartbeatAt: now.Unix(),
		LastSyncSeq:     42,
	})
	if err != nil || !updated || merged.Epoch != 3 || merged.OwnerNode != "node-c" {
		t.Fatalf("SyncFromPeer failed: merged=%+v updated=%v err=%v", merged, updated, err)
	}
	isPrimB2, _, err := mgr.StepOnce(ctx, BrainLeaseLoopConfig{NodeName: "node-b", OfflineThreshold: 10 * time.Minute, MaxSyncLag: 10})
	if err != nil || isPrimB2 {
		t.Fatalf("node-b should demote after peer epoch 3 sync: isPrim=%v err=%v", isPrimB2, err)
	}
}
