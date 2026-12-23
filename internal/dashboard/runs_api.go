package dashboard

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const (
	defaultRunLimit = 50
	maxRunLimit     = 200
	maxRunSpans     = 25000
	maxRunCalls     = 25000
)

// runSource says how much of one source the list is based on.
type runSource struct {
	Name  string `json:"name"`  // agents | traces | mcp_calls
	State string `json:"state"` // complete | partial | missing | hidden | failed
	// CompleteSince is set for a partial source: older data was not all read.
	CompleteSince string `json:"complete_since,omitempty"`
}

type runsResponse struct {
	Runs         []*runRow               `json:"runs"`
	Total        int                     `json:"total"`
	TotalPartial bool                    `json:"total_partial,omitempty"` // there can be more than total
	Limit        int                     `json:"limit"`
	Offset       int                     `json:"offset"`
	Since        string                  `json:"since"`
	Until        string                  `json:"until"` // send this for the next pages
	Sources      []runSource             `json:"sources"`
	Unlisted     int                     `json:"unlisted_mcp_calls"` // calls that name no session
	Facets       map[string][]facetValue `json:"facets"`
	Outcome      *runOutcome             `json:"outcome"`
}

// handleListRuns serves GET /api/runs.
func (h *Handler) handleListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fail := func(msg string) { writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg}) }
	now := time.Now().UTC()
	_, window, ok := parseTraceWindowParam(q.Get("window"))
	if !ok {
		fail("invalid window parameter (expected 1h|24h|7d|30d)")
		return
	}
	sinceNs, err := parseTraceTimestampParam(q.Get("since"))
	if err != nil {
		fail("invalid since parameter (expected unix seconds or RFC3339)")
		return
	}
	untilNs, err := parseTraceTimestampParam(q.Get("until"))
	if err != nil {
		fail("invalid until parameter (expected unix seconds or RFC3339)")
		return
	}
	// MCP calls are stored with whole seconds. End before the current one, so that
	// later pages do not find calls that the first page could not have.
	until := now.Truncate(time.Second).Add(-1)
	if untilNs > 0 {
		until = time.Unix(0, untilNs).UTC()
	}
	since := until.Add(-window)
	if sinceNs > 0 {
		since = time.Unix(0, sinceNs).UTC()
	}
	if since.After(until) {
		fail("since must be <= until")
		return
	}
	limit, offset := defaultRunLimit, 0
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if limit, err = strconv.Atoi(raw); err != nil || limit <= 0 {
			fail("invalid limit parameter")
			return
		}
		limit = min(limit, maxRunLimit)
	}
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if offset, err = strconv.Atoi(raw); err != nil || offset < 0 {
			fail("invalid offset parameter")
			return
		}
	}
	scope := h.traceScopeForRequest(r)
	repoName := h.runRepoNamer(scope)
	filter := runFilter{
		Repo:   repoName(q.Get("repo")),
		Client: strings.TrimSpace(q.Get("client")),
		Model:  strings.TrimSpace(q.Get("model")),
		Agent:  strings.TrimSpace(q.Get("agent")),
		Status: strings.ToLower(strings.TrimSpace(q.Get("status"))),
		Query:  q.Get("q"),
	}
	switch filter.Status {
	case "", "working", "blocked", "done", "idle", "inactive", noRunStatus, registeredRunStatus:
	default:
		fail("invalid status parameter (expected working|blocked|done|idle|inactive|none|registered)")
		return
	}

	src := h.readRunSources(r, scope, since, until)
	if r.Context().Err() != nil {
		return
	}
	partial := false
	for _, s := range src.states {
		partial = partial || s.State == "partial" || s.State == "failed"
	}
	rows, facets := filterRuns(joinRuns(src.agents, src.spans, src.calls, joinOptions{
		Now: now, Since: since, Until: until, Canonical: repoName, ShowTitles: scopeShowsTitles(scope),
		CallsRead: src.states[2].State == "complete" || src.states[2].State == "partial", CheckQuiet: src.showQuiet(until),
	}), filter)
	outcome := h.addOutcomes(r.Context(), scope, rows, src)
	page := []*runRow{}
	if offset < len(rows) {
		page = rows[offset:min(len(rows), offset+limit)]
	}
	h.addFindings(page, outcome)
	if r.Context().Err() != nil {
		return
	}
	writeJSON(w, http.StatusOK, runsResponse{
		Runs: page, Total: len(rows), TotalPartial: partial, Limit: limit, Offset: offset,
		Since: since.Format(time.RFC3339Nano), Until: until.Format(time.RFC3339Nano),
		Sources: src.states[:], Unlisted: src.noSession, Facets: facets, Outcome: outcome,
	})
}

type runSources struct {
	agents    []coord.SessionPresence
	spans     []traces.RunSpans
	calls     []telemetry.RunCalls
	noSession int
	states    [3]runSource // agents, traces, mcp_calls
}

// showQuiet reports whether the last events before until were all read. Without
// them, a run can look quiet that is not.
func (src *runSources) showQuiet(until time.Time) bool {
	for _, s := range src.states {
		if s.State == "failed" {
			return false
		}
		if s.State != "partial" {
			continue
		}
		if from, err := time.Parse(time.RFC3339Nano, s.CompleteSince); err != nil || from.After(until.Add(-quietAfter)) {
			return false
		}
	}
	return true
}

// readRunSources reads each source once, all at the same time.
func (h *Handler) readRunSources(r *http.Request, scope *traces.SecurityContext, since, until time.Time) *runSources {
	ctx := r.Context()
	src := &runSources{states: [3]runSource{
		{Name: "agents", State: "missing"}, {Name: "traces", State: "missing"}, {Name: "mcp_calls", State: "missing"},
	}}
	var allowRepo func(string) bool
	if scope != nil && len(scope.AllowedRepos) > 0 {
		allowRepo = func(repo string) bool { return scopeAllowsRepo(scope, repo) }
	}
	hidden := scopeHidesCoordination(scope)
	covered := func(s *runSource, err error, truncated bool, completeSince time.Time) {
		switch {
		case err != nil:
			s.State = "failed"
		case truncated:
			s.State, s.CompleteSince = "partial", completeSince.UTC().Format(time.RFC3339Nano)
		default:
			s.State = "complete"
		}
	}

	var wg sync.WaitGroup
	if svc := h.coordService(); svc != nil {
		if hidden {
			src.states[0].State = "hidden"
		} else {
			wg.Go(func() {
				// All of them: an older record still tells whose a newer trace is.
				src.agents = svc.SessionPresences(ctx, allowRepo)
				// Older records are not read. A period of 30 days starts a moment before that.
				oldest := time.Now().Add(-coord.MaxMessageTTLSec * time.Second)
				covered(&src.states[0], nil, since.Before(oldest.Add(-time.Minute)), oldest)
			})
		}
	}
	if ts := h.traceStoreRef(); ts != nil {
		wg.Go(func() {
			res, err := ts.ListRunSpans(ctx, traces.RunSpansQuery{
				SinceNs: since.UnixNano(), UntilNs: until.UnixNano(),
				MaxScanSpans: maxRunSpans, Scope: scope, SessionKey: coord.SessionKey,
			})
			src.spans = res.Runs
			covered(&src.states[1], err, res.Truncated, time.Unix(0, res.CompleteSinceNs))
		})
	}
	if h.md != nil && h.md.ControlStore() != nil {
		if hidden {
			src.states[2].State = "hidden"
		} else {
			wg.Go(func() {
				res, err := h.md.ControlStore().ListRunCalls(ctx, telemetry.RunCallsQuery{
					SinceUnix: since.Unix(), UntilUnix: until.Unix(), MaxCalls: maxRunCalls,
					SessionKey: coord.SessionKey, AllowRepo: allowRepo,
				})
				src.calls, src.noSession = res.Runs, res.NoSession
				covered(&src.states[2], err, res.Truncated, time.Unix(res.CompleteSinceUnix, 0))
			})
		}
	}
	wg.Wait()
	return src
}

// runRepoNamer returns the current name of a repo. A caller limited to some repos
// keeps the stored name when it may not see the current one.
func (h *Handler) runRepoNamer(scope *traces.SecurityContext) func(string) string {
	known := make(map[string]string)
	return func(repo string) string {
		name, ok := known[repo]
		if !ok {
			name = h.canonicalRepoFilter(repo)
			if name != "" && !scopeAllowsRepo(scope, name) {
				name = strings.TrimSpace(repo)
			}
			known[repo] = name
		}
		return name
	}
}
