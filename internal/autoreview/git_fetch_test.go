package autoreview

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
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
