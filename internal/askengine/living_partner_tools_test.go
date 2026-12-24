// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/proactive"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func newLivingPartnerTestEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Node.Name = "mac-dev"
	cfg.Storage.WorkPath = dir
	cfg.Storage.MemoryPath = filepath.Join(dir, "memory")
	cfg.Storage.DBPath = filepath.Join(dir, "data", "openpanda.db")
	db := testdb.Open(t)
	return &Engine{cfg: cfg, db: db}
}

func TestNaturalConversationRenameAndLongHorizonJournalRecall(t *testing.T) {
	e := newLivingPartnerTestEngine(t)
	ctx := context.Background()

	// Seed a yearly journal summary under data/journal/yearly/2025.md.
	js := memory.NewJournalStore(e.journalDir())
	if err := js.UpdateEntry("yearly", "2025", "2025 年度成长记：我们一起打通了零 CGO 跨平台架构。"); err != nil {
		t.Fatalf("seed yearly journal: %v", err)
	}

	// Tainted turn must NOT be able to rename the partner.
	taintedCtx := withAskTaint(ctx, true)
	_ = e.enrichCognitiveMemory(taintedCtx, "以后叫你黑客吧", "")
	reg := buildToolRegistry(e, memory.NewHermes(e.cfg.Storage.MemoryPath), nil, nil)
	pm, ok := reg.Lookup("partner_manage")
	if !ok {
		t.Fatal("partner_manage tool not registered")
	}
	rawProf, err := pm.Run(ctx, map[string]any{"action": "profile_get"})
	if err != nil {
		t.Fatalf("profile_get: %v", err)
	}
	if strings.Contains(rawProf, "黑客") {
		t.Fatalf("tainted prompt renamed partner: %s", rawProf)
	}

	// Clean user message renames partner to 阿白 and retrieves 2025 yearly journal recall.
	block := e.enrichCognitiveMemory(ctx, "以后叫你阿白吧，顺便回忆下零 CGO 跨平台架构", "")
	if !strings.Contains(block, "<partner_identity") || !strings.Contains(block, "阿白") {
		t.Fatalf("expected <partner_identity> with 阿白, got:\n%s", block)
	}
	if !strings.Contains(block, "<journal_long_horizon_recall") || !strings.Contains(block, "yearly/2025") {
		t.Fatalf("expected <journal_long_horizon_recall> with yearly/2025, got:\n%s", block)
	}
}

func TestScheduleDecomposeAndMutateBundleSoftUndoWithoutExplicitUndoID(t *testing.T) {
	e := newLivingPartnerTestEngine(t)
	ctx := context.Background()
	reg := buildToolRegistry(e, memory.NewHermes(e.cfg.Storage.MemoryPath), nil, nil)

	decomp, ok := reg.Lookup("schedule_decompose")
	if !ok {
		t.Fatal("schedule_decompose not registered")
	}
	out, err := decomp.Run(ctx, map[string]any{
		"text": "14:00 技术架构评审",
	})
	if err != nil {
		t.Fatalf("schedule_decompose: %v", err)
	}
	var decResp struct {
		OK       bool                      `json:"ok"`
		BundleID string                    `json:"bundle_id"`
		Events   []proactive.CalendarEvent `json:"events"`
	}
	if err := json.Unmarshal([]byte(out), &decResp); err != nil || !decResp.OK || decResp.BundleID == "" {
		t.Fatalf("unexpected decompose output: %s err=%v", out, err)
	}

	// Attach a knowledge_artifact to the same bundle to verify cancel preserves it.
	cs := proactive.NewCalendarStore(e.db)
	_, err = cs.Upsert(ctx, proactive.CalendarEvent{
		Title:    "架构评审调研草稿.md",
		StartAt:  time.Now().Add(time.Hour),
		EndAt:    time.Now().Add(2 * time.Hour),
		BundleID: decResp.BundleID,
		NodeKind: proactive.NodeKindKnowledgeArtifact,
	})
	if err != nil {
		t.Fatalf("upsert knowledge_artifact: %v", err)
	}

	mut, ok := reg.Lookup("mutate_bundle")
	if !ok {
		t.Fatal("mutate_bundle not registered")
	}
	cancelOut, err := mut.Run(ctx, map[string]any{
		"action":    "cancel",
		"bundle_id": decResp.BundleID,
	})
	if err != nil {
		t.Fatalf("mutate_bundle cancel: %v", err)
	}
	if !strings.Contains(cancelOut, `"preserved_artifacts":1`) {
		t.Fatalf("expected preserved_artifacts=1 on cancel, got %s", cancelOut)
	}

	// Natural-language undo ("搞错了，恢复一下") with NO undo_id auto-restores latest 24h snapshot!
	undoOut, err := mut.Run(ctx, map[string]any{
		"action": "undo",
	})
	if err != nil {
		t.Fatalf("mutate_bundle undo without undo_id: %v", err)
	}
	if !strings.Contains(undoOut, `"action":"restore"`) {
		t.Fatalf("unexpected undo output: %s", undoOut)
	}
}

func TestPartnerManageEphemeralRetireAndConsentFirstPersuasion(t *testing.T) {
	e := newLivingPartnerTestEngine(t)
	ctx := context.Background()
	lt := e.longTermStore()
	lt.SetPrimaryFunc(func() bool { return true })

	// 1) Ephemeral lifecycle retirement via partner_manage.
	eph, err := lt.UpsertEntry(ctx, memory.Entry{
		Subject:    "user",
		Category:   "personal",
		AttrKey:    "flu_episode",
		Content:    "重感冒发烧休息两天",
		Visibility: memory.VisibilityPersonalCircle,
	})
	if err != nil {
		t.Fatalf("seed ephemeral: %v", err)
	}
	_ = lt.SetEphemeral(ctx, eph.EntryID, time.Now().Add(-time.Hour))

	reg := buildToolRegistry(e, memory.NewHermes(e.cfg.Storage.MemoryPath), nil, nil)
	pm, _ := reg.Lookup("partner_manage")
	if _, err := pm.Run(ctx, map[string]any{
		"action":      "ephemeral_retire",
		"entry_id":    eph.EntryID,
		"disposition": "archive",
	}); err != nil {
		t.Fatalf("ephemeral_retire: %v", err)
	}
	gotEph, _ := lt.GetEntry(ctx, eph.EntryID)
	if gotEph.Status != memory.EntryStatusArchivedHistory {
		t.Fatalf("want archived_history, got %q", gotEph.Status)
	}

	// 2) Consent-first persuasion on private entry.
	priv, err := lt.UpsertEntry(ctx, memory.Entry{
		Subject:    "user",
		Category:   "project",
		AttrKey:    "secret_bug",
		Content:    "线上订单对账差额 ¥12800 元，联系 dev@example.com 排查 SQLite 锁",
		Visibility: memory.VisibilityPrivate,
	})
	if err != nil {
		t.Fatalf("seed private entry: %v", err)
	}

	propOut, err := pm.Run(ctx, map[string]any{
		"action":    "persuade_propose",
		"entry_id":  priv.EntryID,
		"peer_id":   "linux-server",
		"peer_name": "阿林",
	})
	if err != nil {
		t.Fatalf("persuade_propose: %v", err)
	}
	var propResp struct {
		Proposal proactive.Persuasion `json:"proposal"`
		Sent     bool                 `json:"sent"`
	}
	_ = json.Unmarshal([]byte(propOut), &propResp)
	if propResp.Sent || propResp.Proposal.PersuasionID == "" {
		t.Fatalf("propose must not send anything: %s", propOut)
	}
	if strings.Contains(propResp.Proposal.ProposedSummary, "dev@example.com") || strings.Contains(propResp.Proposal.ProposedSummary, "12800") {
		t.Fatalf("proposed summary failed deterministic redaction: %q", propResp.Proposal.ProposedSummary)
	}

	var countBefore int
	_ = e.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM peer_notes`).Scan(&countBefore)
	if countBefore != 0 {
		t.Fatalf("peer_notes must remain 0 before user consent, got %d", countBefore)
	}

	// Confirm without user_confirmed=true must fail.
	if _, err := pm.Run(ctx, map[string]any{
		"action":        "persuade_confirm",
		"persuasion_id": propResp.Proposal.PersuasionID,
	}); err == nil {
		t.Fatal("persuade_confirm without user_confirmed=true must be rejected")
	}

	// Confirm on a tainted turn must fail even with user_confirmed=true!
	if _, err := pm.Run(withAskTaint(ctx, true), map[string]any{
		"action":         "persuade_confirm",
		"persuasion_id":  propResp.Proposal.PersuasionID,
		"user_confirmed": true,
	}); err == nil {
		t.Fatal("persuade_confirm on tainted turn must be rejected")
	}

	// A clean model turn cannot confirm its own proposal, even with a boolean.
	if out, err := pm.Run(ctx, map[string]any{"action": "persuade_confirm", "persuasion_id": propResp.Proposal.PersuasionID, "user_confirmed": true}); err == nil || strings.Contains(out, `"sent":true`) {
		t.Fatal(out, err)
	}
	pending, err := proactive.NewPersuader(e.db, nil).Pending(ctx)
	if err != nil || len(pending) != 1 || strings.Contains(propOut, pending[0].Digest) || strings.Contains(propOut, "SQLite") {
		t.Fatal("operator preview exposed to model or missing", err)
	}
	if err := e.db.QueryRow("SELECT COUNT(*) FROM peer_notes").Scan(&countBefore); err != nil || countBefore != 0 {
		t.Fatal(countBefore, err)
	}
}

type fakeVisionRecognizer struct {
	lines string
}

func (f fakeVisionRecognizer) RecognizeSchedule(_ context.Context, _ []byte) (string, error) {
	return f.lines, nil
}

func TestScheduleDecomposeFromScreenshotImage(t *testing.T) {
	e := newLivingPartnerTestEngine(t)
	e.scheduleRecognizer = fakeVisionRecognizer{lines: "09:30 早晨站会\n15:00 设计评审"}
	imgFile := filepath.Join(e.cfg.Storage.WorkPath, "schedule.png")
	if err := os.WriteFile(imgFile, []byte{0x89, 0x50, 0x4e, 0x47}, 0o600); err != nil {
		t.Fatalf("write fixture png: %v", err)
	}
	reg := buildToolRegistry(e, memory.NewHermes(e.cfg.Storage.MemoryPath), nil, nil)
	decomp, _ := reg.Lookup("schedule_decompose")
	out, err := decomp.Run(context.Background(), map[string]any{
		"image_path": "schedule.png",
	})
	if err != nil {
		t.Fatalf("schedule_decompose image: %v", err)
	}
	if !strings.Contains(out, "早晨站会") || !strings.Contains(out, "设计评审") {
		t.Fatalf("expected parsed screenshot events in response, got %s", out)
	}
}
