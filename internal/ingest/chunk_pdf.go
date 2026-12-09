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
	"github.com/snissn/treedb-repo-mcp/internal/okf"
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
	Path              string                  `json:"path"`
	DocTitle          string                  `json:"doc_title,omitempty"`
	DocAuthor         string                  `json:"doc_author,omitempty"`
	PageCount         int                     `json:"page_count"`
	ExtractorVersion  string                  `json:"extractor_version,omitempty"`
	DocIDs            []string                `json:"doc_ids,omitempty"`
	ComplexPages      []int                   `json:"complex_pages,omitempty"`
	Outline           []extract.OutlineNode   `json:"outline,omitempty"`
	Captions          []extract.CaptionAnchor `json:"captions,omitempty"`
	Pages             []PageChunkMap          `json:"pages,omitempty"`
	OKFRole           string                  `json:"okf_role,omitempty"`
	OKFBundle         string                  `json:"okf_bundle,omitempty"`
	OKFSpecVersion    string                  `json:"okf_spec_version,omitempty"`
	OKFType           string                  `json:"okf_type,omitempty"`
	OKFDescription    string                  `json:"okf_description,omitempty"`
	OKFLicense        string                  `json:"okf_license,omitempty"`
	OKFTags           []string                `json:"okf_tags,omitempty"`
	OKFStatus         string                  `json:"okf_status,omitempty"`
	OKFTrust          string                  `json:"okf_trust,omitempty"`
	OKFStaleAfter     int64                   `json:"okf_stale_after,omitempty"`
	OKFHasStaleAfter  bool                    `json:"okf_has_stale_after,omitempty"`
	OKFStaleMalformed bool                    `json:"okf_stale_malformed,omitempty"`
	OKFSupersededBy   string                  `json:"okf_superseded_by,omitempty"`
	OKFAttested       bool                    `json:"okf_attested,omitempty"`
	OKFFindings       []okf.Finding           `json:"okf_findings,omitempty"`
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
		case "doc_ids":
			out.DocIDs, err = jsoncodec.StringSlice(val, dt, &scratch)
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
		case "captions":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected captions array, got %s", dt)
			}
			err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected caption anchor object, got %s", elemType)
				}
				var ca extract.CaptionAnchor
				if cErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "kind":
						ca.Kind, fErr = jsoncodec.String(v, vdt, &scratch)
					case "label":
						ca.Label, fErr = jsoncodec.String(v, vdt, &scratch)
					case "text":
						ca.Text, fErr = jsoncodec.String(v, vdt, &scratch)
					case "page":
						ca.Page, fErr = jsoncodec.Int(v, vdt)
					}
					return fErr
				}); cErr != nil {
					return cErr
				}
				out.Captions = append(out.Captions, ca)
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
		case "okf_role":
			out.OKFRole, err = jsoncodec.String(val, dt, &scratch)
		case "okf_bundle":
			out.OKFBundle, err = jsoncodec.String(val, dt, &scratch)
		case "okf_spec_version":
			out.OKFSpecVersion, err = jsoncodec.String(val, dt, &scratch)
		case "okf_type":
			out.OKFType, err = jsoncodec.String(val, dt, &scratch)
		case "okf_description":
			out.OKFDescription, err = jsoncodec.String(val, dt, &scratch)
		case "okf_license":
			out.OKFLicense, err = jsoncodec.String(val, dt, &scratch)
		case "okf_tags":
			out.OKFTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "okf_status":
			out.OKFStatus, err = jsoncodec.String(val, dt, &scratch)
		case "okf_trust":
			out.OKFTrust, err = jsoncodec.String(val, dt, &scratch)
		case "okf_stale_after":
			out.OKFStaleAfter, err = jsoncodec.Int64(val, dt)
		case "okf_has_stale_after":
			out.OKFHasStaleAfter, err = jsoncodec.Bool(val, dt)
		case "okf_stale_malformed":
			out.OKFStaleMalformed, err = jsoncodec.Bool(val, dt)
		case "okf_superseded_by":
			out.OKFSupersededBy, err = jsoncodec.String(val, dt, &scratch)
		case "okf_attested":
			out.OKFAttested, err = jsoncodec.Bool(val, dt)
		case "okf_findings":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("expected okf_findings array, got %s", dt)
			}
			err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("expected okf_findings object, got %s", elemType)
				}
				var f okf.Finding
				if fErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fieldErr error
					switch string(k) {
					case "path":
						f.Path, fieldErr = jsoncodec.String(v, vdt, &scratch)
					case "line":
						f.Line, fieldErr = jsoncodec.Int(v, vdt)
					case "level":
						f.Level, fieldErr = jsoncodec.String(v, vdt, &scratch)
					case "code":
						f.Code, fieldErr = jsoncodec.String(v, vdt, &scratch)
					case "message":
						f.Message, fieldErr = jsoncodec.String(v, vdt, &scratch)
					}
					return fieldErr
				}); fErr != nil {
					return fErr
				}
				out.OKFFindings = append(out.OKFFindings, f)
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

// ChunkExtractedPDF is a thin compatibility wrapper over ChunkStructuredDocument
// for extracted PDF documents.
func ChunkExtractedPDF(parentID, normPath string, doc *extract.ExtractedDoc, cfg config.Config) (*PDFChunkResult, error) {
	return ChunkStructuredDocument(parentID, normPath, doc, cfg)
}

// ChunkStructuredDocument builds Small-to-Big page- and outline-aware chunks for
// any extracted structured document (PDF, DOCX, XLSX, PPTX, HTML, EPUB):
//   - concatenates normalized pages while tracking exact byte/line spans
//   - hard-breaks on # / ## / ### Markdown headings so sections stay focused
//   - uses PDFChunkSizeRunes (default 1500) / PDFChunkOverlapRunes (default 220)
//   - protects display math ($$...$$, \[...\]), fenced code, HTML tables, and pipe tables
//   - repeats table headers when splitting oversized tables
//   - maps each chunk to exact [StartPage, EndPage] via binary search over page byte offsets
//   - merges document outline nodes + in-page headings into unified breadcrumbs
//   - tags References / Bibliography chunks with IsReferences=true
//   - builds contextual EmbedText with flattened HTML tables while preserving clean body
func ChunkStructuredDocument(parentID, normPath string, doc *extract.ExtractedDoc, cfg config.Config) (*PDFChunkResult, error) {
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
		page1 := ""
		if len(pageSpans) > 0 && pageSpans[0].endByte > pageSpans[0].startByte {
			page1 = fullText[pageSpans[0].startByte:pageSpans[0].endByte]
		}
		title = sanitizeUTF8(extractPDFTitleFromText(normPath, page1, fullText))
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

	pdfHeadings := buildPDFHeadingIndex(fullText)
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

	captions := ExtractCaptionAnchors(doc.Pages)
	var captionsByPage map[int][]extract.CaptionAnchor
	if len(captions) > 0 {
		captionsByPage = make(map[int][]extract.CaptionAnchor)
		for _, c := range captions {
			captionsByPage[c.Page] = append(captionsByPage[c.Page], c)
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
		mdCrumb := sanitizeUTF8(pdfHeadings.headingAtPDF(startByte, ch.Text))
		heading := mergePDFBreadcrumbs(tocCrumb, mdCrumb)
		var isRefs bool
		switch {
		case chunkStartsWithReferencesHeading(ch.Text):
			isRefs = true
		case chunkStartsWithExplicitNonRefHeading(ch.Text) && !isReferencesBreadcrumb(mdCrumb):
			isRefs = false
		case looksLikeBibliographyChunk(ch.Text):
			isRefs = true
		case chunkIsPostRefFigureAppendix(ch.Text):
			isRefs = false
		case mdCrumb != "":
			isRefs = isReferencesBreadcrumb(mdCrumb)
		default:
			isRefs = isReferencesBreadcrumb(tocCrumb)
		}

		bodySanitized := sanitizeUTF8(ch.Text)
		ch.Text = bodySanitized
		var pageCaptions []extract.CaptionAnchor
		if len(captionsByPage) > 0 {
			for p := startPage; p <= endPage; p++ {
				if pc := captionsByPage[p]; len(pc) > 0 {
					pageCaptions = append(pageCaptions, pc...)
				}
			}
		}
		embedText := formatPDFEmbedTextWithTableContext(title, author, heading, startPage, endPage, bodySanitized, fc.TableHeader, fc.IsHTMLTable, pageCaptions)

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
			Captions:         captions,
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
	var headingStack []mdHeading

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
		} else if lvl, title, ok := parsePDFHeadingLineInContext(line, isReferencesStack(headingStack)); ok {
			pushMDHeading(&headingStack, lvl, title)
			if lvl >= 1 && lvl <= 3 && secHasBody && byteOff > secStartByte {
				sections = append(sections, pdfSectionSpan{
					startByte: secStartByte,
					endByte:   byteOff,
					startRune: secStartRune,
					endRune:   runeOff,
				})
				secStartByte = byteOff
				secStartRune = runeOff
				secHasBody = false
			} else if lvl > 3 {
				secHasBody = true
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
	return formatPDFEmbedTextWithTableContext(title, author, section, startPage, endPage, body, "", false, nil)
}

func formatPDFEmbedTextWithTableContext(title, author, section string, startPage, endPage int, body, tableHeader string, isHTMLTable bool, captions []extract.CaptionAnchor) []byte {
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
	if captionLine := formatCaptionsEmbedHeader(captions, startPage, endPage); captionLine != "" {
		if header != "" {
			header += "\n" + captionLine
		} else {
			header = captionLine
		}
	}
	if header == "" {
		return []byte(flatBody)
	}
	if flatBody == "" {
		return []byte(header)
	}
	return []byte(header + "\n\n" + flatBody)
}

const (
	maxCaptionsPerDoc          = 256
	maxCaptionTextRunes        = 240
	maxCaptionEmbedHeaderRunes = 240
)

type captionDedupeKey struct {
	kind      string
	label     string
	page      int
	extraText string
}

// ExtractCaptionAnchors performs a single-pass O(N) deterministic scan over
// extracted document pages to locate line-start figure and table captions
// (numbered/sub-numbered PDF/academic captions as well as normalized HTML
// "Figure: ..." / "Table: ..." caption lines). Bare mid-sentence references
// are strictly rejected. Results preserve document order, deduplicate by
// (kind, canonical_label, page), and cap at 256 captions per document.
func ExtractCaptionAnchors(pages []extract.ExtractedPage) []extract.CaptionAnchor {
	if len(pages) == 0 {
		return nil
	}
	var out []extract.CaptionAnchor
	seen := make(map[captionDedupeKey]struct{})

	for i, p := range pages {
		pageNum := p.PageNum
		if pageNum <= 0 {
			pageNum = i + 1
		}
		text := p.Text
		if text == "" {
			continue
		}
		inFence := false
		var fenceChar byte
		fenceLen := 0
		for off := 0; off < len(text); {
			nl := strings.IndexByte(text[off:], '\n')
			var line string
			if nl < 0 {
				line = text[off:]
				off = len(text)
			} else {
				line = text[off : off+nl]
				off += nl + 1
			}
			if inFence {
				if isFenceCloseLine(line, fenceChar, fenceLen) {
					inFence = false
					fenceChar = 0
					fenceLen = 0
				}
				continue
			}
			if ch, n, ok := isFenceOpenLine(line); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			kind, label, capText, numbered, ok := parseCaptionAnchorLine(line)
			if !ok {
				continue
			}
			key := captionDedupeKey{
				kind:  kind,
				label: strings.ToLower(label),
				page:  pageNum,
			}
			if !numbered {
				key.extraText = strings.ToLower(capText)
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, extract.CaptionAnchor{
				Kind:  kind,
				Label: label,
				Text:  capText,
				Page:  pageNum,
			})
			if len(out) >= maxCaptionsPerDoc {
				return out
			}
		}
	}
	return out
}

func formatCaptionsEmbedHeader(captions []extract.CaptionAnchor, startPage, endPage int) string {
	if len(captions) == 0 {
		return ""
	}
	if startPage > 0 && endPage < startPage {
		endPage = startPage
	}
	const prefix = "Captions: "
	var b strings.Builder
	usedRunes := len(prefix)
	written := 0
	for _, c := range captions {
		if startPage > 0 && (c.Page < startPage || c.Page > endPage) {
			continue
		}
		lbl := strings.Join(strings.Fields(sanitizeUTF8(c.Label)), " ")
		txt := strings.Join(strings.Fields(sanitizeUTF8(c.Text)), " ")
		var entry string
		switch {
		case lbl != "" && txt != "":
			entry = lbl + ": " + txt
		case lbl != "":
			entry = lbl
		case txt != "":
			entry = txt
		default:
			continue
		}
		sepRunes := 0
		if written > 0 {
			sepRunes = 3 // " | "
		}
		rem := maxCaptionEmbedHeaderRunes - usedRunes - sepRunes
		if rem <= 0 {
			break
		}
		rc := utf8.RuneCountInString(entry)
		if rc <= rem {
			if written == 0 {
				b.WriteString(prefix)
			} else {
				b.WriteString(" | ")
			}
			b.WriteString(entry)
			usedRunes += sepRunes + rc
			written++
		} else {
			frag := truncateCaptionRunes(entry, rem)
			if frag != "" {
				if written == 0 {
					b.WriteString(prefix)
				} else {
					b.WriteString(" | ")
				}
				b.WriteString(frag)
				written++
			}
			break
		}
	}
	if written == 0 {
		return ""
	}
	return b.String()
}

func parseCaptionAnchorLine(line string) (kind, label, text string, numbered, ok bool) {
	trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	if len(trimmed) < 6 {
		return "", "", "", false, false
	}

	emph := ""
	rest := trimmed
	switch {
	case strings.HasPrefix(rest, "**"):
		emph = "**"
		rest = rest[2:]
	case strings.HasPrefix(rest, "__"):
		emph = "__"
		rest = rest[2:]
	case strings.HasPrefix(rest, "*"):
		emph = "*"
		rest = rest[1:]
	case strings.HasPrefix(rest, "_"):
		emph = "_"
		rest = rest[1:]
	}
	rest = strings.TrimLeft(rest, " \t")

	var canonPrefix string
	var afterKw string
	var isAbbrevFig bool
	var allowUnnumbered bool

	switch {
	case hasASCIIFoldPrefix(rest, "figure"):
		afterKw = rest[len("figure"):]
		kind = "figure"
		canonPrefix = "Figure"
		allowUnnumbered = true
	case hasASCIIFoldPrefix(rest, "fig."):
		afterKw = rest[len("fig."):]
		kind = "figure"
		canonPrefix = "Figure"
		isAbbrevFig = true
	case hasASCIIFoldPrefix(rest, "fig"):
		afterKw = rest[len("fig"):]
		kind = "figure"
		canonPrefix = "Figure"
	case hasASCIIFoldPrefix(rest, "table"):
		afterKw = rest[len("table"):]
		kind = "table"
		canonPrefix = "Table"
		allowUnnumbered = true
	default:
		return "", "", "", false, false
	}
	if afterKw == "" {
		return "", "", "", false, false
	}

	emphClosed := false
	// Branch A: Normalized HTML caption "Figure: ..." or "Table: ...".
	if allowUnnumbered {
		probe := afterKw
		closedBeforeColon := false
		if emph != "" && strings.HasPrefix(probe, emph) {
			probe = probe[len(emph):]
			closedBeforeColon = true
		}
		if strings.HasPrefix(probe, ":") {
			descRaw := probe[1:]
			emphClosed = closedBeforeColon
			if !emphClosed && emph != "" && strings.HasPrefix(descRaw, emph) {
				descRaw = descRaw[len(emph):]
				emphClosed = true
			}
			desc := normalizeCaptionText(descRaw, emph, emphClosed)
			if desc == "" {
				return "", "", "", false, false
			}
			return kind, canonPrefix, desc, false, true
		}
	}

	// Branch B: Numbered / sub-numbered caption ("Figure 2", "Fig. 3a", "Figure A.1", "Table S2").
	if !isAbbrevFig && afterKw[0] != ' ' && afterKw[0] != '\t' {
		return "", "", "", false, false
	}
	numStart := strings.TrimLeft(afterKw, " \t")
	if numStart == "" {
		return "", "", "", false, false
	}

	numTok, afterNum, isRoman, numOK := parseCaptionNumberToken(numStart)
	if !numOK {
		return "", "", "", false, false
	}

	if emph != "" && strings.HasPrefix(afterNum, emph) {
		afterNum = afterNum[len(emph):]
		emphClosed = true
	}

	explicitDelim := false
	descRaw := ""
	switch {
	case strings.HasPrefix(afterNum, ":"):
		explicitDelim = true
		descRaw = afterNum[1:]
	case strings.HasPrefix(afterNum, "."):
		explicitDelim = true
		descRaw = afterNum[1:]
	default:
		trimmedAfter := strings.TrimLeft(afterNum, " \t")
		switch {
		case strings.HasPrefix(trimmedAfter, ":"):
			explicitDelim = true
			descRaw = trimmedAfter[1:]
		case strings.HasPrefix(trimmedAfter, "\u2014"): // em dash —
			explicitDelim = true
			descRaw = trimmedAfter[len("\u2014"):]
		case strings.HasPrefix(trimmedAfter, "\u2013"): // en dash –
			explicitDelim = true
			descRaw = trimmedAfter[len("\u2013"):]
		case strings.HasPrefix(trimmedAfter, "---"):
			explicitDelim = true
			descRaw = trimmedAfter[3:]
		case strings.HasPrefix(trimmedAfter, "--"):
			explicitDelim = true
			descRaw = trimmedAfter[2:]
		case strings.HasPrefix(trimmedAfter, "-"):
			explicitDelim = true
			descRaw = trimmedAfter[1:]
		default:
			if afterNum == "" || (afterNum[0] != ' ' && afterNum[0] != '\t') {
				return "", "", "", false, false
			}
			descRaw = trimmedAfter
		}
	}

	if isRoman && !explicitDelim && len(numTok) == 1 {
		return "", "", "", false, false
	}

	if !emphClosed && emph != "" && strings.HasPrefix(descRaw, emph) {
		descRaw = descRaw[len(emph):]
		emphClosed = true
	}

	desc := normalizeCaptionText(descRaw, emph, emphClosed)
	if desc == "" {
		return "", "", "", false, false
	}
	if !explicitDelim && startsWithCaptionProseRefWord(desc) {
		return "", "", "", false, false
	}
	return kind, canonPrefix + " " + numTok, desc, true, true
}

func hasASCIIFoldPrefix(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lowerPrefix[i] {
			return false
		}
	}
	return true
}

// parseCaptionNumberToken parses numbered and sub-numbered caption identifiers
// such as "2", "3a", "A.1", "A.1b", "S2", "S1.2", "2.1", "2-1", or uppercase
// Roman numerals ("I".."XX").
func parseCaptionNumberToken(s string) (tok, rest string, isRoman, ok bool) {
	n := len(s)
	if n == 0 {
		return "", "", false, false
	}
	// 1. Optional single uppercase letter prefix (e.g. "A.1", "S2", "E1").
	i := 0
	hasPrefixLetter := false
	if s[0] >= 'A' && s[0] <= 'Z' {
		if n >= 2 && s[1] >= '0' && s[1] <= '9' {
			hasPrefixLetter = true
			i = 1
		} else if n >= 3 && (s[1] == '.' || s[1] == '-') && s[2] >= '0' && s[2] <= '9' {
			hasPrefixLetter = true
			i = 2
		}
	}

	if hasPrefixLetter || (s[0] >= '0' && s[0] <= '9') {
		segStart := i
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		digits := i - segStart
		if digits == 0 || digits > 3 {
			return "", "", false, false
		}
		// Optional dotted or hyphenated numeric sub-segments (e.g. ".1", ".2", "-1").
		for sub := 0; sub < 2 && i+1 < n && (s[i] == '.' || s[i] == '-') && s[i+1] >= '0' && s[i+1] <= '9'; sub++ {
			i++ // consume '.' or '-'
			dStart := i
			for i < n && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			if i-dStart > 3 {
				return "", "", false, false
			}
		}
		// Optional single trailing sub-panel letter (e.g. "3a", "A.1b").
		if i < n && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z')) {
			next := i + 1
			if next == n || !isASCIIAlphaNum(s[next]) {
				i++
			} else {
				return "", "", false, false
			}
		}
		if i < n && isASCIIAlphaNum(s[i]) {
			return "", "", false, false
		}
		return s[:i], s[i:], false, true
	}

	// 2. Uppercase Roman numerals ("I".."XX").
	j := 0
	for j < n && (s[j] == 'I' || s[j] == 'V' || s[j] == 'X') && j < 5 {
		j++
	}
	if j > 0 && (j == n || !isASCIIAlphaNum(s[j])) {
		switch s[:j] {
		case "I", "II", "III", "IV", "V", "VI", "VII", "VIII", "IX", "X",
			"XI", "XII", "XIII", "XIV", "XV", "XVI", "XVII", "XVIII", "XIX", "XX":
			return s[:j], s[j:], true, true
		}
	}
	return "", "", false, false
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func normalizeCaptionText(raw, emph string, emphClosed bool) string {
	s := strings.TrimSpace(sanitizeUTF8(raw))
	if !emphClosed && emph != "" && strings.HasSuffix(s, emph) {
		s = strings.TrimSpace(strings.TrimSuffix(s, emph))
	}
	if s == "" {
		return ""
	}
	s = strings.Join(strings.Fields(s), " ")
	hasContent := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return ""
	}
	return truncateCaptionRunes(s, maxCaptionTextRunes)
}

func truncateCaptionRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return strings.TrimSpace(s)
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func startsWithCaptionProseRefWord(desc string) bool {
	word := desc
	if idx := strings.IndexAny(word, " \t.,;:!?()"); idx >= 0 {
		word = word[:idx]
	}
	switch strings.ToLower(word) {
	case "and", "or", "for", "in", "on", "of", "to", "with", "from", "by", "at", "as",
		"is", "are", "was", "were", "has", "have", "had", "can", "could", "will", "would",
		"may", "might", "should", "that", "which", "where", "when", "we", "it", "but",
		"also", "then", "than", "so", "if", "not", "see", "above", "below", "here",
		"shows", "show", "illustrates", "illustrate", "presents", "present",
		"compares", "compare", "summarizes", "summarize", "depicts", "depict",
		"demonstrates", "demonstrate", "displays", "display", "lists", "list",
		"reports", "report", "gives", "give", "plots", "plot", "contains", "contain",
		"provides", "provide":
		return true
	default:
		return false
	}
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

func firstNonRefATXH1(text string, maxLines int) string {
	inFence := false
	var fenceChar byte
	fenceLen := 0
	lines := strings.Split(text, "\n")
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	for _, line := range lines {
		if inFence {
			if isFenceCloseLine(line, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := isFenceOpenLine(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			continue
		}
		if lvl, title, ok := parseATXHeading(line); ok && lvl == 1 && !IsReferencesHeading(title) {
			return title
		}
	}
	return ""
}

func extractPDFTitleFromText(normPath, page1Text, fullText string) string {
	// Prefer explicit Markdown ATX H1 on page 1 or within the first 40 lines of
	// fullText (matching extractDocumentTitle's scan window) before plain-text
	// layout title inference.
	if title := firstNonRefATXH1(page1Text, 0); title != "" {
		return title
	}
	if title := firstNonRefATXH1(fullText, 40); title != "" {
		return title
	}
	// Fall back to plain-text layout title inference on page 1 (LiteParse digital PDFs).
	if inferred := inferPlainTextPDFTitle(page1Text); inferred != "" {
		return inferred
	}
	return extractDocumentTitle(normPath, "markdown", fullText)
}

func inferPlainTextPDFTitle(page1Text string) string {
	if strings.TrimSpace(page1Text) == "" {
		return ""
	}
	lines := strings.Split(page1Text, "\n")
	var titleLines []string
	nonEmptySeen := 0
	for _, raw := range lines {
		s := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if s == "" {
			if len(titleLines) > 0 {
				break
			}
			continue
		}
		nonEmptySeen++
		if nonEmptySeen > 18 {
			break
		}
		norm := strings.Join(strings.Fields(s), " ")
		if len(titleLines) == 0 && isPDFTitleBoilerplateLine(norm) {
			continue
		}
		if isPDFTitleStopLine(norm) {
			break
		}
		if len(titleLines) > 0 && (isPDFTitleBoilerplateLine(norm) || isLikelyPDFAuthorLine(norm)) {
			break
		}
		if isLikelyPDFAuthorLine(norm) {
			continue
		}
		if utf8.RuneCountInString(norm) < 4 {
			if len(titleLines) > 0 {
				break
			}
			continue
		}
		titleLines = append(titleLines, norm)
		if len(titleLines) >= 2 {
			break
		}
	}
	if len(titleLines) == 0 {
		return ""
	}
	title := strings.TrimSpace(strings.Join(titleLines, " "))
	if utf8.RuneCountInString(title) > 160 {
		runes := []rune(title)
		title = strings.TrimSpace(string(runes[:160]))
	}
	return title
}

func isPDFTitleBoilerplateLine(s string) bool {
	low := strings.ToLower(s)
	for _, pref := range []string{
		"arxiv:", "hep-th/", "hep-ph/", "gr-qc/", "quant-ph/", "astro-ph/", "cond-mat/",
		"hutp-", "spht/", "prl ", "physical review", "selected for ", "week ending",
		"provided proper attribution", "reproduce the tables", "scholarly works",
		"(received ", "received ", "published ", "copyright ", "preprint", "proceedings of ",
		"http://", "https://",
	} {
		if strings.HasPrefix(low, pref) {
			return true
		}
	}
	for _, sub := range []string{"physical review", "week ending", "grants permission", "@"} {
		if strings.Contains(low, sub) {
			return true
		}
	}
	return false
}

func isPDFTitleStopLine(s string) bool {
	low := strings.ToLower(strings.TrimRight(s, ".: "))
	switch low {
	case "abstract", "contents", "table of contents", "introduction", "1 introduction", "1. introduction", "0. introduction":
		return true
	}
	if strings.HasPrefix(low, "abstract ") || strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return true
	}
	return false
}

func isLikelyPDFAuthorLine(s string) bool {
	if strings.ContainsAny(s, "@∗†‡") || strings.Contains(s, "et al.") {
		return true
	}
	low := strings.ToLower(s)
	for _, kw := range []string{
		"university", "institute", "laboratory", "collaboration", "department of",
		"google brain", "google research", "deepseek-ai", "service de physique",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	// Single-author line ending with affiliation footnote digit (e.g. "Juan Maldacena1").
	// Require a lowercase letter immediately before the digit so titles like
	// "Scaling Laws for GPT4" or "Notes on AdS5" are never skipped as authors.
	words := strings.Fields(s)
	if len(words) >= 2 && len(words) <= 5 {
		last := words[len(words)-1]
		if len(last) >= 2 && last[len(last)-1] >= '1' && last[len(last)-1] <= '9' {
			firstR, _ := utf8.DecodeRuneInString(last)
			prevR, _ := utf8.DecodeLastRuneInString(last[:len(last)-1])
			if unicode.IsLetter(firstR) && unicode.IsLower(prevR) {
				return true
			}
		}
	}
	// Author initials pattern like "C. Itzykson and J.-B. Zuber" or "B. P. Abbott".
	if len(words) >= 2 && len(words[0]) == 2 && words[0][1] == '.' && words[0][0] >= 'A' && words[0][0] <= 'Z' {
		return true
	}
	if strings.Count(s, ",") >= 2 {
		return true
	}
	return false
}

// parsePDFHeadingLine parses either a CommonMark ATX heading (# / ## / ###) or
// a clean plain-text academic section heading emitted by digital PDF extractors
// such as LiteParse (e.g. "1 Introduction", "3.2.1 Scaled Dot-Product Attention",
// "A. Appendix", "References").
func parsePDFHeadingLine(line string) (int, string, bool) {
	return parsePDFHeadingLineInContext(line, false)
}

func parsePDFHeadingLineInContext(line string, inReferences bool) (int, string, bool) {
	if lvl, title, ok := parseATXHeading(line); ok {
		return lvl, title, true
	}
	raw := strings.TrimSuffix(line, "\r")
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, "", false
	}
	if utf8.RuneCountInString(trimmed) > 110 {
		return 0, "", false
	}
	// Reject Table of Contents lines ending in wide spacing + trailing page number.
	if hasTrailingTOCPageNumber(trimmed) {
		return 0, "", false
	}
	// Reject URLs, citation blocks, captions, and parenthetical notes.
	low := strings.ToLower(trimmed)
	if strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "(") ||
		strings.Contains(low, "http://") || strings.Contains(low, "https://") ||
		strings.Contains(low, "arxiv:") || strings.Contains(low, "doi:") ||
		strings.Contains(low, "et al.") || strings.Contains(low, "pages ") ||
		strings.Contains(low, "proc.") || strings.Contains(trimmed, "@") {
		return 0, "", false
	}
	if strings.HasPrefix(low, "figure ") || strings.HasPrefix(low, "fig.") || strings.HasPrefix(low, "table ") {
		return 0, "", false
	}

	// Standalone unnumbered academic headings (level 1).
	if IsReferencesHeading(trimmed) {
		return 1, strings.TrimRight(strings.Join(strings.Fields(trimmed), " "), ".:; "), true
	}
	normNoPunct := strings.ToLower(strings.TrimRight(strings.Join(strings.Fields(trimmed), " "), ".: "))
	switch normNoPunct {
	case "abstract", "introduction", "background", "related work", "conclusion", "conclusions",
		"discussion", "acknowledgments", "acknowledgements", "appendix", "attention visualizations":
		return 1, strings.TrimRight(strings.Join(strings.Fields(trimmed), " "), ".: "), true
	}
	if title, ok := parseAppendixHeadingLine(trimmed); ok {
		return 1, title, true
	}

	// Numbered section headings: "1 Introduction", "1. Introduction", "3.2.1 Scaled Dot-Product Attention",
	// "A. Appendix", "A.1. Analysis of Reinforcement Learning".
	// Inside an active References section, reject digit-numbered lines (e.g. numbered
	// bibliography entries) while still allowing lettered appendix headings ("A. Appendix", "A.1 ...").
	return parseNumberedPDFHeading(trimmed, !inReferences)
}

func parseAppendixHeadingLine(trimmed string) (string, bool) {
	if utf8.RuneCountInString(trimmed) > 80 {
		return "", false
	}
	if strings.HasSuffix(trimmed, ".") || strings.HasSuffix(trimmed, ",") || strings.HasSuffix(trimmed, ";") {
		return "", false
	}
	words := strings.Fields(trimmed)
	if len(words) < 2 || len(words) > 10 {
		return "", false
	}
	firstLow := strings.ToLower(words[0])
	if firstLow == "appendix:" {
		if len(words[1]) > 0 && words[1][0] >= 'A' && words[1][0] <= 'Z' {
			return strings.Join(words, " "), true
		}
		return "", false
	}
	if firstLow != "appendix" {
		return "", false
	}
	idTok := strings.TrimRight(words[1], ".:")
	if !isAppendixIDToken(idTok) {
		return "", false
	}
	if len(words) == 2 {
		return strings.Join(words, " "), true
	}
	// If followed by title text (e.g. "Appendix A: Proofs" or "Appendix A Proofs"),
	// require the first title token (skipping optional dash separator) to start uppercase
	// so prose sentences like "Appendix A proves the convergence bound" are rejected.
	titleIdx := 2
	if words[titleIdx] == "-" || words[titleIdx] == "—" || words[titleIdx] == "–" || words[titleIdx] == ":" {
		titleIdx++
	}
	if titleIdx >= len(words) {
		return "", false
	}
	r, _ := utf8.DecodeRuneInString(words[titleIdx])
	if !unicode.IsUpper(r) {
		return "", false
	}
	return strings.Join(words, " "), true
}

func isAppendixIDToken(tok string) bool {
	if tok == "" {
		return false
	}
	if len(tok) == 1 && tok[0] >= 'A' && tok[0] <= 'H' {
		return true
	}
	switch tok {
	case "I", "II", "III", "IV", "V", "VI":
		return true
	}
	if len(tok) <= 2 {
		val := 0
		for i := 0; i < len(tok); i++ {
			if tok[i] < '0' || tok[i] > '9' {
				return false
			}
			val = val*10 + int(tok[i]-'0')
		}
		return val >= 1 && val <= 20
	}
	return false
}

func hasTrailingTOCPageNumber(s string) bool {
	// Trim trailing 1..4 digit page number.
	end := len(s)
	digits := 0
	for end > 0 && s[end-1] >= '0' && s[end-1] <= '9' && digits < 5 {
		end--
		digits++
	}
	if digits == 0 || digits > 4 || end == 0 {
		return false
	}
	prefix := s[:end]
	// Case 1: wide spacing before trailing page number (e.g. "1. Introduction      4").
	if strings.HasSuffix(prefix, "   ") {
		return true
	}
	// Case 2: dot-leader TOC line (e.g. "1. Introduction ....... 4" or "1. Intro . . . 4").
	trimPrefix := strings.TrimRight(prefix, " \t")
	dots := 0
	for i := len(trimPrefix) - 1; i >= 0; i-- {
		switch trimPrefix[i] {
		case '.':
			dots++
		case ' ', '\t':
		default:
			return dots >= 3
		}
	}
	return dots >= 3
}

func parseNumberedPDFHeading(trimmed string, allowNumeric bool) (int, string, bool) {
	// Split leading token from remainder.
	spIdx := strings.IndexAny(trimmed, " \t")
	if spIdx <= 0 {
		return 0, "", false
	}
	numTok := trimmed[:spIdx]
	restRaw := strings.TrimSpace(trimmed[spIdx:])
	if restRaw == "" {
		return 0, "", false
	}
	// Reject multi-column table rows or side-by-side diagram labels containing
	// multiple wide-space column gaps inside the title text itself.
	if strings.Contains(restRaw, "   ") {
		return 0, "", false
	}
	rest := strings.Join(strings.Fields(restRaw), " ")
	if utf8.RuneCountInString(rest) < 3 || utf8.RuneCountInString(rest) > 95 {
		return 0, "", false
	}
	// Title must begin with an uppercase ASCII letter.
	if rest[0] < 'A' || rest[0] > 'Z' {
		return 0, "", false
	}
	// Reject sentence-ending punctuation so numbered lists, footnotes, and metric sentences
	// (e.g. "1. First we normalize the activations.", "1.5 Million parameters.") are never split.
	if strings.HasSuffix(rest, ".") || strings.HasSuffix(rest, ",") || strings.HasSuffix(rest, ";") {
		return 0, "", false
	}
	// Reject numbered citation lines such as "2. Jones, B. Second study (2020)".
	if containsParenthesizedYear(rest) || hasInvertedAuthorInitialPattern(rest) || (strings.ContainsRune(rest, ',') && hasAuthorInitialPattern(rest)) {
		return 0, "", false
	}

	hasTrailingDot := strings.HasSuffix(numTok, ".")
	core := strings.TrimSuffix(numTok, ".")
	parts := strings.Split(core, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return 0, "", false
	}

	isAppendixPrefix := false
	for i, p := range parts {
		if p == "" {
			return 0, "", false
		}
		if i == 0 && len(p) == 1 && p[0] >= 'A' && p[0] <= 'H' {
			isAppendixPrefix = true
			continue
		}
		if len(p) > 2 {
			return 0, "", false
		}
		if i >= 1 && p[0] == '0' {
			// Reject decimal metrics such as "1.05 ..." or "1.0 ...".
			return 0, "", false
		}
		val := 0
		for j := 0; j < len(p); j++ {
			if p[j] < '0' || p[j] > '9' {
				return 0, "", false
			}
			val = val*10 + int(p[j]-'0')
		}
		if val > 30 {
			return 0, "", false
		}
	}

	if !allowNumeric && !isAppendixPrefix {
		return 0, "", false
	}

	// Reject decimal-leading metrics like "0.12 Average latency" or "0.95 Precision".
	if !isAppendixPrefix && len(parts) >= 2 && parts[0] == "0" {
		return 0, "", false
	}

	if isAppendixPrefix {
		// Prevent author initials ("A. Einstein", "C. Itzykson") from matching:
		// allow single-letter prefix only for "A. Appendix..." or sub-numbered "A.1 ...".
		if len(parts) == 1 {
			if !strings.HasPrefix(strings.ToLower(rest), "appendix") {
				return 0, "", false
			}
		}
	}

	words := strings.Fields(rest)
	if len(words) > 12 {
		return 0, "", false
	}
	// Reject decimal/numeric quantities (e.g. "1.5 Million parameters", "2.4 GB RAM").
	switch strings.ToLower(strings.TrimRight(words[0], ".,:;")) {
	case "million", "billion", "trillion", "thousand", "percent",
		"ms", "kb", "mb", "gb", "tb", "hz", "khz", "mhz", "ghz",
		"sec", "seconds", "minutes", "hours", "times":
		return 0, "", false
	}

	// Guard against footnotes or short prose list items without a dot.
	if len(parts) == 1 && !isAppendixPrefix {
		if !hasTrailingDot && len(words) > 8 {
			return 0, "", false
		}
		lowRest := strings.ToLower(rest)
		for _, fnPref := range []string{"we ", "this ", "see ", "i thank ", "in our ", "by convention", "here ", "for "} {
			if strings.HasPrefix(lowRest, fnPref) && len(words) > 6 {
				return 0, "", false
			}
		}
	}

	level := len(parts)
	if level > 3 {
		level = 3
	}
	return level, numTok + " " + rest, true
}

type pdfHeadingLineState struct {
	byteOff       int
	inFence       bool
	fenceChar     byte
	fenceLen      int
	inHTMLTable   bool
	inDollarMath  bool
	inBracketMath bool
	stack         []mdHeading
}

type pdfHeadingIndex struct {
	states             []pdfHeadingLineState
	lastTableCloseByte int
}

func isReferencesStack(stack []mdHeading) bool {
	for _, h := range stack {
		if IsReferencesHeading(h.text) {
			return true
		}
	}
	return false
}

func buildPDFHeadingIndex(fullText string) *pdfHeadingIndex {
	var states []pdfHeadingLineState
	var stack []mdHeading
	inFence := false
	var fenceChar byte
	fenceLen := 0
	inHTMLTable := false
	inDollarMath := false
	inBracketMath := false
	lastTableCloseByte := lastIndexFoldASCII(fullText, "</table>")

	states = append(states, pdfHeadingLineState{byteOff: 0})

	for i := 0; i < len(fullText); {
		nl := strings.IndexByte(fullText[i:], '\n')
		var line string
		var nextOff int
		if nl < 0 {
			line = fullText[i:]
			nextOff = len(fullText)
		} else {
			line = fullText[i : i+nl]
			nextOff = i + nl + 1
		}
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		changed := false
		if inFence {
			if isFenceCloseLine(line, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				changed = true
			}
		} else if inHTMLTable {
			if containsHTMLTableClose(line) {
				inHTMLTable = false
				changed = true
			}
		} else if inDollarMath {
			if strings.Contains(trimmed, "$$") {
				inDollarMath = false
				changed = true
			}
		} else if inBracketMath {
			if strings.Contains(trimmed, `\]`) {
				inBracketMath = false
				changed = true
			}
		} else if ch, n, ok := isFenceOpenLine(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			changed = true
		} else if containsHTMLTableOpen(line) {
			if !containsHTMLTableClose(line) && lastTableCloseByte >= nextOff {
				inHTMLTable = true
				changed = true
			}
		} else if strings.HasPrefix(trimmed, "$$") {
			if !strings.Contains(trimmed[2:], "$$") {
				inDollarMath = true
				changed = true
			}
		} else if strings.HasPrefix(trimmed, `\[`) {
			if !strings.Contains(trimmed[2:], `\]`) {
				inBracketMath = true
				changed = true
			}
		} else if lvl, title, ok := parsePDFHeadingLineInContext(line, isReferencesStack(stack)); ok {
			pushMDHeading(&stack, lvl, title)
			changed = true
		}
		if changed {
			cp := make([]mdHeading, len(stack))
			copy(cp, stack)
			states = append(states, pdfHeadingLineState{
				byteOff:       nextOff,
				inFence:       inFence,
				fenceChar:     fenceChar,
				fenceLen:      fenceLen,
				inHTMLTable:   inHTMLTable,
				inDollarMath:  inDollarMath,
				inBracketMath: inBracketMath,
				stack:         cp,
			})
		}
		i = nextOff
	}
	return &pdfHeadingIndex{
		states:             states,
		lastTableCloseByte: lastTableCloseByte,
	}
}

func (idx *pdfHeadingIndex) headingAtPDF(startByte int, chunkText string) string {
	lo, hi := 0, len(idx.states)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if idx.states[mid].byteOff <= startByte {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	st := idx.states[lo]
	stack := make([]mdHeading, len(st.stack))
	copy(stack, st.stack)
	inFence := st.inFence
	fenceChar := st.fenceChar
	fenceLen := st.fenceLen
	inHTMLTable := st.inHTMLTable
	inDollarMath := st.inDollarMath
	inBracketMath := st.inBracketMath

	lines := strings.SplitN(chunkText, "\n", 5)
	limit := min(4, len(lines))
	foundHeading := false
	lastLevel := 0
	chunkOff := 0
	for i := 0; i < limit; i++ {
		line := lines[i]
		nextChunkOff := chunkOff + len(line)
		if nextChunkOff < len(chunkText) && chunkText[nextChunkOff] == '\n' {
			nextChunkOff++
		}
		chunkOff = nextChunkOff
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if inFence {
			if isFenceCloseLine(line, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		if inHTMLTable {
			if containsHTMLTableClose(line) {
				inHTMLTable = false
			}
			continue
		}
		if inDollarMath {
			if strings.Contains(trimmed, "$$") {
				inDollarMath = false
			}
			continue
		}
		if inBracketMath {
			if strings.Contains(trimmed, `\]`) {
				inBracketMath = false
			}
			continue
		}
		if ch, n, ok := isFenceOpenLine(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			continue
		}
		if containsHTMLTableOpen(line) {
			if !containsHTMLTableClose(line) && idx.lastTableCloseByte >= startByte+nextChunkOff {
				inHTMLTable = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "$$") {
			if !strings.Contains(trimmed[2:], "$$") {
				inDollarMath = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, `\[`) {
			if !strings.Contains(trimmed[2:], `\]`) {
				inBracketMath = true
			}
			continue
		}
		if lvl, title, ok := parsePDFHeadingLineInContext(line, isReferencesStack(stack)); ok {
			if foundHeading && lvl <= lastLevel {
				break
			}
			pushMDHeading(&stack, lvl, title)
			foundHeading = true
			lastLevel = lvl
			continue
		}
		if foundHeading && trimmed != "" {
			break
		}
	}
	return formatHeadingBreadcrumb(stack)
}

func chunkStartsWithExplicitNonRefHeading(chunkText string) bool {
	lines := strings.SplitN(chunkText, "\n", 5)
	limit := min(4, len(lines))
	for i := 0; i < limit; i++ {
		trimmed := strings.TrimSpace(strings.TrimSuffix(lines[i], "\r"))
		if trimmed == "" {
			continue
		}
		if _, title, ok := parsePDFHeadingLine(lines[i]); ok {
			return !IsReferencesHeading(title)
		}
		return false
	}
	return false
}

func chunkIsPostRefFigureAppendix(chunkText string) bool {
	if looksLikeBibliographyChunk(chunkText) {
		return false
	}
	trimmed := strings.TrimSpace(chunkText)
	return strings.HasPrefix(trimmed, "Figure ") || strings.HasPrefix(trimmed, "Fig. ")
}

// looksLikeBibliographyChunk detects dense numbered bibliography chunks even in
// journals (e.g. Physical Review Letters) that omit an explicit "References" heading,
// requiring both >=3 bracketed [N] entry starts AND >=2 entries with bibliographic
// evidence (year, author initials + comma, or venue/identifier token) so ordinary
// numbered lists are never misclassified as references.
func looksLikeBibliographyChunk(chunkText string) bool {
	lines := strings.Split(chunkText, "\n")
	var entries []string
	var cur strings.Builder
	inEntry := false

	flushCur := func() {
		if inEntry && cur.Len() > 0 {
			entries = append(entries, cur.String())
			cur.Reset()
		}
		inEntry = false
	}

	for _, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.TrimSpace(line) == "" {
			flushCur()
			continue
		}
		starts := findBracketCitationStartOffsets(line)
		if len(starts) == 0 {
			if inEntry {
				cur.WriteByte(' ')
				cur.WriteString(strings.TrimSpace(line))
			}
			continue
		}
		if len(starts) == 1 && starts[0] == 0 {
			flushCur()
			cur.WriteString(strings.TrimSpace(line))
			inEntry = true
			continue
		}
		// Multiple [N] entries on one line (2-column PRL layout) or right-column start.
		if starts[0] > 0 && inEntry {
			cur.WriteByte(' ')
			cur.WriteString(strings.TrimSpace(line[:starts[0]]))
		}
		flushCur()
		for idx, off := range starts {
			end := len(line)
			if idx+1 < len(starts) {
				end = starts[idx+1]
			}
			seg := strings.TrimSpace(line[off:end])
			if idx == len(starts)-1 {
				cur.WriteString(seg)
				inEntry = true
			} else if seg != "" {
				entries = append(entries, seg)
			}
		}
	}
	flushCur()

	if len(entries) < 3 {
		return false
	}
	bibSignals := 0
	for _, entry := range entries {
		if entryHasBibliographicSignal(entry) {
			bibSignals++
			if bibSignals >= 2 {
				return true
			}
		}
	}
	return false
}

func findBracketCitationStartOffsets(line string) []int {
	var offsets []int
	n := len(line)
	for i := 0; i < n; i++ {
		if line[i] != '[' {
			continue
		}
		// Must occur either at line start (ignoring spaces) or after >=3 spaces (2-column layout).
		if i > 0 {
			spaces := 0
			for j := i - 1; j >= 0 && line[j] == ' '; j-- {
				spaces++
			}
			if spaces != i && spaces < 3 {
				continue
			}
		}
		j := i + 1
		digits := 0
		for j < n && line[j] >= '0' && line[j] <= '9' && digits < 4 {
			j++
			digits++
		}
		if digits == 0 || digits > 3 || j >= n || line[j] != ']' {
			continue
		}
		k := j + 1
		if k >= n || (line[k] != ' ' && line[k] != '\t') {
			continue
		}
		for k < n && (line[k] == ' ' || line[k] == '\t') {
			k++
		}
		if k < n && (line[k] >= 'A' && line[k] <= 'Z') {
			offsets = append(offsets, i)
		}
	}
	return offsets
}

func entryHasBibliographicSignal(entry string) bool {
	low := strings.ToLower(entry)
	for _, tok := range []string{
		"et al.", "et al,", "arxiv", "doi:", "http://", "https://",
		"phys. rev.", "phys rev", "nucl. phys.", "proc.", "proceedings",
		"pp.", "pages ", "vol.", "lett.", "journal", "report", "preprint",
		"corr", "j. math.", "astrophys", "classical quantum", "mod. phys.", "ann. phys.",
		"hep-th/", "hep-ph/", "gr-qc/", "quant-ph/", "astro-ph/",
	} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	if hasInvertedAuthorInitialPattern(entry) {
		return true
	}
	if strings.ContainsRune(entry, ',') && hasAuthorInitialPattern(entry) {
		return true
	}
	if containsParenthesizedYear(entry) {
		return true
	}
	if containsFourDigitPublicationYear(entry) && strings.Count(entry, ",") >= 2 {
		return true
	}
	return false
}

func containsParenthesizedYear(s string) bool {
	// Matches parenthesized 4-digit publication years like "(1998)", "(2020)", "(2024a)".
	n := len(s)
	for i := 0; i+6 <= n; i++ {
		if s[i] != '(' {
			continue
		}
		if !((s[i+1] == '1' && s[i+2] == '9') || (s[i+1] == '2' && s[i+2] == '0')) {
			continue
		}
		if s[i+3] < '0' || s[i+3] > '9' || s[i+4] < '0' || s[i+4] > '9' {
			continue
		}
		k := i + 5
		if k < n && s[k] >= 'a' && s[k] <= 'z' {
			k++
		}
		if k < n && s[k] == ')' {
			return true
		}
	}
	return false
}

func hasInvertedAuthorInitialPattern(s string) bool {
	// Matches inverted author-initial citations like "Jones, B." or "Smith, J. R.".
	n := len(s)
	for i := 0; i+3 < n; i++ {
		if s[i] != ',' {
			continue
		}
		k := i + 1
		if k >= n || (s[k] != ' ' && s[k] != '\t') {
			continue
		}
		for k < n && (s[k] == ' ' || s[k] == '\t') {
			k++
		}
		if k+1 < n && s[k] >= 'A' && s[k] <= 'Z' && s[k+1] == '.' {
			next := k + 2
			if next == n || s[next] == ' ' || s[next] == '\t' || s[next] == ',' || s[next] == '-' || s[next] == ')' || s[next] == ';' {
				return true
			}
		}
	}
	return false
}

func containsFourDigitPublicationYear(s string) bool {
	n := len(s)
	for i := 0; i+4 <= n; i++ {
		if !((s[i] == '1' && s[i+1] == '9') || (s[i] == '2' && s[i+1] == '0')) {
			continue
		}
		if s[i+2] < '0' || s[i+2] > '9' || s[i+3] < '0' || s[i+3] > '9' {
			continue
		}
		if i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
			continue
		}
		if i+4 < n && s[i+4] >= '0' && s[i+4] <= '9' {
			continue
		}
		return true
	}
	return false
}

func hasAuthorInitialPattern(s string) bool {
	// Matches patterns like "R. W. P. Drever", "J. Hough", "E. Witten".
	n := len(s)
	for i := 0; i+3 < n; i++ {
		if s[i] >= 'A' && s[i] <= 'Z' && s[i+1] == '.' && (s[i+2] == ' ' || s[i+2] == '\t') {
			if i > 0 && ((s[i-1] >= 'A' && s[i-1] <= 'Z') || (s[i-1] >= 'a' && s[i-1] <= 'z')) {
				continue
			}
			k := i + 2
			for k < n && (s[k] == ' ' || s[k] == '\t') {
				k++
			}
			if k < n && s[k] >= 'A' && s[k] <= 'Z' {
				return true
			}
		}
	}
	return false
}
