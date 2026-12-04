package extract

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
)

const (
	maxXLSXRowCols   = 256
	maxXLSXSheetRows = 100000
)

// XLSXSheet holds one worksheet's name and column-aligned row matrix extracted
// from an .xlsx workbook. Empty middle cells are preserved as "" so every row
// stays aligned with header columns.
type XLSXSheet struct {
	Name string
	Rows [][]string
}

// ExtractXLSXSheets parses an .xlsx workbook using the hardened bounded-ZIP
// reader and returns each worksheet's column-aligned rows. maxBytes caps total
// extracted cell bytes across all sheets (defaults to DefaultRichDocMaxZipTotalBytes
// when <= 0).
func ExtractXLSXSheets(ctx context.Context, path string, maxBytes int64) ([]XLSXSheet, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultRichDocMaxZipTotalBytes
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: path is not a regular file", ErrCorruptRichDoc)
	}
	if info.Size() == 0 {
		return nil, ErrEmptyRichDoc
	}
	if info.Size() > DefaultRichDocMaxInputBytes {
		return nil, fmt.Errorf("%w: input size %d exceeds cap %d", ErrRichDocLimitExceeded, info.Size(), DefaultRichDocMaxInputBytes)
	}

	zr, err := openBoundedZip(f, info.Size(), DefaultRichDocMaxZipEntries, DefaultRichDocMaxZipEntryBytes, DefaultRichDocMaxZipTotalBytes)
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	wbXML, ok, err := zr.readEntry(ctx, "xl/workbook.xml")
	if err != nil {
		return nil, err
	}
	if !ok || len(wbXML) == 0 {
		return nil, fmt.Errorf("%w: xlsx missing xl/workbook.xml", ErrCorruptRichDoc)
	}

	relsXML, _, err := zr.readEntry(ctx, "xl/_rels/workbook.xml.rels")
	if err != nil {
		return nil, err
	}
	rels := parseOOXMLRels(relsXML)

	sheetRefs, err := parseXLSXWorkbookSheets(wbXML, rels)
	if err != nil {
		return nil, err
	}
	if len(sheetRefs) == 0 {
		return nil, ErrEmptyRichDoc
	}

	var sharedStrings []string
	ssXML, hasSS, err := zr.readEntry(ctx, "xl/sharedStrings.xml")
	if err != nil {
		return nil, err
	}
	if hasSS && len(ssXML) > 0 {
		sharedStrings, err = parseXLSXSharedStrings(ssXML)
		if err != nil {
			return nil, err
		}
	}

	out := make([]XLSXSheet, 0, len(sheetRefs))
	var totalBytes int64
	for idx, sh := range sheetRefs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if totalBytes >= maxBytes {
			return nil, fmt.Errorf("%w: xlsx workbook exceeded %d byte extraction limit", ErrRichDocLimitExceeded, maxBytes)
		}
		sheetXML, found, rErr := zr.readEntry(ctx, sh.target)
		if rErr != nil {
			return nil, rErr
		}
		if !found {
			continue
		}
		sheetName := strings.TrimSpace(sh.name)
		if sheetName == "" {
			sheetName = fmt.Sprintf("Sheet %d", idx+1)
		}
		rows, usedBytes, pErr := parseXLSXWorksheetAlignedRows(ctx, sheetXML, sharedStrings, maxBytes-totalBytes)
		if pErr != nil {
			return nil, pErr
		}
		totalBytes += usedBytes
		out = append(out, XLSXSheet{
			Name: sheetName,
			Rows: rows,
		})
	}
	return out, nil
}

func parseXLSXWorksheetAlignedRows(ctx context.Context, sheetXML []byte, sharedStrings []string, maxBytes int64) ([][]string, int64, error) {
	type sparseCell struct {
		col int
		val string
	}
	dec := newSafeXMLDecoder(sheetXML)
	var sparseRows [][]sparseCell
	maxCol := -1
	inRow := false
	inCell := false
	inVal := false
	inInlineStr := false
	inInlineT := false
	var curRow []sparseCell
	var curRowMaxCol int
	var curRowBytes int64
	var usedBytes int64
	cellType := ""
	cellCol := -1
	nextImplicitCol := 0
	var valBuf strings.Builder
	truncated := false

	for !truncated {
		if len(sparseRows)&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, usedBytes, err
			}
		}
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, usedBytes, fmt.Errorf("%w: parse xlsx worksheet: %v", ErrCorruptRichDoc, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				inRow = true
				curRow = nil
				curRowMaxCol = -1
				curRowBytes = 0
				nextImplicitCol = 0
			case "c":
				if !inRow {
					continue
				}
				inCell = true
				cellType = ""
				cellCol = nextImplicitCol
				valBuf.Reset()
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "t":
						cellType = a.Value
					case "r":
						if col, ok := parseXLSXColIndex(a.Value); ok {
							cellCol = col
						}
					}
				}
				nextImplicitCol = cellCol + 1
			case "v":
				if inCell {
					inVal = true
				}
			case "is":
				if inCell {
					inInlineStr = true
				}
			case "t":
				if inCell && inInlineStr {
					inInlineT = true
				}
			}
		case xml.CharData:
			if inVal || inInlineT {
				if maxBytes > 0 && int64(valBuf.Len()) <= maxBytes {
					rem := int(maxBytes) + 1 - valBuf.Len()
					if rem > 0 {
						if len(t) > rem {
							valBuf.Write(t[:rem])
						} else {
							valBuf.Write(t)
						}
					}
				} else if maxBytes <= 0 {
					valBuf.Write(t)
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inVal = false
			case "t":
				inInlineT = false
			case "is":
				inInlineStr = false
			case "c":
				if inCell {
					rawVal := valBuf.String()
					val := resolveXLSXCellValue(cellType, rawVal, sharedStrings)
					inCell = false
					valBuf.Reset()
					// Preserve exact 0-based column index up to maxXLSXRowCols so
					// empty middle cells stay aligned with headers while sparse
					// extreme columns (e.g. XFD) cannot OOM.
					if val != "" && cellCol >= 0 && cellCol < maxXLSXRowCols {
						cellCost := int64(len(val)) + 1
						if maxBytes > 0 && usedBytes+curRowBytes+cellCost > maxBytes {
							truncated = true
							break
						}
						curRow = append(curRow, sparseCell{col: cellCol, val: val})
						curRowBytes += cellCost
						if cellCol > curRowMaxCol {
							curRowMaxCol = cellCol
						}
					}
				}
			case "row":
				if inRow {
					if len(curRow) > 0 {
						if len(sparseRows) >= maxXLSXSheetRows {
							truncated = true
							inRow = false
							curRow = nil
							break
						}
						sparseRows = append(sparseRows, curRow)
						usedBytes += curRowBytes
						if curRowMaxCol > maxCol {
							maxCol = curRowMaxCol
						}
						if maxBytes > 0 && usedBytes >= maxBytes {
							truncated = true
						}
					}
					curRow = nil
					curRowBytes = 0
					inRow = false
				}
			}
		}
	}

	if truncated {
		return nil, usedBytes, fmt.Errorf("%w: xlsx worksheet exceeded extraction row/byte limit", ErrRichDocLimitExceeded)
	}
	if len(sparseRows) == 0 || maxCol < 0 {
		return nil, usedBytes, nil
	}
	width := maxCol + 1
	rows := make([][]string, len(sparseRows))
	for i, sr := range sparseRows {
		dense := make([]string, width)
		for _, cell := range sr {
			if cell.col >= 0 && cell.col < width {
				dense[cell.col] = cell.val
			}
		}
		rows[i] = dense
	}
	return rows, usedBytes, nil
}

func extractOOXMLCoreMeta(ctx context.Context, zr *boundedZipReader) (title, author string, err error) {
	raw, ok, err := zr.readEntry(ctx, "docProps/core.xml")
	if err != nil {
		return "", "", err
	}
	if !ok || len(raw) == 0 {
		return "", "", nil
	}
	dec := newSafeXMLDecoder(raw)
	var curField string
	var buf strings.Builder
	for {
		tok, tErr := dec.Token()
		if errors.Is(tErr, io.EOF) {
			break
		}
		if tErr != nil {
			// Non-fatal core metadata corruption shouldn't break valid document body,
			// but return cleanly with whatever we parsed.
			return strings.TrimSpace(title), strings.TrimSpace(author), nil
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch strings.ToLower(t.Name.Local) {
			case "title", "creator":
				curField = strings.ToLower(t.Name.Local)
				buf.Reset()
			}
		case xml.CharData:
			if curField != "" {
				buf.Write(t)
			}
		case xml.EndElement:
			local := strings.ToLower(t.Name.Local)
			if local == curField {
				val := strings.TrimSpace(buf.String())
				if curField == "title" && title == "" {
					title = val
				} else if curField == "creator" && author == "" {
					author = val
				}
				curField = ""
				buf.Reset()
			}
		}
	}
	return title, author, nil
}

func parseOOXMLRels(raw []byte) map[string]string {
	rels := make(map[string]string)
	if len(raw) == 0 {
		return rels
	}
	dec := newSafeXMLDecoder(raw)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(se.Name.Local, "Relationship") {
			continue
		}
		var id, target string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "Id":
				id = a.Value
			case "Target":
				target = a.Value
			}
		}
		if id != "" && target != "" {
			rels[id] = target
		}
	}
	return rels
}

func parseOOXMLRelsWithType(raw []byte) (targets map[string]string, types map[string]string) {
	targets = make(map[string]string)
	types = make(map[string]string)
	if len(raw) == 0 {
		return targets, types
	}
	dec := newSafeXMLDecoder(raw)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(se.Name.Local, "Relationship") {
			continue
		}
		var id, target, rType string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "Id":
				id = a.Value
			case "Target":
				target = a.Value
			case "Type":
				rType = a.Value
			}
		}
		if id != "" && target != "" {
			targets[id] = target
			types[id] = rType
		}
	}
	return targets, types
}

func docxHeadingLevel(styleVal string) int {
	s := strings.ToLower(strings.TrimSpace(styleVal))
	if s == "" {
		return 0
	}
	if s == "title" {
		return 1
	}
	if s == "subtitle" {
		return 2
	}
	s = strings.ReplaceAll(s, " ", "")
	if strings.HasPrefix(s, "heading") {
		rest := strings.TrimPrefix(s, "heading")
		if len(rest) == 1 && rest[0] >= '1' && rest[0] <= '6' {
			return int(rest[0] - '0')
		}
	}
	return 0
}

func (e *RichDocExtractor) extractDOCX(ctx context.Context, f *os.File, size int64, opts ExtractOptions) (*ExtractedDoc, error) {
	zr, err := openBoundedZip(f, size, e.effectiveMaxZipEntries(), e.effectiveMaxZipEntryBytes(), e.effectiveMaxZipTotalBytes())
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	title, author, err := extractOOXMLCoreMeta(ctx, zr)
	if err != nil {
		return nil, err
	}
	docXML, ok, err := zr.readEntry(ctx, "word/document.xml")
	if err != nil {
		return nil, err
	}
	if !ok || len(docXML) == 0 {
		return nil, fmt.Errorf("%w: docx missing word/document.xml", ErrCorruptRichDoc)
	}

	maxPages := opts.EffectiveMaxPages()
	maxBytes := opts.EffectiveMaxExtractedBytes()

	var pages []ExtractedPage
	var outline []OutlineNode
	var curPage strings.Builder
	var totalBytes int64
	truncated := false

	appendToPage := func(s string) {
		if s == "" || truncated {
			return
		}
		if len(pages) >= maxPages {
			truncated = true
			return
		}
		if curPage.Len() > 0 && !strings.HasSuffix(curPage.String(), "\n") {
			curPage.WriteString("\n\n")
			totalBytes += 2
		}
		curPage.WriteString(s)
		totalBytes += int64(len(s))
		if totalBytes >= maxBytes {
			truncated = true
		}
	}

	flushPage := func() {
		if truncated {
			return
		}
		if len(pages) >= maxPages {
			truncated = true
			return
		}
		pages = append(pages, ExtractedPage{
			PageNum:   len(pages) + 1,
			PageLabel: strconv.Itoa(len(pages) + 1),
			Text:      strings.TrimSpace(curPage.String()),
		})
		curPage.Reset()
	}

	dec := newSafeXMLDecoder(docXML)
	inParagraph := false
	inText := false
	skipDepth := 0
	tableDepth := 0
	var tableRows [][]string
	var tableBytes int64
	var curRow []string
	var curCellParts []string
	inCell := false
	var paraBuf strings.Builder
	paraHeadingLevel := 0
	type savedDOCXPara struct {
		text         string
		headingLevel int
	}
	var paraStack []savedDOCXPara

	appendToPageForce := func(s string) {
		if s == "" {
			return
		}
		if curPage.Len() > 0 && !strings.HasSuffix(curPage.String(), "\n") {
			curPage.WriteString("\n\n")
			totalBytes += 2
		}
		curPage.WriteString(s)
		totalBytes += int64(len(s))
		if totalBytes >= maxBytes {
			truncated = true
		}
	}

	flushPendingTable := func() {
		if len(curCellParts) > 0 {
			curRow = append(curRow, strings.Join(curCellParts, " "))
			curCellParts = nil
		}
		if len(curRow) > 0 {
			tableRows = append(tableRows, curRow)
			curRow = nil
		}
		if len(tableRows) > 0 {
			if len(pages) >= maxPages {
				truncated = true
				tableRows = nil
				tableBytes = 0
				return
			}
			rem := maxBytes - totalBytes
			if rem > 0 {
				mdTbl, tblTrunc := formatMarkdownTableBounded(tableRows, rem)
				if mdTbl != "" {
					appendToPageForce(mdTbl)
				}
				if tblTrunc {
					truncated = true
				}
			} else {
				truncated = true
			}
			tableRows = nil
		}
		tableBytes = 0
	}
	flushParagraphOutsideTable := func() {
		txt := strings.TrimSpace(paraBuf.String())
		paraBuf.Reset()
		if txt == "" {
			return
		}
		if len(pages) >= maxPages {
			truncated = true
			return
		}
		pageNum := len(pages) + 1
		if paraHeadingLevel >= 1 && paraHeadingLevel <= 6 {
			appendToPage(strings.Repeat("#", paraHeadingLevel) + " " + txt)
			outline = append(outline, OutlineNode{
				Title: txt,
				Level: paraHeadingLevel,
				Page:  pageNum,
			})
		} else {
			appendToPage(txt)
		}
	}

	var altStack []bool
	for !truncated {
		tok, tErr := dec.Token()
		if errors.Is(tErr, io.EOF) {
			break
		}
		if tErr != nil {
			return nil, fmt.Errorf("%w: parse word/document.xml: %v", ErrCorruptRichDoc, tErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := t.Name.Local
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			switch local {
			case "AlternateContent":
				altStack = append(altStack, false)
				continue
			case "Choice", "Fallback":
				if len(altStack) > 0 {
					if altStack[len(altStack)-1] {
						skipDepth = 1
						continue
					}
					altStack[len(altStack)-1] = true
				}
				continue
			case "delText", "instrText", "del":
				skipDepth = 1
				continue
			case "tbl":
				tableDepth++
				if tableDepth == 1 {
					tableRows = nil
					tableBytes = 0
				}
			case "tr":
				if tableDepth == 1 {
					curRow = nil
				}
			case "tc":
				if tableDepth == 1 {
					inCell = true
					curCellParts = nil
				}
			case "p":
				if inParagraph {
					paraStack = append(paraStack, savedDOCXPara{
						text:         paraBuf.String(),
						headingLevel: paraHeadingLevel,
					})
				}
				inParagraph = true
				paraBuf.Reset()
				paraHeadingLevel = 0
			case "pStyle":
				if inParagraph && tableDepth == 0 {
					for _, a := range t.Attr {
						if a.Name.Local == "val" {
							paraHeadingLevel = docxHeadingLevel(a.Value)
						}
					}
				}
			case "pageBreakBefore":
				if inParagraph && tableDepth == 0 && curPage.Len() > 0 && ooxmlToggleEnabled(t.Attr) {
					flushPage()
				}
			case "t":
				if inParagraph {
					inText = true
				}
			case "tab", "ptab":
				if inParagraph {
					paraBuf.WriteByte(' ')
				}
			case "noBreakHyphen":
				if inParagraph {
					paraBuf.WriteByte('-')
				}
			case "cr":
				if inParagraph {
					paraBuf.WriteByte('\n')
				}
			case "br":
				if inParagraph {
					isPageBreak := false
					for _, a := range t.Attr {
						if a.Name.Local == "type" && strings.EqualFold(a.Value, "page") {
							isPageBreak = true
							break
						}
					}
					if isPageBreak && tableDepth == 0 {
						flushParagraphOutsideTable()
						if curPage.Len() > 0 {
							flushPage()
						}
					} else {
						paraBuf.WriteByte('\n')
					}
				}
			case "lastRenderedPageBreak":
				if inParagraph && tableDepth == 0 {
					if strings.TrimSpace(paraBuf.String()) != "" {
						flushParagraphOutsideTable()
					}
					if curPage.Len() > 0 {
						flushPage()
					}
				}
			}
		case xml.CharData:
			if skipDepth == 0 && inText {
				paraBuf.Write(t)
			}
		case xml.EndElement:
			local := t.Name.Local
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			switch local {
			case "AlternateContent":
				if len(altStack) > 0 {
					altStack = altStack[:len(altStack)-1]
				}
			case "t":
				inText = false
			case "p":
				if len(paraStack) > 0 {
					nested := strings.TrimSpace(paraBuf.String())
					outer := paraStack[len(paraStack)-1]
					paraStack = paraStack[:len(paraStack)-1]
					paraBuf.Reset()
					paraBuf.WriteString(outer.text)
					if nested != "" {
						if paraBuf.Len() > 0 && !strings.HasSuffix(paraBuf.String(), " ") && !strings.HasSuffix(paraBuf.String(), "\n") {
							paraBuf.WriteByte(' ')
						}
						paraBuf.WriteString(nested)
						paraBuf.WriteByte(' ')
					}
					paraHeadingLevel = outer.headingLevel
					inParagraph = true
					break
				}
				if tableDepth > 0 && inCell {
					cellLine := strings.TrimSpace(paraBuf.String())
					paraBuf.Reset()
					if cellLine != "" {
						curCellParts = append(curCellParts, cellLine)
					}
				} else if inParagraph {
					flushParagraphOutsideTable()
				}
				inParagraph = false
				paraHeadingLevel = 0
			case "tc":
				if tableDepth == 1 && inCell {
					cellText := strings.Join(curCellParts, " ")
					curCellParts = nil
					inCell = false
					if totalBytes+tableBytes < maxBytes {
						curRow = append(curRow, cellText)
						tableBytes += int64(len(cellText)) + 3
					} else {
						truncated = true
					}
				}
			case "tr":
				if tableDepth == 1 {
					if len(curRow) > 0 {
						tableRows = append(tableRows, curRow)
					}
					curRow = nil
				}
			case "tbl":
				if tableDepth == 1 {
					flushPendingTable()
				}
				if tableDepth > 0 {
					tableDepth--
				}
			}
		}
	}

	if tableDepth > 0 || len(tableRows) > 0 || len(curRow) > 0 {
		flushPendingTable()
	}

	if rem := strings.TrimSpace(curPage.String()); rem != "" {
		if len(pages) < maxPages {
			pages = append(pages, ExtractedPage{
				PageNum:   len(pages) + 1,
				PageLabel: strconv.Itoa(len(pages) + 1),
				Text:      rem,
			})
		} else {
			truncated = true
		}
	}
	if len(pages) == 0 {
		return nil, ErrEmptyRichDoc
	}
	return &ExtractedDoc{
		Title:     title,
		Author:    author,
		PageCount: len(pages),
		Pages:     pages,
		Outline:   outline,
		Truncated: truncated,
	}, nil
}

type xlsxSheetRef struct {
	name   string
	target string
}

func (e *RichDocExtractor) extractXLSX(ctx context.Context, f *os.File, size int64, opts ExtractOptions) (*ExtractedDoc, error) {
	zr, err := openBoundedZip(f, size, e.effectiveMaxZipEntries(), e.effectiveMaxZipEntryBytes(), e.effectiveMaxZipTotalBytes())
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	title, author, err := extractOOXMLCoreMeta(ctx, zr)
	if err != nil {
		return nil, err
	}
	wbXML, ok, err := zr.readEntry(ctx, "xl/workbook.xml")
	if err != nil {
		return nil, err
	}
	if !ok || len(wbXML) == 0 {
		return nil, fmt.Errorf("%w: xlsx missing xl/workbook.xml", ErrCorruptRichDoc)
	}

	relsXML, _, err := zr.readEntry(ctx, "xl/_rels/workbook.xml.rels")
	if err != nil {
		return nil, err
	}
	rels := parseOOXMLRels(relsXML)

	sheets, err := parseXLSXWorkbookSheets(wbXML, rels)
	if err != nil {
		return nil, err
	}
	if len(sheets) == 0 {
		return nil, ErrEmptyRichDoc
	}

	var sharedStrings []string
	ssXML, hasSS, err := zr.readEntry(ctx, "xl/sharedStrings.xml")
	if err != nil {
		return nil, err
	}
	if hasSS && len(ssXML) > 0 {
		sharedStrings, err = parseXLSXSharedStrings(ssXML)
		if err != nil {
			return nil, err
		}
	}

	maxPages := opts.EffectiveMaxPages()
	maxBytes := opts.EffectiveMaxExtractedBytes()

	var pages []ExtractedPage
	var outline []OutlineNode
	var totalBytes int64
	truncated := false

	for idx, sh := range sheets {
		if len(pages) >= maxPages {
			truncated = true
			break
		}
		if totalBytes >= maxBytes {
			truncated = true
			break
		}
		sheetXML, found, rErr := zr.readEntry(ctx, sh.target)
		if rErr != nil {
			return nil, rErr
		}
		if !found {
			continue
		}
		sheetName := strings.TrimSpace(sh.name)
		if sheetName == "" {
			sheetName = fmt.Sprintf("Sheet %d", idx+1)
		}
		headerPrefix := "## " + sheetName + "\n\n"
		remBytes := maxBytes - totalBytes - int64(len(headerPrefix))
		if remBytes <= 0 {
			truncated = true
			break
		}
		rows, sheetTruncated, pErr := parseXLSXWorksheetRows(sheetXML, sharedStrings, remBytes)
		if pErr != nil {
			return nil, pErr
		}
		if sheetTruncated {
			truncated = true
		}
		pageNum := len(pages) + 1
		mdTable, tblTruncated := formatMarkdownTableBounded(rows, remBytes)
		if tblTruncated {
			truncated = true
		}
		pageText := ""
		if mdTable != "" {
			pageText = headerPrefix + mdTable
		}
		pages = append(pages, ExtractedPage{
			PageNum:   pageNum,
			PageLabel: sheetName,
			Text:      pageText,
		})
		outline = append(outline, OutlineNode{
			Title: sheetName,
			Level: 1,
			Page:  pageNum,
		})
		totalBytes += int64(len(pageText))
		if truncated {
			break
		}
	}

	return &ExtractedDoc{
		Title:     title,
		Author:    author,
		PageCount: len(pages),
		Pages:     pages,
		Outline:   outline,
		Truncated: truncated,
	}, nil
}

func parseXLSXWorkbookSheets(wbXML []byte, rels map[string]string) ([]xlsxSheetRef, error) {
	dec := newSafeXMLDecoder(wbXML)
	var sheets []xlsxSheetRef
	idx := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: parse xl/workbook.xml: %v", ErrCorruptRichDoc, err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "sheet" {
			continue
		}
		idx++
		var name, rid string
		for _, a := range se.Attr {
			switch a.Name.Local {
			case "name":
				name = a.Value
			case "id":
				rid = a.Value
			}
		}
		target := ""
		if rid != "" {
			if relTarget, ok := rels[rid]; ok {
				target = resolveZipRelativePath("xl", relTarget)
			}
		}
		if target == "" {
			target = fmt.Sprintf("xl/worksheets/sheet%d.xml", idx)
		}
		sheets = append(sheets, xlsxSheetRef{name: name, target: target})
	}
	return sheets, nil
}

func parseXLSXSharedStrings(ssXML []byte) ([]string, error) {
	dec := newSafeXMLDecoder(ssXML)
	var out []string
	inSI := false
	inT := false
	skipDepth := 0
	var cur strings.Builder

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: parse xl/sharedStrings.xml: %v", ErrCorruptRichDoc, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			switch t.Name.Local {
			case "rPh":
				skipDepth = 1
			case "si":
				inSI = true
				cur.Reset()
			case "t":
				if inSI {
					inT = true
				}
			}
		case xml.CharData:
			if skipDepth == 0 && inT {
				cur.Write(t)
			}
		case xml.EndElement:
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			switch t.Name.Local {
			case "t":
				inT = false
			case "si":
				if inSI {
					out = append(out, cur.String())
					cur.Reset()
					inSI = false
				}
			}
		}
	}
	return out, nil
}

func parseXLSXWorksheetRows(sheetXML []byte, sharedStrings []string, maxBytes int64) ([][]string, bool, error) {
	type sparseCell struct {
		col int
		val string
	}
	dec := newSafeXMLDecoder(sheetXML)
	var sparseRows [][]sparseCell
	usedColSet := make(map[int]struct{})
	inRow := false
	inCell := false
	inVal := false
	inInlineStr := false
	inInlineT := false
	var curRow []sparseCell
	var curRowNewCols []int
	curRowColSeen := make(map[int]struct{})
	var rowBytes int64
	var estBytes int64
	truncated := false
	cellType := ""
	cellCol := -1
	nextImplicitCol := 0
	var valBuf strings.Builder

	for !truncated {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false, fmt.Errorf("%w: parse xlsx worksheet: %v", ErrCorruptRichDoc, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				inRow = true
				curRow = nil
				curRowNewCols = curRowNewCols[:0]
				clear(curRowColSeen)
				rowBytes = 2 // '|' + '\n'
				nextImplicitCol = 0
			case "c":
				if !inRow {
					continue
				}
				inCell = true
				cellType = ""
				cellCol = nextImplicitCol
				valBuf.Reset()
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "t":
						cellType = a.Value
					case "r":
						if col, ok := parseXLSXColIndex(a.Value); ok {
							cellCol = col
						}
					}
				}
				nextImplicitCol = cellCol + 1
			case "v":
				if inCell {
					inVal = true
				}
			case "is":
				if inCell {
					inInlineStr = true
				}
			case "t":
				if inCell && inInlineStr {
					inInlineT = true
				}
			}
		case xml.CharData:
			if inVal || inInlineT {
				if maxBytes > 0 && int64(valBuf.Len()) <= maxBytes {
					rem := int(maxBytes) + 1 - valBuf.Len()
					if rem > 0 {
						if len(t) > rem {
							valBuf.Write(t[:rem])
						} else {
							valBuf.Write(t)
						}
					}
				} else if maxBytes <= 0 {
					valBuf.Write(t)
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inVal = false
			case "t":
				inInlineT = false
			case "is":
				inInlineStr = false
			case "c":
				if inCell {
					rawVal := valBuf.String()
					val := resolveXLSXCellValue(cellType, rawVal, sharedStrings)
					inCell = false
					valBuf.Reset()
					// Preserve any populated Excel column (including beyond column IV)
					// via sparse populated-column projection without empty-column bloat.
					if val != "" && cellCol >= 0 {
						extraColCost := int64(0)
						isNewCol := false
						if _, exists := usedColSet[cellCol]; !exists {
							if _, inCur := curRowColSeen[cellCol]; !inCur {
								isNewCol = true
								// Adding a new populated column widens all previously
								// collected rows by 1 empty Markdown cell (" | ", 3B).
								extraColCost = int64(len(sparseRows)+1) * 3
							}
						}
						cellCost := int64(len(val)) + 3 + extraColCost
						if maxBytes > 0 && estBytes+rowBytes+cellCost > maxBytes {
							// Keep a bounded prefix if nothing has been emitted yet so
							// single huge cells still yield non-empty truncated output.
							if len(sparseRows) == 0 && len(curRow) == 0 {
								if avail := maxBytes - estBytes - rowBytes - 6; avail > 0 {
									if int64(len(val)) > avail {
										val = string(truncateValidUTF8([]byte(val[:avail])))
									}
									if val != "" {
										usedColSet[cellCol] = struct{}{}
										sparseRows = append(sparseRows, []sparseCell{{col: cellCol, val: val}})
									}
								}
							} else if len(curRow) > 0 && estBytes+rowBytes <= maxBytes {
								for _, nc := range curRowNewCols {
									usedColSet[nc] = struct{}{}
								}
								sparseRows = append(sparseRows, curRow)
							}
							curRow = nil
							truncated = true
							break
						}
						if isNewCol {
							curRowColSeen[cellCol] = struct{}{}
							curRowNewCols = append(curRowNewCols, cellCol)
						}
						curRow = append(curRow, sparseCell{col: cellCol, val: val})
						rowBytes += cellCost
					}
				}
			case "row":
				if inRow {
					if len(curRow) > 0 {
						newTotalCols := len(usedColSet) + len(curRowNewCols)
						// Charge empty cells in this row for other already-populated columns.
						if emptyInRow := newTotalCols - len(curRow); emptyInRow > 0 {
							rowBytes += int64(emptyInRow) * 3
						}
						if maxBytes > 0 && len(sparseRows) > 0 && estBytes+rowBytes > maxBytes {
							truncated = true
							curRow = nil
							inRow = false
							break
						}
						for _, nc := range curRowNewCols {
							usedColSet[nc] = struct{}{}
						}
						sparseRows = append(sparseRows, curRow)
						estBytes += rowBytes
						if maxBytes > 0 && estBytes >= maxBytes {
							truncated = true
						}
					}
					curRow = nil
					curRowNewCols = curRowNewCols[:0]
					rowBytes = 0
					inRow = false
				}
			}
		}
	}

	if len(sparseRows) == 0 || len(usedColSet) == 0 {
		return nil, truncated, nil
	}
	usedCols := make([]int, 0, len(usedColSet))
	for c := range usedColSet {
		usedCols = append(usedCols, c)
	}
	sort.Ints(usedCols)
	colIdx := make(map[int]int, len(usedCols))
	for i, c := range usedCols {
		colIdx[c] = i
	}
	rows := make([][]string, len(sparseRows))
	for i, sr := range sparseRows {
		dense := make([]string, len(usedCols))
		for _, cell := range sr {
			if pos, ok := colIdx[cell.col]; ok {
				dense[pos] = cell.val
			}
		}
		rows[i] = dense
	}
	return rows, truncated, nil
}

func parseXLSXColIndex(cellRef string) (int, bool) {
	col := 0
	foundLetter := false
	for i := 0; i < len(cellRef); i++ {
		c := cellRef[i]
		if c >= 'A' && c <= 'Z' {
			col = col*26 + int(c-'A'+1)
			foundLetter = true
		} else if c >= 'a' && c <= 'z' {
			col = col*26 + int(c-'a'+1)
			foundLetter = true
		} else {
			break
		}
	}
	if !foundLetter || col <= 0 {
		return 0, false
	}
	return col - 1, true
}

func resolveXLSXCellValue(cellType, rawVal string, sharedStrings []string) string {
	switch cellType {
	case "s":
		idx, err := strconv.Atoi(strings.TrimSpace(rawVal))
		if err != nil || idx < 0 || idx >= len(sharedStrings) {
			return ""
		}
		return strings.TrimSpace(sharedStrings[idx])
	case "b":
		switch strings.TrimSpace(rawVal) {
		case "1":
			return "TRUE"
		case "0":
			return "FALSE"
		default:
			return strings.TrimSpace(rawVal)
		}
	default:
		return strings.TrimSpace(rawVal)
	}
}

func rowHasNonEmptyCell(row []string) bool {
	for _, c := range row {
		if strings.TrimSpace(c) != "" {
			return true
		}
	}
	return false
}

func (e *RichDocExtractor) extractPPTX(ctx context.Context, f *os.File, size int64, opts ExtractOptions) (*ExtractedDoc, error) {
	zr, err := openBoundedZip(f, size, e.effectiveMaxZipEntries(), e.effectiveMaxZipEntryBytes(), e.effectiveMaxZipTotalBytes())
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()

	title, author, err := extractOOXMLCoreMeta(ctx, zr)
	if err != nil {
		return nil, err
	}
	presXML, ok, err := zr.readEntry(ctx, "ppt/presentation.xml")
	if err != nil {
		return nil, err
	}
	if !ok || len(presXML) == 0 {
		return nil, fmt.Errorf("%w: pptx missing ppt/presentation.xml", ErrCorruptRichDoc)
	}

	relsXML, _, err := zr.readEntry(ctx, "ppt/_rels/presentation.xml.rels")
	if err != nil {
		return nil, err
	}
	rels := parseOOXMLRels(relsXML)

	slidePaths, err := resolvePPTXSlidePaths(presXML, rels, zr)
	if err != nil {
		return nil, err
	}
	if len(slidePaths) == 0 {
		return nil, ErrEmptyRichDoc
	}

	maxPages := opts.EffectiveMaxPages()
	maxBytes := opts.EffectiveMaxExtractedBytes()

	var pages []ExtractedPage
	var outline []OutlineNode
	var totalBytes int64
	truncated := false

	for _, slidePath := range slidePaths {
		if len(pages) >= maxPages || totalBytes >= maxBytes {
			truncated = true
			break
		}
		slideXML, found, rErr := zr.readEntry(ctx, slidePath)
		if rErr != nil {
			return nil, rErr
		}
		if !found {
			continue
		}
		remBytes := maxBytes - totalBytes
		slideTitle, slideBody, slideTrunc, pErr := parsePPTXSlideXML(slideXML, false, remBytes)
		if pErr != nil {
			return nil, pErr
		}
		if slideTrunc {
			truncated = true
		}

		// Optional speaker notes referenced from slide's .rels file.
		var notesText string
		if !truncated {
			slideRelsPath := path.Join(path.Dir(slidePath), "_rels", path.Base(slidePath)+".rels")
			if slideRelsXML, hasRels, rrErr := zr.readEntry(ctx, slideRelsPath); rrErr != nil {
				return nil, rrErr
			} else if hasRels && len(slideRelsXML) > 0 {
				targets, types := parseOOXMLRelsWithType(slideRelsXML)
				for id, tgt := range targets {
					if strings.Contains(strings.ToLower(types[id]), "notesslide") ||
						strings.Contains(strings.ToLower(tgt), "notesslides/") {
						notesPath := resolveZipRelativePath(path.Dir(slidePath), tgt)
						if notesXML, okNotes, nErr := zr.readEntry(ctx, notesPath); nErr != nil {
							return nil, nErr
						} else if okNotes && len(notesXML) > 0 {
							notesRem := remBytes - int64(len(slideTitle)+len(slideBody))
							if notesRem > 0 {
								_, nb, nTrunc, npErr := parsePPTXSlideXML(notesXML, true, notesRem)
								if npErr == nil && strings.TrimSpace(nb) != "" {
									notesText = strings.TrimSpace(nb)
								}
								if nTrunc {
									truncated = true
								}
							} else {
								truncated = true
							}
						}
						break
					}
				}
			}
		}

		pageNum := len(pages) + 1
		pageLabel := fmt.Sprintf("Slide %d", pageNum)
		var b strings.Builder
		outlineTitle := pageLabel
		if slideTitle != "" {
			outlineTitle = slideTitle
			b.WriteString("# ")
			b.WriteString(slideTitle)
			b.WriteString("\n\n")
		}
		if slideBody != "" {
			b.WriteString(slideBody)
		}
		if notesText != "" {
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString("### Speaker Notes\n\n")
			b.WriteString(notesText)
		}
		pageText := strings.TrimSpace(b.String())
		pages = append(pages, ExtractedPage{
			PageNum:   pageNum,
			PageLabel: pageLabel,
			Text:      pageText,
		})
		outline = append(outline, OutlineNode{
			Title: outlineTitle,
			Level: 1,
			Page:  pageNum,
		})
		totalBytes += int64(len(pageText))
	}

	return &ExtractedDoc{
		Title:     title,
		Author:    author,
		PageCount: len(pages),
		Pages:     pages,
		Outline:   outline,
		Truncated: truncated,
	}, nil
}

func resolvePPTXSlidePaths(presXML []byte, rels map[string]string, zr *boundedZipReader) ([]string, error) {
	dec := newSafeXMLDecoder(presXML)
	var out []string
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: parse ppt/presentation.xml: %v", ErrCorruptRichDoc, err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "sldId" {
			continue
		}
		for _, a := range se.Attr {
			if a.Name.Local == "id" && a.Name.Space != "" {
				if tgt, ok := rels[a.Value]; ok {
					out = append(out, resolveZipRelativePath("ppt", tgt))
				}
			}
		}
	}
	if len(out) > 0 {
		return out, nil
	}
	// Fallback: enumerate ppt/slides/slide*.xml in numeric order.
	type numberedSlide struct {
		num  int
		path string
	}
	var fallback []numberedSlide
	for name := range zr.entries {
		low := strings.ToLower(name)
		if strings.HasPrefix(low, "ppt/slides/slide") && strings.HasSuffix(low, ".xml") {
			base := strings.TrimSuffix(strings.TrimPrefix(low, "ppt/slides/slide"), ".xml")
			n, _ := strconv.Atoi(base)
			fallback = append(fallback, numberedSlide{num: n, path: name})
		}
	}
	sort.Slice(fallback, func(i, j int) bool {
		if fallback[i].num != fallback[j].num {
			return fallback[i].num < fallback[j].num
		}
		return fallback[i].path < fallback[j].path
	})
	for _, s := range fallback {
		out = append(out, s.path)
	}
	return out, nil
}

func parsePPTXSlideXML(slideXML []byte, isNotes bool, maxBytes int64) (slideTitle string, body string, truncated bool, err error) {
	dec := newSafeXMLDecoder(slideXML)
	var bodyParts []string
	var usedBytes int64

	inShape := false
	shapePHType := ""
	inTable := false
	var tableRows [][]string
	var tableBytes int64
	var curRow []string
	var curCellParts []string
	inCell := false

	inPara := false
	inText := false
	var paraBuf strings.Builder
	skipDepth := 0
	var altStack []bool

	flushPendingTable := func() {
		if len(curCellParts) > 0 {
			curRow = append(curRow, strings.Join(curCellParts, " "))
			curCellParts = nil
		}
		if len(curRow) > 0 {
			tableRows = append(tableRows, curRow)
			curRow = nil
		}
		if len(tableRows) > 0 {
			rem := int64(0)
			if maxBytes > 0 {
				rem = maxBytes - usedBytes
			}
			if maxBytes <= 0 || rem > 0 {
				md, tblTrunc := formatMarkdownTableBounded(tableRows, rem)
				if md != "" {
					bodyParts = append(bodyParts, md)
					usedBytes += int64(len(md)) + 2
				}
				if tblTrunc {
					truncated = true
				}
			} else {
				truncated = true
			}
			tableRows = nil
		}
		tableBytes = 0
	}

	for !truncated {
		tok, tErr := dec.Token()
		if errors.Is(tErr, io.EOF) {
			break
		}
		if tErr != nil {
			return "", "", false, fmt.Errorf("%w: parse pptx slide xml: %v", ErrCorruptRichDoc, tErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if skipDepth > 0 {
				skipDepth++
				continue
			}
			switch t.Name.Local {
			case "AlternateContent":
				altStack = append(altStack, false)
				continue
			case "Choice", "Fallback":
				if len(altStack) > 0 {
					if altStack[len(altStack)-1] {
						skipDepth = 1
						continue
					}
					altStack[len(altStack)-1] = true
				}
				continue
			case "sp":
				inShape = true
				shapePHType = ""
			case "ph":
				if inShape {
					for _, a := range t.Attr {
						if a.Name.Local == "type" {
							shapePHType = strings.ToLower(strings.TrimSpace(a.Value))
						}
					}
				}
			case "tbl":
				inTable = true
				tableRows = nil
				tableBytes = 0
			case "tr":
				if inTable {
					curRow = nil
				}
			case "tc":
				if inTable {
					inCell = true
					curCellParts = nil
				}
			case "p":
				inPara = true
				paraBuf.Reset()
			case "t":
				if inPara {
					inText = true
				}
			case "br":
				if inPara {
					paraBuf.WriteByte('\n')
				}
			}
		case xml.CharData:
			if skipDepth == 0 && inText {
				paraBuf.Write(t)
			}
		case xml.EndElement:
			if skipDepth > 0 {
				skipDepth--
				continue
			}
			switch t.Name.Local {
			case "AlternateContent":
				if len(altStack) > 0 {
					altStack = altStack[:len(altStack)-1]
				}
			case "t":
				inText = false
			case "p":
				txt := strings.TrimSpace(paraBuf.String())
				paraBuf.Reset()
				inPara = false
				if txt == "" {
					continue
				}
				if inTable && inCell {
					curCellParts = append(curCellParts, txt)
					continue
				}
				// Skip slide number / footer / date placeholders in notes slides.
				if isNotes && (shapePHType == "sldnum" || shapePHType == "dt" || shapePHType == "ftr" || shapePHType == "hdr") {
					continue
				}
				if !isNotes && (shapePHType == "title" || shapePHType == "ctrtitle") && slideTitle == "" {
					slideTitle = txt
					usedBytes += int64(len(txt))
					continue
				}
				bodyParts = append(bodyParts, txt)
				usedBytes += int64(len(txt)) + 2
				if maxBytes > 0 && usedBytes >= maxBytes {
					truncated = true
				}
			case "tc":
				if inTable && inCell {
					cellText := strings.Join(curCellParts, " ")
					curCellParts = nil
					inCell = false
					if maxBytes <= 0 || usedBytes+tableBytes < maxBytes {
						curRow = append(curRow, cellText)
						tableBytes += int64(len(cellText)) + 3
					} else {
						truncated = true
					}
				}
			case "tr":
				if inTable {
					if len(curRow) > 0 {
						tableRows = append(tableRows, curRow)
					}
					curRow = nil
				}
			case "tbl":
				if inTable {
					flushPendingTable()
					inTable = false
				}
			case "sp":
				inShape = false
				shapePHType = ""
			}
		}
	}
	if inTable || len(tableRows) > 0 || len(curRow) > 0 {
		flushPendingTable()
	}
	return slideTitle, strings.Join(bodyParts, "\n\n"), truncated, nil
}

// ooxmlToggleEnabled evaluates an OOXML ST_OnOff toggle element (e.g.
// <w:pageBreakBefore w:val="0"/>). Per OOXML, omitting val defaults to enabled;
// "0", "false", and "off" (case-insensitive) explicitly disable the property.
func ooxmlToggleEnabled(attrs []xml.Attr) bool {
	for _, a := range attrs {
		if a.Name.Local == "val" {
			switch strings.ToLower(strings.TrimSpace(a.Value)) {
			case "0", "false", "off":
				return false
			default:
				return true
			}
		}
	}
	return true
}
