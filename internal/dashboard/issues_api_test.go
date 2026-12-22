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

func postIssue(t *testing.T, h *Handler, path, body string, wantCode int) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	if rec.Code != wantCode {
		t.Fatalf("POST %s %s: status=%d, want %d: %s", path, body, rec.Code, wantCode, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func issueTestSpans(now time.Time) []traces.SpanRecord {
	var spans []traces.SpanRecord
	for i := 0; i < 9; i++ {
		tenant, message := "a", "deadline exceeded"
		if i%3 == 0 {
			tenant, message = "b", "secret of tenant b"
		}
		spans = append(spans, traces.SpanRecord{
			TraceID: fmt.Sprintf("trace-%d", i), SpanID: fmt.Sprintf("span-%d", i), TenantID: tenant,
			AgentID: "agent-" + tenant, Client: "test", Status: "error", ErrorType: "timeout", ErrorMessage: message,
			StartNs: now.Add(-time.Duration(i) * 5 * time.Hour).UnixNano(),
		})
	}
	return spans
}

func TestIssuesAPI(t *testing.T) {
	h := payloadTraceHandler(t, issueTestSpans(time.Now()))

	list := getJSON(t, h, "/api/issues?window=7d", http.StatusOK)
	issues := list["issues"].([]any)
	if list["enabled"] != true || list["window"] != "7d" || list["step"] != "day" || list["complete"] != true || list["total"] != 2.0 ||
		list["other"] != 0.0 || list["can_resolve"] != true || list["grouped_by"] != "message" || len(issues) != 2 {
		t.Fatalf("list = %v", list)
	}
	first := issues[0].(map[string]any)
	if first["count"] != 6.0 || first["error_type"] != "timeout" || first["sample_message"] != "deadline exceeded" || first["sample_trace_id"] != "trace-1" ||
		len(first["trend"].([]any)) != len(list["steps"].([]any)) || first["agents"].(map[string]any)["total"] != 1.0 {
		t.Fatalf("issue = %v", first)
	}
	if page := getJSON(t, h, "/api/issues?window=7d&limit=1&offset=1&agent_id=agent-b", http.StatusOK); page["total"] != 1.0 || len(page["issues"].([]any)) != 0 {
		t.Fatalf("second page = %v", page)
	}
	for _, bad := range []string{"state=closed", "limit=0", "limit=x", "limit=500", "offset=-1", "step=week", "window=30d&step=hour", "since=bad"} {
		getJSON(t, h, "/api/issues?"+bad, http.StatusBadRequest)
	}

	path := "/api/issues/" + first["fingerprint"].(string)
	detail := getJSON(t, h, path+"?window=7d&step=hour", http.StatusOK)
	if detail["enabled"] != true || detail["step"] != "hour" || detail["issue"].(map[string]any)["count"] != 6.0 || len(detail["samples"].([]any)) != 5 {
		t.Fatalf("detail = %v", detail)
	}
	getJSON(t, h, "/api/issues/00000000000000ab", http.StatusNotFound)
	for _, bad := range []string{"", "xyz", "ab", "0000000000000000", path[len("/api/issues/"):] + "/more"} {
		getJSON(t, h, "/api/issues/"+bad, http.StatusBadRequest)
	}

	state := func(body map[string]any) any { return body["issue"].(map[string]any)["state"] }
	resolved := postIssue(t, h, path+"?window=7d", `{"action":"resolve"}`, http.StatusOK)
	if state(resolved) != traces.IssueResolved || resolved["issue"].(map[string]any)["resolved_at"] == nil || resolved["issue"].(map[string]any)["count"] != 6.0 {
		t.Fatalf("resolved = %v", resolved)
	}
	for filter, want := range map[string]float64{"resolved": 1, "unresolved": 1, "": 2} {
		if got := getJSON(t, h, "/api/issues?window=7d&state="+filter, http.StatusOK)["total"]; got != want {
			t.Fatalf("state=%s: %v issues, want %v", filter, got, want)
		}
	}
	if got := state(postIssue(t, h, path+"?window=7d", `{"action":"reopen"}`, http.StatusOK)); got == traces.IssueResolved {
		t.Fatalf("state after reopen = %v", got)
	}
	for _, bad := range []string{"", "{", "[]", "{}", `{"action":"delete"}`, `{"action":1}`} {
		postIssue(t, h, path, bad, http.StatusBadRequest)
	}
	postIssue(t, h, "/api/issues/00000000000000ab", `{"action":"resolve"}`, http.StatusNotFound)
	for method, path := range map[string]string{http.MethodPost: "/api/issues", http.MethodDelete: path} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s: status=%d, want 405", method, path, rec.Code)
		}
	}

	h.SetTraceStore(nil)
	if body := getJSON(t, h, "/api/issues", http.StatusOK); body["enabled"] != false || len(body["issues"].([]any)) != 0 {
		t.Fatalf("without a store = %v", body)
	}
	if body := getJSON(t, h, path, http.StatusOK); body["enabled"] != false || body["issue"] != nil {
		t.Fatalf("without a store = %v", body)
	}
	postIssue(t, h, path, `{"action":"resolve"}`, http.StatusConflict)
}

func TestIssuesAPI_LimitedCallers(t *testing.T) {
	h := payloadTraceHandler(t, issueTestSpans(time.Now()))
	var hidden string // the issue of tenant b
	for _, i := range getJSON(t, h, "/api/issues?window=7d&agent_id=agent-b", http.StatusOK)["issues"].([]any) {
		hidden = i.(map[string]any)["fingerprint"].(string)
	}
	for name, tc := range map[string]struct {
		scope  traces.SecurityContext
		absent []string
		count  float64
	}{
		"tenant":   {traces.SecurityContext{TenantID: "a"}, []string{"secret", "agent-b", hidden}, 6},
		"redacted": {traces.SecurityContext{RedactPayloads: true}, []string{"secret", "deadline", hidden}, 9},
	} {
		t.Run(name, func(t *testing.T) {
			h.traceScopeFn = func(*http.Request) *traces.SecurityContext { return &tc.scope }
			list := getJSON(t, h, "/api/issues?window=7d", http.StatusOK)
			issue := list["issues"].([]any)[0].(map[string]any)
			if list["total"] != 1.0 || list["can_resolve"] != false || issue["count"] != tc.count {
				t.Fatalf("list = %v", list)
			}
			path := "/api/issues/" + issue["fingerprint"].(string)
			for _, p := range []string{"/api/issues?window=7d", path + "?window=7d"} {
				body := getPath(h, p).Body.String()
				for _, word := range tc.absent {
					if strings.Contains(body, word) {
						t.Fatalf("GET %s has %q: %s", p, word, body)
					}
				}
			}
			getJSON(t, h, "/api/issues/"+hidden+"?window=7d", http.StatusNotFound)
			// The answer does not tell which issues exist.
			for _, p := range []string{path, "/api/issues/" + hidden, "/api/issues/00000000000000ab"} {
				if body := postIssue(t, h, p+"?window=7d", `{"action":"resolve"}`, http.StatusForbidden); strings.Contains(fmt.Sprint(body), "secret") {
					t.Fatalf("POST %s = %v", p, body)
				}
			}
		})
	}
}
