package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/alerts"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func postAlerts(t *testing.T, h *Handler, path, body, contentType string, want int) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != want {
		t.Fatalf("POST %s %s: status %d, want %d: %s", path, body, rec.Code, want, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return out
}

func TestAlertRules(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	var spans []traces.SpanRecord
	add := func(n int, age time.Duration, status, msg string, cost float64) {
		for range n {
			spans = append(spans, traces.SpanRecord{TraceID: "t", SpanID: fmt.Sprint(len(spans)), OpName: "chat", Status: status, ErrorType: "timeout", ErrorMessage: msg,
				StartNs: now.Add(-age).UnixNano(), DurationMs: 1, CostUSD: cost})
			if status == "ok" {
				spans[len(spans)-1].ErrorType = ""
			}
		}
	}
	add(3, 40*time.Hour, "error", "seen before", 0)
	add(1, 2*time.Minute, "error", "seen before", 0)
	add(9, 2*time.Minute, "error", "never seen", 0)
	add(90, 2*time.Minute, "ok", "", 0.5)
	h := payloadTraceHandler(t, spans)
	ts := h.traceStoreRef()
	if c := checkNewErrors(ctx, ts); c.Complete {
		t.Fatalf("nothing was counted yet, but the check is complete: %+v", c)
	}
	ts.StartTotals()

	// Whether an error is new is known when all hours were counted once.
	var c alerts.Check
	for deadline := time.Now().Add(20 * time.Second); !c.Complete && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		c = checkNewErrors(ctx, ts)
	}
	if !c.Complete || len(c.Findings) != 1 || c.Findings[0].Title != "New error: timeout" || c.Findings[0].Message != "never seen" || c.Findings[0].Detail != "9 times in 24 hours" {
		t.Fatalf("new errors = %+v", c)
	}

	if c := checkErrorRate(ctx, ts, 10, now); !c.Complete || len(c.Findings) != 1 || c.Findings[0].Detail != "10.0% of 100 steps failed in the last hour" {
		t.Fatalf("at the limit = %+v", c)
	}
	if c := checkErrorRate(ctx, ts, 12, now); !c.Complete || len(c.Findings) != 0 || len(c.Holds) != 1 {
		t.Fatalf("just below = %+v", c)
	}
	if c := checkErrorRate(ctx, ts, 20, now); !c.Complete || len(c.Findings)+len(c.Holds) != 0 {
		t.Fatalf("far below = %+v", c)
	}
	if c := checkErrorRate(ctx, ts, 1, now.Add(-39*time.Hour)); !c.Complete || len(c.Findings) != 0 {
		t.Fatalf("three steps are not a rate: %+v", c)
	}

	group, _ := traces.ParseFingerprint(c.Findings[0].Key)
	if err := ts.SetIssueResolved(ctx, traces.RollupQuery{Window: alertErrorPeriod}, group, true); err != nil {
		t.Fatal(err)
	}
	if c := checkNewErrors(ctx, ts); !c.Complete || len(c.Findings) != 0 {
		t.Fatalf("a resolved error is no news: %+v", c)
	}
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{{TraceID: "t", SpanID: "again", OpName: "chat", Status: "error", ErrorType: "timeout", ErrorMessage: "never seen", StartNs: time.Now().UnixNano(), DurationMs: 1}}); err != nil {
		t.Fatal(err)
	}
	if again := checkNewErrors(ctx, ts); !again.Complete || len(again.Findings) != 1 || again.Findings[0].Title != "Error is back: timeout" || again.Findings[0].Key == c.Findings[0].Key {
		t.Fatalf("a returned error = %+v", again)
	}

	at := now.UTC().Truncate(24 * time.Hour).Add(24*time.Hour - 1) // the end of today
	if now.UTC().Add(-2*time.Minute).Day() != now.UTC().Day() {
		t.Skip("right after midnight UTC")
	}
	if c := checkDailyCost(ctx, ts, 45, at); !c.Complete || !c.Once || len(c.Findings) != 1 || c.Findings[0].Detail != "$45.00 since 00:00 UTC" {
		t.Fatalf("cost = %+v", c)
	}
	if c := checkDailyCost(ctx, ts, 45.01, at); !c.Complete || len(c.Findings) != 0 {
		t.Fatalf("cost below the limit = %+v", c)
	}
}

func TestAlertNewErrors_Many(t *testing.T) {
	now := time.Now()
	failed := func(n int) traces.SpanRecord {
		word := string([]rune{'a' + rune(n/676), 'a' + rune(n/26%26), 'a' + rune(n%26)})
		return traces.SpanRecord{TraceID: "t", SpanID: fmt.Sprint(n), OpName: "chat", Status: "error", ErrorType: "timeout", ErrorMessage: "failed " + word, StartNs: now.Add(-2 * time.Minute).UnixNano(), DurationMs: 1}
	}
	const limit = 1000 // of the store
	var spans []traces.SpanRecord
	for n := range limit {
		spans = append(spans, failed(n))
	}
	h := payloadTraceHandler(t, spans)
	ts := h.traceStoreRef()
	ts.StartTotals()
	var c alerts.Check
	for deadline := time.Now().Add(20 * time.Second); !c.Complete && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		c = checkNewErrors(context.Background(), ts)
	}
	keys := make(map[string]bool)
	for _, f := range c.Findings {
		keys[f.Key] = true
	}
	if !c.Complete || len(keys) != limit {
		t.Fatalf("complete=%v, %d different errors", c.Complete, len(keys))
	}
	if _, err := ts.WriteSpans(context.Background(), []traces.SpanRecord{failed(limit)}); err != nil {
		t.Fatal(err)
	}
	if c := checkNewErrors(context.Background(), ts); c.Complete {
		t.Fatal("an error that the store cannot tell apart was left out, but the check is complete")
	}
}

func TestAlertsAPI(t *testing.T) {
	h, _ := newOutcomeTestHandler(t)
	if body := getJSON(t, h, "/api/alerts", http.StatusOK); body["configured"] != false || len(body["deliveries"].([]any)) != 0 {
		t.Fatalf("without a section = %v", body)
	}
	postAlerts(t, h, "/api/alerts/test", "{}", "application/json", http.StatusForbidden) // no allow_repo_admin

	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, string(b))
	}))
	defer srv.Close()
	t.Setenv("ALERT_TEST_URL", srv.URL+"/top-secret")
	h, _ = newOutcomeTestHandler(t, func(reg *config.RegistryConfig) {
		reg.AllowRepoAdmin = true
		reg.Alerts = &config.AlertsConfig{WebhookURLEnv: "ALERT_TEST_URL", AllowPrivateTargets: true, DailyCostUSD: 20}
	})
	postAlerts(t, h, "/api/alerts/test", "{}", "application/json", http.StatusConflict) // not started
	ctx, cancel := context.WithCancel(context.Background())
	wait := h.StartAlerts(ctx, t.Logf)
	defer func() { cancel(); wait() }()

	postAlerts(t, h, "/api/alerts/test", "{}", "text/plain", http.StatusUnsupportedMediaType)
	if d := postAlerts(t, h, "/api/alerts/test", "{}", "application/json", http.StatusOK)["delivery"].(map[string]any); d["state"] != "sent" || len(got) != 1 {
		t.Fatalf("test = %v, received %q", d, got)
	}
	postAlerts(t, h, "/api/alerts/test", "{}", "application/json", http.StatusTooManyRequests)
	for _, bad := range []string{"", "{}", `{"hours":-1}`, `{"hours":169}`, `{"hours":"1"}`, `{"hours":1.5}`} {
		postAlerts(t, h, "/api/alerts/mute", bad, "application/json", http.StatusBadRequest)
	}
	if until := postAlerts(t, h, "/api/alerts/mute", `{"hours":8}`, "application/json", http.StatusOK)["muted_until"].(float64); time.Until(time.Unix(int64(until), 0)) < 7*time.Hour {
		t.Fatalf("muted until %v", until)
	}
	body := getJSON(t, h, "/api/alerts", http.StatusOK)
	rules := body["rules"].([]any)
	if body["target"] != "127.0.0.1" || body["can_change"] != true || body["muted_until"] == nil || len(rules) != 4 || rules[2].(map[string]any)["limit"] != 20.0 || rules[3].(map[string]any)["on"] != false {
		t.Fatalf("status = %v", body)
	}
	if strings.Contains(fmt.Sprint(body), "top-secret") {
		t.Fatalf("the address is in the answer: %v", body)
	}
	if body := postAlerts(t, h, "/api/alerts/mute", `{"hours":0}`, "application/json", http.StatusOK); body["muted_until"] != 0.0 {
		t.Fatalf("unmuted = %v", body)
	}
	for path, want := range map[string]int{"/api/alerts/test": http.StatusMethodNotAllowed, "/api/alerts/other": http.StatusNotFound} {
		rec := httptest.NewRecorder()
		if h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil)); rec.Code != want {
			t.Fatalf("GET %s: %d, want %d", path, rec.Code, want)
		}
	}
	h.SetTraceScopeResolver(func(*http.Request) *traces.SecurityContext {
		return &traces.SecurityContext{AllowedRepos: []string{"example/one"}}
	})
	getJSON(t, h, "/api/alerts", http.StatusForbidden)
}

// On a busy server only the newest events are read.
func TestAlertQuietRun_NotAllRead(t *testing.T) {
	h, md := newOutcomeTestHandler(t)
	if _, err := md.ControlStore().RecordTurn(context.Background(), telemetry.TurnInput{AgentID: "agent-a", SessionID: outcomeSession(1), Repo: "example/one", Status: "working", Summary: "Example"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now() // not before the agent registered, or it was not there yet
	busy := func(age time.Duration) {
		spans := make([]traces.SpanRecord, maxRunSpans+1)
		for i := range spans {
			spans[i] = traces.SpanRecord{TraceID: "busy", SpanID: fmt.Sprint(age, i), OpName: "chat", Model: "m", Status: "ok", StartNs: now.Add(-age).UnixNano(), DurationMs: 1}
		}
		if _, err := md.TraceStore().WriteSpans(context.Background(), spans); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := md.TraceStore().WriteSpans(context.Background(), []traces.SpanRecord{{TraceID: "t", SpanID: "a", SessionID: outcomeSession(1), OpName: "chat", Model: "m", Status: "ok", StartNs: now.Add(-30 * time.Minute).UnixNano(), DurationMs: 1}}); err != nil {
		t.Fatal(err)
	}
	busy(20 * time.Minute)
	if c := h.checkQuietRuns(context.Background(), now); !c.Complete || len(c.Findings) != 0 || len(c.Holds) != 1 {
		t.Fatalf("an alert must not end when the last event was not read: %+v", c)
	}
	busy(time.Minute)
	if c := h.checkQuietRuns(context.Background(), now); c.Complete {
		t.Fatalf("less than 10 minutes were read: %+v", c)
	}
}

func TestAlertQuietRun(t *testing.T) {
	h, md := newOutcomeTestHandler(t)
	now := time.Now()
	if c := h.checkQuietRuns(context.Background(), now); !c.Complete || len(c.Findings) != 0 {
		t.Fatalf("without agents = %+v", c)
	}
	if _, err := md.ControlStore().RecordTurn(context.Background(), telemetry.TurnInput{AgentID: "agent-a", SessionID: outcomeSession(1), Repo: "example/one", Status: "working", Summary: "Example"}); err != nil {
		t.Fatal(err)
	}
	event := func(id string, age time.Duration) {
		if _, err := md.TraceStore().WriteSpans(context.Background(), []traces.SpanRecord{{TraceID: "t", SpanID: id, SessionID: outcomeSession(1), OpName: "chat", Model: "m", Status: "ok", StartNs: now.Add(-age).UnixNano(), DurationMs: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	event("a", 20*time.Minute)
	c := h.checkQuietRuns(context.Background(), now)
	if len(c.Findings) != 1 || c.Findings[0].Title != "Quiet agent: agent-a" || !strings.HasPrefix(c.Findings[0].Detail, "no model or tool event since ") {
		t.Fatalf("quiet = %+v", c)
	}
	if c := h.checkQuietRuns(context.Background(), now.Add(alertRunPeriod)); !c.Complete || len(c.Findings) != 0 || len(c.Holds) != 1 || c.Holds[0] != "session:"+outcomeSession(1) {
		t.Fatalf("an alert must not end when the last event is more than a day old: %+v", c)
	}
	event("b", time.Minute)
	if c := h.checkQuietRuns(context.Background(), now); !c.Complete || len(c.Findings) != 0 || len(c.Holds) != 0 {
		t.Fatalf("active again = %+v", c)
	}
}
