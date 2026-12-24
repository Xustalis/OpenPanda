// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildDeliverablePackProducesValidOOXMLDocxAndXlsx(t *testing.T) {
	outDir := t.TempDir()
	m, err := BuildDeliverablePack(outDir, DeliverableSpec{
		Title:    "机器人竞赛技术报告",
		Subtitle: "OpenPanda v0.2.0 成品交付测试",
		Sections: []DeliverableSection{
			{Heading: "一、核心方案", Body: "采用纯 Go 零 CGO 内核与人机共驾浏览器。"},
		},
		Tables: []DeliverableTable{
			{
				Name:    "里程碑",
				Headers: []string{"阶段", "预算", "状态"},
				Rows:    [][]string{{"初赛", "1500", "进行中"}, {"决赛", "3000", "筹备"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildDeliverablePack failed: %v", err)
	}
	hasDocx, hasXlsx := false, false
	for _, f := range m.Files {
		if f == "REPORT.docx" {
			hasDocx = true
		}
		if strings.HasSuffix(f, ".xlsx") {
			hasXlsx = true
		}
	}
	if !hasDocx || !hasXlsx {
		t.Fatalf("expected REPORT.docx and *.xlsx in manifest files, got %v", m.Files)
	}

	// Verify REPORT.docx is a valid ZIP OOXML archive containing word/document.xml with Chinese text.
	zr, err := zip.OpenReader(filepath.Join(outDir, "REPORT.docx"))
	if err != nil {
		t.Fatalf("open REPORT.docx zip: %v", err)
	}
	defer zr.Close()
	foundDocXML := false
	for _, f := range zr.File {
		if f.Name == "word/document.xml" {
			rc, _ := f.Open()
			data, _ := io.ReadAll(rc)
			_ = rc.Close()
			if strings.Contains(string(data), "机器人竞赛技术报告") && strings.Contains(string(data), "纯 Go 零 CGO") {
				foundDocXML = true
			}
		}
	}
	if !foundDocXML {
		t.Fatalf("word/document.xml missing expected report content")
	}

	// Verify *.xlsx is a valid ZIP OOXML workbook containing xl/worksheets/sheet1.xml with numeric & text cells.
	var xlsxFile string
	for _, f := range m.Files {
		if strings.HasSuffix(f, ".xlsx") {
			xlsxFile = filepath.Join(outDir, f)
		}
	}
	xr, err := zip.OpenReader(xlsxFile)
	if err != nil {
		t.Fatalf("open xlsx zip: %v", err)
	}
	defer xr.Close()
	foundSheetXML := false
	for _, f := range xr.File {
		if f.Name == "xl/worksheets/sheet1.xml" {
			rc, _ := f.Open()
			data, _ := io.ReadAll(rc)
			_ = rc.Close()
			if strings.Contains(string(data), "<v>1500</v>") && strings.Contains(string(data), "初赛") {
				foundSheetXML = true
			}
		}
	}
	if !foundSheetXML {
		t.Fatalf("xl/worksheets/sheet1.xml missing expected table cells")
	}
}

func TestComputerUseAccessibilityInspectTrustZoneAndTreeFormat(t *testing.T) {
	ctrl := &ComputerUseController{
		InspectFunc: func(_ context.Context, appName string, _ int) (UISnapshot, error) {
			return UISnapshot{
				Platform:    "darwin",
				AppName:     appName,
				WindowTitle: "报名系统",
				Elements: []UIElement{
					{Ref: "@u1", Role: "AXButton", Name: "提交审核", X: 420, Y: 680, W: 90, H: 32},
					{Ref: "@u2", Role: "AXTextField", Name: "团队名称", Value: "OpenPanda", X: 200, Y: 300, W: 240, H: 28},
				},
			}, nil
		},
	}

	// Non-local/non-mesh trust zone MUST be rejected fail-closed.
	if _, err := ctrl.InspectUI(context.Background(), "open", "Safari", 20); !errors.Is(err, ErrTrustZoneDenied) {
		t.Fatalf("expected ErrTrustZoneDenied for open zone, got %v", err)
	}

	snap, err := ctrl.InspectUI(context.Background(), "local", "Safari", 20)
	if err != nil {
		t.Fatalf("InspectUI failed: %v", err)
	}
	tree := snap.FormatTree()
	if !strings.Contains(tree, "@u1") || !strings.Contains(tree, "提交审核") || !strings.Contains(tree, "OpenPanda") {
		t.Fatalf("unexpected formatted semantic UI tree:\n%s", tree)
	}
}
