package dashboard

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const runSessionA = "11111111-aaaa-bbbb-cccc-000000000001"

var runsNow = time.Unix(1_900_000_000, 0)

func testJoin(agents []coord.SessionPresence, spans []traces.RunSpans, calls []telemetry.RunCalls) []*runRow {
	return joinRuns(agents, spans, calls, joinOptions{
		Now: runsNow, Until: runsNow, Canonical: strings.TrimSpace, ShowTitles: true, CallsRead: true, CheckQuiet: true,
	})
}

func presence(session, status string, lastSeen int64, agents ...coord.SessionAgent) coord.SessionPresence {
	return coord.SessionPresence{SessionKey: coord.SessionKey(session), SessionID: session, Status: status, FirstSeenAt: 1, LastSeenAt: lastSeen, Agents: agents}
}

func rowKeys(rows []*runRow) string {
	keys := make([]string, len(rows))
	for i, r := range rows {
		keys[i] = r.Key
	}
	return strings.Join(keys, " ")
}

func TestJoinRuns_AllSourcesOneRow(t *testing.T) {
	now := runsNow.Unix()
	rows := testJoin(
		[]coord.SessionPresence{presence(strings.ToUpper(runSessionA), "working", now,
			coord.SessionAgent{AgentID: "new", Repo: "example/reg", Lane: "Search ranking", Model: "model-a", LastSeenAt: now},
			coord.SessionAgent{AgentID: "old", Repo: "example/two", LastSeenAt: now - 50})},
		[]traces.RunSpans{{
			SessionKey: runSessionA, SessionID: runSessionA, TraceID: "t1", RootOpName: "root", Traces: 2, Spans: 5, ShowsWork: true,
			AgentIDs: []string{"NEW", "from-span"}, Repos: []string{"example/span", "example/reg"}, Models: []string{"model-b"}, Clients: []string{"codex"},
			FirstNs: (now - 90) * 1e9, LastNs: (now - 60) * 1e9, InputTokens: 7, CostUSD: 1.5, CostKnown: true, CostEstimated: true, Errors: 2, LastErrorNs: (now - 70) * 1e9, LastErrorType: "timeout", ServerCalls: 3, ServerErrors: 1,
		}},
		[]telemetry.RunCalls{{
			SessionKey: runSessionA, SessionID: runSessionA, Calls: 4, Errors: 1, LastErrorAt: now - 40, LastErrorTool: "search",
			Repos: []string{"example/call"}, Clients: []string{"Codex", "other"}, FirstAt: now - 100, LastAt: now - 30,
		}},
	)
	if len(rows) != 1 {
		t.Fatalf("want one run, got %s", rowKeys(rows))
	}
	r := rows[0]
	if r.Key != "session:"+runSessionA || r.Title != "Search ranking" || r.Status != "working" || r.Quiet {
		t.Errorf("identity: %+v", r)
	}
	if got := fmt.Sprint(r.Repos); got != "[example/reg example/two example/span example/call]" {
		t.Errorf("every repo, registered ones first: %s", got)
	}
	if fmt.Sprint(r.Models) != "[model-a model-b]" || fmt.Sprint(r.Clients) != "[codex other]" {
		t.Errorf("models %v clients %v", r.Models, r.Clients)
	}
	if len(r.Agents) != 3 || r.Agents[0].AgentID != "new" || r.Agents[1].AgentID != "old" || !r.Agents[1].Registered || r.Agents[2].Registered {
		t.Errorf("agents: %+v", r.Agents)
	}
	if r.FirstActivityAt != now-100 || r.LastActivityAt != now-30 || r.LastSeenAt != now {
		t.Errorf("times: %+v", r)
	}
	if r.TraceErrors != 2 || r.MCPErrors != 1 || r.MCPCalls != 4 || r.CostUSD == nil || *r.CostUSD != 1.5 || !r.CostEstimated {
		t.Errorf("a call that is also a span counts once: %+v", r)
	}
	if r.LastErrorAt != now-40 || r.LastErrorTool != "search" || r.LastErrorType != "" {
		t.Errorf("the newest error is the call: %+v", r)
	}
	if r.TraceSessionID != runSessionA || r.MCPSessionID != runSessionA {
		t.Errorf("links need the stored spelling: %+v", r)
	}
}

func TestJoinRuns_CallWithoutClientSessionIsOneRow(t *testing.T) {
	now := runsNow.Unix()
	spans := []traces.RunSpans{
		{TraceID: "server-only", Traces: 1, Spans: 1, ShowsWork: true, ServerCalls: 1, ServerLastNs: now * 1e9},
		{TraceID: "both", Traces: 1, Spans: 2, ShowsWork: true, FirstNs: now * 1e9, LastNs: now * 1e9, ServerCalls: 1, ServerErrors: 1},
	}
	calls := []telemetry.RunCalls{{SessionID: "transport", Calls: 2, Errors: 1, FirstAt: now, LastAt: now}}
	rows := testJoin(nil, spans, calls)
	if got := rowKeys(rows); got != "mcp:transport trace:both" {
		t.Fatalf("rows: %s", got)
	}
	if rows[0].MCPCalls != 2 || rows[1].MCPCalls != 0 || rows[1].MCPErrors != 0 {
		t.Errorf("a call counts in one row: %+v, %+v", rows[0], rows[1])
	}
	// The call list leaves out calls that also used a repo the caller may not see.
	hidden := []traces.RunSpans{
		{SessionKey: runSessionA, TraceID: "t", Traces: 1, ShowsWork: true, LastNs: now * 1e9, ServerCalls: 3, ServerErrors: 1},
		{SessionKey: "other", TraceID: "u", Traces: 1, ShowsWork: true, ServerCalls: 1},
	}
	if rows := testJoin(nil, hidden, nil); len(rows) != 1 || rows[0].MCPCalls != 0 || rows[0].MCPErrors != 0 {
		t.Errorf("a span must not bring a hidden call back: %s", rowKeys(rows))
	}
	rows = joinRuns(nil, spans, nil, joinOptions{Now: runsNow, Until: runsNow, Canonical: strings.TrimSpace})
	if len(rows) != 2 || rows[0].MCPCalls != 1 || rows[1].MCPCalls != 1 {
		t.Errorf("without the call list, the spans stand in: %s", rowKeys(rows))
	}
}

func TestJoinRuns_MissingSourcesAndSessions(t *testing.T) {
	now := runsNow.Unix()
	agent := presence(runSessionA, "idle", now-5, coord.SessionAgent{AgentID: "a", LastSeenAt: now - 5})
	span := traces.RunSpans{SessionKey: runSessionA, SessionID: runSessionA, TraceID: "t", Traces: 1, ShowsWork: true, FirstNs: now * 1e9, LastNs: now * 1e9}
	call := telemetry.RunCalls{SessionKey: runSessionA, SessionID: runSessionA, Calls: 1, FirstAt: now, LastAt: now}
	for name, rows := range map[string][]*runRow{
		"agents only": testJoin([]coord.SessionPresence{agent}, nil, nil),
		"traces only": testJoin(nil, []traces.RunSpans{span}, nil),
		"calls only":  testJoin(nil, nil, []telemetry.RunCalls{call}),
		"no agents":   testJoin(nil, []traces.RunSpans{span}, []telemetry.RunCalls{call}),
		"no traces":   testJoin([]coord.SessionPresence{agent}, nil, []telemetry.RunCalls{call}),
		"no calls":    testJoin([]coord.SessionPresence{agent}, []traces.RunSpans{span}, nil),
	} {
		if len(rows) != 1 || rows[0].Key != "session:"+runSessionA || rows[0].SessionID != runSessionA {
			t.Errorf("%s: %s", name, rowKeys(rows))
		}
	}
	if r := testJoin(nil, []traces.RunSpans{span}, nil)[0]; r.Status != "" || r.CostUSD != nil {
		t.Errorf("no status without an agent and no cost without a known one: %+v", r)
	}

	// Presence outside the period adds no run, but still says whose the traces are.
	early := joinOptions{Now: runsNow, Since: runsNow.Add(-time.Hour), Until: runsNow, Canonical: strings.TrimSpace}
	old := presence(runSessionA, "inactive", now-7200, coord.SessionAgent{AgentID: "a"})
	if rows := joinRuns([]coord.SessionPresence{old}, nil, nil, early); len(rows) != 0 {
		t.Errorf("an agent that left before the period: %s", rowKeys(rows))
	}
	if rows := joinRuns([]coord.SessionPresence{old}, []traces.RunSpans{span}, nil, early); len(rows) != 1 || rows[0].Status != "inactive" {
		t.Errorf("an old registration with a new trace: %+v", rows)
	}

	// The same agent, repo and time do not join anything without a session ID.
	rows := testJoin(
		[]coord.SessionPresence{
			presence("default", "working", now, coord.SessionAgent{AgentID: "Same", Repo: "example/one"}),
			presence("", "working", now, coord.SessionAgent{AgentID: "other", Repo: "example/one"}),
		},
		[]traces.RunSpans{
			{TraceID: "t1", SessionID: "default", Traces: 1, ShowsWork: true, AgentIDs: []string{"same"}, Repos: []string{"example/one"}, LastNs: now * 1e9},
			{TraceID: "t2", Traces: 1, ShowsWork: true, AgentIDs: []string{"same"}, LastNs: now * 1e9},
			{TraceID: "plumbing", Traces: 1},
		},
		[]telemetry.RunCalls{{SessionID: "transport-1", Calls: 1, AgentIDs: []string{"same"}, LastAt: now}},
	)
	if got := rowKeys(rows); got != "agent:other agent:same mcp:transport-1 trace:t1 trace:t2" {
		t.Errorf("got %s", got)
	}
	for _, r := range rows {
		if strings.HasPrefix(r.Key, "trace:") && (r.SessionID != "" || r.TraceSessionID != "") {
			t.Errorf("a placeholder is not a session: %+v", r)
		}
	}
}

func TestJoinRuns_Quiet(t *testing.T) {
	now := runsNow.Unix()
	limit := int64(quietAfter / time.Second)
	run := func(status string, last int64, change func(*joinOptions)) *runRow {
		opt := joinOptions{Now: runsNow, Until: runsNow, Canonical: strings.TrimSpace, CallsRead: true, CheckQuiet: true}
		if change != nil {
			change(&opt)
		}
		var calls []telemetry.RunCalls
		if last != 0 {
			calls = []telemetry.RunCalls{{SessionKey: runSessionA, SessionID: runSessionA, Calls: 1, FirstAt: last, LastAt: last}}
		}
		return joinRuns([]coord.SessionPresence{presence(runSessionA, status, now, coord.SessionAgent{AgentID: "a"})}, nil, calls, opt)[0]
	}
	for _, c := range []struct {
		name   string
		status string
		last   int64
		change func(*joinOptions)
		want   bool
	}{
		{"exactly the limit", "working", now - limit, nil, false},
		{"one second more", "working", now - limit - 1, nil, true},
		{"heartbeat only", "working", 0, nil, false},
		{"not working", "idle", now - limit - 1, nil, false},
		{"a source failed", "working", now - limit - 1, func(o *joinOptions) { o.CheckQuiet = false }, false},
		{"a period that ended a moment ago", "working", now - limit - 61, func(o *joinOptions) { o.Until = runsNow.Add(-time.Minute) }, true},
		{"later events are not in the period", "working", now - 7200, func(o *joinOptions) { o.Until = runsNow.Add(-2 * time.Minute) }, false},
		{"an older period", "working", now - 7200, func(o *joinOptions) { o.Until = runsNow.Add(-time.Hour) }, false},
	} {
		if got := run(c.status, c.last, c.change); got.Quiet != c.want {
			t.Errorf("%s: quiet=%v want %v", c.name, got.Quiet, c.want)
		}
	}
	if r := run("working", 0, nil); r.LastActivityAt != 0 || r.LastSeenAt != now {
		t.Errorf("a heartbeat is not activity: %+v", r)
	}
	if r := run("working", now+500, nil); r.LastActivityAt != now {
		t.Errorf("activity cannot be in the future: %+v", r)
	}
}

func TestShowQuiet(t *testing.T) {
	for _, c := range []struct {
		state string
		age   time.Duration
		want  bool
	}{
		{"complete", 0, true}, {"hidden", 0, true}, {"missing", 0, true}, {"failed", 0, false},
		{"partial", quietAfter, true}, {"partial", quietAfter - time.Second, false},
	} {
		src := &runSources{}
		src.states[2] = runSource{State: c.state}
		if c.age > 0 {
			src.states[2].CompleteSince = runsNow.Add(-c.age).UTC().Format(time.RFC3339Nano)
		}
		if got := src.showQuiet(runsNow); got != c.want {
			t.Errorf("%s from %s ago: %v", c.state, c.age, got)
		}
	}
}

func TestJoinRuns_ServerSpansStandInForCalls(t *testing.T) {
	now := runsNow.Unix()
	span := traces.RunSpans{SessionKey: runSessionA, TraceID: "t", Traces: 1, ShowsWork: true, ServerCalls: 2, ServerErrors: 1, ServerLastNs: now * 1e9,
		Errors: 1, LastErrorNs: (now - 50) * 1e9, LastErrorType: "timeout", ServerLastErrorNs: (now - 20) * 1e9, ServerLastErrorTool: "search_code"}
	opt := joinOptions{Now: runsNow, Until: runsNow, Canonical: strings.TrimSpace}
	if r := joinRuns(nil, []traces.RunSpans{span}, nil, opt)[0]; r.LastActivityAt != now || r.MCPCalls != 2 || r.MCPErrors != 1 || r.TraceErrors != 1 ||
		r.LastErrorAt != now-20 || r.LastErrorTool != "search_code" || r.LastErrorType != "" {
		t.Errorf("without calls: %+v", r)
	}
	opt.CallsRead = true
	span.FirstNs, span.LastNs = (now-60)*1e9, (now-50)*1e9 // a run needs activity of its own
	if r := joinRuns(nil, []traces.RunSpans{span}, nil, opt)[0]; r.LastErrorAt != now-50 || r.LastErrorTool != "" || r.LastErrorType != "timeout" {
		t.Errorf("with calls: %+v", r)
	}
}

func TestFilterRuns(t *testing.T) {
	rows := []*runRow{
		{Key: "session:abc", Title: "Search ranking", Status: "working", Repos: []string{"example/one", "example/two"}, Models: []string{"m1"}, Agents: []runAgent{{AgentID: "agent-a"}}},
		{Key: "session:def", Status: "idle", Repos: []string{"example/one"}, Models: []string{"m2"}, Agents: []runAgent{{AgentID: "agent-b"}}},
		{Key: "trace:123", Repos: []string{"example/three"}, Models: []string{"M1"}},
	}
	for _, c := range []struct {
		f    runFilter
		want string
	}{
		{runFilter{}, "session:abc session:def trace:123"},
		{runFilter{Repo: "EXAMPLE/TWO"}, "session:abc"},
		{runFilter{Model: "m1"}, "session:abc trace:123"},
		{runFilter{Status: noRunStatus}, "trace:123"},
		{runFilter{Status: registeredRunStatus}, "session:abc session:def"},
		{runFilter{Agent: "Agent-B"}, "session:def"},
		{runFilter{Query: "RANKING"}, "session:abc"},
		{runFilter{Query: "agent-"}, "session:abc session:def"},
		{runFilter{Query: "de"}, "session:def"},
		{runFilter{Query: "session"}, ""},
		{runFilter{Model: "m1", Repo: "example/one"}, "session:abc"},
	} {
		got, _ := filterRuns(rows, c.f)
		if rowKeys(got) != c.want {
			t.Errorf("%+v: got %q want %q", c.f, rowKeys(got), c.want)
		}
	}
	_, facets := filterRuns(rows, runFilter{Repo: "example/one"})
	if got := fmt.Sprint(facets["repo"]); got != "[{example/one 2} {example/three 1} {example/two 1}]" {
		t.Errorf("a filter does not change its own values: %s", got)
	}
	if got := fmt.Sprint(facets["model"], facets["status"]); got != "[{m1 1} {m2 1}] [{idle 1} {working 1}]" {
		t.Errorf("other filters change the values: %s", got)
	}
}

func TestJoinRuns_Order(t *testing.T) {
	now := runsNow.Unix()
	rows := testJoin([]coord.SessionPresence{
		presence("", "idle", now-20, coord.SessionAgent{AgentID: "b"}),
		presence("", "idle", now-20, coord.SessionAgent{AgentID: "a"}),
	}, []traces.RunSpans{
		{TraceID: "older", Traces: 1, ShowsWork: true, FirstNs: 1, LastNs: (now - 30) * 1e9},
		{TraceID: "newer", Traces: 1, ShowsWork: true, FirstNs: 1, LastNs: (now - 10) * 1e9},
	}, nil)
	if got := rowKeys(rows); got != "trace:newer agent:a agent:b trace:older" {
		t.Errorf("got %s", got)
	}
	if !slices.IsSortedFunc(rows, func(a, b *runRow) int { return int(b.sortTime(now) - a.sortTime(now)) }) {
		t.Error("not sorted by time")
	}
}
