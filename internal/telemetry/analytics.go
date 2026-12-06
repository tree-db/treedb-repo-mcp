package telemetry

import (
	"sort"
	"strings"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
)

// FailureSample captures one concrete error occurrence inside a FailureGroup.
type FailureSample struct {
	EventID      string `json:"event_id"`
	CreatedAtISO string `json:"created_at_iso"`
	Repo         string `json:"repo,omitempty"`
	AgentID      string `json:"agent_id,omitempty"`
	ClientName   string `json:"client_name,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	ErrorMsg     string `json:"error_msg"`
}

// FailureGroup aggregates failed tool calls by error_type + tool.
type FailureGroup struct {
	ErrorType    string          `json:"error_type"`
	Tool         string          `json:"tool"`
	Count        int             `json:"count"`
	LastSeenAt   int64           `json:"last_seen_at"`
	LastSeenISO  string          `json:"last_seen_iso"`
	SampleError  string          `json:"sample_error"`
	RecentErrors []FailureSample `json:"recent_errors,omitempty"`
}

// ClientMetrics summarizes MCP tool usage per client/harness.
type ClientMetrics struct {
	ClientName      string   `json:"client_name"`
	Harness         string   `json:"harness,omitempty"`
	ClientVersion   string   `json:"client_version,omitempty"`
	Count           int      `json:"count"`
	Errors          int      `json:"errors"`
	ErrorRatePct    float64  `json:"error_rate_pct"`
	P50Ms           int64    `json:"p50_ms"`
	P95Ms           int64    `json:"p95_ms"`
	TotalReqTokens  int64    `json:"total_req_tokens"`
	TotalRespTokens int64    `json:"total_resp_tokens"`
	Models          []string `json:"models,omitempty"`
}

// ModelMetrics summarizes MCP tool usage per reported model.
type ModelMetrics struct {
	Model           string  `json:"model"`
	Count           int     `json:"count"`
	Errors          int     `json:"errors"`
	ErrorRatePct    float64 `json:"error_rate_pct"`
	P50Ms           int64   `json:"p50_ms"`
	P95Ms           int64   `json:"p95_ms"`
	TotalReqTokens  int64   `json:"total_req_tokens"`
	TotalRespTokens int64   `json:"total_resp_tokens"`
}

// ToolCallSessionSummary groups tool calls belonging to one session/conversation.
type ToolCallSessionSummary struct {
	SessionID          string   `json:"session_id"`
	TransportSessionID string   `json:"transport_session_id,omitempty"`
	AgentID            string   `json:"agent_id,omitempty"`
	Host               string   `json:"host,omitempty"`
	ClientName         string   `json:"client_name,omitempty"`
	ClientVersion      string   `json:"client_version,omitempty"`
	Harness            string   `json:"harness,omitempty"`
	Model              string   `json:"model,omitempty"`
	Repos              []string `json:"repos,omitempty"`
	Tools              []string `json:"tools,omitempty"`
	CallCount          int      `json:"call_count"`
	ErrorCount         int      `json:"error_count"`
	ZeroHitCount       int      `json:"zero_hit_count"`
	TotalDurationMs    int64    `json:"total_duration_ms"`
	TotalReqTokens     int64    `json:"total_req_tokens"`
	TotalRespTokens    int64    `json:"total_resp_tokens"`
	FirstSeenAt        int64    `json:"first_seen_at"`
	FirstSeenISO       string   `json:"first_seen_iso"`
	LastSeenAt         int64    `json:"last_seen_at"`
	LastSeenISO        string   `json:"last_seen_iso"`
}

// ToolCallSessionFilter filters ListToolCallSessions queries.
type ToolCallSessionFilter struct {
	Repo       string
	ClientName string
	Model      string
	AgentID    string
	Query      string
	Limit      int
}

// EstimateTokens estimates LLM token count from byte length (ceil(bytes / 4)).
func EstimateTokens(byteLen int) int {
	if byteLen <= 0 {
		return 0
	}
	return (byteLen + 3) / 4
}

// ClassifyErrorType maps a tool error string to a stable, low-cardinality error_type.
func ClassifyErrorType(errMsg string) string {
	low := strings.ToLower(strings.TrimSpace(errMsg))
	if low == "" {
		return ""
	}
	switch {
	case strings.Contains(low, "secret") || strings.Contains(low, "credential") || strings.Contains(low, "redacted"):
		return "secret_blocked"
	case strings.Contains(low, "unknown tool"):
		return "unknown_tool"
	case strings.Contains(low, "unknown repo") || strings.Contains(low, "ambiguous repo") || strings.Contains(low, "repo is required"):
		return "unknown_repo"
	case strings.Contains(low, "invalid arguments") || strings.Contains(low, "is required") || strings.Contains(low, "mutually exclusive") || strings.Contains(low, "must be") || strings.Contains(low, "invalid "):
		return "invalid_arguments"
	case strings.Contains(low, "ref ") || strings.Contains(low, "commit") || strings.Contains(low, "git ") || strings.Contains(low, "drift"):
		return "ref_or_git_error"
	case strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded") || strings.Contains(low, "canceled") || strings.Contains(low, "cancelled"):
		return "timeout_or_canceled"
	case strings.Contains(low, "read-only") || strings.Contains(low, "readonly") || strings.Contains(low, "unavailable") || strings.Contains(low, "disabled"):
		return "unavailable_or_readonly"
	case strings.Contains(low, "not found") || strings.Contains(low, "no such file") || strings.Contains(low, "does not exist"):
		return "not_found"
	case strings.Contains(low, "conflict") || strings.Contains(low, "already held") || strings.Contains(low, "overlap"):
		return "conflict"
	default:
		return "internal_error"
	}
}

func isSensitiveKey(k string) bool {
	low := strings.ToLower(strings.TrimSpace(k))
	for _, needle := range []string{
		"secret", "token", "password", "passwd", "api_key", "apikey",
		"authorization", "cookie", "credential", "private_key", "bearer",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func sanitizeValue(v any, depth int) any {
	if depth > 4 {
		return "[truncated]"
	}
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			if isSensitiveKey(k) {
				out[k] = "[redacted]"
				continue
			}
			out[k] = sanitizeValue(val, depth+1)
		}
		return out
	case []any:
		limit := len(tv)
		truncated := false
		if limit > 12 {
			limit = 12
			truncated = true
		}
		out := make([]any, 0, limit+1)
		for i := 0; i < limit; i++ {
			out = append(out, sanitizeValue(tv[i], depth+1))
		}
		if truncated {
			out = append(out, "...(truncated)")
		}
		return out
	case string:
		if tv != "" && memory.ScanSecrets(tv) != nil {
			return "[redacted]"
		}
		return trimRunes(tv, 200)
	default:
		return v
	}
}

// SanitizeJSONPayload redacts sensitive keys and detected secret patterns from
// a JSON payload and returns a compact string capped at maxRunes.
func SanitizeJSONPayload(raw []byte, maxRunes int) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	parsed, err := jsoncodec.DecodeAny(raw)
	if err != nil {
		return SanitizeTextPreview(trimmed, maxRunes)
	}
	sanitized := sanitizeValue(parsed, 0)
	b, err := jsoncodec.Marshal(sanitized)
	if err != nil {
		return ""
	}
	s := string(b)
	if memory.ScanSecrets(s) != nil {
		return "[redacted]"
	}
	return trimRunes(s, maxRunes)
}

// SanitizeTextPreview trims, secret-scans, and caps a text preview.
func SanitizeTextPreview(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if memory.ScanSecrets(s) != nil {
		return "[redacted]"
	}
	return trimRunes(s, maxRunes)
}

func computeFailureGroupsOverview(events []eventOverviewDoc) []FailureGroup {
	type key struct {
		errType string
		tool    string
	}
	groups := make(map[key]*FailureGroup)
	for _, e := range events {
		if !e.IsError {
			continue
		}
		et := strings.TrimSpace(e.ErrorType)
		if et == "" {
			et = ClassifyErrorType(e.ErrorMsg)
		}
		if et == "" {
			et = "internal_error"
		}
		k := key{errType: et, tool: e.Tool}
		g := groups[k]
		if g == nil {
			g = &FailureGroup{
				ErrorType:   et,
				Tool:        e.Tool,
				LastSeenAt:  e.CreatedAt,
				LastSeenISO: e.CreatedAtISO,
				SampleError: e.ErrorMsg,
			}
			groups[k] = g
		}
		g.Count++
		if e.CreatedAt > g.LastSeenAt {
			g.LastSeenAt = e.CreatedAt
			g.LastSeenISO = e.CreatedAtISO
			if e.ErrorMsg != "" {
				g.SampleError = e.ErrorMsg
			}
		}
		if len(g.RecentErrors) < 5 {
			g.RecentErrors = append(g.RecentErrors, FailureSample{
				EventID:      e.ID,
				CreatedAtISO: e.CreatedAtISO,
				Repo:         e.Repo,
				AgentID:      e.AgentID,
				ClientName:   e.ClientName,
				SessionID:    e.SessionID,
				ErrorMsg:     e.ErrorMsg,
			})
		}
	}
	out := make([]FailureGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].LastSeenAt > out[j].LastSeenAt
	})
	if len(out) > 25 {
		out = out[:25]
	}
	return out
}

func computeClientBreakdownOverview(events []eventOverviewDoc) []ClientMetrics {
	type acc struct {
		clientName string
		harness    string
		version    string
		count      int
		errors     int
		reqToks    int64
		respToks   int64
		lats       []int64
		models     map[string]struct{}
	}
	byClient := make(map[string]*acc)
	for _, e := range events {
		cname := strings.TrimSpace(e.ClientName)
		harness := strings.TrimSpace(e.Harness)
		if cname == "" {
			if harness != "" {
				cname = harness
			} else if e.AgentID != "" {
				cname = e.AgentID
			} else {
				cname = "unknown"
			}
		}
		k := strings.ToLower(cname) + "|" + strings.ToLower(harness)
		a := byClient[k]
		if a == nil {
			a = &acc{
				clientName: cname,
				harness:    harness,
				version:    e.ClientVersion,
				models:     make(map[string]struct{}),
			}
			byClient[k] = a
		}
		a.count++
		if e.IsError {
			a.errors++
		}
		if a.version == "" && e.ClientVersion != "" {
			a.version = e.ClientVersion
		}
		a.reqToks += int64(e.EstReqTokens)
		a.respToks += int64(e.EstRespTokens)
		a.lats = append(a.lats, e.LatencyMs)
		if m := strings.TrimSpace(e.Model); m != "" {
			a.models[m] = struct{}{}
		}
	}
	out := make([]ClientMetrics, 0, len(byClient))
	for _, a := range byClient {
		sort.Slice(a.lats, func(i, j int) bool { return a.lats[i] < a.lats[j] })
		var p50, p95 int64
		if len(a.lats) > 0 {
			p50 = a.lats[len(a.lats)/2]
			p95 = a.lats[int(float64(len(a.lats)-1)*0.95)]
		}
		var errRate float64
		if a.count > 0 {
			errRate = float64(a.errors) * 100.0 / float64(a.count)
		}
		var models []string
		for m := range a.models {
			models = append(models, m)
		}
		sort.Strings(models)
		out = append(out, ClientMetrics{
			ClientName:      a.clientName,
			Harness:         a.harness,
			ClientVersion:   a.version,
			Count:           a.count,
			Errors:          a.errors,
			ErrorRatePct:    errRate,
			P50Ms:           p50,
			P95Ms:           p95,
			TotalReqTokens:  a.reqToks,
			TotalRespTokens: a.respToks,
			Models:          models,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].ClientName < out[j].ClientName
	})
	return out
}

func computeModelBreakdownOverview(events []eventOverviewDoc) []ModelMetrics {
	type acc struct {
		model    string
		count    int
		errors   int
		reqToks  int64
		respToks int64
		lats     []int64
	}
	byModel := make(map[string]*acc)
	for _, e := range events {
		m := strings.TrimSpace(e.Model)
		if m == "" {
			continue
		}
		k := strings.ToLower(m)
		a := byModel[k]
		if a == nil {
			a = &acc{model: m}
			byModel[k] = a
		}
		a.count++
		if e.IsError {
			a.errors++
		}
		a.reqToks += int64(e.EstReqTokens)
		a.respToks += int64(e.EstRespTokens)
		a.lats = append(a.lats, e.LatencyMs)
	}
	out := make([]ModelMetrics, 0, len(byModel))
	for _, a := range byModel {
		sort.Slice(a.lats, func(i, j int) bool { return a.lats[i] < a.lats[j] })
		var p50, p95 int64
		if len(a.lats) > 0 {
			p50 = a.lats[len(a.lats)/2]
			p95 = a.lats[int(float64(len(a.lats)-1)*0.95)]
		}
		var errRate float64
		if a.count > 0 {
			errRate = float64(a.errors) * 100.0 / float64(a.count)
		}
		out = append(out, ModelMetrics{
			Model:           a.model,
			Count:           a.count,
			Errors:          a.errors,
			ErrorRatePct:    errRate,
			P50Ms:           p50,
			P95Ms:           p95,
			TotalReqTokens:  a.reqToks,
			TotalRespTokens: a.respToks,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Model < out[j].Model
	})
	return out
}

func computeFailureGroups(events []EventRecord) []FailureGroup {
	type key struct {
		errType string
		tool    string
	}
	groups := make(map[key]*FailureGroup)
	for _, e := range events {
		if !e.IsError {
			continue
		}
		et := strings.TrimSpace(e.ErrorType)
		if et == "" {
			et = ClassifyErrorType(e.ErrorMsg)
		}
		if et == "" {
			et = "internal_error"
		}
		k := key{errType: et, tool: e.Tool}
		g := groups[k]
		if g == nil {
			g = &FailureGroup{
				ErrorType:   et,
				Tool:        e.Tool,
				LastSeenAt:  e.CreatedAt,
				LastSeenISO: e.CreatedAtISO,
				SampleError: e.ErrorMsg,
			}
			groups[k] = g
		}
		g.Count++
		if e.CreatedAt > g.LastSeenAt {
			g.LastSeenAt = e.CreatedAt
			g.LastSeenISO = e.CreatedAtISO
			if e.ErrorMsg != "" {
				g.SampleError = e.ErrorMsg
			}
		}
		if len(g.RecentErrors) < 5 {
			g.RecentErrors = append(g.RecentErrors, FailureSample{
				EventID:      e.ID,
				CreatedAtISO: e.CreatedAtISO,
				Repo:         e.Repo,
				AgentID:      e.AgentID,
				ClientName:   e.ClientName,
				SessionID:    e.SessionID,
				ErrorMsg:     e.ErrorMsg,
			})
		}
	}
	out := make([]FailureGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].LastSeenAt > out[j].LastSeenAt
	})
	if len(out) > 25 {
		out = out[:25]
	}
	return out
}

func computeClientBreakdown(events []EventRecord) []ClientMetrics {
	type acc struct {
		clientName string
		harness    string
		version    string
		count      int
		errors     int
		reqToks    int64
		respToks   int64
		lats       []int64
		models     map[string]struct{}
	}
	byClient := make(map[string]*acc)
	for _, e := range events {
		cname := strings.TrimSpace(e.ClientName)
		harness := strings.TrimSpace(e.Harness)
		if cname == "" {
			if harness != "" {
				cname = harness
			} else if e.AgentID != "" {
				cname = e.AgentID
			} else {
				cname = "unknown"
			}
		}
		k := strings.ToLower(cname) + "|" + strings.ToLower(harness)
		a := byClient[k]
		if a == nil {
			a = &acc{
				clientName: cname,
				harness:    harness,
				version:    e.ClientVersion,
				models:     make(map[string]struct{}),
			}
			byClient[k] = a
		}
		a.count++
		if e.IsError {
			a.errors++
		}
		if a.version == "" && e.ClientVersion != "" {
			a.version = e.ClientVersion
		}
		a.reqToks += int64(e.EstReqTokens)
		a.respToks += int64(e.EstRespTokens)
		a.lats = append(a.lats, e.LatencyMs)
		if m := strings.TrimSpace(e.Model); m != "" {
			a.models[m] = struct{}{}
		}
	}
	out := make([]ClientMetrics, 0, len(byClient))
	for _, a := range byClient {
		sort.Slice(a.lats, func(i, j int) bool { return a.lats[i] < a.lats[j] })
		var p50, p95 int64
		if len(a.lats) > 0 {
			p50 = a.lats[len(a.lats)/2]
			p95 = a.lats[int(float64(len(a.lats)-1)*0.95)]
		}
		var errRate float64
		if a.count > 0 {
			errRate = float64(a.errors) * 100.0 / float64(a.count)
		}
		var models []string
		for m := range a.models {
			models = append(models, m)
		}
		sort.Strings(models)
		out = append(out, ClientMetrics{
			ClientName:      a.clientName,
			Harness:         a.harness,
			ClientVersion:   a.version,
			Count:           a.count,
			Errors:          a.errors,
			ErrorRatePct:    errRate,
			P50Ms:           p50,
			P95Ms:           p95,
			TotalReqTokens:  a.reqToks,
			TotalRespTokens: a.respToks,
			Models:          models,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].ClientName < out[j].ClientName
	})
	return out
}

func computeModelBreakdown(events []EventRecord) []ModelMetrics {
	type acc struct {
		model    string
		count    int
		errors   int
		reqToks  int64
		respToks int64
		lats     []int64
	}
	byModel := make(map[string]*acc)
	for _, e := range events {
		m := strings.TrimSpace(e.Model)
		if m == "" {
			continue
		}
		k := strings.ToLower(m)
		a := byModel[k]
		if a == nil {
			a = &acc{model: m}
			byModel[k] = a
		}
		a.count++
		if e.IsError {
			a.errors++
		}
		a.reqToks += int64(e.EstReqTokens)
		a.respToks += int64(e.EstRespTokens)
		a.lats = append(a.lats, e.LatencyMs)
	}
	out := make([]ModelMetrics, 0, len(byModel))
	for _, a := range byModel {
		sort.Slice(a.lats, func(i, j int) bool { return a.lats[i] < a.lats[j] })
		var p50, p95 int64
		if len(a.lats) > 0 {
			p50 = a.lats[len(a.lats)/2]
			p95 = a.lats[int(float64(len(a.lats)-1)*0.95)]
		}
		var errRate float64
		if a.count > 0 {
			errRate = float64(a.errors) * 100.0 / float64(a.count)
		}
		out = append(out, ModelMetrics{
			Model:           a.model,
			Count:           a.count,
			Errors:          a.errors,
			ErrorRatePct:    errRate,
			P50Ms:           p50,
			P95Ms:           p95,
			TotalReqTokens:  a.reqToks,
			TotalRespTokens: a.respToks,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// effectiveSessionKey resolves a stable grouping key for an MCP event so
// calls from stateless servers stay grouped cleanly into coherent sessions.
func effectiveSessionKey(e EventRecord) string {
	if s := strings.TrimSpace(e.SessionID); s != "" {
		return s
	}
	if s := strings.TrimSpace(e.TransportSessionID); s != "" {
		return s
	}
	// Implicit 30-minute window bucket for stateless callers without session headers.
	bucket := e.CreatedAt / 1800
	if a := strings.TrimSpace(e.AgentID); a != "" {
		return "agent:" + strings.ToLower(a) + ":" + time.Unix(bucket*1800, 0).UTC().Format("20060102T1504")
	}
	if c := strings.TrimSpace(e.ClientName); c != "" {
		return "client:" + strings.ToLower(c) + ":" + time.Unix(bucket*1800, 0).UTC().Format("20060102T1504")
	}
	return "stateless:" + time.Unix(bucket*1800, 0).UTC().Format("20060102T1504")
}

func groupToolCallSessions(events []EventRecord) []ToolCallSessionSummary {
	type acc struct {
		sum   ToolCallSessionSummary
		repos map[string]struct{}
		tools map[string]struct{}
	}
	bySess := make(map[string]*acc)
	for _, e := range events {
		sid := effectiveSessionKey(e)
		a := bySess[sid]
		if a == nil {
			a = &acc{
				sum: ToolCallSessionSummary{
					SessionID:          sid,
					TransportSessionID: e.TransportSessionID,
					AgentID:            e.AgentID,
					Host:               e.Host,
					ClientName:         e.ClientName,
					ClientVersion:      e.ClientVersion,
					Harness:            e.Harness,
					Model:              e.Model,
					FirstSeenAt:        e.CreatedAt,
					FirstSeenISO:       e.CreatedAtISO,
					LastSeenAt:         e.CreatedAt,
					LastSeenISO:        e.CreatedAtISO,
				},
				repos: make(map[string]struct{}),
				tools: make(map[string]struct{}),
			}
			bySess[sid] = a
		}
		a.sum.CallCount++
		if e.IsError {
			a.sum.ErrorCount++
		}
		if e.ZeroHits {
			a.sum.ZeroHitCount++
		}
		a.sum.TotalDurationMs += e.LatencyMs
		a.sum.TotalReqTokens += int64(e.EstReqTokens)
		a.sum.TotalRespTokens += int64(e.EstRespTokens)
		if e.CreatedAt < a.sum.FirstSeenAt {
			a.sum.FirstSeenAt = e.CreatedAt
			a.sum.FirstSeenISO = e.CreatedAtISO
		}
		if e.CreatedAt >= a.sum.LastSeenAt {
			a.sum.LastSeenAt = e.CreatedAt
			a.sum.LastSeenISO = e.CreatedAtISO
			if e.AgentID != "" {
				a.sum.AgentID = e.AgentID
			}
			if e.Host != "" {
				a.sum.Host = e.Host
			}
			if e.ClientName != "" {
				a.sum.ClientName = e.ClientName
			}
			if e.ClientVersion != "" {
				a.sum.ClientVersion = e.ClientVersion
			}
			if e.Harness != "" {
				a.sum.Harness = e.Harness
			}
			if e.Model != "" {
				a.sum.Model = e.Model
			}
			if e.TransportSessionID != "" {
				a.sum.TransportSessionID = e.TransportSessionID
			}
		}
		if e.Repo != "" {
			a.repos[e.Repo] = struct{}{}
		}
		for _, r := range e.Repos {
			if r != "" {
				a.repos[r] = struct{}{}
			}
		}
		if e.Tool != "" {
			a.tools[e.Tool] = struct{}{}
		}
	}
	out := make([]ToolCallSessionSummary, 0, len(bySess))
	for _, a := range bySess {
		for r := range a.repos {
			a.sum.Repos = append(a.sum.Repos, r)
		}
		sort.Strings(a.sum.Repos)
		for t := range a.tools {
			a.sum.Tools = append(a.sum.Tools, t)
		}
		sort.Strings(a.sum.Tools)
		out = append(out, a.sum)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastSeenAt != out[j].LastSeenAt {
			return out[i].LastSeenAt > out[j].LastSeenAt
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// eventSessionDoc is a slim projection of EventRecord for session grouping,
// skipping large ArgsSanitized/ResponsePreview/QueryPreview/ErrorMsg fields.
type eventSessionDoc struct {
	ID                 string   `json:"id"`
	Tool               string   `json:"tool"`
	Repo               string   `json:"repo,omitempty"`
	Repos              []string `json:"repos,omitempty"`
	AgentID            string   `json:"agent_id,omitempty"`
	SessionID          string   `json:"session_id,omitempty"`
	TransportSessionID string   `json:"transport_session_id,omitempty"`
	Host               string   `json:"host,omitempty"`
	ClientName         string   `json:"client_name,omitempty"`
	ClientVersion      string   `json:"client_version,omitempty"`
	Harness            string   `json:"harness,omitempty"`
	Model              string   `json:"model,omitempty"`
	EstReqTokens       int      `json:"est_req_tokens,omitempty"`
	EstRespTokens      int      `json:"est_resp_tokens,omitempty"`
	LatencyMs          int64    `json:"latency_ms"`
	ZeroHits           bool     `json:"zero_hits,omitempty"`
	IsError            bool     `json:"is_error,omitempty"`
	CreatedAt          int64    `json:"created_at"`
	CreatedAtISO       string   `json:"created_at_iso"`
}

func effectiveSessionKeyDoc(e eventSessionDoc) string {
	if s := strings.TrimSpace(e.SessionID); s != "" {
		return s
	}
	if s := strings.TrimSpace(e.TransportSessionID); s != "" {
		return s
	}
	bucket := e.CreatedAt / 1800
	if a := strings.TrimSpace(e.AgentID); a != "" {
		return "agent:" + strings.ToLower(a) + ":" + time.Unix(bucket*1800, 0).UTC().Format("20060102T1504")
	}
	if c := strings.TrimSpace(e.ClientName); c != "" {
		return "client:" + strings.ToLower(c) + ":" + time.Unix(bucket*1800, 0).UTC().Format("20060102T1504")
	}
	return "stateless:" + time.Unix(bucket*1800, 0).UTC().Format("20060102T1504")
}

func groupToolCallSessionsDocs(events []eventSessionDoc, canonFn func(string) string) []ToolCallSessionSummary {
	type acc struct {
		sum   ToolCallSessionSummary
		repos map[string]struct{}
		tools map[string]struct{}
	}
	normRepo := func(r string) string {
		if canonFn != nil {
			return canonFn(r)
		}
		return strings.TrimSpace(r)
	}
	bySess := make(map[string]*acc)
	for _, e := range events {
		sid := effectiveSessionKeyDoc(e)
		a := bySess[sid]
		if a == nil {
			a = &acc{
				sum: ToolCallSessionSummary{
					SessionID:          sid,
					TransportSessionID: e.TransportSessionID,
					AgentID:            e.AgentID,
					Host:               e.Host,
					ClientName:         e.ClientName,
					ClientVersion:      e.ClientVersion,
					Harness:            e.Harness,
					Model:              e.Model,
					FirstSeenAt:        e.CreatedAt,
					FirstSeenISO:       e.CreatedAtISO,
					LastSeenAt:         e.CreatedAt,
					LastSeenISO:        e.CreatedAtISO,
				},
				repos: make(map[string]struct{}),
				tools: make(map[string]struct{}),
			}
			bySess[sid] = a
		}
		a.sum.CallCount++
		if e.IsError {
			a.sum.ErrorCount++
		}
		if e.ZeroHits {
			a.sum.ZeroHitCount++
		}
		a.sum.TotalDurationMs += e.LatencyMs
		a.sum.TotalReqTokens += int64(e.EstReqTokens)
		a.sum.TotalRespTokens += int64(e.EstRespTokens)
		if e.CreatedAt < a.sum.FirstSeenAt {
			a.sum.FirstSeenAt = e.CreatedAt
			a.sum.FirstSeenISO = e.CreatedAtISO
		}
		if e.CreatedAt >= a.sum.LastSeenAt {
			a.sum.LastSeenAt = e.CreatedAt
			a.sum.LastSeenISO = e.CreatedAtISO
			if e.AgentID != "" {
				a.sum.AgentID = e.AgentID
			}
			if e.Host != "" {
				a.sum.Host = e.Host
			}
			if e.ClientName != "" {
				a.sum.ClientName = e.ClientName
			}
			if e.ClientVersion != "" {
				a.sum.ClientVersion = e.ClientVersion
			}
			if e.Harness != "" {
				a.sum.Harness = e.Harness
			}
			if e.Model != "" {
				a.sum.Model = e.Model
			}
			if e.TransportSessionID != "" {
				a.sum.TransportSessionID = e.TransportSessionID
			}
		}
		if r := normRepo(e.Repo); r != "" {
			a.repos[r] = struct{}{}
		}
		for _, r := range e.Repos {
			if cr := normRepo(r); cr != "" {
				a.repos[cr] = struct{}{}
			}
		}
		if e.Tool != "" {
			a.tools[e.Tool] = struct{}{}
		}
	}
	out := make([]ToolCallSessionSummary, 0, len(bySess))
	for _, a := range bySess {
		for r := range a.repos {
			a.sum.Repos = append(a.sum.Repos, r)
		}
		sort.Strings(a.sum.Repos)
		for t := range a.tools {
			a.sum.Tools = append(a.sum.Tools, t)
		}
		sort.Strings(a.sum.Tools)
		out = append(out, a.sum)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LastSeenAt != out[j].LastSeenAt {
			return out[i].LastSeenAt > out[j].LastSeenAt
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// ListToolCallSessions returns MCP tool-call sessions grouped by session_id /
// transport session / implicit stateless window using TreeDB secondary indexes
// and a slim single-snapshot scan.
func (c *ControlStore) ListToolCallSessions(now time.Time, window time.Duration, filter ToolCallSessionFilter) []ToolCallSessionSummary {
	if c == nil {
		return []ToolCallSessionSummary{}
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var sinceUnix int64
	if window > 0 {
		sinceUnix = now.Add(-window).Unix()
	}

	const maxEvents = 2000
	wantRepoRaw := strings.TrimSpace(filter.Repo)
	wantRepoKeys := c.repoMatchKeys(wantRepoRaw)
	wantClientRaw := strings.TrimSpace(filter.ClientName)
	wantClient := strings.ToLower(wantClientRaw)
	wantModelRaw := strings.TrimSpace(filter.Model)
	wantModel := strings.ToLower(wantModelRaw)
	wantAgent := strings.ToLower(strings.TrimSpace(filter.AgentID))

	matches := func(e eventSessionDoc) bool {
		if sinceUnix > 0 && e.CreatedAt < sinceUnix {
			return false
		}
		if len(wantRepoKeys) > 0 {
			ok := c.repoMatchesKeys(e.Repo, wantRepoKeys)
			if !ok {
				for _, r := range e.Repos {
					if c.repoMatchesKeys(r, wantRepoKeys) {
						ok = true
						break
					}
				}
			}
			if !ok {
				return false
			}
		}
		if wantAgent != "" && !strings.Contains(strings.ToLower(e.AgentID), wantAgent) {
			return false
		}
		if wantClient != "" && !strings.Contains(strings.ToLower(e.ClientName+" "+e.Harness), wantClient) {
			return false
		}
		if wantModel != "" && !strings.Contains(strings.ToLower(e.Model), wantModel) {
			return false
		}
		return true
	}

	var docs []eventSessionDoc
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return []ToolCallSessionSummary{}
	}
	c.eventsMu.RLock()
	if c.eventsCol == nil {
		c.eventsMu.RUnlock()
		c.mu.RUnlock()
		return []ToolCallSessionSummary{}
	}

	// Single-snapshot fast path when only the time window is active (default /api/sessions).
	fastScanned := false
	if sinceUnix > 0 && wantRepoRaw == "" && wantClientRaw == "" && wantModelRaw == "" && wantAgent == "" {
		var truncated bool
		var err error
		if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
			truncated, err = c.eventsCol.ScanBorrowedDocumentsByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: sinceUnix, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
				Limit: maxEvents + 1,
			}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
				jsonDoc, mErr := evtReader.JSON(doc.Document)
				if mErr != nil {
					return true, nil
				}
				var e eventSessionDoc
				if unmarshalEventSessionFast(jsonDoc, &e) && e.CreatedAt >= sinceUnix {
					docs = append(docs, e)
				}
				return true, nil
			})
			_ = evtReader.Close()
		} else {
			err = rErr
		}
		if err == nil && !truncated && len(docs) <= maxEvents {
			c.idxStats.recordIndexed(ColMCPEvents, "created_at")
			fastScanned = true
		} else {
			docs = docs[:0]
		}
	}

	if !fastScanned {
		var idSets [][][]byte
		var usedIdx []string
		if wantClientRaw != "" {
			if ids, err := c.eventsCol.FindByIndexValue("client_name", wantClientRaw); err == nil {
				if wantClient != wantClientRaw {
					if lowIDs, err2 := c.eventsCol.FindByIndexValue("client_name", wantClient); err2 == nil {
						ids = unionBytes(ids, lowIDs)
					}
				}
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "client_name")
			}
		}
		if wantModelRaw != "" {
			if ids, err := c.eventsCol.FindByIndexValue("model", wantModelRaw); err == nil {
				if wantModel != wantModelRaw {
					if lowIDs, err2 := c.eventsCol.FindByIndexValue("model", wantModel); err2 == nil {
						ids = unionBytes(ids, lowIDs)
					}
				}
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "model")
			}
		}
		if wantRepoRaw != "" {
			if ids, idxs, ok := c.lookupRepoIndexIDsLocked(c.eventsCol, wantRepoRaw, true); ok {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, idxs...)
			}
		}
		if sinceUnix > 0 {
			if ids, _, err := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: sinceUnix, Inclusive: true},
				Upper: collections.IndexRangeBound{Unbounded: true},
			}); err == nil {
				idSets = append(idSets, ids)
				usedIdx = append(usedIdx, "created_at")
			}
		}

		if len(idSets) == 1 && len(usedIdx) == 1 && usedIdx[0] == "created_at" {
			c.idxStats.recordIndexed(ColMCPEvents, "created_at")
			ids := idSets[0]
			if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
				var buf []byte
				for i := len(ids) - 1; i >= 0 && len(docs) < maxEvents; i-- {
					raw, nextBuf, found, err := evtReader.GetIntoJSON(ids[i], buf)
					buf = nextBuf
					if err != nil || !found || len(raw) == 0 {
						continue
					}
					var e eventSessionDoc
					if unmarshalEventSessionFast(raw, &e) && matches(e) {
						docs = append(docs, e)
					}
				}
				_ = evtReader.Close()
			}
		} else if len(idSets) > 0 {
			c.idxStats.recordIndexed(ColMCPEvents, usedIdx...)
			ids := intersectBytes(idSets)
			if evtReader, rErr := doccodec.NewReader(c.eventsCol); rErr == nil {
				var buf []byte
				for _, id := range ids {
					raw, nextBuf, found, err := evtReader.GetIntoJSON(id, buf)
					buf = nextBuf
					if err != nil || !found || len(raw) == 0 {
						continue
					}
					var e eventSessionDoc
					if unmarshalEventSessionFast(raw, &e) && matches(e) {
						docs = append(docs, e)
					}
				}
				_ = evtReader.Close()
			}
			if len(docs) > maxEvents {
				sort.Slice(docs, func(i, j int) bool {
					if docs[i].CreatedAt != docs[j].CreatedAt {
						return docs[i].CreatedAt > docs[j].CreatedAt
					}
					return docs[i].ID > docs[j].ID
				})
				docs = docs[:maxEvents]
			}
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.eventsCol, func(_, raw []byte) error {
				var e eventSessionDoc
				if unmarshalEventSessionFast(raw, &e) && matches(e) {
					docs = append(docs, e)
				}
				return nil
			})
			if len(docs) > maxEvents {
				sort.Slice(docs, func(i, j int) bool {
					if docs[i].CreatedAt != docs[j].CreatedAt {
						return docs[i].CreatedAt > docs[j].CreatedAt
					}
					return docs[i].ID > docs[j].ID
				})
				docs = docs[:maxEvents]
			}
		}
	}
	c.eventsMu.RUnlock()
	c.mu.RUnlock()

	sessions := groupToolCallSessionsDocs(docs, c.canonicalizeRepo)
	qLow := strings.ToLower(strings.TrimSpace(filter.Query))
	if qLow != "" {
		filtered := make([]ToolCallSessionSummary, 0, len(sessions))
		for _, s := range sessions {
			hay := strings.ToLower(s.SessionID + " " + s.AgentID + " " + s.ClientName + " " + s.Harness + " " + s.Model + " " + strings.Join(s.Repos, " ") + " " + strings.Join(s.Tools, " "))
			if strings.Contains(hay, qLow) {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}
	if len(sessions) > limit {
		sessions = sessions[:limit]
	}
	if sessions == nil {
		sessions = []ToolCallSessionSummary{}
	}
	return sessions
}

// ListSessionCalls returns all tool calls for sessionID sorted chronologically
// (oldest-first) using TreeDB's mcp_events.session_id index for direct sessions
// or a bounded created_at range scan for implicit stateless buckets.
func (c *ControlStore) ListSessionCalls(sessionID string, limit int) ([]EventRecord, error) {
	if c == nil {
		return []EventRecord{}, nil
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return []EventRecord{}, nil
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return []EventRecord{}, nil
	}
	c.eventsMu.RLock()
	if c.eventsCol == nil {
		c.eventsMu.RUnlock()
		c.mu.RUnlock()
		return []EventRecord{}, nil
	}

	var candidates []EventRecord
	isImplicit := strings.HasPrefix(sid, "agent:") || strings.HasPrefix(sid, "client:") || strings.HasPrefix(sid, "stateless:")
	if !isImplicit {
		if ids, err := c.eventsCol.FindByIndexValue("session_id", sid); err == nil {
			c.idxStats.recordIndexed(ColMCPEvents, "session_id")
			candidates = c.loadEventsByIDsLocked(ids)
		}
	}
	if len(candidates) == 0 {
		// Fallback for implicit stateless buckets or transport_session_id-only events:
		// bound via created_at index (last 7d).
		cut := time.Now().UTC().Add(-7 * 24 * time.Hour).Unix()
		if ids, _, err := c.eventsCol.FindByIndexRange("created_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: cut, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
		}); err == nil {
			c.idxStats.recordIndexed(ColMCPEvents, "created_at")
			candidates = c.loadEventsByIDsLocked(ids)
		} else {
			c.idxStats.recordFullScan()
			_ = forEachDoc(c.eventsCol, func(_, doc []byte) error {
				var rec EventRecord
				if DecodeEventRecord(doc, &rec) == nil {
					candidates = append(candidates, rec)
				}
				return nil
			})
		}
	}
	c.eventsMu.RUnlock()
	c.mu.RUnlock()

	var out []EventRecord
	for _, e := range candidates {
		if effectiveSessionKey(e) == sid || strings.TrimSpace(e.SessionID) == sid || strings.TrimSpace(e.TransportSessionID) == sid {
			out = append(out, e)
		}
	}
	// Chronological oldest-first for call-by-call session inspection.
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []EventRecord{}
	}
	return out, nil
}
