// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestJournalWritesOutsideVault(t *testing.T) {
	root := t.TempDir()
	vaultRoot := filepath.Join(root, "vault")
	journalRoot := filepath.Join(root, "data", "journal")
	_ = os.MkdirAll(vaultRoot, 0o700)

	js := NewJournalStore(journalRoot)
	p, err := js.WriteDaily(context.Background(), "2026-12-12", "今天陪用户梳理了架构，整体节奏很稳。")
	if err != nil {
		t.Fatalf("WriteDaily: %v", err)
	}
	if filepath.Dir(p) != filepath.Join(journalRoot, "daily") {
		t.Fatalf("unexpected journal path %s", p)
	}

	_, stamps, err := ScanVaultManifest(vaultRoot, nil)
	if err != nil {
		t.Fatalf("ScanVaultManifest: %v", err)
	}
	if len(stamps) != 0 {
		t.Fatalf("vault manifest must not contain local journal files, got %+v", stamps)
	}
}

func TestJournalRollUpMonth(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data", "journal")
	js := NewJournalStore(root).WithRetention("compress")
	ctx := context.Background()

	for day := 1; day <= 30; day++ {
		dayKey := fmt.Sprintf("2026-11-%02d", day)
		if _, err := js.WriteDaily(ctx, dayKey, fmt.Sprintf("Day %d notes.", day)); err != nil {
			t.Fatalf("WriteDaily %s: %v", dayKey, err)
		}
	}

	monthlyPath, err := js.RollUp(ctx, "month")
	if err != nil {
		t.Fatalf("RollUp month: %v", err)
	}
	if _, err := os.Stat(monthlyPath); err != nil {
		t.Fatalf("monthly file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "archive", "2026-11.tar.gz")); err != nil {
		t.Fatalf("compressed daily archive missing: %v", err)
	}
	remaining, _ := js.List("daily")
	if len(remaining) != 0 {
		t.Fatalf("compress retention should archive and clear rolled-up dailies, left %d", len(remaining))
	}
}

func TestJournalRollUpYear(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data", "journal")
	js := NewJournalStore(root)
	ctx := context.Background()

	monthlyDir := filepath.Join(root, "monthly")
	_ = os.MkdirAll(monthlyDir, 0o700)
	for m := 1; m <= 12; m++ {
		p := filepath.Join(monthlyDir, fmt.Sprintf("2026-%02d.md", m))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("# 2026-%02d\nSummary %d\n", m, m)), 0o600); err != nil {
			t.Fatalf("write monthly: %v", err)
		}
	}

	yearlyPath, err := js.RollUp(ctx, "year")
	if err != nil {
		t.Fatalf("RollUp year: %v", err)
	}
	if _, err := os.Stat(yearlyPath); err != nil {
		t.Fatalf("yearly file missing: %v", err)
	}
}

func TestJournalRetentionPrune(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data", "journal")
	js := NewJournalStore(root).WithRetention("prune")
	ctx := context.Background()

	_, _ = js.WriteDaily(ctx, "2026-10-01", "Oct 1")
	_, _ = js.WriteDaily(ctx, "2026-10-02", "Oct 2")

	monthlyPath, err := js.RollUp(ctx, "month")
	if err != nil {
		t.Fatalf("RollUp prune: %v", err)
	}
	if _, err := os.Stat(monthlyPath); err != nil {
		t.Fatalf("monthly file missing: %v", err)
	}
	remaining, _ := js.List("daily")
	if len(remaining) != 0 {
		t.Fatalf("prune retention should remove old dailies, left %d", len(remaining))
	}
	if _, err := os.Stat(filepath.Join(root, "archive", "2026-10.tar.gz")); err == nil {
		t.Fatalf("prune retention must not create archive tarball")
	}
}

func TestJournalNeverReplicated(t *testing.T) {
	vaultRoot := t.TempDir()
	// Misconfigured journal placed inside vault/journal/ must still be skipped by ScanVaultManifest.
	js := NewJournalStore(filepath.Join(vaultRoot, "journal"))
	if _, err := js.WriteDaily(context.Background(), "2026-12-13", "Private personal reflection"); err != nil {
		t.Fatalf("WriteDaily: %v", err)
	}

	_, stamps, err := ScanVaultManifest(vaultRoot, nil)
	if err != nil {
		t.Fatalf("ScanVaultManifest: %v", err)
	}
	for k := range stamps {
		t.Fatalf("journal file %q leaked into ScanVaultManifest", k)
	}
}

// TestJournalRollUpTakesOldestMonthFirst: List is newest-first, so rolling up
// dailies[0] distilled the month still being written and archived its days out
// from under it. The oldest month goes first.
func TestJournalRollUpTakesOldestMonthFirst(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data", "journal")
	js := NewJournalStore(root).WithRetention("keep")
	ctx := context.Background()

	for _, day := range []string{"2026-10-05", "2026-11-05", "2026-12-05"} {
		if _, err := js.WriteDaily(ctx, day, fmt.Sprintf("%s notes.", day)); err != nil {
			t.Fatalf("WriteDaily %s: %v", day, err)
		}
	}

	monthly, err := js.RollUp(ctx, "month")
	if err != nil {
		t.Fatalf("RollUp month: %v", err)
	}
	if filepath.Base(monthly) != "2026-10.md" {
		t.Fatalf("rolled up %s, want the oldest month 2026-10", filepath.Base(monthly))
	}
	// keep retention: nothing is deleted, and the newer months are untouched.
	dailies, _ := js.List("daily")
	if len(dailies) != 3 {
		t.Fatalf("keep retention must leave every daily in place, left %d", len(dailies))
	}

	// A month that already has a monthly file is done: a second roll-up must
	// not re-distill it or touch the newer months.
	again, err := js.RollUp(ctx, "month")
	if err != nil {
		t.Fatalf("second RollUp: %v", err)
	}
	if filepath.Base(again) != "2026-10.md" {
		t.Fatalf("second roll-up wrote %s, want the existing 2026-10", filepath.Base(again))
	}
	if _, err := os.Stat(filepath.Join(root, "monthly", "2026-11.md")); !os.IsNotExist(err) {
		t.Fatalf("second roll-up must not distill the next month yet: %v", err)
	}
}

// TestJournalArchiveIsNotClobbered: a month archived twice (a retry after a
// failed monthly write, or days written after an earlier roll-up) must keep
// the days the archive already holds.
func TestJournalArchiveIsNotClobbered(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data", "journal")
	js := NewJournalStore(root).WithRetention("compress")
	ctx := context.Background()

	for _, day := range []string{"2026-11-01", "2026-11-02"} {
		if _, err := js.WriteDaily(ctx, day, fmt.Sprintf("%s body.", day)); err != nil {
			t.Fatalf("WriteDaily %s: %v", day, err)
		}
	}
	if err := js.compressEntries("2026-11", mustList(t, js, "daily")); err != nil {
		t.Fatalf("first compress: %v", err)
	}
	for _, m := range mustList(t, js, "daily") {
		_ = os.Remove(m.Path)
	}

	if _, err := js.WriteDaily(ctx, "2026-11-03", "2026-11-03 body."); err != nil {
		t.Fatalf("WriteDaily: %v", err)
	}
	if err := js.compressEntries("2026-11", mustList(t, js, "daily")); err != nil {
		t.Fatalf("second compress: %v", err)
	}

	entries, err := readArchiveEntries(filepath.Join(root, "archive", "2026-11.tar.gz"))
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	got := map[string]bool{}
	for _, e := range entries {
		got[e.PeriodKey] = true
	}
	for _, day := range []string{"2026-11-01", "2026-11-02", "2026-11-03"} {
		if !got[day] {
			t.Fatalf("archive lost %s: %v", day, got)
		}
	}
}

func mustList(t *testing.T, js *JournalStore, granularity string) []JournalEntry {
	t.Helper()
	list, err := js.List(granularity)
	if err != nil {
		t.Fatalf("List %s: %v", granularity, err)
	}
	return list
}
