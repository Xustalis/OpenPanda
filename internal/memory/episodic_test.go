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

func TestAppendWorkObservationRecordsOrigin(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)

	ev, err := st.AppendWorkObservation(ctx, WorkObservation{
		Project: "demo",
		Text:    "任务「修构建」成功",
		Kind:    "task.outcome",
		Origin:  OriginUntrusted,
		Session: SessionBackground,
	})
	if err != nil {
		t.Fatalf("AppendWorkObservation: %v", err)
	}
	var origin, session, subject, scope string
	if err := db.QueryRowContext(ctx,
		`SELECT origin_class, session_kind, subject, scope FROM memory_events WHERE event_id = ?`, ev.EventID).
		Scan(&origin, &session, &subject, &scope); err != nil {
		t.Fatalf("read columns: %v", err)
	}
	if origin != "untrusted" || session != "background" || subject != "self" || scope != "project:demo" {
		t.Errorf("columns = %q/%q/%q/%q", origin, session, subject, scope)
	}

	// An untrusted observation must not appear in any curated file.
	v := NewVault(t.TempDir())
	if err := v.EnsureScaffold(); err != nil {
		t.Fatal(err)
	}
	files, err := v.CuratedFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range files {
		raw, rerr := os.ReadFile(filepath.Join(v.Root(), filepath.FromSlash(rel)))
		if rerr != nil {
			continue
		}
		if strings.Contains(string(raw), "修构建") {
			t.Errorf("untrusted observation leaked into curated file %s", rel)
		}
	}

	if _, err := st.AppendWorkObservation(ctx, WorkObservation{Text: "   "}); err != nil {
		t.Errorf("empty observation should be a no-op, got %v", err)
	}
}

func TestRenderDailyNoteFromEvents(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	for _, obs := range []WorkObservation{
		{Text: "修好了构建脚本", Origin: OriginAgent, Session: SessionInteractive},
		{Text: "任务「发布」失败", Origin: OriginUntrusted, Session: SessionBackground},
		{Text: "读了你的笔记", Origin: OriginOwner, Session: SessionInteractive},
	} {
		if _, err := st.AppendWorkObservation(ctx, obs); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	day := time.Now()
	path, err := st.RenderDailyNote(ctx, v, day)
	if err != nil {
		t.Fatalf("RenderDailyNote: %v", err)
	}
	want := filepath.Join(v.Root(), "episodes", "daily", day.Format("2006-01-02")+".md")
	if path != want {
		t.Fatalf("note path = %q, want %q", path, want)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read note: %v", err)
	}
	body := string(raw)
	for _, want := range []string{"[agent] 修好了构建脚本", "[untrusted] 任务「发布」失败", "[owner] 读了你的笔记"} {
		if !strings.Contains(body, want) {
			t.Errorf("note is missing %q:\n%s", want, body)
		}
	}
}

func TestRenderDailyNoteIsIdempotent(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())

	if _, err := st.AppendWorkObservation(ctx, WorkObservation{Text: "一次观察", Origin: OriginAgent}); err != nil {
		t.Fatal(err)
	}
	day := time.Now()
	path, err := st.RenderDailyNote(ctx, v, day)
	if err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenderDailyNote(ctx, v, day); err != nil {
		t.Fatalf("second render: %v", err)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Errorf("second render changed the note:\n%q\n%q", first, second)
	}
}
