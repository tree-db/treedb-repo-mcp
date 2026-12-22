package traces

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testRunKey(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if !strings.HasPrefix(id, "real-") {
		return ""
	}
	return id
}

func openRunStore(t *testing.T, spans ...SpanRecord) *TraceStore {
	t.Helper()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	for i := range spans {
		spans[i].SpanID = fmt.Sprintf("s%d", i)
		if spans[i].Status == "" {
			spans[i].Status = "ok"
		}
	}
	if _, err := ts.WriteSpans(context.Background(), spans); err != nil {
		t.Fatal(err)
	}
	return ts
}

func listRuns(t *testing.T, ts *TraceStore, q RunSpansQuery) (map[string]RunSpans, RunSpansResult) {
	t.Helper()
	q.SessionKey = testRunKey
	res, err := ts.ListRunSpans(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]RunSpans{}
	for _, r := range res.Runs {
		key := r.SessionKey
		if key == "" {
			key = r.TraceID
		}
		if _, dup := out[key]; dup {
			t.Fatalf("%s is listed twice", key)
		}
		out[key] = r
	}
	return out, res
}

func TestListRunSpans_JoinsBySession(t *testing.T) {
	const sec = int64(time.Second)
	ts := openRunStore(t,
		// One session, two traces, two spellings.
		SpanRecord{TraceID: "a1", SessionID: "Real-A", OpName: "chat", Repo: "example/one", Model: "m1", Client: "codex", InputTokens: 10, CostUSD: 1, CostSource: "reported", StartNs: 100 * sec, DurationMs: 5000},
		SpanRecord{TraceID: "a2", SessionID: "real-a", OpName: "chat", Repo: "example/two", Model: "m2", InputTokens: 5, CostUSD: 2, CostSource: costEstimated, Status: "error", StartNs: 200 * sec, DurationMs: 1000},
		// No session: follows the only session of its trace.
		SpanRecord{TraceID: "a2", OpName: "Nightly report", StartNs: 199 * sec, OutputTokens: 3},
		// A placeholder is no session.
		SpanRecord{TraceID: "p", SessionID: "default", OpName: "chat", InputTokens: 1, StartNs: 150 * sec},
		// Two sessions in one trace: the third span belongs to neither.
		SpanRecord{TraceID: "m", SessionID: "real-b", OpName: "chat", InputTokens: 1, StartNs: 300 * sec},
		SpanRecord{TraceID: "m", SessionID: "real-c", OpName: "chat", InputTokens: 1, StartNs: 301 * sec},
		SpanRecord{TraceID: "m", OpName: "chat", InputTokens: 1, StartNs: 302 * sec},
		// This server's own call, plumbing, and a turn update.
		SpanRecord{TraceID: "c", SessionID: "real-d", OpName: "execute_tool", ToolName: "search_code", Client: mcpServerClient, Status: "error", StartNs: 400 * sec},
		SpanRecord{TraceID: "c", SessionID: "real-d", OpName: "execute_tool", ToolName: "register_turn", Client: mcpServerClient, StartNs: 500 * sec},
		SpanRecord{TraceID: "x", OpName: "auth", StartNs: 410 * sec},
	)
	runs, res := listRuns(t, ts, RunSpansQuery{})
	if len(runs) != 7 || res.Truncated || res.CompleteSinceNs != 0 {
		t.Fatalf("got %d runs, truncated=%v: %+v", len(runs), res.Truncated, runs)
	}
	a := runs["real-a"]
	if a.Traces != 2 || a.Spans != 3 || a.TraceID != "a2" || a.SessionID != "real-a" || a.InputTokens != 15 || a.OutputTokens != 3 {
		t.Errorf("counts: %+v", a)
	}
	if fmt.Sprint(a.Repos, a.Models, a.Clients) != "[example/two example/one] [m2 m1] [codex]" || a.RootOpName != "Nightly report" {
		t.Errorf("names: %+v", a)
	}
	if a.CostUSD != 3 || !a.CostKnown || !a.CostEstimated || a.Errors != 1 {
		t.Errorf("cost and errors: %+v", a)
	}
	if a.LastErrorNs != 201*sec || a.LastErrorType != "" {
		t.Errorf("newest error: %d %q", a.LastErrorNs, a.LastErrorType)
	}
	if a.FirstNs != 100*sec || a.LastNs != 201*sec {
		t.Errorf("activity runs from the first start to the last end: %d %d", a.FirstNs, a.LastNs)
	}
	if p := runs["p"]; p.SessionKey != "" || p.CostKnown || !p.ShowsWork {
		t.Errorf("placeholder: %+v", p)
	}
	if runs["m"].Spans != 1 || runs["real-b"].Spans != 1 || runs["real-c"].Spans != 1 {
		t.Errorf("a trace with two sessions: %+v", runs)
	}
	if d := runs["real-d"]; d.Errors != 0 || d.ServerErrors != 1 || d.ServerCalls != 2 || d.LastNs != 0 || d.ServerLastNs != 400*sec || len(d.Clients) != 0 ||
		d.LastErrorNs != 0 || d.ServerLastErrorNs != 400*sec || d.ServerLastErrorTool != "search_code" {
		t.Errorf("calls of this server: %+v", d)
	}
	if runs["x"].ShowsWork {
		t.Errorf("plumbing: %+v", runs["x"])
	}
}

// Spans without a session join their run late, but can be the newest ones.
func TestListRunSpans_NewestTraceAndTitle(t *testing.T) {
	const sec = int64(time.Second)
	for _, looseAt := range []int64{200, 50} {
		ts := openRunStore(t,
			SpanRecord{TraceID: "a", SessionID: "real-a", OpName: "chat", StartNs: 100 * sec},
			SpanRecord{TraceID: "a", OpName: "Report A", StartNs: looseAt * sec},
			SpanRecord{TraceID: "b", SessionID: "real-a", OpName: "Report B", StartNs: 150 * sec},
		)
		want := map[int64]string{200: "a Report A", 50: "b Report B"}[looseAt]
		runs, _ := listRuns(t, ts, RunSpansQuery{})
		if a := runs["real-a"]; len(runs) != 1 || a.Traces != 2 || a.TraceID+" "+a.RootOpName != want {
			t.Errorf("loose span at %d: %+v", looseAt, runs)
		}
	}
}

func TestListRunSpans_WindowLimitAndScope(t *testing.T) {
	spans := make([]SpanRecord, 10)
	for i := range spans {
		spans[i] = SpanRecord{TraceID: fmt.Sprintf("t%d", i), SessionID: fmt.Sprintf("real-%d", i), OpName: "chat", InputTokens: 1, Repo: "example/one", StartNs: int64(i+1) * 1000}
	}
	spans[9].Repo, spans[8].TenantID = "example/two", "tenant-a"
	ts := openRunStore(t, spans...)

	if runs, _ := listRuns(t, ts, RunSpansQuery{SinceNs: 2000, UntilNs: 4000}); len(runs) != 3 {
		t.Errorf("both ends belong to the period: %+v", runs)
	}
	if _, res := listRuns(t, ts, RunSpansQuery{MaxScanSpans: 10}); res.Truncated {
		t.Error("exactly the limit is complete")
	}
	runs, res := listRuns(t, ts, RunSpansQuery{MaxScanSpans: 4})
	if len(runs) != 4 || !res.Truncated || res.CompleteSinceNs != 7001 || runs["real-9"].TraceID == "" {
		t.Errorf("limit: %d runs %+v", len(runs), res)
	}
	runs, _ = listRuns(t, ts, RunSpansQuery{Scope: &SecurityContext{AllowedRepos: []string{"example/one"}}})
	if _, ok := runs["real-9"]; ok || len(runs) != 9 {
		t.Errorf("repo scope: %+v", runs)
	}
	if runs, _ = listRuns(t, ts, RunSpansQuery{Scope: &SecurityContext{TenantID: "tenant-a"}}); len(runs) != 1 || runs["real-8"].TraceID == "" {
		t.Errorf("tenant scope: %+v", runs)
	}
}
