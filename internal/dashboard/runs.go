package dashboard

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// quietAfter is how long a working run can go without a model or tool event before
// it is marked as quiet.
const quietAfter = 10 * time.Minute

// A run is one client session. Agents, traces and MCP calls belong to the same run
// only when they name the same session ID; see coord.SessionKey. Without one, an
// agent, a trace or an MCP transport session is a run of its own. Nothing is joined
// by agent name, repo, host or time.
type runRow struct {
	Key       string `json:"key"`
	SessionID string `json:"session_id,omitempty"`
	Title     string `json:"title,omitempty"`

	Agents  []runAgent `json:"agents"`
	Repos   []string   `json:"repos"`   // as registered by the agents, then from traces, then from MCP calls
	Models  []string   `json:"models"`  // same order
	Clients []string   `json:"clients"` // same order

	RegisteredAt int64 `json:"registered_at,omitempty"` // when an agent was first seen in this session, in Unix seconds

	Status string `json:"status,omitempty"` // the agent's activity state; empty when no agent registered
	Quiet  bool   `json:"quiet,omitempty"`

	// Unix seconds, 0 when not known. Activity is a model or tool event. Presence
	// only changes last_seen_at.
	FirstActivityAt int64 `json:"first_activity_at,omitempty"`
	LastActivityAt  int64 `json:"last_activity_at,omitempty"`
	LastSeenAt      int64 `json:"last_seen_at,omitempty"`

	Traces            int      `json:"traces"`
	TraceID           string   `json:"trace_id,omitempty"`         // the newest one
	TraceSessionID    string   `json:"trace_session_id,omitempty"` // the session ID as the traces store it
	InputTokens       int64    `json:"input_tokens,omitempty"`
	OutputTokens      int64    `json:"output_tokens,omitempty"`
	CacheReadTokens   int64    `json:"cache_read_tokens,omitempty"`
	CacheCreateTokens int64    `json:"cache_create_tokens,omitempty"`
	CostUSD           *float64 `json:"cost_usd,omitempty"` // left out when no cost is known
	CostEstimated     bool     `json:"cost_estimated,omitempty"`
	TraceErrors       int      `json:"trace_errors"`

	MCPCalls     int    `json:"mcp_calls"`
	MCPErrors    int    `json:"mcp_errors"`
	MCPSessionID string `json:"mcp_session_id,omitempty"` // the session ID as the calls store it

	// The newest of the errors that are counted here, in Unix seconds, and either
	// the error type of a trace or the MCP tool that failed.
	LastErrorAt   int64  `json:"last_error_at,omitempty"`
	LastErrorType string `json:"last_error_type,omitempty"`
	LastErrorTool string `json:"last_error_tool,omitempty"`

	Links  []*runLink `json:"links,omitempty"`
	Rating *runRating `json:"rating,omitempty"`
}

type runAgent struct {
	AgentID    string `json:"agent_id"`
	Registered bool   `json:"registered,omitempty"` // false: only named by a trace or an MCP call
	LastSeenAt int64  `json:"last_seen_at,omitempty"`
}

type joinOptions struct {
	Now, Since, Until time.Time
	Canonical         func(repo string) string
	ShowTitles        bool
	// CallsRead is false when the MCP calls are not available. The spans that this
	// server wrote for its own calls then stand in for them. Otherwise they are
	// ignored: they do not name every repo that a call used.
	CallsRead bool
	// CheckQuiet is false when the newest events were not all read.
	CheckQuiet bool
}

type runParts struct {
	key      string
	presence *coord.SessionPresence
	spans    *traces.RunSpans
	calls    *telemetry.RunCalls
}

// joinRuns returns one row per client session, newest first.
func joinRuns(agents []coord.SessionPresence, spans []traces.RunSpans, calls []telemetry.RunCalls, opt joinOptions) []*runRow {
	byKey := make(map[string]*runParts, len(agents)+len(spans)+len(calls))
	order := make([]*runParts, 0, len(agents)+len(spans)+len(calls))
	part := func(key string) *runParts {
		p := byKey[key]
		if p == nil {
			p = &runParts{key: key}
			byKey[key] = p
			order = append(order, p)
		}
		return p
	}
	for i := range agents {
		a := &agents[i]
		key := "session:" + a.SessionKey
		if a.SessionKey == "" {
			key = "agent:" + strings.ToLower(a.Agents[0].AgentID)
		}
		part(key).presence = a
	}
	for i := range spans {
		s := &spans[i]
		key := "session:" + s.SessionKey
		if s.SessionKey == "" {
			key = "trace:" + s.TraceID
		}
		part(key).spans = s
	}
	for i := range calls {
		c := &calls[i]
		key := "session:" + c.SessionKey
		if c.SessionKey == "" {
			key = "mcp:" + c.SessionID
		}
		part(key).calls = c
	}

	rows := make([]*runRow, 0, len(order))
	for _, p := range order {
		if p.calls == nil {
			if p.presence == nil && (!p.spans.ShowsWork || (opt.CallsRead && p.spans.LastNs == 0)) {
				continue // internal client plumbing, or calls that are listed or hidden elsewhere
			}
			if p.spans == nil && (p.presence.LastSeenAt < opt.Since.Unix() || p.presence.FirstSeenAt > opt.Until.Unix()) {
				continue // the agent was not there in the period
			}
		}
		rows = append(rows, p.row(opt))
	}
	until := opt.Until.Unix()
	slices.SortFunc(rows, func(a, b *runRow) int {
		return cmp.Or(cmp.Compare(b.sortTime(until), a.sortTime(until)), cmp.Compare(a.Key, b.Key))
	})
	return rows
}

func (p *runParts) row(opt joinOptions) *runRow {
	r := &runRow{Key: p.key, Agents: []runAgent{}, Repos: []string{}, Models: []string{}, Clients: []string{}}
	addNames := func(agents, repos, models, clients []string) {
		for _, id := range agents {
			if !slices.ContainsFunc(r.Agents, func(a runAgent) bool { return strings.EqualFold(a.AgentID, id) }) {
				r.Agents = append(r.Agents, runAgent{AgentID: id})
			}
		}
		for _, repo := range repos {
			r.Repos = addFold(r.Repos, opt.Canonical(repo))
		}
		for _, m := range models {
			r.Models = addFold(r.Models, m)
		}
		for _, c := range clients {
			r.Clients = addFold(r.Clients, c)
		}
	}
	addActivity := func(first, last int64) {
		if last <= 0 {
			return
		}
		if r.FirstActivityAt == 0 || first < r.FirstActivityAt {
			r.FirstActivityAt = first
		}
		// A client's clock can be ahead.
		r.LastActivityAt = max(r.LastActivityAt, min(last, opt.Now.Unix()))
	}

	if a := p.presence; a != nil {
		r.SessionID, r.Status, r.LastSeenAt, r.RegisteredAt = a.SessionID, a.Status, a.LastSeenAt, a.FirstSeenAt
		for _, agent := range a.Agents {
			r.Agents = append(r.Agents, runAgent{AgentID: agent.AgentID, Registered: true, LastSeenAt: agent.LastSeenAt})
			addNames(nil, []string{agent.Repo}, []string{agent.Model}, []string{agent.Client})
			if r.Title == "" && opt.ShowTitles {
				r.Title = agent.Title()
			}
		}
	}
	if s := p.spans; s != nil {
		r.TraceSessionID, r.TraceID, r.Traces = s.SessionID, s.TraceID, s.Traces
		r.SessionID = cmp.Or(r.SessionID, s.SessionID)
		if s.SessionKey == "" {
			r.SessionID, r.TraceSessionID = "", "" // a placeholder names no session
		}
		if opt.ShowTitles {
			r.Title = cmp.Or(r.Title, s.RootOpName)
		}
		addNames(s.AgentIDs, s.Repos, s.Models, s.Clients)
		addActivity(s.FirstNs/int64(time.Second), s.LastNs/int64(time.Second))
		if !opt.CallsRead {
			addActivity(s.ServerLastNs/int64(time.Second), s.ServerLastNs/int64(time.Second))
		}
		r.InputTokens, r.OutputTokens = s.InputTokens, s.OutputTokens
		r.CacheReadTokens, r.CacheCreateTokens = s.CacheReadTokens, s.CacheCreateTokens
		if s.CostKnown {
			cost := s.CostUSD
			r.CostUSD, r.CostEstimated = &cost, s.CostEstimated
		}
		r.TraceErrors = s.Errors
		r.LastErrorAt, r.LastErrorType = min(s.LastErrorNs/int64(time.Second), opt.Now.Unix()), s.LastErrorType
		if !opt.CallsRead {
			r.MCPCalls, r.MCPErrors = s.ServerCalls, s.ServerErrors
			if s.ServerLastErrorNs > s.LastErrorNs {
				r.LastErrorAt, r.LastErrorType, r.LastErrorTool = min(s.ServerLastErrorNs/int64(time.Second), opt.Now.Unix()), "", s.ServerLastErrorTool
			}
		}
	}
	if c := p.calls; c != nil {
		r.MCPSessionID = c.SessionID
		if c.SessionKey != "" {
			r.SessionID = cmp.Or(r.SessionID, c.SessionID)
		}
		addNames(c.AgentIDs, c.Repos, c.Models, c.Clients)
		addActivity(c.FirstAt, c.LastAt)
		r.MCPCalls, r.MCPErrors = c.Calls, c.Errors
		if c.LastErrorAt > r.LastErrorAt {
			r.LastErrorAt, r.LastErrorType, r.LastErrorTool = c.LastErrorAt, "", c.LastErrorTool
		}
	}

	end := opt.Until
	if end.After(opt.Now) {
		end = opt.Now
	}
	r.Quiet = opt.CheckQuiet && r.Status == "working" && r.LastActivityAt > 0 &&
		opt.Now.Sub(end) <= time.Minute && // an older period says nothing about now
		end.Unix()-r.LastActivityAt > int64(quietAfter/time.Second)
	return r
}

// sortTime is the last activity, or without any the last time an agent was seen. A
// heartbeat after the period does not move a run further up than its end.
func (r *runRow) sortTime(until int64) int64 {
	if r.LastActivityAt > 0 {
		return r.LastActivityAt
	}
	return min(r.LastSeenAt, until)
}

func addFold(list []string, v string) []string {
	if v = strings.TrimSpace(v); v == "" || containsFold(list, v) {
		return list
	}
	return append(list, v)
}

func containsFold(list []string, v string) bool {
	return slices.ContainsFunc(list, func(have string) bool { return strings.EqualFold(have, v) })
}

type runFilter struct {
	Repo, Client, Model, Agent, Status, Query string
}

// noRunStatus is the status filter for runs that no agent registered.
const noRunStatus = "none"

// registeredRunStatus is the status filter for runs that an agent registered.
const registeredRunStatus = "registered"

// facetValue is a filter value and how many runs have it.
type facetValue struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

const maxFacetValues = 50

// filterRuns returns the matching runs, and for each list filter the values to choose
// from. Their counts respect the other filters but not the filter itself.
func filterRuns(rows []*runRow, f runFilter) ([]*runRow, map[string][]facetValue) {
	names := [...]string{"repo", "client", "model", "status"}
	registeredOnly := f.Status == registeredRunStatus
	if registeredOnly {
		f.Status = ""
	}
	wanted := [...]string{f.Repo, f.Client, f.Model, f.Status}
	var counts [len(names)]map[string]*facetValue
	for i := range counts {
		counts[i] = make(map[string]*facetValue)
	}
	query := strings.ToLower(strings.TrimSpace(f.Query))
	matched := make([]*runRow, 0, len(rows))
	for _, r := range rows {
		if !r.hasAgent(f.Agent) || !r.mentions(query) || (registeredOnly && r.Status == "") {
			continue
		}
		values := [...][]string{r.Repos, r.Clients, r.Models, {cmp.Or(r.Status, noRunStatus)}}
		misses, missed := 0, 0
		for i, want := range wanted {
			if want != "" && !containsFold(values[i], want) {
				misses, missed = misses+1, i
			}
		}
		if misses == 0 {
			matched = append(matched, r)
		}
		for i := range names {
			if misses > 1 || (misses == 1 && missed != i) {
				continue
			}
			for _, v := range values[i] {
				key := strings.ToLower(v)
				if counts[i][key] == nil {
					counts[i][key] = &facetValue{Value: v}
				}
				counts[i][key].Count++
			}
		}
	}
	facets := make(map[string][]facetValue, len(names))
	for i, name := range names {
		list := make([]facetValue, 0, len(counts[i]))
		for _, v := range counts[i] {
			list = append(list, *v)
		}
		slices.SortFunc(list, func(a, b facetValue) int {
			return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Value, b.Value))
		})
		facets[name] = list[:min(len(list), maxFacetValues)]
	}
	return matched, facets
}

func (r *runRow) hasAgent(id string) bool {
	return id == "" || slices.ContainsFunc(r.Agents, func(a runAgent) bool { return strings.EqualFold(a.AgentID, id) })
}

// mentions looks for lower-case text in what the row shows about itself.
func (r *runRow) mentions(query string) bool {
	_, id, _ := strings.Cut(r.Key, ":")
	if query == "" || strings.Contains(strings.ToLower(r.Title), query) || strings.Contains(strings.ToLower(id), query) {
		return true
	}
	return slices.ContainsFunc(r.Agents, func(a runAgent) bool { return strings.Contains(strings.ToLower(a.AgentID), query) })
}
