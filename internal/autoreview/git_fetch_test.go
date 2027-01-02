package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

func withTestFetchPRHeadRetry(t *testing.T, delays []time.Duration, sleepFn func(context.Context, time.Duration) error) {
	t.Helper()
	origDelays := fetchPRHeadRetryDelays
	origSleep := fetchPRHeadSleepFn
	fetchPRHeadRetryDelays = delays
	fetchPRHeadSleepFn = sleepFn
	t.Cleanup(func() {
		fetchPRHeadRetryDelays = origDelays
		fetchPRHeadSleepFn = origSleep
	})
}

func TestFetchPRHeadWithRetry_RecoversFromLaggingSynchronizeRef(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 101)
	oldHead := fx.HeadSHA

	// Advance feature branch on work dir and push to a branch ref only,
	// leaving origin's refs/pull/101/head temporarily stale at oldHead.
	writeTestFile(t, filepath.Join(fx.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v3-next\"\n}\n")
	runGitTest(t, fx.WorkDir, "add", "added.go")
	runGitTest(t, fx.WorkDir, "commit", "-m", "second pr commit")
	newHead := runGitTest(t, fx.WorkDir, "rev-parse", "HEAD")
	runGitTest(t, fx.WorkDir, "push", "origin", "HEAD:refs/heads/pr-101")

	var sleeps int
	withTestFetchPRHeadRetry(t, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}, func(ctx context.Context, d time.Duration) error {
		sleeps++
		if sleeps == 2 {
			runGitTest(t, fx.WorkDir, "push", "origin", "HEAD:refs/pull/101/head")
		}
		return nil
	})

	if err := fetchPRHeadWithRetry(ctx, fx.MirrorDir, 101, fx.BaseSHA, newHead, fetchPRHeadRetryDelays, true); err != nil {
		t.Fatalf("expected retry to recover from lagging PR ref, got: %v", err)
	}
	if sleeps != 2 {
		t.Fatalf("expected 2 retry sleeps, got %d", sleeps)
	}
	if got := runGitTest(t, fx.MirrorDir, "rev-parse", "refs/treedb-pr/101"); got != newHead {
		t.Fatalf("refs/treedb-pr/101 = %s, want %s (old=%s)", got, newHead, oldHead)
	}
}

func TestFetchPRHeadWithRetry_RecoversFromMissingOpenedPRRef(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 102)
	// Remove refs/pull/102/head on origin to simulate pull_request.opened lag.
	runGitTest(t, fx.OriginDir, "update-ref", "-d", "refs/pull/102/head")

	var sleeps int
	withTestFetchPRHeadRetry(t, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}, func(ctx context.Context, d time.Duration) error {
		sleeps++
		if sleeps == 2 {
			runGitTest(t, fx.WorkDir, "push", "origin", "HEAD:refs/pull/102/head")
		}
		return nil
	})

	if err := fetchPRHeadWithRetry(ctx, fx.MirrorDir, 102, fx.BaseSHA, fx.HeadSHA, fetchPRHeadRetryDelays, true); err != nil {
		t.Fatalf("expected retry to recover from missing PR ref, got: %v", err)
	}
	if sleeps != 2 {
		t.Fatalf("expected 2 retry sleeps, got %d", sleeps)
	}
	if got := runGitTest(t, fx.MirrorDir, "rev-parse", "refs/treedb-pr/102"); got != fx.HeadSHA {
		t.Fatalf("refs/treedb-pr/102 = %s, want %s", got, fx.HeadSHA)
	}
}

func TestFetchPRHeadWithRetry_DirectSHAFallbackWhenRefStaysStrictlyBehind(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 103)

	// Push fast-forward commit to branch ref while refs/pull/103/head stays stuck on oldHead.
	writeTestFile(t, filepath.Join(fx.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v3-ff\"\n}\n")
	runGitTest(t, fx.WorkDir, "add", "added.go")
	runGitTest(t, fx.WorkDir, "commit", "-m", "ff pr commit")
	newHead := runGitTest(t, fx.WorkDir, "rev-parse", "HEAD")
	runGitTest(t, fx.WorkDir, "push", "origin", "HEAD:refs/heads/pr-103")

	var sleeps int
	withTestFetchPRHeadRetry(t, []time.Duration{time.Millisecond, time.Millisecond}, func(ctx context.Context, d time.Duration) error {
		sleeps++
		return nil
	})

	if err := fetchPRHeadWithRetry(ctx, fx.MirrorDir, 103, fx.BaseSHA, newHead, fetchPRHeadRetryDelays, true); err != nil {
		t.Fatalf("expected direct SHA fallback for fast-forward lag, got: %v", err)
	}
	if sleeps != 2 {
		t.Fatalf("expected retries to be exhausted before fallback, got %d sleeps", sleeps)
	}
	if got := runGitTest(t, fx.MirrorDir, "rev-parse", "refs/treedb-pr/103"); got != newHead {
		t.Fatalf("refs/treedb-pr/103 = %s, want %s", got, newHead)
	}
	if got := runGitTest(t, fx.MirrorDir, "cat-file", "-t", newHead); got != "commit" {
		t.Fatalf("expected fetched commit object %s, got %q", newHead, got)
	}
}

func TestFetchPRHeadWithRetry_DirectSHAFallbackDoesNotMoveConcurrentRefBackward(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 109)

	// Commit B (expected head for this worker) and commit C (newer commit).
	writeTestFile(t, filepath.Join(fx.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v3-b\"\n}\n")
	runGitTest(t, fx.WorkDir, "add", "added.go")
	runGitTest(t, fx.WorkDir, "commit", "-m", "commit B")
	headB := runGitTest(t, fx.WorkDir, "rev-parse", "HEAD")
	runGitTest(t, fx.WorkDir, "push", "origin", "HEAD:refs/heads/pr-109-b")

	writeTestFile(t, filepath.Join(fx.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v4-c\"\n}\n")
	runGitTest(t, fx.WorkDir, "add", "added.go")
	runGitTest(t, fx.WorkDir, "commit", "-m", "commit C")
	headC := runGitTest(t, fx.WorkDir, "rev-parse", "HEAD")
	runGitTest(t, fx.WorkDir, "push", "origin", "HEAD:refs/heads/pr-109-c")
	runGitTest(t, fx.MirrorDir, "fetch", "--no-tags", "origin", headC)

	// Ensure conditional update-ref CAS rejects moving a ref backward after a
	// concurrent worker advances refs/treedb-pr/109 from A to C.
	if err := fetchPRHeadWithRetry(ctx, fx.MirrorDir, 109, fx.BaseSHA, headB, []time.Duration{time.Millisecond}, true); err != nil {
		t.Fatalf("sequential fallback failed: %v", err)
	}
	runGitTest(t, fx.MirrorDir, "update-ref", "refs/treedb-pr/109", headC)
	if _, err := runGitCommand(ctx, fx.MirrorDir, "update-ref", "refs/treedb-pr/109", headB, fx.HeadSHA); err == nil {
		t.Fatal("expected conditional update-ref to fail when ref moved concurrently from A to C")
	}
	if got := runGitTest(t, fx.MirrorDir, "rev-parse", "refs/treedb-pr/109"); got != headC {
		t.Fatalf("refs/treedb-pr/109 moved backward to %s, want %s", got, headC)
	}
}

func TestFetchPRHeadWithRetry_PreservesMismatchOnForcePushAndShortCircuitsSuperseded(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 104)
	oldHead := fx.HeadSHA

	// Case 1: expected oldHead is strictly behind origin's refs/pull/104/head (superseded).
	if err := FetchPRHead(ctx, fx.MirrorDir, 104, fx.BaseSHA, oldHead); err != nil {
		t.Fatalf("seed mirror with oldHead: %v", err)
	}
	writeTestFile(t, filepath.Join(fx.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v3-newer\"\n}\n")
	runGitTest(t, fx.WorkDir, "add", "added.go")
	runGitTest(t, fx.WorkDir, "commit", "-m", "newer commit")
	runGitTest(t, fx.WorkDir, "push", "origin", "HEAD:refs/pull/104/head")

	var sleeps int
	withTestFetchPRHeadRetry(t, []time.Duration{time.Millisecond, time.Millisecond}, func(ctx context.Context, d time.Duration) error {
		sleeps++
		return nil
	})
	err := fetchPRHeadWithRetry(ctx, fx.MirrorDir, 104, fx.BaseSHA, oldHead, fetchPRHeadRetryDelays, true)
	if !errors.Is(err, ErrHeadSHAMismatch) || !errors.Is(err, errHeadSHASuperseded) {
		t.Fatalf("expected ErrHeadSHAMismatch + errHeadSHASuperseded, got: %v", err)
	}
	if sleeps != 0 {
		t.Fatalf("expected 0 sleeps for definitively superseded commit, got %d", sleeps)
	}

	// Case 2: diverged force-push (amend) must NOT be accepted via direct SHA fallback.
	fx2 := newTestGitFixture(t, 105)
	origHead := fx2.HeadSHA
	writeTestFile(t, filepath.Join(fx2.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v3-amend\"\n}\n")
	runGitTest(t, fx2.WorkDir, "add", "added.go")
	runGitTest(t, fx2.WorkDir, "commit", "--amend", "-m", "amended commit")
	runGitTest(t, fx2.WorkDir, "push", "--force", "origin", "HEAD:refs/pull/105/head")

	sleeps = 0
	err = fetchPRHeadWithRetry(ctx, fx2.MirrorDir, 105, fx2.BaseSHA, origHead, fetchPRHeadRetryDelays, true)
	if !errors.Is(err, ErrHeadSHAMismatch) {
		t.Fatalf("expected ErrHeadSHAMismatch on diverged force-push, got: %v", err)
	}
	if errors.Is(err, errHeadSHASuperseded) {
		t.Fatalf("diverged force-push should not be marked strictly superseded: %v", err)
	}
	if sleeps != 2 {
		t.Fatalf("expected retries on diverged mismatch, got %d", sleeps)
	}
}

func TestIsRetryableInfraError_MissingRemotePRRef(t *testing.T) {
	if !IsRetryableInfraError(errors.New("autoreview: fetch PR #49: git fetch --no-tags origin +refs/pull/49/head:refs/treedb-pr/49: exit status 128: fatal: couldn't find remote ref refs/pull/49/head")) {
		t.Fatal("expected missing refs/pull/<N>/head error to be retryable")
	}
	if IsRetryableInfraError(errors.New("git fetch origin refs/heads/typo: exit status 128: fatal: couldn't find remote ref refs/heads/typo")) {
		t.Fatal("unrelated missing branch ref must not be classified retryable")
	}
}

func TestManagerRunOnce_HeadSHAMismatchRetriesBeforeSkipping(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 106)

	// Push an amended (diverged) commit to refs/heads/pr-106 while refs/pull/106/head
	// lags at oldHead to simulate a >15s force-push webhook lag.
	writeTestFile(t, filepath.Join(fx.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v3-rebase\"\n}\n")
	runGitTest(t, fx.WorkDir, "add", "added.go")
	runGitTest(t, fx.WorkDir, "commit", "--amend", "-m", "rebased commit")
	newHead := runGitTest(t, fx.WorkDir, "rev-parse", "HEAD")
	runGitTest(t, fx.WorkDir, "push", "--force", "origin", "HEAD:refs/heads/pr-106")

	withTestFetchPRHeadRetry(t, []time.Duration{time.Millisecond}, func(ctx context.Context, d time.Duration) error {
		return nil
	})

	storeDir := t.TempDir()
	store, err := Open(storeDir)
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer store.Close()

	nowTime := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	store.nowFn = func() time.Time { return nowTime }

	var runnerCalls atomic.Int32
	fakeRunner := &funcRunner{fn: func(ctx context.Context, req ReviewRequest) (ReviewOutput, error) {
		runnerCalls.Add(1)
		return ReviewOutput{Summary: "ok", Runner: "pi", Model: "gpt-6.2-sol"}, nil
	}}
	cfg := config.AutoReviewConfig{
		Enabled:   true,
		Mode:      config.AutoReviewModeDryRun,
		Allowlist: []string{"tree-db/*"},
		Runner:    "pi",
	}
	mgr, err := NewManager(ManagerConfig{
		Store:           store,
		Config:          cfg,
		MCPBaseURL:      "http://127.0.0.1:7337/mcp",
		RepoDirResolver: func(context.Context, string) (string, error) { return fx.MirrorDir, nil },
		Runner:          fakeRunner,
		Poster:          goStaticNoopPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	cand := PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 106,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  newHead,
		PRTitle:  "Rebased PR",
		PRAuthor: "snissn",
		Mode:     config.AutoReviewModeDryRun,
	}

	// Attempt 1: mismatch is persisted as retryable StatusFailed (NOT terminal StatusSkipped).
	rec1, err := mgr.RunOnce(ctx, cand)
	if !errors.Is(err, ErrHeadSHAMismatch) {
		t.Fatalf("attempt 1 err = %v, want ErrHeadSHAMismatch", err)
	}
	if rec1.Status != StatusFailed || rec1.RetryCount != 1 || rec1.RetryAfter <= nowTime.Unix() {
		t.Fatalf("attempt 1 expected retryable StatusFailed (retry=1, RetryAfter>now), got %+v", rec1)
	}

	// Advance clock past RetryAfter and let refs/pull/106/head catch up -> succeeds.
	nowTime = time.Unix(rec1.RetryAfter, 0).UTC()
	runGitTest(t, fx.WorkDir, "push", "--force", "origin", "HEAD:refs/pull/106/head")

	rec2, err := mgr.RunOnce(ctx, cand)
	if err != nil {
		t.Fatalf("attempt 2 unexpected err: %v", err)
	}
	if rec2.Status != StatusDryRun || runnerCalls.Load() != 1 {
		t.Fatalf("attempt 2 expected StatusDryRun with 1 runner call, got status=%s calls=%d", rec2.Status, runnerCalls.Load())
	}

	// Separate PR where diverged mismatch persists across retry -> terminal StatusSkipped.
	fx2 := newTestGitFixture(t, 107)
	writeTestFile(t, filepath.Join(fx2.WorkDir, "added.go"), "package demo\n\nfunc Hello() string {\n\treturn \"v3-never-pushed\"\n}\n")
	runGitTest(t, fx2.WorkDir, "add", "added.go")
	runGitTest(t, fx2.WorkDir, "commit", "--amend", "-m", "abandoned amend")
	abandonedHead := runGitTest(t, fx2.WorkDir, "rev-parse", "HEAD")

	mgr2, err := NewManager(ManagerConfig{
		Store:           store,
		Config:          cfg,
		MCPBaseURL:      "http://127.0.0.1:7337/mcp",
		RepoDirResolver: func(context.Context, string) (string, error) { return fx2.MirrorDir, nil },
		Runner:          fakeRunner,
		Poster:          goStaticNoopPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}
	cand2 := PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 107,
		BaseSHA:  fx2.BaseSHA,
		HeadSHA:  abandonedHead,
		PRTitle:  "Abandoned amend",
		PRAuthor: "snissn",
		Mode:     config.AutoReviewModeDryRun,
	}
	r1, err := mgr2.RunOnce(ctx, cand2)
	if !errors.Is(err, ErrHeadSHAMismatch) || r1.Status != StatusFailed || r1.RetryCount != 1 {
		t.Fatalf("abandoned attempt 1 expected retryable StatusFailed, got rec=%+v err=%v", r1, err)
	}
	nowTime = time.Unix(r1.RetryAfter, 0).UTC()
	r2, err := mgr2.RunOnce(ctx, cand2)
	if !errors.Is(err, ErrHeadSHAMismatch) || r2.Status != StatusSkipped || !strings.HasPrefix(r2.Error, "superseded: ") {
		t.Fatalf("abandoned attempt 2 expected terminal StatusSkipped superseded, got rec=%+v err=%v", r2, err)
	}
}

func TestManagerRunOnce_CancelDuringFetchPRHeadRetryReleasesClaim(t *testing.T) {
	fx := newTestGitFixture(t, 108)
	runGitTest(t, fx.OriginDir, "update-ref", "-d", "refs/pull/108/head")

	ctx, cancel := context.WithCancel(context.Background())
	withTestFetchPRHeadRetry(t, []time.Duration{time.Second}, func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	})

	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer store.Close()

	cfg := config.AutoReviewConfig{
		Enabled:   true,
		Mode:      config.AutoReviewModeDryRun,
		Allowlist: []string{"tree-db/*"},
		Runner:    "pi",
	}
	mgr, err := NewManager(ManagerConfig{
		Store:           store,
		Config:          cfg,
		MCPBaseURL:      "http://127.0.0.1:7337/mcp",
		RepoDirResolver: func(context.Context, string) (string, error) { return fx.MirrorDir, nil },
		Runner:          &funcRunner{fn: func(context.Context, ReviewRequest) (ReviewOutput, error) { return ReviewOutput{}, nil }},
		Poster:          goStaticNoopPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	cand := PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 108,
		BaseSHA:  fx.BaseSHA,
		HeadSHA:  fx.HeadSHA,
		PRTitle:  "Canceled fetch",
		PRAuthor: "snissn",
		Mode:     config.AutoReviewModeDryRun,
	}
	_, err = mgr.RunOnce(ctx, cand)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	rec, found, gErr := store.Get(ReviewRecordID(cand.Repo, cand.PRNumber, cand.HeadSHA))
	if gErr != nil {
		t.Fatalf("store.Get: %v", gErr)
	}
	if found {
		t.Fatalf("expected canceled claim to be released, found %+v", rec)
	}
}

type funcRunner struct {
	fn func(context.Context, ReviewRequest) (ReviewOutput, error)
}

func (f *funcRunner) Review(ctx context.Context, req ReviewRequest) (ReviewOutput, error) {
	return f.fn(ctx, req)
}

func TestWorker_DeepensManagedShallowMirrorOnly(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir origin: %v", err)
	}
	runGitTest(t, originDir, "init", "--bare")
	runGitTest(t, tmp, "clone", originDir, workDir)
	runGitTest(t, workDir, "config", "user.email", "test@example.com")
	runGitTest(t, workDir, "config", "user.name", "Test User")
	runGitTest(t, workDir, "checkout", "-b", "main")

	writeTestFile(t, filepath.Join(workDir, "base.go"), "package demo\n\nfunc Base() int { return 0 }\n")
	runGitTest(t, workDir, "add", "base.go")
	runGitTest(t, workDir, "commit", "-m", "m0 base")
	mergeBaseSHA := runGitTest(t, workDir, "rev-parse", "HEAD")

	// Advance main by 4 target-only commits beyond the fork point.
	for i := 1; i <= 4; i++ {
		writeTestFile(t, filepath.Join(workDir, "main_only.go"), fmt.Sprintf("package demo\n\nfunc MainOnly() int { return %d }\n", i))
		runGitTest(t, workDir, "add", "main_only.go")
		runGitTest(t, workDir, "commit", "-m", fmt.Sprintf("main commit %d", i))
	}
	targetTipSHA := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "main")

	// Create PR branch from m0 with 4 commits and push to refs/pull/404/head.
	runGitTest(t, workDir, "checkout", "-b", "pr-404", mergeBaseSHA)
	for i := 1; i <= 4; i++ {
		writeTestFile(t, filepath.Join(workDir, "pr_change.go"), fmt.Sprintf("package demo\n\nfunc PRChange() int { return %d }\n", i))
		runGitTest(t, workDir, "add", "pr_change.go")
		runGitTest(t, workDir, "commit", "-m", fmt.Sprintf("pr commit %d", i))
	}
	prHeadSHA := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "HEAD:refs/pull/404/head")

	originURL := "file://" + originDir
	cloneShallow := func(name string) string {
		dir := filepath.Join(tmp, name)
		runGitTest(t, tmp, "clone", "--depth=2", "--branch", "main", originURL, dir)
		return dir
	}

	cand := PRCandidate{
		Repo:     "tree-db/demo",
		PRNumber: 404,
		BaseSHA:  targetTipSHA,
		HeadSHA:  prHeadSHA,
		PRTitle:  "Long-lived PR on shallow mirror",
		PRAuthor: "dev",
	}

	// 1. User-managed shallow checkout (IsManagedMirror == false): must NOT be
	// deepened and must fail closed without invoking the runner.
	userShallowDir := cloneShallow("user-shallow")
	beforeUserShallow, err := os.ReadFile(filepath.Join(userShallowDir, ".git", "shallow"))
	if err != nil {
		t.Fatalf("expected user-shallow .git/shallow: %v", err)
	}
	userStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open user store: %v", err)
	}
	defer func() { _ = userStore.Close() }()

	var userRunnerCalls atomic.Int32
	userMgr, err := NewManager(ManagerConfig{
		Store: userStore,
		Config: config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeShadow,
			Allowlist: []string{"tree-db/*"},
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return userShallowDir, nil },
		IsManagedMirror: func(string, string) bool { return false },
		Runner: &funcRunner{fn: func(context.Context, ReviewRequest) (ReviewOutput, error) {
			userRunnerCalls.Add(1)
			return ReviewOutput{Summary: "unexpected"}, nil
		}},
		Poster: nopTestPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager(user): %v", err)
	}
	userRec, userErr := userMgr.RunOnce(ctx, cand)
	if userErr == nil {
		t.Fatalf("expected fail-closed error on non-managed shallow checkout, got nil (rec=%+v)", userRec)
	}
	if userRunnerCalls.Load() != 0 {
		t.Fatalf("runner invoked %d times on non-managed shallow checkout, want 0", userRunnerCalls.Load())
	}
	afterUserShallow, err := os.ReadFile(filepath.Join(userShallowDir, ".git", "shallow"))
	if err != nil || !bytes.Equal(beforeUserShallow, afterUserShallow) {
		t.Fatalf("non-managed shallow checkout was mutated: before=%q after=%q err=%v", beforeUserShallow, afterUserShallow, err)
	}

	// 2. Daemon-managed shallow mirror (IsManagedMirror == true): deepens within
	// budget, resolves exact merge-base m0, and passes verified direct diff to runner.
	managedShallowDir := cloneShallow("managed-shallow")
	managedStore, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open managed store: %v", err)
	}
	defer func() { _ = managedStore.Close() }()

	var gotReq ReviewRequest
	var managedRunnerCalls atomic.Int32
	managedMgr, err := NewManager(ManagerConfig{
		Store: managedStore,
		Config: config.AutoReviewConfig{
			Enabled:   true,
			Mode:      config.AutoReviewModeShadow,
			Allowlist: []string{"tree-db/*"},
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return managedShallowDir, nil },
		IsManagedMirror: func(repo, dir string) bool {
			return repo == "tree-db/demo" && dir == managedShallowDir
		},
		Runner: &funcRunner{fn: func(_ context.Context, req ReviewRequest) (ReviewOutput, error) {
			managedRunnerCalls.Add(1)
			gotReq = req
			return ReviewOutput{Summary: "ok"}, nil
		}},
		Poster: nopTestPoster{},
	})
	if err != nil {
		t.Fatalf("NewManager(managed): %v", err)
	}
	managedRec, managedErr := managedMgr.RunOnce(ctx, cand)
	if managedErr != nil {
		t.Fatalf("ReviewNow(managed shallow mirror) failed: %v (rec=%+v)", managedErr, managedRec)
	}
	if managedRunnerCalls.Load() != 1 {
		t.Fatalf("runner calls = %d, want 1", managedRunnerCalls.Load())
	}
	if !gotReq.BaseVerified || gotReq.BaseSHA != mergeBaseSHA || gotReq.TargetSHA != targetTipSHA || gotReq.HeadSHA != prHeadSHA {
		t.Fatalf("unexpected review request bases: verified=%v base=%s (want %s) target=%s (want %s) head=%s (want %s)",
			gotReq.BaseVerified, gotReq.BaseSHA, mergeBaseSHA, gotReq.TargetSHA, targetTipSHA, gotReq.HeadSHA, prHeadSHA)
	}
	if !strings.Contains(gotReq.Diff, "pr_change.go") || strings.Contains(gotReq.Diff, "main_only.go") {
		t.Fatalf("direct diff should contain only PR changes, got:\n%s", gotReq.Diff)
	}
	if _, ok := gotReq.DiffHunks["pr_change.go"]; !ok {
		t.Fatalf("DiffHunks missing pr_change.go: %+v", gotReq.DiffHunks)
	}
	if _, leaked := gotReq.DiffHunks["main_only.go"]; leaked {
		t.Fatalf("DiffHunks leaked target-only main_only.go: %+v", gotReq.DiffHunks)
	}
}

func TestDirectDiffHelpers_TwoTreeWithoutMergeBaseAndNoRenames(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	runGitTest(t, repoDir, "init")
	runGitTest(t, repoDir, "config", "user.email", "test@example.com")
	runGitTest(t, repoDir, "config", "user.name", "Test User")
	runGitTest(t, repoDir, "checkout", "-b", "main")

	writeTestFile(t, filepath.Join(repoDir, "go.mod"), "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(repoDir, "pkg/oldpkg/helper.go"), "package oldpkg\n\nfunc Helper() string { return \"same-body-for-rename-detection\" }\n")
	writeTestFile(t, filepath.Join(repoDir, "pkg/app/app.go"), "package app\n\nimport \"example.com/demo/pkg/oldpkg\"\n\nfunc Use() string { return oldpkg.Helper() }\n")
	runGitTest(t, repoDir, "add", ".")
	runGitTest(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitTest(t, repoDir, "rev-parse", "HEAD")

	// Move helper.go to pkg/newpkg/helper.go with identical content (git rename)
	// and update pkg/app import to newpkg on an orphan branch so `--merge-base`
	// has no common ancestor at all, proving direct two-tree diff works cleanly.
	runGitTest(t, repoDir, "checkout", "--orphan", "orphan-head")
	runGitTest(t, repoDir, "rm", "-rf", ".")
	writeTestFile(t, filepath.Join(repoDir, "go.mod"), "module example.com/demo\n\ngo 1.24\n")
	writeTestFile(t, filepath.Join(repoDir, "pkg/newpkg/helper.go"), "package newpkg\n\nfunc Helper() string { return \"same-body-for-rename-detection\" }\n")
	writeTestFile(t, filepath.Join(repoDir, "pkg/app/app.go"), "package app\n\nimport \"example.com/demo/pkg/newpkg\"\n\nfunc Use() string { return newpkg.Helper() }\n")
	runGitTest(t, repoDir, "add", ".")
	runGitTest(t, repoDir, "commit", "-m", "orphan head")
	headSHA := runGitTest(t, repoDir, "rev-parse", "HEAD")

	// Legacy --merge-base helpers must fail on unrelated histories, while direct
	// two-tree helpers succeed deterministically.
	if _, _, err := GetBoundedDiff(ctx, repoDir, baseSHA, headSHA, DefaultMaxDiffBytes); err == nil {
		t.Fatalf("expected GetBoundedDiff(--merge-base) to fail on unrelated histories")
	}
	diffText, truncated, err := GetBoundedDirectDiff(ctx, repoDir, baseSHA, headSHA, DefaultMaxDiffBytes)
	if err != nil || truncated || !strings.Contains(diffText, "pkg/newpkg/helper.go") {
		t.Fatalf("GetBoundedDirectDiff failed: trunc=%v err=%v diff=%q", truncated, err, diffText)
	}

	hunks, err := GetDirectDiffHunks(ctx, repoDir, baseSHA, headSHA)
	if err != nil {
		t.Fatalf("GetDirectDiffHunks: %v", err)
	}
	if _, ok := hunks["pkg/newpkg/helper.go"]; !ok {
		t.Fatalf("GetDirectDiffHunks missing pkg/newpkg/helper.go: %+v", hunks)
	}

	changed := collectChangedFilesFromDirectDiff(ctx, repoDir, baseSHA, headSHA, hunks)
	if len(changed) == 0 {
		t.Fatalf("collectChangedFilesFromDirectDiff returned empty")
	}

	graphFiles := collectChangedFilesForGraphDiffWithMode(ctx, repoDir, baseSHA, headSHA, nil, false)
	hasOld, hasNew := false, false
	for _, f := range graphFiles {
		if f == "pkg/oldpkg/helper.go" {
			hasOld = true
		}
		if f == "pkg/newpkg/helper.go" {
			hasNew = true
		}
	}
	if !hasOld || !hasNew {
		t.Fatalf("collectChangedFilesForGraphDiffWithMode(--no-renames) = %v, want both pkg/oldpkg/helper.go and pkg/newpkg/helper.go", graphFiles)
	}

	pkgDiff := computeGoPackageGraphDirectDiff(ctx, repoDir, baseSHA, headSHA, hunks)
	if pkgDiff == nil || len(pkgDiff.AddedEdges) == 0 || len(pkgDiff.RemovedEdges) == 0 {
		t.Fatalf("computeGoPackageGraphDirectDiff missing expected added/removed edges: %+v", pkgDiff)
	}
}

func TestDeepenManagedMirrorForMergeBase_BudgetExhaustedAndRetryableInfraError(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir origin: %v", err)
	}
	runGitTest(t, originDir, "init", "--bare")
	runGitTest(t, tmp, "clone", originDir, workDir)
	runGitTest(t, workDir, "config", "user.email", "test@example.com")
	runGitTest(t, workDir, "config", "user.name", "Test User")
	runGitTest(t, workDir, "checkout", "-b", "main")

	writeTestFile(t, filepath.Join(workDir, "base.go"), "package demo\n\nfunc Base() int { return 0 }\n")
	runGitTest(t, workDir, "add", "base.go")
	runGitTest(t, workDir, "commit", "-m", "m0")
	m0 := runGitTest(t, workDir, "rev-parse", "HEAD")

	for i := 1; i <= 5; i++ {
		writeTestFile(t, filepath.Join(workDir, "main.go"), fmt.Sprintf("package demo\n\nfunc Main() int { return %d }\n", i))
		runGitTest(t, workDir, "add", "main.go")
		runGitTest(t, workDir, "commit", "-m", fmt.Sprintf("main-%d", i))
	}
	targetTip := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "main")

	runGitTest(t, workDir, "checkout", "-b", "pr-505", m0)
	writeTestFile(t, filepath.Join(workDir, "pr.go"), "package demo\n\nfunc PR() int { return 1 }\n")
	runGitTest(t, workDir, "add", "pr.go")
	runGitTest(t, workDir, "commit", "-m", "pr-1")
	prHead := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "HEAD:refs/pull/505/head")

	originURL := "file://" + originDir

	// 1. Budget exhausted while still shallow -> fails closed with ErrShallowHistoryUncertain.
	shallowBudgetDir := filepath.Join(tmp, "shallow-budget")
	runGitTest(t, tmp, "clone", "--depth=1", "--branch", "main", originURL, shallowBudgetDir)
	if err := FetchPRHead(ctx, shallowBudgetDir, 505, targetTip, prHead); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}
	origSteps := managedMirrorDeepenSteps
	managedMirrorDeepenSteps = []int{1}
	t.Cleanup(func() { managedMirrorDeepenSteps = origSteps })

	if mb, err := deepenManagedMirrorForMergeBase(ctx, shallowBudgetDir, 505, "main", targetTip, prHead); !errors.Is(err, search.ErrShallowHistoryUncertain) {
		t.Fatalf("expected ErrShallowHistoryUncertain when budget exhausted, got mb=%q err=%v", mb, err)
	}

	// 2. Transient HTTP 503 during deepen -> surfaced immediately as retryable
	// infra error instead of being masked behind ErrShallowHistoryUncertain.
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
	}))
	defer srv503.Close()

	shallowInfraDir := filepath.Join(tmp, "shallow-infra")
	runGitTest(t, tmp, "clone", "--depth=1", "--branch", "main", originURL, shallowInfraDir)
	if err := FetchPRHead(ctx, shallowInfraDir, 505, targetTip, prHead); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}
	runGitTest(t, shallowInfraDir, "remote", "set-url", "origin", srv503.URL+"/repo.git")
	runGitTest(t, shallowInfraDir, "config", "--local", "protocol.http.allow", "always")

	_, infraErr := deepenManagedMirrorForMergeBase(ctx, shallowInfraDir, 505, "main", targetTip, prHead)
	if infraErr == nil {
		t.Fatalf("expected error from HTTP 503 remote during deepen")
	}
	if errors.Is(infraErr, search.ErrShallowHistoryUncertain) {
		t.Fatalf("infra error was masked as ErrShallowHistoryUncertain: %v", infraErr)
	}
	if !IsRetryableInfraError(infraErr) {
		t.Fatalf("expected IsRetryableInfraError(err)=true, got false for: %v", infraErr)
	}
}

func TestDeepenManagedMirrorForMergeBase_ResolvesShallowApparentMultipleBases(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir origin: %v", err)
	}
	runGitTest(t, originDir, "init", "--bare")
	runGitTest(t, tmp, "clone", originDir, workDir)
	runGitTest(t, workDir, "config", "user.email", "test@example.com")
	runGitTest(t, workDir, "config", "user.name", "Test User")
	runGitTest(t, workDir, "checkout", "-b", "main")

	// Build DAG:
	//   X -> Y1 -> Y (Y descends from X)
	//   X -> A -> T (T merges Y into A, so parents are A, Y)
	//   X -> B -> H (H merges Y into B, so parents are B, Y)
	// Full history unique merge-base(T, H) = Y.
	// When shallow cuts Y's parent chain (shallow at Y), git merge-base --all T H
	// reports TWO apparent bases {X, Y}; deepening restores Y -> Y1 -> X and
	// resolves the unique merge base Y.
	writeTestFile(t, filepath.Join(workDir, "x.txt"), "x\n")
	runGitTest(t, workDir, "add", "x.txt")
	runGitTest(t, workDir, "commit", "-m", "X")
	shaX := runGitTest(t, workDir, "rev-parse", "HEAD")

	runGitTest(t, workDir, "checkout", "-b", "y-chain", shaX)
	writeTestFile(t, filepath.Join(workDir, "y1.txt"), "y1\n")
	runGitTest(t, workDir, "add", "y1.txt")
	runGitTest(t, workDir, "commit", "-m", "Y1")
	writeTestFile(t, filepath.Join(workDir, "y.txt"), "y\n")
	runGitTest(t, workDir, "add", "y.txt")
	runGitTest(t, workDir, "commit", "-m", "Y")
	shaY := runGitTest(t, workDir, "rev-parse", "HEAD")

	runGitTest(t, workDir, "checkout", "main")
	writeTestFile(t, filepath.Join(workDir, "a.txt"), "a\n")
	runGitTest(t, workDir, "add", "a.txt")
	runGitTest(t, workDir, "commit", "-m", "A")
	runGitTest(t, workDir, "merge", "--no-ff", shaY, "-m", "T merge Y")
	shaT := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "main")

	runGitTest(t, workDir, "checkout", "-b", "pr-601", shaX)
	writeTestFile(t, filepath.Join(workDir, "b.txt"), "b\n")
	runGitTest(t, workDir, "add", "b.txt")
	runGitTest(t, workDir, "commit", "-m", "B")
	runGitTest(t, workDir, "merge", "--no-ff", shaY, "-m", "H merge Y")
	shaH := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "HEAD:refs/pull/601/head")

	originURL := "file://" + originDir
	shallowDir := filepath.Join(tmp, "shallow-multi")
	runGitTest(t, tmp, "clone", "--depth=3", "--branch", "main", originURL, shallowDir)
	if err := FetchPRHead(ctx, shallowDir, 601, shaT, shaH); err != nil {
		t.Fatalf("FetchPRHead: %v", err)
	}
	// Pin shallow boundary at Y (simulating shallow clone cutting Y's parent chain)
	// so git merge-base --all reports both X and Y.
	writeTestFile(t, filepath.Join(shallowDir, ".git", "shallow"), shaY+"\n")

	mbRaw := runGitTest(t, shallowDir, "merge-base", "--all", shaT, shaH)
	if gotBases := strings.Fields(mbRaw); len(gotBases) != 2 {
		t.Fatalf("expected 2 apparent bases before deepening, got %v", gotBases)
	}
	if _, err := search.ResolveUniqueMergeBase(ctx, shallowDir, shaT, shaH); !errors.Is(err, search.ErrShallowHistoryUncertain) {
		t.Fatalf("expected ErrShallowHistoryUncertain for apparent multiple bases in shallow repo, got: %v", err)
	}

	resolved, err := deepenManagedMirrorForMergeBase(ctx, shallowDir, 601, "main", shaT, shaH)
	if err != nil {
		t.Fatalf("deepenManagedMirrorForMergeBase failed: %v", err)
	}
	if resolved != shaY {
		t.Fatalf("resolved merge base = %s, want %s", resolved, shaY)
	}
}

func TestResolveUniqueMergeBase_PreservesGitCommandErrorAndDeadline(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir origin: %v", err)
	}
	runGitTest(t, originDir, "init", "--bare")
	runGitTest(t, tmp, "clone", originDir, workDir)
	runGitTest(t, workDir, "config", "user.email", "test@example.com")
	runGitTest(t, workDir, "config", "user.name", "Test User")
	runGitTest(t, workDir, "checkout", "-b", "main")
	writeTestFile(t, filepath.Join(workDir, "f.txt"), "1\n")
	runGitTest(t, workDir, "add", "f.txt")
	runGitTest(t, workDir, "commit", "-m", "c1")
	writeTestFile(t, filepath.Join(workDir, "f.txt"), "2\n")
	runGitTest(t, workDir, "add", "f.txt")
	runGitTest(t, workDir, "commit", "-m", "c2")
	headSHA := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "main")

	shallowDir := filepath.Join(tmp, "shallow-err")
	runGitTest(t, tmp, "clone", "--depth=1", "--branch", "main", "file://"+originDir, shallowDir)

	// Missing object causes fatal git merge-base error (exit 128), NOT shallow uncertainty.
	missingSHA := strings.Repeat("a", 40)
	_, fatalErr := search.ResolveUniqueMergeBase(ctx, shallowDir, missingSHA, headSHA)
	if fatalErr == nil {
		t.Fatalf("expected error for missing commit SHA")
	}
	if errors.Is(fatalErr, search.ErrShallowHistoryUncertain) {
		t.Fatalf("fatal git merge-base error was misclassified as ErrShallowHistoryUncertain: %v", fatalErr)
	}

	// Expired deadline must propagate context.DeadlineExceeded (retryable infra error).
	expiredCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	_, dlErr := search.ResolveUniqueMergeBase(expiredCtx, shallowDir, headSHA, headSHA)
	if !errors.Is(dlErr, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", dlErr)
	}
	if errors.Is(dlErr, search.ErrShallowHistoryUncertain) {
		t.Fatalf("deadline error was misclassified as ErrShallowHistoryUncertain: %v", dlErr)
	}
	if !IsRetryableInfraError(dlErr) {
		t.Fatalf("expected deadline error to be retryable infra error: %v", dlErr)
	}
}

func TestDeepenManagedMirrorForMergeBase_FallbackFetchesExplicitBaseRef(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatalf("mkdir origin: %v", err)
	}
	runGitTest(t, originDir, "init", "--bare")
	// Forbid arbitrary SHA wants so deepening MUST use the explicit baseRef fallback.
	runGitTest(t, originDir, "config", "uploadpack.allowAnySHA1InWant", "false")
	runGitTest(t, originDir, "config", "uploadpack.allowTipSHA1InWant", "false")
	runGitTest(t, originDir, "config", "uploadpack.allowReachableSHA1InWant", "false")

	runGitTest(t, tmp, "clone", originDir, workDir)
	runGitTest(t, workDir, "config", "user.email", "test@example.com")
	runGitTest(t, workDir, "config", "user.name", "Test User")
	runGitTest(t, workDir, "checkout", "-b", "main")
	writeTestFile(t, filepath.Join(workDir, "main.txt"), "root\n")
	runGitTest(t, workDir, "add", "main.txt")
	runGitTest(t, workDir, "commit", "-m", "root")
	runGitTest(t, workDir, "push", "origin", "main")

	// Create non-default target branch release/1.0 with fork point m0 + 5 target commits.
	runGitTest(t, workDir, "checkout", "-b", "release/1.0")
	writeTestFile(t, filepath.Join(workDir, "rel.txt"), "m0\n")
	runGitTest(t, workDir, "add", "rel.txt")
	runGitTest(t, workDir, "commit", "-m", "release m0")
	m0 := runGitTest(t, workDir, "rev-parse", "HEAD")

	for i := 1; i <= 5; i++ {
		writeTestFile(t, filepath.Join(workDir, "rel.txt"), fmt.Sprintf("rel-%d\n", i))
		runGitTest(t, workDir, "add", "rel.txt")
		runGitTest(t, workDir, "commit", "-m", fmt.Sprintf("release-%d", i))
	}
	targetTip := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "release/1.0")

	// PR branch forked from m0 targeting release/1.0.
	runGitTest(t, workDir, "checkout", "-b", "pr-606", m0)
	writeTestFile(t, filepath.Join(workDir, "pr.txt"), "pr\n")
	runGitTest(t, workDir, "add", "pr.txt")
	runGitTest(t, workDir, "commit", "-m", "pr-606")
	prHead := runGitTest(t, workDir, "rev-parse", "HEAD")
	runGitTest(t, workDir, "push", "origin", "HEAD:refs/pull/606/head")

	// Managed mirror cloned with --depth=1 on default branch main only (does not
	// track release/1.0 in origin's default fetch refspec).
	originURL := "file://" + originDir
	shallowDir := filepath.Join(tmp, "managed-nondefault")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", originURL, shallowDir)
	beforeHead := runGitTest(t, shallowDir, "rev-parse", "HEAD")

	// Seed the target tip shallowly (depth=1) and fetch the PR head, mimicking a
	// shallow mirror that has both tips but lacks ancestry on release/1.0.
	runGitTest(t, shallowDir, "fetch", "--no-tags", "--depth=1", "origin", "refs/heads/release/1.0")
	runGitTest(t, shallowDir, "fetch", "--no-tags", "--depth=1", "origin", "+refs/pull/606/head:refs/treedb-pr/606")

	if _, err := search.ResolveUniqueMergeBase(ctx, shallowDir, targetTip, prHead); !errors.Is(err, search.ErrShallowHistoryUncertain) {
		t.Fatalf("expected ErrShallowHistoryUncertain before deepening release/1.0, got: %v", err)
	}

	// Inject a deterministic non-retryable rejection on the direct SHA deepen
	// command so the test proves the named-ref fallback fetches refs/heads/release/1.0.
	origFetchFn := runGitFetchFn
	var (
		shaDeepenRejected atomic.Bool
		fetchedNamedRef   atomic.Bool
	)
	runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "fetch" && args[4] == targetTip && args[5] == prHead {
			shaDeepenRejected.Store(true)
			return nil, errors.New("git fetch: server does not allow request for unadvertised object")
		}
		if len(args) >= 5 && args[0] == "fetch" && strings.HasPrefix(args[4], "refs/heads/release/1.0:") {
			fetchedNamedRef.Store(true)
		}
		return origFetchFn(fctx, dir, args...)
	}
	t.Cleanup(func() { runGitFetchFn = origFetchFn })

	resolved, err := deepenManagedMirrorForMergeBase(ctx, shallowDir, 606, "release/1.0", targetTip, prHead)
	if err != nil {
		t.Fatalf("deepenManagedMirrorForMergeBase(release/1.0) failed: %v", err)
	}
	if !shaDeepenRejected.Load() || !fetchedNamedRef.Load() {
		t.Fatalf("expected SHA deepen rejection (%v) and named-ref fallback fetch (%v)", shaDeepenRejected.Load(), fetchedNamedRef.Load())
	}
	if resolved != m0 {
		t.Fatalf("resolved merge base = %s, want %s", resolved, m0)
	}
	if afterHead := runGitTest(t, shallowDir, "rev-parse", "HEAD"); afterHead != beforeHead {
		t.Fatalf("deepen mutated HEAD: before=%s after=%s", beforeHead, afterHead)
	}

	// Also verify ensureBaseCommitAvailableWithRef bounds the initial transfer of
	// an untracked long target branch via an isolated --depth=50 seed without
	// shortening existing deepened mirror history.
	longOrigin := filepath.Join(tmp, "origin-long")
	if err := os.MkdirAll(longOrigin, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, longOrigin, "init", "-b", "main")
	runGitTest(t, longOrigin, "config", "user.email", "test@example.com")
	runGitTest(t, longOrigin, "config", "user.name", "Test")
	for i := 0; i < 65; i++ {
		if err := os.WriteFile(filepath.Join(longOrigin, "main.txt"), []byte(fmt.Sprintf("m%d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, longOrigin, "add", ".")
		runGitTest(t, longOrigin, "commit", "-m", fmt.Sprintf("main-%d", i))
	}
	runGitTest(t, longOrigin, "checkout", "-b", "release/long")
	for i := 0; i < 65; i++ {
		if err := os.WriteFile(filepath.Join(longOrigin, "rel.txt"), []byte(fmt.Sprintf("r%d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, longOrigin, "add", ".")
		runGitTest(t, longOrigin, "commit", "-m", fmt.Sprintf("rel-%d", i))
	}
	longRelTip := runGitTest(t, longOrigin, "rev-parse", "HEAD")
	runGitTest(t, longOrigin, "checkout", "main")
	longOriginURL := "file://" + filepath.ToSlash(longOrigin)

	freshDir := filepath.Join(tmp, "managed-fresh-base")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", longOriginURL, freshDir)
	// Deepen main to 60 commits (> 50) so shortening would be immediately visible.
	runGitTest(t, freshDir, "fetch", "--no-tags", "--deepen=59", "origin", "main")
	beforeMainCount, err := strconv.Atoi(runGitTest(t, freshDir, "rev-list", "--count", "HEAD"))
	if err != nil || beforeMainCount != 60 {
		t.Fatalf("expected 60 commits on main before fallback, got %d (err=%v)", beforeMainCount, err)
	}
	var baseSHARejected, baseSeedBoundedFetched atomic.Bool
	runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) >= 4 && args[0] == "fetch" && args[3] == longRelTip {
			baseSHARejected.Store(true)
			return nil, errors.New("git fetch: server does not allow request for unadvertised object")
		}
		if len(args) >= 5 && args[0] == "fetch" && args[2] == "--depth=50" && strings.HasPrefix(args[4], "refs/heads/release/long:") {
			baseSeedBoundedFetched.Store(true)
		}
		return origFetchFn(fctx, dir, args...)
	}
	if err := ensureBaseCommitAvailableWithRef(ctx, freshDir, longRelTip, "release/long"); err != nil {
		t.Fatalf("ensureBaseCommitAvailableWithRef(release/long) failed: %v", err)
	}
	if !baseSHARejected.Load() || !baseSeedBoundedFetched.Load() {
		t.Fatalf("expected base SHA rejection (%v) and isolated --depth=50 seed fetch (%v)", baseSHARejected.Load(), baseSeedBoundedFetched.Load())
	}
	afterMainCount, err := strconv.Atoi(runGitTest(t, freshDir, "rev-list", "--count", "HEAD"))
	if err != nil || afterMainCount < beforeMainCount {
		t.Fatalf("existing main shallow history shortened: before=%d after=%d (err=%v)", beforeMainCount, afterMainCount, err)
	}
	afterRelCount, err := strconv.Atoi(runGitTest(t, freshDir, "rev-list", "--count", longRelTip))
	if err != nil || afterRelCount != 50 {
		t.Fatalf("expected untracked release/long transfer bounded to 50 commits, got %d (err=%v)", afterRelCount, err)
	}

	// Verify ErrShallowHistoryUncertain is terminal (not retried as infra error)
	// once returned to worker after recovery fails or on unmanaged checkouts.
	if IsRetryableInfraError(fmt.Errorf("review_context failed closed: %w", search.ErrShallowHistoryUncertain)) {
		t.Fatalf("ErrShallowHistoryUncertain must not be classified as retryable infra error")
	}

	// Verify git shallow.lock contention is classified as retryable and preserved
	// through deepenManagedMirrorForMergeBase on a fresh shallow clone.
	lockShallowDir := filepath.Join(tmp, "managed-lock-contention")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", originURL, lockShallowDir)
	injectedLockErr := errors.New("git fetch: exit status 128: fatal: Unable to create '/tmp/repo/.git/shallow.lock': File exists.")
	var lockStubCalled atomic.Bool
	runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
		lockStubCalled.Store(true)
		return nil, injectedLockErr
	}
	_, lockErr := deepenManagedMirrorForMergeBase(ctx, lockShallowDir, 606, "release/1.0", targetTip, prHead)
	if !lockStubCalled.Load() || !errors.Is(lockErr, injectedLockErr) || !IsRetryableInfraError(lockErr) || errors.Is(lockErr, search.ErrShallowHistoryUncertain) {
		t.Fatalf("expected injected retryable shallow.lock error (stubCalled=%v), got: %v", lockStubCalled.Load(), lockErr)
	}

	// Verify timeout returned by runGitFetchFn aborts deepen immediately as a
	// retryable infra error without running named-ref fallback fetches.
	var fallbackCalledOnTimeout atomic.Bool
	runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "fetch" && args[4] == targetTip && args[5] == prHead {
			return nil, fmt.Errorf("git fetch: %w: signal: killed", context.DeadlineExceeded)
		}
		fallbackCalledOnTimeout.Store(true)
		return origFetchFn(fctx, dir, args...)
	}
	timeoutShallowDir := filepath.Join(tmp, "managed-timeout")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", originURL, timeoutShallowDir)
	_, timeoutErr := deepenManagedMirrorForMergeBase(ctx, timeoutShallowDir, 606, "release/1.0", targetTip, prHead)
	if !errors.Is(timeoutErr, context.DeadlineExceeded) || !IsRetryableInfraError(timeoutErr) {
		t.Fatalf("expected retryable context.DeadlineExceeded on deepen timeout, got: %v", timeoutErr)
	}
	if fallbackCalledOnTimeout.Load() {
		t.Fatalf("deepen ran named-ref fallback after fetch timeout")
	}
	runGitFetchFn = origFetchFn

	// Verify conclusive complete-history merge-base failure (unrelated histories)
	// wraps search.ErrConclusiveMergeBase and is NOT classified as retryable.
	orphanDir := filepath.Join(tmp, "orphan-conclusive")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatalf("mkdir orphan: %v", err)
	}
	runGitTest(t, orphanDir, "init")
	runGitTest(t, orphanDir, "config", "user.email", "test@example.com")
	runGitTest(t, orphanDir, "config", "user.name", "Test User")
	runGitTest(t, orphanDir, "checkout", "-b", "main")
	writeTestFile(t, filepath.Join(orphanDir, "a.txt"), "a\n")
	runGitTest(t, orphanDir, "add", "a.txt")
	runGitTest(t, orphanDir, "commit", "-m", "a")
	shaA := runGitTest(t, orphanDir, "rev-parse", "HEAD")
	runGitTest(t, orphanDir, "checkout", "--orphan", "other")
	runGitTest(t, orphanDir, "rm", "-rf", ".")
	writeTestFile(t, filepath.Join(orphanDir, "b.txt"), "b\n")
	runGitTest(t, orphanDir, "add", "b.txt")
	runGitTest(t, orphanDir, "commit", "-m", "b")
	shaB := runGitTest(t, orphanDir, "rev-parse", "HEAD")
	_, conclusiveErr := search.ResolveUniqueMergeBase(ctx, orphanDir, shaA, shaB)
	if !errors.Is(conclusiveErr, search.ErrConclusiveMergeBase) {
		t.Fatalf("expected search.ErrConclusiveMergeBase on unrelated complete histories, got: %v", conclusiveErr)
	}
	if IsRetryableInfraError(conclusiveErr) {
		t.Fatalf("conclusive merge-base error must not be classified as retryable: %v", conclusiveErr)
	}

	// Verify normalizeGitBranchRef rejects invalid path components and refspec/flag injection.
	for _, bad := range []string{"", "@", "-flag", ".hidden", "release/.1", "foo.lock/bar", "a:b", "a..b", "a//b", "a/b/", "a."} {
		if got, ok := normalizeGitBranchRef(bad); ok {
			t.Fatalf("normalizeGitBranchRef(%q) = (%q, true), want false", bad, got)
		}
	}
	if got, ok := normalizeGitBranchRef("refs/heads/release/1.0"); !ok || got != "refs/heads/release/1.0" {
		t.Fatalf("normalizeGitBranchRef(refs/heads/release/1.0) = (%q, %v), want (refs/heads/release/1.0, true)", got, ok)
	}

	// Verify BaseRef is persisted in ReviewRecord across store reload and retry claims.
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	out1, err := st.TryClaim("tree-db/demo", 606, prHead, ClaimOptions{
		BaseSHA: targetTip,
		BaseRef: "release/1.0",
		Mode:    config.AutoReviewModeShadow,
	})
	if err != nil || !out1.Claimed || out1.Record.BaseRef != "release/1.0" {
		t.Fatalf("initial TryClaim BaseRef=%q claimed=%v err=%v", out1.Record.BaseRef, out1.Claimed, err)
	}
	if _, err := st.MarkResult(out1.Record.ID, ResultUpdate{
		ExpectedClaimToken: out1.Record.ClaimToken,
		Status:             StatusFailed,
		Error:              "transient",
		RetryCount:         1,
		RetryAfter:         time.Now().UTC().Add(-time.Second).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult: %v", err)
	}
	gotRec, ok, err := st.Get(out1.Record.ID)
	if err != nil || !ok || gotRec.BaseRef != "release/1.0" {
		t.Fatalf("Get persisted BaseRef=%q ok=%v err=%v", gotRec.BaseRef, ok, err)
	}
	out2, err := st.TryClaim("tree-db/demo", 606, prHead, ClaimOptions{
		BaseSHA:          targetTip,
		AllowRetryFailed: true,
		Mode:             config.AutoReviewModeShadow,
	})
	if err != nil || !out2.Claimed || out2.Record.BaseRef != "release/1.0" {
		t.Fatalf("retry TryClaim dropped BaseRef=%q claimed=%v err=%v", out2.Record.BaseRef, out2.Claimed, err)
	}
	// When BaseSHA changes on a subsequent retry without BaseRef, TryClaim must NOT
	// inherit the stale branch from the previous pinned BaseSHA.
	if _, err := st.MarkResult(out2.Record.ID, ResultUpdate{
		ExpectedClaimToken: out2.Record.ClaimToken,
		Status:             StatusFailed,
		Error:              "transient-2",
		RetryCount:         2,
		RetryAfter:         time.Now().UTC().Add(-time.Second).Unix(),
	}); err != nil {
		t.Fatalf("MarkResult 2: %v", err)
	}
	out3, err := st.TryClaim("tree-db/demo", 606, prHead, ClaimOptions{
		BaseSHA:          m0,
		AllowRetryFailed: true,
		Mode:             config.AutoReviewModeShadow,
	})
	if err != nil || !out3.Claimed || out3.Record.BaseRef != "" {
		t.Fatalf("retry TryClaim with changed BaseSHA inherited stale BaseRef=%q (claimed=%v err=%v)", out3.Record.BaseRef, out3.Claimed, err)
	}

	// Verify seedBoundedTargetBranchIntoShallowRepo resolves mirror-local relative
	// include.path AND gitdir-conditional includeIf config in the mirror's context
	// without placing credential-bearing URLs on command-line argv.
	authDir := filepath.Join(tmp, "managed-auth-config")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", longOriginURL, authDir)
	const fakeCredURL = "https://ghs_secret_token_do_not_leak@example.invalid/tree-db/demo.git"
	// Relative include.path supplies remote.origin.url, while gitdir-conditional
	// includeIf rewrites it to longOriginURL; both MUST resolve in authDir's
	// context for the isolated bare seed fetch to succeed.
	runGitTest(t, authDir, "config", "--local", "--unset-all", "remote.origin.url")
	if err := os.WriteFile(filepath.Join(authDir, ".git", "rel_auth.inc"), []byte(
		fmt.Sprintf("[remote \"origin\"]\n\turl = %s\n", fakeCredURL),
	), 0o600); err != nil {
		t.Fatalf("write rel_auth.inc: %v", err)
	}
	condIncPath := filepath.Join(tmp, "cond_auth.inc")
	if err := os.WriteFile(condIncPath, []byte(
		fmt.Sprintf("[url %q]\n\tinsteadOf = %s\n", longOriginURL, fakeCredURL),
	), 0o600); err != nil {
		t.Fatalf("write cond_auth.inc: %v", err)
	}
	runGitTest(t, authDir, "config", "--local", "include.path", "rel_auth.inc")
	realAuthDir, err := filepath.EvalSymlinks(authDir)
	if err != nil {
		realAuthDir = authDir
	}
	gitdirPattern := filepath.ToSlash(realAuthDir) + "/"
	runGitTest(t, authDir, "config", "--local", "includeIf.gitdir:"+gitdirPattern+".path", condIncPath)
	var sawOriginArg atomic.Bool
	var sawSecretInArg atomic.Bool
	runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
		for _, a := range args {
			if strings.Contains(a, "ghs_secret_token_do_not_leak") {
				sawSecretInArg.Store(true)
			}
		}
		if len(args) >= 5 && args[0] == "fetch" && args[2] == "--depth=50" && args[3] == "origin" && strings.HasPrefix(args[4], "refs/heads/release/long:") {
			sawOriginArg.Store(true)
		}
		return origFetchFn(fctx, dir, args...)
	}
	if err := seedBoundedTargetBranchIntoShallowRepo(ctx, authDir, "refs/heads/release/long", 50); err != nil {
		t.Fatalf("seedBoundedTargetBranchIntoShallowRepo with relative+gitdir includes failed: %v", err)
	}
	if !sawOriginArg.Load() || sawSecretInArg.Load() {
		t.Fatalf("seed fetch must use named remote origin without leaking URL credentials (sawOrigin=%v sawSecret=%v)", sawOriginArg.Load(), sawSecretInArg.Load())
	}

	// Verify inherited multi-valued http.extraHeader from GIT_CONFIG_GLOBAL is
	// applied ONLY ONCE (not duplicated across seed config + global config)
	// during seedBoundedRefsIntoShallowRepo.
	var authHeaderCount atomic.Int32
	srvHdr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaderCount.Store(int32(len(r.Header.Values("X-Test-Auth"))))
		http.Error(w, "stop", http.StatusNotFound)
	}))
	defer srvHdr.Close()
	globalCfgPath := filepath.Join(tmp, "global.gitconfig")
	if err := os.WriteFile(globalCfgPath, []byte("[http]\n\textraHeader = X-Test-Auth: token-once\n"), 0o600); err != nil {
		t.Fatalf("write global.gitconfig: %v", err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfgPath)
	hdrDir := filepath.Join(tmp, "managed-hdr-dedup")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", originURL, hdrDir)
	runGitTest(t, hdrDir, "remote", "set-url", "origin", srvHdr.URL+"/repo.git")
	runGitTest(t, hdrDir, "config", "--local", "protocol.http.allow", "always")
	runGitFetchFn = origFetchFn
	_ = seedBoundedRefsIntoShallowRepo(ctx, hdrDir, 50, "refs/heads/main")
	if got := authHeaderCount.Load(); got != 1 {
		t.Fatalf("expected X-Test-Auth header exactly once in seed fetch, got %d", got)
	}

	// Verify fallback deepen issues a single combined bounded --depth=N seed
	// fetch per step (target branch + PR ref together) instead of unbounded
	// --deepen or two separate fetches.
	comboDir := filepath.Join(tmp, "managed-combined-deepen")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", originURL, comboDir)
	runGitTest(t, comboDir, "fetch", "--no-tags", "--depth=1", "origin", "refs/pull/606/head:refs/treedb-pr/606")
	runGitTest(t, comboDir, "fetch", "--no-tags", "--depth=1", "origin", "refs/heads/release/1.0")
	var combinedSeedCalls atomic.Int32
	var separateSeedCalls atomic.Int32
	runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "fetch" && args[4] == targetTip && args[5] == prHead {
			return nil, errors.New("git fetch: exit status 128: error: Server does not allow request for unadvertised object")
		}
		if len(args) >= 5 && args[0] == "fetch" && strings.HasPrefix(args[2], "--depth=") {
			if len(args) == 6 && args[3] == "origin" && strings.HasPrefix(args[4], "refs/heads/release/1.0:") && strings.HasPrefix(args[5], "refs/pull/606/head:") {
				combinedSeedCalls.Add(1)
			} else {
				separateSeedCalls.Add(1)
			}
		}
		return origFetchFn(fctx, dir, args...)
	}
	mbCombo, err := deepenManagedMirrorForMergeBase(ctx, comboDir, 606, "release/1.0", targetTip, prHead)
	if err != nil {
		t.Fatalf("deepenManagedMirrorForMergeBase combined fallback failed: %v", err)
	}
	if mbCombo != m0 {
		t.Fatalf("deepenManagedMirrorForMergeBase combined merge-base = %s, want %s", mbCombo, m0)
	}
	if combinedSeedCalls.Load() != 1 || separateSeedCalls.Load() != 0 {
		t.Fatalf("expected 1 combined bounded seed fetch and 0 separate fetches, got combined=%d separate=%d", combinedSeedCalls.Load(), separateSeedCalls.Load())
	}

	// Verify missing-ref fallback in combined bounded seed fetch:
	// (a) missing refs/pull/606/head still fetches surviving refs/heads/release/1.0
	//     (not short-circuited by IsRetryableInfraError);
	// (b) missing refs/heads/release/1.0 still fetches surviving refs/pull/606/head.
	for _, tc := range []struct {
		name          string
		missingRef    string
		wantSurviving string
		prDepth       string
		targetDepth   string
	}{
		{"missing_pr_ref", "refs/pull/606/head", "refs/heads/release/1.0", "--depth=2", "--depth=1"},
		{"missing_target_ref", "refs/heads/release/1.0", "refs/pull/606/head", "--depth=1", "--depth=6"},
	} {
		survDir := filepath.Join(tmp, "managed-surviving-"+tc.name)
		runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", originURL, survDir)
		runGitTest(t, survDir, "fetch", "--no-tags", tc.prDepth, "origin", "refs/pull/606/head:refs/treedb-pr/606")
		runGitTest(t, survDir, "fetch", "--no-tags", tc.targetDepth, "origin", "refs/heads/release/1.0")
		var survivingCalls atomic.Int32
		runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
			if len(args) >= 6 && args[0] == "fetch" && args[4] == targetTip && args[5] == prHead {
				return nil, errors.New("git fetch: exit status 128: error: Server does not allow request for unadvertised object")
			}
			if len(args) == 6 && args[0] == "fetch" && strings.HasPrefix(args[2], "--depth=") && strings.HasPrefix(args[4], "refs/heads/release/1.0:") && strings.HasPrefix(args[5], "refs/pull/606/head:") {
				return nil, fmt.Errorf("git fetch --no-tags %s origin %s %s: exit status 128: fatal: couldn't find remote ref %s:refs/heads/seed-1", args[2], args[4], args[5], tc.missingRef)
			}
			if len(args) == 5 && args[0] == "fetch" && strings.HasPrefix(args[2], "--depth=") && strings.HasPrefix(args[4], tc.wantSurviving+":") {
				survivingCalls.Add(1)
			}
			return origFetchFn(fctx, dir, args...)
		}
		mbSurv, err := deepenManagedMirrorForMergeBase(ctx, survDir, 606, "release/1.0", targetTip, prHead)
		if err != nil {
			t.Fatalf("%s: deepenManagedMirrorForMergeBase failed: %v", tc.name, err)
		}
		if mbSurv != m0 {
			t.Fatalf("%s: merge-base = %s, want %s", tc.name, mbSurv, m0)
		}
		if survivingCalls.Load() < 1 {
			t.Fatalf("%s: expected surviving ref %s to be fetched via bounded seed, got calls=%d", tc.name, tc.wantSurviving, survivingCalls.Load())
		}
	}

	// Verify missing refs/pull/606/head stays retryable when target-only fetch
	// succeeds but leaves PR side shallow (ErrShallowHistoryUncertain).
	// Use a separate PR branch with a PR-only intermediate commit (prMid) so
	// fetching release/1.0 alone genuinely cannot supply prHead's parent.
	runGitTest(t, workDir, "checkout", "-b", "pr-deep", prHead)
	writeTestFile(t, filepath.Join(workDir, "pr_mid.txt"), "mid\n")
	runGitTest(t, workDir, "add", "pr_mid.txt")
	runGitTest(t, workDir, "commit", "-m", "pr-mid")
	writeTestFile(t, filepath.Join(workDir, "pr_tip.txt"), "tip\n")
	runGitTest(t, workDir, "add", "pr_tip.txt")
	runGitTest(t, workDir, "commit", "-m", "pr-tip")
	prDeepHead := strings.TrimSpace(runGitTest(t, workDir, "rev-parse", "HEAD"))
	runGitTest(t, workDir, "push", originDir, "HEAD:refs/pull/607/head")

	prShallowDir := filepath.Join(tmp, "managed-missing-pr-retryable")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", originURL, prShallowDir)
	runGitTest(t, prShallowDir, "fetch", "--no-tags", "--depth=1", "origin", "refs/pull/607/head:refs/treedb-pr/607")
	runGitTest(t, prShallowDir, "fetch", "--no-tags", "--depth=1", "origin", "refs/heads/release/1.0")
	runGitFetchFn = func(fctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "fetch" && args[4] == targetTip && args[5] == prDeepHead {
			return nil, errors.New("git fetch: exit status 128: error: Server does not allow request for unadvertised object")
		}
		if len(args) == 6 && args[0] == "fetch" && strings.HasPrefix(args[2], "--depth=") && strings.HasPrefix(args[4], "refs/heads/release/1.0:") && strings.HasPrefix(args[5], "refs/pull/607/head:") {
			return nil, fmt.Errorf("git fetch --no-tags %s origin %s %s: exit status 128: fatal: couldn't find remote ref refs/pull/607/head:refs/heads/seed-1", args[2], args[4], args[5])
		}
		return origFetchFn(fctx, dir, args...)
	}
	if _, err := deepenManagedMirrorForMergeBase(ctx, prShallowDir, 607, "release/1.0", targetTip, prDeepHead); err == nil || !IsRetryableInfraError(err) {
		t.Fatalf("missing PR ref leaving shallow history must return retryable error, got: %v", err)
	}
	runGitFetchFn = origFetchFn
}

func TestSeedBoundedRefs_GitConfigUnsetFileProtocolAndRelativeCWD(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	runGitTest(t, tmp, "init", "--bare", originDir)
	runGitTest(t, tmp, "init", "-b", "main", workDir)
	runGitTest(t, workDir, "config", "user.name", "Test")
	runGitTest(t, workDir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(workDir, "f.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workDir, "add", "f.txt")
	runGitTest(t, workDir, "commit", "-m", "c1")
	c1 := strings.TrimSpace(runGitTest(t, workDir, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(workDir, "f.txt"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workDir, "commit", "-am", "c2")
	if err := os.WriteFile(filepath.Join(workDir, "f.txt"), []byte("3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workDir, "commit", "-am", "c3")
	runGitTest(t, workDir, "push", originDir, "refs/heads/main:refs/heads/main")

	// 1. GIT_CONFIG pointing to a separate file must NOT override origin URL
	//    in copyGitConfigForBareSeed (git fetch ignores GIT_CONFIG).
	t.Run("git_config_unset", func(t *testing.T) {
		altCfg := filepath.Join(tmp, "alt.gitconfig")
		if err := os.WriteFile(altCfg, []byte("[remote \"origin\"]\n\turl = https://wrong.invalid/repo.git\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG", altCfg)
		mirrorDir := filepath.Join(tmp, "mirror")
		runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", "file://"+filepath.ToSlash(originDir), mirrorDir)
		if err := seedBoundedRefsIntoShallowRepo(ctx, mirrorDir, 10, "refs/heads/main"); err != nil {
			t.Fatalf("seedBoundedRefsIntoShallowRepo failed with GIT_CONFIG set: %v", err)
		}
		if _, err := runGitCommand(ctx, mirrorDir, "cat-file", "-e", c1+"^{commit}"); err != nil {
			t.Fatalf("expected c1=%s imported after seed with GIT_CONFIG set: %v", c1, err)
		}
	})

	// 2. Local seed import succeeds even when protocol.file.allow=never is set
	//    on the destination mirror.
	noFileDir := filepath.Join(tmp, "mirror-no-file")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", "file://"+filepath.ToSlash(originDir), noFileDir)
	runGitTest(t, noFileDir, "config", "--local", "protocol.file.allow", "never")
	seedDir := filepath.Join(tmp, "seed-src.git")
	runGitTest(t, tmp, "init", "--bare", seedDir)
	runGitTest(t, seedDir, "fetch", "--no-tags", "--depth=10", "file://"+filepath.ToSlash(originDir), "refs/heads/main:refs/heads/seed-0")
	if err := importSeedObjectsIntoRepo(ctx, seedDir, noFileDir, []string{"refs/heads/seed-0"}); err != nil {
		t.Fatalf("importSeedObjectsIntoRepo must succeed when protocol.file.allow=never: %v", err)
	}
	if _, err := runGitCommand(ctx, noFileDir, "cat-file", "-e", c1+"^{commit}"); err != nil {
		t.Fatalf("expected c1=%s imported with protocol.file.allow=never: %v", c1, err)
	}
	runGitTest(t, noFileDir, "fsck", "--connectivity-only")

	// 2b. Existing shallow.lock causes importSeedObjectsIntoRepo to fail
	//     with a retryable lock-contention error without clobbering shallow.
	lockPath := resolveGitShallowFilePath(ctx, noFileDir) + ".lock"
	if err := os.WriteFile(lockPath, []byte("busy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := importSeedObjectsIntoRepo(ctx, seedDir, noFileDir, []string{"refs/heads/seed-0"}); err == nil || !IsRetryableInfraError(err) {
		t.Fatalf("expected retryable shallow.lock contention error, got: %v", err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}

	// 2c. Existing destination shallow marker is cleared when a seed supplies
	//     its missing parent via another ref even if the child isn't in seed.
	c2 := strings.TrimSpace(runGitTest(t, workDir, "rev-parse", "HEAD~1"))
	c3 := strings.TrimSpace(runGitTest(t, workDir, "rev-parse", "HEAD"))
	runGitTest(t, workDir, "checkout", "-b", "side", c2)
	if err := os.WriteFile(filepath.Join(workDir, "s.txt"), []byte("side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, workDir, "add", "s.txt")
	runGitTest(t, workDir, "commit", "-m", "side1")
	runGitTest(t, workDir, "push", originDir, "refs/heads/side:refs/heads/side")

	overlapSeed := filepath.Join(tmp, "seed-overlap.git")
	runGitTest(t, tmp, "init", "--bare", overlapSeed)
	// Seed contains c1 and c2 via side branch, NOT c3.
	runGitTest(t, overlapSeed, "fetch", "--no-tags", "--depth=10", "file://"+filepath.ToSlash(originDir), "refs/heads/side:refs/heads/seed-0")
	// noFileDir still has c3 as a shallow marker? Wait: re-clone fresh depth=1 mirror at c3.
	overlapMirror := filepath.Join(tmp, "mirror-overlap")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", "file://"+filepath.ToSlash(originDir), overlapMirror)
	if err := importSeedObjectsIntoRepo(ctx, overlapSeed, overlapMirror, []string{"refs/heads/seed-0"}); err != nil {
		t.Fatalf("overlap import failed: %v", err)
	}
	if _, err := runGitCommand(ctx, overlapMirror, "merge-base", "--is-ancestor", c1, c3); err != nil {
		t.Fatalf("expected c3 (%s) shallow marker cleared so c1 (%s) is its ancestor: %v", c3, c1, err)
	}

	// 3. Relative working-directory context is preserved for the real git
	//    origin seed fetch subprocess (e.g. core.sshCommand reading ./key).
	cwdDir := filepath.Join(tmp, "mirror-rel-cwd")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", "file://"+filepath.ToSlash(originDir), cwdDir)
	if err := os.WriteFile(filepath.Join(cwdDir, "rel_marker"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, cwdDir, "remote", "set-url", "origin", "ssh://example.invalid/repo.git")
	runGitTest(t, cwdDir, "config", "--local", "core.sshCommand", "sh -c 'if [ -f ./rel_marker ]; then echo REL_MARKER_FOUND >&2; else echo REL_MARKER_MISSING >&2; fi; exit 1'")
	err := seedBoundedRefsIntoShallowRepo(ctx, cwdDir, 10, "refs/heads/main")
	if err == nil || !strings.Contains(err.Error(), "REL_MARKER_FOUND") {
		t.Fatalf("expected seed origin fetch subprocess to run with mirror CWD (REL_MARKER_FOUND), got: %v", err)
	}
}

func TestImportSeedObjects_CrashRecoveryAndUnshallowRecheck(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	originDir := filepath.Join(tmp, "origin.git")
	workDir := filepath.Join(tmp, "work")
	runGitTest(t, tmp, "init", "--bare", originDir)
	runGitTest(t, tmp, "init", workDir)
	runGitTest(t, workDir, "config", "user.email", "test@example.com")
	runGitTest(t, workDir, "config", "user.name", "Test User")
	runGitTest(t, workDir, "checkout", "-b", "main")
	for i := 0; i < 4; i++ {
		f := filepath.Join(workDir, fmt.Sprintf("f%d.txt", i))
		if err := os.WriteFile(f, []byte(fmt.Sprintf("v%d\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, workDir, "add", f)
		runGitTest(t, workDir, "commit", "-m", fmt.Sprintf("c%d", i))
	}
	runGitTest(t, workDir, "push", originDir, "refs/heads/main:refs/heads/main")
	c0 := strings.TrimSpace(runGitTest(t, workDir, "rev-parse", "HEAD~3"))
	c3 := strings.TrimSpace(runGitTest(t, workDir, "rev-parse", "HEAD"))

	// 1. Crash recovery removes dead-owner shallow.lock + journal and drops
	//    absent commit markers while preserving valid installed markers.
	mirrorDir := filepath.Join(tmp, "mirror-recover")
	runGitTest(t, tmp, "clone", "--depth=1", "--single-branch", "--branch", "main", "file://"+filepath.ToSlash(originDir), mirrorDir)
	shallowPath := resolveGitShallowFilePath(ctx, mirrorDir)
	lockPath := shallowPath + ".lock"
	journalPath := seedImportJournalPath(shallowPath)
	absentSHA := strings.Repeat("d", 40)
	if err := os.WriteFile(shallowPath, []byte(c3+"\n"+absentSHA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeSeedImportJournal(journalPath, seedImportJournal{
		pid:          999999,
		prevExisted:  true,
		prevShallow:  []string{c3},
		preShallow:   []string{c3, absentSHA},
		startedAtSec: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	seedDir := filepath.Join(tmp, "seed.git")
	runGitTest(t, tmp, "init", "--bare", seedDir)
	runGitTest(t, seedDir, "fetch", "--no-tags", "--depth=10", "file://"+filepath.ToSlash(originDir), "refs/heads/main:refs/heads/seed-0")

	if err := importSeedObjectsIntoRepo(ctx, seedDir, mirrorDir, []string{"refs/heads/seed-0"}); err != nil {
		t.Fatalf("expected crash recovery + import to succeed, got: %v", err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale lock removed, stat err=%v", err)
	}
	if _, err := os.Stat(journalPath); !os.IsNotExist(err) {
		t.Fatalf("expected recovery journal removed, stat err=%v", err)
	}
	if _, err := runGitCommand(ctx, mirrorDir, "cat-file", "-e", c0+"^{commit}"); err != nil {
		t.Fatalf("expected c0 imported after crash recovery: %v", err)
	}
	runGitTest(t, mirrorDir, "fsck", "--connectivity-only")

	// 2. Concurrent unshallow recheck under shallow.lock refuses to recreate
	//    shallow metadata when requireShallow=true.
	completeDir := filepath.Join(tmp, "complete-mirror")
	runGitTest(t, tmp, "clone", "--single-branch", "--branch", "main", "file://"+filepath.ToSlash(originDir), completeDir)
	err := importSeedObjectsIntoRepoOpts(ctx, seedDir, completeDir, []string{"refs/heads/seed-0"}, true)
	if !errors.Is(err, errRepoNoLongerShallow) {
		t.Fatalf("expected errRepoNoLongerShallow on complete repo, got: %v", err)
	}
	if _, statErr := os.Stat(resolveGitShallowFilePath(ctx, completeDir)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no shallow file created on complete repo, stat err=%v", statErr)
	}
}

func TestBuildSeedPackInput_ExcludesExistingObjects(t *testing.T) {
	c1 := strings.Repeat("1", 40)
	c2 := strings.Repeat("2", 40)
	c3 := strings.Repeat("3", 40)
	seedCommits := map[string]struct{}{c1: {}, c2: {}, c3: {}}
	parents := map[string][]string{
		c3: {c2},
		c2: {c1},
		c1: {},
	}

	// Partial overlap: c1 and c2 present, c3 missing -> exclude only frontier ^c2.
	fullPartial := computeFullSeedAncestry(seedCommits, parents, map[string]bool{c1: true, c2: true, c3: false})
	in, need := buildSeedPackInput([]string{"refs/heads/seed-0"}, seedCommits, parents, fullPartial)
	if !need {
		t.Fatal("expected needPack=true for partial overlap")
	}
	if !strings.Contains(in, "^"+c2+"\n") || strings.Contains(in, "^"+c1+"\n") {
		t.Fatalf("expected only frontier exclusion ^%s, got:\n%s", c2, in)
	}

	// Shallow gap: c3 present as boundary, c2 missing, c1 present -> c3 is NOT full.
	fullGap := computeFullSeedAncestry(seedCommits, parents, map[string]bool{c1: true, c2: false, c3: true})
	if fullGap[c3] {
		t.Fatal("expected c3 to be incomplete when its seed parent c2 is missing in repo")
	}
	inGap, needGap := buildSeedPackInput([]string{"refs/heads/seed-0"}, seedCommits, parents, fullGap)
	if !needGap || strings.Contains(inGap, "^"+c3) || !strings.Contains(inGap, "^"+c1+"\n") {
		t.Fatalf("unexpected pack input for shallow gap:\n%s", inGap)
	}

	// Full overlap: all seed commits present -> skip packing completely.
	fullAll := computeFullSeedAncestry(seedCommits, parents, map[string]bool{c1: true, c2: true, c3: true})
	if _, needAll := buildSeedPackInput([]string{"refs/heads/seed-0"}, seedCommits, parents, fullAll); needAll {
		t.Fatal("expected needPack=false when all seed commits already exist")
	}
}

func TestSeedBoundedRefs_TempStorageQuota(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	mirrorDir := filepath.Join(tmp, "mirror")
	runGitTest(t, tmp, "init", "--bare", mirrorDir)
	runGitTest(t, mirrorDir, "remote", "add", "origin", "https://example.invalid/repo.git")

	prevBudget := maxSeedTempBytes
	prevPoll := seedTempQuotaPollInterval
	prevFetch := runGitFetchFn
	defer func() {
		maxSeedTempBytes = prevBudget
		seedTempQuotaPollInterval = prevPoll
		runGitFetchFn = prevFetch
	}()
	maxSeedTempBytes = 1024
	seedTempQuotaPollInterval = 10 * time.Millisecond
	runGitFetchFn = func(fetchCtx context.Context, _ string, _ ...string) ([]byte, error) {
		seedDir := isolatedSeedGitDir(fetchCtx)
		if seedDir == "" {
			t.Error("missing seedDir in context")
			return nil, errors.New("missing seedDir")
		}
		if err := os.WriteFile(filepath.Join(seedDir, "big.pack"), bytes.Repeat([]byte("x"), 4096), 0o600); err != nil {
			return nil, err
		}
		select {
		case <-fetchCtx.Done():
			return nil, fetchCtx.Err()
		case <-time.After(250 * time.Millisecond):
			return nil, nil
		}
	}

	err := seedBoundedRefsIntoShallowRepo(ctx, mirrorDir, 1, "refs/heads/main")
	if !errors.Is(err, errSeedQuotaExceeded) {
		t.Fatalf("expected errSeedQuotaExceeded, got: %v", err)
	}
	if IsRetryableInfraError(err) {
		t.Fatalf("expected quota error not to be retryable, got: %v", err)
	}
}

func TestTryRecoverInterruptedSeedImport_SerializedAndChecksLockIdentity(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	runGitTest(t, tmp, "init", repoDir)
	shallowPath := resolveGitShallowFilePath(ctx, repoDir)
	lockPath := shallowPath + ".lock"
	journalPath := seedImportJournalPath(shallowPath)
	recoverLockPath := journalPath + ".recover.lock"

	absentSHA := strings.Repeat("e", 40)
	if err := os.WriteFile(shallowPath, []byte(absentSHA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte("owner"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeSeedImportJournal(journalPath, seedImportJournal{
		pid:          999999,
		prevExisted:  true,
		prevShallow:  []string{absentSHA},
		preShallow:   []string{absentSHA},
		startedAtSec: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Held recovery flock serializes concurrent recoverers -> returns false without touching state.
	unlockHeld, acquired, lErr := tryLockSeedRecovery(recoverLockPath)
	if lErr != nil || !acquired {
		t.Fatalf("expected test to acquire recovery lock, acquired=%v err=%v", acquired, lErr)
	}
	recovered, err := tryRecoverInterruptedSeedImport(ctx, repoDir, shallowPath, lockPath)
	if err != nil || recovered {
		unlockHeld()
		t.Fatalf("expected recovery skipped while recover.lock held, got recovered=%v err=%v", recovered, err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		unlockHeld()
		t.Fatalf("expected shallow.lock preserved while recover.lock held, err=%v", err)
	}
	if _, err := os.Stat(journalPath); err != nil {
		unlockHeld()
		t.Fatalf("expected journal preserved while recover.lock held, err=%v", err)
	}
	unlockHeld()

	// 2. Once recover.lock is released, recovery succeeds and removes journal and stale lock.
	//    The .recover.lock inode is intentionally retained for flock stability.
	recovered, err = tryRecoverInterruptedSeedImport(ctx, repoDir, shallowPath, lockPath)
	if err != nil || !recovered {
		t.Fatalf("expected recovery to succeed, got recovered=%v err=%v", recovered, err)
	}
	for _, p := range []string{journalPath, lockPath} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Fatalf("expected %s removed after recovery, stat err=%v", p, statErr)
		}
	}
}
