package mcpserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestMCPServer_TraceCorrelationHeadersEmitSpan(t *testing.T) {
	t.Parallel()

	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	srv := New(nil, nil)
	srv.SetTraceStore(ts)

	// 1. OPTIONS exposes X-TreeDB-Trace-ID and traceparent.
	optReq := httptest.NewRequest(http.MethodOptions, "/mcp", nil)
	optRec := httptest.NewRecorder()
	srv.ServeHTTP(optRec, optReq)
	allow := optRec.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(allow, "X-TreeDB-Trace-ID") || !strings.Contains(allow, "traceparent") {
		t.Fatalf("expected CORS allow headers to include trace correlation headers, got %q", allow)
	}

	call := func(hdrs map[string]string) {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status","arguments":{}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /mcp status=%d body=%s", rec.Code, rec.Body.String())
		}
	}

	// 2. Valid X-TreeDB-Trace-ID + matching traceparent emits correlated span.
	traceID := "0123456789abcdef0123456789abcdef"
	parentSpanID := "0123456789abcdef"
	call(map[string]string{
		"X-TreeDB-Trace-ID": traceID,
		"traceparent":       "00-" + traceID + "-" + parentSpanID + "-01",
	})

	// 3. All-zero / malformed headers (including version-00 with extra field) are ignored (zero spans emitted).
	call(map[string]string{
		"X-TreeDB-Trace-ID": strings.Repeat("0", 32),
		"traceparent":       "ff-" + strings.Repeat("a", 32) + "-" + strings.Repeat("b", 16) + "-01",
	})
	call(map[string]string{
		"traceparent": "00-" + strings.Repeat("c", 32) + "-" + strings.Repeat("d", 16) + "-01-extra",
	})

	// 4. Valid traceparent alone also correlates.
	traceID2 := "fedcba9876543210fedcba9876543210"
	parentID2 := "fedcba9876543210"
	call(map[string]string{
		"traceparent": "00-" + traceID2 + "-" + parentID2 + "-01",
	})

	spans1, err := ts.ListByTraceID(context.Background(), traceID)
	if err != nil {
		t.Fatalf("ListByTraceID traceID: %v", err)
	}
	if len(spans1) != 1 || spans1[0].ToolName != "status" || spans1[0].ParentSpanID != parentSpanID || spans1[0].Client != "treedb-mcp" {
		t.Fatalf("unexpected correlated span 1: %+v", spans1)
	}

	spans2, err := ts.ListByTraceID(context.Background(), traceID2)
	if err != nil {
		t.Fatalf("ListByTraceID traceID2: %v", err)
	}
	if len(spans2) != 1 || spans2[0].ParentSpanID != parentID2 {
		t.Fatalf("unexpected correlated span 2: %+v", spans2)
	}

	spansZero, err := ts.ListByTraceID(context.Background(), strings.Repeat("0", 32))
	if err != nil || len(spansZero) != 0 {
		t.Fatalf("expected 0 spans for invalid all-zero trace_id, got %+v err=%v", spansZero, err)
	}
	spansExtra, err := ts.ListByTraceID(context.Background(), strings.Repeat("c", 32))
	if err != nil || len(spansExtra) != 0 {
		t.Fatalf("expected 0 spans for version-00 traceparent with extra field, got %+v err=%v", spansExtra, err)
	}
}
