package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

func insertCalls(t *testing.T, cs *ControlStore, events ...EventRecord) {
	t.Helper()
	for i, ev := range events {
		ev.ID = fmt.Sprintf("evt-%d-%d", ev.CreatedAt, i)
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doccodec.InsertJSON(cs.eventsCol, []byte(ev.ID), raw); err != nil {
			t.Fatal(err)
		}
	}
}

func listCalls(t *testing.T, cs *ControlStore, q RunCallsQuery) (map[string]RunCalls, RunCallsResult) {
	t.Helper()
	q.SessionKey = func(id string) string {
		if id = strings.ToLower(id); !strings.HasPrefix(id, "real-") {
			return ""
		}
		return id
	}
	res, err := cs.ListRunCalls(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]RunCalls{}
	for _, r := range res.Runs {
		out[r.SessionID] = r
	}
	return out, res
}

func TestListRunCalls(t *testing.T) {
	cs, err := OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	insertCalls(t, cs,
		EventRecord{Tool: "a", SessionID: "Real-A", AgentID: "one", Repo: "example/one", CreatedAt: 100},
		EventRecord{Tool: "a", SessionID: "real-a", AgentID: "two", Repo: "example/two", Model: "m", ClientName: "c", IsError: true, CreatedAt: 200},
		EventRecord{Tool: "register_turn", SessionID: "real-a", Repo: "example/one", CreatedAt: 300},
		EventRecord{Tool: "compute_lease", SessionID: "real-a", ArgsSanitized: `{"action":"heartbeat"}`, CreatedAt: 310},
		EventRecord{Tool: "agent_lease", SessionID: "real-a", ArgsSanitized: `{"action": " Renew "}`, CreatedAt: 320},
		EventRecord{Tool: "a", SessionID: "default", TransportSessionID: "T-1", Repo: "example/one", Repos: []string{"example/two"}, CreatedAt: 400},
		EventRecord{Tool: "a", SessionID: "default", CreatedAt: 500},
		EventRecord{Tool: "a", SessionID: "real-late", CreatedAt: 1001},
	)
	runs, res := listCalls(t, cs, RunCallsQuery{SinceUnix: 100, UntilUnix: 1000})
	if len(runs) != 2 || res.NoSession != 1 || res.Truncated {
		t.Fatalf("%+v", res)
	}
	a := runs["real-a"]
	if a.LastErrorAt != 200 || a.LastErrorTool != "a" {
		t.Errorf("newest error: %+v", a)
	}
	if a.Calls != 5 || a.Errors != 1 || a.FirstAt != 100 || a.LastAt != 200 {
		t.Errorf("presence calls count but are no activity: %+v", a)
	}
	if fmt.Sprint(a.AgentIDs, a.Repos, a.Models, a.Clients) != "[two one] [example/one example/two] [m] [c]" {
		t.Errorf("names: %+v", a)
	}
	if tr := runs["T-1"]; tr.SessionKey != "" || tr.Calls != 1 {
		t.Errorf("transport session: %+v", tr)
	}

	runs, res = listCalls(t, cs, RunCallsQuery{UntilUnix: 1000, AllowRepo: func(repo string) bool { return repo == "example/one" }})
	if len(runs) != 1 || runs["real-a"].Calls != 2 || runs["real-a"].Errors != 0 || res.NoSession != 0 {
		t.Errorf("only calls whose repos are all allowed: %+v", res)
	}
}

func TestListRunCalls_NewestFirstAndLimit(t *testing.T) {
	cs, err := OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	const day = 86400
	var events []EventRecord
	for i := range 40 { // a busy last minute and older calls far apart
		at := int64(30*day - i)
		if i >= 30 {
			at = int64((40 - i) * day)
		}
		events = append(events, EventRecord{Tool: "a", SessionID: fmt.Sprintf("real-%d", i), CreatedAt: at})
	}
	insertCalls(t, cs, events...)
	for limit := 1; limit <= 41; limit++ {
		runs, res := listCalls(t, cs, RunCallsQuery{SinceUnix: 0, UntilUnix: 30 * day, MaxCalls: limit})
		if want := min(limit, 40); len(runs) != want || res.Scanned != want || res.Truncated != (limit < 40) {
			t.Fatalf("limit %d: %d runs, truncated=%v", limit, len(runs), res.Truncated)
		}
		if limit < 40 && res.CompleteSinceUnix != events[limit-1].CreatedAt+1 {
			t.Fatalf("limit %d: complete since %d", limit, res.CompleteSinceUnix)
		}
	}

	// More calls in one second than the limit.
	same := make([]EventRecord, 20)
	for i := range same {
		same[i] = EventRecord{Tool: "a", SessionID: "real-same", CreatedAt: 50 * day}
	}
	insertCalls(t, cs, same...)
	if runs, res := listCalls(t, cs, RunCallsQuery{SinceUnix: 40 * day, UntilUnix: 60 * day, MaxCalls: 5}); runs["real-same"].Calls != 5 || !res.Truncated || res.CompleteSinceUnix != 50*day+1 {
		t.Errorf("one busy second: %+v", res)
	}
}
