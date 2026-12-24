// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestMemFileAddDuplicateIsSkippable(t *testing.T) {
	m := MemFile{Entries: []string{"already here"}}
	if err := m.Add("already here"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("Add duplicate = %v, want ErrDuplicate", err)
	}
}

func TestStripDailyPrefix(t *testing.T) {
	if got := stripDailyPrefix("- 10:04:05 user prefers dark mode"); got != "user prefers dark mode" {
		t.Errorf("stripDailyPrefix = %q", got)
	}
	if got := stripDailyPrefix("  - 10:04:05 x  "); got != "x" {
		t.Errorf("stripDailyPrefix = %q", got)
	}
}

// TestDailyAppendSanitizesNewlines verifies P2-16: an entry with embedded
// newlines collapses to a single log line instead of injecting phantom lines.
func TestDailyAppendSanitizesNewlines(t *testing.T) {
	d := NewDaily(t.TempDir())
	now := time.Date(2026, 8, 15, 10, 0, 0, 0, time.UTC)
	if err := d.Append(now, "line one\nline two\n  line three"); err != nil {
		t.Fatalf("append: %v", err)
	}
	data, err := os.ReadFile(d.PathFor(now))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("entry split into %d lines: %q", len(lines), data)
	}
	if !strings.Contains(lines[0], "line one line two line three") {
		t.Fatalf("sanitized line = %q", lines[0])
	}
}

func TestDreamDiaryAppend(t *testing.T) {
	diary := NewDreamDiary(t.TempDir() + "/DREAMS.md")
	report := ConsolidationReport{Candidates: 3, Promoted: []string{"entry one"}, Rejected: map[string]string{}}
	if err := diary.Append(report, time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := diary.Append(report, time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("second append: %v", err)
	}
	b, err := os.ReadFile(diary.path)
	if err != nil {
		t.Fatalf("read diary: %v", err)
	}
	if !strings.Contains(string(b), "entry one") || !strings.Contains(string(b), "扫描候选：3 条") {
		t.Errorf("diary content wrong: %s", b)
	}
}

// TestDreamDiaryRendersThemes: the REM histogram used to be computed and then
// dropped — the diary section must show it, most frequent theme first.
func TestDreamDiaryRendersThemes(t *testing.T) {
	diary := NewDreamDiary(t.TempDir() + "/DREAMS.md")
	report := ConsolidationReport{
		Candidates: 4,
		Themes:     map[string]int{"巡检": 2, "alpha": 1, "general": 1},
		Rejected:   map[string]string{},
	}
	if err := diary.Append(report, time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("append: %v", err)
	}
	b, err := os.ReadFile(diary.path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if !strings.Contains(got, "主题：巡检×2") {
		t.Errorf("diary missing theme line: %s", got)
	}
}

// TestDreamDiaryTightensExistingLooseMode mirrors the daily-log contract: a
// pre-0600 DREAMS.md and its directory are tightened on the next append.
func TestDreamDiaryTightensExistingLooseMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits are best-effort on Windows")
	}
	dir := t.TempDir()
	path := dir + "/DREAMS.md"
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod file: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}

	diary := NewDreamDiary(path)
	if err := diary.Append(ConsolidationReport{Rejected: map[string]string{}}, time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("append: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("DREAMS.md mode = %o, want 0600", fi.Mode().Perm())
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dream dir mode = %o, want 0700", di.Mode().Perm())
	}
}

// newTestConsolidator builds a consolidator over a fresh database and the given
// vault root, with a fixed clock.
func newTestConsolidator(t *testing.T, vaultRoot string, now func() time.Time) *Consolidator {
	t.Helper()
	c := NewConsolidator(testdb.Open(t), NewVault(vaultRoot), nil, "test")
	if now != nil {
		c.now = now
	}
	return c
}

func TestSchedulerDailyAndIdleGates(t *testing.T) {
	now := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	consolidator := newTestConsolidator(t, t.TempDir(), func() time.Time { return now })

	idle := true
	sched := NewScheduler(consolidator, nil, func() bool { return idle }, time.Hour)

	if ran, err := sched.tick(now); err != nil || !ran {
		t.Fatalf("first tick should run, ran=%v err=%v", ran, err)
	}
	if ran, _ := sched.tick(now.Add(time.Hour)); ran {
		t.Errorf("tick within 24h should not run")
	}
	idle = false
	if ran, _ := sched.tick(now.Add(48 * time.Hour)); ran {
		t.Errorf("tick while busy should not run")
	}
	idle = true
	if ran, err := sched.tick(now.Add(48 * time.Hour)); err != nil || !ran {
		t.Errorf("tick after 24h + idle should run, ran=%v err=%v", ran, err)
	}
}

// TestSchedulerCorruptStateRecovers: a hand-edited/corrupt .dreams stamp used
// to fail every tick forever (parse error → OnError loop). It must read as
// "never ran" so housekeeping keeps working.
func TestSchedulerCorruptStateRecovers(t *testing.T) {
	vaultRoot := t.TempDir()
	consolidator := newTestConsolidator(t, vaultRoot, nil)
	if err := os.MkdirAll(consolidator.StateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(consolidator.StateDir(), "last-deep"), []byte("not-a-timestamp"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 13, 0, 0, 0, 0, time.UTC)
	sched := NewScheduler(consolidator, nil, nil, time.Hour)
	if ran, err := sched.tick(now); err != nil || !ran {
		t.Fatalf("corrupt stamp must recover to a fresh run: ran=%v err=%v", ran, err)
	}
}

func TestSchedulerRecoversPromotionReceiptAfterDiaryFailure(t *testing.T) {
	vaultRoot := t.TempDir()
	now := time.Date(2026, 8, 13, 8, 0, 0, 0, time.UTC)
	consolidator := newTestConsolidator(t, vaultRoot, func() time.Time { return now })
	diaryPath := filepath.Join(vaultRoot, "DREAMS.md")
	if err := os.Mkdir(diaryPath, 0o700); err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(consolidator, NewDreamDiary(diaryPath), nil, time.Hour)
	if ran, err := s.tick(now); err == nil || ran {
		t.Fatalf("diary failure must be reported: ran=%v err=%v", ran, err)
	}
	if _, err := os.Stat(s.statePath("pending-deep.json")); err != nil {
		t.Fatalf("receipt must be pending: %v", err)
	}
	if _, err := os.Stat(s.statePath("last-deep")); !os.IsNotExist(err) {
		t.Fatalf("failed receipt must not stamp complete: %v", err)
	}
	if err := os.Remove(diaryPath); err != nil {
		t.Fatal(err)
	}
	// Simulate a daemon restart; recovery must not rerun the sweep or require idle.
	restarted := NewScheduler(newTestConsolidator(t, vaultRoot, func() time.Time { return now }),
		NewDreamDiary(diaryPath), func() bool { return false }, time.Hour)
	if ran, err := restarted.tick(now.Add(time.Hour)); err != nil || !ran {
		t.Fatalf("receipt recovery: ran=%v err=%v", ran, err)
	}
	data, err := os.ReadFile(diaryPath)
	if err != nil || strings.Count(string(data), "扫描候选") != 1 {
		t.Fatalf("sweep receipt lost or duplicated: %q, %v", data, err)
	}
	if ran, err := restarted.tick(now.Add(2 * time.Hour)); err != nil || ran {
		t.Fatalf("recovered sweep should now be stamped: ran=%v err=%v", ran, err)
	}
	if _, err := os.Stat(s.statePath("pending-deep.json")); !os.IsNotExist(err) {
		t.Fatalf("pending receipt not cleared: %v", err)
	}
}

func TestSchedulerReceiptRetryIsIdempotent(t *testing.T) {
	vaultRoot := t.TempDir()
	now := time.Date(2026, 8, 13, 8, 0, 0, 0, time.UTC)
	diary := NewDreamDiary(filepath.Join(vaultRoot, "DREAMS.md"))
	s := NewScheduler(newTestConsolidator(t, vaultRoot, func() time.Time { return now }), diary, nil, time.Hour)
	report := ConsolidationReport{Candidates: 1, Promoted: []string{"durable fact"}, Rejected: map[string]string{}}
	if err := s.writePending(pendingDream{At: now, Report: report}); err != nil {
		t.Fatal(err)
	}
	if err := diary.AppendSweep(report, now); err != nil {
		t.Fatal(err)
	}
	if ran, err := s.tick(now.Add(time.Hour)); err != nil || !ran {
		t.Fatalf("recover after diary commit: ran=%v err=%v", ran, err)
	}
	data, err := os.ReadFile(diary.path)
	if err != nil || strings.Count(string(data), "durable fact") != 1 {
		t.Fatalf("retry duplicated diary: %q, %v", data, err)
	}
}

func TestSchedulersShareDeepStampAcrossInstances(t *testing.T) {
	vaultRoot := t.TempDir()
	now := time.Date(2026, 8, 13, 8, 0, 0, 0, time.UTC)
	diary := NewDreamDiary(filepath.Join(vaultRoot, "DREAMS.md"))
	first := NewScheduler(newTestConsolidator(t, vaultRoot, func() time.Time { return now }), diary, nil, time.Hour)
	second := NewScheduler(newTestConsolidator(t, vaultRoot, func() time.Time { return now }), diary, nil, time.Hour)
	type result struct {
		ran bool
		err error
	}
	out := make(chan result, 2)
	go func() { ran, err := first.tick(now); out <- result{ran, err} }()
	go func() { ran, err := second.tick(now); out <- result{ran, err} }()
	count := 0
	for range 2 {
		v := <-out
		if v.err != nil {
			t.Fatal(v.err)
		}
		if v.ran {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("two schedulers ran %d sweeps, want one", count)
	}
}
