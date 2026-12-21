// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DeliverableSection is one titled Markdown/HTML section in a deliverable report.
type DeliverableSection struct {
	Heading string `json:"heading"`
	Body    string `json:"body"`
}

// DeliverableTable is one structured tabular sheet exported to CSV, Excel SpreadsheetML, and HTML.
type DeliverableTable struct {
	Name    string     `json:"name"`
	Headers []string   `json:"headers"`
	Rows    [][]string `json:"rows"`
}

// DeliverableSpec describes a multi-format user deliverable pack produced with zero CGO.
type DeliverableSpec struct {
	Title    string               `json:"title"`
	Subtitle string               `json:"subtitle,omitempty"`
	Sections []DeliverableSection `json:"sections"`
	Tables   []DeliverableTable   `json:"tables,omitempty"`
	// SkipPDF suppresses the browser-rendered PDF. Speculative background work
	// sets it: rendering launches a browser for a file the prefab card does not
	// even list, so the path would pay the cost and show nothing.
	SkipPDF bool `json:"skip_pdf,omitempty"`
}

// DeliverableManifest records every generated file inside the isolated output directory.
type DeliverableManifest struct {
	Title       string   `json:"title"`
	GeneratedAt string   `json:"generated_at"`
	OutputDir   string   `json:"output_dir"`
	Files       []string `json:"files"`
	// PDF is the outcome of the browser-rendered REPORT.pdf. It is kept out of
	// Files on purpose: Files lists what every node writes without a browser,
	// and a pack must be able to say "no PDF, and here is why" instead of
	// silently shipping a print-ready HTML only.
	PDF DeliverablePDF `json:"pdf"`
}

// BuildDeliverablePack writes a complete, immediately usable zero-CGO deliverable
// pack (.md report, UTF-8 BOM .csv, Excel-compatible SpreadsheetML .xls,
// print/PDF-ready .html, and MANIFEST.json) into outDir.
func BuildDeliverablePack(outDir string, spec DeliverableSpec) (DeliverableManifest, error) {
	if strings.TrimSpace(outDir) == "" {
		return DeliverableManifest{}, fmt.Errorf("work: deliverable output directory is required")
	}
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		title = "OpenPanda Deliverable"
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return DeliverableManifest{}, fmt.Errorf("work: create deliverable dir: %w", err)
	}

	var files []string

	// 1. Markdown report + real zero-CGO OOXML Word document (.docx).
	mdPath := filepath.Join(outDir, "REPORT.md")
	if err := WriteMarkdownDeliverable(mdPath, title, spec.Subtitle, spec.Sections, spec.Tables); err != nil {
		return DeliverableManifest{}, err
	}
	files = append(files, "REPORT.md")

	docxPath := filepath.Join(outDir, "REPORT.docx")
	if err := WriteDOCXDeliverable(docxPath, title, spec.Subtitle, spec.Sections, spec.Tables); err != nil {
		return DeliverableManifest{}, err
	}
	files = append(files, "REPORT.docx")

	pptxPath := filepath.Join(outDir, "DECK.pptx")
	if err := WritePPTXDeliverable(pptxPath, title, spec.Subtitle, spec.Sections, spec.Tables); err != nil {
		return DeliverableManifest{}, err
	}
	files = append(files, "DECK.pptx")

	// 2. Printable / PDF-ready self-contained HTML report.
	htmlPath := filepath.Join(outDir, "PRINTABLE.html")
	if err := WritePrintableHTMLDeliverable(htmlPath, title, spec.Subtitle, spec.Sections, spec.Tables); err != nil {
		return DeliverableManifest{}, err
	}
	files = append(files, "PRINTABLE.html")

	// 3. Structured tables -> UTF-8 BOM CSV + Excel-compatible SpreadsheetML (.xls).
	for idx, tbl := range spec.Tables {
		base := safeFileStem(tbl.Name)
		if base == "" {
			base = fmt.Sprintf("table-%d", idx+1)
		}
		csvName := base + ".csv"
		if err := WriteCSVDeliverable(filepath.Join(outDir, csvName), tbl.Headers, tbl.Rows); err != nil {
			return DeliverableManifest{}, err
		}
		files = append(files, csvName)

		xlsName := base + ".xls"
		if err := WriteSpreadsheetMLDeliverable(filepath.Join(outDir, xlsName), tbl.Name, tbl.Headers, tbl.Rows); err != nil {
			return DeliverableManifest{}, err
		}
		files = append(files, xlsName)

		xlsxName := base + ".xlsx"
		if err := WriteXLSXDeliverable(filepath.Join(outDir, xlsxName), tbl.Name, tbl.Headers, tbl.Rows); err != nil {
			return DeliverableManifest{}, err
		}
		files = append(files, xlsxName)
	}

	// 4. Real PDF printed from PRINTABLE.html by a headless browser. A node
	// without one still gets a complete pack: the reason is recorded and no
	// file is written.
	pdf := DeliverablePDF{Reason: "skipped by caller"}
	if !spec.SkipPDF {
		pdf = writePDFDeliverable(htmlPath, filepath.Join(outDir, "REPORT.pdf"))
	}

	manifest := DeliverableManifest{
		Title:       title,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		OutputDir:   outDir,
		Files:       files,
		PDF:         pdf,
	}
	raw, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(outDir, "MANIFEST.json"), append(raw, '\n'), 0o644); err != nil {
		return DeliverableManifest{}, err
	}
	manifest.Files = append(manifest.Files, "MANIFEST.json")
	return manifest, nil
}

// WriteMarkdownDeliverable writes a clean Markdown report including GFM tables.
func WriteMarkdownDeliverable(path, title, subtitle string, sections []DeliverableSection, tables []DeliverableTable) error {
	var b strings.Builder
	b.WriteString("# " + title + "\n\n")
	if strings.TrimSpace(subtitle) != "" {
		b.WriteString("_" + strings.TrimSpace(subtitle) + "_\n\n")
	}
	for _, s := range sections {
		if strings.TrimSpace(s.Heading) != "" {
			b.WriteString("## " + strings.TrimSpace(s.Heading) + "\n\n")
		}
		if strings.TrimSpace(s.Body) != "" {
			b.WriteString(strings.TrimSpace(s.Body) + "\n\n")
		}
	}
	for _, t := range tables {
		if strings.TrimSpace(t.Name) != "" {
			b.WriteString("## " + strings.TrimSpace(t.Name) + "\n\n")
		}
		if len(t.Headers) > 0 {
			b.WriteString("| " + strings.Join(escapeMDCells(t.Headers), " | ") + " |\n")
			seps := make([]string, len(t.Headers))
			for i := range seps {
				seps[i] = "---"
			}
			b.WriteString("| " + strings.Join(seps, " | ") + " |\n")
			for _, row := range t.Rows {
				padded := make([]string, len(t.Headers))
				for i := 0; i < len(t.Headers) && i < len(row); i++ {
					padded[i] = row[i]
				}
				b.WriteString("| " + strings.Join(escapeMDCells(padded), " | ") + " |\n")
			}
			b.WriteString("\n")
		}
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func escapeMDCells(cells []string) []string {
	out := make([]string, len(cells))
	for i, c := range cells {
		c = strings.ReplaceAll(c, "|", "\\|")
		c = strings.ReplaceAll(c, "\n", " ")
		out[i] = strings.TrimSpace(c)
	}
	return out
}

// WriteCSVDeliverable writes an RFC 4180 CSV prefixed with UTF-8 BOM so Excel
// and Numbers open CJK text cleanly without mojibake.
func WriteCSVDeliverable(path string, headers []string, rows [][]string) error {
	var buf bytes.Buffer
	// UTF-8 BOM for Microsoft Excel compatibility with non-ASCII text.
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	if len(headers) > 0 {
		if err := w.Write(headers); err != nil {
			return err
		}
	}
	for _, row := range rows {
		if err := w.Write(row); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

// WriteSpreadsheetMLDeliverable writes an Excel-compatible SpreadsheetML 2003
// XML workbook (.xls) with zero external dependencies and full XML escaping.
func WriteSpreadsheetMLDeliverable(path, sheetName string, headers []string, rows [][]string) error {
	sheet := strings.TrimSpace(sheetName)
	if sheet == "" {
		sheet = "Sheet1"
	}
	if len([]rune(sheet)) > 31 {
		sheet = string([]rune(sheet)[:31])
	}
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<?mso-application progid="Excel.Sheet"?>` + "\n")
	b.WriteString(`<Workbook xmlns="urn:schemas-microsoft-com:office:spreadsheet" xmlns:ss="urn:schemas-microsoft-com:office:spreadsheet">` + "\n")
	b.WriteString(`  <Styles><Style ss:ID="Header"><Font ss:Bold="1"/></Style></Styles>` + "\n")
	b.WriteString(`  <Worksheet ss:Name="`)
	_ = xml.EscapeText(&b, []byte(sheet))
	b.WriteString(`"><Table>` + "\n")

	if len(headers) > 0 {
		b.WriteString(`    <Row ss:StyleID="Header">`)
		for _, h := range headers {
			b.WriteString(`<Cell><Data ss:Type="String">`)
			_ = xml.EscapeText(&b, []byte(h))
			b.WriteString(`</Data></Cell>`)
		}
		b.WriteString("</Row>\n")
	}
	for _, row := range rows {
		b.WriteString(`    <Row>`)
		for _, cell := range row {
			b.WriteString(`<Cell><Data ss:Type="String">`)
			_ = xml.EscapeText(&b, []byte(cell))
			b.WriteString(`</Data></Cell>`)
		}
		b.WriteString("</Row>\n")
	}
	b.WriteString("  </Table></Worksheet>\n</Workbook>\n")
	return os.WriteFile(path, b.Bytes(), 0o644)
}

// WritePrintableHTMLDeliverable writes a self-contained, XSS-escaped, print/PDF-ready
// HTML document with clean typography and zero external asset dependencies.
func WritePrintableHTMLDeliverable(path, title, subtitle string, sections []DeliverableSection, tables []DeliverableTable) error {
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html lang=\"zh-CN\">\n<head>\n<meta charset=\"utf-8\">\n<title>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</title>\n<style>\n")
	b.WriteString("body{font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,'PingFang SC','Microsoft YaHei',sans-serif;max-width:860px;margin:32px auto;padding:0 20px;color:#111827;line-height:1.6;}\n")
	b.WriteString("h1{font-size:24px;margin:0 0 6px;border-bottom:2px solid #111827;padding-bottom:8px;}\n")
	b.WriteString(".subtitle{color:#4b5563;font-size:13px;margin-bottom:24px;}\n")
	b.WriteString("h2{font-size:17px;margin-top:24px;color:#1f2937;}\n")
	b.WriteString("p{white-space:pre-wrap;margin:8px 0 14px;}\n")
	b.WriteString("table{width:100%;border-collapse:collapse;margin:14px 0;font-size:13px;}\n")
	b.WriteString("th,td{border:1px solid #d1d5db;padding:8px 10px;text-align:left;vertical-align:top;}\n")
	b.WriteString("th{background:#f3f4f6;font-weight:600;}\n")
	b.WriteString("@media print{body{margin:0;max-width:none;}h2{page-break-after:avoid;}table{page-break-inside:auto;}}\n")
	b.WriteString("</style>\n</head>\n<body>\n<h1>")
	b.WriteString(html.EscapeString(title))
	b.WriteString("</h1>\n")
	if strings.TrimSpace(subtitle) != "" {
		b.WriteString(`<div class="subtitle">` + html.EscapeString(strings.TrimSpace(subtitle)) + "</div>\n")
	}
	for _, s := range sections {
		if strings.TrimSpace(s.Heading) != "" {
			b.WriteString("<h2>" + html.EscapeString(strings.TrimSpace(s.Heading)) + "</h2>\n")
		}
		if strings.TrimSpace(s.Body) != "" {
			b.WriteString("<p>" + html.EscapeString(strings.TrimSpace(s.Body)) + "</p>\n")
		}
	}
	for _, t := range tables {
		if strings.TrimSpace(t.Name) != "" {
			b.WriteString("<h2>" + html.EscapeString(strings.TrimSpace(t.Name)) + "</h2>\n")
		}
		if len(t.Headers) > 0 {
			b.WriteString("<table><thead><tr>")
			for _, h := range t.Headers {
				b.WriteString("<th>" + html.EscapeString(h) + "</th>")
			}
			b.WriteString("</tr></thead><tbody>\n")
			for _, row := range t.Rows {
				b.WriteString("<tr>")
				for i := 0; i < len(t.Headers); i++ {
					val := ""
					if i < len(row) {
						val = row[i]
					}
					b.WriteString("<td>" + html.EscapeString(val) + "</td>")
				}
				b.WriteString("</tr>\n")
			}
			b.WriteString("</tbody></table>\n")
		}
	}
	b.WriteString("</body>\n</html>\n")
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func safeFileStem(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == '-' || r == '_' || r == ' ' {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
