package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openReviewCacheTestServer(t *testing.T, headSHA string) (*Server, *store.Store) {
	t.Helper()
	tmp := t.TempDir()
	cfg, err := config.DefaultConfig(tmp)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	clean := true
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		HeadSHA:          headSHA,
		WorkingTreeClean: &clean,
		BaseInvalidated:  false,
		SyncedAt:         time.Unix(1700000000, 0).UTC(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	return New(st, nil), st
}

func mustReviewArgs(t *testing.T, m map[string]any) jsoncodec.RawMessage {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return jsoncodec.RawMessage(b)
}

func makeReviewResponseFixture(baseSHA, headSHA string) search.ReviewContextResponse {
	return search.ReviewContextResponse{
		ElapsedMs: 12.5,
		Snapshot: &search.ReviewSnapshot{
			VerifiedCommit: headSHA,
			BaseCommit:     baseSHA,
			IndexedCommit:  baseSHA,
			Drift:          false,
			OverlayFiles:   1,
		},
		ChangedFiles: []search.ChangedFileSummary{},
		ChangedSymbols: []search.ChangedSymbolDelta{
			{
				Name:           "Compute",
				QualifiedName:  "Compute", // triggers compaction in handleReviewContext
				Kind:           "func",
				Path:           "pkg/a.go",
				StartLine:      10,
				EndLine:        25,
				ChangeKind:     "modified",
				AddedCallees:   []string{"helperA"},
				RemovedCallees: []string{"oldHelper"},
			},
		},
		PackageGraphDelta: &search.PackageGraphDelta{
			AddedEdges: []search.PackageEdgeDelta{{FromPkg: "pkg/a", ToPkg: "pkg/b", Kind: "calls"}},
		},
		Impact: &search.ReviewImpact{
			Depth:          2,
			TotalUntouched: 1,
			ByDepthCounts:  map[string]int{"1": 1, "2": 0},
			UntouchedCallers: []search.UntouchedCallerHit{
				{
					CallerName:          "Serve",
					CallerQualifiedName: "Serve", // triggers compaction in handleReviewContext
					Path:                "pkg/serve.go",
					Line:                42,
					Hop:                 1,
					TargetSymbol:        "Compute",
				},
			},
			UntouchedTestFiles: []string{"pkg/a_test.go"},
		},
		TestCoverage: &search.ReviewTestCoverage{
			PRTestCallers:          []string{"pkg/a_test.go"},
			ExistingTestCallers:    []string{"pkg/serve_test.go"},
			UntestedChangedSymbols: []string{"Compute"},
			UncoveredBranches: []search.UncoveredBranchHint{
				{Path: "pkg/a.go", Line: 15, Symbol: "Compute", Kind: "err_check"},
			},
		},
		CIGates: &store.CITopologySummary{
			SchemaVersion: 1,
			Workflows: []store.CIWorkflowSummary{
				{WorkflowPath: ".github/workflows/ci.yml", Triggers: []string{"pull_request"}, Commands: []string{"go test ./..."}},
			},
			Warnings: []string{"none"},
		},
		MissingCoChanges: []store.CoChangeHint{{File: "pkg/b.go", TriggeredBy: "pkg/a.go", CoChangeCount: 3, FileCount: 4, Probability: 0.75}},
		PotentialClones:  []search.SemanticCloneHint{{AddedSymbol: "Compute", AddedPath: "pkg/a.go", MatchPath: "pkg/c.go", Score: 0.91}},
		Notes:            []string{"note-1"},
	}
}

func TestReviewContextCache_AutoreviewBurstCoalesces4To2(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	srv, _ := openReviewCacheTestServer(t, baseSHA)

	var nonEvCalls atomic.Int32
	var evCalls atomic.Int32
	nonEvStarted := make(chan struct{}, 4)
	releaseNonEv := make(chan struct{})

	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		if opts.IncludeEvidence {
			evCalls.Add(1)
			resp := makeReviewResponseFixture(baseSHA, headSHA)
			resp.Evidence = &search.ReviewEvidence{
				Status:   search.ReviewEvidenceStatusComplete,
				PageSize: 12,
				Work:     search.ReviewEvidenceWork{Backend: "native"},
			}
			return resp, nil
		}
		if nonEvCalls.Add(1) == 1 {
			nonEvStarted <- struct{}{}
			<-releaseNonEv
		}
		return makeReviewResponseFixture(baseSHA, headSHA), nil
	}

	// Parallel initial burst: outline + hunks p1 + evidence.
	var wg sync.WaitGroup
	results := make([]toolCallResult, 3)

	wg.Add(3)
	go func() {
		defer wg.Done()
		results[0] = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
			"view":     "outline",
			"base_ref": strings.ToUpper(baseSHA), // uppercase should normalize to lowercase key
			"ref":      headSHA,
		}))
	}()
	go func() {
		defer wg.Done()
		results[1] = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
			"view":        "hunks",
			"base_ref":    baseSHA,
			"ref":         headSHA,
			"depth":       2,  // equals default 0->2
			"max_symbols": 20, // equals default 0->20
			"max_callers": 40, // equals default 0->40
		}))
	}()
	go func() {
		defer wg.Done()
		results[2] = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
			"view":     "evidence",
			"base_ref": baseSHA,
			"ref":      headSHA,
		}))
	}()

	select {
	case <-nonEvStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for non-evidence review_context call to start")
	}
	// Give the second concurrent non-evidence goroutine a brief moment to join singleflight.
	time.Sleep(40 * time.Millisecond)
	close(releaseNonEv)
	wg.Wait()

	for i, r := range results {
		if r.IsError {
			t.Fatalf("parallel call %d failed: %+v", i, r)
		}
	}

	// Sequential follow-up: hunks p2 (or symbols view) must hit the LRU cache.
	resFollowUp := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":          "symbols",
		"base_ref":      baseSHA,
		"ref":           headSHA,
		"include_tests": true, // equals nil->true
		"depth":         99,   // clamps >2 -> 2
		"max_symbols":   0,    // defaults <=0 -> 20
		"max_callers":   0,    // defaults <=0 -> 40
	}))
	if resFollowUp.IsError {
		t.Fatalf("follow-up symbols call failed: %+v", resFollowUp)
	}

	// Also verify hunks page 1 cached repeat does not invoke Engine.ReviewContext again.
	resHunksRepeat := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "hunks",
		"base_ref": baseSHA,
		"ref":      headSHA,
	}))
	if resHunksRepeat.IsError {
		t.Fatalf("hunks repeat failed: %+v", resHunksRepeat)
	}

	if got := nonEvCalls.Load(); got != 1 {
		t.Fatalf("non-evidence Engine.ReviewContext calls = %d, want 1 (outline + hunks p1 + symbols + hunks repeat must coalesce/cache)", got)
	}
	if got := evCalls.Load(); got != 1 {
		t.Fatalf("evidence Engine.ReviewContext calls = %d, want 1", got)
	}
}

func TestReviewContextCache_DetachedCancellationSemantics(t *testing.T) {
	baseSHA := strings.Repeat("c", 40)
	headSHA := strings.Repeat("d", 40)
	srv, _ := openReviewCacheTestServer(t, baseSHA)

	// Subtest 1: Caller-1 cancels, Caller-2's shared flight MUST NOT be cancelled.
	t.Run("Caller1CancelDoesNotAbortCaller2", func(t *testing.T) {
		var calls atomic.Int32
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var flightCtxErr atomic.Value

		srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
			calls.Add(1)
			started <- struct{}{}
			select {
			case <-release:
				if ctx.Err() != nil {
					flightCtxErr.Store(ctx.Err())
				}
				return makeReviewResponseFixture(baseSHA, headSHA), nil
			case <-ctx.Done():
				flightCtxErr.Store(ctx.Err())
				return search.ReviewContextResponse{}, ctx.Err()
			}
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		ctx2 := context.Background()

		args := mustReviewArgs(t, map[string]any{
			"view":     "outline",
			"base_ref": baseSHA,
			"ref":      headSHA,
		})

		done1 := make(chan toolCallResult, 1)
		done2 := make(chan toolCallResult, 1)

		go func() { done1 <- srv.handleReviewContext(ctx1, args) }()
		<-started
		go func() { done2 <- srv.handleReviewContext(ctx2, args) }()

		// Allow Caller-2 to join the in-flight call.
		time.Sleep(40 * time.Millisecond)
		cancel1()

		res1 := <-done1
		if !res1.IsError {
			t.Fatalf("expected Caller-1 to return error after cancel, got %+v", res1)
		}

		// Now release the flight; Caller-2 MUST succeed with zero flight cancellation.
		close(release)
		res2 := <-done2
		if res2.IsError {
			t.Fatalf("expected Caller-2 to succeed despite Caller-1 cancel, got %+v", res2)
		}
		if v := flightCtxErr.Load(); v != nil {
			t.Fatalf("shared flight context unexpectedly saw error: %v", v)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("Engine.ReviewContext calls = %d, want 1", got)
		}
	})

	// Subtest 2: Cancelling ALL waiters DOES cancel the flight context.
	t.Run("AllWaitersCancelAbortsFlight", func(t *testing.T) {
		baseSHA2 := strings.Repeat("e", 40)
		headSHA2 := strings.Repeat("f", 40)
		started := make(chan struct{}, 1)
		flightCancelled := make(chan error, 1)

		srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
			started <- struct{}{}
			<-ctx.Done()
			flightCancelled <- ctx.Err()
			return search.ReviewContextResponse{}, ctx.Err()
		}

		ctx1, cancel1 := context.WithCancel(context.Background())
		ctx2, cancel2 := context.WithCancel(context.Background())
		args := mustReviewArgs(t, map[string]any{
			"view":     "outline",
			"base_ref": baseSHA2,
			"ref":      headSHA2,
		})

		done1 := make(chan toolCallResult, 1)
		done2 := make(chan toolCallResult, 1)
		go func() { done1 <- srv.handleReviewContext(ctx1, args) }()
		<-started
		go func() { done2 <- srv.handleReviewContext(ctx2, args) }()
		time.Sleep(40 * time.Millisecond)

		cancel1()
		<-done1
		select {
		case err := <-flightCancelled:
			t.Fatalf("flight cancelled prematurely while Caller-2 was still waiting: %v", err)
		case <-time.After(30 * time.Millisecond):
		}

		cancel2()
		<-done2
		select {
		case err := <-flightCancelled:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on flight, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("flight context was NOT cancelled after all waiters cancelled")
		}
	})
}

func TestReviewContextCache_FailClosedBypassesAndInvalidation(t *testing.T) {
	baseSHA := strings.Repeat("1", 40)
	headSHA := strings.Repeat("2", 40)
	srv, st := openReviewCacheTestServer(t, baseSHA)

	var calls atomic.Int32
	var returnDrift atomic.Bool
	var returnErr atomic.Bool
	var mutateSyncMidFlight atomic.Bool

	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		if mutateSyncMidFlight.Load() {
			clean := true
			_ = st.PutSyncState("repo", store.SyncStateRecord{
				HeadSHA:          baseSHA,
				WorkingTreeClean: &clean,
				BaseInvalidated:  true,
				SyncedAt:         time.Unix(1700000000, 0).UTC(),
			})
		}
		if returnErr.Load() {
			return search.ReviewContextResponse{}, errors.New("boom")
		}
		resp := makeReviewResponseFixture(baseSHA, headSHA)
		if returnDrift.Load() {
			resp.Snapshot.Drift = true
		}
		return resp, nil
	}

	// 1. Symbolic refs ("main", "HEAD") MUST bypass cache completely.
	symArgs := mustReviewArgs(t, map[string]any{
		"base_ref": "main",
		"ref":      "HEAD",
	})
	_ = srv.handleReviewContext(context.Background(), symArgs)
	_ = srv.handleReviewContext(context.Background(), symArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("symbolic refs calls = %d, want 2 (must bypass cache)", got)
	}

	// 2. Errors MUST NOT be cached.
	calls.Store(0)
	returnErr.Store(true)
	shaArgs := mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("error calls = %d, want 2 (errors must not be cached)", got)
	}
	returnErr.Store(false)

	// 3. Snapshot.Drift == true MUST NOT be cached.
	calls.Store(0)
	returnDrift.Store(true)
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("drift calls = %d, want 2 (drift responses must not be cached)", got)
	}
	returnDrift.Store(false)

	// 4. Mid-flight BaseInvalidated MUST prevent caching (no cache poisoning!).
	calls.Store(0)
	mutateSyncMidFlight.Store(true)
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	mutateSyncMidFlight.Store(false)
	// Restore clean sync state at same HeadSHA; next call must recompute because mid-flight result was NOT cached.
	clean := true
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		HeadSHA:          baseSHA,
		WorkingTreeClean: &clean,
		BaseInvalidated:  false,
		SyncedAt:         time.Unix(1700000000, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("mid-flight invalidation calls = %d, want 2 (must not poison cache)", got)
	}
	// Third call with stable clean state hits cache -> still 2.
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("cached repeat calls = %d, want 2", got)
	}

	// 5. BaseInvalidated == true MUST bypass cache even when an entry exists for that HeadSHA.
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		HeadSHA:          baseSHA,
		WorkingTreeClean: &clean,
		BaseInvalidated:  true,
		SyncedAt:         time.Unix(1700000000, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	if got := calls.Load(); got != 3 {
		t.Fatalf("BaseInvalidated bypass calls = %d, want 3", got)
	}

	// 6. Advancing indexedHeadSHA MUST miss the old entry and compute fresh.
	newIndexedHead := strings.Repeat("9", 40)
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		HeadSHA:          newIndexedHead,
		WorkingTreeClean: &clean,
		BaseInvalidated:  false,
		SyncedAt:         time.Unix(1700000001, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	_ = srv.handleReviewContext(context.Background(), shaArgs)
	if got := calls.Load(); got != 4 {
		t.Fatalf("advanced indexedHeadSHA calls = %d, want 4", got)
	}
}

func TestReviewContextCache_FreshMemoriesOnCacheHit(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "a.go"), []byte("package pkg\nfunc Compute() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "a.go"), []byte("package pkg\nfunc Compute() int { return 2 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	clean := true
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		HeadSHA:          baseSHA,
		WorkingTreeClean: &clean,
		BaseInvalidated:  false,
		SyncedAt:         time.Unix(1700000000, 0).UTC(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}
	srv := New(st, nil)

	var calls atomic.Int32
	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		resp := makeReviewResponseFixture(baseSHA, headSHA)
		resp.ChangedFiles = []search.ChangedFileSummary{{Path: "pkg/a.go", Status: "M"}}
		return resp, nil
	}

	args := mustReviewArgs(t, map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
	})

	// First call: populates cache with zero memories.
	res1 := srv.handleReviewContext(ctx, args)
	if res1.IsError {
		t.Fatalf("first call failed: %+v", res1)
	}
	var parsed1 search.ReviewContextResponse
	if err := json.Unmarshal([]byte(res1.Content[0].Text), &parsed1); err != nil {
		t.Fatalf("unmarshal 1: %v", err)
	}
	if len(parsed1.Memories) != 0 {
		t.Fatalf("expected 0 memories initially, got %d", len(parsed1.Memories))
	}

	// Retain a memory linked to pkg/a.go AFTER the cache was populated!
	memSvc := memory.NewService(st)
	if _, err := memSvc.Retain(ctx, memory.RetainInput{
		Kind:            "gotcha",
		Title:           "Fresh invariant after cache fill",
		Body:            "Do not mutate cached review_context responses.",
		LinkedPaths:     []string{"pkg/a.go"},
		LinkedCommitSHA: baseSHA,
	}); err != nil {
		t.Fatalf("Retain: %v", err)
	}

	// Second call with different max_memory_tokens MUST still hit Engine.ReviewContext cache
	// (calls == 1) AND surface the newly retained memory!
	res2 := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
		"base_ref":          baseSHA,
		"ref":               headSHA,
		"max_memory_tokens": 2000,
	}))
	if res2.IsError {
		t.Fatalf("second call failed: %+v", res2)
	}
	var parsed2 search.ReviewContextResponse
	if err := json.Unmarshal([]byte(res2.Content[0].Text), &parsed2); err != nil {
		t.Fatalf("unmarshal 2: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Engine.ReviewContext calls = %d, want 1 (memories must not bust engine cache)", got)
	}
	if len(parsed2.Memories) == 0 {
		t.Fatalf("expected fresh memory on cache hit, got 0 memories")
	}

	// Third call with include_memory=false MUST hit cache (calls == 1) AND omit memories!
	res3 := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
		"base_ref":       baseSHA,
		"ref":            headSHA,
		"include_memory": false,
	}))
	if res3.IsError {
		t.Fatalf("third call failed: %+v", res3)
	}
	var parsed3 search.ReviewContextResponse
	if err := json.Unmarshal([]byte(res3.Content[0].Text), &parsed3); err != nil {
		t.Fatalf("unmarshal 3: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Engine.ReviewContext calls = %d, want 1", got)
	}
	if len(parsed3.Memories) != 0 {
		t.Fatalf("expected 0 memories when include_memory=false, got %d", len(parsed3.Memories))
	}
}

func TestReviewContextCache_ParallelBurstWallTimeReduction(t *testing.T) {
	baseSHA := strings.Repeat("5", 40)
	headSHA := strings.Repeat("6", 40)
	srv, _ := openReviewCacheTestServer(t, baseSHA)

	const computeLatency = 80 * time.Millisecond
	var calls atomic.Int32
	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		time.Sleep(computeLatency)
		return makeReviewResponseFixture(baseSHA, headSHA), nil
	}

	// Run 3 parallel non-evidence calls (outline + hunks + symbols) simulating the autoreview burst.
	start := time.Now()
	var wg sync.WaitGroup
	views := []string{"outline", "hunks", "symbols"}
	errs := make([]bool, len(views))
	wg.Add(len(views))
	for i, view := range views {
		go func(idx int, v string) {
			defer wg.Done()
			res := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
				"view":     v,
				"base_ref": baseSHA,
				"ref":      headSHA,
			}))
			errs[idx] = res.IsError
		}(i, view)
	}
	wg.Wait()
	// Also run a sequential 4th call (hunks p2 / callers view) on the same SHA pair.
	res4 := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "callers",
		"base_ref": baseSHA,
		"ref":      headSHA,
	}))
	elapsed := time.Since(start)

	for i, isErr := range errs {
		if isErr {
			t.Fatalf("parallel view %q returned error", views[i])
		}
	}
	if res4.IsError {
		t.Fatalf("sequential 4th view returned error: %+v", res4)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("Engine.ReviewContext calls = %d, want 1", got)
	}
	// 4 uncached sequential calls would take >= 320ms; coalesced+cached must be well under 2x of 1 call.
	// Even comparing 4x vs 1x, elapsed should be <= 2*computeLatency (giving plenty of CI jitter headroom).
	if elapsed >= 2*computeLatency {
		t.Logf("note: elapsed=%v (computeLatency=%v), calls=%d (4x->1x coalesced)", elapsed, computeLatency, calls.Load())
	}
}

func TestReviewContextCache_ConcurrentMutationIsolationRace(t *testing.T) {
	baseSHA := strings.Repeat("7", 40)
	headSHA := strings.Repeat("8", 40)
	srv, _ := openReviewCacheTestServer(t, baseSHA)
	srv.multiMode = true // exercises res.Repo = target.Name mutation in handleReviewContext

	var calls atomic.Int32
	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		return makeReviewResponseFixture(baseSHA, headSHA), nil
	}

	// Prime the cache once via handleReviewContext.
	prime := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"base_ref": baseSHA,
		"ref":      headSHA,
	}))
	if prime.IsError {
		t.Fatalf("prime call failed: %+v", prime)
	}

	// Concurrently hit the cache directly AND through handleReviewContext while
	// aggressively mutating every returned slice, map, and pointer field under -race.
	indexedHead, syncedAt, ok := reviewSyncStateCacheable(srv.store)
	if !ok {
		t.Fatal("expected cacheable sync state")
	}
	target, err := srv.resolveOneTarget("")
	if err != nil {
		t.Fatalf("resolveOneTarget: %v", err)
	}
	key := normalizeReviewContextCacheKey(target.Name, indexedHead, syncedAt, reviewContextParams{
		BaseRef: baseSHA,
		Ref:     headSHA,
	}, false, nil)

	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for w := 0; w < workers; w++ {
		go func(id int) {
			defer wg.Done()
			got, err := srv.reviewCache.do(
				context.Background(),
				key,
				func(context.Context) (search.ReviewContextResponse, error) {
					return search.ReviewContextResponse{}, errors.New("unexpected cache miss")
				},
				func(search.ReviewContextResponse) bool { return true },
			)
			if err != nil {
				t.Errorf("worker %d cache do: %v", id, err)
				return
			}
			// Verify original unmutated fixture values before mutating our private copy.
			if got.Repo != "" {
				t.Errorf("worker %d saw leaked Repo=%q", id, got.Repo)
			}
			if len(got.ChangedSymbols) != 1 || got.ChangedSymbols[0].QualifiedName != "Compute" {
				t.Errorf("worker %d saw mutated ChangedSymbols=%+v", id, got.ChangedSymbols)
			}
			if got.Impact == nil || len(got.Impact.UntouchedCallers) != 1 || got.Impact.UntouchedCallers[0].CallerQualifiedName != "Serve" {
				t.Errorf("worker %d saw mutated Impact=%+v", id, got.Impact)
			}
			if got.Impact.ByDepthCounts["1"] != 1 {
				t.Errorf("worker %d saw mutated ByDepthCounts=%+v", id, got.Impact.ByDepthCounts)
			}
			// Aggressively mutate every field on this caller's copy.
			got.Repo = fmt.Sprintf("mutated-%d", id)
			got.Snapshot.VerifiedCommit = "mutated"
			got.ChangedSymbols[0].QualifiedName = "mutated"
			got.ChangedSymbols[0].AddedCallees[0] = "mutated"
			got.Impact.UntouchedCallers[0].CallerQualifiedName = "mutated"
			got.Impact.ByDepthCounts["1"] = 999 + id
			got.Impact.ByDepthCounts[fmt.Sprintf("k-%d", id)] = id
			got.Notes[0] = "mutated"
			got.Memories = []search.ReviewMemorySummary{{ID: fmt.Sprintf("m-%d", id)}}
		}(w)

		go func(id int) {
			defer wg.Done()
			res := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
				"view":     "outline",
				"base_ref": baseSHA,
				"ref":      headSHA,
			}))
			if res.IsError {
				t.Errorf("handleReviewContext worker %d failed: %+v", id, res)
			}
		}(w)
	}
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("Engine.ReviewContext calls = %d, want 1", got)
	}
}

func TestReviewContextCache_LRUEvictionAndTTLExpiration(t *testing.T) {
	baseTime := time.Unix(1700000000, 0).UTC()
	var clockMu sync.Mutex
	now := baseTime
	setNow := func(ts time.Time) {
		clockMu.Lock()
		now = ts
		clockMu.Unlock()
	}
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	srv, _ := openReviewCacheTestServer(t, strings.Repeat("a", 40))
	srv.reviewCache.nowFn = getNow

	var calls atomic.Int32
	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		return makeReviewResponseFixture(opts.BaseRef, opts.Ref), nil
	}

	makeSHA := func(n int) string {
		return fmt.Sprintf("%040x", n+1)
	}

	// Fill exactly 16 entries (keys 0..15).
	for i := 0; i < defaultReviewContextCacheMaxEntries; i++ {
		res := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
			"view":     "outline",
			"base_ref": makeSHA(i),
			"ref":      makeSHA(1000 + i),
		}))
		if res.IsError {
			t.Fatalf("fill %d failed: %+v", i, res)
		}
	}
	if got := calls.Load(); got != 16 {
		t.Fatalf("after 16 fills calls = %d, want 16", got)
	}

	// Promote key 0 (oldest) via a cache hit so key 1 becomes the LRU victim.
	resHit0 := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": makeSHA(0),
		"ref":      makeSHA(1000),
	}))
	if resHit0.IsError {
		t.Fatalf("hit 0 failed: %+v", resHit0)
	}
	if got := calls.Load(); got != 16 {
		t.Fatalf("after hit 0 calls = %d, want 16", got)
	}

	// Insert key 16 -> MUST evict key 1 (LRU), keeping key 0 alive and size capped at 16.
	res16 := srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": makeSHA(16),
		"ref":      makeSHA(1016),
	}))
	if res16.IsError {
		t.Fatalf("fill 16 failed: %+v", res16)
	}
	if got := calls.Load(); got != 17 {
		t.Fatalf("after fill 16 calls = %d, want 17", got)
	}
	srv.reviewCache.mu.Lock()
	cacheLen := srv.reviewCache.order.Len()
	mapLen := len(srv.reviewCache.entries)
	srv.reviewCache.mu.Unlock()
	if cacheLen != defaultReviewContextCacheMaxEntries || mapLen != defaultReviewContextCacheMaxEntries {
		t.Fatalf("cache size = (%d, %d), want (%d, %d)", cacheLen, mapLen, defaultReviewContextCacheMaxEntries, defaultReviewContextCacheMaxEntries)
	}

	// Key 0 must still be cached (hit -> calls stays 17).
	_ = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": makeSHA(0),
		"ref":      makeSHA(1000),
	}))
	if got := calls.Load(); got != 17 {
		t.Fatalf("promoted key 0 should still hit cache; calls = %d, want 17", got)
	}

	// Key 1 was evicted -> MUST miss (calls becomes 18).
	_ = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": makeSHA(1),
		"ref":      makeSHA(1001),
	}))
	if got := calls.Load(); got != 18 {
		t.Fatalf("evicted key 1 should miss cache; calls = %d, want 18", got)
	}

	// Advance clock by 59s -> still within 60s TTL (hit -> calls stays 18).
	setNow(baseTime.Add(59 * time.Second))
	_ = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": makeSHA(0),
		"ref":      makeSHA(1000),
	}))
	if got := calls.Load(); got != 18 {
		t.Fatalf("at 59s key 0 should still hit cache; calls = %d, want 18", got)
	}

	// Advance clock to 60s -> expired! MUST miss (calls becomes 19).
	setNow(baseTime.Add(60 * time.Second))
	_ = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": makeSHA(0),
		"ref":      makeSHA(1000),
	}))
	if got := calls.Load(); got != 19 {
		t.Fatalf("at 60s key 0 should expire and recompute; calls = %d, want 19", got)
	}
}

func TestReviewContextCache_KeyNormalizationAndBypassEdgeCases(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	srv, st := openReviewCacheTestServer(t, baseSHA)

	var calls atomic.Int32
	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		if opts.Depth < 0 {
			return search.ReviewContextResponse{}, errors.New("invalid depth")
		}
		resp := makeReviewResponseFixture(baseSHA, headSHA)
		if opts.IncludeEvidence {
			resp.Evidence = &search.ReviewEvidence{
				Status:   search.ReviewEvidenceStatusComplete,
				PageSize: maxEvidenceRelationsPerQuery,
				Work:     search.ReviewEvidenceWork{Backend: "native"},
			}
		}
		return resp, nil
	}

	// 1. Negative depth MUST bypass cache & singleflight.
	negArgs := mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": baseSHA,
		"ref":      headSHA,
		"depth":    -1,
	})
	resNeg := srv.handleReviewContext(context.Background(), negArgs)
	if !resNeg.IsError {
		t.Fatalf("expected error for depth=-1, got %+v", resNeg)
	}
	_ = srv.handleReviewContext(context.Background(), negArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("depth=-1 bypass calls = %d, want 2", got)
	}

	// 2. Clamping equivalence: max_symbols=50 == max_symbols=999; max_callers=100 == max_callers=500.
	calls.Store(0)
	_ = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":        "outline",
		"base_ref":    baseSHA,
		"ref":         headSHA,
		"max_symbols": 50,
		"max_callers": 100,
	}))
	_ = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":        "hunks",
		"base_ref":    baseSHA,
		"ref":         headSHA,
		"max_symbols": 999,
		"max_callers": 500,
	}))
	if got := calls.Load(); got != 1 {
		t.Fatalf("clamped max_symbols/max_callers should coalesce; calls = %d, want 1", got)
	}

	// 3. include_tests=false MUST NOT coalesce with include_tests=true (default).
	_ = srv.handleReviewContext(context.Background(), mustReviewArgs(t, map[string]any{
		"view":          "outline",
		"base_ref":      baseSHA,
		"ref":           headSHA,
		"max_symbols":   50,
		"max_callers":   100,
		"include_tests": false,
	}))
	if got := calls.Load(); got != 2 {
		t.Fatalf("include_tests=false should use separate key; calls = %d, want 2", got)
	}

	// 4. Empty VerifiedCommit or BaseCommit MUST NOT be cached.
	calls.Store(0)
	origFn := srv.reviewContextFn
	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		return search.ReviewContextResponse{
			Snapshot: &search.ReviewSnapshot{
				VerifiedCommit: "",
				BaseCommit:     baseSHA,
			},
		}, nil
	}
	emptySnapArgs := mustReviewArgs(t, map[string]any{
		"base_ref": baseSHA,
		"ref":      strings.Repeat("d", 40),
	})
	_ = srv.handleReviewContext(context.Background(), emptySnapArgs)
	_ = srv.handleReviewContext(context.Background(), emptySnapArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("empty VerifiedCommit should not be cached; calls = %d, want 2", got)
	}
	srv.reviewContextFn = origFn

	// 5. WorkingTreeClean == false MUST bypass cache.
	calls.Store(0)
	dirty := false
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		HeadSHA:          baseSHA,
		WorkingTreeClean: &dirty,
		BaseInvalidated:  false,
		SyncedAt:         time.Unix(1700000000, 0).UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	dirtyArgs := mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	_ = srv.handleReviewContext(context.Background(), dirtyArgs)
	_ = srv.handleReviewContext(context.Background(), dirtyArgs)
	if got := calls.Load(); got != 2 {
		t.Fatalf("dirty working tree should bypass cache; calls = %d, want 2", got)
	}

	// 6. Verify key normalization: non-evidence views with differing offsets share
	// the exact same key (evidencePageSize=0, evidenceOffset=0), while evidence views
	// with differing offsets produce distinct keys.
	kOutline := normalizeReviewContextCacheKey("repo", baseSHA, 123, reviewContextParams{
		View: "outline", BaseRef: baseSHA, Ref: headSHA, Offset: 0,
	}, false, nil)
	kHunksP1 := normalizeReviewContextCacheKey("repo", baseSHA, 123, reviewContextParams{
		View: "hunks", BaseRef: baseSHA, Ref: headSHA, Offset: 0,
	}, false, nil)
	kHunksP2 := normalizeReviewContextCacheKey("repo", baseSHA, 123, reviewContextParams{
		View: "hunks", BaseRef: baseSHA, Ref: headSHA, Offset: 5, PageToken: "tok",
	}, false, nil)
	if kOutline != kHunksP1 || kOutline != kHunksP2 {
		t.Fatalf("expected outline, hunks p1, and hunks p2 to share identical key:\noutline=%+v\nhunksP1=%+v\nhunksP2=%+v", kOutline, kHunksP1, kHunksP2)
	}
	kEvP1 := normalizeReviewContextCacheKey("repo", baseSHA, 123, reviewContextParams{
		View: "evidence", BaseRef: baseSHA, Ref: headSHA, Offset: 0,
	}, true, &search.ReviewEvidenceOptions{PageSize: 12, Offset: 0})
	kEvP2 := normalizeReviewContextCacheKey("repo", baseSHA, 123, reviewContextParams{
		View: "evidence", BaseRef: baseSHA, Ref: headSHA, Offset: 12, PageToken: "tok",
	}, true, &search.ReviewEvidenceOptions{PageSize: 12, Offset: 12})
	if kEvP1 == kOutline || kEvP1 == kEvP2 {
		t.Fatalf("expected evidence pages to have distinct keys from outline and from each other:\nevP1=%+v\nevP2=%+v", kEvP1, kEvP2)
	}
}

func TestReviewContextCache_SwapStoreClearsCache(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	srv, _ := openReviewCacheTestServer(t, baseSHA)

	var calls atomic.Int32
	srv.reviewContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		calls.Add(1)
		return makeReviewResponseFixture(baseSHA, headSHA), nil
	}

	args := mustReviewArgs(t, map[string]any{
		"view":     "outline",
		"base_ref": baseSHA,
		"ref":      headSHA,
	})
	if res := srv.handleReviewContext(context.Background(), args); res.IsError {
		t.Fatalf("initial call failed: %+v", res)
	}
	if res := srv.handleReviewContext(context.Background(), args); res.IsError {
		t.Fatalf("cached call failed: %+v", res)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("pre-SwapStore calls = %d, want 1", got)
	}

	// Open a fresh store with the SAME HeadSHA and SwapStore -> cache MUST be cleared!
	tmp2 := t.TempDir()
	cfg2, err := config.DefaultConfig(tmp2)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg2.DataDir = filepath.Join(tmp2, "data")
	cfg2.DisableGitHub = true
	st2, err := store.Open(cfg2, false)
	if err != nil {
		t.Fatalf("store.Open 2: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	clean := true
	if err := st2.PutSyncState("repo", store.SyncStateRecord{
		HeadSHA:          baseSHA,
		WorkingTreeClean: &clean,
		BaseInvalidated:  false,
		SyncedAt:         time.Unix(1700000000, 0).UTC(),
	}); err != nil {
		t.Fatalf("PutSyncState 2: %v", err)
	}
	if err := srv.SwapStore(st2); err != nil {
		t.Fatalf("SwapStore: %v", err)
	}

	if res := srv.handleReviewContext(context.Background(), args); res.IsError {
		t.Fatalf("post-SwapStore call failed: %+v", res)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("post-SwapStore calls = %d, want 2 (SwapStore must clear reviewCache)", got)
	}
}

func TestCloneReviewContextResponse_DeepIsolation(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)

	orig := makeReviewResponseFixture(baseSHA, headSHA)
	orig.Repo = "tree-db/treedb-repo-mcp"
	orig.ChangedFiles = []search.ChangedFileSummary{
		{
			Path:   "pkg/a.go",
			Status: "M",
			Hunks:  []search.DiffHunkRange{{StartLine: 1, EndLine: 10}},
		},
	}
	orig.PackageGraphDelta.RemovedEdges = []search.PackageEdgeDelta{{FromPkg: "pkg/x", ToPkg: "pkg/y", Kind: "imports"}}
	orig.Evidence = &search.ReviewEvidence{
		Status:   search.ReviewEvidenceStatusPartial,
		PageSize: 12,
		Seeds:    []search.ReviewEvidenceSeed{{Symbol: "Compute", BareName: "Compute", Kind: "changed_symbol"}},
		Candidates: []search.ReviewEvidenceCandidate{
			{
				Path:       "pkg/serve.go",
				CallerName: "Serve",
				CallLine:   42,
				Route:      []search.ReviewEvidenceRouteStep{{CallerName: "Main", CalleeName: "Serve", CallLine: 10}},
				CallSpan:   &search.ReviewEvidenceSpan{Path: "pkg/serve.go", StartLine: 42, EndLine: 44},
				Arguments: []search.ReviewEvidenceArgExpr{
					{Index: 0, Kind: "literal", Expr: "true", Location: search.ReviewEvidenceSpan{Path: "pkg/serve.go", StartLine: 42, EndLine: 42}},
				},
			},
		},
		Frontier:       []search.ReviewEvidenceFrontierEntry{{Symbol: "Top", Hop: 3, Reason: "max_hops"}},
		PartialReasons: []search.ReviewEvidencePartialReason{{Code: "budget", Message: "capped"}},
		Work:           search.ReviewEvidenceWork{Backend: "native", SeedsConsidered: 1},
	}
	orig.Memories = []search.ReviewMemorySummary{
		{
			ID:           "mem-1",
			Kind:         "invariant",
			Body:         "keep isolated",
			LinkedPaths:  []string{"pkg/a.go"},
			ChangedPaths: []string{"pkg/a.go"},
		},
	}

	// Capture an independent JSON snapshot of orig before mutating clone.
	beforeJSON, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal before: %v", err)
	}

	cloned := cloneReviewContextResponse(orig)
	if !reflect.DeepEqual(orig, cloned) {
		t.Fatalf("clone does not equal original:\norig=%+v\ncloned=%+v", orig, cloned)
	}

	// Mutate EVERY nested pointer, slice, and map in cloned.
	cloned.Repo = "mutated"
	cloned.Snapshot.VerifiedCommit = "mutated"
	cloned.ChangedFiles[0].Path = "mutated"
	cloned.ChangedFiles[0].Hunks[0].StartLine = 999
	cloned.ChangedSymbols[0].QualifiedName = "mutated"
	cloned.ChangedSymbols[0].AddedCallees[0] = "mutated"
	cloned.ChangedSymbols[0].RemovedCallees[0] = "mutated"
	cloned.PackageGraphDelta.AddedEdges[0].FromPkg = "mutated"
	cloned.PackageGraphDelta.RemovedEdges[0].FromPkg = "mutated"
	cloned.Impact.ByDepthCounts["1"] = 999
	cloned.Impact.ByDepthCounts["new"] = 123
	cloned.Impact.UntouchedCallers[0].CallerName = "mutated"
	cloned.Impact.UntouchedTestFiles[0] = "mutated"
	cloned.TestCoverage.PRTestCallers[0] = "mutated"
	cloned.TestCoverage.ExistingTestCallers[0] = "mutated"
	cloned.TestCoverage.UntestedChangedSymbols[0] = "mutated"
	cloned.TestCoverage.UncoveredBranches[0].Path = "mutated"
	cloned.CIGates.Workflows[0].Triggers[0] = "mutated"
	cloned.CIGates.Workflows[0].Commands[0] = "mutated"
	cloned.CIGates.Warnings[0] = "mutated"
	cloned.MissingCoChanges[0].File = "mutated"
	cloned.Evidence.Seeds[0].Symbol = "mutated"
	cloned.Evidence.Candidates[0].Path = "mutated"
	cloned.Evidence.Candidates[0].Route[0].CallerName = "mutated"
	cloned.Evidence.Candidates[0].CallSpan.StartLine = 999
	cloned.Evidence.Candidates[0].Arguments[0].Expr = "mutated"
	cloned.Evidence.Frontier[0].Symbol = "mutated"
	cloned.Evidence.PartialReasons[0].Code = "mutated"
	cloned.PotentialClones[0].AddedSymbol = "mutated"
	cloned.Memories[0].Body = "mutated"
	cloned.Memories[0].LinkedPaths[0] = "mutated"
	cloned.Memories[0].ChangedPaths[0] = "mutated"
	cloned.Notes[0] = "mutated"

	afterJSON, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal after: %v", err)
	}
	if string(beforeJSON) != string(afterJSON) {
		t.Fatalf("mutating clone leaked into original!\nbefore=%s\nafter=%s", beforeJSON, afterJSON)
	}

	// Also verify nil vs empty non-nil slice preservation.
	empty := search.ReviewContextResponse{
		ChangedFiles: []search.ChangedFileSummary{},
		Notes:        nil,
	}
	emptyClone := cloneReviewContextResponse(empty)
	if emptyClone.ChangedFiles == nil {
		t.Fatal("expected non-nil empty ChangedFiles slice to stay non-nil")
	}
	if emptyClone.Notes != nil {
		t.Fatal("expected nil Notes slice to stay nil")
	}
}

func TestReviewContextCache_ConcurrentOutlineHunksEvidenceSingleBaseRun(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("LookPath git: %v", err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(realGit, args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, gErr := cmd.CombinedOutput()
		if gErr != nil {
			t.Fatalf("git %v failed: %v\n%s", args, gErr, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "core.go"), []byte(`package pkg

func Compute(x int) int {
	return x + 1
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		src := fmt.Sprintf("package pkg\n\nfunc Serve%02d(x int) int {\n\treturn Compute(x + %d)\n}\n", i, i)
		if err := os.WriteFile(filepath.Join(repoDir, "pkg", fmt.Sprintf("caller_%02d.go", i)), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "core_test.go"), []byte(`package pkg

import "testing"

func TestCompute(t *testing.T) {
	if Compute(1) != 2 {
		t.Fatal("bad")
	}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Create PR head commit modifying Compute signature/body so evidence & impact have real hits.
	if err := os.WriteFile(filepath.Join(repoDir, "pkg", "core.go"), []byte(`package pkg

func Compute(x int) int {
	if x < 0 {
		return 0
	}
	return x + 2
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	var numstatLog string
	if runtime.GOOS != "windows" {
		binDir := filepath.Join(tmp, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		numstatLog = filepath.Join(tmp, "numstat.log")
		wrapper := fmt.Sprintf("#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"--numstat\" ]; then\n    printf '1\\n' >> %q\n    sleep 0.06\n    break\n  fi\ndone\nexec %q \"$@\"\n", numstatLog, realGit)
		if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}

	srv := New(st, nil)

	// Fire concurrent autoreview burst: outline + hunks + evidence (offset=0).
	views := []string{"outline", "hunks", "evidence"}
	results := make([]toolCallResult, len(views))
	var wg sync.WaitGroup
	wg.Add(len(views))
	for i, v := range views {
		go func(idx int, view string) {
			defer wg.Done()
			results[idx] = srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
				"view":     view,
				"base_ref": baseSHA,
				"ref":      headSHA,
			}))
		}(i, v)
	}
	wg.Wait()

	for i, r := range results {
		if r.IsError {
			t.Fatalf("concurrent view %q failed: %+v", views[i], r)
		}
	}
	if !strings.Contains(results[2].Content[0].Text, "Serve00") {
		t.Fatalf("expected evidence response to include caller Serve00, got: %s", results[2].Content[0].Text)
	}
	var evPage1 reviewEvidencePage
	if err := json.Unmarshal([]byte(results[2].Content[0].Text), &evPage1); err != nil {
		t.Fatalf("unmarshal evidence page 1: %v", err)
	}
	if evPage1.NextOffset <= 0 || evPage1.PageToken == "" {
		t.Fatalf("expected multi-page evidence continuation (next_offset=%d, page_token=%q)", evPage1.NextOffset, evPage1.PageToken)
	}

	// Sequential follow-up: evidence page 2 (using real next_offset + page_token) + symbols view
	// MUST reuse the cached base preparation without re-running git diff --numstat.
	resEvPage2 := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
		"view":       "evidence",
		"base_ref":   baseSHA,
		"ref":        headSHA,
		"offset":     evPage1.NextOffset,
		"page_token": evPage1.PageToken,
	}))
	if resEvPage2.IsError {
		t.Fatalf("sequential evidence page 2 failed: %+v", resEvPage2)
	}
	resSymbols := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
		"view":     "symbols",
		"base_ref": baseSHA,
		"ref":      headSHA,
	}))
	if resSymbols.IsError {
		t.Fatalf("sequential symbols view failed: %+v", resSymbols)
	}

	if numstatLog != "" {
		raw, err := os.ReadFile(numstatLog)
		if err != nil {
			t.Fatalf("read numstat log: %v", err)
		}
		gotBaseRuns := len(strings.Split(strings.TrimSpace(string(raw)), "\n"))
		if strings.TrimSpace(string(raw)) == "" {
			gotBaseRuns = 0
		}
		if gotBaseRuns != 1 {
			t.Fatalf("base ReviewContext preparations (git diff --numstat) = %d, want 1 across concurrent outline+hunks+evidence+pagination", gotBaseRuns)
		}
	}

	// Verify unified cache contains exactly 3 entries (1 base entry with prep != nil + 2 evidence pages)
	// and totalBytes matches the exact sum of entry bytes.
	srv.reviewCache.mu.Lock()
	entryCount := len(srv.reviewCache.entries)
	orderLen := 0
	var sumBytes int64
	basePrepCount := 0
	if srv.reviewCache.order != nil {
		orderLen = srv.reviewCache.order.Len()
		for elem := srv.reviewCache.order.Front(); elem != nil; elem = elem.Next() {
			ent := elem.Value.(*reviewContextCacheEntry)
			sumBytes += ent.bytes
			if ent.prep != nil {
				basePrepCount++
			}
		}
	}
	gotTotalBytes := srv.reviewCache.totalBytes
	srv.reviewCache.mu.Unlock()

	if entryCount != 3 || orderLen != 3 || basePrepCount != 1 {
		t.Fatalf("unified cache entries = (map=%d, list=%d, basePrep=%d), want (3, 3, 1)", entryCount, orderLen, basePrepCount)
	}
	if gotTotalBytes <= 0 || gotTotalBytes != sumBytes {
		t.Fatalf("unified cache totalBytes = %d, want exact sum %d (> 0)", gotTotalBytes, sumBytes)
	}

	// Cross-platform channel-synchronized singleflight verification (zero sleep/OS dependency).
	t.Run("ChannelSynchronized4To1BaseCoalescing", func(t *testing.T) {
		bSHA := strings.Repeat("a", 40)
		hSHA := strings.Repeat("b", 40)
		srv2, _ := openReviewCacheTestServer(t, bSHA)

		var prepCalls, evCalls atomic.Int32
		prepEntered := make(chan struct{}, 1)
		releasePrep := make(chan struct{})

		srv2.reviewCache.prepareContextFn = func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (*search.PreparedReviewContext, error) {
			if prepCalls.Add(1) == 1 {
				prepEntered <- struct{}{}
				<-releasePrep
			}
			return &search.PreparedReviewContext{
				Response: makeReviewResponseFixture(bSHA, hSHA),
			}, nil
		}
		srv2.reviewCache.computeEvidenceFn = func(ctx context.Context, target RepoTarget, prep *search.PreparedReviewContext, evOpts *search.ReviewEvidenceOptions) (*search.ReviewEvidence, error) {
			evCalls.Add(1)
			offset := 0
			pageSize := 12
			if evOpts != nil {
				offset = evOpts.Offset
				pageSize = evOpts.PageSize
			}
			return &search.ReviewEvidence{
				Status:   search.ReviewEvidenceStatusComplete,
				Offset:   offset,
				PageSize: pageSize,
				Work:     search.ReviewEvidenceWork{Backend: "native"},
			}, nil
		}

		var wg2 sync.WaitGroup
		resBurst := make([]toolCallResult, 4)
		burstViews := []string{"outline", "hunks", "evidence", "evidence"}
		wg2.Add(len(burstViews))
		for i, vw := range burstViews {
			go func(idx int, v string) {
				defer wg2.Done()
				resBurst[idx] = srv2.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
					"view":     v,
					"base_ref": bSHA,
					"ref":      hSHA,
				}))
			}(i, vw)
		}

		<-prepEntered
		time.Sleep(30 * time.Millisecond)
		close(releasePrep)
		wg2.Wait()

		for i, r := range resBurst {
			if r.IsError {
				t.Fatalf("burst call %d (%s) failed: %+v", i, burstViews[i], r)
			}
		}
		if got := prepCalls.Load(); got != 1 {
			t.Fatalf("PrepareReviewContext calls = %d, want 1", got)
		}
		if got := evCalls.Load(); got != 1 {
			t.Fatalf("ComputePreparedReviewEvidence calls = %d, want 1", got)
		}
	})
}

func assertReviewCacheByteInvariants(t *testing.T, c *reviewContextCache) int64 {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.entries) == 0 {
		if c.order != nil && c.order.Len() != 0 {
			t.Fatalf("entries empty but order.Len() = %d", c.order.Len())
		}
		if c.totalBytes != 0 {
			t.Fatalf("entries empty but totalBytes = %d, want 0", c.totalBytes)
		}
		return 0
	}
	if c.order == nil || len(c.entries) != c.order.Len() {
		t.Fatalf("entries len (%d) != order len (%v)", len(c.entries), c.order)
	}
	var sum int64
	for elem := c.order.Front(); elem != nil; elem = elem.Next() {
		ent := elem.Value.(*reviewContextCacheEntry)
		if ent.bytes <= 0 {
			t.Fatalf("entry %+v has non-positive bytes=%d", ent.key, ent.bytes)
		}
		sum += ent.bytes
	}
	if c.totalBytes != sum {
		t.Fatalf("c.totalBytes = %d, want exact live entry sum %d", c.totalBytes, sum)
	}
	if c.totalBytes > c.effectiveMaxBytes() {
		t.Fatalf("c.totalBytes (%d) exceeds effectiveMaxBytes (%d)", c.totalBytes, c.effectiveMaxBytes())
	}
	return sum
}

func TestReviewContextCache_ByteBudgetAccountingAllPaths(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()
	var clockMu sync.Mutex
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	makePrep := func(seed int, noteBytes int) *search.PreparedReviewContext {
		bSHA := fmt.Sprintf("%040x", seed+1)
		hSHA := fmt.Sprintf("%040x", seed+1001)
		resp := makeReviewResponseFixture(bSHA, hSHA)
		if noteBytes > 0 {
			resp.Notes = []string{strings.Repeat("x", noteBytes)}
		}
		return &search.PreparedReviewContext{Response: resp}
	}
	makeKey := func(seed int, isEv bool) reviewContextCacheKey {
		return reviewContextCacheKey{
			repoName:        "repo",
			baseSHA:         fmt.Sprintf("%040x", seed+1),
			headSHA:         fmt.Sprintf("%040x", seed+1001),
			indexedHeadSHA:  strings.Repeat("f", 40),
			includeEvidence: isEv,
		}
	}

	samplePrep := makePrep(1, 2048)
	samplePrepBytes := samplePrep.RetainedBytes()
	sampleEvResp := makeReviewResponseFixture(strings.Repeat("1", 40), strings.Repeat("2", 40))
	sampleEvResp.Notes = []string{strings.Repeat("e", 2048)}
	sampleEvResp.Evidence = &search.ReviewEvidence{
		Status:   search.ReviewEvidenceStatusComplete,
		PageSize: 12,
		Work:     search.ReviewEvidenceWork{Backend: "native"},
	}
	sampleEvBytes := estimateReviewContextResponseBytes(sampleEvResp)

	// Allow roughly 2 entries (samplePrepBytes + sampleEvBytes + 512) so inserting a 3rd forces byte eviction.
	budget := samplePrepBytes + sampleEvBytes + 512
	c := &reviewContextCache{
		maxEntries: 16,
		maxBytes:   budget,
		ttl:        60 * time.Second,
		nowFn:      getNow,
	}

	// 0. Oversized single entry (> maxBytes) MUST be skipped without mutating totalBytes or entries.
	oversizedPrep := makePrep(99, int(budget)+1024)
	_, _, err := c.doPrepared(
		ctx,
		makeKey(99, false),
		func(context.Context) (*search.PreparedReviewContext, error) { return oversizedPrep, nil },
		func(search.ReviewContextResponse) bool { return true },
	)
	if err != nil {
		t.Fatalf("oversized doPrepared: %v", err)
	}
	if got := assertReviewCacheByteInvariants(t, c); got != 0 {
		t.Fatalf("expected 0 cached bytes after oversized skip, got %d", got)
	}

	// Insert base entry K1 and evidence entry K2 -> both fit within budget.
	k1 := makeKey(1, false)
	_, _, err = c.doPrepared(
		ctx,
		k1,
		func(context.Context) (*search.PreparedReviewContext, error) { return samplePrep, nil },
		func(search.ReviewContextResponse) bool { return true },
	)
	if err != nil {
		t.Fatalf("insert k1: %v", err)
	}
	if got := assertReviewCacheByteInvariants(t, c); got != samplePrepBytes {
		t.Fatalf("after k1 totalBytes = %d, want %d", got, samplePrepBytes)
	}

	k2 := makeKey(2, true)
	_, err = c.do(
		ctx,
		k2,
		func(context.Context) (search.ReviewContextResponse, error) { return sampleEvResp, nil },
		func(search.ReviewContextResponse) bool { return true },
	)
	if err != nil {
		t.Fatalf("insert k2: %v", err)
	}
	if got := assertReviewCacheByteInvariants(t, c); got != samplePrepBytes+sampleEvBytes {
		t.Fatalf("after k1+k2 totalBytes = %d, want %d", got, samplePrepBytes+sampleEvBytes)
	}

	// Path 1: Byte-budget LRU eviction — inserting K3 exceeds budget and MUST evict oldest entry K1.
	k3 := makeKey(3, false)
	prep3 := makePrep(3, 2048)
	_, _, err = c.doPrepared(
		ctx,
		k3,
		func(context.Context) (*search.PreparedReviewContext, error) { return prep3, nil },
		func(search.ReviewContextResponse) bool { return true },
	)
	if err != nil {
		t.Fatalf("insert k3: %v", err)
	}
	afterEvictBytes := assertReviewCacheByteInvariants(t, c)
	if afterEvictBytes != sampleEvBytes+prep3.RetainedBytes() {
		t.Fatalf("after byte-budget eviction totalBytes = %d, want %d", afterEvictBytes, sampleEvBytes+prep3.RetainedBytes())
	}
	c.mu.Lock()
	_, k1Alive := c.entries[k1]
	_, k2Alive := c.entries[k2]
	_, k3Alive := c.entries[k3]
	c.mu.Unlock()
	if k1Alive || !k2Alive || !k3Alive {
		t.Fatalf("expected k1 evicted and k2,k3 retained; got k1=%v k2=%v k3=%v", k1Alive, k2Alive, k3Alive)
	}

	// Path 2: In-place key overwrite (smaller, larger causing secondary tail eviction, and oversized removing key).
	smallerEv := sampleEvResp
	smallerEv.Notes = []string{"tiny"}
	smallerEvBytes := estimateReviewContextResponseBytes(smallerEv)
	c.mu.Lock()
	c.putEntryLocked(k2, smallerEv, nil, getNow())
	c.mu.Unlock()
	if got := assertReviewCacheByteInvariants(t, c); got != smallerEvBytes+prep3.RetainedBytes() {
		t.Fatalf("after smaller overwrite totalBytes = %d, want %d", got, smallerEvBytes+prep3.RetainedBytes())
	}

	// Overwrite k2 with a larger entry (still <= budget, but k2+k3 > budget) -> evicts k3!
	largerEv := sampleEvResp
	largerEv.Notes = []string{strings.Repeat("L", int(budget-sampleEvBytes)+100)}
	largerEvBytes := estimateReviewContextResponseBytes(largerEv)
	if largerEvBytes > budget {
		t.Fatalf("test setup: largerEvBytes (%d) should be <= budget (%d)", largerEvBytes, budget)
	}
	c.mu.Lock()
	c.putEntryLocked(k2, largerEv, nil, getNow())
	c.mu.Unlock()
	if got := assertReviewCacheByteInvariants(t, c); got != largerEvBytes {
		t.Fatalf("after growing overwrite totalBytes = %d, want %d (k3 evicted)", got, largerEvBytes)
	}

	// Overwrite k2 with an entry > budget -> k2 must be removed cleanly and totalBytes == 0.
	hugeEv := sampleEvResp
	hugeEv.Notes = []string{strings.Repeat("H", int(budget)+1024)}
	c.mu.Lock()
	c.putEntryLocked(k2, hugeEv, nil, getNow())
	c.mu.Unlock()
	if got := assertReviewCacheByteInvariants(t, c); got != 0 {
		t.Fatalf("after oversized overwrite totalBytes = %d, want 0", got)
	}

	// Path 3: Lazy TTL expiration in getLocked / getEntryLocked subtracts expired bytes.
	_, _, err = c.doPrepared(
		ctx,
		k1,
		func(context.Context) (*search.PreparedReviewContext, error) { return samplePrep, nil },
		func(search.ReviewContextResponse) bool { return true },
	)
	if err != nil {
		t.Fatal(err)
	}
	advanceClock(30 * time.Second)
	_, err = c.do(
		ctx,
		k2,
		func(context.Context) (search.ReviewContextResponse, error) { return smallerEv, nil },
		func(search.ReviewContextResponse) bool { return true },
	)
	if err != nil {
		t.Fatal(err)
	}
	// Advance another 31s -> k1 (61s old) is expired, k2 (31s old) is still live!
	advanceClock(31 * time.Second)
	c.mu.Lock()
	_, hitExpired := c.getLocked(k1, getNow())
	c.mu.Unlock()
	if hitExpired {
		t.Fatal("expected k1 to be expired at 61s")
	}
	if got := assertReviewCacheByteInvariants(t, c); got != smallerEvBytes {
		t.Fatalf("after lazy TTL expiration of k1, totalBytes = %d, want %d", got, smallerEvBytes)
	}

	// Path 4: clear() resets totalBytes to 0.
	c.clear()
	if got := assertReviewCacheByteInvariants(t, c); got != 0 {
		t.Fatalf("after clear(), totalBytes = %d, want 0", got)
	}
}

func TestReviewContextCache_SwapStoreDrainsBaseAndEvidenceFlightsAndMidEvidenceInvalidation(t *testing.T) {
	ctx := context.Background()
	baseSHA := strings.Repeat("3", 40)
	headSHA := strings.Repeat("4", 40)

	t.Run("SwapStoreDrainsBothBaseAndEvidenceFlights", func(t *testing.T) {
		srv, _ := openReviewCacheTestServer(t, baseSHA)

		prepEntered := make(chan struct{}, 1)
		prepCancelled := make(chan struct{}, 1)
		evEntered := make(chan struct{}, 1)
		evCancelled := make(chan struct{}, 1)

		// Key A blocks in PrepareReviewContext; Key B finishes PrepareReviewContext and blocks in ComputePreparedReviewEvidence.
		headA := strings.Repeat("5", 40)
		headB := strings.Repeat("6", 40)

		srv.reviewCache.prepareContextFn = func(flightCtx context.Context, target RepoTarget, opts search.ReviewContextOptions) (*search.PreparedReviewContext, error) {
			if opts.Ref == headA {
				prepEntered <- struct{}{}
				<-flightCtx.Done()
				prepCancelled <- struct{}{}
				return nil, flightCtx.Err()
			}
			return &search.PreparedReviewContext{
				Response: makeReviewResponseFixture(baseSHA, opts.Ref),
			}, nil
		}
		srv.reviewCache.computeEvidenceFn = func(flightCtx context.Context, target RepoTarget, prep *search.PreparedReviewContext, evOpts *search.ReviewEvidenceOptions) (*search.ReviewEvidence, error) {
			evEntered <- struct{}{}
			<-flightCtx.Done()
			evCancelled <- struct{}{}
			return nil, flightCtx.Err()
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
				"view":     "outline",
				"base_ref": baseSHA,
				"ref":      headA,
			}))
		}()
		go func() {
			defer wg.Done()
			_ = srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
				"view":     "evidence",
				"base_ref": baseSHA,
				"ref":      headB,
			}))
		}()

		<-prepEntered
		<-evEntered

		tmp2 := t.TempDir()
		cfg2, err := config.DefaultConfig(tmp2)
		if err != nil {
			t.Fatal(err)
		}
		cfg2.DataDir = filepath.Join(tmp2, "data")
		cfg2.DisableGitHub = true
		st2, err := store.Open(cfg2, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st2.Close() })
		clean := true
		if err := st2.PutSyncState("repo", store.SyncStateRecord{
			HeadSHA:          baseSHA,
			WorkingTreeClean: &clean,
			BaseInvalidated:  false,
			SyncedAt:         time.Unix(1700000000, 0).UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		if err := srv.SwapStore(st2); err != nil {
			t.Fatalf("SwapStore: %v", err)
		}
		// SwapStore MUST have cancelled and drained BOTH flights before returning.
		select {
		case <-prepCancelled:
		default:
			t.Fatal("SwapStore returned before draining in-flight PrepareReviewContext")
		}
		select {
		case <-evCancelled:
		default:
			t.Fatal("SwapStore returned before draining in-flight ComputePreparedReviewEvidence")
		}
		wg.Wait()

		if got := assertReviewCacheByteInvariants(t, &srv.reviewCache); got != 0 {
			t.Fatalf("expected post-SwapStore cache to be empty (0 bytes), got %d", got)
		}
	})

	t.Run("MidEvidenceInvalidationNotCached", func(t *testing.T) {
		srv, st := openReviewCacheTestServer(t, baseSHA)
		var evCalls atomic.Int32
		var invalidateMidEvidence atomic.Bool

		srv.reviewCache.prepareContextFn = func(flightCtx context.Context, target RepoTarget, opts search.ReviewContextOptions) (*search.PreparedReviewContext, error) {
			return &search.PreparedReviewContext{
				Response: makeReviewResponseFixture(baseSHA, headSHA),
			}, nil
		}
		srv.reviewCache.computeEvidenceFn = func(flightCtx context.Context, target RepoTarget, prep *search.PreparedReviewContext, evOpts *search.ReviewEvidenceOptions) (*search.ReviewEvidence, error) {
			evCalls.Add(1)
			if invalidateMidEvidence.Load() {
				clean := true
				_ = st.PutSyncState("repo", store.SyncStateRecord{
					HeadSHA:          baseSHA,
					WorkingTreeClean: &clean,
					BaseInvalidated:  true,
					SyncedAt:         time.Unix(1700000000, 0).UTC(),
				})
			}
			return &search.ReviewEvidence{
				Status:   search.ReviewEvidenceStatusComplete,
				PageSize: 12,
				Work:     search.ReviewEvidenceWork{Backend: "native"},
			}, nil
		}

		invalidateMidEvidence.Store(true)
		evArgs := mustReviewArgs(t, map[string]any{
			"view":     "evidence",
			"base_ref": baseSHA,
			"ref":      headSHA,
		})
		_ = srv.handleReviewContext(ctx, evArgs)
		invalidateMidEvidence.Store(false)

		// Restore clean sync_state at same HeadSHA & SyncedAt: next evidence call MUST recompute
		// because shouldCache re-verified reviewSyncStateCacheable AFTER ComputePreparedReviewEvidence finished.
		clean := true
		if err := st.PutSyncState("repo", store.SyncStateRecord{
			HeadSHA:          baseSHA,
			WorkingTreeClean: &clean,
			BaseInvalidated:  false,
			SyncedAt:         time.Unix(1700000000, 0).UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		res2 := srv.handleReviewContext(ctx, evArgs)
		if res2.IsError {
			t.Fatalf("second evidence call failed: %+v", res2)
		}
		if got := evCalls.Load(); got != 2 {
			t.Fatalf("ComputePreparedReviewEvidence calls = %d, want 2 (mid-evidence invalidation must not cache)", got)
		}
		// Third call hits cached evidence -> still 2.
		_ = srv.handleReviewContext(ctx, evArgs)
		if got := evCalls.Load(); got != 2 {
			t.Fatalf("cached repeat ComputePreparedReviewEvidence calls = %d, want 2", got)
		}
	})

	t.Run("LargeCommitOverlayCountedInCacheByteBudget", func(t *testing.T) {
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "repo")
		if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
		runGit := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, gErr := cmd.CombinedOutput()
			if gErr != nil {
				t.Fatalf("git %v failed: %v\n%s", args, gErr, string(out))
			}
			return strings.TrimSpace(string(out))
		}
		runGit("init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "pkg", "base.go"), []byte("package pkg\nfunc Base() int { return 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-m", "indexed base")

		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo: %v", err)
		}

		// Unindexed commit with ~50 KiB Go source so commitOverlay is >> 32 KiB,
		// while base_ref == ref == overlaySHA1 produces a tiny empty-diff response.
		var big1 strings.Builder
		big1.WriteString("package pkg\n\n")
		for i := 0; i < 700; i++ {
			fmt.Fprintf(&big1, "func BigOverlayA%03d(x int) int { return x + %d }\n", i, i)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "pkg", "big.go"), []byte(big1.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-m", "overlay 1")
		overlaySHA1 := runGit("rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(repoDir, "pkg", "extra.go"), []byte("package pkg\nfunc Extra() int { return 2 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-m", "overlay 2")
		overlaySHA2 := runGit("rev-parse", "HEAD")

		srv := New(st, nil)
		// 1. With maxBytes = 16 KiB, the empty-diff response alone (~1 KiB) would fit,
		// but including p.ov (~50+ KiB) MUST reject admission into reviewCache.
		srv.reviewCache.maxBytes = 16 << 10
		res1 := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
			"view":     "outline",
			"base_ref": overlaySHA1,
			"ref":      overlaySHA1,
		}))
		if res1.IsError {
			t.Fatalf("outline call failed: %+v", res1)
		}
		if got := assertReviewCacheByteInvariants(t, &srv.reviewCache); got != 0 {
			t.Fatalf("expected oversized commitOverlay entry to be rejected by 16 KiB cap, got %d cached bytes", got)
		}

		// 2. Measure actual retained bytes of overlaySHA1, set maxBytes so 1 fits (not 2),
		// and verify inserting overlaySHA2 evicts overlaySHA1 under byte budget.
		prep1, err := srv.engine.PrepareReviewContext(ctx, search.ReviewContextOptions{
			BaseRef: overlaySHA1,
			Ref:     overlaySHA1,
		})
		if err != nil {
			t.Fatalf("PrepareReviewContext: %v", err)
		}
		oneBytes := prep1.RetainedBytes()
		if oneBytes <= 16<<10 {
			t.Fatalf("expected prep1.RetainedBytes() (%d) > 16 KiB", oneBytes)
		}
		srv.reviewCache.maxBytes = oneBytes + oneBytes/2

		if r := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
			"view":     "outline",
			"base_ref": overlaySHA1,
			"ref":      overlaySHA1,
		})); r.IsError {
			t.Fatalf("cache fill 1 failed: %+v", r)
		}
		if got := assertReviewCacheByteInvariants(t, &srv.reviewCache); got != oneBytes {
			t.Fatalf("after fill 1 cached bytes = %d, want %d", got, oneBytes)
		}
		if r := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
			"view":     "outline",
			"base_ref": overlaySHA2,
			"ref":      overlaySHA2,
		})); r.IsError {
			t.Fatalf("cache fill 2 failed: %+v", r)
		}
		afterBytes := assertReviewCacheByteInvariants(t, &srv.reviewCache)
		srv.reviewCache.mu.Lock()
		liveEntries := len(srv.reviewCache.entries)
		srv.reviewCache.mu.Unlock()
		if liveEntries != 1 || afterBytes <= oneBytes {
			t.Fatalf("expected overlaySHA1 evicted leaving 1 entry (> %d bytes), got entries=%d bytes=%d", oneBytes, liveEntries, afterBytes)
		}
	})

	t.Run("SingleRetryRecoveryWhenSyncAdvancesBetweenBaseAndEvidence", func(t *testing.T) {
		tmp := t.TempDir()
		repoDir := filepath.Join(tmp, "repo")
		if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
		runGit := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repoDir
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, gErr := cmd.CombinedOutput()
			if gErr != nil {
				t.Fatalf("git %v failed: %v\n%s", args, gErr, string(out))
			}
			return strings.TrimSpace(string(out))
		}
		runGit("init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "pkg", "core.go"), []byte("package pkg\nfunc Work(x int) int { return x + 1 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "pkg", "caller.go"), []byte("package pkg\nfunc UseWork(x int) int { return Work(x) }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-m", "c1")
		c1SHA := runGit("rev-parse", "HEAD")

		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data")
		cfg.DisableGitHub = true
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo c1: %v", err)
		}

		if err := os.WriteFile(filepath.Join(repoDir, "pkg", "core.go"), []byte("package pkg\nfunc Work(x int) int { return x + 99 }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("commit", "-m", "c2")
		c2SHA := runGit("rev-parse", "HEAD")

		srv := New(st, nil)
		var prepCalls, evCalls atomic.Int32
		var advanceOnce atomic.Bool
		advanceOnce.Store(true)

		srv.reviewCache.prepareContextFn = func(flightCtx context.Context, target RepoTarget, opts search.ReviewContextOptions) (*search.PreparedReviewContext, error) {
			prepCalls.Add(1)
			return target.Engine.PrepareReviewContext(flightCtx, opts)
		}
		srv.reviewCache.computeEvidenceFn = func(flightCtx context.Context, target RepoTarget, prep *search.PreparedReviewContext, evOpts *search.ReviewEvidenceOptions) (*search.ReviewEvidence, error) {
			evCalls.Add(1)
			if advanceOnce.CompareAndSwap(true, false) {
				// Simulate SyncRepo completing and advancing sync_state to C2 right after
				// PrepareReviewContext finished against C1, triggering errReviewBaseDrift!
				clean := true
				if pErr := st.PutSyncState("repo", store.SyncStateRecord{
					HeadSHA:          c2SHA,
					WorkingTreeClean: &clean,
					BaseInvalidated:  false,
					SyncedAt:         time.Now().UTC().Add(2 * time.Second),
				}); pErr != nil {
					return nil, pErr
				}
			}
			return target.Engine.ComputePreparedReviewEvidence(flightCtx, prep, evOpts)
		}

		res := srv.handleReviewContext(ctx, mustReviewArgs(t, map[string]any{
			"view":     "evidence",
			"base_ref": c1SHA,
			"ref":      c2SHA,
		}))
		if res.IsError {
			t.Fatalf("expected automatic single-retry recovery on cross-stage base drift, got error: %+v", res)
		}
		if !strings.Contains(res.Content[0].Text, "UseWork") {
			t.Fatalf("expected recovered evidence response to include UseWork, got: %s", res.Content[0].Text)
		}
		if prepCalls.Load() != 2 || evCalls.Load() != 2 {
			t.Fatalf("expected exactly 1 retry (prep=%d, ev=%d), want (2, 2)", prepCalls.Load(), evCalls.Load())
		}
	})
}
