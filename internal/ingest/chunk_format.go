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

type runeSpan struct {
	start int
	end   int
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

// findProtectedBlocks locates Markdown fenced code blocks (``` / ~~~) and
// Markdown/LaTeX display-math blocks ($$...$$) as half-open rune spans [start, end).
func findProtectedBlocks(text, lang string) []runeSpan {
	l := strings.ToLower(strings.TrimSpace(lang))
	isMarkdown := l == "markdown"
	isLaTeX := l == "latex" || l == "tex"
	if !isMarkdown && !isLaTeX {
		return nil
	}

	var blocks []runeSpan
	inFence := false
	var fenceChar byte
	fenceLen := 0
	fenceStart := 0

	inMath := false
	mathStart := 0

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
		lineStart := runeOff
		lineEnd := runeOff + lineRunes
		runeOff = lineEnd

		if isMarkdown {
			if inFence {
				if isFenceCloseLine(line, fenceChar, fenceLen) {
					blocks = append(blocks, runeSpan{start: fenceStart, end: lineEnd})
					inFence = false
				}
				continue
			}
			if !inMath {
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
		if inMath {
			if strings.Contains(trimmed, "$$") {
				blocks = append(blocks, runeSpan{start: mathStart, end: lineEnd})
				inMath = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "$$") {
			rest := trimmed[2:]
			if strings.Contains(rest, "$$") {
				// Single-line display math $$...$$
				blocks = append(blocks, runeSpan{start: lineStart, end: lineEnd})
			} else {
				inMath = true
				mathStart = lineStart
			}
		}
	}
	return blocks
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

// splitFormattedChunks splits text using gomap's format-aware SplitChunks and
// applies a deterministic boundary guard for Markdown fenced code blocks and
// Markdown/LaTeX display-math blocks ($$...$$) when a split would land inside
// a block that fits within chunkCfg.Size.
func splitFormattedChunks(parentID, text, lang string, chunkCfg chunking.Config) ([]chunking.Chunk, error) {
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
		return []chunking.Chunk{{
			ID:          chunking.ChildDocumentID(parentID, 0),
			ParentID:    parentID,
			Ordinal:     0,
			Kind:        chunking.KindChunk,
			Text:        text,
			StartOffset: 0,
			EndOffset:   totalRunes,
		}}, nil
	}
	chunks, err := chunking.SplitChunks(parentID, text, chunkCfg)
	if err != nil || len(chunks) <= 1 {
		return chunks, err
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
		return chunks, nil
	}
	blocks := findProtectedBlocks(text, lang)
	if len(blocks) == 0 {
		return chunks, nil
	}

	needsAdjust := false
	for i := 0; i < len(chunks)-1; i++ {
		if blk, ok := enclosingProtectedBlock(blocks, chunks[i].EndOffset); ok && blk.end-blk.start <= chunkCfg.Size {
			needsAdjust = true
			break
		}
	}
	if !needsAdjust {
		return chunks, nil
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
			return chunks, nil
		}
		end := start + sub[0].EndOffset
		if end <= start {
			return chunks, nil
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
	out := make([]chunking.Chunk, len(spans))
	for i, sp := range spans {
		out[i] = chunking.Chunk{
			ID:          chunking.ChildDocumentID(parentID, i),
			ParentID:    parentID,
			Ordinal:     i,
			Kind:        chunking.KindChunk,
			Text:        sliceByRune(sp.start, sp.end),
			StartOffset: sp.start,
			EndOffset:   sp.end,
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
