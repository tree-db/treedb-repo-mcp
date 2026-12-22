package traces

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func findTestStore(t *testing.T, spans []SpanRecord) *TraceStore {
	t.Helper()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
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
		got, ok, err := ts.FindID(context.Background(), text, "trace_id", "session_id", "agent_id")
		if err != nil || got != want || ok != (want != NamedID{}) {
			t.Errorf("FindID(%q) = %+v, %v, %v; want %+v", text, got, ok, err, want)
		}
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
	// The limit keeps the newest spans.
	if matched, _, truncated, newest := count(since, 0, 10); matched != 10 || !truncated || newest != spans[old].StartNs {
		t.Errorf("limited: %d matched, truncated=%v, newest=%d", matched, truncated, newest)
	}
}
