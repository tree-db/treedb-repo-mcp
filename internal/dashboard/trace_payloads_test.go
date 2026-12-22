package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func payloadTraceHandler(tb testing.TB, spans []traces.SpanRecord) *Handler {
	tb.Helper()
	ts, err := traces.OpenTraceStore(filepath.Join(tb.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		tb.Fatalf("OpenTraceStore: %v", err)
	}
	tb.Cleanup(func() { _ = ts.Close() })
	if _, err := ts.WriteSpans(context.Background(), spans); err != nil {
		tb.Fatalf("WriteSpans: %v", err)
	}
	h := NewStandalone(nil, nil)
	h.SetTraceStore(ts)
	return h
}

func getPath(h *Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestTraceTreeWithoutPayloadsAndSpanRoute(t *testing.T) {
	h := payloadTraceHandler(t, []traces.SpanRecord{
		{TraceID: "tr-1", SpanID: "root", Repo: "example/engine", OpName: "agent.turn", Status: "ok", StartNs: 100, DurationMs: 9, InputTokens: 7, InputText: "needle-input", AttributesJSON: `{"k":"needle-attr"}`},
		{TraceID: "tr-1", SpanID: "child", ParentSpanID: "root", Repo: "example/engine", OpName: "tool.call", Status: "error", ErrorType: "timeout", ErrorMessage: "needle-error", StartNs: 200, DurationMs: 3},
		{TraceID: "tr-1", SpanID: "bare", ParentSpanID: "root", Repo: "example/engine", OpName: "log", Status: "ok", StartNs: 300},
	})

	full := getPath(h, "/api/traces/tr-1").Body.String()
	for _, want := range []string{"needle-input", "needle-attr", "needle-error"} {
		if !strings.Contains(full, want) {
			t.Fatalf("default response lost %q: %s", want, full)
		}
	}
	if strings.Contains(full, "has_payload") {
		t.Fatalf("default response must not change shape: %s", full)
	}

	rec := getPath(h, "/api/traces/tr-1?payloads=0")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "needle") {
		t.Fatalf("payloads=0: code=%d body=%s", rec.Code, rec.Body.String())
	}
	var tree struct {
		SpanCount   int                `json:"span_count"`
		ErrorCount  int                `json:"error_count"`
		InputTokens int64              `json:"input_tokens"`
		Roots       []*traces.SpanNode `json:"roots"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tree); err != nil {
		t.Fatal(err)
	}
	if tree.SpanCount != 3 || tree.ErrorCount != 1 || tree.InputTokens != 7 || len(tree.Roots) != 1 || len(tree.Roots[0].Children) != 2 {
		t.Fatalf("payloads=0 changed counts or shape: %+v", tree)
	}
	root := tree.Roots[0]
	if !root.HasPayload || !root.Children[0].HasPayload || root.Children[1].HasPayload || root.Span.PayloadStripped {
		t.Fatalf("unexpected payload flags: %+v", tree)
	}

	rec = getPath(h, "/api/traces/tr-1/spans/child")
	var got struct {
		Span traces.SpanRecord `json:"span"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK || got.Span.ErrorMessage != "needle-error" {
		t.Fatalf("span route: code=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}

	for path, want := range map[string]int{
		"/api/traces/tr-1/spans/missing": http.StatusNotFound,
		"/api/traces/other/spans/child":  http.StatusNotFound,
		"/api/traces/tr-1/spans/":        http.StatusBadRequest,
		"/api/traces/tr-1/spans/child/x": http.StatusBadRequest,
		"/api/traces/tr-1/other/child":   http.StatusBadRequest,
		"/api/traces/tr-1/child":         http.StatusBadRequest,
	} {
		if rec := getPath(h, path); rec.Code != want {
			t.Errorf("GET %s: code=%d, want %d", path, rec.Code, want)
		}
	}
	post := httptest.NewRecorder()
	h.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/api/traces/tr-1/spans/child", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST span route: code=%d, want 405", post.Code)
	}
}

func TestTraceSpanRouteFollowsCallerScope(t *testing.T) {
	h := payloadTraceHandler(t, []traces.SpanRecord{
		{TraceID: "tr-1", SpanID: "s1", Repo: "example/engine", TenantID: "tenant-a", OpName: "chat", Status: "ok", StartNs: 100, DurationMs: 9, OutputText: "needle-output"},
	})
	var scope *traces.SecurityContext
	h.SetTraceScopeResolver(func(*http.Request) *traces.SecurityContext { return scope })

	for _, hidden := range []*traces.SecurityContext{
		{TenantID: "tenant-b"},
		{AllowedRepos: []string{"example/other"}},
		{ACLGroups: []string{"group-x"}},
	} {
		scope = hidden
		denied, missing := getPath(h, "/api/traces/tr-1/spans/s1"), getPath(h, "/api/traces/tr-1/spans/none")
		if denied.Code != http.StatusNotFound || denied.Body.String() != missing.Body.String() {
			t.Errorf("scope %+v: code=%d body=%s", hidden, denied.Code, denied.Body.String())
		}
	}

	scope = &traces.SecurityContext{TenantID: "tenant-a", RedactPayloads: true}
	for _, path := range []string{"/api/traces/tr-1/spans/s1", "/api/traces/tr-1?payloads=0"} {
		rec := getPath(h, path)
		body := rec.Body.String()
		if rec.Code != http.StatusOK || strings.Contains(body, "needle") || strings.Contains(body, "has_payload") || !strings.Contains(body, "payload_stripped") {
			t.Errorf("redacted GET %s: code=%d body=%s", path, rec.Code, body)
		}
	}

	scope = &traces.SecurityContext{TenantID: "tenant-a"}
	if body := getPath(h, "/api/traces/tr-1/spans/s1").Body.String(); !strings.Contains(body, "needle-output") {
		t.Errorf("allowed scope lost the payload: %s", body)
	}
}

func largePayloadTrace(n int) []traces.SpanRecord {
	spans := make([]traces.SpanRecord, n)
	for i := range spans {
		spans[i] = traces.SpanRecord{
			TraceID: "tr-big", SpanID: fmt.Sprintf("span-%05d", i), OpName: "tool.call", ToolName: "search_code",
			Status: "ok", StartNs: int64(i + 1), DurationMs: 5, ToolResultText: strings.Repeat("x", 1024),
		}
		if i > 0 {
			spans[i].ParentSpanID = "span-00000"
		}
	}
	return spans
}

func TestTraceTreeWithoutPayloadsIsMuchSmaller(t *testing.T) {
	h := payloadTraceHandler(t, largePayloadTrace(2000))
	full := getPath(h, "/api/traces/tr-big").Body.Len()
	small := getPath(h, "/api/traces/tr-big?payloads=0").Body.Len()
	t.Logf("2,000 spans: full=%d bytes, payloads=0 %d bytes", full, small)
	if small*10 > full*3 {
		t.Fatalf("payloads=0 is %d of %d bytes, want at least 70%% smaller", small, full)
	}
}

func BenchmarkTraceTree(b *testing.B) {
	h := payloadTraceHandler(b, largePayloadTrace(2000))
	for _, path := range []string{"/api/traces/tr-big", "/api/traces/tr-big?payloads=0", "/api/traces/tr-big/spans/span-01000"} {
		b.Run(strings.TrimPrefix(path, "/api/traces/tr-big"), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if rec := getPath(h, path); rec.Code != http.StatusOK {
					b.Fatal(rec.Code)
				}
			}
		})
	}
}
