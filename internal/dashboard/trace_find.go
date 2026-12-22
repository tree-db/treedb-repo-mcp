package dashboard

import (
	"net/http"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// agentSessions returns the sessions of an agent, if the caller may see it.
func (h *Handler) agentSessions(r *http.Request, agentID string, scope *traces.SecurityContext) []string {
	if a, ok := h.registeredAgent(r, agentID, scope); ok {
		return a.Sessions()
	}
	return nil
}

func (h *Handler) registeredAgent(r *http.Request, agentID string, scope *traces.SecurityContext) (coord.RegisteredAgent, bool) {
	svc := h.coordService()
	if svc == nil || strings.TrimSpace(agentID) == "" || scopeHidesCoordination(coordinationScope(r.Context(), scope)) {
		return coord.RegisteredAgent{}, false
	}
	a, ok := svc.RegisteredAgent(agentID)
	return a, ok && scopeAllowsRepo(scope, a.Repo)
}

// handleFindTraceID says whether a text is a trace, a session or an agent.
func (h *Handler) handleFindTraceID(w http.ResponseWriter, r *http.Request) {
	text := strings.TrimSpace(r.URL.Query().Get("id"))
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	type answer struct {
		Enabled bool   `json:"enabled"`
		Found   bool   `json:"found"`
		Field   string `json:"field,omitempty"` // trace_id, session_id or agent_id
		Value   string `json:"value,omitempty"`
	}
	ts := h.traceStoreRef()
	if ts == nil {
		writeJSON(w, http.StatusOK, answer{})
		return
	}
	scope := h.traceScopeForRequest(r)
	var visible func(traces.NamedID) (bool, error)
	if scope != nil || coordinationScope(r.Context(), nil) != nil {
		visible = func(id traces.NamedID) (bool, error) { return canSeeID(r, ts, id, scope) }
	}
	id, found, err := ts.FindID(r.Context(), text, visible, "trace_id", "session_id", "agent_id")
	if err != nil {
		h.logHTTPError(r, http.StatusInternalServerError, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !found {
		a, ok := h.registeredAgent(r, text, scope)
		if !ok {
			writeJSON(w, http.StatusOK, answer{Enabled: true})
			return
		}
		id = traces.NamedID{Field: "agent_id", Value: a.AgentID}
	}
	writeJSON(w, http.StatusOK, answer{Enabled: true, Found: true, Field: id.Field, Value: id.Value})
}

// canSeeID reports whether a caller may read any span with this ID.
func canSeeID(r *http.Request, ts *traces.TraceStore, id traces.NamedID, scope *traces.SecurityContext) (bool, error) {
	if id.Field == "trace_id" {
		_, found, err := ts.GetTraceTree(r.Context(), id.Value, scope)
		return found, err
	}
	q := traces.ListTracesQuery{Limit: 1, Scope: scope}
	if id.Field == "session_id" {
		q.SessionID = id.Value
	} else {
		q.AgentID = id.Value
	}
	res, err := ts.ListTraces(r.Context(), q)
	return len(res.Traces) > 0, err
}
