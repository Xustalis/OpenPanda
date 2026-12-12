// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestBootstrapInjectionBySubject(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	mustEntry(t, st, "user", "user.style.language", "Always answer in Chinese.")
	mustEntry(t, st, "user", "user.style.verbosity", "Prefer concise answers.")
	if _, err := st.UpsertEntry(ctx, Entry{
		Subject: "self", AttrKey: "self.work.ci", Content: "HIGH_IMPORTANCE_SELF_NOTE",
		Status: EntryStatusActive, Importance: 9,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertEntry(ctx, Entry{
		Subject: "self", AttrKey: "self.work.low", Content: "LOW_IMPORTANCE_SELF_NOTE",
		Status: EntryStatusActive, Importance: 1,
	}); err != nil {
		t.Fatal(err)
	}
	mustEntry(t, st, "world", "world.os", "The home server runs Debian.")
	mustEntry(t, st, "project:demo", "project:demo.build", "Build with make gate.")
	mustEntry(t, st, "project:other", "project:other.build", "OTHER_PROJECT_SECRET_BUILD")

	block, err := BuildBootstrap(ctx, st, "demo", now)
	if err != nil {
		t.Fatalf("BuildBootstrap: %v", err)
	}
	for _, want := range []string{
		"Always answer in Chinese.", "Prefer concise answers.",
		"The home server runs Debian.", "Build with make gate.",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("bootstrap is missing %q", want)
		}
	}
	if strings.Contains(block, "OTHER_PROJECT_SECRET_BUILD") {
		t.Error("a sibling project's entry leaked into the bootstrap")
	}
	if !strings.Contains(block, "HIGH_IMPORTANCE_SELF_NOTE") {
		t.Error("the important self entry is missing")
	}
	if strings.Index(block, "HIGH_IMPORTANCE_SELF_NOTE") > strings.Index(block, "LOW_IMPORTANCE_SELF_NOTE") {
		t.Error("self entries must be ordered by importance")
	}
	if !strings.Contains(block, "<user_directives") {
		t.Error("user directives must be their own block, not fenced as data")
	}
	if !strings.Contains(block, "<memory_data>") {
		t.Error("self/world/project content must be fenced as data")
	}
}

func TestBootstrapNeverInjectsEpisodic(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	if _, err := st.AppendWorkObservation(ctx, WorkObservation{
		Text: "EPISODIC_OBSERVATION_TEXT", Origin: OriginAgent, Session: SessionInteractive,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordEpisode(ctx, Episode{Granularity: "capture", Summary: "EPISODIC_CAPTURE_TEXT"}); err != nil {
		t.Fatal(err)
	}

	block, err := BuildBootstrap(ctx, st, "", now)
	if err != nil {
		t.Fatalf("BuildBootstrap: %v", err)
	}
	if strings.Contains(block, "EPISODIC_OBSERVATION_TEXT") || strings.Contains(block, "EPISODIC_CAPTURE_TEXT") {
		t.Fatalf("the episodic tier leaked into the bootstrap:\n%s", block)
	}
}

func TestBootstrapSkipsSuperseded(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	mustEntry(t, st, "user", "user.style.language", "Always answer in Chinese.")
	mustEntry(t, st, "user", "user.style.language", "Always answer in English.")

	block, err := BuildBootstrap(ctx, st, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(block, "Chinese") {
		t.Errorf("the superseded directive is still injected:\n%s", block)
	}
	if !strings.Contains(block, "English") {
		t.Errorf("the active directive is missing:\n%s", block)
	}
}

func TestBootstrapRespectsBudgets(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	filler := strings.Repeat("x", 120)
	for i := 0; i < 40; i++ {
		if _, err := st.UpsertEntry(ctx, Entry{
			Subject: "self", AttrKey: "self.filler." + itoa(i), Content: filler, Status: EntryStatusActive,
		}); err != nil {
			t.Fatal(err)
		}
	}
	block, err := BuildBootstrap(ctx, st, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(block, filler); n >= 40 {
		t.Fatalf("all %d self entries were injected; the byte budget is not enforced", n)
	}
	if n := strings.Count(block, filler); n == 0 {
		t.Fatal("the budget dropped every self entry")
	}
}
