// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildDeliverablePackMultiFormatAndXSSSafe(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "contest-pack")
	manifest, err := BuildDeliverablePack(outDir, DeliverableSpec{
		Title:    "2027 华东赛区方案对比 <script>alert(1)</script>",
		Subtitle: "OpenPanda Deliverable Engine Verification",
		Sections: []DeliverableSection{
			{Heading: "结论先行", Body: "优先提交 A 方案，确保在 2027-06-15 前完成本地材料复核。"},
		},
		Tables: []DeliverableTable{
			{
				Name:    "comparison_matrix",
				Headers: []string{"方案", "周期", "风险"},
				Rows: [][]string{
					{"方案A", "2周", "低 (可控)"},
					{"方案B", "4周", "高 <untrusted>"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildDeliverablePack: %v", err)
	}
	if len(manifest.Files) != 8 {
		t.Fatalf("expected 8 deliverable files (md, docx, pptx, html, csv, xls, xlsx, manifest), got %v", manifest.Files)
	}

	// Verify UTF-8 BOM CSV.
	csvRaw, err := os.ReadFile(filepath.Join(outDir, "comparison-matrix.csv"))
	if err != nil {
		t.Fatalf("read csv: %v", err)
	}
	if !bytes.HasPrefix(csvRaw, []byte{0xEF, 0xBB, 0xBF}) || !strings.Contains(string(csvRaw), "方案A") {
		t.Fatalf("CSV missing UTF-8 BOM or CJK rows")
	}

	// Verify Excel-compatible SpreadsheetML parses cleanly as valid XML.
	xlsRaw, err := os.ReadFile(filepath.Join(outDir, "comparison-matrix.xls"))
	if err != nil {
		t.Fatalf("read xls: %v", err)
	}
	dec := xml.NewDecoder(bytes.NewReader(xlsRaw))
	for {
		if _, err := dec.Token(); err != nil {
			if err.Error() == "EOF" {
				break
			}
			t.Fatalf("SpreadsheetML invalid XML: %v", err)
		}
	}

	// Verify printable HTML escapes untrusted script tags.
	htmlRaw, err := os.ReadFile(filepath.Join(outDir, "PRINTABLE.html"))
	if err != nil {
		t.Fatalf("read html: %v", err)
	}
	htmlStr := string(htmlRaw)
	if strings.Contains(htmlStr, "<script>alert(1)</script>") {
		t.Fatalf("XSS vulnerability: raw <script> tag was not escaped in PRINTABLE.html")
	}
	if !strings.Contains(htmlStr, "@media print") || !strings.Contains(htmlStr, "结论先行") {
		t.Fatalf("PRINTABLE.html missing print CSS or section content")
	}
}
