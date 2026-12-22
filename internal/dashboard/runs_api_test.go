package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func getRuns(t testing.TB, h *Handler, query string) (runsResponse, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/runs"+query, nil))
	var body runsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("%s: code=%d err=%v body=%s", query, rec.Code, err, rec.Body)
	}
	return body, rec.Body.String()
}

func sourceStates(r runsResponse) string {
	var out []string
	for _, s := range r.Sources {
		out = append(out, s.Name+"="+s.State)
	}
	return strings.Join(out, " ")
}

func TestHandleListRuns(t *testing.T) {
	ctx := context.Background()
	h, md, done := newOverviewTestMultiHandler(t)
	defer done()
	cs := md.ControlStore()
	const one, two = runSessionA, "11111111-aaaa-bbbb-cccc-000000000002"
	for _, in := range []coord.TouchPresenceInput{
		{AgentID: "agent-one", SessionID: strings.ToUpper(one), Repo: "example/one", Lane: "Secret lane"},
		{AgentID: "agent-hidden", SessionID: one, Repo: "example/hidden", Lane: "Hidden lane"},
		{AgentID: "agent-two", SessionID: two, Repo: "example/hidden", Lane: "Other lane"},
	} {
		if _, err := cs.Coord().TouchPresence(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	for _, ev := range []telemetry.EventInput{
		{Tool: "search_code", SessionID: one, Repo: "example/one", AgentID: "agent-one"},
		{Tool: "search_code", SessionID: one, Repo: "example/hidden", IsError: true},
		{Tool: "search_code", SessionID: one, Repo: "example/one", Repos: []string{"example/one", "example/hidden"}},
		{Tool: "search_code", TransportSessionID: "transport-1", Repo: "example/one"},
		{Tool: "search_code", SessionID: "default"},
	} {
		if err := cs.RecordEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	now := time.Now()
	span := func(trace, session, repo, tenant string) traces.SpanRecord {
		return traces.SpanRecord{TraceID: trace, SpanID: trace, SessionID: session, Repo: repo, TenantID: tenant, OpName: "chat", Status: "ok", InputTokens: 1, StartNs: now.Add(-time.Minute).UnixNano()}
	}
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{
		span("t-one", one, "example/one", ""), span("t-hidden", one, "example/hidden", ""),
		span("t-loose", "", "example/one", ""), span("t-tenant", two, "example/one", "tenant-a"),
	}); err != nil {
		t.Fatal(err)
	}
	h.SetTraceStore(ts)
	period := "?since=" + fmt.Sprint(now.Add(-time.Hour).Unix()) + "&until=" + fmt.Sprint(now.Add(time.Minute).Unix())
	find := func(r runsResponse, key string) *runRow {
		for _, row := range r.Runs {
			if row.Key == key {
				return row
			}
		}
		t.Fatalf("no run %s in %s", key, rowKeys(r.Runs))
		return nil
	}

	all, _ := getRuns(t, h, period)
	if all.Total != 4 || all.Unlisted != 1 || all.TotalPartial || sourceStates(all) != "agents=complete traces=complete mcp_calls=complete" {
		t.Errorf("total=%d unlisted=%d %s: %s", all.Total, all.Unlisted, sourceStates(all), rowKeys(all.Runs))
	}
	r := find(all, "session:"+one)
	if len(r.Agents) != 2 || r.Traces != 2 || r.MCPCalls != 3 || r.MCPErrors != 1 || len(r.Repos) != 2 || r.Title == "" || r.Status == "" {
		t.Errorf("joined run: %+v", r)
	}

	scoped := func(scope traces.SecurityContext, query string) (runsResponse, string) {
		h.SetTraceScopeResolver(func(*http.Request) *traces.SecurityContext { return &scope })
		defer h.SetTraceScopeResolver(nil)
		return getRuns(t, h, period+query)
	}
	got, raw := scoped(traces.SecurityContext{AllowedRepos: []string{"example/one"}}, "")
	if strings.Contains(raw, "hidden") || strings.Contains(raw, "lane") {
		t.Errorf("a repo-limited caller sees another repo or a title: %s", raw)
	}
	r = find(got, "session:"+one)
	if len(r.Agents) != 1 || r.Traces != 1 || r.MCPCalls != 1 || r.MCPErrors != 0 || fmt.Sprint(r.Repos) != "[example/one]" {
		t.Errorf("repo-limited run: %+v", r)
	}
	if got, _ := scoped(traces.SecurityContext{AllowedRepos: []string{"example/one"}}, "&q=lane"); got.Total != 0 {
		t.Errorf("a search must not find a hidden title: %d", got.Total)
	}
	for _, scope := range []traces.SecurityContext{{TenantID: "tenant-a"}, {ACLGroups: []string{"team"}}} {
		got, raw := scoped(scope, "")
		if sourceStates(got) != "agents=hidden traces=complete mcp_calls=hidden" || strings.Contains(raw, "agent-") || strings.Contains(raw, "transport-1") || got.Unlisted != 0 {
			t.Errorf("scope %+v sees coordination or call rows: %s", scope, raw)
		}
	}
	if got, _ := scoped(traces.SecurityContext{TenantID: "tenant-a"}, ""); rowKeys(got.Runs) != "session:"+two {
		t.Errorf("tenant: %s", rowKeys(got.Runs))
	}
	got, raw = scoped(traces.SecurityContext{RedactPayloads: true}, "")
	if strings.Contains(raw, "lane") || len(find(got, "session:"+one).Agents) != 2 {
		t.Errorf("a redacted caller sees rows without free text: %s", raw)
	}

	// Paging with the returned end does not repeat or skip a run.
	first, _ := getRuns(t, h, period+"&limit=2")
	if err := cs.RecordEvent(telemetry.EventInput{Tool: "x", TransportSessionID: "later"}); err != nil {
		t.Fatal(err)
	}
	second, _ := getRuns(t, h, "?since="+url.QueryEscape(first.Since)+"&until="+url.QueryEscape(first.Until)+"&limit=2&offset=2")
	if len(first.Runs) != 2 || len(second.Runs) != 2 || first.Limit != 2 || second.Offset != 2 {
		t.Errorf("pages: %s | %s", rowKeys(first.Runs), rowKeys(second.Runs))
	}
	if past, _ := getRuns(t, h, period+"&offset=99"); len(past.Runs) != 0 || past.Total == 0 {
		t.Errorf("past the end: %+v", past)
	}
	if capped, _ := getRuns(t, h, period+"&limit=9999"); capped.Limit != maxRunLimit {
		t.Errorf("limit %d", capped.Limit)
	}

	if long, _ := getRuns(t, h, "?window=30d"); long.Sources[0].State != "complete" {
		t.Errorf("30 days are kept: %+v", long.Sources)
	}
	if long, _ := getRuns(t, h, "?since="+fmt.Sprint(now.Add(-30*24*time.Hour-15*time.Minute).Unix())); long.Sources[0].State != "partial" {
		t.Errorf("a little more than 30 days: %+v", long.Sources)
	}
	if long, _ := getRuns(t, h, "?since="+fmt.Sprint(now.Add(-60*24*time.Hour).Unix())); !long.TotalPartial || long.Sources[0].State != "partial" || long.Sources[0].CompleteSince == "" {
		t.Errorf("agents seen more than 30 days ago are not read: %+v", long.Sources)
	}
	if month, _ := getRuns(t, h, "?window=30d"); month.TotalPartial {
		t.Errorf("30 days are complete: %+v", month.Sources)
	}

	for _, bad := range []string{"window=15m", "since=x", "until=x", "limit=0", "offset=-1", "status=busy", "since=20&until=10"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/runs?"+bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d", bad, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/runs", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: code=%d", rec.Code)
	}
	if _, ok := batchAllowedPaths["/api/runs"]; !ok {
		t.Error("the batch endpoint does not allow /api/runs")
	}
}

func TestHandleListRuns_NoSources(t *testing.T) {
	got, raw := getRuns(t, NewStandalone(nil, nil), "")
	if sourceStates(got) != "agents=missing traces=missing mcp_calls=missing" || got.Total != 0 || !strings.Contains(raw, `"runs":[]`) {
		t.Errorf("%s", raw)
	}
}

// TestRunsLatency measures the endpoint. Set RUNS_LATENCY=1 to run it.
func TestRunsLatency(t *testing.T) {
	if os.Getenv("RUNS_LATENCY") == "" {
		t.Skip("set RUNS_LATENCY=1")
	}
	ctx := context.Background()
	h, md := newOutcomeTestHandler(t)
	cs := md.ControlStore()
	session := func(i int) string { return fmt.Sprintf("11111111-aaaa-bbbb-cccc-%012d", i) }
	for i := range 500 {
		if _, err := cs.Coord().TouchPresence(ctx, coord.TouchPresenceInput{AgentID: fmt.Sprintf("agent-%d", i), SessionID: session(i), Repo: "example/one", Lane: "Lane"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 20000 {
		if err := cs.RecordEvent(telemetry.EventInput{
			Tool: "search_code", SessionID: session(i % 700), AgentID: fmt.Sprintf("agent-%d", i%700), Repo: "example/one", ClientName: "client", Model: "model",
			ArgsSanitized: strings.Repeat("a", 300), ResponsePreview: strings.Repeat("r", 400), QueryPreview: "query",
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3000 { // six turns in each of 500 sessions
		if _, err := cs.RecordTurn(ctx, telemetry.TurnInput{AgentID: fmt.Sprintf("agent-%d", i%500), SessionID: session(i % 500), Repo: "example/one", Branch: fmt.Sprintf("topic/%d", i%500), Summary: "Example"}); err != nil {
			t.Fatal(err)
		}
	}
	pulls := make([]ingest.GitHubItem, 1500)
	for i := range pulls {
		at := time.Now().Add(-time.Duration(i) * time.Minute)
		pulls[i] = ingest.GitHubItem{Number: i + 1, State: "merged", HeadRefName: fmt.Sprintf("topic/%d", i), Body: strings.Repeat("text ", 400), CreatedAt: at.Add(-time.Hour), UpdatedAt: at}
	}
	addPulls(t, md, "example/one", pulls...)
	for i := range 700 {
		if _, err := cs.Coord().SaveRunRating(coord.RunRating{Key: "session:" + session(i), Rating: "good", Labels: []string{"label"}, Note: strings.Repeat("note ", 100)}, false); err != nil {
			t.Fatal(err)
		}
	}
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	now := time.Now()
	batch := make([]traces.SpanRecord, 0, 500)
	for i := range 40000 { // half of them before the window
		sid := session(i % 600)
		if i%3 == 0 {
			sid = ""
		}
		batch = append(batch, traces.SpanRecord{
			TraceID: fmt.Sprintf("trace-%d", i/8), SpanID: fmt.Sprintf("span-%d", i), SessionID: sid, Repo: "example/one", Client: "client", Model: "model",
			OpName: "chat", Status: "ok", InputTokens: 100, OutputTokens: 20, CostUSD: 0.01, CostSource: "reported", DurationMs: 900,
			StartNs:   now.Add(-time.Duration(i) * 4300 * time.Millisecond).UnixNano(),
			InputText: strings.Repeat("in ", 400), OutputText: strings.Repeat("out ", 200), AttributesJSON: `{"k":"` + strings.Repeat("v", 500) + `"}`,
		})
		if len(batch) == cap(batch) {
			if _, err := ts.WriteSpans(ctx, batch); err != nil {
				t.Fatal(err)
			}
			batch = batch[:0]
		}
	}
	h.SetTraceStore(ts)
	time.Sleep(1100 * time.Millisecond) // the window ends before the current second
	for _, query := range []string{"?window=24h", "?window=24h&q=lane&status=working", "?window=30d"} {
		var body runsResponse
		var times []time.Duration
		for range 100 {
			start := time.Now()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/runs"+query, nil))
			times = append(times, time.Since(start))
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
		}
		first := times[0]
		slices.Sort(times)
		t.Logf("%s: runs=%d rated=%d merged=%d %s %s first=%v p50=%v p95=%v max=%v", query, body.Total, body.Outcome.Rated, body.Outcome.MergedPRs, sourceStates(body), outcomeStates(body.Outcome), first, times[50], times[94], times[99])
	}
	since, until := now.Add(-24*time.Hour), time.Now()
	for name, read := range map[string]func(){
		"agents": func() { cs.Coord().SessionPresences(ctx, nil) },
		"traces": func() {
			_, _ = ts.ListRunSpans(ctx, traces.RunSpansQuery{SinceNs: since.UnixNano(), UntilNs: until.UnixNano(), MaxScanSpans: maxRunSpans, SessionKey: coord.SessionKey})
		},
		"calls": func() {
			_, _ = cs.ListRunCalls(ctx, telemetry.RunCallsQuery{SinceUnix: since.Unix(), UntilUnix: until.Unix(), MaxCalls: maxRunCalls, SessionKey: coord.SessionKey})
		},
	} {
		start := time.Now()
		for range 10 {
			read()
		}
		t.Logf("%s alone: %v", name, time.Since(start)/10)
	}
}
