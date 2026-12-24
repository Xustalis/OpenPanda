// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWorkbenchAnalyzeTableSearchAndReversibleOrganize(t *testing.T) {
	dir := t.TempDir()

	// 1. Create a real XLSX spreadsheet with currency-formatted numbers and test exact analytics + group-by.
	xlsxPath := filepath.Join(dir, "expenses.xlsx")
	if err := WriteXLSXDeliverable(xlsxPath, "Q4Expenses", []string{"类别", "项目", "金额"}, [][]string{
		{"研发", "GPU评测", "¥1,200.50"},
		{"研发", "传感器样机", "¥2,800.00"},
		{"差旅", "华东赛区高铁", "¥650.00"},
	}); err != nil {
		t.Fatalf("WriteXLSXDeliverable: %v", err)
	}

	rep, err := AnalyzeTableFile(xlsxPath, TableAnalyzeOptions{
		GroupBy:     "类别",
		ValueColumn: "金额",
	})
	if err != nil {
		t.Fatalf("AnalyzeTableFile: %v", err)
	}
	if rep.TotalRows != 3 || rep.FilteredRows != 3 || len(rep.Groups) != 2 {
		t.Fatalf("unexpected analysis report: %+v", rep)
	}
	// Top group by sum must be 研发 = 4000.50 (exact Go arithmetic!).
	if rep.Groups[0].Key != "研发" || rep.Groups[0].Sum == nil || *rep.Groups[0].Sum != 4000.5 {
		t.Fatalf("expected 研发 sum=4000.5, got %+v", rep.Groups[0])
	}

	// 2. Drop a .docx + .md + .png into dir and verify cross-format SearchWorkspaceDocuments.
	if err := WriteDOCXDeliverable(filepath.Join(dir, "spec.docx"), "机械臂控制方案", "", []DeliverableSection{
		{Heading: "控制频率", Body: "采用 20kHz 电流环与零抖动轨迹插补。"},
	}, nil); err != nil {
		t.Fatalf("WriteDOCXDeliverable: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "photo.png"), []byte{0x89, 0x50, 0x4E, 0x47}, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "notes.md"), []byte("# 20kHz 控制笔记\n实验记录完成"), 0o644)

	hits, err := SearchWorkspaceDocuments(dir, "20kHz 控制", 10)
	if err != nil || len(hits) != 2 {
		t.Fatalf("expected 2 hits across .docx and .md, got hits=%+v err=%v", hits, err)
	}

	// 3. Plan -> Apply -> Undo reversible directory organizer!
	plan, err := PlanOrganizeDir(dir)
	if err != nil || len(plan.Moves) != 4 {
		t.Fatalf("expected 4 planned moves (xlsx, docx, png, md), got %+v err=%v", plan, err)
	}
	receipt, err := ApplyOrganizePlan(dir)
	if err != nil || len(receipt.Moves) != 4 {
		t.Fatalf("ApplyOrganizePlan: %+v err=%v", receipt, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Spreadsheets", "expenses.xlsx")); err != nil {
		t.Fatalf("expected expenses.xlsx moved into Spreadsheets/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Documents", "spec.docx")); err != nil {
		t.Fatalf("expected spec.docx moved into Documents/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "Images", "photo.png")); err != nil {
		t.Fatalf("expected photo.png moved into Images/: %v", err)
	}

	restored, err := UndoOrganizeDir(dir)
	if err != nil || restored != 4 {
		t.Fatalf("UndoOrganizeDir: restored=%d err=%v", restored, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "expenses.xlsx")); err != nil {
		t.Fatalf("expected expenses.xlsx restored to original path: %v", err)
	}
	// Empty category directory should be cleaned up.
	if _, err := os.Stat(filepath.Join(dir, "Spreadsheets")); !os.IsNotExist(err) {
		t.Fatalf("expected empty Spreadsheets/ dir removed after undo, err=%v", err)
	}
	_ = strings.TrimSpace("")
}

func TestWorkbenchHardening(t *testing.T) {
	// 1. uniqueTargetPath returns an error after 999 collisions.
	collDir := t.TempDir()
	planned := map[string]bool{filepath.Join(collDir, "doc.txt"): true}
	for i := 1; i < 1000; i++ {
		planned[filepath.Join(collDir, "doc-"+itoaForTest(i)+".txt")] = true
	}
	if _, err := uniqueTargetPath(collDir, "doc.txt", planned); err == nil {
		t.Fatal("expected error after 999 collisions")
	}

	// 2. SearchWorkspaceDocuments skips symlinks and scans when rootDir starts with '.'.
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		secretFile := filepath.Join(outside, "leak.md")
		_ = os.WriteFile(secretFile, []byte("magicneedle"), 0o644)

		hiddenRoot := filepath.Join(t.TempDir(), ".workspace")
		if err := os.MkdirAll(hiddenRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(hiddenRoot, "local.md"), []byte("magicneedle"), 0o644)
		if err := os.Symlink(secretFile, filepath.Join(hiddenRoot, "sym.md")); err != nil {
			t.Fatal(err)
		}
		hits, err := SearchWorkspaceDocuments(hiddenRoot, "magicneedle", 10)
		if err != nil {
			t.Fatalf("SearchWorkspaceDocuments: %v", err)
		}
		if len(hits) != 1 || filepath.Base(hits[0].Path) != "local.md" {
			t.Fatalf("expected only local.md hit (no symlink escape), got %+v", hits)
		}
	}

	// 3. ApplyOrganizePlan saves partial receipt in defer when a mid-loop rename fails.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "a.xlsx"), []byte("sheet"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "b.png"), []byte("img"), 0o644)
		imagesDir := filepath.Join(dir, "Images")
		if err := os.Mkdir(imagesDir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(imagesDir, 0o755)
		receipt, err := ApplyOrganizePlan(dir)
		if err == nil {
			t.Fatal("expected mid-loop organize failure writing into read-only Images/")
		}
		if len(receipt.Moves) != 1 {
			t.Fatalf("expected 1 completed move before failure, got %+v", receipt.Moves)
		}
		if _, rerr := os.Stat(filepath.Join(dir, organizeReceiptFilename)); rerr != nil {
			t.Fatalf("partial receipt was not persisted on error: %v", rerr)
		}
	}

	// 4. UndoOrganizeDir enforces confinement and retains failed/unsafe moves in order.
	undoDir := t.TempDir()
	outside := t.TempDir()
	escapeFrom := filepath.Join(outside, "escape.txt")
	escapeTo := filepath.Join(outside, "moved.txt")
	_ = os.WriteFile(escapeTo, []byte("x"), 0o644)
	validFrom := filepath.Join(undoDir, "ok.txt")
	validTo := filepath.Join(undoDir, "Documents", "ok.txt")
	_ = os.MkdirAll(filepath.Dir(validTo), 0o755)
	_ = os.WriteFile(validTo, []byte("ok"), 0o644)
	blockedFrom := filepath.Join(undoDir, "blocked.txt")
	blockedTo := filepath.Join(undoDir, "Documents", "blocked.txt")
	_ = os.WriteFile(blockedFrom, []byte("newer"), 0o644)
	_ = os.WriteFile(blockedTo, []byte("older"), 0o644)

	rec := OrganizeReceipt{
		Dir: undoDir,
		Moves: []OrganizeMove{
			{From: escapeFrom, To: escapeTo, Category: "Other"},
			{From: validFrom, To: validTo, Category: "Documents"},
			{From: blockedFrom, To: blockedTo, Category: "Documents"},
		},
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(undoDir, organizeReceiptFilename), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	restored, err := UndoOrganizeDir(undoDir)
	if err != nil {
		t.Fatalf("UndoOrganizeDir: %v", err)
	}
	if restored != 1 {
		t.Fatalf("restored = %d, want 1", restored)
	}
	if _, err := os.Stat(escapeFrom); !os.IsNotExist(err) {
		t.Fatal("UndoOrganizeDir escaped root directory")
	}
	rawAfter, err := os.ReadFile(filepath.Join(undoDir, organizeReceiptFilename))
	if err != nil {
		t.Fatalf("receipt should be retained for failed moves: %v", err)
	}
	var retained OrganizeReceipt
	if err := json.Unmarshal(rawAfter, &retained); err != nil {
		t.Fatal(err)
	}
	if len(retained.Moves) != 2 || retained.Moves[0].From != escapeFrom || retained.Moves[1].From != blockedFrom {
		t.Fatalf("unexpected retained moves/order: %+v", retained.Moves)
	}
}

func itoaForTest(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
