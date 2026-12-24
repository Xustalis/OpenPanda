// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"encoding/csv"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Xustalis/OpenPanda/internal/security"
)

const (
	maxDocFileBytes    = 25 << 20 // 25 MiB cap on local document reads
	maxZipEntryBytes   = 8 << 20  // 8 MiB zip-bomb cap per inner OOXML XML entry
	defaultDocMaxChars = 24000
)

// DocumentContent holds structured text and extracted tables from any supported
// local document format (.docx, .xlsx, .pptx, .pdf, .csv, .tsv, .html, .md, .txt, .ics).
type DocumentContent struct {
	Path        string               `json:"path"`
	Format      string               `json:"format"`
	Title       string               `json:"title"`
	Text        string               `json:"text"`
	Tables      []DeliverableTable   `json:"tables,omitempty"`
	Sensitivity security.Sensitivity `json:"sensitivity"`
	Truncated   bool                 `json:"truncated"`
	ByteSize    int64                `json:"byte_size"`
}

// ReadDocument reads and extracts structured content from common office, PDF,
// tabular, web, and text files using 100% pure zero-CGO Go stdlib.
func ReadDocument(path string, maxChars int) (DocumentContent, error) {
	if maxChars <= 0 {
		maxChars = defaultDocMaxChars
	}
	info, err := os.Lstat(path)
	if err != nil {
		return DocumentContent{}, fmt.Errorf("work/docreader: stat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return DocumentContent{}, fmt.Errorf("work/docreader: symlinks are not allowed")
	}
	if info.IsDir() {
		return DocumentContent{}, fmt.Errorf("work/docreader: %s is a directory", path)
	}
	if info.Size() > maxDocFileBytes {
		return DocumentContent{}, fmt.Errorf("work/docreader: file exceeds %d MiB safety limit", maxDocFileBytes>>20)
	}

	ext := strings.ToLower(filepath.Ext(path))
	doc := DocumentContent{
		Path:     path,
		Title:    filepath.Base(path),
		ByteSize: info.Size(),
	}

	switch ext {
	case ".docx":
		doc.Format = "docx"
		text, tables, err := readDOCX(path)
		if err != nil {
			return DocumentContent{}, err
		}
		doc.Text = text
		doc.Tables = tables
	case ".xlsx":
		doc.Format = "xlsx"
		text, tables, err := readXLSX(path)
		if err != nil {
			return DocumentContent{}, err
		}
		doc.Text = text
		doc.Tables = tables
	case ".pptx":
		doc.Format = "pptx"
		text, err := readPPTX(path)
		if err != nil {
			return DocumentContent{}, err
		}
		doc.Text = text
	case ".pdf":
		doc.Format = "pdf"
		text, err := readPDFText(path)
		if err != nil {
			return DocumentContent{}, err
		}
		doc.Text = text
	case ".csv", ".tsv":
		doc.Format = strings.TrimPrefix(ext, ".")
		comma := ','
		if ext == ".tsv" {
			comma = '\t'
		}
		text, tables, err := readDelimitedTable(path, comma)
		if err != nil {
			return DocumentContent{}, err
		}
		doc.Text = text
		doc.Tables = tables
	case ".html", ".htm":
		doc.Format = "html"
		raw, err := os.ReadFile(path)
		if err != nil {
			return DocumentContent{}, err
		}
		title, text := ExtractReadableHTML(string(raw))
		if title != "" {
			doc.Title = title
		}
		doc.Text = text
	default:
		doc.Format = "text"
		raw, err := os.ReadFile(path)
		if err != nil {
			return DocumentContent{}, err
		}
		if !utf8.Valid(raw) {
			return DocumentContent{}, fmt.Errorf("work/docreader: unsupported binary format %q", ext)
		}
		doc.Text = strings.TrimSpace(string(raw))
	}

	doc.Sensitivity = security.ClassifySensitivity(doc.Text)
	runes := []rune(doc.Text)
	if len(runes) > maxChars {
		doc.Text = string(runes[:maxChars]) + "\n... [truncated]"
		doc.Truncated = true
	}
	return doc, nil
}

// ExtractDocumentSnippet returns a short clean text excerpt for passive sensing
// and search indexing across Office (.docx/.xlsx/.pptx), PDF, CSV, HTML, and text files.
func ExtractDocumentSnippet(path string, maxRunes int) (string, error) {
	doc, err := ReadDocument(path, maxRunes+200)
	if err != nil {
		return "", err
	}
	if doc.Sensitivity == security.SensitivityS0 {
		return "", security.ErrS0Blocked
	}
	clean := strings.Join(strings.Fields(doc.Text), " ")
	r := []rune(clean)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "...", nil
	}
	return clean, nil
}

// --- DOCX reader ---

func readDOCX(path string) (string, []DeliverableTable, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", nil, fmt.Errorf("work/docreader: open docx zip: %w", err)
	}
	defer zr.Close()

	raw, err := readZipEntryBytes(&zr.Reader, "word/document.xml")
	if err != nil {
		return "", nil, fmt.Errorf("work/docreader: missing word/document.xml: %w", err)
	}

	dec := xml.NewDecoder(bytes.NewReader(raw))
	var out strings.Builder
	var tables []DeliverableTable

	inTable := false
	inRow := false
	inCell := false
	inPara := false
	var curPara strings.Builder
	var curCell strings.Builder
	var curRow []string
	var curTableRows [][]string

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, fmt.Errorf("work/docreader: parse docx xml: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "tbl":
				inTable = true
				curTableRows = nil
			case "tr":
				if inTable {
					inRow = true
					curRow = nil
				}
			case "tc":
				if inRow {
					inCell = true
					curCell.Reset()
				}
			case "p":
				inPara = true
				curPara.Reset()
			case "tab":
				if inCell {
					curCell.WriteByte('\t')
				} else if inPara {
					curPara.WriteByte('\t')
				}
			case "br":
				if inCell {
					curCell.WriteByte(' ')
				} else if inPara {
					curPara.WriteByte('\n')
				}
			case "t":
				var txt string
				if err := dec.DecodeElement(&txt, &t); err == nil {
					if inCell {
						curCell.WriteString(txt)
					} else if inPara {
						curPara.WriteString(txt)
					}
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "p":
				if inCell {
					if curCell.Len() > 0 && !strings.HasSuffix(curCell.String(), " ") {
						curCell.WriteByte(' ')
					}
				} else if p := strings.TrimSpace(curPara.String()); p != "" {
					out.WriteString(p)
					out.WriteString("\n\n")
				}
				inPara = false
			case "tc":
				if inCell {
					curRow = append(curRow, strings.TrimSpace(curCell.String()))
					inCell = false
				}
			case "tr":
				if inRow {
					if len(curRow) > 0 {
						curTableRows = append(curTableRows, curRow)
					}
					inRow = false
				}
			case "tbl":
				if inTable && len(curTableRows) > 0 {
					tbl := DeliverableTable{
						Name:    fmt.Sprintf("Table %d", len(tables)+1),
						Headers: curTableRows[0],
					}
					if len(curTableRows) > 1 {
						tbl.Rows = curTableRows[1:]
					}
					tables = append(tables, tbl)
					out.WriteString(renderMarkdownTable(tbl))
					out.WriteByte('\n')
				}
				inTable = false
			}
		}
	}
	return strings.TrimSpace(out.String()), tables, nil
}

// --- XLSX reader ---

func readXLSX(path string) (string, []DeliverableTable, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", nil, fmt.Errorf("work/docreader: open xlsx zip: %w", err)
	}
	defer zr.Close()

	// 1. Optional shared strings table.
	var shared []string
	if ssBytes, err := readZipEntryBytes(&zr.Reader, "xl/sharedStrings.xml"); err == nil {
		shared = parseXLSXSharedStrings(ssBytes)
	}

	// 2. Optional sheet display names from xl/workbook.xml.
	sheetNames := parseXLSXSheetNames(&zr.Reader)

	// 3. Locate xl/worksheets/sheet*.xml in numeric order.
	type sheetEntry struct {
		num  int
		name string
		file string
	}
	var sheets []sheetEntry
	sheetNumRe := regexp.MustCompile(`^xl/worksheets/sheet(\d+)\.xml$`)
	for _, f := range zr.File {
		if m := sheetNumRe.FindStringSubmatch(f.Name); m != nil {
			n, _ := strconv.Atoi(m[1])
			label := fmt.Sprintf("Sheet%d", n)
			if n >= 1 && n <= len(sheetNames) && sheetNames[n-1] != "" {
				label = sheetNames[n-1]
			}
			sheets = append(sheets, sheetEntry{num: n, name: label, file: f.Name})
		}
	}
	sort.Slice(sheets, func(i, j int) bool { return sheets[i].num < sheets[j].num })

	var tables []DeliverableTable
	var out strings.Builder
	for _, sh := range sheets {
		raw, err := readZipEntryBytes(&zr.Reader, sh.file)
		if err != nil {
			continue
		}
		rows := parseXLSXWorksheet(raw, shared)
		if len(rows) == 0 {
			continue
		}
		tbl := DeliverableTable{
			Name:    sh.name,
			Headers: rows[0],
		}
		if len(rows) > 1 {
			tbl.Rows = rows[1:]
		}
		tables = append(tables, tbl)
		fmt.Fprintf(&out, "## %s\n\n%s\n", sh.name, renderMarkdownTable(tbl))
	}
	return strings.TrimSpace(out.String()), tables, nil
}

func parseXLSXSharedStrings(raw []byte) []string {
	type si struct {
		T string `xml:"t"`
		R []struct {
			T string `xml:"t"`
		} `xml:"r"`
	}
	var sst struct {
		Items []si `xml:"si"`
	}
	if err := xml.Unmarshal(raw, &sst); err != nil {
		return nil
	}
	out := make([]string, 0, len(sst.Items))
	for _, item := range sst.Items {
		if len(item.R) > 0 {
			var sb strings.Builder
			for _, run := range item.R {
				sb.WriteString(run.T)
			}
			out = append(out, sb.String())
		} else {
			out = append(out, item.T)
		}
	}
	return out
}

func parseXLSXSheetNames(zr *zip.Reader) []string {
	raw, err := readZipEntryBytes(zr, "xl/workbook.xml")
	if err != nil {
		return nil
	}
	var wb struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := xml.Unmarshal(raw, &wb); err != nil {
		return nil
	}
	out := make([]string, 0, len(wb.Sheets))
	for _, s := range wb.Sheets {
		out = append(out, strings.TrimSpace(s.Name))
	}
	return out
}

func parseXLSXWorksheet(raw []byte, shared []string) [][]string {
	var ws struct {
		Rows []struct {
			Cells []struct {
				Ref   string `xml:"r,attr"`
				Type  string `xml:"t,attr"`
				Val   string `xml:"v"`
				IsT   string `xml:"is>t"`
				IsRun []struct {
					T string `xml:"t"`
				} `xml:"is>r"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := xml.Unmarshal(raw, &ws); err != nil {
		return nil
	}
	var out [][]string
	maxCols := 0
	for _, r := range ws.Rows {
		rowMap := make(map[int]string, len(r.Cells))
		rowMax := 0
		for i, c := range r.Cells {
			col := i
			if parsedCol := xlsxRefToCol(c.Ref); parsedCol >= 0 {
				col = parsedCol
			}
			val := ""
			switch c.Type {
			case "s":
				if idx, err := strconv.Atoi(strings.TrimSpace(c.Val)); err == nil && idx >= 0 && idx < len(shared) {
					val = shared[idx]
				}
			case "inlineStr":
				if len(c.IsRun) > 0 {
					var sb strings.Builder
					for _, run := range c.IsRun {
						sb.WriteString(run.T)
					}
					val = sb.String()
				} else {
					val = c.IsT
				}
			default:
				val = c.Val
			}
			rowMap[col] = strings.TrimSpace(val)
			if col+1 > rowMax {
				rowMax = col + 1
			}
		}
		if rowMax > maxCols {
			maxCols = rowMax
		}
		if rowMax == 0 {
			continue
		}
		row := make([]string, rowMax)
		for col, v := range rowMap {
			row[col] = v
		}
		out = append(out, row)
	}
	for i := range out {
		if len(out[i]) < maxCols {
			padded := make([]string, maxCols)
			copy(padded, out[i])
			out[i] = padded
		}
	}
	return out
}

func xlsxRefToCol(ref string) int {
	if ref == "" {
		return -1
	}
	col := 0
	found := false
	for _, ch := range ref {
		if ch >= 'A' && ch <= 'Z' {
			col = col*26 + int(ch-'A'+1)
			found = true
		} else if ch >= 'a' && ch <= 'z' {
			col = col*26 + int(ch-'a'+1)
			found = true
		} else {
			break
		}
	}
	if !found {
		return -1
	}
	return col - 1
}

// --- PPTX reader ---

func readPPTX(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("work/docreader: open pptx zip: %w", err)
	}
	defer zr.Close()

	slideRe := regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)
	type slideEntry struct {
		num  int
		file string
	}
	var slides []slideEntry
	for _, f := range zr.File {
		if m := slideRe.FindStringSubmatch(f.Name); m != nil {
			n, _ := strconv.Atoi(m[1])
			slides = append(slides, slideEntry{num: n, file: f.Name})
		}
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].num < slides[j].num })

	var out strings.Builder
	for _, sl := range slides {
		raw, err := readZipEntryBytes(&zr.Reader, sl.file)
		if err != nil {
			continue
		}
		lines := extractPPTXSlideText(raw)
		if len(lines) == 0 {
			continue
		}
		fmt.Fprintf(&out, "## Slide %d\n%s\n\n", sl.num, strings.Join(lines, "\n"))
	}
	return strings.TrimSpace(out.String()), nil
}

func extractPPTXSlideText(raw []byte) []string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var lines []string
	var cur strings.Builder
	inPara := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "p":
				inPara = true
				cur.Reset()
			case "t":
				if inPara {
					var txt string
					if dec.DecodeElement(&txt, &t) == nil {
						cur.WriteString(txt)
					}
				}
			}
		case xml.EndElement:
			if t.Name.Local == "p" && inPara {
				if line := strings.TrimSpace(cur.String()); line != "" {
					lines = append(lines, line)
				}
				inPara = false
			}
		}
	}
	return lines
}

// --- Pure-Go PDF text-layer reader ---

func readPDFText(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !bytes.Contains(raw[:minInt(len(raw), 1024)], []byte("%PDF-")) {
		return "", fmt.Errorf("work/docreader: file does not have a valid %%PDF- header")
	}

	var fragments []string
	idx := 0
	for idx < len(raw) {
		stPos := bytes.Index(raw[idx:], []byte("stream"))
		if stPos < 0 {
			break
		}
		absStart := idx + stPos
		// Inspect preceding header dictionary (~256 bytes before "stream") for /FlateDecode.
		hdrStart := absStart - 256
		if hdrStart < 0 {
			hdrStart = 0
		}
		isFlate := bytes.Contains(raw[hdrStart:absStart], []byte("/FlateDecode"))

		dataStart := absStart + len("stream")
		if dataStart < len(raw) && raw[dataStart] == '\r' {
			dataStart++
		}
		if dataStart < len(raw) && raw[dataStart] == '\n' {
			dataStart++
		}
		endRel := bytes.Index(raw[dataStart:], []byte("endstream"))
		if endRel < 0 {
			break
		}
		streamBytes := raw[dataStart : dataStart+endRel]
		idx = dataStart + endRel + len("endstream")

		decoded := streamBytes
		if isFlate {
			if zr, zerr := zlib.NewReader(bytes.NewReader(bytes.TrimSpace(streamBytes))); zerr == nil {
				if inflated, ierr := io.ReadAll(io.LimitReader(zr, maxZipEntryBytes)); ierr == nil {
					decoded = inflated
				}
				_ = zr.Close()
			}
		}
		if txt := extractPDFContentStreamText(decoded); txt != "" {
			fragments = append(fragments, txt)
		}
	}

	if len(fragments) == 0 {
		// Fallback: inspect uncompressed top-level BT..ET blocks if any.
		if txt := extractPDFContentStreamText(raw); txt != "" {
			fragments = append(fragments, txt)
		}
	}
	joined := strings.TrimSpace(strings.Join(fragments, "\n"))
	if joined == "" {
		return "[PDF contains no extractable text layer — likely a scanned image PDF]", nil
	}
	return joined, nil
}

func extractPDFContentStreamText(data []byte) string {
	var out strings.Builder
	pos := 0
	for pos < len(data) {
		bt := bytes.Index(data[pos:], []byte("BT"))
		if bt < 0 {
			break
		}
		start := pos + bt + 2
		et := bytes.Index(data[start:], []byte("ET"))
		if et < 0 {
			break
		}
		block := data[start : start+et]
		pos = start + et + 2

		if line := parsePDFTextBlock(block); line != "" {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return strings.TrimSpace(out.String())
}

func parsePDFTextBlock(block []byte) string {
	var out strings.Builder
	i := 0
	for i < len(block) {
		switch block[i] {
		case '(':
			s, next := readPDFLiteralString(block, i)
			i = next
			if s != "" {
				out.WriteString(s)
			}
		case '<':
			if i+1 < len(block) && block[i+1] == '<' {
				i += 2
				continue
			}
			s, next := readPDFHexString(block, i)
			i = next
			if s != "" {
				out.WriteString(s)
			}
		default:
			if i+2 <= len(block) && (string(block[i:i+2]) == "T*" || string(block[i:i+2]) == "TD" || string(block[i:i+2]) == "Td") {
				if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") && !strings.HasSuffix(out.String(), " ") {
					out.WriteByte(' ')
				}
			}
			i++
		}
	}
	return strings.TrimSpace(out.String())
}

func readPDFLiteralString(b []byte, start int) (string, int) {
	var buf bytes.Buffer
	depth := 0
	i := start
	for i < len(b) {
		ch := b[i]
		if ch == '(' {
			if depth > 0 {
				buf.WriteByte('(')
			}
			depth++
			i++
			continue
		}
		if ch == ')' {
			depth--
			i++
			if depth <= 0 {
				break
			}
			buf.WriteByte(')')
			continue
		}
		if ch == '\\' && i+1 < len(b) {
			i++
			switch b[i] {
			case 'n':
				buf.WriteByte('\n')
			case 'r':
				buf.WriteByte('\r')
			case 't':
				buf.WriteByte('\t')
			case '(', ')', '\\':
				buf.WriteByte(b[i])
			case '\r', '\n':
				// line continuation
			default:
				if b[i] >= '0' && b[i] <= '7' {
					val := int(b[i] - '0')
					for k := 0; k < 2 && i+1 < len(b) && b[i+1] >= '0' && b[i+1] <= '7'; k++ {
						i++
						val = val*8 + int(b[i]-'0')
					}
					buf.WriteByte(byte(val & 0xFF))
				} else {
					buf.WriteByte(b[i])
				}
			}
			i++
			continue
		}
		buf.WriteByte(ch)
		i++
	}
	return buf.String(), i
}

func readPDFHexString(b []byte, start int) (string, int) {
	end := bytes.IndexByte(b[start+1:], '>')
	if end < 0 {
		return "", len(b)
	}
	rawHex := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			return r
		}
		return -1
	}, string(b[start+1:start+1+end]))
	next := start + 1 + end + 1
	if len(rawHex)%2 == 1 {
		rawHex += "0"
	}
	decoded, err := hex.DecodeString(rawHex)
	if err != nil || len(decoded) == 0 {
		return "", next
	}
	// Handle UTF-16BE BOM (common in CJK PDFs).
	if len(decoded) >= 2 && decoded[0] == 0xFE && decoded[1] == 0xFF {
		u16 := make([]uint16, 0, (len(decoded)-2)/2)
		for j := 2; j+1 < len(decoded); j += 2 {
			u16 = append(u16, uint16(decoded[j])<<8|uint16(decoded[j+1]))
		}
		return string(utf16.Decode(u16)), next
	}
	if utf8.Valid(decoded) {
		return string(decoded), next
	}
	return "", next
}

// --- CSV/TSV & HTML helpers ---

func readDelimitedTable(path string, comma rune) (string, []DeliverableTable, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	cr := csv.NewReader(bytes.NewReader(raw))
	cr.Comma = comma
	cr.FieldsPerRecord = -1
	records, err := cr.ReadAll()
	if err != nil {
		return "", nil, fmt.Errorf("work/docreader: parse delimited file: %w", err)
	}
	if len(records) == 0 {
		return "", nil, nil
	}
	tbl := DeliverableTable{
		Name:    strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)),
		Headers: records[0],
	}
	if len(records) > 1 {
		tbl.Rows = records[1:]
	}
	return renderMarkdownTable(tbl), []DeliverableTable{tbl}, nil
}

var (
	htmlStripBlockRe = regexp.MustCompile(`(?is)<(script|style|noscript|svg|iframe)[^>]*>.*?</(script|style|noscript|svg|iframe)>`)
	htmlTitleRe      = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	htmlBreakTagRe   = regexp.MustCompile(`(?i)</?(?:p|div|br|li|tr|h[1-6]|section|article|blockquote|hr)[^>]*>`)
	htmlAnyTagRe     = regexp.MustCompile(`(?s)<[^>]+>`)
	multiSpaceRe     = regexp.MustCompile(`[ \t]{2,}`)
	multiNewlineRe   = regexp.MustCompile(`\n{3,}`)
)

// ExtractReadableHTML converts raw HTML into a clean title and readable plain
// text/Markdown body while stripping script/style blocks and decoding entities.
func ExtractReadableHTML(raw string) (title, text string) {
	if m := htmlTitleRe.FindStringSubmatch(raw); len(m) > 1 {
		title = strings.TrimSpace(html.UnescapeString(htmlAnyTagRe.ReplaceAllString(m[1], "")))
	}
	cleaned := htmlStripBlockRe.ReplaceAllString(raw, " ")
	cleaned = htmlBreakTagRe.ReplaceAllString(cleaned, "\n")
	cleaned = htmlAnyTagRe.ReplaceAllString(cleaned, " ")
	cleaned = html.UnescapeString(cleaned)
	cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
	cleaned = multiSpaceRe.ReplaceAllString(cleaned, " ")
	var lines []string
	for _, ln := range strings.Split(cleaned, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			lines = append(lines, t)
		}
	}
	text = multiNewlineRe.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
	return title, strings.TrimSpace(text)
}

func renderMarkdownTable(t DeliverableTable) string {
	if len(t.Headers) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("| " + strings.Join(escapeMDCells(t.Headers), " | ") + " |\n")
	seps := make([]string, len(t.Headers))
	for i := range seps {
		seps[i] = "---"
	}
	b.WriteString("| " + strings.Join(seps, " | ") + " |\n")
	maxRows := 200
	rows := t.Rows
	if len(rows) > maxRows {
		rows = rows[:maxRows]
	}
	for _, row := range rows {
		padded := make([]string, len(t.Headers))
		for i := 0; i < len(t.Headers) && i < len(row); i++ {
			padded[i] = row[i]
		}
		b.WriteString("| " + strings.Join(escapeMDCells(padded), " | ") + " |\n")
	}
	if len(t.Rows) > maxRows {
		fmt.Fprintf(&b, "\n_(%d total rows; showing first %d)_\n", len(t.Rows), maxRows)
	}
	return b.String()
}

func readZipEntryBytes(zr *zip.Reader, name string) ([]byte, error) {
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(io.LimitReader(rc, maxZipEntryBytes))
		}
	}
	return nil, os.ErrNotExist
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
