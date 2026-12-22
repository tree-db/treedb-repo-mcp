package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestTracesOfRegisteredAgent(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(config.Config{DataDir: filepath.Join(t.TempDir(), "mem-db"), DisableGitHub: true, DisableWatch: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	const session = "11111111-aaaa-bbbb-cccc-000000000001"
	if _, err := svc.TouchPresence(ctx, coord.TouchPresenceInput{AgentID: "Search-Worker", SessionID: session, Repo: "example/one"}); err != nil {
		t.Fatal(err)
	}
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	now := time.Now().UnixNano()
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{
		{TraceID: "trace-auto", SpanID: "a", SessionID: session, AgentID: "auto-11111111", Repo: "example/two", OpName: "chat", Status: "error", StartNs: now},
		{TraceID: "trace-other", SpanID: "b", SessionID: "22222222-aaaa-bbbb-cccc-000000000002", Repo: "example/two", OpName: "chat", Status: "ok", StartNs: now},
	}); err != nil {
		t.Fatal(err)
	}
	h := NewStandalone(memory.NewService(st), svc)
	h.SetTraceStore(ts)
	type body struct {
		TotalTraces int    `json:"total_traces"`
		ErrorSpans  int    `json:"error_spans"`
		Found       bool   `json:"found"`
		Field       string `json:"field"`
		Value       string `json:"value"`
	}
	get := func(path string, scope *traces.SecurityContext) (out body) {
		t.Helper()
		h.SetTraceScopeResolver(func(*http.Request) *traces.SecurityContext { return scope })
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: code=%d err=%v body=%s", path, rec.Code, err, rec.Body)
		}
		return out
	}

	for _, agent := range []string{"Search-Worker", "search-worker", "auto-11111111"} {
		if got := get("/api/traces?window=24h&agent_id="+agent, nil); got.TotalTraces != 1 {
			t.Errorf("list of %s: %+v", agent, got)
		}
		if got := get("/api/traces/rollups?window=24h&agent_id="+agent, nil); got.TotalTraces != 1 || got.ErrorSpans != 1 {
			t.Errorf("totals of %s: %+v", agent, got)
		}
	}
	if got := get("/api/traces?window=24h&agent_id=search-worker&session_id="+session, nil); got.TotalTraces != 1 {
		t.Errorf("agent and session: %+v", got)
	}

	// An agent has no tenant, and one of another repo is not to be shown.
	hidden := []*traces.SecurityContext{{TenantID: "t"}, {ACLGroups: []string{"g"}}, {AllowedRepos: []string{"example/two"}}}
	for _, scope := range hidden {
		if got := get("/api/traces?window=24h&agent_id=search-worker", scope); got.TotalTraces != 0 {
			t.Errorf("scope %+v lists %+v", scope, got)
		}
		if got := get("/api/traces/find?id=search-worker", scope); got.Found {
			t.Errorf("scope %+v finds %+v", scope, got)
		}
	}
	for text, want := range map[string]body{
		"SEARCH-worker": {Found: true, Field: "agent_id", Value: "Search-Worker"},
		"trace-auto":    {Found: true, Field: "trace_id", Value: "trace-auto"},
		session[:8]:     {Found: true, Field: "session_id", Value: session},
		"nothing-here":  {},
	} {
		if got := get("/api/traces/find?id="+text, nil); got != want {
			t.Errorf("find %q: %+v, want %+v", text, got, want)
		}
	}
	other := &traces.SecurityContext{AllowedRepos: []string{"example/one"}}
	for _, text := range []string{"trace-auto", session, "auto-11111111", session[:8]} {
		if got := get("/api/traces/find?id="+text, other); got.Found {
			t.Errorf("a caller of another repo finds %q: %+v", text, got)
		}
		if got := get("/api/traces/find?id="+text, hidden[2]); !got.Found {
			t.Errorf("a caller of the repo does not find %q", text)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/traces/find?id=+", nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "id is required") {
		t.Errorf("empty id: %d %s", rec.Code, rec.Body)
	}
}
