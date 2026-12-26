package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"treedb.dev/collections"
)

func TestMultiDaemonStartInitialSync_BoundedConcurrencyPriorityAndIdlePurge(t *testing.T) {
	tmp := t.TempDir()
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advanceClock := func(d time.Duration) time.Time {
		clockMu.Lock()
		curNow = curNow.Add(d)
		out := curNow
		clockMu.Unlock()
		return out
	}

	makeRepoCfg := func(slug string, pinned bool, addedAt time.Time, withEmbed bool) config.NamedRepoConfig {
		repoDir := filepath.Join(tmp, "mirrors", slug)
		m3InitGitRepo(t, repoDir)
		for i := 0; i < 6; i++ {
			p := filepath.Join(repoDir, fmt.Sprintf("f_%02d.go", i))
			body := fmt.Sprintf("package %s\n\nfunc Sym%d() int { return %d }\n", "sample", i, i)
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatalf("WriteFile(%s): %v", p, err)
			}
		}
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatalf("DefaultConfig(%s): %v", slug, err)
		}
		cfg.DataDir = filepath.Join(tmp, "data", slug+"-db")
		cfg.GitHubRepo = "acme/" + slug
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.MaintainInterval = 0
		cfg.GitPollInterval = 0
		cfg.GitHubPollInterval = 0
		if withEmbed {
			cfg.Embedding = config.EmbeddingConfig{
				Provider:   "hashing",
				Dimensions: 16,
			}
		}
		return config.NamedRepoConfig{
			Name:        "acme/" + slug,
			Config:      cfg,
			Pinned:      pinned,
			AutoManaged: !pinned,
			AddedAt:     addedAt,
		}
	}

	// Build 10 repos with distinct priorities:
	// - 6 cold unpinned repos (addedAt zero -> query-idle, named cold-0..cold-5)
	// - 2 recently active unpinned repos (recent-old @ t0-5m, recent-new @ t0-1m)
	// - 2 pinned repos (pin-idle @ zero/query-idle with embeddings, pin-hot @ t0 with embeddings)
	t0 := nowFn()
	named := []config.NamedRepoConfig{
		makeRepoCfg("cold-0", false, time.Time{}, false),
		makeRepoCfg("cold-1", false, time.Time{}, false),
		makeRepoCfg("cold-2", false, time.Time{}, false),
		makeRepoCfg("recent-old", false, t0.Add(-5*time.Minute), false),
		makeRepoCfg("cold-3", false, time.Time{}, false),
		makeRepoCfg("pin-idle", true, time.Time{}, true),
		makeRepoCfg("cold-4", false, time.Time{}, false),
		makeRepoCfg("recent-new", false, t0.Add(-1*time.Minute), false),
		makeRepoCfg("pin-hot", true, t0, true),
		makeRepoCfg("cold-5", false, time.Time{}, false),
	}

	reg := config.RegistryConfig{
		ControlDBDir:         filepath.Join(tmp, "control-db"),
		DisableTracesDB:      true,
		AllowRepoAdmin:       true,
		LexicalFirstBackfill: new(false),
	}
	sockPath := config.DefaultSocketPath(tmp, "w17-init.sock", "w17-init")
	md, err := NewMultiWithRegistry("", reg, named, sockPath, "", Options{
		Logf:                     func(string, ...any) {},
		DisablePollStartupJitter: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	md.nowFn = nowFn

	var (
		inFlight        atomic.Int32
		maxInFlight     atomic.Int32
		orderMu         sync.Mutex
		startOrder      []string
		warmupCalls     sync.Map
		warmupCleanDone sync.Map
	)
	firstWaveStarted := make(chan struct{})
	releaseFirstWave := make(chan struct{})
	var startedFirstWave atomic.Int32

	for _, mr := range md.Repos() {
		repoName := mr.Name
		mr.Daemon.warmupFn = func(ctx context.Context, st *store.Store) error {
			warmupCalls.Store(repoName, true)
			// Yield briefly after StartInitialSync worker returns so we verify
			// repoCtx is not prematurely canceled while async warmup is running.
			select {
			case <-time.After(15 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			err := st.WarmupVectorIndex(ctx)
			if err == nil && ctx.Err() == nil {
				warmupCleanDone.Store(repoName, true)
			}
			return err
		}
		mr.Daemon.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			orderMu.Lock()
			startOrder = append(startOrder, repoName)
			orderMu.Unlock()

			if startedFirstWave.Add(1) == defaultInitialSyncConcurrency {
				close(firstWaveStarted)
			}
			select {
			case <-releaseFirstWave:
			case <-ctx.Done():
				return ingest.RepoSyncStats{}, ctx.Err()
			}
			return ingest.SyncRepo(ctx, st, opts)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitInit := md.StartInitialSync(ctx)

	select {
	case <-firstWaveStarted:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for first %d initial sync workers", defaultInitialSyncConcurrency)
	}

	// (a) & (b): While first 4 slots are held, inFlight must equal 4 and the
	// first 4 repos started must be pinned-first (pin-hot, pin-idle), then
	// recent-new, then recent-old.
	if got := inFlight.Load(); got != defaultInitialSyncConcurrency {
		t.Fatalf("inFlight during first wave = %d, want %d", got, defaultInitialSyncConcurrency)
	}
	orderMu.Lock()
	firstFour := append([]string(nil), startOrder...)
	orderMu.Unlock()
	wantFirstFour := []string{"acme/pin-hot", "acme/pin-idle", "acme/recent-new", "acme/recent-old"}
	if len(firstFour) != 4 {
		t.Fatalf("expected exactly 4 repos started in first wave, got %v", firstFour)
	}
	// All 4 worker goroutines in the first wave are spawned in priority order,
	// though goroutine scheduling among those 4 can interleave; verify exact set
	// membership for the first 4 slots and strict precedence over all cold-* repos.
	gotSortedFirstFour := slices.Clone(firstFour)
	wantSortedFirstFour := slices.Clone(wantFirstFour)
	slices.Sort(gotSortedFirstFour)
	slices.Sort(wantSortedFirstFour)
	if !slices.Equal(gotSortedFirstFour, wantSortedFirstFour) {
		t.Fatalf("first wave repos = %v, want set %v", firstFour, wantFirstFour)
	}

	// Verify orderReposForInitialSync produces the exact deterministic total order.
	ordered := md.orderReposForInitialSync(md.Repos(), nowFn())
	gotOrderedNames := make([]string, len(ordered))
	for i, mr := range ordered {
		gotOrderedNames[i] = mr.Name
	}
	wantOrderedNames := []string{
		"acme/pin-hot",
		"acme/pin-idle",
		"acme/recent-new",
		"acme/recent-old",
		"acme/cold-0",
		"acme/cold-1",
		"acme/cold-2",
		"acme/cold-3",
		"acme/cold-4",
		"acme/cold-5",
	}
	if !slices.Equal(gotOrderedNames, wantOrderedNames) {
		t.Fatalf("orderReposForInitialSync = %v, want %v", gotOrderedNames, wantOrderedNames)
	}

	// (c): RemoveRepo on a queued cold repo while all 4 worker slots are busy
	// must complete promptly without blocking on releaseFirstWave and must
	// prevent that repo from ever running syncRepoFn.
	rmDone := make(chan error, 1)
	go func() {
		rmDone <- md.RemoveRepo(ctx, "acme/cold-5", true, false)
	}()
	select {
	case rmErr := <-rmDone:
		if rmErr != nil {
			t.Fatalf("RemoveRepo(acme/cold-5) while queue busy: %v", rmErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("RemoveRepo(acme/cold-5) blocked while startup sync slots were busy")
	}

	close(releaseFirstWave)
	waitInit()

	if gotMax := maxInFlight.Load(); gotMax > defaultInitialSyncConcurrency {
		t.Fatalf("max concurrent initial syncs = %d, want <= %d", gotMax, defaultInitialSyncConcurrency)
	}
	orderMu.Lock()
	finalStarted := append([]string(nil), startOrder...)
	orderMu.Unlock()
	if slices.Contains(finalStarted, "acme/cold-5") {
		t.Fatalf("removed queued repo acme/cold-5 should not have started sync: %v", finalStarted)
	}

	// Wait for pin-hot's background vector warmup goroutine to finish naturally.
	mrPinHot, err := md.resolveRepoHTTP("acme/pin-hot")
	if err != nil || mrPinHot == nil {
		t.Fatalf("resolveRepoHTTP(pin-hot): %v", err)
	}
	mrPinHot.Daemon.warmupWG.Wait()
	if _, warmed := warmupCalls.Load("acme/pin-hot"); !warmed {
		t.Fatalf("expected hot embedder-enabled repo acme/pin-hot to run startup vector warmup")
	}
	if _, clean := warmupCleanDone.Load("acme/pin-hot"); !clean {
		t.Fatalf("expected hot repo acme/pin-hot async vector warmup to complete without premature context cancellation")
	}

	mrPinIdle, err := md.resolveRepoHTTP("acme/pin-idle")
	if err != nil || mrPinIdle == nil {
		t.Fatalf("resolveRepoHTTP(pin-idle): %v", err)
	}

	// (d): Cold query-idle embedder-enabled repo (acme/pin-idle) must NOT spawn
	// vector warmup and must have zero retained read caches immediately after waitInit().
	if _, warmed := warmupCalls.Load("acme/pin-idle"); warmed {
		t.Fatalf("cold query-idle repo acme/pin-idle unexpectedly ran startup vector warmup")
	}
	if mrPinIdle.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected cold query-idle repo acme/pin-idle to have HasRetainedReadCaches() == false after StartInitialSync")
	}
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("acme/cold-%d", i)
		mrCold, rErr := md.resolveRepoHTTP(name)
		if rErr != nil || mrCold == nil {
			t.Fatalf("resolveRepoHTTP(%s): %v", name, rErr)
		}
		if mrCold.ActiveStore().HasRetainedReadCaches() {
			t.Fatalf("expected cold repo %s to have HasRetainedReadCaches() == false after StartInitialSync", name)
		}
	}

	// Hot embedder-enabled repo (acme/pin-hot) SHOULD warm vector index and retain caches while hot.
	stHot := mrPinHot.ActiveStore()
	if err := stHot.WarmupVectorIndex(ctx); err != nil {
		t.Fatalf("WarmupVectorIndex(pin-hot): %v", err)
	}
	qVec, err := stHot.EmbedQuery(ctx, "Sym0")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	vOpts := collections.VectorIndexSearchOptions{
		Context:                   ctx,
		IndexName:                 store.VectorIndexName,
		Query:                     qVec,
		TopK:                      2,
		EfSearch:                  16,
		QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName:        store.VectorQuantizedIndexName,
		QuantizedRerankCandidates: 4,
		StatsMode:                 collections.VectorIndexSearchStatsModeProduction,
	}
	var vBuf collections.VectorIndexSearchBuffer
	if _, err := stHot.RepoChunks.SearchVectorIndexWithBuffer(vOpts, &vBuf); err != nil {
		t.Fatalf("SearchVectorIndexWithBuffer(pin-hot): %v", err)
	}
	vBuf.Reset()
	vHit, err := stHot.RepoChunks.SearchVectorIndexWithBuffer(vOpts, &vBuf)
	if err != nil || vHit.Stats.HNSWSearchPackCacheHits == 0 {
		t.Fatalf("expected warm vector cache hit on pin-hot while hot, got hits=%d err=%v", vHit.Stats.HNSWSearchPackCacheHits, err)
	}

	// (e): Simulate backend leaf caches already empty while prepared vector
	// search handle still pins .tca mmaps (refs > 0, so HasRetainedReadCaches()
	// can be false before CloseVectorIndexPreparedSearchCache()). Advancing past
	// the 15m idle TTL must trigger exactly ONE transition purge closing the
	// prepared vector cache, and an immediate repeat sweep must return 0.
	if purged := md.purgeFleetIdleReadCaches(ctx, nowFn()); purged != 0 {
		// All cold repos were already purged at end of StartInitialSync; hot repos stay warm.
		t.Fatalf("expected 0 purges at t0 right after StartInitialSync, got %d", purged)
	}
	tIdle := advanceClock(defaultMountedRepoReadCacheIdleTTL + time.Minute)
	if purged := md.purgeFleetIdleReadCaches(ctx, tIdle); purged == 0 {
		t.Fatalf("expected active->idle transition sweep at +16m to purge formerly hot repos")
	}
	if stHot.HasRetainedReadCaches() {
		t.Fatalf("expected pin-hot HasRetainedReadCaches() == false after idle transition purge")
	}
	if purgedAgain := md.purgeFleetIdleReadCaches(ctx, tIdle.Add(time.Second)); purgedAgain != 0 {
		t.Fatalf("expected immediate repeat sweep on idle fleet to purge 0 repos, got %d", purgedAgain)
	}
	vBuf.Reset()
	vAfterIdle, err := stHot.RepoChunks.SearchVectorIndexWithBuffer(vOpts, &vBuf)
	if err != nil || vAfterIdle.Stats.HNSWSearchPackCacheMisses == 0 {
		t.Fatalf("expected prepared vector cache miss after active->idle purge, got hits=%d misses=%d err=%v",
			vAfterIdle.Stats.HNSWSearchPackCacheHits, vAfterIdle.Stats.HNSWSearchPackCacheMisses, err)
	}
}

func TestDaemonTriggerSync_DebtDrivenMaintainSkipsCompactedRewrite(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	m3InitGitRepo(t, repoDir)
	if err := os.WriteFile(filepath.Join(repoDir, "doc.go"), []byte("package doc\n\nfunc DebtDrivenMaintainCheck() int { return 1 }\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.GitPollInterval = 0
	cfg.MaintainInterval = 0

	st, err := store.OpenForDaemon(cfg)
	if err != nil {
		t.Fatalf("OpenForDaemon: %v", err)
	}
	defer func() { _ = st.Close() }()

	d, err := New(st, Options{
		Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	defer func() { _ = d.Close() }()

	var observedForces []bool
	d.maintainFn = func(ctx context.Context, s *store.Store, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
		observedForces = append(observedForces, force)
		return s.Maintain(ctx, force, compact)
	}

	// 1. First TriggerSync indexes doc.go (creating unsealed micro_posting_blocks)
	// and runs debt-driven Maintain (force=false), which MUST seal micro blocks.
	res1, err := d.TriggerSync(ctx, true, false, true)
	if err != nil {
		t.Fatalf("first TriggerSync: %v", err)
	}
	if res1.Maintain == nil || res1.Maintain.IndexesRewritten == 0 {
		t.Fatalf("expected first debt-driven Maintain to seal dirty micro blocks, got %+v", res1.Maintain)
	}

	// 2. Second TriggerSync(doMaintain=true) with zero new mutations must pass
	// force=false and take TreeDB's O(1) no_debt skip (IndexesRewritten == 0).
	res2, err := d.TriggerSync(ctx, false, false, true)
	if err != nil {
		t.Fatalf("second TriggerSync: %v", err)
	}
	if res2.Maintain == nil || res2.Maintain.IndexesRewritten != 0 {
		t.Fatalf("expected second debt-driven Maintain on clean store to skip rewrite (IndexesRewritten == 0), got %+v", res2.Maintain)
	}
	if !slices.Equal(observedForces, []bool{false, false}) {
		t.Fatalf("observed Maintain force args = %v, want [false false]", observedForces)
	}
}

func TestMultiDaemonStartInitialSync_ReleasesWorkerSlotsDuringRetryBackoff(t *testing.T) {
	tmp := t.TempDir()
	var named []config.NamedRepoConfig
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("acme/repo-%d", i)
		repoDir := filepath.Join(tmp, "repos", fmt.Sprintf("repo-%d", i))
		m3InitGitRepo(t, repoDir)
		src := fmt.Sprintf("package p%d\n\nfunc R%d() int { return %d }\n", i, i, i)
		if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte(src), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", name, err)
		}
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatalf("DefaultConfig(%s): %v", name, err)
		}
		cfg.DataDir = filepath.Join(tmp, "data", fmt.Sprintf("repo-%d", i))
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.GitPollInterval = 0
		cfg.MaintainInterval = 0
		// Noticeable retry backoff on failing repos: queued healthy repos MUST NOT
		// wait for this 1.5s retry sleep before acquiring freed worker slots.
		cfg.WatchDebounce = 1500 * time.Millisecond
		pinned := i < 4 // first 4 pinned repos will fail initially
		named = append(named, config.NamedRepoConfig{
			Name:   name,
			Pinned: pinned,
			Config: cfg,
		})
	}

	reg := config.RegistryConfig{
		ControlDBDir:         filepath.Join(tmp, "control-db"),
		DisableTracesDB:      true,
		AllowRepoAdmin:       true,
		LexicalFirstBackfill: new(false),
	}
	sockPath := config.DefaultSocketPath(tmp, "w17-retry.sock", "w17-retry")
	md, err := NewMultiWithRegistry("", reg, named, sockPath, "", Options{
		Logf:                     func(string, ...any) {},
		DisablePollStartupJitter: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	healthyDone := make(chan string, 2)
	var failPinned atomic.Bool
	failPinned.Store(true)

	start := time.Now()
	for _, mr := range md.Repos() {
		repoName := mr.Name
		isPinned := mr.IsPinned()
		mr.Daemon.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
			if isPinned && failPinned.Load() {
				return ingest.RepoSyncStats{}, fmt.Errorf("simulated transient startup failure")
			}
			stats, err := ingest.SyncRepo(ctx, st, opts)
			if err == nil && !isPinned {
				healthyDone <- repoName
			}
			return stats, err
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waitInit := md.StartInitialSync(ctx)

	// Even though all 4 initial worker slots start on pinned repos that fail and
	// enter a 1.5s retry backoff, both queued healthy unpinned repos MUST run and
	// finish well before the 1.5s retry timer fires.
	for i := 0; i < 2; i++ {
		select {
		case <-healthyDone:
		case <-time.After(1200 * time.Millisecond):
			t.Fatalf("queued healthy repo %d starved behind failing repos' 1.5s retry backoff (elapsed=%s)", i, time.Since(start))
		}
	}

	// Clear the transient failure and verify the 4 retrying pinned repos re-acquire
	// slots after their backoff and complete StartInitialSync cleanly.
	failPinned.Store(false)
	initDone := make(chan struct{})
	go func() {
		waitInit()
		close(initDone)
	}()
	select {
	case <-initDone:
	case <-time.After(10 * time.Second):
		t.Fatalf("retrying pinned repos did not re-acquire slots and complete StartInitialSync")
	}
}
