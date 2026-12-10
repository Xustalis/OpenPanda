// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// WriteDOCXDeliverable generates a standards-compliant, zero-CGO OpenXML (.docx)
// Word document containing the title, subtitle, structured sections, and tables.
func WriteDOCXDeliverable(path, title, subtitle string, sections []DeliverableSection, tables []DeliverableTable) error {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	addZipEntry := func(name, content string) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write([]byte(content))
		return err
	}

	const contentTypes = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
</Types>`

	const rootRels = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>
</Relationships>`

	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	body.WriteString(`<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>`)

	writePara := func(text string, bold bool, sizeHalfPts int) {
		body.WriteString(`<w:p><w:r><w:rPr>`)
		if bold {
			body.WriteString(`<w:b/>`)
		}
		if sizeHalfPts > 0 {
			fmt.Fprintf(&body, `<w:sz w:val="%d"/><w:szCs w:val="%d"/>`, sizeHalfPts, sizeHalfPts)
		}
		body.WriteString(`</w:rPr><w:t xml:space="preserve">`)
		body.WriteString(xmlEscapeText(text))
		body.WriteString(`</w:t></w:r></w:p>`)
	}

	writePara(title, true, 36)
	if strings.TrimSpace(subtitle) != "" {
		writePara(strings.TrimSpace(subtitle), false, 22)
	}
	for _, sec := range sections {
		if h := strings.TrimSpace(sec.Heading); h != "" {
			writePara(h, true, 28)
		}
		for _, line := range strings.Split(strings.TrimSpace(sec.Body), "\n") {
			if strings.TrimSpace(line) != "" {
				writePara(strings.TrimSpace(line), false, 22)
			}
		}
	}
	for _, tbl := range tables {
		if n := strings.TrimSpace(tbl.Name); n != "" {
			writePara(n, true, 26)
		}
		body.WriteString(`<w:tbl><w:tblPr><w:tblBorders><w:top w:val="single" w:sz="4" w:color="CCCCCC"/><w:bottom w:val="single" w:sz="4" w:color="CCCCCC"/><w:insideH w:val="single" w:sz="4" w:color="E5E5E5"/></w:tblBorders></w:tblPr>`)
		if len(tbl.Headers) > 0 {
			body.WriteString(`<w:tr>`)
			for _, h := range tbl.Headers {
				body.WriteString(`<w:tc><w:p><w:r><w:rPr><w:b/></w:rPr><w:t xml:space="preserve">`)
				body.WriteString(xmlEscapeText(h))
				body.WriteString(`</w:t></w:r></w:p></w:tc>`)
			}
			body.WriteString(`</w:tr>`)
		}
		for _, row := range tbl.Rows {
			body.WriteString(`<w:tr>`)
			for _, cell := range row {
				body.WriteString(`<w:tc><w:p><w:r><w:t xml:space="preserve">`)
				body.WriteString(xmlEscapeText(cell))
				body.WriteString(`</w:t></w:r></w:p></w:tc>`)
			}
			body.WriteString(`</w:tr>`)
		}
		body.WriteString(`</w:tbl>`)
	}
	body.WriteString(`<w:sectPr/></w:body></w:document>`)

	if err := addZipEntry("[Content_Types].xml", contentTypes); err != nil {
		return err
	}
	if err := addZipEntry("_rels/.rels", rootRels); err != nil {
		return err
	}
	if err := addZipEntry("word/document.xml", body.String()); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

// WriteXLSXDeliverable generates a standards-compliant, zero-CGO OpenXML (.xlsx)
// Excel workbook from a DeliverableTable using inline strings & numeric detection.
func WriteXLSXDeliverable(path, sheetName string, headers []string, rows [][]string) error {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	addZipEntry := func(name, content string) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write([]byte(content))
		return err
	}

	safeSheet := strings.TrimSpace(sheetName)
	if safeSheet == "" {
		safeSheet = "Sheet1"
	}
	if len([]rune(safeSheet)) > 31 {
		safeSheet = string([]rune(safeSheet)[:31])
	}

	const contentTypes = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>
  <Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>
</Types>`

	const rootRels = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/>
</Relationships>`

	const wbRels = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/>
</Relationships>`

	workbook := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
  <sheets><sheet name="%s" sheetId="1" r:id="rId1"/></sheets>
</workbook>`, xmlEscapeText(safeSheet))

	var sheet strings.Builder
	sheet.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>`)
	sheet.WriteString(`<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"><sheetData>`)

	rowNum := 0
	writeRow := func(cells []string) {
		rowNum++
		fmt.Fprintf(&sheet, `<row r="%d">`, rowNum)
		for colIdx, val := range cells {
			ref := excelColName(colIdx) + strconv.Itoa(rowNum)
			trimmed := strings.TrimSpace(val)
			if trimmed != "" && isPureNumber(trimmed) {
				fmt.Fprintf(&sheet, `<c r="%s"><v>%s</v></c>`, ref, trimmed)
			} else {
				fmt.Fprintf(&sheet, `<c r="%s" t="inlineStr"><is><t xml:space="preserve">%s</t></is></c>`, ref, xmlEscapeText(val))
			}
		}
		sheet.WriteString(`</row>`)
	}
	if len(headers) > 0 {
		writeRow(headers)
	}
	for _, r := range rows {
		writeRow(r)
	}
	sheet.WriteString(`</sheetData></worksheet>`)

	if err := addZipEntry("[Content_Types].xml", contentTypes); err != nil {
		return err
	}
	if err := addZipEntry("_rels/.rels", rootRels); err != nil {
		return err
	}
	if err := addZipEntry("xl/_rels/workbook.xml.rels", wbRels); err != nil {
		return err
	}
	if err := addZipEntry("xl/workbook.xml", workbook); err != nil {
		return err
	}
	if err := addZipEntry("xl/worksheets/sheet1.xml", sheet.String()); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func excelColName(idx int) string {
	var chars []byte
	for n := idx + 1; n > 0; n = (n - 1) / 26 {
		chars = append([]byte{byte('A' + (n-1)%26)}, chars...)
	}
	return string(chars)
}

func isPureNumber(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil && !strings.ContainsAny(s, "NaNInf")
}

func xmlEscapeText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
