// SPDX-License-Identifier: AGPL-3.0-or-later

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Xustalis/OpenPanda/internal/testdb"
)

func TestVaultSyncerIncrementalAndConflictSafeWriteBack(t *testing.T) {
	db := testdb.Open(t)
	obsidianDir := t.TempDir()
	// Hidden Obsidian config dir must be ignored.
	if err := os.MkdirAll(filepath.Join(obsidianDir, ".obsidian"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(obsidianDir, ".obsidian", "app.md"), []byte("internal"), 0o600)

	notePath := filepath.Join(obsidianDir, "比赛筹备.md")
	noteBody := "---\ntitle: 全国机器人竞赛筹备\ntags:\n  - 比赛\n---\n# 全国机器人竞赛筹备\n\n参考 [[技术方案]] 与 #硬件选型。\n"
	if err := os.WriteFile(notePath, []byte(noteBody), 0o600); err != nil {
		t.Fatal(err)
	}
	// Secret note must be skipped.
	_ = os.WriteFile(filepath.Join(obsidianDir, "secrets.md"), []byte("api_key=sk-1234567890abcdefghijklmnop"), 0o600)

	syncer := NewVaultSyncer(db, []VaultMount{
		{Path: obsidianDir, Mode: "read_write", Label: "MyObsidian"},
	})
	changes, err := syncer.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("SyncOnce failed: %v", err)
	}
	if len(changes) != 1 {
		t.Fatalf("expected 1 non-secret note indexed, got %d: %+v", len(changes), changes)
	}
	if changes[0].Title != "全国机器人竞赛筹备" || len(changes[0].WikiLinks) != 1 || changes[0].WikiLinks[0] != "技术方案" {
		t.Fatalf("unexpected parsed metadata: %+v", changes[0])
	}

	// Second scan with no edits should yield 0 changes.
	changes2, err := syncer.SyncOnce(context.Background())
	if err != nil || len(changes2) != 0 {
		t.Fatalf("expected 0 changes on unchanged vault, got %d err=%v", len(changes2), err)
	}

	// Indexed Obsidian note should be immediately searchable via FTS5.
	hits, err := NewLongTermStore(db).SearchHybrid(context.Background(), "全国机器人竞赛", nil, 5)
	if err != nil || len(hits) == 0 {
		t.Fatalf("expected FTS5 hit for synced Obsidian note, hits=%+v err=%v", hits, err)
	}

	// Safe CAS writeback succeeds with matching SHA256.
	doc, err := syncer.WriteNoteCAS("MyObsidian", "比赛筹备.md", changes[0].SHA256, noteBody+"\n新增里程碑\n")
	if err != nil {
		t.Fatalf("expected CAS writeback success, got %v", err)
	}

	// Concurrent human edit in Obsidian triggers conflict copy without overwriting human text.
	humanEdit := noteBody + "\n用户刚刚在 Obsidian 里手写的新想法\n"
	_ = os.WriteFile(notePath, []byte(humanEdit), 0o600)
	conflictDoc, err := syncer.WriteNoteCAS("MyObsidian", "比赛筹备.md", doc.SHA256, "AI stale update")
	if !errors.Is(err, ErrVaultConflict) {
		t.Fatalf("expected ErrVaultConflict, got %v", err)
	}
	if !strings.Contains(conflictDoc.Name, ".conflict-") {
		t.Fatalf("expected conflict sibling file, got %q", conflictDoc.Name)
	}
	stillHuman, _ := os.ReadFile(notePath)
	if string(stillHuman) != humanEdit {
		t.Fatalf("human Obsidian note was overwritten!")
	}
}
