package traces

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"treedb.dev/collections"
)

func findTestStore(t *testing.T, spans []SpanRecord, opts ...TraceStoreOptions) *TraceStore {
	t.Helper()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), append(opts, TraceStoreOptions{})[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	if _, err := ts.WriteSpans(context.Background(), spans); err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestFindID(t *testing.T) {
	span := func(trace, session, agent string) SpanRecord {
		return SpanRecord{TraceID: trace, SpanID: trace, SessionID: session, AgentID: agent, OpName: "chat", Status: "ok", StartNs: 1}
	}
	ts := findTestStore(t, []SpanRecord{
		span("trace-aaaa-1", "sess-1111-one", "worker-long-name"),
		span("trace-aaaa-2", "sess-1111-one", ""),
		span("trace-bbbb-1", "sess-2222-one", ""),
		span("trace-cccc-1", "sess-2222-two", ""),
		span("both-9999-x", "both-9999-x", ""),
	})
	for text, want := range map[string]NamedID{
		"trace-aaaa-1":     {"trace_id", "trace-aaaa-1"},
		" sess-1111-one ":  {"session_id", "sess-1111-one"},
		"worker-long-name": {"agent_id", "worker-long-name"},
		"trace-bb":         {"trace_id", "trace-bbbb-1"},
		"sess-1111":        {"session_id", "sess-1111-one"}, // two traces, one session
		"both-9999":        {"trace_id", "both-9999-x"},
		"sess-2222":        {}, // two sessions
		"trace-aaaa":       {},
		"trace-b":          {}, // too short
		"worker-lo":        {},
		"sess-1111-one x":  {},
		"zzzzzzzzzzzz":     {},
		"":                 {},
	} {
		got, ok, err := ts.FindID(context.Background(), text, nil, "trace_id", "session_id", "agent_id")
		if err != nil || got != want || ok != (want != NamedID{}) {
			t.Errorf("FindID(%q) = %+v, %v, %v; want %+v", text, got, ok, err, want)
		}
	}
}

// With engine RLS a tenant finds the start of its own IDs, and learns nothing of others.
func TestFindID_EngineRLS(t *testing.T) {
	ctx := context.Background()
	span := func(trace, tenant, repo string) SpanRecord {
		return SpanRecord{TraceID: trace, SpanID: trace, SessionID: "s-" + trace, TenantID: tenant, Repo: repo, OpName: "chat", Status: "ok", StartNs: 1}
	}
	ts := findTestStore(t, []SpanRecord{
		span("pair-0001-one", "one", "example/a"),
		span("pair-0001-two", "two", "example/b"),
		span("alone-0001-two", "two", "example/b"),
	}, TraceStoreOptions{EnableEngineRLS: true})
	for _, tc := range []struct {
		scope *SecurityContext
		text  string
		want  string
	}{
		{nil, "alone-00", "alone-0001-two"},
		{nil, "pair-0001", ""},
		{&SecurityContext{TenantID: "one"}, "pair-0001", "pair-0001-one"},
		{&SecurityContext{TenantID: "two"}, "pair-0001", "pair-0001-two"},
		{&SecurityContext{TenantID: "two"}, "s-pair-0001", "s-pair-0001-two"},
		{&SecurityContext{TenantID: "one"}, "alone-00", ""},
		{&SecurityContext{TenantID: "one"}, "alone-0001-two", ""},
		{&SecurityContext{TenantID: "two", AllowedRepos: []string{"example/a"}}, "pair-0001", ""},
	} {
		visible := func(id NamedID) (bool, error) { return ts.CanSeeID(ctx, id, tc.scope) }
		got, ok, err := ts.FindID(ctx, tc.text, visible, "trace_id", "session_id", "agent_id")
		if err != nil || got.Value != tc.want || ok != (tc.want != "") {
			t.Errorf("FindID(%q) for %+v = %+v, %v, %v; want %q", tc.text, tc.scope, got, ok, err, tc.want)
		}
		if tc.scope == nil || tc.scope.AllowedRepos != nil {
			continue
		}
		// The tenant can also come with the request, with or without a check by the caller.
		asTenant := collections.WithPrincipal(ctx, collections.Principal{TenantID: tc.scope.TenantID})
		for _, check := range []func(NamedID) (bool, error){nil, func(id NamedID) (bool, error) { return ts.CanSeeID(asTenant, id, nil) }} {
			got, ok, err := ts.FindID(asTenant, tc.text, check, "trace_id", "session_id", "agent_id")
			if err != nil || got.Value != tc.want || ok != (tc.want != "") {
				t.Errorf("FindID(%q) as %+v = %+v, %v, %v; want %q", tc.text, tc.scope, got, ok, err, tc.want)
			}
		}
	}
}

// The error filter lists what the error counts count.
func TestListTraces_ErrorFilterMatchesTheCount(t *testing.T) {
	ts := findTestStore(t, []SpanRecord{
		{TraceID: "typed", SpanID: "1", SessionID: "s", OpName: "chat", Status: "ok", ErrorType: "timeout", StartNs: 1},
		{TraceID: "plain", SpanID: "2", SessionID: "s", OpName: "chat", Status: "Error", StartNs: 2},
		{TraceID: "fine", SpanID: "3", SessionID: "s", OpName: "chat", Status: "ok", StartNs: 3},
	})
	res, err := ts.ListTraces(context.Background(), ListTracesQuery{SessionID: "s", Status: "error"})
	if err != nil || len(res.Traces) != 2 || res.Traces[0].TraceID != "plain" || res.Traces[1].TraceID != "typed" {
		t.Errorf("got %+v, %v", res.Traces, err)
	}
}

func TestAgentSessions_MatchTheAgent(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UnixNano()
	span := func(trace, session, agent, status string) SpanRecord {
		return SpanRecord{TraceID: trace, SpanID: trace, SessionID: session, AgentID: agent, OpName: "chat", Status: status, StartNs: now}
	}
	ts := findTestStore(t, []SpanRecord{
		span("named", "s-1", "worker", "ok"),
		span("by-session", "s-2", "auto-name", "error"),
		span("other", "s-3", "", "ok"),
		span("no-session", "", "", "ok"),
	})
	q := ListTracesQuery{AgentID: "worker", AgentSessions: []string{"s-2"}, SinceNs: now - int64(time.Hour)}
	res, err := ts.ListTraces(ctx, q)
	if err != nil || len(res.Traces) != 2 || res.TotalTraces != 2 {
		t.Fatalf("list: %+v, %v", res, err)
	}
	for _, window := range []time.Duration{time.Hour, 7 * 24 * time.Hour} {
		roll, err := ts.ComputeRollups(ctx, RollupQuery{AgentID: q.AgentID, AgentSessions: q.AgentSessions, Window: window})
		if err != nil || roll.TotalTraces != 2 || roll.ErrorSpans != 1 {
			t.Errorf("rollups over %v: %+v, %v", window, roll, err)
		}
	}
	q.SessionID = "s-1"
	if res, err = ts.ListTraces(ctx, q); err != nil || len(res.Traces) != 1 || res.Traces[0].TraceID != "named" {
		t.Errorf("with a session: %+v, %v", res, err)
	}
	q.SessionID, q.AgentID, q.AgentSessions = "", "nobody", []string{"s-3"}
	if res, err = ts.ListTraces(ctx, q); err != nil || len(res.Traces) != 1 || res.Traces[0].TraceID != "other" {
		t.Errorf("an agent that no span names: %+v, %v", res, err)
	}
}

// A long session must be complete for the period, and read no more than that.
func TestListTraces_LongSessionReadsOnlyThePeriod(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UnixNano()
	var spans []SpanRecord
	const old, recent = 3 * minPeriodIDs, 40
	for i := range old + recent {
		start := now - int64(48*time.Hour) - int64(i)
		if i >= old {
			start = now - int64(i)*int64(time.Second)
		}
		id := fmt.Sprintf("t%05d", i)
		spans = append(spans, SpanRecord{TraceID: id, SpanID: id, SessionID: "long", OpName: "chat", Status: "ok", StartNs: start})
	}
	spans = append(spans, SpanRecord{TraceID: "x", SpanID: "x", SessionID: "short", OpName: "chat", Status: "ok", StartNs: now})
	ts := findTestStore(t, spans)

	count := func(since, until int64, maxScan int) (matched, docs int, truncated bool, newest int64) {
		t.Helper()
		f := spanScanFilter{sessionID: "long", sinceNs: since, untilNs: until, maxScanSpans: maxScan}
		matched, docs, truncated, err := ts.scanFilteredSpansWithStats(ctx, f, func(rec *SpanRecord) {
			newest = max(newest, rec.StartNs)
		})
		if err != nil {
			t.Fatal(err)
		}
		return matched, docs, truncated, newest
	}
	since := now - int64(24*time.Hour)
	if matched, docs, truncated, _ := count(since, 0, DefaultMaxScanSpans); matched != recent || docs != recent || truncated {
		t.Errorf("last day: %d matched, %d read, truncated=%v; want %d", matched, docs, truncated, recent)
	}
	if matched, _, truncated, _ := count(now-int64(72*time.Hour), since, DefaultMaxScanSpans); matched != old || truncated {
		t.Errorf("the days before: %d matched, truncated=%v; want %d", matched, truncated, old)
	}
	// A full page is enough. The rest of the session is not read.
	res, err := ts.ListTraces(ctx, ListTracesQuery{SessionID: "long", SinceNs: now - int64(72*time.Hour), Limit: 5})
	if err != nil || len(res.Traces) != 5 || res.Traces[0].TraceID != spans[old].TraceID || !res.HasMore || res.ScannedSpans > 20 {
		t.Errorf("one page: %d traces, more=%v, %d read (%v)", len(res.Traces), res.HasMore, res.ScannedSpans, err)
	}
	// Reading texts takes long, so a text search in a long session has a limit.
	f := spanScanFilter{sessionID: "long", sinceNs: now - int64(72*time.Hour), maxScanSpans: 60, queryLower: "not in any text", needPayloads: true}
	if _, docs, truncated, err := ts.scanFilteredSpansWithStats(ctx, f, func(*SpanRecord) {}); err != nil || docs > 60 || !truncated {
		t.Errorf("text search: %d read, truncated=%v (%v)", docs, truncated, err)
	}
	// The limit keeps the newest spans.
	if matched, _, truncated, newest := count(since, 0, 10); matched != 10 || !truncated || newest != spans[old].StartNs {
		t.Errorf("limited: %d matched, truncated=%v, newest=%d", matched, truncated, newest)
	}
}

// A limit keeps the newest spans, also when a filter matches only a few more.
func TestScanSpans_SmallLimitKeepsTheNewest(t *testing.T) {
	now := time.Now().UnixNano()
	const n, limit = 60, 40
	var spans []SpanRecord
	for i := range n { // the oldest has the first ID
		id := fmt.Sprintf("t%05d", i)
		rec := SpanRecord{TraceID: id, SpanID: id, SessionID: "s", OpName: "chat", Status: "ok", StartNs: now - int64(n-i)*int64(time.Second)}
		if i%2 == 0 {
			rec.SessionID, rec.AgentID = "other", "worker"
		}
		spans = append(spans, rec)
	}
	ts := findTestStore(t, spans)
	hour := now - int64(time.Hour)
	for name, tc := range map[string]struct {
		f     spanScanFilter
		limit int
		want  int64
	}{
		"session":                     {spanScanFilter{sessionID: "s", sinceNs: hour}, 10, spans[n-19].StartNs},
		"agent and session":           {spanScanFilter{agentID: "worker", agentSessions: []string{"s"}, sinceNs: hour}, limit, spans[n-limit].StartNs},
		"agent and session, any time": {spanScanFilter{agentID: "worker", agentSessions: []string{"s"}}, limit, spans[n-limit].StartNs},
	} {
		tc.f.maxScanSpans = tc.limit
		oldest := now
		matched, _, truncated, err := ts.scanFilteredSpansWithStats(context.Background(), tc.f, func(rec *SpanRecord) {
			oldest = min(oldest, rec.StartNs)
		})
		if err != nil || matched != tc.limit || !truncated || oldest != tc.want {
			t.Errorf("%s: %d matched, truncated=%v, oldest is %d s old, want %d s (%v)", name, matched, truncated,
				(now-oldest)/int64(time.Second), (now-tc.want)/int64(time.Second), err)
		}
	}
}
