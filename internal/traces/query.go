package traces

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DefaultTraceLimit is the default number of traces returned by ListTraces.
	DefaultTraceLimit = 50
	// MaxTraceLimit is the hard upper bound on ListTraces.Limit.
	MaxTraceLimit = 500
	// DefaultMaxScanSpans is the default deterministic scan cap for ListTraces and ComputeRollups.
	DefaultMaxScanSpans = 20000
	// DefaultRollupWindow is the default lookback window for ComputeRollups when SinceNs is 0.
	DefaultRollupWindow = 24 * time.Hour
	// DefaultAdaptiveColumnarMinWindow is the minimum effective rollup time span
	// above which ComputeRollups routes to the typed_column_part columnar fast path.
	// Windows <= 24h route to the start_ns_desc B+Tree row scan unless ForceColumnar is set.
	DefaultAdaptiveColumnarMinWindow = 24 * time.Hour
	// maxTopErrorGroups caps the number of error groups returned by ComputeRollups.
	maxTopErrorGroups = 10
	hourNs            = int64(time.Hour)
)

// ErrInvalidQuery is wrapped by errors about the parameters of a query.
var ErrInvalidQuery = errors.New("traces: invalid query")

func isErrorSpan(rec *SpanRecord) bool {
	return strings.EqualFold(rec.Status, "error") || rec.ErrorType != ""
}

func formatNs(ns int64) string { return time.Unix(0, ns).UTC().Format(time.RFC3339Nano) }

// SecurityContext defines optional Stage 0 row-level security (RLS) filtering
// and payload redaction rules enforced at the TraceStore query boundary.
// When nil (default local/single-user mode), queries run with zero filtering overhead.
type SecurityContext struct {
	TenantID       string   `json:"tenant_id,omitempty"`
	AllowedRepos   []string `json:"allowed_repos,omitempty"`
	ACLGroups      []string `json:"acl_groups,omitempty"`
	RedactPayloads bool     `json:"redact_payloads,omitempty"`
}

// Scope is an ergonomic alias for SecurityContext.
type Scope = SecurityContext

type compiledScope struct {
	raw            *SecurityContext
	tenantID       string
	allowedRepos   map[string]struct{}
	aclGroups      map[string]struct{}
	aclGroupList   []string
	redactPayloads bool
}

func compileScope(sc *SecurityContext) *compiledScope {
	if sc == nil {
		return nil
	}
	cs := &compiledScope{
		raw:            sc,
		tenantID:       strings.TrimSpace(sc.TenantID),
		redactPayloads: sc.RedactPayloads,
	}
	if len(sc.AllowedRepos) > 0 {
		cs.allowedRepos = make(map[string]struct{}, len(sc.AllowedRepos))
		for _, r := range sc.AllowedRepos {
			if low := strings.ToLower(strings.TrimSpace(r)); low != "" {
				cs.allowedRepos[low] = struct{}{}
			}
		}
	}
	if len(sc.ACLGroups) > 0 {
		cs.aclGroups = make(map[string]struct{}, len(sc.ACLGroups))
		for _, g := range sc.ACLGroups {
			if low := strings.ToLower(strings.TrimSpace(g)); low != "" {
				cs.aclGroups[low] = struct{}{}
			}
		}
		if len(cs.aclGroups) > 0 {
			cs.aclGroupList = make([]string, 0, len(cs.aclGroups))
			for g := range cs.aclGroups {
				cs.aclGroupList = append(cs.aclGroupList, g)
			}
			slices.Sort(cs.aclGroupList)
		}
	}
	return cs
}

func (cs *compiledScope) allows(rec *SpanRecord) bool {
	if cs == nil {
		return true
	}
	if cs.tenantID != "" && rec.TenantID != cs.tenantID {
		return false
	}
	if len(cs.allowedRepos) > 0 {
		if _, ok := cs.allowedRepos[strings.ToLower(strings.TrimSpace(rec.Repo))]; !ok {
			return false
		}
	}
	if len(cs.aclGroups) > 0 {
		matched := false
		for _, g := range rec.ACLGroups {
			if _, ok := cs.aclGroups[strings.ToLower(strings.TrimSpace(g))]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func stripSpanPayloads(rec *SpanRecord) {
	if rec == nil {
		return
	}
	rec.InputText = ""
	rec.OutputText = ""
	rec.ToolArgsJSON = ""
	rec.ToolResultText = ""
	rec.ErrorMessage = ""
	rec.AttributesJSON = ""
	rec.ErrorGroup = "" // it can confirm a guessed message
	rec.PayloadStripped = true
}

// ListTracesQuery configures filtered, bounded trace listing.
type ListTracesQuery struct {
	AgentID string
	// AgentSessions are the sessions of AgentID. Their spans match AgentID as well,
	// because most clients do not record which agent they are.
	AgentSessions []string
	SessionID     string
	Repo          string
	Client        string
	Model         string
	ToolName      string
	Status        string
	SinceNs       int64 // inclusive lower bound on start_ns (0 = unbounded)
	UntilNs       int64 // inclusive upper bound on start_ns (0 = unbounded)
	Query         string
	Limit         int // default 50, hard cap 500
	Offset        int // default 0
	MaxScanSpans  int // default 20,000; a search answered by the text index has its own bounds
	Scope         *SecurityContext
	// HideInternal leaves out internal traces before the limit is applied. It
	// has no effect with Query: a text search returns every match.
	HideInternal bool
	// AfterTraceID leaves out traces whose latest match is exactly at UntilNs and
	// whose ID is not after it. See TraceSearchInfo.
	AfterTraceID string
	// Snippets adds the text around the match to each listed trace.
	Snippets bool
}

// TraceSummary aggregates one trace from matched spans for list views.
type TraceSummary struct {
	TraceID           string   `json:"trace_id"`
	RootSpanID        string   `json:"root_span_id,omitempty"`
	RootOpName        string   `json:"root_op_name,omitempty"`
	SessionID         string   `json:"session_id,omitempty"`
	AgentID           string   `json:"agent_id,omitempty"`
	Client            string   `json:"client,omitempty"`
	Host              string   `json:"host,omitempty"`
	Repo              string   `json:"repo,omitempty"`
	Provider          string   `json:"provider,omitempty"`
	Model             string   `json:"model,omitempty"`
	Status            string   `json:"status"`
	ErrorType         string   `json:"error_type,omitempty"`
	ErrorCount        int      `json:"error_count,omitempty"`
	SpanCount         int      `json:"span_count"`
	StartNs           int64    `json:"start_ns"`
	LatestStartNs     int64    `json:"latest_start_ns"`
	DurationMs        int64    `json:"duration_ms"`
	InputTokens       int64    `json:"input_tokens,omitempty"`
	OutputTokens      int64    `json:"output_tokens,omitempty"`
	ReasoningTokens   int64    `json:"reasoning_tokens,omitempty"`
	CacheReadTokens   int64    `json:"cache_read_tokens,omitempty"`
	CacheCreateTokens int64    `json:"cache_create_tokens,omitempty"`
	CostUSD           float64  `json:"cost_usd,omitempty"`
	CostEstimated     bool     `json:"cost_estimated,omitempty"` // any part is estimated
	Tools             []string `json:"tools,omitempty"`
	// Internal marks client plumbing: no prompt, model, tokens, errors, chat or
	// tool call in any span of the listed period. It is never set for a text search,
	// which sees only the spans that matched the text.
	Internal bool `json:"internal,omitempty"`

	// Set only when Snippets is asked for: the text around a match in the newest
	// matching span, and the field it is from.
	MatchField   string `json:"match_field,omitempty"`
	MatchSnippet string `json:"match_snippet,omitempty"`
	matchSpanID  string
}

// spanShowsWork reports whether a span makes its trace more than client plumbing.
func spanShowsWork(rec *SpanRecord) bool {
	return rec.Model != "" || rec.ToolName != "" || rec.OpName == "chat" || rec.OpName == "execute_tool" || rec.OpName == "user_input" ||
		rec.ErrorType != "" || strings.EqualFold(rec.Status, "error") ||
		rec.InputTokens != 0 || rec.OutputTokens != 0 || rec.ReasoningTokens != 0 ||
		rec.CacheReadTokens != 0 || rec.CacheCreateTokens != 0
}

// ListTracesResult holds paginated trace summaries and scan bounds telemetry.
type ListTracesResult struct {
	Traces        []TraceSummary   `json:"traces"`
	TotalTraces   int              `json:"total_traces"`
	TotalPartial  bool             `json:"total_partial,omitempty"` // there can be more than TotalTraces
	ScannedSpans  int              `json:"scanned_spans"`
	ExecutionPath string           `json:"execution_path,omitempty"`
	Truncated     bool             `json:"truncated"`
	HasMore       bool             `json:"has_more,omitempty"`
	BM25Used      bool             `json:"bm25_used,omitempty"`
	Search        *TraceSearchInfo `json:"search,omitempty"` // set only for a text query
	// OlderUntil is the until value (RFC 3339) that continues this list with older
	// traces, and OlderAfter, if set, goes with it. Both are empty at the end of the
	// list, and for a text search, which has its own in Search. A trace that also has
	// older spans can come back there.
	OlderUntil string `json:"older_until,omitempty"`
	OlderAfter string `json:"older_after,omitempty"`
}

// SpanNode represents one span and its ordered children in a reconstructed trace tree.
type SpanNode struct {
	Span     SpanRecord  `json:"span"`
	Children []*SpanNode `json:"children,omitempty"`
	// HasPayload is set only by OmitPayloads: the span has payload text that was
	// left out of this response. It is never stored.
	HasPayload bool `json:"has_payload,omitempty"`

	// Set only by GetTraceTurns, and never stored. Label and Decision come from
	// attributes, so a redacted caller does not get them.
	Label         string   `json:"label,omitempty"`
	Decision      string   `json:"decision,omitempty"`
	MergedSpanIDs []string `json:"merged_span_ids,omitempty"`
}

// TraceTree is the full cycle-safe nested span tree for one trace_id.
type TraceTree struct {
	TraceID           string      `json:"trace_id"`
	Roots             []*SpanNode `json:"roots"`
	SpanCount         int         `json:"span_count"`
	StartNs           int64       `json:"start_ns"`
	EndNs             int64       `json:"end_ns"`
	DurationMs        int64       `json:"duration_ms"`
	InputTokens       int64       `json:"input_tokens,omitempty"`
	OutputTokens      int64       `json:"output_tokens,omitempty"`
	ReasoningTokens   int64       `json:"reasoning_tokens,omitempty"`
	CacheReadTokens   int64       `json:"cache_read_tokens,omitempty"`
	CacheCreateTokens int64       `json:"cache_create_tokens,omitempty"`
	CostUSD           float64     `json:"cost_usd,omitempty"`
	CostEstimated     bool        `json:"cost_estimated,omitempty"` // any part is estimated
	ErrorCount        int         `json:"error_count,omitempty"`
	HasCycles         bool        `json:"has_cycles,omitempty"`
}

// RollupQuery configures trace/span KPI aggregations.
type RollupQuery struct {
	Window        time.Duration // default 24h when SinceNs == 0
	SinceNs       int64         // optional explicit inclusive lower bound
	UntilNs       int64         // optional explicit inclusive upper bound
	Repo          string
	Client        string
	Model         string
	AgentID       string
	AgentSessions []string // see ListTracesQuery
	SessionID     string
	MaxScanSpans  int // default 20,000 for row_scan; explicit >0 cap also bounds columnar scans
	Scope         *SecurityContext
	ForceColumnar bool // force typed_column_part columnar scan even for windows <= DefaultAdaptiveColumnarMinWindow
}

// ErrorGroup summarizes recurring span errors in a rollup window. Spans group by
// normalized error message, or by error type alone when the message is empty,
// encrypted, or redacted by Scope. Encrypted and plain errors never share a group.
type ErrorGroup struct {
	ErrorType     string   `json:"error_type"`            // most common type in the group
	ErrorTypes    []string `json:"error_types,omitempty"` // most common first, at most maxErrorTypesPerGroup
	Fingerprint   string   `json:"fingerprint"`           // stable group ID, or OtherErrorGroup for the overflow group
	Count         int      `json:"count"`
	SampleTraceID string   `json:"sample_trace_id"`
	SampleMessage string   `json:"sample_message,omitempty"` // message of the newest span in the group, at most 4 KiB
}

// TraceRollups holds aggregated KPI metrics over a time window.
type TraceRollups struct {
	Window            string            `json:"window,omitempty"`
	TotalSpans        int               `json:"total_spans"`
	TotalTraces       int               `json:"total_traces"`
	ErrorSpans        int               `json:"error_spans"`
	InputTokens       int64             `json:"input_tokens"`
	OutputTokens      int64             `json:"output_tokens"`
	ReasoningTokens   int64             `json:"reasoning_tokens"`
	CacheReadTokens   int64             `json:"cache_read_tokens"`
	CacheCreateTokens int64             `json:"cache_create_tokens"`
	CacheHitPct       float64           `json:"cache_hit_pct"`
	CostUSD           float64           `json:"cost_usd"`
	CostEstimated     bool              `json:"cost_estimated,omitempty"` // any part is estimated
	P50LatencyMs      float64           `json:"p50_latency_ms"`
	P95LatencyMs      float64           `json:"p95_latency_ms"`
	LatencySamples    int               `json:"latency_samples"`   // spans with duration_ms > 0; the percentiles mean nothing when 0
	LatencyErrorPct   float64           `json:"latency_error_pct"` // largest error of the percentiles; 0 when they are exact
	TopErrors         []ErrorGroup      `json:"top_errors"`
	CoveredFrom       string            `json:"covered_from,omitempty"` // RFC 3339 period that the totals describe
	CoveredTo         string            `json:"covered_to,omitempty"`
	Complete          bool              `json:"complete"`  // the covered period is the whole requested one
	Truncated         bool              `json:"truncated"` // the opposite of Complete
	ColumnarAggUsed   bool              `json:"columnar_agg_used,omitempty"`
	DocFetches        int               `json:"doc_fetches,omitempty"`
	ExecutionPath     string            `json:"execution_path,omitempty"`
	MetricPaths       map[string]string `json:"metric_paths,omitempty"`

	oldestNs int64 // when Truncated, the start of the counted period
}

// filter returns the scan filter of q, without rounding the window.
func (q *RollupQuery) filter(now time.Time) spanScanFilter {
	sinceNs := q.SinceNs
	if sinceNs == 0 {
		win := q.Window
		if win <= 0 {
			win = DefaultRollupWindow
		}
		sinceNs = now.Add(-win).UnixNano()
	}
	maxScan := q.MaxScanSpans
	if maxScan <= 0 {
		maxScan = defaultMaxScanSpans
	}
	return spanScanFilter{
		agentID:       strings.TrimSpace(q.AgentID),
		agentSessions: q.AgentSessions,
		sessionID:     strings.TrimSpace(q.SessionID),
		repo:          strings.TrimSpace(q.Repo),
		client:        strings.TrimSpace(q.Client),
		model:         strings.TrimSpace(q.Model),
		sinceNs:       sinceNs,
		untilNs:       q.UntilNs,
		maxScanSpans:  maxScan,
		needPayloads:  false, // metadata-only scan: never allocate heavy payload strings
		scope:         compileScope(q.Scope),
	}
}

type spanScanFilter struct {
	agentID       string
	agentSessions []string // spans of these sessions match agentID too
	sessionID     string
	repo          string
	client        string
	model         string
	toolName      string
	status        string
	sinceNs       int64
	untilNs       int64
	queryLower    string
	maxScanSpans  int
	needPayloads  bool
	scope         *compiledScope
	coverage      *scanCoverage // filled in by the scan, if set
}

// scanCoverage says how far a newest-first scan got.
type scanCoverage struct {
	spans  int   // spans checked, without those the caller may not see
	lastNs int64 // start of the last span read
	hidden bool  // the caller may not see that span
}

// resumeNs returns the oldest time that a scan which stopped early has covered in full.
func (c scanCoverage) resumeNs(untilNs int64) int64 {
	// More spans can have the time of the last one, so the next page starts with
	// that time, unless this page did not get past it.
	stopped, past := c.lastNs+1, c.lastNs
	if c.hidden {
		// Do not tell the caller the time of a span of others.
		past -= past % int64(time.Second)
		stopped = past + int64(time.Second)
	}
	if untilNs > 0 && stopped > untilNs {
		stopped = past
	}
	return stopped
}

// setOlder says where the next page starts. gapNs is the time of the newest trace that
// was found but not checked, and gapAfter the ID of the one before it if that has the
// same time. stoppedNs is what a scan that stopped early covered. Both times can be 0.
func (res *ListTracesResult) setOlder(q *ListTracesQuery, gapNs int64, gapAfter string, stoppedNs int64) {
	var next int64
	after := ""
	if n := len(res.Traces); res.HasMore && n > 0 {
		next, after = res.Traces[n-1].LatestStartNs, res.Traces[n-1].TraceID
	} else if stoppedNs > 0 {
		next = stoppedNs - 1
	}
	if gapNs > next || (gapNs > 0 && gapNs == next && gapAfter < after) {
		next, after = gapNs, gapAfter
	}
	if next > 0 && next >= q.SinceNs {
		res.OlderUntil, res.OlderAfter = searchCursor(next), after
	}
}

func (f *spanScanFilter) matchesStructured(rec *SpanRecord) bool {
	if !f.scope.allows(rec) {
		return false
	}
	if f.sinceNs > 0 && rec.StartNs < f.sinceNs {
		return false
	}
	if f.untilNs > 0 && rec.StartNs > f.untilNs {
		return false
	}
	if f.agentID != "" {
		if rec.AgentID != f.agentID && !(rec.SessionID != "" && slices.Contains(f.agentSessions, rec.SessionID)) {
			return false
		}
	} else if len(f.agentSessions) > 0 {
		if rec.SessionID == "" || !slices.Contains(f.agentSessions, rec.SessionID) {
			return false
		}
	}
	if f.sessionID != "" && rec.SessionID != f.sessionID {
		return false
	}
	if f.repo != "" && rec.Repo != f.repo {
		return false
	}
	if f.client != "" && !strings.EqualFold(rec.Client, f.client) {
		return false
	}
	if f.model != "" && rec.Model != f.model {
		return false
	}
	if f.toolName != "" && rec.ToolName != f.toolName {
		return false
	}
	if strings.EqualFold(f.status, "error") {
		return spanFailed(rec) // as errors are counted
	}
	if f.status != "" && !strings.EqualFold(rec.Status, f.status) {
		return false
	}
	return true
}

func spanFailed(rec *SpanRecord) bool {
	return rec.ErrorType != "" || strings.EqualFold(rec.Status, "error")
}

func (f *spanScanFilter) hasStructuredFilters() bool {
	if f.scope != nil && (f.scope.tenantID != "" || len(f.scope.allowedRepos) > 0 || len(f.scope.aclGroups) > 0) {
		return true
	}
	return f.sinceNs > 0 ||
		f.untilNs > 0 ||
		f.agentID != "" ||
		len(f.agentSessions) > 0 ||
		f.sessionID != "" ||
		f.repo != "" ||
		f.client != "" ||
		f.model != "" ||
		f.toolName != "" ||
		f.status != ""
}

// countsAsWork reports whether a span of a listed trace shows work that the caller
// may see. It can be newer than the listed period: the end of that can be the start of
// a page, and the pages before do not have this trace.
func (f *spanScanFilter) countsAsWork(rec *SpanRecord) bool {
	return f.scope.allows(rec) && (f.sinceNs <= 0 || rec.StartNs >= f.sinceNs) && spanShowsWork(rec)
}

// hidesSpans reports whether a trace can have spans that this filter leaves out,
// other than by time or scope.
func (f *spanScanFilter) hidesSpans() bool {
	return f.agentID != "" || f.sessionID != "" || f.repo != "" || f.client != "" ||
		f.model != "" || f.toolName != "" || f.status != ""
}

func (f *spanScanFilter) matches(rec *SpanRecord) bool {
	if !f.matchesStructured(rec) {
		return false
	}
	if f.queryLower != "" {
		if !spanMatchesQuery(rec, f.queryLower, f.needPayloads) {
			return false
		}
	}
	return true
}

func spanMatchesQuery(rec *SpanRecord, qLow string, includePayloads bool) bool {
	if containsFold(rec.TraceID, qLow) ||
		containsFold(rec.SpanID, qLow) ||
		containsFold(rec.SessionID, qLow) ||
		containsFold(rec.AgentID, qLow) ||
		containsFold(rec.Repo, qLow) ||
		containsFold(rec.OpName, qLow) ||
		containsFold(rec.Model, qLow) ||
		containsFold(rec.ToolName, qLow) ||
		containsFold(rec.ErrorType, qLow) {
		return true
	}
	if !includePayloads {
		return false
	}
	return containsFold(rec.ErrorMessage, qLow) ||
		containsFold(rec.InputText, qLow) ||
		containsFold(rec.OutputText, qLow) ||
		containsFold(rec.ToolArgsJSON, qLow) ||
		containsFold(rec.ToolResultText, qLow) ||
		containsFold(rec.AttributesJSON, qLow)
}

func containsFold(s, needleLower string) bool {
	if s == "" {
		return false
	}
	return strings.Contains(strings.ToLower(s), needleLower)
}

type traceAcc struct {
	sum       TraceSummary
	endNs     int64
	hasRoot   bool
	showsWork bool
	checked   bool // every span that could show work was read
	unsure    bool // too long to check, so it is listed
	toolSeen  map[string]struct{}
	seenSpans map[string]struct{}
}

func mergeTraceSpan(acc *traceAcc, rec *SpanRecord) {
	if rec.SpanID != "" {
		if acc.seenSpans == nil {
			acc.seenSpans = make(map[string]struct{}, 4)
		}
		acc.seenSpans[rec.SpanID] = struct{}{}
	}
	acc.sum.SpanCount++
	acc.showsWork = acc.showsWork || spanShowsWork(rec)
	if rec.StartNs < acc.sum.StartNs {
		acc.sum.StartNs = rec.StartNs
	}
	if rec.StartNs >= acc.sum.LatestStartNs {
		acc.sum.LatestStartNs = rec.StartNs
		acc.sum.matchSpanID = rec.SpanID
	}
	spanEnd := rec.StartNs + rec.DurationMs*int64(time.Millisecond)
	if spanEnd > acc.endNs {
		acc.endNs = spanEnd
	}
	if rec.ParentSpanID == "" && (!acc.hasRoot || rec.StartNs <= acc.sum.StartNs) {
		acc.hasRoot = true
		acc.sum.RootSpanID = rec.SpanID
		acc.sum.RootOpName = rec.OpName
	} else if acc.sum.RootOpName == "" && rec.OpName != "" {
		acc.sum.RootOpName = rec.OpName
	}
	if acc.sum.SessionID == "" && rec.SessionID != "" {
		acc.sum.SessionID = rec.SessionID
	}
	if acc.sum.AgentID == "" && rec.AgentID != "" {
		acc.sum.AgentID = rec.AgentID
	}
	if acc.sum.Client == "" && rec.Client != "" {
		acc.sum.Client = rec.Client
	}
	if acc.sum.Host == "" && rec.Host != "" {
		acc.sum.Host = rec.Host
	}
	if acc.sum.Repo == "" && rec.Repo != "" {
		acc.sum.Repo = rec.Repo
	}
	if acc.sum.Provider == "" && rec.Provider != "" {
		acc.sum.Provider = rec.Provider
	}
	if acc.sum.Model == "" && rec.Model != "" {
		acc.sum.Model = rec.Model
	}
	if strings.EqualFold(rec.Status, "error") || rec.ErrorType != "" {
		acc.sum.Status = "error"
		acc.sum.ErrorCount++
		if acc.sum.ErrorType == "" && rec.ErrorType != "" {
			acc.sum.ErrorType = rec.ErrorType
		}
	}
	acc.sum.InputTokens += rec.InputTokens
	acc.sum.OutputTokens += rec.OutputTokens
	acc.sum.ReasoningTokens += rec.ReasoningTokens
	acc.sum.CacheReadTokens += rec.CacheReadTokens
	acc.sum.CacheCreateTokens += rec.CacheCreateTokens
	acc.sum.CostUSD += rec.CostUSD
	acc.sum.CostEstimated = acc.sum.CostEstimated || rec.CostSource == costEstimated
	if rec.ToolName != "" {
		if acc.toolSeen == nil {
			acc.toolSeen = make(map[string]struct{}, 4)
		}
		if _, seen := acc.toolSeen[rec.ToolName]; !seen {
			acc.toolSeen[rec.ToolName] = struct{}{}
			acc.sum.Tools = append(acc.sum.Tools, rec.ToolName)
		}
	}
}

// ListTraces queries traces directly from the spans collection using native
// TreeDB secondary indexes (start_ns_desc with deterministic early-stop) and
// typed_column_part Top-K discovery for filtered queries, grouping matched
// spans by trace_id ordered by latest start_ns descending.
func (s *TraceStore) ListTraces(ctx context.Context, q ListTracesQuery) (ListTracesResult, error) {
	if s == nil {
		return ListTracesResult{Traces: []TraceSummary{}}, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ListTracesResult{Traces: []TraceSummary{}}, err
	}
	limit, offset := clampListLimitOffset(q)
	qLow := strings.ToLower(strings.TrimSpace(q.Query))
	if qLow == "" && q.MaxScanSpans <= 0 {
		cs := compileScope(q.Scope)
		f := spanScanFilter{
			agentID:       strings.TrimSpace(q.AgentID),
			agentSessions: q.AgentSessions,
			sessionID:     strings.TrimSpace(q.SessionID),
			repo:          strings.TrimSpace(q.Repo),
			client:        strings.TrimSpace(q.Client),
			model:         strings.TrimSpace(q.Model),
			toolName:      strings.TrimSpace(q.ToolName),
			status:        strings.TrimSpace(q.Status),
			sinceNs:       q.SinceNs,
			untilNs:       q.UntilNs,
			maxScanSpans:  DefaultMaxScanSpans,
			scope:         cs,
		}
		if s.shouldUseColumnarListTraces(ctx, q, f, offset, limit) {
			if res, fallback, err := s.listTracesColumnarTopK(ctx, q, f, limit, offset); err != nil {
				return ListTracesResult{Traces: []TraceSummary{}}, err
			} else if !fallback {
				return res, nil
			}
		}
	}
	canEarlyStop := qLow == "" && q.MaxScanSpans <= 0 && offset <= DefaultMaxScanSpans
	return s.listTracesWithEarlyStop(ctx, q, canEarlyStop)
}

func (s *TraceStore) listTracesWithEarlyStop(ctx context.Context, q ListTracesQuery, canEarlyStop bool) (ListTracesResult, error) {
	res := ListTracesResult{Traces: []TraceSummary{}}
	if s == nil {
		return res, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	limit, offset := clampListLimitOffset(q)
	maxScan := q.MaxScanSpans
	qLow := strings.ToLower(strings.TrimSpace(q.Query))
	if maxScan <= 0 {
		if qLow != "" {
			// Cap default text-query scan to keep unscoped search_traces responsive.
			maxScan = 2000
		} else {
			maxScan = DefaultMaxScanSpans
		}
	}
	target := offset + limit
	if qLow != "" || target > maxScan {
		canEarlyStop = false
	}

	cs := compileScope(q.Scope)
	needPayloads := qLow != "" && (cs == nil || !cs.redactPayloads)

	f := spanScanFilter{
		agentID:       strings.TrimSpace(q.AgentID),
		agentSessions: q.AgentSessions,
		sessionID:     strings.TrimSpace(q.SessionID),
		repo:          strings.TrimSpace(q.Repo),
		client:        strings.TrimSpace(q.Client),
		model:         strings.TrimSpace(q.Model),
		toolName:      strings.TrimSpace(q.ToolName),
		status:        strings.TrimSpace(q.Status),
		sinceNs:       q.SinceNs,
		untilNs:       q.UntilNs,
		queryLower:    qLow,
		maxScanSpans:  maxScan,
		needPayloads:  needPayloads,
		scope:         cs,
	}

	hideInternal := q.HideInternal && qLow == ""
	byTrace := make(map[string]*traceAcc)
	workTraces := 0                           // traces in byTrace that show work
	listedBefore := make(map[string]struct{}) // on the page before, at its last time
	visitSpan := func(rec *SpanRecord) {
		acc, ok := byTrace[rec.TraceID]
		if !ok {
			if qLow == "" && q.AfterTraceID != "" {
				if _, skip := listedBefore[rec.TraceID]; skip {
					return
				}
				if rec.StartNs == q.UntilNs && rec.TraceID <= q.AfterTraceID {
					listedBefore[rec.TraceID] = struct{}{}
					return
				}
			}
			acc = &traceAcc{
				sum: TraceSummary{
					TraceID:       rec.TraceID,
					StartNs:       rec.StartNs,
					LatestStartNs: rec.StartNs,
					Status:        "ok",
				},
				endNs: rec.StartNs + rec.DurationMs*int64(time.Millisecond),
			}
			byTrace[rec.TraceID] = acc
		}
		before := acc.showsWork
		mergeTraceSpan(acc, rec)
		if acc.showsWork && !before {
			workTraces++
		}
	}
	// listed counts the traces found so far that can be returned.
	listed := func() int {
		if hideInternal {
			return workTraces
		}
		return len(byTrace)
	}

	// Deterministic trace-count early stop: when scanning start_ns_desc with
	// no text query and default MaxScanSpans, the first time each matching
	// trace_id appears IS its LatestStartNs. Once `offset + limit` distinct
	// traces are seen (plus any spans sharing the same startNsDesc index key,
	// including negative StartNs which all map to math.MaxInt64), stop scanning
	// and complete multi-span metadata for ONLY the returned page's trace IDs
	// inside the same s.mu.RLock() and pinned read snapshot, bounded by maxScan.
	earlyStopped := false
	hasCutoff := false
	sawExtraDistinctTrace := false
	var cutoffDescKey int64
	visitSpanOrdered := func(rec *SpanRecord, orderedByStartDesc bool) bool {
		if orderedByStartDesc && qLow == "" && q.AfterTraceID != "" {
			if _, exists := byTrace[rec.TraceID]; !exists {
				if _, skip := listedBefore[rec.TraceID]; skip {
					return true
				}
				if rec.StartNs == q.UntilNs && rec.TraceID <= q.AfterTraceID {
					listedBefore[rec.TraceID] = struct{}{}
					return true
				}
			}
		}
		if canEarlyStop && orderedByStartDesc && hasCutoff && startNsDesc(rec.StartNs) > cutoffDescKey {
			acc, exists := byTrace[rec.TraceID]
			isExtra := !exists
			if hideInternal {
				isExtra = (!exists || !acc.showsWork) && spanShowsWork(rec)
			}
			if isExtra || listed() > target {
				sawExtraDistinctTrace = true
			}
			if sawExtraDistinctTrace {
				earlyStopped = true
				return false
			}
		}
		visitSpan(rec)
		if canEarlyStop && orderedByStartDesc && !hasCutoff && listed() >= target {
			hasCutoff = true
			cutoffDescKey = startNsDesc(rec.StartNs)
		}
		return true
	}

	completeSelectedTraces := func(col *collections.Collection, reader *doccodec.Reader, rlsCtx context.Context, view *collections.CollectionReadView, scannedSoFar int) (int, bool, error) {
		if !earlyStopped || len(byTrace) == 0 {
			return 0, false, nil
		}
		type candTrace struct {
			id            string
			latestStartNs int64
		}
		cands := make([]candTrace, 0, len(byTrace))
		for tid, acc := range byTrace {
			cands = append(cands, candTrace{id: tid, latestStartNs: acc.sum.LatestStartNs})
		}
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].latestStartNs != cands[j].latestStartNs {
				return cands[i].latestStartNs > cands[j].latestStartNs
			}
			return cands[i].id < cands[j].id
		})
		// A trace whose newest spans are plumbing may still show work further
		// back, so with hideInternal every candidate is checked in order until
		// target of them are known to show work.
		if !hideInternal && len(cands) > target {
			cands = cands[:target]
		}
		remaining := f.maxScanSpans - scannedSoFar
		extraScanned := 0
		extraTruncated := false
		completed := make(map[string]*traceAcc, min(len(cands), target))
		completedWork := 0
		keep := func(id string, acc *traceAcc) {
			completed[id] = acc
			if acc.showsWork {
				completedWork++
			}
		}
		for idx, c := range cands {
			if hideInternal && completedWork >= target {
				break
			}
			// Pre-offset rows do not appear on the returned page; preserve them
			// in completed so TotalTraces/offset slicing stay exact without
			// paying trace_id metadata fetches for skipped rows.
			if !hideInternal && idx < offset {
				if prev, ok := byTrace[c.id]; ok {
					keep(c.id, prev)
				}
				continue
			}
			if hideInternal && completedWork < offset {
				if prev, ok := byTrace[c.id]; ok && prev.showsWork {
					keep(c.id, prev)
					continue
				}
			}
			if remaining <= 0 {
				extraTruncated = true
				if prev, ok := byTrace[c.id]; ok {
					keep(c.id, prev)
				}
				continue
			}
			spans, readCount, compTruncated, lErr := s.listSpanMetadataByTraceIDLocked(ctx, col, reader, rlsCtx, view, c.id, remaining)
			if lErr != nil {
				return extraScanned, extraTruncated, lErr
			}
			extraScanned += readCount
			remaining -= readCount
			if compTruncated {
				extraTruncated = true
			}
			if len(spans) == 0 {
				if prev, ok := byTrace[c.id]; ok {
					keep(c.id, prev)
				}
				continue
			}
			// If completion was truncated by remaining maxScan budget, NEVER
			// replace the discovered accumulator with an incomplete lookup
			// result; instead preserve the discovered accumulator (which
			// already holds the newest discovered span's LatestStartNs, model,
			// and error metadata) and merge only unseen matching spans.
			if compTruncated {
				if prev, ok := byTrace[c.id]; ok {
					for i := range spans {
						sp := &spans[i]
						if !f.matches(sp) {
							continue
						}
						if sp.SpanID != "" && prev.seenSpans != nil {
							if _, seen := prev.seenSpans[sp.SpanID]; seen {
								continue
							}
						}
						mergeTraceSpan(prev, sp)
					}
					keep(c.id, prev)
					continue
				}
			}
			var acc *traceAcc
			for i := range spans {
				sp := &spans[i]
				if !f.matches(sp) {
					continue
				}
				if acc == nil {
					acc = &traceAcc{
						sum: TraceSummary{
							TraceID:       sp.TraceID,
							StartNs:       sp.StartNs,
							LatestStartNs: sp.StartNs,
							Status:        "ok",
						},
						endNs: sp.StartNs + sp.DurationMs*int64(time.Millisecond),
					}
				}
				mergeTraceSpan(acc, sp)
			}
			if acc != nil {
				for i := range spans {
					acc.showsWork = acc.showsWork || f.countsAsWork(&spans[i])
				}
				acc.checked = true
				keep(c.id, acc)
			} else if prev, ok := byTrace[c.id]; ok {
				keep(c.id, prev)
			}
		}
		byTrace = completed
		return extraScanned, extraTruncated, nil
	}

	var scanned int
	var truncated bool
	var bm25Used bool
	var err error
	onEarlierPage := func(acc *traceAcc) bool {
		return q.AfterTraceID != "" && acc.sum.LatestStartNs == q.UntilNs && acc.sum.TraceID <= q.AfterTraceID
	}
	resumeNs := int64(0) // a text search goes on before this time on the next page
	if qLow != "" {
		forThisPage := func() (n int) {
			for _, acc := range byTrace {
				if !onEarlierPage(acc) {
					n++
				}
			}
			return n
		}
		var sinceNs int64
		var answered bool
		scanned, sinceNs, answered, err = s.searchIndexedSpans(ctx, strings.TrimSpace(q.Query), f, offset+limit+1, forThisPage, visitSpan)
		if err != nil {
			return res, err
		}
		bm25Used = scanned > 0
		truncated = sinceNs > 0
		res.Search = &TraceSearchInfo{Indexed: answered, SinceNs: sinceNs}
		// The scan below covers the same time, so that the next page can go on there.
		f.sinceNs = max(f.sinceNs, sinceNs)
		resumeNs = sinceNs
	}
	stoppedNs := int64(0)
	if !bm25Used {
		var scanTruncated bool
		var coverage scanCoverage
		f.coverage = &coverage
		scanned, scanTruncated, err = s.scanFilteredSpansOrderedStoppable(ctx, f, visitSpanOrdered, completeSelectedTraces)
		if err != nil {
			return res, err
		}
		truncated = truncated || scanTruncated
		if res.Search != nil {
			res.Search.RecentSpans = coverage.spans
			if scanTruncated && coverage.lastNs > 0 {
				resumeNs = max(resumeNs, coverage.resumeNs(f.untilNs))
			}
		} else if scanTruncated && coverage.lastNs > 0 {
			stoppedNs = coverage.resumeNs(f.untilNs)
		}
	}
	res.BM25Used = bm25Used

	found := make([]*traceAcc, 0, len(byTrace))
	for _, acc := range byTrace {
		found = append(found, acc)
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].sum.LatestStartNs != found[j].sum.LatestStartNs {
			return found[i].sum.LatestStartNs > found[j].sum.LatestStartNs
		}
		return found[i].sum.TraceID < found[j].sum.TraceID
	})
	scanTruncated := truncated
	allChecked := true
	gapNs, gapAfter := int64(0), ""
	if qLow == "" && f.hidesSpans() {
		// The work can be in spans the filter left out. Look for it until the page
		// is full, with what is left of the scan limit. Traces that are not checked for
		// lack of it are left to the next page, and the answer is marked as truncated.
		budget := maxScan - scanned
		if hideInternal {
			budget = max(budget, maxScan/4) // or a page could have only one trace
		}
		kept := 0
		for i, acc := range found {
			if kept > offset+limit {
				allChecked = !hideInternal
				break
			}
			if !hideInternal && kept < offset {
				kept++
				continue
			}
			if !acc.showsWork && !acc.checked {
				if budget <= 0 && !hideInternal {
					break // the row is listed anyway
				}
				works, known, read, err := s.traceShowsWork(ctx, &f, acc.sum.TraceID, budget)
				if err != nil {
					return res, err
				}
				budget -= read
				scanned += read
				acc.showsWork, acc.checked = works, known
				if hideInternal && !known {
					truncated = true
					if i > 0 {
						gapNs = acc.sum.LatestStartNs
						if before := &found[i-1].sum; before.LatestStartNs == gapNs {
							gapAfter = before.TraceID
						}
						break
					}
					acc.unsure = true // the next page would not get past it either
				}
			}
			if acc.showsWork || acc.unsure || !hideInternal {
				kept++
			}
		}
	}

	all := make([]TraceSummary, 0, len(found))
	for _, acc := range found {
		if hideInternal && !acc.showsWork && !acc.unsure {
			continue
		}
		if onEarlierPage(acc) || (resumeNs > 0 && acc.sum.LatestStartNs < resumeNs) {
			continue
		}
		// A scan that hit its limit may have stopped before a span that shows work.
		acc.sum.Internal = !acc.showsWork && qLow == "" && (acc.checked || (!f.hidesSpans() && !scanTruncated))
		durMs := (acc.endNs - acc.sum.StartNs) / int64(time.Millisecond)
		if durMs < 0 {
			durMs = 0
		}
		acc.sum.DurationMs = durMs
		if len(acc.sum.Tools) > 1 {
			sort.Strings(acc.sum.Tools)
		}
		all = append(all, acc.sum)
	}

	res.TotalTraces = len(all)
	res.TotalPartial = truncated || sawExtraDistinctTrace || !allChecked
	res.ScannedSpans = scanned
	res.Truncated = truncated
	if offset < len(all) {
		end := min(offset+limit, len(all))
		res.Traces = all[offset:end]
		res.HasMore = sawExtraDistinctTrace || end < len(all)
	}
	if res.Search != nil {
		res.Search.setOlder(all, offset+limit, resumeNs)
	} else {
		res.setOlder(&q, gapNs, gapAfter, stoppedNs)
	}
	if q.Snippets && needPayloads {
		for i := range res.Traces[:min(len(res.Traces), maxSnippetsPerQuery)] {
			t := &res.Traces[i]
			rec, found, err := s.GetSpanScoped(ctx, t.TraceID, t.matchSpanID, q.Scope)
			if err != nil {
				return res, err
			}
			if found {
				t.MatchField, t.MatchSnippet = matchSnippet(&rec, q.Query)
			}
		}
	}
	return res, nil
}

// traceShowsWork looks for a model or tool call, or an error, in every span of the
// trace that f's scope and period allow. It reads at most maxRead spans. known is
// false when it found none and some spans were left unread.
func (s *TraceStore) traceShowsWork(ctx context.Context, f *spanScanFilter, traceID string, maxRead int) (works, known bool, read int, err error) {
	if maxRead <= 0 {
		return false, false, 0, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return false, false, 0, errors.New("traces: store is closed")
	}
	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	ids, more, err := s.findSpanIDsLocked(rlsCtx, col, "trace_id", traceID, maxRead)
	if err != nil {
		return false, false, 0, fmt.Errorf("traces: find by trace_id: %w", err)
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return false, false, 0, err
	}
	defer reader.Close()
	var rawBuf, scratch []byte
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return false, false, read, err
		}
		doc, buf, found, err := reader.GetIntoJSONContext(rlsCtx, id, rawBuf)
		rawBuf = buf
		read++
		if err != nil {
			return false, false, read, err
		}
		if !found || len(doc) == 0 {
			continue
		}
		var rec SpanRecord
		if err := s.decodeSpanForScan(ctx, doc, &rec, &scratch, false); err != nil {
			return false, false, read, err
		}
		if f.countsAsWork(&rec) {
			return true, true, read, nil
		}
	}
	return false, !more, read, nil
}

// findSpanIDsLocked returns at most limit IDs of the spans with this index value that
// rlsCtx may see, and whether there are more. Caller MUST hold s.mu.RLock().
func (s *TraceStore) findSpanIDsLocked(rlsCtx context.Context, col *collections.Collection, indexName, value string, limit int) ([][]byte, bool, error) {
	if !s.opts.EnableEngineRLS {
		return col.FindByIndexValueLimit(indexName, value, limit)
	}
	view, err := col.OpenCollectionReadViewContext(rlsCtx)
	if err == nil {
		defer view.Close()
		var ids [][]byte
		more, visitErr := view.VisitIndexRangeIDs(indexName, collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: value, Inclusive: true},
			Upper: collections.IndexRangeBound{Value: value, Inclusive: true},
			Limit: limit,
		}, func(id []byte) (bool, error) {
			ids = append(ids, bytes.Clone(id))
			return true, rlsCtx.Err()
		})
		if !errors.Is(visitErr, collections.ErrRLSDenied) {
			return ids, more, visitErr
		}
	}
	// A tenant's view cannot be scanned directly. This checks one row at a time
	// and stops at the limit.
	rows, err := col.QueryRowsWithIndexes(rlsCtx, collections.IndexedRowQueryRequest{
		Predicates: []collections.IndexedScalarPredicate{{IndexName: indexName, Op: collections.IndexedPredicateEq, Value: value}},
		Limit:      limit + 1,
	})
	if err != nil {
		return nil, false, err
	}
	ids := make([][]byte, 0, min(len(rows.Rows), limit))
	for _, row := range rows.Rows[:min(len(rows.Rows), limit)] {
		ids = append(ids, row.ID)
	}
	return ids, len(rows.Rows) > limit, nil
}

// listSpanMetadataByTraceIDLocked returns metadata-only SpanRecords for traceID
// using the native TreeDB `trace_id` secondary index without decoding or
// decrypting payloads, ordered in start_ns_desc scan order (StartNs DESC,
// SpanID ASC). Caller MUST hold s.mu.RLock() (never re-acquired here). When
// view is non-nil, reads reuse the same pinned MVCC snapshot as the outer scan.
// Reads are strictly bounded by maxRead (when > 0).
func (s *TraceStore) listSpanMetadataByTraceIDLocked(
	ctx context.Context,
	col *collections.Collection,
	reader *doccodec.Reader,
	rlsCtx context.Context,
	view *collections.CollectionReadView,
	traceID string,
	maxRead int,
) ([]SpanRecord, int, bool, error) {
	if s == nil || col == nil || reader == nil {
		return nil, 0, false, errors.New("traces: store is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, false, err
	}
	traceID = strings.TrimSpace(traceID)
	if traceID == "" || maxRead == 0 {
		return nil, 0, false, nil
	}

	var ids [][]byte
	var idsTruncated bool
	if view != nil {
		opts := collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: traceID, Inclusive: true},
			Upper: collections.IndexRangeBound{Value: traceID, Inclusive: true},
		}
		if maxRead > 0 {
			opts.Limit = maxRead
		}
		trunc, err := view.VisitIndexRangeIDs("trace_id", opts, func(id []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			cp := make([]byte, len(id))
			copy(cp, id)
			ids = append(ids, cp)
			return true, nil
		})
		if err != nil {
			return nil, 0, false, fmt.Errorf("traces: find by trace_id: %w", err)
		}
		idsTruncated = trunc
	} else {
		var err error
		if s.opts.EnableEngineRLS {
			idSet, evalErr := col.EvaluateIndexPredicate(rlsCtx, collections.IndexedScalarPredicate{
				IndexName: "trace_id",
				Op:        collections.IndexedPredicateEq,
				Value:     traceID,
			})
			ids = idSet.IDs
			err = evalErr
		} else {
			ids, err = col.FindByIndexValue("trace_id", traceID)
		}
		if err != nil {
			return nil, 0, false, fmt.Errorf("traces: find by trace_id: %w", err)
		}
		if maxRead > 0 && len(ids) > maxRead {
			ids = ids[:maxRead]
			idsTruncated = true
		}
	}
	if len(ids) == 0 {
		return nil, 0, idsTruncated, nil
	}

	out := make([]SpanRecord, 0, len(ids))
	var rawBuf, scratch []byte
	readCount := 0
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, readCount, idsTruncated, err
		}
		var doc []byte
		var found bool
		var err error
		if view != nil {
			raw, _, ok, gErr := view.GetIntoWithFormat(id, rawBuf[:0])
			rawBuf = raw
			if gErr != nil {
				return nil, readCount, idsTruncated, gErr
			}
			if ok && len(raw) > 0 {
				doc, err = reader.JSON(raw)
				if err != nil {
					return nil, readCount, idsTruncated, err
				}
				found = true
			}
		} else {
			doc, rawBuf, found, err = reader.GetIntoJSONContext(rlsCtx, id, rawBuf)
			if err != nil {
				return nil, readCount, idsTruncated, err
			}
		}
		readCount++
		if !found || len(doc) == 0 {
			continue
		}
		var rec SpanRecord
		if err := s.decodeSpanForScan(ctx, doc, &rec, &scratch, false); err != nil {
			return nil, readCount, idsTruncated, err
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := startNsDesc(out[i].StartNs), startNsDesc(out[j].StartNs)
		if di != dj {
			return di < dj
		}
		return out[i].SpanID < out[j].SpanID
	})
	return out, readCount, idsTruncated, nil
}

// GetTraceTree returns the cycle-safe nested span tree for traceID, applying
// optional Stage 0 RLS Scope filtering and payload redaction.
func (s *TraceStore) GetTraceTree(ctx context.Context, traceID string, scope *SecurityContext) (*TraceTree, bool, error) {
	return s.readTraceTree(ctx, traceID, scope, false)
}

// readTraceTree builds the span tree. turns also groups a flat Claude Code session.
func (s *TraceStore) readTraceTree(ctx context.Context, traceID string, scope *SecurityContext, turns bool) (*TraceTree, bool, error) {
	if s == nil {
		return nil, false, errors.New("traces: nil TraceStore")
	}
	cs := compileScope(scope)
	spans, err := s.ListByTraceID(s.rlsScopeContext(ctx, cs), traceID)
	if err != nil {
		return nil, false, err
	}
	if len(spans) == 0 {
		return nil, false, nil
	}
	visible := make([]SpanRecord, 0, len(spans))
	for i := range spans {
		if cs.allows(&spans[i]) {
			visible = append(visible, spans[i])
		}
	}
	if len(visible) == 0 {
		return nil, false, nil
	}
	// Read the grouping keys before redaction clears the attributes.
	var claudeEvents []claudeEvent
	if turns && isFlatClaudeTrace(visible) {
		claudeEvents = make([]claudeEvent, len(visible))
		for i := range visible {
			claudeEvents[i] = readClaudeEvent(visible[i].AttributesJSON)
			claudeEvents[i].pruned = visible[i].PayloadStripped
		}
	}
	redacted := cs != nil && cs.redactPayloads
	if redacted {
		for i := range visible {
			stripSpanPayloads(&visible[i])
		}
	}

	tree := &TraceTree{
		TraceID:   visible[0].TraceID,
		Roots:     make([]*SpanNode, 0, 2),
		SpanCount: len(visible),
		StartNs:   visible[0].StartNs,
		EndNs:     visible[0].StartNs + visible[0].DurationMs*int64(time.Millisecond),
	}

	nodes := make([]*SpanNode, len(visible))
	byID := make(map[string]*SpanNode, len(visible))
	for i := range visible {
		sp := visible[i]
		n := &SpanNode{Span: sp}
		nodes[i] = n
		if _, dup := byID[sp.SpanID]; !dup {
			byID[sp.SpanID] = n
		}
		if sp.StartNs < tree.StartNs {
			tree.StartNs = sp.StartNs
		}
		if end := sp.StartNs + sp.DurationMs*int64(time.Millisecond); end > tree.EndNs {
			tree.EndNs = end
		}
		tree.InputTokens += sp.InputTokens
		tree.OutputTokens += sp.OutputTokens
		tree.ReasoningTokens += sp.ReasoningTokens
		tree.CacheReadTokens += sp.CacheReadTokens
		tree.CacheCreateTokens += sp.CacheCreateTokens
		tree.CostUSD += sp.CostUSD
		tree.CostEstimated = tree.CostEstimated || sp.CostSource == costEstimated
		if strings.EqualFold(sp.Status, "error") || sp.ErrorType != "" {
			tree.ErrorCount++
		}
	}

	// Cycle-safe parent/child attachment: track attachedParent pointers so any
	// edge that would close a cycle is broken by promoting the node to a root.
	attachedParent := make(map[*SpanNode]*SpanNode, len(nodes))
	for _, n := range nodes {
		pid := strings.TrimSpace(n.Span.ParentSpanID)
		if pid == "" {
			tree.Roots = append(tree.Roots, n)
			continue
		}
		if pid == n.Span.SpanID {
			tree.HasCycles = true
			tree.Roots = append(tree.Roots, n)
			continue
		}
		parent := byID[pid]
		if parent == nil || parent == n {
			// Orphan parent (missing or filtered by Scope): promote cleanly to root.
			tree.Roots = append(tree.Roots, n)
			continue
		}
		// Walk attached ancestors of parent to ensure n is not already an ancestor.
		createsCycle := false
		for cur := parent; cur != nil; cur = attachedParent[cur] {
			if cur == n {
				createsCycle = true
				break
			}
		}
		if createsCycle {
			tree.HasCycles = true
			tree.Roots = append(tree.Roots, n)
			continue
		}
		attachedParent[n] = parent
		parent.Children = append(parent.Children, n)
	}

	if claudeEvents != nil {
		groupClaudeTurns(tree, nodes, claudeEvents, redacted)
	} else {
		sortSpanNodes(tree.Roots)
		for _, n := range nodes {
			if len(n.Children) > 1 {
				sortSpanNodes(n.Children)
			}
		}
	}

	durMs := (tree.EndNs - tree.StartNs) / int64(time.Millisecond)
	if durMs < 0 {
		durMs = 0
	}
	tree.DurationMs = durMs
	return tree, true, nil
}

func sortSpanNodes(nodes []*SpanNode) {
	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Span.StartNs != nodes[j].Span.StartNs {
			return nodes[i].Span.StartNs < nodes[j].Span.StartNs
		}
		return nodes[i].Span.SpanID < nodes[j].Span.SpanID
	})
}

// scanFilteredSpans executes an index-assisted bounded scan of spans in newest-first
// order, calling visit for each matching SpanRecord up to f.maxScanSpans without
// materializing unbounded index posting lists or full time-range slices.
func (s *TraceStore) scanFilteredSpans(ctx context.Context, f spanScanFilter, visit func(*SpanRecord)) (int, bool, error) {
	matched, _, truncated, err := s.scanFilteredSpansWithStats(ctx, f, visit)
	return matched, truncated, err
}

type afterScanHook func(col *collections.Collection, reader *doccodec.Reader, rlsCtx context.Context, view *collections.CollectionReadView, matched int) (extraScanned int, extraTruncated bool, err error)

func (s *TraceStore) scanFilteredSpansWithStats(ctx context.Context, f spanScanFilter, visit func(*SpanRecord)) (int, int, bool, error) {
	return s.scanFilteredSpansWithStatsStoppable(ctx, f, func(rec *SpanRecord, _ bool) bool {
		visit(rec)
		return true
	}, nil)
}

func (s *TraceStore) scanFilteredSpansOrderedStoppable(ctx context.Context, f spanScanFilter, visit func(*SpanRecord, bool) bool, after afterScanHook) (int, bool, error) {
	matched, _, truncated, err := s.scanFilteredSpansWithStatsStoppable(ctx, f, visit, after)
	return matched, truncated, err
}

func (s *TraceStore) scanFilteredSpansWithStatsStoppable(ctx context.Context, f spanScanFilter, visit func(*SpanRecord, bool) bool, after afterScanHook) (int, int, bool, error) {
	for attempt := 0; attempt < 6; attempt++ {
		yielded := false
		matched, docFetches, truncated, err := s.scanFilteredSpansWithStatsOnce(ctx, f, func(rec *SpanRecord, orderedByStartDesc bool) bool {
			yielded = true
			return visit(rec, orderedByStartDesc)
		}, after)
		if err != nil && !yielded && isRetriableReadSpanErr(err) && attempt < 5 {
			select {
			case <-ctx.Done():
				return 0, 0, false, ctx.Err()
			case <-time.After(writeSpanRetryBackoff(attempt)):
			}
			continue
		}
		return matched, docFetches, truncated, err
	}
	return 0, 0, false, nil
}

// scanFilteredSpansLocked runs a filtered span scan while the caller already
// holds s.mu.RLock(), avoiding recursive RLock deadlock when Close() waits on
// s.mu.Lock() (e.g. Prune -> pruneIssues -> liveIssueGroupsSince).
func (s *TraceStore) scanFilteredSpansLocked(ctx context.Context, f spanScanFilter, visit func(*SpanRecord)) (int, bool, error) {
	for attempt := 0; attempt < 6; attempt++ {
		yielded := false
		matched, _, truncated, err := s.scanFilteredSpansWithStatsOnceLocked(ctx, f, func(rec *SpanRecord, _ bool) bool {
			yielded = true
			visit(rec)
			return true
		}, nil)
		if err != nil && !yielded && isRetriableReadSpanErr(err) && attempt < 5 {
			select {
			case <-ctx.Done():
				return 0, false, ctx.Err()
			case <-time.After(writeSpanRetryBackoff(attempt)):
			}
			continue
		}
		return matched, truncated, err
	}
	return 0, false, nil
}

func (s *TraceStore) scanFilteredSpansWithStatsOnce(ctx context.Context, f spanScanFilter, visit func(*SpanRecord, bool) bool, after afterScanHook) (int, int, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.scanFilteredSpansWithStatsOnceLocked(ctx, f, visit, after)
}

func (s *TraceStore) scanFilteredSpansWithStatsOnceLocked(ctx context.Context, f spanScanFilter, visit func(*SpanRecord, bool) bool, after afterScanHook) (int, int, bool, error) {
	col := s.spansCollection()
	if s.closed || col == nil {
		return 0, 0, false, errors.New("traces: store is closed")
	}
	if f.sinceNs > 0 && f.untilNs > 0 && f.sinceNs > f.untilNs {
		return 0, 0, false, nil
	}

	// 1. Probe selective equality secondary indexes with a strict upper bound
	// (FindByIndexValueLimit) so large posting lists are never materialized.
	// Any equality index whose complete posting list fits within maxScanSpans
	// can drive a direct bounded lookup without scanning start_ns_desc.
	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	eqLimit := f.maxScanSpans
	var completeSets [][][]byte
	emptyResult := false
	bounded := f.sinceNs > 0 && !s.opts.EnableEngineRLS // spansInPeriodLocked can be used
	find := func(indexName, val string) ([][]byte, bool, error) {
		limit := eqLimit
		// Reading the texts of a long session takes long. The scan by time below has
		// a limit for that.
		readsTexts := f.needPayloads && f.queryLower != ""
		if bounded && !readsTexts && (indexName == "session_id" || indexName == "agent_id") {
			limit = max(limit, maxPeriodIDs)
		}
		ids, more, err := s.findSpanIDsLocked(rlsCtx, col, indexName, val, limit)
		if err != nil {
			err = fmt.Errorf("traces: index %s: %w", indexName, err)
		}
		return ids, more, err
	}
	addEqIdx := func(indexName, val string) error {
		if val == "" || emptyResult {
			return nil
		}
		ids, more, err := find(indexName, val)
		if err != nil {
			return err
		}
		if indexName == "agent_id" {
			for _, session := range f.agentSessions {
				if session == "" {
					continue
				}
				own, ownMore, err := find("session_id", session)
				if err != nil {
					return err
				}
				ids, more = unionSpanIDs(ids, own), more || ownMore
			}
		}
		if len(ids) == 0 {
			emptyResult = true
			return nil
		}
		if !more {
			completeSets = append(completeSets, ids)
		}
		return nil
	}
	// Probe most selective indexes first.
	if err := addEqIdx("session_id", f.sessionID); err != nil {
		return 0, 0, false, err
	}
	if err := addEqIdx("agent_id", f.agentID); err != nil {
		return 0, 0, false, err
	}
	if f.agentID == "" && len(f.agentSessions) > 0 && !emptyResult {
		var ids [][]byte
		more := false
		for _, session := range f.agentSessions {
			if session == "" {
				continue
			}
			own, ownMore, err := find("session_id", session)
			if err != nil {
				return 0, 0, false, err
			}
			ids, more = unionSpanIDs(ids, own), more || ownMore
		}
		if len(ids) == 0 {
			emptyResult = true
		} else if !more {
			completeSets = append(completeSets, ids)
		}
	}
	if err := addEqIdx("tool_name", f.toolName); err != nil {
		return 0, 0, false, err
	}
	if err := addEqIdx("repo", f.repo); err != nil {
		return 0, 0, false, err
	}
	if err := addEqIdx("model", f.model); err != nil {
		return 0, 0, false, err
	}
	if s.opts.EnableEngineRLS && f.scope != nil && f.scope.tenantID != "" {
		if err := addEqIdx("tenant_id", f.scope.tenantID); err != nil {
			return 0, 0, false, err
		}
	}
	// Note: status matching is case-insensitive (strings.EqualFold in matches()),
	// so skip exact-value index probing on "status" to preserve mixed-case queries
	// (e.g. Status: "ERROR" matching stored "error").
	if emptyResult {
		return 0, 0, false, nil
	}

	useIDs := len(completeSets) > 0
	candidateIDs := intersectSpanIDs(completeSets)
	// A session can go on for weeks. Do not read all of it for the last hour.
	newestFirst := false
	if useIDs && bounded && len(candidateIDs) > min(minPeriodIDs, f.maxScanSpans) {
		inPeriod, ok, err := s.spansInPeriodLocked(ctx, col, candidateIDs, f.sinceNs, f.untilNs)
		if err != nil {
			return 0, 0, false, err
		}
		if ok {
			candidateIDs, newestFirst = inPeriod, true
		}
	}
	if !newestFirst && len(candidateIDs) > f.maxScanSpans {
		// The limit would keep any of them, not the newest. Read by time instead.
		useIDs = false
	}
	if useIDs {
		if len(candidateIDs) == 0 {
			return 0, 0, false, nil
		}
		reader, err := doccodec.NewReader(col)
		if err != nil {
			return 0, 0, false, err
		}
		defer reader.Close()

		var rawBuf, scratch []byte
		var rec SpanRecord
		matched := 0
		docFetches := 0
		for _, id := range candidateIDs {
			if err := ctx.Err(); err != nil {
				return matched, docFetches, false, err
			}
			doc, buf, found, err := reader.GetIntoJSONContext(rlsCtx, id, rawBuf)
			rawBuf = buf
			docFetches++
			if err != nil {
				return matched, docFetches, false, err
			}
			if !found || len(doc) == 0 {
				continue
			}
			if err := s.decodeSpanForScan(ctx, doc, &rec, &scratch, f.needPayloads); err != nil {
				return matched, docFetches, false, err
			}
			if newestFirst && f.queryLower == "" && docFetches > max(5*f.maxScanSpans, 50) {
				// Few spans of a very long session match.
				if f.coverage != nil {
					f.coverage.lastNs, f.coverage.hidden = rec.StartNs, !f.scope.allows(&rec)
				}
				return matched, docFetches, true, nil
			}
			if !f.matches(&rec) {
				continue
			}
			if matched >= f.maxScanSpans {
				if f.coverage != nil {
					f.coverage.lastNs = rec.StartNs
				}
				return matched, docFetches, true, nil
			}
			if !visit(&rec, newestFirst) {
				break // the page is full
			}
			matched++
		}
		if after == nil {
			return matched, docFetches, false, nil
		}
		extra, truncated, err := after(col, reader, rlsCtx, nil, matched)
		return matched + extra, docFetches + extra, truncated, err
	}

	// 2. Stream candidate IDs in newest-first order via the descending timestamp
	// index (`start_ns_desc = math.MaxInt64 - start_ns`) using bounded
	// ScanIndexRange so we never materialize the full index into a Go slice.
	maxInspect := f.maxScanSpans * 5
	if f.needPayloads && f.queryLower != "" && maxInspect > f.maxScanSpans {
		// Full-payload substring fallback is expensive per span; keep it bounded
		// to f.maxScanSpans so unscoped text misses return promptly instead of timing out.
		maxInspect = f.maxScanSpans
	}
	if maxInspect < 50 {
		maxInspect = 50
	}
	textBudget := maxInspect
	scoped := f.scope != nil && (f.scope.tenantID != "" || len(f.scope.allowedRepos) > 0 || len(f.scope.aclGroups) > 0)
	if f.queryLower != "" && scoped {
		// Spans that the caller may not see do not use up the budget of a text
		// search, or they would decide what it finds. This is the limit for all.
		maxInspect = max(maxInspect, DefaultMaxScanSpans)
	}
	opts := collections.IndexRangeOptions{
		Lower: collections.IndexRangeBound{Unbounded: true},
		Upper: collections.IndexRangeBound{Unbounded: true},
		Limit: maxInspect,
	}
	if f.untilNs > 0 {
		opts.Lower = collections.IndexRangeBound{Value: startNsDesc(f.untilNs), Inclusive: true}
	}
	if f.sinceNs > 0 {
		opts.Upper = collections.IndexRangeBound{Value: startNsDesc(f.sinceNs), Inclusive: true}
	}

	reader, err := doccodec.NewReader(col)
	if err != nil {
		return 0, 0, false, err
	}
	defer reader.Close()

	var rawBuf, scratch []byte
	var rec SpanRecord
	matched := 0
	docFetches := 0
	truncated := false
	var coverage scanCoverage

	// check visits the span in doc if it matches, and reports whether to go on.
	check := func(doc []byte, ordered bool) (bool, error) {
		if f.queryLower != "" {
			if err := s.decodeSpanForScan(ctx, doc, &rec, &scratch, false); err != nil {
				return false, err
			}
			coverage.lastNs, coverage.hidden = rec.StartNs, !f.scope.allows(&rec)
			if coverage.hidden {
				return true, nil
			}
			if coverage.spans >= textBudget {
				truncated = true
				return false, nil
			}
			coverage.spans++
		}
		if f.queryLower == "" || f.needPayloads {
			if err := s.decodeSpanForScan(ctx, doc, &rec, &scratch, f.needPayloads); err != nil {
				return false, err
			}
			coverage.lastNs, coverage.hidden = rec.StartNs, !f.scope.allows(&rec)
		}
		if !f.matches(&rec) {
			return true, nil
		}
		if matched >= f.maxScanSpans {
			truncated = true
			return false, nil
		}
		if !visit(&rec, ordered) {
			// Page-limit early stop: do NOT mark scan-budget truncated.
			return false, nil
		}
		matched++
		return true, nil
	}

	var rangeTruncated bool
	var scanErr error
	var pinnedView *collections.CollectionReadView
	defer func() {
		if pinnedView != nil {
			_ = pinnedView.Close()
		}
	}()

	visitFromView := func(view *collections.CollectionReadView) (bool, error) {
		return view.VisitIndexRangeIDs("start_ns_desc", opts, func(id []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			raw, _, found, err := view.GetIntoWithFormat(id, rawBuf[:0])
			rawBuf = raw
			docFetches++
			if err != nil {
				return false, err
			}
			if !found || len(raw) == 0 {
				return true, nil
			}
			doc, err := reader.JSON(raw)
			if err != nil {
				return false, err
			}
			return check(doc, true)
		})
	}

	if s.opts.EnableEngineRLS {
		// Fast streaming path when rlsCtx permits direct read-view index scanning
		// (e.g. unscoped AllowBypass queries on --traces-engine-rls hubs). Keeps
		// pinnedView open across optional afterScan completion so selection and
		// metadata completion share one MVCC snapshot. For tenant-enforced
		// Engine RLS contexts, VisitIndexRangeIDs fails closed with
		// collections.ErrRLSDenied and we fall back to a single bounded
		// QueryRowsWithIndexes call below.
		usedReadView := false
		if view, vErr := col.OpenCollectionReadViewContext(rlsCtx); vErr == nil {
			viewTruncated, visitErr := visitFromView(view)
			if !errors.Is(visitErr, collections.ErrRLSDenied) {
				usedReadView = true
				pinnedView = view
				rangeTruncated = viewTruncated
				scanErr = visitErr
			} else {
				_ = view.Close()
			}
		}
		if !usedReadView {
			// Single bounded QueryRowsWithIndexes for tenant-enforced Engine RLS
			// (pushing all structured equality predicates alongside start_ns_desc
			// to avoid O(N^2) repeated range materialization in treedb.dev v0.1.0).
			preds := make([]collections.IndexedScalarPredicate, 0, 7)
			preds = append(preds, collections.IndexedScalarPredicate{
				IndexName: "start_ns_desc",
				Op:        collections.IndexedPredicateRange,
				Lower:     opts.Lower,
				Upper:     opts.Upper,
			})
			pushEq := func(indexName, val string) {
				if val != "" {
					preds = append(preds, collections.IndexedScalarPredicate{
						IndexName: indexName,
						Op:        collections.IndexedPredicateEq,
						Value:     val,
					})
				}
			}
			if f.scope != nil && f.scope.tenantID != "" {
				pushEq("tenant_id", f.scope.tenantID)
			}
			pushEq("session_id", f.sessionID)
			if len(f.agentSessions) == 0 {
				pushEq("agent_id", f.agentID)
			}
			pushEq("tool_name", f.toolName)
			pushEq("repo", f.repo)
			pushEq("model", f.model)

			req := collections.IndexedRowQueryRequest{
				Predicates: preds,
				OrderBy:    []collections.SortSpec{{Field: "start_ns_desc", Desc: false}},
				Limit:      maxInspect + 1,
			}
			qRes, qErr := col.QueryRowsWithIndexes(rlsCtx, req)
			if qErr != nil {
				scanErr = qErr
			} else {
				rows := qRes.Rows
				if len(rows) > maxInspect {
					rangeTruncated = true
					rows = rows[:maxInspect]
				}
				for _, row := range rows {
					if err := ctx.Err(); err != nil {
						scanErr = err
						break
					}
					doc, buf, found, err := reader.GetIntoJSONContext(rlsCtx, row.ID, rawBuf)
					rawBuf = buf
					docFetches++
					if err != nil {
						scanErr = err
						break
					}
					if !found || len(doc) == 0 {
						continue
					}
					// Do not trigger two-phase early-stop on the non-pinned
					// QueryRowsWithIndexes fallback so a second-snapshot
					// completion read is never performed.
					goOn, err := check(doc, false)
					if err != nil {
						scanErr = err
					}
					if err != nil || !goOn {
						break
					}
				}
			}
		}
	} else if view, vErr := col.OpenCollectionReadView(); vErr == nil {
		pinnedView = view
		rangeTruncated, scanErr = visitFromView(view)
	} else {
		rangeTruncated, scanErr = col.ScanIndexRange("start_ns_desc", opts, func(id []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			doc, buf, found, err := reader.GetIntoJSON(id, rawBuf)
			rawBuf = buf
			docFetches++
			if err != nil {
				return false, err
			}
			if !found || len(doc) == 0 {
				return true, nil
			}
			return check(doc, true)
		})
	}
	if scanErr != nil {
		return matched, docFetches, truncated, fmt.Errorf("traces: scan start_ns_desc: %w", scanErr)
	}
	if rangeTruncated {
		truncated = true
	}
	if f.coverage != nil {
		*f.coverage = coverage
	}
	if after != nil {
		extraScanned, extraTruncated, afterErr := after(col, reader, rlsCtx, pinnedView, matched)
		matched += extraScanned
		docFetches += extraScanned
		if extraTruncated {
			truncated = true
		}
		if afterErr != nil {
			return matched, docFetches, truncated, afterErr
		}
	}
	return matched, docFetches, truncated, nil
}

func isPromptEvent(attributesJSON string) bool {
	event, _ := jsonparser.GetString([]byte(attributesJSON), "event.name")
	return strings.HasSuffix(strings.ToLower(event), "user_prompt")
}

func (s *TraceStore) decodeSpanForScan(ctx context.Context, doc []byte, rec *SpanRecord, scratch *[]byte, needPayloads bool) error {
	if needPayloads {
		if err := decodeSpanRecordWithScratch(doc, rec, scratch); err != nil {
			return err
		}
		if s.opts.PayloadCipher != nil && rec.PayloadEncAlg != "" {
			return decryptSpanPayloads(ctx, s.opts.PayloadCipher, rec)
		}
		return nil
	}
	return decodeSpanMetadataWithScratch(doc, rec, scratch)
}

// decodeSpanMetadataWithScratch decodes only scalar/metadata fields of a SpanRecord,
// skipping heavy payload fields (input_text, output_text, tool_args_json,
// tool_result_text, attributes_json) to avoid allocating payload strings during
// ListTraces and ComputeRollups scans.
func decodeSpanMetadataWithScratch(raw []byte, rec *SpanRecord, scratch *[]byte) error {
	*rec = SpanRecord{}
	oldPrompt := false
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "trace_id":
			rec.TraceID, err = jsoncodec.String(val, dt, scratch)
		case "span_id":
			rec.SpanID, err = jsoncodec.String(val, dt, scratch)
		case "parent_span_id":
			rec.ParentSpanID, err = jsoncodec.String(val, dt, scratch)
		case "session_id":
			rec.SessionID, err = jsoncodec.String(val, dt, scratch)
		case "agent_id":
			rec.AgentID, err = jsoncodec.String(val, dt, scratch)
		case "client":
			rec.Client, err = jsoncodec.String(val, dt, scratch)
		case "host":
			rec.Host, err = jsoncodec.String(val, dt, scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, scratch)
		case "op_name":
			rec.OpName, err = jsoncodec.String(val, dt, scratch)
		case "provider":
			rec.Provider, err = jsoncodec.String(val, dt, scratch)
		case "model":
			rec.Model, err = jsoncodec.String(val, dt, scratch)
		case "tool_name":
			rec.ToolName, err = jsoncodec.String(val, dt, scratch)
		case "status":
			rec.Status, err = jsoncodec.String(val, dt, scratch)
		case "error_type":
			rec.ErrorType, err = jsoncodec.String(val, dt, scratch)
		case "attributes_json":
			// Prompt events used to be stored under the general name for log events.
			if bytes.Contains(val, []byte("user_prompt")) {
				var attrs string
				attrs, err = jsoncodec.String(val, dt, scratch)
				oldPrompt = isPromptEvent(attrs)
			}
		case "error_message":
			rec.ErrorMessage, err = jsoncodec.String(val, dt, scratch)
		case "start_ns":
			rec.StartNs, err = jsoncodec.Int64(val, dt)
		case "duration_ms":
			rec.DurationMs, err = jsoncodec.Int64(val, dt)
		case "input_tokens":
			rec.InputTokens, err = jsoncodec.Int64(val, dt)
		case "output_tokens":
			rec.OutputTokens, err = jsoncodec.Int64(val, dt)
		case "reasoning_tokens":
			rec.ReasoningTokens, err = jsoncodec.Int64(val, dt)
		case "cache_read_tokens":
			rec.CacheReadTokens, err = jsoncodec.Int64(val, dt)
		case "cache_create_tokens":
			rec.CacheCreateTokens, err = jsoncodec.Int64(val, dt)
		case "cost_usd":
			rec.CostUSD, err = jsoncodec.Float64(val, dt)
		case "cost_source":
			rec.CostSource, err = jsoncodec.String(val, dt, scratch)
		case "payload_truncated":
			rec.PayloadTruncated, err = jsoncodec.Bool(val, dt)
		case "payload_stripped":
			rec.PayloadStripped, err = jsoncodec.Bool(val, dt)
		case "error_group":
			rec.ErrorGroup, err = jsoncodec.String(val, dt, scratch)
		case "tenant_id":
			rec.TenantID, err = jsoncodec.String(val, dt, scratch)
		case "project_id":
			rec.ProjectID, err = jsoncodec.String(val, dt, scratch)
		case "owner_id":
			rec.OwnerID, err = jsoncodec.String(val, dt, scratch)
		case "acl_groups":
			rec.ACLGroups, err = jsoncodec.StringSlice(val, dt, scratch)
		case "sensitivity":
			rec.Sensitivity, err = jsoncodec.String(val, dt, scratch)
		case "payload_enc_alg":
			rec.PayloadEncAlg, err = jsoncodec.String(val, dt, scratch)
		case "payload_key_id":
			rec.PayloadKeyID, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
	if oldPrompt && rec.OpName == "log_event" {
		rec.OpName = "user_input"
	}
	return err
}

// unionSpanIDs adds those of b that a does not have.
func unionSpanIDs(a, b [][]byte) [][]byte {
	if len(a) == 0 || len(b) == 0 {
		return append(a, b...)
	}
	have := make(map[string]struct{}, len(a))
	for _, id := range a {
		have[string(id)] = struct{}{}
	}
	for _, id := range b {
		if _, dup := have[string(id)]; !dup {
			a = append(a, id)
		}
	}
	return a
}

func intersectSpanIDs(sets [][][]byte) [][]byte {
	if len(sets) == 0 {
		return nil
	}
	if len(sets) == 1 {
		return sets[0]
	}
	smallest := 0
	for i := 1; i < len(sets); i++ {
		if len(sets[i]) < len(sets[smallest]) {
			smallest = i
		}
	}
	if len(sets[smallest]) == 0 {
		return nil
	}
	cur := make(map[string][]byte, len(sets[smallest]))
	for _, id := range sets[smallest] {
		cur[string(id)] = id
	}
	for i, set := range sets {
		if i == smallest {
			continue
		}
		next := make(map[string][]byte, min(len(cur), len(set)))
		for _, id := range set {
			if prev, ok := cur[string(id)]; ok {
				next[string(id)] = prev
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil
		}
	}
	// In the order of the index, so that a scan which stops early reads the same every time.
	out := make([][]byte, 0, len(cur))
	for _, id := range sets[smallest] {
		if _, ok := cur[string(id)]; ok {
			out = append(out, id)
			delete(cur, string(id))
		}
	}
	return out
}

// GetSpanScoped returns one span under the same scope and redaction rules as
// GetTraceTree. A span the scope may not see is reported as not found.
func (s *TraceStore) GetSpanScoped(ctx context.Context, traceID, spanID string, scope *SecurityContext) (SpanRecord, bool, error) {
	if s == nil {
		return SpanRecord{}, false, errors.New("traces: nil TraceStore")
	}
	cs := compileScope(scope)
	return s.getSpan(s.rlsScopeContext(ctx, cs), traceID, spanID, cs)
}

// OmitPayloads clears payload text from every span to keep the response small,
// and marks the spans that had some. Counts, timing and tokens are unchanged.
func (t *TraceTree) OmitPayloads() {
	if t == nil {
		return
	}
	stack := append([]*SpanNode(nil), t.Roots...)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = append(stack[:len(stack)-1], n.Children...)
		sp := &n.Span
		n.HasPayload = sp.InputText != "" || sp.OutputText != "" || sp.ToolArgsJSON != "" ||
			sp.ToolResultText != "" || sp.ErrorMessage != "" || sp.AttributesJSON != ""
		sp.InputText, sp.OutputText, sp.ToolArgsJSON = "", "", ""
		sp.ToolResultText, sp.ErrorMessage, sp.AttributesJSON = "", "", ""
	}
}
