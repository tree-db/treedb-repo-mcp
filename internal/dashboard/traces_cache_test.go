package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestTracesListCache_SingleflightTTLAndErrors(t *testing.T) {
	var cache tracesListCache
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	cache.nowFn = func() time.Time { return now }

	key := tracesCacheKey{limit: 5, window: "24h"}
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	// 1. 12 concurrent misses coalesce into exactly 1 loader call.
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload, _, err := cache.getOrLoad(context.Background(), key, func(context.Context) ([]byte, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return []byte(`{"ok":true}`), nil
			})
			if err != nil {
				errs <- err
				return
			}
			if string(payload) != `{"ok":true}` {
				errs <- fmt.Errorf("unexpected payload %q", payload)
			}
		}()
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("singleflight loader calls=%d want 1", got)
	}

	// 2. Subsequent hit within TTL does not reload.
	now = now.Add(tracesCacheTTL - time.Millisecond)
	if p, hit, err := cache.getOrLoad(context.Background(), key, func(context.Context) ([]byte, error) {
		calls.Add(1)
		return []byte(`{"ok":"stale"}`), nil
	}); err != nil || !hit || string(p) != `{"ok":true}` {
		t.Fatalf("expected cache hit: hit=%v err=%v payload=%q", hit, err, p)
	}

	// 3. After TTL expires, next call reloads.
	now = now.Add(2 * time.Millisecond)
	if p, hit, err := cache.getOrLoad(context.Background(), key, func(context.Context) ([]byte, error) {
		calls.Add(1)
		return []byte(`{"ok":2}`), nil
	}); err != nil || hit || string(p) != `{"ok":2}` {
		t.Fatalf("expected cache reload: hit=%v err=%v payload=%q", hit, err, p)
	}

	// 4. Errors are never cached.
	errKey := tracesCacheKey{limit: 10, window: "1h"}
	if _, _, err := cache.getOrLoad(context.Background(), errKey, func(context.Context) ([]byte, error) {
		return nil, errors.New("boom")
	}); err == nil {
		t.Fatal("expected error from loader")
	}
	if p, hit, err := cache.getOrLoad(context.Background(), errKey, func(context.Context) ([]byte, error) {
		return []byte(`{"recovered":true}`), nil
	}); err != nil || hit || string(p) != `{"recovered":true}` {
		t.Fatalf("error should not be cached: hit=%v err=%v payload=%q", hit, err, p)
	}

	// 5. Bounded cache eviction keeps len <= maxTracesCacheEntries.
	for i := 0; i < maxTracesCacheEntries+20; i++ {
		k := tracesCacheKey{limit: i + 1}
		if _, _, err := cache.getOrLoad(context.Background(), k, func(context.Context) ([]byte, error) {
			return []byte(`{"x":1}`), nil
		}); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	cache.mu.Lock()
	n := len(cache.entries)
	cache.mu.Unlock()
	if n > maxTracesCacheEntries {
		t.Fatalf("cache grew to %d entries, max=%d", n, maxTracesCacheEntries)
	}

	// 6. Canceling a lone caller cancels loadCtx immediately.
	cancelCtx, cancel := context.WithCancel(context.Background())
	loadStarted := make(chan struct{})
	loadCanceled := make(chan struct{})
	go func() {
		_, _, _ = cache.getOrLoad(cancelCtx, tracesCacheKey{limit: 999}, func(lctx context.Context) ([]byte, error) {
			close(loadStarted)
			<-lctx.Done()
			close(loadCanceled)
			return nil, lctx.Err()
		})
	}()
	<-loadStarted
	cancel()
	select {
	case <-loadCanceled:
	case <-time.After(time.Second):
		t.Fatal("expected lone caller cancellation to cancel loadCtx")
	}

	// 7. An abandoned canceled flight finishing after a replacement must not overwrite the replacement.
	raceKey := tracesCacheKey{limit: 777}
	oldStarted := make(chan struct{})
	releaseOld := make(chan struct{})
	oldDone := make(chan struct{})
	cctx, ccancel := context.WithCancel(context.Background())
	go func() {
		defer close(oldDone)
		_, _, _ = cache.getOrLoad(cctx, raceKey, func(context.Context) ([]byte, error) {
			close(oldStarted)
			<-releaseOld
			return []byte(`{"from":"abandoned"}`), nil
		})
	}()
	<-oldStarted
	ccancel()
	time.Sleep(10 * time.Millisecond)
	pNew, _, err := cache.getOrLoad(context.Background(), raceKey, func(context.Context) ([]byte, error) {
		return []byte(`{"from":"replacement"}`), nil
	})
	if err != nil || string(pNew) != `{"from":"replacement"}` {
		t.Fatalf("replacement failed: %q err=%v", pNew, err)
	}
	close(releaseOld)
	<-oldDone
	pCheck, hit, err := cache.getOrLoad(context.Background(), raceKey, func(context.Context) ([]byte, error) {
		return []byte(`{"from":"unexpected"}`), nil
	})
	if err != nil || !hit || string(pCheck) != `{"from":"replacement"}` {
		t.Fatalf("abandoned flight overwrote replacement: hit=%v payload=%q err=%v", hit, pCheck, err)
	}
}

func TestTracesListCache_RLSScopeIsolation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	now := time.Now().UTC().UnixNano()
	if _, err := ts.WriteSpans(context.Background(), []traces.SpanRecord{
		{TraceID: "alpha", SpanID: "s1", TenantID: "tenant-a", Repo: "org/a", ACLGroups: []string{"g-a"}, OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now},
		{TraceID: "beta", SpanID: "s1", TenantID: "tenant-b", Repo: "org/b", ACLGroups: []string{"g-b"}, OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: now},
	}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	h := NewStandalone(nil, nil)
	h.SetTraceStore(ts)
	h.traceScopeFn = func(r *http.Request) *traces.SecurityContext {
		tid := r.Header.Get("X-Tenant")
		if tid == "" {
			return nil
		}
		return &traces.SecurityContext{TenantID: tid}
	}

	getTraces := func(tenant string) []string {
		req := httptest.NewRequest(http.MethodGet, "/api/traces?window=24h&limit=10", nil)
		if tenant != "" {
			req.Header.Set("X-Tenant", tenant)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Traces []traces.TraceSummary `json:"traces"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		ids := make([]string, 0, len(out.Traces))
		for _, tr := range out.Traces {
			ids = append(ids, tr.TraceID)
		}
		return ids
	}

	if got := getTraces("tenant-a"); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("tenant-a got %v want [alpha]", got)
	}
	if got := getTraces("tenant-b"); len(got) != 1 || got[0] != "beta" {
		t.Fatalf("tenant-b got %v want [beta]", got)
	}
	if got := getTraces(""); len(got) != 2 {
		t.Fatalf("unscoped got %v want 2 traces", got)
	}

	// Raw authorization presence differences used by titleTraces must produce distinct cache keys.
	kEmpty := makeTracesCacheKey(context.Background(), ts, traces.ListTracesQuery{Limit: 10, Scope: &traces.SecurityContext{}}, "24h")
	kBlankTenant := makeTracesCacheKey(context.Background(), ts, traces.ListTracesQuery{Limit: 10, Scope: &traces.SecurityContext{TenantID: " "}}, "24h")
	kBlankRepo := makeTracesCacheKey(context.Background(), ts, traces.ListTracesQuery{Limit: 10, Scope: &traces.SecurityContext{AllowedRepos: []string{" "}}}, "24h")
	kBlankACL := makeTracesCacheKey(context.Background(), ts, traces.ListTracesQuery{Limit: 10, Scope: &traces.SecurityContext{ACLGroups: []string{" "}}}, "24h")
	if kEmpty == kBlankTenant || kEmpty == kBlankRepo || kEmpty == kBlankACL {
		t.Fatalf("expected distinct cache keys for raw titleTraces auth flags: empty=%+v tenant=%+v repo=%+v acl=%+v",
			kEmpty, kBlankTenant, kBlankRepo, kBlankACL)
	}

	// Engine RLS Principal in request context must partition cache keys, including ACLGroups.
	kNoPrin := makeTracesCacheKey(context.Background(), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	kPrinA := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-a"}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	kPrinB := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-b"}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	kBypass := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{AllowBypass: true}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	if kNoPrin == kPrinA || kPrinA == kPrinB || kPrinA == kBypass || kNoPrin == kBypass {
		t.Fatalf("expected distinct cache keys for engine RLS principals: none=%+v a=%+v b=%+v bypass=%+v",
			kNoPrin, kPrinA, kPrinB, kBypass)
	}

	kPrinABlankACL := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-a", ACLGroups: []string{" "}}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	kPrinAEng := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-a", ACLGroups: []string{"eng"}}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	kPrinASec := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-a", ACLGroups: []string{"sec"}}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	kPrinAEngSec1 := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-a", ACLGroups: []string{"ENG", " sec "}}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	kPrinAEngSec2 := makeTracesCacheKey(collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-a", ACLGroups: []string{"sec", "eng"}}), ts, traces.ListTracesQuery{Limit: 10}, "24h")
	if kPrinA == kPrinABlankACL || kPrinA == kPrinAEng || kPrinABlankACL == kPrinAEng || kPrinAEng == kPrinASec || kPrinAEng == kPrinAEngSec1 {
		t.Fatalf("expected distinct cache keys for distinct Principal.ACLGroups: nil=%+v blank=%+v eng=%+v sec=%+v engsec=%+v",
			kPrinA, kPrinABlankACL, kPrinAEng, kPrinASec, kPrinAEngSec1)
	}
	if kPrinAEngSec1 != kPrinAEngSec2 {
		t.Fatalf("expected equivalent normalized Principal.ACLGroups to share cache key: %+v != %+v", kPrinAEngSec1, kPrinAEngSec2)
	}

	// End-to-end HTTP cache isolation under EnableEngineRLS with distinct Principal.ACLGroups on the same TenantID.
	rlsTS, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-rls-acl"), traces.TraceStoreOptions{EnableEngineRLS: true})
	if err != nil {
		t.Fatalf("OpenTraceStore rls: %v", err)
	}
	defer rlsTS.Close()
	if _, err := rlsTS.WriteSpans(context.Background(), []traces.SpanRecord{
		{TraceID: "t-eng", SpanID: "s1", TenantID: "tenant-a", ACLGroups: []string{"eng"}, OpName: "chat", Model: "m", StartNs: now},
		{TraceID: "t-sec", SpanID: "s2", TenantID: "tenant-a", ACLGroups: []string{"sec"}, OpName: "chat", Model: "m", StartNs: now},
	}); err != nil {
		t.Fatalf("WriteSpans rls: %v", err)
	}
	hRLS := NewStandalone(nil, nil)
	hRLS.SetTraceStore(rlsTS)
	getWithPrincipal := func(p collections.Principal) []string {
		req := httptest.NewRequest(http.MethodGet, "/api/traces?window=24h&limit=10", nil)
		req = req.WithContext(collections.WithPrincipal(req.Context(), p))
		rec := httptest.NewRecorder()
		hRLS.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			Traces []traces.TraceSummary `json:"traces"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		ids := make([]string, 0, len(out.Traces))
		for _, tr := range out.Traces {
			ids = append(ids, tr.TraceID)
		}
		return ids
	}
	if got := getWithPrincipal(collections.Principal{TenantID: "tenant-a", ACLGroups: []string{"eng"}}); len(got) != 1 || got[0] != "t-eng" {
		t.Fatalf("eng principal got %v want [t-eng]", got)
	}
	if got := getWithPrincipal(collections.Principal{TenantID: "tenant-a", ACLGroups: []string{"sec"}}); len(got) != 1 || got[0] != "t-sec" {
		t.Fatalf("sec principal got %v want [t-sec]", got)
	}
	if got := getWithPrincipal(collections.Principal{TenantID: "tenant-a", ACLGroups: []string{" "}}); len(got) != 0 {
		t.Fatalf("blank-only ACL principal got %v want []", got)
	}
	if got := getWithPrincipal(collections.Principal{TenantID: "tenant-a", Roles: []string{"admin"}}); len(got) != 2 {
		t.Fatalf("unrestricted admin principal got %v want 2 traces", got)
	}
}

func TestTracesHTTPErrorLogging_DirectAndBatch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traces-closed")
	ts, err := traces.OpenTraceStore(dir, traces.TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	// Close the store so trace endpoints deterministically return HTTP 500.
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var logMu sync.Mutex
	var logs []string
	h := NewStandalone(nil, nil)
	h.SetTraceStore(ts)
	h.slowLogf = func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}

	// Direct requests (including q=secret to confirm redaction).
	for _, path := range []string{
		"/api/traces?limit=5&q=super-secret-prompt",
		"/api/traces/rollups?window=24h",
		"/api/traces/timeseries?window=24h&step=hour",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("GET %s status=%d want 500", path, rec.Code)
		}
	}

	// Batch sub-requests.
	batchBody := `{"requests":[{"id":"t","path":"/api/traces?limit=5"},{"id":"r","path":"/api/traces/rollups?window=24h"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/batch", bytes.NewBufferString(batchBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/batch status=%d body=%s", rec.Code, rec.Body.String())
	}

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()

	if strings.Contains(joined, "super-secret-prompt") {
		t.Fatalf("raw search query leaked into HTTP error log:\n%s", joined)
	}
	for _, want := range []string{
		"[http-error] method=GET path=/api/traces status=500 batch=false",
		"q=%5Bredacted%5D",
		"[http-error] method=GET path=/api/traces/rollups status=500 batch=false",
		"[http-error] method=GET path=/api/traces/timeseries status=500 batch=false",
		"[http-error] method=GET path=/api/traces status=500 batch=true",
		"[http-error] method=GET path=/api/traces/rollups status=500 batch=true",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected log substring %q in:\n%s", want, joined)
		}
	}
}
