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
