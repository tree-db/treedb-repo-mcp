package search

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// w25ReferenceFindBestMatchAnchor mirrors the pre-W25 AnalyzeTextWithOptions
// implementation of findBestMatchAnchor for exact parity verification.
func w25ReferenceFindBestMatchAnchor(body string, spans []lineSpan, query string, spec store.TextAnalyzerSpec, maxRunes int, collectTerms bool) (int, int, bool, []string) {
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

// w25ReferenceFindTokenizedPhraseSpan mirrors the pre-W25
// AnalyzeTextWithOptions implementation of findTokenizedPhraseSpan.
func w25ReferenceFindTokenizedPhraseSpan(text string, queryTokens []collections.TextToken, slop int, analyzer collections.TextAnalyzer, analyzerOpts *collections.TextAnalyzerOptions) (int, int, bool) {
	if len(queryTokens) == 0 || text == "" {
		return 0, 0, false
	}
	if slop < 0 {
		slop = 0
	}
	docTokens, err := collections.AnalyzeTextWithOptions(analyzer, analyzerOpts, text)
	if err != nil || len(docTokens) < len(queryTokens) {
		return 0, 0, false
	}
	if len(queryTokens) == 1 {
		want := queryTokens[0].Term
		for _, dt := range docTokens {
			if dt.Term == want {
				return dt.StartOffset, dt.EndOffset, true
			}
		}
		return 0, 0, false
	}
	first := queryTokens[0].Term
	steps := 0
	for i := 0; i < len(docTokens); i++ {
		if steps >= phrasePositionMatchBudget {
			break
		}
		if docTokens[i].Term != first {
			continue
		}
		if endOffset, matched := matchPhraseFrom(docTokens, i, queryTokens, 1, 0, slop, &steps); matched {
			return docTokens[i].StartOffset, endOffset, true
		}
	}
	return 0, 0, false
}

func w25SampleGoFile(numFuncs int) string {
	var b strings.Builder
	b.Grow(numFuncs * 140)
	b.WriteString("package engine\n\nimport (\n\t\"context\"\n\t\"fmt\"\n)\n\n")
	for i := 0; i < numFuncs; i++ {
		fmt.Fprintf(&b, "// workerHandler%03d processes batch items and updates metrics.\n", i)
		fmt.Fprintf(&b, "func workerHandler%03d(ctx context.Context, shard int, payload []byte) error {\n", i)
		fmt.Fprintf(&b, "\tif shard < 0 || len(payload) == 0 {\n\t\treturn fmt.Errorf(\"invalid shard %%d\", shard)\n\t}\n")
		if i == numFuncs/2 {
			b.WriteString("\t// Special checkpoint flush with café ☕ unicode and shrinkFolioList anchor.\n")
			b.WriteString("\treclaimed := shrinkFolioList(ctx, shard, payload)\n")
			b.WriteString("\treturn commitWriteBatchDurable(ctx, reclaimed, shard)\n")
		} else if i == numFuncs-2 {
			b.WriteString("\t// Late cluster: commitWriteBatchDurable alpha beta gamma delta epsilon zeta eta theta iota.\n")
			b.WriteString("\treturn dispatchShardRecord(ctx, shard, payload)\n")
		} else {
			fmt.Fprintf(&b, "\treturn dispatchShardRecord(ctx, shard+%d, payload)\n", i%7)
		}
		b.WriteString("}\n\n")
	}
	return b.String()
}

func TestW25FindBestMatchAnchorParity(t *testing.T) {
	body := w25SampleGoFile(80)
	spans := splitLineSpans(body)
	specs := []store.TextAnalyzerSpec{
		{Analyzer: collections.TextAnalyzerCode},
		{Analyzer: store.TextAnalyzer, Options: &collections.TextAnalyzerOptions{Stemmer: "english"}},
	}
	queries := []string{
		"shrinkFolioList reclaimed",
		"commitWriteBatchDurable shrinkFolioList",
		"dispatchShardRecord invalid",
		"nonexistentTermXYZ neverMatches",
		"commitWriteBatchDurable",
		"   ",
		"café unicode shrinkFolioList",
	}
	for _, spec := range specs {
		for _, q := range queries {
			for _, collect := range []bool{false, true} {
				for _, maxRunes := range []int{80, 240, 600} {
					gotS, gotE, gotOK, gotTerms := findBestMatchAnchor(body, spans, q, spec, maxRunes, collect)
					wantS, wantE, wantOK, wantTerms := w25ReferenceFindBestMatchAnchor(body, spans, q, spec, maxRunes, collect)
					if gotS != wantS || gotE != wantE || gotOK != wantOK || !reflect.DeepEqual(gotTerms, wantTerms) {
						t.Fatalf("parity mismatch analyzer=%s query=%q collect=%v maxRunes=%d:\ngot:  (%d, %d, %v, %v)\nwant: (%d, %d, %v, %v)",
							spec.Analyzer, q, collect, maxRunes,
							gotS, gotE, gotOK, gotTerms,
							wantS, wantE, wantOK, wantTerms)
					}
				}
			}
		}
	}
}

func TestW25FindTokenizedPhraseSpanParity(t *testing.T) {
	body := w25SampleGoFile(60)
	// Add a repeated-term phrase section to exercise backtracking and slop.
	body += "\n// alpha alpha beta alpha gamma beta alpha alpha beta\n"

	analyzers := []struct {
		name string
		a    collections.TextAnalyzer
		opts *collections.TextAnalyzerOptions
	}{
		{name: "code", a: collections.TextAnalyzerCode},
		{name: "simple_stem", a: store.TextAnalyzer, opts: &collections.TextAnalyzerOptions{Stemmer: "english"}},
	}
	phrases := []string{
		"shrinkFolioList",                                        // 1-token hit
		"definitelyMissingSingleToken",                           // 1-token miss
		"commitWriteBatchDurable ctx reclaimed",                  // multi-token slop=0
		"shrinkFolioList payload",                                // multi-token requires slop>0
		"alpha alpha beta",                                       // repeated-term phrase
		"alpha beta alpha",                                       // repeated-term phrase
		"alpha beta gamma delta epsilon zeta eta theta iota",     // >8 tokens (map path)
		"commitWriteBatchDurable alpha gamma epsilon eta iota",   // >8? 6 tokens with gaps
		"missingFirstWord shrinkFolioList",                       // multi-token miss
		"alpha beta gamma delta epsilon zeta eta theta missing9", // >8 tokens miss
	}
	for _, an := range analyzers {
		for _, phrase := range phrases {
			qToks, err := collections.AnalyzeTextWithOptions(an.a, an.opts, phrase)
			if err != nil {
				t.Fatalf("analyze query %q (%s): %v", phrase, an.name, err)
			}
			for _, slop := range []int{-1, 0, 1, 3, 6} {
				gotS, gotE, gotOK := findTokenizedPhraseSpan(body, qToks, slop, an.a, an.opts)
				wantS, wantE, wantOK := w25ReferenceFindTokenizedPhraseSpan(body, qToks, slop, an.a, an.opts)
				if gotS != wantS || gotE != wantE || gotOK != wantOK {
					t.Fatalf("phrase span parity mismatch analyzer=%s phrase=%q slop=%d:\ngot:  (%d, %d, %v)\nwant: (%d, %d, %v)",
						an.name, phrase, slop, gotS, gotE, gotOK, wantS, wantE, wantOK)
				}
			}
		}
	}
}

func TestW25FindTokenizedPhraseSpanBudgetParity(t *testing.T) {
	// Exercise phrasePositionMatchBudget accounting with filtered-out tokens
	// on BOTH the linear filter branch (<=8 query tokens) and map branch (>8).
	cases := []struct {
		name   string
		text   string
		phrase string
		slop   int
	}{
		{
			name:   "linear_coderabbit_repro",
			text:   strings.Repeat("a x ", 374) + "a\na\nb",
			phrase: "a a b",
			slop:   3,
		},
		{
			name:   "linear_just_under_budget",
			text:   strings.Repeat("a x ", 340) + "a\na\nb",
			phrase: "a a b",
			slop:   3,
		},
		{
			name:   "linear_trailing_filtered_tokens",
			text:   strings.Repeat("a x y ", 300) + "a\na\nb",
			phrase: "a a b",
			slop:   3,
		},
		{
			name:   "map_branch_exhausts_budget",
			text:   strings.Repeat("a x ", 380) + "a a b c d e f g h",
			phrase: "a a b c d e f g h",
			slop:   3,
		},
		{
			name:   "map_branch_just_under_budget",
			text:   strings.Repeat("a x ", 300) + "a a b c d e f g h",
			phrase: "a a b c d e f g h",
			slop:   3,
		},
		{
			name:   "large_gap_does_not_overcharge",
			text:   strings.Repeat("a ", 1) + strings.Repeat("x ", 5000) + "a a b",
			phrase: "a a b",
			slop:   3,
		},
		{
			name:   "codex_remaining_slop_window_after_retained_token",
			text:   strings.Repeat("a a "+strings.Repeat("x ", 20), 170) + "a\nb",
			phrase: "a b",
			slop:   10,
		},
		{
			name:   "codex_remaining_slop_window_exhausts_budget",
			text:   strings.Repeat("a a "+strings.Repeat("x ", 20), 172) + "a\nb",
			phrase: "a b",
			slop:   10,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qToks, err := collections.AnalyzeTextWithOptions(collections.TextAnalyzerCode, nil, tc.phrase)
			if err != nil {
				t.Fatalf("analyze query %q: %v", tc.phrase, err)
			}
			gotS, gotE, gotOK := findTokenizedPhraseSpan(tc.text, qToks, tc.slop, collections.TextAnalyzerCode, nil)
			wantS, wantE, wantOK := w25ReferenceFindTokenizedPhraseSpan(tc.text, qToks, tc.slop, collections.TextAnalyzerCode, nil)
			if gotS != wantS || gotE != wantE || gotOK != wantOK {
				t.Fatalf("budget parity mismatch %s:\ngot:  (%d, %d, %v)\nwant: (%d, %d, %v)",
					tc.name, gotS, gotE, gotOK, wantS, wantE, wantOK)
			}
		})
	}
}

func w25SetupNativeCallerStore(tb testing.TB, numNonTest, numTest int) (*store.Store, *Engine) {
	tb.Helper()
	repoDir := tb.TempDir()
	dataDir := tb.TempDir()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		tb.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		tb.Fatalf("store.Open: %v", err)
	}
	tb.Cleanup(func() { _ = st.Close() })

	updates := make(map[string][]store.NativeCodeGraphEdge, 16)
	for i := 0; i < numNonTest; i++ {
		path := fmt.Sprintf("pkg/worker_%02d.go", i%10)
		parent := "file:" + path
		calleeQual := "Store.Commit"
		if i%3 == 0 {
			calleeQual = "Commit" // bare call
		}
		ed := store.NativeCodeGraphEdge{
			CallerName:          fmt.Sprintf("Handle%03d", i),
			CallerLower:         fmt.Sprintf("handle%03d", i),
			CallerQualifiedName: fmt.Sprintf("Service.Handle%03d", i),
			CallerKind:          "method",
			CallerStartLine:     10 + i,
			CallerEndLine:       20 + i,
			CalleeName:          "Commit",
			CalleeLower:         "commit",
			CalleeQualifiedName: calleeQual,
			Lang:                "go",
			Path:                path,
			TopDir:              "pkg",
			ParentID:            parent,
			Line:                15 + i,
			IsTest:              false,
			Snippet:             "s.Commit()",
		}
		updates[parent] = append(updates[parent], ed)
		if i%5 == 0 {
			// Intentional duplicate edge to exercise dedupKey suppression.
			updates[parent] = append(updates[parent], ed)
		}
	}
	for i := 0; i < numTest; i++ {
		path := fmt.Sprintf("pkg/worker_%02d_test.go", i%6)
		parent := "file:" + path
		ed := store.NativeCodeGraphEdge{
			CallerName:          fmt.Sprintf("TestHandle%03d", i),
			CallerLower:         fmt.Sprintf("testhandle%03d", i),
			CallerQualifiedName: fmt.Sprintf("TestHandle%03d", i),
			CallerKind:          "func",
			CallerStartLine:     10 + i,
			CallerEndLine:       25 + i,
			CalleeName:          "Commit",
			CalleeLower:         "commit",
			CalleeQualifiedName: "Store.Commit",
			Lang:                "go",
			Path:                path,
			TopDir:              "pkg",
			ParentID:            parent,
			Line:                18 + i,
			IsTest:              true,
			Snippet:             "st.Commit()",
		}
		updates[parent] = append(updates[parent], ed)
	}
	if err := st.ReplaceFileCodeGraphEdgesBatch(updates, nil, nil); err != nil {
		tb.Fatalf("ReplaceFileCodeGraphEdgesBatch: %v", err)
	}
	return st, NewEngine(st)
}

func TestW25LookupCallersDedupAndOrderParity(t *testing.T) {
	st, eng := w25SetupNativeCallerStore(t, 120, 40)
	nv, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer func() { _ = nv.Close() }()

	ctx := context.Background()
	eqcBase := &edgeQueryCtx{nativeView: nv}
	wantAll, err := eng.lookupCallers(ctx, "Store.Commit", true, 0, eqcBase)
	if err != nil {
		t.Fatalf("lookupCallers(includeTests=true): %v", err)
	}
	if len(wantAll) != 160 {
		t.Fatalf("expected 160 deduped callers, got %d", len(wantAll))
	}
	if cap(wantAll) != len(wantAll) {
		t.Fatalf("expected exact-sized out slice (cap==len==%d), got cap=%d", len(wantAll), cap(wantAll))
	}
	// Verify ordering invariants: non-test before test, exact qualified before bare, then Path/Line.
	for i := 1; i < len(wantAll); i++ {
		prev, cur := wantAll[i-1], wantAll[i]
		if prev.IsTest && !cur.IsTest {
			t.Fatalf("test caller at %d preceded non-test caller at %d", i-1, i)
		}
		if prev.IsTest == cur.IsTest {
			pExact := strings.EqualFold(prev.CalleeQualifiedName, "Store.Commit")
			cExact := strings.EqualFold(cur.CalleeQualifiedName, "Store.Commit")
			if !pExact && cExact {
				t.Fatalf("bare match at %d preceded exact match at %d", i-1, i)
			}
			if pExact == cExact {
				if prev.Path > cur.Path || (prev.Path == cur.Path && prev.Line > cur.Line) {
					t.Fatalf("unsorted path/line at %d..%d: (%s:%d) > (%s:%d)", i-1, i, prev.Path, prev.Line, cur.Path, cur.Line)
				}
			}
		}
	}

	// Concurrent calls must return identical, unaliased slices under -race.
	const goroutines = 8
	const iters = 16
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				eqc := &edgeQueryCtx{nativeView: nv}
				got, err := eng.lookupCallers(ctx, "Store.Commit", true, 0, eqc)
				if err != nil {
					errCh <- err
					return
				}
				if !reflect.DeepEqual(got, wantAll) {
					errCh <- fmt.Errorf("concurrent lookupCallers mismatch: len=%d want=%d", len(got), len(wantAll))
					return
				}
				if cap(got) != len(got) {
					errCh <- fmt.Errorf("expected exact-sized slice cap=%d == len=%d", cap(got), len(got))
					return
				}
				// Mutate returned slice to prove it is never aliased to pooled staging memory.
				got[0].CallerName = "MUTATED"
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func BenchmarkW25FindBestMatchAnchor(b *testing.B) {
	body := w25SampleGoFile(120)
	spans := splitLineSpans(body)
	spec := store.TextAnalyzerSpec{Analyzer: collections.TextAnalyzerCode}
	query := "shrinkFolioList commitWriteBatchDurable"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s, e, ok, _ := findBestMatchAnchor(body, spans, query, spec, 240, true)
		if !ok || e <= s {
			b.Fatalf("expected match, got (%d, %d, %v)", s, e, ok)
		}
	}
}

func BenchmarkW25FindTokenizedPhraseSpan(b *testing.B) {
	body := w25SampleGoFile(120)
	q1, err := collections.AnalyzeTextWithOptions(collections.TextAnalyzerCode, nil, "shrinkFolioList")
	if err != nil {
		b.Fatal(err)
	}
	q3, err := collections.AnalyzeTextWithOptions(collections.TextAnalyzerCode, nil, "commitWriteBatchDurable ctx reclaimed")
	if err != nil {
		b.Fatal(err)
	}

	b.Run("1Token", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			s, e, ok := findTokenizedPhraseSpan(body, q1, 0, collections.TextAnalyzerCode, nil)
			if !ok || e <= s {
				b.Fatalf("expected match, got (%d, %d, %v)", s, e, ok)
			}
		}
	})

	b.Run("MultiToken", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			s, e, ok := findTokenizedPhraseSpan(body, q3, 1, collections.TextAnalyzerCode, nil)
			if !ok || e <= s {
				b.Fatalf("expected match, got (%d, %d, %v)", s, e, ok)
			}
		}
	})
}

func BenchmarkW25LookupCallers(b *testing.B) {
	st, eng := w25SetupNativeCallerStore(b, 240, 80)
	nv, err := st.AcquireNativeGraphSnapshot()
	if err != nil {
		b.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer func() { _ = nv.Close() }()

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eqc := &edgeQueryCtx{nativeView: nv}
		hits, err := eng.lookupCallers(ctx, "Store.Commit", true, 0, eqc)
		if err != nil || len(hits) != 320 {
			b.Fatalf("unexpected lookupCallers result: len=%d err=%v", len(hits), err)
		}
	}
}
