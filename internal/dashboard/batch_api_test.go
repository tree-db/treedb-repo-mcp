package dashboard

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

type testBatchResponse struct {
	ElapsedMS float64                       `json:"elapsed_ms"`
	Count     int                           `json:"count"`
	Results   map[string]testBatchSubResult `json:"results"`
}

type testBatchSubResult struct {
	Status    int             `json:"status"`
	ElapsedMS float64         `json:"elapsed_ms"`
	Body      json.RawMessage `json:"body"`
}

func newTestBatchHandler(t *testing.T) (*Handler, func()) {
	t.Helper()
	tmp := t.TempDir()
	st, err := store.Open(config.Config{DataDir: filepath.Join(tmp, "mem")}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	memSvc := memory.NewService(st)
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, false)
	if err != nil {
		_ = st.Close()
		t.Fatalf("coord.OpenOnManager: %v", err)
	}
	ts, err := traces.OpenTraceStore(filepath.Join(tmp, "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		coordSvc.Close()
		_ = st.Close()
		t.Fatalf("traces.OpenTraceStore: %v", err)
	}
	h := NewStandalone(memSvc, coordSvc)
	h.SetTraceStore(ts)
	return h, func() {
		_ = ts.Close()
		coordSvc.Close()
		_ = st.Close()
	}
}

func TestBatchAPI_MethodNotAllowed(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/api/batch", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /api/batch: status=%d, want 405", method, rec.Code)
		}
	}
}

func TestBatchAPI_ValidationErrors(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	// Build a >20 requests payload.
	var over20 []string
	for i := 0; i < 21; i++ {
		over20 = append(over20, fmt.Sprintf(`{"id":"r%d","path":"/api/dashboard"}`, i))
	}
	over20Body := `{"requests":[` + strings.Join(over20, ",") + `]}`

	cases := []struct {
		name string
		body string
	}{
		{name: "invalid_json", body: `{invalid`},
		{name: "missing_requests", body: `{}`},
		{name: "unknown_top_level_field", body: `{"requests":[{"id":"a","path":"/api/dashboard"}],"extra":1}`},
		{name: "unknown_item_field", body: `{"requests":[{"id":"a","path":"/api/dashboard","method":"POST"}]}`},
		{name: "empty_requests", body: `{"requests":[]}`},
		{name: "too_many_requests", body: over20Body},
		{name: "empty_id", body: `{"requests":[{"id":"","path":"/api/dashboard"}]}`},
		{name: "whitespace_id", body: `{"requests":[{"id":"   ","path":"/api/dashboard"}]}`},
		{name: "duplicate_ids", body: `{"requests":[{"id":"a","path":"/api/dashboard"},{"id":"a","path":"/api/agents"}]}`},
		{name: "recursive_batch", body: `{"requests":[{"id":"a","path":"/api/batch"}]}`},
		{name: "mutating_waitlist_cancel", body: `{"requests":[{"id":"a","path":"/api/compute/waitlist/cancel"}]}`},
		{name: "mutating_repos", body: `{"requests":[{"id":"a","path":"/api/repos"}]}`},
		{name: "mutating_memories_retain", body: `{"requests":[{"id":"a","path":"/api/memories/retain"}]}`},
		{name: "streaming_messages", body: `{"requests":[{"id":"a","path":"/api/messages/stream"}]}`},
		{name: "longpoll_messages", body: `{"requests":[{"id":"a","path":"/api/messages/wait"}]}`},
		{name: "non_api_path", body: `{"requests":[{"id":"a","path":"/dashboard"}]}`},
		{name: "scheme_and_host", body: `{"requests":[{"id":"a","path":"http://127.0.0.1/api/dashboard"}]}`},
		{name: "protocol_relative_host", body: `{"requests":[{"id":"a","path":"//evil.example/api/dashboard"}]}`},
		{name: "fragment_in_path", body: `{"requests":[{"id":"a","path":"/api/dashboard#frag"}]}`},
		{name: "fragment_after_query", body: `{"requests":[{"id":"a","path":"/api/dashboard?window=24h#frag"}]}`},
		{name: "dotdot_traversal", body: `{"requests":[{"id":"a","path":"/api/../api/dashboard"}]}`},
		{name: "schema_health_refresh_1", body: `{"requests":[{"id":"a","path":"/api/schema-health?refresh=1"}]}`},
		{name: "schema_health_refresh_true", body: `{"requests":[{"id":"a","path":"/api/schema-health?refresh=true"}]}`},
		{name: "schema_health_refresh_upper_true", body: `{"requests":[{"id":"a","path":"/api/schema-health?foo=1&refresh=TRUE"}]}`},
		{name: "oversized_body", body: `{"requests":[{"id":"a","path":"/api/dashboard?pad=` + strings.Repeat("x", 70<<10) + `"}]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/batch", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("case %s: status=%d, want 400 (body=%s)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestBatchAPI_ParallelExecutionCommonStartAndGzip(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	// Inject a controlled 60ms delay into storage hygiene scan (triggered by /api/schema-health)
	// so we can verify common-start elapsed_ms ordering and concurrent execution.
	h.hygieneTasksHook = func(_ []hygieneScanTask) []hygieneScanTask {
		return []hygieneScanTask{
			{
				target: "slow-db",
				run: func(ctx context.Context) telemetry.DBStorageHygiene {
					select {
					case <-time.After(60 * time.Millisecond):
					case <-ctx.Done():
					}
					return telemetry.DBStorageHygiene{Target: "slow-db"}
				},
			},
		}
	}

	// Verify header propagation (e.g. Authorization / X-Scope-Header) while stripping Accept-Encoding,
	// and inject a 60ms delay on /api/traces to verify parallel execution and common-start timings.
	var sawAuthHeader atomic.Bool
	var sawAcceptEncoding atomic.Bool
	h.SetTraceScopeResolver(func(r *http.Request) *traces.SecurityContext {
		if r.Header.Get("Authorization") == "Bearer test-token" {
			sawAuthHeader.Store(true)
		}
		if r.Header.Get("Accept-Encoding") != "" {
			sawAcceptEncoding.Store(true)
		}
		time.Sleep(60 * time.Millisecond)
		return nil
	})

	payload := `{"requests":[
		{"id":"dashboard","path":"/api/dashboard?window=24h"},
		{"id":"agents","path":"/api/agents?window=24h"},
		{"id":"compute","path":"/api/compute"},
		{"id":"leases","path":"/api/leases"},
		{"id":"messages","path":"/api/messages?window=24h"},
		{"id":"turns","path":"/api/activity-log?window=24h"},
		{"id":"memories","path":"/api/memories"},
		{"id":"schema_health","path":"/api/schema-health"},
		{"id":"traces","path":"/api/traces"}
	]}`

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/batch", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer test-token")
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/batch: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("expected outer response Content-Encoding=gzip, got %q", got)
	}
	if !sawAuthHeader.Load() {
		t.Fatalf("expected Authorization header to be propagated to sub-requests")
	}
	if sawAcceptEncoding.Load() {
		t.Fatalf("expected Accept-Encoding header to be stripped from inner sub-requests")
	}

	gzr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gzr.Close()
	raw, err := io.ReadAll(gzr)
	if err != nil {
		t.Fatalf("gzip read: %v", err)
	}

	var resp testBatchResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal batch response: %v (raw=%s)", err, string(raw))
	}
	if resp.Count != 9 {
		t.Fatalf("count=%d, want 9", resp.Count)
	}
	if len(resp.Results) != 9 {
		t.Fatalf("len(results)=%d, want 9", len(resp.Results))
	}

	// Verify all sub-requests succeeded with valid JSON object bodies.
	for _, id := range []string{"dashboard", "agents", "compute", "leases", "messages", "turns", "memories", "schema_health", "traces"} {
		sub, ok := resp.Results[id]
		if !ok {
			t.Fatalf("missing result %q", id)
		}
		if sub.Status != http.StatusOK {
			t.Fatalf("sub[%q]: status=%d, want 200 (body=%s)", id, sub.Status, string(sub.Body))
		}
		var obj map[string]any
		if err := json.Unmarshal(sub.Body, &obj); err != nil {
			t.Fatalf("sub[%q]: body is not valid JSON object: %v (body=%s)", id, err, string(sub.Body))
		}
	}

	// Common-start timing invariants:
	// - traces slept 60ms, so its elapsed_ms must be >= 50ms.
	// - dashboard and schema_health (SWR) ran concurrently and did not wait for traces or the slow hygiene scan.
	// - total elapsed_ms >= max sub elapsed_ms (within 0.1ms rounding).
	dashMS := resp.Results["dashboard"].ElapsedMS
	schemaMS := resp.Results["schema_health"].ElapsedMS
	tracesMS := resp.Results["traces"].ElapsedMS
	if tracesMS < 50.0 {
		t.Fatalf("expected traces elapsed_ms >= 50ms, got %.1fms", tracesMS)
	}
	if dashMS >= tracesMS {
		t.Fatalf("expected concurrent dashboard (%.1fms) to finish before slow traces (%.1fms)", dashMS, tracesMS)
	}
	if schemaMS >= tracesMS {
		t.Fatalf("expected SWR schema_health (%.1fms) to finish before slow traces (%.1fms)", schemaMS, tracesMS)
	}
	if resp.ElapsedMS+0.1 < tracesMS {
		t.Fatalf("expected batch elapsed_ms (%.1fms) >= slowest sub-request (%.1fms)", resp.ElapsedMS, tracesMS)
	}
}

func TestBatchAPI_PartialSubRequestErrorIsolation(t *testing.T) {
	// Standalone handler with nil coordSvc -> /api/compute returns 503 and
	// /api/traces?since=not-a-timestamp returns 400 while /api/dashboard returns 200.
	h := NewStandalone(nil, nil)

	payload := `{"requests":[
		{"id":"dashboard","path":"/api/dashboard"},
		{"id":"compute","path":"/api/compute"},
		{"id":"bad_traces","path":"/api/traces?since=not-a-timestamp"}
	]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/batch", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/batch: status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var resp testBatchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal batch response: %v", err)
	}
	if resp.Count != 3 {
		t.Fatalf("count=%d, want 3", resp.Count)
	}
	if got := resp.Results["dashboard"].Status; got != http.StatusOK {
		t.Fatalf("dashboard status=%d, want 200", got)
	}
	if got := resp.Results["compute"].Status; got != http.StatusServiceUnavailable {
		t.Fatalf("compute status=%d, want 503 (body=%s)", got, string(resp.Results["compute"].Body))
	}
	var errObj map[string]string
	if err := json.Unmarshal(resp.Results["compute"].Body, &errObj); err != nil || errObj["error"] == "" {
		t.Fatalf("expected JSON error body for compute 503, got %s", string(resp.Results["compute"].Body))
	}
	if got := resp.Results["bad_traces"].Status; got != http.StatusBadRequest {
		t.Fatalf("bad_traces status=%d, want 400 (body=%s)", got, string(resp.Results["bad_traces"].Body))
	}
}

func TestDashboardHTML_BatchRefreshMarkersAndInvariants(t *testing.T) {
	h := NewStandalone(nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard/operations", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard: status=%d, want 200", rec.Code)
	}
	html := rec.Body.String()

	for _, marker := range []string{
		`'/api/batch'`,
		`refreshAllFallback`,
		`formatBatchTimingSuffix`,
		`formatBatchTimingTooltip`,
		`buildSchemaHealthPath(false)`,
		`buildDashboardPath(true)`,
		`params.set('compact', '1')`,
		`data.session_count`,
		`peer sync: scoped`,
		`handshake active`,
		`doc_outlines_count`,
		`Source Sans Pro`,
		`brand-db`,
		`id="computeWaitlistSection"`,
	} {
		if !strings.Contains(html, marker) {
			t.Fatalf("expected %q in /dashboard HTML", marker)
		}
	}
	if strings.Contains(html, "@keyframes") || strings.Contains(html, "transition:") || strings.Contains(html, "-webkit-line-clamp") {
		t.Fatalf("expected zero CSS motion and no -webkit-line-clamp in /dashboard HTML")
	}
}

func TestDashboardAPI_CompactMode(t *testing.T) {
	h, cleanup := newTestBatchHandler(t)
	defer cleanup()

	ctx := context.Background()
	coordSvc := h.coordService()
	if coordSvc == nil {
		t.Fatal("expected coordSvc in test handler")
	}
	if _, err := coordSvc.RecordTurn(ctx, coord.TurnInput{
		AgentID:   "agent-compact-1",
		SessionID: "sess-compact-1",
		Repo:      "snissn/treedb-repo-mcp",
		Status:    "working",
		Summary:   "Testing compact dashboard payload deduplication with realistic turn text",
	}); err != nil {
		t.Fatalf("RecordTurn: %v", err)
	}
	if _, err := coordSvc.AcquireLease(ctx, coord.AcquireLeaseInput{
		AgentID:  "agent-compact-1",
		Repo:     "snissn/treedb-repo-mcp",
		Resource: "internal/dashboard/dashboard.go",
		Summary:  "compact test",
		TTLSec:   300,
	}); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	if _, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
		FromAgentID: "agent-compact-1",
		ToAgentID:   "*",
		Repo:        "snissn/treedb-repo-mcp",
		Body:        "Broadcast message to verify compact mode omits recent_messages and messages_summary",
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	fullRec := httptest.NewRecorder()
	h.ServeHTTP(fullRec, httptest.NewRequest(http.MethodGet, "/api/dashboard?window=24h", nil))
	if fullRec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard: status=%d body=%s", fullRec.Code, fullRec.Body.String())
	}
	var fullBody map[string]any
	if err := json.Unmarshal(fullRec.Body.Bytes(), &fullBody); err != nil {
		t.Fatalf("unmarshal full dashboard: %v", err)
	}

	compactRec := httptest.NewRecorder()
	h.ServeHTTP(compactRec, httptest.NewRequest(http.MethodGet, "/api/dashboard?window=24h&compact=1", nil))
	if compactRec.Code != http.StatusOK {
		t.Fatalf("GET /api/dashboard?compact=1: status=%d body=%s", compactRec.Code, compactRec.Body.String())
	}
	var compactBody map[string]any
	if err := json.Unmarshal(compactRec.Body.Bytes(), &compactBody); err != nil {
		t.Fatalf("unmarshal compact dashboard: %v", err)
	}

	// Compact response must include compact=true and core summary fields.
	if compactFlag, ok := compactBody["compact"].(bool); !ok || !compactFlag {
		t.Fatalf("expected compact=true in compact response, got %#v", compactBody["compact"])
	}
	for _, key := range []string{
		"generated_at", "mode", "active_window", "overall_health", "repo_count",
		"overview", "repos", "memory_summary", "session_count", "storage_history",
		"ocr_runtime", "embedding_telemetry", "tool_descriptions",
	} {
		if _, ok := compactBody[key]; !ok {
			t.Fatalf("compact response missing required key %q", key)
		}
	}
	if got, ok := compactBody["session_count"].(float64); !ok || int(got) != 1 {
		t.Fatalf("compact session_count=%#v, want 1", compactBody["session_count"])
	}

	// Compact response must omit heavy/duplicate fields already returned by sibling batch endpoints.
	omittedKeys := []string{
		"active_agents", "agent_summary", "recent_events", "recent_messages",
		"messages_summary", "sessions", "recent_turns", "leases",
		"lease_summary", "storage_hygiene", "storage_warnings",
	}
	for _, key := range omittedKeys {
		if _, present := compactBody[key]; present {
			t.Fatalf("compact response must omit %q", key)
		}
		// Default (non-compact) response must remain 100% unchanged and include all of them.
		if _, present := fullBody[key]; !present {
			t.Fatalf("default full response missing expected key %q", key)
		}
	}
	if _, present := fullBody["compact"]; present {
		t.Fatalf("default full response should not include compact key")
	}

	if compactRec.Body.Len() >= fullRec.Body.Len() {
		t.Fatalf("expected compact payload (%d bytes) to be smaller than full payload (%d bytes)",
			compactRec.Body.Len(), fullRec.Body.Len())
	}
}
