// SPDX-License-Identifier: AGPL-3.0-or-later

package doctor

import (
	"context"
	"path/filepath"
	"testing"

	"time"

	"github.com/Xustalis/OpenPanda/internal/config"
	"github.com/Xustalis/OpenPanda/internal/defense"
	"github.com/Xustalis/OpenPanda/internal/memory"
	"github.com/Xustalis/OpenPanda/internal/storage"
)

func TestCheckV020AssistantMemoryChainVaultsAndRSS(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "panda.db")
	vaultDir := t.TempDir()

	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	if err := storage.Migrate(db); err != nil {
		t.Fatalf("storage.Migrate: %v", err)
	}
	lt := memory.NewLongTermStore(db)
	if _, err := lt.AppendEvent(context.Background(), "note", "personal", "user_stated", `{"text":"hello"}`); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	_ = db.Close()

	cfg := config.Default()
	cfg.Storage.DBPath = dbPath
	cfg.Assistant.VaultMounts = []config.VaultMountConfig{
		{Label: "notes", Path: vaultDir, Mode: "read_only"},
	}
	cfg.Assistant.RSSFeeds = []config.RSSFeedConfig{
		{URL: "https://example.org/rss.xml", Label: "AI Research"},
	}

	checks := checkV020Assistant(cfg)
	byKey := make(map[string]Check, len(checks))
	for _, c := range checks {
		byKey[c.Key] = c
	}
	if c, ok := byKey["doctor.memchain.ok"]; !ok || !c.OK {
		t.Fatalf("expected doctor.memchain.ok PASS, got %+v", checks)
	}
	if c, ok := byKey["doctor.vaults.ok"]; !ok || !c.OK {
		t.Fatalf("expected doctor.vaults.ok PASS, got %+v", checks)
	}
	if c, ok := byKey["doctor.rss.ok"]; !ok || !c.OK {
		t.Fatalf("expected doctor.rss.ok PASS, got %+v", checks)
	}

	// Missing vault path must report doctor.vaults.fail.
	cfg.Assistant.VaultMounts = []config.VaultMountConfig{
		{Label: "broken", Path: filepath.Join(tmp, "does-not-exist"), Mode: "read_only"},
	}
	checks2 := checkV020Assistant(cfg)
	foundFail := false
	for _, c := range checks2 {
		if c.Key == "doctor.vaults.fail" && !c.OK {
			foundFail = true
		}
	}
	if !foundFail {
		t.Fatalf("expected doctor.vaults.fail on missing mount, got %+v", checks2)
	}
}

// The autonomy table is diagnosed where it is enforced: a disabled table is
// a note, an execute slot without its Grant is a problem, and so is a model
// the registry does not have.
func TestCheckV020AssistantAutonomy(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "panda.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	if err := storage.Migrate(db); err != nil {
		t.Fatalf("storage.Migrate: %v", err)
	}
	_ = db.Close()

	cfg := config.Default()
	cfg.Storage.DBPath = dbPath
	find := func(checks []Check, key string) (Check, bool) {
		for _, c := range checks {
			if c.Key == key {
				return c, true
			}
		}
		return Check{}, false
	}

	// Default() now arrives at tempo=light; an explicit off is the disabled
	// note the doctor reports.
	cfg.Assistant.Autonomy = config.AutonomyConfig{Tempo: config.TempoOff}
	if c, ok := find(checkV020Assistant(cfg), "doctor.autonomy.disabled"); !ok || !c.OK {
		t.Fatalf("disabled autonomy must be reported as a note, got %+v", checkV020Assistant(cfg))
	}
	cfg.Assistant.Autonomy = config.AutonomyConfig{}

	cfg.Assistant.Autonomy = config.AutonomyConfig{
		Enabled: true,
		Slots: []config.AutonomySlot{{
			Purpose: "code_fix", Model: "ghost", Level: "execute",
			AllowedActions: []string{"fs.write.worktree"}, Bucket: "work", DailyLimitTokens: 100000,
		}},
	}
	checks := checkV020Assistant(cfg)
	if c, ok := find(checks, "doctor.autonomy.missing_grant"); !ok || c.OK {
		t.Fatalf("execute slot without a grant must be reported, got %+v", checks)
	}
	if c, ok := find(checks, "doctor.autonomy.unknown_model"); !ok || c.OK {
		t.Fatalf("unknown slot model must be reported, got %+v", checks)
	}

	db, err = storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	if _, err := defense.NewGrantStore(db).CreateUserGrant(context.Background(), "fs.write.worktree", "{}", time.Hour, "user_confirmed"); err != nil {
		t.Fatalf("CreateUserGrant: %v", err)
	}
	_ = db.Close()
	cfg.Assistant.Autonomy.Slots[0].Model = ""
	checks = checkV020Assistant(cfg)
	if _, ok := find(checks, "doctor.autonomy.missing_grant"); ok {
		t.Fatalf("granted slot still reported as missing a grant: %+v", checks)
	}
	if _, ok := find(checks, "doctor.autonomy.unknown_model"); ok {
		t.Fatalf("a slot on the primary model reported as an unknown model: %+v", checks)
	}

	// A name no registry row provides is unknown, alias-sounding or not.
	cfg.Assistant.Autonomy.Slots[0].Model = "light"
	cfg.Models = nil
	if c, ok := find(checkV020Assistant(cfg), "doctor.autonomy.unknown_model"); !ok || c.OK {
		t.Fatalf("light without a registry row must be reported, got %+v", c)
	}
	cfg.Models = []config.ModelConfig{{Name: "light", Model: "deepseek-flash"}}
	if _, ok := find(checkV020Assistant(cfg), "doctor.autonomy.unknown_model"); ok {
		t.Fatal("a registry row named light was reported as an unknown model")
	}

	// Case-insensitive match and explicit "primary" keyword.
	cfg.Assistant.Autonomy.Slots[0].Model = "LIGHT"
	if _, ok := find(checkV020Assistant(cfg), "doctor.autonomy.unknown_model"); ok {
		t.Fatal("case-insensitive registry lookup failed")
	}
	cfg.Assistant.Autonomy.Slots[0].Model = "primary"
	if _, ok := find(checkV020Assistant(cfg), "doctor.autonomy.unknown_model"); ok {
		t.Fatal("primary model reference was reported as unknown")
	}

	// When trigger candidates exist, autonomyChecks emits doctor.autonomy.candidates.ok.
	db, err = storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO todos(title, status, due_at, created_at, updated_at) VALUES('due','pending',?,1,1)`, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatalf("insert due todo: %v", err)
	}
	_ = db.Close()
	checks = checkV020Assistant(cfg)
	if c, ok := find(checks, "doctor.autonomy.candidates.ok"); !ok || !c.OK {
		t.Fatalf("expected doctor.autonomy.candidates.ok PASS, got %+v", checks)
	}
}

// TestDoctorReportsEgressPausesAndPrivacyTiers keeps the diagnostic surface
// in step with the gate: a user who paused a source (or pinned it to strict /
// local_only) must find the reason in `panda doctor`, not only in the refusal.
func TestDoctorReportsEgressPausesAndPrivacyTiers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "panda.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	if err := storage.Migrate(db); err != nil {
		t.Fatalf("storage.Migrate: %v", err)
	}
	if got := egressChecks(db); len(got) != 0 {
		t.Fatalf("empty policy already reported checks: %+v", got)
	}
	if _, err := db.Exec(`INSERT INTO egress_pauses(scope_kind, scope_value, paused, reason, created_at, updated_at)
		VALUES('source','imap_readonly',1,'noisy',1,1)`); err != nil {
		t.Fatalf("insert pause: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO source_privacy_tiers(source, tier, updated_at)
		VALUES('imap_readonly','local_only',1)`); err != nil {
		t.Fatalf("insert tier: %v", err)
	}
	got := egressChecks(db)
	byKey := make(map[string]Check, len(got))
	for _, c := range got {
		byKey[c.Key] = c
	}
	if c, ok := byKey["doctor.egress.paused"]; !ok || !c.OK {
		t.Fatalf("active pause not reported: %+v", got)
	}
	if c, ok := byKey["doctor.egress.tiers"]; !ok || !c.OK {
		t.Fatalf("privacy tier restriction not reported: %+v", got)
	}
	_ = db.Close()
}
