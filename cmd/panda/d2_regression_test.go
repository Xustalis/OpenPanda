// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"testing"

	"github.com/Xustalis/OpenPanda/internal/config"
)

func TestSensoryRunnerConfigForFolderAndNovelty(t *testing.T) {
	cfg := config.Default()
	cfg.Storage.DBPath = "/tmp/op/panda.db"
	cfg.Storage.MemoryPath = "/tmp/op/memory"
	cfg.Storage.WorkPath = "/tmp/op/work"
	cfg.Assistant.IMAPAccounts = []config.IMAPConfig{{
		Host:        "imap.example.com",
		Port:        993,
		Username:    "user@example.com",
		PasswordEnv: "IMAP_PASS",
		Folder:      "Archive/Work",
	}}
	got := sensoryRunnerConfigFor(cfg, nil, nil)
	if len(got.IMAPAccounts) != 1 {
		t.Fatalf("IMAPAccounts len = %d, want 1", len(got.IMAPAccounts))
	}
	if got.IMAPAccounts[0].Folder != "Archive/Work" {
		t.Fatalf("IMAPTarget.Folder = %q, want %q", got.IMAPAccounts[0].Folder, "Archive/Work")
	}
	if got.NoveltyMaxNoDelta != 2 {
		t.Fatalf("NoveltyMaxNoDelta = %d, want 2", got.NoveltyMaxNoDelta)
	}
}

func TestTUITurnNeedsForegroundIncludesPairTeamNode(t *testing.T) {
	var m tuiModel
	for _, tc := range []struct {
		name string
		arg  string
	}{
		{"pair", ""},
		{"pair", "yes"},
		{"team", ""},
		{"team", "node-a"},
		{"node", ""},
		{"node", "pi"},
	} {
		if !m.turnNeedsForeground(tc.name, tc.arg) {
			t.Errorf("turnNeedsForeground(%q, %q) = false, want true", tc.name, tc.arg)
		}
	}
}
