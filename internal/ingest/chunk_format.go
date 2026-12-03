package ingest

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
)

const maxHeadingBreadcrumbRunes = 240

func chunkSeparatorsForLang(lang string) []string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "markdown":
		return chunking.MarkdownSeparators()
	case "tex", "latex":
		return chunking.LaTeXSeparators()
	case "go", "python", "lean", "coq", "rust", "typescript", "ts", "javascript", "js",
		"c", "cpp", "java", "kotlin", "ruby", "php", "shell", "sql", "graphql",
		"protobuf", "nix", "zig", "haskell", "ocaml", "julia", "r", "swift",
		"scala", "elixir", "lua", "css", "html", "xml", "solidity", "dockerfile",
		"makefile", "cmake":
		return chunking.CodeSeparators()
	default:
		return chunking.MarkdownSeparators()
	}
}

func chunkConfigForLang(cfg config.Config, lang string) chunking.Config {
	size := cfg.ChunkSizeRunes
	if size <= 0 {
		size = 3000
	}
	overlap := cfg.ChunkOverlapRunes
	if overlap < 0 || overlap >= size {
		overlap = size / 10
	}
	return chunking.Config{
		Strategy:              chunking.StrategyRecursive,
		SizeUnit:              chunking.SizeUnitRunes,
		Size:                  size,
		Overlap:               overlap,
		Separators:            chunkSeparatorsForLang(lang),
		SeparatorPlacement:    chunking.SeparatorPlacementStart,
		SnapOverlapToBoundary: true,
	}
}

type protectedBlockKind uint8

const (
	protectedBlockGeneric protectedBlockKind = iota
	protectedBlockHTMLTable
	protectedBlockMDTable
)

type runeSpan struct {
	start int
	end   int
	kind  protectedBlockKind
}

// parseFenceLine detects CommonMark fenced code block delimiters (``` or ~~~)
// with up to 3 leading spaces.
func parseFenceLine(line string) (fenceChar byte, fenceLen int, info string, ok bool) {
	s := strings.TrimSuffix(line, "\r")
	leadSpaces := 0
	for leadSpaces < len(s) && s[leadSpaces] == ' ' {
		leadSpaces++
	}
	if leadSpaces > 3 || leadSpaces >= len(s) {
		return 0, 0, "", false
	}
	ch := s[leadSpaces]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for leadSpaces+n < len(s) && s[leadSpaces+n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	rest := s[leadSpaces+n:]
	return ch, n, rest, true
}

func isFenceCloseLine(line string, openChar byte, openLen int) bool {
	ch, n, rest, ok := parseFenceLine(line)
	if !ok || ch != openChar || n < openLen {
		return false
	}
	return strings.Trim(rest, " \t") == ""
}

func isFenceOpenLine(line string) (byte, int, bool) {
	ch, n, rest, ok := parseFenceLine(line)
	if !ok {
		return 0, 0, false
	}
	// Per CommonMark, backtick fence info strings cannot contain backticks.
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, false
	}
	return ch, n, true
}

// isMarkdownTableSeparator reports whether line is a valid GFM pipe-table
// delimiter row (e.g. "| --- | :---: | ---: |" or "--- | ---").
func isMarkdownTableSeparator(line string) bool {
	s := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	if s == "" || !strings.ContainsRune(s, '-') || !strings.ContainsRune(s, '|') {
		return false
	}
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	cells := strings.Split(s, "|")
	if len(cells) == 0 {
		return false
	}
	validCells := 0
	for _, cell := range cells {
		c := strings.TrimSpace(cell)
		if c == "" {
			return false
		}
		dashes := 0
		for i := 0; i < len(c); i++ {
			switch c[i] {
			case '-':
				dashes++
			case ':':
				if i != 0 && i != len(c)-1 {
					return false
				}
			default:
				return false
			}
		}
		if dashes == 0 {
			return false
		}
		validCells++
	}
	return validCells > 0
}

func isMarkdownTableRow(line string) bool {
	s := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	return s != "" && strings.ContainsRune(s, '|')
}

// indexFoldASCII searches s for an ASCII needle using ASCII-only case folding
// on raw bytes, guaranteeing exact 1:1 byte offsets into s regardless of
// Unicode characters whose strings.ToLower mapping changes byte length
// (such as U+0130 'İ' or U+212A 'K').
func indexFoldASCII(s, needle string) int {
	n := len(needle)
	if n == 0 {
		return 0
	}
	if n > len(s) {
		return -1
	}
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		matched := true
		for j := 0; j < n; j++ {
			a := s[i+j]
			b := needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

// lastIndexFoldASCII searches s from the right for an ASCII needle using
// ASCII-only case folding on raw bytes, guaranteeing exact 1:1 byte offsets.
func lastIndexFoldASCII(s, needle string) int {
	n := len(needle)
	if n == 0 {
		return len(s)
	}
	if n > len(s) {
		return -1
	}
	for i := len(s) - n; i >= 0; i-- {
		matched := true
		for j := 0; j < n; j++ {
			a := s[i+j]
			b := needle[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

// indexHTMLTagOpen finds the first ASCII case-insensitive occurrence of an
// HTML opening tag prefix (such as "<table", "<tr", "<thead", "<caption",
// "<tfoot", "<th", "<td") followed by a valid tag delimiter ('>', whitespace, or '/').
func indexHTMLTagOpen(s, tagPrefix string) int {
	pos := 0
	for pos < len(s) {
		rel := indexFoldASCII(s[pos:], tagPrefix)
		if rel < 0 {
			return -1
		}
		abs := pos + rel
		after := abs + len(tagPrefix)
		if after >= len(s) {
			return abs
		}
		c := s[after]
		if c == '>' || c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '/' {
			return abs
		}
		pos = after
	}
	return -1
}

func containsHTMLTableOpen(line string) bool {
	return indexHTMLTagOpen(line, "<table") >= 0
}

func containsHTMLTableClose(line string) bool {
	return indexFoldASCII(line, "</table>") >= 0
}

// findProtectedBlocks locates protected blocks as half-open rune spans [start, end):
//   - markdown: fenced code blocks (``` / ~~~) and display-math ($$...$$)
//   - latex/tex: display-math ($$...$$ and \[...\])
//   - pdf: fenced code blocks, display-math ($$...$$ and \[...\]), HTML <table>...</table>,
//     and Markdown pipe tables
func findProtectedBlocks(text, lang string) []runeSpan {
	l := strings.ToLower(strings.TrimSpace(lang))
	isMarkdown := l == "markdown"
	isPDF := l == "pdf"
	isMarkdownLike := isMarkdown || isPDF
	isLaTeX := l == "latex" || l == "tex"
	if !isMarkdownLike && !isLaTeX {
		return nil
	}

	type lineInfo struct {
		raw       string
		noNL      string
		runeStart int
		runeEnd   int
	}
	var lines []lineInfo
	runeOff := 0
	for i := 0; i < len(text); {
		nl := strings.IndexByte(text[i:], '\n')
		var lineWithNL, line string
		if nl < 0 {
			lineWithNL = text[i:]
			line = lineWithNL
			i = len(text)
		} else {
			lineWithNL = text[i : i+nl+1]
			line = text[i : i+nl]
			i += nl + 1
		}
		lineRunes := utf8.RuneCountInString(lineWithNL)
		lines = append(lines, lineInfo{
			raw:       lineWithNL,
			noNL:      line,
			runeStart: runeOff,
			runeEnd:   runeOff + lineRunes,
		})
		runeOff += lineRunes
	}

	var blocks []runeSpan
	inFence := false
	var fenceChar byte
	fenceLen := 0
	fenceStart := 0

	inDollarMath := false
	inBracketMath := false
	mathStart := 0

	inHTMLTable := false
	htmlTableStart := 0

	lastHTMLTableCloseLine := -1
	if isPDF {
		for j := len(lines) - 1; j >= 0; j-- {
			if containsHTMLTableClose(lines[j].noNL) {
				lastHTMLTableCloseLine = j
				break
			}
		}
	}

	for li := 0; li < len(lines); li++ {
		cur := lines[li]
		line := cur.noNL
		lineStart := cur.runeStart
		lineEnd := cur.runeEnd

		if isMarkdownLike {
			if inFence {
				if isFenceCloseLine(line, fenceChar, fenceLen) {
					blocks = append(blocks, runeSpan{start: fenceStart, end: lineEnd, kind: protectedBlockGeneric})
					inFence = false
				}
				continue
			}
			if isPDF && inHTMLTable {
				if containsHTMLTableClose(line) {
					blocks = append(blocks, runeSpan{start: htmlTableStart, end: lineEnd, kind: protectedBlockHTMLTable})
					inHTMLTable = false
				}
				continue
			}
			if !inDollarMath && !inBracketMath {
				if ch, n, ok := isFenceOpenLine(line); ok {
					inFence = true
					fenceChar = ch
					fenceLen = n
					fenceStart = lineStart
					continue
				}
			}
		}

		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if inDollarMath {
			if strings.Contains(trimmed, "$$") {
				blocks = append(blocks, runeSpan{start: mathStart, end: lineEnd, kind: protectedBlockGeneric})
				inDollarMath = false
			}
			continue
		}
		if (isPDF || isLaTeX) && inBracketMath {
			if strings.Contains(trimmed, `\]`) {
				blocks = append(blocks, runeSpan{start: mathStart, end: lineEnd, kind: protectedBlockGeneric})
				inBracketMath = false
			}
			continue
		}

		if strings.HasPrefix(trimmed, "$$") {
			rest := trimmed[2:]
			if strings.Contains(rest, "$$") {
				blocks = append(blocks, runeSpan{start: lineStart, end: lineEnd, kind: protectedBlockGeneric})
			} else {
				inDollarMath = true
				mathStart = lineStart
			}
			continue
		}
		if (isPDF || isLaTeX) && strings.HasPrefix(trimmed, `\[`) {
			rest := trimmed[2:]
			if strings.Contains(rest, `\]`) {
				blocks = append(blocks, runeSpan{start: lineStart, end: lineEnd, kind: protectedBlockGeneric})
			} else {
				inBracketMath = true
				mathStart = lineStart
			}
			continue
		}

		if isPDF {
			if containsHTMLTableOpen(line) {
				if containsHTMLTableClose(line) {
					blocks = append(blocks, runeSpan{start: lineStart, end: lineEnd, kind: protectedBlockHTMLTable})
				} else if lastHTMLTableCloseLine > li {
					inHTMLTable = true
					htmlTableStart = lineStart
				}
				continue
			}
			if li+1 < len(lines) && isMarkdownTableRow(line) && isMarkdownTableSeparator(lines[li+1].noNL) {
				endIdx := li + 1
				for endIdx+1 < len(lines) && isMarkdownTableRow(lines[endIdx+1].noNL) {
					endIdx++
				}
				blocks = append(blocks, runeSpan{
					start: lineStart,
					end:   lines[endIdx].runeEnd,
					kind:  protectedBlockMDTable,
				})
				li = endIdx
				continue
			}
		}
	}
	return blocks
}

// FormattedChunk pairs a verbatim source-aligned chunk with optional
// continuation table header context used strictly for embedding inputs.
type FormattedChunk struct {
	Chunk       chunking.Chunk
	TableHeader string
	IsHTMLTable bool
}

func splitOversizedTableChunk(parentID, tableText string, kind protectedBlockKind, tableStartRune, maxSize int) []FormattedChunk {
	switch kind {
	case protectedBlockMDTable:
		return splitOversizedMarkdownTable(parentID, tableText, tableStartRune, maxSize)
	case protectedBlockHTMLTable:
		return splitOversizedHTMLTable(parentID, tableText, tableStartRune, maxSize)
	default:
		return nil
	}
}

func splitOversizedMarkdownTable(parentID, tableText string, tableStartRune, maxSize int) []FormattedChunk {
	type tblLine struct {
		text      string
		runeStart int
		runeEnd   int
	}
	var lines []tblLine
	rOff := tableStartRune
	for i := 0; i < len(tableText); {
		nl := strings.IndexByte(tableText[i:], '\n')
		var seg string
		if nl < 0 {
			seg = tableText[i:]
			i = len(tableText)
		} else {
			seg = tableText[i : i+nl+1]
			i += nl + 1
		}
		rc := utf8.RuneCountInString(seg)
		lines = append(lines, tblLine{text: seg, runeStart: rOff, runeEnd: rOff + rc})
		rOff += rc
	}
	if len(lines) < 3 {
		return []FormattedChunk{{
			Chunk: chunking.Chunk{
				ParentID:    parentID,
				Kind:        chunking.KindChunk,
				Text:        tableText,
				StartOffset: tableStartRune,
				EndOffset:   rOff,
			},
		}}
	}
	header := lines[0].text + lines[1].text
	headerRunes := utf8.RuneCountInString(header)
	dataLines := lines[2:]

	var out []FormattedChunk
	for i := 0; i < len(dataLines); {
		isFirst := len(out) == 0
		var sb strings.Builder
		curRunes := 0
		chunkStart := dataLines[i].runeStart
		if isFirst {
			sb.WriteString(header)
			curRunes = headerRunes
			chunkStart = tableStartRune
		}
		chunkEnd := dataLines[i].runeEnd
		rowsInChunk := 0
		for i < len(dataLines) {
			rowRunes := utf8.RuneCountInString(dataLines[i].text)
			if rowsInChunk > 0 && curRunes+rowRunes > maxSize {
				break
			}
			sb.WriteString(dataLines[i].text)
			curRunes += rowRunes
			chunkEnd = dataLines[i].runeEnd
			rowsInChunk++
			i++
		}
		tblHdr := ""
		if !isFirst {
			tblHdr = header
		}
		out = append(out, FormattedChunk{
			Chunk: chunking.Chunk{
				ParentID:    parentID,
				Kind:        chunking.KindChunk,
				Text:        sb.String(),
				StartOffset: chunkStart,
				EndOffset:   chunkEnd,
			},
			TableHeader: tblHdr,
		})
	}
	return out
}

func splitOversizedHTMLTable(parentID, tableText string, tableStartRune, maxSize int) []FormattedChunk {
	totalRunes := utf8.RuneCountInString(tableText)
	openIdx := indexHTMLTagOpen(tableText, "<table")
	closeIdx := lastIndexFoldASCII(tableText, "</table>")
	if openIdx < 0 || closeIdx < 0 || closeIdx <= openIdx {
		return []FormattedChunk{{
			Chunk: chunking.Chunk{
				ParentID:    parentID,
				Kind:        chunking.KindChunk,
				Text:        tableText,
				StartOffset: tableStartRune,
				EndOffset:   tableStartRune + totalRunes,
			},
			IsHTMLTable: true,
		}}
	}
	openTagRel := strings.IndexByte(tableText[openIdx:closeIdx], '>')
	if openTagRel < 0 {
		return []FormattedChunk{{
			Chunk: chunking.Chunk{
				ParentID:    parentID,
				Kind:        chunking.KindChunk,
				Text:        tableText,
				StartOffset: tableStartRune,
				EndOffset:   tableStartRune + totalRunes,
			},
			IsHTMLTable: true,
		}}
	}
	openTagEnd := openIdx + openTagRel + 1
	if openTagEnd >= closeIdx {
		return []FormattedChunk{{
			Chunk: chunking.Chunk{
				ParentID:    parentID,
				Kind:        chunking.KindChunk,
				Text:        tableText,
				StartOffset: tableStartRune,
				EndOffset:   tableStartRune + totalRunes,
			},
			IsHTMLTable: true,
		}}
	}

	type byteSpan struct {
		start int
		end   int
	}
	findTagSection := func(openPrefix, closeTagName string, from, to int) (byteSpan, bool) {
		rel := indexHTMLTagOpen(tableText[from:to], openPrefix)
		if rel < 0 {
			return byteSpan{}, false
		}
		absStart := from + rel
		relEnd := indexFoldASCII(tableText[absStart:to], closeTagName)
		if relEnd < 0 {
			return byteSpan{}, false
		}
		return byteSpan{start: absStart, end: absStart + relEnd + len(closeTagName)}, true
	}

	// Capture optional <caption>...</caption> and <tfoot>...</tfoot> sections.
	captionHTML := ""
	captionSpan, hasCaption := findTagSection("<caption", "</caption>", openTagEnd, closeIdx)
	if hasCaption {
		captionHTML = tableText[captionSpan.start:captionSpan.end]
	}

	footerSpan, hasFooter := findTagSection("<tfoot", "</tfoot>", openTagEnd, closeIdx)

	// Locate <thead>...</thead> or fall back to the first body <tr>...</tr> as header.
	headerHTML := ""
	var headerSpan byteSpan
	hasHeaderSpan := false
	if theadSpan, ok := findTagSection("<thead", "</thead>", openTagEnd, closeIdx); ok {
		headerHTML = tableText[theadSpan.start:theadSpan.end]
		headerSpan = theadSpan
		hasHeaderSpan = true
	}

	overlapsSpan := func(a, b byteSpan) bool {
		return a.start < b.end && b.start < a.end
	}

	// Collect all body <tr>...</tr> spans inside [openTagEnd, closeIdx), excluding
	// caption, thead, and tfoot sections.
	var rows []byteSpan
	pos := openTagEnd
	for pos < closeIdx {
		relStart := indexHTMLTagOpen(tableText[pos:closeIdx], "<tr")
		if relStart < 0 {
			break
		}
		absStart := pos + relStart
		relEnd := indexFoldASCII(tableText[absStart:closeIdx], "</tr>")
		if relEnd < 0 {
			break
		}
		absEnd := absStart + relEnd + len("</tr>")
		rowSpan := byteSpan{start: absStart, end: absEnd}
		pos = absEnd
		if hasCaption && overlapsSpan(rowSpan, captionSpan) {
			continue
		}
		if hasHeaderSpan && overlapsSpan(rowSpan, headerSpan) {
			continue
		}
		if hasFooter && overlapsSpan(rowSpan, footerSpan) {
			continue
		}
		if !hasHeaderSpan {
			headerHTML = tableText[rowSpan.start:rowSpan.end]
			headerSpan = rowSpan
			hasHeaderSpan = true
			continue
		}
		rows = append(rows, rowSpan)
	}
	if len(rows) < 2 {
		return []FormattedChunk{{
			Chunk: chunking.Chunk{
				ParentID:    parentID,
				Kind:        chunking.KindChunk,
				Text:        tableText,
				StartOffset: tableStartRune,
				EndOffset:   tableStartRune + totalRunes,
			},
			IsHTMLTable: true,
		}}
	}

	var hdrParts []string
	if captionHTML != "" {
		hdrParts = append(hdrParts, captionHTML)
	}
	if headerHTML != "" {
		hdrParts = append(hdrParts, headerHTML)
	}
	contTableHeader := strings.Join(hdrParts, "\n")

	// Snap each row's split boundary to the start of its source line when only
	// horizontal whitespace precedes <tr> on that line, so contiguous slices
	// partition tableText cleanly on exact line boundaries with zero gaps.
	rowSplitBoundary := func(rowStart int) int {
		b := rowStart
		for b > 0 && (tableText[b-1] == ' ' || tableText[b-1] == '\t') {
			b--
		}
		if b == 0 || tableText[b-1] == '\n' {
			return b
		}
		return rowStart
	}

	boundaries := make([]int, len(rows)+1)
	boundaries[0] = 0
	for k := 1; k < len(rows); k++ {
		b := rowSplitBoundary(rows[k].start)
		if b < boundaries[k-1] {
			b = boundaries[k-1]
		}
		boundaries[k] = b
	}
	boundaries[len(rows)] = len(tableText)

	boundaryRunes := make([]int, len(rows)+1)
	boundaryRunes[0] = tableStartRune
	for k := 1; k <= len(rows); k++ {
		boundaryRunes[k] = boundaryRunes[k-1] + utf8.RuneCountInString(tableText[boundaries[k-1]:boundaries[k]])
	}

	var out []FormattedChunk
	for i := 0; i < len(rows); {
		isFirst := len(out) == 0
		sliceStartByte := boundaries[i]
		sliceStartRune := boundaryRunes[i]

		lastIdx := i
		for j := i; j < len(rows); j++ {
			candRunes := boundaryRunes[j+1] - sliceStartRune
			if j > i && candRunes > maxSize {
				break
			}
			lastIdx = j
		}

		sliceEndByte := boundaries[lastIdx+1]
		sliceEndRune := boundaryRunes[lastIdx+1]

		tblHdr := ""
		if !isFirst {
			tblHdr = contTableHeader
		}
		out = append(out, FormattedChunk{
			Chunk: chunking.Chunk{
				ParentID:    parentID,
				Kind:        chunking.KindChunk,
				Text:        tableText[sliceStartByte:sliceEndByte],
				StartOffset: sliceStartRune,
				EndOffset:   sliceEndRune,
			},
			TableHeader: tblHdr,
			IsHTMLTable: true,
		})
		i = lastIdx + 1
	}
	return out
}

func enclosingProtectedBlock(blocks []runeSpan, pos int) (runeSpan, bool) {
	// blocks are sorted and non-overlapping.
	lo, hi := 0, len(blocks)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if blocks[mid].end <= pos {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(blocks) && blocks[lo].start < pos && pos < blocks[lo].end {
		return blocks[lo], true
	}
	return runeSpan{}, false
}

func wrapFormattedChunks(chunks []chunking.Chunk) []FormattedChunk {
	if len(chunks) == 0 {
		return nil
	}
	out := make([]FormattedChunk, len(chunks))
	for i := range chunks {
		out[i].Chunk = chunks[i]
	}
	return out
}

// splitFormattedChunks splits text using gomap's format-aware SplitChunks and
// applies a deterministic boundary guard for Markdown fenced code blocks and
// Markdown/LaTeX display-math blocks ($$...$$) when a split would land inside
// a block that fits within chunkCfg.Size.
func splitFormattedChunks(parentID, text, lang string, chunkCfg chunking.Config) ([]chunking.Chunk, error) {
	detailed, err := splitFormattedChunksDetailed(parentID, text, lang, chunkCfg)
	if err != nil || len(detailed) == 0 {
		return nil, err
	}
	out := make([]chunking.Chunk, len(detailed))
	for i := range detailed {
		out[i] = detailed[i].Chunk
	}
	return out, nil
}

// splitFormattedChunksDetailed splits text into verbatim source-aligned chunks
// while preserving optional continuation TableHeader context for split
// oversized PDF tables (used strictly in embedding inputs).
func splitFormattedChunksDetailed(parentID, text, lang string, chunkCfg chunking.Config) ([]FormattedChunk, error) {
	if err := chunking.ValidateParentID(parentID); err != nil {
		return nil, err
	}
	if err := chunkCfg.Validate(); err != nil {
		return nil, err
	}
	totalRunes := utf8.RuneCountInString(text)
	if totalRunes == 0 {
		return nil, nil
	}
	if totalRunes <= chunkCfg.Size {
		return []FormattedChunk{{
			Chunk: chunking.Chunk{
				ID:          chunking.ChildDocumentID(parentID, 0),
				ParentID:    parentID,
				Ordinal:     0,
				Kind:        chunking.KindChunk,
				Text:        text,
				StartOffset: 0,
				EndOffset:   totalRunes,
			},
		}}, nil
	}

	blocks := findProtectedBlocks(text, lang)
	var oversizedTables []runeSpan
	for _, blk := range blocks {
		if (blk.kind == protectedBlockHTMLTable || blk.kind == protectedBlockMDTable) && blk.end-blk.start > chunkCfg.Size {
			oversizedTables = append(oversizedTables, blk)
		}
	}
	if len(oversizedTables) > 0 {
		ascii := totalRunes == len(text)
		var cursor runeByteCursor
		if !ascii {
			cursor = runeByteCursor{text: text}
		}
		sliceByRune := func(startOff, endOff int) string {
			if ascii {
				return text[startOff:endOff]
			}
			sb := cursor.byteOffset(startOff)
			cursor.setMark(startOff, sb)
			eb := cursor.byteOffset(endOff)
			return text[sb:eb]
		}
		var combined []FormattedChunk
		pos := 0
		for _, tbl := range oversizedTables {
			if tbl.start > pos {
				segText := sliceByRune(pos, tbl.start)
				if strings.TrimSpace(segText) != "" {
					sub, subErr := splitFormattedChunksDetailed(parentID, segText, lang, chunkCfg)
					if subErr != nil {
						return nil, subErr
					}
					for _, fc := range sub {
						fc.Chunk.StartOffset += pos
						fc.Chunk.EndOffset += pos
						combined = append(combined, fc)
					}
				}
			}
			tblText := sliceByRune(tbl.start, tbl.end)
			tblChunks := splitOversizedTableChunk(parentID, tblText, tbl.kind, tbl.start, chunkCfg.Size)
			combined = append(combined, tblChunks...)
			pos = tbl.end
		}
		if pos < totalRunes {
			segText := sliceByRune(pos, totalRunes)
			if strings.TrimSpace(segText) != "" {
				sub, subErr := splitFormattedChunksDetailed(parentID, segText, lang, chunkCfg)
				if subErr != nil {
					return nil, subErr
				}
				for _, fc := range sub {
					fc.Chunk.StartOffset += pos
					fc.Chunk.EndOffset += pos
					combined = append(combined, fc)
				}
			}
		}
		for i := range combined {
			combined[i].Chunk.Ordinal = i
			combined[i].Chunk.ID = chunking.ChildDocumentID(parentID, i)
		}
		return combined, nil
	}

	chunks, err := chunking.SplitChunks(parentID, text, chunkCfg)
	if err != nil || len(chunks) <= 1 {
		return wrapFormattedChunks(chunks), err
	}
	// Collapse redundant trailing sliver chunks that recursiveSpans can emit when
	// the final window (len <= chunkCfg.Size) still contains a separator after overlap.
	ascii := totalRunes == len(text)
	var cursor runeByteCursor
	if !ascii {
		cursor = runeByteCursor{text: text}
	}
	sliceByRune := func(startOff, endOff int) string {
		if ascii {
			return text[startOff:endOff]
		}
		sb := cursor.byteOffset(startOff)
		cursor.setMark(startOff, sb)
		eb := cursor.byteOffset(endOff)
		return text[sb:eb]
	}
	for len(chunks) >= 2 {
		last := chunks[len(chunks)-1]
		prev := chunks[len(chunks)-2]
		if last.EndOffset-prev.StartOffset > chunkCfg.Size {
			break
		}
		prev.EndOffset = last.EndOffset
		prev.Text = sliceByRune(prev.StartOffset, prev.EndOffset)
		chunks[len(chunks)-2] = prev
		chunks = chunks[:len(chunks)-1]
	}
	if len(chunks) <= 1 {
		return wrapFormattedChunks(chunks), nil
	}
	if len(blocks) == 0 {
		return wrapFormattedChunks(chunks), nil
	}

	needsAdjust := false
	for i := 0; i < len(chunks)-1; i++ {
		if blk, ok := enclosingProtectedBlock(blocks, chunks[i].EndOffset); ok && blk.end-blk.start <= chunkCfg.Size {
			needsAdjust = true
			break
		}
	}
	if !needsAdjust {
		return wrapFormattedChunks(chunks), nil
	}

	if !ascii {
		cursor = runeByteCursor{text: text}
	}
	var spans []runeSpan
	start := 0
	for start < totalRunes {
		if totalRunes-start <= chunkCfg.Size {
			spans = append(spans, runeSpan{start: start, end: totalRunes})
			break
		}
		windowEnd := min(totalRunes, start+chunkCfg.Size*3)
		sub, subErr := chunking.SplitChunks(parentID, sliceByRune(start, windowEnd), chunkCfg)
		if subErr != nil || len(sub) == 0 {
			return wrapFormattedChunks(chunks), nil
		}
		end := start + sub[0].EndOffset
		if end <= start {
			return wrapFormattedChunks(chunks), nil
		}
		if end > totalRunes {
			end = totalRunes
		}

		if blk, ok := enclosingProtectedBlock(blocks, end); ok &&
			blk.end-blk.start <= chunkCfg.Size &&
			blk.start > start+chunkCfg.Overlap {
			// Shift boundary cleanly to the line immediately before the opening fence
			// and begin the next chunk at blk.start so the block remains intact.
			spans = append(spans, runeSpan{start: start, end: blk.start})
			start = blk.start
			continue
		}

		spans = append(spans, runeSpan{start: start, end: end})
		if end >= totalRunes {
			break
		}
		nextStart := end
		if len(sub) >= 2 {
			candidate := start + sub[1].StartOffset
			if candidate > start && candidate <= end {
				nextStart = candidate
			}
		}
		// Avoid starting an overlapped chunk strictly inside a protected block.
		if blk, ok := enclosingProtectedBlock(blocks, nextStart); ok {
			if blk.end <= end && blk.end > start {
				nextStart = blk.end
			} else if blk.start > start && blk.start <= end {
				nextStart = blk.start
			}
		}
		if nextStart <= start {
			nextStart = end
		}
		start = nextStart
	}

	if !ascii {
		cursor = runeByteCursor{text: text}
	}
	out := make([]FormattedChunk, len(spans))
	for i, sp := range spans {
		out[i] = FormattedChunk{
			Chunk: chunking.Chunk{
				ID:          chunking.ChildDocumentID(parentID, i),
				ParentID:    parentID,
				Ordinal:     i,
				Kind:        chunking.KindChunk,
				Text:        sliceByRune(sp.start, sp.end),
				StartOffset: sp.start,
				EndOffset:   sp.end,
			},
		}
	}
	return out, nil
}

type mdHeading struct {
	level int
	text  string
}

func pushMDHeading(stack *[]mdHeading, level int, text string) {
	s := *stack
	for len(s) > 0 && s[len(s)-1].level >= level {
		s = s[:len(s)-1]
	}
	s = append(s, mdHeading{level: level, text: text})
	*stack = s
}

// parseATXHeading parses a valid CommonMark ATX heading (^#{1,6}[ \t]+\S, up to 3 leading spaces).
func parseATXHeading(line string) (int, string, bool) {
	s := strings.TrimSuffix(line, "\r")
	leadSpaces := 0
	for leadSpaces < len(s) && s[leadSpaces] == ' ' {
		leadSpaces++
	}
	if leadSpaces > 3 || leadSpaces >= len(s) || s[leadSpaces] != '#' {
		return 0, "", false
	}
	s = s[leadSpaces:]
	level := 0
	for level < len(s) && s[level] == '#' {
		level++
	}
	if level < 1 || level > 6 || level >= len(s) {
		return 0, "", false
	}
	if s[level] != ' ' && s[level] != '\t' {
		return 0, "", false
	}
	rest := strings.Trim(s[level:], " \t")
	if rest == "" {
		return 0, "", false
	}
	// Strip optional closing ATX hashes preceded by space/tab.
	trimmedHashes := strings.TrimRight(rest, "#")
	if len(trimmedHashes) < len(rest) {
		if trimmedHashes == "" {
			return 0, "", false
		}
		last := trimmedHashes[len(trimmedHashes)-1]
		if last == ' ' || last == '\t' {
			rest = strings.TrimRight(trimmedHashes, " \t")
		}
	}
	if rest == "" {
		return 0, "", false
	}
	return level, rest, true
}

func formatHeadingBreadcrumb(stack []mdHeading) string {
	if len(stack) == 0 {
		return ""
	}
	parts := make([]string, len(stack))
	for i, h := range stack {
		parts[i] = h.text
	}
	for len(parts) > 1 && utf8.RuneCountInString(strings.Join(parts, " > ")) > maxHeadingBreadcrumbRunes {
		parts = parts[1:]
	}
	joined := strings.Join(parts, " > ")
	if utf8.RuneCountInString(joined) > maxHeadingBreadcrumbRunes {
		runes := []rune(joined)
		joined = strings.TrimSpace(string(runes[:maxHeadingBreadcrumbRunes]))
	}
	return joined
}

type mdLineState struct {
	byteOff   int
	inFence   bool
	fenceChar byte
	fenceLen  int
	stack     []mdHeading
}

type markdownHeadingIndex struct {
	states []mdLineState
}

func buildMarkdownHeadingIndex(fullText string) *markdownHeadingIndex {
	var states []mdLineState
	var stack []mdHeading
	inFence := false
	var fenceChar byte
	fenceLen := 0

	// Record initial state at byte 0.
	states = append(states, mdLineState{byteOff: 0})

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
		changed := false
		if inFence {
			if isFenceCloseLine(line, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				changed = true
			}
		} else if ch, n, ok := isFenceOpenLine(line); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			changed = true
		} else if lvl, title, ok := parseATXHeading(line); ok {
			pushMDHeading(&stack, lvl, title)
			changed = true
		}
		if changed {
			cp := make([]mdHeading, len(stack))
			copy(cp, stack)
			states = append(states, mdLineState{
				byteOff:   nextOff,
				inFence:   inFence,
				fenceChar: fenceChar,
				fenceLen:  fenceLen,
				stack:     cp,
			})
		}
		i = nextOff
	}
	return &markdownHeadingIndex{states: states}
}

func (idx *markdownHeadingIndex) headingAt(startByte int, chunkText string) string {
	// Binary search for the latest recorded state with byteOff <= startByte.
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

	// Inspect at most the first 4 individual lines of chunkText (never lines[4] remainder).
	lines := strings.SplitN(chunkText, "\n", 5)
	limit := min(4, len(lines))
	foundHeading := false
	lastLevel := 0
	for i := 0; i < limit; i++ {
		line := lines[i]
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
		if lvl, title, ok := parseATXHeading(line); ok {
			if foundHeading && lvl <= lastLevel {
				break
			}
			pushMDHeading(&stack, lvl, title)
			foundHeading = true
			lastLevel = lvl
			continue
		}
		if foundHeading && strings.TrimSpace(line) != "" {
			break
		}
	}
	return formatHeadingBreadcrumb(stack)
}

func nearestMarkdownHeading(lang, fullText string, startByte int, chunkText string) string {
	if lang != "markdown" {
		return ""
	}
	if startByte < 0 {
		startByte = 0
	}
	if startByte > len(fullText) {
		startByte = len(fullText)
	}
	idx := buildMarkdownHeadingIndex(fullText[:startByte])
	return idx.headingAt(startByte, chunkText)
}

func formatRepoEmbedText(title, path, heading, body string) []byte {
	t := strings.TrimSpace(sanitizeUTF8(title))
	p := strings.TrimSpace(sanitizeUTF8(path))
	h := strings.TrimSpace(sanitizeUTF8(heading))
	b := strings.TrimSpace(sanitizeUTF8(body))

	var sb strings.Builder
	sb.Grow(len(t) + len(p) + len(h) + len(b) + 8)
	if t != "" {
		sb.WriteString(t)
	}
	if p != "" {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(p)
	}
	if h != "" && !strings.EqualFold(h, t) {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(h)
	}
	if b != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(b)
	}
	return []byte(sb.String())
}

func formatGHItemEmbedText(kind string, number int, title, labelsText, body string) []byte {
	k := strings.TrimSpace(kind)
	if k == "" {
		k = "issue"
	}
	t := strings.TrimSpace(sanitizeUTF8(title))
	lbl := strings.TrimSpace(sanitizeUTF8(labelsText))
	b := strings.TrimSpace(sanitizeUTF8(body))

	header := fmt.Sprintf("%s #%d: %s", k, number, t)
	var sb strings.Builder
	sb.Grow(len(header) + len(lbl) + len(b) + 6)
	sb.WriteString(header)
	if lbl != "" {
		sb.WriteByte('\n')
		sb.WriteString(lbl)
	}
	if b != "" {
		sb.WriteString("\n\n")
		sb.WriteString(b)
	}
	return []byte(sb.String())
}

func formatGHCommentEmbedText(parentTitle, reviewPath, body string) []byte {
	pt := strings.TrimSpace(sanitizeUTF8(parentTitle))
	rp := strings.TrimSpace(sanitizeUTF8(reviewPath))
	b := strings.TrimSpace(sanitizeUTF8(body))

	var sb strings.Builder
	sb.Grow(len(pt) + len(rp) + len(b) + 6)
	if pt != "" {
		sb.WriteString(pt)
	}
	if rp != "" {
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(rp)
	}
	if b != "" {
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(b)
	}
	return []byte(sb.String())
}
