// SPDX-License-Identifier: AGPL-3.0-or-later

package doctor

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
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
