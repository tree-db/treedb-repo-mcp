package traces

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestListTraces_TextSearchCoversAllTime(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{EnableBM25: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	// One span a minute, two spans per trace. The oldest is more than the scan
	// limit away from the newest.
	const n = DefaultMaxScanSpans + 1000
	base := time.Now().Add(-n * time.Minute)
	at := func(i int) int64 { return base.Add(time.Duration(i) * time.Minute).UnixNano() }
	batch := make([]SpanRecord, 0, 500)
	commonTraces := 0
	for i := range n {
		sp := SpanRecord{TraceID: fmt.Sprintf("t%05d", i/2), SpanID: fmt.Sprintf("s%05d", i), OpName: "chat", Status: "ok", TenantID: "tenant-a", StartNs: at(i), InputText: "step"}
		if i%4 == 0 {
			sp.InputText = "a step with a Commonword in it"
			commonTraces++
		}
		if i == 10 {
			sp.OutputText = "only here: Rareword"
		}
		if i%4 == 1 {
			sp.TenantID, sp.InputText = "tenant-b", "othertenant"
		}
		if batch = append(batch, sp); len(batch) == cap(batch) || i == n-1 {
			if _, err := ts.WriteSpans(ctx, batch); err != nil {
				t.Fatal(err)
			}
			batch = batch[:0]
		}
	}

	rare, err := ts.ListTraces(ctx, ListTracesQuery{Query: "rareword", Snippets: true})
	if err != nil || len(rare.Traces) != 1 || rare.Traces[0].TraceID != "t00005" || !rare.BM25Used {
		t.Fatalf("a match older than the scan limit must be found: %+v err=%v", rare, err)
	}
	if got := rare.Traces[0]; got.MatchField != "reply" || got.MatchSnippet != "only here: Rareword" {
		t.Fatalf("snippet: %q in %q", got.MatchSnippet, got.MatchField)
	}
	if rare.Truncated || rare.Search.SinceNs != 0 || rare.Search.OlderUntil != "" || !rare.Search.Indexed {
		t.Fatalf("a rare word is searched everywhere: %+v", rare.Search)
	}

	// A common word is paged newest first, and the pages leave no gap.
	seen, matches := map[string]bool{}, map[string]bool{}
	q := ListTracesQuery{Query: "commonword", Limit: 500}
	last := int64(0)
	for page := 0; ; page++ {
		res, err := ts.ListTraces(ctx, q)
		if err != nil || page > 40 {
			t.Fatalf("page %d: %v", page, err)
		}
		if page == 0 && (len(res.Traces) != 500 || res.Traces[0].LatestStartNs != at((n-1)/4*4) || !res.BM25Used) {
			t.Fatalf("first page: %d traces, bm25=%v, info=%+v", len(res.Traces), res.BM25Used, res.Search)
		}
		for i := range res.Traces {
			tr := &res.Traces[i]
			// A trace can come back with an older match, but never with the same one.
			if match := fmt.Sprint(tr.TraceID, tr.LatestStartNs); matches[match] || (last > 0 && tr.LatestStartNs > last) {
				t.Fatalf("page %d: %s is repeated or out of order", page, tr.TraceID)
			} else {
				matches[match] = true
			}
			seen[tr.TraceID], last = true, tr.LatestStartNs
		}
		if res.Search.OlderUntil == "" {
			break
		}
		until, err := time.Parse(time.RFC3339Nano, res.Search.OlderUntil)
		if err != nil {
			t.Fatal(err)
		}
		q.UntilNs, q.AfterTraceID = until.UnixNano(), res.Search.OlderAfter
	}
	if len(seen) != commonTraces {
		t.Fatalf("pages covered %d traces, want %d", len(seen), commonTraces)
	}

	// Another tenant's word is common, but this caller learns nothing from it.
	scoped, err := ts.ListTraces(ctx, ListTracesQuery{Query: "othertenant", Scope: &SecurityContext{TenantID: "tenant-a"}, Snippets: true})
	if err != nil || len(scoped.Traces) != 0 || scoped.TotalTraces != 0 || scoped.ScannedSpans != 0 ||
		scoped.Search.Indexed || scoped.Search.SinceNs != 0 || scoped.Search.OlderUntil != "" {
		t.Fatalf("scoped search: %+v err=%v", scoped, err)
	}
	// Whether a word is rare among all callers must make no difference either.
	for _, word := range []string{"rareword", "commonword"} {
		res, err := ts.ListTraces(ctx, ListTracesQuery{Query: word, Scope: &SecurityContext{TenantID: "tenant-a"}})
		if err != nil || res.Search.Indexed || res.Search.RecentSpans == 0 || (word == "rareword") != (len(res.Traces) == 0) {
			t.Fatalf("scoped %q: %d traces, %+v err=%v", word, len(res.Traces), res.Search, err)
		}
	}
	// Payload text is neither searched nor quoted for a redacted caller.
	redacted, err := ts.ListTraces(ctx, ListTracesQuery{Query: "commonword", Scope: &SecurityContext{RedactPayloads: true}, Snippets: true})
	if err != nil || len(redacted.Traces) != 0 || redacted.Search.Indexed {
		t.Fatalf("redacted search: %+v err=%v", redacted, err)
	}
	if res, err := ts.ListTraces(ctx, ListTracesQuery{Query: "commonword", Offset: math.MaxInt}); err != nil || len(res.Traces) != 0 {
		t.Fatalf("a huge offset is past the end: %d traces err=%v", len(res.Traces), err)
	}
	// Nothing matches: the answer says what was read.
	none, err := ts.ListTraces(ctx, ListTracesQuery{Query: "nosuchword"})
	if err != nil || len(none.Traces) != 0 || !none.Search.Indexed || none.Search.SinceNs != 0 || none.Search.RecentSpans == 0 {
		t.Fatalf("no match: %+v err=%v", none.Search, err)
	}
	if res, err := ts.ListTraces(ctx, ListTracesQuery{Query: "!?"}); err != nil || res.Search.Indexed || res.Search.RecentSpans == 0 {
		t.Fatalf("a query without words must fall back to a scan: %+v err=%v", res.Search, err)
	}
}

// Matches that share an instant, or crowd into less than a second, are paged like
// any others, and a match outside the index is found when filters leave nothing in it.
func TestListTraces_TextSearchCrowdedTimes(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{EnableBM25: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	now := time.Now().Add(-time.Minute).UnixNano()
	var spans []SpanRecord
	add := func(id string, startNs int64) {
		spans = append(spans, SpanRecord{TraceID: id, SpanID: "s-" + id, OpName: "chat", Client: "codex", Status: "ok", StartNs: startNs, InputText: "crowdword"})
	}
	for i := range 720 { // not a multiple of the page size
		add(fmt.Sprintf("same%04d", i), now)
		add(fmt.Sprintf("burst%04d", i), now-int64(time.Second)-int64(i)*int64(time.Microsecond))
	}
	add("old", now-int64(48*time.Hour))
	spans = append(spans, SpanRecord{TraceID: "args", SpanID: "s-args", OpName: "execute_tool", Client: "pi", Status: "ok", StartNs: now, ToolArgsJSON: `{"q":"crowdword"}`})
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	q := ListTracesQuery{Query: "crowdword", Limit: 50}
	for page := 0; ; page++ {
		res, err := ts.ListTraces(ctx, q)
		if err != nil || page > 60 {
			t.Fatalf("page %d: %v", page, err)
		}
		if res.Search.OlderUntil != "" && len(res.Traces) != 50 {
			t.Fatalf("page %d has %d traces, although there are more", page, len(res.Traces))
		}
		for i := range res.Traces {
			if seen[res.Traces[i].TraceID] {
				t.Fatalf("page %d repeats %s", page, res.Traces[i].TraceID)
			}
			seen[res.Traces[i].TraceID] = true
		}
		if res.Search.OlderUntil == "" {
			break
		}
		until, err := time.Parse(time.RFC3339Nano, res.Search.OlderUntil)
		if err != nil {
			t.Fatal(err)
		}
		q.UntilNs, q.AfterTraceID = until.UnixNano(), res.Search.OlderAfter
	}
	if len(seen) != 1441 {
		t.Fatalf("pages covered %d traces, want 1441", len(seen))
	}

	res, err := ts.ListTraces(ctx, ListTracesQuery{Query: "crowdword", Client: "pi"})
	if err != nil || len(res.Traces) != 1 || res.Traces[0].TraceID != "args" {
		t.Fatalf("a match in tool arguments must still be found: %+v err=%v", res, err)
	}
}

// Filters can leave nothing of what the index finds. The scan that then looks for
// other matches must stop where the index did, or the next page repeats them.
func TestListTraces_TextSearchFilteredPages(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{EnableBM25: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	now := time.Now().Add(-time.Minute).UnixNano()
	var spans []SpanRecord
	// Closing in on a crowded time takes many tries, so a search does not get past
	// all of these bursts. The scan could read the whole store.
	for burst := range 8 {
		at := now - int64(burst)*int64(10*time.Hour)
		for i := range 600 {
			spans = append(spans, SpanRecord{TraceID: fmt.Sprintf("t%d-%d", burst, i), SpanID: "s", OpName: "chat", Client: "codex", Status: "ok", StartNs: at - int64(i)*int64(time.Microsecond), InputText: "crowdword"})
		}
		spans = append(spans, SpanRecord{TraceID: fmt.Sprintf("args%d", burst), SpanID: "s", OpName: "execute_tool", Client: "pi", Status: "ok", StartNs: at - int64(5*time.Hour), ToolArgsJSON: `{"q":"crowdword"}`})
	}
	for len(spans) > 0 {
		n := min(len(spans), 1000)
		if _, err := ts.WriteSpans(ctx, spans[:n]); err != nil {
			t.Fatal(err)
		}
		spans = spans[n:]
	}
	var got []string
	q := ListTracesQuery{Query: "crowdword", Client: "pi", MaxScanSpans: 10000}
	for page := 0; ; page++ {
		res, err := ts.ListTraces(ctx, q)
		if err != nil || page > 20 {
			t.Fatalf("page %d: %v", page, err)
		}
		if page == 0 && res.Search.SinceNs == 0 {
			t.Fatal("the test needs a search that stops before the end of the period")
		}
		if len(res.Traces) > 0 && res.Traces[len(res.Traces)-1].LatestStartNs < res.Search.SinceNs {
			t.Fatalf("page %d lists a match older than %d", page, res.Search.SinceNs)
		}
		for i := range res.Traces {
			got = append(got, res.Traces[i].TraceID)
		}
		if res.Search.OlderUntil == "" {
			break
		}
		until, err := time.Parse(time.RFC3339Nano, res.Search.OlderUntil)
		if err != nil {
			t.Fatal(err)
		}
		q.UntilNs, q.AfterTraceID = until.UnixNano(), res.Search.OlderAfter
	}
	if want := []string{"args0", "args1", "args2", "args3", "args4", "args5", "args6", "args7"}; !slices.Equal(got, want) {
		t.Fatalf("pages listed %v, want %v", got, want)
	}
}

func TestSearchInfoOlderPage(t *testing.T) {
	all := []TraceSummary{{TraceID: "a", LatestStartNs: 90}, {TraceID: "b", LatestStartNs: 90}, {TraceID: "c", LatestStartNs: 40}}
	for _, tc := range []struct {
		next         int
		sinceNs      int64
		until, after string
	}{
		{1, 50, searchCursor(90), "a"}, // the next trace starts at the same instant
		{2, 0, searchCursor(40), ""},   // everything was searched
		{2, 50, searchCursor(49), ""},  // the next trace is older than what the index covered
		{3, 50, searchCursor(49), ""},
		{3, 0, "", ""},
	} {
		info := TraceSearchInfo{SinceNs: tc.sinceNs}
		if info.setOlder(all, tc.next); info.OlderUntil != tc.until || info.OlderAfter != tc.after {
			t.Errorf("next=%d since=%d: until=%q after=%q", tc.next, tc.sinceNs, info.OlderUntil, info.OlderAfter)
		}
	}
}

func TestMatchSnippet(t *testing.T) {
	long := strings.Repeat("é", 200) + "needle here" + strings.Repeat("ü", 200)
	field, got := matchSnippet(&SpanRecord{InputText: long, ToolArgsJSON: "needle"}, "NEEDLE")
	if field != "prompt" || !strings.Contains(got, "needle here") || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") || strings.ToValidUTF8(got, "?") != got {
		t.Fatalf("%q in %q", got, field)
	}
	if field, got = matchSnippet(&SpanRecord{OutputText: "alpha then beta"}, "alpha beta"); field != "reply" || got != "alpha then beta" {
		t.Fatalf("%q in %q", got, field)
	}
	if field, got = matchSnippet(&SpanRecord{InputText: "x"}, "absent"); field != "" || got != "" {
		t.Fatalf("%q in %q", got, field)
	}
}
