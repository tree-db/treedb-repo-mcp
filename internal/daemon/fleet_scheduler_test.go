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
