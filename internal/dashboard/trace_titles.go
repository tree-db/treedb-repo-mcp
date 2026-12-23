package dashboard

import (
	"cmp"
	"context"
	"strings"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// titledTrace is a trace summary with what the coordination service knows about
// its session.
type titledTrace struct {
	traces.TraceSummary
	Title string `json:"title,omitempty"`
	// Set only when the trace itself names no agent or repo. They are apart from
	// agent_id and repo because the list filters match only what a trace recorded.
	SessionAgentID string `json:"session_agent_id,omitempty"`
	SessionRepo    string `json:"session_repo,omitempty"`
}

// titleTraces adds agent, repo and title from the coordination service. Rows
// with no known session, or that the caller's scope does not cover, stay as
// they are.
func (h *Handler) titleTraces(list []traces.TraceSummary, scope *traces.SecurityContext) []titledTrace {
	out := make([]titledTrace, len(list))
	sessions := make([]string, 0, len(list))
	for i := range list {
		out[i].TraceSummary = list[i]
		if list[i].SessionID != "" {
			sessions = append(sessions, list[i].SessionID)
		}
	}
	svc := h.coordService()
	if svc == nil || len(sessions) == 0 || scopeHidesCoordination(scope) {
		return out
	}
	bySession := svc.SessionAgents(sessions)
	for i := range out {
		row := &out[i]
		agent, ok := pickSessionAgent(bySession[strings.ToLower(strings.TrimSpace(row.SessionID))], row.AgentID, scope)
		if !ok {
			continue
		}
		if row.AgentID == "" {
			row.SessionAgentID = agent.AgentID
		}
		if row.Repo == "" {
			row.SessionRepo = agent.Repo
		}
		if scopeShowsTitles(scope) {
			row.Title = agent.Title()
		}
	}
	return out
}

// coordinationScope adds the tenant of the engine's principal to scope.
func coordinationScope(ctx context.Context, scope *traces.SecurityContext) *traces.SecurityContext {
	p, ok := collections.PrincipalFromContext(ctx)
	if !ok || p.AllowBypass || (scope != nil && scope.TenantID != "") {
		return scope
	}
	cp := traces.SecurityContext{}
	if scope != nil {
		cp = *scope
	}
	// A principal with no tenant cannot read coordination metadata without one.
	cp.TenantID = cmp.Or(p.TenantID, "__engine_rls_restricted__")
	return &cp
}

// scopeHidesCoordination: agents and MCP calls have no tenant or access groups, so
// a caller limited by either cannot be shown them.
func scopeHidesCoordination(scope *traces.SecurityContext) bool {
	return scope != nil && (scope.TenantID != "" || len(scope.ACLGroups) > 0)
}

// scopeShowsTitles: a display name can hold prompt text, and the other fields are
// free text. An agent keeps its title when it moves to another repo, so a caller
// limited to some repos could see text about one it may not read.
func scopeShowsTitles(scope *traces.SecurityContext) bool {
	return scope == nil || (!scope.RedactPayloads && len(scope.AllowedRepos) == 0)
}

// pickSessionAgent prefers the agent the trace names, then the newest one.
func pickSessionAgent(agents []coord.SessionAgent, agentID string, scope *traces.SecurityContext) (coord.SessionAgent, bool) {
	var newest *coord.SessionAgent
	for i := range agents {
		a := &agents[i]
		if !scopeAllowsRepo(scope, a.Repo) {
			continue
		}
		if agentID != "" && strings.EqualFold(a.AgentID, agentID) {
			return *a, true
		}
		if newest == nil {
			newest = a
		}
	}
	if newest == nil {
		return coord.SessionAgent{}, false
	}
	return *newest, true
}

func scopeAllowsRepo(scope *traces.SecurityContext, repo string) bool {
	if scope == nil || len(scope.AllowedRepos) == 0 {
		return true
	}
	repo = strings.TrimSpace(repo)
	for _, allowed := range scope.AllowedRepos {
		if allowed = strings.TrimSpace(allowed); allowed != "" && strings.EqualFold(allowed, repo) {
			return true
		}
	}
	return false
}
