// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func graphEntry(t *testing.T, st *LongTermStore, e Entry) Entry {
	t.Helper()
	stored, err := st.UpsertEntry(context.Background(), e)
	if err != nil {
		t.Fatalf("upsert %s/%s: %v", e.Subject, e.AttrKey, err)
	}
	return stored
}

func entryIDs(entries []Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.EntryID)
	}
	return out
}

func containsID(entries []Entry, id string) bool {
	for _, e := range entries {
		if e.EntryID == id {
			return true
		}
	}
	return false
}

func TestRelatedEntriesOneHop(t *testing.T) {
	st := NewLongTermStore(testdb.Open(t))
	ctx := context.Background()
	seed := graphEntry(t, st, Entry{
		Subject: "self", Category: "work", AttrKey: "self.work.ci_fix", Content: "修 CI 前先跑 make gate",
		Status: EntryStatusActive, SourceIDs: []string{"ev-1", "ev-2"},
	})
	shared := graphEntry(t, st, Entry{
		Subject: "self", Category: "work", AttrKey: "self.work.dep_bump", Content: "升级依赖前先看 changelog",
		Status: EntryStatusActive, SourceIDs: []string{"ev-2", "ev-3"},
	})
	graphEntry(t, st, Entry{
		Subject: "world", Category: "environment", AttrKey: "environment.os", Content: "服务器是 Debian",
		Status: EntryStatusActive, SourceIDs: []string{"ev-9"},
	})

	got, err := st.RelatedEntries(ctx, []string{seed.EntryID}, 5, time.Now())
	if err != nil {
		t.Fatalf("RelatedEntries: %v", err)
	}
	if len(got) != 1 || got[0].EntryID != shared.EntryID {
		t.Fatalf("related = %v, want only the entry sharing a source (%s)", entryIDs(got), shared.EntryID)
	}
}

func TestRelatedEntriesExcludesSeedsAndSuperseded(t *testing.T) {
	st := NewLongTermStore(testdb.Open(t))
	ctx := context.Background()
	// The seed is the newest value of its key, so the entry it replaced is
	// superseded — and still shares its source.
	old := graphEntry(t, st, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.language", Content: "用英文回答",
		Status: EntryStatusActive, SourceIDs: []string{"ev-1"},
	})
	seed := graphEntry(t, st, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.language", Content: "用中文回答，技术术语保留英文",
		Status: EntryStatusActive, SourceIDs: []string{"ev-1"},
	})
	active := graphEntry(t, st, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.detail", Content: "先给结论",
		Status: EntryStatusActive, SourceIDs: []string{"ev-1"},
	})

	got, err := st.RelatedEntries(ctx, []string{seed.EntryID}, 10, time.Now())
	if err != nil {
		t.Fatalf("RelatedEntries: %v", err)
	}
	if containsID(got, seed.EntryID) {
		t.Errorf("the seed itself is in the result: %v", entryIDs(got))
	}
	if containsID(got, old.EntryID) {
		t.Errorf("a superseded entry is in the result: %v", entryIDs(got))
	}
	if !containsID(got, active.EntryID) {
		t.Errorf("the active neighbour is missing: %v", entryIDs(got))
	}

	// An unknown or superseded seed yields nothing rather than an error.
	if got, err := st.RelatedEntries(ctx, []string{old.EntryID, "ent-missing"}, 10, time.Now()); err != nil || len(got) != 0 {
		t.Fatalf("superseded/unknown seeds = %v, %v", entryIDs(got), err)
	}
}

func TestRelatedEntriesRespectsLimit(t *testing.T) {
	st := NewLongTermStore(testdb.Open(t))
	ctx := context.Background()
	day := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	seed := graphEntry(t, st, Entry{
		Subject: "project:demo", Category: "project", AttrKey: "demo.build.command", Content: "构建命令",
		Status: EntryStatusActive, ObservedAt: day.Unix(), SourceIDs: []string{"ev-seed"},
	})
	var prefix, shared, sameDay []string
	for i := 0; i < 5; i++ {
		prefix = append(prefix, graphEntry(t, st, Entry{
			Subject: "project:demo", Category: "project", AttrKey: fmt.Sprintf("demo.build.step%d", i),
			Content: fmt.Sprintf("构建步骤 %d", i), Status: EntryStatusActive,
		}).EntryID)
		shared = append(shared, graphEntry(t, st, Entry{
			Subject: "world", Category: "convention", AttrKey: fmt.Sprintf("convention.shared%d", i),
			Content: fmt.Sprintf("共享来源约定 %d", i), Status: EntryStatusActive, SourceIDs: []string{"ev-seed"},
		}).EntryID)
	}
	for i := 0; i < 10; i++ {
		sameDay = append(sameDay, graphEntry(t, st, Entry{
			Subject: "project:demo", Category: "project", AttrKey: fmt.Sprintf("demo.note%d", i),
			Content: fmt.Sprintf("当天笔记 %d", i), Status: EntryStatusActive, ObservedAt: day.Add(time.Duration(i) * time.Hour).Unix(),
		}).EntryID)
	}

	all, err := st.RelatedEntries(ctx, []string{seed.EntryID}, 20, time.Now())
	if err != nil {
		t.Fatalf("RelatedEntries: %v", err)
	}
	if len(all) != 20 {
		t.Fatalf("neighbours = %d, want 20", len(all))
	}
	for i, id := range entryIDs(all) {
		switch {
		case i < 5:
			if !inList(id, prefix) {
				t.Fatalf("rank %d = %s, want a same-key-prefix neighbour (weight 1.0)", i, id)
			}
		case i < 10:
			if !inList(id, shared) {
				t.Fatalf("rank %d = %s, want a shared-source neighbour (weight 0.8)", i, id)
			}
		default:
			if !inList(id, sameDay) {
				t.Fatalf("rank %d = %s, want a same-day neighbour (weight 0.4)", i, id)
			}
		}
	}

	limited, err := st.RelatedEntries(ctx, []string{seed.EntryID}, 8, time.Now())
	if err != nil {
		t.Fatalf("RelatedEntries: %v", err)
	}
	if len(limited) != 8 {
		t.Fatalf("limited = %d, want 8", len(limited))
	}
	for i, id := range entryIDs(limited) {
		if i < 5 && !inList(id, prefix) {
			t.Fatalf("limited rank %d = %s, want the strongest neighbours first", i, id)
		}
	}
}

func inList(id string, ids []string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func TestRelatedEntriesNoCycles(t *testing.T) {
	st := NewLongTermStore(testdb.Open(t))
	ctx := context.Background()
	a := graphEntry(t, st, Entry{
		Subject: "self", Category: "work", AttrKey: "self.work.a", Content: "经验 A",
		Status: EntryStatusActive, SourceIDs: []string{"ev-1"},
	})
	b := graphEntry(t, st, Entry{
		Subject: "self", Category: "work", AttrKey: "self.work.b", Content: "经验 B",
		Status: EntryStatusActive, SourceIDs: []string{"ev-1"},
	})

	fromA, err := st.RelatedEntries(ctx, []string{a.EntryID}, 10, time.Now())
	if err != nil {
		t.Fatalf("RelatedEntries: %v", err)
	}
	if len(fromA) != 1 || fromA[0].EntryID != b.EntryID {
		t.Fatalf("from A = %v, want B exactly once", entryIDs(fromA))
	}
	fromB, err := st.RelatedEntries(ctx, []string{b.EntryID}, 10, time.Now())
	if err != nil || len(fromB) != 1 || fromB[0].EntryID != a.EntryID {
		t.Fatalf("from B = %v, %v; want A exactly once", entryIDs(fromB), err)
	}
	both, err := st.RelatedEntries(ctx, []string{a.EntryID, b.EntryID}, 10, time.Now())
	if err != nil || len(both) != 0 {
		t.Fatalf("from both = %v, %v; want nothing (each is a seed)", entryIDs(both), err)
	}
	// A seed repeated in the list does not duplicate its neighbours either.
	dup, err := st.RelatedEntries(ctx, []string{a.EntryID, a.EntryID}, 10, time.Now())
	if err != nil || len(dup) != 1 {
		t.Fatalf("repeated seed = %v, %v; want B once", entryIDs(dup), err)
	}
}
