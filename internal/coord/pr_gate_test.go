package coord

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	treedb "treedb.dev"
	"treedb.dev/collections"
)

type fakeQuotaObserver struct {
	mu            sync.Mutex
	observedCalls int
	lastStatus    int
	lastHdr       http.Header
	backoffUntil  time.Time
	reservePaused bool
	nowFn         func() time.Time
}

func (f *fakeQuotaObserver) now() time.Time {
	if f.nowFn != nil {
		return f.nowFn()
	}
	return time.Now()
}

func (f *fakeQuotaObserver) Observe(status int, hdr http.Header, _ string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observedCalls++
	f.lastStatus = status
	if hdr != nil {
		f.lastHdr = hdr.Clone()
	}
	if status == http.StatusTooManyRequests || status == http.StatusForbidden {
		f.backoffUntil = f.now().Add(2 * time.Minute)
	}
}

func (f *fakeQuotaObserver) BackoffUntil() (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.backoffUntil.IsZero() && f.now().Before(f.backoffUntil) {
		return f.backoffUntil, true
	}
	return time.Time{}, false
}

func (f *fakeQuotaObserver) AllowBackgroundPoll() (bool, string) {
	if _, limited := f.BackoffUntil(); limited {
		return false, "rate_limited"
	}
	f.mu.Lock()
	paused := f.reservePaused
	f.mu.Unlock()
	if paused {
		return false, "reserve_paused"
	}
	return true, ""
}

func (f *fakeQuotaObserver) EffectivePollInterval(base time.Duration) time.Duration {
	return base
}

func drainSub(ch <-chan MessageRecord) []MessageRecord {
	var out []MessageRecord
	for {
		select {
		case rec := <-ch:
			out = append(out, rec)
		default:
			return out
		}
	}
}

func TestPRGateWatcher_BatchesAcrossReposAndDedupesSubscribers(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var gqlHits atomic.Int32
	var restHits atomic.Int32
	var lastQuery atomic.Value

	const sha1 = "1111111111111111111111111111111111111111"
	const sha2 = "2222222222222222222222222222222222222222"
	const sha3 = "3333333333333333333333333333333333333333"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			restHits.Add(1)
			http.Error(w, "unexpected REST call", http.StatusNotFound)
			return
		}
		gqlHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		lastQuery.Store(req.Query)

		q := req.Query
		r0IsRepoMCP := strings.Contains(q, `r0: repository(owner: "tree-db", name: "treedb-repo-mcp")`)
		repoMCP := map[string]any{
			"p0": map[string]any{
				"number":           101,
				"state":            "OPEN",
				"url":              "https://github.com/tree-db/treedb-repo-mcp/pull/101",
				"headRefOid":       sha1,
				"mergeable":        "MERGEABLE",
				"mergeStateStatus": "CLEAN",
				"updatedAt":        "2026-12-20T07:00:00Z",
				"commits": map[string]any{
					"nodes": []any{
						map[string]any{
							"commit": map[string]any{
								"oid": sha1,
								"statusCheckRollup": map[string]any{
									"state": "PENDING",
									"contexts": map[string]any{
										"nodes": []any{
											map[string]any{"__typename": "CheckRun", "name": "test-race", "status": "IN_PROGRESS", "conclusion": nil},
											map[string]any{"__typename": "CheckRun", "name": "lint", "status": "COMPLETED", "conclusion": "FAILURE"},
											map[string]any{"__typename": "StatusContext", "context": "ci/build", "state": "PENDING"},
										},
									},
								},
							},
						},
					},
				},
				"reviewThreads": map[string]any{
					"totalCount": 3,
					"nodes": []any{
						map[string]any{"isResolved": false},
						map[string]any{"isResolved": true},
						map[string]any{"isResolved": false},
					},
				},
				"comments": map[string]any{
					"nodes": []any{
						map[string]any{
							"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
							"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + sha1 + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
							"createdAt": "2026-12-20T07:00:00Z",
							"updatedAt": "2026-12-20T07:00:00Z",
						},
					},
				},
			},
			"p1": map[string]any{
				"number":           102,
				"state":            "OPEN",
				"headRefOid":       sha2,
				"mergeable":        "MERGEABLE",
				"mergeStateStatus": "BLOCKED",
				"commits":          map[string]any{"nodes": []any{}},
				"reviewThreads":    map[string]any{"totalCount": 0, "nodes": []any{}},
				"comments":         map[string]any{"nodes": []any{}},
			},
		}
		repoTreeDB := map[string]any{
			"p0": map[string]any{
				"number":           202,
				"state":            "OPEN",
				"headRefOid":       sha3,
				"mergeable":        "MERGEABLE",
				"mergeStateStatus": "CLEAN",
				"commits":          map[string]any{"nodes": []any{}},
				"reviewThreads":    map[string]any{"totalCount": 0, "nodes": []any{}},
				"comments":         map[string]any{"nodes": []any{}},
			},
		}
		r0, r1 := repoTreeDB, repoMCP
		if r0IsRepoMCP {
			r0, r1 = repoMCP, repoTreeDB
		}

		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{
					"limit":     5000,
					"remaining": 4990,
					"resetAt":   time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339),
				},
				"r0": r0,
				"r1": r1,
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})

	ctx := context.Background()
	// 3 distinct subscribers (plus 1 duplicate) watching 3 PRs across 2 repos.
	for _, sub := range []PRGateWatchInput{
		{Repo: "tree-db/treedb-repo-mcp", PR: 101, AgentID: "agent-a", SessionID: "session-alpha-0001"},
		{Repo: "tree-db/treedb-repo-mcp", PR: 101, AgentID: "agent-a", SessionID: "session-alpha-0001"}, // dup
		{Repo: "tree-db/treedb-repo-mcp", PR: 101, AgentID: "agent-a", SessionID: "session-alpha-0002"},
		{Repo: "tree-db/treedb-repo-mcp", PR: 101, AgentID: "agent-b", SessionID: "session-beta-0003"},
		{Repo: "tree-db/treedb-repo-mcp", PR: 102, AgentID: "agent-b", SessionID: "session-beta-0003"},
		{Repo: "tree-db/treedb", PR: 202, AgentID: "agent-c", SessionID: "session-gamma-0004"},
	} {
		if _, err := w.Watch(ctx, sub); err != nil {
			t.Fatalf("Watch(%+v): %v", sub, err)
		}
	}

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got := gqlHits.Load(); got != 1 {
		t.Fatalf("expected 1 batched GraphQL query across 2 repos and 3 PRs, got %d", got)
	}
	if got := restHits.Load(); got != 0 {
		t.Fatalf("expected 0 REST requests, got %d", got)
	}
	q, _ := lastQuery.Load().(string)
	if !strings.Contains(q, "r0:") || !strings.Contains(q, "r1:") || !strings.Contains(q, "101") || !strings.Contains(q, "102") || !strings.Contains(q, "202") {
		t.Fatalf("expected batched aliases for both repos and all 3 PRs, got query:\n%s", q)
	}

	st, err := w.Status("tree-db/treedb-repo-mcp", 101)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got := gqlHits.Load(); got != 1 {
		t.Fatalf("Status must not trigger network calls; got %d hits", got)
	}
	if st.Watch == nil || st.Watch.SubscriberCount != 3 || !st.Watch.HasState || st.Watch.LastState == nil {
		t.Fatalf("unexpected watch status: %+v", st.Watch)
	}
	ls := st.Watch.LastState
	if ls.HeadSHA != sha1 || ls.RollupState != "PENDING" || ls.UnresolvedThreads != 2 || ls.CodexReviewState != "clean" {
		t.Fatalf("unexpected normalized state: %+v", ls)
	}
	if len(ls.FailedChecks) != 1 || ls.FailedChecks[0] != "lint" {
		t.Fatalf("expected FailedChecks=[lint], got %+v", ls.FailedChecks)
	}
	if len(ls.PendingChecks) != 2 || ls.PendingChecks[0] != "ci/build" || ls.PendingChecks[1] != "test-race" {
		t.Fatalf("expected PendingChecks=[ci/build test-race], got %+v", ls.PendingChecks)
	}
	if st.GraphQLRemaining != 4990 || st.GraphQLLimit != 5000 {
		t.Fatalf("expected GraphQL rateLimit telemetry, got %+v", st)
	}
}

func TestPRGateWatcher_TransitionsEmitOnceAndTargetExactSession(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const headA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const headB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	var mu sync.Mutex
	curHead := headA
	curRollup := "PENDING"
	curFailed := []any{}
	curUnresolved := 0
	curCodex := "running"
	curUpdatedAt := "2026-12-20T07:00:00Z"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		head := curHead
		rollup := curRollup
		failed := append([]any(nil), curFailed...)
		unres := curUnresolved
		codex := curCodex
		upd := curUpdatedAt
		mu.Unlock()

		threads := make([]any, 0, unres)
		for i := 0; i < unres; i++ {
			threads = append(threads, map[string]any{"isResolved": false})
		}
		var codexBody string
		switch codex {
		case "running":
			codexBody = `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"running"}} -->`
		case "findings":
			codexBody = `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`
		case "clean":
			codexBody = `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":           42,
						"state":            "OPEN",
						"headRefOid":       head,
						"mergeable":        "MERGEABLE",
						"mergeStateStatus": "CLEAN",
						"updatedAt":        upd,
						"commits": map[string]any{
							"nodes": []any{
								map[string]any{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state":    rollup,
											"contexts": map[string]any{"nodes": failed},
										},
									},
								},
							},
						},
						"reviewThreads": map[string]any{"totalCount": unres, "nodes": threads},
						"comments": map[string]any{
							"nodes": []any{
								map[string]any{
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"body":      codexBody,
									"createdAt": upd,
									"updatedAt": upd,
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	// Subscribe two sessions for agent "alpha" and one for "beta".
	subA1, unsubA1, err := svc.SubscribeMessages("alpha", "watch", "session-alpha-1111", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages A1: %v", err)
	}
	defer unsubA1()
	subA2, unsubA2, err := svc.SubscribeMessages("alpha", "watch", "session-alpha-2222", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages A2: %v", err)
	}
	defer unsubA2()
	subB, unsubB, err := svc.SubscribeMessages("beta", "watch", "session-beta-3333", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages B: %v", err)
	}
	defer unsubB()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 42, AgentID: "alpha", SessionID: "session-alpha-1111"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 42, AgentID: "beta", SessionID: "session-beta-3333"})

	// Poll 1: baseline -> 0 messages.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	if len(drainSub(subA1.Ch)) != 0 || len(drainSub(subA2.Ch)) != 0 || len(drainSub(subB.Ch)) != 0 {
		t.Fatal("baseline poll should not emit messages")
	}

	// Poll 2: steady state (only updatedAt bumped) -> 0 messages.
	mu.Lock()
	curUpdatedAt = "2026-12-20T07:01:00Z"
	mu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if len(drainSub(subA1.Ch)) != 0 || len(drainSub(subA2.Ch)) != 0 || len(drainSub(subB.Ch)) != 0 {
		t.Fatal("steady-state poll should not emit duplicate messages")
	}

	// Poll 3: CI failure + unresolved thread + Codex findings -> 1 message to A1 and B, 0 to sibling A2.
	mu.Lock()
	curRollup = "FAILURE"
	curFailed = []any{map[string]any{"__typename": "CheckRun", "name": "ci-race", "status": "COMPLETED", "conclusion": "FAILURE"}}
	curUnresolved = 2
	curCodex = "findings"
	mu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 3: %v", err)
	}
	msgsA1 := drainSub(subA1.Ch)
	msgsA2 := drainSub(subA2.Ch)
	msgsB := drainSub(subB.Ch)
	if len(msgsA1) != 1 || len(msgsB) != 1 {
		t.Fatalf("expected 1 message each for A1 and B, got A1=%d B=%d", len(msgsA1), len(msgsB))
	}
	if len(msgsA2) != 0 {
		t.Fatalf("expected 0 messages for unsubscribed sibling session A2, got %d", len(msgsA2))
	}
	var payload struct {
		Event     string   `json:"event"`
		SessionID string   `json:"session_id"`
		Reasons   []string `json:"reasons"`
	}
	if err := json.Unmarshal([]byte(msgsA1[0].Body), &payload); err != nil {
		t.Fatalf("unmarshal A1 body: %v (%s)", err, msgsA1[0].Body)
	}
	if payload.Event != "pr_gate_update" || payload.SessionID != "session-alpha-1111" {
		t.Fatalf("unexpected A1 payload: %+v", payload)
	}
	reasonSet := make(map[string]bool, len(payload.Reasons))
	for _, r := range payload.Reasons {
		reasonSet[r] = true
	}
	for _, want := range []string{"rollup_changed:FAILURE", "failed_check_added:ci-race", "unresolved_threads_changed:0->2", "codex_review_state_changed:findings"} {
		if !reasonSet[want] {
			t.Fatalf("missing expected transition reason %q in %+v", want, payload.Reasons)
		}
	}

	// Poll 4: repeat same failed state -> 0 spam.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 4: %v", err)
	}
	if len(drainSub(subA1.Ch)) != 0 || len(drainSub(subB.Ch)) != 0 {
		t.Fatal("steady failed state should not re-emit messages")
	}

	// Poll 5: new head SHA + clean CI + clean Codex -> 1 message each.
	mu.Lock()
	curHead = headB
	curRollup = "SUCCESS"
	curFailed = nil
	curUnresolved = 0
	curCodex = "clean"
	mu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 5: %v", err)
	}
	if len(drainSub(subA1.Ch)) != 1 || len(drainSub(subB.Ch)) != 1 || len(drainSub(subA2.Ch)) != 0 {
		t.Fatal("expected 1 transition message each for A1 and B, 0 for A2")
	}

	// Verify persisted inbox isolation: sibling session A2 sharing agent_id "alpha" must see 0 messages.
	inboxA1, err := svc.Inbox(ctx, InboxOptions{AgentID: "alpha", SessionID: "session-alpha-1111"})
	if err != nil {
		t.Fatalf("Inbox A1: %v", err)
	}
	if inboxA1.UnreadCount != 2 {
		t.Fatalf("expected 2 unread messages for A1, got %d (%+v)", inboxA1.UnreadCount, inboxA1.Messages)
	}
	for _, m := range inboxA1.Messages {
		if m.ToSessionID != "session-alpha-1111" {
			t.Fatalf("expected ToSessionID=session-alpha-1111, got %q", m.ToSessionID)
		}
	}
	inboxA2, err := svc.Inbox(ctx, InboxOptions{AgentID: "alpha", SessionID: "session-alpha-2222"})
	if err != nil {
		t.Fatalf("Inbox A2: %v", err)
	}
	if inboxA2.UnreadCount != 0 || len(inboxA2.Messages) != 0 {
		t.Fatalf("expected 0 inbox messages for unsubscribed sibling session A2, got unread=%d msgs=%+v", inboxA2.UnreadCount, inboxA2.Messages)
	}
}

func TestPRGateWatcher_Secondary403And429BackoffNoRESTFallback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(d)
		nowMu.Unlock()
	}

	var gqlHits atomic.Int32
	var restHits atomic.Int32
	var statusCode atomic.Int32
	statusCode.Store(http.StatusForbidden)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			restHits.Add(1)
			http.Error(w, "REST fallback forbidden", http.StatusNotFound)
			return
		}
		gqlHits.Add(1)
		code := int(statusCode.Load())
		if code == http.StatusForbidden {
			w.Header().Set("Retry-After", "120")
			w.Header().Set("X-RateLimit-Resource", "graphql")
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
			return
		}
		if code == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"too many requests"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"r0":{"p0":{"number":55,"state":"OPEN","headRefOid":"1111111111111111111111111111111111111111"}}}}`))
	}))
	defer ts.Close()

	gov := &fakeQuotaObserver{nowFn: nowFn}
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      ts.URL + "/graphql",
		Token:         "test-token",
		HTTPClient:    ts.Client(),
		QuotaObserver: gov,
		NowFn:         nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 55, AgentID: "agent-a", SessionID: "session-alpha-0001"})

	// Secondary 403 activates backoff and notifies shared governor without Resource/Limit headers.
	err := w.PollOnce(ctx)
	if err == nil {
		t.Fatal("expected rate-limit error on secondary 403")
	}
	if gqlHits.Load() != 1 || restHits.Load() != 0 {
		t.Fatalf("expected 1 graphql hit and 0 REST hits, got gql=%d rest=%d", gqlHits.Load(), restHits.Load())
	}
	gov.mu.Lock()
	obsCalls := gov.observedCalls
	obsStatus := gov.lastStatus
	obsRes := gov.lastHdr.Get("X-RateLimit-Resource")
	obsLim := gov.lastHdr.Get("X-RateLimit-Limit")
	gov.mu.Unlock()
	if obsCalls != 1 || obsStatus != http.StatusTooManyRequests || obsRes != "" || obsLim != "" {
		t.Fatalf("unexpected governor observe call: calls=%d status=%d resource=%q limit=%q", obsCalls, obsStatus, obsRes, obsLim)
	}

	// Immediate re-poll must make ZERO HTTP requests while backed off.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("backed-off PollOnce returned unexpected error: %v", err)
	}
	if gqlHits.Load() != 1 || restHits.Load() != 0 {
		t.Fatalf("backed-off PollOnce must skip HTTP calls, got gql=%d rest=%d", gqlHits.Load(), restHits.Load())
	}
	st, _ := w.Status("", 0)
	if st.ThrottleState != "rate_limited" || st.RateLimitHits != 1 {
		t.Fatalf("expected rate_limited status and 1 hit, got %+v", st)
	}

	// Advance past backoff and verify 429 also backs off cleanly.
	advance(125 * time.Second)
	statusCode.Store(http.StatusTooManyRequests)
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error on 429")
	}
	if gqlHits.Load() != 2 || restHits.Load() != 0 {
		t.Fatalf("expected 2 graphql hits and 0 REST hits, got gql=%d rest=%d", gqlHits.Load(), restHits.Load())
	}
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("backed-off 429 PollOnce returned error: %v", err)
	}
	if gqlHits.Load() != 2 {
		t.Fatalf("expected still 2 graphql hits during 429 backoff, got %d", gqlHits.Load())
	}

	// Advance past 429 backoff -> polling recovers cleanly.
	advance(125 * time.Second)
	statusCode.Store(http.StatusOK)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("recovered PollOnce failed: %v", err)
	}
	if gqlHits.Load() != 3 || restHits.Load() != 0 {
		t.Fatalf("expected 3 graphql hits and 0 REST hits after recovery, got gql=%d rest=%d", gqlHits.Load(), restHits.Load())
	}
}

func TestPRGateWatcher_MergedClosedAutoExpireAndTTLUnwatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var mu sync.Mutex
	pr77State := "OPEN"
	var hits atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		s77 := pr77State
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 77, "state": s77, "headRefOid": "1111111111111111111111111111111111111111"},
					"p1": map[string]any{"number": 78, "state": "CLOSED", "headRefOid": "2222222222222222222222222222222222222222"},
				},
			},
		})
	}))
	defer ts.Close()

	sub, unsub, err := svc.SubscribeMessages("agent-exp", "watch", "session-expiry-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 77, AgentID: "agent-exp", SessionID: "session-expiry-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 78, AgentID: "agent-exp", SessionID: "session-expiry-0001"})

	// Poll 1: PR #78 is already CLOSED -> notified and expired immediately; PR #77 stays OPEN.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	msgs := drainSub(sub.Ch)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "state_changed:CLOSED") || !strings.Contains(msgs[0].Body, `"watch_expired":true`) {
		t.Fatalf("expected 1 CLOSED auto-expire notification, got %+v", msgs)
	}
	if got := w.List("").Count; got != 1 {
		t.Fatalf("expected 1 active watch remaining after #78 expired, got %d", got)
	}

	// Poll 2: PR #77 transitions to MERGED -> notified and expired.
	mu.Lock()
	pr77State = "MERGED"
	mu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	msgs = drainSub(sub.Ch)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "state_changed:MERGED") {
		t.Fatalf("expected 1 MERGED auto-expire notification, got %+v", msgs)
	}
	if got := w.List("").Count; got != 0 {
		t.Fatalf("expected 0 watches remaining after merge, got %d", got)
	}

	// Poll 3: no watches left -> 0 additional HTTP hits.
	before := hits.Load()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 3: %v", err)
	}
	if hits.Load() != before {
		t.Fatalf("expected 0 HTTP hits when no watches remain")
	}

	// TTL expiry check + unwatch semantics.
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 88, AgentID: "agent-ttl", SessionID: "session-ttl-0001", TTLSec: 60})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 88, AgentID: "agent-ttl", SessionID: "session-ttl-0002", TTLSec: 120})
	u1, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 88, AgentID: "agent-ttl", SessionID: "session-ttl-0001"})
	if err != nil || !u1.Removed || u1.Remaining != 1 || u1.WatchExpired {
		t.Fatalf("unexpected selective unwatch result: %+v err=%v", u1, err)
	}
	nowMu.Lock()
	curNow = curNow.Add(121 * time.Second)
	nowMu.Unlock()
	if got := w.List("agent-ttl").Count; got != 0 {
		t.Fatalf("expected TTL-expired watch to be pruned, got %d", got)
	}
}

func TestParseCodexReviewStateFromComments(t *testing.T) {
	const head = "abcdef0123456789abcdef0123456789abcdef01"
	const stale = "0000000000000000000000000000000000000000"

	cases := []struct {
		name     string
		comments []prGateComment
		want     string
	}{
		{
			name:     "empty",
			comments: nil,
			want:     "none",
		},
		{
			name: "non_codex_ignored",
			comments: []prGateComment{{
				author:    "random-user",
				body:      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
				updatedAt: "2026-12-20T07:00:00Z",
			}},
			want: "none",
		},
		{
			name: "stale_head_ignored",
			comments: []prGateComment{{
				author:    "chatgpt-codex-connector[bot]",
				body:      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + stale + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
				updatedAt: "2026-12-20T07:00:00Z",
			}},
			want: "none",
		},
		{
			name: "cumulative_resolved",
			comments: []prGateComment{{
				author:    "chatgpt-codex-connector[bot]",
				body:      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":false}} -->`,
				updatedAt: "2026-12-20T07:00:00Z",
			}},
			want: "cumulative_resolved",
		},
		{
			name: "latest_timestamp_wins",
			comments: []prGateComment{
				{
					author:    "chatgpt-codex-connector[bot]",
					body:      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"running"}} -->`,
					updatedAt: "2026-12-20T07:00:00Z",
					order:     0,
				},
				{
					author:    "chatgpt-codex-connector[bot]",
					body:      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
					updatedAt: "2026-12-20T07:02:00Z",
					order:     1,
				},
			},
			want: "clean",
		},
		{
			name: "malformed_json_ignored",
			comments: []prGateComment{{
				author:    "chatgpt-codex-connector[bot]",
				body:      `<!-- codex-review-state:v1 {bad json} -->`,
				updatedAt: "2026-12-20T07:00:00Z",
			}},
			want: "none",
		},
		{
			name: "multiple_markers_ignored",
			comments: []prGateComment{{
				author: "chatgpt-codex-connector[bot]",
				body: `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"running"}} -->` +
					`<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
				updatedAt: "2026-12-20T07:00:00Z",
			}},
			want: "none",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := parseCodexReviewStateFromComments(tc.comments, head)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPRGateWatcher_PaginatesReviewThreadsWhenHasNextPage(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var gqlHits atomic.Int32
	var sawCursor atomic.Value
	var sawFollowUpPR atomic.Value

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := gqlHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")

		if hit == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     101,
							"state":      "OPEN",
							"headRefOid": "1111111111111111111111111111111111111111",
							"reviewThreads": map[string]any{
								"totalCount": 7,
								"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "cursor-page-2"},
								"nodes": []any{
									map[string]any{"isResolved": false},
									map[string]any{"isResolved": true},
									map[string]any{"isResolved": false},
								},
							},
						},
						"p1": map[string]any{
							"number":     102,
							"state":      "OPEN",
							"headRefOid": "2222222222222222222222222222222222222222",
							"reviewThreads": map[string]any{
								"totalCount": 1,
								"pageInfo":   map[string]any{"hasNextPage": false, "endCursor": ""},
								"nodes":      []any{map[string]any{"isResolved": false}},
							},
						},
					},
				},
			})
			return
		}

		sawCursor.Store(req.Variables["cursor"])
		sawFollowUpPR.Store(req.Query)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"reviewThreads": map[string]any{
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
							"nodes": []any{
								map[string]any{"isResolved": false},
								map[string]any{"isResolved": true},
								map[string]any{"isResolved": false},
								map[string]any{"isResolved": false},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 101, AgentID: "agent-a", SessionID: "session-page-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 102, AgentID: "agent-a", SessionID: "session-page-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got := gqlHits.Load(); got != 2 {
		t.Fatalf("expected exactly 2 GraphQL queries (1 batch + 1 follow-up for #101 only), got %d", got)
	}
	if cur, _ := sawCursor.Load().(string); cur != "cursor-page-2" {
		t.Fatalf("expected follow-up cursor=cursor-page-2, got %q", cur)
	}
	if q, _ := sawFollowUpPR.Load().(string); !strings.Contains(q, "pullRequest(number: 101)") {
		t.Fatalf("expected follow-up query for PR 101, got %q", q)
	}

	st101, err := w.Status("tree-db/treedb-repo-mcp", 101)
	if err != nil || st101.Watch == nil || st101.Watch.LastState == nil {
		t.Fatalf("unexpected status for #101: err=%v st=%+v", err, st101)
	}
	if st101.Watch.LastState.UnresolvedThreads != 5 || st101.Watch.LastState.UnresolvedThreadsIncomplete {
		t.Fatalf("expected #101 unresolved_threads=5 complete, got %+v", st101.Watch.LastState)
	}

	st102, err := w.Status("tree-db/treedb-repo-mcp", 102)
	if err != nil || st102.Watch == nil || st102.Watch.LastState == nil {
		t.Fatalf("unexpected status for #102: err=%v st=%+v", err, st102)
	}
	if st102.Watch.LastState.UnresolvedThreads != 1 || st102.Watch.LastState.UnresolvedThreadsIncomplete {
		t.Fatalf("expected #102 unresolved_threads=1 complete, got %+v", st102.Watch.LastState)
	}
}

func TestPRGateWatcher_PartialGraphQLErrorsPreserveState(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := poll.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":           101,
							"state":            "OPEN",
							"headRefOid":       "1111111111111111111111111111111111111111",
							"mergeStateStatus": "CLEAN",
							"reviewThreads":    map[string]any{"nodes": []any{map[string]any{"isResolved": false}, map[string]any{"isResolved": false}}},
						},
						"p1": map[string]any{
							"number":           102,
							"state":            "OPEN",
							"headRefOid":       "2222222222222222222222222222222222222222",
							"mergeStateStatus": "CLEAN",
							"reviewThreads":    map[string]any{"nodes": []any{}},
						},
					},
				},
			})
			return
		}
		// Poll 2: PR 101 has a partial GraphQL error on reviewThreads (returning empty nodes);
		// PR 102 is healthy and advances to mergeStateStatus=BLOCKED.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []any{
				map[string]any{
					"message": "timeout resolving reviewThreads",
					"path":    []string{"r0", "p0", "reviewThreads"},
				},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":           101,
						"state":            "OPEN",
						"headRefOid":       "1111111111111111111111111111111111111111",
						"mergeStateStatus": "CLEAN",
						"reviewThreads":    nil,
					},
					"p1": map[string]any{
						"number":           102,
						"state":            "OPEN",
						"headRefOid":       "2222222222222222222222222222222222222222",
						"mergeStateStatus": "BLOCKED",
						"reviewThreads":    map[string]any{"nodes": []any{}},
					},
				},
			},
		})
	}))
	defer ts.Close()

	sub, unsub, err := svc.SubscribeMessages("agent-partial", "watch", "session-part-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 101, AgentID: "agent-partial", SessionID: "session-part-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 102, AgentID: "agent-partial", SessionID: "session-part-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	_ = drainSub(sub.Ch)

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected partial GraphQL error on Poll 2")
	}

	// PR 101 must retain its prior valid unresolved_threads=2 and surface last_error.
	st101, _ := w.Status("tree-db/treedb-repo-mcp", 101)
	if st101.Watch == nil || st101.Watch.LastState == nil || st101.Watch.LastState.UnresolvedThreads != 2 {
		t.Fatalf("expected #101 prior unresolved_threads=2 preserved, got %+v", st101.Watch)
	}
	if !strings.Contains(st101.Watch.LastError, "timeout resolving reviewThreads") {
		t.Fatalf("expected #101 last_error populated, got %q", st101.Watch.LastError)
	}
	// PR 102 must still advance cleanly and emit 1 notification (none for #101).
	st102, _ := w.Status("tree-db/treedb-repo-mcp", 102)
	if st102.Watch == nil || st102.Watch.LastState == nil || st102.Watch.LastState.MergeStateStatus != "BLOCKED" || st102.Watch.LastError != "" {
		t.Fatalf("expected #102 updated cleanly to BLOCKED, got %+v", st102.Watch)
	}
	msgs := drainSub(sub.Ch)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, `"pr":102`) {
		t.Fatalf("expected exactly 1 transition message for #102 only, got %+v", msgs)
	}
	if !strings.Contains(st101.LastError, "timeout resolving reviewThreads") {
		t.Fatalf("expected top-level status last_error set, got %q", st101.LastError)
	}
}

func TestPRGateWatcher_StopsChunkLoopOnQuotaExhaustion(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Chunk 0 reports remaining=0 with future resetAt.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{
					"limit":     5000,
					"remaining": 0,
					"resetAt":   curNow.Add(15 * time.Minute).Format(time.RFC3339),
				},
				"r0": map[string]any{
					"p0": map[string]any{"number": 1, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  1,
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-q", SessionID: "session-quota-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-q", SessionID: "session-quota-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected chunk loop to stop after chunk 0 exhausted quota (1 request), got %d", got)
	}
}

func TestPRGateWatcher_RetriesFailedNotificationWithoutDroppingTerminalWatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var state atomic.Value
	state.Store("MERGED")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     99,
						"state":      state.Load().(string),
						"headRefOid": "1111111111111111111111111111111111111111",
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	var attempts atomic.Int32
	var delivered atomic.Int32
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		if attempts.Add(1) == 1 {
			return io.ErrUnexpectedEOF // transient store failure on first attempt
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 99, AgentID: "agent-retry", SessionID: "session-retry-0001"})

	// Poll 1: PR #99 is MERGED (watch expires), first delivery attempt fails -> retained in pending queue.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	if delivered.Load() != 0 || attempts.Load() != 1 {
		t.Fatalf("expected 1 failed attempt and 0 delivered, got attempts=%d delivered=%d", attempts.Load(), delivered.Load())
	}

	// Poll 2: even with 0 active watches left, pending terminal notification retries and delivers cleanly.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if delivered.Load() != 1 || attempts.Load() != 2 {
		t.Fatalf("expected retry to succeed (attempts=2, delivered=1), got attempts=%d delivered=%d", attempts.Load(), delivered.Load())
	}

	// Poll 3: already delivered -> no duplicate retry.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 3: %v", err)
	}
	if delivered.Load() != 1 || attempts.Load() != 2 {
		t.Fatalf("expected no duplicate retry after delivery, got attempts=%d delivered=%d", attempts.Load(), delivered.Load())
	}
}

func TestPRGateWatcher_PaginatesCheckContextsWhenHasNextPage(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var gqlHits atomic.Int32
	var sawCursor atomic.Value

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := gqlHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Variables map[string]string `json:"variables"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if hit == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     201,
							"state":      "OPEN",
							"headRefOid": "1111111111111111111111111111111111111111",
							"commits": map[string]any{
								"nodes": []any{
									map[string]any{
										"commit": map[string]any{
											"oid": "1111111111111111111111111111111111111111",
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "chk-cursor-2"},
													"nodes": []any{
														map[string]any{"__typename": "CheckRun", "name": "check-page-1-ok", "status": "COMPLETED", "conclusion": "SUCCESS"},
														map[string]any{"__typename": "CheckRun", "name": "check-page-1-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		sawCursor.Store(req.Variables["cursor"])
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"commits": map[string]any{
							"nodes": []any{
								map[string]any{
									"commit": map[string]any{
										"statusCheckRollup": map[string]any{
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
												"nodes": []any{
													map[string]any{"__typename": "CheckRun", "name": "check-page-2-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
													map[string]any{"__typename": "StatusContext", "context": "ci/page-2-pending", "state": "PENDING"},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 201, AgentID: "agent-c", SessionID: "session-chk-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if gqlHits.Load() != 2 {
		t.Fatalf("expected 2 queries (batch + checkContexts page 2), got %d", gqlHits.Load())
	}
	if cur, _ := sawCursor.Load().(string); cur != "chk-cursor-2" {
		t.Fatalf("expected check cursor=chk-cursor-2, got %q", cur)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 201)
	ls := st.Watch.LastState
	if ls == nil || ls.ChecksIncomplete {
		t.Fatalf("expected complete paginated checks, got %+v", ls)
	}
	if len(ls.FailedChecks) != 2 || ls.FailedChecks[0] != "check-page-1-fail" || ls.FailedChecks[1] != "check-page-2-fail" {
		t.Fatalf("unexpected FailedChecks: %+v", ls.FailedChecks)
	}
	if len(ls.PendingChecks) != 1 || ls.PendingChecks[0] != "ci/page-2-pending" {
		t.Fatalf("unexpected PendingChecks: %+v", ls.PendingChecks)
	}
}

func TestPRGateWatcher_ThreadPageErrorMarksIncomplete(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var gqlHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := gqlHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if hit == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     301,
							"state":      "OPEN",
							"headRefOid": "1111111111111111111111111111111111111111",
							"reviewThreads": map[string]any{
								"totalCount": 120,
								"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "t-cursor-2"},
								"nodes":      []any{map[string]any{"isResolved": true}},
							},
						},
					},
				},
			})
			return
		}
		// Partial GraphQL error with populated rateLimit and null repository.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []any{map[string]any{"message": "thread page unavailable"}},
			"data": map[string]any{
				"rateLimit":  map[string]any{"limit": 5000, "remaining": 4900, "resetAt": time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)},
				"repository": nil,
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 301, AgentID: "agent-t", SessionID: "session-tpage-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error when follow-up reviewThreads page fails with partial GraphQL error")
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 301)
	if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.UnresolvedThreadsIncomplete {
		t.Fatalf("expected unresolved_threads_incomplete=true when follow-up page fails, got %+v", st.Watch)
	}
	if !strings.Contains(st.Watch.LastError, "thread page unavailable") {
		t.Fatalf("expected watch last_error to report thread page error, got %q", st.Watch.LastError)
	}
}

func TestPRGateWatcher_CoordProviderFollowsStoreSwap(t *testing.T) {
	svc1, cleanup1 := openTestCoord(t)
	defer cleanup1()
	svc2, cleanup2 := openTestCoord(t)
	defer cleanup2()

	var curMu sync.Mutex
	curSvc := svc1
	provider := func() (*Service, error) {
		curMu.Lock()
		defer curMu.Unlock()
		return curSvc, nil
	}

	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := poll.Add(1)
		rollup := "PENDING"
		if n >= 2 {
			rollup = "SUCCESS"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     401,
						"state":      "OPEN",
						"headRefOid": "1111111111111111111111111111111111111111",
						"commits": map[string]any{
							"nodes": []any{
								map[string]any{
									"commit": map[string]any{
										"oid":               "1111111111111111111111111111111111111111",
										"statusCheckRollup": map[string]any{"state": rollup, "contexts": map[string]any{"nodes": []any{}}},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc1, PRGateConfig{
		Endpoint:      ts.URL + "/graphql",
		Token:         "test-token",
		HTTPClient:    ts.Client(),
		CoordProvider: provider,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 401, AgentID: "agent-swap", SessionID: "session-swap-0001"})

	// Poll 1: baseline on svc1.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}

	// Simulate store swap to svc2 while existing watch stays registered.
	curMu.Lock()
	curSvc = svc2
	curMu.Unlock()

	sub2, unsub2, err := svc2.SubscribeMessages("agent-swap", "watch", "session-swap-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages svc2: %v", err)
	}
	defer unsub2()

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	msgs2 := drainSub(sub2.Ch)
	if len(msgs2) != 1 || !strings.Contains(msgs2[0].Body, "rollup_changed:SUCCESS") {
		t.Fatalf("expected notification routed to swapped svc2, got %+v", msgs2)
	}
	inbox1, err := svc1.Inbox(ctx, InboxOptions{AgentID: "agent-swap", SessionID: "session-swap-0001"})
	if err != nil {
		t.Fatalf("Inbox svc1: %v", err)
	}
	if inbox1.UnreadCount != 0 {
		t.Fatalf("expected old svc1 to receive 0 post-swap messages, got %d", inbox1.UnreadCount)
	}
}

func TestPRGateWatcher_PaginatesCommentsBackwardForCodexState(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "abcdef0123456789abcdef0123456789abcdef01"
	var gqlHits atomic.Int32
	var sawCursor atomic.Value

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := gqlHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Variables map[string]string `json:"variables"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if hit == 1 {
			// Last 30 comments contain no codex-review-state:v1 marker, and hasPreviousPage=true.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     501,
							"state":      "OPEN",
							"headRefOid": head,
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "cmt-cursor-prev"},
								"nodes": []any{
									map[string]any{
										"author":    map[string]any{"login": "someone"},
										"body":      "LGTM!",
										"createdAt": "2026-12-20T07:10:00Z",
										"updatedAt": "2026-12-20T07:10:00Z",
									},
								},
							},
						},
					},
				},
			})
			return
		}
		sawCursor.Store(req.Variables["cursor"])
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"comments": map[string]any{
							"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""},
							"nodes": []any{
								map[string]any{
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
									"createdAt": "2026-12-20T06:55:00Z",
									"updatedAt": "2026-12-20T06:55:00Z",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 501, AgentID: "agent-codex", SessionID: "session-codex-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if gqlHits.Load() != 2 {
		t.Fatalf("expected 2 queries (batch + backward comments page), got %d", gqlHits.Load())
	}
	if cur, _ := sawCursor.Load().(string); cur != "cmt-cursor-prev" {
		t.Fatalf("expected comments cursor=cmt-cursor-prev, got %q", cur)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 501)
	if st.Watch == nil || st.Watch.LastState == nil ||
		st.Watch.LastState.CodexReviewState != "clean" ||
		st.Watch.LastState.CodexReviewHeadSHA != head ||
		st.Watch.LastState.CodexReviewStateIncomplete {
		t.Fatalf("expected codex_review_state=clean from earlier page, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_Delivers600SimultaneousNotificationsNoEviction(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		repoObj := map[string]any{}
		for _, line := range strings.Split(req.Query, "\n") {
			line = strings.TrimSpace(line)
			if !strings.Contains(line, ": pullRequest(number: ") {
				continue
			}
			alias := strings.TrimSpace(strings.SplitN(line, ":", 2)[0])
			numStr := strings.SplitN(strings.SplitN(line, "number: ", 2)[1], ")", 2)[0]
			var num int
			for _, ch := range numStr {
				if ch >= '0' && ch <= '9' {
					num = num*10 + int(ch-'0')
				}
			}
			repoObj[alias] = map[string]any{
				"number":     num,
				"state":      "MERGED",
				"headRefOid": "1111111111111111111111111111111111111111",
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"r0": repoObj}})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  30,
	})
	var delivered atomic.Int32
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	// 200 PRs x 3 subscribers = 600 simultaneous terminal deliveries (>512 retry queue cap).
	for pr := 1; pr <= 200; pr++ {
		for s := 1; s <= 3; s++ {
			if _, err := w.Watch(ctx, PRGateWatchInput{
				Repo:      "tree-db/treedb-repo-mcp",
				PR:        pr,
				AgentID:   "agent-bulk",
				SessionID: "session-bulk-000" + string(rune('0'+s)),
			}); err != nil {
				t.Fatalf("Watch(pr=%d, s=%d): %v", pr, s, err)
			}
		}
	}

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if got := delivered.Load(); got != 600 {
		t.Fatalf("expected all 600 simultaneous terminal notifications delivered without eviction, got %d", got)
	}
}

func TestPRGateWatcher_RejectsCheckContextPaginationOnHeadChange(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var gqlHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := gqlHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if hit == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     211,
							"state":      "OPEN",
							"headRefOid": "1111111111111111111111111111111111111111",
							"commits": map[string]any{
								"nodes": []any{
									map[string]any{
										"commit": map[string]any{
											"oid": "1111111111111111111111111111111111111111",
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "chk-cursor-2"},
													"nodes": []any{
														map[string]any{"__typename": "CheckRun", "name": "fail-old", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Simulate force-push changing head oid between page 1 and page 2.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"commits": map[string]any{
							"nodes": []any{
								map[string]any{
									"commit": map[string]any{
										"oid": "9999999999999999999999999999999999999999",
										"statusCheckRollup": map[string]any{
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
												"nodes": []any{
													map[string]any{"__typename": "CheckRun", "name": "fail-new", "status": "COMPLETED", "conclusion": "FAILURE"},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 211, AgentID: "agent-oid", SessionID: "session-oid-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error when checkContexts head oid changes mid-pagination")
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 211)
	if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.ChecksIncomplete {
		t.Fatalf("expected checks_incomplete=true on head oid mismatch, got %+v", st.Watch)
	}
	if !strings.Contains(st.Watch.LastError, "head changed during pagination") {
		t.Fatalf("expected head-change error on watch, got %q", st.Watch.LastError)
	}
}

func TestPRGateWatcher_StopsContinuationPaginationOnQuotaExhaustion(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var gqlHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gqlHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Batch query itself reports remaining=0 with future resetAt while PR #1 has hasNextPage=true.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{
					"limit":     5000,
					"remaining": 0,
					"resetAt":   curNow.Add(15 * time.Minute).Format(time.RFC3339),
				},
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1,
						"state":      "OPEN",
						"headRefOid": "1111111111111111111111111111111111111111",
						"reviewThreads": map[string]any{
							"totalCount": 120,
							"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "c2"},
							"nodes":      []any{map[string]any{"isResolved": false}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-cont", SessionID: "session-cont-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected partial error when continuation pagination stopped on quota exhaustion")
	}
	if got := gqlHits.Load(); got != 1 {
		t.Fatalf("expected continuation pagination to stop without extra request (1 hit), got %d", got)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1)
	if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.UnresolvedThreadsIncomplete {
		t.Fatalf("expected unresolved_threads_incomplete=true when pagination stopped for quota, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_ChunkFailureRecordedOnBothOrderings(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failChunk int32
	}{
		{name: "fail_then_succeed", failChunk: 1},
		{name: "succeed_then_fail", failChunk: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cleanup := openTestCoord(t)
			defer cleanup()

			var hit atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := hit.Add(1)
				if n == tc.failChunk {
					http.Error(w, "upstream boom", http.StatusInternalServerError)
					return
				}
				prNum := 1
				if n == 2 {
					prNum = 2
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"r0": map[string]any{
							"p0": map[string]any{
								"number":     prNum,
								"state":      "OPEN",
								"headRefOid": "1111111111111111111111111111111111111111",
							},
						},
					},
				})
			}))
			defer ts.Close()

			w := NewPRGateWatcher(svc, PRGateConfig{
				Endpoint:   ts.URL + "/graphql",
				Token:      "test-token",
				HTTPClient: ts.Client(),
				ChunkSize:  1,
			})
			ctx := context.Background()
			_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-ord", SessionID: "session-ord-0001"})
			_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-ord", SessionID: "session-ord-0001"})

			if err := w.PollOnce(ctx); err == nil {
				t.Fatal("expected error from failed chunk")
			}
			failedPR, okPR := 1, 2
			if tc.failChunk == 2 {
				failedPR, okPR = 2, 1
			}
			stFail, _ := w.Status("tree-db/treedb-repo-mcp", failedPR)
			stOK, _ := w.Status("tree-db/treedb-repo-mcp", okPR)
			if stFail.LastError == "" {
				t.Fatal("expected top-level status last_error populated")
			}
			if stFail.Watch == nil || stFail.Watch.LastError == "" {
				t.Fatalf("expected failed chunk watch #%d to expose last_error, got %+v", failedPR, stFail.Watch)
			}
			if stOK.Watch == nil || !stOK.Watch.HasState || stOK.Watch.LastError != "" {
				t.Fatalf("expected healthy chunk watch #%d updated with empty last_error, got %+v", okPR, stOK.Watch)
			}
		})
	}
}

func TestPRGateWatcher_BoundsOversizedCheckListsInNotificationJSON(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var capturedBody string
	w := NewPRGateWatcher(svc, PRGateConfig{})
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		capturedBody = body
		return nil
	}

	failed := make([]string, 0, 1000)
	pending := make([]string, 0, 1000)
	for i := 0; i < 1000; i++ {
		failed = append(failed, "very-long-failing-ci-check-name-padding-"+strings.Repeat("x", 20))
		pending = append(pending, "very-long-pending-ci-check-name-padding-"+strings.Repeat("y", 20))
	}
	item := prGatePendingItem{
		key:     "tree-db/treedb-repo-mcp#999",
		repo:    "tree-db/treedb-repo-mcp",
		pr:      999,
		reasons: []string{"rollup_changed:FAILURE"},
		sub:     PRGateSubscriber{AgentID: "agent-big", SessionID: "session-big-0001"},
		state: PRGateState{
			Repo:          "tree-db/treedb-repo-mcp",
			PR:            999,
			State:         "OPEN",
			RollupState:   "FAILURE",
			FailedChecks:  failed,
			PendingChecks: pending,
		},
	}

	if err := w.deliverNotificationItem(context.Background(), w.sendNotifyFn, &item); err != nil {
		t.Fatalf("deliverNotificationItem: %v", err)
	}
	if len([]rune(capturedBody)) > 16000 {
		t.Fatalf("expected notification body <= 16000 runes, got %d", len([]rune(capturedBody)))
	}
	var parsed struct {
		Event                string      `json:"event"`
		PendingChecksOmitted int         `json:"pending_checks_omitted"`
		FailedChecksOmitted  int         `json:"failed_checks_omitted"`
		State                PRGateState `json:"state"`
	}
	if err := json.Unmarshal([]byte(capturedBody), &parsed); err != nil {
		t.Fatalf("oversized notification body must remain valid JSON: %v", err)
	}
	if parsed.Event != "pr_gate_update" || (parsed.PendingChecksOmitted == 0 && parsed.FailedChecksOmitted == 0) {
		t.Fatalf("expected omitted check counts on bounded payload, got pending_omitted=%d failed_omitted=%d", parsed.PendingChecksOmitted, parsed.FailedChecksOmitted)
	}
}

func TestPRGateWatcher_RejectsBroadcastAndNonCanonicalSession(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	for _, bad := range []PRGateWatchInput{
		{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "*", SessionID: "session-valid-0001"},
		{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "all", SessionID: "session-valid-0001"},
		{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "broadcast", SessionID: "session-valid-0001"},
		{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-a", SessionID: "short"},
		{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-a", SessionID: "default"},
	} {
		if _, err := w.Watch(ctx, bad); err == nil {
			t.Fatalf("expected Watch(%+v) to fail validation", bad)
		}
	}
}

func TestPRGateWatcher_SessionPinnedMessageExcludesSessionlessSibling(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	subCanon, unsubCanon, err := svc.SubscribeMessages("shared-agent", "watch", "session-canon-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages canon: %v", err)
	}
	defer unsubCanon()
	subLess, unsubLess, err := svc.SubscribeMessages("shared-agent", "watch", "", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages sessionless: %v", err)
	}
	defer unsubLess()

	if err := svc.sendPRGateMessage(ctx, "shared-agent", "session-canon-0001", "tree-db/treedb-repo-mcp", "pr:tree-db/treedb-repo-mcp#1", "pr-gate:1", "normal", "subj", `{"event":"pr_gate_update"}`); err != nil {
		t.Fatalf("sendPRGateMessage: %v", err)
	}
	if got := len(drainSub(subCanon.Ch)); got != 1 {
		t.Fatalf("expected canonical session subscriber to receive 1 live push, got %d", got)
	}
	if got := len(drainSub(subLess.Ch)); got != 0 {
		t.Fatalf("expected sessionless sibling sharing agent_id to receive 0 live pushes, got %d", got)
	}
	inboxLess, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-agent", SessionID: ""})
	if err != nil {
		t.Fatalf("Inbox sessionless: %v", err)
	}
	if inboxLess.UnreadCount != 0 {
		t.Fatalf("expected sessionless sibling inbox to see 0 messages, got %d", inboxLess.UnreadCount)
	}
	inboxCanon, err := svc.Inbox(ctx, InboxOptions{AgentID: "shared-agent", SessionID: "session-canon-0001"})
	if err != nil {
		t.Fatalf("Inbox canon: %v", err)
	}
	if inboxCanon.UnreadCount != 1 {
		t.Fatalf("expected canonical session inbox to see 1 message, got %d", inboxCanon.UnreadCount)
	}
}

func TestPRGateWatcher_UnwatchCancelsPendingNonterminalAndDropsSuperseded(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 77, AgentID: "agent-u", SessionID: "session-unwatch-0001"})

	nowUnix := time.Now().UTC().Unix()
	w.mu.Lock()
	w.pendingByKey = map[prGatePendingKey]prGatePendingItem{
		{watchKey: "tree-db/treedb-repo-mcp#77", agentLower: "", sessionLower: "session-unwatch-0001", terminal: false}: {
			key:       "tree-db/treedb-repo-mcp#77",
			repo:      "tree-db/treedb-repo-mcp",
			pr:        77,
			reasons:   []string{"rollup_changed:PENDING"},
			stateSeq:  1,
			sub:       PRGateSubscriber{AgentID: "agent-u", SessionID: "session-unwatch-0001", ExpiresAt: nowUnix + 3600},
			terminal:  false,
			expiresAt: nowUnix + 3600,
		},
		{watchKey: "tree-db/treedb-repo-mcp#77", agentLower: "", sessionLower: "session-unwatch-0001", terminal: true}: {
			key:       "tree-db/treedb-repo-mcp#77",
			repo:      "tree-db/treedb-repo-mcp",
			pr:        77,
			reasons:   []string{"state_changed:MERGED"},
			stateSeq:  2,
			sub:       PRGateSubscriber{AgentID: "agent-u", SessionID: "session-unwatch-0001", ExpiresAt: nowUnix + 3600},
			terminal:  true,
			expiresAt: nowUnix + 3600,
		},
	}
	w.mu.Unlock()

	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 77, AgentID: "agent-u", SessionID: "session-unwatch-0001"}); err != nil {
		t.Fatalf("Unwatch: %v", err)
	}
	w.mu.Lock()
	rem := make([]prGatePendingItem, 0, len(w.pendingByKey))
	for _, p := range w.pendingByKey {
		rem = append(rem, p)
	}
	w.mu.Unlock()
	if len(rem) != 1 || !rem[0].terminal {
		t.Fatalf("expected nonterminal pending notification cancelled and terminal kept, got %+v", rem)
	}

	// Verify superseded retry (stateSeq=1 when stateSeq=3 already delivered) is skipped.
	var calls atomic.Int32
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		calls.Add(1)
		return nil
	}
	w.mu.Lock()
	w.deliveredSeq = map[prGateDeliveryKey]uint64{
		{watchKey: "tree-db/treedb-repo-mcp#77", agentLower: "", sessionLower: "session-unwatch-0001"}: 3,
	}
	w.pendingByKey = map[prGatePendingKey]prGatePendingItem{
		{watchKey: "tree-db/treedb-repo-mcp#77", agentLower: "", sessionLower: "session-unwatch-0001", terminal: false}: {
			key:       "tree-db/treedb-repo-mcp#77",
			repo:      "tree-db/treedb-repo-mcp",
			pr:        77,
			reasons:   []string{"rollup_changed:FAILURE"},
			stateSeq:  1,
			sub:       PRGateSubscriber{AgentID: "agent-u", SessionID: "session-unwatch-0001", ExpiresAt: nowUnix + 3600},
			terminal:  false,
			expiresAt: nowUnix + 3600,
		},
	}
	w.mu.Unlock()
	w.flushPendingNotifications(ctx)
	if calls.Load() != 0 {
		t.Fatalf("expected superseded pending item to be dropped, got %d delivery calls", calls.Load())
	}
}

func TestPRGateWatcher_CodexMarkerPicksNewestUpdatedAtAcrossPages(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "abcdef0123456789abcdef0123456789abcdef01"
	var hit atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Page 0 has an OLDER same-head marker (findings @ 07:00Z) and hasPreviousPage=true.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     502,
							"state":      "OPEN",
							"headRefOid": head,
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "prev-1"},
								"nodes": []any{
									map[string]any{
										"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
										"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`,
										"createdAt": "2026-12-20T07:00:00Z",
										"updatedAt": "2026-12-20T07:00:00Z",
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Page 1 has the edited-in-place NEWER same-head marker (clean @ 07:15Z).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"comments": map[string]any{
							"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""},
							"nodes": []any{
								map[string]any{
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
									"createdAt": "2026-12-20T06:40:00Z",
									"updatedAt": "2026-12-20T07:15:00Z",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 502, AgentID: "agent-cx", SessionID: "session-cx-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 502)
	if st.Watch == nil || st.Watch.LastState == nil || st.Watch.LastState.CodexReviewState != "clean" {
		t.Fatalf("expected newest updatedAt marker (clean) across pages, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_RetriesEmptyTokenLookupAfterCooldown(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	var lookups atomic.Int32
	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	w.tokenLookupFn = func() string {
		if lookups.Add(1) == 1 {
			return ""
		}
		return "recovered-token"
	}

	tok1 := w.resolveToken(context.Background())
	tok2 := w.resolveToken(context.Background()) // within cooldown -> no extra lookup
	if tok1 != "" || tok2 != "" || lookups.Load() != 1 {
		t.Fatalf("expected empty token cached for cooldown (1 lookup), got tok1=%q tok2=%q lookups=%d", tok1, tok2, lookups.Load())
	}

	nowMu.Lock()
	curNow = curNow.Add(prGateTokenRetryGap + time.Second)
	nowMu.Unlock()

	tok3 := w.resolveToken(context.Background())
	tok4 := w.resolveToken(context.Background()) // now cached permanently
	if tok3 != "recovered-token" || tok4 != "recovered-token" || lookups.Load() != 2 {
		t.Fatalf("expected recovered token cached after retry (2 lookups), got tok3=%q tok4=%q lookups=%d", tok3, tok4, lookups.Load())
	}
}

func TestPRGateWatcher_MergedWatchNotifiesAfterIncompleteFirstPoll(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var hit atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Poll 1: PR is already MERGED, comments indicate an earlier page.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     601,
							"state":      "MERGED",
							"headRefOid": "1111111111111111111111111111111111111111",
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "c-prev"},
								"nodes":    []any{},
							},
						},
					},
				},
			})
		case 2:
			// Poll 1 continuation page fails -> watch remains active with incomplete state and no notification.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []any{map[string]any{"message": "comment page failed"}},
				"data":   map[string]any{"repository": nil},
			})
		default:
			// Poll 2 recovers cleanly: MERGED, no earlier pages, no Codex marker.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     601,
							"state":      "MERGED",
							"headRefOid": "1111111111111111111111111111111111111111",
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""},
								"nodes":    []any{},
							},
						},
					},
				},
			})
		}
	}))
	defer ts.Close()

	sub, unsub, err := svc.SubscribeMessages("agent-term", "watch", "session-term-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 601, AgentID: "agent-term", SessionID: "session-term-0001"})

	// Poll 1 observes definitive MERGED even though comment pagination failed ->
	// must emit terminal state_changed:MERGED immediately with codex_review_state_incomplete=true
	// and remove the watch so a later quota backoff cannot miss the TTL.
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected partial error on Poll 1")
	}
	msgs := drainSub(sub.Ch)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "state_changed:MERGED") || !strings.Contains(msgs[0].Body, `"watch_expired":true`) || !strings.Contains(msgs[0].Body, `"codex_review_state_incomplete":true`) {
		t.Fatalf("expected 1 terminal MERGED notification with codex_review_state_incomplete=true on Poll 1, got %+v", msgs)
	}
	if w.List("").Count != 0 {
		t.Fatalf("expected watch removed after terminal notification, got %d", w.List("").Count)
	}
}

func TestPRGateWatcher_RejectsPRBeyondInt32(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	if _, err := w.Watch(context.Background(), PRGateWatchInput{
		Repo:      "tree-db/treedb-repo-mcp",
		PR:        1 << 31,
		AgentID:   "agent-int",
		SessionID: "session-int-0001",
	}); err == nil {
		t.Fatal("expected PR > math.MaxInt32 to be rejected")
	}
}

func TestPRGateWatcher_MultiplePaginatedConnectionsKeepIncompleteFlagsOnFirstFailure(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var hit atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     701,
							"state":      "OPEN",
							"headRefOid": "1111111111111111111111111111111111111111",
							"reviewThreads": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "t-2"},
								"nodes":    []any{map[string]any{"isResolved": false}},
							},
							"commits": map[string]any{
								"nodes": []any{
									map[string]any{
										"commit": map[string]any{
											"oid": "1111111111111111111111111111111111111111",
											"statusCheckRollup": map[string]any{
												"state": "PENDING",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-2"},
													"nodes":    []any{},
												},
											},
										},
									},
								},
							},
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "m-prev"},
								"nodes":    []any{},
							},
						},
					},
				},
			})
			return
		}
		// reviewThreads continuation fails immediately.
		http.Error(w, "threads boom", http.StatusInternalServerError)
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", Token: "test-token", HTTPClient: ts.Client()})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 701, AgentID: "agent-multi", SessionID: "session-multi-0001"})
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error from failed threads continuation page")
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 701)
	ls := st.Watch.LastState
	if ls == nil || !ls.UnresolvedThreadsIncomplete || !ls.ChecksIncomplete || !ls.CodexReviewStateIncomplete {
		t.Fatalf("expected all 3 truncated connections marked incomplete, got %+v", ls)
	}
}

func TestPRGateWatcher_UnwatchDuringDeliveryPreventsReenqueue(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 702, AgentID: "agent-race", SessionID: "session-race-0001"})

	started := make(chan struct{})
	release := make(chan struct{})
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		close(started)
		<-release
		return io.ErrUnexpectedEOF
	}

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#702"]
	now := time.Now().UTC()
	items := w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 702, State: "OPEN"}, []PRGateSubscriber{{AgentID: "agent-race", SessionID: "session-race-0001", ExpiresAt: now.Unix() + 3600}}, false)
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		w.deliverImmediate(ctx, items)
		close(done)
	}()

	<-started
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 702, AgentID: "agent-race", SessionID: "session-race-0001"}); err != nil {
		t.Fatalf("Unwatch: %v", err)
	}
	close(release)
	<-done

	w.mu.Lock()
	pendingLen := len(w.pendingByKey)
	w.mu.Unlock()
	if pendingLen != 0 {
		t.Fatalf("expected failed nonterminal item NOT re-enqueued after Unwatch during delivery, got %d pending", pendingLen)
	}
}

func TestPRGateWatcher_IncompleteCommentScanKeepsPage0CurrentHeadMarker(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "abcdef0123456789abcdef0123456789abcdef01"
	var hit atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Poll 1: baseline clean.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     703,
							"state":      "OPEN",
							"headRefOid": head,
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""},
								"nodes": []any{
									map[string]any{
										"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
										"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
										"createdAt": "2026-12-20T07:00:00Z",
										"updatedAt": "2026-12-20T07:00:00Z",
									},
								},
							},
						},
					},
				},
			})
			return
		}
		if n == 2 {
			// Poll 2 page 0: NEWER findings marker on page 0 + >10 pages remaining.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     703,
							"state":      "OPEN",
							"headRefOid": head,
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "prev-1"},
								"nodes": []any{
									map[string]any{
										"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
										"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`,
										"createdAt": "2026-12-20T07:10:00Z",
										"updatedAt": "2026-12-20T07:10:00Z",
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Keep returning hasPreviousPage=true past maxPRGateThreadPages.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"comments": map[string]any{
							"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "prev-" + strconv.Itoa(int(n))},
							"nodes":    []any{},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", Token: "test-token", HTTPClient: ts.Client()})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 703, AgentID: "agent-cap", SessionID: "session-cap-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 703)
	if st.Watch == nil || st.Watch.LastState == nil || st.Watch.LastState.CodexReviewState != "findings" || !st.Watch.LastState.CodexReviewStateIncomplete {
		t.Fatalf("expected newer page 0 findings marker preserved with codex_review_state_incomplete=true, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_RetryQueueReplacesOlderSnapshotWithNewerSeq(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 704, AgentID: "agent-seq", SessionID: "session-seq-0001"})

	nowUnix := time.Now().UTC().Unix()
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#704"]
	sub := PRGateSubscriber{AgentID: "agent-seq", SessionID: "session-seq-0001", ExpiresAt: nowUnix + 3600}
	now := time.Unix(nowUnix, 0).UTC()
	older := w.makePendingItems(now, entry, []string{"merge_state_changed:BLOCKED"}, PRGateState{Repo: entry.repo, PR: 704, MergeStateStatus: "BLOCKED"}, []PRGateSubscriber{sub}, false)[0]
	newer := w.makePendingItems(now, entry, []string{"merge_state_changed:CLEAN"}, PRGateState{Repo: entry.repo, PR: 704, MergeStateStatus: "CLEAN"}, []PRGateSubscriber{sub}, false)[0]
	w.enqueueRetryItemLocked(older)
	w.enqueueRetryItemLocked(newer)
	w.enqueueRetryItemLocked(older) // must not downgrade newer
	got := make([]prGatePendingItem, 0, len(w.pendingByKey))
	for _, p := range w.pendingByKey {
		got = append(got, p)
	}
	w.mu.Unlock()

	if len(got) != 1 || got[0].state.MergeStateStatus != "CLEAN" || got[0].stateSeq != newer.stateSeq {
		t.Fatalf("expected single retry item with newest CLEAN snapshot, got %+v", got)
	}
}

func TestPRGateWatcher_SessionlessPiggybackDoesNotSuppressPinnedMessage(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	sub, unsub, err := svc.SubscribeMessages("piggy-agent", "watch", "session-piggy-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	// Persist a session-pinned message (and drain live push so piggyback can deliver it).
	if err := svc.sendPRGateMessage(ctx, "piggy-agent", "session-piggy-0001", "tree-db/treedb-repo-mcp", "pr:1", "pr-gate:1", "normal", "subj", `{"event":"pr_gate_update"}`); err != nil {
		t.Fatalf("sendPRGateMessage: %v", err)
	}
	// Mark undelivered by simulating a sessionless piggyback call before explicit session connects.
	// Insert a second pinned message when no live subscriber for session-piggy-0002 is open.
	_ = drainSub(sub.Ch)
	if err := svc.sendPRGateMessage(ctx, "piggy-agent", "session-piggy-0002", "tree-db/treedb-repo-mcp", "pr:2", "pr-gate:2", "normal", "subj2", `{"event":"pr_gate_update","pr":2}`); err != nil {
		t.Fatalf("sendPRGateMessage 2: %v", err)
	}

	// Sessionless piggyback must NOT receive the pinned message, must advance its
	// dedicated sessionless watermark (staying O(1) on idle), AND must NOT advance
	// the canonical session watermark.
	curSeq := svc.presence.msgSeq.Load()
	if got := svc.PopPiggybackMessagesForSession(ctx, "piggy-agent", "", 10); len(got) != 0 {
		t.Fatalf("expected sessionless piggyback to receive 0 pinned messages, got %d", len(got))
	}
	svc.presence.piggyMu.Lock()
	sesslessSeq := svc.presence.piggyLastSeq["sessionless:piggy-agent"]
	canonSeq := svc.presence.piggyLastSeq[sessionMarkerKey("session-piggy-0002")]
	svc.presence.piggyMu.Unlock()
	if sesslessSeq != curSeq {
		t.Fatalf("expected sessionless watermark advanced to %d for O(1) idle fast path, got %d", curSeq, sesslessSeq)
	}
	if canonSeq >= curSeq {
		t.Fatalf("expected canonical watermark for session-piggy-0002 (< %d) untouched by sessionless scan, got %d", curSeq, canonSeq)
	}

	// Second idle sessionless call hits the fast path cleanly.
	if got := svc.PopPiggybackMessagesForSession(ctx, "piggy-agent", "", 10); len(got) != 0 {
		t.Fatalf("expected second idle sessionless call to return 0, got %d", len(got))
	}

	// Explicit session-piggy-0002 piggyback must still receive its pinned message!
	got := svc.PopPiggybackMessagesForSession(ctx, "piggy-agent", "session-piggy-0002", 10)
	if len(got) != 1 || got[0].ToSessionID != "session-piggy-0002" {
		t.Fatalf("expected explicit session piggyback to still receive pinned message, got %+v", got)
	}
}

func TestPRGateWatcher_IgnoresInFlightResultForReplacedWatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	entered := make(chan struct{})
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     801,
						"state":      "MERGED",
						"headRefOid": "1111111111111111111111111111111111111111",
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", Token: "test-token", HTTPClient: ts.Client()})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 801, AgentID: "agent-old", SessionID: "session-old-0001"})

	done := make(chan struct{})
	go func() {
		_ = w.PollOnce(ctx)
		close(done)
	}()

	<-entered
	// Replace the watch while the first GraphQL poll is in flight.
	_, _ = w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 801, AgentID: "agent-old", SessionID: "session-old-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 801, AgentID: "agent-new", SessionID: "session-new-0001"})
	close(release)
	<-done

	// The new watch must NOT have been deleted or populated by the stale in-flight MERGED result.
	st, _ := w.Status("tree-db/treedb-repo-mcp", 801)
	if st.Watch == nil || st.Watch.HasState {
		t.Fatalf("expected replaced watch to remain intact without stale in-flight state, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_InitialPageOIDMismatchMarksChecksIncomplete(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     802,
						"state":      "OPEN",
						"headRefOid": "1111111111111111111111111111111111111111",
						"commits": map[string]any{
							"nodes": []any{
								map[string]any{
									"commit": map[string]any{
										"oid": "9999999999999999999999999999999999999999",
										"statusCheckRollup": map[string]any{
											"state": "FAILURE",
											"contexts": map[string]any{
												"nodes": []any{
													map[string]any{"__typename": "CheckRun", "name": "wrong-commit-check", "status": "COMPLETED", "conclusion": "FAILURE"},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", Token: "test-token", HTTPClient: ts.Client()})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 802, AgentID: "agent-init-oid", SessionID: "session-init-oid-01"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error on initial-page commit OID mismatch")
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 802)
	ls := st.Watch.LastState
	if ls == nil || !ls.ChecksIncomplete || len(ls.FailedChecks) != 0 {
		t.Fatalf("expected mismatched initial-page rollup discarded and checks_incomplete=true, got %+v", ls)
	}
}

func TestPRGateWatcher_PruneExpiredCleansSubGens(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 803, AgentID: "agent-short", TTLSec: 60})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 803, AgentID: "agent-long", TTLSec: 600})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 803, AgentID: "agent-ss", SessionID: "session-short-0001", TTLSec: 60})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 803, AgentID: "agent-sl", SessionID: "session-long-0002", TTLSec: 600})

	nowMu.Lock()
	curNow = curNow.Add(120 * time.Second)
	nowMu.Unlock()

	_, _ = w.Status("tree-db/treedb-repo-mcp", 803)
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#803"]
	subCount := len(entry.subscribers)
	genCount := len(entry.subGens)
	epochCount := len(entry.sessionEpochs)
	w.mu.Unlock()
	if subCount != 2 || genCount != 1 || epochCount != 1 {
		t.Fatalf("expected expired subGen and sessionEpoch pruned alongside subscribers, got subs=%d subGens=%d sessionEpochs=%d", subCount, genCount, epochCount)
	}
}

func TestPRGateWatcher_SplitsOversizedGraphQLResponse(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var hits atomic.Int32
	hugeBody := strings.Repeat("A", maxPRGateRespBytes+1024)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		has1 := strings.Contains(req.Query, "pullRequest(number: 1)")
		has2 := strings.Contains(req.Query, "pullRequest(number: 2)")
		w.Header().Set("Content-Type", "application/json")
		if has1 && has2 {
			// Combined chunk exceeds maxPRGateRespBytes.
			_, _ = w.Write([]byte(hugeBody))
			return
		}
		if has1 {
			// Single PR #1 itself is oversized.
			_, _ = w.Write([]byte(hugeBody))
			return
		}
		// Single PR #2 succeeds cleanly.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":           2,
						"state":            "OPEN",
						"headRefOid":       "2222222222222222222222222222222222222222",
						"mergeStateStatus": "CLEAN",
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", Token: "test-token", HTTPClient: ts.Client()})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-big", SessionID: "session-big-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-big", SessionID: "session-big-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected partial error for oversized PR #1")
	}
	if hits.Load() != 3 {
		t.Fatalf("expected 3 queries (batch + split #1 + split #2), got %d", hits.Load())
	}
	st1, _ := w.Status("tree-db/treedb-repo-mcp", 1)
	if st1.Watch == nil || !strings.Contains(st1.Watch.LastError, "size limit") {
		t.Fatalf("expected PR #1 last_error mentioning size limit, got %+v", st1.Watch)
	}
	st2, _ := w.Status("tree-db/treedb-repo-mcp", 2)
	if st2.Watch == nil || !st2.Watch.HasState || st2.Watch.LastState.MergeStateStatus != "CLEAN" || st2.Watch.LastError != "" {
		t.Fatalf("expected PR #2 healthy after chunk split, got %+v", st2.Watch)
	}
}

func TestPRGateWatcher_SessionPinnedMessageFoundAfterAliasRebind(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	// Send session-pinned message originally addressed to agent-old + session-rebind-0001.
	if err := svc.sendPRGateMessage(ctx, "agent-old", "session-rebind-0001", "tree-db/treedb-repo-mcp", "pr:9", "pr-gate:9", "normal", "rebound", `{"event":"pr_gate_update","pr":9}`); err != nil {
		t.Fatalf("sendPRGateMessage: %v", err)
	}
	// Later, the same canonical session checks inbox under a brand-new agent alias!
	inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-new-alias", SessionID: "session-rebind-0001"})
	if err != nil {
		t.Fatalf("Inbox after alias rebind: %v", err)
	}
	if inbox.UnreadCount != 1 || len(inbox.Messages) != 1 || inbox.Messages[0].ToSessionID != "session-rebind-0001" {
		t.Fatalf("expected session-pinned message found via to_session_lower index after alias rebind, got %+v", inbox)
	}
}

func TestPRGateWatcher_RenewalRefreshesPendingNonterminalRetryExpiry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 901, AgentID: "agent-ren", SessionID: "session-ren-0001", TTLSec: 60})

	var calls atomic.Int32
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		if calls.Add(1) == 1 {
			return io.ErrUnexpectedEOF
		}
		return nil
	}

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#901"]
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 901, State: "OPEN"}, []PRGateSubscriber{{AgentID: "agent-ren", SessionID: "session-ren-0001", ExpiresAt: curNow.Unix() + 60}}, false)
	w.mu.Unlock()
	w.deliverImmediate(ctx, items)

	// Renew watch for 600s before the original 60s expires.
	nowMu.Lock()
	curNow = curNow.Add(30 * time.Second)
	nowMu.Unlock()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 901, AgentID: "agent-ren", SessionID: "session-ren-0001", TTLSec: 600})

	// Advance past original 60s expiry (now +90s from start), still well inside renewed TTL.
	nowMu.Lock()
	curNow = curNow.Add(60 * time.Second)
	nowMu.Unlock()

	w.flushPendingNotifications(ctx)
	if calls.Load() != 2 {
		t.Fatalf("expected renewed retry to survive past original TTL and deliver (calls=2), got %d", calls.Load())
	}
}

func TestPRGateWatcher_IdempotentRetryAfterFlushFailure(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	origFlush := svc.flushFn
	var flushCalls atomic.Int32
	svc.flushFn = func() error {
		if flushCalls.Add(1) == 1 {
			return io.ErrUnexpectedEOF
		}
		return origFlush()
	}

	sub, unsub, err := svc.SubscribeMessages("agent-idem", "watch", "session-idem-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 910, AgentID: "agent-idem", SessionID: "session-idem-0001"})

	nowUnix := time.Now().UTC().Unix()
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#910"]
	now := time.Unix(nowUnix, 0).UTC()
	items := w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 910, State: "OPEN"}, []PRGateSubscriber{{AgentID: "agent-idem", SessionID: "session-idem-0001", ExpiresAt: nowUnix + 3600}}, false)
	w.mu.Unlock()

	// Attempt 1 inserts + live-publishes, then flush fails -> queued for retry with inserted=true, published=true.
	w.deliverImmediate(ctx, items)
	if got := len(drainSub(sub.Ch)); got != 1 {
		t.Fatalf("expected 1 live push on attempt 1, got %d", got)
	}

	// Attempt 2 retries only flush -> must NOT duplicate message or live push!
	w.flushPendingNotifications(ctx)
	if got := len(drainSub(sub.Ch)); got != 0 {
		t.Fatalf("expected 0 duplicate live pushes on retry, got %d", got)
	}
	inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-idem", SessionID: "session-idem-0001"})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if inbox.UnreadCount != 1 {
		t.Fatalf("expected exactly 1 persisted message after idempotent retry, got %d", inbox.UnreadCount)
	}
}

func TestPRGateWatcher_SplitMultiPRChildMarksAllMissingTargets(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	hugeBody := strings.Repeat("A", maxPRGateRespBytes+1024)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		count := strings.Count(req.Query, ": pullRequest(number:")
		w.Header().Set("Content-Type", "application/json")
		if count == 4 {
			_, _ = w.Write([]byte(hugeBody))
			return
		}
		// Left child (2 PRs: #1, #2) fails with 500 -> both #1 and #2 must be marked failed.
		if strings.Contains(req.Query, "pullRequest(number: 1)") {
			http.Error(w, "left boom", http.StatusInternalServerError)
			return
		}
		// Right child (2 PRs: #3, #4) succeeds cleanly.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 3, "state": "OPEN", "headRefOid": "3333333333333333333333333333333333333333"},
					"p1": map[string]any{"number": 4, "state": "OPEN", "headRefOid": "4444444444444444444444444444444444444444"},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", Token: "test-token", HTTPClient: ts.Client()})
	ctx := context.Background()
	for pr := 1; pr <= 4; pr++ {
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: pr, AgentID: "agent-sp", SessionID: "session-sp-0001"})
	}
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected partial error for failed multi-PR split child")
	}
	for _, pr := range []int{1, 2} {
		st, _ := w.Status("tree-db/treedb-repo-mcp", pr)
		if st.Watch == nil || !strings.Contains(st.Watch.LastError, "left boom") {
			t.Fatalf("expected failed multi-PR child watch #%d to expose left boom, got %+v", pr, st.Watch)
		}
	}
	for _, pr := range []int{3, 4} {
		st, _ := w.Status("tree-db/treedb-repo-mcp", pr)
		if st.Watch == nil || !st.Watch.HasState || st.Watch.LastError != "" {
			t.Fatalf("expected healthy sibling watch #%d updated cleanly, got %+v", pr, st.Watch)
		}
	}
}

func TestPRGateWatcher_OversizedResponsePreservesQuotaHeadersAndStopsSplit(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var hits atomic.Int32
	hugeBody := strings.Repeat("Z", maxPRGateRespBytes+512)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(curNow.Add(10*time.Minute).Unix(), 10))
		_, _ = w.Write([]byte(hugeBody))
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", Token: "test-token", HTTPClient: ts.Client(), NowFn: nowFn})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-hdr", SessionID: "session-hdr-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-hdr", SessionID: "session-hdr-0001"})

	_ = w.PollOnce(ctx)
	if hits.Load() != 1 {
		t.Fatalf("expected split aborted immediately when oversized response headers showed remaining=0 (1 hit), got %d", hits.Load())
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1)
	if st.GraphQLRemaining != 0 || st.ThrottleState != "rate_limited" {
		t.Fatalf("expected remaining=0 and rate_limited preserved from oversized response headers, got %+v", st)
	}
}

func TestPRGateWatcher_InvalidatesAutoTokenOn401AndRefreshes(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var lookups atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer stale-tok" {
			http.Error(w, "Bad credentials", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-tok" {
			http.Error(w, "unexpected token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 920, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{Endpoint: ts.URL + "/graphql", HTTPClient: ts.Client(), NowFn: nowFn})
	w.tokenLookupFn = func() string {
		if lookups.Add(1) == 1 {
			return "stale-tok"
		}
		return "fresh-tok"
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 920, AgentID: "agent-tok", SessionID: "session-tok-0001"})

	// Poll 1: auto-discovered stale-tok returns 401 -> cleared with retry cooldown.
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected 401 error on stale auto token")
	}
	// Advance past cooldown -> re-discovers fresh-tok and succeeds cleanly!
	nowMu.Lock()
	curNow = curNow.Add(prGateTokenRetryGap + time.Second)
	nowMu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("expected Poll 2 to recover with refreshed auto token, got %v", err)
	}
	if lookups.Load() != 2 {
		t.Fatalf("expected 2 token lookups (stale -> fresh), got %d", lookups.Load())
	}
}

func TestPRGateWatcher_SameSecondTerminalNotificationVisibleToWaitForMessages(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	// Pin both Watch and PollOnce within the exact same wall-clock second (with non-zero nanos).
	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 8, 30, 0, 500_000_000, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     930,
						"state":      "MERGED",
						"headRefOid": "1111111111111111111111111111111111111111",
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		NowFn:      nowFn,
	})
	ctx := context.Background()
	watchRes, err := w.Watch(ctx, PRGateWatchInput{
		Repo:      "tree-db/treedb-repo-mcp",
		PR:        930,
		AgentID:   "agent-samesec",
		SessionID: "session-samesec-0001",
	})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Advance by 10ms (still the exact same second!).
	nowMu.Lock()
	curNow = curNow.Add(10 * time.Millisecond)
	nowMu.Unlock()

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	waitRes, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID:   "agent-samesec",
		SessionID: "session-samesec-0001",
		AfterID:   watchRes.WatchAfterID,
		Timeout:   200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if waitRes.TimedOut || len(waitRes.Messages) != 1 || !strings.Contains(waitRes.Messages[0].Body, "state_changed:MERGED") {
		t.Fatalf("expected same-second terminal message after watchAfterID=%s, got %+v", watchRes.WatchAfterID, waitRes)
	}
}

func TestPRGateWatcher_RetryAfterServiceSwapDeliversToNewService(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	// Make flush fail on svcA so insert+publish succeed on A but the retry stays queued.
	svcA.flushFn = func() error { return io.ErrUnexpectedEOF }

	var curMu sync.Mutex
	curSvc := svcA
	provider := func() (*Service, error) {
		curMu.Lock()
		defer curMu.Unlock()
		return curSvc, nil
	}

	subA, unsubA, err := svcA.SubscribeMessages("agent-swretry", "watch", "session-swretry-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages A: %v", err)
	}
	defer unsubA()
	subB, unsubB, err := svcB.SubscribeMessages("agent-swretry", "watch", "session-swretry-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages B: %v", err)
	}
	defer unsubB()

	w := NewPRGateWatcher(svcA, PRGateConfig{CoordProvider: provider})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 931, AgentID: "agent-swretry", SessionID: "session-swretry-0001"})

	now := time.Now().UTC()
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#931"]
	items := w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 931, State: "OPEN"}, []PRGateSubscriber{{AgentID: "agent-swretry", SessionID: "session-swretry-0001", ExpiresAt: now.Unix() + 3600}}, false)
	w.mu.Unlock()

	// Attempt 1 inserts+publishes on svcA, then flush fails.
	w.deliverImmediate(ctx, items)
	msgsA := drainSub(subA.Ch)
	if len(msgsA) != 1 {
		t.Fatalf("expected 1 live push on svcA, got %d", len(msgsA))
	}

	// Swap active coord.Service to svcB before retry.
	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()

	// Retry MUST detect svcB != svcA, allocate a fresh cursor-visible msgID
	// (since svcB is a separate DB without the old record), live-publish, and
	// flush durably on svcB. Same-DB preservation is covered separately.
	w.flushPendingNotifications(ctx)
	if got := len(drainSub(subB.Ch)); got != 1 {
		t.Fatalf("expected 1 live push on swapped svcB after retry, got %d", got)
	}
	inboxB, err := svcB.Inbox(ctx, InboxOptions{AgentID: "agent-swretry", SessionID: "session-swretry-0001"})
	if err != nil {
		t.Fatalf("Inbox svcB: %v", err)
	}
	if inboxB.UnreadCount != 1 || inboxB.Messages[0].ID == "" || inboxB.Messages[0].ID == msgsA[0].ID {
		t.Fatalf("expected fresh cursor-visible msgID distinct from svcA msgID=%q persisted in svcB, got %+v", msgsA[0].ID, inboxB)
	}
}

func TestPRGateWatcher_DiffCodexReviewStateIncompleteTransitions(t *testing.T) {
	base := PRGateState{
		Repo:                       "tree-db/treedb-repo-mcp",
		PR:                         932,
		State:                      "OPEN",
		HeadSHA:                    "1111111111111111111111111111111111111111",
		RollupState:                "SUCCESS",
		CodexReviewState:           "clean",
		CodexReviewHeadSHA:         "1111111111111111111111111111111111111111",
		CodexReviewStateIncomplete: false,
	}
	incomp := base
	incomp.CodexReviewStateIncomplete = true

	r1 := diffPRGateStates(base, incomp)
	if len(r1) != 1 || r1[0] != "codex_review_state_incomplete_changed:true" {
		t.Fatalf("expected complete->incomplete transition reason, got %+v", r1)
	}
	r2 := diffPRGateStates(incomp, base)
	if len(r2) != 1 || r2[0] != "codex_review_state_incomplete_changed:false" {
		t.Fatalf("expected incomplete->complete transition reason, got %+v", r2)
	}
	if r3 := diffPRGateStates(base, base); len(r3) != 0 {
		t.Fatalf("expected no transition on identical state, got %+v", r3)
	}
}

func TestPRGateWatcher_RetryAfterCursorAdvanceVisibleToWaitForMessages(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var avail atomic.Bool
	provider := func() (*Service, error) {
		if !avail.Load() {
			return nil, errors.New("coord temporarily unavailable")
		}
		return svc, nil
	}

	w := NewPRGateWatcher(svc, PRGateConfig{CoordProvider: provider})
	ctx := context.Background()
	_, err := w.Watch(ctx, PRGateWatchInput{
		Repo:      "tree-db/treedb-repo-mcp",
		PR:        940,
		AgentID:   "agent-cursor",
		SessionID: "session-cursor-0001",
	})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	now := time.Now().UTC()
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#940"]
	items := w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 940, State: "OPEN"}, []PRGateSubscriber{{AgentID: "agent-cursor", SessionID: "session-cursor-0001", ExpiresAt: now.Unix() + 3600}}, false)
	w.mu.Unlock()

	if items[0].msgID != "" {
		t.Fatalf("expected msgID to be allocated lazily on first insert, got %q", items[0].msgID)
	}

	// Attempt 1 fails while service is unavailable.
	w.deliverImmediate(ctx, items)

	// Another message arrives and advances the subscriber's cursor before retry.
	time.Sleep(5 * time.Millisecond)
	adv, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "peer",
		ToAgentID:   "agent-cursor",
		Body:        "intervening message",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Service recovers and retry inserts with a fresh msgID > adv.ID.
	time.Sleep(5 * time.Millisecond)
	avail.Store(true)
	w.flushPendingNotifications(ctx)

	waitRes, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID:   "agent-cursor",
		SessionID: "session-cursor-0001",
		AfterID:   adv.ID,
		Timeout:   200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if waitRes.TimedOut || len(waitRes.Messages) != 1 || !strings.Contains(waitRes.Messages[0].Body, "rollup_changed:FAILURE") {
		t.Fatalf("expected retried PR-gate notification after cursor=%s, got %+v", adv.ID, waitRes)
	}
}

func TestPRGateWatcher_OversizedSingleChunkExhaustedQuotaStopsNextChunk(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 8, 30, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var hits atomic.Int32
	hugeBody := strings.Repeat("Q", maxPRGateRespBytes+512)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(curNow.Add(45*time.Minute).Unix(), 10))
		_, _ = w.Write([]byte(hugeBody))
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  1,
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 941, AgentID: "agent-c1", SessionID: "session-c1-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 942, AgentID: "agent-c1", SessionID: "session-c1-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error from oversized chunk 0 response")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected chunk 1 skipped after chunk 0 exhausted quota (1 hit), got %d", hits.Load())
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 941)
	if st.GraphQLRemaining != 0 || st.ThrottleState != "rate_limited" {
		t.Fatalf("expected remaining=0 and rate_limited after oversized chunk 0, got %+v", st)
	}
}

func TestPRGateWatcher_HonorsLongExplicitResetDeadline(t *testing.T) {
	t.Run("graphql_resetAt_45m", func(t *testing.T) {
		svc, cleanup := openTestCoord(t)
		defer cleanup()

		var nowMu sync.Mutex
		curNow := time.Date(2026, 12, 20, 8, 30, 0, 0, time.UTC)
		nowFn := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		}

		var hits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			nowMu.Lock()
			resetAt := curNow.Add(45 * time.Minute)
			nowMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{
						"limit":     5000,
						"remaining": 0,
						"resetAt":   resetAt.Format(time.RFC3339),
					},
					"r0": map[string]any{
						"p0": map[string]any{"number": 943, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
					},
				},
			})
		}))
		defer ts.Close()

		w := NewPRGateWatcher(svc, PRGateConfig{
			Endpoint:   ts.URL + "/graphql",
			Token:      "test-token",
			HTTPClient: ts.Client(),
			NowFn:      nowFn,
		})
		ctx := context.Background()
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 943, AgentID: "agent-rst", SessionID: "session-rst-0001"})

		if err := w.PollOnce(ctx); err != nil {
			t.Fatalf("Poll 1: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 hit on Poll 1, got %d", hits.Load())
		}

		// Advance +20m (past legacy 15m clamp, still inside 45m reset window).
		nowMu.Lock()
		curNow = curNow.Add(20 * time.Minute)
		nowMu.Unlock()
		if err := w.PollOnce(ctx); err != nil {
			t.Fatalf("Poll 2: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 0 premature polls at +20m during 45m reset window (1 hit total), got %d", hits.Load())
		}

		// Advance past 45m window (+26m more = +46m total).
		nowMu.Lock()
		curNow = curNow.Add(26 * time.Minute)
		nowMu.Unlock()
		if err := w.PollOnce(ctx); err != nil {
			t.Fatalf("Poll 3: %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("expected poll to resume after 45m reset window (2 hits total), got %d", hits.Load())
		}
	})

	t.Run("retry_after_45m", func(t *testing.T) {
		svc, cleanup := openTestCoord(t)
		defer cleanup()

		var nowMu sync.Mutex
		curNow := time.Date(2026, 12, 20, 8, 30, 0, 0, time.UTC)
		nowFn := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		}

		var hits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", "2700")
				http.Error(w, "secondary rate limit", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{"number": 944, "state": "OPEN", "headRefOid": "2222222222222222222222222222222222222222"},
					},
				},
			})
		}))
		defer ts.Close()

		w := NewPRGateWatcher(svc, PRGateConfig{
			Endpoint:   ts.URL + "/graphql",
			Token:      "test-token",
			HTTPClient: ts.Client(),
			NowFn:      nowFn,
		})
		ctx := context.Background()
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 944, AgentID: "agent-ra", SessionID: "session-ra-0001"})

		if err := w.PollOnce(ctx); err == nil {
			t.Fatal("expected rate limit error on Poll 1")
		}

		// Advance +20m: must still honor Retry-After: 2700 (45m).
		nowMu.Lock()
		curNow = curNow.Add(20 * time.Minute)
		nowMu.Unlock()
		_ = w.PollOnce(ctx)
		if hits.Load() != 1 {
			t.Fatalf("expected 0 premature polls at +20m during Retry-After=45m (1 hit total), got %d", hits.Load())
		}

		// Advance +26m (total +46m): must resume cleanly.
		nowMu.Lock()
		curNow = curNow.Add(26 * time.Minute)
		nowMu.Unlock()
		if err := w.PollOnce(ctx); err != nil {
			t.Fatalf("expected Poll 3 to succeed after Retry-After=45m, got %v", err)
		}
		if hits.Load() != 2 {
			t.Fatalf("expected 2 hits after Retry-After expired, got %d", hits.Load())
		}
	})
}

func TestPRGateWatcher_GraphQLHTTP200RateLimitNotifiesQuotaGovernor(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	curNow := time.Date(2026, 12, 20, 8, 45, 0, 0, time.UTC)
	gov := &fakeQuotaObserver{nowFn: func() time.Time { return curNow }}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Resource", "graphql")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "4999")
		// HTTP 200 OK with GraphQL RATE_LIMITED secondary limit error in body.
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"type": "RATE_LIMITED", "message": "You have exceeded a secondary rate limit."},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      ts.URL + "/graphql",
		Token:         "test-token",
		HTTPClient:    ts.Client(),
		QuotaObserver: gov,
		NowFn:         func() time.Time { return curNow },
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 950, AgentID: "agent-200rl", SessionID: "session-200rl-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected rate limit error for HTTP 200 GraphQL RATE_LIMITED")
	}
	gov.mu.Lock()
	calls := gov.observedCalls
	lastStatus := gov.lastStatus
	limitHdr := gov.lastHdr.Get("X-RateLimit-Limit")
	resHdr := gov.lastHdr.Get("X-RateLimit-Resource")
	gov.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected 1 Observe call on shared governor, got %d", calls)
	}
	if lastStatus != http.StatusTooManyRequests {
		t.Fatalf("expected HTTP 200 GraphQL rate limit normalized to 429 for governor, got %d", lastStatus)
	}
	if limitHdr != "" || resHdr != "" {
		t.Fatalf("expected X-RateLimit-Limit/Resource stripped, got limit=%q resource=%q", limitHdr, resHdr)
	}
	if _, limited := gov.BackoffUntil(); !limited {
		t.Fatal("expected shared quota governor backoff to be active after HTTP 200 GraphQL RATE_LIMITED")
	}
}

func TestPRGateWatcher_ShortenedTTLRenewalExpiresQueuedRetry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 8, 45, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var delivered atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)

	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			return errors.New("transient notify failure")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	_, err := w.Watch(ctx, PRGateWatchInput{
		Repo:      "tree-db/treedb-repo-mcp",
		PR:        951,
		AgentID:   "agent-short",
		SessionID: "session-short-0001",
		TTLSec:    3600,
	})
	if err != nil {
		t.Fatalf("Watch 1: %v", err)
	}

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#951"]
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 951, State: "OPEN"}, []PRGateSubscriber{{AgentID: "agent-short", SessionID: "session-short-0001", ExpiresAt: curNow.Unix() + 3600}}, false)
	w.mu.Unlock()

	// Attempt 1 fails -> queued with original 3600s deadline.
	w.deliverImmediate(ctx, items)

	// Renew with a shorter TTL (60s).
	_, err = w.Watch(ctx, PRGateWatchInput{
		Repo:      "tree-db/treedb-repo-mcp",
		PR:        951,
		AgentID:   "agent-short",
		SessionID: "session-short-0001",
		TTLSec:    60,
	})
	if err != nil {
		t.Fatalf("Watch 2 (shorten): %v", err)
	}

	w.mu.Lock()
	pk := prGatePendingKey{
		watchKey:     "tree-db/treedb-repo-mcp#951",
		agentLower:   "",
		sessionLower: "session-short-0001",
		terminal:     false,
	}
	if p, ok := w.pendingByKey[pk]; !ok || len(w.pendingByKey) != 1 || p.expiresAt != curNow.Unix()+60 {
		t.Fatalf("expected queued retry expiresAt shortened to %d, got %+v", curNow.Unix()+60, w.pendingByKey)
	}
	w.mu.Unlock()

	// Advance clock past shortened 60s TTL; delivery MUST be dropped and watch pruned.
	shouldFail.Store(false)
	nowMu.Lock()
	curNow = curNow.Add(61 * time.Second)
	nowMu.Unlock()

	w.flushPendingNotifications(ctx)
	if delivered.Load() != 0 {
		t.Fatalf("expected expired shortened-TTL retry NOT delivered, got %d", delivered.Load())
	}
	w.mu.Lock()
	remaining := len(w.watches)
	w.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected watch pruned during flushPendingNotifications after shortened TTL expired, got %d", remaining)
	}
}

type failingBodyReadCloser struct {
	err error
}

func (f failingBodyReadCloser) Read(_ []byte) (int, error) { return 0, f.err }
func (f failingBodyReadCloser) Close() error               { return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestPRGateWatcher_Truncated429BodyStillRecordsRateLimit(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 8, 50, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	gov := &fakeQuotaObserver{nowFn: nowFn}
	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			hits.Add(1)
			hdr := make(http.Header)
			hdr.Set("Retry-After", "1800")
			hdr.Set("X-RateLimit-Resource", "graphql")
			hdr.Set("X-RateLimit-Limit", "5000")
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     hdr,
				Body:       failingBodyReadCloser{err: io.ErrUnexpectedEOF},
			}, nil
		}),
	}

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      "https://example.invalid/graphql",
		Token:         "test-token",
		HTTPClient:    client,
		QuotaObserver: gov,
		NowFn:         nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 960, AgentID: "agent-429eof", SessionID: "session-429eof-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 961, AgentID: "agent-429eof", SessionID: "session-429eof-0001"})

	err := w.PollOnce(ctx)
	var rlErr *PRGateRateLimitError
	if !errors.As(err, &rlErr) {
		t.Fatalf("expected *PRGateRateLimitError even when 429 body read failed, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected no recursive split or second request on truncated 429 (1 hit), got %d", hits.Load())
	}
	gov.mu.Lock()
	calls := gov.observedCalls
	lastStatus := gov.lastStatus
	gov.mu.Unlock()
	if calls != 1 || lastStatus != http.StatusTooManyRequests {
		t.Fatalf("expected governor to observe 429 once, got calls=%d status=%d", calls, lastStatus)
	}
	// Verify Retry-After: 1800 (30m) is honored on the next poll at +10m.
	nowMu.Lock()
	curNow = curNow.Add(10 * time.Minute)
	nowMu.Unlock()
	_ = w.PollOnce(ctx)
	if hits.Load() != 1 {
		t.Fatalf("expected backoff active at +10m (1 hit total), got %d", hits.Load())
	}
}

func TestPRGateWatcher_MalformedContinuationPreservesQuotaHeaders(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 8, 50, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     962,
							"state":      "OPEN",
							"headRefOid": "1111111111111111111111111111111111111111",
							"reviewThreads": map[string]any{
								"totalCount": 101,
								"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "c1"},
								"nodes":      []map[string]any{},
							},
						},
						"p1": map[string]any{
							"number":     963,
							"state":      "OPEN",
							"headRefOid": "2222222222222222222222222222222222222222",
							"reviewThreads": map[string]any{
								"totalCount": 101,
								"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "c2"},
								"nodes":      []map[string]any{},
							},
						},
					},
				},
			})
			return
		}
		// Continuation for PR #962 returns malformed JSON with remaining=0 + future reset.
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(curNow.Add(30*time.Minute).Unix(), 10))
		_, _ = w.Write([]byte("{malformed json"))
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 962, AgentID: "agent-cont", SessionID: "session-cont-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 963, AgentID: "agent-cont", SessionID: "session-cont-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected partial error from malformed continuation page")
	}
	if hits.Load() != 2 {
		t.Fatalf("expected PR #963 continuation skipped after malformed PR #962 continuation exhausted quota (2 hits), got %d", hits.Load())
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 962)
	if st.GraphQLRemaining != 0 || st.ThrottleState != "rate_limited" {
		t.Fatalf("expected remaining=0 and rate_limited preserved from malformed continuation headers, got %+v", st)
	}
}

func TestPRGateWatcher_CountUnreadExcludesPinnedForSessionless(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	sub, unsub, err := svc.SubscribeMessages("lease-agent", "watch", "session-lease-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	if err := svc.sendPRGateMessage(ctx, "lease-agent", "session-lease-0001", "tree-db/treedb-repo-mcp", "pr:964", "pr-gate:964", "normal", "subj", `{"event":"pr_gate_update"}`); err != nil {
		t.Fatalf("sendPRGateMessage: %v", err)
	}

	nowUnix := time.Now().UTC().Unix()
	if got := svc.countUnreadForSessionLocked("lease-agent", "", nowUnix); got != 0 {
		t.Fatalf("expected sessionless unread count to exclude session-pinned pr_gate message, got %d", got)
	}
	if got := svc.countUnreadForSessionLocked("lease-agent", "session-lease-0001", nowUnix); got != 1 {
		t.Fatalf("expected explicit session unread count to include its pinned pr_gate message, got %d", got)
	}
	if got := svc.countUnreadForSessionLocked("lease-agent", "session-lease-0002", nowUnix); got != 0 {
		t.Fatalf("expected sibling session unread count to exclude another session's pinned message, got %d", got)
	}
}

func TestPRGateWatcher_600TerminalNotificationsSurviveTransientOutage(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			return errors.New("transient store outage")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	const total = 600
	now := time.Now().UTC()
	var items []prGatePendingItem
	for i := 0; i < total; i++ {
		sub := PRGateSubscriber{
			AgentID:   "agent-term-" + strconv.Itoa(i),
			SessionID: "session-term-" + strconv.Itoa(i) + "-0001",
			ExpiresAt: now.Unix() + 3600,
		}
		entry := &prGateWatchEntry{
			key:  "tree-db/treedb-repo-mcp#" + strconv.Itoa(1000+i),
			repo: "tree-db/treedb-repo-mcp",
			pr:   1000 + i,
		}
		w.mu.Lock()
		items = append(items, w.makePendingItems(now, entry, []string{"state_changed:MERGED"}, PRGateState{Repo: entry.repo, PR: entry.pr, State: "MERGED"}, []PRGateSubscriber{sub}, true)...)
		w.mu.Unlock()
	}

	// Attempt 1 fails for all 600 terminal notifications -> ALL 600 must be retained without eviction at 512.
	w.deliverImmediate(ctx, items)
	w.mu.Lock()
	queued := len(w.pendingByKey)
	w.mu.Unlock()
	if queued != total {
		t.Fatalf("expected all %d unexpired terminal retries retained despite cap %d, got %d", total, maxPRGatePendingNotifies, queued)
	}

	// Store recovers -> flush retries deliver all 600 with 0 lost.
	shouldFail.Store(false)
	w.flushPendingNotifications(ctx)
	if got := int(delivered.Load()); got != total {
		t.Fatalf("expected all %d terminal notifications delivered after recovery, got %d", total, got)
	}
}

func TestPRGateWatcher_CommentsCacheSkipsEarlierCommentScanWhenUnchanged(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	headA := "1111111111111111111111111111111111111111"
	headB := "2222222222222222222222222222222222222222"

	var stateMu sync.Mutex
	curHead := headA
	curTotal := 35
	curUpdated := "2026-12-20T09:00:00Z"

	var batchHits atomic.Int32
	var pageHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		stateMu.Lock()
		head := curHead
		total := curTotal
		upd := curUpdated
		stateMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before: $cursor") {
			pageHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""},
								"nodes": []map[string]any{
									{
										"id":        "c-marker",
										"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
										"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
										"createdAt": "2026-12-20T08:00:00Z",
										"updatedAt": "2026-12-20T08:00:00Z",
									},
								},
							},
						},
					},
				},
			})
			return
		}
		batchHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     970,
						"state":      "OPEN",
						"headRefOid": head,
						"updatedAt":  upd,
						"comments": map[string]any{
							"totalCount": total,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "cur-30"},
							"nodes": []map[string]any{
								{
									"id":        "c-latest",
									"author":    map[string]any{"login": "user"},
									"body":      "lgtm note",
									"createdAt": "2026-12-20T08:59:00Z",
									"updatedAt": "2026-12-20T08:59:00Z",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 970, AgentID: "agent-cc", SessionID: "session-cc-0001"})

	// Poll 1: fetches batch + earlier comment page.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	if batchHits.Load() != 1 || pageHits.Load() != 1 {
		t.Fatalf("expected Poll 1 to issue 1 batch + 1 comment page, got batch=%d page=%d", batchHits.Load(), pageHits.Load())
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 970)
	if st.Watch == nil || st.Watch.LastState.CodexReviewState != "clean" || st.Watch.LastState.CodexReviewHeadSHA != headA {
		t.Fatalf("expected Poll 1 codex review state clean@%s, got %+v", headA, st.Watch.LastState)
	}

	// Poll 2 (unchanged): MUST reuse cache -> 1 batch request, 0 earlier comment page fetches.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if batchHits.Load() != 2 || pageHits.Load() != 1 {
		t.Fatalf("expected Poll 2 to skip earlier comment scan (batch=2, page=1), got batch=%d page=%d", batchHits.Load(), pageHits.Load())
	}
	st, _ = w.Status("tree-db/treedb-repo-mcp", 970)
	if st.Watch == nil || st.Watch.LastState.CodexReviewState != "clean" || st.Watch.LastState.CodexReviewHeadSHA != headA {
		t.Fatalf("expected cached codex review state preserved on Poll 2, got %+v", st.Watch)
	}

	// Poll 3 (comment totalCount changes): MUST invalidate cache and re-scan.
	stateMu.Lock()
	curTotal = 36
	stateMu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 3: %v", err)
	}
	if batchHits.Load() != 3 || pageHits.Load() != 2 {
		t.Fatalf("expected Poll 3 to invalidate cache on totalCount change (batch=3, page=2), got batch=%d page=%d", batchHits.Load(), pageHits.Load())
	}

	// Poll 4 (head SHA changes): MUST invalidate cache and re-scan.
	stateMu.Lock()
	curHead = headB
	stateMu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 4: %v", err)
	}
	if batchHits.Load() != 4 || pageHits.Load() != 3 {
		t.Fatalf("expected Poll 4 to invalidate cache on head SHA change (batch=4, page=3), got batch=%d page=%d", batchHits.Load(), pageHits.Load())
	}
	st, _ = w.Status("tree-db/treedb-repo-mcp", 970)
	if st.Watch == nil || st.Watch.LastState.CodexReviewHeadSHA != headB {
		t.Fatalf("expected Poll 4 codex review head updated to %s, got %+v", headB, st.Watch)
	}
}

func TestPRGateWatcher_600NonterminalNotificationsSurviveTransientOutage(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			return errors.New("transient store outage")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	const total = 600
	now := time.Now().UTC()
	var items []prGatePendingItem
	for i := 0; i < total; i++ {
		repo := "tree-db/treedb-repo-mcp"
		pr := 2000 + (i % 100)
		aid := "agent-nt-" + strconv.Itoa(i)
		sid := "session-nt-" + strconv.Itoa(i) + "-0001"
		if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: pr, AgentID: aid, SessionID: sid}); err != nil {
			t.Fatalf("Watch(%d): %v", i, err)
		}
		w.mu.Lock()
		entry := w.watches[strings.ToLower(repo)+"#"+strconv.Itoa(pr)]
		sub := PRGateSubscriber{AgentID: aid, SessionID: sid, ExpiresAt: now.Unix() + 3600}
		items = append(items, w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: pr, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{sub}, false)...)
		w.mu.Unlock()
	}

	// Attempt 1 fails for all 600 nonterminal notifications -> ALL 600 must be retained in O(1) map without eviction.
	w.deliverImmediate(ctx, items)
	w.mu.Lock()
	queued := len(w.pendingByKey)
	w.mu.Unlock()
	if queued != total {
		t.Fatalf("expected all %d unexpired nonterminal retries retained without eviction at %d, got %d", total, maxPRGatePendingNotifies, queued)
	}

	// Store recovers -> flush retries deliver all 600 with 0 lost.
	shouldFail.Store(false)
	w.flushPendingNotifications(ctx)
	if got := int(delivered.Load()); got != total {
		t.Fatalf("expected all %d nonterminal notifications delivered after recovery, got %d", total, got)
	}
}

func TestPRGateWatcher_AckMessagesRejectsSessionlessAndSiblingSession(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	sub, unsub, err := svc.SubscribeMessages("ack-agent", "watch", "session-ack-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	if err := svc.sendPRGateMessage(ctx, "ack-agent", "session-ack-0001", "tree-db/treedb-repo-mcp", "pr:980", "pr-gate:980", "normal", "subj", `{"event":"pr_gate_update"}`); err != nil {
		t.Fatalf("sendPRGateMessage: %v", err)
	}
	inbox, err := svc.Inbox(ctx, InboxOptions{AgentID: "ack-agent", SessionID: "session-ack-0001"})
	if err != nil || len(inbox.Messages) != 1 {
		t.Fatalf("expected 1 pinned message, err=%v inbox=%+v", err, inbox)
	}
	msgID := inbox.Messages[0].ID

	// Sessionless caller must NOT ack the pinned message.
	r1, err := svc.AckMessages(ctx, AckInput{AgentID: "ack-agent", MessageID: msgID})
	if err != nil || len(r1.Acked) != 0 || len(r1.Missing) != 1 {
		t.Fatalf("expected sessionless ack rejected, err=%v res=%+v", err, r1)
	}
	// Sibling session sharing agent_id must NOT ack the pinned message.
	r2, err := svc.AckMessages(ctx, AckInput{AgentID: "ack-agent", SessionID: "session-ack-0002", MessageID: msgID})
	if err != nil || len(r2.Acked) != 0 || len(r2.Missing) != 1 {
		t.Fatalf("expected sibling session ack rejected, err=%v res=%+v", err, r2)
	}
	// Message MUST remain unread for its target session.
	inboxAfter, _ := svc.Inbox(ctx, InboxOptions{AgentID: "ack-agent", SessionID: "session-ack-0001"})
	if inboxAfter.UnreadCount != 1 {
		t.Fatalf("expected target session message still unread, got %+v", inboxAfter)
	}
	// Exact target session acks cleanly.
	r3, err := svc.AckMessages(ctx, AckInput{AgentID: "ack-agent", SessionID: "session-ack-0001", MessageID: msgID})
	if err != nil || len(r3.Acked) != 1 || r3.Acked[0] != msgID {
		t.Fatalf("expected target session ack to succeed, err=%v res=%+v", err, r3)
	}
}

func TestPRGateWatcher_PollOnceRotatesCursorAcrossQuotaExhaustion(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 20, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var orderMu sync.Mutex
	var order []int
	exhaustFirst := true

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		prNum := 0
		for _, n := range []int{1, 2} {
			if strings.Contains(req.Query, "pullRequest(number: "+strconv.Itoa(n)+")") {
				prNum = n
				break
			}
		}
		orderMu.Lock()
		order = append(order, prNum)
		exhaust := exhaustFirst
		if exhaustFirst {
			exhaustFirst = false
		}
		orderMu.Unlock()

		nowMu.Lock()
		resetAt := curNow.Add(10 * time.Minute)
		nowMu.Unlock()
		rem := 4999
		if exhaust {
			rem = 0
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": rem, "resetAt": resetAt.Format(time.RFC3339)},
				"r0": map[string]any{
					"p0": map[string]any{"number": prNum, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  1,
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-rot", SessionID: "session-rot-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-rot", SessionID: "session-rot-0001"})

	// Cycle 1: polls PR #1, exhausts quota, stops before PR #2 -> nextPollKey = #2.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	orderMu.Lock()
	if len(order) != 1 || order[0] != 1 {
		t.Fatalf("expected Poll 1 order [1], got %v", order)
	}
	order = nil
	orderMu.Unlock()

	// Advance past quota reset window.
	nowMu.Lock()
	curNow = curNow.Add(11 * time.Minute)
	nowMu.Unlock()

	// Cycle 2: MUST start with PR #2, then wrap to PR #1!
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	orderMu.Lock()
	gotOrder := append([]int(nil), order...)
	orderMu.Unlock()
	if len(gotOrder) != 2 || gotOrder[0] != 2 || gotOrder[1] != 1 {
		t.Fatalf("expected recovery Poll 2 order [2 1], got %v", gotOrder)
	}
}

func TestPRGateWatcher_DiffChecksBidirectional(t *testing.T) {
	base := PRGateState{
		Repo:          "tree-db/treedb-repo-mcp",
		PR:            981,
		State:         "OPEN",
		HeadSHA:       "1111111111111111111111111111111111111111",
		RollupState:   "FAILURE",
		FailedChecks:  []string{"ci/lint", "ci/test"},
		PendingChecks: []string{"ci/bench"},
	}

	// Failed check recovered while aggregate rollup stays FAILURE.
	recovered := base
	recovered.FailedChecks = []string{"ci/test"}
	r1 := diffPRGateStates(base, recovered)
	if len(r1) != 1 || r1[0] != "failed_check_removed:ci/lint" {
		t.Fatalf("expected failed_check_removed:ci/lint, got %+v", r1)
	}

	// Pending check added while aggregate rollup stays unchanged.
	pendAdded := base
	pendAdded.PendingChecks = []string{"ci/bench", "ci/e2e"}
	r2 := diffPRGateStates(base, pendAdded)
	if len(r2) != 1 || r2[0] != "pending_check_added:ci/e2e" {
		t.Fatalf("expected pending_check_added:ci/e2e, got %+v", r2)
	}

	// Pending check removed while aggregate rollup stays unchanged.
	pendRemoved := base
	pendRemoved.PendingChecks = nil
	r3 := diffPRGateStates(base, pendRemoved)
	if len(r3) != 1 || r3[0] != "pending_check_removed:ci/bench" {
		t.Fatalf("expected pending_check_removed:ci/bench, got %+v", r3)
	}

	// Identical checks emit nothing.
	if r4 := diffPRGateStates(base, base); len(r4) != 0 {
		t.Fatalf("expected no transition on identical checks, got %+v", r4)
	}
}

func TestPRGateWatcher_RejectsOverlongSessionID(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	prefix := strings.Repeat("a", 120)
	sid1 := prefix + "1"
	sid2 := prefix + "2"

	for _, sid := range []string{sid1, sid2} {
		if _, err := w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 990, AgentID: "agent-len", SessionID: sid}); err == nil {
			t.Fatalf("expected Watch to reject 121-char session_id %q", sid)
		}
		if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 990, AgentID: "agent-len", SessionID: sid}); err == nil {
			t.Fatalf("expected Unwatch to reject 121-char session_id %q", sid)
		}
	}
}

func TestPRGateWatcher_RewatchDropsStaleQueuedTerminalRetry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered []string

	w := NewPRGateWatcher(svc, PRGateConfig{})
	w.sendNotifyFn = func(_ context.Context, sub PRGateSubscriber, _, _, _, _, _, body string) error {
		if shouldFail.Load() {
			return errors.New("transient store error")
		}
		delivered = append(delivered, sub.SessionID+":"+body)
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 991, AgentID: "agent-rw", SessionID: "session-rw-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 991, AgentID: "agent-rw", SessionID: "session-rw-0002"})

	now := time.Now().UTC()
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#991"]
	subs := []PRGateSubscriber{
		{AgentID: "agent-rw", SessionID: "session-rw-0001", ExpiresAt: now.Unix() + 3600},
		{AgentID: "agent-rw", SessionID: "session-rw-0002", ExpiresAt: now.Unix() + 3600},
	}
	items := w.makePendingItems(now, entry, []string{"state_changed:CLOSED"}, PRGateState{Repo: entry.repo, PR: 991, State: "CLOSED"}, subs, true)
	delete(w.watches, "tree-db/treedb-repo-mcp#991")
	w.mu.Unlock()

	// Both CLOSED deliveries fail -> queued as terminal retries.
	w.deliverImmediate(ctx, items)

	// Rewatch ONLY session-rw-0001 (e.g. PR reopened).
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 991, AgentID: "agent-rw", SessionID: "session-rw-0001"}); err != nil {
		t.Fatalf("rewatch: %v", err)
	}

	// Recovery flush: session-rw-0001 MUST NOT receive stale CLOSED, while session-rw-0002 still does.
	shouldFail.Store(false)
	w.flushPendingNotifications(ctx)
	if len(delivered) != 1 || !strings.HasPrefix(delivered[0], "session-rw-0002:") {
		t.Fatalf("expected only non-rewatched session-rw-0002 to receive stale CLOSED retry, got %+v", delivered)
	}
}

func TestPRGateWatcher_CommentsCacheStoresPageCapTruncation(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "3333333333333333333333333333333333333333"
	var batchHits atomic.Int32
	var pageHits atomic.Int32
	var curPage int

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before: $cursor") {
			pageHits.Add(1)
			curPage++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "cur-" + strconv.Itoa(curPage)},
								"nodes":    []map[string]any{},
							},
						},
					},
				},
			})
			return
		}
		batchHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     992,
						"state":      "OPEN",
						"headRefOid": head,
						"updatedAt":  "2026-12-20T09:25:00Z",
						"comments": map[string]any{
							"totalCount": 500,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "cur-0"},
							"nodes": []map[string]any{
								{
									"id":        "c-top",
									"author":    map[string]any{"login": "user"},
									"body":      "hello",
									"createdAt": "2026-12-20T09:24:00Z",
									"updatedAt": "2026-12-20T09:24:00Z",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 992, AgentID: "agent-cap", SessionID: "session-cap-0001"})

	// Poll 1: hits page cap (maxPRGateThreadPages-1 follow-up requests), caches with incomplete=true.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	wantPages := int32(maxPRGateThreadPages - 1)
	if batchHits.Load() != 1 || pageHits.Load() != wantPages {
		t.Fatalf("expected Poll 1 batch=1 page=%d, got batch=%d page=%d", wantPages, batchHits.Load(), pageHits.Load())
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 992)
	if st.Watch == nil || !st.Watch.LastState.CodexReviewStateIncomplete {
		t.Fatalf("expected CodexReviewStateIncomplete=true after page-cap truncation, got %+v", st.Watch)
	}

	// Poll 2 (unchanged): MUST skip rescanning while preserving CodexReviewStateIncomplete=true.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if batchHits.Load() != 2 || pageHits.Load() != wantPages {
		t.Fatalf("expected Poll 2 to reuse page-cap cache (batch=2, page=%d), got batch=%d page=%d", wantPages, batchHits.Load(), pageHits.Load())
	}
	st, _ = w.Status("tree-db/treedb-repo-mcp", 992)
	if st.Watch == nil || !st.Watch.LastState.CodexReviewStateIncomplete {
		t.Fatalf("expected CodexReviewStateIncomplete=true preserved on cached Poll 2, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_TokenFnNoEnvFallback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	t.Setenv("GITHUB_TOKEN", "ambient-env-token-must-not-be-used")
	t.Setenv("GH_TOKEN", "ambient-gh-token-must-not-be-used")

	var sawAuth atomic.Value
	sawAuth.Store("")
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		sawAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 993, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
				},
			},
		})
	}))
	defer ts.Close()

	var failTok atomic.Bool
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		HTTPClient: ts.Client(),
		TokenFn: func(context.Context) (string, error) {
			if failTok.Load() {
				return "", errors.New("app installation token error")
			}
			return "ghs_app_install_tok", nil
		},
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 993, AgentID: "agent-app", SessionID: "session-app-0001"})

	// 1. TokenFn succeeds -> uses installation token, NOT ambient env token.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	if got := sawAuth.Load().(string); got != "Bearer ghs_app_install_tok" {
		t.Fatalf("expected Authorization Bearer ghs_app_install_tok, got %q", got)
	}

	// 2. TokenFn fails -> returns error, makes 0 HTTP requests, NEVER falls back to env tokens.
	failTok.Store(true)
	if err := w.PollOnce(ctx); err == nil || !strings.Contains(err.Error(), "app installation token error") {
		t.Fatalf("expected TokenFn error propagated without env fallback, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected no HTTP request when TokenFn failed (1 hit total), got %d", hits.Load())
	}
}

func TestPRGateWatcher_InFlightTerminalRetryDroppedOnConcurrentRewatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 994, AgentID: "agent-inf", SessionID: "session-inf-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 994, AgentID: "agent-inf", SessionID: "session-inf-0002"})

	now := time.Now().UTC()
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#994"]
	subs := []PRGateSubscriber{
		{AgentID: "agent-inf", SessionID: "session-inf-0001", ExpiresAt: now.Unix() + 3600},
		{AgentID: "agent-inf", SessionID: "session-inf-0002", ExpiresAt: now.Unix() + 3600},
	}
	items := w.makePendingItems(now, entry, []string{"state_changed:CLOSED"}, PRGateState{Repo: entry.repo, PR: 994, State: "CLOSED"}, subs, true)
	for _, it := range items {
		w.enqueueRetryItemLocked(it)
	}
	delete(w.watches, "tree-db/treedb-repo-mcp#994")
	w.mu.Unlock()

	entered := make(chan struct{})
	release := make(chan struct{})
	var delivered []string
	var mu sync.Mutex
	w.sendNotifyFn = func(_ context.Context, sub PRGateSubscriber, _, _, _, _, _, _ string) error {
		if sub.SessionID == "session-inf-0002" {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-release
		}
		mu.Lock()
		delivered = append(delivered, sub.SessionID)
		mu.Unlock()
		return errors.New("transient error")
	}

	// Start flushPendingNotifications; it extracts both terminal items before releasing w.mu.
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.flushPendingNotifications(ctx)
	}()
	<-entered

	// Concurrent rewatch of session-inf-0001 creates a newer subGen while flush is in flight.
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 994, AgentID: "agent-inf", SessionID: "session-inf-0001"}); err != nil {
		t.Fatalf("rewatch: %v", err)
	}
	close(release)
	<-done

	w.mu.Lock()
	pk1 := prGatePendingKey{watchKey: "tree-db/treedb-repo-mcp#994", agentLower: "", sessionLower: "session-inf-0001", terminal: true}
	pk2 := prGatePendingKey{watchKey: "tree-db/treedb-repo-mcp#994", agentLower: "", sessionLower: "session-inf-0002", terminal: true}
	_, has1 := w.pendingByKey[pk1]
	_, has2 := w.pendingByKey[pk2]
	w.mu.Unlock()
	if has1 {
		t.Fatalf("expected stale terminal retry for rewatched session-inf-0001 dropped, still queued")
	}
	if !has2 {
		t.Fatalf("expected terminal retry for non-rewatched session-inf-0002 retained")
	}
}

func TestPRGateWatcher_UnwatchSessionlessDoesNotRemoveCanonicalSiblings(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 995, AgentID: "agent-mix"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 995, AgentID: "agent-mix", SessionID: "session-mix-0001"})

	// Sessionless unwatch (AllSessions=false) removes ONLY the sessionless subscription.
	u1, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 995, AgentID: "agent-mix"})
	if err != nil || !u1.Removed || u1.Remaining != 1 || u1.WatchExpired {
		t.Fatalf("expected only sessionless sub removed (remaining=1), got err=%v res=%+v", err, u1)
	}
	// AllSessions=true removes remaining canonical-session subscription(s).
	u2, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 995, AgentID: "agent-mix", AllSessions: true})
	if err != nil || !u2.Removed || u2.Remaining != 0 || !u2.WatchExpired {
		t.Fatalf("expected AllSessions unwatch to remove remaining sub, got err=%v res=%+v", err, u2)
	}
}

func TestPRGateWatcher_DuplicateAliasesSharingSessionReceiveOneNotification(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var unresolved atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		nodes := []map[string]any{}
		if unresolved.Load() > 0 {
			nodes = append(nodes, map[string]any{"isResolved": false})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     996,
						"state":      "OPEN",
						"headRefOid": "1111111111111111111111111111111111111111",
						"reviewThreads": map[string]any{
							"totalCount": len(nodes),
							"nodes":      nodes,
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var sent atomic.Int32
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		sent.Add(1)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 996, AgentID: "alias-one", SessionID: "session-dup-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 996, AgentID: "alias-two", SessionID: "session-dup-0001"})

	// Poll 1 establishes baseline; Poll 2 triggers transition -> exactly 1 notification.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	unresolved.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if sent.Load() != 1 {
		t.Fatalf("expected 1 deduplicated notification for two aliases sharing one canonical session, got %d", sent.Load())
	}
}

func TestPRGateWatcher_OversizedSplitRightSkippedSetsNextPollKey(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 35, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	hugeBody := strings.Repeat("X", maxPRGateRespBytes+512)
	var orderMu sync.Mutex
	var pollOrder []string
	var phase atomic.Int32 // 1 = initial oversized split, 2 = recovery

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		count := strings.Count(req.Query, ": pullRequest(number:")
		w.Header().Set("Content-Type", "application/json")
		if count == 2 && phase.Load() == 1 {
			_, _ = w.Write([]byte(hugeBody))
			return
		}
		prNum := 1
		if strings.Contains(req.Query, "pullRequest(number: 2)") {
			prNum = 2
		}
		orderMu.Lock()
		pollOrder = append(pollOrder, strconv.Itoa(prNum))
		orderMu.Unlock()

		nowMu.Lock()
		resetAt := curNow.Add(10 * time.Minute)
		nowMu.Unlock()
		rem := 4999
		if phase.Load() == 1 && prNum == 1 {
			rem = 0 // left child exhausts quota so right child (PR #2) is skipped
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": rem, "resetAt": resetAt.Format(time.RFC3339)},
				"r0": map[string]any{
					"p0": map[string]any{"number": prNum, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  10,
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-spl", SessionID: "session-spl-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-spl", SessionID: "session-spl-0001"})

	phase.Store(1)
	_ = w.PollOnce(ctx)
	w.mu.Lock()
	nextKey := w.nextPollKey
	w.mu.Unlock()
	if nextKey != "tree-db/treedb-repo-mcp#2" {
		t.Fatalf("expected nextPollKey set to skipped right child #2, got %q", nextKey)
	}

	// Advance past quota reset and use ChunkSize=1 in recovery to observe exact start order.
	nowMu.Lock()
	curNow = curNow.Add(11 * time.Minute)
	nowMu.Unlock()
	orderMu.Lock()
	pollOrder = nil
	orderMu.Unlock()
	w.Configure(PRGateConfig{ChunkSize: 1})
	phase.Store(2)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	orderMu.Lock()
	got := append([]string(nil), pollOrder...)
	orderMu.Unlock()
	if len(got) != 2 || got[0] != "2" || got[1] != "1" {
		t.Fatalf("expected recovery poll to start at skipped right child [2 1], got %v", got)
	}
}

func TestPRGateWatcher_PaginationQuotaStopSetsNextPollKey(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 43, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var orderMu sync.Mutex
	var order []int
	var phase atomic.Int32
	phase.Store(1)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		nowMu.Lock()
		resetAt := curNow.Add(10 * time.Minute)
		nowMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "after: $cursor") {
			// PR #1 continuation exhausts quota so PR #2 pagination is skipped.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"limit": 5000, "remaining": 0, "resetAt": resetAt.Format(time.RFC3339)},
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"reviewThreads": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
								"nodes":    []map[string]any{},
							},
						},
					},
				},
			})
			return
		}
		if phase.Load() == 2 {
			prNum := 1
			if strings.Contains(req.Query, "pullRequest(number: 2)") {
				prNum = 2
			}
			orderMu.Lock()
			order = append(order, prNum)
			orderMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": resetAt.Format(time.RFC3339)},
					"r0": map[string]any{
						"p0": map[string]any{"number": prNum, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
					},
				},
			})
			return
		}
		// Phase 1 batch: both PR #1 and PR #2 have paginated reviewThreads.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": resetAt.Format(time.RFC3339)},
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1,
						"state":      "OPEN",
						"headRefOid": "1111111111111111111111111111111111111111",
						"reviewThreads": map[string]any{
							"totalCount": 101,
							"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "c1"},
							"nodes":      []map[string]any{},
						},
					},
					"p1": map[string]any{
						"number":     2,
						"state":      "OPEN",
						"headRefOid": "2222222222222222222222222222222222222222",
						"reviewThreads": map[string]any{
							"totalCount": 101,
							"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "c2"},
							"nodes":      []map[string]any{},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  10,
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-pg", SessionID: "session-pg-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-pg", SessionID: "session-pg-0001"})

	_ = w.PollOnce(ctx)
	w.mu.Lock()
	nextKey := w.nextPollKey
	w.mu.Unlock()
	if nextKey != "tree-db/treedb-repo-mcp#2" {
		t.Fatalf("expected nextPollKey set to skipped paginated PR #2, got %q", nextKey)
	}

	nowMu.Lock()
	curNow = curNow.Add(11 * time.Minute)
	nowMu.Unlock()
	phase.Store(2)
	w.Configure(PRGateConfig{ChunkSize: 1})
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	orderMu.Lock()
	got := append([]int(nil), order...)
	orderMu.Unlock()
	if len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Fatalf("expected recovery poll order [2 1], got %v", got)
	}
}

func TestPRGateWatcher_SharedSessionRetrySurvivesOriginatingAliasUnwatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			return errors.New("transient notify failure")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 997, AgentID: "alias-a", SessionID: "session-shared-0001", TTLSec: 600})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 997, AgentID: "alias-b", SessionID: "session-shared-0001", TTLSec: 3600})

	now := time.Now().UTC()
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#997"]
	subs := []PRGateSubscriber{
		{AgentID: "alias-a", SessionID: "session-shared-0001", ExpiresAt: now.Unix() + 600},
		{AgentID: "alias-b", SessionID: "session-shared-0001", ExpiresAt: now.Unix() + 3600},
	}
	items := w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 997, State: "OPEN", RollupState: "FAILURE"}, subs, false)
	w.mu.Unlock()
	if len(items) != 1 || items[0].expiresAt != now.Unix()+3600 {
		t.Fatalf("expected 1 deduplicated item with max expiresAt (+3600), got %+v", items)
	}

	// Attempt 1 fails -> queued.
	w.deliverImmediate(ctx, items)

	// Originating alias-a unwatches while alias-b still shares session-shared-0001.
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 997, AgentID: "alias-a", SessionID: "session-shared-0001"}); err != nil {
		t.Fatalf("Unwatch alias-a: %v", err)
	}

	// Recovery flush MUST still deliver to session-shared-0001 via alias-b!
	shouldFail.Store(false)
	w.flushPendingNotifications(ctx)
	if delivered.Load() != 1 {
		t.Fatalf("expected retry delivered via remaining alias-b sharing session, got %d", delivered.Load())
	}
}

func TestPRGateWatcher_PrimaryGraphQLExhaustionDoesNotBlockQuotaGovernor(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 48, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	gov := &fakeQuotaObserver{nowFn: nowFn}
	var secondary atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !secondary.Load() {
			// Primary GraphQL exhaustion (403 + X-RateLimit-Remaining: 0, no Retry-After / secondary msg).
			w.Header().Set("X-RateLimit-Resource", "graphql")
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(curNow.Add(15*time.Minute).Unix(), 10))
			http.Error(w, "API rate limit already exceeded for user", http.StatusForbidden)
			return
		}
		// Secondary/abuse limit MUST notify shared governor.
		w.Header().Set("Retry-After", "60")
		http.Error(w, "You have exceeded a secondary rate limit.", http.StatusForbidden)
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      ts.URL + "/graphql",
		Token:         "test-token",
		HTTPClient:    ts.Client(),
		QuotaObserver: gov,
		NowFn:         nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 998, AgentID: "agent-pri", SessionID: "session-pri-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error on primary GraphQL exhaustion")
	}
	gov.mu.Lock()
	callsAfterPrimary := gov.observedCalls
	gov.mu.Unlock()
	if callsAfterPrimary != 0 {
		t.Fatalf("expected primary GraphQL exhaustion NOT forwarded to shared REST quota governor, got %d calls", callsAfterPrimary)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 998)
	if st.ThrottleState != "rate_limited" {
		t.Fatalf("expected PRGateWatcher itself rate_limited, got %+v", st)
	}

	// Advance past primary reset; secondary limit MUST notify shared governor.
	nowMu.Lock()
	curNow = curNow.Add(16 * time.Minute)
	nowMu.Unlock()
	secondary.Store(true)
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected error on secondary rate limit")
	}
	gov.mu.Lock()
	callsAfterSecondary := gov.observedCalls
	gov.mu.Unlock()
	if callsAfterSecondary != 1 {
		t.Fatalf("expected secondary rate limit forwarded to shared quota governor (1 call), got %d", callsAfterSecondary)
	}
}

func TestPRGateWatcher_ExpiredSharedSessionRetryNotRevivedByNewWatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 48, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			return errors.New("transient notify failure")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 999, AgentID: "alias-a", SessionID: "session-ep-0001", TTLSec: 60})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#999"]
	sub := PRGateSubscriber{AgentID: "alias-a", SessionID: "session-ep-0001", ExpiresAt: curNow.Unix() + 60}
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 999, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{sub}, false)
	w.mu.Unlock()

	// Delivery fails -> queued with expiresAt = t0+60 and epoch 1.
	w.deliverImmediate(ctx, items)

	// Advance past alias-a expiry, then alias-b registers a fresh watch (epoch 2).
	nowMu.Lock()
	curNow = curNow.Add(61 * time.Second)
	nowMu.Unlock()
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 999, AgentID: "alias-b", SessionID: "session-ep-0001", TTLSec: 3600}); err != nil {
		t.Fatalf("Watch alias-b: %v", err)
	}

	// Recovery flush MUST drop alias-a's expired retry instead of reviving it under alias-b.
	shouldFail.Store(false)
	w.flushPendingNotifications(ctx)
	if delivered.Load() != 0 {
		t.Fatalf("expected expired shared-session retry dropped without revival, got %d deliveries", delivered.Load())
	}
}

func TestPRGateWatcher_SiblingAliasRenewalExtendsQueuedRetry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 55, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			return errors.New("transient notify failure")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1001, AgentID: "alias-a", SessionID: "session-sibren-0001", TTLSec: 60})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1001, AgentID: "alias-b", SessionID: "session-sibren-0001", TTLSec: 60})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1001"]
	subs := []PRGateSubscriber{
		{AgentID: "alias-a", SessionID: "session-sibren-0001", ExpiresAt: curNow.Unix() + 60},
		{AgentID: "alias-b", SessionID: "session-sibren-0001", ExpiresAt: curNow.Unix() + 60},
	}
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 1001, State: "OPEN", RollupState: "FAILURE"}, subs, false)
	w.mu.Unlock()

	w.deliverImmediate(ctx, items)

	// Renew sibling alias-b with a much longer TTL (3600s) before alias-a's original 60s TTL expires.
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1001, AgentID: "alias-b", SessionID: "session-sibren-0001", TTLSec: 3600}); err != nil {
		t.Fatalf("Watch alias-b renew: %v", err)
	}

	// Advance past alias-a's original 60s TTL; queued retry MUST still deliver via renewed alias-b.
	shouldFail.Store(false)
	nowMu.Lock()
	curNow = curNow.Add(120 * time.Second)
	nowMu.Unlock()

	w.flushPendingNotifications(ctx)
	if delivered.Load() != 1 {
		t.Fatalf("expected queued retry extended by sibling alias-b renewal to deliver, got %d", delivered.Load())
	}
}

func TestPRGateWatcher_LeaseSessionlessDoesNotInheritPinnedUnreadCount(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	sub, unsub, err := svc.SubscribeMessages("lease-inh", "watch", "session-inh-0001", "", "")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	acq, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource:  "res:inh",
		Repo:      "tree-db/treedb-repo-mcp",
		AgentID:   "lease-inh",
		SessionID: "session-inh-0001",
		TTLSec:    300,
	})
	if err != nil || !acq.Acquired {
		t.Fatalf("AcquireLease: err=%v res=%+v", err, acq)
	}

	if err := svc.sendPRGateMessage(ctx, "lease-inh", "session-inh-0001", "tree-db/treedb-repo-mcp", "pr:1002", "pr-gate:1002", "normal", "subj", `{"event":"pr_gate_update"}`); err != nil {
		t.Fatalf("sendPRGateMessage: %v", err)
	}

	// Sessionless AcquireLease renewal MUST NOT inherit HolderSessionID's pinned unread count.
	ren, err := svc.AcquireLease(ctx, AcquireLeaseInput{
		Resource: "res:inh",
		Repo:     "tree-db/treedb-repo-mcp",
		AgentID:  "lease-inh",
		TTLSec:   300,
	})
	if err != nil || !ren.Renewed {
		t.Fatalf("AcquireLease renew: err=%v res=%+v", err, ren)
	}
	if ren.UnreadMessages != 0 {
		t.Fatalf("expected sessionless AcquireLease renewal UnreadMessages=0, got %d", ren.UnreadMessages)
	}

	// Sessionless HeartbeatLease MUST NOT inherit HolderSessionID's pinned unread count.
	hb, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		Resource: "res:inh",
		AgentID:  "lease-inh",
		TTLSec:   300,
	})
	if err != nil || !hb.Renewed {
		t.Fatalf("HeartbeatLease: err=%v res=%+v", err, hb)
	}
	if hb.UnreadMessages != 0 {
		t.Fatalf("expected sessionless HeartbeatLease UnreadMessages=0, got %d", hb.UnreadMessages)
	}

	// Explicit matching session MUST still see the pinned unread message.
	hbExp, err := svc.HeartbeatLease(ctx, HeartbeatLeaseInput{
		Resource:  "res:inh",
		AgentID:   "lease-inh",
		SessionID: "session-inh-0001",
		TTLSec:    300,
	})
	if err != nil || !hbExp.Renewed {
		t.Fatalf("HeartbeatLease explicit: err=%v res=%+v", err, hbExp)
	}
	if hbExp.UnreadMessages != 1 {
		t.Fatalf("expected explicit session HeartbeatLease UnreadMessages=1, got %d", hbExp.UnreadMessages)
	}
}

func TestPRGateWatcher_NewSiblingAliasJoinsExtendsQueuedRetry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 58, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			return errors.New("transient notify failure")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1003, AgentID: "alias-a", SessionID: "session-join-0001", TTLSec: 60})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1003"]
	subA := PRGateSubscriber{AgentID: "alias-a", SessionID: "session-join-0001", ExpiresAt: curNow.Unix() + 60}
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 1003, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subA}, false)
	w.mu.Unlock()

	w.deliverImmediate(ctx, items)

	// Brand-new alias-b joins the active session with a longer TTL before alias-a expires.
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1003, AgentID: "alias-b", SessionID: "session-join-0001", TTLSec: 3600}); err != nil {
		t.Fatalf("Watch alias-b join: %v", err)
	}

	// Advance past alias-a's original 60s TTL; retry MUST still deliver via alias-b.
	shouldFail.Store(false)
	nowMu.Lock()
	curNow = curNow.Add(120 * time.Second)
	nowMu.Unlock()

	w.flushPendingNotifications(ctx)
	if delivered.Load() != 1 {
		t.Fatalf("expected queued retry extended when new sibling alias-b joined, got %d", delivered.Load())
	}
}

func TestPRGateWatcher_ChunkSize1Target0PaginationQuotaAdvancesToNextWatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 9, 58, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var orderMu sync.Mutex
	var order []int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		prNum := 1
		if strings.Contains(req.Query, "pullRequest(number: 2)") {
			prNum = 2
		}
		orderMu.Lock()
		order = append(order, prNum)
		orderMu.Unlock()

		nowMu.Lock()
		resetAt := curNow.Add(10 * time.Minute)
		nowMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// Exhaust quota on the very first request; PR #1 needs pagination so it cannot complete in 1 req.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": 0, "resetAt": resetAt.Format(time.RFC3339)},
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     prNum,
						"state":      "OPEN",
						"headRefOid": "1111111111111111111111111111111111111111",
						"reviewThreads": map[string]any{
							"totalCount": 101,
							"pageInfo":   map[string]any{"hasNextPage": prNum == 1, "endCursor": "c1"},
							"nodes":      []map[string]any{},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  1,
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-st", SessionID: "session-st-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-st", SessionID: "session-st-0001"})

	// Cycle 1: PR #1 exhausts quota before pagination -> nextPollKey MUST advance to PR #2!
	_ = w.PollOnce(ctx)
	w.mu.Lock()
	nextKey := w.nextPollKey
	w.mu.Unlock()
	if nextKey != "tree-db/treedb-repo-mcp#2" {
		t.Fatalf("expected nextPollKey advanced past starved PR #1 to PR #2, got %q", nextKey)
	}

	// Cycle 2: PR #2 gets polled instead of starving forever behind PR #1.
	nowMu.Lock()
	curNow = curNow.Add(11 * time.Minute)
	nowMu.Unlock()
	orderMu.Lock()
	order = nil
	orderMu.Unlock()
	_ = w.PollOnce(ctx)
	orderMu.Lock()
	got := append([]int(nil), order...)
	orderMu.Unlock()
	if len(got) == 0 || got[0] != 2 {
		t.Fatalf("expected recovery cycle to poll PR #2 first, got %v", got)
	}
}

func TestPRGateWatcher_Chunk2RateLimitResumesAtChunk2(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 10, 2, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var orderMu sync.Mutex
	var order []int
	var rateLimitPR2 atomic.Bool
	rateLimitPR2.Store(true)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		prNum := 1
		if strings.Contains(req.Query, "pullRequest(number: 2)") {
			prNum = 2
		}
		orderMu.Lock()
		order = append(order, prNum)
		orderMu.Unlock()

		if prNum == 2 && rateLimitPR2.Load() {
			rateLimitPR2.Store(false)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "secondary rate limit", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": prNum, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		ChunkSize:  1,
		NowFn:      nowFn,
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1, AgentID: "agent-c2", SessionID: "session-c2-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 2, AgentID: "agent-c2", SessionID: "session-c2-0001"})

	// Cycle 1: chunk 1 (PR #1) succeeds; chunk 2 (PR #2) hits 429 -> nextPollKey MUST be PR #2.
	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected 429 error on chunk 2")
	}
	w.mu.Lock()
	nextKey := w.nextPollKey
	w.mu.Unlock()
	if nextKey != "tree-db/treedb-repo-mcp#2" {
		t.Fatalf("expected nextPollKey set to rate-limited chunk 2 (#2), got %q", nextKey)
	}

	// Recovery cycle: starts at PR #2, then wraps to PR #1.
	nowMu.Lock()
	curNow = curNow.Add(65 * time.Second)
	nowMu.Unlock()
	orderMu.Lock()
	order = nil
	orderMu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	orderMu.Lock()
	got := append([]int(nil), order...)
	orderMu.Unlock()
	if len(got) != 2 || got[0] != 2 || got[1] != 1 {
		t.Fatalf("expected recovery poll order [2 1], got %v", got)
	}
}

func TestPRGateWatcher_ExistingOpenWatchNotifiesMergedDespiteCommentPaginationFailure(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var merged atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before: $cursor") {
			http.Error(w, "comments backend boom", http.StatusInternalServerError)
			return
		}
		if !merged.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{"number": 1010, "state": "OPEN", "headRefOid": "1111111111111111111111111111111111111111"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1010,
						"state":      "MERGED",
						"headRefOid": "1111111111111111111111111111111111111111",
						"comments": map[string]any{
							"totalCount": 50,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "c-prev"},
							"nodes":      []any{},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1010, AgentID: "agent-mf", SessionID: "session-mf-0001"})

	// Poll 1: establishes OPEN baseline.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	// Poll 2: PR is MERGED, comment pagination fails -> MUST still notify MERGED with CodexReviewStateIncomplete=true!
	merged.Store(true)
	_ = w.PollOnce(ctx)
	if !strings.Contains(gotBody, "state_changed:MERGED") || !strings.Contains(gotBody, `"codex_review_state_incomplete":true`) {
		t.Fatalf("expected MERGED notification with codex_review_state_incomplete=true, got %q", gotBody)
	}
	if w.List("").Count != 0 {
		t.Fatalf("expected watch deleted after terminal MERGED notification, got %d", w.List("").Count)
	}
}

func TestPRGateWatcher_InFlightDeliveryRenewalExtendsRetryTTL(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 10, 8, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var delivered atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{NowFn: nowFn})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if shouldFail.Load() {
			select {
			case <-entered:
			default:
				close(entered)
			}
			<-release
			return errors.New("transient notify failure")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1011, AgentID: "agent-ir", SessionID: "session-ir-0001", TTLSec: 60})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1011"]
	sub := PRGateSubscriber{AgentID: "agent-ir", SessionID: "session-ir-0001", ExpiresAt: curNow.Unix() + 60}
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 1011, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{sub}, false)
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.deliverImmediate(ctx, items)
	}()
	<-entered

	// Renew watch TTL to 3600s while delivery is in flight; original 60s expires before failure returns!
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1011, AgentID: "agent-ir", SessionID: "session-ir-0001", TTLSec: 3600}); err != nil {
		t.Fatalf("Watch renew: %v", err)
	}
	nowMu.Lock()
	curNow = curNow.Add(61 * time.Second)
	nowMu.Unlock()
	close(release)
	<-done

	// enqueueRetryItemLocked MUST reconcile expiresAt against the renewed 3600s sub and retain the retry!
	shouldFail.Store(false)
	w.flushPendingNotifications(ctx)
	if delivered.Load() != 1 {
		t.Fatalf("expected retry preserved by in-flight Watch renewal to deliver, got %d", delivered.Load())
	}
}

func TestPRGateWatcher_MergedWithFieldLevelReviewThreadsErrorPreservesCountAndFlagsIncomplete(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var merged atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !merged.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1012,
							"state":      "OPEN",
							"headRefOid": "1111111111111111111111111111111111111111",
							"reviewThreads": map[string]any{
								"totalCount": 2,
								"nodes":      []map[string]any{{"isResolved": false}, {"isResolved": false}},
							},
						},
					},
				},
			})
			return
		}
		// Poll 2: PR is MERGED, but reviewThreads returned a field-level GraphQL error with empty nodes.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "reviewThreads temporarily failed", "path": []string{"r0", "p0", "reviewThreads"}},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":        1012,
						"state":         "MERGED",
						"headRefOid":    "1111111111111111111111111111111111111111",
						"reviewThreads": nil,
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1012, AgentID: "agent-fl", SessionID: "session-fl-0001"})

	// Poll 1: establishes OPEN baseline with 2 unresolved threads.
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	// Poll 2: MERGED with field-level reviewThreads error -> MUST emit MERGED with unresolved_threads_incomplete=true,
	// unresolved_threads=2, and NO bogus unresolved_threads_changed:2->0.
	merged.Store(true)
	_ = w.PollOnce(ctx)
	if !strings.Contains(gotBody, "state_changed:MERGED") {
		t.Fatalf("expected state_changed:MERGED, got %q", gotBody)
	}
	if !strings.Contains(gotBody, `"unresolved_threads_incomplete":true`) {
		t.Fatalf("expected unresolved_threads_incomplete=true, got %q", gotBody)
	}
	if strings.Contains(gotBody, "unresolved_threads_changed:2->0") {
		t.Fatalf("must not emit bogus unresolved_threads_changed:2->0, got %q", gotBody)
	}
	if !strings.Contains(gotBody, `"unresolved_threads":2`) {
		t.Fatalf("expected preserved unresolved_threads=2, got %q", gotBody)
	}
}

func TestPRGateWatcher_NonterminalHeadChangeNotifiesDespiteIsolatedFieldError(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	headA := "1111111111111111111111111111111111111111"
	headB := "2222222222222222222222222222222222222222"
	var advanced atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !advanced.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1013,
							"state":      "OPEN",
							"headRefOid": headA,
							"reviewThreads": map[string]any{
								"totalCount": 1,
								"nodes":      []map[string]any{{"isResolved": false}},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "reviewThreads timeout", "path": []string{"r0", "p0", "reviewThreads"}},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":        1013,
						"state":         "OPEN",
						"headRefOid":    headB,
						"reviewThreads": nil,
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1013, AgentID: "agent-ntf", SessionID: "session-ntf-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	advanced.Store(true)
	_ = w.PollOnce(ctx)

	if !strings.Contains(gotBody, "head_sha_changed") || !strings.Contains(gotBody, `"unresolved_threads_incomplete":true`) {
		t.Fatalf("expected head_sha_changed notification with unresolved_threads_incomplete=true, got %q", gotBody)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1013)
	if st.Watch == nil || st.Watch.LastError == "" {
		t.Fatalf("expected watch last_error retained on partial error, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_IncompleteCommitsOnNewHeadDoesNotInheritOldChecks(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	headA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var mergedB atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !mergedB.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1014,
							"state":      "OPEN",
							"headRefOid": headA,
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": headA,
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []map[string]any{
														{"__typename": "CheckRun", "name": "ci/old-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Poll 2: PR is MERGED on new headB with failing commits field.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "commits timeout", "path": []string{"r0", "p0", "commits"}},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1014,
						"state":      "MERGED",
						"headRefOid": headB,
						"commits":    nil,
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1014, AgentID: "agent-chk", SessionID: "session-chk-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	mergedB.Store(true)
	_ = w.PollOnce(ctx)

	if !strings.Contains(gotBody, "state_changed:MERGED") || !strings.Contains(gotBody, `"checks_incomplete":true`) {
		t.Fatalf("expected MERGED with checks_incomplete=true, got %q", gotBody)
	}
	var payload struct {
		State PRGateState `json:"state"`
	}
	if err := json.Unmarshal([]byte(gotBody), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v (%s)", err, gotBody)
	}
	if payload.State.HeadSHA != headB || payload.State.RollupState != "NONE" || len(payload.State.FailedChecks) != 0 || len(payload.State.PendingChecks) != 0 || !payload.State.ChecksIncomplete {
		t.Fatalf("must NOT inherit headA's failed check/rollup onto headB state, got %+v", payload.State)
	}
}

func TestPRGateWatcher_PartialChecksPageUnionsPriorSameHeadChecks(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "cccccccccccccccccccccccccccccccccccccccc"
	var partial atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "after: $cursor") {
			http.Error(w, "check page 2 boom", http.StatusInternalServerError)
			return
		}
		if !partial.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1015,
							"state":      "OPEN",
							"headRefOid": head,
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": head,
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []map[string]any{
														{"__typename": "CheckRun", "name": "ci/known-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Poll 2: page 1 has a pending check (ci/new-pend), page 2 fails where ci/known-fail lived.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1015,
						"state":      "OPEN",
						"headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "PENDING",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "ck-1"},
												"nodes": []map[string]any{
													{"__typename": "CheckRun", "name": "ci/new-pend", "status": "IN_PROGRESS", "conclusion": ""},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1015, AgentID: "agent-un", SessionID: "session-un-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	partial.Store(true)
	_ = w.PollOnce(ctx)

	if strings.Contains(gotBody, "failed_check_removed") {
		t.Fatalf("must NOT emit false failed_check_removed on partial check page failure, got %q", gotBody)
	}
	if !strings.Contains(gotBody, "pending_check_added:ci/new-pend") || !strings.Contains(gotBody, `"ci/known-fail"`) || !strings.Contains(gotBody, `"checks_incomplete":true`) {
		t.Fatalf("expected unioned checks with ci/known-fail + ci/new-pend and checks_incomplete=true, got %q", gotBody)
	}
}

func TestPRGateWatcher_EarlierCommentMarkerAppliedDespiteLaterPageError(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "dddddddddddddddddddddddddddddddddddddddd"
	var call atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before: $cursor") {
			if call.Add(1) == 1 {
				// Earlier page 1 contains valid findings marker and indicates another earlier page.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequest": map[string]any{
								"comments": map[string]any{
									"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "cur-2"},
									"nodes": []map[string]any{
										{
											"id":        "c-f",
											"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
											"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`,
											"createdAt": "2026-12-20T10:00:00Z",
											"updatedAt": "2026-12-20T10:00:00Z",
										},
									},
								},
							},
						},
					},
				})
				return
			}
			// Earlier page 2 fails.
			http.Error(w, "comments page 2 boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1016,
						"state":      "OPEN",
						"headRefOid": head,
						"comments": map[string]any{
							"totalCount": 90,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "cur-1"},
							"nodes":      []any{},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1016, AgentID: "agent-cm", SessionID: "session-cm-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatal("expected partial error when comment page 2 failed")
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1016)
	if st.Watch == nil || st.Watch.LastState == nil || st.Watch.LastState.CodexReviewState != "findings" || !st.Watch.LastState.CodexReviewStateIncomplete {
		t.Fatalf("expected findings marker preserved alongside codex_review_state_incomplete=true, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_SuccessRollupPreservedOnFieldErrorWithEmptyChecks(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	var errPoll atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if errPoll.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{
					{"message": "commits transient error", "path": []string{"r0", "p0", "commits"}},
				},
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1017,
							"state":      "MERGED",
							"headRefOid": head,
							"commits":    nil,
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1017,
						"state":      "OPEN",
						"headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "SUCCESS",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
												"nodes":    []any{},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1017, AgentID: "agent-sr", SessionID: "session-sr-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	errPoll.Store(true)
	_ = w.PollOnce(ctx)

	if strings.Contains(gotBody, "rollup_changed:") {
		t.Fatalf("must NOT emit spurious rollup_changed when preserving same-head SUCCESS rollup, got %q", gotBody)
	}
	if !strings.Contains(gotBody, `"rollup_state":"SUCCESS"`) || !strings.Contains(gotBody, `"checks_incomplete":true`) {
		t.Fatalf("expected SUCCESS rollup preserved with checks_incomplete=true, got %q", gotBody)
	}
}

func TestPRGateWatcher_HeadChangeNotifiesWhenAll3ConnectionsIncomplete(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	headA := "1111111111111111111111111111111111111111"
	headB := "2222222222222222222222222222222222222222"
	var advanced atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !advanced.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{"number": 1020, "state": "OPEN", "headRefOid": headA},
					},
				},
			})
			return
		}
		// Head changed to headB, and ALL 3 connections errored.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "node field errors", "path": []string{"r0", "p0"}},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 1020, "state": "OPEN", "headRefOid": headB},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1020, AgentID: "agent-a3", SessionID: "session-a3-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	advanced.Store(true)
	_ = w.PollOnce(ctx)

	if !strings.Contains(gotBody, "head_sha_changed") ||
		!strings.Contains(gotBody, `"unresolved_threads_incomplete":true`) ||
		!strings.Contains(gotBody, `"checks_incomplete":true`) ||
		!strings.Contains(gotBody, `"codex_review_state_incomplete":true`) {
		t.Fatalf("expected head_sha_changed with all 3 incomplete flags, got %q", gotBody)
	}
}

func TestPRGateWatcher_PartialThreadsPageNeverDecreasesCount(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "3333333333333333333333333333333333333333"
	var partial atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "after: $cursor") {
			http.Error(w, "threads page 2 boom", http.StatusInternalServerError)
			return
		}
		if !partial.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1021,
							"state":      "OPEN",
							"headRefOid": head,
							"reviewThreads": map[string]any{
								"totalCount": 5,
								"nodes":      []map[string]any{{"isResolved": false}, {"isResolved": false}, {"isResolved": false}, {"isResolved": false}, {"isResolved": false}},
							},
						},
					},
				},
			})
			return
		}
		// Partial page 1 reports 2 unresolved threads; page 2 fails.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":           1021,
						"state":            "OPEN",
						"headRefOid":       head,
						"mergeStateStatus": "BLOCKED",
						"reviewThreads": map[string]any{
							"totalCount": 5,
							"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "t-1"},
							"nodes":      []map[string]any{{"isResolved": false}, {"isResolved": false}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1021, AgentID: "agent-td", SessionID: "session-td-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	partial.Store(true)
	_ = w.PollOnce(ctx)

	if strings.Contains(gotBody, "5->2") {
		t.Fatalf("must NOT emit bogus unresolved_threads_changed:5->2 on partial page, got %q", gotBody)
	}
	if !strings.Contains(gotBody, `"unresolved_threads":5`) || !strings.Contains(gotBody, `"unresolved_threads_incomplete":true`) {
		t.Fatalf("expected unresolved_threads=5 preserved with incomplete=true, got %q", gotBody)
	}
}

func TestPRGateWatcher_CheckContextsBuffersPagesAndExcludesHeadMismatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	headA := "4444444444444444444444444444444444444444"
	headOther := "5555555555555555555555555555555555555555"

	t.Run("page2_kept_when_page3_fails", func(t *testing.T) {
		var pageCall atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(raw, &req)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(req.Query, "after: $cursor") {
				if pageCall.Add(1) == 1 {
					// Page 2 matches headA and adds ci/page2-fail.
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"pullRequest": map[string]any{
									"commits": map[string]any{
										"nodes": []map[string]any{
											{
												"commit": map[string]any{
													"oid": headA,
													"statusCheckRollup": map[string]any{
														"contexts": map[string]any{
															"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-2"},
															"nodes": []map[string]any{
																{"__typename": "CheckRun", "name": "ci/page2-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
															},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					})
					return
				}
				// Page 3 fails.
				http.Error(w, "page 3 boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1022,
							"state":      "OPEN",
							"headRefOid": headA,
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": headA,
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-1"},
													"nodes":    []any{},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
		}))
		defer ts.Close()

		w := NewPRGateWatcher(svc, PRGateConfig{
			Endpoint:   ts.URL + "/graphql",
			Token:      "test-token",
			HTTPClient: ts.Client(),
		})
		ctx := context.Background()
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1022, AgentID: "agent-cp", SessionID: "session-cp-0001"})
		_ = w.PollOnce(ctx)
		st, _ := w.Status("tree-db/treedb-repo-mcp", 1022)
		if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.ChecksIncomplete {
			t.Fatalf("expected checks_incomplete=true, got %+v", st.Watch)
		}
		if len(st.Watch.LastState.FailedChecks) != 1 || st.Watch.LastState.FailedChecks[0] != "ci/page2-fail" {
			t.Fatalf("expected page 2 failure ci/page2-fail materialized before page 3 error, got %+v", st.Watch.LastState.FailedChecks)
		}
	})

	t.Run("mismatched_head_page_excluded", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(raw, &req)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(req.Query, "after: $cursor") {
				// Page 2 belongs to headOther -> MUST be discarded before merging!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequest": map[string]any{
								"commits": map[string]any{
									"nodes": []map[string]any{
										{
											"commit": map[string]any{
												"oid": headOther,
												"statusCheckRollup": map[string]any{
													"contexts": map[string]any{
														"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
														"nodes": []map[string]any{
															{"__typename": "CheckRun", "name": "ci/wrong-head-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1023,
							"state":      "OPEN",
							"headRefOid": headA,
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": headA,
											"statusCheckRollup": map[string]any{
												"state": "PENDING",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-1"},
													"nodes":    []any{},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
		}))
		defer ts.Close()

		w := NewPRGateWatcher(svc, PRGateConfig{
			Endpoint:   ts.URL + "/graphql",
			Token:      "test-token",
			HTTPClient: ts.Client(),
		})
		ctx := context.Background()
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1023, AgentID: "agent-cm2", SessionID: "session-cm2-0001"})
		_ = w.PollOnce(ctx)
		st, _ := w.Status("tree-db/treedb-repo-mcp", 1023)
		if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.ChecksIncomplete {
			t.Fatalf("expected checks_incomplete=true on mismatched head page, got %+v", st.Watch)
		}
		if len(st.Watch.LastState.FailedChecks) != 0 {
			t.Fatalf("expected mismatched head check ci/wrong-head-fail excluded, got %+v", st.Watch.LastState.FailedChecks)
		}
	})
}

func TestPRGateWatcher_StatusReflectsIncompletenessWhenNotificationSuppressed(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "6666666666666666666666666666666666666666"
	var errPoll atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if errPoll.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{
					{"message": "threads error", "path": []string{"r0", "p0", "reviewThreads"}},
				},
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":        1030,
							"state":         "OPEN",
							"headRefOid":    head,
							"reviewThreads": nil,
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1030,
						"state":      "OPEN",
						"headRefOid": head,
						"reviewThreads": map[string]any{
							"totalCount": 2,
							"nodes":      []map[string]any{{"isResolved": false}, {"isResolved": false}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var sent atomic.Int32
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		sent.Add(1)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1030, AgentID: "agent-stinc", SessionID: "session-stinc-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	errPoll.Store(true)
	_ = w.PollOnce(ctx)

	if sent.Load() != 0 {
		t.Fatalf("expected 0 notifications when gate values unchanged, got %d", sent.Load())
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1030)
	if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.UnresolvedThreadsIncomplete || st.Watch.LastState.UnresolvedThreads != 2 || st.Watch.LastError == "" {
		t.Fatalf("expected status to show UnresolvedThreadsIncomplete=true with count=2 and LastError, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_ReviewThreadsPage2CountKeptWhenPage3Fails(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "7777777777777777777777777777777777777777"
	var pageCall atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "after: $cursor") {
			if pageCall.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequest": map[string]any{
								"reviewThreads": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "t-2"},
									"nodes":    []map[string]any{{"isResolved": false}, {"isResolved": false}, {"isResolved": false}},
								},
							},
						},
					},
				})
				return
			}
			http.Error(w, "threads page 3 boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1031,
						"state":      "OPEN",
						"headRefOid": head,
						"reviewThreads": map[string]any{
							"totalCount": 5,
							"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "t-1"},
							"nodes":      []any{},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1031, AgentID: "agent-tp", SessionID: "session-tp-0001"})
	_ = w.PollOnce(ctx)

	st, _ := w.Status("tree-db/treedb-repo-mcp", 1031)
	if st.Watch == nil || st.Watch.LastState == nil || st.Watch.LastState.UnresolvedThreads != 3 || !st.Watch.LastState.UnresolvedThreadsIncomplete {
		t.Fatalf("expected UnresolvedThreads=3 preserved with incomplete=true, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_IncompleteCommentScanDoesNotRevertNewerMarker(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "8888888888888888888888888888888888888888"
	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before: $cursor") {
			if poll.Load() == 1 {
				// Poll 1 completes cleanly: earlier page has newer edited "clean" marker.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequest": map[string]any{
								"comments": map[string]any{
									"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""},
									"nodes": []map[string]any{
										{
											"id":        "c-new",
											"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
											"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
											"createdAt": "2026-12-20T09:00:00Z",
											"updatedAt": "2026-12-20T10:20:00Z",
										},
									},
								},
							},
						},
					},
				})
				return
			}
			// Poll 2 earlier page fails.
			http.Error(w, "comments page 2 boom", http.StatusInternalServerError)
			return
		}
		// Page 1 has an OLDER "findings" marker (updatedAt 10:00:00Z < 10:20:00Z).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1032,
						"state":      "OPEN",
						"headRefOid": head,
						"comments": map[string]any{
							"totalCount": 50 + int(poll.Load()),
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "cur-1"},
							"nodes": []map[string]any{
								{
									"id":        "c-old",
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`,
									"createdAt": "2026-12-20T10:00:00Z",
									"updatedAt": "2026-12-20T10:00:00Z",
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var sent atomic.Int32
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		sent.Add(1)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1032, AgentID: "agent-mk", SessionID: "session-mk-0001"})

	// Poll 1: picks newer "clean" marker (10:20:00Z) from page 2.
	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	st1, _ := w.Status("tree-db/treedb-repo-mcp", 1032)
	if st1.Watch == nil || st1.Watch.LastState == nil || st1.Watch.LastState.CodexReviewState != "clean" {
		t.Fatalf("expected Poll 1 clean marker, got %+v", st1.Watch)
	}

	// Poll 2: incomplete scan sees only older "findings" marker (10:00:00Z) -> MUST keep "clean" and emit 0 notifications!
	poll.Store(2)
	_ = w.PollOnce(ctx)
	if sent.Load() != 0 {
		t.Fatalf("expected no bogus transition reverting newer clean marker, got %d notifications", sent.Load())
	}
	st2, _ := w.Status("tree-db/treedb-repo-mcp", 1032)
	if st2.Watch == nil || st2.Watch.LastState == nil || st2.Watch.LastState.CodexReviewState != "clean" || !st2.Watch.LastState.CodexReviewStateIncomplete {
		t.Fatalf("expected clean marker retained with codex_review_state_incomplete=true, got %+v", st2.Watch)
	}
}

func TestPRGateWatcher_IndependentConnectionPaginatesDespiteOtherFieldError(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "1212121212121212121212121212121212121212"
	var checkPageFetched atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "after: $cursor") {
			checkPageFetched.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": head,
											"statusCheckRollup": map[string]any{
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []map[string]any{
														{"__typename": "CheckRun", "name": "ci/page2-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// reviewThreads errored, while commits has a healthy continuation page!
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "reviewThreads failed", "path": []string{"r0", "p0", "reviewThreads"}},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":        1040,
						"state":         "OPEN",
						"headRefOid":    head,
						"reviewThreads": nil,
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "FAILURE",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "ck-1"},
												"nodes":    []any{},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1040, AgentID: "agent-ind", SessionID: "session-ind-0001"})
	_ = w.PollOnce(ctx)

	if !checkPageFetched.Load() {
		t.Fatal("expected healthy commits continuation page fetched despite reviewThreads field error")
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1040)
	if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.UnresolvedThreadsIncomplete || st.Watch.LastState.ChecksIncomplete {
		t.Fatalf("expected threads incomplete and checks complete, got %+v", st.Watch)
	}
	if len(st.Watch.LastState.FailedChecks) != 1 || st.Watch.LastState.FailedChecks[0] != "ci/page2-fail" {
		t.Fatalf("expected ci/page2-fail reported from healthy commits page 2, got %+v", st.Watch.LastState.FailedChecks)
	}
}

func TestPRGateWatcher_ObservedChecksOnPage1NotRestoredAsStalePending(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "3434343434343434343434343434343434343434"
	var poll2 atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "after: $cursor") {
			http.Error(w, "check page 2 boom", http.StatusInternalServerError)
			return
		}
		if !poll2.Load() {
			// Poll 1: ci/p-to-ok and ci/p-to-fail are PENDING; ci/unseen-fail is FAILURE.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1041,
							"state":      "OPEN",
							"headRefOid": head,
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": head,
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []map[string]any{
														{"__typename": "CheckRun", "name": "ci/p-to-ok", "status": "IN_PROGRESS", "conclusion": ""},
														{"__typename": "CheckRun", "name": "ci/p-to-fail", "status": "IN_PROGRESS", "conclusion": ""},
														{"__typename": "CheckRun", "name": "ci/unseen-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Poll 2: page 1 observes ci/p-to-ok -> SUCCESS and ci/p-to-fail -> FAILURE; page 2 fails (hiding ci/unseen-fail).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1041,
						"state":      "OPEN",
						"headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "FAILURE",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "ck-1"},
												"nodes": []map[string]any{
													{"__typename": "CheckRun", "name": "ci/p-to-ok", "status": "COMPLETED", "conclusion": "SUCCESS"},
													{"__typename": "CheckRun", "name": "ci/p-to-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1041, AgentID: "agent-obs", SessionID: "session-obs-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	poll2.Store(true)
	_ = w.PollOnce(ctx)

	st, _ := w.Status("tree-db/treedb-repo-mcp", 1041)
	if st.Watch == nil || st.Watch.LastState == nil {
		t.Fatalf("missing lastState: %+v", st.Watch)
	}
	ls := st.Watch.LastState
	if !ls.ChecksIncomplete {
		t.Fatalf("expected checks_incomplete=true, got %+v", ls)
	}
	if len(ls.PendingChecks) != 0 {
		t.Fatalf("expected observed PENDING->SUCCESS/FAILURE checks NOT restored as stale pending, got %+v", ls.PendingChecks)
	}
	if len(ls.FailedChecks) != 2 || ls.FailedChecks[0] != "ci/p-to-fail" || ls.FailedChecks[1] != "ci/unseen-fail" {
		t.Fatalf("expected failed checks [ci/p-to-fail ci/unseen-fail], got %+v", ls.FailedChecks)
	}
}

func TestPRGateWatcher_ConsecutiveIncompleteCommentScansKeepNewerMarker(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "9999999999999999999999999999999999999999"
	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before: $cursor") {
			http.Error(w, "comments page 2 always fails", http.StatusInternalServerError)
			return
		}
		tsStr := "2026-12-20T10:25:00Z"
		marker := `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`
		id := "c-newer"
		if poll.Load() == 2 {
			tsStr = "2026-12-20T10:00:00Z"
			marker = `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`
			id = "c-older"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1033,
						"state":      "OPEN",
						"headRefOid": head,
						"comments": map[string]any{
							"totalCount": 50 + int(poll.Load()),
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "cur-1"},
							"nodes": []map[string]any{
								{
									"id":        id,
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"body":      marker,
									"createdAt": tsStr,
									"updatedAt": tsStr,
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1033, AgentID: "agent-ci2", SessionID: "session-ci2-0001"})

	// Poll 1 (initial incomplete): observes newer clean marker (10:25:00Z) and stores its meta.
	poll.Store(1)
	_ = w.PollOnce(ctx)

	// Poll 2 (second incomplete): observes older findings marker (10:00:00Z) -> MUST keep clean!
	poll.Store(2)
	_ = w.PollOnce(ctx)

	st, _ := w.Status("tree-db/treedb-repo-mcp", 1033)
	if st.Watch == nil || st.Watch.LastState == nil || st.Watch.LastState.CodexReviewState != "clean" {
		t.Fatalf("expected newer clean marker preserved across consecutive incomplete scans, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_PageCapTruncationUnionsChecksAndKeepsMaxThreads(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var truncated atomic.Bool
	var pageNum int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "after: $cursor") {
			pageNum++
			if strings.Contains(req.Query, "reviewThreads") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"repository": map[string]any{
							"pullRequest": map[string]any{
								"reviewThreads": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "t-" + strconv.Itoa(pageNum)},
									"nodes":    []any{},
								},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": head,
											"statusCheckRollup": map[string]any{
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-" + strconv.Itoa(pageNum)},
													"nodes":    []any{},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		if !truncated.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1034,
							"state":      "OPEN",
							"headRefOid": head,
							"reviewThreads": map[string]any{
								"totalCount": 4,
								"nodes":      []map[string]any{{"isResolved": false}, {"isResolved": false}, {"isResolved": false}, {"isResolved": false}},
							},
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": head,
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []map[string]any{
														{"__typename": "CheckRun", "name": "ci/prev-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Poll 2: page-cap truncation (NO error!) with only 1 thread & empty checks on page 1.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":           1034,
						"state":            "OPEN",
						"headRefOid":       head,
						"mergeStateStatus": "BLOCKED",
						"reviewThreads": map[string]any{
							"totalCount": 1200,
							"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "t-0"},
							"nodes":      []map[string]any{{"isResolved": false}},
						},
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "NONE",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-0"},
												"nodes":    []any{},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var gotBody string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		gotBody = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1034, AgentID: "agent-pct", SessionID: "session-pct-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	truncated.Store(true)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2 (page-cap truncation has nil err): %v", err)
	}
	if strings.Contains(gotBody, "failed_check_removed") || strings.Contains(gotBody, "4->1") || strings.Contains(gotBody, "rollup_changed:") {
		t.Fatalf("page-cap truncation must not emit false removal/decrease/rollup change, got %q", gotBody)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1034)
	if st.Watch == nil || st.Watch.LastState == nil || st.Watch.LastState.UnresolvedThreads != 4 || st.Watch.LastState.RollupState != "FAILURE" || len(st.Watch.LastState.FailedChecks) != 1 {
		t.Fatalf("expected prior counts/checks/rollup preserved on page-cap truncation, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_DuplicateCheckNameOnUnavailablePagePreserved(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "dddddddddddddddddddddddddddddddddddddddd"
	var failPage2 atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string `json:"query"`
			Variables struct {
				Cursor string `json:"cursor"`
			} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")

		if strings.Contains(req.Query, "$cursor") {
			if failPage2.Load() {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]any{{"message": "boom on page 2"}},
				})
				return
			}
			// Page 2 has a distinct CheckRun node also named "build" that is FAILURE.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": head,
											"statusCheckRollup": map[string]any{
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []map[string]any{
														{"__typename": "CheckRun", "id": "CR_build_2", "name": "build", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}

		// Page 1 has a distinct CheckRun node named "build" that is SUCCESS.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1035,
						"state":      "OPEN",
						"headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "FAILURE",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-2"},
												"nodes": []map[string]any{
													{"__typename": "CheckRun", "id": "CR_build_1", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1035, AgentID: "agent-dup", SessionID: "session-dup-0001"})

	// Poll 1: complete scan sees CR_build_1 (SUCCESS) and CR_build_2 (FAILURE).
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	st1, _ := w.Status("tree-db/treedb-repo-mcp", 1035)
	if st1.Watch == nil || st1.Watch.LastState == nil || len(st1.Watch.LastState.FailedChecks) != 1 || st1.Watch.LastState.FailedChecks[0] != "build" {
		t.Fatalf("Poll 1 expected FailedChecks=[build], got %+v", st1.Watch)
	}

	// Poll 2: page 1 sees CR_build_1 (SUCCESS), page 2 fails. CR_build_2 (FAILURE) must be preserved!
	failPage2.Store(true)
	if err := w.PollOnce(ctx); err == nil {
		t.Fatalf("expected partial error on Poll 2")
	}
	for _, b := range bodies {
		if strings.Contains(b, "failed_check_removed:build") {
			t.Fatalf("duplicate check name on unavailable page 2 must not be evicted by page 1 SUCCESS, got %q", b)
		}
	}
	st2, _ := w.Status("tree-db/treedb-repo-mcp", 1035)
	if st2.Watch == nil || st2.Watch.LastState == nil || len(st2.Watch.LastState.FailedChecks) != 1 || st2.Watch.LastState.FailedChecks[0] != "build" {
		t.Fatalf("Poll 2 expected cached failure [build] preserved, got %+v", st2.Watch)
	}
	if !st2.Watch.LastState.ChecksIncomplete {
		t.Fatalf("Poll 2 expected ChecksIncomplete=true, got %+v", st2.Watch.LastState)
	}
}

func TestPRGateWatcher_SwapDuringFlushRetriesOnReplacementService(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	var curMu sync.Mutex
	curSvc := svcA
	origFlushA := svcA.flushFn
	swapped := false
	svcA.flushFn = func() error {
		if origFlushA != nil {
			if err := origFlushA(); err != nil {
				return err
			}
		}
		if !swapped {
			swapped = true
			curMu.Lock()
			curSvc = svcB
			curMu.Unlock()
		}
		return nil
	}

	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			return curSvc, nil
		},
	})
	ctx := context.Background()
	sub := PRGateSubscriber{AgentID: "agent-swapflush", SessionID: "session-swapflush-0001", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	item := prGatePendingItem{
		key:        "tree-db/treedb-repo-mcp#1036",
		repo:       "tree-db/treedb-repo-mcp",
		pr:         1036,
		reasons:    []string{"state_changed:MERGED"},
		reasonsKey: "state_changed:MERGED",
		state:      PRGateState{Repo: "tree-db/treedb-repo-mcp", PR: 1036, State: "MERGED"},
		stateSeq:   1,
		sub:        sub,
		terminal:   true,
		expiresAt:  sub.ExpiresAt,
	}

	// Attempt 1 inserts/publishes/flushes on svcA, but svcA is replaced by svcB during flush.
	w.deliverImmediate(ctx, []prGatePendingItem{item})
	inboxB1, err := svcB.Inbox(ctx, InboxOptions{AgentID: sub.AgentID, SessionID: sub.SessionID})
	if err != nil {
		t.Fatalf("svcB.Inbox before retry: %v", err)
	}
	if inboxB1.UnreadCount != 0 {
		t.Fatalf("expected 0 messages on svcB before flush retry, got %d", inboxB1.UnreadCount)
	}
	w.mu.Lock()
	pendingCount := len(w.pendingByKey)
	w.mu.Unlock()
	if pendingCount != 1 {
		t.Fatalf("expected item requeued after swap during flush, got pendingCount=%d", pendingCount)
	}

	// Retry flushes pending notification cleanly onto svcB with reset flags/ID.
	w.flushPendingNotifications(ctx)
	inboxB2, err := svcB.Inbox(ctx, InboxOptions{AgentID: sub.AgentID, SessionID: sub.SessionID})
	if err != nil {
		t.Fatalf("svcB.Inbox after retry: %v", err)
	}
	if inboxB2.UnreadCount != 1 {
		t.Fatalf("expected 1 message delivered durably to svcB on retry, got %d", inboxB2.UnreadCount)
	}
}

func TestPRGateWatcher_CompletedCheckWithNullConclusionPreservesFailure(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	var partial atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !partial.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number":     1037,
							"state":      "OPEN",
							"headRefOid": head,
							"commits": map[string]any{
								"nodes": []map[string]any{
									{
										"commit": map[string]any{
											"oid": head,
											"statusCheckRollup": map[string]any{
												"state": "FAILURE",
												"contexts": map[string]any{
													"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
													"nodes": []map[string]any{
														{"__typename": "CheckRun", "id": "CR_null_1", "name": "ci/test", "status": "COMPLETED", "conclusion": "FAILURE"},
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			})
			return
		}
		// Poll 2: incomplete pagination AND page 1 reports status=COMPLETED with null conclusion.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1037,
						"state":      "OPEN",
						"headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "FAILURE",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-2"},
												"nodes": []map[string]any{
													{"__typename": "CheckRun", "id": "CR_null_1", "name": "ci/test", "status": "COMPLETED", "conclusion": nil},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			"errors": []map[string]any{
				{"message": "checks error", "path": []any{"r0", "p0", "commits"}},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1037, AgentID: "agent-nullc", SessionID: "session-nullc-0001"})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	partial.Store(true)
	_ = w.PollOnce(ctx)
	for _, b := range bodies {
		if strings.Contains(b, "failed_check_removed:ci/test") {
			t.Fatalf("COMPLETED check with null conclusion must not evict prior failure, got %q", b)
		}
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1037)
	if st.Watch == nil || st.Watch.LastState == nil || len(st.Watch.LastState.FailedChecks) != 1 || st.Watch.LastState.FailedChecks[0] != "ci/test" {
		t.Fatalf("expected prior failure [ci/test] preserved when conclusion is null, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_MultiRepoRotationPreservesAliasOrder(t *testing.T) {
	targets := []prGateTarget{
		{key: "org/a#2", repo: "org/a", owner: "org", name: "a", pr: 2},
		{key: "org/b#1", repo: "org/b", owner: "org", name: "b", pr: 1},
		{key: "org/a#1", repo: "org/a", owner: "org", name: "a", pr: 1},
	}
	query, aliases := buildPRGateBatchQuery(targets)
	if !strings.Contains(query, "repository(owner: \"org\", name: \"a\")") || !strings.Contains(query, "repository(owner: \"org\", name: \"b\")") {
		t.Fatalf("expected grouped repositories in query, got:\n%s", query)
	}
	if len(aliases) != 3 {
		t.Fatalf("expected 3 aliases, got %d", len(aliases))
	}
	want := []string{"org/a#2", "org/b#1", "org/a#1"}
	for i, wk := range want {
		if aliases[i].target.key != wk {
			t.Fatalf("aliases[%d].target.key = %q, want %q (full order: %+v)", i, aliases[i].target.key, wk, aliases)
		}
	}
}

func TestPRGateWatcher_SinglePageCompletedNullConclusionMarksChecksIncomplete(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "ffffffffffffffffffffffffffffffffffffffff"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1038,
						"state":      "OPEN",
						"headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{
								{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "SUCCESS",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
												"nodes": []map[string]any{
													{"__typename": "CheckRun", "id": "CR_u1", "name": "ci/null", "status": "COMPLETED", "conclusion": nil},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1038, AgentID: "agent-u1", SessionID: "session-u1-00001"})
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1038)
	if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.ChecksIncomplete {
		t.Fatalf("expected ChecksIncomplete=true for single-page COMPLETED check with null conclusion, got %+v", st.Watch)
	}
}

func TestPRGateWatcher_PaginationRejectsRepeatedAndEmptyCursors(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	for _, tc := range []struct {
		name       string
		hasNext    bool
		nextCursor string
	}{
		{name: "repeated", hasNext: true, nextCursor: "t-1"},
		{name: "empty", hasNext: true, nextCursor: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pageHits atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Query string `json:"query"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(req.Query, "$cursor") {
					pageHits.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": map[string]any{
							"repository": map[string]any{
								"pullRequest": map[string]any{
									"reviewThreads": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": tc.hasNext, "endCursor": tc.nextCursor},
										"nodes":    []map[string]any{{"isResolved": false}},
									},
								},
							},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"r0": map[string]any{
							"p0": map[string]any{
								"number":     1039,
								"state":      "OPEN",
								"headRefOid": "1212121212121212121212121212121212121212",
								"reviewThreads": map[string]any{
									"totalCount": 200,
									"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": "t-1"},
									"nodes":      []map[string]any{{"isResolved": false}},
								},
							},
						},
					},
				})
			}))
			defer ts.Close()

			w := NewPRGateWatcher(svc, PRGateConfig{
				Endpoint:   ts.URL + "/graphql",
				Token:      "test-token",
				HTTPClient: ts.Client(),
			})
			ctx := context.Background()
			_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1039, AgentID: "agent-cur", SessionID: "session-cur-0001"})
			if err := w.PollOnce(ctx); err == nil {
				t.Fatalf("expected pagination error for %s cursor", tc.name)
			}
			if pageHits.Load() != 1 {
				t.Fatalf("expected pagination to stop after 1 follow-up page on %s cursor, got %d hits", tc.name, pageHits.Load())
			}
			st, _ := w.Status("tree-db/treedb-repo-mcp", 1039)
			if st.Watch == nil || st.Watch.LastState == nil || !st.Watch.LastState.UnresolvedThreadsIncomplete {
				t.Fatalf("expected UnresolvedThreadsIncomplete=true for %s cursor, got %+v", tc.name, st.Watch)
			}
		})
	}
}

func TestPRGateWatcher_BodyRateLimitResetAtHonoredOnGraphQLRateLimitedError(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	baseNow := time.Date(2026, 12, 20, 10, 50, 0, 0, time.UTC)
	resetAt := baseNow.Add(45 * time.Minute)
	var hits atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// HTTP 200, NO rate-limit HTTP headers; resetAt is ONLY in data.rateLimit.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{
					"limit":     5000,
					"remaining": 0,
					"resetAt":   resetAt.Format(time.RFC3339),
				},
			},
			"errors": []map[string]any{
				{"type": "RATE_LIMITED", "message": "API rate limit already exceeded"},
			},
		})
	}))
	defer ts.Close()

	var nowMu sync.Mutex
	curNow := baseNow
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
		NowFn: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		},
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1040, AgentID: "agent-brl", SessionID: "session-brl-0001"})

	if err := w.PollOnce(ctx); err == nil {
		t.Fatalf("expected rate-limit error on poll 1")
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 hit on poll 1, got %d", hits.Load())
	}

	// At +20m (well before body resetAt +45m), polling MUST stay backed off.
	nowMu.Lock()
	curNow = baseNow.Add(20 * time.Minute)
	nowMu.Unlock()
	_ = w.PollOnce(ctx)
	if hits.Load() != 1 {
		t.Fatalf("expected no premature poll at +20m before body resetAt (+45m), got %d hits", hits.Load())
	}
}

func TestPRGateWatcher_InitialPageMissingCursorMarksIncompleteWithoutContinuation(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "abababababababababababababababababababab"
	for _, tc := range []struct {
		name string
		pr   int
		body func() map[string]any
		want func(*PRGateState) bool
	}{
		{
			name: "reviewThreads",
			pr:   1041,
			body: func() map[string]any {
				return map[string]any{
					"number": 1041, "state": "OPEN", "headRefOid": head,
					"reviewThreads": map[string]any{
						"totalCount": 120,
						"pageInfo":   map[string]any{"hasNextPage": true, "endCursor": ""},
						"nodes":      []map[string]any{{"isResolved": false}},
					},
				}
			},
			want: func(s *PRGateState) bool { return s.UnresolvedThreadsIncomplete },
		},
		{
			name: "checkContexts",
			pr:   1042,
			body: func() map[string]any {
				return map[string]any{
					"number": 1042, "state": "OPEN", "headRefOid": head,
					"commits": map[string]any{
						"nodes": []map[string]any{{
							"commit": map[string]any{
								"oid": head,
								"statusCheckRollup": map[string]any{
									"state": "SUCCESS",
									"contexts": map[string]any{
										"pageInfo": map[string]any{"hasNextPage": true, "endCursor": ""},
										"nodes":    []any{},
									},
								},
							},
						}},
					},
				}
			},
			want: func(s *PRGateState) bool { return s.ChecksIncomplete },
		},
		{
			name: "comments",
			pr:   1043,
			body: func() map[string]any {
				return map[string]any{
					"number": 1043, "state": "OPEN", "headRefOid": head,
					"comments": map[string]any{
						"totalCount": 50,
						"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": ""},
						"nodes":      []any{},
					},
				}
			},
			want: func(s *PRGateState) bool { return s.CodexReviewStateIncomplete },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"r0": map[string]any{"p0": tc.body()}},
				})
			}))
			defer ts.Close()

			w := NewPRGateWatcher(svc, PRGateConfig{
				Endpoint:   ts.URL + "/graphql",
				Token:      "test-token",
				HTTPClient: ts.Client(),
			})
			ctx := context.Background()
			_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: tc.pr, AgentID: "agent-mc", SessionID: "session-mc-00001"})
			if err := w.PollOnce(ctx); err == nil {
				t.Fatalf("expected missing cursor error for %s", tc.name)
			}
			if hits.Load() != 1 {
				t.Fatalf("expected 1 batch hit and 0 continuations for %s, got %d", tc.name, hits.Load())
			}
			st, _ := w.Status("tree-db/treedb-repo-mcp", tc.pr)
			if st.Watch == nil || st.Watch.LastState == nil || !tc.want(st.Watch.LastState) {
				t.Fatalf("expected incomplete flag set for %s, got %+v", tc.name, st.Watch)
			}
			if !strings.Contains(st.Watch.LastError, "missing pagination cursor") {
				t.Fatalf("expected LastError mentioning missing pagination cursor for %s, got %q", tc.name, st.Watch.LastError)
			}
		})
	}
}

func TestPRGateWatcher_EqualTimestampIncompleteScanPrefersSevereStateRegardlessOfID(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
	const sameTS = "2026-12-20T10:55:00Z"
	var poll atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{{"message": "comment page failed"}},
			})
			return
		}
		if poll.Load() == 1 {
			// Poll 1: complete scan sees "clean" with lexicographically LARGER GraphQL ID.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number": 1044, "state": "OPEN", "headRefOid": head,
							"comments": map[string]any{
								"totalCount": 1,
								"pageInfo":   map[string]any{"hasPreviousPage": false, "startCursor": ""},
								"nodes": []map[string]any{{
									"id":        "IC_zzz_clean",
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
									"createdAt": sameTS,
									"updatedAt": sameTS,
								}},
							},
						},
					},
				},
			})
			return
		}
		// Poll 2: incomplete scan sees "findings" with same updatedAt and SMALLER GraphQL ID.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1044, "state": "OPEN", "headRefOid": head,
						"comments": map[string]any{
							"totalCount": 31,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "c-prev"},
							"nodes": []map[string]any{{
								"id":        "IC_aaa_findings",
								"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
								"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`,
								"createdAt": sameTS,
								"updatedAt": sameTS,
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1044, AgentID: "agent-eqts", SessionID: "session-eqts-001"})

	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	poll.Store(2)
	_ = w.PollOnce(ctx)

	st, _ := w.Status("tree-db/treedb-repo-mcp", 1044)
	if st.Watch == nil || st.Watch.LastState == nil {
		t.Fatalf("expected watch state, got %+v", st.Watch)
	}
	if st.Watch.LastState.CodexReviewState != "findings" {
		t.Fatalf("expected equal-timestamp incomplete scan to prefer more severe 'findings' regardless of ID, got %q", st.Watch.LastState.CodexReviewState)
	}
	if !st.Watch.LastState.CodexReviewStateIncomplete {
		t.Fatalf("expected CodexReviewStateIncomplete=true, got %+v", st.Watch.LastState)
	}
}

func TestPRGateWatcher_MarkerUpdateFailureRetriesWithoutDoublePublish(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	sub, unsub, err := svc.SubscribeMessages("agent-muf", "watch", "session-muf-0001", "", "tree-db/treedb-repo-mcp")
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	var markerAttempts atomic.Int32
	svc.prGatePutMarkerFn = func(key, raw []byte) error {
		if markerAttempts.Add(1) == 1 {
			return errors.New("injected marker upsert failure")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	subInfo := PRGateSubscriber{AgentID: "agent-muf", SessionID: "session-muf-0001", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	item := prGatePendingItem{
		key:        "tree-db/treedb-repo-mcp#1045",
		repo:       "tree-db/treedb-repo-mcp",
		pr:         1045,
		reasons:    []string{"state_changed:MERGED"},
		reasonsKey: "state_changed:MERGED",
		state:      PRGateState{Repo: "tree-db/treedb-repo-mcp", PR: 1045, State: "MERGED"},
		stateSeq:   1,
		sub:        subInfo,
		terminal:   true,
		expiresAt:  subInfo.ExpiresAt,
	}

	// Attempt 1: insert + live publish succeed, marker upsert fails.
	w.deliverImmediate(ctx, []prGatePendingItem{item})
	if markerAttempts.Load() != 1 {
		t.Fatalf("expected 1 marker attempt on initial delivery, got %d", markerAttempts.Load())
	}
	live1 := drainSub(sub.Ch)
	if len(live1) != 1 {
		t.Fatalf("expected 1 live push on attempt 1, got %d", len(live1))
	}
	w.mu.Lock()
	var queued prGatePendingItem
	for _, it := range w.pendingMarkerRepairs {
		queued = it
	}
	pendingLen := len(w.pendingMarkerRepairs)
	w.mu.Unlock()
	if pendingLen != 1 || !queued.inserted || !queued.published || queued.markersPersisted || queued.pendingMarkerRec == nil {
		t.Fatalf("expected queued retry with inserted=true published=true markersPersisted=false pendingMarkerRec!=nil, got len=%d item=%+v", pendingLen, queued)
	}

	// Acknowledge the message between attempts; retry merging live markers MUST preserve ack state.
	ackRes, err := svc.AckMessages(ctx, AckInput{
		AgentID:   "agent-muf",
		SessionID: "session-muf-0001",
		MessageID: live1[0].ID,
	})
	if err != nil || len(ackRes.Acked) != 1 {
		t.Fatalf("AckMessages between attempts failed: err=%v res=%+v", err, ackRes)
	}

	// Attempt 2: retry repairs live markers WITHOUT republishing or clobbering ack.
	w.flushPendingNotifications(ctx)
	if markerAttempts.Load() != 2 {
		t.Fatalf("expected 2nd marker attempt on retry, got %d", markerAttempts.Load())
	}
	live2 := drainSub(sub.Ch)
	if len(live2) != 0 {
		t.Fatalf("expected 0 duplicate live pushes on marker-repair retry, got %d", len(live2))
	}
	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: "tree-db/treedb-repo-mcp", Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("expected 1 persisted message (no duplicate insert), got %d", len(msgs))
	}
	if msgs[0].DeliveryMode != "live_push" || msgs[0].DeliveredCount == 0 || msgs[0].PushedLiveCount == 0 {
		t.Fatalf("expected repaired live delivery markers persisted, got %+v", msgs[0])
	}
	if msgs[0].AckCount == 0 || msgs[0].AckBySession["session-muf-0001"] == 0 {
		t.Fatalf("expected ack written between attempts to survive marker merge, got %+v", msgs[0])
	}
}

func TestPRGateWatcher_DuplicateCheckNameIDTransitionNotifies(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "efefefefefefefefefefefefefefefefefefefef"
	var poll atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		nodes := []map[string]any{
			{"__typename": "CheckRun", "id": "CR_build_1", "name": "build", "status": "COMPLETED", "conclusion": "FAILURE"},
			{"__typename": "CheckRun", "id": "CR_build_2", "name": "build", "status": "COMPLETED", "conclusion": "FAILURE"},
		}
		if poll.Load() == 2 {
			nodes[1]["conclusion"] = "SUCCESS"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1046, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "FAILURE",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
											"nodes":    nodes,
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "test-token",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1046, AgentID: "agent-did", SessionID: "session-did-0001"})

	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	poll.Store(2)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], "failed_check_removed:build") {
		t.Fatalf("expected failed_check_removed:build when one duplicate-named check recovers, got %+v", bodies)
	}
}

func TestPRGateWatcher_MalformedCodeReviewObjectRejected(t *testing.T) {
	const head = "1234567890abcdef1234567890abcdef12345678"
	body := `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false,broken}} -->`
	if sha, st, ok := parseStructuredCodexReviewState(body); ok || sha != "" || st != "" {
		t.Fatalf("expected malformed code_review object rejected, got sha=%q st=%q ok=%v", sha, st, ok)
	}
}

func TestPRGateWatcher_UnauthorizedStopsRemainingChunksImmediately(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "bad-token",
		ChunkSize:  1,
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1047, AgentID: "agent-401", SessionID: "session-401-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1048, AgentID: "agent-401", SessionID: "session-401-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1049, AgentID: "agent-401", SessionID: "session-401-0001"})

	err := w.PollOnce(ctx)
	if !errors.Is(err, errPRGateUnauthorized) {
		t.Fatalf("expected errPRGateUnauthorized, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected HTTP 401 to stop remaining chunks immediately (1 hit), got %d hits", hits.Load())
	}
}

func TestPRGateWatcher_FilteredWaiterDoesNotMarkDeliveredOrSuppressPiggyback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sessID = "session-flt-0001"
	const repo = "tree-db/treedb-repo-mcp"

	// Start a long-poll waiter filtered to thread_id="other".
	waitDone := make(chan WaitMessagesResult, 1)
	go func() {
		res, _ := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:   "agent-flt",
			SessionID: sessID,
			Repo:      repo,
			ThreadID:  "other",
			Timeout:   250 * time.Millisecond,
		})
		waitDone <- res
	}()

	// Wait briefly until the filtered waiter subscription is registered.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if svc.broker.StreamCount("agent-flt") > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if svc.broker.StreamCount("agent-flt") == 0 {
		t.Fatal("filtered waiter subscription did not register")
	}

	if err := svc.sendPRGateMessage(ctx, "agent-flt", sessID, repo, "pr:1070", "pr-gate:1070", "normal", "PR #1070 merged", `{"event":"pr_gate_update"}`); err != nil {
		t.Fatalf("sendPRGateMessage: %v", err)
	}
	cancel()
	waitRes := <-waitDone
	if len(waitRes.Messages) != 0 {
		t.Fatalf("expected thread_id=other waiter to ignore pr-gate:1070, got %+v", waitRes.Messages)
	}

	msgs := svc.ListMessages(context.Background(), MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(msgs))
	}
	if msgs[0].DeliveredBySession[strings.ToLower(sessID)] != 0 {
		t.Fatalf("expected DeliveredBySession NOT set for filtered waiter, got %+v", msgs[0].DeliveredBySession)
	}
	piggy := svc.PopPiggybackMessagesForSession(context.Background(), "agent-flt", sessID, 10)
	if len(piggy) != 1 || piggy[0].ThreadID != "pr-gate:1070" {
		t.Fatalf("expected PopPiggybackMessagesForSession to still deliver filtered message, got %+v", piggy)
	}
}

func TestPRGateWatcher_SplitRightChild401StopsNextChunkAndKeepsLeftState(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "11223344556677889900aabbccddeeff11223344"
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Oversized initial chunk [1050, 1051] triggers split.
			pad := strings.Repeat("x", maxPRGateRespBytes+64)
			_, _ = w.Write([]byte(`{"data":{"r0":{"p0":{"number":1050,"state":"OPEN","url":"` + pad + `"}}}}`))
		case 2:
			// Left child [1050] succeeds with MERGED.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{"number": 1050, "state": "MERGED", "headRefOid": head},
					},
				},
			})
		case 3:
			// Right child [1051] returns HTTP 401.
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		default:
			t.Errorf("unexpected extra HTTP request #%d after right-child 401", n)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		ChunkSize:  2,
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1050, AgentID: "agent-s401", SessionID: "session-s401-001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1051, AgentID: "agent-s401", SessionID: "session-s401-001"})
	// Chunk 2 [1052] MUST NOT be fetched.
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1052, AgentID: "agent-s401", SessionID: "session-s401-001"})

	_ = w.PollOnce(ctx)
	if hits.Load() != 3 {
		t.Fatalf("expected exactly 3 requests (oversized, left, right 401), got %d", hits.Load())
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], "state_changed:MERGED") {
		t.Fatalf("expected left-child MERGED notification preserved despite right-child 401, got %+v", bodies)
	}
}

func TestPRGateWatcher_Continuation401DeliversMergedAndStopsNextChunk(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "aabbccddeeff00112233445566778899aabbccdd"
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Query, "$cursor") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		if n > 1 {
			t.Errorf("unexpected extra chunk request #%d after continuation 401", n)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1053, "state": "MERGED", "headRefOid": head,
						"comments": map[string]any{
							"totalCount": 40,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "c-prev"},
							"nodes":      []any{},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		ChunkSize:  1,
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1053, AgentID: "agent-c401", SessionID: "session-c401-001"})
	// Chunk 2 [1054] MUST NOT be fetched.
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1054, AgentID: "agent-c401", SessionID: "session-c401-001"})

	_ = w.PollOnce(ctx)
	if hits.Load() != 2 {
		t.Fatalf("expected exactly 2 requests (chunk 1 batch + comments 401), got %d", hits.Load())
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], "state_changed:MERGED") || !strings.Contains(bodies[0], `"codex_review_state_incomplete":true`) {
		t.Fatalf("expected MERGED notification with codex_review_state_incomplete=true, got %+v", bodies)
	}
}

func TestPRGateWatcher_Continuation401PreservesSecondPRCheckMaps(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "9988776655443322110099887766554433221100"
	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		pr1Comments := map[string]any{
			"totalCount": 1,
			"pageInfo":   map[string]any{"hasPreviousPage": false, "startCursor": ""},
			"nodes":      []any{},
		}
		if poll.Load() == 2 {
			// Poll 2: PR 1 triggers comments continuation that returns 401.
			pr1Comments = map[string]any{
				"totalCount": 40,
				"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "c-prev"},
				"nodes":      []any{},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1055, "state": "OPEN", "headRefOid": head,
						"comments": pr1Comments,
					},
					"p1": map[string]any{
						"number": 1056, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "FAILURE",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
											"nodes": []map[string]any{
												{"__typename": "CheckRun", "id": "CR_p2_fail", "name": "ci/keep", "status": "COMPLETED", "conclusion": "FAILURE"},
											},
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		ChunkSize:  10,
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1055, AgentID: "agent-c2", SessionID: "session-c2-0001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1056, AgentID: "agent-c2", SessionID: "session-c2-0001"})

	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	poll.Store(2)
	_ = w.PollOnce(ctx)

	for _, b := range bodies {
		if strings.Contains(b, "failed_check_removed") {
			t.Fatalf("PR 2 with unchanged failing check must not emit failed_check_removed on PR 1 continuation 401, got %q", b)
		}
	}
	st2, _ := w.Status("tree-db/treedb-repo-mcp", 1056)
	if st2.Watch == nil || st2.Watch.LastState == nil || len(st2.Watch.LastState.FailedChecks) != 1 || st2.Watch.LastState.FailedChecks[0] != "ci/keep" {
		t.Fatalf("expected PR 2 failing check [ci/keep] preserved, got %+v", st2.Watch)
	}
}

func TestPRGateWatcher_DropsExpiredNonterminalSubscriberMidBatch(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 11, 30, 0, 0, time.UTC)
	w := NewPRGateWatcher(svc, PRGateConfig{
		NowFn: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		},
	})
	var delivered []string
	w.sendNotifyFn = func(_ context.Context, sub PRGateSubscriber, _, _, _, _, _, _ string) error {
		delivered = append(delivered, sub.AgentID)
		if sub.AgentID == "sub-1" {
			// Advance fake clock past sub-2's TTL while delivering sub-1.
			nowMu.Lock()
			curNow = curNow.Add(120 * time.Second)
			nowMu.Unlock()
		}
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1057, AgentID: "sub-1", SessionID: "session-mid-0001", TTLSec: 600})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1057, AgentID: "sub-2", SessionID: "session-mid-0002", TTLSec: 60})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1057"]
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: entry.repo, PR: 1057, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{
		entry.subscribers[prGateSubscriberKey{agentLower: "sub-1", sessionLower: "session-mid-0001"}],
		entry.subscribers[prGateSubscriberKey{agentLower: "sub-2", sessionLower: "session-mid-0002"}],
	}, false)
	w.mu.Unlock()

	w.deliverImmediate(ctx, items)
	if len(delivered) != 1 || delivered[0] != "sub-1" {
		t.Fatalf("expected only sub-1 delivered and expired sub-2 skipped mid-batch, got %+v", delivered)
	}
}

type prGateTruncatedBodyReader struct {
	data []byte
	sent bool
}

func (r *prGateTruncatedBodyReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, r.data)
		return n, io.ErrUnexpectedEOF
	}
	return 0, io.ErrUnexpectedEOF
}

func (r *prGateTruncatedBodyReader) Close() error { return nil }

type prGateTruncatedTransport struct {
	status int
	header http.Header
	body   []byte
}

func (rt *prGateTruncatedTransport) RoundTrip(_ *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: rt.status,
		Header:     rt.header.Clone(),
		Body:       &prGateTruncatedBodyReader{data: rt.body},
	}, nil
}

func TestPRGateWatcher_SplitRightChild429ResumesAtRightChild(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "556677889900aabbccddeeff1122334455667788"
	var phase atomic.Int32
	var seenQueries []string
	var qMu sync.Mutex
	var hits atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		qMu.Lock()
		seenQueries = append(seenQueries, req.Query)
		qMu.Unlock()
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if phase.Load() == 1 {
			switch n {
			case 1:
				pad := strings.Repeat("x", maxPRGateRespBytes+64)
				_, _ = w.Write([]byte(`{"data":{"r0":{"p0":{"number":1060,"state":"OPEN","url":"` + pad + `"}}}}`))
			case 2:
				// Left child [1060] succeeds.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"r0": map[string]any{"p0": map[string]any{"number": 1060, "state": "OPEN", "headRefOid": head}}},
				})
			case 3:
				// Right child [1061] hits HTTP 429.
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"message":"secondary rate limit"}`))
			}
			return
		}
		// Recovery poll must start at PR 1061 (chunk[mid].key).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"r0": map[string]any{"p0": map[string]any{"number": 1061, "state": "OPEN", "headRefOid": head}}},
		})
	}))
	defer ts.Close()

	baseNow := time.Date(2026, 12, 20, 11, 35, 0, 0, time.UTC)
	var nowMu sync.Mutex
	curNow := baseNow
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		ChunkSize:  2,
		HTTPClient: ts.Client(),
		NowFn: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		},
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1060, AgentID: "agent-r429", SessionID: "session-r429-001"})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1061, AgentID: "agent-r429", SessionID: "session-r429-001"})

	phase.Store(1)
	_ = w.PollOnce(ctx)
	w.mu.Lock()
	gotResume := w.nextPollKey
	w.mu.Unlock()
	if gotResume != "tree-db/treedb-repo-mcp#1061" {
		t.Fatalf("expected nextPollKey=tree-db/treedb-repo-mcp#1061 after right-child 429, got %q", gotResume)
	}

	phase.Store(2)
	nowMu.Lock()
	curNow = baseNow.Add(2 * time.Minute)
	nowMu.Unlock()
	_ = w.PollOnce(ctx)
	qMu.Lock()
	recoveryQ := ""
	if len(seenQueries) >= 4 {
		recoveryQ = seenQueries[3]
	}
	qMu.Unlock()
	if !strings.Contains(recoveryQ, "pullRequest(number: 1061)") {
		t.Fatalf("expected recovery poll to start at PR 1061, got query:\n%s", recoveryQ)
	}
}

func TestPRGateWatcher_Truncated403SecondaryBodyStillTriggersBackoffAndGovernor(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	baseNow := time.Date(2026, 12, 20, 11, 36, 0, 0, time.UTC)
	gov := &fakeQuotaObserver{nowFn: func() time.Time { return baseNow }}
	hdr := make(http.Header)
	hdr.Set("X-RateLimit-Remaining", "4500")
	client := &http.Client{
		Transport: &prGateTruncatedTransport{
			status: http.StatusForbidden,
			header: hdr,
			body:   []byte(`{"message":"You have exceeded a secondary rate limit`),
		},
	}

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      "https://example.invalid/graphql",
		Token:         "tok",
		HTTPClient:    client,
		QuotaObserver: gov,
		NowFn:         func() time.Time { return baseNow },
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1062, AgentID: "agent-t403", SessionID: "session-t403-001"})

	err := w.PollOnce(ctx)
	var rlErr *PRGateRateLimitError
	if !errors.As(err, &rlErr) {
		t.Fatalf("expected PRGateRateLimitError from truncated 403 secondary rate limit body, got %v", err)
	}
	gov.mu.Lock()
	calls := gov.observedCalls
	obsStatus := gov.lastStatus
	gov.mu.Unlock()
	if calls != 1 || obsStatus != http.StatusTooManyRequests {
		t.Fatalf("expected shared governor observed with 429 once, got calls=%d status=%d", calls, obsStatus)
	}
}

func TestPRGateWatcher_ConsecutiveMarkerFailuresSurviveNewerDeliveredTransition(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const sessID = "session-cmf-0001"
	const repo = "tree-db/treedb-repo-mcp"
	sub, unsub, err := svc.SubscribeMessages("agent-cmf", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	var failMarkers atomic.Bool
	failMarkers.Store(true)
	svc.prGatePutMarkerFn = func(key, raw []byte) error {
		if failMarkers.Load() {
			return errors.New("injected marker outage")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1080, AgentID: "agent-cmf", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1080"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-cmf", sessionLower: sessID}]
	now := time.Now()
	item1 := w.makePendingItems(now, entry, []string{"rollup_changed:PENDING"}, PRGateState{Repo: repo, PR: 1080, State: "OPEN", RollupState: "PENDING"}, []PRGateSubscriber{subInfo}, false)
	item2 := w.makePendingItems(now.Add(time.Millisecond), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1080, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	item3 := w.makePendingItems(now.Add(2*time.Millisecond), entry, []string{"rollup_changed:SUCCESS"}, PRGateState{Repo: repo, PR: 1080, State: "OPEN", RollupState: "SUCCESS"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Items 1 and 2 fail marker persistence; both must be retained independently.
	w.deliverImmediate(ctx, item1)
	w.deliverImmediate(ctx, item2)
	// Item 3 succeeds completely and advances deliveredSeq past items 1 and 2.
	failMarkers.Store(false)
	w.deliverImmediate(ctx, item3)

	// Flush must still repair BOTH older items without being suppressed by item 3's deliveredSeq.
	w.flushPendingNotifications(ctx)

	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 3 {
		t.Fatalf("expected 3 persisted messages, got %d", len(msgs))
	}
	for _, m := range msgs {
		if m.DeliveredBySession[sessID] == 0 {
			t.Fatalf("expected DeliveredBySession persisted for repaired msg %s, got %+v", m.ID, m)
		}
	}
}

func TestPRGateWatcher_ParseBatchDataSinglePassPreservesRotatedOrder(t *testing.T) {
	raw := []byte(`{
		"rateLimit": {"limit": 5000, "remaining": 4999, "resetAt": "2026-12-20T13:00:00Z"},
		"r0": {
			"p0": {"number": 10, "state": "OPEN", "headRefOid": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			"p1": {"number": 11, "state": "OPEN", "headRefOid": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			"p2": {"number": 12, "state": "OPEN", "headRefOid": "cccccccccccccccccccccccccccccccccccccccc"}
		}
	}`)
	aliases := []prGateAliasMap{
		{repoAlias: "r0", prAlias: "p2", target: prGateTarget{key: "org/repo#12", repo: "org/repo", owner: "org", name: "repo", pr: 12}},
		{repoAlias: "r0", prAlias: "p0", target: prGateTarget{key: "org/repo#10", repo: "org/repo", owner: "org", name: "repo", pr: 10}},
		{repoAlias: "r0", prAlias: "p1", target: prGateTarget{key: "org/repo#11", repo: "org/repo", owner: "org", name: "repo", pr: 11}},
	}
	states, rl, pages := parsePRGateBatchData(raw, aliases)
	if !rl.observed || rl.remaining != 4999 {
		t.Fatalf("expected rateLimit remaining=4999, got %+v", rl)
	}
	wantPRs := []int{12, 10, 11}
	if len(states) != len(wantPRs) || len(pages) != len(wantPRs) {
		t.Fatalf("expected %d states/pages, got %d/%d", len(wantPRs), len(states), len(pages))
	}
	for i, wp := range wantPRs {
		if states[i].PR != wp || pages[i].target.pr != wp {
			t.Fatalf("index %d: got state.PR=%d page.PR=%d, want %d", i, states[i].PR, pages[i].target.pr, wp)
		}
	}
}

func TestPRGateWatcher_StaleMarkerRepairDroppedAfterStoreSwap(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	const sessID = "session-smr-0001"
	const repo = "tree-db/treedb-repo-mcp"
	subA, unsubA, err := svcA.SubscribeMessages("agent-smr", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("svcA.SubscribeMessages: %v", err)
	}
	defer unsubA()
	_ = drainSub(subA.Ch)

	var failMarkers atomic.Bool
	failMarkers.Store(true)
	svcA.prGatePutMarkerFn = func(key, raw []byte) error {
		if failMarkers.Load() {
			return errors.New("injected marker failure on store A")
		}
		return svcA.putDoc(svcA.msgCol, key, raw)
	}

	var curMu sync.Mutex
	curSvc := svcA
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			return curSvc, nil
		},
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1085, AgentID: "agent-smr", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1085"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-smr", sessionLower: sessID}]
	now := time.Now()
	item1 := w.makePendingItems(now, entry, []string{"rollup_changed:PENDING"}, PRGateState{Repo: repo, PR: 1085, State: "OPEN", RollupState: "PENDING"}, []PRGateSubscriber{subInfo}, false)
	item2 := w.makePendingItems(now.Add(time.Millisecond), entry, []string{"rollup_changed:SUCCESS"}, PRGateState{Repo: repo, PR: 1085, State: "OPEN", RollupState: "SUCCESS"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Item 1 fails marker persistence on store A; item 2 succeeds completely on store A.
	w.deliverImmediate(ctx, item1)
	failMarkers.Store(false)
	w.deliverImmediate(ctx, item2)

	// Swap active service to store B, then flush pending marker repairs.
	// Item 1 is now superseded by item 2's deliveredSeq and MUST NOT republish on store B.
	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()
	w.flushPendingNotifications(ctx)

	inboxB, err := svcB.Inbox(ctx, InboxOptions{AgentID: "agent-smr", SessionID: sessID})
	if err != nil {
		t.Fatalf("svcB.Inbox: %v", err)
	}
	if inboxB.UnreadCount != 0 {
		t.Fatalf("expected stale marker repair NOT republished on store B after swap, got %d messages", inboxB.UnreadCount)
	}
}

func TestPRGateWatcher_CheckTransitionsAcrossPaginationPagesClearStalePending(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "13579bdf13579bdf13579bdf13579bdf13579bdf"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			// Page 2 supersedes BOTH checks seen as PENDING on page 1.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"commits": map[string]any{
								"nodes": []map[string]any{{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
												"nodes": []map[string]any{
													{"__typename": "CheckRun", "id": "CR_to_ok", "name": "ci/to-ok", "status": "COMPLETED", "conclusion": "SUCCESS"},
													{"__typename": "CheckRun", "id": "CR_to_fail", "name": "ci/to-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
												},
											},
										},
									},
								}},
							},
						},
					},
				},
			})
			return
		}
		// Page 1 reports both checks as IN_PROGRESS (pending).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1086, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "FAILURE",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c-2"},
											"nodes": []map[string]any{
												{"__typename": "CheckRun", "id": "CR_to_ok", "name": "ci/to-ok", "status": "IN_PROGRESS", "conclusion": ""},
												{"__typename": "CheckRun", "id": "CR_to_fail", "name": "ci/to-fail", "status": "IN_PROGRESS", "conclusion": ""},
											},
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1086, AgentID: "agent-cp", SessionID: "session-cp-0001"})
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	st, _ := w.Status("tree-db/treedb-repo-mcp", 1086)
	if st.Watch == nil || st.Watch.LastState == nil {
		t.Fatalf("expected watch state, got %+v", st.Watch)
	}
	ls := st.Watch.LastState
	if len(ls.PendingChecks) != 0 {
		t.Fatalf("expected no stale pending checks after page 2 transitions, got %+v", ls.PendingChecks)
	}
	if len(ls.FailedChecks) != 1 || ls.FailedChecks[0] != "ci/to-fail" {
		t.Fatalf("expected only ci/to-fail in FailedChecks, got %+v", ls.FailedChecks)
	}
}

func TestPRGateWatcher_RewatchThenUnwatchInvalidatesInFlightTerminalRetry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-rwu-0001"
	started := make(chan struct{})
	release := make(chan struct{})
	var attempts atomic.Int32

	w := NewPRGateWatcher(svc, PRGateConfig{})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if attempts.Add(1) == 1 {
			close(started)
			<-release
			return errors.New("transient error on obsolete CLOSED retry")
		}
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1090, AgentID: "agent-rwu", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1090"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-rwu", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"state_changed:CLOSED"}, PRGateState{Repo: repo, PR: 1090, State: "CLOSED"}, []PRGateSubscriber{subInfo}, true)
	delete(w.watches, "tree-db/treedb-repo-mcp#1090")
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.deliverImmediate(ctx, items)
	}()

	<-started
	// While the CLOSED retry is in flight: rewatch (advances latestSubGen) then unwatch.
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1090, AgentID: "agent-rwu", SessionID: sessID}); err != nil {
		t.Fatalf("rewatch: %v", err)
	}
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: repo, PR: 1090, AgentID: "agent-rwu", SessionID: sessID}); err != nil {
		t.Fatalf("unwatch: %v", err)
	}
	close(release)
	<-done

	w.mu.Lock()
	pending := len(w.pendingByKey)
	w.mu.Unlock()
	if pending != 0 {
		t.Fatalf("expected obsolete CLOSED retry dropped after rewatch->unwatch, got pending=%d", pending)
	}
	w.flushPendingNotifications(ctx)
	if attempts.Load() != 1 {
		t.Fatalf("expected no retry attempt after rewatch->unwatch, got %d attempts", attempts.Load())
	}
}

func TestPRGateWatcher_MergeChecksByIDCapsRetainedUnobservedEntries(t *testing.T) {
	retained := make(map[string]string)
	for round := 0; round < 20; round++ {
		cur := make(map[string]string, 40)
		obs := make(map[string]struct{}, 40)
		for i := 0; i < 40; i++ {
			id := "CR_" + strconv.Itoa(round) + "_" + strconv.Itoa(i)
			cur[id] = "check-" + strconv.Itoa(i)
			obs[id] = struct{}{}
		}
		retained = mergeChecksByIDExcluding(retained, cur, obs)
		if len(retained) > maxPRGateRetainedChecks {
			t.Fatalf("round %d: retained %d checks, exceeds cap %d", round, len(retained), maxPRGateRetainedChecks)
		}
	}
	if len(retained) != maxPRGateRetainedChecks {
		t.Fatalf("expected retained capped at %d, got %d", maxPRGateRetainedChecks, len(retained))
	}
}

func TestPRGateWatcher_SharedSessionSecondAliasDoesNotSupersedeTerminalMerge(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-ss2-0001"
	const head = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{"number": 1091, "state": "MERGED", "headRefOid": head},
				},
			},
		})
	}))
	defer ts.Close()

	var delivered int
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, sub PRGateSubscriber, _, _, _, _, _, body string) error {
		if sub.SessionID == sessID && strings.Contains(body, "state_changed:MERGED") {
			delivered++
		}
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1091, AgentID: "alias-a", SessionID: sessID})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1091, AgentID: "alias-b", SessionID: sessID})

	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if delivered != 1 {
		t.Fatalf("expected 1 MERGED notification delivered to shared session, got %d", delivered)
	}
}

func TestPRGateWatcher_TransientPostFlushProviderErrorDoesNotDuplicate(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-tpf-0001"
	var calls atomic.Int32
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			n := calls.Add(1)
			if n == 2 {
				return nil, errors.New("transient coord provider blip")
			}
			return svcA, nil
		},
	})
	ctx := context.Background()
	sub := PRGateSubscriber{AgentID: "agent-tpf", SessionID: sessID, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	item := prGatePendingItem{
		key:        repo + "#1092",
		repo:       repo,
		pr:         1092,
		reasons:    []string{"state_changed:MERGED"},
		reasonsKey: "state_changed:MERGED",
		state:      PRGateState{Repo: repo, PR: 1092, State: "MERGED"},
		stateSeq:   1,
		sub:        sub,
		terminal:   true,
		expiresAt:  sub.ExpiresAt,
	}

	// Call 1 returns svcA (insert+publish+markers+flush succeed), call 2 returns transient error.
	w.deliverImmediate(ctx, []prGatePendingItem{item})
	// Retry (call 3+) returns svcA again -> must NOT insert/publish a duplicate message.
	w.flushPendingNotifications(ctx)

	inbox, err := svcA.Inbox(ctx, InboxOptions{AgentID: "agent-tpf", SessionID: sessID})
	if err != nil {
		t.Fatalf("svcA.Inbox: %v", err)
	}
	if inbox.UnreadCount != 1 {
		t.Fatalf("expected exactly 1 message persisted on svcA after transient post-flush provider error, got %d", inbox.UnreadCount)
	}
}

func TestPRGateWatcher_SharedSessionSiblingUnwatchDoesNotSupersedeTerminalOrNonterminal(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-epu-0001"
	const head = "cafebabecafebabecafebabecafebabecafebabe"

	t.Run("terminal_merge_after_sibling_unwatch", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{"number": 1093, "state": "MERGED", "headRefOid": head},
					},
				},
			})
		}))
		defer ts.Close()

		var delivered int
		w := NewPRGateWatcher(svc, PRGateConfig{
			Endpoint:   ts.URL + "/graphql",
			Token:      "tok",
			HTTPClient: ts.Client(),
		})
		w.sendNotifyFn = func(_ context.Context, sub PRGateSubscriber, _, _, _, _, _, body string) error {
			if sub.SessionID == sessID && strings.Contains(body, "state_changed:MERGED") {
				delivered++
			}
			return nil
		}

		ctx := context.Background()
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1093, AgentID: "alias-a", SessionID: sessID})
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1093, AgentID: "alias-b", SessionID: sessID})
		if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: repo, PR: 1093, AgentID: "alias-b", SessionID: sessID}); err != nil {
			t.Fatalf("Unwatch alias-b: %v", err)
		}
		if err := w.PollOnce(ctx); err != nil {
			t.Fatalf("PollOnce: %v", err)
		}
		if delivered != 1 {
			t.Fatalf("expected session S to receive MERGED after sibling alias-b unwatched, got %d", delivered)
		}
	})

	t.Run("nonterminal_retry_after_sibling_unwatch", func(t *testing.T) {
		var shouldFail atomic.Bool
		shouldFail.Store(true)
		var delivered atomic.Int32
		w := NewPRGateWatcher(svc, PRGateConfig{})
		w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
			if shouldFail.Load() {
				return errors.New("transient notify error")
			}
			delivered.Add(1)
			return nil
		}

		ctx := context.Background()
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1094, AgentID: "alias-a", SessionID: sessID})
		_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1094, AgentID: "alias-b", SessionID: sessID})

		w.mu.Lock()
		entry := w.watches[repo+"#1094"]
		subA := entry.subscribers[prGateSubscriberKey{agentLower: "alias-a", sessionLower: sessID}]
		subB := entry.subscribers[prGateSubscriberKey{agentLower: "alias-b", sessionLower: sessID}]
		items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1094, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subA, subB}, false)
		w.mu.Unlock()

		w.deliverImmediate(ctx, items)
		if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: repo, PR: 1094, AgentID: "alias-b", SessionID: sessID}); err != nil {
			t.Fatalf("Unwatch alias-b: %v", err)
		}
		shouldFail.Store(false)
		w.flushPendingNotifications(ctx)
		if delivered.Load() != 1 {
			t.Fatalf("expected nonterminal retry to deliver to session S after sibling alias-b unwatched, got %d", delivered.Load())
		}
	})
}

func TestPRGateWatcher_NewerPublishedMarkerFailureDropsOlderUnpublishedRetry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-npf-0001"
	sub, unsub, err := svc.SubscribeMessages("agent-npf", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	var failFlush atomic.Bool
	failFlush.Store(true)
	origFlush := svc.flushFn
	svc.flushFn = func() error {
		if failFlush.Load() {
			return errors.New("pre-publish outage")
		}
		if origFlush != nil {
			return origFlush()
		}
		return nil
	}
	var failMarkers atomic.Bool
	svc.prGatePutMarkerFn = func(key, raw []byte) error {
		if failMarkers.Load() {
			return errors.New("marker write failure")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1095, AgentID: "agent-npf", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches[repo+"#1095"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-npf", sessionLower: sessID}]
	now := time.Now()
	older := w.makePendingItems(now, entry, []string{"rollup_changed:PENDING"}, PRGateState{Repo: repo, PR: 1095, State: "OPEN", RollupState: "PENDING"}, []PRGateSubscriber{subInfo}, false)
	newer := w.makePendingItems(now.Add(time.Millisecond), entry, []string{"rollup_changed:SUCCESS"}, PRGateState{Repo: repo, PR: 1095, State: "OPEN", RollupState: "SUCCESS"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Older item fails before publishing (flush error simulated via readOnly toggle).
	svc.readOnly = true
	w.deliverImmediate(ctx, older)
	svc.readOnly = false

	// Newer item inserts + live-publishes, then fails marker persistence.
	failFlush.Store(false)
	failMarkers.Store(true)
	w.deliverImmediate(ctx, newer)

	w.mu.Lock()
	pendingNonRepair := len(w.pendingByKey)
	pendingRepairs := len(w.pendingMarkerRepairs)
	w.mu.Unlock()
	if pendingNonRepair != 0 || pendingRepairs != 1 {
		t.Fatalf("expected older unpublished retry dropped and newer marker repair kept, got pendingByKey=%d pendingMarkerRepairs=%d", pendingNonRepair, pendingRepairs)
	}

	// Flush must ONLY repair the newer message's markers and NOT publish the older one.
	failMarkers.Store(false)
	w.flushPendingNotifications(ctx)
	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 1 || !strings.Contains(msgs[0].Body, "SUCCESS") {
		t.Fatalf("expected only newer SUCCESS message persisted, got %+v", msgs)
	}
	if msgs[0].DeliveredBySession[sessID] == 0 {
		t.Fatalf("expected newer message live markers repaired, got %+v", msgs[0])
	}
}

func TestPRGateWatcher_SecondaryRateLimitWithPositiveRemainingIgnoresPrimaryReset(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	baseNow := time.Date(2026, 12, 20, 12, 30, 0, 0, time.UTC)
	farReset := baseNow.Add(50 * time.Minute)
	gov := &fakeQuotaObserver{nowFn: func() time.Time { return baseNow }}

	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run("status_"+strconv.Itoa(status), func(t *testing.T) {
			hdr := make(http.Header)
			hdr.Set("X-RateLimit-Remaining", "4999")
			hdr.Set("X-RateLimit-Reset", strconv.FormatInt(farReset.Unix(), 10))
			w := NewPRGateWatcher(svc, PRGateConfig{
				QuotaObserver: gov,
				NowFn:         func() time.Time { return baseNow },
			})
			rlErr := w.recordRateLimit(status, hdr, "You have exceeded a secondary rate limit", gov)
			maxExpected := baseNow.Add(defaultPRGateBackoff + 5*time.Second)
			if rlErr.ResetAt.After(maxExpected) {
				t.Fatalf("expected short fallback backoff (<= %s), got %s (used 50m primary reset!)", maxExpected, rlErr.ResetAt)
			}
			gov.mu.Lock()
			gotResetHdr := gov.lastHdr.Get("X-RateLimit-Reset")
			gotRemHdr := gov.lastHdr.Get("X-RateLimit-Remaining")
			gov.mu.Unlock()
			if gotResetHdr != "" || gotRemHdr != "" {
				t.Fatalf("expected primary reset/remaining headers stripped for secondary limit, got reset=%q rem=%q", gotResetHdr, gotRemHdr)
			}
		})
	}
}

func TestPRGateWatcher_RetentionCapEvictionDoesNotEmitPendingCheckRemoved(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "2468ace02468ace02468ace02468ace02468ace0"
	makeNodes := func(start, end int) []map[string]any {
		out := make([]map[string]any, 0, end-start)
		for i := start; i < end; i++ {
			out = append(out, map[string]any{
				"__typename": "CheckRun",
				"id":         "CR_" + strconv.Itoa(1000+i),
				"name":       "ci/job-" + strconv.Itoa(i),
				"status":     "IN_PROGRESS",
				"conclusion": "",
			})
		}
		return out
	}

	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			if poll.Load() == 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]any{{"message": "page 2 failed"}},
				})
				return
			}
			cur, _ := req.Variables["cursor"].(string)
			start, next, hasNext := 100, "p3", true
			if cur == "p3" {
				start, next, hasNext = 200, "", false
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"commits": map[string]any{
								"nodes": []map[string]any{{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": next},
												"nodes":    makeNodes(start, start+100),
											},
										},
									},
								}},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1096, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "PENDING",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "p2"},
											"nodes":    makeNodes(0, 100),
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1096, AgentID: "agent-cap300", SessionID: "session-cap300-01"})

	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	poll.Store(2)
	_ = w.PollOnce(ctx)
	poll.Store(3)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 3 (complete recovery): %v", err)
	}

	for _, b := range bodies {
		if strings.Contains(b, "pending_check_removed") || strings.Contains(b, "pending_check_added") {
			t.Fatalf("retention cap eviction/recovery must not emit spurious pending check add/remove, got %q", b)
		}
	}
	w.mu.Lock()
	evictedAfterRecovery := len(w.watches["tree-db/treedb-repo-mcp#1096"].evictedPending)
	w.mu.Unlock()
	if evictedAfterRecovery != 0 {
		t.Fatalf("expected evictedPending cleared after complete recovery, got %d", evictedAfterRecovery)
	}
}

func TestPRGateWatcher_RetentionCapRecoveryDistinguishesFailedChecks(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "1357913579135791357913579135791357913579"
	makeNodes := func(start, end int) []map[string]any {
		out := make([]map[string]any, 0, end-start)
		for i := start; i < end; i++ {
			out = append(out, map[string]any{
				"__typename": "CheckRun",
				"id":         "CR_F_" + strconv.Itoa(1000+i),
				"name":       "ci/fail-" + strconv.Itoa(i),
				"status":     "COMPLETED",
				"conclusion": "FAILURE",
			})
		}
		return out
	}

	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			if poll.Load() == 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"errors": []map[string]any{{"message": "page 2 failed"}},
				})
				return
			}
			cur, _ := req.Variables["cursor"].(string)
			start, next, hasNext := 100, "p3", true
			nodes := makeNodes(start, start+100)
			if cur == "p3" {
				start, next, hasNext = 200, "", false
				nodes = makeNodes(start, start+100)
				if poll.Load() == 4 {
					nodes = append(nodes, makeNodes(301, 302)...)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"commits": map[string]any{
								"nodes": []map[string]any{{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": next},
												"nodes":    nodes,
											},
										},
									},
								}},
							},
						},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1113, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "FAILURE",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "p2"},
											"nodes":    makeNodes(0, 100),
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1113, AgentID: "agent-capf", SessionID: "session-capf-0001"})

	// Poll 1: complete 300 failed checks. Poll 2: incomplete page 1 (evicts 44).
	// Poll 3: complete recovery with unchanged 300 failed checks -> NO add/remove.
	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	poll.Store(2)
	_ = w.PollOnce(ctx)
	poll.Store(3)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 3: %v", err)
	}
	for _, b := range bodies {
		if strings.Contains(b, "failed_check_removed") || strings.Contains(b, "failed_check_added") {
			t.Fatalf("unchanged retention-cap recovery must not emit spurious failed check add/remove, got %q", b)
		}
	}

	// Poll 4: brand-new failing check ci/fail-301 MUST emit failed_check_added:ci/fail-301.
	poll.Store(4)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 4: %v", err)
	}
	foundNew := false
	for _, b := range bodies {
		if strings.Contains(b, "failed_check_added:ci/fail-301") {
			foundNew = true
			break
		}
	}
	if !foundNew {
		t.Fatalf("expected genuine new failure failed_check_added:ci/fail-301, got %+v", bodies)
	}
}

func TestPRGateWatcher_ThreadIDBoundedAndDistinctForLongRepo(t *testing.T) {
	longRepo := "org-name/" + strings.Repeat("r", 111) // 120 chars total
	if len(longRepo) != 120 {
		t.Fatalf("expected 120-char repo slug, got %d", len(longRepo))
	}
	t1 := prGateThreadID(longRepo, 101)
	t2 := prGateThreadID(longRepo, 102)
	if len([]rune(t1)) > 120 || len([]rune(t2)) > 120 {
		t.Fatalf("expected thread IDs <= 120 runes, got %d (%q) and %d (%q)", len([]rune(t1)), t1, len([]rune(t2)), t2)
	}
	if t1 == t2 {
		t.Fatalf("expected distinct thread IDs for PR 101 and 102, both got %q", t1)
	}
	if !strings.HasSuffix(t1, "#101") || !strings.HasSuffix(t2, "#102") {
		t.Fatalf("expected thread IDs to preserve PR numbers, got %q and %q", t1, t2)
	}
	if short := prGateThreadID("tree-db/treedb-repo-mcp", 654); short != "pr-gate:tree-db/treedb-repo-mcp#654" {
		t.Fatalf("expected exact short thread ID, got %q", short)
	}
}

func TestPRGateWatcher_BodySecondaryRateLimitWithPositiveRemainingUsesShortBackoff(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	baseNow := time.Date(2026, 12, 20, 12, 40, 0, 0, time.UTC)
	farReset := baseNow.Add(50 * time.Minute)
	gov := &fakeQuotaObserver{nowFn: func() time.Time { return baseNow }}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// HTTP 200 with NO rate-limit HTTP headers; remaining=4999 and resetAt=+50m are ONLY in data.rateLimit.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{
					"limit":     5000,
					"remaining": 4999,
					"resetAt":   farReset.Format(time.RFC3339),
				},
			},
			"errors": []map[string]any{
				{"type": "RATE_LIMITED", "message": "You have exceeded a secondary rate limit"},
			},
		})
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      ts.URL + "/graphql",
		Token:         "tok",
		HTTPClient:    ts.Client(),
		QuotaObserver: gov,
		NowFn:         func() time.Time { return baseNow },
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1097, AgentID: "agent-bsr", SessionID: "session-bsr-0001"})

	err := w.PollOnce(ctx)
	var rlErr *PRGateRateLimitError
	if !errors.As(err, &rlErr) {
		t.Fatalf("expected PRGateRateLimitError, got %v", err)
	}
	maxExpected := baseNow.Add(defaultPRGateBackoff + 5*time.Second)
	if rlErr.ResetAt.After(maxExpected) {
		t.Fatalf("expected short fallback backoff (<= %s), got %s (used 50m body resetAt!)", maxExpected, rlErr.ResetAt)
	}
	gov.mu.Lock()
	gotResetHdr := gov.lastHdr.Get("X-RateLimit-Reset")
	gotRemHdr := gov.lastHdr.Get("X-RateLimit-Remaining")
	gov.mu.Unlock()
	if gotResetHdr != "" || gotRemHdr != "" {
		t.Fatalf("expected primary reset/remaining stripped on body secondary limit, got reset=%q rem=%q", gotResetHdr, gotRemHdr)
	}
}

func TestPRGateWatcher_CompletenessRecoveryNotifiesDespiteOtherFieldError(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "fedcba9876543210fedcba9876543210fedcba98"
	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if poll.Load() == 1 {
			// Poll 1: checks incomplete (field error on commits).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{
					{"message": "commits error", "path": []string{"r0", "p0", "commits"}},
				},
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number": 1098, "state": "OPEN", "headRefOid": head,
						},
					},
				},
			})
			return
		}
		// Poll 2: checks recover to complete while unrelated comments field errors!
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "comments error", "path": []string{"r0", "p0", "comments"}},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1098, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "NONE",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
											"nodes":    []any{},
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1098, AgentID: "agent-cr", SessionID: "session-cr-00001"})

	poll.Store(1)
	_ = w.PollOnce(ctx)
	poll.Store(2)
	_ = w.PollOnce(ctx)

	found := false
	for _, b := range bodies {
		if strings.Contains(b, "checks_incomplete_changed:false") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected checks_incomplete_changed:false notification despite comments error, got %+v", bodies)
	}
}

func TestPRGateWatcher_LatestMarkerFailureDeliveredAfterStoreSwap(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	const sessID = "session-lmf-0001"
	const repo = "tree-db/treedb-repo-mcp"
	subA, unsubA, err := svcA.SubscribeMessages("agent-lmf", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("svcA.SubscribeMessages: %v", err)
	}
	defer unsubA()
	_ = drainSub(subA.Ch)

	svcA.prGatePutMarkerFn = func(key, raw []byte) error {
		return errors.New("injected marker failure on store A")
	}

	var curMu sync.Mutex
	curSvc := svcA
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			return curSvc, nil
		},
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1099, AgentID: "agent-lmf", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1099"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-lmf", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1099, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Item 1 (latest notification) fails marker persistence on store A;
	// enqueueRetryItemLocked records deliveredSeq == item.stateSeq.
	w.deliverImmediate(ctx, items)
	w.mu.Lock()
	repairCount := len(w.pendingMarkerRepairs)
	w.mu.Unlock()
	if repairCount != 1 {
		t.Fatalf("expected 1 queued marker repair on store A, got %d", repairCount)
	}

	// Swap active service to store B with no newer transition delivered.
	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()
	w.flushPendingNotifications(ctx)

	inboxB, err := svcB.Inbox(ctx, InboxOptions{AgentID: "agent-lmf", SessionID: sessID})
	if err != nil {
		t.Fatalf("svcB.Inbox: %v", err)
	}
	if inboxB.UnreadCount != 1 {
		t.Fatalf("expected latest marker-failed notification delivered on store B after swap, got %d messages", inboxB.UnreadCount)
	}
}

func TestPRGateWatcher_MarkerFailureThenFlushFailureStaysInRepairQueue(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const sessID = "session-mff-0001"
	const repo = "tree-db/treedb-repo-mcp"
	sub, unsub, err := svc.SubscribeMessages("agent-mff", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	var markerAttempts atomic.Int32
	svc.prGatePutMarkerFn = func(key, raw []byte) error {
		if markerAttempts.Add(1) == 1 {
			return errors.New("injected marker failure on attempt 1")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}
	origFlushFn := svc.flushFn
	var failFlush atomic.Bool
	var flushAttempts atomic.Int32
	svc.flushFn = func() error {
		flushAttempts.Add(1)
		if failFlush.Load() {
			return errors.New("injected flush failure on attempt 2")
		}
		if origFlushFn != nil {
			return origFlushFn()
		}
		return svc.flushManagerAllWithRetry()
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1100, AgentID: "agent-mff", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1100"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-mff", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1100, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Attempt 1: insert + live publish succeed, marker write fails.
	w.deliverImmediate(ctx, items)
	if markerAttempts.Load() != 1 || flushAttempts.Load() != 0 {
		t.Fatalf("attempt 1: expected marker=1 flush=0, got marker=%d flush=%d", markerAttempts.Load(), flushAttempts.Load())
	}

	// Attempt 2: marker repair succeeds, flush fails -> MUST stay in pendingMarkerRepairs!
	failFlush.Store(true)
	w.flushPendingNotifications(ctx)
	if markerAttempts.Load() != 2 || flushAttempts.Load() != 1 {
		t.Fatalf("attempt 2: expected marker=2 flush=1, got marker=%d flush=%d", markerAttempts.Load(), flushAttempts.Load())
	}
	w.mu.Lock()
	repairsAfterFlushFail := len(w.pendingMarkerRepairs)
	nonRepairsAfterFlushFail := len(w.pendingByKey)
	var queued prGatePendingItem
	for _, it := range w.pendingMarkerRepairs {
		queued = it
	}
	w.mu.Unlock()
	if repairsAfterFlushFail != 1 || nonRepairsAfterFlushFail != 0 || !queued.markersPersisted || queued.flushed {
		t.Fatalf("expected item retained in pendingMarkerRepairs with markersPersisted=true flushed=false, got repairs=%d nonRepairs=%d item=%+v", repairsAfterFlushFail, nonRepairsAfterFlushFail, queued)
	}

	// Attempt 3: flush succeeds -> drained cleanly, still 1 message and 1 live push.
	failFlush.Store(false)
	w.flushPendingNotifications(ctx)
	if markerAttempts.Load() != 2 || flushAttempts.Load() != 2 {
		t.Fatalf("attempt 3: expected marker=2 flush=2, got marker=%d flush=%d", markerAttempts.Load(), flushAttempts.Load())
	}
	w.mu.Lock()
	repairsAfterFlushOK := len(w.pendingMarkerRepairs)
	w.mu.Unlock()
	if repairsAfterFlushOK != 0 {
		t.Fatalf("expected pendingMarkerRepairs drained after flush success, got %d", repairsAfterFlushOK)
	}
	if live := drainSub(sub.Ch); len(live) != 1 {
		t.Fatalf("expected exactly 1 live push across all attempts, got %d", len(live))
	}
	if msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10}); len(msgs) != 1 {
		t.Fatalf("expected exactly 1 persisted message, got %d", len(msgs))
	}
}

func TestPRGateWatcher_SwapThenInsertFailureOnNewStoreRetriesAndSucceeds(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	const sessID = "session-sir-0001"
	const repo = "tree-db/treedb-repo-mcp"
	subA, unsubA, err := svcA.SubscribeMessages("agent-sir", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("svcA.SubscribeMessages: %v", err)
	}
	defer unsubA()
	_ = drainSub(subA.Ch)

	svcA.prGatePutMarkerFn = func(key, raw []byte) error {
		return errors.New("injected marker failure on store A")
	}

	var curMu sync.Mutex
	curSvc := svcA
	var failStoreB atomic.Bool
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			if curSvc == svcB && failStoreB.Load() {
				// Simulate transient unavailability/insert failure before insert on store B.
				return nil, errors.New("store B temporarily unavailable")
			}
			return curSvc, nil
		},
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1101, AgentID: "agent-sir", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1101"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-sir", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1101, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Attempt 1 on store A: insert+publish succeed, marker write fails.
	w.deliverImmediate(ctx, items)

	// Swap to store B; first retry fails before insert (migratedFromSwap must keep it queued).
	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()
	failStoreB.Store(true)
	w.flushPendingNotifications(ctx)

	// Store B recovers; second retry MUST deliver cleanly on store B.
	failStoreB.Store(false)
	w.flushPendingNotifications(ctx)

	inboxB, err := svcB.Inbox(ctx, InboxOptions{AgentID: "agent-sir", SessionID: sessID})
	if err != nil {
		t.Fatalf("svcB.Inbox: %v", err)
	}
	if inboxB.UnreadCount != 1 {
		t.Fatalf("expected migrated notification delivered on store B after transient failure, got %d messages", inboxB.UnreadCount)
	}
}

func TestPRGateWatcher_LimitOneWaiterLeavesSecondUpdateForPiggyback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const sessID = "session-low-0001"
	const repo = "tree-db/treedb-repo-mcp"
	ctx := context.Background()

	// Start a limit=1 mcp-wait long-poll waiter on sessID.
	waitDone := make(chan WaitMessagesResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:       "agent-low",
			SessionID:     sessID,
			Repo:          repo,
			Transport:     "mcp-wait",
			Limit:         1,
			MarkDelivered: true,
			Timeout:       2 * time.Second,
		})
		waitErrCh <- wErr
		waitDone <- res
	}()

	// Wait until the waiter subscriber is registered on the broker.
	deadline := time.Now().Add(time.Second)
	for svc.broker.StreamCount("agent-low") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if svc.broker.StreamCount("agent-low") == 0 {
		t.Fatal("timed out waiting for WaitForMessages subscriber")
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1102, AgentID: "agent-low", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1102"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-low", sessionLower: sessID}]
	now := time.Now()
	item1 := w.makePendingItems(now, entry, []string{"rollup_changed:PENDING"}, PRGateState{Repo: repo, PR: 1102, State: "OPEN", RollupState: "PENDING"}, []PRGateSubscriber{subInfo}, false)
	item2 := w.makePendingItems(now.Add(time.Millisecond), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1102, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Deliver two updates while the limit=1 waiter is active.
	w.deliverImmediate(ctx, append(item1, item2...))

	wRes := <-waitDone
	if wErr := <-waitErrCh; wErr != nil {
		t.Fatalf("WaitForMessages: %v", wErr)
	}
	if len(wRes.Messages) != 1 {
		t.Fatalf("expected limit=1 waiter to return 1 message, got %d", len(wRes.Messages))
	}

	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 2 {
		t.Fatalf("expected 2 persisted messages, got %d", len(msgs))
	}
	returnedID := wRes.Messages[0].ID
	var unreturnedID string
	for _, m := range msgs {
		if m.ID == returnedID {
			if _, ok := m.DeliveredBySession[sessID]; !ok {
				t.Fatalf("expected returned message %s marked delivered for session %s", m.ID, sessID)
			}
			continue
		}
		unreturnedID = m.ID
		if _, ok := m.DeliveredBySession[sessID]; ok {
			t.Fatalf("expected unreturned message %s NOT prematurely marked delivered for session %s", m.ID, sessID)
		}
	}

	piggy := svc.PopPiggybackMessagesForSession(ctx, "agent-low", sessID, 10)
	foundUnreturned := false
	for _, pm := range piggy {
		if pm.ID == unreturnedID {
			foundUnreturned = true
			break
		}
	}
	if !foundUnreturned {
		t.Fatalf("expected unreturned message %s visible to PopPiggybackMessagesForSession, got %+v", unreturnedID, piggy)
	}
}

func TestPRGateWatcher_MarkerFailureSuppressesDuplicatePiggyback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const sessID = "session-pdp-0001"
	const repo = "tree-db/treedb-repo-mcp"
	ctx := context.Background()

	sub, unsub, err := svc.SubscribeMessages("agent-pdp", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	var failMarker atomic.Bool
	failMarker.Store(true)
	svc.prGatePutMarkerFn = func(key, raw []byte) error {
		if failMarker.Load() {
			return errors.New("injected marker failure")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1103, AgentID: "agent-pdp", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1103"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-pdp", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1103, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Deliver: live push succeeds, persisted marker write fails.
	w.deliverImmediate(ctx, items)
	if live := drainSub(sub.Ch); len(live) != 1 {
		t.Fatalf("expected 1 live push delivery, got %d", len(live))
	}

	// Piggyback before repair retry MUST NOT emit a duplicate.
	if piggy := svc.PopPiggybackMessagesForSession(ctx, "agent-pdp", sessID, 10); len(piggy) != 0 {
		t.Fatalf("expected 0 duplicate piggyback messages while live marker write pending, got %+v", piggy)
	}

	// Once repair persists markers, pendingLiveDelivered is cleared and stored marker is present.
	failMarker.Store(false)
	w.flushPendingNotifications(ctx)
	svc.mu.RLock()
	pendingLen := len(svc.pendingLiveDelivered)
	svc.mu.RUnlock()
	if pendingLen != 0 {
		t.Fatalf("expected pendingLiveDelivered cleared after marker repair, got %d", pendingLen)
	}
	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("expected 1 persisted message, got %d", len(msgs))
	}
	if _, ok := msgs[0].DeliveredBySession[sessID]; !ok {
		t.Fatalf("expected DeliveredBySession[%q] persisted after repair, got %+v", sessID, msgs[0].DeliveredBySession)
	}
}

func TestPRGateWatcher_BatchedFlushOncePerService(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	ctx := context.Background()

	origFlushFn := svc.flushFn
	var flushCount atomic.Int32
	svc.flushFn = func() error {
		flushCount.Add(1)
		if origFlushFn != nil {
			return origFlushFn()
		}
		return svc.flushManagerAllWithRetry()
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	subs := []struct {
		agent string
		sess  string
	}{
		{"agent-bf-1", "session-bf-0001"},
		{"agent-bf-2", "session-bf-0002"},
		{"agent-bf-3", "session-bf-0003"},
	}
	for _, s := range subs {
		if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1104, AgentID: s.agent, SessionID: s.sess}); err != nil {
			t.Fatalf("Watch %s: %v", s.agent, err)
		}
	}

	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1104"]
	var targets []PRGateSubscriber
	for _, s := range subs {
		targets = append(targets, entry.subscribers[prGateSubscriberKey{agentLower: s.agent, sessionLower: s.sess}])
	}
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:SUCCESS"}, PRGateState{Repo: repo, PR: 1104, State: "OPEN", RollupState: "SUCCESS"}, targets, false)
	w.mu.Unlock()

	w.deliverImmediate(ctx, items)

	if got := flushCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 batched flushUnlocked call for 3 recipients on same service, got %d", got)
	}
	for _, s := range subs {
		inb, err := svc.Inbox(ctx, InboxOptions{AgentID: s.agent, SessionID: s.sess})
		if err != nil {
			t.Fatalf("Inbox %s: %v", s.agent, err)
		}
		if inb.UnreadCount != 1 {
			t.Fatalf("expected 1 unread message for %s, got %d", s.agent, inb.UnreadCount)
		}
	}
}

func TestPRGateWatcher_SwapToSameDatabasePreservesMsgIDWithoutDuplicate(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open treedb: %v", err)
	}
	defer func() { _ = closeFn() }()
	mgr := collections.NewCollectionManager(backend)
	flushDB := func() error {
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}
	svcA, err := OpenOnManager(mgr, flushDB, false)
	if err != nil {
		t.Fatalf("OpenOnManager svcA: %v", err)
	}
	defer svcA.Close()
	svcB, err := OpenOnManager(mgr, flushDB, false)
	if err != nil {
		t.Fatalf("OpenOnManager svcB: %v", err)
	}
	defer svcB.Close()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-sdb-0001"
	var curMu sync.Mutex
	curSvc := svcA
	var swapped atomic.Bool
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			return curSvc, nil
		},
	})
	origFlushFn := svcA.flushFn
	svcA.flushFn = func() error {
		// Flush durably onto the shared persistent DB, then simulate svcA being
		// replaced by svcB backed by the exact same database.
		if err := origFlushFn(); err != nil {
			return err
		}
		if swapped.CompareAndSwap(false, true) {
			curMu.Lock()
			curSvc = svcB
			curMu.Unlock()
		}
		return nil
	}

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1105, AgentID: "agent-sdb", SessionID: sessID})
	w.mu.Lock()
	entry := w.watches[repo+"#1105"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-sdb", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1105, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Attempt 1 flushes durably to dbDir and swaps to svcB (same dbDir).
	w.deliverImmediate(ctx, items)
	// Retry on svcB MUST recognize the retained msgID already exists and NOT duplicate it.
	w.flushPendingNotifications(ctx)

	curMu.Lock()
	finalSvc := curSvc
	curMu.Unlock()
	msgs := finalSvc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 persisted message after same-DB service replacement, got %d", len(msgs))
	}
}

func TestPRGateWatcher_RevalidatesSubscriptionAfterBlockingCoordProvider(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-rvc-0001"

	providerEntered := make(chan struct{})
	providerRelease := make(chan struct{})
	var blockOnce atomic.Bool
	blockOnce.Store(true)

	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			if blockOnce.CompareAndSwap(true, false) {
				close(providerEntered)
				<-providerRelease
			}
			return svc, nil
		},
	})

	ctx := context.Background()
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1106, AgentID: "agent-rvc", SessionID: sessID}); err != nil {
		t.Fatalf("Watch 1: %v", err)
	}
	w.mu.Lock()
	entry := w.watches[repo+"#1106"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-rvc", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"state_changed:CLOSED"}, PRGateState{Repo: repo, PR: 1106, State: "CLOSED"}, []PRGateSubscriber{subInfo}, true)
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.deliverImmediate(ctx, items)
	}()

	// Wait until deliverNotificationItemEx is blocked inside CoordProvider, then
	// replace the subscription (simulating reopen + rewatch while provider blocked).
	<-providerEntered
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: repo, PR: 1106, AgentID: "agent-rvc", SessionID: sessID}); err != nil {
		t.Fatalf("Unwatch: %v", err)
	}
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1106, AgentID: "agent-rvc", SessionID: sessID}); err != nil {
		t.Fatalf("Watch 2: %v", err)
	}
	close(providerRelease)
	<-done

	inb, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-rvc", SessionID: sessID})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if inb.UnreadCount != 0 {
		t.Fatalf("expected obsolete CLOSED notification dropped after rewatch during blocked CoordProvider, got %d messages", inb.UnreadCount)
	}
}

func TestPRGateWatcher_PersistentMarkerFailurePrunesPendingOnExpiry(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-pmf-0001"
	ctx := context.Background()

	sub, unsub, err := svc.SubscribeMessages("agent-pmf", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	var markerAttempts atomic.Int32
	svc.prGatePutMarkerFn = func(key, raw []byte) error {
		markerAttempts.Add(1)
		return errors.New("persistent marker failure")
	}

	w := NewPRGateWatcher(svc, PRGateConfig{
		NowFn: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		},
	})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1107, AgentID: "agent-pmf", SessionID: sessID})
	w.mu.Lock()
	entry := w.watches[repo+"#1107"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-pmf", sessionLower: sessID}]
	items := w.makePendingItems(curNow, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1107, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Attempt 1 inserts + publishes + fails marker write.
	w.deliverImmediate(ctx, items)
	// Advance past message TTL (default 7 days) and exhaust remaining retries.
	nowMu.Lock()
	curNow = curNow.Add(8 * 24 * time.Hour)
	nowMu.Unlock()
	for i := 0; i < maxPRGateNotifyAttempts; i++ {
		w.flushPendingNotifications(ctx)
	}

	if got := markerAttempts.Load(); got != int32(maxPRGateNotifyAttempts) {
		t.Fatalf("expected %d marker attempts through retry exhaustion, got %d", maxPRGateNotifyAttempts, got)
	}
	svc.mu.RLock()
	pendingLen := len(svc.pendingLiveDelivered)
	svc.mu.RUnlock()
	if pendingLen != 0 {
		t.Fatalf("expected expired pendingLiveDelivered entry pruned after retry exhaustion, got %d", pendingLen)
	}
}

func TestPRGateWatcher_MarkerFailureSameDatabaseSwapRepairsMarkersWithoutDuplicate(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open treedb: %v", err)
	}
	defer func() { _ = closeFn() }()
	mgr := collections.NewCollectionManager(backend)
	flushDB := func() error {
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}
	svcA, err := OpenOnManager(mgr, flushDB, false)
	if err != nil {
		t.Fatalf("OpenOnManager svcA: %v", err)
	}
	defer svcA.Close()
	svcB, err := OpenOnManager(mgr, flushDB, false)
	if err != nil {
		t.Fatalf("OpenOnManager svcB: %v", err)
	}
	defer svcB.Close()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-msd-0001"
	subA, unsubA, err := svcA.SubscribeMessages("agent-msd", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("svcA.SubscribeMessages: %v", err)
	}
	defer unsubA()
	_ = drainSub(subA.Ch)

	svcA.prGatePutMarkerFn = func(key, raw []byte) error {
		return errors.New("injected marker failure on store A")
	}

	var curMu sync.Mutex
	curSvc := svcA
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			return curSvc, nil
		},
	})

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1108, AgentID: "agent-msd", SessionID: sessID})
	w.mu.Lock()
	entry := w.watches[repo+"#1108"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-msd", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1108, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Attempt 1 on svcA: insert + live push succeed, marker write fails.
	w.deliverImmediate(ctx, items)
	if live := drainSub(subA.Ch); len(live) != 1 {
		t.Fatalf("expected 1 live push on svcA, got %d", len(live))
	}

	// Swap to svcB backed by the exact same database (svcB has empty pendingLiveDelivered).
	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()

	// Retry on svcB MUST merge the retained pendingMarkerRec into the existing
	// record without inserting or publishing a duplicate.
	w.flushPendingNotifications(ctx)

	if piggy := svcB.PopPiggybackMessagesForSession(ctx, "agent-msd", sessID, 10); len(piggy) != 0 {
		t.Fatalf("expected 0 duplicate piggyback messages on svcB after marker repair, got %+v", piggy)
	}
	msgs := svcB.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 1 {
		t.Fatalf("expected exactly 1 persisted message on svcB, got %d", len(msgs))
	}
	if _, ok := msgs[0].DeliveredBySession[sessID]; !ok {
		t.Fatalf("expected DeliveredBySession[%q] repaired on svcB, got %+v", sessID, msgs[0].DeliveredBySession)
	}
}

func TestPRGateWatcher_WaiterAndPiggybackClaimExclusively(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-wpc-0001"
	ctx := context.Background()

	enteredLiveRecv := make(chan struct{})
	var liveOnce atomic.Bool
	liveOnce.Store(true)
	svc.waitBeforeLiveRecvFn = func() {
		if liveOnce.CompareAndSwap(true, false) {
			close(enteredLiveRecv)
		}
	}
	waiterPaused := make(chan struct{})
	releaseWaiter := make(chan struct{})
	var pauseOnce atomic.Bool
	pauseOnce.Store(true)
	svc.waitBeforeClaimFn = func() {
		if pauseOnce.CompareAndSwap(true, false) {
			close(waiterPaused)
			<-releaseWaiter
		}
	}

	waitDone := make(chan WaitMessagesResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:       "agent-wpc",
			SessionID:     sessID,
			Repo:          repo,
			Transport:     "mcp-wait",
			Limit:         1,
			MarkDelivered: true,
			Timeout:       2 * time.Second,
		})
		waitErrCh <- wErr
		waitDone <- res
	}()

	select {
	case <-enteredLiveRecv:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WaitForMessages to finish initial inbox check")
	}

	w := NewPRGateWatcher(svc, PRGateConfig{})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1109, AgentID: "agent-wpc", SessionID: sessID})
	w.mu.Lock()
	entry := w.watches[repo+"#1109"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-wpc", sessionLower: sessID}]
	now := time.Now()
	item1 := w.makePendingItems(now, entry, []string{"rollup_changed:PENDING"}, PRGateState{Repo: repo, PR: 1109, State: "OPEN", RollupState: "PENDING"}, []PRGateSubscriber{subInfo}, false)
	item2 := w.makePendingItems(now.Add(time.Millisecond), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1109, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Publish update 1; waiter receives it from sub.Ch and pauses before claiming.
	w.deliverImmediate(ctx, item1)
	select {
	case <-waiterPaused:
	case <-time.After(2 * time.Second):
		close(releaseWaiter)
		t.Fatal("timed out waiting for waiter to pause before live claim")
	}

	// Concurrent piggyback claims update 1 while waiter is paused.
	piggy := svc.PopPiggybackMessagesForSession(ctx, "agent-wpc", sessID, 10)
	if len(piggy) != 1 {
		close(releaseWaiter)
		t.Fatalf("expected piggyback to claim update 1, got %d messages", len(piggy))
	}

	// Resume waiter and publish update 2; waiter MUST skip already-claimed update 1
	// and exclusively claim/return update 2.
	close(releaseWaiter)
	w.deliverImmediate(ctx, item2)

	var wRes WaitMessagesResult
	select {
	case wRes = <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WaitForMessages result")
	}
	var wErr error
	select {
	case wErr = <-waitErrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WaitForMessages error")
	}
	if wErr != nil {
		t.Fatalf("WaitForMessages: %v", wErr)
	}
	if len(wRes.Messages) != 1 {
		t.Fatalf("expected WaitForMessages to return 1 message (update 2), got %+v", wRes.Messages)
	}
	if wRes.Messages[0].ID == piggy[0].ID {
		t.Fatalf("WaitForMessages duplicated piggyback-claimed message %s", piggy[0].ID)
	}
}

func TestWaitForMessages_SkipsDeliveredBeforeLimit(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-sdl-0001"
	ctx := context.Background()

	// Send two unread messages (older msg1, newer msg2) with no live waiters.
	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-sdl",
		ToAgentID:   "agent-sdl",
		Repo:        repo,
		Subject:     "older",
		Body:        "older body",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-sdl",
		ToAgentID:   "agent-sdl",
		Repo:        repo,
		Subject:     "newer",
		Body:        "newer body",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	// Deliver ONLY the newer message (msg2) via piggyback (leaving msg1 undelivered, both unread).
	piggy := svc.PopPiggybackMessagesForSession(ctx, "agent-sdl", sessID, 1)
	if len(piggy) != 1 || piggy[0].ID != msg2.ID {
		t.Fatalf("expected piggyback(limit=1) to deliver newer msg2=%s, got %+v", msg2.ID, piggy)
	}

	// WaitForMessages(limit=1) MUST exclude delivered msg2 before applying limit
	// and immediately return older undelivered msg1 without blocking to timeout.
	start := time.Now()
	wRes, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID:       "agent-sdl",
		SessionID:     sessID,
		Repo:          repo,
		Transport:     "mcp-wait",
		Limit:         1,
		MarkDelivered: true,
		Timeout:       2 * time.Second,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if wRes.TimedOut || len(wRes.Messages) != 1 || wRes.Messages[0].ID != msg1.ID {
		t.Fatalf("expected immediate return of older undelivered msg1=%s, got %+v", msg1.ID, wRes)
	}
	if elapsed > time.Second {
		t.Fatalf("expected immediate return without waiting for timeout, took %s", elapsed)
	}
}

func TestWaitForMessages_ConsecutiveLimitOneWithoutAck(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-cl1-0001"
	ctx := context.Background()

	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cl1",
		ToAgentID:   "agent-cl1",
		Repo:        repo,
		Subject:     "older",
		Body:        "older body",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cl1",
		ToAgentID:   "agent-cl1",
		Repo:        repo,
		Subject:     "newer",
		Body:        "newer body",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	// Two consecutive limit=1 waits without acknowledging MUST return newest then older.
	res1, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID:       "agent-cl1",
		SessionID:     sessID,
		Repo:          repo,
		Transport:     "mcp-wait",
		Limit:         1,
		MarkDelivered: true,
		Timeout:       2 * time.Second,
	})
	if err != nil || res1.TimedOut || len(res1.Messages) != 1 || res1.Messages[0].ID != msg2.ID {
		t.Fatalf("wait 1 expected newest msg2=%s, got err=%v res=%+v", msg2.ID, err, res1)
	}
	res2, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID:       "agent-cl1",
		SessionID:     sessID,
		Repo:          repo,
		Transport:     "mcp-wait",
		Limit:         1,
		MarkDelivered: true,
		Timeout:       2 * time.Second,
	})
	if err != nil || res2.TimedOut || len(res2.Messages) != 1 || res2.Messages[0].ID != msg1.ID {
		t.Fatalf("wait 2 expected older msg1=%s, got err=%v res=%+v", msg1.ID, err, res2)
	}
}

func TestWaitForMessages_RetainsLiveArrivalWhenInboxClaimLosesRace(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-rla-0001"
	ctx := context.Background()

	// Pre-existing unread message in inbox snapshot.
	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rla",
		ToAgentID:   "agent-rla",
		Repo:        repo,
		Subject:     "snapshot",
		Body:        "snapshot body",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}

	afterInbox := make(chan struct{})
	releaseWaiter := make(chan struct{})
	var pauseOnce atomic.Bool
	pauseOnce.Store(true)
	svc.waitAfterInboxFn = func() {
		if pauseOnce.CompareAndSwap(true, false) {
			close(afterInbox)
			<-releaseWaiter
		}
	}

	waitDone := make(chan WaitMessagesResult, 1)
	waitErrCh := make(chan error, 1)
	start := time.Now()
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:       "agent-rla",
			SessionID:     sessID,
			Repo:          repo,
			Transport:     "mcp-wait",
			Limit:         1,
			MarkDelivered: true,
			Timeout:       2 * time.Second,
		})
		waitErrCh <- wErr
		waitDone <- res
	}()

	// Pause right after Inbox snapshot (which saw msg1) and before sub.Ch drain.
	<-afterInbox
	// Deliver msg2 live into sub.Ch while msg1 is claimed via piggyback so the
	// initial inbox snapshot loses its claim race.
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rla",
		ToAgentID:   "agent-rla",
		Repo:        repo,
		Subject:     "live arrival",
		Body:        "live arrival body",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}
	piggy := svc.PopPiggybackMessagesForSession(ctx, "agent-rla", sessID, 1)
	if len(piggy) == 0 {
		t.Fatal("expected piggyback to claim a message during paused waiter")
	}
	claimedByPiggy := piggy[0].ID
	wantByWaiter := msg2.ID
	if claimedByPiggy == msg2.ID {
		wantByWaiter = msg1.ID
	}

	close(releaseWaiter)
	wRes := <-waitDone
	elapsed := time.Since(start)
	if wErr := <-waitErrCh; wErr != nil {
		t.Fatalf("WaitForMessages: %v", wErr)
	}
	if wRes.TimedOut || len(wRes.Messages) != 1 || wRes.Messages[0].ID != wantByWaiter {
		t.Fatalf("expected waiter to return %s without timing out (piggy claimed %s), got %+v", wantByWaiter, claimedByPiggy, wRes)
	}
	if elapsed > time.Second {
		t.Fatalf("expected immediate return without waiting for timeout, took %s", elapsed)
	}
}

func TestPRGateWatcher_PostRepairTransientProviderErrorMigratesToReplacementStore(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-prv-0001"

	origFlushA := svcA.flushFn
	var failFlushOnce atomic.Bool
	failFlushOnce.Store(true)
	svcA.flushFn = func() error {
		if failFlushOnce.CompareAndSwap(true, false) {
			return errors.New("injected initial flush failure on svcA")
		}
		if origFlushA != nil {
			return origFlushA()
		}
		return svcA.flushManagerAllWithRetry()
	}

	var curMu sync.Mutex
	curSvc := svcA
	var transientErr atomic.Bool
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			if transientErr.CompareAndSwap(true, false) {
				return nil, errors.New("transient post-repair provider failure")
			}
			return curSvc, nil
		},
	})

	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1110, AgentID: "agent-prv", SessionID: sessID})
	w.mu.Lock()
	entry := w.watches[repo+"#1110"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-prv", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1110, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Attempt 1: insert + publish succeed on svcA, flush fails (deliveredSeq == stateSeq).
	w.deliverImmediate(ctx, items)

	// Attempt 2: repair flush succeeds on svcA, post-flush activeService() fails transiently.
	// pendingVerify MUST keep the item in pendingMarkerRepairs!
	transientErr.Store(true)
	w.flushPendingNotifications(ctx)
	w.mu.Lock()
	repairs := len(w.pendingMarkerRepairs)
	w.mu.Unlock()
	if repairs != 1 {
		t.Fatalf("expected item retained in pendingMarkerRepairs for post-repair verification, got %d", repairs)
	}

	// Attempt 3: provider now returns replacement store svcB -> MUST migrate and deliver!
	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()
	w.flushPendingNotifications(ctx)

	inbB, err := svcB.Inbox(ctx, InboxOptions{AgentID: "agent-prv", SessionID: sessID})
	if err != nil {
		t.Fatalf("svcB.Inbox: %v", err)
	}
	if inbB.UnreadCount != 1 {
		t.Fatalf("expected notification migrated and delivered on svcB, got %d messages", inbB.UnreadCount)
	}
}

func TestWaitForMessages_LiveClaimWriteFailureReturnsMessageWithoutTimeout(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-lcf-0001"
	ctx := context.Background()

	var putAttempts atomic.Int32
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		putAttempts.Add(1)
		return errors.New("injected claim marker write failure")
	}

	waitDone := make(chan WaitMessagesResult, 1)
	waitErrCh := make(chan error, 1)
	start := time.Now()
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:       "agent-lcf",
			SessionID:     sessID,
			Repo:          repo,
			Transport:     "mcp-wait",
			Limit:         1,
			MarkDelivered: true,
			Timeout:       2 * time.Second,
		})
		waitErrCh <- wErr
		waitDone <- res
	}()

	deadline := time.Now().Add(time.Second)
	for svc.broker.StreamCount("agent-lcf") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if svc.broker.StreamCount("agent-lcf") == 0 {
		t.Fatal("timed out waiting for WaitForMessages subscriber")
	}

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-lcf",
		ToAgentID:   "agent-lcf",
		Repo:        repo,
		Subject:     "live write fail",
		Body:        "must still be returned",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	wRes := <-waitDone
	elapsed := time.Since(start)
	if wErr := <-waitErrCh; wErr != nil {
		t.Fatalf("WaitForMessages: %v", wErr)
	}
	if wRes.TimedOut || len(wRes.Messages) != 1 || wRes.Messages[0].ID != msg.ID {
		t.Fatalf("expected live message %s returned despite claim write failure, got %+v", msg.ID, wRes)
	}
	if putAttempts.Load() < 2 {
		t.Fatalf("expected bounded retry of incomplete claim, got %d attempt(s)", putAttempts.Load())
	}
	if elapsed > time.Second {
		t.Fatalf("expected immediate return without waiting for timeout, took %s", elapsed)
	}
}

func TestPRGateWatcher_EarlierCodexMarkerCacheExpiresAndRevalidates(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "abababababababababababababababababababab"
	const updatedAt = "2026-12-20T13:00:00Z"
	var earlierState atomic.Value
	earlierState.Store("clean")
	var page2Calls atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before:") {
			page2Calls.Add(1)
			st := earlierState.Load().(string)
			body := `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`
			if st == "findings" {
				body = `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":true,"has_unresolved_findings":true}} -->`
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": "c0"},
								"nodes": []map[string]any{{
									"id":        "IC_older",
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"updatedAt": updatedAt,
									"body":      body,
								}},
							},
						},
					},
				},
			})
			return
		}
		// Page 1 is strictly unchanged across all polls (same headSHA, updatedAt,
		// totalCount=31, startCursor, and trailing comment fingerprint).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1112,
						"state":      "OPEN",
						"headRefOid": head,
						"updatedAt":  updatedAt,
						"comments": map[string]any{
							"totalCount": 31,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "c1"},
							"nodes": []map[string]any{{
								"id":        "IC_last",
								"updatedAt": updatedAt,
								"body":      "unrelated trailing comment",
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
		NowFn: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		},
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1112, AgentID: "agent-cmce", SessionID: "session-cmce-0001"})

	// Poll 1: fetches earlier page and caches "clean".
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce 1: %v", err)
	}
	if got := page2Calls.Load(); got != 1 {
		t.Fatalf("expected 1 backward scan on poll 1, got %d", got)
	}

	// Poll 2 within TTL: reuses cache without another backward scan.
	earlierState.Store("findings")
	nowMu.Lock()
	curNow = curNow.Add(codexMarkerCacheTTL / 2)
	nowMu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce 2: %v", err)
	}
	if got := page2Calls.Load(); got != 1 {
		t.Fatalf("expected cache reuse within TTL (still 1 backward scan), got %d", got)
	}

	// Poll 3 after TTL expires: rescans despite identical page-1 metadata and emits findings.
	nowMu.Lock()
	curNow = curNow.Add(codexMarkerCacheTTL)
	nowMu.Unlock()
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce 3: %v", err)
	}
	if got := page2Calls.Load(); got != 2 {
		t.Fatalf("expected revalidation backward scan after TTL expiry (2 total), got %d", got)
	}
	found := false
	for _, b := range bodies {
		if strings.Contains(b, "codex_review_state_changed:findings") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected codex_review_state_changed:findings after cache TTL expiry, got %+v", bodies)
	}
}

func TestWaitForMessages_PartialClaimRetryPreservesBothMessages(t *testing.T) {
	t.Run("inbox_path", func(t *testing.T) {
		svc, cleanup := openTestCoord(t)
		defer cleanup()

		const repo = "tree-db/treedb-repo-mcp"
		const sessID = "session-pcri-0001"
		ctx := context.Background()

		m1, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-pcr", ToAgentID: "agent-pcri", Repo: repo, Subject: "m1", Body: "body1",
		})
		if err != nil {
			t.Fatalf("SendMessage m1: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		m2, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-pcr", ToAgentID: "agent-pcri", Repo: repo, Subject: "m2", Body: "body2",
		})
		if err != nil {
			t.Fatalf("SendMessage m2: %v", err)
		}

		// Succeed on first marker write, fail once on the second, succeed on retry.
		var writes atomic.Int32
		svc.markDeliveredPutFn = func(key, raw []byte) error {
			if writes.Add(1) == 2 {
				return errors.New("transient failure on second message marker")
			}
			return svc.putDoc(svc.msgCol, key, raw)
		}

		res, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: "agent-pcri", SessionID: sessID, Repo: repo,
			Transport: "mcp-wait", Limit: 2, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		if err != nil || res.TimedOut || len(res.Messages) != 2 {
			t.Fatalf("expected both messages [%s, %s] preserved across partial claim retry, got err=%v res=%+v", m1.ID, m2.ID, err, res)
		}
		got := map[string]bool{res.Messages[0].ID: true, res.Messages[1].ID: true}
		if !got[m1.ID] || !got[m2.ID] {
			t.Fatalf("expected both %s and %s, got %+v", m1.ID, m2.ID, got)
		}
		if writes.Load() != 3 {
			t.Fatalf("expected 3 marker writes (A ok, B fail, B retry ok), got %d", writes.Load())
		}
	})

	t.Run("live_path", func(t *testing.T) {
		svc, cleanup := openTestCoord(t)
		defer cleanup()

		const repo = "tree-db/treedb-repo-mcp"
		const sessID = "session-pcrl-0001"
		ctx := context.Background()

		var writes atomic.Int32
		svc.markDeliveredPutFn = func(key, raw []byte) error {
			if writes.Add(1) == 2 {
				return errors.New("transient failure on second live message marker")
			}
			return svc.putDoc(svc.msgCol, key, raw)
		}

		afterInbox := make(chan struct{})
		releaseWaiter := make(chan struct{})
		var pauseOnce atomic.Bool
		pauseOnce.Store(true)
		svc.waitAfterInboxFn = func() {
			if pauseOnce.CompareAndSwap(true, false) {
				close(afterInbox)
				<-releaseWaiter
			}
		}

		// Queue an initial message so the waiter enters waitAfterInboxFn (empty
		// after piggyback claim), then push two live messages into sub.Ch.
		seed, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-pcr", ToAgentID: "agent-pcrl", Repo: repo, Subject: "seed", Body: "seed",
		})
		if err != nil {
			t.Fatalf("SendMessage seed: %v", err)
		}

		waitDone := make(chan WaitMessagesResult, 1)
		waitErrCh := make(chan error, 1)
		go func() {
			res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
				AgentID: "agent-pcrl", SessionID: sessID, Repo: repo,
				Transport: "mcp-wait", Limit: 2, MarkDelivered: true, Timeout: 2 * time.Second,
			})
			waitErrCh <- wErr
			waitDone <- res
		}()

		<-afterInbox
		// Claim seed via piggyback so inbox claim returns empty and waiter falls
		// through to the retained live arrivals in drainedLive.
		if p := svc.PopPiggybackMessagesForSession(ctx, "agent-pcrl", sessID, 1); len(p) != 1 || p[0].ID != seed.ID {
			t.Fatalf("expected piggyback to claim seed=%s, got %+v", seed.ID, p)
		}
		m1, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-pcr", ToAgentID: "agent-pcrl", Repo: repo, Subject: "live1", Body: "body1",
		})
		if err != nil {
			t.Fatalf("SendMessage m1: %v", err)
		}
		m2, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-pcr", ToAgentID: "agent-pcrl", Repo: repo, Subject: "live2", Body: "body2",
		})
		if err != nil {
			t.Fatalf("SendMessage m2: %v", err)
		}
		close(releaseWaiter)

		res := <-waitDone
		if wErr := <-waitErrCh; wErr != nil {
			t.Fatalf("WaitForMessages: %v", wErr)
		}
		if res.TimedOut || len(res.Messages) != 2 {
			t.Fatalf("expected both live messages [%s, %s] preserved across partial claim retry, got %+v", m1.ID, m2.ID, res)
		}
		got := map[string]bool{res.Messages[0].ID: true, res.Messages[1].ID: true}
		if !got[m1.ID] || !got[m2.ID] {
			t.Fatalf("expected both %s and %s, got %+v", m1.ID, m2.ID, got)
		}
	})
}

func TestWaitForMessages_ContentionBeyondEightLostClaimsReturnsRemaining(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-c8l-0001"
	ctx := context.Background()

	// Seed 10 unread messages so the competing consumer can win 9 consecutive
	// races before leaving message #10 for the waiter.
	for i := 0; i < 10; i++ {
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-c8l", ToAgentID: "agent-c8l", Repo: repo,
			Subject: "msg-" + strconv.Itoa(i), Body: "body",
		}); err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		time.Sleep(time.Millisecond)
	}

	var lostRaces atomic.Int32
	svc.waitAfterInboxFn = func() {
		if lostRaces.Add(1) <= 9 {
			_ = svc.PopPiggybackMessagesForSession(ctx, "agent-c8l", sessID, 1)
		}
	}

	start := time.Now()
	res, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: "agent-c8l", SessionID: sessID, Repo: repo,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if res.TimedOut || len(res.Messages) != 1 {
		t.Fatalf("expected remaining unread message returned after >8 lost claims, got %+v", res)
	}
	if lostRaces.Load() < 10 {
		t.Fatalf("expected at least 10 inbox attempts (9 lost + 1 won), got %d", lostRaces.Load())
	}
	if elapsed > time.Second {
		t.Fatalf("expected immediate return without waiting for timeout, took %s", elapsed)
	}
}

func TestPRGateWatcher_EvictedCheckObservedSucceedingEmitsRemoval(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "9988776655443322110099887766554433221100"
	const evictedID = "CR_EVICT_001"
	const evictedName = "ci/evicted-job"

	makePendingNodes := func(prefix string, start, end int) []map[string]any {
		out := make([]map[string]any, 0, end-start)
		for i := start; i < end; i++ {
			out = append(out, map[string]any{
				"__typename": "CheckRun",
				"id":         prefix + "_" + strconv.Itoa(1000+i),
				"name":       "ci/job-" + strconv.Itoa(i),
				"status":     "IN_PROGRESS",
				"conclusion": "",
			})
		}
		return out
	}

	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{{"message": "page 2 failed"}},
			})
			return
		}
		var nodes []map[string]any
		switch poll.Load() {
		case 1:
			// Complete? Use a single page of 257 checks (256 others + evictedID).
			nodes = append(makePendingNodes("CR_A", 0, 256), map[string]any{
				"__typename": "CheckRun",
				"id":         evictedID,
				"name":       evictedName,
				"status":     "IN_PROGRESS",
				"conclusion": "",
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"r0": map[string]any{
						"p0": map[string]any{
							"number": 1114, "state": "OPEN", "headRefOid": head,
							"commits": map[string]any{
								"nodes": []map[string]any{{
									"commit": map[string]any{
										"oid": head,
										"statusCheckRollup": map[string]any{
											"state": "PENDING",
											"contexts": map[string]any{
												"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
												"nodes":    nodes,
											},
										},
									},
								}},
							},
						},
					},
				},
			})
			return
		case 2:
			// Incomplete poll: 256 fresh pending checks push evictedID into evictedPending.
			nodes = makePendingNodes("CR_B", 0, 256)
		case 3:
			// Still incomplete with unchanged PENDING rollup, but explicitly observes
			// evictedID transitioning to SUCCESS -> MUST emit pending_check_removed!
			nodes = []map[string]any{{
				"__typename": "CheckRun",
				"id":         evictedID,
				"name":       evictedName,
				"status":     "COMPLETED",
				"conclusion": "SUCCESS",
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1114, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "PENDING",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "p2"},
											"nodes":    nodes,
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1114, AgentID: "agent-evr", SessionID: "session-evr-0001"})

	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	poll.Store(2)
	_ = w.PollOnce(ctx)
	w.mu.Lock()
	_, isEvicted := w.watches["tree-db/treedb-repo-mcp#1114"].evictedPending[evictedID]
	w.mu.Unlock()
	if !isEvicted {
		t.Fatalf("expected %s to be tracked in evictedPending after poll 2", evictedID)
	}

	bodies = nil
	poll.Store(3)
	_ = w.PollOnce(ctx)
	found := false
	for _, b := range bodies {
		if strings.Contains(b, "pending_check_removed:"+evictedName) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected pending_check_removed:%s when evicted check succeeded during incomplete poll, got %+v", evictedName, bodies)
	}
}

func TestPRGateWatcher_PendingOverflowDoesNotSuppressNewFailedCheck(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "5566778899aabbccddeeff001122334455667788"
	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		nodes := []map[string]any{
			{"__typename": "CheckRun", "id": "CR_FAIL_OLD", "name": "ci/old-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
		}
		if poll.Load() == 2 {
			nodes = append(nodes, map[string]any{
				"__typename": "CheckRun",
				"id":         "CR_FAIL_NEW",
				"name":       "ci/new-fail",
				"status":     "COMPLETED",
				"conclusion": "FAILURE",
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1115, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "FAILURE",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
											"nodes":    nodes,
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1115, AgentID: "agent-pof", SessionID: "session-pof-0001"})

	// Poll 1: baseline FAILURE rollup with ci/old-fail.
	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	// Simulate pending-only eviction overflow (failed-check history remains complete).
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1115"]
	entry.evictedPendingOverflow = true
	w.mu.Unlock()

	// Poll 2: new failed check ci/new-fail appears while rollup stays FAILURE.
	poll.Store(2)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	found := false
	for _, b := range bodies {
		if strings.Contains(b, "failed_check_added:ci/new-fail") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected failed_check_added:ci/new-fail despite pending-only overflow, got %+v", bodies)
	}
}

func TestPRGateWatcher_SupersededMarkerFailureSameDatabaseSwapRepairsMarkers(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open treedb: %v", err)
	}
	defer func() { _ = closeFn() }()
	mgr := collections.NewCollectionManager(backend)
	flushDB := func() error {
		if err := mgr.FlushAll(); err != nil {
			return err
		}
		return backend.Checkpoint()
	}
	svcA, err := OpenOnManager(mgr, flushDB, false)
	if err != nil {
		t.Fatalf("OpenOnManager svcA: %v", err)
	}
	defer svcA.Close()
	svcB, err := OpenOnManager(mgr, flushDB, false)
	if err != nil {
		t.Fatalf("OpenOnManager svcB: %v", err)
	}
	defer svcB.Close()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-sms-0001"
	subA, unsubA, err := svcA.SubscribeMessages("agent-sms", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("svcA.SubscribeMessages: %v", err)
	}
	defer unsubA()
	_ = drainSub(subA.Ch)

	var failMarker atomic.Bool
	failMarker.Store(true)
	svcA.prGatePutMarkerFn = func(key, raw []byte) error {
		if failMarker.Load() {
			return errors.New("injected marker failure on item 1")
		}
		return svcA.putDoc(svcA.msgCol, key, raw)
	}

	var curMu sync.Mutex
	curSvc := svcA
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			return curSvc, nil
		},
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1116, AgentID: "agent-sms", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches[repo+"#1116"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-sms", sessionLower: sessID}]
	now := time.Now()
	item1 := w.makePendingItems(now, entry, []string{"rollup_changed:PENDING"}, PRGateState{Repo: repo, PR: 1116, State: "OPEN", RollupState: "PENDING"}, []PRGateSubscriber{subInfo}, false)
	item2 := w.makePendingItems(now.Add(time.Millisecond), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1116, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Item 1: live push succeeds, marker write fails on svcA.
	w.deliverImmediate(ctx, item1)
	live1 := drainSub(subA.Ch)
	if len(live1) != 1 {
		t.Fatalf("expected 1 live push for item 1, got %d", len(live1))
	}

	// Item 2 (newer transition) succeeds completely on svcA, advancing deliveredSeq past item 1.
	failMarker.Store(false)
	w.deliverImmediate(ctx, item2)
	_ = drainSub(subA.Ch)

	// Swap to svcB backed by the exact same DB (empty pendingLiveDelivered).
	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()

	// Retry MUST still repair item 1's markers on the existing DB record even
	// though item 2 already superseded it, preventing duplicate piggyback delivery.
	w.flushPendingNotifications(ctx)

	if piggy := svcB.PopPiggybackMessagesForSession(ctx, "agent-sms", sessID, 10); len(piggy) != 0 {
		t.Fatalf("expected 0 duplicate piggyback messages on svcB after superseded same-DB marker repair, got %+v", piggy)
	}
	msgs := svcB.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	if len(msgs) != 2 {
		t.Fatalf("expected exactly 2 persisted messages (no duplicate insert), got %d", len(msgs))
	}
	for _, m := range msgs {
		if _, ok := m.DeliveredBySession[sessID]; !ok {
			t.Fatalf("expected DeliveredBySession[%q] persisted on message %s, got %+v", sessID, m.ID, m.DeliveredBySession)
		}
	}
}

func TestClaimDeliveredWithRetry_MixedOutcomeWithClosureExcludesCompetingClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-moc-0001"
	ctx := context.Background()

	mk := func(subj string) MessageRecord {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-moc", ToAgentID: "agent-moc", Repo: repo, Subject: subj, Body: subj,
		})
		if err != nil {
			t.Fatalf("SendMessage %s: %v", subj, err)
		}
		time.Sleep(time.Millisecond)
		return m
	}
	msgA := mk("A-claimed")
	msgB := mk("B-competing")
	msgC := mk("C-fail-then-close")

	// Pre-claim B for the same canonical session (simulating competing consumer).
	svc.MarkDeliveredForSession(ctx, "agent-moc", sessID, []string{msgB.ID}, "piggyback")

	// Fail write on C, then close the service before retry runs so the retry
	// returns complete=false with no failed IDs.
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		if string(key) == msgC.ID {
			// markDeliveredForSessionDetailed already holds s.lockWrite().
			svc.closed = true
			return errors.New("injected write failure on C before close")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}

	got := svc.claimDeliveredWithRetry("agent-moc", sessID, []MessageRecord{msgA, msgB, msgC}, "mcp-wait")
	gotIDs := make(map[string]bool, len(got))
	for _, m := range got {
		gotIDs[m.ID] = true
	}
	if !gotIDs[msgA.ID] || !gotIDs[msgC.ID] || gotIDs[msgB.ID] || len(got) != 2 {
		t.Fatalf("expected exactly [A=%s, C=%s] (excluding competing claim B=%s), got %+v", msgA.ID, msgC.ID, msgB.ID, gotIDs)
	}
}

func TestPRGateWatcher_FailedOverflowStillNotifiesNewFailure(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "7788990011223344556677889900112233445566"
	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		nodes := []map[string]any{
			{"__typename": "CheckRun", "id": "CR_FO_OLD", "name": "ci/old-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
		}
		if poll.Load() == 2 {
			nodes = append(nodes, map[string]any{
				"__typename": "CheckRun",
				"id":         "CR_FO_NEW",
				"name":       "ci/new-fail",
				"status":     "COMPLETED",
				"conclusion": "FAILURE",
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1117, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "FAILURE",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
											"nodes":    nodes,
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1117, AgentID: "agent-fof", SessionID: "session-fof-0001"})

	poll.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 1: %v", err)
	}
	// Simulate failed-check eviction overflow.
	w.mu.Lock()
	entry := w.watches["tree-db/treedb-repo-mcp#1117"]
	entry.evictedFailedOverflow = true
	w.mu.Unlock()

	poll.Store(2)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("Poll 2: %v", err)
	}
	found := false
	for _, b := range bodies {
		if strings.Contains(b, "failed_check_overflow_changed") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected conservative failed_check_overflow_changed notification under failed overflow, got %+v", bodies)
	}
}

func TestPRGateWatcher_SwappedStoreRetryVisibleAfterAdvancedCursor(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-sac-0001"
	ctx := context.Background()

	// Fail flush on svcA so insert succeeds with an older timestamp ID, flush fails.
	svcA.flushFn = func() error {
		return errors.New("injected flush failure on svcA")
	}

	var curMu sync.Mutex
	curSvc := svcA
	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			curMu.Lock()
			defer curMu.Unlock()
			return curSvc, nil
		},
	})
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1118, AgentID: "agent-sac", SessionID: sessID})

	w.mu.Lock()
	entry := w.watches[repo+"#1118"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-sac", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1118, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	// Attempt 1 inserts on svcA (with older ID), flush fails.
	w.deliverImmediate(ctx, items)

	// Swap to replacement DB svcB (no record for old ID) and insert an intervening
	// message after a short delay so consumer cursor advances past the old ID.
	time.Sleep(5 * time.Millisecond)
	intervening, err := svcB.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-sac", ToAgentID: "agent-sac", Repo: repo, Subject: "intervening", Body: "intervening",
	})
	if err != nil {
		t.Fatalf("SendMessage intervening: %v", err)
	}
	time.Sleep(5 * time.Millisecond)

	curMu.Lock()
	curSvc = svcB
	curMu.Unlock()
	w.flushPendingNotifications(ctx)

	// Consumer polling after intervening.ID MUST receive the migrated notification.
	wRes, err := svcB.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID:       "agent-sac",
		SessionID:     sessID,
		Repo:          repo,
		AfterID:       intervening.ID,
		Transport:     "mcp-wait",
		Limit:         1,
		MarkDelivered: true,
		Timeout:       500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if wRes.TimedOut || len(wRes.Messages) != 1 || wRes.Messages[0].ID <= intervening.ID {
		t.Fatalf("expected migrated notification visible after AfterID=%s, got %+v", intervening.ID, wRes)
	}
}

func TestPRGateWatcher_PreservesCommentCacheDuringPartialChecksFailure(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "3344556677889900aabbccddeeff001122334455"
	const updatedAt = "2026-12-20T14:00:00Z"
	var backwardCalls atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "before:") {
			backwardCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"repository": map[string]any{
						"pullRequest": map[string]any{
							"comments": map[string]any{
								"pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": "c0"},
								"nodes": []map[string]any{{
									"id":        "IC_older",
									"author":    map[string]any{"login": "chatgpt-codex-connector[bot]"},
									"updatedAt": updatedAt,
									"body":      `<!-- codex-review-state:v1 {"code_review":{"commit_sha":"` + head + `","status":"completed","has_any_findings":false,"has_unresolved_findings":false}} -->`,
								}},
							},
						},
					},
				},
			})
			return
		}
		// Persistent field-level error on commits, while comments pagination succeeds cleanly.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]any{
				{"message": "persistent commits error", "path": []string{"r0", "p0", "commits"}},
			},
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number":     1119,
						"state":      "OPEN",
						"headRefOid": head,
						"updatedAt":  updatedAt,
						"comments": map[string]any{
							"totalCount": 31,
							"pageInfo":   map[string]any{"hasPreviousPage": true, "startCursor": "c1"},
							"nodes": []map[string]any{{
								"id":        "IC_last",
								"updatedAt": updatedAt,
								"body":      "unrelated trailing comment",
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	baseNow := time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
		NowFn:      func() time.Time { return baseNow },
	})
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1119, AgentID: "agent-pcp", SessionID: "session-pcp-0001"})

	// Poll 1 (initial partial snapshot) populates commentsCache via backward scan.
	_ = w.PollOnce(ctx)
	if got := backwardCalls.Load(); got != 1 {
		t.Fatalf("expected 1 backward comment scan on poll 1, got %d", got)
	}
	// Poll 2 (persistent checks error, non-substantive) MUST reuse cached comment scan.
	_ = w.PollOnce(ctx)
	if got := backwardCalls.Load(); got != 1 {
		t.Fatalf("expected commentsCache preserved across partial checks failure (still 1 scan), got %d", got)
	}
}

func TestPRGateWatcher_LargeHTTPErrorBodyBoundedInStatusAndList(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	hugeBody := strings.Repeat("upstream-502-error\n", 10000) // ~190 KiB
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, hugeBody)
	}))
	defer ts.Close()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	ctx := context.Background()
	for pr := 1120; pr < 1125; pr++ {
		if _, err := w.Watch(ctx, PRGateWatchInput{
			Repo:      "tree-db/treedb-repo-mcp",
			PR:        pr,
			AgentID:   "agent-leb",
			SessionID: "session-leb-0001",
		}); err != nil {
			t.Fatalf("Watch %d: %v", pr, err)
		}
	}

	_ = w.PollOnce(ctx)

	listRes := w.List("")
	raw, err := json.Marshal(listRes)
	if err != nil {
		t.Fatalf("json.Marshal listRes: %v", err)
	}
	if len(raw) > 8192 {
		t.Fatalf("expected bounded serialized List response for 5 watches after large HTTP error, got %d bytes", len(raw))
	}
	for _, watch := range listRes.Watches {
		if len(watch.LastError) > maxPRGateErrorBytes {
			t.Fatalf("watch #%d LastError exceeds %d bytes: got %d (%q)", watch.PR, maxPRGateErrorBytes, len(watch.LastError), watch.LastError)
		}
		if strings.ContainsAny(watch.LastError, "\n\r") {
			t.Fatalf("expected whitespace-normalized LastError, got %q", watch.LastError)
		}
	}
}

func TestWaitForMessages_AdvancingCursorReturnsOldestFirst(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-aco-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-aco", ToAgentID: "agent-aco", Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-aco", ToAgentID: "agent-aco", Repo: repo, Subject: "first", Body: "first",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-aco", ToAgentID: "agent-aco", Repo: repo, Subject: "second", Body: "second",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	res1, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: "agent-aco", SessionID: sessID, Repo: repo,
		AfterID: seed.ID, Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || res1.TimedOut || len(res1.Messages) != 1 || res1.Messages[0].ID != msg1.ID {
		t.Fatalf("wait 1 expected oldest after cursor msg1=%s, got err=%v res=%+v", msg1.ID, err, res1)
	}

	res2, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: "agent-aco", SessionID: sessID, Repo: repo,
		AfterID: res1.Messages[0].ID, Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || res2.TimedOut || len(res2.Messages) != 1 || res2.Messages[0].ID != msg2.ID {
		t.Fatalf("wait 2 after advancing cursor expected msg2=%s, got err=%v res=%+v", msg2.ID, err, res2)
	}
}

func TestRebindSessionPush_PreservesThreadAndPriorityFilters(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-rbt-0001"
	const mcpSess = "mcp-rebind-filter-001"
	ctx := context.Background()

	deliverUnread := true
	sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
		AgentID:       "",
		Transport:     "watch",
		MCPSessionID:  mcpSess,
		Repo:          repo,
		ThreadID:      "thread-match",
		Priority:      "high",
		DeliverUnread: &deliverUnread,
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}
	defer unsub()

	nonMatchThread, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rbt", ToAgentID: "agent-rbt", Repo: repo,
		ThreadID: "thread-other", Priority: "high", Subject: "wrong-thread", Body: "x",
	})
	if err != nil {
		t.Fatalf("SendMessage nonMatchThread: %v", err)
	}
	nonMatchPrio, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rbt", ToAgentID: "agent-rbt", Repo: repo,
		ThreadID: "thread-match", Priority: "normal", Subject: "wrong-prio", Body: "y",
	})
	if err != nil {
		t.Fatalf("SendMessage nonMatchPrio: %v", err)
	}
	matching, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rbt", ToAgentID: "agent-rbt", Repo: repo,
		ThreadID: "thread-match", Priority: "high", Subject: "match", Body: "z",
	})
	if err != nil {
		t.Fatalf("SendMessage matching: %v", err)
	}

	svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-rbt", sessID, "host-a", repo, 1)

	got := drainSub(sub.Ch)
	if len(got) != 1 || got[0].ID != matching.ID {
		t.Fatalf("expected rebind replay to deliver only matching msg %s, got %+v", matching.ID, got)
	}

	// Non-matching messages MUST NOT have been marked delivered to sessID.
	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	for _, m := range msgs {
		if m.ID == nonMatchThread.ID || m.ID == nonMatchPrio.ID {
			if _, ok := m.DeliveredBySession[sessID]; ok {
				t.Fatalf("expected non-matching message %s NOT marked delivered for session %s", m.ID, sessID)
			}
		}
	}

	// Direct TryDeliverToSubscription must also reject non-matching thread/priority.
	if svc.broker.TryDeliverToSubscription(strings.ToLower(mcpSess), "agent-rbt", sub.ID, sub.BindGen, nonMatchThread) {
		t.Fatal("expected TryDeliverToSubscription to reject non-matching thread")
	}
	if svc.broker.TryDeliverToSubscription(strings.ToLower(mcpSess), "agent-rbt", sub.ID, sub.BindGen, nonMatchPrio) {
		t.Fatal("expected TryDeliverToSubscription to reject non-matching priority")
	}
}

func TestPRGateWatcher_OversizedReasonsKeepValidJSONAndState(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const head = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	const sessID = "session-ovr-0001"
	reasons := make([]string, 300)
	for i := range reasons {
		reasons[i] = "failed_check_added:ci/very-long-check-name-" + strconv.Itoa(i) + "-" + strings.Repeat("x", 180)
	}

	var captured string
	w := NewPRGateWatcher(svc, PRGateConfig{})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		captured = body
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1125, AgentID: "agent-ovr", SessionID: sessID})
	w.mu.Lock()
	entry := w.watches[repo+"#1125"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-ovr", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, reasons, PRGateState{
		Repo:        repo,
		PR:          1125,
		State:       "OPEN",
		HeadSHA:     head,
		RollupState: "FAILURE",
	}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()
	w.deliverImmediate(ctx, items)

	if captured == "" {
		t.Fatal("expected notification body captured")
	}
	if n := len([]rune(captured)); n > 16000 {
		t.Fatalf("expected encoded body <= 16000 runes, got %d", n)
	}
	var decoded struct {
		Reasons        []string    `json:"reasons"`
		ReasonsOmitted int         `json:"reasons_omitted"`
		State          PRGateState `json:"state"`
	}
	if err := json.Unmarshal([]byte(captured), &decoded); err != nil {
		t.Fatalf("expected valid JSON body, got unmarshal error: %v", err)
	}
	if decoded.ReasonsOmitted <= 0 {
		t.Fatalf("expected reasons_omitted > 0, got %d", decoded.ReasonsOmitted)
	}
	if len(decoded.Reasons) == 0 || !strings.Contains(decoded.Reasons[len(decoded.Reasons)-1], "more reasons") {
		t.Fatalf("expected trailing summary reason, got %+v", decoded.Reasons)
	}
	if decoded.State.State != "OPEN" || decoded.State.HeadSHA != head {
		t.Fatalf("expected state snapshot preserved, got %+v", decoded.State)
	}
}

func TestWaitForMessages_CancelledBeforeClaimLeavesMessageForNextWaiter(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-cbc-0001"
	msg, err := svc.SendMessage(context.Background(), SendMessageInput{
		FromAgentID: "sender-cbc", ToAgentID: "agent-cbc", Repo: repo, Subject: "keep-me", Body: "body",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	var cancelOnce atomic.Bool
	cancelOnce.Store(true)
	svc.waitAfterInboxFn = func() {
		if cancelOnce.CompareAndSwap(true, false) {
			cancel1()
		}
	}

	_, err = svc.WaitForMessages(ctx1, WaitMessagesOptions{
		AgentID: "agent-cbc", SessionID: sessID, Repo: repo,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from first waiter, got %v", err)
	}

	// Second waiter MUST still claim and receive the message because the cancelled
	// waiter checked ctx.Err() under s.lockWrite() before mutating delivery markers.
	res2, err := svc.WaitForMessages(context.Background(), WaitMessagesOptions{
		AgentID: "agent-cbc", SessionID: sessID, Repo: repo,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || res2.TimedOut || len(res2.Messages) != 1 || res2.Messages[0].ID != msg.ID {
		t.Fatalf("expected second waiter to claim msg %s after first canceled, got err=%v res=%+v", msg.ID, err, res2)
	}
}

func TestPRGateWatcher_PendingOverflowNotifiesNewPendingCheck(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const head = "abcdef0123456789abcdef0123456789abcdef01"
	var poll atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"errors": []map[string]any{{"message": "page 2 failed"}},
			})
			return
		}
		nodes := []map[string]any{
			{"__typename": "CheckRun", "id": "CR_PO_OLD", "name": "ci/old-pending", "status": "IN_PROGRESS", "conclusion": ""},
		}
		if poll.Load() == 2 {
			nodes = append(nodes, map[string]any{
				"__typename": "CheckRun",
				"id":         "CR_PO_NEW",
				"name":       "ci/new-pending",
				"status":     "IN_PROGRESS",
				"conclusion": "",
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1126, "state": "OPEN", "headRefOid": head,
						"commits": map[string]any{
							"nodes": []map[string]any{{
								"commit": map[string]any{
									"oid": head,
									"statusCheckRollup": map[string]any{
										"state": "PENDING",
										"contexts": map[string]any{
											"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "p2"},
											"nodes":    nodes,
										},
									},
								},
							}},
						},
					},
				},
			},
		})
	}))
	defer ts.Close()

	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:   ts.URL + "/graphql",
		Token:      "tok",
		HTTPClient: ts.Client(),
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		bodies = append(bodies, body)
		return nil
	}
	ctx := context.Background()
	_, _ = w.Watch(ctx, PRGateWatchInput{Repo: "tree-db/treedb-repo-mcp", PR: 1126, AgentID: "agent-pno", SessionID: "session-pno-0001"})

	poll.Store(1)
	_ = w.PollOnce(ctx)
	w.mu.Lock()
	w.watches["tree-db/treedb-repo-mcp#1126"].evictedPendingOverflow = true
	w.mu.Unlock()

	poll.Store(2)
	_ = w.PollOnce(ctx)
	found := false
	for _, b := range bodies {
		if strings.Contains(b, "pending_check_overflow_changed") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected conservative pending_check_overflow_changed notification under pending overflow, got %+v", bodies)
	}
}

func TestWaitForMessages_RechecksInboxAfterLostLiveBurstClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-lbc-0001"
	ctx := context.Background()

	enteredLiveRecv := make(chan struct{})
	var liveOnce atomic.Bool
	liveOnce.Store(true)
	svc.waitBeforeLiveRecvFn = func() {
		if liveOnce.CompareAndSwap(true, false) {
			close(enteredLiveRecv)
		}
	}
	waiterPaused := make(chan struct{})
	releaseWaiter := make(chan struct{})
	var drainedMu sync.Mutex
	var drainedIDs []string
	var pauseOnce atomic.Bool
	pauseOnce.Store(true)
	svc.waitBeforeClaimMsgsFn = func(msgs []MessageRecord) {
		if pauseOnce.CompareAndSwap(true, false) {
			ids := make([]string, 0, len(msgs))
			for _, m := range msgs {
				ids = append(ids, m.ID)
			}
			drainedMu.Lock()
			drainedIDs = ids
			drainedMu.Unlock()
			close(waiterPaused)
			<-releaseWaiter
		}
	}

	waitDone := make(chan WaitMessagesResult, 1)
	waitErrCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID:       "agent-lbc",
			SessionID:     sessID,
			Repo:          repo,
			Transport:     "mcp-wait",
			Limit:         32,
			MarkDelivered: true,
			Timeout:       10 * time.Second,
		})
		waitErrCh <- wErr
		waitDone <- res
	}()

	select {
	case <-enteredLiveRecv:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WaitForMessages to finish initial inbox check")
	}

	// Send 1 trigger message to wake the waiter from sub.Ch into the live claim
	// hook; once paused there, sub.Ch is empty and not being read.
	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-lbc", ToAgentID: "agent-lbc", Repo: repo,
		Subject: "trigger", Body: "body",
	}); err != nil {
		t.Fatalf("SendMessage trigger: %v", err)
	}

	select {
	case <-waiterPaused:
	case <-time.After(2 * time.Second):
		close(releaseWaiter)
		t.Fatal("timed out waiting for waiter to pause before live claim")
	}

	// While the waiter is paused (not reading sub.Ch), send 36 messages: the
	// first 32 fill sub.Ch (cap 32) and the last 4 are guaranteed durable-only.
	burstIDs := make([]string, 0, 36)
	for i := 0; i < 36; i++ {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-lbc", ToAgentID: "agent-lbc", Repo: repo,
			Subject: "burst-" + strconv.Itoa(i), Body: "body",
		})
		if err != nil {
			close(releaseWaiter)
			t.Fatalf("SendMessage %d: %v", i, err)
		}
		burstIDs = append(burstIDs, m.ID)
	}

	// Competing consumer claims the exact IDs drained by the waiter plus all 32
	// buffered burst messages, leaving only the 4 durable-only messages unclaimed.
	drainedMu.Lock()
	toClaim := append([]string(nil), drainedIDs...)
	drainedMu.Unlock()
	if len(toClaim) == 0 {
		close(releaseWaiter)
		t.Fatal("expected waiter to drain at least 1 live message")
	}
	toClaim = append(toClaim, burstIDs[:32]...)
	svc.MarkDeliveredForSession(ctx, "agent-lbc", sessID, toClaim, "piggyback")

	durableOnly := make(map[string]struct{}, 4)
	for _, id := range burstIDs[32:] {
		durableOnly[id] = struct{}{}
	}

	// Measure recovery latency strictly after releasing the paused waiter,
	// excluding the 37 setup SendMessage writes and 33-doc MarkDelivered flush.
	recoveryStart := time.Now()
	close(releaseWaiter)
	var wRes WaitMessagesResult
	select {
	case wRes = <-waitDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for WaitForMessages recovery result")
	}
	elapsed := time.Since(recoveryStart)
	var wErr error
	select {
	case wErr = <-waitErrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WaitForMessages error")
	}
	if wErr != nil {
		t.Fatalf("WaitForMessages: %v", wErr)
	}
	if wRes.TimedOut || len(wRes.Messages) != len(durableOnly) {
		t.Fatalf("expected waiter to recover all %d durable-only messages after lost live burst claim, got %+v", len(durableOnly), wRes)
	}
	if wRes.Pushed {
		t.Fatalf("expected durable-only recovery messages to report Pushed=false, got %+v", wRes)
	}
	for _, m := range wRes.Messages {
		if _, ok := durableOnly[m.ID]; !ok {
			t.Fatalf("expected recovered message %s to be in durable-only set %+v", m.ID, durableOnly)
		}
	}
	if elapsed > time.Second {
		t.Fatalf("expected immediate recovery without timing out, took %s", elapsed)
	}
}

func TestPRGateWatcher_GenMapPruningPreservesInFlightTerminalSupersession(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-gmp-0001"
	ctx := context.Background()

	entered := make(chan struct{})
	release := make(chan struct{})
	var blockOnce atomic.Bool
	blockOnce.Store(true)

	w := NewPRGateWatcher(nil, PRGateConfig{
		CoordProvider: func() (*Service, error) {
			if blockOnce.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
			return svc, nil
		},
	})
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1127, AgentID: "agent-gmp", SessionID: sessID}); err != nil {
		t.Fatalf("Watch 1: %v", err)
	}
	w.mu.Lock()
	entry := w.watches[repo+"#1127"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-gmp", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"state_changed:CLOSED"}, PRGateState{Repo: repo, PR: 1127, State: "CLOSED"}, []PRGateSubscriber{subInfo}, true)
	dk := w.deliveryKey(items[0])
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.deliverImmediate(ctx, items)
	}()

	// While terminal delivery is in-flight, rewatch then unwatch so the watch is
	// gone and only latestSessionEpoch[dk] records supersession.
	<-entered
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: repo, PR: 1127, AgentID: "agent-gmp", SessionID: sessID}); err != nil {
		t.Fatalf("Unwatch 1: %v", err)
	}
	if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: 1127, AgentID: "agent-gmp", SessionID: sessID}); err != nil {
		t.Fatalf("Watch 2: %v", err)
	}
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{Repo: repo, PR: 1127, AgentID: "agent-gmp", SessionID: sessID}); err != nil {
		t.Fatalf("Unwatch 2: %v", err)
	}

	// Overflow latestSessionEpoch and run pruning directly under w.mu.
	w.mu.Lock()
	for i := 0; i < maxPRGateWatches*maxPRGateSubsPerWatch+10; i++ {
		w.latestSessionEpoch[prGateDeliveryKey{
			watchKey:     "other/repo#" + strconv.Itoa(i),
			sessionLower: "session-dummy-" + strconv.Itoa(i),
		}] = uint64(i + 1)
	}
	w.pruneDeliveryGenMapLocked(w.latestSessionEpoch, true)
	_, retained := w.latestSessionEpoch[dk]
	w.mu.Unlock()
	if !retained {
		t.Fatalf("expected latestSessionEpoch[%+v] preserved while terminal delivery is in flight", dk)
	}

	close(release)
	<-done

	inb, err := svc.Inbox(ctx, InboxOptions{AgentID: "agent-gmp", SessionID: sessID})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if inb.UnreadCount != 0 {
		t.Fatalf("expected obsolete CLOSED notification suppressed after pruning, got %d messages", inb.UnreadCount)
	}
}

func TestWaitForMessages_CancelAfterFirstMarkerWriteRollsBack(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-crb-0001"

	m1, err := svc.SendMessage(context.Background(), SendMessageInput{
		FromAgentID: "sender-crb", ToAgentID: "agent-crb", Repo: repo, Subject: "m1", Body: "body1",
	})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	m2, err := svc.SendMessage(context.Background(), SendMessageInput{
		FromAgentID: "sender-crb", ToAgentID: "agent-crb", Repo: repo, Subject: "m2", Body: "body2",
	})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	var writes atomic.Int32
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		if err := svc.putDoc(svc.msgCol, key, raw); err != nil {
			return err
		}
		if writes.Add(1) == 1 {
			// Cancel immediately after the first successful marker write.
			cancel1()
		}
		return nil
	}

	_, err = svc.WaitForMessages(ctx1, WaitMessagesOptions{
		AgentID: "agent-crb", SessionID: sessID, Repo: repo,
		Transport: "mcp-wait", Limit: 2, MarkDelivered: true, Timeout: time.Second,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on mid-batch cancel, got %v", err)
	}

	// Clear test hook and verify another waiter recovers BOTH messages.
	svc.markDeliveredPutFn = nil
	res2, err := svc.WaitForMessages(context.Background(), WaitMessagesOptions{
		AgentID: "agent-crb", SessionID: sessID, Repo: repo,
		Transport: "mcp-wait", Limit: 2, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || res2.TimedOut || len(res2.Messages) != 2 {
		t.Fatalf("expected second waiter to recover both messages [%s, %s] after rollback, got err=%v res=%+v", m1.ID, m2.ID, err, res2)
	}
	got := map[string]bool{res2.Messages[0].ID: true, res2.Messages[1].ID: true}
	if !got[m1.ID] || !got[m2.ID] {
		t.Fatalf("expected both %s and %s, got %+v", m1.ID, m2.ID, got)
	}
}

func TestPRGateWatcher_PruneDeliveryGenMapLinearWithManyPendingRefs(t *testing.T) {
	w := NewPRGateWatcher(nil, PRGateConfig{})
	w.mu.Lock()
	defer w.mu.Unlock()

	limit := maxPRGateWatches * maxPRGateSubsPerWatch
	w.latestSessionEpoch = make(map[prGateDeliveryKey]uint64, limit+200)
	w.pendingByKey = make(map[prGatePendingKey]prGatePendingItem, 10000)
	w.pendingMarkerRepairs = make(map[string]prGatePendingItem, 1000)

	// Populate limit+200 generation keys; pin the first 10,000 via pendingByKey
	// and the next 1,000 via pendingMarkerRepairs so pruning runs with high fan-out.
	for i := 0; i < limit+200; i++ {
		wk := "org/repo#" + strconv.Itoa(i)
		sess := "session-lin-" + strconv.Itoa(i)
		dk := prGateDeliveryKey{watchKey: wk, sessionLower: sess}
		w.latestSessionEpoch[dk] = uint64(i + 1)
		if i < 10000 {
			pk := prGatePendingKey{watchKey: wk, sessionLower: sess, terminal: true}
			w.pendingByKey[pk] = prGatePendingItem{
				key:      wk,
				sub:      PRGateSubscriber{SessionID: sess},
				terminal: true,
			}
		} else if i < 11000 {
			msgID := "msg_rep_" + strconv.Itoa(i)
			w.pendingMarkerRepairs[msgID] = prGatePendingItem{
				key:      wk,
				sub:      PRGateSubscriber{SessionID: sess},
				terminal: true,
				msgID:    msgID,
			}
		}
	}

	start := time.Now()
	w.pruneDeliveryGenMapLocked(w.latestSessionEpoch, true)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("expected linear O(N) prune pass with 11k pending refs, took %s", elapsed)
	}
	if len(w.latestSessionEpoch) != 11000 {
		t.Fatalf("expected exactly 11000 referenced generation keys retained, got %d", len(w.latestSessionEpoch))
	}
	// Verify referenced entries survived and unreferenced entries were dropped.
	pinnedPending := prGateDeliveryKey{watchKey: "org/repo#0", sessionLower: "session-lin-0"}
	if _, ok := w.latestSessionEpoch[pinnedPending]; !ok {
		t.Fatal("expected pendingByKey-referenced generation key retained")
	}
	pinnedRepair := prGateDeliveryKey{watchKey: "org/repo#10500", sessionLower: "session-lin-10500"}
	if _, ok := w.latestSessionEpoch[pinnedRepair]; !ok {
		t.Fatal("expected pendingMarkerRepairs-referenced generation key retained")
	}
	// Next trigger threshold should reset to limit once len <= limit.
	if w.nextSessionEpochPruneLen != limit {
		t.Fatalf("expected nextSessionEpochPruneLen reset to %d, got %d", limit, w.nextSessionEpochPruneLen)
	}

	// Also verify backoff threshold when all entries are pinned above limit.
	w.inFlightTerminalRefs = make(map[prGateDeliveryKey]int, limit)
	for i := 0; i < limit+50; i++ {
		wk := "org/repo#" + strconv.Itoa(i)
		sess := "session-lin-" + strconv.Itoa(i)
		dk := prGateDeliveryKey{watchKey: wk, sessionLower: sess}
		w.latestSessionEpoch[dk] = uint64(i + 1)
		w.inFlightTerminalRefs[dk] = 1
	}
	w.pruneDeliveryGenMapLocked(w.latestSessionEpoch, true)
	if w.nextSessionEpochPruneLen <= len(w.latestSessionEpoch) {
		t.Fatalf("expected adaptive backoff threshold > %d when pinned above limit, got %d", len(w.latestSessionEpoch), w.nextSessionEpochPruneLen)
	}
}

func TestWaitForMessages_CancelDuringFlushRollsBackAndInvalidatesPiggyback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-cdf-0001"
	msg, err := svc.SendMessage(context.Background(), SendMessageInput{
		FromAgentID: "sender-cdf", ToAgentID: "agent-cdf", Repo: repo, Subject: "flush-cancel", Body: "body",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Prime piggyback idle watermark so rollback MUST bump msgSeq for piggyback recovery.
	_ = svc.PopPiggybackMessagesForSession(context.Background(), "other-agent", "", 1)

	// Hold flushMu so markDeliveredForSessionDetailedCtx blocks in flushManagerOnlyUnlocked
	// right after persisting the marker under s.lockWrite().
	svc.flushMu.Lock()
	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, wErr := svc.WaitForMessages(ctx1, WaitMessagesOptions{
			AgentID: "agent-cdf", SessionID: sessID, Repo: repo,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errCh <- wErr
	}()

	// Wait until the marker write is persisted (meaning the waiter released s.mu
	// and is now blocked on flushMu inside flushManagerOnlyUnlocked).
	deadline := time.Now().Add(2 * time.Second)
	marked := false
	for time.Now().Before(deadline) {
		msgs := svc.ListMessages(context.Background(), MessageListOptions{Repo: repo, Limit: 5})
		if len(msgs) == 1 {
			if _, ok := msgs[0].DeliveredBySession[sessID]; ok {
				marked = true
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !marked {
		svc.flushMu.Unlock()
		cancel1()
		t.Fatal("timed out waiting for marker write before flush")
	}

	// Cancel while flush is blocked, then release flushMu.
	cancel1()
	svc.flushMu.Unlock()

	if wErr := <-errCh; !errors.Is(wErr, context.Canceled) {
		t.Fatalf("expected context.Canceled when cancelled during flush, got %v", wErr)
	}

	// Both piggyback and a subsequent WaitForMessages MUST recover the message.
	piggy := svc.PopPiggybackMessagesForSession(context.Background(), "agent-cdf", sessID, 5)
	if len(piggy) != 1 || piggy[0].ID != msg.ID {
		t.Fatalf("expected piggyback to recover rolled-back msg %s, got %+v", msg.ID, piggy)
	}
}

func TestRebindSessionPush_AppliesCursorAndUndeliveredBeforeLimit(t *testing.T) {
	t.Run("undelivered_older_than_50_delivered", func(t *testing.T) {
		svc, cleanup := openTestCoord(t)
		defer cleanup()

		const repo = "tree-db/treedb-repo-mcp"
		const sessID = "session-rbu-0001"
		const mcpSess = "mcp-rebind-undeliv-001"
		ctx := context.Background()

		deliverUnread := true
		sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
			AgentID:       "",
			Transport:     "watch",
			MCPSessionID:  mcpSess,
			Repo:          repo,
			DeliverUnread: &deliverUnread,
		})
		if err != nil {
			t.Fatalf("SubscribeSessionWithOptions: %v", err)
		}
		defer unsub()

		older, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-rbu", ToAgentID: "agent-rbu", Repo: repo, Subject: "older-undelivered", Body: "keep",
		})
		if err != nil {
			t.Fatalf("SendMessage older: %v", err)
		}
		time.Sleep(time.Millisecond)
		var delivIDs []string
		for i := 0; i < 55; i++ {
			m, sErr := svc.SendMessage(ctx, SendMessageInput{
				FromAgentID: "sender-rbu", ToAgentID: "agent-rbu", Repo: repo,
				Subject: "delivered-" + strconv.Itoa(i), Body: "x",
			})
			if sErr != nil {
				t.Fatalf("SendMessage %d: %v", i, sErr)
			}
			delivIDs = append(delivIDs, m.ID)
		}
		svc.MarkDeliveredForSession(ctx, "agent-rbu", sessID, delivIDs, "piggyback")

		svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-rbu", sessID, "host-a", repo, 1)
		got := drainSub(sub.Ch)
		if len(got) != 1 || got[0].ID != older.ID {
			t.Fatalf("expected rebind replay to recover older undelivered msg %s behind 55 delivered msgs, got %d (%+v)", older.ID, len(got), got)
		}
	})

	t.Run("cursor_replays_oldest_chronological_first", func(t *testing.T) {
		svc, cleanup := openTestCoord(t)
		defer cleanup()

		const repo = "tree-db/treedb-repo-mcp"
		const sessID = "session-rbc-0001"
		const mcpSess = "mcp-rebind-cursor-001"
		ctx := context.Background()

		seed, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-rbc", ToAgentID: "agent-rbc", Repo: repo, Subject: "seed", Body: "seed",
		})
		if err != nil {
			t.Fatalf("SendMessage seed: %v", err)
		}
		time.Sleep(2 * time.Millisecond)

		deliverUnread := true
		sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
			AgentID:       "",
			Transport:     "watch",
			MCPSessionID:  mcpSess,
			Repo:          repo,
			AfterID:       seed.ID,
			DeliverUnread: &deliverUnread,
		})
		if err != nil {
			t.Fatalf("SubscribeSessionWithOptions: %v", err)
		}
		defer unsub()

		var sent []string
		for i := 0; i < 55; i++ {
			m, sErr := svc.SendMessage(ctx, SendMessageInput{
				FromAgentID: "sender-rbc", ToAgentID: "agent-rbc", Repo: repo,
				Subject: "msg-" + strconv.Itoa(i), Body: "x",
			})
			if sErr != nil {
				t.Fatalf("SendMessage %d: %v", i, sErr)
			}
			sent = append(sent, m.ID)
			time.Sleep(time.Millisecond)
		}

		// sub.Ch buffer is 32, so the oldest 32 messages must arrive in ascending order
		// and backlogPending must be set so the consumer resumes through #55.
		svc.RebindSessionPushVersioned(ctx, mcpSess, "agent-rbc", sessID, "host-a", repo, 1)
		got := drainSub(sub.Ch)
		if len(got) != 32 {
			t.Fatalf("expected 32 oldest messages buffered in sub.Ch, got %d", len(got))
		}
		for i := 0; i < 32; i++ {
			if got[i].ID != sent[i] {
				t.Fatalf("position %d: expected oldest msg %s, got %s", i, sent[i], got[i].ID)
			}
		}
		if !sub.HasBacklogPending() {
			t.Fatal("expected HasBacklogPending=true when rebind replay exceeded 32-entry buffer")
		}
		// Sending a newer live message must NOT overtake the remaining backlog when drained.
		live56, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-rbc", ToAgentID: "agent-rbc", Repo: repo, Subject: "msg-55", Body: "live",
		})
		if err != nil {
			t.Fatalf("SendMessage live56: %v", err)
		}
		sent = append(sent, live56.ID)
		lastID := got[len(got)-1].ID
		unreadOnly := true
		for sub.TakeBacklogPending() || lastID != live56.ID {
			page, complete, iErr := svc.InboxDetailed(ctx, InboxOptions{
				AgentID: "agent-rbc", SessionID: sessID, Repo: repo, AfterID: lastID,
				UnreadOnly: &unreadOnly, OldestFirst: true, SkipUnreadCount: true, Limit: 50,
			})
			if iErr != nil || !complete || len(page.Messages) == 0 {
				t.Fatalf("drain backlog after %s: complete=%v len=%d err=%v", lastID, complete, len(page.Messages), iErr)
			}
			for _, m := range page.Messages {
				got = append(got, m)
				lastID = m.ID
			}
		}
		if len(got) != len(sent) {
			t.Fatalf("expected all %d messages in order, got %d", len(sent), len(got))
		}
		for i := range sent {
			if got[i].ID != sent[i] {
				t.Fatalf("full replay position %d: want %s got %s", i, sent[i], got[i].ID)
			}
		}
	})
}

func TestWaitForMessages_CancelDuringFlushRollsBackOriginalSessionAfterRebind(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-reb"
	const sessA = "session-reb-aaaa"
	const sessB = "session-reb-bbbb"
	ctx := context.Background()

	// Bind agent-reb to session A initially.
	svc.TouchPresencePassive(TouchPresenceInput{AgentID: agentID, SessionID: sessA, Status: "online"})

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-reb", ToAgentID: agentID, Repo: repo, Subject: "rebind-flush-cancel", Body: "body",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// Pre-populate a delivery marker for session B so we verify rollback does
	// NOT touch session B after the agent rebinds from session A to session B.
	svc.MarkDeliveredForSession(ctx, agentID, sessB, []string{msg.ID}, "piggyback")

	svc.flushMu.Lock()
	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, wErr := svc.WaitForMessages(ctx1, WaitMessagesOptions{
			AgentID: agentID, Repo: repo,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errCh <- wErr
	}()

	// Wait until sessionless WaitForMessages has claimed the message under sessA
	// and is now blocked inside flushManagerOnlyUnlocked on flushMu.
	deadline := time.Now().Add(2 * time.Second)
	markedA := false
	for time.Now().Before(deadline) {
		msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 5})
		if len(msgs) == 1 {
			if _, ok := msgs[0].DeliveredBySession[sessA]; ok {
				markedA = true
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !markedA {
		svc.flushMu.Unlock()
		cancel1()
		t.Fatal("timed out waiting for claim marker under session A before flush")
	}

	// Simulate another presence update rebinding agent-reb from sessA to sessB
	// while the flush is blocked.
	svc.presence.cacheMu.Lock()
	entry := svc.presence.cache[agentID]
	entry.rec.SessionID = sessB
	svc.presence.cache[agentID] = entry
	svc.presence.cacheMu.Unlock()

	cancel1()
	svc.flushMu.Unlock()

	if wErr := <-errCh; !errors.Is(wErr, context.Canceled) {
		t.Fatalf("expected context.Canceled when cancelled during flush, got %v", wErr)
	}

	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 5})
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if _, ok := msgs[0].DeliveredBySession[sessA]; ok {
		t.Fatalf("expected session A claim marker rolled back, got %+v", msgs[0].DeliveredBySession)
	}
	if _, ok := msgs[0].DeliveredBySession[sessB]; !ok {
		t.Fatalf("expected session B delivery marker untouched, got %+v", msgs[0].DeliveredBySession)
	}
}

type doubledQuotaObserver struct {
	*fakeQuotaObserver
}

func (d *doubledQuotaObserver) EffectivePollInterval(base time.Duration) time.Duration {
	return 2 * base
}

func TestPRGateWatcher_StartWakesForNewWatchUnderDoubledInterval(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var pollCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pollCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"rateLimit": {"limit": 5000, "remaining": 4999, "resetAt": "2099-01-01T00:00:00Z"},
				"r0": {
					"p0": {
						"number": 1201,
						"state": "OPEN",
						"isDraft": false,
						"mergeable": "MERGEABLE",
						"mergeStateStatus": "CLEAN",
						"reviewDecision": "APPROVED",
						"headRefOid": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						"updatedAt": "2026-12-20T14:50:00Z",
						"reviewThreads": {"totalCount": 0, "pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": []},
						"comments": {"totalCount": 0, "pageInfo": {"hasPreviousPage": false, "startCursor": ""}, "nodes": []},
						"commits": {"nodes": [{"commit": {"oid": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "statusCheckRollup": {"state": "SUCCESS", "contexts": {"pageInfo": {"hasNextPage": false, "endCursor": ""}, "nodes": []}}}}]}
					}
				}
			}
		}`))
	}))
	defer srv.Close()

	gov := &doubledQuotaObserver{fakeQuotaObserver: &fakeQuotaObserver{}}
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      srv.URL,
		Token:         "test-token",
		Interval:      30 * time.Second,
		QuotaObserver: gov,
	})

	ctx, cancel := context.WithCancel(context.Background())
	waitStop := w.Start(ctx)
	defer func() {
		cancel()
		waitStop()
	}()

	const repo = "tree-db/treedb-repo-mcp"
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1201, AgentID: "agent-wake", SessionID: "session-wake-0001", TTLSec: 60,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	baselined := false
	for time.Now().Before(deadline) {
		w.mu.Lock()
		entry := w.watches[repo+"#1201"]
		if entry != nil && entry.hasState {
			baselined = true
		}
		w.mu.Unlock()
		if baselined {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !baselined {
		t.Fatalf("expected 60s watch to wake poller and establish baseline well before doubled 60s interval (pollCalls=%d)", pollCalls.Load())
	}

	// Renewing an already-baselined watch must NOT trigger a spin poll.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1201, AgentID: "agent-wake", SessionID: "session-wake-0001", TTLSec: 60,
	}); err != nil {
		t.Fatalf("Watch renew: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := pollCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced wake poll, got %d", got)
	}
}

func TestPRGateWatcher_SequentialRegistrationsDoNotRepollBaselinedWatches(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var mu sync.Mutex
	prPollCounts := make(map[int]int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		has1202 := strings.Contains(req.Query, "number: 1202")
		has1203 := strings.Contains(req.Query, "number: 1203")
		repoObj := make(map[string]any)
		aliasIdx := 0
		mu.Lock()
		if has1202 {
			prPollCounts[1202]++
			repoObj["p"+strconv.Itoa(aliasIdx)] = map[string]any{
				"number": 1202, "state": "OPEN", "isDraft": false,
				"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED",
				"headRefOid": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "updatedAt": "2026-12-20T15:00:00Z",
				"reviewThreads": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}},
				"comments":      map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""}, "nodes": []any{}},
				"commits":       map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "statusCheckRollup": map[string]any{"state": "SUCCESS", "contexts": map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}}}}}}},
			}
			aliasIdx++
		}
		if has1203 {
			prPollCounts[1203]++
			repoObj["p"+strconv.Itoa(aliasIdx)] = map[string]any{
				"number": 1203, "state": "OPEN", "isDraft": false,
				"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED",
				"headRefOid": "cccccccccccccccccccccccccccccccccccccccc", "updatedAt": "2026-12-20T15:00:00Z",
				"reviewThreads": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}},
				"comments":      map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""}, "nodes": []any{}},
				"commits":       map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": "cccccccccccccccccccccccccccccccccccccccc", "statusCheckRollup": map[string]any{"state": "SUCCESS", "contexts": map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}}}}}}},
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": "2099-01-01T00:00:00Z"},
				"r0":        repoObj,
			},
		})
	}))
	defer srv.Close()

	gov := &doubledQuotaObserver{fakeQuotaObserver: &fakeQuotaObserver{}}
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      srv.URL,
		Token:         "test-token",
		Interval:      30 * time.Second,
		QuotaObserver: gov,
	})

	ctx, cancel := context.WithCancel(context.Background())
	waitStop := w.Start(ctx)
	defer func() {
		cancel()
		waitStop()
	}()

	const repo = "tree-db/treedb-repo-mcp"
	waitBaselined := func(pr int) {
		t.Helper()
		key := repo + "#" + strconv.Itoa(pr)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			w.mu.Lock()
			entry := w.watches[key]
			done := entry != nil && entry.hasState
			w.mu.Unlock()
			if done {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for PR #%d baseline under doubled 60s interval", pr)
	}

	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1202, AgentID: "agent-seq", SessionID: "session-seq-0001", TTLSec: 60,
	}); err != nil {
		t.Fatalf("Watch 1202: %v", err)
	}
	waitBaselined(1202)

	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1203, AgentID: "agent-seq", SessionID: "session-seq-0001", TTLSec: 60,
	}); err != nil {
		t.Fatalf("Watch 1203: %v", err)
	}
	waitBaselined(1203)
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	c1202 := prPollCounts[1202]
	c1203 := prPollCounts[1203]
	mu.Unlock()
	if c1202 != 1 {
		t.Fatalf("expected already-baselined PR #1202 to be polled exactly once (not re-polled on PR #1203 wake), got %d", c1202)
	}
	if c1203 != 1 {
		t.Fatalf("expected newly registered PR #1203 to be polled exactly once, got %d", c1203)
	}
}

func TestPRGateWatcher_WakeBaselinePollsDoNotExhaustPendingRetries(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		repoObj := make(map[string]any)
		// Respond with a valid OPEN snapshot for every PR alias in the query.
		for aliasIdx := 0; aliasIdx < 20; aliasIdx++ {
			prefix := "p" + strconv.Itoa(aliasIdx) + ": pullRequest(number: "
			pos := strings.Index(req.Query, prefix)
			if pos < 0 {
				continue
			}
			rest := req.Query[pos+len(prefix):]
			end := strings.IndexByte(rest, ')')
			if end <= 0 {
				continue
			}
			pr, pErr := strconv.Atoi(rest[:end])
			if pErr != nil {
				continue
			}
			repoObj["p"+strconv.Itoa(aliasIdx)] = map[string]any{
				"number": pr, "state": "OPEN", "isDraft": false,
				"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED",
				"headRefOid": "dddddddddddddddddddddddddddddddddddddddd", "updatedAt": "2026-12-20T15:05:00Z",
				"reviewThreads": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}},
				"comments":      map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""}, "nodes": []any{}},
				"commits":       map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": "dddddddddddddddddddddddddddddddddddddddd", "statusCheckRollup": map[string]any{"state": "SUCCESS", "contexts": map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}}}}}}},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": "2099-01-01T00:00:00Z"},
				"r0":        repoObj,
			},
		})
	}))
	defer srv.Close()

	var failSend atomic.Bool
	failSend.Store(true)
	var sendAttempts atomic.Int32
	var delivered atomic.Int32
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: srv.URL,
		Token:    "test-token",
		Interval: 30 * time.Second,
	})
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		sendAttempts.Add(1)
		if failSend.Load() {
			return errors.New("transient store outage")
		}
		delivered.Add(1)
		return nil
	}

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-wpr-0001"
	ctx, cancel := context.WithCancel(context.Background())
	waitStop := w.Start(ctx)
	defer func() {
		cancel()
		waitStop()
	}()

	// Queue a failing terminal notification (attempt 1 of maxPRGateNotifyAttempts).
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1299, AgentID: "agent-wpr", SessionID: sessID, TTLSec: 600,
	}); err != nil {
		t.Fatalf("Watch 1299: %v", err)
	}
	w.mu.Lock()
	entry := w.watches[repo+"#1299"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-wpr", sessionLower: sessID}]
	items := w.makePendingItems(time.Now(), entry, []string{"state_changed:MERGED"}, PRGateState{Repo: repo, PR: 1299, State: "MERGED"}, []PRGateSubscriber{subInfo}, true)
	w.mu.Unlock()
	w.deliverImmediate(ctx, items)
	attemptsBefore := sendAttempts.Load()
	if attemptsBefore != 1 {
		t.Fatalf("expected 1 initial failed attempt, got %d", attemptsBefore)
	}

	// Register 12 sequential new watches while delivery is failing; wake-triggered
	// baseline polls must NOT burn the pending terminal notification's retries.
	for pr := 1300; pr < 1312; pr++ {
		if _, err := w.Watch(ctx, PRGateWatchInput{
			Repo: repo, PR: pr, AgentID: "agent-wpr", SessionID: sessID, TTLSec: 60,
		}); err != nil {
			t.Fatalf("Watch %d: %v", pr, err)
		}
		key := repo + "#" + strconv.Itoa(pr)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			w.mu.Lock()
			e := w.watches[key]
			done := e != nil && e.hasState
			w.mu.Unlock()
			if done {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	if got := sendAttempts.Load(); got != attemptsBefore {
		t.Fatalf("expected wake-triggered baseline polls not to retry pending terminal notification (want %d attempts, got %d)", attemptsBefore, got)
	}

	// Once delivery recovers, the next regular PollOnce delivers the terminal notification.
	failSend.Store(false)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce recovery: %v", err)
	}
	if got := delivered.Load(); got != 1 {
		t.Fatalf("expected original terminal notification to recover on next regular PollOnce, delivered=%d", got)
	}
}

func TestPRGateWatcher_SecondaryRateLimitStripsPrimaryResetEvenAtZeroRemaining(t *testing.T) {
	now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
	distantReset := now.Add(50 * time.Minute)
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	gov := &fakeQuotaObserver{nowFn: func() time.Time { return now }}
	w := NewPRGateWatcher(svc, PRGateConfig{
		QuotaObserver: gov,
		NowFn:         func() time.Time { return now },
	})

	hdr := make(http.Header)
	hdr.Set("X-RateLimit-Remaining", "0")
	hdr.Set("X-RateLimit-Reset", strconv.FormatInt(distantReset.Unix(), 10))
	rlErr := w.recordRateLimit(http.StatusForbidden, hdr, "You have exceeded a secondary rate limit.", gov)
	if rlErr == nil {
		t.Fatal("expected PRGateRateLimitError")
	}

	gov.mu.Lock()
	calls := gov.observedCalls
	lastStatus := gov.lastStatus
	gotReset := gov.lastHdr.Get("X-RateLimit-Reset")
	gotRem := gov.lastHdr.Get("X-RateLimit-Remaining")
	gov.mu.Unlock()
	if calls != 1 || lastStatus != http.StatusTooManyRequests {
		t.Fatalf("expected secondary limit forwarded as 429 once, got calls=%d status=%d", calls, lastStatus)
	}
	if gotReset != "" || gotRem != "" {
		t.Fatalf("expected X-RateLimit-Reset and X-RateLimit-Remaining stripped on secondary limit at remaining=0, got reset=%q rem=%q", gotReset, gotRem)
	}
	if !rlErr.ResetAt.Before(now.Add(5 * time.Minute)) {
		t.Fatalf("expected short secondary backoff without distant primary reset, got %s", rlErr.ResetAt)
	}
}

func TestPRGateWatcher_FailedBaselineNotRepolledOnSubsequentWake(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var mu sync.Mutex
	prPollCounts := make(map[int]int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		has1401 := strings.Contains(req.Query, "number: 1401")
		has1402 := strings.Contains(req.Query, "number: 1402")
		mu.Lock()
		if has1401 {
			prPollCounts[1401]++
		}
		if has1402 {
			prPollCounts[1402]++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if has1401 {
			// Persistent GraphQL NOT_FOUND error: PR #1401 never acquires hasState.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": "2099-01-01T00:00:00Z"},
					"r0":        map[string]any{"p0": nil},
				},
				"errors": []any{
					map[string]any{"type": "NOT_FOUND", "path": []any{"r0", "p0"}, "message": "Could not resolve to a PullRequest with the number of 1401."},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": "2099-01-01T00:00:00Z"},
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1402, "state": "OPEN", "isDraft": false,
						"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED",
						"headRefOid": "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "updatedAt": "2026-12-20T15:08:00Z",
						"reviewThreads": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}},
						"comments":      map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""}, "nodes": []any{}},
						"commits":       map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "statusCheckRollup": map[string]any{"state": "SUCCESS", "contexts": map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}}}}}}},
					},
				},
			},
		})
	}))
	defer srv.Close()

	gov := &doubledQuotaObserver{fakeQuotaObserver: &fakeQuotaObserver{}}
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      srv.URL,
		Token:         "test-token",
		Interval:      30 * time.Second,
		QuotaObserver: gov,
	})

	ctx, cancel := context.WithCancel(context.Background())
	waitStop := w.Start(ctx)
	defer func() {
		cancel()
		waitStop()
	}()

	const repo = "tree-db/treedb-repo-mcp"
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1401, AgentID: "agent-fb", SessionID: "session-fb-0001", TTLSec: 60,
	}); err != nil {
		t.Fatalf("Watch 1401: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	attempted1401 := false
	for time.Now().Before(deadline) {
		w.mu.Lock()
		e := w.watches[repo+"#1401"]
		if e != nil && e.initialPollAttempted && e.lastError != "" && !e.hasState {
			attempted1401 = true
		}
		w.mu.Unlock()
		if attempted1401 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !attempted1401 {
		t.Fatal("timed out waiting for initial failed baseline attempt on PR #1401")
	}

	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1402, AgentID: "agent-fb", SessionID: "session-fb-0001", TTLSec: 60,
	}); err != nil {
		t.Fatalf("Watch 1402: %v", err)
	}

	deadline = time.Now().Add(3 * time.Second)
	baselined1402 := false
	for time.Now().Before(deadline) {
		w.mu.Lock()
		e := w.watches[repo+"#1402"]
		if e != nil && e.hasState {
			baselined1402 = true
		}
		w.mu.Unlock()
		if baselined1402 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !baselined1402 {
		t.Fatal("timed out waiting for baseline on PR #1402")
	}
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	c1401 := prPollCounts[1401]
	c1402 := prPollCounts[1402]
	mu.Unlock()
	if c1401 != 1 {
		t.Fatalf("expected failed baseline PR #1401 not to be re-polled on PR #1402 wake, got %d polls", c1401)
	}
	if c1402 != 1 {
		t.Fatalf("expected PR #1402 polled once on wake, got %d polls", c1402)
	}
}

func TestPRGateWatcher_WatchAdmissionBackpressureAtRetryCap(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 20, 15, 10, 0, 0, time.UTC)
	w := NewPRGateWatcher(svc, PRGateConfig{
		NowFn: func() time.Time { return now },
	})
	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"

	// Register one existing watch that we will renew while backpressured.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1500, AgentID: "agent-bp", SessionID: "session-bp-0001", TTLSec: 600,
	}); err != nil {
		t.Fatalf("Watch existing 1500: %v", err)
	}

	// Fill combined retry capacity (pendingByKey + pendingMarkerRepairs) to maxPRGatePendingNotifies.
	w.mu.Lock()
	w.pendingByKey = make(map[prGatePendingKey]prGatePendingItem, maxPRGatePendingNotifies-2)
	for i := 0; i < maxPRGatePendingNotifies-2; i++ {
		pk := prGatePendingKey{
			watchKey:     repo + "#" + strconv.Itoa(2000+i),
			sessionLower: "session-bp-" + strconv.Itoa(i),
			terminal:     true,
		}
		w.pendingByKey[pk] = prGatePendingItem{
			key:       pk.watchKey,
			terminal:  true,
			expiresAt: now.Unix() + 86400,
		}
	}
	w.pendingMarkerRepairs = map[string]prGatePendingItem{
		"msg-repair-1": {msgID: "msg-repair-1", expiresAt: now.Unix() + 86400, pendingMarkerRec: &MessageRecord{ID: "msg-repair-1", ExpiresAt: now.Unix() + 86400}},
		"msg-repair-2": {msgID: "msg-repair-2", expiresAt: now.Unix() + 86400, pendingMarkerRec: &MessageRecord{ID: "msg-repair-2", ExpiresAt: now.Unix() + 86400}},
	}
	w.mu.Unlock()

	// New watch MUST be rejected without evicting existing pending obligations.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1501, AgentID: "agent-bp", SessionID: "session-bp-0001", TTLSec: 600,
	}); err == nil || !strings.Contains(err.Error(), "retry limit reached") {
		t.Fatalf("expected backpressure error at combined retry cap, got %v", err)
	}
	w.mu.Lock()
	combined := len(w.pendingByKey) + len(w.pendingMarkerRepairs)
	w.mu.Unlock()
	if combined != maxPRGatePendingNotifies {
		t.Fatalf("expected all %d existing obligations preserved without eviction, got %d", maxPRGatePendingNotifies, combined)
	}

	// Renewing an already-existing watch MUST still succeed while backpressured.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1500, AgentID: "agent-bp", SessionID: "session-bp-0001", TTLSec: 900,
	}); err != nil {
		t.Fatalf("expected renewal of existing watch to succeed under backpressure, got %v", err)
	}

	// Expiring one underlying marker-repair message frees admission capacity after pruning.
	w.mu.Lock()
	mr := w.pendingMarkerRepairs["msg-repair-1"]
	mr.pendingMarkerRec.ExpiresAt = now.Unix() - 1
	w.pendingMarkerRepairs["msg-repair-1"] = mr
	w.mu.Unlock()
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1501, AgentID: "agent-bp", SessionID: "session-bp-0001", TTLSec: 600,
	}); err != nil {
		t.Fatalf("expected new watch to succeed once an expired obligation is pruned, got %v", err)
	}
}

func TestPRGateWatcher_OverlappingPollsIgnoreStaleResponse(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	poll1Entered := make(chan struct{})
	releasePoll1 := make(chan struct{})
	var reqNum atomic.Int32

	const shaOld = "1111111111111111111111111111111111111111"
	const shaNew = "2222222222222222222222222222222222222222"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqNum.Add(1)
		sha := shaNew
		rollup := "FAILURE"
		if n == 1 {
			sha = shaOld
			rollup = "PENDING"
			close(poll1Entered)
			<-releasePoll1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": "2099-01-01T00:00:00Z"},
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1601, "state": "OPEN", "isDraft": false,
						"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED",
						"headRefOid": sha, "updatedAt": "2026-12-20T15:10:00Z",
						"reviewThreads": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}},
						"comments":      map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""}, "nodes": []any{}},
						"commits":       map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": sha, "statusCheckRollup": map[string]any{"state": rollup, "contexts": map[string]any{"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}}}}}}},
					},
				},
			},
		})
	}))
	defer srv.Close()

	var notifyMu sync.Mutex
	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: srv.URL,
		Token:    "test-token",
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		notifyMu.Lock()
		bodies = append(bodies, body)
		notifyMu.Unlock()
		return nil
	}

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1601, AgentID: "agent-ovl", SessionID: "session-ovl-0001", TTLSec: 600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	poll1Done := make(chan error, 1)
	go func() {
		poll1Done <- w.PollOnce(ctx)
	}()

	select {
	case <-poll1Entered:
	case <-time.After(2 * time.Second):
		close(releasePoll1)
		t.Fatal("timed out waiting for poll 1 to enter handler")
	}

	// Poll 2 completes first with newer head shaNew / FAILURE.
	if err := w.PollOnce(ctx); err != nil {
		close(releasePoll1)
		t.Fatalf("PollOnce 2: %v", err)
	}

	// Release Poll 1 which returns older head shaOld / PENDING.
	close(releasePoll1)
	select {
	case err := <-poll1Done:
		if err != nil {
			t.Fatalf("PollOnce 1: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for poll 1 to finish")
	}

	w.mu.Lock()
	gotState := w.watches[repo+"#1601"].lastState
	w.mu.Unlock()
	if gotState.HeadSHA != shaNew || gotState.RollupState != "FAILURE" {
		t.Fatalf("stale poll 1 overwrote newer state: got head=%s rollup=%s, want head=%s rollup=FAILURE", gotState.HeadSHA, gotState.RollupState, shaNew)
	}

	notifyMu.Lock()
	gotBodies := append([]string(nil), bodies...)
	notifyMu.Unlock()
	for _, b := range gotBodies {
		if strings.Contains(b, shaOld) {
			t.Fatalf("stale poll 1 emitted reverse transition notification: %s", b)
		}
	}
}

func TestWaitForMessages_RollbackWakesBlockedWaiter(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-rbw"
	const sessID = "session-rbw-0001"
	ctx := context.Background()

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rbw", ToAgentID: agentID, Repo: repo, Subject: "rollback-wake", Body: "body",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Waiter A claims the message and blocks inside flushManagerOnlyUnlocked.
	svc.flushMu.Lock()
	ctxA, cancelA := context.WithCancel(ctx)
	errACh := make(chan error, 1)
	go func() {
		_, wErr := svc.WaitForMessages(ctxA, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errACh <- wErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	marked := false
	for time.Now().Before(deadline) {
		msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 5})
		if len(msgs) == 1 {
			if _, ok := msgs[0].DeliveredBySession[sessID]; ok {
				marked = true
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !marked {
		svc.flushMu.Unlock()
		cancelA()
		t.Fatal("timed out waiting for waiter A to persist claim marker before flush")
	}

	// Waiter B observes the empty inbox (A's marker hides msg) and enters live wait.
	waiterBBlocked := make(chan struct{})
	var bOnce atomic.Bool
	bOnce.Store(true)
	svc.waitBeforeLiveRecvFn = func() {
		if bOnce.CompareAndSwap(true, false) {
			close(waiterBBlocked)
		}
	}
	resBCh := make(chan WaitMessagesResult, 1)
	errBCh := make(chan error, 1)
	startB := time.Now()
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 3 * time.Second,
		})
		errBCh <- wErr
		resBCh <- res
	}()

	select {
	case <-waiterBBlocked:
	case <-time.After(2 * time.Second):
		svc.flushMu.Unlock()
		cancelA()
		t.Fatal("timed out waiting for waiter B to finish empty inbox check")
	}

	// Cancel waiter A and release flushMu -> A rolls back and MUST wake B immediately.
	cancelA()
	svc.flushMu.Unlock()

	select {
	case errA := <-errACh:
		if !errors.Is(errA, context.Canceled) {
			t.Fatalf("expected waiter A context.Canceled, got %v", errA)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter A to return")
	}

	var resB WaitMessagesResult
	select {
	case resB = <-resBCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter B to wake after rollback")
	}
	var errB error
	select {
	case errB = <-errBCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter B error")
	}
	if errB != nil {
		t.Fatalf("WaitForMessages B: %v", errB)
	}
	if resB.TimedOut || len(resB.Messages) != 1 || resB.Messages[0].ID != msg.ID {
		t.Fatalf("expected waiter B to wake and claim msg %s after rollback, got %+v", msg.ID, resB)
	}
	if elapsed := time.Since(startB); elapsed > time.Second {
		t.Fatalf("expected waiter B to wake promptly after rollback, took %s", elapsed)
	}
}

func TestPRGateWatcher_WatchRetrySweepPreservesExpiredSubMarkerRepair(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 20, 15, 15, 0, 0, time.UTC)
	w := NewPRGateWatcher(svc, PRGateConfig{
		NowFn: func() time.Time { return now },
	})
	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"

	w.mu.Lock()
	w.pendingByKey = make(map[prGatePendingKey]prGatePendingItem, maxPRGatePendingNotifies)
	for i := 0; i < maxPRGatePendingNotifies-1; i++ {
		pk := prGatePendingKey{
			watchKey:     repo + "#" + strconv.Itoa(3000+i),
			sessionLower: "session-mr-" + strconv.Itoa(i),
			terminal:     true,
		}
		w.pendingByKey[pk] = prGatePendingItem{
			key:       pk.watchKey,
			terminal:  true,
			expiresAt: now.Unix() + 86400,
		}
	}
	// Subscription TTL has already expired (expiresAt < now), while the published
	// message itself is still unexpired (pendingMarkerRec.ExpiresAt > now).
	w.pendingMarkerRepairs = map[string]prGatePendingItem{
		"msg-sub-expired": {
			msgID:     "msg-sub-expired",
			expiresAt: now.Unix() - 60,
			attempts:  1,
			pendingMarkerRec: &MessageRecord{
				ID:        "msg-sub-expired",
				ExpiresAt: now.Unix() + 86400,
			},
		},
	}
	w.mu.Unlock()

	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1700, AgentID: "agent-mr", SessionID: "session-mr-0001", TTLSec: 600,
	}); err == nil || !strings.Contains(err.Error(), "retry limit reached") {
		t.Fatalf("expected backpressure error preserving expired-sub marker repair, got %v", err)
	}
	w.mu.Lock()
	_, preserved := w.pendingMarkerRepairs["msg-sub-expired"]
	w.mu.Unlock()
	if !preserved {
		t.Fatal("expected Watch retry-cap sweep to preserve published marker repair after subscription TTL expired")
	}
}

func TestPRGateWatcher_PendingLiveDeliveredBackpressurePreventsDuplicateEviction(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 20, 15, 16, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-pld-0001"
	ctx := context.Background()

	sub, unsub, err := svc.SubscribeMessages("agent-pld", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	// Saturate pendingLiveDelivered with maxPendingLiveDelivered unexpired entries.
	svc.mu.Lock()
	for i := 0; i < maxPendingLiveDelivered; i++ {
		id := "msg-live-" + strconv.Itoa(i)
		svc.recordPendingLiveDeliveredLocked(MessageRecord{
			ID:                 id,
			ExpiresAt:          now.Unix() + 3600,
			DeliveredBySession: map[string]int64{sessID: now.Unix()},
		})
	}
	// Adding one more unexpired entry MUST NOT evict any existing unexpired entry.
	svc.recordPendingLiveDeliveredLocked(MessageRecord{
		ID:                 "msg-live-extra",
		ExpiresAt:          now.Unix() + 3600,
		DeliveredBySession: map[string]int64{sessID: now.Unix()},
	})
	gotLen := len(svc.pendingLiveDelivered)
	_, keptFirst := svc.pendingLiveDelivered["msg-live-0"]
	svc.mu.Unlock()
	if gotLen != maxPendingLiveDelivered+1 || !keptFirst {
		t.Fatalf("expected no eviction of unexpired live-delivery evidence: len=%d keptFirst=%v", gotLen, keptFirst)
	}

	// New pr_gate publication MUST defer cleanly without inserting or pushing.
	w := NewPRGateWatcher(svc, PRGateConfig{
		NowFn: func() time.Time { return now },
	})
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1701, AgentID: "agent-pld", SessionID: sessID, TTLSec: 600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	w.mu.Lock()
	entry := w.watches[repo+"#1701"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-pld", sessionLower: sessID}]
	items := w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1701, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()

	w.deliverImmediate(ctx, items)
	if pushed := drainSub(sub.Ch); len(pushed) != 0 {
		t.Fatalf("expected 0 live pushes while pendingLiveDelivered saturated, got %d", len(pushed))
	}
	if msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 5}); len(msgs) != 0 {
		t.Fatalf("expected 0 inserted messages while pendingLiveDelivered saturated, got %d", len(msgs))
	}
	w.mu.Lock()
	queued := len(w.pendingByKey)
	w.mu.Unlock()
	if queued != 1 {
		t.Fatalf("expected deferred notification queued in pendingByKey for retry, got %d", queued)
	}

	// Once pendingLiveDelivered drains (repairs complete), the retry publishes exactly once.
	svc.mu.Lock()
	svc.pendingLiveDelivered = nil
	svc.pendingLiveDeliveredRecipients = 0
	svc.mu.Unlock()
	w.flushPendingNotifications(ctx)
	if pushed := drainSub(sub.Ch); len(pushed) != 1 {
		t.Fatalf("expected 1 live push after pendingLiveDelivered drained, got %d", len(pushed))
	}
	if msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 5}); len(msgs) != 1 {
		t.Fatalf("expected 1 persisted message after retry, got %d", len(msgs))
	}
}

func TestPRGateWatcher_StatusContextReplacementIDClearsFailureDuringIncompletePagination(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var pollStep atomic.Int32
	const sha = "3333333333333333333333333333333333333333"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query string `json:"query"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "$cursor") {
			// Checks page 2 fails transiently so pagination is incomplete.
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"transient page 2 failure"}`))
			return
		}
		step := pollStep.Load()
		if step == 1 {
			// Poll 1 (complete): StatusContext ci/build is FAILURE with node ID SC_old.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"rateLimit": map[string]any{"limit": 5000, "remaining": 4999, "resetAt": "2099-01-01T00:00:00Z"},
					"r0": map[string]any{
						"p0": map[string]any{
							"number": 1801, "state": "OPEN", "isDraft": false,
							"mergeable": "MERGEABLE", "mergeStateStatus": "UNSTABLE", "reviewDecision": "APPROVED",
							"headRefOid": sha, "updatedAt": "2026-12-20T15:20:00Z",
							"reviewThreads": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}},
							"comments":      map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""}, "nodes": []any{}},
							"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": sha, "statusCheckRollup": map[string]any{
								"state": "FAILURE",
								"contexts": map[string]any{
									"pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""},
									"nodes": []any{
										map[string]any{"__typename": "StatusContext", "id": "SC_old", "context": "ci/build", "state": "FAILURE"},
									},
								},
							}}}}},
						},
					},
				},
			})
			return
		}
		// Poll 2 (incomplete page 2): StatusContext ci/build is now SUCCESS with a NEW node ID SC_new.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"rateLimit": map[string]any{"limit": 5000, "remaining": 4998, "resetAt": "2099-01-01T00:00:00Z"},
				"r0": map[string]any{
					"p0": map[string]any{
						"number": 1801, "state": "OPEN", "isDraft": false,
						"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "APPROVED",
						"headRefOid": sha, "updatedAt": "2026-12-20T15:20:30Z",
						"reviewThreads": map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": ""}, "nodes": []any{}},
						"comments":      map[string]any{"totalCount": 0, "pageInfo": map[string]any{"hasPreviousPage": false, "startCursor": ""}, "nodes": []any{}},
						"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": sha, "statusCheckRollup": map[string]any{
							"state": "FAILURE",
							"contexts": map[string]any{
								"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "cur-p1"},
								"nodes": []any{
									map[string]any{"__typename": "StatusContext", "id": "SC_new", "context": "ci/build", "state": "SUCCESS"},
								},
							},
						}}}}},
					},
				},
			},
		})
	}))
	defer srv.Close()

	var notifyMu sync.Mutex
	var bodies []string
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: srv.URL,
		Token:    "test-token",
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, body string) error {
		notifyMu.Lock()
		bodies = append(bodies, body)
		notifyMu.Unlock()
		return nil
	}

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1801, AgentID: "agent-sc", SessionID: "session-sc-0001", TTLSec: 600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	pollStep.Store(1)
	if err := w.PollOnce(ctx); err != nil {
		t.Fatalf("PollOnce 1: %v", err)
	}
	pollStep.Store(2)
	_ = w.PollOnce(ctx)

	w.mu.Lock()
	failed := w.watches[repo+"#1801"].failedChecks
	w.mu.Unlock()
	if len(failed) != 0 {
		t.Fatalf("expected replacement StatusContext SUCCESS (new node ID) to clear prior FAILURE even during incomplete pagination, got failedChecks=%+v", failed)
	}
	notifyMu.Lock()
	joined := strings.Join(bodies, "\n")
	notifyMu.Unlock()
	if !strings.Contains(joined, "failed_check_removed:ci/build") {
		t.Fatalf("expected failed_check_removed:ci/build notification, got %s", joined)
	}
}

func TestWaitForMessages_CursorWaiterDoesNotSkipRolledBackEarlierClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-cur"
	const sessID = "session-cur-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cur", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cur", ToAgentID: agentID, Repo: repo, Subject: "first", Body: "first",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cur", ToAgentID: agentID, Repo: repo, Subject: "second", Body: "second",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}
	_ = msg2

	// Waiter A claims msg1 and blocks in flushManagerOnlyUnlocked.
	svc.flushMu.Lock()
	ctxA, cancelA := context.WithCancel(ctx)
	errACh := make(chan error, 1)
	go func() {
		_, wErr := svc.WaitForMessages(ctxA, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errACh <- wErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	marked1 := false
	for time.Now().Before(deadline) {
		msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 5})
		for _, m := range msgs {
			if m.ID == msg1.ID {
				if _, ok := m.DeliveredBySession[sessID]; ok {
					marked1 = true
					break
				}
			}
		}
		if marked1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !marked1 {
		svc.flushMu.Unlock()
		cancelA()
		t.Fatal("timed out waiting for waiter A to claim msg1 before flush")
	}

	// Waiter B runs concurrently with the same cursor (AfterID=seed.ID, limit=1).
	// It MUST NOT skip past msg1 to claim msg2 while A's claim can still roll back.
	resBCh := make(chan WaitMessagesResult, 1)
	errBCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 3 * time.Second,
		})
		errBCh <- wErr
		resBCh <- res
	}()

	// Give B a moment to hit Inbox + block on A's provisional in-flight claim.
	time.Sleep(60 * time.Millisecond)
	select {
	case premature := <-resBCh:
		svc.flushMu.Unlock()
		cancelA()
		t.Fatalf("waiter B advanced cursor past in-flight claim msg1 (%s): got %+v", msg1.ID, premature)
	default:
	}

	// Cancel A during flush and release flushMu -> A rolls back msg1 and B MUST receive msg1.
	cancelA()
	svc.flushMu.Unlock()

	select {
	case errA := <-errACh:
		if !errors.Is(errA, context.Canceled) {
			t.Fatalf("expected waiter A context.Canceled, got %v", errA)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter A")
	}

	var resB WaitMessagesResult
	select {
	case resB = <-resBCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter B after rollback")
	}
	if errB := <-errBCh; errB != nil {
		t.Fatalf("WaitForMessages B: %v", errB)
	}
	if resB.TimedOut || len(resB.Messages) != 1 || resB.Messages[0].ID != msg1.ID {
		t.Fatalf("expected waiter B to receive rolled-back msg1 (%s), got %+v", msg1.ID, resB)
	}
}

func TestPRGateWatcher_PendingLiveDeliveredExhaustedEntriesRecoverAfterStoreRestored(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 20, 15, 23, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	const repo = "tree-db/treedb-repo-mcp"
	const sessID = "session-rec-0001"
	ctx := context.Background()

	// Create a real persisted message whose marker write fails initially.
	persisted, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rec", ToAgentID: "agent-rec", Repo: repo, Subject: "exhausted-marker", Body: "body",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Saturate pendingLiveDelivered with maxPendingLiveDelivered unexpired real
	// persisted messages (simulating exhausted marker retries whose TTL is 7d away).
	svc.mu.Lock()
	svc.recordPendingLiveDeliveredLocked(MessageRecord{
		ID:                 persisted.ID,
		ExpiresAt:          now.Unix() + 7*86400,
		DeliveredBySession: map[string]int64{sessID: now.Unix()},
	})
	for i := 0; i < maxPendingLiveDelivered-1; i++ {
		id := "msg-exh-" + strconv.Itoa(i)
		raw, mErr := json.Marshal(MessageRecord{
			ID:          id,
			FromAgentID: "sender-rec",
			ToAgentID:   "agent-rec",
			ToSessionID: sessID,
			Repo:        repo,
			Subject:     "exh",
			Body:        "body",
			CreatedAt:   now.Unix(),
			ExpiresAt:   now.Unix() + 7*86400,
		})
		if mErr != nil {
			svc.mu.Unlock()
			t.Fatalf("marshal msg %d: %v", i, mErr)
		}
		if pErr := svc.putDoc(svc.msgCol, []byte(id), raw); pErr != nil {
			svc.mu.Unlock()
			t.Fatalf("putDoc msg %d: %v", i, pErr)
		}
		svc.recordPendingLiveDeliveredLocked(MessageRecord{
			ID:                 id,
			ExpiresAt:          now.Unix() + 7*86400,
			DeliveredBySession: map[string]int64{sessID: now.Unix()},
		})
	}
	svc.mu.Unlock()

	sub, unsub, err := svc.SubscribeMessages("agent-rec", "watch", sessID, "", repo)
	if err != nil {
		t.Fatalf("SubscribeMessages: %v", err)
	}
	defer unsub()
	_ = drainSub(sub.Ch)

	w := NewPRGateWatcher(svc, PRGateConfig{
		NowFn: func() time.Time { return now },
	})
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1901, AgentID: "agent-rec", SessionID: sessID, TTLSec: 600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// While marker writes still fail, a regular flush stops immediately and keeps the cache full.
	svc.prGatePutMarkerFn = func(key, raw []byte) error {
		return errors.New("still failing")
	}
	w.flushPendingNotifications(ctx)
	svc.mu.RLock()
	stillFull := len(svc.pendingLiveDelivered)
	svc.mu.RUnlock()
	if stillFull < maxPendingLiveDelivered {
		t.Fatalf("expected cache to remain full while writes still fail, got %d", stillFull)
	}

	// Once store writes recover (without advancing past message TTL), regular
	// flushPendingNotifications drains a bounded batch, persists durable markers
	// for existing messages, and restores capacity for new notifications.
	svc.prGatePutMarkerFn = nil
	w.flushPendingNotifications(ctx)
	svc.mu.RLock()
	afterDrain := len(svc.pendingLiveDelivered)
	svc.mu.RUnlock()
	if afterDrain >= maxPendingLiveDelivered {
		t.Fatalf("expected pendingLiveDelivered to drain below %d after store recovery, got %d", maxPendingLiveDelivered, afterDrain)
	}

	// Confirm a new PR-gate notification now publishes cleanly.
	w.mu.Lock()
	entry := w.watches[repo+"#1901"]
	subInfo := entry.subscribers[prGateSubscriberKey{agentLower: "agent-rec", sessionLower: sessID}]
	items := w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: 1901, State: "OPEN", RollupState: "FAILURE"}, []PRGateSubscriber{subInfo}, false)
	w.mu.Unlock()
	w.deliverImmediate(ctx, items)
	if pushed := drainSub(sub.Ch); len(pushed) != 1 {
		t.Fatalf("expected new notification published after cache recovery, got %d pushes", len(pushed))
	}
}

func TestPRGateWatcher_WatchAdmissionBackpressureCountsInFlightRetries(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 20, 15, 30, 0, 0, time.UTC)
	entered := make(chan struct{})
	release := make(chan struct{})
	var blockOnce atomic.Bool
	blockOnce.Store(true)

	w := NewPRGateWatcher(svc, PRGateConfig{
		NowFn: func() time.Time { return now },
	})
	w.sendNotifyFn = func(_ context.Context, _ PRGateSubscriber, _, _, _, _, _, _ string) error {
		if blockOnce.CompareAndSwap(true, false) {
			close(entered)
			<-release
		}
		return nil
	}

	const repo = "tree-db/treedb-repo-mcp"
	ctx := context.Background()

	// Seed a full retry batch of maxPRGatePendingNotifies unexpired obligations.
	w.mu.Lock()
	w.pendingByKey = make(map[prGatePendingKey]prGatePendingItem, maxPRGatePendingNotifies)
	for i := 0; i < maxPRGatePendingNotifies; i++ {
		pk := prGatePendingKey{
			watchKey:     repo + "#" + strconv.Itoa(4000+i),
			sessionLower: "session-ifb-" + strconv.Itoa(i),
			terminal:     true,
		}
		w.pendingByKey[pk] = prGatePendingItem{
			key:       pk.watchKey,
			repo:      repo,
			pr:        4000 + i,
			terminal:  true,
			expiresAt: now.Unix() + 86400,
			sub: PRGateSubscriber{
				AgentID:   "agent-ifb-" + strconv.Itoa(i),
				SessionID: "session-ifb-" + strconv.Itoa(i),
				ExpiresAt: now.Unix() + 86400,
			},
		}
	}
	w.mu.Unlock()

	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		w.flushPendingNotifications(ctx)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("timed out waiting for retry batch to enter delivery callback")
	}

	// While the full retry batch is blocked in-flight (maps cleared), Watch MUST
	// still reject new watches under admission backpressure.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1999, AgentID: "agent-ifb-new", SessionID: "session-ifb-new-01", TTLSec: 600,
	}); err == nil || !strings.Contains(err.Error(), "retry limit reached") {
		close(release)
		t.Fatalf("expected backpressure error while full retry batch is in-flight, got %v", err)
	}

	close(release)
	select {
	case <-flushDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for flushPendingNotifications to complete")
	}

	w.mu.Lock()
	inFlight := w.inFlightRetryCount
	w.mu.Unlock()
	if inFlight != 0 {
		t.Fatalf("expected inFlightRetryCount == 0 after flush completed, got %d", inFlight)
	}

	// Once the retry batch completes cleanly, new watches are admitted again.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 1999, AgentID: "agent-ifb-new", SessionID: "session-ifb-new-01", TTLSec: 600,
	}); err != nil {
		t.Fatalf("expected Watch to succeed after in-flight retries completed, got %v", err)
	}
}

func TestWaitForMessages_RevalidatesInboxSnapshotAfterRollback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-rsr"
	const sessID = "session-rsr-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rsr", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rsr", ToAgentID: agentID, Repo: repo, Subject: "first", Body: "first",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-rsr", ToAgentID: agentID, Repo: repo, Subject: "second", Body: "second",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}
	_ = msg2

	// Waiter A claims msg1 and blocks inside flushManagerOnlyUnlocked.
	svc.flushMu.Lock()
	ctxA, cancelA := context.WithCancel(ctx)
	errACh := make(chan error, 1)
	go func() {
		_, wErr := svc.WaitForMessages(ctxA, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errACh <- wErr
	}()

	deadline := time.Now().Add(2 * time.Second)
	marked1 := false
	for time.Now().Before(deadline) {
		for _, m := range svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 5}) {
			if m.ID == msg1.ID {
				if _, ok := m.DeliveredBySession[sessID]; ok {
					marked1 = true
					break
				}
			}
		}
		if marked1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !marked1 {
		svc.flushMu.Unlock()
		cancelA()
		t.Fatal("timed out waiting for waiter A to claim msg1 before flush")
	}

	// Pause waiter B right after its Inbox snapshot read msg2 (skipping A's
	// provisional claim on msg1), until waiter A finishes rolling back msg1.
	bReadSnapshot := make(chan struct{})
	releaseB := make(chan struct{})
	var bOnce atomic.Bool
	bOnce.Store(true)
	svc.waitAfterInboxFn = func() {
		if bOnce.CompareAndSwap(true, false) {
			close(bReadSnapshot)
			<-releaseB
		}
	}

	resBCh := make(chan WaitMessagesResult, 1)
	errBCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 3 * time.Second,
		})
		errBCh <- wErr
		resBCh <- res
	}()

	select {
	case <-bReadSnapshot:
	case <-time.After(2 * time.Second):
		svc.flushMu.Unlock()
		cancelA()
		close(releaseB)
		t.Fatal("timed out waiting for waiter B to read stale inbox snapshot")
	}

	// Complete waiter A's rollback BEFORE releasing waiter B into its claim call.
	cancelA()
	svc.flushMu.Unlock()
	select {
	case errA := <-errACh:
		if !errors.Is(errA, context.Canceled) {
			close(releaseB)
			t.Fatalf("expected waiter A context.Canceled, got %v", errA)
		}
	case <-time.After(2 * time.Second):
		close(releaseB)
		t.Fatal("timed out waiting for waiter A rollback")
	}

	// Waiter B MUST detect deliveryRollbackGen changed, skip claiming msg2,
	// re-read Inbox, and return restored msg1.
	close(releaseB)
	var resB WaitMessagesResult
	select {
	case resB = <-resBCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter B result")
	}
	if errB := <-errBCh; errB != nil {
		t.Fatalf("WaitForMessages B: %v", errB)
	}
	if resB.TimedOut || len(resB.Messages) != 1 || resB.Messages[0].ID != msg1.ID {
		t.Fatalf("expected waiter B to re-read Inbox after rollback and return msg1 (%s), got %+v", msg1.ID, resB)
	}
}

func TestWaitForMessages_UnrelatedIdleWaiterDoesNotWakeOnSuccessfulClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	ctx := context.Background()

	// Capture rollback signal before idle waiter blocks.
	idleRollbackCh, idleGen := svc.deliveryRollbackSignal()

	idleEntered := make(chan struct{})
	var idleOnce atomic.Bool
	idleOnce.Store(true)
	svc.waitBeforeLiveRecvFn = func() {
		if idleOnce.CompareAndSwap(true, false) {
			close(idleEntered)
		}
	}

	idleDone := make(chan WaitMessagesResult, 1)
	idleErrCh := make(chan error, 1)
	idleCtx, cancelIdle := context.WithCancel(ctx)
	defer cancelIdle()
	go func() {
		res, wErr := svc.WaitForMessages(idleCtx, WaitMessagesOptions{
			AgentID: "agent-idle", SessionID: "session-idle-0001", Repo: repo,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		idleErrCh <- wErr
		idleDone <- res
	}()

	select {
	case <-idleEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle waiter to block on live receive")
	}

	// Unrelated agent Y sends and successfully claims 3 messages.
	for i := 0; i < 3; i++ {
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-y", ToAgentID: "agent-y", Repo: repo,
			Subject: "y-" + strconv.Itoa(i), Body: "body",
		}); err != nil {
			t.Fatalf("SendMessage y-%d: %v", i, err)
		}
		res, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: "agent-y", SessionID: "session-y-0001", Repo: repo,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
		})
		if err != nil || len(res.Messages) != 1 {
			t.Fatalf("WaitForMessages y-%d: err=%v res=%+v", i, err, res)
		}
	}

	// Verify the service-wide rollback channel was NOT closed and rollbackGen did
	// NOT advance on unrelated successful claims (0 spurious wakeups/rechecks).
	select {
	case <-idleRollbackCh:
		t.Fatal("deliveryRollbackCh must not close on successful delivery claim")
	default:
	}
	_, curGen := svc.deliveryRollbackSignal()
	if curGen != idleGen {
		t.Fatalf("expected deliveryRollbackGen unchanged (%d), got %d", idleGen, curGen)
	}

	// Also verify the idle waiter did not re-enter waitBeforeLiveRecvFn.
	cancelIdle()
	select {
	case <-idleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle waiter cancellation")
	}
}

func TestWaitForMessages_SSEDisconnectBeforeWritePreservesCursorRecovery(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-ssed"
	const sessID = "session-ssed-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-ssed", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// Subscribe with dashboard SSE semantics (DeferMarkDelivered + transport="sse").
	sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
		AgentID:            agentID,
		Transport:          "sse",
		SessionID:          sessID,
		Repo:               repo,
		DeferMarkDelivered: true,
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-ssed", ToAgentID: agentID, Repo: repo, Subject: "unread-live", Body: "must-recover",
	})
	if err != nil {
		unsub()
		t.Fatalf("SendMessage msg: %v", err)
	}

	// Message entered sub.Ch; simulate SSE disconnect BEFORE writing/marking delivered.
	select {
	case got := <-sub.Ch:
		if got.ID != msg.ID {
			unsub()
			t.Fatalf("expected %s on sub.Ch, got %s", msg.ID, got.ID)
		}
	case <-time.After(2 * time.Second):
		unsub()
		t.Fatal("timed out waiting for SSE push enqueue")
	}
	unsub()

	// Subsequent cursor-based WaitForMessages MUST recover the unread message.
	res, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("WaitForMessages: %v", err)
	}
	if res.TimedOut || len(res.Messages) != 1 || res.Messages[0].ID != msg.ID {
		t.Fatalf("expected cursor WaitForMessages to recover %s after SSE disconnect before write, got %+v", msg.ID, res)
	}
}

func TestWaitForMessages_PartialFirstPassStaysInFlightUntilRetryCompletes(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-pfp"
	const sessID = "session-pfp-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-pfp", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-pfp", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-pfp", ToAgentID: agentID, Repo: repo, Subject: "m2", Body: "m2",
	})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}

	// Pass 1 claims msg1, fails transiently on msg2, and blocks in flushManagerOnlyUnlocked
	// on svc.flushMu. Pass 2 retries msg2 while waiter A's msg1 claim MUST stay
	// registered in-flight so waiter B (with cursor AfterID=seed.ID) cannot skip msg1.
	var failMsg2Once atomic.Bool
	failMsg2Once.Store(true)
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		if string(key) == msg2.ID && failMsg2Once.CompareAndSwap(true, false) {
			return errors.New("transient put failure on msg2")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}

	svc.flushMu.Lock()
	ctxA, cancelA := context.WithCancel(ctx)
	errACh := make(chan error, 1)
	go func() {
		_, wErr := svc.WaitForMessages(ctxA, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 2, MarkDelivered: true, Timeout: 3 * time.Second,
		})
		errACh <- wErr
	}()

	// Wait until pass 1 registered msg1 in inFlightClaims and blocked on flushMu.
	deadline := time.Now().Add(2 * time.Second)
	inFlight1 := false
	for time.Now().Before(deadline) {
		svc.mu.RLock()
		inFlight1 = svc.inFlightClaims[claimedDeliveryTarget{sessionKey: sessID}][msg1.ID].count > 0
		svc.mu.RUnlock()
		if inFlight1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !inFlight1 {
		svc.flushMu.Unlock()
		cancelA()
		t.Fatal("timed out waiting for pass 1 msg1 in-flight claim before flush")
	}

	// Start waiter B while A is still in-flight (pass 1 flush).
	resBCh := make(chan WaitMessagesResult, 1)
	errBCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 3 * time.Second,
		})
		errBCh <- wErr
		resBCh <- res
	}()

	time.Sleep(50 * time.Millisecond)
	select {
	case premature := <-resBCh:
		svc.flushMu.Unlock()
		cancelA()
		t.Fatalf("waiter B skipped past in-flight partial claim msg1 (%s): got %+v", msg1.ID, premature)
	default:
	}

	// Swap markDeliveredPutFn to pause pass 2 retry on msg2, then release pass 1's flush.
	retryEntered := make(chan struct{})
	releaseRetry := make(chan struct{})
	var retryOnce atomic.Bool
	retryOnce.Store(true)
	var inFlightDuringRetry atomic.Bool
	svc.mu.Lock()
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		if string(key) == msg2.ID && retryOnce.CompareAndSwap(true, false) {
			// Already holds s.lockWrite() (s.mu.Lock()); inspect inFlightClaims directly.
			if svc.inFlightClaims[claimedDeliveryTarget{sessionKey: sessID}][msg1.ID].count > 0 {
				inFlightDuringRetry.Store(true)
			}
			close(retryEntered)
			<-releaseRetry
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}
	svc.mu.Unlock()
	svc.flushMu.Unlock()

	select {
	case <-retryEntered:
	case <-time.After(2 * time.Second):
		close(releaseRetry)
		cancelA()
		t.Fatal("timed out waiting for pass 2 retry put")
	}

	if !inFlightDuringRetry.Load() {
		close(releaseRetry)
		cancelA()
		t.Fatalf("expected msg1 (%s) to remain in inFlightClaims during pass 2 retry", msg1.ID)
	}

	// Cancel A during pass 2 -> A rolls back msg1 (and msg2) atomically; B receives msg1.
	cancelA()
	close(releaseRetry)

	select {
	case errA := <-errACh:
		if !errors.Is(errA, context.Canceled) {
			t.Fatalf("expected waiter A context.Canceled, got %v", errA)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter A")
	}

	var resB WaitMessagesResult
	select {
	case resB = <-resBCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter B after retry cancel")
	}
	if errB := <-errBCh; errB != nil {
		t.Fatalf("WaitForMessages B: %v", errB)
	}
	if resB.TimedOut || len(resB.Messages) != 1 || resB.Messages[0].ID != msg1.ID {
		t.Fatalf("expected waiter B to receive rolled-back msg1 (%s), got %+v", msg1.ID, resB)
	}
}

func TestWaitForMessages_CursorBarrierWaitsForCompetingEarlierClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-cbar"
	const sessID = "session-cbar-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cbar", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msgA, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cbar", ToAgentID: agentID, Repo: repo, Subject: "A", Body: "A",
	})
	if err != nil {
		t.Fatalf("SendMessage A: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msgB, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cbar", ToAgentID: agentID, Repo: repo, Subject: "B", Body: "B",
	})
	if err != nil {
		t.Fatalf("SendMessage B: %v", err)
	}

	// Waiter 1 fails msgA on pass 1 and claims msgB, then blocks on flushMu.
	// While Waiter 1 is in flush, Waiter 2 claims msgA and blocks on flushMu.
	// When flushMu is released for Waiter 1 ONLY (simulated via hook / second
	// flush), Waiter 1 retries msgA, skips it (Waiter 2 holds its provisional
	// claim), and MUST hit the cursor return barrier, roll back msgB, and wait
	// until Waiter 2 cancels during flush — then Waiter 1 receives msgA!
	var failAOnce atomic.Bool
	failAOnce.Store(true)
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		if string(key) == msgA.ID && failAOnce.CompareAndSwap(true, false) {
			return errors.New("transient pass-1 failure on A")
		}
		return svc.putDoc(svc.msgCol, key, raw)
	}

	// Directly invoke Waiter 1's claim while Waiter 2 holds an in-flight claim
	// on msgA (proving Waiter 1 rolls back msgB and returns waitCh instead of B).
	svc.flushMu.Lock()
	res1Ch := make(chan WaitMessagesResult, 1)
	err1Ch := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 2, MarkDelivered: true, Timeout: 3 * time.Second,
		})
		err1Ch <- wErr
		res1Ch <- res
	}()

	// Wait until Waiter 1 has provisionally claimed msgB (and failed msgA).
	deadline := time.Now().Add(2 * time.Second)
	bClaimed := false
	for time.Now().Before(deadline) {
		svc.mu.RLock()
		bClaimed = svc.inFlightClaims[claimedDeliveryTarget{sessionKey: sessID}][msgB.ID].count > 0 && !failAOnce.Load()
		svc.mu.RUnlock()
		if bClaimed {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !bClaimed {
		svc.flushMu.Unlock()
		t.Fatal("timed out waiting for waiter 1 to fail A and claim B")
	}

	// Simulate competing Waiter 2 provisionally claiming msgA while its flush
	// is still in-flight (reversible).
	aTarget := map[string]claimedDeliveryTarget{
		msgA.ID: {sessionKey: sessID},
	}
	svc.mu.Lock()
	rawA, _ := doccodec.GetJSON(svc.msgCol, []byte(msgA.ID))
	var recA MessageRecord
	_ = DecodeMessageRecord(rawA, &recA)
	if recA.DeliveredBySession == nil {
		recA.DeliveredBySession = make(map[string]int64)
	}
	recA.DeliveredBySession[sessID] = time.Now().Unix()
	recA.DeliveredCount = countIdentityMarkers(recA.DeliveredBy, recA.DeliveredBySession)
	updA, _ := json.Marshal(recA)
	_ = svc.putDoc(svc.msgCol, []byte(msgA.ID), updA)
	svc.registerInFlightClaimsLocked(aTarget)
	svc.mu.Unlock()

	// Release Waiter 1's flush; Waiter 1 retries A (sees Waiter 2's marker),
	// prepares to return [B], hits checkCursorReturnBarrier (A is still in-flight!),
	// rolls back B, and waits on Waiter 2's inFlightWaitCh instead of returning B!
	svc.flushMu.Unlock()
	time.Sleep(60 * time.Millisecond)
	select {
	case premature := <-res1Ch:
		svc.rollbackDeliveredTargetsWithUnregister(aTarget, true)
		t.Fatalf("waiter 1 returned B past reversible competing claim on A (%s): got %+v", msgA.ID, premature)
	default:
	}

	// Competing Waiter 2 cancels during flush -> rolls back A and wakes Waiter 1.
	svc.rollbackDeliveredTargetsWithUnregister(aTarget, true)

	var res1 WaitMessagesResult
	select {
	case res1 = <-res1Ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter 1 after competing claim rollback")
	}
	if err1 := <-err1Ch; err1 != nil {
		t.Fatalf("WaitForMessages 1: %v", err1)
	}
	if res1.TimedOut || len(res1.Messages) == 0 || res1.Messages[0].ID != msgA.ID {
		t.Fatalf("expected waiter 1 to receive restored msgA (%s) first without skipping, got %+v", msgA.ID, res1)
	}
}

func TestWaitForMessages_WatchTransportDefersMarkerUntilClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-wtd"
	const sessID = "session-wtd-0001"
	ctx := context.Background()

	enteredLiveRecv := make(chan struct{})
	var liveOnce atomic.Bool
	liveOnce.Store(true)
	svc.waitBeforeLiveRecvFn = func() {
		if liveOnce.CompareAndSwap(true, false) {
			close(enteredLiveRecv)
		}
	}

	resCh := make(chan WaitMessagesResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo,
			Transport: "watch", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errCh <- wErr
		resCh <- res
	}()

	select {
	case <-enteredLiveRecv:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch-transport WaitForMessages to enter live receive")
	}

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-wtd", ToAgentID: agentID, Repo: repo, Subject: "live-watch", Body: "body",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	var res WaitMessagesResult
	select {
	case res = <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch-transport WaitForMessages result")
	}
	if wErr := <-errCh; wErr != nil {
		t.Fatalf("WaitForMessages: %v", wErr)
	}
	if res.TimedOut || !res.Pushed || len(res.Messages) != 1 || res.Messages[0].ID != msg.ID {
		t.Fatalf("expected watch-transport WaitForMessages to claim and return live msg %s (Pushed=true), got %+v", msg.ID, res)
	}
}

func TestWaitForMessages_CursorReconcilesLiveArrivalWithDroppedBurstMessage(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-cdb"
	const sessID = "session-cdb-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cdb", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// Synchronize a cursor-based WaitForMessages right after its empty initial
	// Inbox check (about to block on sub.Ch).
	enteredLiveRecv := make(chan struct{})
	var liveOnce atomic.Bool
	liveOnce.Store(true)
	svc.waitBeforeLiveRecvFn = func() {
		if liveOnce.CompareAndSwap(true, false) {
			close(enteredLiveRecv)
		}
	}

	resCh := make(chan WaitMessagesResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errCh <- wErr
		resCh <- res
	}()

	select {
	case <-enteredLiveRecv:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cursor WaitForMessages to enter live receive")
	}

	// Persist dropped message #33 directly in TreeDB (simulating it being dropped
	// when sub.Ch was full), then send #34 live onto sub.Ch.
	now := time.Now().UTC()
	dropped33ID := newID("msg", now)
	dropped33Rec := MessageRecord{
		ID:          dropped33ID,
		FromAgentID: "sender-cdb",
		ToAgentID:   agentID,
		ToSessionID: sessID,
		Repo:        repo,
		Subject:     "dropped-33",
		Body:        "dropped-when-buffer-full",
		CreatedAt:   now.Unix(),
		ExpiresAt:   now.Add(24 * time.Hour).Unix(),
	}
	dropped33Rec.RepoLower = strings.ToLower(repo)
	populateMessageLowerFields(&dropped33Rec)
	raw33, mErr := json.Marshal(dropped33Rec)
	if mErr != nil {
		t.Fatalf("marshal dropped33: %v", mErr)
	}
	svc.mu.Lock()
	pErr := svc.putDoc(svc.msgCol, []byte(dropped33ID), raw33)
	svc.mu.Unlock()
	if pErr != nil {
		t.Fatalf("putDoc dropped33: %v", pErr)
	}
	time.Sleep(2 * time.Millisecond)

	live34, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-cdb", ToAgentID: agentID, Repo: repo, Subject: "live-34", Body: "live-34",
	})
	if err != nil {
		t.Fatalf("SendMessage live34: %v", err)
	}

	// Waiter wakes on live #34 from sub.Ch, MUST reconcile against the ordered
	// durable inbox instead of claiming #34, and return dropped #33 first!
	var got1 WaitMessagesResult
	select {
	case got1 = <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WaitForMessages result")
	}
	if wErr := <-errCh; wErr != nil {
		t.Fatalf("WaitForMessages 1: %v", wErr)
	}
	if got1.TimedOut || len(got1.Messages) != 1 || got1.Messages[0].ID != dropped33ID {
		t.Fatalf("expected dropped #33 (%s) before live #34 (%s), got %+v", dropped33ID, live34.ID, got1)
	}

	// Advancing the cursor to #33 then returns live #34.
	got2, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: dropped33ID,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || got2.TimedOut || len(got2.Messages) != 1 || got2.Messages[0].ID != live34.ID {
		t.Fatalf("expected live #34 (%s) after #33, got err=%v res=%+v", live34.ID, err, got2)
	}
}

func TestWaitForMessages_CursorReconciliationIncludesEmptyRepoMessage(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-er"
	const sessID = "session-er-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-er", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	enteredLiveRecv := make(chan struct{})
	var liveOnce atomic.Bool
	liveOnce.Store(true)
	svc.waitBeforeLiveRecvFn = func() {
		if liveOnce.CompareAndSwap(true, false) {
			close(enteredLiveRecv)
		}
	}

	resCh := make(chan WaitMessagesResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
			AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errCh <- wErr
		resCh <- res
	}()

	select {
	case <-enteredLiveRecv:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for repo-filtered cursor WaitForMessages")
	}

	// Send a repo-independent (Repo: "") message while WaitForMessages filters by repo.
	unscoped, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-er", ToAgentID: agentID, Repo: "", Subject: "global", Body: "must-deliver",
	})
	if err != nil {
		t.Fatalf("SendMessage unscoped: %v", err)
	}

	var res WaitMessagesResult
	select {
	case res = <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unscoped message delivery")
	}
	if wErr := <-errCh; wErr != nil {
		t.Fatalf("WaitForMessages: %v", wErr)
	}
	if res.TimedOut || len(res.Messages) != 1 || res.Messages[0].ID != unscoped.ID {
		t.Fatalf("expected unscoped msg %s delivered during repo-filtered cursor reconciliation, got %+v", unscoped.ID, res)
	}
}

func TestWaitForMessages_CursorWaitRefusesAdvanceOnIncompleteInboxRead(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-inc"
	const sessID = "session-inc-0001"
	ctx := context.Background()

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-inc", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	// Send an earlier message, then corrupt its stored JSON so decode fails.
	corrupt, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-inc", ToAgentID: agentID, Repo: repo, Subject: "corrupt", Body: "bad",
	})
	if err != nil {
		t.Fatalf("SendMessage corrupt: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	later, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-inc", ToAgentID: agentID, Repo: repo, Subject: "later", Body: "readable",
	})
	if err != nil {
		t.Fatalf("SendMessage later: %v", err)
	}
	svc.mu.Lock()
	corruptKeys, _ := json.Marshal(messageRecipientIDKeys(corrupt))
	pErr := svc.putDoc(svc.msgCol, []byte(corrupt.ID), []byte(`{"id":"`+corrupt.ID+`","to_agent_id":"`+agentID+`","to_lower":"`+agentID+`","to_session_id":"`+sessID+`","to_session_lower":"`+sessID+`","recipient_id_keys":`+string(corruptKeys)+`,"subject":12345}`))
	svc.mu.Unlock()
	if pErr != nil {
		t.Fatalf("corrupt putDoc: %v", pErr)
	}

	// Cursor-based WaitForMessages MUST return an error and MUST NOT claim later.
	if _, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	}); err == nil || !strings.Contains(err.Error(), "incomplete inbox read") {
		t.Fatalf("expected incomplete inbox read error, got %v", err)
	}

	msgs := svc.ListMessages(ctx, MessageListOptions{Repo: repo, Limit: 10})
	for _, m := range msgs {
		if m.ID == later.ID {
			if _, claimed := m.DeliveredBySession[sessID]; claimed {
				t.Fatalf("later message %s must NOT be claimed when earlier record failed to decode", later.ID)
			}
		}
	}
}

func TestPRGateWatcher_SecondaryRateLimitClassifiedBeforeTruncation(t *testing.T) {
	now := time.Date(2026, 12, 20, 16, 33, 0, 0, time.UTC)
	distantReset := now.Add(50 * time.Minute)
	longPrefix := strings.Repeat("x", 600)
	body := `{"message":"` + longPrefix + ` You have exceeded a secondary rate limit."}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(distantReset.Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	svc, cleanup := openTestCoord(t)
	defer cleanup()

	gov := &fakeQuotaObserver{nowFn: func() time.Time { return now }}
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint:      srv.URL,
		Token:         "test-token",
		QuotaObserver: gov,
		NowFn:         func() time.Time { return now },
	})
	ctx := context.Background()
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: "tree-db/treedb-repo-mcp", PR: 1998, AgentID: "agent-sec", SessionID: "session-sec-0001", TTLSec: 600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	_ = w.PollOnce(ctx)
	gov.mu.Lock()
	calls := gov.observedCalls
	lastStatus := gov.lastStatus
	gotReset := gov.lastHdr.Get("X-RateLimit-Reset")
	gotRem := gov.lastHdr.Get("X-RateLimit-Remaining")
	gov.mu.Unlock()
	if calls != 1 || lastStatus != http.StatusTooManyRequests {
		t.Fatalf("expected secondary limit past byte 512 classified before truncation and forwarded as 429, got calls=%d status=%d", calls, lastStatus)
	}
	if gotReset != "" || gotRem != "" {
		t.Fatalf("expected primary reset headers stripped for secondary limit past byte 512, got reset=%q rem=%q", gotReset, gotRem)
	}
}

func TestWaitForMessages_UnrelatedRollbackDoesNotInvalidateCursorClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	ctx := context.Background()

	seedA, err := svc.SendMessage(ctx, SendMessageInput{FromAgentID: "sender", ToAgentID: "agent-a", Repo: repo, Subject: "sa", Body: "sa"})
	if err != nil {
		t.Fatalf("SendMessage seedA: %v", err)
	}
	seedB, err := svc.SendMessage(ctx, SendMessageInput{FromAgentID: "sender", ToAgentID: "agent-b", Repo: repo, Subject: "sb", Body: "sb"})
	if err != nil {
		t.Fatalf("SendMessage seedB: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msgA, err := svc.SendMessage(ctx, SendMessageInput{FromAgentID: "sender", ToAgentID: "agent-a", Repo: repo, Subject: "a", Body: "a"})
	if err != nil {
		t.Fatalf("SendMessage msgA: %v", err)
	}
	msgB, err := svc.SendMessage(ctx, SendMessageInput{FromAgentID: "sender", ToAgentID: "agent-b", Repo: repo, Subject: "b", Body: "b"})
	if err != nil {
		t.Fatalf("SendMessage msgB: %v", err)
	}

	// Capture agent-b's rollbackGen before agent-a rolls back.
	_, genBefore := svc.deliveryRollbackSignal()

	// Agent A claims msgA and rolls back.
	svc.flushMu.Lock()
	ctxA, cancelA := context.WithCancel(ctx)
	errACh := make(chan error, 1)
	go func() {
		_, wErr := svc.WaitForMessages(ctxA, WaitMessagesOptions{
			AgentID: "agent-a", SessionID: "session-a-0001", Repo: repo, AfterID: seedA.ID,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 2 * time.Second,
		})
		errACh <- wErr
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		svc.mu.RLock()
		inFl := svc.inFlightClaims[claimedDeliveryTarget{sessionKey: "session-a-0001"}][msgA.ID].count > 0
		svc.mu.RUnlock()
		if inFl {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelA()
	svc.flushMu.Unlock()
	if errA := <-errACh; !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected agent-a context.Canceled, got %v", errA)
	}

	// Directly verify agent-b's cursor claim with the pre-rollback genBefore is
	// NOT invalidated by agent-a's rollback (0 spurious retries).
	claimed, _, _, _, _, stale, cancelErr := svc.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(
		ctx, "agent-b", "session-b-0001", seedB.ID, genBefore, nil, []string{msgB.ID}, "mcp-wait", true, false,
	)
	if cancelErr != nil || stale {
		t.Fatalf("expected agent-b claim NOT invalidated by unrelated agent-a rollback: stale=%v err=%v", stale, cancelErr)
	}
	if _, ok := claimed[msgB.ID]; !ok {
		t.Fatalf("expected agent-b to claim msgB (%s) on first attempt, got %+v", msgB.ID, claimed)
	}
	if _, _, _, staleBarrier := func() (any, any, any, bool) {
		_, st := svc.checkCursorReturnBarrier("agent-b", "session-b-0001", seedB.ID, genBefore, msgB.ID, nil)
		return nil, nil, nil, st
	}(); staleBarrier {
		t.Fatal("expected checkCursorReturnBarrier NOT stale for unrelated agent-b")
	}
}

func TestClaimMessageForSession_UncommittedRemainsUnreadAfterReopen(t *testing.T) {
	dbDir := filepath.Join(t.TempDir(), "db")
	openAt := func() (*Service, func()) {
		opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
		opts.BackgroundCheckpointInterval = -1
		opts.BackgroundCheckpointIdleDuration = -1
		opts.BackgroundIndexVacuumInterval = -1
		backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(opts)
		if err != nil {
			t.Fatalf("open treedb: %v", err)
		}
		mgr := collections.NewCollectionManager(backend)
		svc, err := OpenOnManager(mgr, func() error {
			if err := mgr.FlushAll(); err != nil {
				return err
			}
			return backend.Checkpoint()
		}, false)
		if err != nil {
			_ = mgr.Close()
			_ = closeFn()
			t.Fatalf("OpenOnManager: %v", err)
		}
		return svc, func() {
			_ = mgr.FlushAll()
			_ = backend.Checkpoint()
			_ = mgr.Close()
			_ = closeFn()
		}
	}

	ctx := context.Background()
	svc1, close1 := openAt()
	msg, err := svc1.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: "agent-sse", Repo: "tree-db/treedb-repo-mcp", Subject: "s", Body: "b",
	})
	if err != nil {
		close1()
		t.Fatalf("SendMessage: %v", err)
	}
	claimed, handle, err := svc1.ClaimMessageForSession(ctx, "agent-sse", "session-sse-01", msg.ID, "sse")
	if err != nil || !claimed || handle == nil {
		close1()
		t.Fatalf("ClaimMessageForSession: claimed=%v handle=%v err=%v", claimed, handle, err)
	}

	// While reserved in memory, competing consumers MUST skip it.
	if piggy := svc1.PopPiggybackMessagesForSession(ctx, "agent-sse", "session-sse-01", 5); len(piggy) != 0 {
		close1()
		t.Fatalf("expected 0 piggyback messages while reserved, got %+v", piggy)
	}
	inboxUndeliv, err := svc1.Inbox(ctx, InboxOptions{AgentID: "agent-sse", SessionID: "session-sse-01", UndeliveredOnly: true, Limit: 5})
	if err != nil {
		close1()
		t.Fatalf("Inbox: %v", err)
	}
	if len(inboxUndeliv.Messages) != 0 {
		close1()
		t.Fatalf("expected 0 undelivered inbox messages while reserved, got %+v", inboxUndeliv.Messages)
	}
	if wRes, wErr := svc1.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: "agent-sse", SessionID: "session-sse-01", Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 60 * time.Millisecond,
	}); wErr != nil || !wRes.TimedOut || len(wRes.Messages) != 0 {
		close1()
		t.Fatalf("expected WaitForMessages timeout while reserved, got res=%+v err=%v", wRes, wErr)
	}

	// Simulate crash/reopen with uncommitted reservation (do NOT call Commit).
	close1()
	svc2, close2 := openAt()
	defer close2()

	raw, err := doccodec.GetJSON(svc2.msgCol, []byte(msg.ID))
	if err != nil || len(raw) == 0 {
		t.Fatalf("GetJSON after reopen: len=%d err=%v", len(raw), err)
	}
	var rec MessageRecord
	if err := DecodeMessageRecord(raw, &rec); err != nil {
		t.Fatalf("DecodeMessageRecord: %v", err)
	}
	if rec.DeliveredCount != 0 || len(rec.DeliveredBy) != 0 || len(rec.DeliveredBySession) != 0 {
		t.Fatalf("expected zero durable delivery markers after uncommitted reopen, got count=%d by=%v bySess=%v", rec.DeliveredCount, rec.DeliveredBy, rec.DeliveredBySession)
	}
	inboxAfter, err := svc2.Inbox(ctx, InboxOptions{AgentID: "agent-sse", SessionID: "session-sse-01", UndeliveredOnly: true, Limit: 5})
	if err != nil || len(inboxAfter.Messages) != 1 || inboxAfter.Messages[0].ID != msg.ID || !inboxAfter.Messages[0].Unread {
		t.Fatalf("expected msg %s unread & undelivered after reopen, got %+v err=%v", msg.ID, inboxAfter.Messages, err)
	}

	// Verify Commit persists the durable marker and Rollback on a second msg writes nothing.
	claimed2, handle2, err := svc2.ClaimMessageForSession(ctx, "agent-sse", "session-sse-01", msg.ID, "sse")
	if err != nil || !claimed2 || handle2 == nil {
		t.Fatalf("re-claim after reopen: claimed=%v handle=%v err=%v", claimed2, handle2, err)
	}
	handle2.Commit()
	handle2.Rollback() // idempotent no-op after Commit
	raw2, err := doccodec.GetJSON(svc2.msgCol, []byte(msg.ID))
	if err != nil {
		t.Fatalf("GetJSON after Commit: %v", err)
	}
	var rec2 MessageRecord
	if err := DecodeMessageRecord(raw2, &rec2); err != nil {
		t.Fatalf("DecodeMessageRecord after Commit: %v", err)
	}
	if rec2.DeliveredCount != 1 || rec2.DeliveredBySession["session-sse-01"] == 0 {
		t.Fatalf("expected durable delivery marker after Commit, got count=%d bySess=%v", rec2.DeliveredCount, rec2.DeliveredBySession)
	}
}

func TestDeliveryRollbackGenByTarget_BoundedEviction(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	svc.mu.Lock()
	defer svc.mu.Unlock()

	expectedBefore := svc.deliveryRollbackGen
	for i := 0; i < maxDeliveryRollbackGenTargets+5; i++ {
		t := claimedDeliveryTarget{sessionKey: "session-evict-" + strconv.Itoa(i)}
		svc.recordTargetRollbackLocked([]claimedDeliveryTarget{t})
	}
	if len(svc.deliveryRollbackGenByTarget) > maxDeliveryRollbackGenTargets {
		t.Fatalf("expected deliveryRollbackGenByTarget bounded to %d, got %d", maxDeliveryRollbackGenTargets, len(svc.deliveryRollbackGenByTarget))
	}
	if svc.deliveryRollbackEvictedGen == 0 {
		t.Fatal("expected deliveryRollbackEvictedGen > 0 after exceeding cap")
	}
	// An evicted target checked against its pre-eviction generation MUST still report rollback.
	if !svc.hasTargetRollbackSinceLocked("session-evict-0", nil, expectedBefore) {
		t.Fatal("expected hasTargetRollbackSinceLocked=true for evicted target")
	}
	// A caller whose expectedGen is at the latest generation MUST NOT report rollback.
	if svc.hasTargetRollbackSinceLocked("session-evict-0", nil, svc.deliveryRollbackGen) {
		t.Fatal("expected hasTargetRollbackSinceLocked=false when expectedGen == current gen")
	}
}

func TestClaimMessageForSession_CommitFailureRetainsPendingLiveDelivered(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: "agent-sse-cf", Repo: "tree-db/treedb-repo-mcp", Subject: "s", Body: "b",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	claimed, handle, err := svc.ClaimMessageForSession(ctx, "agent-sse-cf", "session-sse-cf-01", msg.ID, "sse")
	if err != nil || !claimed || handle == nil {
		t.Fatalf("ClaimMessageForSession: claimed=%v handle=%v err=%v", claimed, handle, err)
	}

	svc.markDeliveredPutFn = func(key, raw []byte) error {
		return errors.New("injected durable marker write failure")
	}
	handle.Commit()

	// Competing consumers MUST NOT double-deliver after Commit failure.
	if piggy := svc.PopPiggybackMessagesForSession(ctx, "agent-sse-cf", "session-sse-cf-01", 5); len(piggy) != 0 {
		t.Fatalf("expected 0 piggyback messages after failed Commit, got %+v", piggy)
	}
	if wRes, wErr := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: "agent-sse-cf", SessionID: "session-sse-cf-01", Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 60 * time.Millisecond,
	}); wErr != nil || !wRes.TimedOut || len(wRes.Messages) != 0 {
		t.Fatalf("expected WaitForMessages timeout after failed Commit, got res=%+v err=%v", wRes, wErr)
	}

	svc.mu.RLock()
	_, kept := svc.pendingLiveDelivered[msg.ID]
	svc.mu.RUnlock()
	if !kept {
		t.Fatalf("expected %s retained in pendingLiveDelivered after Commit write failure", msg.ID)
	}

	// Clearing the injected failure lets retryPendingLiveDelivered persist the marker.
	svc.markDeliveredPutFn = nil
	svc.retryPendingLiveDelivered(10, nil)
	svc.mu.RLock()
	_, stillPending := svc.pendingLiveDelivered[msg.ID]
	svc.mu.RUnlock()
	if stillPending {
		t.Fatalf("expected %s cleared from pendingLiveDelivered after retry succeeds", msg.ID)
	}
	raw, err := doccodec.GetJSON(svc.msgCol, []byte(msg.ID))
	if err != nil || len(raw) == 0 {
		t.Fatalf("GetJSON after repair: len=%d err=%v", len(raw), err)
	}
	var rec MessageRecord
	if err := DecodeMessageRecord(raw, &rec); err != nil {
		t.Fatalf("DecodeMessageRecord: %v", err)
	}
	if rec.DeliveredBySession["session-sse-cf-01"] == 0 {
		t.Fatalf("expected durable delivery marker persisted after repair, got %+v", rec.DeliveredBySession)
	}
}

func TestClaimMessageForSessionAfter_SameMessageReturnsWaitChOnRollback(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: "agent-sse-same-id", Repo: "tree-db/treedb-repo-mcp", Subject: "s", Body: "b",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	claimed1, h1, wait1, err := svc.ClaimMessageForSessionAfter(ctx, "agent-sse-same-id", "session-sse-same-id", msg.ID, "", "sse")
	if err != nil || !claimed1 || h1 == nil || wait1 != nil {
		t.Fatalf("first claim failed: claimed=%v h=%v wait=%v err=%v", claimed1, h1, wait1, err)
	}
	claimed2, h2, wait2, err := svc.ClaimMessageForSessionAfter(ctx, "agent-sse-same-id", "session-sse-same-id", msg.ID, "", "sse")
	if err != nil || claimed2 || h2 != nil || wait2 == nil {
		t.Fatalf("expected waitCh on same-message contention, got claimed=%v h=%v wait=%v err=%v", claimed2, h2, wait2, err)
	}
	h1.Rollback()
	select {
	case <-wait2:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for same-message waitCh to close on Rollback")
	}
	claimed3, h3, wait3, err := svc.ClaimMessageForSessionAfter(ctx, "agent-sse-same-id", "session-sse-same-id", msg.ID, "", "sse")
	if err != nil || !claimed3 || h3 == nil || wait3 != nil {
		t.Fatalf("expected re-claim success after Rollback, got claimed=%v h=%v wait=%v err=%v", claimed3, h3, wait3, err)
	}
	h3.Commit()
}

func TestClaimMessageForSessionAfterGen_DetectsRollbackBetweenReadAndClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-sse-rbg"
	const sessID = "session-sse-rbg-01"

	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/treedb-repo-mcp", Subject: "1", Body: "1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/treedb-repo-mcp", Subject: "2", Body: "2",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	// Simulate another stream holding msg1 when our replay page was read.
	c1, h1, _, err := svc.ClaimMessageForSessionAfter(ctx, agentID, sessID, msg1.ID, "", "sse")
	if err != nil || !c1 || h1 == nil {
		t.Fatalf("Claim msg1 failed: c=%v h=%v err=%v", c1, h1, err)
	}
	genAtRead := svc.DeliveryRollbackGenForSession(agentID, sessID)

	// msg1 rolls back between reading the replay page and claiming msg2.
	h1.Rollback()

	claimed, h, waitCh, stale, err := svc.ClaimMessageForSessionAfterGen(ctx, agentID, sessID, msg2.ID, "", genAtRead, "sse")
	if err != nil || !stale || claimed || h != nil || waitCh != nil {
		t.Fatalf("expected staleSnapshot=true after rollback between read and claim, got claimed=%v h=%v wait=%v stale=%v err=%v", claimed, h, waitCh, stale, err)
	}

	// Re-reading with the refreshed rollback generation claims restored msg1 cleanly.
	genRefreshed := svc.DeliveryRollbackGenForSession(agentID, sessID)
	claimedR, hR, _, staleR, err := svc.ClaimMessageForSessionAfterGen(ctx, agentID, sessID, msg1.ID, "", genRefreshed, "sse")
	if err != nil || staleR || !claimedR || hR == nil {
		t.Fatalf("expected refreshed claim of msg1 to succeed, got claimed=%v h=%v stale=%v err=%v", claimedR, hR, staleR, err)
	}
	hR.Commit()
}

func TestDeliveryClaimHandle_CommitUsesReservedTargetAfterRebind(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-sse-rebind"
	const sessA = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	const sessB = "bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb"

	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: agentID, SessionID: sessA, Repo: "tree-db/treedb-repo-mcp", Status: "working"}); err != nil {
		t.Fatalf("TouchPresence sessA: %v", err)
	}
	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/treedb-repo-mcp", Subject: "s", Body: "b",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// Sessionless claim binds to sessA at claim time.
	claimed, handle, err := svc.ClaimMessageForSession(ctx, agentID, "", msg.ID, "sse")
	if err != nil || !claimed || handle == nil {
		t.Fatalf("ClaimMessageForSession: claimed=%v h=%v err=%v", claimed, handle, err)
	}
	// Rebind agent presence to sessB before Commit runs.
	if _, err := svc.TouchPresence(ctx, TouchPresenceInput{AgentID: agentID, SessionID: sessB, Repo: "tree-db/treedb-repo-mcp", Status: "working"}); err != nil {
		t.Fatalf("TouchPresence sessB: %v", err)
	}
	handle.Commit()

	raw, err := doccodec.GetJSON(svc.msgCol, []byte(msg.ID))
	if err != nil || len(raw) == 0 {
		t.Fatalf("GetJSON: len=%d err=%v", len(raw), err)
	}
	var rec MessageRecord
	if err := DecodeMessageRecord(raw, &rec); err != nil {
		t.Fatalf("DecodeMessageRecord: %v", err)
	}
	if rec.DeliveredBySession[sessA] == 0 {
		t.Fatalf("expected sessA marker persisted, got %+v", rec.DeliveredBySession)
	}
	if rec.DeliveredBySession[sessB] != 0 {
		t.Fatalf("expected sessB marker untouched, got %+v", rec.DeliveredBySession)
	}
}

func TestClaimMessageForSession_EnforcesPendingLiveDeliveredLimitAndRecovers(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-sse-cap"
	const sessID = "session-sse-cap-01"

	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/treedb-repo-mcp", Subject: "1", Body: "1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/treedb-repo-mcp", Subject: "2", Body: "2",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}

	// Pre-fill pendingLiveDelivered to maxPendingLiveDelivered-1 unexpired entries.
	futureExp := svc.now().Unix() + 3600
	svc.mu.Lock()
	svc.pendingLiveDelivered = make(map[string]liveDeliveryMarker, maxPendingLiveDelivered)
	for i := 0; i < maxPendingLiveDelivered-1; i++ {
		svc.pendingLiveDelivered["synth_"+strconv.Itoa(i)] = liveDeliveryMarker{
			expiresAt: futureExp,
			bySession: map[string]int64{sessID: 1},
		}
	}
	svc.mu.Unlock()

	// msg1 consumes the final slot and fails Commit -> pendingLiveDelivered hits cap.
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		return errors.New("injected commit failure")
	}
	c1, h1, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msg1.ID, "sse")
	if err != nil || !c1 || h1 == nil {
		t.Fatalf("expected msg1 to fill final slot, got c=%v h=%v err=%v", c1, h1, err)
	}
	h1.Commit()

	// msg2 MUST be rejected before exceeding maxPendingLiveDelivered.
	c2, h2, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msg2.ID, "sse")
	if err == nil || c2 || h2 != nil {
		t.Fatalf("expected msg2 rejected at cap %d, got c=%v h=%v err=%v", maxPendingLiveDelivered, c2, h2, err)
	}
	svc.mu.RLock()
	gotLen := len(svc.pendingLiveDelivered)
	svc.mu.RUnlock()
	if gotLen != maxPendingLiveDelivered {
		t.Fatalf("expected pendingLiveDelivered capped at %d, got %d", maxPendingLiveDelivered, gotLen)
	}

	// Recover storage and clear synthetic entries -> msg1 repairs and msg2 succeeds.
	svc.markDeliveredPutFn = nil
	svc.mu.Lock()
	for i := 0; i < maxPendingLiveDelivered-1; i++ {
		delete(svc.pendingLiveDelivered, "synth_"+strconv.Itoa(i))
	}
	svc.mu.Unlock()
	svc.retryPendingLiveDelivered(10, nil)

	c2r, h2r, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msg2.ID, "sse")
	if err != nil || !c2r || h2r == nil {
		t.Fatalf("expected msg2 claim to succeed after recovery, got c=%v h=%v err=%v", c2r, h2r, err)
	}
	h2r.Commit()
}

func TestInboxDetailed_IgnoresCorruptRecordBeforeAfterID(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-hist-corrupt"
	const sessID = "session-hist-corrupt-01"
	const repo = "tree-db/treedb-repo-mcp"

	oldMsg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "old", Body: "old",
	})
	if err != nil {
		t.Fatalf("SendMessage oldMsg: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	cursor, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "cursor", Body: "cursor",
	})
	if err != nil {
		t.Fatalf("SendMessage cursor: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	valid, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "valid", Body: "valid",
	})
	if err != nil {
		t.Fatalf("SendMessage valid: %v", err)
	}

	// Corrupt historical record strictly before cursor.ID.
	svc.mu.Lock()
	oldKeys, _ := json.Marshal(messageRecipientIDKeys(oldMsg))
	pErr := svc.putDoc(svc.msgCol, []byte(oldMsg.ID), []byte(`{"id":"`+oldMsg.ID+`","to_agent_id":"`+agentID+`","to_lower":"`+agentID+`","to_session_id":"`+sessID+`","to_session_lower":"`+sessID+`","recipient_id_keys":`+string(oldKeys)+`,"subject":12345}`))
	svc.mu.Unlock()
	if pErr != nil {
		t.Fatalf("putDoc corrupt oldMsg: %v", pErr)
	}

	unreadOnly := true
	resp, complete, err := svc.InboxDetailed(ctx, InboxOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, UnreadOnly: &unreadOnly, AfterID: cursor.ID, Limit: 10,
	})
	if err != nil {
		t.Fatalf("InboxDetailed: %v", err)
	}
	if !complete {
		t.Fatal("expected complete=true when corrupt record is strictly before AfterID")
	}
	if len(resp.Messages) != 1 || resp.Messages[0].ID != valid.ID {
		t.Fatalf("expected [%s], got %+v", valid.ID, resp.Messages)
	}
}

func TestRepairExistingPRGateMarkers_PreservesConcurrentlyAddedSession(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: "all", Repo: "tree-db/treedb-repo-mcp", Subject: "bc", Body: "bc",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	const sessA = "aaaaaaaa-0000-4000-8000-aaaaaaaaaaaa"
	const sessB = "bbbbbbbb-0000-4000-8000-bbbbbbbbbbbb"
	nowUnix := svc.now().Unix()

	// Seed session A in pendingLiveDelivered, then snapshot A while adding session B
	// concurrently before repairExistingPRGateMarkers finishes for A.
	snapshotA := MessageRecord{
		ID:                 msg.ID,
		ExpiresAt:          msg.ExpiresAt,
		DeliveredBySession: map[string]int64{sessA: nowUnix},
	}
	svc.mu.Lock()
	svc.recordPendingLiveDeliveredLocked(snapshotA)
	svc.recordPendingLiveDeliveredLocked(MessageRecord{
		ID:                 msg.ID,
		ExpiresAt:          msg.ExpiresAt,
		DeliveredBySession: map[string]int64{sessB: nowUnix + 1},
	})
	svc.mu.Unlock()

	if exists, rErr := svc.repairExistingPRGateMarkers(msg.ID, snapshotA); rErr != nil || !exists {
		t.Fatalf("repairExistingPRGateMarkers(snapshotA): exists=%v err=%v", exists, rErr)
	}

	// Session B MUST remain in pendingLiveDelivered after repairing only snapshot A.
	svc.mu.RLock()
	entry, stillPresent := svc.pendingLiveDelivered[msg.ID]
	_, hasA := entry.bySession[sessA]
	_, hasB := entry.bySession[sessB]
	svc.mu.RUnlock()
	if !stillPresent || hasA || !hasB {
		t.Fatalf("expected only sessB retained after repairing snapshotA, got present=%v hasA=%v hasB=%v", stillPresent, hasA, hasB)
	}

	// Subsequent retryPendingLiveDelivered persists sessB and clears the entry.
	svc.retryPendingLiveDelivered(10, nil)
	svc.mu.RLock()
	_, remaining := svc.pendingLiveDelivered[msg.ID]
	svc.mu.RUnlock()
	if remaining {
		t.Fatalf("expected pendingLiveDelivered[%s] cleared after repairing sessB", msg.ID)
	}
	raw, err := doccodec.GetJSON(svc.msgCol, []byte(msg.ID))
	if err != nil {
		t.Fatalf("GetJSON: %v", err)
	}
	var rec MessageRecord
	if err := DecodeMessageRecord(raw, &rec); err != nil {
		t.Fatalf("DecodeMessageRecord: %v", err)
	}
	if rec.DeliveredBySession[sessA] == 0 || rec.DeliveredBySession[sessB] == 0 {
		t.Fatalf("expected both sessA and sessB persisted, got %+v", rec.DeliveredBySession)
	}
}

func TestInFlightClaimBarrier_ScopedByRepoAndThreadFilter(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-scope"
	const sessID = "session-scope-01"

	msgA, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/repo-a", ThreadID: "thread-a", Subject: "a", Body: "a",
	})
	if err != nil {
		t.Fatalf("SendMessage msgA: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msgB, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/repo-b", ThreadID: "thread-b", Subject: "b", Body: "b",
	})
	if err != nil {
		t.Fatalf("SendMessage msgB: %v", err)
	}

	// Stream 1 holds an unresolved provisional claim on earlier msgA (repo-a, thread-a).
	cA, hA, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msgA.ID, "sse")
	if err != nil || !cA || hA == nil {
		t.Fatalf("Claim msgA: c=%v h=%v err=%v", cA, hA, err)
	}
	defer hA.Rollback()

	// Consumer filtered strictly to repo-b MUST NOT be blocked by msgA (repo-a).
	cB, hB, waitB, staleB, err := svc.ClaimMessageForSessionAfterGenReplayForRepo(ctx, agentID, sessID, msgB.ID, "", "tree-db/repo-b", svc.DeliveryRollbackGenForSession(agentID, sessID), false, "sse")
	if err != nil || staleB || waitB != nil || !cB || hB == nil {
		t.Fatalf("expected repo-b consumer unblocked by repo-a claim, got c=%v h=%v wait=%v stale=%v err=%v", cB, hB, waitB, staleB, err)
	}
	hB.Commit()

	// WaitForMessages filtered strictly to thread-b MUST NOT be blocked by thread-a claim either.
	msgB2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/repo-a", ThreadID: "thread-b", Subject: "b2", Body: "b2",
	})
	if err != nil {
		t.Fatalf("SendMessage msgB2: %v", err)
	}
	wRes, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: "tree-db/repo-a", ThreadID: "thread-b",
		AfterID: "msg_0", Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 200 * time.Millisecond,
	})
	if err != nil || wRes.TimedOut || len(wRes.Messages) != 1 || wRes.Messages[0].ID != msgB2.ID {
		t.Fatalf("expected thread-b waiter unblocked by thread-a claim, got res=%+v err=%v", wRes, err)
	}
}

func TestRollbackDeliveredTargets_RetriesFailedWriteAndRestoresEligibility(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-rb-retry"
	const sessID = "session-rb-retry-01"
	const repo = "tree-db/treedb-repo-mcp"

	seed, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "seed", Body: "seed",
	})
	if err != nil {
		t.Fatalf("SendMessage seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}

	// (a) Failed rollbackDeliveredTargetsWithUnregister retains target in
	// inFlightClaims and pendingClaimRollbacks until restoration succeeds.
	claimed, targets, _, complete, _, _, cErr := svc.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(
		ctx, agentID, sessID, seed.ID, 0, nil, []string{msg1.ID}, "mcp-wait", true, true,
	)
	if cErr != nil || !complete || len(claimed) != 1 {
		t.Fatalf("markDelivered msg1 failed: claimed=%v complete=%v err=%v", claimed, complete, cErr)
	}
	svc.rollbackPutFn = func(key, raw []byte) error {
		return errors.New("injected rollback write failure")
	}
	svc.rollbackDeliveredTargetsWithUnregister(targets, true)
	svc.mu.RLock()
	stillInFlight := svc.inFlightClaims[claimedDeliveryTarget{sessionKey: sessID}][msg1.ID].count > 0
	stillPending := len(svc.pendingClaimRollbacks[claimedDeliveryTarget{sessionKey: sessID}]) > 0
	svc.mu.RUnlock()
	if !stillInFlight || !stillPending {
		t.Fatalf("expected failed rollback retained (inFlight=%v pending=%v)", stillInFlight, stillPending)
	}

	// Clear injected failure; next WaitForMessages retries rollback and returns msg1.
	svc.rollbackPutFn = nil
	res1, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: seed.ID,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || res1.TimedOut || len(res1.Messages) != 1 || res1.Messages[0].ID != msg1.ID {
		t.Fatalf("expected msg1 restored and returned after rollback retry, got res=%+v err=%v", res1, err)
	}

	// (b) Inline cancellation rollback write failure retains pending rollback and recovers.
	time.Sleep(2 * time.Millisecond)
	msg2, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m2", Body: "m2",
	})
	if err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	svc.markDeliveredPutFn = func(key, raw []byte) error {
		cancel()
		return svc.putDoc(svc.msgCol, key, raw)
	}
	svc.rollbackPutFn = func(key, raw []byte) error {
		return errors.New("injected inline rollback failure")
	}
	_, genBeforeInline := svc.deliveryRollbackSignal()
	_, _, _, _, _, _, inlineErr := svc.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(
		cancelCtx, agentID, sessID, msg1.ID, genBeforeInline, nil, []string{msg2.ID}, "mcp-wait", true, true,
	)
	svc.markDeliveredPutFn = nil
	if !errors.Is(inlineErr, context.Canceled) {
		t.Fatalf("expected context.Canceled from inline cancel path, got %v", inlineErr)
	}
	svc.mu.RLock()
	inlineInFlight := svc.inFlightClaims[claimedDeliveryTarget{sessionKey: sessID}][msg2.ID].count > 0
	inlinePending := len(svc.pendingClaimRollbacks[claimedDeliveryTarget{sessionKey: sessID}]) > 0
	svc.mu.RUnlock()
	if !inlineInFlight || !inlinePending {
		t.Fatalf("expected failed inline rollback retained (inFlight=%v pending=%v)", inlineInFlight, inlinePending)
	}

	// Clear injected failure; next WaitForMessages recovers and delivers msg2.
	svc.rollbackPutFn = nil
	res2, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, AfterID: msg1.ID,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || res2.TimedOut || len(res2.Messages) != 1 || res2.Messages[0].ID != msg2.ID {
		t.Fatalf("expected msg2 restored and returned after inline rollback retry, got res=%+v err=%v", res2, err)
	}
}

func TestRetryPendingClaimRollbacks_ConcurrentDoesNotUndoNewerClaim(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-rb-conc"
	const sessID = "session-rb-conc-01"
	const repo = "tree-db/treedb-repo-mcp"

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "m1",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	claimed, targets, _, complete, _, _, err := svc.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(
		ctx, agentID, sessID, "", 0, nil, []string{msg.ID}, "mcp-wait", true, true,
	)
	if err != nil || !complete || len(claimed) != 1 {
		t.Fatalf("markDelivered: c=%v complete=%v err=%v", claimed, complete, err)
	}
	svc.rollbackPutFn = func(key, raw []byte) error { return errors.New("fail once") }
	svc.rollbackDeliveredTargetsWithUnregister(targets, true)

	// Two concurrent retryPendingClaimRollbacks calls must execute rollback ONCE.
	var calls atomic.Int32
	svc.rollbackPutFn = func(key, raw []byte) error {
		calls.Add(1)
		return svc.putDoc(svc.msgCol, key, raw)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			svc.retryPendingClaimRollbacks()
		}()
	}
	close(start)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 rollback write across concurrent retries, got %d", got)
	}

	// Reclaim by a newer consumer; another retryPendingClaimRollbacks call must NOT undo it.
	svc.rollbackPutFn = func(key, raw []byte) error {
		calls.Add(1)
		return svc.putDoc(svc.msgCol, key, raw)
	}
	cNew, hNew, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msg.ID, "sse")
	if err != nil || !cNew || hNew == nil {
		t.Fatalf("reclaim failed: c=%v h=%v err=%v", cNew, hNew, err)
	}
	hNew.Commit()
	svc.retryPendingClaimRollbacks()
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected stale retry NOT to touch newer claim (calls=%d)", got)
	}
	raw, err := doccodec.GetJSON(svc.msgCol, []byte(msg.ID))
	if err != nil {
		t.Fatalf("GetJSON: %v", err)
	}
	var rec MessageRecord
	if err := DecodeMessageRecord(raw, &rec); err != nil {
		t.Fatalf("DecodeMessageRecord: %v", err)
	}
	if rec.DeliveredBySession[sessID] == 0 {
		t.Fatalf("expected newer claim marker intact, got %+v", rec.DeliveredBySession)
	}
}

func TestCommitDeliveredTargets_RetainsPendingOnFlushFailure(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-commit-flushfail"
	const sessID = "session-commit-flushfail-01"

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: "tree-db/treedb-repo-mcp", Subject: "s", Body: "b",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	claimed, handle, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msg.ID, "sse")
	if err != nil || !claimed || handle == nil {
		t.Fatalf("ClaimMessageForSession: c=%v h=%v err=%v", claimed, handle, err)
	}

	// Put succeeds, but flush fails -> marker MUST be retained in pendingLiveDelivered.
	svc.flushManagerFn = func() error { return errors.New("injected flush failure") }
	handle.Commit()

	svc.mu.RLock()
	_, kept := svc.pendingLiveDelivered[msg.ID]
	svc.mu.RUnlock()
	if !kept {
		t.Fatalf("expected %s retained in pendingLiveDelivered after flush failure", msg.ID)
	}
	if piggy := svc.PopPiggybackMessagesForSession(ctx, agentID, sessID, 5); len(piggy) != 0 {
		t.Fatalf("expected 0 piggyback messages while pendingLiveDelivered holds %s, got %+v", msg.ID, piggy)
	}

	// Clearing flush failure lets retryPendingLiveDelivered persist and clear cleanly.
	svc.flushManagerFn = nil
	svc.retryPendingLiveDelivered(10, nil)
	svc.mu.RLock()
	_, stillPending := svc.pendingLiveDelivered[msg.ID]
	svc.mu.RUnlock()
	if stillPending {
		t.Fatalf("expected %s cleared from pendingLiveDelivered after flush recovery", msg.ID)
	}
}

func TestInboxDetailed_OldestFirstStopsDecodingAtLimit(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-inbox-bound"
	const sessID = "session-inbox-bound-01"
	const repo = "tree-db/treedb-repo-mcp"

	const total = 120
	for i := 0; i < total; i++ {
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m", Body: "m",
		}); err != nil {
			t.Fatalf("SendMessage %d: %v", i, err)
		}
	}

	svc.inboxDecodedCount.Store(0)
	svc.inboxIndexVisitedCount.Store(0)
	unreadOnly := true
	resp, complete, err := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            repo,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err != nil || !complete || len(resp.Messages) != 5 {
		t.Fatalf("InboxDetailed (SkipUnreadCount): len=%d complete=%v err=%v", len(resp.Messages), complete, err)
	}
	decoded := svc.inboxDecodedCount.Load()
	if decoded != 5 {
		t.Fatalf("expected OldestFirst SkipUnreadCount Limit=5 over %d messages to decode only 5 records, got %d", total, decoded)
	}
	visited := svc.inboxIndexVisitedCount.Load()
	if visited >= total {
		t.Fatalf("expected native recipient_id_keys Limit=5 index scan bounded well below %d entries, got %d", total, visited)
	}

	// Second page starting after page 1 must also seek directly in O(page).
	svc.inboxDecodedCount.Store(0)
	svc.inboxIndexVisitedCount.Store(0)
	page2, complete2, err2 := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            repo,
		AfterID:         resp.Messages[len(resp.Messages)-1].ID,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err2 != nil || !complete2 || len(page2.Messages) != 5 {
		t.Fatalf("InboxDetailed page 2: len=%d complete=%v err=%v", len(page2.Messages), complete2, err2)
	}
	if got := svc.inboxDecodedCount.Load(); got != 5 {
		t.Fatalf("expected page 2 to decode 5 records, got %d", got)
	}
	if got := svc.inboxIndexVisitedCount.Load(); got >= total {
		t.Fatalf("expected native seek page 2 bounded well below %d entries, got %d", total, got)
	}

	// Without SkipUnreadCount, UnreadCount must remain exact and independent of Limit.
	fullResp, fullComplete, fullErr := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:     agentID,
		SessionID:   sessID,
		Repo:        repo,
		UnreadOnly:  &unreadOnly,
		OldestFirst: true,
		Limit:       1,
	})
	if fullErr != nil || !fullComplete || len(fullResp.Messages) != 1 {
		t.Fatalf("InboxDetailed (exact count): len=%d complete=%v err=%v", len(fullResp.Messages), fullComplete, fullErr)
	}
	if fullResp.UnreadCount != total {
		t.Fatalf("expected UnreadCount=%d independent of Limit=1, got %d", total, fullResp.UnreadCount)
	}
}

func TestRetryPendingClaimRollbacks_PreservesPerRecipientBroadcastTargets(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentA = "agent-rb-bcast-a"
	const sessA = "session-rb-bcast-a-01"
	const agentB = "agent-rb-bcast-b"
	const sessB = "session-rb-bcast-b-01"

	bcast, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: "all", Repo: repo, Subject: "bcast", Body: "bcast",
	})
	if err != nil {
		t.Fatalf("SendMessage bcast: %v", err)
	}

	claimedA, targetsA, _, completeA, _, _, errA := svc.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(
		ctx, agentA, sessA, "", 0, nil, []string{bcast.ID}, "mcp-wait", true, true,
	)
	if errA != nil || !completeA || len(claimedA) != 1 {
		t.Fatalf("claim A failed: claimed=%v complete=%v err=%v", claimedA, completeA, errA)
	}
	claimedB, targetsB, _, completeB, _, _, errB := svc.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(
		ctx, agentB, sessB, "", 0, nil, []string{bcast.ID}, "mcp-wait", true, true,
	)
	if errB != nil || !completeB || len(claimedB) != 1 {
		t.Fatalf("claim B failed: claimed=%v complete=%v err=%v", claimedB, completeB, errB)
	}

	svc.rollbackPutFn = func(key, raw []byte) error {
		return errors.New("injected rollback failure")
	}
	svc.rollbackDeliveredTargetsWithUnregister(targetsA, true)
	svc.rollbackDeliveredTargetsWithUnregister(targetsB, true)

	svc.mu.RLock()
	pendingA := len(svc.pendingClaimRollbacks[claimedDeliveryTarget{sessionKey: sessA}])
	pendingB := len(svc.pendingClaimRollbacks[claimedDeliveryTarget{sessionKey: sessB}])
	svc.mu.RUnlock()
	if pendingA != 1 || pendingB != 1 {
		t.Fatalf("expected both recipients queued in pendingClaimRollbacks, got A=%d B=%d", pendingA, pendingB)
	}

	svc.rollbackPutFn = nil
	resA, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentA, SessionID: sessA, Repo: repo,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || resA.TimedOut || len(resA.Messages) != 1 || resA.Messages[0].ID != bcast.ID {
		t.Fatalf("expected recipient A to receive broadcast after rollback retry, got res=%+v err=%v", resA, err)
	}
	resB, err := svc.WaitForMessages(ctx, WaitMessagesOptions{
		AgentID: agentB, SessionID: sessB, Repo: repo,
		Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: time.Second,
	})
	if err != nil || resB.TimedOut || len(resB.Messages) != 1 || resB.Messages[0].ID != bcast.ID {
		t.Fatalf("expected recipient B to receive broadcast after rollback retry, got res=%+v err=%v", resB, err)
	}

	svc.mu.RLock()
	remPending := len(svc.pendingClaimRollbacks)
	remA := svc.inFlightClaims[claimedDeliveryTarget{sessionKey: sessA}][bcast.ID].count
	remB := svc.inFlightClaims[claimedDeliveryTarget{sessionKey: sessB}][bcast.ID].count
	svc.mu.RUnlock()
	if remPending != 0 || remA != 0 || remB != 0 {
		t.Fatalf("expected pending rollbacks and in-flight claims cleared, got pending=%d remA=%d remB=%d", remPending, remA, remB)
	}
}

func TestValidatePRGateEndpointAuth(t *testing.T) {
	cases := []struct {
		name     string
		endpoint string
		token    string
		wantErr  bool
	}{
		{"https with token", "https://api.github.com/graphql", "ghp_secret", false},
		{"https enterprise with token", "https://ghe.example.com/api/graphql", "ghp_secret", false},
		{"http 127.0.0.1 with token", "http://127.0.0.1:8080/graphql", "ghp_secret", false},
		{"http localhost with token", "http://localhost:8080/graphql", "ghp_secret", false},
		{"http ipv6 loopback with token", "http://[::1]:8080/graphql", "ghp_secret", false},
		{"http remote anonymous", "http://example.com/graphql", "", false},
		{"http remote with token", "http://example.com/graphql", "ghp_secret", true},
		{"http ip with token", "http://192.168.1.10:8080/graphql", "ghp_secret", true},
		{"ftp with token", "ftp://api.github.com/graphql", "ghp_secret", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePRGateEndpointAuth(tc.endpoint, tc.token)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for endpoint=%q token_set=%v", tc.endpoint, tc.token != "")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for endpoint=%q token_set=%v: %v", tc.endpoint, tc.token != "", err)
			}
		})
	}

	// Verify both request paths reject credentialed non-loopback HTTP before calling HTTP transport.
	w := &PRGateWatcher{}
	called := false
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		return nil, errors.New("should not be called")
	})}
	if _, err := w.executeBatchQuery(
		context.Background(),
		"http://example.com/graphql",
		client,
		"ghp_secret",
		nil,
		[]prGateTarget{{key: "owner/repo#1", repo: "owner/repo", owner: "owner", name: "repo", pr: 1}},
	); err == nil {
		t.Fatal("expected executeBatchQuery to reject credentialed non-loopback HTTP endpoint")
	}
	if _, _, err := w.postPRGateGraphQLPage(
		context.Background(),
		"http://example.com/graphql",
		client,
		"ghp_secret",
		nil,
		"query($cursor: String) { rateLimit { remaining } }",
		"c1",
		"checks",
	); err == nil {
		t.Fatal("expected postPRGateGraphQLPage to reject credentialed non-loopback HTTP endpoint")
	}
	if called {
		t.Fatal("HTTP transport must not be invoked for rejected credentialed HTTP endpoint")
	}

	// Same-host HTTPS -> non-loopback HTTP redirect must fail without forwarding Authorization.
	var sawDowngradedRequest bool
	redirectClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme == "https" {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": []string{"http://api.github.com/graphql"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		sawDowngradedRequest = true
		return nil, errors.New("downgraded HTTP request must not be sent")
	})}
	if _, err := w.executeBatchQuery(
		context.Background(),
		"https://api.github.com/graphql",
		redirectClient,
		"ghp_secret",
		nil,
		[]prGateTarget{{key: "owner/repo#1", repo: "owner/repo", owner: "owner", name: "repo", pr: 1}},
	); err == nil {
		t.Fatal("expected executeBatchQuery to reject HTTPS->HTTP redirect carrying bearer token")
	}
	if _, _, err := w.postPRGateGraphQLPage(
		context.Background(),
		"https://api.github.com/graphql",
		redirectClient,
		"ghp_secret",
		nil,
		"query($cursor: String) { rateLimit { remaining } }",
		"c1",
		"checks",
	); err == nil {
		t.Fatal("expected postPRGateGraphQLPage to reject HTTPS->HTTP redirect carrying bearer token")
	}
	if sawDowngradedRequest {
		t.Fatal("downgraded non-loopback HTTP redirect must not be executed")
	}
}

func TestPRGateWatcher_ExhaustedRetryStopsFailingFlushChunk(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 20, 20, 0, 0, 0, time.UTC)
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
		NowFn:    func() time.Time { return now },
	})
	var attempts atomic.Int64
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		attempts.Add(1)
		return errors.New("coord store unavailable")
	}

	const total = maxPRGatePendingNotifies + 64 // 576
	const repo = "tree-db/treedb-repo-mcp"
	w.mu.Lock()
	w.pendingByKey = make(map[prGatePendingKey]prGatePendingItem, total)
	for i := 0; i < total; i++ {
		pk := prGatePendingKey{
			watchKey:     repo + "#" + strconv.Itoa(7000+i),
			sessionLower: "session-ex-" + strconv.Itoa(i),
			terminal:     true,
		}
		w.pendingByKey[pk] = prGatePendingItem{
			key:       pk.watchKey,
			repo:      repo,
			pr:        7000 + i,
			terminal:  true,
			attempts:  maxPRGateNotifyAttempts - 1, // 9: next failure exhausts item
			expiresAt: now.Unix() + 3600,
			sub:       PRGateSubscriber{AgentID: "agent-ex-" + strconv.Itoa(i), SessionID: pk.sessionLower, ExpiresAt: now.Unix() + 3600},
		}
	}
	w.mu.Unlock()

	w.flushPendingNotifications(context.Background())

	if got := int(attempts.Load()); got != maxPRGatePendingNotifies {
		t.Fatalf("expected flushPendingNotifications to stop after first failing exhausted chunk (%d attempts), got %d", maxPRGatePendingNotifies, got)
	}
	w.mu.Lock()
	rem := len(w.pendingByKey)
	w.mu.Unlock()
	if rem != total-maxPRGatePendingNotifies {
		t.Fatalf("expected %d remaining unattempted items (first %d exhausted and dropped), got %d", total-maxPRGatePendingNotifies, maxPRGatePendingNotifies, rem)
	}
}

func TestInboxDetailed_OldestFirstRetainsUnconsumedBroadcastBeyondTruncatedDirectStream(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-bcast-retain"
	const sessID = "session-bcast-retain-01"
	const otherRepo = "tree-db/other-repo"
	const wantRepo = "tree-db/treedb-repo-mcp"

	for i := 0; i < 101; i++ {
		if _, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: otherRepo, Subject: "old", Body: "old",
		}); err != nil {
			t.Fatalf("SendMessage direct %d: %v", i, err)
		}
	}
	bcast, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: "all", Repo: wantRepo, Subject: "bcast", Body: "bcast",
	})
	if err != nil {
		t.Fatalf("SendMessage bcast: %v", err)
	}

	unreadOnly := true
	resp, complete, err := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:          agentID,
		SessionID:        sessID,
		Repo:             wantRepo,
		UnreadOnly:       &unreadOnly,
		OldestFirst:      true,
		SkipUnreadCount:  true,
		IncludeEmptyRepo: true,
		Limit:            50,
	})
	if err != nil || !complete {
		t.Fatalf("InboxDetailed: complete=%v err=%v", complete, err)
	}
	if len(resp.Messages) != 1 || resp.Messages[0].ID != bcast.ID {
		t.Fatalf("expected broadcast %s retained beyond truncated direct stream, got %+v", bcast.ID, resp.Messages)
	}
}

func TestInboxDetailed_OldestFirstGeometricChunkGrowthNearLinear(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-geo-chunk"
	const sessID = "session-geo-chunk-01"
	const repo = "tree-db/treedb-repo-mcp"

	const filtered = 500
	for i := 0; i < filtered; i++ {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "old", Body: "old",
		})
		if err != nil {
			t.Fatalf("SendMessage old %d: %v", i, err)
		}
		if _, err := svc.AckMessages(ctx, AckInput{AgentID: agentID, SessionID: sessID, MessageID: m.ID}); err != nil {
			t.Fatalf("AckMessages old %d: %v", i, err)
		}
	}
	wantIDs := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "new", Body: "new",
		})
		if err != nil {
			t.Fatalf("SendMessage new %d: %v", i, err)
		}
		wantIDs = append(wantIDs, m.ID)
	}

	svc.inboxIndexVisitedCount.Store(0)
	unreadOnly := true
	resp, complete, err := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            repo,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err != nil || !complete || len(resp.Messages) != 5 {
		t.Fatalf("InboxDetailed: len=%d complete=%v err=%v", len(resp.Messages), complete, err)
	}
	for i, want := range wantIDs {
		if resp.Messages[i].ID != want {
			t.Fatalf("msg[%d]: got %s want %s", i, resp.Messages[i].ID, want)
		}
	}
	visited := svc.inboxIndexVisitedCount.Load()
	// With fixed chunk=16 over 505 items, quadratic rescanning visits >8,000 entries.
	// With geometric doubling (16, 32, 64, 128, 256, 512), it visits ~1,417 entries.
	if visited > 2500 {
		t.Fatalf("expected near-linear index visits (<2500) with geometric chunk growth, got %d", visited)
	}
}

func TestRetryPendingLiveDelivered_RetainsMarkersUntilFlushSucceeds(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-repair-flushfail"
	const sessID = "session-repair-flushfail-01"
	const repo = "tree-db/treedb-repo-mcp"

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "s", Body: "b",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	markerRec := msg
	markerRec.DeliveredBySession = map[string]int64{sessID: svc.now().Unix()}
	svc.mu.Lock()
	svc.recordPendingLiveDeliveredLocked(markerRec)
	svc.mu.Unlock()

	// Keep flushUnlocked failing while the buffered marker write succeeds.
	origFlush := svc.flushFn
	svc.flushFn = func() error { return errors.New("injected flush failure") }
	svc.retryPendingLiveDelivered(10, nil)

	svc.mu.RLock()
	_, stillPending := svc.pendingLiveDelivered[msg.ID]
	svc.mu.RUnlock()
	if !stillPending {
		t.Fatalf("expected %s retained in pendingLiveDelivered while flushUnlocked fails", msg.ID)
	}
	if piggy := svc.PopPiggybackMessagesForSession(ctx, agentID, sessID, 5); len(piggy) != 0 {
		t.Fatalf("expected 0 piggyback messages while pendingLiveDelivered holds %s, got %+v", msg.ID, piggy)
	}

	// Recover flush -> retry clears the pending marker cleanly.
	svc.flushFn = origFlush
	svc.retryPendingLiveDelivered(10, nil)
	svc.mu.RLock()
	_, cleared := svc.pendingLiveDelivered[msg.ID]
	svc.mu.RUnlock()
	if cleared {
		t.Fatalf("expected %s cleared from pendingLiveDelivered after flushUnlocked succeeds", msg.ID)
	}
}

func TestInboxDetailed_LateCursorSeeksWithoutRescanningHistory(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-cursor-seek"
	const sessID = "session-cursor-seek-01"
	const repo = "tree-db/treedb-repo-mcp"

	var cursor string
	for i := 0; i < 400; i++ {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "old", Body: "old",
		})
		if err != nil {
			t.Fatalf("SendMessage old %d: %v", i, err)
		}
		cursor = m.ID
	}
	newIDs := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		m, err := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "new", Body: "new",
		})
		if err != nil {
			t.Fatalf("SendMessage new %d: %v", i, err)
		}
		newIDs = append(newIDs, m.ID)
	}

	unreadOnly := true
	svc.inboxIndexVisitedCount.Store(0)
	svc.inboxDecodedCount.Store(0)
	p1, complete1, err1 := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            repo,
		AfterID:         cursor,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err1 != nil || !complete1 || len(p1.Messages) != 5 {
		t.Fatalf("page 1: len=%d complete=%v err=%v", len(p1.Messages), complete1, err1)
	}
	if visited := svc.inboxIndexVisitedCount.Load(); visited > 16 {
		t.Fatalf("expected native recipient_id_keys seek for late cursor page 1 <= 16 entries, got %d", visited)
	}
	if decoded := svc.inboxDecodedCount.Load(); decoded != 5 {
		t.Fatalf("expected late cursor page 1 to decode 5 docs, got %d", decoded)
	}
	for i := 0; i < 5; i++ {
		if p1.Messages[i].ID != newIDs[i] {
			t.Fatalf("page 1 msg[%d]: got %s want %s", i, p1.Messages[i].ID, newIDs[i])
		}
	}

	// Repeated replay page starting after page 1 must also seek directly without rescanning history.
	svc.inboxIndexVisitedCount.Store(0)
	svc.inboxDecodedCount.Store(0)
	p2, complete2, err2 := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            repo,
		AfterID:         p1.Messages[len(p1.Messages)-1].ID,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err2 != nil || !complete2 || len(p2.Messages) != 5 {
		t.Fatalf("page 2: len=%d complete=%v err=%v", len(p2.Messages), complete2, err2)
	}
	if visited := svc.inboxIndexVisitedCount.Load(); visited > 16 {
		t.Fatalf("expected native recipient_id_keys seek for late cursor page 2 <= 16 entries, got %d", visited)
	}
	if decoded := svc.inboxDecodedCount.Load(); decoded != 5 {
		t.Fatalf("expected late cursor page 2 to decode 5 docs, got %d", decoded)
	}
	for i := 0; i < 5; i++ {
		if p2.Messages[i].ID != newIDs[5+i] {
			t.Fatalf("page 2 msg[%d]: got %s want %s", i, p2.Messages[i].ID, newIDs[5+i])
		}
	}
}

func TestPRGateWatcher_RetryCapacityBackpressureOnNewSubscriberAndBoundedFlush(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := time.Date(2026, 12, 20, 19, 5, 0, 0, time.UTC)
	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
		NowFn:    func() time.Time { return now },
	})
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var attempts atomic.Int64
	var delivered atomic.Int64
	w.sendNotifyFn = func(ctx context.Context, sub PRGateSubscriber, repo, taskRef, threadID, priority, subject, body string) error {
		attempts.Add(1)
		if shouldFail.Load() {
			return errors.New("coord store unavailable")
		}
		delivered.Add(1)
		return nil
	}

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const watchCount = 9
	const subsPerWatch = 64
	const total = watchCount * subsPerWatch // 576 > maxPRGatePendingNotifies (512)
	var items []prGatePendingItem
	for wi := 0; wi < watchCount; wi++ {
		pr := 5000 + wi
		var subs []PRGateSubscriber
		for si := 0; si < subsPerWatch; si++ {
			aid := "agent-cap-" + strconv.Itoa(wi) + "-" + strconv.Itoa(si)
			sid := "session-cap-" + strconv.Itoa(wi) + "-" + strconv.Itoa(si) + "-0001"
			if _, err := w.Watch(ctx, PRGateWatchInput{Repo: repo, PR: pr, AgentID: aid, SessionID: sid, TTLSec: 3600}); err != nil {
				t.Fatalf("Watch(pr=%d, sub=%d): %v", pr, si, err)
			}
			subs = append(subs, PRGateSubscriber{AgentID: aid, SessionID: sid, ExpiresAt: now.Unix() + 3600})
		}
		w.mu.Lock()
		entry := w.watches[strings.ToLower(repo)+"#"+strconv.Itoa(pr)]
		items = append(items, w.makePendingItems(now, entry, []string{"rollup_changed:FAILURE"}, PRGateState{Repo: repo, PR: pr, State: "OPEN", RollupState: "FAILURE"}, subs, false)...)
		w.mu.Unlock()
	}

	// Store outage across 9 existing watches x 64 existing subscribers = 576 failures.
	w.deliverImmediate(ctx, items)
	w.mu.Lock()
	queued := len(w.pendingByKey)
	w.mu.Unlock()
	if queued != total {
		t.Fatalf("expected all %d unexpired obligations retained without silent eviction, got %d", total, queued)
	}

	// Adding a NEW subscriber to an already-existing watch with <64 subs must be rejected under backpressure.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 5000, AgentID: "agent-new-over-cap", SessionID: "session-new-over-cap-01", TTLSec: 600,
	}); err == nil || (!strings.Contains(err.Error(), "retry limit reached") && !strings.Contains(err.Error(), "subscriber limit reached")) {
		t.Fatalf("expected admission backpressure error on existing watch, got %v", err)
	}
	// Verify directly on an existing watch that still has spare subscriber slots (<64).
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{
		Repo: repo, PR: 5000, AgentID: "agent-cap-0-0", SessionID: "session-cap-0-0-0001",
	}); err != nil {
		t.Fatalf("Unwatch: %v", err)
	}
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 5000, AgentID: "agent-new-over-cap", SessionID: "session-new-over-cap-01", TTLSec: 600,
	}); err == nil || !strings.Contains(err.Error(), "retry limit reached") {
		t.Fatalf("expected retry limit backpressure when adding new subscriber to existing watch with spare slots, got %v", err)
	}

	// Renewing an already-existing subscriber on an existing watch MUST still succeed.
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: 5000, AgentID: "agent-cap-0-1", SessionID: "session-cap-0-1-0001", TTLSec: 3600,
	}); err != nil {
		t.Fatalf("expected renewal of existing subscriber to succeed under backpressure, got %v", err)
	}

	// While store is still failing, flushPendingNotifications must cap the retry batch at maxPRGatePendingNotifies (512) and stop after chunk 1 fails.
	attempts.Store(0)
	w.flushPendingNotifications(ctx)
	if got := int(attempts.Load()); got > maxPRGatePendingNotifies {
		t.Fatalf("expected bounded failing flush chunk <= %d attempts, got %d", maxPRGatePendingNotifies, got)
	}

	// Recover store and call flushPendingNotifications -> all 576 - 1 delivered.
	shouldFail.Store(false)
	w.flushPendingNotifications(ctx)
	if got := int(delivered.Load()); got != total-1 {
		t.Fatalf("expected %d notifications delivered across bounded chunks on recovery, got %d", total-1, got)
	}
}

func TestInboxDetailed_UnrelatedCorruptRecordDoesNotBlockCursorSeek(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const healthyAgent = "agent-healthy-cursor"
	const healthySess = "session-healthy-cursor-01"
	const unrelatedAgent = "agent-unrelated-corrupt"
	const repo = "tree-db/treedb-repo-mcp"

	before, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: healthyAgent, Repo: repo, Subject: "before", Body: "before",
	})
	if err != nil {
		t.Fatalf("SendMessage before: %v", err)
	}
	corrupt, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: unrelatedAgent, Repo: repo, Subject: "corrupt", Body: "corrupt",
	})
	if err != nil {
		t.Fatalf("SendMessage corrupt: %v", err)
	}
	svc.mu.Lock()
	corruptKeys, _ := json.Marshal(messageRecipientIDKeys(corrupt))
	pErr := svc.putDoc(svc.msgCol, []byte(corrupt.ID), []byte(`{"id":"`+corrupt.ID+`","to_agent_id":"`+unrelatedAgent+`","to_lower":"`+unrelatedAgent+`","recipient_id_keys":`+string(corruptKeys)+`,"subject":12345}`))
	svc.mu.Unlock()
	if pErr != nil {
		t.Fatalf("corrupt unrelated doc: %v", pErr)
	}
	after, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: healthyAgent, Repo: repo, Subject: "after", Body: "after",
	})
	if err != nil {
		t.Fatalf("SendMessage after: %v", err)
	}

	svc.inboxDecodedCount.Store(0)
	unreadOnly := true
	resp, complete, err := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         healthyAgent,
		SessionID:       healthySess,
		Repo:            repo,
		AfterID:         before.ID,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err != nil || !complete {
		t.Fatalf("expected healthy recipient cursor seek complete=true err=nil despite unrelated corrupt doc, got complete=%v err=%v", complete, err)
	}
	if len(resp.Messages) != 1 || resp.Messages[0].ID != after.ID {
		t.Fatalf("expected message %s, got %+v", after.ID, resp.Messages)
	}
	if decoded := svc.inboxDecodedCount.Load(); decoded != 1 {
		t.Fatalf("expected only 1 doc decoded (unrelated corrupt record untouched), got %d", decoded)
	}
}

func TestInboxDetailed_LargeBucketColdLoadOnceThenZeroVisits(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-large-bucket"
	const sessID = "session-large-bucket-01"
	const otherRepo = "tree-db/other-repo"
	const wantRepo = "tree-db/treedb-repo-mcp"

	const oldCount = 9000 // strictly > previous 8192 chunk cap
	now := svc.now().Unix()
	var lateCursor string
	svc.mu.Lock()
	for i := 0; i < oldCount; i++ {
		id := "msg_" + strconv.FormatInt(int64(1000000000+i), 10) + "_00000001"
		rec := MessageRecord{
			ID:        id,
			FromLower: "sender",
			ToAgentID: agentID,
			ToLower:   agentID,
			Repo:      otherRepo,
			RepoLower: otherRepo,
			Subject:   "old",
			Body:      "old",
			CreatedAt: now,
			ExpiresAt: now + 86400,
		}
		populateMessageLowerFields(&rec)
		raw, mErr := json.Marshal(rec)
		if mErr != nil {
			svc.mu.Unlock()
			t.Fatalf("marshal %d: %v", i, mErr)
		}
		if pErr := svc.putDoc(svc.msgCol, []byte(id), raw); pErr != nil {
			svc.mu.Unlock()
			t.Fatalf("putDoc %d: %v", i, pErr)
		}
		if i == oldCount-2 {
			lateCursor = id
		}
	}
	targetID := "msg_" + strconv.FormatInt(int64(1000000000+oldCount), 10) + "_00000001"
	targetRec := MessageRecord{
		ID:        targetID,
		FromLower: "sender",
		ToAgentID: agentID,
		ToLower:   agentID,
		Repo:      wantRepo,
		RepoLower: wantRepo,
		Subject:   "target",
		Body:      "target",
		CreatedAt: now,
		ExpiresAt: now + 86400,
	}
	populateMessageLowerFields(&targetRec)
	targetRaw, mErr := json.Marshal(targetRec)
	if mErr != nil {
		svc.mu.Unlock()
		t.Fatalf("marshal target: %v", mErr)
	}
	if pErr := svc.putDoc(svc.msgCol, []byte(targetID), targetRaw); pErr != nil {
		svc.mu.Unlock()
		t.Fatalf("putDoc target: %v", pErr)
	}
	svc.mu.Unlock()

	unreadOnly := true
	svc.inboxIndexVisitedCount.Store(0)
	resp1, complete1, err1 := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            wantRepo,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err1 != nil || !complete1 || len(resp1.Messages) != 1 || resp1.Messages[0].ID != targetID {
		t.Fatalf("cold read: complete=%v err=%v msgs=%+v", complete1, err1, resp1.Messages)
	}
	if visited := svc.inboxIndexVisitedCount.Load(); visited != oldCount+1 {
		t.Fatalf("expected exactly one linear native range scan (%d visits), got %d", oldCount+1, visited)
	}

	// Late cursor seek must use native TreeDB range lower bound and visit only entries strictly after lateCursor (2 entries).
	svc.inboxIndexVisitedCount.Store(0)
	svc.inboxDecodedCount.Store(0)
	resp2, complete2, err2 := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            wantRepo,
		AfterID:         lateCursor,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err2 != nil || !complete2 || len(resp2.Messages) != 1 || resp2.Messages[0].ID != targetID {
		t.Fatalf("late cursor seek: complete=%v err=%v msgs=%+v", complete2, err2, resp2.Messages)
	}
	if visited := svc.inboxIndexVisitedCount.Load(); visited != 2 {
		t.Fatalf("expected 2 index visits after lateCursor via native seek, got %d", visited)
	}
	if decoded := svc.inboxDecodedCount.Load(); decoded != 2 {
		t.Fatalf("expected 2 docs decoded after lateCursor, got %d", decoded)
	}

	// Replay after targetID returns empty with 0 index visits and 0 decoded docs.
	svc.inboxIndexVisitedCount.Store(0)
	svc.inboxDecodedCount.Store(0)
	resp3, complete3, err3 := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            wantRepo,
		AfterID:         targetID,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           5,
	})
	if err3 != nil || !complete3 || len(resp3.Messages) != 0 {
		t.Fatalf("replay after target: complete=%v err=%v msgs=%+v", complete3, err3, resp3.Messages)
	}
	if visited, decoded := svc.inboxIndexVisitedCount.Load(), svc.inboxDecodedCount.Load(); visited != 0 || decoded != 0 {
		t.Fatalf("expected 0 visits and 0 decodes after targetID, got visited=%d decoded=%d", visited, decoded)
	}
}

func TestSendPRGateMessageIdempotent_RetainsMarkersUntilFlushSucceeds(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-idemp-flush"
	const sessID = "session-idemp-flush-01"
	const repo = "tree-db/treedb-repo-mcp"

	_, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
		AgentID:   agentID,
		SessionID: sessID,
		Repo:      repo,
		Transport: "sse",
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}
	defer unsub()

	origFlush := svc.flushFn
	svc.flushFn = func() error { return errors.New("injected flush failure") }

	var inserted, published, markersPersisted bool
	var msgID string
	var pendingMarkerRec *MessageRecord
	sendErr := svc.sendPRGateMessageIdempotent(
		ctx, agentID, sessID, repo, "task", "pr-gate:test#1", "high", "subj", "body",
		&msgID, time.Time{}, &inserted, &published, &markersPersisted, &pendingMarkerRec, false,
	)
	if sendErr == nil {
		t.Fatal("expected flush error from sendPRGateMessageIdempotent")
	}
	if pendingMarkerRec == nil {
		t.Fatal("expected pendingMarkerRec retained when flushUnlocked fails")
	}
	svc.mu.RLock()
	_, stillPending := svc.pendingLiveDelivered[msgID]
	svc.mu.RUnlock()
	if !stillPending {
		t.Fatalf("expected %s retained in pendingLiveDelivered when flushUnlocked fails", msgID)
	}

	// Recover flush and retry on same ID -> markers clear only after flush succeeds.
	svc.flushFn = origFlush
	if err := svc.sendPRGateMessageIdempotent(
		ctx, agentID, sessID, repo, "task", "pr-gate:test#1", "high", "subj", "body",
		&msgID, time.Time{}, &inserted, &published, &markersPersisted, &pendingMarkerRec, false,
	); err != nil {
		t.Fatalf("retry sendPRGateMessageIdempotent after flush recovery: %v", err)
	}
	if pendingMarkerRec != nil {
		t.Fatal("expected pendingMarkerRec cleared after flushUnlocked succeeds")
	}
	svc.mu.RLock()
	_, cleared := svc.pendingLiveDelivered[msgID]
	svc.mu.RUnlock()
	if cleared {
		t.Fatalf("expected %s cleared from pendingLiveDelivered after flushUnlocked succeeds", msgID)
	}
}

func TestWaitForMessages_RollbackDoesNotWakeUnrelatedRecipient(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const agentA = "agent-rb-scope-a"
	const sessA = "session-rb-scope-a-01"
	const agentB = "agent-rb-scope-b"
	const sessB = "session-rb-scope-b-01"

	bReady := make(chan struct{})
	var bReadyOnce sync.Once
	svc.waitBeforeLiveRecvFn = func() {
		bReadyOnce.Do(func() { close(bReady) })
	}

	bCtx, bCancel := context.WithCancel(ctx)
	defer bCancel()
	bDone := make(chan error, 1)
	go func() {
		_, err := svc.WaitForMessages(bCtx, WaitMessagesOptions{
			AgentID: agentB, SessionID: sessB, Repo: repo,
			Transport: "mcp-wait", Limit: 1, MarkDelivered: true, Timeout: 5 * time.Second,
		})
		bDone <- err
	}()
	select {
	case <-bReady:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for unrelated waiter B to enter live receive")
	}

	// Capture B's baseline message-inbox query count (excluding agent_presence lookups).
	time.Sleep(15 * time.Millisecond)
	queriesBefore := svc.stats.snapshot().PerIndexHits[ColAgentMessages+".recipient_id_keys"]

	// Send, claim, and roll back a message for recipient A (unrelated to B).
	msgA, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentA, Repo: repo, Subject: "a", Body: "a",
	})
	if err != nil {
		t.Fatalf("SendMessage A: %v", err)
	}
	claimedA, targetsA, _, completeA, _, _, errA := svc.markDeliveredForSessionDetailedWithTargetsAfterGenCtx(
		ctx, agentA, sessA, "", 0, nil, []string{msgA.ID}, "mcp-wait", true, true,
	)
	if errA != nil || !completeA || len(claimedA) != 1 {
		t.Fatalf("claim A: claimed=%v complete=%v err=%v", claimedA, completeA, errA)
	}
	svc.rollbackDeliveredTargetsWithUnregister(targetsA, true)

	// Wait briefly to confirm B ignored A's rollback wakeup without rescanning its inbox.
	time.Sleep(60 * time.Millisecond)
	queriesAfter := svc.stats.snapshot().PerIndexHits[ColAgentMessages+".recipient_id_keys"]
	if queriesAfter != queriesBefore {
		t.Fatalf("expected unrelated recipient B NOT to rescan inbox on A's rollback (before=%d after=%d)", queriesBefore, queriesAfter)
	}
	bCancel()
	select {
	case <-bDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for waiter B to exit")
	}
}

func TestBackfillRecipientIDKeys_BatchedMigrationOverMultiplePages(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-bf-batch"
	const sessID = "session-bf-batch-01"
	const repo = "tree-db/treedb-repo-mcp"
	const total = 320 // > backfillBatchSize (256)

	now := svc.now().Unix()
	wantIDs := make([]string, 0, total)
	svc.mu.Lock()
	for i := 0; i < total; i++ {
		id := "msg_" + strconv.FormatInt(int64(2000000000+i), 10) + "_00000001"
		wantIDs = append(wantIDs, id)
		// Legacy message doc lacking recipient_id_keys.
		rec := MessageRecord{
			ID:        id,
			FromLower: "sender",
			ToAgentID: agentID,
			ToLower:   agentID,
			Repo:      repo,
			RepoLower: repo,
			Subject:   "legacy",
			Body:      "legacy",
			CreatedAt: now,
			ExpiresAt: now + 86400,
		}
		raw, mErr := json.Marshal(rec)
		if mErr != nil {
			svc.mu.Unlock()
			t.Fatalf("marshal %d: %v", i, mErr)
		}
		if pErr := svc.putDoc(svc.msgCol, []byte(id), raw); pErr != nil {
			svc.mu.Unlock()
			t.Fatalf("putDoc %d: %v", i, pErr)
		}
	}
	svc.mu.Unlock()

	svc.mu.Lock()
	bfErr := svc.backfillNormalizedFieldsLocked()
	svc.mu.Unlock()
	if bfErr != nil {
		t.Fatalf("backfillNormalizedFieldsLocked: %v", bfErr)
	}
	if svc.recipientIDKeysBackfillIncomplete.Load() {
		t.Fatal("expected clean batched backfill to clear recipientIDKeysBackfillIncomplete")
	}

	var gotIDs []string
	afterID := ""
	unreadOnly := true
	for {
		resp, complete, err := svc.InboxDetailed(ctx, InboxOptions{
			AgentID:         agentID,
			SessionID:       sessID,
			Repo:            repo,
			AfterID:         afterID,
			UnreadOnly:      &unreadOnly,
			OldestFirst:     true,
			SkipUnreadCount: true,
			Limit:           100,
		})
		if err != nil || !complete {
			t.Fatalf("InboxDetailed: complete=%v err=%v", complete, err)
		}
		if len(resp.Messages) == 0 {
			break
		}
		for _, m := range resp.Messages {
			gotIDs = append(gotIDs, m.ID)
		}
		afterID = resp.Messages[len(resp.Messages)-1].ID
	}
	if len(gotIDs) != total {
		t.Fatalf("expected all %d backfilled messages returned, got %d", total, len(gotIDs))
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Fatalf("msg[%d]: got %s want %s", i, gotIDs[i], wantIDs[i])
		}
	}
}

func TestBackfillRecipientIDKeys_MalformedLegacyRecordFallsBackWithoutSkipping(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-bf-bad"
	const sessID = "session-bf-bad-01"
	const repo = "tree-db/treedb-repo-mcp"

	now := svc.now().Unix()
	badID := "msg_3000000001_00000001"
	goodID := "msg_3000000002_00000001"
	badRaw := []byte(`{"id":"` + badID + `","to_agent_id":"` + agentID + `","to_lower":"` + agentID + `","repo":"` + repo + `","repo_lower":"` + repo + `","subject":12345}`)
	goodRec := MessageRecord{
		ID:        goodID,
		FromLower: "sender",
		ToAgentID: agentID,
		ToLower:   agentID,
		Repo:      repo,
		RepoLower: repo,
		Subject:   "good",
		Body:      "good",
		CreatedAt: now,
		ExpiresAt: now + 86400,
	}
	goodRaw, mErr := json.Marshal(goodRec)
	if mErr != nil {
		t.Fatalf("marshal good: %v", mErr)
	}

	svc.mu.Lock()
	if pErr := svc.putDoc(svc.msgCol, []byte(badID), badRaw); pErr != nil {
		svc.mu.Unlock()
		t.Fatalf("putDoc bad: %v", pErr)
	}
	if pErr := svc.putDoc(svc.msgCol, []byte(goodID), goodRaw); pErr != nil {
		svc.mu.Unlock()
		t.Fatalf("putDoc good: %v", pErr)
	}
	bfErr := svc.backfillNormalizedFieldsLocked()
	svc.mu.Unlock()
	if bfErr != nil {
		t.Fatalf("backfillNormalizedFieldsLocked: %v", bfErr)
	}
	if !svc.recipientIDKeysBackfillIncomplete.Load() {
		t.Fatal("expected malformed legacy record to set recipientIDKeysBackfillIncomplete=true")
	}

	// Must fall back to legacy scan, report complete=false, and still return the valid message.
	unreadOnly := true
	resp, complete, err := svc.InboxDetailed(ctx, InboxOptions{
		AgentID:         agentID,
		SessionID:       sessID,
		Repo:            repo,
		UnreadOnly:      &unreadOnly,
		OldestFirst:     true,
		SkipUnreadCount: true,
		Limit:           10,
	})
	if err != nil {
		t.Fatalf("InboxDetailed: %v", err)
	}
	if complete {
		t.Fatal("expected complete=false when malformed legacy record triggered fallback scan")
	}
	if len(resp.Messages) != 1 || resp.Messages[0].ID != goodID {
		t.Fatalf("expected valid message %s returned, got %+v", goodID, resp.Messages)
	}
}

func TestPRGateWatcher_FlushOnlyRepairsCoalescePerService(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var flushCalls atomic.Int64
	var failFlush atomic.Bool
	failFlush.Store(true)
	svc.flushFn = func() error {
		flushCalls.Add(1)
		if failFlush.Load() {
			return errors.New("persistent flush failure")
		}
		return nil
	}

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
	})
	now := time.Now().UTC()
	const total = maxPRGatePendingNotifies + 64 // 576 > 512

	w.mu.Lock()
	for i := 0; i < total; i++ {
		w.enqueueRetryItemLocked(prGatePendingItem{
			key:              "tree-db/treedb-repo-mcp#" + strconv.Itoa(8000+i),
			repo:             "tree-db/treedb-repo-mcp",
			pr:               8000 + i,
			msgID:            "msg-flush-only-" + strconv.Itoa(i),
			inserted:         true,
			published:        true,
			markersPersisted: true,
			flushed:          false,
			pendingVerify:    false,
			pendingMarkerRec: nil,
			deliveredSvc:     svc,
			stateSeq:         uint64(i + 1),
			attempts:         1,
			expiresAt:        now.Unix() + 3600,
			sub:              PRGateSubscriber{AgentID: "agent-fo-" + strconv.Itoa(i), SessionID: "session-fo-" + strconv.Itoa(i), ExpiresAt: now.Unix() + 3600},
		})
	}
	repairsLen := len(w.pendingMarkerRepairs)
	flushSvcsLen := len(w.pendingFlushServices)
	w.mu.Unlock()

	if repairsLen != total || flushSvcsLen != 1 {
		t.Fatalf("expected all %d distinct flush-only obligations retained and coalesced to 1 service, got repairs=%d flushSvcs=%d", total, repairsLen, flushSvcsLen)
	}

	w.flushPendingNotifications(context.Background())
	if got := flushCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced flush attempt during persistent outage, got %d", got)
	}
	w.mu.Lock()
	stillPending := len(w.pendingFlushServices)
	w.mu.Unlock()
	if stillPending != 1 {
		t.Fatalf("expected coalesced flush obligation retained on failure, got %d", stillPending)
	}

	failFlush.Store(false)
	w.flushPendingNotifications(context.Background())
	if got := flushCalls.Load(); got < 2 {
		t.Fatalf("expected recovery flush attempt (total >=2), got %d", got)
	}
	w.mu.Lock()
	afterOK := len(w.pendingFlushServices)
	w.mu.Unlock()
	if afterOK != 0 {
		t.Fatalf("expected coalesced flush obligation cleared after success, got %d", afterOK)
	}
}

func TestPRGateWatcher_TerminalFlushOnlyRepairsSurviveStoreSwap(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	var flushCallsA atomic.Int64
	svcA.flushFn = func() error {
		flushCallsA.Add(1)
		return errors.New("persistent flush failure on A")
	}

	var activeSvc atomic.Pointer[Service]
	activeSvc.Store(svcA)
	w := NewPRGateWatcher(nil, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
		CoordProvider: func() (*Service, error) {
			return activeSvc.Load(), nil
		},
	})

	now := time.Now().UTC()
	const total = 70 // > previous 64-item cap
	w.mu.Lock()
	for i := 0; i < total; i++ {
		pr := 9000 + i
		w.enqueueRetryItemLocked(prGatePendingItem{
			key:              "tree-db/treedb-repo-mcp#" + strconv.Itoa(pr),
			repo:             "tree-db/treedb-repo-mcp",
			pr:               pr,
			msgID:            "msg-term-fo-" + strconv.Itoa(i),
			terminal:         true,
			inserted:         true,
			published:        true,
			markersPersisted: true,
			flushed:          false,
			pendingVerify:    false,
			pendingMarkerRec: nil,
			deliveredSvc:     svcA,
			stateSeq:         uint64(i + 1),
			attempts:         1,
			expiresAt:        now.Unix() + 3600,
			sub:              PRGateSubscriber{AgentID: "agent-tfo-" + strconv.Itoa(i), SessionID: "session-tfo-" + strconv.Itoa(i), ExpiresAt: now.Unix() + 3600},
			reasons:          []string{"state_merged"},
			state: PRGateState{
				Repo:  "tree-db/treedb-repo-mcp",
				PR:    pr,
				State: "MERGED",
			},
		})
	}
	retained := len(w.pendingMarkerRepairs)
	flushSvcs := len(w.pendingFlushServices)
	w.mu.Unlock()

	if retained != total {
		t.Fatalf("expected all %d terminal flush-only repairs retained, got %d", total, retained)
	}
	if flushSvcs != 1 {
		t.Fatalf("expected 1 coalesced flush service entry, got %d", flushSvcs)
	}

	// Same-service retry must still perform exactly 1 coalesced flush attempt.
	w.flushPendingNotifications(context.Background())
	if got := flushCallsA.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced flush attempt on A, got %d", got)
	}

	// Swap to empty replacement service B and verify all 70 terminal notifications recover.
	activeSvc.Store(svcB)
	svcA.Close()
	w.flushPendingNotifications(context.Background())

	w.mu.Lock()
	remaining := len(w.pendingMarkerRepairs)
	w.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected all terminal flush-only repairs recovered on store B, %d remain", remaining)
	}

	ctx := context.Background()
	for i := 0; i < total; i++ {
		inbox, err := svcB.Inbox(ctx, InboxOptions{
			AgentID:   "agent-tfo-" + strconv.Itoa(i),
			SessionID: "session-tfo-" + strconv.Itoa(i),
			Repo:      "tree-db/treedb-repo-mcp",
			Limit:     5,
		})
		if err != nil {
			t.Fatalf("Inbox[%d]: %v", i, err)
		}
		if len(inbox.Messages) != 1 {
			t.Fatalf("recipient %d missing recovered terminal notification on store B: got %d messages", i, len(inbox.Messages))
		}
	}
}

func TestPRGateWatcher_RevalidatesEligibilityAfterWriteFence(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const pr = 9101
	const agentID = "agent-wf-reval"
	const sessID = "session-wf-reval-01"

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
	})
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: pr, AgentID: agentID, SessionID: sessID, TTLSec: 3600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	key := repo + "#" + strconv.Itoa(pr)
	w.mu.Lock()
	entry := w.watches[key]
	sk := prGateSubscriberKey{agentLower: agentID, sessionLower: sessID}
	sub := entry.subscribers[sk]
	subGen := entry.subGens[sk]
	sessEpoch := entry.sessionEpochs[sk.sessionLower]
	item := prGatePendingItem{
		key:          key,
		repo:         repo,
		pr:           pr,
		reasons:      []string{"check_failed"},
		state:        PRGateState{Repo: repo, PR: pr, State: "OPEN"},
		stateSeq:     1,
		subGen:       subGen,
		sessionEpoch: sessEpoch,
		sub:          sub,
		expiresAt:    sub.ExpiresAt,
	}
	w.mu.Unlock()

	// Hold the coordination write lock so sendPRGateMessageIdempotentChecked
	// blocks after the pre-send eligibility check passes.
	unlock := svc.lockWrite()

	errCh := make(chan error, 1)
	go func() {
		_, err := w.deliverNotificationItemEx(ctx, nil, &item, false)
		errCh <- err
	}()

	// Wait until the delivery goroutine passes the pre-send check and blocks
	// on s.lockWrite() inside sendPRGateMessageIdempotentChecked.
	time.Sleep(40 * time.Millisecond)

	// Unwatch and re-watch with a new session epoch while blocked on the write fence.
	if _, err := w.Unwatch(ctx, PRGateUnwatchInput{
		Repo: repo, PR: pr, AgentID: agentID, SessionID: sessID,
	}); err != nil {
		unlock()
		t.Fatalf("Unwatch: %v", err)
	}
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: pr, AgentID: agentID, SessionID: sessID, TTLSec: 3600,
	}); err != nil {
		unlock()
		t.Fatalf("re-Watch: %v", err)
	}

	unlock()

	select {
	case err := <-errCh:
		if !errors.Is(err, errPRGateDroppedStale) {
			t.Fatalf("expected errPRGateDroppedStale after unwatch/rewatch during write-lock wait, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for deliverNotificationItemEx")
	}

	inbox, err := svc.Inbox(ctx, InboxOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, Limit: 5,
	})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(inbox.Messages) != 0 {
		t.Fatalf("expected stale notification dropped without insert/publish, got %d messages", len(inbox.Messages))
	}
}

func TestPRGateWatcher_ConcurrentFlushFailureAndDeliveryNoDeadlock(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const pr = 9102
	const agentID = "agent-no-abba"
	const sessID = "session-no-abba-01"

	svc.flushFn = func() error {
		return errors.New("transient flush failure")
	}

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
	})
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: pr, AgentID: agentID, SessionID: sessID, TTLSec: 3600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	key := repo + "#" + strconv.Itoa(pr)
	w.mu.Lock()
	entry := w.watches[key]
	sk := prGateSubscriberKey{agentLower: agentID, sessionLower: sessID}
	sub := entry.subscribers[sk]
	subGen := entry.subGens[sk]
	sessEpoch := entry.sessionEpochs[sk.sessionLower]
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				w.mu.Lock()
				if w.pendingFlushServices == nil {
					w.pendingFlushServices = make(map[*Service]struct{})
				}
				w.pendingFlushServices[svc] = struct{}{}
				w.mu.Unlock()
				w.flushPendingNotifications(ctx)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				item := prGatePendingItem{
					key:          key,
					repo:         repo,
					pr:           pr,
					reasons:      []string{"check_failed"},
					state:        PRGateState{Repo: repo, PR: pr, State: "OPEN"},
					stateSeq:     uint64(i + 1),
					subGen:       subGen,
					sessionEpoch: sessEpoch,
					sub:          sub,
					expiresAt:    sub.ExpiresAt,
				}
				_, _ = w.deliverNotificationItemEx(ctx, nil, &item, true)
			}
		}()
		wg.Wait()
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock detected between flushPendingNotifications and deliverNotificationItemEx")
	}
}

func TestPRGateWatcher_OlderTransitionDroppedWhileNewerFlushing(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const pr = 9103
	const agentID = "agent-seq-order"
	const sessID = "session-seq-order-01"

	flushEntered := make(chan struct{})
	flushRelease := make(chan struct{})
	var flushOnce sync.Once
	svc.flushFn = func() error {
		flushOnce.Do(func() {
			close(flushEntered)
			<-flushRelease
		})
		return nil
	}

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
	})
	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: pr, AgentID: agentID, SessionID: sessID, TTLSec: 3600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	key := repo + "#" + strconv.Itoa(pr)
	w.mu.Lock()
	entry := w.watches[key]
	sk := prGateSubscriberKey{agentLower: agentID, sessionLower: sessID}
	sub := entry.subscribers[sk]
	subGen := entry.subGens[sk]
	sessEpoch := entry.sessionEpochs[sk.sessionLower]
	w.mu.Unlock()

	itemOld := prGatePendingItem{
		key:          key,
		repo:         repo,
		pr:           pr,
		reasons:      []string{"old_transition"},
		state:        PRGateState{Repo: repo, PR: pr, State: "OPEN", HeadSHA: "oldsha"},
		stateSeq:     1,
		subGen:       subGen,
		sessionEpoch: sessEpoch,
		sub:          sub,
		expiresAt:    sub.ExpiresAt,
	}
	itemNew := prGatePendingItem{
		key:          key,
		repo:         repo,
		pr:           pr,
		reasons:      []string{"new_transition"},
		state:        PRGateState{Repo: repo, PR: pr, State: "OPEN", HeadSHA: "newsha"},
		stateSeq:     2,
		subGen:       subGen,
		sessionEpoch: sessEpoch,
		sub:          sub,
		expiresAt:    sub.ExpiresAt,
	}

	batchDone := make(chan struct{})
	go func() {
		defer close(batchDone)
		w.deliverNotificationBatch(ctx, []prGatePendingItem{itemNew}, nil, time.Now().UTC().Unix(), false, false)
	}()

	select {
	case <-flushEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for newer transition to enter flush")
	}

	// Confirm deliveredSeq has NOT yet advanced while flush is blocked.
	w.mu.Lock()
	dk := w.deliveryKey(itemNew)
	deliveredBefore := w.deliveredSeq[dk]
	w.mu.Unlock()
	if deliveredBefore != 0 {
		close(flushRelease)
		t.Fatalf("expected deliveredSeq=0 while flush blocked, got %d", deliveredBefore)
	}

	// Older transition MUST be dropped as stale even though newer flush hasn't finished.
	_, oldErr := w.deliverNotificationItemEx(ctx, nil, &itemOld, true)
	close(flushRelease)
	<-batchDone

	if !errors.Is(oldErr, errPRGateDroppedStale) {
		t.Fatalf("expected older transition dropped with errPRGateDroppedStale while newer transition flushing, got %v", oldErr)
	}

	inbox, err := svc.Inbox(ctx, InboxOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(inbox.Messages) != 1 || !strings.Contains(inbox.Messages[0].Body, "newsha") {
		t.Fatalf("expected only newer transition (newsha) in inbox, got %d messages: %+v", len(inbox.Messages), inbox.Messages)
	}
}

func TestPRGateWatcher_NonterminalFlushOnlyRepairsSurviveStoreSwap(t *testing.T) {
	svcA, cleanupA := openTestCoord(t)
	defer cleanupA()
	svcB, cleanupB := openTestCoord(t)
	defer cleanupB()

	var flushCallsA atomic.Int64
	svcA.flushFn = func() error {
		flushCallsA.Add(1)
		return errors.New("persistent flush failure on A")
	}

	var activeSvc atomic.Pointer[Service]
	activeSvc.Store(svcA)
	w := NewPRGateWatcher(nil, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
		CoordProvider: func() (*Service, error) {
			return activeSvc.Load(), nil
		},
	})

	ctx := context.Background()
	now := time.Now().UTC()
	const repo = "tree-db/treedb-repo-mcp"
	const total = maxPRGatePendingNotifies + 64 // 576 > maxPRGatePendingNotifies

	w.mu.Lock()
	for i := 0; i < total; i++ {
		pr := 9500 + i
		agentID := "agent-ntfo-" + strconv.Itoa(i)
		sessID := "session-ntfo-" + strconv.Itoa(i)
		key := repo + "#" + strconv.Itoa(pr)
		sub := PRGateSubscriber{AgentID: agentID, SessionID: sessID, ExpiresAt: now.Unix() + 3600}
		sk := prGateSubscriberKey{agentLower: agentID, sessionLower: sessID}
		w.watches[key] = &prGateWatchEntry{
			key:           key,
			repo:          repo,
			pr:            pr,
			subscribers:   map[prGateSubscriberKey]PRGateSubscriber{sk: sub},
			sessionEpochs: map[string]uint64{sessID: 1},
			createdAt:     now.Unix(),
			updatedAt:     now.Unix(),
			expiresAt:     now.Unix() + 3600,
		}
		w.enqueueRetryItemLocked(prGatePendingItem{
			key:              key,
			repo:             repo,
			pr:               pr,
			msgID:            "msg-nt-fo-" + strconv.Itoa(i),
			terminal:         false,
			inserted:         true,
			published:        true,
			markersPersisted: true,
			flushed:          false,
			pendingVerify:    false,
			pendingMarkerRec: nil,
			deliveredSvc:     svcA,
			stateSeq:         uint64(i + 1),
			sessionEpoch:     1,
			attempts:         1,
			expiresAt:        now.Unix() + 3600,
			sub:              sub,
			reasons:          []string{"check_failed"},
			state:            PRGateState{Repo: repo, PR: pr, State: "OPEN"},
		})
	}
	retained := len(w.pendingMarkerRepairs)
	flushSvcs := len(w.pendingFlushServices)
	w.mu.Unlock()

	if retained != total {
		t.Fatalf("expected all %d nonterminal flush-only repairs retained, got %d", total, retained)
	}
	if flushSvcs != 1 {
		t.Fatalf("expected 1 coalesced flush service entry, got %d", flushSvcs)
	}

	// Active-service flush remains coalesced to 1 attempt.
	w.flushPendingNotifications(ctx)
	if got := flushCallsA.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced flush attempt on A, got %d", got)
	}

	// Swap to empty store B and verify all 70 nonterminal notifications recover.
	activeSvc.Store(svcB)
	svcA.Close()
	w.flushPendingNotifications(ctx)

	for i := 0; i < total; i++ {
		inbox, err := svcB.Inbox(ctx, InboxOptions{
			AgentID:   "agent-ntfo-" + strconv.Itoa(i),
			SessionID: "session-ntfo-" + strconv.Itoa(i),
			Repo:      repo,
			Limit:     5,
		})
		if err != nil {
			t.Fatalf("Inbox[%d]: %v", i, err)
		}
		if len(inbox.Messages) != 1 {
			t.Fatalf("recipient %d missing recovered nonterminal notification on store B: got %d messages", i, len(inbox.Messages))
		}
	}
}

func TestPRGateWatcher_NilCoordServiceRetriesInsteadOfDropping(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	var activeSvc atomic.Pointer[Service]
	activeSvc.Store(nil)
	w := NewPRGateWatcher(nil, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
		CoordProvider: func() (*Service, error) {
			return activeSvc.Load(), nil
		},
	})

	ctx := context.Background()
	const repo = "tree-db/treedb-repo-mcp"
	const pr = 9601
	const agentID = "agent-nil-svc"
	const sessID = "session-nil-svc-01"

	if _, err := w.Watch(ctx, PRGateWatchInput{
		Repo: repo, PR: pr, AgentID: agentID, SessionID: sessID, TTLSec: 3600,
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	key := repo + "#" + strconv.Itoa(pr)
	w.mu.Lock()
	entry := w.watches[key]
	sk := prGateSubscriberKey{agentLower: agentID, sessionLower: sessID}
	sub := entry.subscribers[sk]
	item := prGatePendingItem{
		key:          key,
		repo:         repo,
		pr:           pr,
		terminal:     true,
		reasons:      []string{"state_merged"},
		state:        PRGateState{Repo: repo, PR: pr, State: "MERGED"},
		stateSeq:     1,
		subGen:       entry.subGens[sk],
		sessionEpoch: entry.sessionEpochs[sk.sessionLower],
		sub:          sub,
		expiresAt:    sub.ExpiresAt,
	}
	w.mu.Unlock()

	// Provider returns (nil, nil): delivery MUST fail retryably and NOT advance deliveredSeq.
	if hadErr := w.deliverNotificationBatch(ctx, []prGatePendingItem{item}, nil, time.Now().UTC().Unix(), false, false); !hadErr {
		t.Fatal("expected retryable failure when CoordProvider returns (nil, nil)")
	}
	w.mu.Lock()
	dk := w.deliveryKey(item)
	delivered := w.deliveredSeq[dk]
	pending := len(w.pendingByKey)
	w.mu.Unlock()
	if delivered != 0 {
		t.Fatalf("expected deliveredSeq=0 after nil coord service, got %d", delivered)
	}
	if pending != 1 {
		t.Fatalf("expected notification queued for retry after nil coord service, got %d", pending)
	}

	// Supply a writable service and verify retry delivers the notification.
	activeSvc.Store(svc)
	w.flushPendingNotifications(ctx)

	inbox, err := svc.Inbox(ctx, InboxOptions{
		AgentID: agentID, SessionID: sessID, Repo: repo, Limit: 5,
	})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(inbox.Messages) != 1 {
		t.Fatalf("expected notification delivered after coord service became available, got %d messages", len(inbox.Messages))
	}
}

func TestReserveBatchAndClaim_SkipsExpiredMessageBetweenSnapshotAndReserve(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-exp-race"
	const sessID = "session-exp-race-01"
	const repo = "tree-db/treedb-repo-mcp"

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender-exp", ToAgentID: agentID, Repo: repo, Subject: "exp", Body: "expires-before-reserve",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Simulate message expiring on disk right between inbox snapshot and reservation.
	expired := msg
	expired.ExpiresAt = time.Now().UTC().Unix() - 10
	raw, err := json.Marshal(expired)
	if err != nil {
		t.Fatalf("marshal expired: %v", err)
	}
	if _, err := doccodec.UpsertJSON(svc.msgCol, []byte(msg.ID), raw); err != nil {
		t.Fatalf("UpsertJSON expired: %v", err)
	}

	// 1. reserveBatchForWait must skip the expired record.
	reserved, handle, _, _, err := svc.reserveBatchForWait(ctx, agentID, sessID, "", 0, inFlightClaimFilter{}, []MessageRecord{msg}, "mcp-wait")
	if err != nil {
		t.Fatalf("reserveBatchForWait: %v", err)
	}
	if handle != nil {
		handle.Rollback()
	}
	if len(reserved) != 0 {
		t.Fatalf("expected reserveBatchForWait to skip expired message, got %d", len(reserved))
	}

	// 2. ClaimMessageForSession (claimMessageForSessionLocked) must skip the expired record.
	claimed, claimHandle, err := svc.ClaimMessageForSession(ctx, agentID, sessID, msg.ID, "sse")
	if err != nil {
		t.Fatalf("ClaimMessageForSession: %v", err)
	}
	if claimHandle != nil {
		claimHandle.Rollback()
	}
	if claimed {
		t.Fatal("expected ClaimMessageForSession to skip expired message")
	}
}

func TestPRGateWatcher_FlushOnlyRepairByKeyO1Coalescing(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	w := NewPRGateWatcher(svc, PRGateConfig{
		Endpoint: "http://127.0.0.1:0/graphql",
	})
	now := time.Now().UTC()
	const repo = "tree-db/treedb-repo-mcp"
	const total = 1200

	w.mu.Lock()
	for i := 0; i < total; i++ {
		pr := 10000 + i
		agentID := "agent-o1-" + strconv.Itoa(i)
		sessID := "session-o1-" + strconv.Itoa(i)
		key := repo + "#" + strconv.Itoa(pr)
		sub := PRGateSubscriber{AgentID: agentID, SessionID: sessID, ExpiresAt: now.Unix() + 3600}
		// Enqueue an older and newer flush-only repair for the same delivery key.
		for seq := uint64(1); seq <= 2; seq++ {
			w.enqueueRetryItemLocked(prGatePendingItem{
				key:              key,
				repo:             repo,
				pr:               pr,
				msgID:            "msg-o1-" + strconv.Itoa(i) + "-" + strconv.Itoa(int(seq)),
				terminal:         false,
				inserted:         true,
				published:        true,
				markersPersisted: true,
				flushed:          false,
				deliveredSvc:     svc,
				stateSeq:         seq,
				attempts:         1,
				expiresAt:        now.Unix() + 3600,
				sub:              sub,
			})
		}
	}
	repairsLen := len(w.pendingMarkerRepairs)
	indexLen := len(w.pendingFlushRepairByKey)
	// Confirm an older stateSeq does NOT replace the newer entry.
	dupSub := PRGateSubscriber{AgentID: "agent-o1-0", SessionID: "session-o1-0", ExpiresAt: now.Unix() + 3600}
	w.enqueueRetryItemLocked(prGatePendingItem{
		key:              repo + "#10000",
		repo:             repo,
		pr:               10000,
		msgID:            "msg-o1-0-stale",
		terminal:         false,
		inserted:         true,
		published:        true,
		markersPersisted: true,
		flushed:          false,
		deliveredSvc:     svc,
		stateSeq:         1,
		attempts:         1,
		expiresAt:        now.Unix() + 3600,
		sub:              dupSub,
	})
	_, hasNew := w.pendingMarkerRepairs["msg-o1-0-2"]
	_, hasStale := w.pendingMarkerRepairs["msg-o1-0-stale"]
	w.deletePendingMarkerRepairLocked("msg-o1-0-2")
	afterDelIndexLen := len(w.pendingFlushRepairByKey)
	w.mu.Unlock()

	if repairsLen != total || indexLen != total {
		t.Fatalf("expected %d coalesced flush-only repairs and %d index entries, got repairs=%d index=%d", total, total, repairsLen, indexLen)
	}
	if !hasNew || hasStale {
		t.Fatalf("expected newer seq=2 retained and stale seq=1 ignored: hasNew=%v hasStale=%v", hasNew, hasStale)
	}
	if afterDelIndexLen != total-1 {
		t.Fatalf("expected secondary index entry removed on delete, got %d want %d", afterDelIndexLen, total-1)
	}
}

func TestPendingLiveDeliveredCap_BoundsBroadcastRecipientMarkers(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	now := svc.now().Unix()
	const bcastID = "msg-bcast-cap-01"

	svc.mu.Lock()
	for i := 0; i < maxPendingLiveDelivered; i++ {
		if svc.pendingLiveDeliveryCapacityFullLocked(0) {
			break
		}
		sess := "sess-bc-" + strconv.Itoa(i)
		svc.recordPendingLiveDeliveredLocked(MessageRecord{
			ID:                 bcastID,
			ExpiresAt:          now + 3600,
			DeliveredBySession: map[string]int64{sess: now},
		})
	}
	msgCount := len(svc.pendingLiveDelivered)
	recipCount := svc.pendingLiveDeliveredRecipients
	full := svc.pendingLiveDeliveryCapacityFullLocked(0)
	// Clearing one recipient frees capacity immediately.
	svc.clearPendingLiveDeliveredIdentityLocked(bcastID, "sess-bc-0", "")
	recipAfterOne := svc.pendingLiveDeliveredRecipients
	fullAfterOne := svc.pendingLiveDeliveryCapacityFullLocked(0)
	// Clearing the entire message zeroes both counters.
	svc.clearPendingLiveDeliveredLocked(bcastID)
	recipAfterAll := svc.pendingLiveDeliveredRecipients
	svc.mu.Unlock()

	if msgCount != 1 {
		t.Fatalf("expected single broadcast message entry, got %d", msgCount)
	}
	if recipCount != maxPendingLiveDelivered || !full {
		t.Fatalf("expected recipient count %d to saturate cap (full=%v), got recip=%d", maxPendingLiveDelivered, full, recipCount)
	}
	if recipAfterOne != maxPendingLiveDelivered-1 || fullAfterOne {
		t.Fatalf("expected clearing 1 recipient to decrement to %d and free cap, got recip=%d full=%v", maxPendingLiveDelivered-1, recipAfterOne, fullAfterOne)
	}
	if recipAfterAll != 0 {
		t.Fatalf("expected recipient counter zeroed after clear, got %d", recipAfterAll)
	}
}

func TestPendingLiveDeliveredCap_SharedAcrossPRGateAndDeferredClaims(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	ctx := context.Background()
	const agentID = "agent-cap-shared"
	const sessID = "session-cap-shared-01"
	const repo = "tree-db/treedb-repo-mcp"

	msg, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m", Body: "m",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}

	// Fill 4095 pendingLiveDelivered entries + 1 active SSE claim = 4096 cap.
	exp := svc.now().Unix() + 3600
	svc.mu.Lock()
	svc.pendingLiveDelivered = make(map[string]liveDeliveryMarker, maxPendingLiveDelivered-1)
	for i := 0; i < maxPendingLiveDelivered-1; i++ {
		id := "msg-pend-" + strconv.Itoa(i)
		svc.pendingLiveDelivered[id] = liveDeliveryMarker{expiresAt: exp}
	}
	svc.mu.Unlock()

	claimed, handle, cErr := svc.ClaimMessageForSession(ctx, agentID, sessID, msg.ID, "sse")
	if cErr != nil || !claimed || handle == nil {
		t.Fatalf("expected 4096th slot claim to succeed, got claimed=%v err=%v", claimed, cErr)
	}
	defer handle.Rollback()

	// Now 4095 pending + 1 activeSSEClaim == 4096 -> PR-gate publication MUST be deferred.
	var inserted, published, markersPersisted bool
	var pgMsgID string
	var pendingMarkerRec *MessageRecord
	pgErr := svc.sendPRGateMessageIdempotent(
		ctx, agentID, sessID, repo, "task", "pr-gate:cap#1", "high", "s", "b",
		&pgMsgID, time.Time{}, &inserted, &published, &markersPersisted, &pendingMarkerRec, false,
	)
	if pgErr == nil || !strings.Contains(pgErr.Error(), "marker cache full") {
		t.Fatalf("expected PR-gate publication rejected at combined 4096 cap, got %v", pgErr)
	}

	// Releasing the active SSE claim frees the 4096th slot -> PR-gate publication succeeds.
	handle.Rollback()
	if err := svc.sendPRGateMessageIdempotent(
		ctx, agentID, sessID, repo, "task", "pr-gate:cap#1", "high", "s", "b",
		&pgMsgID, time.Time{}, &inserted, &published, &markersPersisted, &pendingMarkerRec, false,
	); err != nil {
		t.Fatalf("expected PR-gate publication to succeed after releasing active claim, got %v", err)
	}
}

func TestRebindSessionPush_CursorlessReplaysOldestFirstBeyond50(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-rb-nocursor"
	const sessID = "session-rb-nocursor-01"
	const mcpSess = "mcp-rebind-nocursor-01"
	ctx := context.Background()

	deliverUnread := true
	sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
		AgentID:       "",
		Transport:     "watch",
		MCPSessionID:  mcpSess,
		Repo:          repo,
		DeliverUnread: &deliverUnread,
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}
	defer unsub()

	var sent []string
	for i := 0; i < 55; i++ {
		m, sErr := svc.SendMessage(ctx, SendMessageInput{
			FromAgentID: "sender-rbn", ToAgentID: agentID, Repo: repo,
			Subject: "msg-" + strconv.Itoa(i), Body: "x",
		})
		if sErr != nil {
			t.Fatalf("SendMessage %d: %v", i, sErr)
		}
		sent = append(sent, m.ID)
	}

	svc.RebindSessionPushVersioned(ctx, mcpSess, agentID, sessID, "host-a", repo, 1)
	got := drainSub(sub.Ch)
	if len(got) != 32 {
		t.Fatalf("expected 32 oldest messages buffered on cursorless rebind, got %d", len(got))
	}
	for i := 0; i < 32; i++ {
		if got[i].ID != sent[i] {
			t.Fatalf("position %d: expected oldest msg %s, got %s", i, sent[i], got[i].ID)
		}
	}
	if !sub.HasBacklogPending() {
		t.Fatal("expected HasBacklogPending=true for cursorless >50 unread rebind")
	}
}

func TestRebindSessionPush_IncompleteInboxKeepsBacklogPending(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-rb-inc"
	const sessID = "session-rb-inc-01"
	const mcpSess = "mcp-rebind-inc-01"
	ctx := context.Background()

	msg1, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "corrupt-me",
	})
	if err != nil {
		t.Fatalf("SendMessage msg1: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m2", Body: "valid-later",
	}); err != nil {
		t.Fatalf("SendMessage msg2: %v", err)
	}
	// Corrupt msg1 while preserving recipient_id_keys so InboxDetailed reports complete=false.
	keysJSON, _ := json.Marshal(messageRecipientIDKeys(msg1))
	svc.mu.Lock()
	pErr := svc.putDoc(svc.msgCol, []byte(msg1.ID), []byte(`{"id":"`+msg1.ID+`","to_agent_id":"`+agentID+`","to_lower":"`+agentID+`","repo":"`+repo+`","repo_lower":"`+repo+`","recipient_id_keys":`+string(keysJSON)+`,"subject":12345}`))
	svc.mu.Unlock()
	if pErr != nil {
		t.Fatalf("corrupt msg1: %v", pErr)
	}

	deliverUnread := true
	sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
		AgentID:       "",
		Transport:     "mcp-sse",
		MCPSessionID:  mcpSess,
		Repo:          repo,
		DeliverUnread: &deliverUnread,
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}
	defer unsub()

	svc.RebindSessionPushVersioned(ctx, mcpSess, agentID, sessID, "host-a", repo, 1)
	if got := drainSub(sub.Ch); len(got) != 0 {
		t.Fatalf("expected 0 messages enqueued on incomplete inbox read during rebind, got %+v", got)
	}
	if !sub.HasBacklogPending() {
		t.Fatal("expected HasBacklogPending=true when RebindSessionPushVersioned encounters incomplete inbox")
	}
}

func TestRebindSessionVersioned_SetsBacklogPendingAtomically(t *testing.T) {
	svc, cleanup := openTestCoord(t)
	defer cleanup()

	const repo = "tree-db/treedb-repo-mcp"
	const agentID = "agent-rb-atomic"
	const sessID = "session-rb-atomic-01"
	const mcpSess = "mcp-rebind-atomic-01"
	ctx := context.Background()

	deliverUnread := true
	sub, unsub, err := svc.SubscribeSessionWithOptions(SubscribeSessionOptions{
		AgentID:       "",
		Transport:     "mcp-sse",
		MCPSessionID:  mcpSess,
		Repo:          repo,
		DeliverUnread: &deliverUnread,
	})
	if err != nil {
		t.Fatalf("SubscribeSessionWithOptions: %v", err)
	}
	defer unsub()

	if _, err := svc.SendMessage(ctx, SendMessageInput{
		FromAgentID: "sender", ToAgentID: agentID, Repo: repo, Subject: "m1", Body: "pre-rebind",
	}); err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}
	// Call RebindSessionVersioned directly (simulating gap before replay loop runs).
	rebound := svc.broker.RebindSessionVersioned(mcpSess, agentID, sessID, "host-a", repo, 1)
	if len(rebound) != 1 {
		t.Fatalf("expected 1 rebound sub, got %d", len(rebound))
	}
	if !sub.HasBacklogPending() {
		t.Fatal("expected backlogPending=true set atomically inside RebindSessionVersioned before any live publish")
	}
}
