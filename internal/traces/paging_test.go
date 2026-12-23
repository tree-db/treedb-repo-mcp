package traces

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// Following older_until must lead to every trace once, newest first, however little
// one request may read.
func TestListTraces_OlderPagesReachEveryTrace(t *testing.T) {
	for _, engineRLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("engine RLS %v", engineRLS), func(t *testing.T) { testOlderPages(t, TraceStoreOptions{EnableEngineRLS: engineRLS}) })
	}
}

func testOlderPages(t *testing.T, opts TraceStoreOptions) {
	ctx := context.Background()
	now := time.Now().UnixNano()
	const n = 300
	var spans []SpanRecord
	latest := make(map[string]int64)
	add := func(trace string, i int, rec SpanRecord) {
		rec.TraceID, rec.SpanID = trace, fmt.Sprintf("%s-%d", trace, i)
		latest[trace] = max(latest[trace], rec.StartNs)
		spans = append(spans, rec)
	}
	for i := range n {
		at := now - int64(i/3)*int64(time.Minute) // three at a time start together
		rec := SpanRecord{SessionID: fmt.Sprintf("s%d", i%4), AgentID: "worker", Repo: fmt.Sprintf("example/%d", i%2), TenantID: fmt.Sprintf("tenant-%d", i%2), Client: fmt.Sprintf("c%d", i%5), OpName: "chat", Status: "ok"}
		if i%7 == 0 {
			rec.OpName = "auth" // shows no work
		}
		spansOf := 1 + i%3
		if i%50 == 1 {
			spansOf = 40 // goes on over many pages
		}
		for j := range spansOf {
			rec.StartNs = at - int64(j)*int64(2*time.Minute)
			add(fmt.Sprintf("t%03d", (i*37)%n), j, rec)
		}
	}
	ts := findTestStore(t, spans, opts)
	all := func(q ListTracesQuery) (ids []string) {
		seen := make(map[string]bool)
		for i := range spans {
			sp := &spans[i]
			if !seen[sp.TraceID] && (q.Client == "" || sp.Client == q.Client) && (q.SessionID == "" || sp.SessionID == q.SessionID) &&
				(q.Scope == nil || sp.TenantID == "tenant-1") && (!q.HideInternal || spanShowsWork(sp)) {
				seen[sp.TraceID] = true
				ids = append(ids, sp.TraceID)
			}
		}
		return ids
	}
	check := func(name string, q ListTracesQuery) {
		t.Helper()
		want := all(q)
		seen := make(map[string]bool)
		last := now + 1
		for page := 0; ; page++ {
			if page > 4*n {
				t.Fatalf("%s: no end", name)
			}
			res, err := ts.ListTraces(ctx, q)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, tr := range res.Traces {
				if seen[tr.TraceID] {
					continue
				}
				seen[tr.TraceID] = true
				if tr.LatestStartNs != latest[tr.TraceID] || (q.MaxScanSpans == 0 && tr.LatestStartNs > last) {
					t.Errorf("%s: %s on page %d is not in its place", name, tr.TraceID, page)
				}
				last = tr.LatestStartNs
			}
			if res.OlderUntil == "" {
				break
			}
			until, err := time.Parse(time.RFC3339Nano, res.OlderUntil)
			if err != nil {
				t.Fatal(err)
			}
			if q.UntilNs > 0 && until.UnixNano() == q.UntilNs && res.OlderAfter <= q.AfterTraceID {
				t.Fatalf("%s: page %d leads to itself", name, page)
			}
			q.UntilNs, q.AfterTraceID = until.UnixNano(), res.OlderAfter
		}
		for _, id := range want {
			if !seen[id] {
				t.Errorf("%s: %s is on no page", name, id)
			}
		}
		if len(seen) != len(want) {
			t.Errorf("%s: %d traces, want %d", name, len(seen), len(want))
		}
	}
	run := func(kind string) {
		since := now - int64(24*time.Hour)
		for name, q := range map[string]ListTracesQuery{
			"all":     {},
			"work":    {HideInternal: true},
			"client":  {Client: "c1", HideInternal: true},
			"session": {SessionID: "s2"},
			"scope":   {Scope: &SecurityContext{AllowedRepos: []string{"example/1"}}, HideInternal: true},
			"tenant":  {Scope: &SecurityContext{TenantID: "tenant-1"}, HideInternal: true},
			"both":    {Scope: &SecurityContext{TenantID: "tenant-1"}, SessionID: "s1"},
		} {
			q.SinceNs = since
			for _, limit := range []int{2, 7, 50} {
				q.Limit = limit
				q.MaxScanSpans = 0
				check(fmt.Sprintf("%s %s limit %d", kind, name, limit), q)
				q.MaxScanSpans = 60
				check(fmt.Sprintf("%s %s limit %d, short scan", kind, name, limit), q)
			}
		}
	}
	run("scan")
	ts.StartSummaries()
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := ts.WaitSummariesReady(wait); err != nil {
		t.Fatal(err)
	}
	run("summaries")

	res, err := ts.ListTraces(ctx, ListTracesQuery{SinceNs: now - int64(24*time.Hour), Limit: MaxTraceLimit})
	if err != nil || len(res.Traces) != n || res.OlderUntil != "" || res.HasMore {
		t.Errorf("a complete list: %d traces, older %q (%v)", len(res.Traces), res.OlderUntil, err)
	}
	if !slices.IsSortedFunc(res.Traces, func(a, b TraceSummary) int { return int(b.LatestStartNs/1e9 - a.LatestStartNs/1e9) }) {
		t.Error("not sorted")
	}
}

// The work of a trace can be in spans that the filter leaves out, and finding it takes
// more reading. Whatever one request can read, each such trace must be on some page.
func TestListTraces_OlderPagesReachTracesWithHiddenWork(t *testing.T) {
	const n = 40
	now := time.Now().UnixNano()
	for name, tc := range map[string]struct {
		workAt time.Duration // of the hidden span, from the listed one
		plain  int           // more listed spans without work, later than the work
	}{
		"older":           {-time.Second, 0},
		"newer":           {time.Second, 0},
		"on another page": {10 * time.Minute, 0},
		"many steps":      {-time.Second, 5},
	} {
		var spans []SpanRecord
		for i := range n {
			id := fmt.Sprintf("t%02d", (i*7)%n)
			at := now - int64(time.Hour) - int64(i/3)*int64(time.Minute) // three at a time
			for j := range 1 + tc.plain {
				spans = append(spans, SpanRecord{TraceID: id, SpanID: fmt.Sprintf("%s-%d", id, j), Client: "one", OpName: "auth", Status: "ok", StartNs: at - int64(j)})
			}
			spans = append(spans, SpanRecord{TraceID: id, SpanID: id + "-work", Client: "two", OpName: "chat", Status: "ok", StartNs: at + int64(tc.workAt)})
			// Shows its work, and has its place after the others of the same time.
			spans = append(spans, SpanRecord{TraceID: "y" + id, SpanID: id + "-y", Client: "one", OpName: "chat", Status: "ok", StartNs: at})
			// Shows no work at all, so it must not take the place of others.
			spans = append(spans, SpanRecord{TraceID: "x" + id, SpanID: id + "-x", Client: "one", OpName: "auth", Status: "ok", StartNs: at})
		}
		ts := findTestStore(t, spans)
		for _, limit := range []int{1, 3, 50} {
			for _, maxScan := range []int{0, 10, 11, 50, 51, 52, 53, 100, 101, 130} {
				q := ListTracesQuery{Client: "one", HideInternal: true, SinceNs: now - int64(24*time.Hour), Limit: limit, MaxScanSpans: maxScan}
				seen := make(map[string]bool)
				for page := 0; ; page++ {
					if page > 20*n {
						t.Fatalf("%s, limit %d, scan %d: no end", name, limit, maxScan)
					}
					res, err := ts.ListTraces(context.Background(), q)
					if err != nil {
						t.Fatal(err)
					}
					for _, tr := range res.Traces {
						if tr.TraceID[0] != 'x' {
							seen[tr.TraceID] = true
						} else if maxScan == 0 || maxScan > 50 {
							t.Errorf("%s, limit %d, scan %d: %s shows no work", name, limit, maxScan, tr.TraceID)
						}
					}
					if res.OlderUntil == "" {
						break
					}
					until, err := time.Parse(time.RFC3339Nano, res.OlderUntil)
					if err != nil {
						t.Fatal(err)
					}
					q.UntilNs, q.AfterTraceID = until.UnixNano(), res.OlderAfter
				}
				if len(seen) != 2*n {
					t.Errorf("%s, limit %d, scan %d: %d traces, want %d", name, limit, maxScan, len(seen), 2*n)
				}
			}
		}
	}
}

// Few spans of a long session match, so one request stops and the next goes on.
func TestListTraces_OlderPagesOfLongSession(t *testing.T) {
	now := time.Now().UnixNano()
	var spans []SpanRecord
	want := 0
	for i := range 1500 {
		rec := SpanRecord{TraceID: fmt.Sprintf("t%04d", i), SpanID: "a", SessionID: "s", OpName: "chat", Status: "ok", StartNs: now - int64(i)*int64(time.Second)}
		if i%300 == 299 {
			rec.Status = "error"
			want++
		}
		spans = append(spans, rec)
	}
	ts := findTestStore(t, spans)
	q := ListTracesQuery{SessionID: "s", Status: "error", SinceNs: now - int64(24*time.Hour), MaxScanSpans: 20}
	got, pages := 0, 0
	for ; pages < 100; pages++ {
		res, err := ts.ListTraces(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if res.ScannedSpans > 100 {
			t.Fatalf("read %d spans", res.ScannedSpans)
		}
		got += len(res.Traces)
		if res.OlderUntil == "" {
			break
		}
		until, _ := time.Parse(time.RFC3339Nano, res.OlderUntil)
		q.UntilNs, q.AfterTraceID = until.UnixNano(), res.OlderAfter
	}
	if got != want || pages < 5 {
		t.Errorf("%d traces on %d pages, want %d on several", got, pages+1, want)
	}
}
