package mcpserver

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

	waitSpans := func(tid string, want int) []traces.SpanRecord {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			spans, err := ts.ListByTraceID(context.Background(), tid)
			if err != nil {
				t.Fatalf("ListByTraceID %s: %v", tid, err)
			}
			if len(spans) == want || time.Now().After(deadline) {
				return spans
			}
			time.Sleep(15 * time.Millisecond)
		}
	}

	spans1 := waitSpans(traceID, 1)
	if len(spans1) != 1 || spans1[0].ToolName != "status" || spans1[0].ParentSpanID != parentSpanID || spans1[0].Client != "treedb-mcp" {
		t.Fatalf("unexpected correlated span 1: %+v", spans1)
	}

	spans2 := waitSpans(traceID2, 1)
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

type blockingTestCipher struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (c *blockingTestCipher) Encrypt(ctx context.Context, _, plaintext []byte) ([]byte, error) {
	c.once.Do(func() {
		close(c.entered)
	})
	select {
	case <-c.release:
		return append([]byte(nil), plaintext...), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *blockingTestCipher) Decrypt(_ context.Context, _, ciphertext []byte) ([]byte, error) {
	return append([]byte(nil), ciphertext...), nil
}

func TestMCPServer_MCPCallsNeverBlockOnSlowTraceStore(t *testing.T) {
	t.Parallel()

	cipher := &blockingTestCipher{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{
		PayloadCipher: cipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-cipher.release:
		default:
			close(cipher.release)
		}
		_ = ts.Close()
	})

	srv := New(nil, nil)
	srv.SetTraceStore(ts)

	// Send 1 priming traced call and wait until the async ingest worker is
	// confirmed stalled inside Encrypt, then time the remaining calls while
	// traces-db remains completely blocked.
	const nCalls = 5
	traceID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	parentSpanID := "bbbbbbbbbbbbbbbb"
	sendCall := func(idx int) {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status","arguments":{}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-TreeDB-Trace-ID", traceID)
		req.Header.Set("traceparent", "00-"+traceID+"-"+parentSpanID+"-01")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d POST /mcp status=%d body=%s", idx, rec.Code, rec.Body.String())
		}
	}

	sendCall(0)
	select {
	case <-cipher.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("expected async ingest worker to enter blocking Encrypt")
	}

	start := time.Now()
	for i := 1; i < nCalls; i++ {
		sendCall(i)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("%d traced MCP calls took %v while traces-db write path was stalled", nCalls-1, elapsed)
	}

	// Unblock traces-db and confirm all 5 correlated spans flush cleanly.
	close(cipher.release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		spans, err := ts.ListByTraceID(context.Background(), traceID)
		if err != nil {
			t.Fatalf("ListByTraceID: %v", err)
		}
		if len(spans) == nCalls {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d flushed spans, got %d (stats=%+v)", nCalls, len(spans), ts.AsyncQueueStats())
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestBoundedSpanErrorPreview(t *testing.T) {
	// ASCII oversized error is truncated to maxBytes and cloned (no backing retention).
	longASCII := strings.Repeat("x", 10000)
	got := boundedSpanErrorPreview(longASCII, 4096)
	if len(got) != 4096 {
		t.Fatalf("len(got) = %d, want 4096", len(got))
	}

	// Multibyte UTF-8 error respects byte cap and ends on a valid rune boundary.
	longUTF8 := strings.Repeat("é", 3000)
	gotUTF8 := boundedSpanErrorPreview(longUTF8, 4096)
	if len(gotUTF8) > 4096 {
		t.Fatalf("len(gotUTF8) = %d, want <= 4096", len(gotUTF8))
	}
	if len(gotUTF8)%2 != 0 {
		t.Fatalf("expected valid 2-byte UTF-8 boundary, got len=%d", len(gotUTF8))
	}
}
