package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func countGoroutinesContaining(substr string) int {
	var buf bytes.Buffer
	if p := pprof.Lookup("goroutine"); p != nil {
		_ = p.WriteTo(&buf, 1)
	}
	count := 0
	for _, block := range strings.Split(buf.String(), "\n\n") {
		if !strings.Contains(block, substr) {
			continue
		}
		// pprof debug=1 group header format: "<count> @ 0x..."
		line := strings.TrimSpace(strings.SplitN(block, "\n", 2)[0])
		var n int
		if _, err := fmt.Sscanf(line, "%d @", &n); err == nil && n > 0 {
			count += n
		} else {
			count++
		}
	}
	return count
}

func TestMultiDaemon_FleetSchedulerGoroutineBoundAndLanes(t *testing.T) {
	tmp := t.TempDir()
	const repoCount = 12
	items := make([]config.NamedRepoConfig, 0, repoCount)
	for i := 0; i < repoCount; i++ {
		name := fmt.Sprintf("fleet/repo-%02d", i)
		slug := fmt.Sprintf("repo-%02d", i)
		repoDir := filepath.Join(tmp, "mirrors", slug)
		m3InitGitRepo(t, repoDir)
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatalf("DefaultConfig(%s): %v", name, err)
		}
		cfg.DataDir = filepath.Join(tmp, "data", slug+"-db")
		cfg.GitHubRepo = name
		cfg.DisableGitHub = false
		cfg.DisableWatch = true
		cfg.MaintainInterval = 0
		cfg.GitPollInterval = 30 * time.Second
		cfg.GitHubPollInterval = 30 * time.Second
		items = append(items, config.NamedRepoConfig{
			Name:   name,
			Config: cfg,
			Pinned: true,
		})
	}

	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
		AllowRepoAdmin:  true,
	}
	sockPath := config.DefaultSocketPath(tmp, "fleet-sched.sock", "fleet-sched")
	md, err := NewMultiWithRegistry(regPath, reg, items, sockPath, "", Options{
		GitHubClient:             &ingest.GitHubClient{Token: "test-token"},
		Logf:                     func(string, ...any) {},
		GitPollSem:               make(chan struct{}, 2),
		GitHubPollSem:            make(chan struct{}, 2),
		DisablePollStartupJitter: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	startupPolls := make([]atomic.Int32, repoCount)
	repos := md.Repos()
	for i, mr := range repos {
		idx := i
		mr.Daemon.pollGitFn = func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
			startupPolls[idx].Add(1)
			return &ingest.GitPullResult{}, nil, nil, nil
		}
		mr.Daemon.syncGitHubFn = func(_ context.Context, _ *store.Store, _ *ingest.GitHubClient, _ bool, _ ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
			return ingest.GitHubSyncStats{}, nil
		}
	}

	// Wire repo 0 for store-reopen verification and repo 1 for doc-retry verification.
	reopenRepo := repos[0]
	reopenRepo.Daemon.reopenCooldown = 20 * time.Millisecond
	var reopenCalls atomic.Int32
	reopenRepo.Daemon.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
		reopenCalls.Add(1)
		return store.Open(cfg, ro)
	}

	docRetryRepo := repos[1]
	docRetryRepo.Daemon.docRetryMinDelay = 15 * time.Millisecond
	var docRetryCalls atomic.Int32
	docRetryRepo.Daemon.syncRepoFn = func(_ context.Context, _ *store.Store, _ ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		docRetryCalls.Add(1)
		return ingest.RepoSyncStats{}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := md.StartBackgroundSync(ctx)

	// Wait until all 12 repos finish their startup git poll so transient worker
	// goroutines have drained to idle.
	m3WaitUntil(t, 5*time.Second, "all 12 repos finish startup git poll", func() bool {
		for i := range startupPolls {
			if startupPolls[i].Load() < 1 {
				return false
			}
		}
		return true
	})

	// Give the final worker goroutine a moment to exit.
	m3WaitUntil(t, 2*time.Second, "fleet scheduler settles with 0 per-repo loop goroutines", func() bool {
		return countGoroutinesContaining("runGitPoller") == 0 &&
			countGoroutinesContaining("runGitHubPoller") == 0 &&
			countGoroutinesContaining("runStoreReopenLoop") == 0 &&
			countGoroutinesContaining("runDocRetryLoop") == 0 &&
			countGoroutinesContaining("runFleetScheduler") == 1
	})

	for _, legacy := range []string{"runGitPoller", "runGitHubPoller", "runStoreReopenLoop", "runDocRetryLoop"} {
		if got := countGoroutinesContaining(legacy); got != 0 {
			t.Fatalf("expected 0 %s goroutines across %d MultiDaemon repos, got %d", legacy, repoCount, got)
		}
	}
	if got := countGoroutinesContaining("runFleetScheduler"); got != 1 {
		t.Fatalf("expected exactly 1 runFleetScheduler goroutine across %d repos, got %d", repoCount, got)
	}

	// Verify status flags remain accurate under fleet scheduling.
	if st := repos[0].Daemon.Status(); st.Daemon == nil || !st.Daemon.GitPolling || !st.Daemon.GitHubPolling {
		t.Fatalf("expected GitPolling=true and GitHubPolling=true on fleet-managed repo, got %+v", st.Daemon)
	}

	// Exercise store-reopen lane via fleetScheduler.
	reopenRepo.Daemon.syncRepoFn = func(_ context.Context, _ *store.Store, _ ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		return ingest.RepoSyncStats{}, errors.New("collectionwal: recovery required; reopen required")
	}
	reopenRepo.Daemon.storeNeedsReopen.Store(true)
	reopenRepo.Daemon.notifyStoreReopenPending()
	m3WaitUntil(t, 2*time.Second, "fleetScheduler recovers pending store reopen", func() bool {
		return reopenCalls.Load() >= 1 && !reopenRepo.Daemon.storeNeedsReopen.Load()
	})

	// Exercise incomplete PDF doc-retry lane via fleetScheduler.
	docRetryRepo.Daemon.notePartialSync(time.Now().Unix())
	m3WaitUntil(t, 2*time.Second, "fleetScheduler executes scheduled doc retry", func() bool {
		return docRetryCalls.Load() >= 1
	})

	// Exercise dynamic RegisterRepo + RemoveRepo lifecycle without spawning
	// per-repo ticker goroutines.
	dynDir := filepath.Join(tmp, "mirrors", "fleet__dynamic")
	m3InitGitRepo(t, dynDir)
	if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:             "fleet/dynamic",
		Path:             dynDir,
		Pinned:           false,
		SkipSnapshotPull: true,
		WaitLexicalSec:   5,
	}); err != nil {
		t.Fatalf("RegisterRepo(fleet/dynamic): %v", err)
	}
	for _, legacy := range []string{"runGitPoller", "runGitHubPoller", "runStoreReopenLoop", "runDocRetryLoop"} {
		if got := countGoroutinesContaining(legacy); got != 0 {
			t.Fatalf("after dynamic RegisterRepo: expected 0 %s goroutines, got %d", legacy, got)
		}
	}
	if err := md.RemoveRepo(ctx, "fleet/dynamic", true, false); err != nil {
		t.Fatalf("RemoveRepo(fleet/dynamic): %v", err)
	}

	// Verify clean shutdown tears down runFleetScheduler with 0 leaked goroutines.
	cancel()
	waitBG()
	m3WaitUntil(t, 2*time.Second, "runFleetScheduler exits cleanly on shutdown", func() bool {
		return countGoroutinesContaining("runFleetScheduler") == 0
	})
}

func TestMultiDaemon_FleetSchedulerIdleReevalUnderSiblingWakeups(t *testing.T) {
	tmp := t.TempDir()

	const (
		idleBase = 180 * time.Millisecond
		idleLong = 30 * time.Second
		fastBase = 15 * time.Millisecond
	)

	makeRepoCfg := func(name, slug string, base time.Duration) config.NamedRepoConfig {
		repoDir := filepath.Join(tmp, "mirrors", slug)
		m3InitGitRepo(t, repoDir)
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatalf("DefaultConfig(%s): %v", name, err)
		}
		cfg.DataDir = filepath.Join(tmp, "data", slug+"-db")
		cfg.GitHubRepo = name
		cfg.DisableGitHub = false
		cfg.DisableWatch = true
		cfg.MaintainInterval = 0
		cfg.GitPollInterval = base
		cfg.GitHubPollInterval = base
		return config.NamedRepoConfig{
			Name:   name,
			Config: cfg,
			Pinned: true,
		}
	}

	items := []config.NamedRepoConfig{
		makeRepoCfg("fleet/idle", "idle", idleBase),
		makeRepoCfg("fleet/fast", "fast", fastBase),
	}

	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
		AllowRepoAdmin:  true,
	}
	sockPath := config.DefaultSocketPath(tmp, "fleet-reeval.sock", "fleet-reeval")
	md, err := NewMultiWithRegistry(regPath, reg, items, sockPath, "", Options{
		GitHubClient:             &ingest.GitHubClient{Token: "test-token"},
		Logf:                     func(string, ...any) {},
		GitPollSem:               make(chan struct{}, 2),
		GitHubPollSem:            make(chan struct{}, 2),
		DisablePollStartupJitter: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	var idleRepo, fastRepo *MountedRepo
	for _, mr := range md.Repos() {
		switch mr.Name {
		case "fleet/idle":
			idleRepo = mr
		case "fleet/fast":
			fastRepo = mr
		}
	}
	if idleRepo == nil || fastRepo == nil {
		t.Fatalf("failed to locate fleet/idle (%v) and fleet/fast (%v)", idleRepo != nil, fastRepo != nil)
	}

	var (
		reactivate           atomic.Bool
		idleGitIntervalCalls atomic.Int32
		idleGHIntervalCalls  atomic.Int32
		idleGitPolls         atomic.Int32
		idleGHPolls          atomic.Int32
		fastGitPolls         atomic.Int32
		fastGHPolls          atomic.Int32
	)

	idleRepo.Daemon.pollGitFn = func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
		idleGitPolls.Add(1)
		return &ingest.GitPullResult{}, nil, nil, nil
	}
	idleRepo.Daemon.syncGitHubFn = func(_ context.Context, _ *store.Store, _ *ingest.GitHubClient, _ bool, _ ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
		idleGHPolls.Add(1)
		return ingest.GitHubSyncStats{}, nil
	}
	fastRepo.Daemon.pollGitFn = func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
		fastGitPolls.Add(1)
		return &ingest.GitPullResult{}, nil, nil, nil
	}
	fastRepo.Daemon.syncGitHubFn = func(_ context.Context, _ *store.Store, _ *ingest.GitHubClient, _ bool, _ ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
		fastGHPolls.Add(1)
		return ingest.GitHubSyncStats{}, nil
	}

	idleRepo.Daemon.SetGitPollIntervalFn(func() time.Duration {
		idleGitIntervalCalls.Add(1)
		if reactivate.Load() {
			return idleBase
		}
		return idleLong
	})
	idleRepo.Daemon.SetGitHubPollIntervalFn(func() time.Duration {
		idleGHIntervalCalls.Add(1)
		if reactivate.Load() {
			return idleBase
		}
		return idleLong
	})

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// Wait until fleet/idle has completed its startup git poll and entered the
	// long idle wait on both git and GitHub lanes while fleet/fast is already
	// waking the shared fleetScheduler repeatedly.
	m3WaitUntil(t, 3*time.Second, "idle repo enters adaptive wait while fast sibling polls", func() bool {
		return idleGitPolls.Load() >= 1 &&
			idleGitIntervalCalls.Load() >= 1 &&
			idleGHIntervalCalls.Load() >= 1 &&
			fastGitPolls.Load() >= 2 &&
			fastGHPolls.Load() >= 2
	})

	// Flip the dynamic interval back to base cadence WITHOUT triggering an
	// explicit schedule-change wake so only gitReevalAt / ghReevalAt can notice.
	fastGitAtFlip := fastGitPolls.Load()
	fastGHAtFlip := fastGHPolls.Load()
	reactivate.Store(true)

	m3WaitUntil(t, 3*time.Second, "idle repo re-evaluates adaptive intervals despite fast sibling wakeups", func() bool {
		return idleGitIntervalCalls.Load() >= 2 &&
			idleGHIntervalCalls.Load() >= 2 &&
			idleGitPolls.Load() >= 2 &&
			idleGHPolls.Load() >= 1 &&
			fastGitPolls.Load() >= fastGitAtFlip+3 &&
			fastGHPolls.Load() >= fastGHAtFlip+3
	})
}

func TestFleetScheduler_StepCanceledAndReopenHookWithoutChannel(t *testing.T) {
	// Verify notifyStoreReopenPending invokes fleetHooks even when reopenWakeCh is nil.
	var hookCalled atomic.Int32
	d := &Daemon{}
	d.setFleetHooks(&daemonFleetHooks{
		onReopenWake: func() {
			hookCalled.Add(1)
		},
	})
	d.notifyStoreReopenPending()
	if got := hookCalled.Load(); got != 1 {
		t.Fatalf("notifyStoreReopenPending with nil reopenWakeCh: expected hook called once, got %d", got)
	}

	// Verify step() returns early without dispatching once the scheduler is stopped.
	sched := newFleetScheduler(context.Background(), make(chan struct{}, 1), make(chan struct{}, 1))
	sched.stop()
	sched.wait()

	var dispatched atomic.Int32
	mr := &MountedRepo{
		Name: "fleet/stopped",
		Daemon: &Daemon{
			pollGitFn: func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
				dispatched.Add(1)
				return &ingest.GitPullResult{}, nil, nil, nil
			},
		},
	}
	sched.mu.Lock()
	sched.entries[mr] = &fleetRepoEntry{
		mr:              mr,
		ctx:             context.Background(),
		gitEnabled:      true,
		gitNeedsStartup: true,
	}
	sched.order = append(sched.order, mr)
	sched.mu.Unlock()

	if nextWake, hasWake := sched.step(); hasWake || !nextWake.IsZero() {
		t.Fatalf("stopped scheduler step() = (%v, %v), want (zero, false)", nextWake, hasWake)
	}
	if got := dispatched.Load(); got != 0 {
		t.Fatalf("stopped scheduler step() dispatched %d git polls, want 0", got)
	}
}
