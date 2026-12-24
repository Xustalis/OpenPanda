// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPPTXAndUniversalDocReaderRoundTrip(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "office-pack")
	manifest, err := BuildDeliverablePack(outDir, DeliverableSpec{
		Title:    "2027 端侧智能体竞赛答辩",
		Subtitle: "OpenPanda 零 CGO Office 三件套验证",
		Sections: []DeliverableSection{
			{Heading: "核心突破", Body: "实现零 CGO 本地记忆引擎、人机共驾浏览器与多格式交付件自动生成。"},
			{Heading: "下一步里程碑", Body: "周五前提交华东赛区技术方案，并完成现场演示脚本演练。"},
		},
		Tables: []DeliverableTable{
			{
				Name:    "budget_plan",
				Headers: []string{"项目", "预算", "负责人"},
				Rows: [][]string{
					{"算力评测", "1200", "张工"},
					{"硬件样机", "3800", "李工"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildDeliverablePack: %v", err)
	}
	if len(manifest.Files) != 8 {
		t.Fatalf("expected 8 files including DECK.pptx, got %v", manifest.Files)
	}

	// 1. Validate DECK.pptx ZIP structure and read it back via ReadDocument.
	pptxPath := filepath.Join(outDir, "DECK.pptx")
	zr, err := zip.OpenReader(pptxPath)
	if err != nil {
		t.Fatalf("open DECK.pptx zip: %v", err)
	}
	hasPres, hasSlide1, hasSlide4 := false, false, false
	for _, f := range zr.File {
		switch f.Name {
		case "ppt/presentation.xml":
			hasPres = true
		case "ppt/slides/slide1.xml":
			hasSlide1 = true
		case "ppt/slides/slide4.xml":
			hasSlide4 = true
		}
	}
	_ = zr.Close()
	if !hasPres || !hasSlide1 || !hasSlide4 {
		t.Fatalf("DECK.pptx missing expected slides (cover + 2 sections + 1 table): pres=%v s1=%v s4=%v", hasPres, hasSlide1, hasSlide4)
	}

	pptxDoc, err := ReadDocument(pptxPath, 8000)
	if err != nil {
		t.Fatalf("ReadDocument(.pptx): %v", err)
	}
	if pptxDoc.Format != "pptx" || !strings.Contains(pptxDoc.Text, "2027 端侧智能体竞赛答辩") || !strings.Contains(pptxDoc.Text, "核心突破") || !strings.Contains(pptxDoc.Text, "硬件样机") {
		t.Fatalf("unexpected pptx extracted content: %+v", pptxDoc)
	}

	// 2. Read back REPORT.docx (paragraphs + table).
	docxDoc, err := ReadDocument(filepath.Join(outDir, "REPORT.docx"), 8000)
	if err != nil {
		t.Fatalf("ReadDocument(.docx): %v", err)
	}
	if docxDoc.Format != "docx" || !strings.Contains(docxDoc.Text, "零 CGO 本地记忆引擎") || len(docxDoc.Tables) != 1 {
		t.Fatalf("unexpected docx extracted content: format=%s tables=%d text=%s", docxDoc.Format, len(docxDoc.Tables), docxDoc.Text)
	}

	// 3. Read back budget-plan.xlsx (sheet + headers + numeric cells).
	xlsxDoc, err := ReadDocument(filepath.Join(outDir, "budget-plan.xlsx"), 8000)
	if err != nil {
		t.Fatalf("ReadDocument(.xlsx): %v", err)
	}
	if xlsxDoc.Format != "xlsx" || len(xlsxDoc.Tables) != 1 || len(xlsxDoc.Tables[0].Rows) != 2 || xlsxDoc.Tables[0].Rows[1][1] != "3800" {
		t.Fatalf("unexpected xlsx extracted content: %+v", xlsxDoc)
	}

	// 4. Read back PRINTABLE.html (scripts stripped, title + body extracted).
	htmlDoc, err := ReadDocument(filepath.Join(outDir, "PRINTABLE.html"), 8000)
	if err != nil {
		t.Fatalf("ReadDocument(.html): %v", err)
	}
	if htmlDoc.Format != "html" || !strings.Contains(htmlDoc.Title, "2027 端侧智能体竞赛答辩") || !strings.Contains(htmlDoc.Text, "华东赛区技术方案") {
		t.Fatalf("unexpected html extracted content: %+v", htmlDoc)
	}

	// 5. Read a real FlateDecode compressed PDF with UTF-16BE CJK + ASCII text streams.
	pdfPath := filepath.Join(t.TempDir(), "notice.pdf")
	var compStream bytes.Buffer
	zw := zlib.NewWriter(&compStream)
	// UTF-16BE BOM FEFF + "竞赛" (7ADE 8D5B)
	_, _ = zw.Write([]byte("BT /F1 12 Tf (2027 Robotics Contest Notice) Tj T* <FEFF7ADE8D5B> Tj ET"))
	_ = zw.Close()
	pdfBytes := append([]byte("%PDF-1.4\n1 0 obj\n<< /Length "+fmt.Sprint(compStream.Len())+" /Filter /FlateDecode >>\nstream\n"), compStream.Bytes()...)
	pdfBytes = append(pdfBytes, []byte("\nendstream\nendobj\n%%EOF\n")...)
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		t.Fatalf("write test pdf: %v", err)
	}
	pdfDoc, err := ReadDocument(pdfPath, 8000)
	if err != nil {
		t.Fatalf("ReadDocument(.pdf): %v", err)
	}
	if pdfDoc.Format != "pdf" || !strings.Contains(pdfDoc.Text, "2027 Robotics Contest Notice") || !strings.Contains(pdfDoc.Text, "竞赛") {
		t.Fatalf("unexpected pdf extracted content: %+v", pdfDoc)
	}
}
