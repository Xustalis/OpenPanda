// SPDX-License-Identifier: AGPL-3.0-or-later

package proactive

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/intake"
	"github.com/Xustalis/OpenPanda/internal/intent"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/security"
	"github.com/Xustalis/OpenPanda/internal/sessions"
	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestCardPolicyKeyMapsOriginTriggerKindThroughDiscoveryPolicyKind(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	ls := NewLoopStore(db)
	ls.now = func() time.Time { return now }

	// Seed cards with Executor.Run-style origin_trigger_kind values.
	c1, err := ls.CreateCard(ctx, ProactiveCard{
		Kind: "speculative_draft", Title: "Signal card", Summary: "s",
		WhyJSON: `{"origin_trigger_kind":"signal"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ls.CreateCard(ctx, ProactiveCard{
		Kind: "speculative_draft", Title: "Stagnant card", Summary: "s",
		WhyJSON:   `{"origin_trigger_kind":"stagnant_campaign"}`,
		ExpiresAt: now.Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := cardPolicyKey(c1.Kind, c1.WhyJSON); got != "kind:"+discoveryPolicyKind(TriggerSignal) {
		t.Fatalf("cardPolicyKey(signal) = %q, want kind:%s", got, discoveryPolicyKind(TriggerSignal))
	}
	if got := cardPolicyKey(c2.Kind, c2.WhyJSON); got != "kind:"+discoveryPolicyKind(TriggerStagnantCampaign) {
		t.Fatalf("cardPolicyKey(stagnant_campaign) = %q, want kind:%s", got, discoveryPolicyKind(TriggerStagnantCampaign))
	}
	if err := ls.ResolveCard(ctx, c1.CardID, "dismissed"); err != nil {
		t.Fatal(err)
	}
	if w := ls.PolicyWeight(ctx, "kind:emergent_discovery"); w >= 0.5 {
		t.Fatalf("dismissing signal card did not lower kind:emergent_discovery weight: %v", w)
	}

	// Expire stagnant_campaign card -> must lower kind:campaign_pave.
	now = now.Add(2 * time.Minute)
	if reaped, err := ls.GCExpired(ctx); err != nil || reaped != 1 {
		t.Fatalf("GCExpired: reaped=%d err=%v", reaped, err)
	}
	if w := ls.PolicyWeight(ctx, "kind:campaign_pave"); w >= 0.5 {
		t.Fatalf("expiring stagnant_campaign card did not lower kind:campaign_pave weight: %v", w)
	}
}

func TestSweepCommitmentsMarksOverdueWithoutJournalRootAndPrunesExpiredDraftJobs(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	ledger := defense.NewCommitmentLedger(db)
	c, err := ledger.RecordDraft(ctx, "Alice", "send spec", "read_only", now.Add(-time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Confirm(ctx, c.CommitmentID, ""); err != nil {
		t.Fatal(err)
	}
	// Seed one expired and one live journal_draft row in partner_jobs.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO partner_jobs(job_key, holder, expires_at) VALUES
		 ('journal_draft:old:2026-12-01', 'journal', ?),
		 ('journal_draft:live:2026-12-23', 'journal', ?)`,
		now.Add(-time.Minute).Unix(), now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	store := sessions.NewStore(t.TempDir())
	r := NewInnerMindRunner(db, InnerMindRunnerConfig{
		Sessions:    store,
		JournalRoot: "", // explicitly empty
	})
	r.now = func() time.Time { return now }
	r.sweepCommitments(ctx, now)

	var status string
	if err := db.QueryRowContext(ctx, `SELECT status FROM commitment_ledger WHERE commitment_id = ?`, c.CommitmentID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "overdue" {
		t.Fatalf("expected overdue without JournalRoot, got %q", status)
	}
	var oldCnt, liveCnt int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM partner_jobs WHERE job_key = 'journal_draft:old:2026-12-01'`).Scan(&oldCnt)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM partner_jobs WHERE job_key = 'journal_draft:live:2026-12-23'`).Scan(&liveCnt)
	if oldCnt != 0 || liveCnt != 1 {
		t.Fatalf("journal_draft pruning mismatch: old=%d live=%d", oldCnt, liveCnt)
	}
}

func TestSnoozedCardsPreventRecreation(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	loop := NewLoopStore(db)
	loop.now = func() time.Time { return now }

	// 1. Snoozed emergent_discovery card blocks DiscoverEmergent recreation.
	whyEmergent, _ := json.Marshal(map[string]any{"proposed_title": "Build robotics rig"})
	ec, err := loop.CreateCard(ctx, ProactiveCard{
		Kind: "emergent_discovery", Title: "Proposed", Summary: "s", WhyJSON: string(whyEmergent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.SnoozeCard(ctx, ec.CardID, now.Add(24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	tf := NewThoughtFrameEngine(db, nil)
	tf.now = func() time.Time { return now }
	stub := &tempoTestCompleter{
		reply: `{"action":"discover_concern","title":"Build robotics rig","horizon":"quarter","north_star":"run","opportunity_patterns":["robot"],"confidence":0.95}`,
	}
	_, _, created, err := tf.DiscoverEmergent(ctx, []intake.SensorySignal{
		{Source: "obsidian_vault", Title: "Notes", Snippet: "robotics rig parts list"},
	}, stub)
	if err != nil || created {
		t.Fatalf("snoozed emergent_discovery card should block recreation: created=%v err=%v", created, err)
	}

	// 2. Snoozed campaign_pave card blocks paveStagnantCampaigns recreation.
	camp, err := intent.NewStore(db).Create(ctx, intent.Intent{
		Kind: intent.KindCampaign, Origin: intent.OriginUserExplicit, Horizon: "year",
		Title: "Launch OSS", Status: intent.StatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.ExecContext(ctx, `UPDATE intents SET updated_at = ? WHERE intent_id = ?`, now.Add(-30*24*time.Hour).Unix(), camp.ID)
	whyPave, _ := json.Marshal(map[string]any{"campaign_id": camp.ID})
	pc, err := loop.CreateCard(ctx, ProactiveCard{
		Kind: "campaign_pave", Title: "Pave", Summary: "s", WhyJSON: string(whyPave),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := loop.SnoozeCard(ctx, pc.CardID, now.Add(24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	// Backdate created_at past cooldown so ONLY pending-card dedup protects it.
	_, _ = db.ExecContext(ctx, `UPDATE proactive_cards SET created_at = ? WHERE card_id = ?`, now.Add(-30*24*time.Hour).Unix(), pc.CardID)

	sr := NewSensoryRunner(db, SensoryRunnerConfig{StagnantCampaignThreshold: 7 * 24 * time.Hour})
	sr.now = func() time.Time { return now }
	if n := sr.paveStagnantCampaigns(ctx, now, intent.NewStore(db), loop, NewBudgetManager(db)); n != 0 {
		t.Fatalf("snoozed campaign_pave card should block recreation, created=%d", n)
	}
}

func TestSensoryMaintenanceRespectsTempoOffAndGlobalPause(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	vaultRoot := t.TempDir()
	vault := memory.NewVault(vaultRoot)
	_ = vault.EnsureScaffold()
	_ = os.WriteFile(filepath.Join(vaultRoot, "profile", "USER.md"),
		[]byte(memory.FormatEntryLine(memory.Entry{
			Subject: "user", AttrKey: "user.sync_check", Content: "Should not sync when off or paused",
			Status: memory.EntryStatusActive, OriginClass: string(memory.OriginOwner),
		})+"\n"), 0o600)

	loop := NewLoopStore(db)
	loop.now = func() time.Time { return now }
	card, err := loop.CreateCard(ctx, ProactiveCard{
		Kind: "speculative_draft", Title: "Expired", Summary: "s",
		WhyJSON: `{"origin_trigger_kind":"signal"}`, ExpiresAt: now.Add(-time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. tempo: off -> RunOnce returns ErrTempoOff without Vault sync, policy decay, or card expiry.
	srOff := NewSensoryRunner(db, SensoryRunnerConfig{
		Vault:             vault,
		VaultMounts:       []memory.VaultMount{{Path: vaultRoot, Mode: "read_only", Label: "notes"}},
		EmbeddingEndpoint: "http://127.0.0.1:1/api/embeddings",
		EmbeddingModel:    "test",
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoOff}))
	srOff.now = func() time.Time { return now }
	if _, err := srOff.RunOnce(ctx); !errors.Is(err, ErrTempoOff) {
		t.Fatalf("want ErrTempoOff, got %v", err)
	}
	var synced int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_entries`).Scan(&synced)
	if synced != 0 {
		t.Fatalf("tempo: off ran Vault sync: synced=%d", synced)
	}
	var syncedEv int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events`).Scan(&syncedEv)
	if syncedEv != 0 {
		t.Fatalf("tempo: off wrote memory_events during Vault sync: %d", syncedEv)
	}
	if got, _ := loop.GetCard(ctx, card.CardID); got.Status != "pending" {
		t.Fatalf("tempo: off ran GCExpired on card: status=%q", got.Status)
	}
	if w := loop.PolicyWeight(ctx, "kind:emergent_discovery"); w != 0.5 {
		t.Fatalf("tempo: off mutated policy weight: %v", w)
	}

	// 2. Global pause with non-off tempo (TempoLight) -> no sync and no policy decay.
	if err := loop.SetGlobalPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	srLight := NewSensoryRunner(db, SensoryRunnerConfig{
		Vault:             vault,
		VaultMounts:       []memory.VaultMount{{Path: vaultRoot, Mode: "read_only", Label: "notes"}},
		EmbeddingEndpoint: "http://127.0.0.1:1/api/embeddings",
		EmbeddingModel:    "test",
	}).WithTempoGate(NewTempoGate(config.AutonomyConfig{Tempo: config.TempoLight}))
	srLight.now = func() time.Time { return now }
	_, _ = srLight.RunOnce(ctx)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_entries`).Scan(&synced)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_events`).Scan(&syncedEv)
	if synced != 0 || syncedEv != 0 {
		t.Fatalf("global pause ran Vault sync: entries=%d events=%d", synced, syncedEv)
	}
	if w := loop.PolicyWeight(ctx, "kind:emergent_discovery"); w != 0.5 {
		t.Fatalf("global pause mutated policy weight: %v", w)
	}

	// 3. Direct GCExpired while paused expires the card WITHOUT decaying policy weights.
	if reaped, err := loop.GCExpired(ctx); err != nil || reaped != 1 {
		t.Fatalf("GCExpired while paused: reaped=%d err=%v", reaped, err)
	}
	if w := loop.PolicyWeight(ctx, "kind:emergent_discovery"); w != 0.5 {
		t.Fatalf("GCExpired while paused decayed policy weight: %v", w)
	}
}

func TestInnerMindSkipsIMAPCommitmentsWhenSourcePaused(t *testing.T) {
	db := testdb.Open(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	if _, err := db.ExecContext(ctx,
		`INSERT INTO commitment_ledger(commitment_id, counterparty, summary, action_class, status, direction, source_kind, due_at, created_at, updated_at)
		 VALUES('cmt-imap-1', 'Alice', 'reply to mail', 'read_only', 'confirmed', 'i_owe', 'imap_readonly', ?, ?, ?)`,
		now.Add(2*time.Hour).Unix(), now.Add(-time.Hour).Unix(), now.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := security.NewEgressPolicy(db, nil).SetPause(ctx, security.ScopeSource, "imap_readonly", true, "paused"); err != nil {
		t.Fatal(err)
	}

	r := NewInnerMindRunner(db, InnerMindRunnerConfig{})
	r.now = func() time.Time { return now }
	cand := r.pickCandidate(ctx, NewTempoGate(config.AutonomyConfig{Tempo: config.TempoBalanced}), "familiar", Situation{}, nil, map[string]bool{}, &sessions.Session{}, now)
	if cand != nil && cand.sourceKind == "commitment" {
		t.Fatalf("paused imap_readonly commitment must not be picked for outreach: %+v", cand)
	}
}
