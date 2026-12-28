package search

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	ResponseModeLocations = "locations"
	ResponseModeCompact   = "compact"
	ResponseModePassage   = "passage"
	ResponseModeChunk     = "chunk"

	defaultMaxPassageRunes  = 900
	locationsMaxExcerptRune = 160
	minMaxPassageRunes      = 120
	maxMaxPassageRunes      = 4000
	adaptivePassageBudget   = 5200
	adaptivePassageMinRunes = 450
	adaptivePassageMinTopK  = 6
	maxPassageBytesPerRune  = 2

	passageEllipsisPrefix      = "… "
	passageEllipsisSuffix      = " …"
	passageEllipsisPrefixRunes = 2
	passageEllipsisPrefixBytes = len(passageEllipsisPrefix)
	passageEllipsisSuffixRunes = 2
	passageEllipsisSuffixBytes = len(passageEllipsisSuffix)
	sentenceSnapLookahead      = 32
)

// EnclosingSpanFunc optionally maps a (path, 1-based line) location to an
// enclosing symbol span [startLine, endLine] and symbol name (e.g. from an
// AST symbol index). When nil or returning ok=false, extractFocusedPassage
// snaps cleanly to line and blank-line/block boundaries.
type EnclosingSpanFunc func(path string, line int) (startLine, endLine int, symbol string, ok bool)

type decodeFormat struct {
	mode            string
	maxPassageRunes int
	explain         bool
	enclosing       EnclosingSpanFunc
}

func defaultDecodeFormat() decodeFormat {
	return decodeFormat{
		mode:            ResponseModeCompact,
		maxPassageRunes: defaultMaxPassageRunes,
	}
}

func normalizeResponseMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ResponseModeCompact:
		return ResponseModeCompact, nil
	case ResponseModeLocations:
		return ResponseModeLocations, nil
	case ResponseModePassage:
		return ResponseModePassage, nil
	case ResponseModeChunk:
		return ResponseModeChunk, nil
	default:
		return "", fmt.Errorf("unsupported response_mode %q (want locations, compact, passage, or chunk)", raw)
	}
}

func normalizeMaxPassageRunes(n int) int {
	if n <= 0 {
		return defaultMaxPassageRunes
	}
	if n < minMaxPassageRunes {
		return minMaxPassageRunes
	}
	if n > maxMaxPassageRunes {
		return maxMaxPassageRunes
	}
	return n
}

func effectiveMaxPassageRunes(requested, topK int) int {
	if requested > 0 {
		return normalizeMaxPassageRunes(requested)
	}
	if topK >= adaptivePassageMinTopK {
		scaled := adaptivePassageBudget / topK
		if scaled < adaptivePassageMinRunes {
			return adaptivePassageMinRunes
		}
		if scaled > defaultMaxPassageRunes {
			return defaultMaxPassageRunes
		}
		return scaled
	}
	return defaultMaxPassageRunes
}

func makeDecodeFormat(modeRaw string, maxPassageRunes int, explain bool, enclosing EnclosingSpanFunc) (decodeFormat, error) {
	mode, err := normalizeResponseMode(modeRaw)
	if err != nil {
		return decodeFormat{}, err
	}
	return decodeFormat{
		mode:            mode,
		maxPassageRunes: normalizeMaxPassageRunes(maxPassageRunes),
		explain:         explain,
		enclosing:       enclosing,
	}, nil
}

func makeDecodeFormatForTopK(modeRaw string, maxPassageRunes, topK int, explain bool, enclosing EnclosingSpanFunc) (decodeFormat, error) {
	return makeDecodeFormat(modeRaw, effectiveMaxPassageRunes(maxPassageRunes, topK), explain, enclosing)
}

// formatPDFPageCitation formats a 1-based PDF page range concisely (e.g. "p.4",
// "pp.4-5", or "p.2 (ii)" when a non-numeric page label differs from the page number).
func formatPDFPageCitation(startPage, endPage int, pageLabel string) string {
	if startPage <= 0 {
		return ""
	}
	var base string
	if endPage > startPage {
		base = fmt.Sprintf("pp.%d-%d", startPage, endPage)
	} else {
		base = fmt.Sprintf("p.%d", startPage)
	}
	lbl := strings.TrimSpace(pageLabel)
	if lbl != "" && lbl != strconv.Itoa(startPage) {
		return fmt.Sprintf("%s (%s)", base, lbl)
	}
	return base
}

func formatPDFHitPrefix(h *Hit) string {
	if h == nil || (h.MediaKind != "pdf" && h.StartPage <= 0) {
		return ""
	}
	pageCite := formatPDFPageCitation(h.StartPage, h.EndPage, h.PageLabel)
	heading := strings.TrimSpace(h.Heading)
	switch {
	case pageCite != "" && heading != "":
		return "[" + pageCite + " | " + heading + "]"
	case pageCite != "":
		return "[" + pageCite + "]"
	case heading != "":
		return "[" + heading + "]"
	default:
		return ""
	}
}

func isPDFHit(h *Hit) bool {
	return h != nil && (h.MediaKind == "pdf" || h.StartPage > 0)
}

// applyHitBodyFormat applies response_mode formatting during hit decoding.
// Metadata stripping for "passage" mode is deferred to projectResponseForMode
// so post-filters (e.g. updated_after/before on GitHub hits) still see full
// metadata before final serialization.
func applyHitBodyFormat(h *Hit, body string, chunkStartLine int, path, query string, spec store.TextAnalyzerSpec, df decodeFormat) {
	enclosing := df.enclosing
	if isPDFHit(h) {
		enclosing = nil
	}
	switch df.mode {
	case ResponseModeLocations:
		ex, mStart, mEnd, sym, terms := extractLocationMatch(body, chunkStartLine, path, query, spec, locationsMaxExcerptRune, enclosing, df.explain)
		if mStart > 0 && h.MatchLine == 0 {
			h.MatchLine = mStart
			h.MatchEndLine = mEnd
		}
		if sym != "" && h.Symbol == "" {
			h.Symbol = sym
		}
		if h.MatchExcerpt == "" && ex != "" {
			h.MatchExcerpt = ex
		}
		if prefix := formatPDFHitPrefix(h); prefix != "" && h.MatchExcerpt != "" && !strings.HasPrefix(h.MatchExcerpt, prefix) {
			h.MatchExcerpt = prefix + " " + h.MatchExcerpt
		}
		h.Snippet = ""
		h.Passage = ""
		h.Body = ""
		if df.explain && len(h.MatchedTerms) == 0 && len(terms) > 0 {
			h.MatchedTerms = terms
		}
	case ResponseModePassage:
		passage, pStart, pEnd, sym, terms := extractFocusedPassageDetailed(body, chunkStartLine, path, query, spec, df.maxPassageRunes, enclosing, df.explain)
		if prefix := formatPDFHitPrefix(h); prefix != "" && passage != "" && !strings.HasPrefix(passage, prefix) {
			passage = prefix + "\n" + passage
		}
		h.Passage = passage
		h.PassageStartLine = pStart
		h.PassageEndLine = pEnd
		h.Symbol = sym
		h.Snippet = ""
		h.Body = ""
		if df.explain && len(h.MatchedTerms) == 0 && len(terms) > 0 {
			h.MatchedTerms = terms
		}
	case ResponseModeChunk:
		snip, terms := extractSnippet(body, query, spec.Analyzer, spec.Options)
		h.Snippet = snip
		if len(h.MatchedTerms) == 0 {
			h.MatchedTerms = terms
		}
		h.Body = body
	default:
		snip, terms := extractSnippet(body, query, spec.Analyzer, spec.Options)
		h.Snippet = snip
		if len(h.MatchedTerms) == 0 {
			h.MatchedTerms = terms
		}
	}
}

// projectResponseForMode enforces the final serialization contract after all
// post-filters and parent collapses complete.
func projectResponseForMode(resp *Response, df decodeFormat) {
	if resp == nil {
		return
	}
	switch df.mode {
	case ResponseModeLocations:
		if !df.explain {
			resp.HybridStats = nil
			resp.TextStats = nil
		}
		for i := range resp.Hits {
			h := &resp.Hits[i]
			if h.MatchExcerpt == "" {
				src := strings.TrimSpace(h.Snippet)
				if src == "" {
					src = strings.TrimSpace(h.Passage)
				}
				if len(src) > locationsMaxExcerptRune {
					runes := []rune(src)
					if len(runes) > locationsMaxExcerptRune {
						src = string(runes[:locationsMaxExcerptRune])
					}
				}
				h.MatchExcerpt = src
			}
			h.ScoreKind = ""
			h.Ext = ""
			h.Lang = ""
			h.Snippet = ""
			h.Passage = ""
			h.Body = ""
			h.ChunkOrdinal = nil
			h.ChunkCount = 0
			if h.Source == "repo" {
				h.ID = ""
				h.Title = ""
				h.UpdatedAt = ""
			}
			if !df.explain {
				h.MatchedTerms = nil
				h.TextMatches = nil
				h.MatchFields = nil
			}
		}
	case ResponseModePassage:
		if !df.explain {
			resp.HybridStats = nil
			resp.TextStats = nil
		}
		for i := range resp.Hits {
			h := &resp.Hits[i]
			h.Snippet = ""
			h.Body = ""
			if !df.explain {
				h.MatchedTerms = nil
				h.TextMatches = nil
				h.MatchFields = nil
				h.MatchExcerpt = ""
				h.ChunkCount = 0
				h.UpdatedAt = ""
			}
		}
	}
}

type lineSpan struct {
	start     int // inclusive byte offset in body
	end       int // exclusive byte offset in body (excluding trailing '\r' and '\n')
	startRune int // rune offset of start in body
	endRune   int // rune offset of end in body
}

func splitLineSpans(body string) []lineSpan {
	if body == "" {
		return nil
	}
	count := strings.Count(body, "\n") + 1
	spans := make([]lineSpan, 0, count)
	pos := 0
	runePos := 0
	for pos <= len(body) {
		nl := strings.IndexByte(body[pos:], '\n')
		if nl < 0 {
			end := len(body)
			if end > pos && body[end-1] == '\r' {
				end--
			}
			lineRunes := utf8.RuneCountInString(body[pos:end])
			spans = append(spans, lineSpan{
				start:     pos,
				end:       end,
				startRune: runePos,
				endRune:   runePos + lineRunes,
			})
			break
		}
		end := pos + nl
		sepRunes := 1
		if end > pos && body[end-1] == '\r' {
			end--
			sepRunes = 2
		}
		lineRunes := utf8.RuneCountInString(body[pos:end])
		spans = append(spans, lineSpan{
			start:     pos,
			end:       end,
			startRune: runePos,
			endRune:   runePos + lineRunes,
		})
		runePos += lineRunes + sepRunes
		pos += nl + 1
		if pos == len(body) {
			// Trailing newline does not start an extra content line.
			break
		}
	}
	return spans
}

func extractLocationMatch(
	body string,
	chunkStartLine int,
	path, query string,
	spec store.TextAnalyzerSpec,
	maxRunes int,
	enclosing EnclosingSpanFunc,
	collectTerms bool,
) (string, int, int, string, []string) {
	if strings.TrimSpace(body) == "" {
		return "", 0, 0, "", nil
	}
	if maxRunes <= 0 {
		maxRunes = locationsMaxExcerptRune
	}
	if chunkStartLine <= 0 {
		chunkStartLine = 1
	}
	spans := splitLineSpans(body)
	if len(spans) == 0 {
		return "", 0, 0, "", nil
	}
	anchorStartByte, anchorEndByte, hasMatch, terms := findBestMatchAnchor(body, spans, query, spec, maxRunes, collectTerms)
	aStart, aEnd := 0, 0
	if hasMatch {
		aStart = lineIndexForOffset(spans, anchorStartByte)
		endByte := anchorEndByte
		if endByte > anchorStartByte {
			endByte--
		}
		aEnd = lineIndexForOffset(spans, endByte)
	} else {
		for i, sp := range spans {
			if strings.TrimSpace(body[sp.start:sp.end]) != "" {
				aStart = i
				break
			}
		}
		aEnd = aStart
	}
	endIdx := aStart
	if aEnd > aStart && aStart+1 < len(spans) {
		endIdx = aStart + 1
	} else if aStart+1 < len(spans) {
		cand := strings.TrimSpace(strings.ReplaceAll(body[spans[aStart].start:spans[aStart+1].end], "\r\n", "\n"))
		if utf8.RuneCountInString(cand) <= maxRunes {
			endIdx = aStart + 1
		}
	}
	matchLine := chunkStartLine + aStart
	matchEndLine := chunkStartLine + endIdx
	sym := ""
	if enclosing != nil && path != "" {
		if _, _, sName, ok := enclosing(path, matchLine); ok {
			sym = sName
		}
	}
	rawSeg := body[spans[aStart].start:spans[endIdx].end]
	trimmedLeft := strings.TrimLeft(rawSeg, " \t\r\n")
	leadBytes := len(rawSeg) - len(trimmedLeft)
	exRaw := strings.TrimRight(trimmedLeft, " \t\r\n")
	anchorRune := 0
	matchLenRunes := 1
	if hasMatch {
		relByte := anchorStartByte - spans[aStart].start - leadBytes
		if relByte < 0 {
			relByte = 0
		}
		if relByte > len(exRaw) {
			relByte = len(exRaw)
		}
		anchorRune = utf8.RuneCountInString(strings.ReplaceAll(exRaw[:relByte], "\r\n", "\n"))
		sB := max(0, min(anchorStartByte, len(body)))
		eB := max(sB, min(anchorEndByte, len(body)))
		if ml := utf8.RuneCountInString(body[sB:eB]); ml > 0 {
			matchLenRunes = ml
		}
	}
	ex := cropRunesAroundAnchor(exRaw, anchorRune, matchLenRunes, maxRunes)
	return ex, matchLine, matchEndLine, sym, terms
}

// cropRunesAroundAnchor crops s to at most maxRunes runes while ensuring the
// match at anchorRune remains inside the returned excerpt.
func cropRunesAroundAnchor(s string, anchorRune, anchorLenRunes, maxRunes int) string {
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	if maxRunes <= 0 {
		return norm
	}
	runes := []rune(norm)
	if len(runes) <= maxRunes {
		return norm
	}
	if anchorRune < 0 {
		anchorRune = 0
	}
	if anchorRune >= len(runes) {
		anchorRune = len(runes) - 1
	}
	if anchorLenRunes <= 0 {
		anchorLenRunes = 1
	}
	if anchorRune+min(anchorLenRunes, maxRunes) <= maxRunes {
		if maxRunes == 1 {
			return string(runes[:1])
		}
		return strings.TrimRight(string(runes[:maxRunes-1]), " \t") + "…"
	}
	if maxRunes <= 2 {
		return string(runes[anchorRune : anchorRune+1])
	}
	inner := maxRunes - 2
	lead := inner / 4
	startR := anchorRune - lead
	if startR < 0 {
		startR = 0
	}
	if startR+inner >= len(runes) {
		tailBudget := maxRunes - 1
		startR = len(runes) - tailBudget
		if startR < 0 {
			startR = 0
		}
		return "…" + strings.TrimLeft(string(runes[startR:]), " \t")
	}
	return "…" + strings.TrimSpace(string(runes[startR:startR+inner])) + "…"
}

func findBestMatchAnchor(body string, spans []lineSpan, query string, spec store.TextAnalyzerSpec, maxRunes int, collectTerms bool) (int, int, bool, []string) {
	if body == "" || len(spans) == 0 || strings.TrimSpace(query) == "" {
		return 0, 0, false, nil
	}
	qToks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, query)
	if err != nil || len(qToks) == 0 {
		return 0, 0, false, nil
	}
	want := make(map[string]struct{}, len(qToks))
	for _, qt := range qToks {
		if qt.Term != "" {
			want[qt.Term] = struct{}{}
		}
	}
	if len(want) == 0 {
		return 0, 0, false, nil
	}
	type matchTok struct {
		term      string
		start     int
		end       int
		line      int
		startRune int
		endRune   int
	}
	var matches []matchTok
	var matchedSet map[string]struct{}
	ordered := true
	prevStart := -1
	prevEnd := -1
	err = collections.AnalyzeTextToSinkWithOptions(spec.Analyzer, spec.Options, body, collections.TextTokenSinkFunc(func(dt collections.TextToken) error {
		if _, ok := want[dt.Term]; !ok {
			return nil
		}
		s := dt.StartOffset
		e := dt.EndOffset
		if s < 0 {
			s = 0
		}
		if e > len(body) {
			e = len(body)
		}
		if s <= e {
			if s < prevStart || (s == prevStart && e < prevEnd) {
				ordered = false
			}
			prevStart = s
			prevEnd = e
			ln := lineIndexForOffset(spans, s)
			sp := spans[ln]
			sClamped := min(max(s, sp.start), sp.end)
			eClamped := min(max(e, sClamped), sp.end)
			sRune := sp.startRune + utf8.RuneCountInString(body[sp.start:sClamped])
			eRune := sRune + utf8.RuneCountInString(body[sClamped:eClamped])
			if matches == nil {
				matches = make([]matchTok, 0, 16)
			}
			matches = append(matches, matchTok{
				term:      dt.Term,
				start:     s,
				end:       e,
				line:      ln,
				startRune: sRune,
				endRune:   eRune,
			})
			if collectTerms {
				if matchedSet == nil {
					matchedSet = make(map[string]struct{}, len(want))
				}
				matchedSet[dt.Term] = struct{}{}
			}
		}
		return nil
	}))
	if err != nil || len(matches) == 0 {
		return 0, 0, false, nil
	}
	if !ordered {
		sort.SliceStable(matches, func(i, j int) bool {
			if matches[i].start != matches[j].start {
				return matches[i].start < matches[j].start
			}
			return matches[i].end < matches[j].end
		})
	}
	var matchedTerms []string
	if collectTerms && len(matchedSet) > 0 {
		matchedTerms = make([]string, 0, len(matchedSet))
		for t := range matchedSet {
			matchedTerms = append(matchedTerms, t)
		}
		sort.Strings(matchedTerms)
	}
	if len(matches) == 1 {
		return matches[0].start, matches[0].end, true, matchedTerms
	}

	// Score sliding windows against the actual passage rune and UTF-8 byte budgets:
	// - When matches[l..r] lie on different lines, the window cost is the exact
	//   line-aligned rune/byte span covering both lines so the entire winning block
	//   fits inside maxRunes and maxBytes.
	// - When matches[l..r] lie on the same line, the cost is their rune/byte span so
	//   single-line overflow slicing still selects the densest cluster.
	maxBytes := maxRunes * maxPassageBytesPerRune
	windowRunes := func(l, r int) int {
		if matches[l].line == matches[r].line {
			return matches[r].endRune - matches[l].startRune
		}
		return spans[matches[r].line].endRune - spans[matches[l].line].startRune
	}
	windowBytes := func(l, r int) int {
		if matches[l].line == matches[r].line {
			return matches[r].end - matches[l].start
		}
		return spans[matches[r].line].end - spans[matches[l].line].start
	}

	bestDistinct := 0
	bestCount := 0
	bestSpanRunes := 0
	bestStart := matches[0].start
	bestEnd := matches[0].end
	seen := make(map[string]int, len(want))
	left := 0
	for right := 0; right < len(matches); right++ {
		seen[matches[right].term]++
		for left < right && (windowRunes(left, right) > maxRunes || windowBytes(left, right) > maxBytes) {
			t := matches[left].term
			seen[t]--
			if seen[t] == 0 {
				delete(seen, t)
			}
			left++
		}
		d := len(seen)
		c := right - left + 1
		spanR := windowRunes(left, right)
		if d > bestDistinct ||
			(d == bestDistinct && c > bestCount) ||
			(d == bestDistinct && c == bestCount && spanR < bestSpanRunes) {
			bestDistinct = d
			bestCount = c
			bestSpanRunes = spanR
			bestStart = matches[left].start
			bestEnd = matches[right].end
		}
	}
	return bestStart, bestEnd, true, matchedTerms
}

func lineIndexForOffset(spans []lineSpan, offset int) int {
	if len(spans) == 0 {
		return 0
	}
	if offset <= spans[0].start {
		return 0
	}
	lo, hi := 0, len(spans)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if spans[mid].start <= offset {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

func isBlankLine(body string, sp lineSpan) bool {
	return strings.TrimSpace(body[sp.start:sp.end]) == ""
}

func isSentenceTerminator(r rune) bool {
	return r == '.' || r == ';' || r == '!' || r == '?'
}

func fitRuneWindow(offsets []int, startRune, endRune, runeCap, byteCap int) (int, int) {
	totalRunes := len(offsets) - 1
	if runeCap <= 0 || byteCap <= 0 || totalRunes <= 0 {
		return startRune, startRune
	}
	spanRunes := endRune - startRune
	spanBytes := offsets[endRune] - offsets[startRune]
	if spanRunes <= runeCap && spanBytes <= byteCap {
		leadRunes := (runeCap - spanRunes) / 3
		leadBytes := (byteCap - spanBytes) / 3
		winStart := startRune
		for winStart > 0 &&
			(startRune-(winStart-1)) <= leadRunes &&
			(offsets[startRune]-offsets[winStart-1]) <= leadBytes {
			winStart--
		}
		winEnd := endRune
		for winEnd < totalRunes &&
			((winEnd+1)-winStart) <= runeCap &&
			(offsets[winEnd+1]-offsets[winStart]) <= byteCap {
			winEnd++
		}
		if winEnd == totalRunes {
			for winStart > 0 &&
				(winEnd-(winStart-1)) <= runeCap &&
				(offsets[winEnd]-offsets[winStart-1]) <= byteCap {
				winStart--
			}
		}
		return winStart, winEnd
	}
	winStart := startRune
	winEnd := winStart
	for winEnd < totalRunes &&
		((winEnd+1)-winStart) <= runeCap &&
		(offsets[winEnd+1]-offsets[winStart]) <= byteCap {
		winEnd++
	}
	return winStart, winEnd
}

func snapWindowStart(runes []rune, winStart, startRune int) int {
	if winStart <= 0 || winStart >= startRune {
		return winStart
	}
	var wordStart int
	if unicode.IsSpace(runes[winStart-1]) || unicode.IsSpace(runes[winStart]) {
		wordStart = winStart
		for wordStart < startRune && unicode.IsSpace(runes[wordStart]) {
			wordStart++
		}
	} else {
		i := winStart
		for i < startRune && !unicode.IsSpace(runes[i]) {
			i++
		}
		if i >= startRune {
			// No whitespace boundary between winStart and startRune (e.g. minified line
			// or single long token): fall back to raw rune boundary at winStart.
			return winStart
		}
		for i < startRune && unicode.IsSpace(runes[i]) {
			i++
		}
		wordStart = i
	}

	// Prefer a sentence boundary ('. ', '; ', '! ', '? ') within a small lookahead,
	// while staying strictly <= startRune so the match anchor is never dropped.
	limit := min(startRune, wordStart+sentenceSnapLookahead)
	for i := wordStart; i+1 < limit; i++ {
		if isSentenceTerminator(runes[i]) && unicode.IsSpace(runes[i+1]) {
			j := i + 1
			for j < startRune && unicode.IsSpace(runes[j]) {
				j++
			}
			if j <= startRune {
				return j
			}
		}
	}
	return wordStart
}

func snapWindowEnd(runes []rune, winEnd, endRune int) int {
	if winEnd >= len(runes) || winEnd < endRune {
		return winEnd
	}
	wordEnd := -1
	if unicode.IsSpace(runes[winEnd]) {
		wordEnd = winEnd
	} else {
		for k := winEnd - 1; k >= endRune; k-- {
			if unicode.IsSpace(runes[k]) {
				wordEnd = k
				break
			}
		}
	}
	if wordEnd < 0 {
		// No whitespace boundary between endRune and winEnd (e.g. minified line):
		// fall back to raw rune boundary at winEnd.
		return winEnd
	}
	for wordEnd > endRune && unicode.IsSpace(runes[wordEnd-1]) {
		wordEnd--
	}

	// Prefer a sentence boundary within a small lookback while staying >= endRune.
	minLookback := max(endRune, wordEnd-sentenceSnapLookahead)
	for k := wordEnd - 1; k >= minLookback; k-- {
		if isSentenceTerminator(runes[k]) && k+1 < len(runes) && unicode.IsSpace(runes[k+1]) {
			if k+1 >= endRune {
				return k + 1
			}
		}
	}
	return wordEnd
}

func sliceRunesAroundSpan(s string, startByte, endByte, maxRunes int) string {
	return sliceRunesAroundSpanBounded(s, startByte, endByte, maxRunes, maxRunes*maxPassageBytesPerRune)
}

func sliceRunesAroundSpanBounded(s string, startByte, endByte, maxRunes, maxBytes int) string {
	if maxRunes <= 0 || maxBytes <= 0 || s == "" {
		return ""
	}
	totalRunes := utf8.RuneCountInString(s)
	if totalRunes <= maxRunes && len(s) <= maxBytes {
		return s
	}

	startByte = min(max(startByte, 0), len(s))
	endByte = min(max(endByte, startByte), len(s))

	runes := make([]rune, 0, totalRunes)
	offsets := make([]int, 0, totalRunes+1)
	startRune := -1
	endRune := -1
	for i, r := range s {
		if startRune < 0 && i >= startByte {
			startRune = len(runes)
		}
		if endRune < 0 && i >= endByte {
			endRune = len(runes)
		}
		runes = append(runes, r)
		offsets = append(offsets, i)
	}
	offsets = append(offsets, len(s))
	if startRune < 0 {
		startRune = len(runes)
	}
	if endRune < 0 {
		endRune = len(runes)
	}
	if endRune < startRune {
		endRune = startRune
	}

	// Size the raw window [winStart, winEnd] respecting both maxRunes and maxBytes,
	// accounting for ellipsis markers ("… " / " …") inside the budget. When the
	// match anchor itself fits inside (maxRunes, maxBytes), never let ellipsis
	// reservation shrink the window below the anchor span; drop markers as needed.
	anchorRunes := endRune - startRune
	anchorBytes := offsets[endRune] - offsets[startRune]
	anchorFits := anchorRunes <= maxRunes && anchorBytes <= maxBytes

	needPrefix := false
	needSuffix := false
	winStart, winEnd := 0, totalRunes
	for iter := 0; iter < 3; iter++ {
		pRunes, pBytes := 0, 0
		sRunes, sBytes := 0, 0
		if needPrefix {
			pRunes, pBytes = passageEllipsisPrefixRunes, passageEllipsisPrefixBytes
		}
		if needSuffix {
			sRunes, sBytes = passageEllipsisSuffixRunes, passageEllipsisSuffixBytes
		}
		if anchorFits && (maxRunes-pRunes-sRunes < anchorRunes || maxBytes-pBytes-sBytes < anchorBytes) {
			switch {
			case needPrefix && maxRunes-passageEllipsisPrefixRunes >= anchorRunes && maxBytes-passageEllipsisPrefixBytes >= anchorBytes:
				needSuffix = false
				pRunes, pBytes = passageEllipsisPrefixRunes, passageEllipsisPrefixBytes
				sRunes, sBytes = 0, 0
			case needSuffix && maxRunes-passageEllipsisSuffixRunes >= anchorRunes && maxBytes-passageEllipsisSuffixBytes >= anchorBytes:
				needPrefix = false
				pRunes, pBytes = 0, 0
				sRunes, sBytes = passageEllipsisSuffixRunes, passageEllipsisSuffixBytes
			default:
				needPrefix, needSuffix = false, false
				pRunes, pBytes = 0, 0
				sRunes, sBytes = 0, 0
			}
			winStart, winEnd = fitRuneWindow(offsets, startRune, endRune, maxRunes-pRunes-sRunes, maxBytes-pBytes-sBytes)
			break
		}
		if pRunes+sRunes >= maxRunes || pBytes+sBytes >= maxBytes {
			// Degenerate tiny budget: drop ellipsis markers and slice raw runes.
			needPrefix, needSuffix = false, false
			winStart, winEnd = fitRuneWindow(offsets, startRune, endRune, maxRunes, maxBytes)
			break
		}
		winStart, winEnd = fitRuneWindow(offsets, startRune, endRune, maxRunes-pRunes-sRunes, maxBytes-pBytes-sBytes)
		nextPrefix := winStart > 0
		nextSuffix := winEnd < totalRunes
		if nextPrefix == needPrefix && nextSuffix == needSuffix {
			break
		}
		needPrefix = needPrefix || nextPrefix
		needSuffix = needSuffix || nextSuffix
	}

	// Snap truncated edges to clean word/sentence boundaries while preserving the
	// match anchor [startRune, endRune] and never expanding past [winStart, winEnd].
	snappedStart, snappedEnd := winStart, winEnd
	if snappedStart > 0 {
		snappedStart = snapWindowStart(runes, snappedStart, startRune)
	}
	if snappedEnd < totalRunes {
		snappedEnd = snapWindowEnd(runes, snappedEnd, endRune)
	}
	if snappedStart >= snappedEnd {
		snappedStart, snappedEnd = winStart, winEnd
	}

	body := s[offsets[snappedStart]:offsets[snappedEnd]]
	if !needPrefix && !needSuffix {
		return body
	}
	var b strings.Builder
	b.Grow(len(body) + passageEllipsisPrefixBytes + passageEllipsisSuffixBytes)
	if needPrefix {
		b.WriteString(passageEllipsisPrefix)
	}
	b.WriteString(body)
	if needSuffix {
		b.WriteString(passageEllipsisSuffix)
	}
	return b.String()
}

// extractFocusedPassage extracts a tight, boundary-snapped passage centered on
// the highest-density query match in body, bounded by maxRunes UTF-8 runes.
// When chunkStartLine > 0, startLine and endLine are exact 1-based line numbers
// corresponding to the returned passage lines; when chunkStartLine <= 0 (e.g.
// GitHub issues/PRs/comments), startLine and endLine are 0.
func extractFocusedPassage(
	body string,
	chunkStartLine int,
	path string,
	query string,
	spec store.TextAnalyzerSpec,
	maxRunes int,
	enclosing EnclosingSpanFunc,
) (passage string, startLine, endLine int, symbol string) {
	p, s, e, sym, _ := extractFocusedPassageDetailed(body, chunkStartLine, path, query, spec, maxRunes, enclosing, false)
	return p, s, e, sym
}

func extractFocusedPassageDetailed(
	body string,
	chunkStartLine int,
	path string,
	query string,
	spec store.TextAnalyzerSpec,
	maxRunes int,
	enclosing EnclosingSpanFunc,
	collectTerms bool,
) (passage string, startLine, endLine int, symbol string, matchedTerms []string) {
	if strings.TrimSpace(body) == "" {
		return "", 0, 0, "", nil
	}
	maxRunes = normalizeMaxPassageRunes(maxRunes)
	maxBytes := maxRunes * maxPassageBytesPerRune
	spans := splitLineSpans(body)
	if len(spans) == 0 {
		return "", 0, 0, "", nil
	}

	matchStart, matchEnd, matched, matchedTerms := findBestMatchAnchor(body, spans, query, spec, maxRunes, collectTerms)
	if !matched {
		if idx := strings.IndexFunc(body, func(r rune) bool { return !unicode.IsSpace(r) }); idx >= 0 {
			matchStart, matchEnd = idx, idx
		}
	}
	anchorLo := lineIndexForOffset(spans, matchStart)
	anchorHi := anchorLo
	if matchEnd > matchStart {
		anchorHi = max(anchorLo, lineIndexForOffset(spans, matchEnd-1))
	}
	minBound, maxBound := 0, len(spans)-1

	// Optional enclosing symbol clamping (hook for AST symbol index #57).
	// Validate that [symStart, symEnd] genuinely encloses a matched line inside
	// the chunk before assigning symbol or clamping bounds. If anchorLo falls on
	// a doc comment right above a function while anchorHi lies inside the body,
	// fall back to probing anchorHi.
	if enclosing != nil && path != "" && chunkStartLine > 0 {
		probeLine := chunkStartLine + anchorLo
		symStart, symEnd, symName, ok := enclosing(path, probeLine)
		if (!ok || symStart <= 0 || probeLine < symStart || probeLine > symEnd) && anchorHi > anchorLo {
			probeLine = chunkStartLine + anchorHi
			symStart, symEnd, symName, ok = enclosing(path, probeLine)
		}
		if ok && symStart > 0 && symStart <= probeLine && probeLine <= symEnd {
			lo := max(0, symStart-chunkStartLine)
			hi := min(len(spans)-1, symEnd-chunkStartLine)
			probeIdx := probeLine - chunkStartLine
			if lo <= probeIdx && probeIdx <= hi {
				symbol = symName
				minBound, maxBound = lo, hi
				anchorLo = min(max(anchorLo, minBound), maxBound)
				anchorHi = min(max(anchorHi, anchorLo), maxBound)
				candLo, candHi := lo, hi
				for candLo < candHi && isBlankLine(body, spans[candLo]) {
					candLo++
				}
				for candHi > candLo && isBlankLine(body, spans[candHi]) {
					candHi--
				}
				cand := body[spans[candLo].start:spans[candHi].end]
				if strings.TrimSpace(cand) != "" && spans[candHi].endRune-spans[candLo].startRune <= maxRunes && len(cand) <= maxBytes {
					return cand, chunkStartLine + candLo, chunkStartLine + candHi, symbol, matchedTerms
				}
			}
		}
	}

	// Single-line overflow guard (e.g. unwrapped Markdown, minified JS/JSON, or
	// multi-byte UTF-8 math lines): slice safely on word/sentence/rune boundaries.
	if anchorLo == anchorHi && (spans[anchorLo].endRune-spans[anchorLo].startRune > maxRunes || spans[anchorLo].end-spans[anchorLo].start > maxBytes) {
		anchorLineStr := body[spans[anchorLo].start:spans[anchorLo].end]
		relStart := matchStart - spans[anchorLo].start
		relEnd := matchEnd - spans[anchorLo].start
		clipped := sliceRunesAroundSpanBounded(anchorLineStr, relStart, relEnd, maxRunes, maxBytes)
		if strings.TrimSpace(clipped) == "" {
			return "", 0, 0, "", matchedTerms
		}
		if chunkStartLine > 0 {
			return clipped, chunkStartLine + anchorLo, chunkStartLine + anchorLo, symbol, matchedTerms
		}
		return clipped, 0, 0, symbol, matchedTerms
	}

	// Retain the entire highest-density match block [anchorLo..anchorHi] when it
	// fits within maxRunes and maxBytes, then expand line-by-line within [minBound, maxBound],
	// snapping cleanly at blank-line boundaries once enough context is captured.
	lo, hi := anchorLo, anchorHi
	curRunes := spans[hi].endRune - spans[lo].startRune
	curBytes := spans[hi].end - spans[lo].start
	if curRunes > maxRunes || curBytes > maxBytes {
		hi = lo
		curRunes = spans[lo].endRune - spans[lo].startRune
		curBytes = spans[lo].end - spans[lo].start
		if curRunes > maxRunes || curBytes > maxBytes {
			anchorLineStr := body[spans[lo].start:spans[lo].end]
			relStart := min(max(matchStart-spans[lo].start, 0), len(anchorLineStr))
			relEnd := min(max(matchEnd-spans[lo].start, relStart), len(anchorLineStr))
			clipped := sliceRunesAroundSpanBounded(anchorLineStr, relStart, relEnd, maxRunes, maxBytes)
			if strings.TrimSpace(clipped) == "" {
				return "", 0, 0, "", matchedTerms
			}
			if chunkStartLine > 0 {
				return clipped, chunkStartLine + lo, chunkStartLine + lo, symbol, matchedTerms
			}
			return clipped, 0, 0, symbol, matchedTerms
		}
	}
	stopUp, stopDown := false, false
	minSoftRunes := maxRunes / 3

	for !stopUp || !stopDown {
		progressed := false

		// Prefer expanding downward slightly more than upward (captures function bodies after signatures).
		if !stopDown && hi+1 <= maxBound {
			nextSp := spans[hi+1]
			nextBlank := isBlankLine(body, nextSp)
			nextRunes := nextSp.endRune - spans[lo].startRune
			nextBytes := nextSp.end - spans[lo].start
			if nextBlank && curRunes >= minSoftRunes {
				stopDown = true
			} else if nextRunes <= maxRunes && nextBytes <= maxBytes {
				hi++
				curRunes = nextRunes
				progressed = true
			} else {
				stopDown = true
			}
		} else {
			stopDown = true
		}

		if !stopUp && lo > minBound {
			prevSp := spans[lo-1]
			prevBlank := isBlankLine(body, prevSp)
			nextRunes := spans[hi].endRune - prevSp.startRune
			nextBytes := spans[hi].end - prevSp.start
			if prevBlank && curRunes >= minSoftRunes {
				stopUp = true
			} else if nextRunes <= maxRunes && nextBytes <= maxBytes {
				lo--
				curRunes = nextRunes
				progressed = true
			} else {
				stopUp = true
			}
		} else {
			stopUp = true
		}

		if !progressed {
			break
		}
	}

	// Trim leading/trailing blank lines while preserving exact line numbers.
	for lo < hi && isBlankLine(body, spans[lo]) {
		lo++
	}
	for hi > lo && isBlankLine(body, spans[hi]) {
		hi--
	}

	out := body[spans[lo].start:spans[hi].end]
	if strings.TrimSpace(out) == "" {
		return "", 0, 0, "", matchedTerms
	}
	if chunkStartLine > 0 {
		return out, chunkStartLine + lo, chunkStartLine + hi, symbol, matchedTerms
	}
	return out, 0, 0, symbol, matchedTerms
}
