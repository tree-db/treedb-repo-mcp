package traces

import (
	"context"
	"errors"
	"strings"
	"time"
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
	textSliceBudget     = 16        // index lookups per search
	textSliceFirst      = time.Hour
	textSliceMin        = time.Second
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
	// older matches. It is empty when there is nothing older to search.
	OlderUntil string `json:"older_until,omitempty"`
	// RecentSpans is how many of the newest spans were read for a match in any
	// field, such as tool arguments and IDs, which the index does not hold.
	RecentSpans int `json:"recent_spans,omitempty"`
}

func searchCursor(untilNs int64) string {
	return time.Unix(0, untilNs).UTC().Format(time.RFC3339Nano)
}

// searchIndexedSpans visits spans whose prompt, reply or error matches rawQuery.
// distinct returns the number of traces visited so far, and the search may stop
// once it reaches want. used is false when the index cannot answer or found
// nothing, and then no span was visited.
func (s *TraceStore) searchIndexedSpans(ctx context.Context, rawQuery string, f spanScanFilter, want int, distinct func() int, visit func(*SpanRecord)) (matched int, sinceNs int64, used bool, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return 0, 0, false, errors.New("traces: store is closed")
	}
	if !s.bm25Enabled || !f.needPayloads {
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
				return matched, 0, matched > 0, err
			}
		}
		return matched, 0, matched > 0, nil
	}

	// The word is common, or the query has no searchable word. In the second case
	// every slice fails too, and the caller falls back.
	newest := f.untilNs
	if newest <= 0 {
		newest = time.Now().UnixNano()
	}
	oldest := max(f.sinceNs, 0)
	end := newest
	reached := int64(0) // everything from here on was searched
	width := int64(textSliceFirst)
	for lookups := 0; lookups < textSliceBudget; lookups++ {
		if err := ctx.Err(); err != nil {
			return matched, reached, reached > 0, err
		}
		start := max(end-width, oldest)
		bounds := collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: startNsDesc(end), Inclusive: true},
			Upper: collections.IndexRangeBound{Value: startNsDesc(start), Inclusive: true},
		}
		if end == newest && f.untilNs <= 0 {
			bounds.Lower = collections.IndexRangeBound{Unbounded: true} // clocks can run ahead
		}
		res, err := col.SearchHybrid(collections.HybridSearchOptions{
			Context: rlsCtx,
			TopK:    textSliceMatches,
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
		if (err != nil || len(res.Results) >= textSliceMatches) && end-start > int64(textSliceMin) {
			// Too much for one lookup, or a write moved the snapshot: take a smaller slice.
			width = max((end-start)/4, int64(textSliceMin))
			continue
		}
		if err != nil {
			break
		}
		for _, hit := range res.Results {
			if err := read(hit.ID); err != nil {
				return matched, reached, reached > 0 || matched > 0, err
			}
		}
		reached = start
		if start <= oldest {
			return matched, 0, matched > 0, nil
		}
		if distinct() >= want {
			break
		}
		end = start - 1
		if len(res.Results) < textSliceMatches/4 {
			width *= 4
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
	if len(low) != len(s) {
		return strings.Index(s, needle) // lowering changed the offsets
	}
	return strings.Index(low, strings.ToLower(needle))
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
