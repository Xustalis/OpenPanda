// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"os"
	"path/filepath"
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
