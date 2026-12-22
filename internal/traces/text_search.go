package traces

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

// A text search lists traces newest first, but the text index ranks by relevance
// and refuses a word with too many matches. So a rare word is answered from the
// whole index at once, and a common word is read in slices of time, newest first,
// until the page is full or a budget is spent. The caller is told how far it got.
const (
	rareWordMatches     = 1000      // at most this many matches are read in one go
	textSliceMatches    = 500       // matches read per slice
	textSliceSpans      = 32 * 1024 // spans, matching or not, that one slice may cover
	textSliceBudget     = 16        // slices per search, without those spent closing in on a crowded time
	textSliceTries      = 64        // halving an hour down to one instant takes 42
	textSliceFirst      = time.Hour
	textSliceShrink     = 4 // after a slice with too many matches
	textSliceMaxGrow    = 256
	snippetBefore       = 60 // bytes of context before a match
	snippetMax          = 240
	maxSnippetsPerQuery = 100
)

// TraceSearchInfo says what a text search covered, so that an empty or short
// result is not mistaken for a complete one.
type TraceSearchInfo struct {
	// Indexed means prompts, replies and errors were searched through the text
	// index. Otherwise only the newest spans were read.
	Indexed bool `json:"indexed"`
	// SinceNs is the oldest time searched. 0 means the whole requested period.
	SinceNs int64 `json:"since_ns,omitempty"`
	// OlderUntil is the until value (RFC 3339) that continues this search with
	// older matches. It is empty when there is nothing older to search. A trace
	// with several matches can come back there, listed by its older one.
	OlderUntil string `json:"older_until,omitempty"`
	// OlderAfter goes with OlderUntil. It is the last listed trace, when the next
	// one has the same time.
	OlderAfter string `json:"older_after,omitempty"`
	// RecentSpans is how many of the newest spans were checked for a match in any
	// field, such as tool arguments and IDs, which the index does not hold.
	RecentSpans int `json:"recent_spans,omitempty"`
}

// setOlder says where the next page starts. next is the index in all of the first
// trace that did not fit on this page. resumeNs is the oldest time from which all
// matches are in all, or 0 when there is nothing older.
func (info *TraceSearchInfo) setOlder(all []TraceSummary, next int, resumeNs int64) {
	switch {
	case next < len(all):
		info.OlderUntil = searchCursor(all[next].LatestStartNs)
		if last := &all[next-1]; last.LatestStartNs == all[next].LatestStartNs {
			info.OlderAfter = last.TraceID
		}
	case resumeNs > 0:
		info.OlderUntil = searchCursor(resumeNs - 1)
	}
}

func searchCursor(untilNs int64) string {
	return time.Unix(0, untilNs).UTC().Format(time.RFC3339Nano)
}

// searchIndexedSpans visits spans whose prompt, reply or error matches rawQuery.
// distinct returns the number of traces found for this page, and the search may stop
// once it reaches want. sinceNs is the oldest time searched, or 0 when the search
// reached the start of the period. answered is false when the index could not be
// used, as for a query without words.
func (s *TraceStore) searchIndexedSpans(ctx context.Context, rawQuery string, f spanScanFilter, want int, distinct func() int, visit func(*SpanRecord)) (matched int, sinceNs int64, answered bool, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return 0, 0, false, errors.New("traces: store is closed")
	}
	hasWord := strings.ContainsFunc(rawQuery, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) })
	if !s.bm25Enabled || !f.needPayloads || !hasWord {
		return 0, 0, false, nil
	}
	if cs := f.scope; cs != nil && (len(cs.allowedRepos) > 0 || len(cs.aclGroups) > 0 || (cs.tenantID != "" && !s.opts.EnableEngineRLS)) {
		// The index cannot leave out spans this caller may not see. They would
		// decide what is found and how far the search gets.
		return 0, 0, false, nil
	}
	if f.sinceNs > 0 && f.untilNs > 0 && f.sinceNs > f.untilNs {
		return 0, 0, true, nil
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return 0, 0, false, err
	}
	defer reader.Close()

	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	var rawBuf, scratch []byte
	var rec SpanRecord
	read := func(id []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		doc, buf, found, err := reader.GetIntoJSONContext(rlsCtx, id, rawBuf)
		rawBuf = buf
		if err != nil || !found || len(doc) == 0 {
			return err
		}
		if err := decodeSpanMetadataWithScratch(doc, &rec, &scratch); err != nil {
			return err
		}
		if f.matchesStructured(&rec) {
			matched++
			visit(&rec)
		}
		return nil
	}

	opts := collections.TextSearchOptions{
		IndexName:      SpanTextIndexName,
		Query:          rawQuery,
		Operator:       collections.TextSearchOperatorAND,
		TopK:           rareWordMatches,
		CandidateLimit: rareWordMatches,
		ResultMode:     collections.TextSearchResultModeScoreOnly,
	}
	var rare collections.TextSearchResponse
	if s.opts.EnableEngineRLS {
		rare, err = col.SearchTextContext(rlsCtx, opts)
	} else {
		rare, err = col.SearchText(opts)
	}
	if err == nil && len(rare.Results) < rareWordMatches {
		for _, hit := range rare.Results {
			if err := read(hit.DocumentID); err != nil {
				return matched, 0, false, err
			}
		}
		return matched, 0, true, nil
	}

	// The word is common, or the query has no searchable word. In the second case
	// every slice fails too, and the caller falls back.
	newest := f.untilNs
	if newest <= 0 {
		newest = time.Now().UnixNano()
	}
	oldest := max(f.sinceNs, 0)
	if newest < oldest {
		return 0, 0, true, nil
	}
	end := newest
	reached := int64(0) // everything from here on was searched
	width := int64(textSliceFirst)
	crowded := int64(-1) // a slice from end back to here had too many matches
	steps := 0
	for tries := 0; tries < textSliceTries && steps < textSliceBudget; tries++ {
		if err := ctx.Err(); err != nil {
			return matched, reached, false, err
		}
		start := max(end-width, oldest)
		topK := textSliceMatches
		if start == end {
			topK = textSliceSpans // one instant cannot be split further
		}
		bounds := collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: startNsDesc(end), Inclusive: true},
			Upper: collections.IndexRangeBound{Value: startNsDesc(start), Inclusive: true},
		}
		if end == newest && f.untilNs <= 0 {
			bounds.Lower = collections.IndexRangeBound{Unbounded: true} // clocks can run ahead
		}
		res, err := col.SearchHybrid(collections.HybridSearchOptions{
			Context: rlsCtx,
			TopK:    topK,
			Text: &collections.HybridTextQuery{
				IndexName:      SpanTextIndexName,
				Query:          rawQuery,
				Operator:       collections.TextSearchOperatorAND,
				CandidateLimit: textSliceSpans,
			},
			ScalarFilter:         &collections.HybridScalarFilter{IndexName: "start_ns_desc", Range: &bounds},
			ScalarFilterStrategy: collections.HybridScalarFilterStrategyPrefilter,
			ResultMode:           collections.HybridResultModeScoreOnly,
		})
		if errors.Is(err, collections.ErrHybridSearchStaleIndex) {
			continue // a write got in between; try again
		}
		if (err != nil || len(res.Results) >= topK) && end > start {
			// Only the best-ranked matches came back, or too many spans were covered.
			crowded, width = start, (end-start)/textSliceShrink
			continue
		}
		if err != nil {
			break
		}
		for _, hit := range res.Results {
			if err := read(hit.ID); err != nil {
				return matched, reached, false, err
			}
		}
		reached = start
		if start <= oldest {
			return matched, 0, true, nil
		}
		if distinct() >= want {
			break
		}
		end = start - 1
		grow := int64(max(min(textSliceMatches/2/(len(res.Results)+1), textSliceMaxGrow), 1))
		width = min(max(width, 1), (end-oldest)/grow+1) * grow // cannot overflow
		if end > crowded && crowded >= 0 {
			width = min(width, (end-crowded)/2) // close in on the crowd
		} else {
			crowded = -1
			steps++
		}
	}
	return matched, reached, reached > 0, nil
}

// matchSnippet returns the text around the first match of query in rec, and the
// field it is from. Without a match of the whole query it looks for its first word.
func matchSnippet(rec *SpanRecord, query string) (field, snippet string) {
	fields := [...]struct{ name, text string }{
		{"error", rec.ErrorMessage}, {"reply", rec.OutputText}, {"prompt", rec.InputText},
		{"tool arguments", rec.ToolArgsJSON}, {"tool result", rec.ToolResultText}, {"attributes", rec.AttributesJSON},
	}
	needles := []string{strings.TrimSpace(query)}
	if words := strings.Fields(query); len(words) > 1 {
		needles = append(needles, words[0])
	}
	for _, needle := range needles {
		if needle == "" {
			continue
		}
		for _, fl := range fields {
			if at := indexFold(fl.text, needle); at >= 0 {
				return fl.name, clipAround(fl.text, at)
			}
		}
	}
	return "", ""
}

// indexFold is a case-insensitive strings.Index whose result is an offset in s.
func indexFold(s, needle string) int {
	low := strings.ToLower(s)
	at := strings.Index(low, strings.ToLower(needle))
	if at <= 0 || len(low) == len(s) {
		return at
	}
	// Lowering changed the length of some letters.
	lowAt := 0
	for i, r := range s {
		if lowAt >= at {
			return i
		}
		lowAt += utf8.RuneLen(unicode.ToLower(r))
	}
	return -1
}

func clipAround(s string, at int) string {
	from, to := max(at-snippetBefore, 0), min(max(at-snippetBefore, 0)+snippetMax, len(s))
	for from > 0 && !utf8.RuneStart(s[from]) {
		from--
	}
	for to < len(s) && !utf8.RuneStart(s[to]) {
		to--
	}
	out := strings.Join(strings.Fields(s[from:to]), " ")
	if from > 0 {
		out = "…" + out
	}
	if to < len(s) {
		out += "…"
	}
	return out
}
