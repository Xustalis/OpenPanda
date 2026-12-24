// SPDX-License-Identifier: AGPL-3.0-or-later

package work

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"strings"
)

// WritePPTXDeliverable writes a standards-compliant OOXML PowerPoint slide deck
// (.pptx) using pure Go archive/zip + PresentationML XML with zero CGO or
// external dependencies. Opens natively in PowerPoint, Keynote, WPS, and LibreOffice.
func WritePPTXDeliverable(path, title, subtitle string, sections []DeliverableSection, tables []DeliverableTable) error {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "OpenPanda Presentation"
	}

	type slideDef struct {
		xml string
	}
	var slides []slideDef

	// Slide 1: Cover slide (title + subtitle).
	slides = append(slides, slideDef{xml: buildPPTXCoverSlideXML(title, strings.TrimSpace(subtitle))})

	// Section slides (one clean slide per section; long bodies wrap naturally).
	for _, sec := range sections {
		heading := strings.TrimSpace(sec.Heading)
		body := strings.TrimSpace(sec.Body)
		if heading == "" && body == "" {
			continue
		}
		if heading == "" {
			heading = title
		}
		slides = append(slides, slideDef{xml: buildPPTXContentSlideXML(heading, body)})
	}

	// Table slides (native OOXML <a:tbl> grid per DeliverableTable).
	for idx, tbl := range tables {
		if len(tbl.Headers) == 0 && len(tbl.Rows) == 0 {
			continue
		}
		name := strings.TrimSpace(tbl.Name)
		if name == "" {
			name = fmt.Sprintf("Table %d", idx+1)
		}
		slides = append(slides, slideDef{xml: buildPPTXTableSlideXML(name, tbl.Headers, tbl.Rows)})
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	if err := addZipText(zw, "[Content_Types].xml", buildPPTXContentTypes(len(slides))); err != nil {
		return err
	}
	if err := addZipText(zw, "_rels/.rels", pptxRootRelsXML); err != nil {
		return err
	}
	if err := addZipText(zw, "ppt/presentation.xml", buildPPTXPresentationXML(len(slides))); err != nil {
		return err
	}
	if err := addZipText(zw, "ppt/_rels/presentation.xml.rels", buildPPTXPresentationRelsXML(len(slides))); err != nil {
		return err
	}
	if err := addZipText(zw, "ppt/slideMasters/slideMaster1.xml", pptxSlideMasterXML); err != nil {
		return err
	}
	if err := addZipText(zw, "ppt/slideMasters/_rels/slideMaster1.xml.rels", pptxSlideMasterRelsXML); err != nil {
		return err
	}
	if err := addZipText(zw, "ppt/slideLayouts/slideLayout1.xml", pptxSlideLayoutXML); err != nil {
		return err
	}
	if err := addZipText(zw, "ppt/slideLayouts/_rels/slideLayout1.xml.rels", pptxSlideLayoutRelsXML); err != nil {
		return err
	}
	if err := addZipText(zw, "ppt/theme/theme1.xml", pptxThemeXML); err != nil {
		return err
	}

	for i, s := range slides {
		slideNum := i + 1
		if err := addZipText(zw, fmt.Sprintf("ppt/slides/slide%d.xml", slideNum), s.xml); err != nil {
			return err
		}
		if err := addZipText(zw, fmt.Sprintf("ppt/slides/_rels/slide%d.xml.rels", slideNum), pptxSlideRelsXML); err != nil {
			return err
		}
	}

	if err := zw.Close(); err != nil {
		return fmt.Errorf("work/pptx: finalize zip: %w", err)
	}
	return os.WriteFile(path, buf.Bytes(), 0o644)
}

func addZipText(zw *zip.Writer, name, body string) error {
	w, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = w.Write([]byte(body))
	return err
}

func buildPPTXContentTypes(slideCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">`)
	b.WriteString(`<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>`)
	b.WriteString(`<Default Extension="xml" ContentType="application/xml"/>`)
	b.WriteString(`<Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/slideMasters/slideMaster1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slideMaster+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/slideLayouts/slideLayout1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slideLayout+xml"/>`)
	b.WriteString(`<Override PartName="/ppt/theme/theme1.xml" ContentType="application/vnd.openxmlformats-officedocument.theme+xml"/>`)
	for i := 1; i <= slideCount; i++ {
		fmt.Fprintf(&b, `<Override PartName="/ppt/slides/slide%d.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>`, i)
	}
	b.WriteString(`</Types>`)
	return b.String()
}

func buildPPTXPresentationXML(slideCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:presentation xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:sldMasterIdLst><p:sldMasterId id="2147483648" r:id="rId1"/></p:sldMasterIdLst>`)
	b.WriteString(`<p:sldIdLst>`)
	for i := 1; i <= slideCount; i++ {
		fmt.Fprintf(&b, `<p:sldId id="%d" r:id="rId%d"/>`, 255+i, i+1)
	}
	b.WriteString(`</p:sldIdLst>`)
	// Standard 16:9 widescreen (13.333 in x 7.5 in in EMUs).
	b.WriteString(`<p:sldSz cx="12192000" cy="6858000"/>`)
	b.WriteString(`<p:notesSz cx="6858000" cy="9144000"/>`)
	b.WriteString(`</p:presentation>`)
	return b.String()
}

func buildPPTXPresentationRelsXML(slideCount int) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	b.WriteString(`<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideMaster" Target="slideMasters/slideMaster1.xml"/>`)
	for i := 1; i <= slideCount; i++ {
		fmt.Fprintf(&b, `<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide%d.xml"/>`, i+1, i)
	}
	b.WriteString(`</Relationships>`)
	return b.String()
}

func buildPPTXCoverSlideXML(title, subtitle string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:bg><p:bgPr><a:solidFill><a:srgbClr val="0F172A"/></a:solidFill><a:effectLst/></p:bgPr></p:bg><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr/>`)
	// Title box
	b.WriteString(pptxTextBox(2, "Title", 914400, 2100000, 10363200, 1600000, []string{title}, 4000, true, "F8FAFC"))
	if subtitle != "" {
		b.WriteString(pptxTextBox(3, "Subtitle", 914400, 3900000, 10363200, 900000, []string{subtitle}, 2000, false, "94A3B8"))
	}
	b.WriteString(`</p:spTree></p:cSld></p:sld>`)
	return b.String()
}

func buildPPTXContentSlideXML(heading, body string) string {
	var lines []string
	for _, raw := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(raw); t != "" {
			lines = append(lines, t)
		}
	}
	if len(lines) > 14 {
		lines = append(lines[:13], "... (见完整 REPORT.md / REPORT.docx)")
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:bg><p:bgPr><a:solidFill><a:srgbClr val="FFFFFF"/></a:solidFill><a:effectLst/></p:bgPr></p:bg><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr/>`)
	b.WriteString(pptxTextBox(2, "Heading", 685800, 457200, 10820400, 820000, []string{heading}, 2800, true, "0F172A"))
	b.WriteString(pptxTextBox(3, "Body", 685800, 1450000, 10820400, 4800000, lines, 1700, false, "334155"))
	b.WriteString(`</p:spTree></p:cSld></p:sld>`)
	return b.String()
}

func buildPPTXTableSlideXML(title string, headers []string, rows [][]string) string {
	cols := len(headers)
	if cols == 0 && len(rows) > 0 {
		cols = len(rows[0])
	}
	if cols == 0 {
		return buildPPTXContentSlideXML(title, "")
	}
	// Cap displayed rows per slide so table stays crisp and legible.
	maxRows := 10
	displayRows := rows
	if len(displayRows) > maxRows {
		displayRows = displayRows[:maxRows]
	}

	totalWidth := 10820400
	colW := totalWidth / cols

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	b.WriteString(`<p:sld xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">`)
	b.WriteString(`<p:cSld><p:bg><p:bgPr><a:solidFill><a:srgbClr val="FFFFFF"/></a:solidFill><a:effectLst/></p:bgPr></p:bg><p:spTree>`)
	b.WriteString(`<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr/>`)
	b.WriteString(pptxTextBox(2, "TableTitle", 685800, 457200, 10820400, 760000, []string{title}, 2600, true, "0F172A"))

	b.WriteString(`<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="3" name="Table"/><p:cNvGraphicFramePr><a:graphicFrameLocks noGrp="1"/></p:cNvGraphicFramePr><p:nvPr/></p:nvGraphicFramePr>`)
	b.WriteString(`<p:xfrm><a:off x="685800" y="1380000"/><a:ext cx="10820400" cy="4600000"/></p:xfrm>`)
	b.WriteString(`<a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/table"><a:tbl><a:tblPr firstRow="1" bandRow="1"/><a:tblGrid>`)
	for i := 0; i < cols; i++ {
		fmt.Fprintf(&b, `<a:gridCol w="%d"/>`, colW)
	}
	b.WriteString(`</a:tblGrid>`)

	writeRow := func(cells []string, isHeader bool) {
		b.WriteString(`<a:tr h="380000">`)
		for i := 0; i < cols; i++ {
			val := ""
			if i < len(cells) {
				val = cells[i]
			}
			fill := "F8FAFC"
			color := "1E293B"
			bold := "0"
			if isHeader {
				fill = "1E293B"
				color = "FFFFFF"
				bold = "1"
			}
			fmt.Fprintf(&b, `<a:tc><a:txBody><a:bodyPr/><a:lstStyle/><a:p><a:r><a:rPr lang="zh-CN" sz="1300" b="%s"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p></a:txBody><a:tcPr><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:tcPr></a:tc>`,
				bold, color, xmlEscapeText(val), fill)
		}
		b.WriteString(`</a:tr>`)
	}

	if len(headers) > 0 {
		writeRow(headers, true)
	}
	for _, r := range displayRows {
		writeRow(r, false)
	}

	b.WriteString(`</a:tbl></a:graphicData></a:graphic></p:graphicFrame>`)
	b.WriteString(`</p:spTree></p:cSld></p:sld>`)
	return b.String()
}

func pptxTextBox(id int, name string, x, y, cx, cy int, lines []string, sz int, bold bool, hexColor string) string {
	bVal := "0"
	if bold {
		bVal = "1"
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<p:sp><p:nvSpPr><p:cNvPr id="%d" name="%s"/><p:cNvSpPr txBox="1"/><p:nvPr/></p:nvSpPr>`, id, xmlEscapeText(name))
	fmt.Fprintf(&b, `<p:spPr><a:xfrm><a:off x="%d" y="%d"/><a:ext cx="%d" cy="%d"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom><a:noFill/></p:spPr>`, x, y, cx, cy)
	b.WriteString(`<p:txBody><a:bodyPr wrap="square" lIns="91440" tIns="45720" rIns="91440" bIns="45720"/><a:lstStyle/>`)
	for _, ln := range lines {
		fmt.Fprintf(&b, `<a:p><a:pPr><a:spcAft><a:spcPts val="600"/></a:spcAft></a:pPr><a:r><a:rPr lang="zh-CN" sz="%d" b="%s"><a:solidFill><a:srgbClr val="%s"/></a:solidFill></a:rPr><a:t>%s</a:t></a:r></a:p>`,
			sz, bVal, hexColor, xmlEscapeText(ln))
	}
	if len(lines) == 0 {
		b.WriteString(`<a:p><a:endParaRPr lang="zh-CN"/></a:p>`)
	}
	b.WriteString(`</p:txBody></p:sp>`)
	return b.String()
}

const pptxRootRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="ppt/presentation.xml"/>
</Relationships>`

const pptxSlideMasterXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<p:sldMaster xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main">
  <p:cSld><p:spTree><p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr/></p:spTree></p:cSld>
  <p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" accent4="accent4" accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/>
  <p:sldLayoutIdLst><p:sldLayoutId id="2147483649" r:id="rId1"/></p:sldLayoutIdLst>
</p:sldMaster>`

const pptxSlideMasterRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout1.xml"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/theme" Target="../theme/theme1.xml"/>
</Relationships>`

const pptxSlideLayoutXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<p:sldLayout xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" type="blank" preserve="1">
  <p:cSld name="Blank"><p:spTree><p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr/></p:spTree></p:cSld>
</p:sldLayout>`

const pptxSlideLayoutRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideMaster" Target="../slideMasters/slideMaster1.xml"/>
</Relationships>`

const pptxSlideRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slideLayout" Target="../slideLayouts/slideLayout1.xml"/>
</Relationships>`

const pptxThemeXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<a:theme xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" name="OpenPandaTheme">
  <a:themeElements>
    <a:clrScheme name="OpenPanda">
      <a:dk1><a:srgbClr val="0F172A"/></a:dk1>
      <a:lt1><a:srgbClr val="FFFFFF"/></a:lt1>
      <a:dk2><a:srgbClr val="1E293B"/></a:dk2>
      <a:lt2><a:srgbClr val="F8FAFC"/></a:lt2>
      <a:accent1><a:srgbClr val="2563EB"/></a:accent1>
      <a:accent2><a:srgbClr val="0D9488"/></a:accent2>
      <a:accent3><a:srgbClr val="D97706"/></a:accent3>
      <a:accent4><a:srgbClr val="7C3AED"/></a:accent4>
      <a:accent5><a:srgbClr val="DC2626"/></a:accent5>
      <a:accent6><a:srgbClr val="475569"/></a:accent6>
      <a:hlink><a:srgbClr val="2563EB"/></a:hlink>
      <a:folHlink><a:srgbClr val="7C3AED"/></a:folHlink>
    </a:clrScheme>
    <a:fontScheme name="OpenPandaFonts">
      <a:majorFont><a:latin typeface="Calibri"/><a:ea typeface="PingFang SC"/><a:cs typeface=""/></a:majorFont>
      <a:minorFont><a:latin typeface="Calibri"/><a:ea typeface="PingFang SC"/><a:cs typeface=""/></a:minorFont>
    </a:fontScheme>
    <a:fmtScheme name="OpenPandaFmt">
      <a:fillStyleLst><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:fillStyleLst>
      <a:lnStyleLst><a:ln w="9525"><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:ln></a:lnStyleLst>
      <a:effectStyleLst><a:effectStyle><a:effectLst/></a:effectStyle></a:effectStyleLst>
      <a:bgFillStyleLst><a:solidFill><a:schemeClr val="phClr"/></a:solidFill></a:bgFillStyleLst>
    </a:fmtScheme>
  </a:themeElements>
</a:theme>`
