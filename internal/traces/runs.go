package traces

import (
	"context"
	"errors"
	"strings"
	"time"
)

// mcpServerClient is the client name on spans that this server writes for its own
// MCP calls. The control store holds the same calls.
const mcpServerClient = "treedb-mcp"

// RunSpansQuery asks for the spans of a period, added up per client session.
type RunSpansQuery struct {
	SinceNs, UntilNs int64 // inclusive
	MaxScanSpans     int   // default DefaultMaxScanSpans
	Scope            *SecurityContext
	// SessionKey returns the key a session ID is joined by, or "" when the ID does
	// not name one session.
	SessionKey func(sessionID string) string
}

// RunSpans adds up the spans of one session, or of one trace without a session.
type RunSpans struct {
	SessionKey string // empty for a trace without a session
	SessionID  string // as stored on the newest span
	TraceID    string // the newest trace
	RootOpName string // the newest root span name that says more than its kind
	Traces     int
	Spans      int

	// Newest first, unless the caller has a tenant.
	AgentIDs, Repos, Models, Clients []string

	// Only spans that show work count as activity. LastNs is the latest end.
	FirstNs, LastNs int64
	ShowsWork       bool

	InputTokens, OutputTokens, CacheReadTokens, CacheCreateTokens int64

	CostUSD       float64
	CostKnown     bool // a span has a cost, which can be zero
	CostEstimated bool // any part is estimated
	Errors        int  // without ServerErrors
	LastErrorNs   int64
	LastErrorType string // can be empty

	// The calls that this server recorded as spans.
	ServerCalls, ServerErrors int
	ServerLastNs              int64
	ServerLastErrorNs         int64
	ServerLastErrorTool       string

	sessionNs, traceNs, rootNs int64
}

// RunSpansResult holds the totals per session and what the scan covered.
type RunSpansResult struct {
	Runs      []RunSpans
	Scanned   int
	Truncated bool
	// CompleteSinceNs is set when Truncated: older spans were not all read.
	CompleteSinceNs int64
}

// ListRunSpans reads the newest spans of a period once and adds them up per client
// session. A span without a usable session ID follows its trace when that trace has
// exactly one session. Otherwise the trace is a run of its own.
func (s *TraceStore) ListRunSpans(ctx context.Context, q RunSpansQuery) (RunSpansResult, error) {
	var res RunSpansResult
	if s == nil {
		return res, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	maxScan := q.MaxScanSpans
	if maxScan <= 0 {
		maxScan = DefaultMaxScanSpans
	}

	type traceRuns struct {
		loose    *RunSpans // spans without a session
		sessions []*RunSpans
	}
	byTrace := make(map[string]*traceRuns)
	var inOrder []*traceRuns
	bySession := make(map[string]*RunSpans)
	keys := make(map[string]string) // session ID -> key
	var runs []*RunSpans            // in the order they were found
	oldest := q.UntilNs

	visit := func(rec *SpanRecord) {
		if oldest == 0 || rec.StartNs < oldest {
			oldest = rec.StartNs
		}
		key, seen := keys[rec.SessionID]
		if !seen && rec.SessionID != "" {
			key = q.SessionKey(rec.SessionID)
			keys[rec.SessionID] = key
		}
		tr := byTrace[rec.TraceID]
		if tr == nil {
			tr = &traceRuns{}
			byTrace[rec.TraceID] = tr
			inOrder = append(inOrder, tr)
		}
		var run *RunSpans
		if key == "" {
			if tr.loose == nil {
				tr.loose = &RunSpans{Traces: 1}
				runs = append(runs, tr.loose)
			}
			run = tr.loose
		} else {
			if run = bySession[key]; run == nil {
				run = &RunSpans{SessionKey: key}
				bySession[key] = run
				runs = append(runs, run)
			}
			known := false
			for _, other := range tr.sessions {
				known = known || other == run
			}
			if !known {
				tr.sessions = append(tr.sessions, run)
				run.Traces++
			}
		}
		run.addSpan(rec)
	}
	scanned, truncated, err := s.scanFilteredSpans(ctx, spanScanFilter{
		sinceNs:      q.SinceNs,
		untilNs:      q.UntilNs,
		maxScanSpans: maxScan,
		scope:        compileScope(q.Scope),
	}, visit)
	if err != nil {
		return res, err
	}
	for _, tr := range inOrder {
		if tr.loose != nil && len(tr.sessions) == 1 {
			tr.sessions[0].merge(tr.loose)
			tr.loose.Traces = 0
		}
	}

	res.Scanned, res.Truncated = scanned, truncated
	if truncated {
		res.CompleteSinceNs = oldest + 1 // more spans can start at the same time
	}
	res.Runs = make([]RunSpans, 0, len(runs))
	for _, run := range runs {
		if run.Traces > 0 {
			res.Runs = append(res.Runs, *run)
		}
	}
	return res, nil
}

func (r *RunSpans) addSpan(rec *SpanRecord) {
	r.Spans++
	if rec.SessionID != "" && (r.SessionID == "" || rec.StartNs > r.sessionNs) {
		r.SessionID, r.sessionNs = rec.SessionID, rec.StartNs
	}
	if r.TraceID == "" || rec.StartNs > r.traceNs {
		r.TraceID, r.traceNs = rec.TraceID, rec.StartNs
	}
	if rec.ParentSpanID == "" && namesWork(rec.OpName) && (r.RootOpName == "" || rec.StartNs > r.rootNs) {
		r.RootOpName, r.rootNs = rec.OpName, rec.StartNs
	}
	r.AgentIDs = addName(r.AgentIDs, rec.AgentID)
	r.Repos = addName(r.Repos, rec.Repo)
	r.Models = addName(r.Models, rec.Model)

	failed := strings.EqualFold(rec.Status, "error") || rec.ErrorType != ""
	end := rec.StartNs + max(rec.DurationMs, 0)*int64(time.Millisecond)
	if rec.Client == mcpServerClient {
		r.ShowsWork = true
		r.ServerCalls++
		if failed {
			r.ServerErrors++
			if end > r.ServerLastErrorNs {
				r.ServerLastErrorNs, r.ServerLastErrorTool = end, rec.ToolName
			}
		}
		// Registering a turn updates the agent's status. It is no work.
		if rec.ToolName != "register_turn" {
			r.ServerLastNs = max(r.ServerLastNs, end)
		}
		return
	}
	r.Clients = addName(r.Clients, rec.Client)
	if failed {
		r.Errors++
		if end > r.LastErrorNs {
			r.LastErrorNs, r.LastErrorType = end, rec.ErrorType
		}
	}
	if spanShowsWork(rec) {
		r.ShowsWork = true
		r.addPeriod(rec.StartNs, end)
	}
	r.InputTokens += rec.InputTokens
	r.OutputTokens += rec.OutputTokens
	r.CacheReadTokens += rec.CacheReadTokens
	r.CacheCreateTokens += rec.CacheCreateTokens
	r.CostUSD += rec.CostUSD
	r.CostKnown = r.CostKnown || rec.CostUSD > 0 || rec.CostSource != ""
	r.CostEstimated = r.CostEstimated || rec.CostSource == costEstimated
}

func (r *RunSpans) addPeriod(first, last int64) {
	if r.FirstNs == 0 || first < r.FirstNs {
		r.FirstNs = first
	}
	r.LastNs = max(r.LastNs, last)
}

// merge adds the spans of o, which belong to a trace that r already counts.
func (r *RunSpans) merge(o *RunSpans) {
	r.Spans += o.Spans
	if o.traceNs > r.traceNs {
		r.TraceID, r.traceNs = o.TraceID, o.traceNs
	}
	if o.RootOpName != "" && (r.RootOpName == "" || o.rootNs > r.rootNs) {
		r.RootOpName, r.rootNs = o.RootOpName, o.rootNs
	}
	for _, list := range []struct {
		dst *[]string
		src []string
	}{{&r.AgentIDs, o.AgentIDs}, {&r.Repos, o.Repos}, {&r.Models, o.Models}, {&r.Clients, o.Clients}} {
		for _, v := range list.src {
			*list.dst = addName(*list.dst, v)
		}
	}
	r.ShowsWork = r.ShowsWork || o.ShowsWork
	if o.LastNs > 0 {
		r.addPeriod(o.FirstNs, o.LastNs)
	}
	r.InputTokens += o.InputTokens
	r.OutputTokens += o.OutputTokens
	r.CacheReadTokens += o.CacheReadTokens
	r.CacheCreateTokens += o.CacheCreateTokens
	r.CostUSD += o.CostUSD
	r.CostKnown = r.CostKnown || o.CostKnown
	r.CostEstimated = r.CostEstimated || o.CostEstimated
	r.Errors += o.Errors
	if o.LastErrorNs > r.LastErrorNs {
		r.LastErrorNs, r.LastErrorType = o.LastErrorNs, o.LastErrorType
	}
	r.ServerCalls += o.ServerCalls
	r.ServerErrors += o.ServerErrors
	if o.ServerLastErrorNs > r.ServerLastErrorNs {
		r.ServerLastErrorNs, r.ServerLastErrorTool = o.ServerLastErrorNs, o.ServerLastErrorTool
	}
	r.ServerLastNs = max(r.ServerLastNs, o.ServerLastNs)
}

// namesWork reports whether a root span name says more than what kind of span it is.
func namesWork(op string) bool {
	switch op {
	case "", "chat", "execute_tool", "user_input", "log_event", "generic", "invoke_agent":
		return false
	}
	return true
}

func addName(list []string, v string) []string {
	if v = strings.TrimSpace(v); v == "" {
		return list
	}
	for _, have := range list {
		if strings.EqualFold(have, v) {
			return list
		}
	}
	return append(list, v)
}
