// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Xustalis/OpenPanda/internal/browser"
	"github.com/chromedp/chromedp"
)

// DeliverablePDF records what happened to the optional PDF of a deliverable pack.
//
// The PDF is deliberately not part of DeliverableManifest.Files: that list holds
// the artifacts every node can write with zero CGO and no browser, while the PDF
// needs a headless browser and may legitimately be absent. The outcome is
// reported here so a caller can tell "no PDF because this node has no browser"
// from "no PDF because the render failed", and never has to guess whether a
// .pdf file exists.
type DeliverablePDF struct {
	Produced bool   `json:"produced"`
	File     string `json:"file,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

const (
	// pdfRenderTimeout bounds one browser launch plus print, so a pack can
	// never hang on a browser that refuses to start.
	pdfRenderTimeout = 60 * time.Second
	// pdfMinBytes is the floor for a real one-page PDF. A header, a page
	// object and a trailer alone exceed it, and anything smaller is a
	// truncated or empty print rather than a document.
	pdfMinBytes = 256
	// pdfTailBytes is how much of the end of the file is searched for the
	// end-of-file marker.
	pdfTailBytes = 2048
)

// pdfChromeFinder resolves the browser that prints the pack. It is a variable so
// a test can exercise the no-browser path on a machine that does have Chrome.
var pdfChromeFinder = defaultPDFChromePath

// defaultPDFChromePath honours OPENPANDA_CHROME and otherwise reuses the node's
// own browser discovery.
func defaultPDFChromePath() string {
	if p := strings.TrimSpace(os.Getenv("OPENPANDA_CHROME")); p != "" {
		return p
	}
	return browser.FindChrome()
}

// pdfRenderURL turns a local HTML path into the file URL the browser prints.
func pdfRenderURL(htmlPath string) (string, error) {
	trimmed := strings.TrimSpace(htmlPath)
	if trimmed == "" {
		return "", errors.New("work: printable HTML path is required")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", fmt.Errorf("work: pdf source path: %w", err)
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		// A drive path needs the leading slash, or the drive letter would be
		// parsed as the host of the URL.
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	return u.String(), nil
}

// pdfPrintOptions is the page setup of the print: A4, printable margins, and
// the backgrounds of the HTML kept so the table header fill survives.
func pdfPrintOptions() []chromedp.PDFOption {
	return []chromedp.PDFOption{
		chromedp.PDFPaper(chromedp.PaperA4),
		chromedp.PDFMargin(0.4),
		chromedp.PDFPrintBackground(),
	}
}

// validatePDFBytes refuses anything that is not a real PDF, so a failed print
// can never leave behind a file that only has the .pdf name.
func validatePDFBytes(data []byte) error {
	if len(data) < pdfMinBytes {
		return fmt.Errorf("work: rendered output is %d bytes, too small to be a PDF", len(data))
	}
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return errors.New("work: rendered output does not start with a PDF header")
	}
	tail := data
	if len(tail) > pdfTailBytes {
		tail = tail[len(tail)-pdfTailBytes:]
	}
	if !bytes.Contains(tail, []byte("%%EOF")) {
		return errors.New("work: rendered output has no end-of-file marker")
	}
	// The cross-reference pointer is the last thing a writer emits, so its
	// presence is what tells a complete file from a truncated print. Page
	// objects are not used for this check: a browser is free to keep them
	// inside a compressed object stream, where a byte search cannot see them.
	if !bytes.Contains(tail, []byte("startxref")) {
		return errors.New("work: rendered output has no cross-reference table")
	}
	return nil
}

// renderHTMLToPDF prints htmlPath through a headless browser and returns the
// PDF bytes. It owns the browser and the throwaway profile, so nothing is left
// running behind it.
func renderHTMLToPDF(ctx context.Context, chromePath, htmlPath string) ([]byte, error) {
	target, err := pdfRenderURL(htmlPath)
	if err != nil {
		return nil, err
	}
	profile, err := os.MkdirTemp("", "openpanda-pdf-*")
	if err != nil {
		return nil, fmt.Errorf("work: pdf profile dir: %w", err)
	}
	defer os.RemoveAll(profile)

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chromePath),
		chromedp.UserDataDir(profile),
	)
	allocCtx, allocCancel := chromedp.NewExecAllocator(ctx, opts...)
	defer allocCancel()
	tabCtx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()

	if err := chromedp.Do(tabCtx,
		chromedp.Navigate(target),
		chromedp.WaitReady(chromedp.CSS("body")),
	); err != nil {
		return nil, fmt.Errorf("work: pdf load %s: %w", filepath.Base(htmlPath), err)
	}
	data, err := chromedp.Run(tabCtx, chromedp.PrintToPDF(pdfPrintOptions()...))
	if err != nil {
		return nil, fmt.Errorf("work: pdf print: %w", err)
	}
	return data, nil
}

// writePDFDeliverable renders htmlPath into pdfPath and reports what happened.
// It never fails its caller: a node without a browser, a browser that will not
// start, and a print that returns something that is not a PDF all end as a
// recorded reason with no file on disk.
func writePDFDeliverable(htmlPath, pdfPath string) DeliverablePDF {
	// A file left by an earlier pack must not outlive a degraded render.
	_ = os.Remove(pdfPath)

	chromePath := pdfChromeFinder()
	if chromePath == "" {
		return DeliverablePDF{Reason: "no headless browser on this node (install Chrome/Chromium or set OPENPANDA_CHROME); PRINTABLE.html is the print-ready fallback"}
	}
	if _, err := os.Stat(htmlPath); err != nil {
		return DeliverablePDF{Reason: "printable HTML is missing: " + err.Error()}
	}

	ctx, cancel := context.WithTimeout(context.Background(), pdfRenderTimeout)
	defer cancel()

	data, err := renderHTMLToPDF(ctx, chromePath, htmlPath)
	if err != nil {
		return DeliverablePDF{Reason: err.Error()}
	}
	if err := validatePDFBytes(data); err != nil {
		return DeliverablePDF{Reason: err.Error()}
	}
	if err := os.WriteFile(pdfPath, data, 0o644); err != nil {
		return DeliverablePDF{Reason: "write " + filepath.Base(pdfPath) + ": " + err.Error()}
	}
	return DeliverablePDF{
		Produced: true,
		File:     filepath.Base(pdfPath),
		Bytes:    int64(len(data)),
	}
}
