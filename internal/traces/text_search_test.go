package traces

import (
	"context"
	"fmt"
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
	seen := map[string]bool{}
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
			if seen[tr.TraceID] || (last > 0 && tr.LatestStartNs > last) {
				t.Fatalf("page %d: %s is repeated or out of order", page, tr.TraceID)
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
		q.UntilNs = until.UnixNano()
	}
	if len(seen) != commonTraces {
		t.Fatalf("pages covered %d traces, want %d", len(seen), commonTraces)
	}

	// Another tenant's word is common, but this caller learns nothing from it.
	scoped, err := ts.ListTraces(ctx, ListTracesQuery{Query: "othertenant", Scope: &SecurityContext{TenantID: "tenant-a"}, Snippets: true})
	if err != nil || len(scoped.Traces) != 0 || scoped.TotalTraces != 0 || scoped.ScannedSpans != 0 {
		t.Fatalf("scoped search: %+v err=%v", scoped, err)
	}
	// Payload text is neither searched nor quoted for a redacted caller.
	redacted, err := ts.ListTraces(ctx, ListTracesQuery{Query: "commonword", Scope: &SecurityContext{RedactPayloads: true}, Snippets: true})
	if err != nil || len(redacted.Traces) != 0 || redacted.Search.Indexed {
		t.Fatalf("redacted search: %+v err=%v", redacted, err)
	}
	// Nothing matches: the answer says what was read.
	none, err := ts.ListTraces(ctx, ListTracesQuery{Query: "nosuchword"})
	if err != nil || len(none.Traces) != 0 || !none.Search.Indexed || none.Search.SinceNs != 0 || none.Search.RecentSpans == 0 {
		t.Fatalf("no match: %+v err=%v", none.Search, err)
	}
	if _, err := ts.ListTraces(ctx, ListTracesQuery{Query: "!?"}); err != nil {
		t.Fatalf("a query without words must fall back: %v", err)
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
