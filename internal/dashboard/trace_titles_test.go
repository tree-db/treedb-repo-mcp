package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestHandleListTraces_TitlesAndInternals(t *testing.T) {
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
	const known, other = "11111111-aaaa-bbbb-cccc-000000000001", "11111111-aaaa-bbbb-cccc-000000000002"
	for _, in := range []coord.TouchPresenceInput{
		{AgentID: "agent-a", SessionID: known, Repo: "example/one", Lane: "Search ranking", CurrentWork: "Writing tests"},
		{AgentID: "agent-b", SessionID: other, Repo: "example/two", CurrentWork: "Fixing the build"},
	} {
		if _, err := svc.TouchPresence(ctx, in); err != nil {
			t.Fatal(err)
		}
	}

	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	chat := func(trace, session, repo string, start int64) traces.SpanRecord {
		return traces.SpanRecord{TraceID: trace, SpanID: trace, SessionID: session, Repo: repo, OpName: "chat", Status: "ok", StartNs: start}
	}
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{
		chat("t-known", strings.ToUpper(known), "", 50),
		chat("t-one", known, "example/one", 40),
		chat("t-mixed", other, "example/one", 30),
		chat("t-unknown", "22222222-aaaa-bbbb-cccc-000000000003", "", 20),
		{TraceID: "t-plumbing", SpanID: "p", OpName: "auth", Status: "ok", StartNs: 60},
	}); err != nil {
		t.Fatal(err)
	}

	h := NewStandalone(memory.NewService(st), svc)
	h.SetTraceStore(ts)
	list := func(query string, scope *traces.SecurityContext) map[string]titledTrace {
		t.Helper()
		h.SetTraceScopeResolver(func(*http.Request) *traces.SecurityContext { return scope })
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/traces"+query, nil))
		var body struct {
			Traces []titledTrace `json:"traces"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("%s: code=%d err=%v body=%s", query, rec.Code, err, rec.Body)
		}
		out := map[string]titledTrace{}
		for _, tr := range body.Traces {
			out[tr.TraceID] = tr
		}
		return out
	}

	all := list("", nil)
	if got := all["t-known"]; got.Title != "Search ranking" || got.SessionAgentID != "agent-a" || got.SessionRepo != "example/one" || got.AgentID != "" || got.Repo != "" {
		t.Errorf("known session: %+v", got)
	}
	if got := all["t-mixed"]; got.Title != "Fixing the build" || got.Repo != "example/one" || got.SessionRepo != "" {
		t.Errorf("current work is the second choice, and a stored repo is kept: %+v", got)
	}
	if got := all["t-unknown"]; got.Title != "" || got.SessionAgentID != "" {
		t.Errorf("unknown session must stay as it is: %+v", got)
	}
	if got := all["t-plumbing"]; !got.Internal {
		t.Errorf("internals are listed and marked by default: %+v", got)
	}
	if got := list("?include_internal=0", nil); len(got) != 4 || got["t-plumbing"].TraceID != "" {
		t.Errorf("include_internal=0 returned %d traces", len(got))
	}

	scoped := list("", &traces.SecurityContext{AllowedRepos: []string{"example/one"}})
	if got := scoped["t-one"]; got.TraceID == "" || got.Title != "" {
		t.Errorf("a title can be from another repo, so a repo-limited caller gets none: %+v", got)
	}
	if got := scoped["t-mixed"]; got.TraceID == "" || got.Title != "" || got.SessionAgentID != "" {
		t.Errorf("an agent in another repo must not be shown: %+v", got)
	}
	if got := list("", &traces.SecurityContext{RedactPayloads: true})["t-known"]; got.Title != "" || got.SessionAgentID != "agent-a" {
		t.Errorf("redacted caller: %+v", got)
	}
	// Records without a tenant are never matched to a tenant's caller.
	row := []traces.TraceSummary{{TraceID: "x", SessionID: known}}
	for _, scope := range []*traces.SecurityContext{{TenantID: "tenant-a"}, {ACLGroups: []string{"team"}}} {
		if got := h.titleTraces(row, scope)[0]; got.Title != "" || got.SessionAgentID != "" || got.SessionRepo != "" {
			t.Errorf("scope %+v got %+v", scope, got)
		}
	}
	if got := NewStandalone(nil, nil).titleTraces(row, nil); len(got) != 1 || got[0].TraceID != "x" {
		t.Errorf("no coordination service: %+v", got)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/traces?include_internal=maybe", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad include_internal: code=%d", rec.Code)
	}
}
