// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func shareFixture(t *testing.T, origin string) (*CalendarStore, context.Context) {
	t.Helper()
	db := testdb.Open(t)
	return NewCalendarStore(db).WithOrigin(origin), context.Background()
}

// sharedRow builds the wire shape a peer states: every field the receiver
// validates is present, so a rejection in a test names the field under test.
func sharedRow(id, title string, start time.Time, revision int64) CalendarEvent {
	return CalendarEvent{
		EventID: id, Title: title, StartAt: start, EndAt: start.Add(time.Hour), Revision: revision,
		Kind: CalendarKindHumanBlock, NodeKind: NodeKindEvent, Status: "active", PrepState: "pending",
	}
}

func syntheticPhone() string { return "1" + "3" + strings.Repeat("0", 9) }

func TestAuthoredRowsStatesOnlyOwnRowsAndOrdinaryText(t *testing.T) {
	cs, ctx := shareFixture(t, "node-a")
	now := time.Now().UTC()
	if _, _, err := cs.SaveSchedule(ctx, []CalendarEvent{
		{Title: "出发去比赛", StartAt: now.Add(2 * time.Hour), EndAt: now.Add(3 * time.Hour)},
		{Title: "验证码 123456 登录", StartAt: now.Add(4 * time.Hour), EndAt: now.Add(5 * time.Hour)},
		{Title: "联系 " + syntheticPhone(), StartAt: now.Add(6 * time.Hour), EndAt: now.Add(7 * time.Hour)},
	}, "bnd-1", "node-a"); err != nil {
		t.Fatalf("save: %v", err)
	}
	// A row this node received from a peer is that peer's statement, not ours.
	foreign := sharedRow("cal-foreign", "同行设备的日程", now.Add(8*time.Hour), 1)
	if err := cs.ApplyShared(ctx, "node-b", foreign); err != nil {
		t.Fatalf("apply shared: %v", err)
	}

	rows, complete, err := cs.AuthoredRows(ctx, "node-a")
	if err != nil || !complete {
		t.Fatalf("authored rows: complete=%v err=%v", complete, err)
	}
	if len(rows) != 1 || rows[0].Title != "出发去比赛" {
		t.Fatalf("only the ordinary own row may be stated, got %+v", rows)
	}
}

func TestApplySharedKeepsHigherRevisionAndRejectsMalformed(t *testing.T) {
	cs, ctx := shareFixture(t, "node-a")
	now := time.Now().UTC()
	base := sharedRow("cal-base", "出发去比赛", now.Add(2*time.Hour), 2)

	if err := cs.ApplyShared(ctx, "node-b", base); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// An equal revision never overwrites the local row.
	same := base
	same.Title = "别的标题"
	if err := cs.ApplyShared(ctx, "node-b", same); err != nil {
		t.Fatalf("apply equal: %v", err)
	}
	got, err := cs.ListRange(ctx, now, now.Add(4*time.Hour))
	if err != nil || len(got) != 1 || got[0].Title != "出发去比赛" {
		t.Fatalf("equal revision must keep the local row: %+v %v", got, err)
	}
	// A strictly higher revision is the peer's newer statement.
	newer := base
	newer.Revision, newer.Title = 3, "改到下午"
	if err := cs.ApplyShared(ctx, "node-b", newer); err != nil {
		t.Fatalf("apply newer: %v", err)
	}
	if got, _ = cs.ListRange(ctx, now, now.Add(4*time.Hour)); len(got) != 1 || got[0].Title != "改到下午" || got[0].Revision != 3 {
		t.Fatalf("higher revision must win: %+v", got)
	}

	for name, bad := range map[string]CalendarEvent{
		"secret title":  {Title: "token sk-" + strings.Repeat("a", 20)},
		"empty title":   {},
		"unknown kind":  {Title: "x", Kind: "weird"},
		"zero revision": {Title: "x"},
		"end before":    {Title: "x", EndAt: now.Add(time.Hour)},
		"far future":    {Title: "x", StartAt: now.Add(4 * 365 * 24 * time.Hour)},
		"long title":    {Title: strings.Repeat("长", maxSharedTitle+1)},
	} {
		if name == "far future" {
			bad.StartAt, bad.EndAt = now.Add(4*365*24*time.Hour), now.Add(4*365*24*time.Hour+time.Hour)
		} else {
			bad.StartAt, bad.EndAt = now.Add(time.Hour), now.Add(2*time.Hour)
		}
		bad.EventID, bad.Revision = "cal-"+name, 1
		if bad.Kind == "" {
			bad.Kind = CalendarKindHumanBlock
		}
		bad.NodeKind, bad.Status, bad.PrepState = NodeKindEvent, "active", "pending"
		if name == "end before" {
			bad.EndAt = now.Add(30 * time.Minute)
		}
		if name == "zero revision" {
			bad.Revision = 0
		}
		if err := cs.ApplyShared(ctx, "node-b", bad); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
	}
	if err := cs.ApplyShared(ctx, "", base); err == nil {
		t.Fatalf("a row without an origin must be rejected")
	}
}

func TestPruneOriginRemovesOnlyUnlistedRowsOfThatOrigin(t *testing.T) {
	cs, ctx := shareFixture(t, "node-a")
	now := time.Now().UTC()
	for _, id := range []string{"cal-keep", "cal-drop"} {
		if err := cs.ApplyShared(ctx, "node-b", sharedRow(id, "同行日程 "+id, now.Add(time.Hour), 1)); err != nil {
			t.Fatalf("apply %s: %v", id, err)
		}
	}
	if err := cs.ApplyShared(ctx, "node-c", sharedRow("cal-other", "另一台设备", now.Add(time.Hour), 1)); err != nil {
		t.Fatalf("apply other: %v", err)
	}
	own, _, err := cs.SaveSchedule(ctx, []CalendarEvent{{Title: "本机日程", StartAt: now.Add(3 * time.Hour), EndAt: now.Add(4 * time.Hour)}}, "bnd-own", "node-a")
	if err != nil || len(own) != 1 {
		t.Fatalf("save own: %v", err)
	}

	n, err := cs.PruneOrigin(ctx, "node-b", []string{"cal-keep"})
	if err != nil || n != 1 {
		t.Fatalf("prune: n=%d err=%v", n, err)
	}
	rows, err := cs.ListRange(ctx, now, now.Add(5*time.Hour))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	titles := map[string]bool{}
	for _, ev := range rows {
		titles[ev.EventID] = true
	}
	if titles["cal-drop"] || !titles["cal-keep"] || !titles["cal-other"] || !titles[own[0].EventID] {
		t.Fatalf("prune touched the wrong rows: %v", titles)
	}
}

func TestCalendarStatementOmitsProtectedAndLocalData(t *testing.T) {
	cs, ctx := shareFixture(t, "node-a")
	now := time.Now().UTC()
	for _, id := range []string{"ordinary", "protected", "local", "agent", "hidden"} {
		ev := sharedRow(id, "meet up", now.Add(time.Hour), 1)
		ev.BundleID, ev.OwnerPeerID = id, "node-a"
		if id == "agent" {
			ev.Kind = CalendarKindAgentBlock
		}
		if id == "hidden" {
			ev.Title = "meet at private workshop"
		}
		store := cs
		if id == "local" {
			store = NewCalendarStore(cs.db)
		}
		if _, err := store.Upsert(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cs.db.ExecContext(ctx, "UPDATE calendar_events SET prep_summary='private workshop',prep_state='done'"); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.NewLongTermStore(cs.db).UpsertEntry(ctx, memory.Entry{Subject: "user", Content: "private workshop", Visibility: memory.VisibilityPrivate, BundleID: "protected"}); err != nil {
		t.Fatal(err)
	}
	rows, complete, err := cs.AuthoredRows(ctx, "node-a")
	if err != nil || !complete || len(rows) != 1 || rows[0].EventID != "ordinary" || rows[0].PrepSummary != "" || rows[0].PrepState != "pending" {
		t.Fatalf("outbound calendar: %+v complete=%v err=%v", rows, complete, err)
	}
	rows[0].PrepSummary = "other appointment"
	if err := cs.ApplyShared(ctx, "node-b", rows[0]); err == nil {
		t.Fatal("accepted preparation text")
	}
}
