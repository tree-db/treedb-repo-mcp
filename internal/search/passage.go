package search

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const (
	ResponseModeCompact = "compact"
	ResponseModePassage = "passage"
	ResponseModeChunk   = "chunk"

	defaultMaxPassageRunes = 900
	minMaxPassageRunes     = 120
	maxMaxPassageRunes     = 4000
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
	case ResponseModePassage:
		return ResponseModePassage, nil
	case ResponseModeChunk:
		return ResponseModeChunk, nil
	default:
		return "", fmt.Errorf("unsupported response_mode %q (want compact, passage, or chunk)", raw)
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

// applyHitBodyFormat applies response_mode formatting during hit decoding.
// Metadata stripping for "passage" mode is deferred to projectResponseForMode
// so post-filters (e.g. updated_after/before on GitHub hits) still see full
// metadata before final serialization.
func applyHitBodyFormat(h *Hit, body string, chunkStartLine int, path, query string, spec store.TextAnalyzerSpec, df decodeFormat) {
	switch df.mode {
	case ResponseModePassage:
		passage, pStart, pEnd, sym, terms := extractFocusedPassageDetailed(body, chunkStartLine, path, query, spec, df.maxPassageRunes, df.enclosing, df.explain)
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

// projectResponseForMode enforces the final serialization contract for
// response_mode="passage" after all post-filters and parent collapses complete.
func projectResponseForMode(resp *Response, df decodeFormat) {
	if resp == nil || df.mode != ResponseModePassage {
		return
	}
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
	docToks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, body)
	if err != nil || len(docToks) == 0 {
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
	matches := make([]matchTok, 0, 16)
	var matchedSet map[string]struct{}
	if collectTerms {
		matchedSet = make(map[string]struct{}, len(want))
	}
	ordered := true
	prevStart := -1
	prevEnd := -1
	for _, dt := range docToks {
		if _, ok := want[dt.Term]; ok {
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
				matches = append(matches, matchTok{
					term:      dt.Term,
					start:     s,
					end:       e,
					line:      ln,
					startRune: sRune,
					endRune:   eRune,
				})
				if collectTerms {
					matchedSet[dt.Term] = struct{}{}
				}
			}
		}
	}
	if len(matches) == 0 {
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

	// Score sliding windows against the actual passage rune budget:
	// - When matches[l..r] lie on different lines, the window cost is the exact
	//   line-aligned rune span covering both lines so the entire winning block
	//   fits inside maxRunes.
	// - When matches[l..r] lie on the same line, the cost is their rune span so
	//   single-line overflow slicing still selects the densest cluster.
	windowRunes := func(l, r int) int {
		if matches[l].line == matches[r].line {
			return matches[r].endRune - matches[l].startRune
		}
		return spans[matches[r].line].endRune - spans[matches[l].line].startRune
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
		for left < right && windowRunes(left, right) > maxRunes {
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

func sliceRunesAroundSpan(s string, startByte, endByte, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	startByte = min(max(startByte, 0), len(s))
	endByte = min(max(endByte, startByte), len(s))
	startRune := utf8.RuneCountInString(s[:startByte])
	endRune := startRune + utf8.RuneCountInString(s[startByte:endByte])
	totalRunes := utf8.RuneCountInString(s)

	var winStart int
	spanRunes := endRune - startRune
	if spanRunes < maxRunes {
		winStart = startRune - (maxRunes-spanRunes)/3
	} else {
		winStart = startRune
	}
	if winStart < 0 {
		winStart = 0
	}
	winEnd := winStart + maxRunes
	if winEnd > totalRunes {
		winEnd = totalRunes
		winStart = max(0, winEnd-maxRunes)
	}
	sb := runeIndexToByteOffset(s, winStart)
	eb := runeIndexToByteOffset(s, winEnd)
	return s[sb:eb]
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
				if strings.TrimSpace(cand) != "" && spans[candHi].endRune-spans[candLo].startRune <= maxRunes {
					return cand, chunkStartLine + candLo, chunkStartLine + candHi, symbol, matchedTerms
				}
			}
		}
	}

	// Single-line overflow guard (e.g. minified JS/JSON): slice safely on rune boundaries.
	if anchorLo == anchorHi && spans[anchorLo].endRune-spans[anchorLo].startRune > maxRunes {
		anchorLineStr := body[spans[anchorLo].start:spans[anchorLo].end]
		relStart := matchStart - spans[anchorLo].start
		relEnd := matchEnd - spans[anchorLo].start
		clipped := sliceRunesAroundSpan(anchorLineStr, relStart, relEnd, maxRunes)
		if strings.TrimSpace(clipped) == "" {
			return "", 0, 0, "", matchedTerms
		}
		if chunkStartLine > 0 {
			return clipped, chunkStartLine + anchorLo, chunkStartLine + anchorLo, symbol, matchedTerms
		}
		return clipped, 0, 0, symbol, matchedTerms
	}

	// Retain the entire highest-density match block [anchorLo..anchorHi] when it
	// fits within maxRunes, then expand line-by-line within [minBound, maxBound],
	// snapping cleanly at blank-line boundaries once enough context is captured.
	lo, hi := anchorLo, anchorHi
	curRunes := spans[hi].endRune - spans[lo].startRune
	if curRunes > maxRunes {
		hi = lo
		curRunes = spans[lo].endRune - spans[lo].startRune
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
			if nextBlank && curRunes >= minSoftRunes {
				stopDown = true
			} else if nextRunes <= maxRunes {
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
			if prevBlank && curRunes >= minSoftRunes {
				stopUp = true
			} else if nextRunes <= maxRunes {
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
