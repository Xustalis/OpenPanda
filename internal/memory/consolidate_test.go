// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

type stubConsolidator struct {
	calls int
	fn    func(system, user string) (string, error)
}

func (s *stubConsolidator) Complete(_ context.Context, system, user string) (string, error) {
	s.calls++
	return s.fn(system, user)
}

// planJSON renders a consolidation plan for one file.
func planJSON(path, content string) string {
	b, _ := json.Marshal(map[string]any{"files": []map[string]string{{"path": path, "content": content}}})
	return string(b)
}

func userFileWith(entries ...string) string {
	return "---\nkind: profile/user\n---\n# USER\n\n" + strings.Join(entries, "\n") + "\n"
}

func entryLine(subject, key, content string) string {
	return FormatEntryLine(Entry{
		Subject:     subject,
		AttrKey:     key,
		Content:     content,
		Status:      EntryStatusActive,
		OriginClass: string(OriginOwner),
		SourceIDs:   []string{"ev-1"},
	})
}

// seedRecurring writes the same observation on three distinct days.
func seedRecurring(t *testing.T, st *LongTermStore, text string, origin OriginClass, session SessionKind) {
	t.Helper()
	clock := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return clock }
	for i := 0; i < 3; i++ {
		if _, err := st.AppendWorkObservation(context.Background(), WorkObservation{
			Text: text, Origin: origin, Session: session,
		}); err != nil {
			t.Fatalf("seed observation %d: %v", i, err)
		}
		clock = clock.Add(24 * time.Hour)
	}
	st.now = time.Now
}

func TestConsolidatorPromotesTrustedCandidate(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	rewritten := userFileWith(entryLine("user", "user.style.structure", "Always give the conclusion first."))
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", rewritten), nil
	}}
	c := NewConsolidator(db, v, stub, "test-model")
	rep, err := c.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rejected) != 0 {
		t.Fatalf("rejected = %v", rep.Rejected)
	}
	if stub.calls != 1 {
		t.Fatalf("completer calls = %d, want 1", stub.calls)
	}
	if len(rep.Rewritten) != 1 || rep.Rewritten[0] != "profile/USER.md" {
		t.Fatalf("rewritten = %v", rep.Rewritten)
	}
	raw, err := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Always give the conclusion first.") {
		t.Fatalf("curated file not rewritten:\n%s", raw)
	}
	active, err := st.ListEntries(ctx, EntryFilter{Status: EntryStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].AttrKey != "user.style.structure" {
		t.Fatalf("indexed entries = %+v", active)
	}
	if len(rep.Promoted) != 1 {
		t.Fatalf("promoted = %v", rep.Promoted)
	}
}

func TestConsolidatorPromotesSingleExplicitCandidate(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	const text = "偏好候选[style.reply]：回答先给结论"
	if _, err := st.AppendWorkObservation(ctx, WorkObservation{
		Text: text, Kind: "distill.candidate", Origin: OriginAgent, Session: SessionInteractive, Explicit: true,
	}); err != nil {
		t.Fatal(err)
	}
	rewritten := userFileWith(entryLine("user", "user.style.reply", "Always lead with the conclusion."))
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", rewritten), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rejected) != 0 {
		t.Fatalf("explicit single-shot candidate was rejected: %v", rep.Rejected)
	}
	if stub.calls != 1 {
		t.Fatalf("completer calls = %d, want 1", stub.calls)
	}
}

func TestConsolidatorStillRequiresRecurrenceWithoutExplicitMarker(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	const text = "偏好候选[style.reply]：回答先给结论"
	if _, err := st.AppendWorkObservation(ctx, WorkObservation{
		Text: text, Kind: "distill.candidate", Origin: OriginAgent, Session: SessionInteractive,
	}); err != nil {
		t.Fatal(err)
	}
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		t.Fatal("an unmarked single observation must not reach the model")
		return "", nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if rep.Rejected[text] != "insufficient_recurrence" {
		t.Fatalf("rejected = %v", rep.Rejected)
	}
}

func TestConsolidatorRejectsUntrustedStructurally(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "任务「发布」成功", OriginUntrusted, SessionBackground)

	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		t.Fatal("the consolidation model must not be called for untrusted candidates")
		return "", nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if stub.calls != 0 {
		t.Fatalf("completer calls = %d, want 0", stub.calls)
	}
	if rep.Rejected["任务「发布」成功"] != "untrusted_origin" {
		t.Fatalf("rejected = %v", rep.Rejected)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if strings.Contains(string(raw), "发布") {
		t.Fatalf("untrusted candidate reached the curated tier:\n%s", raw)
	}
}

func TestConsolidatorSkipsHeartbeatSessions(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "心跳提示：保持沉默", OriginAgent, SessionHeartbeat)

	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		t.Fatal("heartbeat candidates must never reach the model")
		return "", nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if rep.Rejected["心跳提示：保持沉默"] != "session_kind" {
		t.Fatalf("rejected = %v", rep.Rejected)
	}
}

func TestConsolidatorRejectsRecallLoop(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "self", Category: "work", AttrKey: "self.work.ci_fix",
		Content: "修 CI 前先跑 make gate 再动依赖", Status: EntryStatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE memory_entries SET last_recalled_at = ?`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	seedRecurring(t, st, "修 CI 前先跑 make gate 再动依赖。", OriginAgent, SessionInteractive)

	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		t.Fatal("a recall loop must be rejected before the model")
		return "", nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if rep.Rejected["修 CI 前先跑 make gate 再动依赖。"] != "recall_loop" {
		t.Fatalf("rejected = %v", rep.Rejected)
	}
}

func TestConsolidatorRewriteRespectsCAS(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	userPath := filepath.Join(v.Root(), "profile", "USER.md")
	rewritten := userFileWith(entryLine("user", "user.style.structure", "Always give the conclusion first."))
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		// Someone edits the file in Obsidian while consolidation is thinking.
		if err := os.WriteFile(userPath, []byte("# USER\n\n- 我自己写的笔记。\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return planJSON("profile/USER.md", rewritten), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rewritten) != 0 {
		t.Fatalf("a concurrent edit must not be overwritten: rewritten = %v", rep.Rewritten)
	}
	if len(rep.Appended) != 1 || rep.Appended[0] != "profile/USER.md" {
		t.Fatalf("appended = %v, want the append fallback", rep.Appended)
	}
	raw, _ := os.ReadFile(userPath)
	if !strings.Contains(string(raw), "我自己写的笔记。") {
		t.Fatalf("the external edit was lost:\n%s", raw)
	}
	if !strings.Contains(string(raw), "Always give the conclusion first.") {
		t.Fatalf("the new entry was not appended:\n%s", raw)
	}
}

func TestConsolidatorFallsBackToAppendOnValidationFailure(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.style.verbosity",
		Content: "Prefer concise answers.", Status: EntryStatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	// The rewrite drops every existing entry: the retention floor rejects it.
	losing := userFileWith(entryLine("user", "user.style.structure", "Always give the conclusion first."))
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", losing), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rewritten) != 0 || len(rep.Appended) != 1 {
		t.Fatalf("expected the append fallback, got rewritten=%v appended=%v", rep.Rewritten, rep.Appended)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if !strings.Contains(string(raw), "Prefer concise answers.") {
		t.Fatalf("the existing entry was lost:\n%s", raw)
	}
	if !strings.Contains(string(raw), "Always give the conclusion first.") {
		t.Fatalf("the new entry was not appended:\n%s", raw)
	}
}

func TestConsolidatorWritesPreimageAndDiary(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	rewritten := userFileWith(entryLine("user", "user.style.structure", "Always give the conclusion first."))
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", rewritten), nil
	}}
	c := NewConsolidator(db, v, stub, "test-model").WithDiary(NewDreamDiary(filepath.Join(v.Root(), "DREAMS.md")))
	if _, err := c.Sweep(ctx); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	preimages, _ := filepath.Glob(filepath.Join(v.Root(), ".dreams", "preimages", "USER.md.*.md"))
	if len(preimages) != 1 {
		t.Fatalf("preimages = %v, want one", preimages)
	}
	diary, err := os.ReadFile(filepath.Join(v.Root(), "DREAMS.md"))
	if err != nil {
		t.Fatalf("read diary: %v", err)
	}
	if !strings.Contains(string(diary), "profile/USER.md") {
		t.Fatalf("diary does not mention the rewrite:\n%s", diary)
	}
}

// Work the assistant did on its own is not evidence of what the user wants:
// a candidate whose every event comes from a background or subagent run needs
// an event showing the user acted on its result.
func TestConsolidatorRejectsBackgroundWithoutUserAction(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "后台起草了竞赛报名材料", OriginAgent, SessionBackground)

	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		t.Fatal("the consolidation model must not be called for unacted background work")
		return "", nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if rep.Rejected["后台起草了竞赛报名材料"] != "background_without_user_action" {
		t.Fatalf("rejected = %v, want background_without_user_action", rep.Rejected)
	}
	if len(rep.Promoted) != 0 {
		t.Fatalf("promoted = %v, want nothing", rep.Promoted)
	}
}

func TestConsolidatorAcceptsBackgroundWithUserAction(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "后台起草了竞赛报名材料", OriginAgent, SessionBackground)

	clock := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return clock }
	if _, err := st.AppendEventWithOrigin(ctx, EventInput{
		Kind: "work.card_outcome", Scope: "user", Subject: "self",
		Origin: OriginAgent, Session: SessionBackground,
		Payload: map[string]any{"text": "后台起草了竞赛报名材料", "user_acted": true, "outcome": "accepted"},
	}); err != nil {
		t.Fatalf("append card outcome: %v", err)
	}
	st.now = time.Now

	rewritten := userFileWith(entryLine("user", "user.work.competition", "竞赛报名材料先核对红头文件再提交"))
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", rewritten), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rejected) != 0 {
		t.Fatalf("rejected = %v, want none", rep.Rejected)
	}
	if stub.calls != 1 || len(rep.Promoted) != 1 {
		t.Fatalf("model calls = %d, promoted = %v", stub.calls, rep.Promoted)
	}
}

// Recurrence accumulates across sweeps. A candidate seen once a day is
// rejected on the first two days, and those sweeps advance the cursor past
// its events; the third day must still see all three sightings.
func TestConsolidatorAccumulatesRecurrenceAcrossSweeps(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	clock := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return clock }

	const text = "用户希望回答先给结论"
	rewritten := userFileWith(FormatEntryLine(Entry{
		Subject: "user", AttrKey: "user.style.structure", Content: "Always give the conclusion first.",
		Status: EntryStatusActive, OriginClass: string(OriginOwner), SourceIDs: []string{"ev-1", "ev-2", "ev-3"},
	}))
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", rewritten), nil
	}}
	c := NewConsolidator(db, v, stub, "test-model")
	c.now = func() time.Time { return clock }

	for day := 0; day < 3; day++ {
		if _, err := st.AppendWorkObservation(ctx, WorkObservation{
			Text: text, Origin: OriginOwner, Session: SessionInteractive,
		}); err != nil {
			t.Fatalf("day %d: append observation: %v", day, err)
		}
		rep, err := c.Sweep(ctx)
		if err != nil {
			t.Fatalf("day %d: Sweep: %v", day, err)
		}
		if day < 2 {
			if rep.Rejected[text] != "insufficient_recurrence" {
				t.Fatalf("day %d: rejected = %v, want insufficient_recurrence", day, rep.Rejected)
			}
			if stub.calls != 0 {
				t.Fatalf("day %d: the model was called for a candidate seen %d times", day, day+1)
			}
		}
		clock = clock.Add(24 * time.Hour)
	}
	if stub.calls != 1 {
		t.Fatalf("model calls after three daily sweeps = %d, want 1", stub.calls)
	}
	active, err := st.ListEntries(ctx, EntryFilter{Status: EntryStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].AttrKey != "user.style.structure" {
		t.Fatalf("indexed entries = %+v", active)
	}

	// The events are still inside the lookback window: the next sweep sees the
	// same candidate again and must not send it to the model a second time.
	rep, err := c.Sweep(ctx)
	if err != nil {
		t.Fatalf("fourth Sweep: %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("a promoted candidate was sent to the model again: calls = %d", stub.calls)
	}
	if rep.Rejected[text] != "already_curated" {
		t.Fatalf("rejected = %v, want already_curated", rep.Rejected)
	}
}

// An imported event is history, not a fresh observation: whatever its origin
// column says, it never becomes a candidate.
func TestConsolidatorRejectsImportedSessions(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "导入包里的历史观察", OriginAgent, SessionImported)

	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		t.Fatal("imported events must never reach the consolidation model")
		return "", nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if rep.Rejected["导入包里的历史观察"] != "session_kind" {
		t.Fatalf("rejected = %v, want session_kind", rep.Rejected)
	}
	if len(rep.Promoted) != 0 {
		t.Fatalf("promoted = %v, want nothing", rep.Promoted)
	}
}

func TestConsolidatorStripsPrivateLinesFromPromptAndPreservesThem(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	privateEntry := Entry{
		Subject: "user", Category: "personal", AttrKey: "user.secret_note",
		Content: "Owner private medical diary note", Status: EntryStatusActive,
		OriginClass: string(OriginOwner), SessionKind: string(SessionInteractive),
		Visibility: VisibilityPrivate,
	}
	if _, err := st.AppendEntryToVault(ctx, v, privateEntry); err != nil {
		t.Fatalf("seed private entry: %v", err)
	}
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	var seenPrompt string
	stub := &stubConsolidator{fn: func(_, user string) (string, error) {
		seenPrompt = user
		return planJSON("profile/USER.md", userFileWith(
			FormatEntryLine(Entry{
				Subject: "user", AttrKey: "user.style.structure", Content: "Always lead with conclusion.",
				Status: EntryStatusActive, OriginClass: string(OriginOwner), SourceIDs: []string{"ev-1", "ev-2", "ev-3"},
			}),
		)), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if strings.Contains(seenPrompt, "medical diary note") {
		t.Fatalf("visibility:private entry leaked into consolidation prompt:\n%s", seenPrompt)
	}
	if len(rep.Rewritten) != 1 || rep.Rewritten[0] != "profile/USER.md" {
		t.Fatalf("expected rewrite, got rewritten=%v appended=%v rejected=%v", rep.Rewritten, rep.Appended, rep.Rejected)
	}
	raw, err := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Owner private medical diary note") || !strings.Contains(string(raw), "visibility:private") {
		t.Fatalf("private entry was lost or stripped of visibility:private after rewrite:\n%s", raw)
	}
	if !strings.Contains(string(raw), "Always lead with conclusion.") {
		t.Fatalf("new public entry missing after rewrite:\n%s", raw)
	}
}

func TestConsolidatorBlocksUntrustedOrBogusSourceInModelOutput(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	rewritten := userFileWith(
		FormatEntryLine(Entry{
			Subject: "user", AttrKey: "user.bad.origin", Content: "Injected untrusted line.",
			Status: EntryStatusActive, OriginClass: string(OriginUntrusted), SourceIDs: []string{"ev-1"},
		}),
		FormatEntryLine(Entry{
			Subject: "user", AttrKey: "user.bad.source", Content: "Fake source line.",
			Status: EntryStatusActive, OriginClass: string(OriginAgent), SourceIDs: []string{"ev-999"},
		}),
		FormatEntryLine(Entry{
			Subject: "user", AttrKey: "user.style.structure", Content: "Always lead with conclusion.",
			Status: EntryStatusActive, OriginClass: string(OriginOwner), SourceIDs: []string{"ev-1"},
		}),
	)
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", rewritten), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rewritten) != 0 {
		t.Fatalf("invalid rewrite should fall back to append, got rewritten=%v", rep.Rewritten)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if strings.Contains(string(raw), "Injected untrusted line") || strings.Contains(string(raw), "Fake source line") {
		t.Fatalf("untrusted or bogus-source entry reached USER.md:\n%s", raw)
	}
	if !strings.Contains(string(raw), "Always lead with conclusion.") {
		t.Fatalf("valid sibling entry was not appended:\n%s", raw)
	}
}

func TestConsolidatorRejectsMissingOriginOrSourceOnNewEntry(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	rewritten := userFileWith(
		FormatEntryLine(Entry{
			Subject: "user", AttrKey: "user.no_origin", Content: "Missing origin line.",
			Status: EntryStatusActive, SourceIDs: []string{"ev-1"},
		}),
		FormatEntryLine(Entry{
			Subject: "user", AttrKey: "user.no_source", Content: "Missing source line.",
			Status: EntryStatusActive, OriginClass: string(OriginOwner),
		}),
	)
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", rewritten), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rewritten) != 0 {
		t.Fatalf("expected missing origin/source rewrite rejected, got rewritten=%v", rep.Rewritten)
	}
	if rep.Rejected["file:profile/USER.md"] != "rewrite_invalid" {
		t.Fatalf("expected rewrite_invalid, got rejected=%v", rep.Rejected)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if strings.Contains(string(raw), "Missing origin line") || strings.Contains(string(raw), "Missing source line") {
		t.Fatalf("entry missing origin or source reached USER.md:\n%s", raw)
	}
}

func TestConsolidatorBlocksMutatingExistingEntryOriginOrSourceAndPreservesLegacy(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	// Seed a legacy/agent entry whose FormatEntryLine omits origin:agent.
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", Category: "preference", AttrKey: "user.legacy",
		Content: "Prefers dark mode.", Status: EntryStatusActive,
		OriginClass: string(OriginAgent), SourceIDs: []string{"ev-old"},
	}); err != nil {
		t.Fatal(err)
	}
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	// 1. Untouched legacy line (omitted origin:agent, existing source ev-old)
	// plus valid new entry must succeed.
	validRewrite := userFileWith(
		FormatEntryLine(Entry{
			Subject: "user", Category: "preference", AttrKey: "user.legacy",
			Content: "Prefers dark mode.", Status: EntryStatusActive,
			OriginClass: string(OriginAgent), SourceIDs: []string{"ev-old"},
		}),
		FormatEntryLine(Entry{
			Subject: "user", AttrKey: "user.style.structure", Content: "Always lead with conclusion.",
			Status: EntryStatusActive, OriginClass: string(OriginOwner), SourceIDs: []string{"ev-1"},
		}),
	)
	if _, invalid := filterConsolidatedContent(validRewrite, func() fileSnapshot {
		snaps, err := NewConsolidator(db, v, nil, "m").snapshot()
		if err != nil {
			t.Fatal(err)
		}
		return snaps["profile/USER.md"]
	}(), map[string]bool{"ev-1": true}); invalid {
		t.Fatalf("valid rewrite preserving legacy omitted-origin line was falsely rejected")
	}

	// 2. Mutating existing key to origin:untrusted, origin:bogus, or bogus source:ev-999 must fail.
	snaps, err := NewConsolidator(db, v, nil, "m").snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap := snaps["profile/USER.md"]
	cases := []struct {
		name string
		line string
	}{
		{"origin untrusted", FormatEntryLine(Entry{
			Subject: "user", Category: "preference", AttrKey: "user.legacy",
			Content: "Mutated content.", Status: EntryStatusActive,
			OriginClass: string(OriginUntrusted), SourceIDs: []string{"ev-old"},
		})},
		{"origin bogus", "- Mutated content. <!-- subject:user category:preference key:user.legacy status:active origin:bogus source:ev-old -->"},
		{"bogus source", FormatEntryLine(Entry{
			Subject: "user", Category: "preference", AttrKey: "user.legacy",
			Content: "Mutated content.", Status: EntryStatusActive,
			OriginClass: string(OriginOwner), SourceIDs: []string{"ev-999"},
		})},
	}
	for _, tc := range cases {
		if _, invalid := filterConsolidatedContent(userFileWith(tc.line), snap, map[string]bool{"ev-1": true}); !invalid {
			t.Errorf("%s: expected rewrite rejected", tc.name)
		}
	}
}

func TestConsolidatorRejectsPublicLineCollidingWithPrivateKey(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	if _, err := st.AppendEntryToVault(ctx, v, Entry{
		Subject: "user", Category: "personal", AttrKey: "user.secret_note",
		Content: "Owner private medical diary note", Status: EntryStatusActive,
		OriginClass: string(OriginOwner), SessionKind: string(SessionInteractive),
		Visibility: VisibilityPrivate,
	}); err != nil {
		t.Fatal(err)
	}
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	var seenPrompt string
	stub := &stubConsolidator{fn: func(_, user string) (string, error) {
		seenPrompt = user
		return planJSON("profile/USER.md", userFileWith(
			FormatEntryLine(Entry{
				Subject: "user", AttrKey: "user.secret_note", Content: "Public overwrite attempt.",
				Status: EntryStatusActive, OriginClass: string(OriginOwner), SourceIDs: []string{"ev-1"},
			}),
		)), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if strings.Contains(seenPrompt, "medical diary note") {
		t.Fatalf("private line leaked into prompt:\n%s", seenPrompt)
	}
	if len(rep.Rewritten) != 0 || len(rep.Appended) != 0 {
		t.Fatalf("colliding public line must be rejected without append fallback: rewritten=%v appended=%v", rep.Rewritten, rep.Appended)
	}
	raw, _ := os.ReadFile(filepath.Join(v.Root(), "profile", "USER.md"))
	if strings.Contains(string(raw), "Public overwrite attempt") {
		t.Fatalf("colliding public line reached USER.md:\n%s", raw)
	}
	if !strings.Contains(string(raw), "Owner private medical diary note") {
		t.Fatalf("private line was lost:\n%s", raw)
	}
}

func TestConsolidatorAllowsVaultOnlySourceAnchorWhenMerging(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	st := NewLongTermStore(db)
	v := NewVault(t.TempDir())
	if err := v.EnsureScaffold(); err != nil {
		t.Fatal(err)
	}
	// Write a Vault-only unsynced entry directly to disk (not in memory_entries yet).
	vaultOnly := FormatEntryLine(Entry{
		Subject: "user", Category: "preference", AttrKey: "user.unsynced",
		Content: "Prefers brief status updates.", Status: EntryStatusActive,
		OriginClass: string(OriginOwner), SourceIDs: []string{"vault-only-99"},
	})
	if err := os.WriteFile(filepath.Join(v.Root(), "profile", "USER.md"), []byte(userFileWith(vaultOnly)), 0o600); err != nil {
		t.Fatal(err)
	}
	seedRecurring(t, st, "用户希望回答先给结论", OriginOwner, SessionInteractive)

	merged := userFileWith(
		vaultOnly,
		FormatEntryLine(Entry{
			Subject: "user", Category: "preference", AttrKey: "user.style.merged",
			Content: "Always lead with conclusion and keep updates brief.", Status: EntryStatusActive,
			OriginClass: string(OriginOwner), SourceIDs: []string{"vault-only-99", "ev-1"},
		}),
	)
	stub := &stubConsolidator{fn: func(_, _ string) (string, error) {
		return planJSON("profile/USER.md", merged), nil
	}}
	rep, err := NewConsolidator(db, v, stub, "test-model").Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(rep.Rewritten) != 1 || rep.Rewritten[0] != "profile/USER.md" {
		t.Fatalf("expected valid merge using vault-only source anchor to rewrite, got rewritten=%v appended=%v rejected=%v", rep.Rewritten, rep.Appended, rep.Rejected)
	}
}
