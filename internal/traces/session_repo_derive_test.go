package traces

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"treedb.dev/collections"
)

func TestWriteSpans_DerivesSessionRepoAndSupportsFiltersTotalsTimeseries(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-db")

	var mu sync.RWMutex
	sessionRepos := map[string][]SessionRepoCandidate{
		"sess-a": {{AgentID: "agent-a", Repo: "org/repo-a"}},
		"sess-b": {{AgentID: "agent-b", Repo: "org/repo-b"}},
	}
	var lookupCalls atomic.Int64
	lookup := func(sessionIDs []string) map[string][]SessionRepoCandidate {
		lookupCalls.Add(1)
		mu.RLock()
		defer mu.RUnlock()
		out := make(map[string][]SessionRepoCandidate, len(sessionIDs))
		for _, id := range sessionIDs {
			k := strings.ToLower(strings.TrimSpace(id))
			if cands := sessionRepos[k]; len(cands) > 0 {
				out[k] = append([]SessionRepoCandidate(nil), cands...)
			}
		}
		return out
	}

	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		LookupSessionRepos: lookup,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	ts.StartTotals()
	ts.StartSummaries()

	base := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	t1 := base.Add(5 * time.Minute).UnixNano()
	t2 := base.Add(10 * time.Minute).UnixNano()
	t3 := base.Add(15 * time.Minute).UnixNano()
	t4 := base.Add(20 * time.Minute).UnixNano()
	t5 := base.Add(25 * time.Minute).UnixNano()

	// 1. Span without a project gets the session's registered repo (RepoDerived=true).
	// 2. Span with an explicit project keeps its project (RepoDerived=false).
	// 4. Session without a registered agent leaves Repo="" (RepoDerived=false).
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID: "tr-derived-a1", SpanID: "s1", SessionID: "sess-a",
			OpName: "chat", Model: "claude-sonnet-4", Status: "ok",
			StartNs: t1, DurationMs: 100, InputTokens: 50, OutputTokens: 25,
		},
		{
			TraceID: "tr-explicit", SpanID: "s2", SessionID: "sess-a", Repo: "org/explicit",
			RepoDerived: true, // caller-supplied true must be cleared for explicit repo
			OpName:      "chat", Model: "claude-sonnet-4", Status: "ok",
			StartNs: t2, DurationMs: 200, InputTokens: 60, OutputTokens: 30,
		},
		{
			TraceID: "tr-derived-b1", SpanID: "s3", SessionID: "sess-b",
			OpName: "chat", Model: "claude-sonnet-4", Status: "error", ErrorType: "rate_limit",
			StartNs: t3, DurationMs: 150, InputTokens: 40, OutputTokens: 10,
		},
		{
			TraceID: "tr-unregistered", SpanID: "s4", SessionID: "sess-unknown",
			OpName: "chat", Model: "claude-sonnet-4", Status: "ok",
			StartNs: t4, DurationMs: 80, InputTokens: 20, OutputTokens: 10,
		},
	}); err != nil {
		t.Fatalf("WriteSpans initial: %v", err)
	}
	// Multi-session batch must resolve all distinct eligible sessions in ONE batched lookup call.
	if got := lookupCalls.Load(); got != 1 {
		t.Fatalf("initial batch lookup calls = %d, want 1", got)
	}

	// 3. After sess-a moves to org/repo-c, new spans get org/repo-c while old spans keep org/repo-a.
	mu.Lock()
	sessionRepos["sess-a"] = []SessionRepoCandidate{{AgentID: "agent-a", Repo: "org/repo-c"}}
	mu.Unlock()

	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID: "tr-derived-a2", SpanID: "s5", SessionID: "sess-a",
			OpName: "chat", Model: "claude-sonnet-4", Status: "ok",
			StartNs: t5, DurationMs: 120, InputTokens: 70, OutputTokens: 35,
		},
	}); err != nil {
		t.Fatalf("WriteSpans after move: %v", err)
	}

	// Verify GetSpan for each stored span.
	checkSpan := func(traceID, spanID, wantRepo string, wantDerived bool) {
		t.Helper()
		sp, ok, err := ts.GetSpan(ctx, traceID, spanID)
		if err != nil || !ok {
			t.Fatalf("GetSpan(%s, %s): ok=%v err=%v", traceID, spanID, ok, err)
		}
		if sp.Repo != wantRepo || sp.RepoDerived != wantDerived {
			t.Fatalf("GetSpan(%s, %s): got (Repo=%q, RepoDerived=%v), want (%q, %v)",
				traceID, spanID, sp.Repo, sp.RepoDerived, wantRepo, wantDerived)
		}
	}
	checkSpan("tr-derived-a1", "s1", "org/repo-a", true)
	checkSpan("tr-explicit", "s2", "org/explicit", false)
	checkSpan("tr-derived-b1", "s3", "org/repo-b", true)
	checkSpan("tr-unregistered", "s4", "", false)
	checkSpan("tr-derived-a2", "s5", "org/repo-c", true)

	sinceNs := base.UnixNano()
	untilNs := base.Add(time.Hour).UnixNano()

	// Verify ListTraces, ComputeRollups, and ComputeTimeseries with repo filter.
	for _, tc := range []struct {
		repo      string
		wantTrace string
	}{
		{"org/repo-a", "tr-derived-a1"},
		{"org/repo-b", "tr-derived-b1"},
		{"org/repo-c", "tr-derived-a2"},
		{"org/explicit", "tr-explicit"},
	} {
		list, err := ts.ListTraces(ctx, ListTracesQuery{
			Repo:    tc.repo,
			SinceNs: sinceNs,
			UntilNs: untilNs,
			Limit:   20,
		})
		if err != nil {
			t.Fatalf("ListTraces(%s): %v", tc.repo, err)
		}
		if len(list.Traces) != 1 || list.Traces[0].TraceID != tc.wantTrace || list.Traces[0].Repo != tc.repo {
			t.Fatalf("ListTraces(%s): got %+v, want trace %s", tc.repo, list.Traces, tc.wantTrace)
		}

		roll, err := ts.ComputeRollups(ctx, RollupQuery{
			Repo:    tc.repo,
			SinceNs: sinceNs,
			UntilNs: untilNs,
		})
		if err != nil {
			t.Fatalf("ComputeRollups(%s): %v", tc.repo, err)
		}
		if roll.TotalTraces != 1 || roll.TotalSpans != 1 {
			t.Fatalf("ComputeRollups(%s): got traces=%d spans=%d, want 1/1", tc.repo, roll.TotalTraces, roll.TotalSpans)
		}

		series, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{
			RollupQuery: RollupQuery{
				Repo:    tc.repo,
				SinceNs: sinceNs,
				UntilNs: untilNs,
			},
			Step: "hour",
		})
		if err != nil {
			t.Fatalf("ComputeTimeseries(%s): %v", tc.repo, err)
		}
		var totalSeriesSpans int64
		for _, s := range series.Series {
			for _, pt := range s.Points {
				totalSeriesSpans += pt.Spans
			}
		}
		if totalSeriesSpans != 1 {
			t.Fatalf("ComputeTimeseries(%s): got total spans=%d, want 1", tc.repo, totalSeriesSpans)
		}
	}

	// 5. Caller restricted to AllowedRepos=["org/repo-a"] sees only org/repo-a,
	// never spans from org/repo-b, org/repo-c, org/explicit, or empty repo.
	scopeA := &SecurityContext{AllowedRepos: []string{"org/repo-a"}}
	listA, err := ts.ListTraces(ctx, ListTracesQuery{
		SinceNs: sinceNs,
		UntilNs: untilNs,
		Limit:   20,
		Scope:   scopeA,
	})
	if err != nil {
		t.Fatalf("ListTraces(scopeA): %v", err)
	}
	if len(listA.Traces) != 1 || listA.Traces[0].TraceID != "tr-derived-a1" {
		t.Fatalf("ListTraces(scopeA): got %+v, want only tr-derived-a1", listA.Traces)
	}
	rollA, err := ts.ComputeRollups(ctx, RollupQuery{
		SinceNs: sinceNs,
		UntilNs: untilNs,
		Scope:   scopeA,
	})
	if err != nil {
		t.Fatalf("ComputeRollups(scopeA): %v", err)
	}
	if rollA.TotalTraces != 1 || rollA.TotalSpans != 1 || rollA.ErrorSpans != 0 {
		t.Fatalf("ComputeRollups(scopeA): got %+v, want 1 trace / 1 span / 0 errors", rollA)
	}
	seriesA, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{
		RollupQuery: RollupQuery{
			SinceNs: sinceNs,
			UntilNs: untilNs,
			Scope:   scopeA,
		},
		Step: "hour",
	})
	if err != nil {
		t.Fatalf("ComputeTimeseries(scopeA): %v", err)
	}
	var scopeASpans int64
	for _, s := range seriesA.Series {
		for _, pt := range s.Points {
			scopeASpans += pt.Spans
		}
	}
	if scopeASpans != 1 {
		t.Fatalf("ComputeTimeseries(scopeA): got %d spans, want 1", scopeASpans)
	}
	// Direct GetTraceTree on another repo's derived span must be hidden.
	for _, hiddenID := range []string{"tr-derived-b1", "tr-derived-a2", "tr-explicit", "tr-unregistered"} {
		if got, ok, err := ts.GetTraceTree(ctx, hiddenID, scopeA); err == nil && ok && got != nil && got.SpanCount > 0 {
			t.Fatalf("GetTraceTree(%s, scopeA): unexpectedly visible: %+v", hiddenID, got)
		}
	}
}

func TestWriteSpans_NoDerivationForTenantACLOREngineRLS(t *testing.T) {
	ctx := context.Background()

	// 1. Non-RLS store: spans carrying TenantID or ACLGroups must NOT derive repo
	// from un-tenanted coordination records.
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-scoped"), TraceStoreOptions{
		LookupSessionRepos: func(sessionIDs []string) map[string][]SessionRepoCandidate {
			t.Errorf("LookupSessionRepos should not be called for tenant/ACL-scoped spans: %v", sessionIDs)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "tr-tenant", SpanID: "s1", SessionID: "sess-1", TenantID: "tenant-a", OpName: "chat", StartNs: now},
		{TraceID: "tr-acl", SpanID: "s2", SessionID: "sess-1", ACLGroups: []string{"team-sec"}, OpName: "chat", StartNs: now},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	for _, tc := range []struct{ tid, sid string }{{"tr-tenant", "s1"}, {"tr-acl", "s2"}} {
		sp, ok, err := ts.GetSpan(ctx, tc.tid, tc.sid)
		if err != nil || !ok {
			t.Fatalf("GetSpan(%s, %s): ok=%v err=%v", tc.tid, tc.sid, ok, err)
		}
		if sp.Repo != "" || sp.RepoDerived {
			t.Fatalf("GetSpan(%s, %s): expected no derivation, got Repo=%q RepoDerived=%v",
				tc.tid, tc.sid, sp.Repo, sp.RepoDerived)
		}
	}

	// 2. Engine-RLS store: never derive from un-tenanted coordination, and
	// tenant-a principal never sees tenant-b spans.
	rlsStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-rls"), TraceStoreOptions{
		EnableEngineRLS: true,
		LookupSessionRepos: func(sessionIDs []string) map[string][]SessionRepoCandidate {
			t.Errorf("LookupSessionRepos should not be called on engine-RLS store: %v", sessionIDs)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenTraceStore(RLS): %v", err)
	}
	defer rlsStore.Close()

	ctxA := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-a"})
	ctxB := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-b"})
	if _, err := rlsStore.WriteSpans(ctxA, []SpanRecord{
		{TraceID: "tr-rls-a", SpanID: "s1", SessionID: "sess-rls", TenantID: "tenant-a", OpName: "chat", StartNs: now},
	}); err != nil {
		t.Fatalf("WriteSpans(tenant-a): %v", err)
	}
	if _, err := rlsStore.WriteSpans(ctxB, []SpanRecord{
		{TraceID: "tr-rls-b", SpanID: "s2", SessionID: "sess-rls", TenantID: "tenant-b", OpName: "chat", StartNs: now},
	}); err != nil {
		t.Fatalf("WriteSpans(tenant-b): %v", err)
	}

	spA, ok, err := rlsStore.GetSpan(ctxA, "tr-rls-a", "s1")
	if err != nil || !ok {
		t.Fatalf("GetSpan(tenant-a): ok=%v err=%v", ok, err)
	}
	if spA.Repo != "" || spA.RepoDerived {
		t.Fatalf("RLS span derived repo unexpectedly: Repo=%q RepoDerived=%v", spA.Repo, spA.RepoDerived)
	}
	listA, err := rlsStore.ListTraces(ctxA, ListTracesQuery{Limit: 10})
	if err != nil {
		t.Fatalf("ListTraces(tenant-a): %v", err)
	}
	if len(listA.Traces) != 1 || listA.Traces[0].TraceID != "tr-rls-a" {
		t.Fatalf("ListTraces(tenant-a): got %+v, want only tr-rls-a", listA.Traces)
	}
}

func TestOTLPHandler_DerivesSessionRepoOnIngest(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-otlp"), TraceStoreOptions{
		LookupSessionRepos: func(sessionIDs []string) map[string][]SessionRepoCandidate {
			out := make(map[string][]SessionRepoCandidate, len(sessionIDs))
			for _, id := range sessionIDs {
				if strings.EqualFold(strings.TrimSpace(id), "sess-otlp-1") {
					out["sess-otlp-1"] = []SessionRepoCandidate{{AgentID: "otlp-worker", Repo: "org/from-session"}}
				}
			}
			return out
		},
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	h := NewOTLPHandler(ts, OTLPOptions{
		BatchSize:     8,
		FlushInterval: 10 * time.Millisecond,
	})
	payload := `{
		"resourceSpans": [{
			"resource": {
				"attributes": [
					{"key": "session.id", "value": {"stringValue": "sess-otlp-1"}}
				]
			},
			"scopeSpans": [{
				"spans": [{
					"traceId": "0102030405060708090a0b0c0d0e0f10",
					"spanId": "0102030405060708",
					"name": "chat",
					"startTimeUnixNano": "1730000000000000000",
					"endTimeUnixNano": "1730000000500000000"
				}]
			}]
		}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/traces status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := h.Shutdown(ctx); err != nil {
		t.Fatalf("OTLPHandler.Shutdown: %v", err)
	}

	sp, ok, err := ts.GetSpan(ctx, "0102030405060708090a0b0c0d0e0f10", "0102030405060708")
	if err != nil || !ok {
		t.Fatalf("GetSpan: ok=%v err=%v", ok, err)
	}
	if sp.Repo != "org/from-session" || !sp.RepoDerived {
		t.Fatalf("got Repo=%q RepoDerived=%v, want org/from-session / true", sp.Repo, sp.RepoDerived)
	}
}
