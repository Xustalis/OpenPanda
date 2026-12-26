// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestResolveDraftEmptyThenConcurrentApproval(t *testing.T) {
	ctx, db := t.Context(), testdb.Open(t)
	loop := NewLoopStore(db)
	spec, work := t.TempDir(), t.TempDir()
	src := filepath.Join(spec, "brief")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	card, err := loop.CreateCard(ctx, ProactiveCard{Kind: "speculative_draft", ArtifactPath: src})
	if err != nil {
		t.Fatal(err)
	}
	resolve := func() error {
		_, _, err := loop.ResolveDraft(ctx, card.CardID, "accepted", spec, work)
		return err
	}
	if err := resolve(); !errors.Is(err, ErrDraftUnavailable) {
		t.Fatalf("empty draft accepted: %v", err)
	}
	if got, err := loop.GetCard(ctx, card.CardID); err != nil || got.Status != "pending" {
		t.Fatalf("empty draft lost: %+v %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(src, "brief.md"), []byte("complete"), 0600); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- resolve() }()
	}
	wins := 0
	for range 2 {
		if err := <-results; err == nil {
			wins++
		} else if !errors.Is(err, ErrCardAlreadyResolved) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatalf("published %d times", wins)
	}
	entries, err := os.ReadDir(filepath.Join(work, "deliverables"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "brief" {
		t.Fatalf("unexpected deliveries: %+v %v", entries, err)
	}
	if got, err := os.ReadFile(filepath.Join(work, "deliverables", "brief", "brief.md")); err != nil || string(got) != "complete" {
		t.Fatalf("bad materialized content %q %v", got, err)
	}
}
