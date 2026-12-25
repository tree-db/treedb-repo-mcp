package dashboard

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func getJSON(t *testing.T, h *Handler, path string, wantCode int) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != wantCode {
		t.Fatalf("GET %s: status=%d, want %d: %s", path, rec.Code, wantCode, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return body
}

func TestTimeseriesAndRollupsAPI(t *testing.T) {
	now := time.Now().UTC()
	var spans []traces.SpanRecord
	for i := 0; i < 6; i++ {
		spans = append(spans, traces.SpanRecord{
			TraceID: fmt.Sprintf("trace-%d", i/2), SpanID: fmt.Sprintf("span-%d", i), TenantID: []string{"a", "b"}[i%2],
			Client: "test", Model: []string{"claude-opus-5-6", "unknown-model"}[i%2], Status: "ok",
			StartNs: now.Add(-time.Duration(i) * 10 * time.Hour).UnixNano(), InputTokens: 1000, OutputTokens: 100, DurationMs: 50,
		})
	}
	h := payloadTraceHandler(t, spans)

	body := getJSON(t, h, "/api/traces/rollups?window=7d", http.StatusOK)
	if body["execution_path"] != traces.ExecutionPathTypedColumnPart || body["total_spans"] != 6.0 || body["total_traces"] != 3.0 ||
		body["complete"] != true || body["truncated"] != false || body["cost_estimated"] != true || body["latency_error_pct"] != 1.0 {
		t.Fatalf("rollups = %v", body)
	}
	from, err := time.Parse(time.RFC3339Nano, body["covered_from"].(string))
	wantFrom := now.Add(-7 * 24 * time.Hour)
	if err != nil || from.Before(wantFrom.Add(-time.Minute)) || from.After(wantFrom.Add(time.Minute)) {
		t.Fatalf("covered_from = %v, err=%v, want within 1m of %s", body["covered_from"], err, wantFrom.Format(time.RFC3339))
	}
	to, err := time.Parse(time.RFC3339Nano, body["covered_to"].(string))
	if err != nil || to.Before(now.Add(-time.Second)) || !from.Before(to) {
		t.Fatalf("covered_from=%v covered_to=%v err=%v", body["covered_from"], body["covered_to"], err)
	}
	if body := getJSON(t, h, "/api/traces/rollups?window=7d&model=unknown-model", http.StatusOK); body["total_spans"] != 3.0 || body["cost_estimated"] != nil {
		t.Fatalf("rollups without estimates = %v", body)
	}
	session := getJSON(t, h, "/api/traces/rollups?window=7d&session_id=none", http.StatusOK)
	if session["complete"] != true || session["latency_error_pct"] != 0.0 || session["total_spans"] != 0.0 {
		t.Fatalf("rollups of a session = %v", session)
	}

	countSpans := func(body map[string]any) (spans, traceCount float64, estimated bool) {
		t.Helper()
		if body["enabled"] != true || body["complete"] != true || body["latency_error_pct"] != 1.0 {
			t.Fatalf("time series = %v", body)
		}
		for _, s := range body["series"].([]any) {
			for _, p := range s.(map[string]any)["points"].([]any) {
				point := p.(map[string]any)
				spans += point["spans"].(float64)
				traceCount += point["traces"].(float64)
				estimated = estimated || point["cost_estimated"] == true
				if _, err := time.Parse(time.RFC3339, point["t"].(string)); err != nil {
					t.Fatal(err)
				}
			}
		}
		return spans, traceCount, estimated
	}
	const path = "/api/traces/timeseries?window=7d&group_by=model"
	for _, step := range []string{"hour", "day"} {
		body := getJSON(t, h, path+"&step="+step, http.StatusOK)
		n, traceCount, estimated := countSpans(body)
		if n != 6 || traceCount < 3 || !estimated || body["step"] != step || body["group_by"] != "model" || len(body["series"].([]any)) != 2 {
			t.Fatalf("time series = %v", body)
		}
	}
	for _, bad := range []string{"", "&step=week", "&step=hour&window=30d", "&step=day&session_id=s", "&step=day&since=bad"} {
		getJSON(t, h, strings.Replace("/api/traces/timeseries?x=1"+bad, "x=1&", "", 1), http.StatusBadRequest)
	}
	getJSON(t, h, "/api/traces/timeseries?step=day&group_by=tool", http.StatusBadRequest)
	getJSON(t, h, path+"&step=day&top_by=tokens", http.StatusBadRequest)
	getJSON(t, h, path+"&step=day&top_by=cost", http.StatusOK)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path+"&step=day", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: status=%d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	batch := `{"requests":[{"id":"a","path":"` + path + `&step=day"}]}`
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/batch", strings.NewReader(batch)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "claude-opus-5-6") {
		t.Fatalf("batch: status=%d body=%s", rec.Code, rec.Body.String())
	}

	h.traceScopeFn = func(*http.Request) *traces.SecurityContext { return &traces.SecurityContext{TenantID: "a"} }
	if n, _, _ := countSpans(getJSON(t, h, path+"&step=day", http.StatusOK)); n != 3 {
		t.Fatalf("tenant a sees %v spans, want 3", n)
	}
	if body := getJSON(t, h, "/api/traces/rollups?window=7d", http.StatusOK); body["total_spans"] != 3.0 {
		t.Fatalf("tenant a: rollups = %v", body)
	}

	h.SetTraceStore(nil)
	if body := getJSON(t, h, path+"&step=day", http.StatusOK); body["enabled"] != false || len(body["series"].([]any)) != 0 {
		t.Fatalf("without a store = %v", body)
	}
}
