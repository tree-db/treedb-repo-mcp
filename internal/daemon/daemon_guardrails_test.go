package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestRegisterRepo_SyncGitHubDefaultsAndOverrides(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	seedRepo := filepath.Join(tmp, "seed")
	initTestGitRepo(t, seedRepo, map[string]string{"README.md": "# seed\n"})
	repoUnpinnedDefault := filepath.Join(tmp, "unpinned-default")
	initTestGitRepo(t, repoUnpinnedDefault, map[string]string{"README.md": "# unpinned default\n"})
	repoPinnedDefault := filepath.Join(tmp, "pinned-default")
	initTestGitRepo(t, repoPinnedDefault, map[string]string{"README.md": "# pinned default\n"})
	repoUnpinnedOptIn := filepath.Join(tmp, "unpinned-opt-in")
	initTestGitRepo(t, repoUnpinnedOptIn, map[string]string{"README.md": "# unpinned opt-in\n"})
	repoPinnedOptOut := filepath.Join(tmp, "pinned-opt-out")
	initTestGitRepo(t, repoPinnedOptOut, map[string]string{"README.md": "# pinned opt-out\n"})

	// Provide a stub GitHubClient pointing at an invalid endpoint so tests never
	// hit the real GitHub API; DisableGitHub=false is verified via resolved config.
	t.Setenv("GITHUB_TOKEN", "test-token")
	stubGH, err := ingest.NewGitHubClient("http://127.0.0.1:1/graphql")
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	noWatch := true
	noGH := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		DefaultRepo:       "org/seed",
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ManagedDataDir:    filepath.Join(tmp, "data"),
		ControlDBDir:      filepath.Join(tmp, "control-db"),
		DisableTracesDB:   true,
		AllowRepoAdmin:    true,
		Defaults: config.RepoSettings{
			DisableWatch:       &noWatch,
			GitHubPollInterval: "0s",
		},
		Repos: []config.RepoEntry{
			{
				Name:       "org/seed",
				Path:       seedRepo,
				GitHubRepo: "org/seed",
				DataDir:    filepath.Join(tmp, "data", "seed-db"),
				Pinned:     true,
				RepoSettings: config.RepoSettings{
					DisableGitHub: &noGH,
				},
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{
		GitHubClient:    stubGH,
		DisableTracesDB: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// 1. pinned=false, sync_github omitted -> defaults to code-only (DisableGitHub=true, SyncGitHub=false)
	res1, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:             "ext/unpinned-default",
		GitHubRepo:       "ext/unpinned-default",
		Path:             repoUnpinnedDefault,
		Pinned:           false,
		SkipSnapshotPull: true,
		WaitLexicalSec:   5,
	})
	if err != nil {
		t.Fatalf("RegisterRepo(unpinned default): %v", err)
	}
	if res1.SyncGitHub {
		t.Fatalf("expected unpinned default SyncGitHub=false, got true")
	}
	mr1, err := md.resolveRepoHTTP("ext/unpinned-default")
	if err != nil {
		t.Fatalf("resolve ext/unpinned-default: %v", err)
	}
	if !mr1.ActiveConfig().DisableGitHub {
		t.Fatalf("expected unpinned default DisableGitHub=true, got false")
	}

	// 2. pinned=true, sync_github omitted -> defaults to sync_github=true (DisableGitHub=false)
	res2, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:             "org/pinned-default",
		GitHubRepo:       "org/pinned-default",
		Path:             repoPinnedDefault,
		Pinned:           true,
		SkipSnapshotPull: true,
		WaitLexicalSec:   5,
	})
	if err != nil {
		t.Fatalf("RegisterRepo(pinned default): %v", err)
	}
	if !res2.SyncGitHub {
		t.Fatalf("expected pinned default SyncGitHub=true, got false")
	}
	mr2, err := md.resolveRepoHTTP("org/pinned-default")
	if err != nil {
		t.Fatalf("resolve org/pinned-default: %v", err)
	}
	if mr2.ActiveConfig().DisableGitHub {
		t.Fatalf("expected pinned default DisableGitHub=false, got true")
	}

	// 3. pinned=false, explicit sync_github=true -> overrides default (DisableGitHub=false, SyncGitHub=true)
	syncTrue := true
	res3, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:             "ext/unpinned-opt-in",
		GitHubRepo:       "ext/unpinned-opt-in",
		Path:             repoUnpinnedOptIn,
		Pinned:           false,
		SyncGitHub:       &syncTrue,
		SkipSnapshotPull: true,
		WaitLexicalSec:   5,
	})
	if err != nil {
		t.Fatalf("RegisterRepo(unpinned opt-in): %v", err)
	}
	if !res3.SyncGitHub {
		t.Fatalf("expected unpinned explicit sync_github=true -> SyncGitHub=true, got false")
	}
	mr3, err := md.resolveRepoHTTP("ext/unpinned-opt-in")
	if err != nil {
		t.Fatalf("resolve ext/unpinned-opt-in: %v", err)
	}
	if mr3.ActiveConfig().DisableGitHub {
		t.Fatalf("expected unpinned explicit sync_github=true -> DisableGitHub=false, got true")
	}

	// 4. pinned=true, explicit sync_github=false -> overrides default (DisableGitHub=true, SyncGitHub=false)
	syncFalse := false
	res4, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:             "org/pinned-opt-out",
		GitHubRepo:       "org/pinned-opt-out",
		Path:             repoPinnedOptOut,
		Pinned:           true,
		SyncGitHub:       &syncFalse,
		SkipSnapshotPull: true,
		WaitLexicalSec:   5,
	})
	if err != nil {
		t.Fatalf("RegisterRepo(pinned opt-out): %v", err)
	}
	if res4.SyncGitHub {
		t.Fatalf("expected pinned explicit sync_github=false -> SyncGitHub=false, got true")
	}
	mr4, err := md.resolveRepoHTTP("org/pinned-opt-out")
	if err != nil {
		t.Fatalf("resolve org/pinned-opt-out: %v", err)
	}
	if !mr4.ActiveConfig().DisableGitHub {
		t.Fatalf("expected pinned explicit sync_github=false -> DisableGitHub=true, got false")
	}

	// 5. Conflicting sync_github=true and disable_github=true -> rejected
	if _, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:          "ext/conflict",
		GitHubRepo:    "ext/conflict",
		Path:          repoUnpinnedDefault,
		SyncGitHub:    &syncTrue,
		DisableGitHub: &syncTrue,
	}); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("expected conflicting sync_github/disable_github error, got %v", err)
	}
}

func TestDaemon_MaintenanceSemaphoreSerializesAcrossRepos(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	makeCfg := func(name string) config.NamedRepoConfig {
		repoDir := filepath.Join(tmp, name)
		initTestGitRepo(t, repoDir, map[string]string{"README.md": "# " + name + "\n"})
		return config.NamedRepoConfig{
			Name: name,
			Config: config.Config{
				RepoDir:          repoDir,
				DataDir:          filepath.Join(tmp, "data-"+name),
				DisableGitHub:    true,
				DisableWatch:     true,
				GitPollInterval:  0,
				MaintainInterval: 0,
			},
			Pinned: true,
		}
	}

	md, err := NewMultiWithRegistry(
		"",
		config.RegistryConfig{DisableTracesDB: true}, // default MaxConcurrentMaintenance == 1
		[]config.NamedRepoConfig{makeCfg("org/a"), makeCfg("org/b"), makeCfg("org/c")},
		"", "", Options{DisableTracesDB: true},
	)
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var totalRuns atomic.Int32

	repos := md.Repos()
	for _, mr := range repos {
		mr.Daemon.maintainFn = func(ctx context.Context, _ *store.Store, _ bool, _ bool) (collections.TextIndexMaintenanceManagerStats, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			inFlight.Add(-1)
			totalRuns.Add(1)
			return collections.TextIndexMaintenanceManagerStats{CollectionsScanned: 1}, nil
		}
		mr.Daemon.MarkDirtyWrites()
	}

	var wg sync.WaitGroup
	for _, mr := range repos {
		d := mr.Daemon
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := d.TriggerSync(ctx, false, false, true); err != nil {
				t.Errorf("TriggerSync(maintain=true): %v", err)
			}
		}()
	}
	wg.Wait()

	if got := totalRuns.Load(); got != int32(len(repos)) {
		t.Fatalf("expected %d maintenance runs, got %d", len(repos), got)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("expected max concurrent maintenance == 1, got %d", got)
	}
}

func TestDaemon_StartBackgroundSync_DoesNotRunPeriodicDBMaintenance(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{"README.md": "# self-maint\n"})

	st, err := store.OpenForDaemon(config.Config{
		RepoDir:          repoDir,
		DataDir:          filepath.Join(tmp, "db"),
		DisableGitHub:    true,
		DisableWatch:     true,
		MaintainInterval: 15 * time.Millisecond, // deprecated/no-op in live daemon
	})
	if err != nil {
		t.Fatalf("store.OpenForDaemon: %v", err)
	}
	defer st.Close()

	d, err := New(st, Options{MaintainSem: make(chan struct{}, 1)})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	var calls atomic.Int32
	d.maintainFn = func(_ context.Context, _ *store.Store, _ bool, _ bool) (collections.TextIndexMaintenanceManagerStats, error) {
		calls.Add(1)
		return collections.TextIndexMaintenanceManagerStats{CollectionsScanned: 1}, nil
	}

	d.MarkDirtyWrites()
	bgCtx, cancel := context.WithCancel(ctx)
	waitBG := d.StartBackgroundSync(bgCtx)
	time.Sleep(100 * time.Millisecond)
	cancel()
	waitBG()

	if got := calls.Load(); got != 0 {
		t.Fatalf("expected StartBackgroundSync to run 0 periodic DB maintenance calls, got %d", got)
	}

	// Explicit manual sync_now(maintain=true) still executes on demand.
	if _, err := d.TriggerSync(ctx, false, false, true); err != nil {
		t.Fatalf("TriggerSync(maintain=true): %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected explicit TriggerSync(maintain=true) to run maintenance, got %d calls", got)
	}
}

func TestDaemon_CachedStorageMetricsRefreshesAfterTTLWithoutWrites(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{"README.md": "# cache-ttl\n"})

	cfg := config.Config{
		RepoDir:       repoDir,
		DataDir:       filepath.Join(tmp, "db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.OpenForDaemon(cfg)
	if err != nil {
		t.Fatalf("store.OpenForDaemon: %v", err)
	}
	defer st.Close()

	d, err := New(st, Options{})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	var nowMu sync.Mutex
	curNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	d.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}
	advance := func(delta time.Duration) {
		nowMu.Lock()
		curNow = curNow.Add(delta)
		nowMu.Unlock()
	}
	d.storageCacheTTL = 30 * time.Second

	// Populate initial cached disk usage.
	disk1 := d.Status().DiskUsageBytes
	if disk1 <= 0 {
		t.Fatalf("expected positive initial DiskUsageBytes, got %d", disk1)
	}

	// Simulate background TreeDB storage file change on disk with ZERO
	// application writes (storageGen unchanged).
	probeFile := filepath.Join(cfg.DBDir(), "bg_compact_probe.tmp")
	if err := os.WriteFile(probeFile, make([]byte, 64<<10), 0o600); err != nil {
		t.Fatalf("WriteFile probe: %v", err)
	}

	// Within TTL, cached value is still returned.
	advance(10 * time.Second)
	if got := d.Status().DiskUsageBytes; got != disk1 {
		t.Fatalf("expected cached DiskUsageBytes=%d within TTL, got %d", disk1, got)
	}

	// Once TTL elapses, disk usage refreshes without requiring any app write.
	advance(25 * time.Second)
	disk2 := d.Status().DiskUsageBytes
	if disk2 < disk1+(64<<10) {
		t.Fatalf("expected refreshed DiskUsageBytes >= %d after TTL, got %d", disk1+(64<<10), disk2)
	}

	// Simulate background space reclamation removing the file; refreshes after TTL.
	if err := os.Remove(probeFile); err != nil {
		t.Fatalf("Remove probe: %v", err)
	}
	advance(31 * time.Second)
	disk3 := d.Status().DiskUsageBytes
	if disk3 >= disk2 {
		t.Fatalf("expected refreshed DiskUsageBytes < %d after space reclamation + TTL, got %d", disk2, disk3)
	}
}

func TestRemoveRepo_CancelsInFlightSyncPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	seedRepo := filepath.Join(tmp, "seed")
	initTestGitRepo(t, seedRepo, map[string]string{"README.md": "# seed\n"})
	runawayRepo := filepath.Join(tmp, "runaway")
	initTestGitRepo(t, runawayRepo, map[string]string{"README.md": "# runaway\n"})

	t.Setenv("GITHUB_TOKEN", "test-token")
	stubGH, err := ingest.NewGitHubClient("http://127.0.0.1:1/graphql")
	if err != nil {
		t.Fatalf("NewGitHubClient: %v", err)
	}

	noWatch := true
	noGH := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		SocketPath:        filepath.Join(tmp, "multi.sock"),
		DefaultRepo:       "org/seed",
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ManagedDataDir:    filepath.Join(tmp, "data"),
		ControlDBDir:      filepath.Join(tmp, "control-db"),
		DisableTracesDB:   true,
		AllowRepoAdmin:    true,
		Defaults: config.RepoSettings{
			DisableWatch:       &noWatch,
			GitHubPollInterval: "0s",
		},
		Repos: []config.RepoEntry{
			{
				Name:       "org/seed",
				Path:       seedRepo,
				GitHubRepo: "org/seed",
				DataDir:    filepath.Join(tmp, "data", "seed-db"),
				Pinned:     true,
				RepoSettings: config.RepoSettings{
					DisableGitHub: &noGH,
				},
			},
			{
				Name:       "ext/runaway",
				Path:       runawayRepo,
				GitHubRepo: "ext/runaway",
				DataDir:    filepath.Join(tmp, "data", "runaway-db"),
				Pinned:     false,
			},
		},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{
		GitHubClient:    stubGH,
		DisableTracesDB: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	mr, err := md.resolveRepoHTTP("ext/runaway")
	if err != nil {
		t.Fatalf("resolve ext/runaway: %v", err)
	}

	syncStarted := make(chan struct{})
	syncCanceled := make(chan struct{})
	mr.Daemon.syncGitHubFn = func(syncCtx context.Context, _ *store.Store, _ *ingest.GitHubClient, _ bool, _ ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
		close(syncStarted)
		<-syncCtx.Done()
		close(syncCanceled)
		return ingest.GitHubSyncStats{}, syncCtx.Err()
	}

	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()
	waitInit := md.StartInitialSync(ctx)
	defer waitInit()

	select {
	case <-syncStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runaway initial GitHub sync to start")
	}

	start := time.Now()
	if err := md.RemoveRepo(ctx, "ext/runaway", true, false); err != nil {
		t.Fatalf("RemoveRepo(ext/runaway): %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 10*time.Second {
		t.Fatalf("RemoveRepo took %s; expected prompt cancellation < 10s", elapsed)
	}

	select {
	case <-syncCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected runaway GitHub sync context to be canceled by RemoveRepo")
	}
}
