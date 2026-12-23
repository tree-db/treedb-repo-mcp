package traces

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"
)

func traceIDs(list []TraceSummary) []string {
	ids := make([]string, len(list))
	for i := range list {
		ids[i] = list[i].TraceID
	}
	return ids
}

func plumbing(trace string, n int, start int64) SpanRecord {
	return SpanRecord{TraceID: trace, SpanID: fmt.Sprintf("%s-%d", trace, n), OpName: "fs.read_file", Status: "ok", StartNs: start, DurationMs: 1}
}

func TestListTraces_HideInternalBeforeLimit(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	var spans []SpanRecord
	for i := 0; i < 60; i++ {
		spans = append(spans, plumbing(fmt.Sprintf("internal-%02d", i), 0, int64(1000+i)))
	}
	useful := []SpanRecord{
		{OpName: "chat"}, {OpName: "execute_tool"}, {OpName: "x", Model: "m"}, {OpName: "x", CacheReadTokens: 1}, {OpName: "x", Status: "error"}, {OpName: "tool.call", ToolName: "search"}, {OpName: "user_input"},
	}
	for i, sp := range useful {
		sp.TraceID, sp.SpanID, sp.StartNs = fmt.Sprintf("useful-%d", i), "work", int64(100+i)
		if sp.Status == "" {
			sp.Status = "ok"
		}
		spans = append(spans, sp)
	}
	// The newest span of this trace is plumbing; its real work is the oldest span of all.
	spans = append(spans, plumbing("useful-4", 1, 5000))
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatal(err)
	}

	res, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 7, HideInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"useful-4", "useful-6", "useful-5", "useful-3", "useful-2", "useful-1", "useful-0"}
	if got := traceIDs(res.Traces); !reflect.DeepEqual(got, want) || res.HasMore || res.Truncated {
		t.Fatalf("got %v has_more=%v truncated=%v, want %v", got, res.HasMore, res.Truncated, want)
	}
	if res.Traces[0].SpanCount != 2 || res.Traces[0].LatestStartNs != 5000 {
		t.Fatalf("trace must be complete: %+v", res.Traces[0])
	}

	res, err = ts.ListTraces(ctx, ListTracesQuery{Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if res.Traces[0].Internal || !res.Traces[1].Internal || !res.HasMore {
		t.Fatalf("default must list internals and mark them: %+v", res.Traces[:2])
	}

	// A cap that ends the search early is reported.
	res, err = ts.ListTraces(ctx, ListTracesQuery{Limit: 5, HideInternal: true, MaxScanSpans: 10})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated {
		t.Fatalf("scan cap must be reported: %+v", res)
	}
}

// Work in a span that the filter leaves out still counts, but only if the caller
// may see that span.
func TestListTraces_FilterDoesNotHideWork(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	failed := plumbing("mixed", 1, 10)
	failed.Status = "error"
	secret := plumbing("other-tenant", 1, 11)
	secret.Status, secret.TenantID = "error", "tenant-b"
	spans := []SpanRecord{failed, plumbing("mixed", 0, 20), secret, plumbing("other-tenant", 0, 19)}
	for i := 0; i < 8; i++ {
		spans = append(spans, plumbing(fmt.Sprintf("internal-%d", i), 0, int64(30+i)))
	}
	for i := range spans {
		if spans[i].AgentID = "agent-a"; spans[i].TenantID == "" {
			spans[i].TenantID = "tenant-a"
		}
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatal(err)
	}
	scope := &SecurityContext{TenantID: "tenant-a"}
	for _, q := range []ListTracesQuery{{Status: "ok"}, {Status: "ok", Limit: 1}, {Status: "ok", AgentID: "agent-a"}} {
		q.Scope, q.HideInternal = scope, true
		res, err := ts.ListTraces(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if got := traceIDs(res.Traces); !reflect.DeepEqual(got, []string{"mixed"}) || res.Traces[0].SpanCount != 1 {
			t.Fatalf("%+v: got %+v, want the matching span of mixed", q, res.Traces)
		}
	}
	// Ending exactly at the limit is still a complete answer.
	all, err := ts.ListTraces(ctx, ListTracesQuery{Status: "ok", Scope: scope, HideInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	exact, err := ts.ListTraces(ctx, ListTracesQuery{Status: "ok", Scope: scope, HideInternal: true, MaxScanSpans: all.ScannedSpans})
	if err != nil || exact.Truncated || exact.TotalPartial || !reflect.DeepEqual(exact.Traces, all.Traces) {
		t.Fatalf("got %+v err=%v, want a complete answer within %d spans", exact, err, all.ScannedSpans)
	}
	// Checking uses what the scan left of the limit, or a quarter of it if that is more,
	// and says when that ran out.
	short, err := ts.ListTraces(ctx, ListTracesQuery{Status: "ok", Scope: scope, HideInternal: true, MaxScanSpans: 11})
	if err != nil || !short.Truncated || short.ScannedSpans > 12 || len(short.Traces) != 0 || short.OlderUntil == "" {
		t.Fatalf("got %+v err=%v, want a truncated answer within 12 spans", short, err)
	}
	// Without hiding, every row is listed and only its mark is uncertain.
	shown, err := ts.ListTraces(ctx, ListTracesQuery{Status: "ok", Scope: scope, MaxScanSpans: 11})
	if err != nil || shown.Truncated || shown.TotalPartial || len(shown.Traces) != shown.TotalTraces || shown.TotalTraces < 9 {
		t.Fatalf("got %+v err=%v, want a complete list", shown, err)
	}
	// Work before the listed period does not count, whichever way the list is read.
	for _, q := range []ListTracesQuery{{Limit: 1}, {Limit: 1, MaxScanSpans: 1000}, {Status: "ok"}} {
		q.Scope, q.HideInternal, q.SinceNs = scope, true, 15
		if res, err := ts.ListTraces(ctx, q); err != nil || len(res.Traces) != 0 {
			t.Fatalf("%+v: got %+v err=%v, want none", q, res.Traces, err)
		}
	}
	res, err := ts.ListTraces(ctx, ListTracesQuery{Status: "ok", Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range res.Traces {
		if tr.Internal != (tr.TraceID != "mixed") {
			t.Errorf("%s: internal=%v", tr.TraceID, tr.Internal)
		}
	}
}

// The mark needs every span of the trace, so a scan that stopped early leaves it out.
func TestListTraces_PartlyReadTraceIsNotMarked(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	failed := plumbing("mixed", 1, 10)
	failed.Status = "error"
	if _, err := ts.WriteSpans(ctx, []SpanRecord{failed, plumbing("mixed", 0, 20)}); err != nil {
		t.Fatal(err)
	}
	res, err := ts.ListTraces(ctx, ListTracesQuery{MaxScanSpans: 1})
	if err != nil || !res.Truncated || len(res.Traces) != 1 || res.Traces[0].Internal {
		t.Fatalf("got %+v err=%v, want one unmarked trace of a truncated list", res, err)
	}
}

// Older versions stored prompt events as log_event.
func TestListTraces_OldPromptEventIsWork(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	event := func(trace, attrs string) SpanRecord {
		sp := plumbing(trace, 0, 10)
		sp.OpName, sp.AttributesJSON = "log_event", attrs
		return sp
	}
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		event("prompt", `{"event.name":"claude_code.user_prompt","prompt_length":"5"}`),
		event("other", `{"event.name":"claude_code.plugin_loaded","note":"user_prompt"}`),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := ts.ListTraces(ctx, ListTracesQuery{HideInternal: true})
	if err != nil || !reflect.DeepEqual(traceIDs(res.Traces), []string{"prompt"}) {
		t.Fatalf("got %+v err=%v, want the prompt", res.Traces, err)
	}
	// The trace page must agree, also when the caller may not see the attributes.
	for _, scope := range []*SecurityContext{nil, {RedactPayloads: true}} {
		for name, read := range map[string]func(context.Context, string, *SecurityContext) (*TraceTree, bool, error){"tree": ts.GetTraceTree, "turns": ts.GetTraceTurns} {
			tree, found, err := read(ctx, "prompt", scope)
			if op := mustTree(t, tree, found, err).Roots[0].Span.OpName; op != "user_input" {
				t.Errorf("%s redacted=%v: op=%q", name, scope != nil, op)
			}
		}
	}
	// Retention deletes the attributes, but not what the event was.
	if _, err := ts.Prune(ctx, time.Unix(1, 0).Add(ts.opts.RawPayloadTTL)); err != nil {
		t.Fatal(err)
	}
	got, _, err := ts.GetSpan(ctx, "prompt", "prompt-0")
	if err != nil || !got.PayloadStripped || got.OpName != "user_input" {
		t.Fatalf("after pruning: %+v err=%v", got, err)
	}
	res, err = ts.ListTraces(ctx, ListTracesQuery{HideInternal: true})
	if err != nil || !reflect.DeepEqual(traceIDs(res.Traces), []string{"prompt"}) {
		t.Fatalf("after pruning got %+v err=%v, want the prompt", res.Traces, err)
	}
}

func TestGetTraceTree_OldPromptEventEncrypted(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{PayloadCipher: &reversePayloadCipher{}})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	sp := plumbing("prompt", 0, 10)
	sp.OpName, sp.AttributesJSON = "log_event", `{"event.name":"claude_code.user_prompt"}`
	if _, err := ts.WriteSpans(ctx, []SpanRecord{sp}); err != nil {
		t.Fatal(err)
	}
	tree, found, err := ts.GetTraceTree(ctx, "prompt", nil)
	if got := mustTree(t, tree, found, err).Roots[0].Span; got.OpName != "user_input" {
		t.Errorf("op=%q", got.OpName)
	}
}

// Engine RLS looks spans up in another way. The answer and the limit are the same.
func TestFindSpanIDs_EngineRLS(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{EnableEngineRLS: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	var spans []SpanRecord
	for i := range 6 {
		sp := plumbing("shared", i, int64(10+i))
		sp.TenantID = []string{"tenant-a", "tenant-b"}[i%2]
		spans = append(spans, sp)
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		scope      *SecurityContext
		limit, ids int
		more       bool
	}{{nil, 4, 4, true}, {nil, 6, 6, false}, {&SecurityContext{TenantID: "tenant-a"}, 2, 2, true}, {&SecurityContext{TenantID: "tenant-a"}, 3, 3, false}} {
		ts.mu.RLock()
		ids, more, err := ts.findSpanIDsLocked(ts.rlsScopeContext(ctx, compileScope(tc.scope)), ts.spansCollection(), "trace_id", "shared", tc.limit)
		ts.mu.RUnlock()
		if err != nil || len(ids) != tc.ids || more != tc.more {
			t.Errorf("%+v: %d ids more=%v err=%v", tc, len(ids), more, err)
		}
	}
}

// Checking stops when the page is full, so the total is then only a lower bound.
func TestListTraces_TotalSaysWhenPartial(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	var spans []SpanRecord
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("t%d", i)
		failed := plumbing(id, 1, int64(10+i))
		failed.Status = "error"
		spans = append(spans, plumbing(id, 0, int64(20+i)), failed)
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatal(err)
	}
	for limit, partial := range map[int]bool{1: true, 3: false} {
		res, err := ts.ListTraces(ctx, ListTracesQuery{Status: "ok", HideInternal: true, Limit: limit})
		if err != nil || res.TotalPartial != partial || res.HasMore != partial || (!partial && res.TotalTraces != 3) {
			t.Errorf("limit %d: total=%d partial=%v more=%v err=%v", limit, res.TotalTraces, res.TotalPartial, res.HasMore, err)
		}
	}
}

// A text search matches single spans, so it cannot tell that a trace is internal.
func TestListTraces_TextSearchKeepsEveryMatch(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	prompt := plumbing("session", 0, 10)
	prompt.InputText = "find the zebra"
	if _, err := ts.WriteSpans(ctx, []SpanRecord{prompt, {TraceID: "session", SpanID: "c", OpName: "chat", Status: "ok", StartNs: 20}}); err != nil {
		t.Fatal(err)
	}
	res, err := ts.ListTraces(ctx, ListTracesQuery{Query: "zebra", HideInternal: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Traces) != 1 || res.Traces[0].Internal {
		t.Fatalf("search result: %+v", res.Traces)
	}
}

// Stopping early must return the same rows as reading everything.
func TestListTraces_HideInternalMatchesFullScan(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(754))
	for round := 0; round < 12; round++ {
		ts := openTestTraceStore(t)
		var spans []SpanRecord
		for i := 0; i < 300; i++ {
			// Few distinct start times, so many spans tie.
			sp := plumbing(fmt.Sprintf("t%02d", rng.Intn(60)), i, int64(1+rng.Intn(80)))
			if rng.Intn(8) == 0 {
				sp.OpName = "chat"
			}
			spans = append(spans, sp)
		}
		if _, err := ts.WriteSpans(ctx, spans); err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{1, 3, 10, 50} {
			early, err := ts.ListTraces(ctx, ListTracesQuery{Limit: limit, HideInternal: true})
			if err != nil {
				t.Fatal(err)
			}
			full, err := ts.ListTraces(ctx, ListTracesQuery{Limit: limit, HideInternal: true, MaxScanSpans: 100_000})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(early.Traces, full.Traces) || early.HasMore != full.HasMore {
				t.Fatalf("round %d limit %d\nearly %v %v\n full %v %v", round, limit, traceIDs(early.Traces), early.HasMore, traceIDs(full.Traces), full.HasMore)
			}
		}
	}
}

func BenchmarkListTraces(b *testing.B) {
	ctx := context.Background()
	ts, err := OpenTraceStore(b.TempDir(), TraceStoreOptions{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ts.Close() })
	// Nine in ten traces are internal, as seen in a busy Codex install.
	spans := make([]SpanRecord, 0, 20_000)
	for i := 0; len(spans) < 20_000; i++ {
		id := fmt.Sprintf("trace-%05d", i)
		spans = append(spans, plumbing(id, 0, int64(i)*1000))
		if i%10 == 0 {
			for j := 1; j < 11; j++ {
				sp := plumbing(id, j, int64(i)*1000+int64(j))
				sp.OpName, sp.Model, sp.InputTokens = "chat", "model-x", 100
				spans = append(spans, sp)
			}
		}
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		b.Fatal(err)
	}
	for name, q := range listTracesBenchQueries {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if res, err := ts.ListTraces(ctx, q); err != nil || len(res.Traces) != 50 {
					b.Fatal(len(res.Traces), err)
				}
			}
		})
	}
}

var listTracesBenchQueries = map[string]ListTracesQuery{
	"all":  {Limit: 50},
	"hide": {Limit: 50, HideInternal: true},
}
