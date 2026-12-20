// SPDX-License-Identifier: AGPL-3.0-or-later

package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/bus"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestIsPermanentRelayErr(t *testing.T) {
	for _, err := range []error{ErrPeerNoteUnauthorized, bus.ErrPeerNotePrivate, security.ErrS0Blocked} {
		if !isPermanentRelayErr(err) {
			t.Errorf("expected permanent error for %v", err)
		}
	}
	if isPermanentRelayErr(errors.New("temporary dial failure")) {
		t.Error("expected transient error to return false")
	}
}

func TestDrainMeshRelayExpiresAndCapsAttempts(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	c := &Core{db: db}

	// Expired relay item is flushed immediately without blocking newer work.
	old := time.Now().UTC().Unix() - meshRelayTTLSeconds - 10
	if _, err := db.ExecContext(ctx,
		`INSERT INTO memory_sync_outbox(idempotency_key, op_kind, payload_json, created_at, flushed_at)
		 VALUES('relay:expired', ?, '{}', ?, 0)`,
		meshRelayOpPeerNote, old); err != nil {
		t.Fatalf("insert expired: %v", err)
	}
	if n := c.DrainMeshRelayOnce(ctx); n != 1 {
		t.Fatalf("expected expired item flushed (1), got %d", n)
	}

	// Valid item with no live peers fails transiently, then gets flushed after meshRelayMaxAttempts.
	if err := EnqueuePeerNoteRelay(ctx, db, bus.PeerNote{EventHash: "n1", Summary: "hi"}, "peer-missing"); err != nil {
		t.Fatalf("EnqueuePeerNoteRelay: %v", err)
	}
	for i := 1; i < meshRelayMaxAttempts; i++ {
		if n := c.DrainMeshRelayOnce(ctx); n != 0 {
			t.Fatalf("attempt %d: expected 0 flushed before cap, got %d", i, n)
		}
	}
	if n := c.DrainMeshRelayOnce(ctx); n != 1 {
		t.Fatalf("final attempt %d: expected 1 flushed at cap, got %d", meshRelayMaxAttempts, n)
	}
}
