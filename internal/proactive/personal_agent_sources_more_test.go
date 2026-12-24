// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestThoughtFramePropagatesSignalSourceIntoEgressContext(t *testing.T) {
	db := testdb.Open(t)
	engine := NewThoughtFrameEngine(db, memory.NewVault(t.TempDir()))
	rec := &sourceAwareCompleter{reply: `{"action":"sleep","confidence":0}`}
	_, _, _, err := engine.DiscoverEmergent(context.Background(), []intake.SensorySignal{{
		Source: "imap_readonly", Title: "Mail", Snippet: "hello from a trusted source", Tainted: true,
	}}, rec)
	if err != nil {
		t.Fatalf("DiscoverEmergent: %v", err)
	}
	if rec.calls != 1 || rec.source != "imap_readonly" {
		t.Fatalf("thought-frame source = %q calls=%d, want imap_readonly", rec.source, rec.calls)
	}
}

func TestSourceAllowedHonoursSourcePause(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	loop := NewLoopStore(db)
	if !loop.SourceAllowed(ctx, "calendar_ics") {
		t.Fatal("calendar source should start allowed")
	}
	if err := security.NewEgressPolicy(db, nil).SetPause(ctx, security.ScopeSource, "calendar_ics", true, "private"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if loop.SourceAllowed(ctx, "calendar_ics") {
		t.Fatal("paused calendar source still reported allowed")
	}
}
