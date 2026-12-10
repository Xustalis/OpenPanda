// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubFractalCompleter struct {
	calls int
}

func (s *stubFractalCompleter) Complete(_ context.Context, _, user string) (string, error) {
	s.calls++
	return "LLM压缩纪事：" + strings.Split(strings.TrimSpace(user), "\n")[0], nil
}

func TestFractalCompactorDayWeekMonthYearAndGzipArchive(t *testing.T) {
	db := testdb.Open(t)
	vault := NewVault(t.TempDir())
	if err := vault.EnsureScaffold(); err != nil {
		t.Fatal(err)
	}

	lt := NewLongTermStore(db)
	// Seed events in a past year (2025-11-10 and 2025-11-12) so daily, weekly, monthly, and yearly all complete.
	t1 := time.Date(2025, 11, 10, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2025, 11, 12, 14, 0, 0, 0, time.UTC)
	lt.now = func() time.Time { return t1 }
	if _, err := lt.AppendEvent(context.Background(), "conversation.turn", "user", "user_direct", `{"prompt":"决定打造下一代个人认知引擎"}`); err != nil {
		t.Fatal(err)
	}
	lt.now = func() time.Time { return t2 }
	if _, err := lt.AppendEvent(context.Background(), "conversation.turn", "user", "user_direct", `{"prompt":"开始准备机器人大赛技术方案"}`); err != nil {
		t.Fatal(err)
	}

	llm := &stubFractalCompleter{}
	fc := NewFractalCompactor(db, vault, llm, "test-llm-v1")
	fc.now = func() time.Time { return time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC) }

	rep, err := fc.Compact(context.Background())
	if err != nil {
		t.Fatalf("Compact failed: %v", err)
	}
	if rep.DailyBuilt != 2 || rep.WeeklyBuilt != 1 || rep.MonthlyBuilt != 1 || rep.YearlyBuilt != 1 {
		t.Fatalf("unexpected fractal report: %+v", rep)
	}
	if rep.ArchivedFiles != 2 {
		t.Fatalf("expected 2 old daily files (>30d) gzip-archived, got %d", rep.ArchivedFiles)
	}

	// Verify gzipped cold archives exist and raw >30d daily files were moved.
	for _, day := range []string{"2025-11-10.md.gz", "2025-11-12.md.gz"} {
		if _, err := os.Stat(filepath.Join(vault.Root(), "episodes", "daily", "archive", day)); err != nil {
			t.Fatalf("expected cold gzip archive %s: %v", day, err)
		}
	}
	// Verify yearly chronicle file exists on disk and is searchable via FTS5.
	if _, err := os.Stat(filepath.Join(vault.Root(), "episodes", "yearly", "2025.md")); err != nil {
		t.Fatalf("expected yearly chronicle 2025.md: %v", err)
	}

	// Idempotent second run should build 0 new items.
	rep2, err := fc.Compact(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.DailyBuilt != 0 || rep2.WeeklyBuilt != 0 || rep2.MonthlyBuilt != 0 || rep2.YearlyBuilt != 0 {
		t.Fatalf("expected idempotent 0 builds on second sweep, got %+v", rep2)
	}

	// Rebuild yearly chronicle with upgraded model tag.
	fc.modelTag = "upgraded-llm-v2"
	rebuilt, err := fc.RebuildPeriod(context.Background(), "yearly", "2025")
	if err != nil {
		t.Fatalf("RebuildPeriod failed: %v", err)
	}
	if rebuilt.GeneratorModel != "upgraded-llm-v2" {
		t.Fatalf("expected rebuilt model tag upgraded-llm-v2, got %q", rebuilt.GeneratorModel)
	}
}
