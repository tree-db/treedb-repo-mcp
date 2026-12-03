package ingest

import (
	"fmt"
	"html"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest/extract"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

// PageChunkMap maps one 1-based PDF page to its indexed chunk IDs and
// normalized full-document text ranges for O(1) page-level expansion.
type PageChunkMap struct {
	PageNum   int      `json:"page_num"`
	PageLabel string   `json:"page_label,omitempty"`
	ChunkIDs  []string `json:"chunk_ids,omitempty"`
	StartLine int      `json:"start_line,omitempty"`
	EndLine   int      `json:"end_line,omitempty"`
	StartByte int      `json:"start_byte,omitempty"`
	EndByte   int      `json:"end_byte,omitempty"`
	OCRUsed   bool     `json:"ocr_used,omitempty"`
	Complex   bool     `json:"complex,omitempty"`
}

// DocOutlineRecord is persisted in TreeDB's doc_outlines collection (TemplateV1)
// keyed by store.EncodeParentID(normPath).
type DocOutlineRecord struct {
	Path             string                `json:"path"`
	DocTitle         string                `json:"doc_title,omitempty"`
	DocAuthor        string                `json:"doc_author,omitempty"`
	PageCount        int                   `json:"page_count"`
	ExtractorVersion string                `json:"extractor_version,omitempty"`
	ComplexPages     []int                 `json:"complex_pages,omitempty"`
	Outline          []extract.OutlineNode `json:"outline,omitempty"`
	Pages            []PageChunkMap        `json:"pages,omitempty"`
}

// DecodeDocOutlineRecord decodes a persisted DocOutlineRecord JSON document
// strictly via buger/jsonparser and internal/jsoncodec.
func DecodeDocOutlineRecord(data []byte, out *DocOutlineRecord) error {
	*out = DocOutlineRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "doc_title":
			out.DocTitle, err = jsoncodec.String(val, dt, &scratch)
		case "doc_author":
			out.DocAuthor, err = jsoncodec.String(val, dt, &scratch)
		case "page_count":
			out.PageCount, err = jsoncodec.Int(val, dt)
		case "extractor_version":
			out.ExtractorVersion, err = jsoncodec.String(val, dt, &scratch)
		case "complex_pages":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected complex_pages array, got %s", dt)
			}
			err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				n, nErr := jsoncodec.Int(elem, elemType)
				if nErr != nil {
					return nErr
				}
				out.ComplexPages = append(out.ComplexPages, n)
				return nil
			})
		case "outline":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected outline array, got %s", dt)
			}
			err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected outline node object, got %s", elemType)
				}
				var node extract.OutlineNode
				if nErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "title":
						node.Title, fErr = jsoncodec.String(v, vdt, &scratch)
					case "level":
						node.Level, fErr = jsoncodec.Int(v, vdt)
					case "page":
						node.Page, fErr = jsoncodec.Int(v, vdt)
					}
					return fErr
				}); nErr != nil {
					return nErr
				}
				out.Outline = append(out.Outline, node)
				return nil
			})
		case "pages":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected pages array, got %s", dt)
			}
			err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected page map object, got %s", elemType)
				}
				var pm PageChunkMap
				if pErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "page_num":
						pm.PageNum, fErr = jsoncodec.Int(v, vdt)
					case "page_label":
						pm.PageLabel, fErr = jsoncodec.String(v, vdt, &scratch)
					case "chunk_ids":
						pm.ChunkIDs, fErr = jsoncodec.StringSlice(v, vdt, &scratch)
					case "start_line":
						pm.StartLine, fErr = jsoncodec.Int(v, vdt)
					case "end_line":
						pm.EndLine, fErr = jsoncodec.Int(v, vdt)
					case "start_byte":
						pm.StartByte, fErr = jsoncodec.Int(v, vdt)
					case "end_byte":
						pm.EndByte, fErr = jsoncodec.Int(v, vdt)
					case "ocr_used":
						pm.OCRUsed, fErr = jsoncodec.Bool(v, vdt)
					case "complex":
						pm.Complex, fErr = jsoncodec.Bool(v, vdt)
					}
					return fErr
				}); pErr != nil {
					return pErr
				}
				out.Pages = append(out.Pages, pm)
				return nil
			})
		}
		return err
	})
}

// PDFChunk represents one chunk emitted by ChunkExtractedPDF with exact page
// provenance, unified TOC+Markdown heading breadcrumbs, bibliography flag, and
// contextualized embedding text.
type PDFChunk struct {
	Chunk        chunking.Chunk
	Heading      string
	StartLine    int
	EndLine      int
	StartPage    int
	EndPage      int
	PageLabel    string
	IsReferences bool
	BBox         *extract.BBox
	EmbedText    []byte
}

// PDFChunkResult holds the full chunking and outline output for one extracted PDF.
type PDFChunkResult struct {
	FullText string
	Title    string
	Author   string
	Chunks   []PDFChunk
	Outline  DocOutlineRecord
}

type pdfPageSpan struct {
	pageNum   int
	pageLabel string
	startByte int
	endByte   int
	startLine int
	endLine   int
	ocrUsed   bool
	complex   bool
	firstBBox *extract.BBox
}

// ChunkExtractedPDF builds Small-to-Big page- and outline-aware chunks for an
// extracted PDF document:
//   - concatenates normalized pages while tracking exact byte/line spans
//   - hard-breaks on # / ## / ### Markdown headings so sections stay focused
//   - uses PDFChunkSizeRunes (default 1500) / PDFChunkOverlapRunes (default 220)
//   - protects display math ($$...$$, \[...\]), fenced code, HTML tables, and pipe tables
//   - repeats table headers when splitting oversized tables
//   - maps each chunk to exact [StartPage, EndPage] via binary search over page byte offsets
//   - merges PDF TOC bookmarks + in-page headings into unified breadcrumbs
//   - tags References / Bibliography chunks with IsReferences=true
//   - builds contextual EmbedText with flattened HTML tables while preserving clean body
func ChunkExtractedPDF(parentID, normPath string, doc *extract.ExtractedDoc, cfg config.Config) (*PDFChunkResult, error) {
	if err := chunking.ValidateParentID(parentID); err != nil {
		return nil, err
	}
	if doc == nil || len(doc.Pages) == 0 {
		return nil, nil
	}

	var fullBuilder strings.Builder
	pageSpans := make([]pdfPageSpan, 0, len(doc.Pages))
	for i, p := range doc.Pages {
		pageNum := p.PageNum
		if pageNum <= 0 {
			pageNum = i + 1
		}
		pageText := sanitizeUTF8(p.Text)
		if i > 0 && fullBuilder.Len() > 0 && pageText != "" {
			fullBuilder.WriteString("\n\n")
		}
		startByte := fullBuilder.Len()
		fullBuilder.WriteString(pageText)
		endByte := fullBuilder.Len()
		var firstBBox *extract.BBox
		if len(p.BBoxes) > 0 {
			bb := p.BBoxes[0]
			if bb.Page <= 0 {
				bb.Page = pageNum
			}
			firstBBox = &bb
		}
		pageSpans = append(pageSpans, pdfPageSpan{
			pageNum:   pageNum,
			pageLabel: sanitizeUTF8(strings.TrimSpace(p.PageLabel)),
			startByte: startByte,
			endByte:   endByte,
			ocrUsed:   p.OCRUsed,
			complex:   p.Complex,
			firstBBox: firstBBox,
		})
	}

	fullText := fullBuilder.String()
	if strings.TrimSpace(fullText) == "" {
		return nil, nil
	}

	lineStarts := buildLineByteOffsets(fullText)
	for i := range pageSpans {
		if pageSpans[i].endByte > pageSpans[i].startByte {
			pageSpans[i].startLine = byteOffsetToLine(lineStarts, pageSpans[i].startByte)
			pageSpans[i].endLine = byteOffsetToLine(lineStarts, max(pageSpans[i].startByte, pageSpans[i].endByte-1))
		}
	}

	title := sanitizeUTF8(strings.TrimSpace(doc.Title))
	if title == "" {
		title = sanitizeUTF8(extractDocumentTitle(normPath, "markdown", fullText))
	}
	author := sanitizeUTF8(strings.TrimSpace(doc.Author))

	pdfSize := cfg.EffectivePDFChunkSizeRunes()
	pdfOverlap := cfg.EffectivePDFChunkOverlapRunes()
	pdfChunkCfg := chunking.Config{
		Strategy:              chunking.StrategyRecursive,
		SizeUnit:              chunking.SizeUnitRunes,
		Size:                  pdfSize,
		Overlap:               pdfOverlap,
		Separators:            chunking.MarkdownSeparators(),
		SeparatorPlacement:    chunking.SeparatorPlacementStart,
		SnapOverlapToBoundary: true,
	}

	sections := splitPDFSectionsByHeading(fullText)
	var rawChunks []FormattedChunk
	for _, sec := range sections {
		secText := fullText[sec.startByte:sec.endByte]
		if strings.TrimSpace(secText) == "" {
			continue
		}
		sub, err := splitFormattedChunksDetailed(parentID, secText, "pdf", pdfChunkCfg)
		if err != nil {
			return nil, err
		}
		for _, fc := range sub {
			fc.Chunk.StartOffset += sec.startRune
			fc.Chunk.EndOffset += sec.startRune
			rawChunks = append(rawChunks, fc)
		}
	}
	if len(rawChunks) == 0 {
		return nil, nil
	}
	for i := range rawChunks {
		rawChunks[i].Chunk.Ordinal = i
		rawChunks[i].Chunk.ID = chunking.ChildDocumentID(parentID, i)
	}

	mdHeadings := buildMarkdownHeadingIndex(fullText)
	ascii := isASCII(fullText)
	var runeCursor runeByteCursor
	if !ascii {
		runeCursor = runeByteCursor{text: fullText}
	}

	pageMaps := make([]PageChunkMap, len(pageSpans))
	var complexPages []int
	for i, ps := range pageSpans {
		if ps.complex {
			complexPages = append(complexPages, ps.pageNum)
		}
		pageMaps[i] = PageChunkMap{
			PageNum:   ps.pageNum,
			PageLabel: ps.pageLabel,
			StartLine: ps.startLine,
			EndLine:   ps.endLine,
			StartByte: ps.startByte,
			EndByte:   ps.endByte,
			OCRUsed:   ps.ocrUsed,
			Complex:   ps.complex,
		}
	}

	outChunks := make([]PDFChunk, 0, len(rawChunks))
	for _, fc := range rawChunks {
		ch := fc.Chunk
		var startByte, endByte int
		if ascii {
			startByte = ch.StartOffset
			endByte = ch.EndOffset
		} else {
			startByte = runeCursor.byteOffset(ch.StartOffset)
			runeCursor.setMark(ch.StartOffset, startByte)
			endByte = runeCursor.byteOffset(ch.EndOffset)
		}
		if startByte < 0 {
			startByte = 0
		}
		if startByte > len(fullText) {
			startByte = len(fullText)
		}
		if endByte < startByte {
			endByte = startByte
		}
		if endByte > len(fullText) {
			endByte = len(fullText)
		}

		startLine := byteOffsetToLine(lineStarts, startByte)
		endLine := byteOffsetToLine(lineStarts, max(startByte, endByte-1))

		startIdx := pageIndexForStartByte(pageSpans, startByte)
		endIdx := pageIndexForEndByte(pageSpans, max(startByte, endByte-1))
		if endIdx < startIdx {
			endIdx = startIdx
		}
		startPage := pageSpans[startIdx].pageNum
		endPage := pageSpans[endIdx].pageNum
		pageLabel := pageSpans[startIdx].pageLabel
		bbox := pageSpans[startIdx].firstBBox

		for pi := startIdx; pi <= endIdx; pi++ {
			if pageSpans[pi].endByte > pageSpans[pi].startByte {
				pageMaps[pi].ChunkIDs = append(pageMaps[pi].ChunkIDs, ch.ID)
			}
		}

		tocCrumb := outlineBreadcrumbForPage(doc.Outline, startPage)
		mdCrumb := sanitizeUTF8(mdHeadings.headingAt(startByte, ch.Text))
		heading := mergePDFBreadcrumbs(tocCrumb, mdCrumb)
		var isRefs bool
		switch {
		case chunkStartsWithReferencesHeading(ch.Text):
			isRefs = true
		case mdCrumb != "":
			isRefs = isReferencesBreadcrumb(mdCrumb)
		default:
			isRefs = isReferencesBreadcrumb(tocCrumb)
		}

		bodySanitized := sanitizeUTF8(ch.Text)
		ch.Text = bodySanitized
		embedText := formatPDFEmbedTextWithTableContext(title, author, heading, startPage, endPage, bodySanitized, fc.TableHeader, fc.IsHTMLTable)

		outChunks = append(outChunks, PDFChunk{
			Chunk:        ch,
			Heading:      heading,
			StartLine:    startLine,
			EndLine:      endLine,
			StartPage:    startPage,
			EndPage:      endPage,
			PageLabel:    pageLabel,
			IsReferences: isRefs,
			BBox:         bbox,
			EmbedText:    embedText,
		})
	}

	pageCount := doc.PageCount
	if pageCount < len(pageSpans) {
		pageCount = len(pageSpans)
	}
	outlineCopy := make([]extract.OutlineNode, len(doc.Outline))
	copy(outlineCopy, doc.Outline)

	return &PDFChunkResult{
		FullText: fullText,
		Title:    title,
		Author:   author,
		Chunks:   outChunks,
		Outline: DocOutlineRecord{
			Path:             normPath,
			DocTitle:         title,
			DocAuthor:        author,
			PageCount:        pageCount,
			ExtractorVersion: doc.ExtractorVersion,
			ComplexPages:     complexPages,
			Outline:          outlineCopy,
			Pages:            pageMaps,
		},
	}, nil
}

type pdfSectionSpan struct {
	startByte int
	endByte   int
	startRune int
	endRune   int
}

// splitPDFSectionsByHeading hard-breaks normalized PDF text on ATX headings
// (#, ##, ###) outside fenced code, display math, and HTML tables. Back-to-back
// heading lines with no intervening body remain attached to the next section so
// no empty heading-only stub chunks are created.
func splitPDFSectionsByHeading(text string) []pdfSectionSpan {
	if text == "" {
		return nil
	}
	var sections []pdfSectionSpan
	secStartByte := 0
	secStartRune := 0
	secHasBody := false

	inFence := false
	var fenceChar byte
	fenceLen := 0
	inDollarMath := false
	inBracketMath := false
	inHTMLTable := false
	lastTableCloseByte := lastIndexFoldASCII(text, "</table>")

	byteOff := 0
	runeOff := 0
	for byteOff < len(text) {
		nl := strings.IndexByte(text[byteOff:], '\n')
		var lineWithNL, line string
		var nextByte int
		if nl < 0 {
			lineWithNL = text[byteOff:]
			line = lineWithNL
			nextByte = len(text)
		} else {
			lineWithNL = text[byteOff : byteOff+nl+1]
			line = text[byteOff : byteOff+nl]
			nextByte = byteOff + nl + 1
		}
		lineRunes := utf8.RuneCountInString(lineWithNL)
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))

		if inFence {
			if isFenceCloseLine(line, fenceChar, fenceLen) {
				inFence = false
			}
			secHasBody = true
			byteOff = nextByte
			runeOff += lineRunes
			continue
		}
		if inHTMLTable {
			if containsHTMLTableClose(line) {
				inHTMLTable = false
			}
			secHasBody = true
			byteOff = nextByte
			runeOff += lineRunes
			continue
		}
		if inDollarMath {
			if strings.Contains(trimmed, "$$") {
				inDollarMath = false
			}
			secHasBody = true
			byteOff = nextByte
			runeOff += lineRunes
			continue
		}
		if inBracketMath {
			if strings.Contains(trimmed, `\]`) {
				inBracketMath = false
			}
			secHasBody = true
			byteOff = nextByte
			runeOff += lineRunes
			continue
		}

		if ch, n, ok := isFenceOpenLine(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			secHasBody = true
		} else if containsHTMLTableOpen(line) {
			if !containsHTMLTableClose(line) && lastTableCloseByte >= nextByte {
				inHTMLTable = true
			}
			secHasBody = true
		} else if strings.HasPrefix(trimmed, "$$") {
			if !strings.Contains(trimmed[2:], "$$") {
				inDollarMath = true
			}
			secHasBody = true
		} else if strings.HasPrefix(trimmed, `\[`) {
			if !strings.Contains(trimmed[2:], `\]`) {
				inBracketMath = true
			}
			secHasBody = true
		} else if lvl, _, ok := parseATXHeading(line); ok && lvl >= 1 && lvl <= 3 {
			if secHasBody && byteOff > secStartByte {
				sections = append(sections, pdfSectionSpan{
					startByte: secStartByte,
					endByte:   byteOff,
					startRune: secStartRune,
					endRune:   runeOff,
				})
				secStartByte = byteOff
				secStartRune = runeOff
				secHasBody = false
			}
		} else if trimmed != "" {
			secHasBody = true
		}

		byteOff = nextByte
		runeOff += lineRunes
	}

	if len(text) > secStartByte {
		sections = append(sections, pdfSectionSpan{
			startByte: secStartByte,
			endByte:   len(text),
			startRune: secStartRune,
			endRune:   runeOff,
		})
	}
	return sections
}

// pageIndexForStartByte uses binary search to locate the first non-empty page
// containing or following startByte (advancing past empty pages and inter-page
// "\n\n" separators).
func pageIndexForStartByte(spans []pdfPageSpan, startByte int) int {
	if len(spans) <= 1 {
		return 0
	}
	lo, hi := 0, len(spans)-1
	for lo < hi {
		mid := lo + (hi-lo)/2
		if spans[mid].endByte <= startByte {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	for lo < len(spans)-1 && spans[lo].startByte == spans[lo].endByte {
		lo++
	}
	for lo > 0 && spans[lo].startByte == spans[lo].endByte {
		lo--
	}
	return lo
}

// pageIndexForEndByte uses binary search to locate the last non-empty page at
// or before endByte (walking back past empty pages and inter-page "\n\n"
// separators).
func pageIndexForEndByte(spans []pdfPageSpan, endByte int) int {
	if len(spans) <= 1 {
		return 0
	}
	lo, hi := 0, len(spans)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if spans[mid].startByte <= endByte {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	for lo > 0 && spans[lo].startByte == spans[lo].endByte {
		lo--
	}
	for lo < len(spans)-1 && spans[lo].startByte == spans[lo].endByte {
		lo++
	}
	return lo
}

func outlineBreadcrumbForPage(outline []extract.OutlineNode, pageNum int) string {
	if len(outline) == 0 || pageNum <= 0 {
		return ""
	}
	var stack []mdHeading
	for _, node := range outline {
		if node.Page > pageNum {
			break
		}
		title := sanitizeUTF8(strings.TrimSpace(node.Title))
		if title == "" {
			continue
		}
		lvl := node.Level
		if lvl <= 0 {
			lvl = 1
		}
		pushMDHeading(&stack, lvl, title)
	}
	return formatHeadingBreadcrumb(stack)
}

func mergePDFBreadcrumbs(tocCrumb, mdCrumb string) string {
	toc := strings.TrimSpace(tocCrumb)
	md := strings.TrimSpace(mdCrumb)
	if toc == "" {
		return md
	}
	if md == "" {
		return toc
	}
	tocLower := strings.ToLower(toc)
	mdLower := strings.ToLower(md)
	if mdLower == tocLower || strings.HasPrefix(mdLower, tocLower+" > ") {
		return md
	}
	if strings.HasPrefix(tocLower, mdLower+" > ") || strings.HasSuffix(tocLower, " > "+mdLower) {
		return toc
	}
	// Deduplicate overlapping boundary segment (e.g. TOC="A > B", MD="B > C" -> "A > B > C").
	tocParts := strings.Split(toc, " > ")
	mdParts := strings.Split(md, " > ")
	startIdx := 0
	for startIdx < len(mdParts) && strings.EqualFold(strings.TrimSpace(tocParts[len(tocParts)-1]), strings.TrimSpace(mdParts[startIdx])) {
		startIdx++
	}
	combined := append([]string(nil), tocParts...)
	combined = append(combined, mdParts[startIdx:]...)
	for len(combined) > 1 && utf8.RuneCountInString(strings.Join(combined, " > ")) > maxHeadingBreadcrumbRunes {
		combined = combined[1:]
	}
	joined := strings.Join(combined, " > ")
	if utf8.RuneCountInString(joined) > maxHeadingBreadcrumbRunes {
		runes := []rune(joined)
		joined = strings.TrimSpace(string(runes[:maxHeadingBreadcrumbRunes]))
	}
	return joined
}

// IsReferencesHeading reports whether a heading title designates a
// References or Bibliography section (handling optional section numbering).
func IsReferencesHeading(title string) bool {
	s := strings.TrimSpace(title)
	if s == "" {
		return false
	}
	// Strip leading ATX hashes if present.
	s = strings.TrimLeft(s, "#")
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	hadKeywordPrefix := false
	for _, pref := range []string{"section ", "chapter ", "appendix "} {
		if strings.HasPrefix(lower, pref) {
			s = strings.TrimSpace(s[len(pref):])
			lower = strings.ToLower(s)
			hadKeywordPrefix = true
			break
		}
	}
	// Strip leading section numbers/letters/Roman numerals like "7.", "7.1 ",
	// "A:", "A. ", "IV. ", or bare "A "/"IV " after "Appendix "/"Chapter ".
	if ws := strings.IndexAny(s, " \t"); ws > 0 {
		tok := s[:ws]
		rest := strings.TrimSpace(s[ws+1:])
		if rest != "" && isSectionMarkerToken(tok, hadKeywordPrefix) {
			s = rest
		}
	}
	s = strings.TrimRight(strings.ToLower(strings.TrimSpace(s)), ".:; ")
	switch s {
	case "references", "bibliography", "works cited", "literature cited", "reference list", "cited literature":
		return true
	default:
		return false
	}
}

func isSectionMarkerToken(tok string, allowBareAlphaOrRoman bool) bool {
	if tok == "" {
		return false
	}
	// Numeric section markers: "7", "7.", "7.1", "7.2:", "7)", "7-".
	hasDigit := false
	allNumMarker := true
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if unicode.IsDigit(rune(c)) {
			hasDigit = true
			continue
		}
		if c != '.' && c != ':' && c != '-' && c != ')' {
			allNumMarker = false
			break
		}
	}
	if hasDigit && allNumMarker {
		return true
	}

	core := tok
	hasDelim := false
	if last := core[len(core)-1]; last == '.' || last == ':' || last == '-' || last == ')' {
		hasDelim = true
		core = core[:len(core)-1]
	}
	if core == "" || (!hasDelim && !allowBareAlphaOrRoman) {
		return false
	}
	if len(core) == 1 && ((core[0] >= 'a' && core[0] <= 'z') || (core[0] >= 'A' && core[0] <= 'Z')) {
		return true
	}
	return isASCIIRomanNumeral(core)
}

func isASCIIRomanNumeral(s string) bool {
	if len(s) == 0 || len(s) > 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 'i', 'v', 'x', 'l', 'c', 'd', 'm', 'I', 'V', 'X', 'L', 'C', 'D', 'M':
		default:
			return false
		}
	}
	return true
}

func isReferencesBreadcrumb(breadcrumb string) bool {
	if strings.TrimSpace(breadcrumb) == "" {
		return false
	}
	for _, part := range strings.Split(breadcrumb, " > ") {
		if IsReferencesHeading(part) {
			return true
		}
	}
	return false
}

func chunkStartsWithReferencesHeading(chunkText string) bool {
	lines := strings.SplitN(chunkText, "\n", 5)
	limit := min(4, len(lines))
	for i := 0; i < limit; i++ {
		trimmed := strings.TrimSpace(strings.TrimSuffix(lines[i], "\r"))
		if trimmed == "" {
			continue
		}
		if _, title, ok := parseATXHeading(trimmed); ok {
			return IsReferencesHeading(title)
		}
		if IsReferencesHeading(trimmed) {
			return true
		}
		break
	}
	return false
}

// FlattenHTMLTablesForEmbed converts verbose HTML <table>...</table> markup
// into compact pipe-delimited row text strictly for embedding inputs while
// leaving surrounding prose and Markdown tables intact.
func FlattenHTMLTablesForEmbed(text string) string {
	if text == "" || indexHTMLTagOpen(text, "<table") < 0 {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	pos := 0
	for pos < len(text) {
		relOpen := indexHTMLTagOpen(text[pos:], "<table")
		if relOpen < 0 {
			out.WriteString(text[pos:])
			break
		}
		absOpen := pos + relOpen
		relClose := indexFoldASCII(text[absOpen:], "</table>")
		if relClose < 0 {
			out.WriteString(text[pos:])
			break
		}
		absClose := absOpen + relClose + len("</table>")
		out.WriteString(text[pos:absOpen])
		out.WriteString(flattenSingleHTMLTable(text[absOpen:absClose]))
		pos = absClose
	}
	return out.String()
}

func flattenSingleHTMLTable(tableHTML string) string {
	var rowLines []string
	if relCap := indexHTMLTagOpen(tableHTML, "<caption"); relCap >= 0 {
		if capTagEnd := strings.IndexByte(tableHTML[relCap:], '>'); capTagEnd >= 0 {
			capStart := relCap + capTagEnd + 1
			if relCapEnd := indexFoldASCII(tableHTML[capStart:], "</caption>"); relCapEnd >= 0 {
				if capText := stripHTMLTagsCompact(tableHTML[capStart : capStart+relCapEnd]); capText != "" {
					rowLines = append(rowLines, capText)
				}
			}
		}
	}
	pos := 0
	for pos < len(tableHTML) {
		relTR := indexHTMLTagOpen(tableHTML[pos:], "<tr")
		if relTR < 0 {
			break
		}
		absTR := pos + relTR
		tagEnd := strings.IndexByte(tableHTML[absTR:], '>')
		if tagEnd < 0 {
			break
		}
		rowBodyStart := absTR + tagEnd + 1
		relEndTR := indexFoldASCII(tableHTML[rowBodyStart:], "</tr>")
		var rowBody string
		if relEndTR < 0 {
			rowBody = tableHTML[rowBodyStart:]
			pos = len(tableHTML)
		} else {
			rowBody = tableHTML[rowBodyStart : rowBodyStart+relEndTR]
			pos = rowBodyStart + relEndTR + len("</tr>")
		}
		cells := extractHTMLTableCells(rowBody)
		if len(cells) > 0 {
			rowLines = append(rowLines, strings.Join(cells, " | "))
		}
	}
	if len(rowLines) == 0 {
		return stripHTMLTagsCompact(tableHTML)
	}
	return strings.Join(rowLines, "\n")
}

func extractHTMLTableCells(rowHTML string) []string {
	var cells []string
	pos := 0
	for pos < len(rowHTML) {
		rel, closeTag := indexNextHTMLTableCellOpen(rowHTML[pos:])
		if rel < 0 {
			return cells
		}
		absStart := pos + rel
		tagEnd := strings.IndexByte(rowHTML[absStart:], '>')
		if tagEnd < 0 {
			break
		}
		cellStart := absStart + tagEnd + 1
		relEnd := indexFoldASCII(rowHTML[cellStart:], closeTag)
		var cellRaw string
		if relEnd < 0 {
			cellRaw = rowHTML[cellStart:]
			pos = len(rowHTML)
		} else {
			cellRaw = rowHTML[cellStart : cellStart+relEnd]
			pos = cellStart + relEnd + len(closeTag)
		}
		cells = append(cells, stripHTMLTagsCompact(cellRaw))
	}
	return cells
}

func indexNextHTMLTableCellOpen(s string) (int, string) {
	for i := 0; i+3 <= len(s); i++ {
		if s[i] != '<' {
			continue
		}
		if s[i+1] != 't' && s[i+1] != 'T' {
			continue
		}
		var closeTag string
		switch s[i+2] {
		case 'h', 'H':
			closeTag = "</th>"
		case 'd', 'D':
			closeTag = "</td>"
		default:
			continue
		}
		if i+3 < len(s) {
			c := s[i+3]
			if c != '>' && c != ' ' && c != '\t' && c != '\r' && c != '\n' && c != '/' {
				continue
			}
		}
		return i, closeTag
	}
	return -1, ""
}

func stripHTMLTagsCompact(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inTag := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '<' {
			inTag = true
			b.WriteByte(' ')
			continue
		}
		if c == '>' {
			inTag = false
			continue
		}
		if !inTag {
			b.WriteByte(c)
		}
	}
	unescaped := html.UnescapeString(b.String())
	unescaped = strings.ReplaceAll(unescaped, "\u00A0", " ")
	return strings.Join(strings.Fields(unescaped), " ")
}

// FormatPDFEmbedText builds the contextualized embedding input for a PDF chunk:
// "Title | Author | Section | Pages pX-pY\n\n<flattened body>".
func FormatPDFEmbedText(title, author, section string, startPage, endPage int, body string) []byte {
	return formatPDFEmbedTextWithTableContext(title, author, section, startPage, endPage, body, "", false)
}

func formatPDFEmbedTextWithTableContext(title, author, section string, startPage, endPage int, body, tableHeader string, isHTMLTable bool) []byte {
	var headerParts []string
	if t := strings.TrimSpace(sanitizeUTF8(title)); t != "" {
		headerParts = append(headerParts, t)
	}
	if a := strings.TrimSpace(sanitizeUTF8(author)); a != "" {
		headerParts = append(headerParts, a)
	}
	if sec := strings.TrimSpace(sanitizeUTF8(section)); sec != "" {
		headerParts = append(headerParts, sec)
	}
	if startPage > 0 {
		if endPage > startPage {
			headerParts = append(headerParts, fmt.Sprintf("Pages p%d-p%d", startPage, endPage))
		} else {
			headerParts = append(headerParts, fmt.Sprintf("Pages p%d", startPage))
		}
	}
	sanitizedBody := sanitizeUTF8(body)
	sanitizedHdr := strings.TrimSpace(sanitizeUTF8(tableHeader))
	var flatBody string
	switch {
	case isHTMLTable:
		flatBody = flattenHTMLTableFragmentWithContext(sanitizedBody, sanitizedHdr)
	case sanitizedHdr != "":
		flatBody = strings.TrimSpace(sanitizedHdr + "\n" + strings.TrimLeft(FlattenHTMLTablesForEmbed(sanitizedBody), "\n"))
	default:
		flatBody = strings.TrimSpace(FlattenHTMLTablesForEmbed(sanitizedBody))
	}
	header := strings.Join(headerParts, " | ")
	if header == "" {
		return []byte(flatBody)
	}
	if flatBody == "" {
		return []byte(header)
	}
	return []byte(header + "\n\n" + flatBody)
}

func flattenHTMLTableFragmentWithContext(body, tableHeader string) string {
	openIdx := indexHTMLTagOpen(body, "<table")
	closeIdx := lastIndexFoldASCII(body, "</table>")
	// Complete table(s) without injected continuation header: preserve any
	// surrounding or interleaved prose directly via FlattenHTMLTablesForEmbed.
	if tableHeader == "" && openIdx >= 0 && closeIdx >= 0 && openIdx < closeIdx {
		return strings.TrimSpace(FlattenHTMLTablesForEmbed(body))
	}
	prefix := ""
	tablePart := body
	if openIdx > 0 && (closeIdx < 0 || openIdx < closeIdx) {
		prefix = strings.TrimSpace(body[:openIdx])
		tablePart = body[openIdx:]
		if closeIdx >= 0 {
			closeIdx -= openIdx
		}
	}
	suffix := ""
	if closeIdx >= 0 {
		closeEnd := closeIdx + len("</table>")
		if closeEnd < len(tablePart) {
			suffix = strings.TrimSpace(tablePart[closeEnd:])
			tablePart = tablePart[:closeEnd]
		}
	}
	if tableHeader != "" {
		tablePart = tableHeader + "\n" + tablePart
	}
	flatTable := strings.TrimSpace(flattenSingleHTMLTable(tablePart))
	var parts []string
	if prefix != "" {
		parts = append(parts, prefix)
	}
	if flatTable != "" {
		parts = append(parts, flatTable)
	}
	if suffix != "" {
		parts = append(parts, suffix)
	}
	return strings.Join(parts, "\n")
}
