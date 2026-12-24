// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/page"
)

// withNoPDFBrowser makes the PDF step see a node without any browser, so the
// degradation path is exercised even on a machine that does have Chrome.
func withNoPDFBrowser(t *testing.T) {
	t.Helper()
	prev := pdfChromeFinder
	pdfChromeFinder = func() string { return "" }
	t.Cleanup(func() { pdfChromeFinder = prev })
}

func TestPDFRenderURLFromHTMLPath(t *testing.T) {
	dir := t.TempDir()
	htmlPath := filepath.Join(dir, "my report.html")
	abs, err := filepath.Abs(htmlPath)
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}

	got, err := pdfRenderURL(htmlPath)
	if err != nil {
		t.Fatalf("pdfRenderURL: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("pdfRenderURL produced an unparsable URL %q: %v", got, err)
	}
	if u.Scheme != "file" {
		t.Fatalf("expected a file:// URL, got %q", got)
	}
	if u.Host != "" {
		t.Fatalf("expected no host in %q", got)
	}
	wantPath := filepath.ToSlash(abs)
	if !strings.HasPrefix(wantPath, "/") {
		wantPath = "/" + wantPath
	}
	if u.Path != wantPath {
		t.Fatalf("expected path %q, got %q", wantPath, u.Path)
	}
	if !strings.Contains(got, "%20") {
		t.Fatalf("expected the space in the file name to be escaped, got %q", got)
	}

	if _, err := pdfRenderURL("   "); err == nil {
		t.Fatalf("expected an error for an empty HTML path")
	}
}

func TestValidatePDFBytesAcceptsOnlyRealPDFs(t *testing.T) {
	valid := append([]byte("%PDF-1.7\n1 0 obj\n<< /Type /Page >>\nendobj\n"),
		append(bytes.Repeat([]byte("x"), 512), []byte("trailer\nstartxref\n0\n%%EOF\n")...)...)
	if err := validatePDFBytes(valid); err != nil {
		t.Fatalf("expected a minimal PDF to validate, got %v", err)
	}

	padding := bytes.Repeat([]byte("x"), 4096)
	for name, data := range map[string][]byte{
		"empty":      nil,
		"too small":  []byte("%PDF-"),
		"html":       []byte("<!doctype html><html><body>not a pdf</body></html>"),
		"no trailer": append([]byte("%PDF-1.7\n1 0 obj\n<< /Type /Page >>\nendobj\n"), padding...),
		"no xref":    append([]byte("%PDF-1.7\n"), append(padding, []byte("\n%%EOF\n")...)...),
	} {
		if err := validatePDFBytes(data); err == nil {
			t.Fatalf("expected %s input to be rejected", name)
		}
	}
}

func TestPDFPrintOptionsA4WithBackground(t *testing.T) {
	var params page.PrintToPDFParams
	for _, opt := range pdfPrintOptions() {
		opt(&params)
	}
	if params.PaperWidth < 8.2 || params.PaperWidth > 8.3 || params.PaperHeight < 11.6 || params.PaperHeight > 11.7 {
		t.Fatalf("expected A4 paper in inches, got %vx%v", params.PaperWidth, params.PaperHeight)
	}
	if params.PrintBackground == nil || !*params.PrintBackground {
		t.Fatalf("expected background printing to be enabled")
	}
	if params.MarginTop == nil || params.MarginLeft == nil || *params.MarginTop <= 0 || *params.MarginLeft <= 0 {
		t.Fatalf("expected printable margins, got top=%v left=%v", params.MarginTop, params.MarginLeft)
	}
}

func TestWritePDFDeliverableDegradesWithoutBrowser(t *testing.T) {
	withNoPDFBrowser(t)

	dir := t.TempDir()
	htmlPath := filepath.Join(dir, "PRINTABLE.html")
	if err := WritePrintableHTMLDeliverable(htmlPath, "标题", "副标题",
		[]DeliverableSection{{Heading: "章节", Body: "正文"}}, nil); err != nil {
		t.Fatalf("WritePrintableHTMLDeliverable: %v", err)
	}
	pdfPath := filepath.Join(dir, "REPORT.pdf")

	out := writePDFDeliverable(htmlPath, pdfPath)
	if out.Produced {
		t.Fatalf("expected no PDF without a browser, got %+v", out)
	}
	if strings.TrimSpace(out.Reason) == "" {
		t.Fatalf("expected a recorded reason for the missing PDF, got %+v", out)
	}
	if _, err := os.Stat(pdfPath); !os.IsNotExist(err) {
		t.Fatalf("expected no PDF file to be written, stat err = %v", err)
	}
}

// TestBuildDeliverablePackSkipPDFWritesNoPDF pins the speculative-work
// contract: a caller that opts out gets no PDF even when a browser is present,
// and the manifest says why rather than looking like a failed render.
func TestBuildDeliverablePackSkipPDFWritesNoPDF(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "pack")
	manifest, err := BuildDeliverablePack(outDir, DeliverableSpec{
		Title:    "后台预制不渲染 PDF",
		Subtitle: "OpenPanda speculative pack",
		Sections: []DeliverableSection{{Heading: "结论", Body: "后台预制不得拉起浏览器。"}},
		SkipPDF:  true,
	})
	if err != nil {
		t.Fatalf("BuildDeliverablePack with SkipPDF: %v", err)
	}
	if manifest.PDF.Produced {
		t.Fatalf("SkipPDF must not produce a PDF, got %+v", manifest.PDF)
	}
	if strings.TrimSpace(manifest.PDF.Reason) == "" {
		t.Fatalf("manifest must record why the PDF is missing, got %+v", manifest.PDF)
	}
	if _, err := os.Stat(filepath.Join(outDir, "REPORT.pdf")); !os.IsNotExist(err) {
		t.Fatalf("SkipPDF must leave no REPORT.pdf on disk, stat err = %v", err)
	}
}

func TestBuildDeliverablePackWithoutBrowserWritesNoPDF(t *testing.T) {
	withNoPDFBrowser(t)

	outDir := filepath.Join(t.TempDir(), "pack")
	manifest, err := BuildDeliverablePack(outDir, DeliverableSpec{
		Title:    "无浏览器降级验证",
		Subtitle: "OpenPanda PDF degradation",
		Sections: []DeliverableSection{{Heading: "结论", Body: "PDF 缺失时不得伪造文件。"}},
		Tables: []DeliverableTable{{
			Name:    "plan",
			Headers: []string{"项目", "状态"},
			Rows:    [][]string{{"PDF", "跳过"}},
		}},
	})
	if err != nil {
		t.Fatalf("BuildDeliverablePack must still succeed without a browser: %v", err)
	}
	if len(manifest.Files) != 8 {
		t.Fatalf("expected the 8 zero-CGO files to be unchanged, got %v", manifest.Files)
	}
	if manifest.PDF.Produced {
		t.Fatalf("manifest must not claim a PDF was produced, got %+v", manifest.PDF)
	}
	if strings.TrimSpace(manifest.PDF.Reason) == "" {
		t.Fatalf("manifest must record why the PDF is missing, got %+v", manifest.PDF)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("read output dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".pdf") {
			t.Fatalf("expected no .pdf file on disk, found %s", e.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(outDir, "PRINTABLE.html")); err != nil {
		t.Fatalf("PRINTABLE.html must survive the degradation: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(outDir, "MANIFEST.json"))
	if err != nil {
		t.Fatalf("read MANIFEST.json: %v", err)
	}
	var onDisk DeliverableManifest
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatalf("MANIFEST.json must stay valid JSON: %v", err)
	}
	if onDisk.PDF.Produced || strings.TrimSpace(onDisk.PDF.Reason) == "" {
		t.Fatalf("on-disk manifest must record the degraded PDF outcome, got %+v", onDisk.PDF)
	}
}

func TestWritePDFDeliverableWithHeadlessBrowser(t *testing.T) {
	chromePath := pdfChromeFinder()
	if chromePath == "" {
		t.Skip("no headless browser available (install Chrome/Chromium or set OPENPANDA_CHROME)")
	}

	dir := t.TempDir()
	htmlPath := filepath.Join(dir, "PRINTABLE.html")
	if err := WritePrintableHTMLDeliverable(htmlPath,
		"2027 端侧智能体竞赛答辩",
		"OpenPanda PDF 渲染验证",
		[]DeliverableSection{{Heading: "核心突破", Body: "零 CGO 交付件与真实 PDF 输出。"}},
		[]DeliverableTable{{
			Name:    "budget",
			Headers: []string{"项目", "预算"},
			Rows:    [][]string{{"算力评测", "1200"}},
		}}); err != nil {
		t.Fatalf("WritePrintableHTMLDeliverable: %v", err)
	}
	pdfPath := filepath.Join(dir, "REPORT.pdf")

	out := writePDFDeliverable(htmlPath, pdfPath)
	if !out.Produced {
		t.Fatalf("expected a real PDF from %s, got outcome %+v", chromePath, out)
	}
	if out.File != "REPORT.pdf" {
		t.Fatalf("expected the manifest entry to name REPORT.pdf, got %q", out.File)
	}

	data, err := os.ReadFile(pdfPath)
	if err != nil {
		t.Fatalf("read rendered PDF: %v", err)
	}
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		t.Fatalf("rendered file does not start with a PDF header: %q", data[:minInt(len(data), 16)])
	}
	if err := validatePDFBytes(data); err != nil {
		t.Fatalf("rendered PDF is not structurally valid: %v", err)
	}
	if int64(len(data)) != out.Bytes {
		t.Fatalf("manifest reports %d bytes, file has %d", out.Bytes, len(data))
	}
}
