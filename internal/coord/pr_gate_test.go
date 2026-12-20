package coord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
	if obsCalls != 1 || obsStatus != http.StatusForbidden || obsRes != "" || obsLim != "" {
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
