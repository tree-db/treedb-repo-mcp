package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/symbols"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func seedAndWarmStoreReadCaches(t *testing.T, st *store.Store) {
	t.Helper()
	payload := strings.Repeat("func warmIdleCacheSeed() int { return 7 }\n", 32)
	const n = 24
	for i := 0; i < n; i++ {
		id := []byte(fmt.Sprintf("idle-cache-%03d", i))
		raw := []byte(fmt.Sprintf(`{"id":%q,"path":"pkg/w_%02d.go","text":%q}`, string(id), i, payload))
		if _, err := doccodec.InsertJSON(st.RepoChunks, id, raw); err != nil {
			t.Fatalf("InsertJSON(%s): %v", id, err)
		}
	}
	if err := st.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}
	warmStoreReadCachesOnly(t, st)
}

func warmStoreReadCachesOnly(t *testing.T, st *store.Store) {
	t.Helper()
	const n = 24
	for i := 0; i < n; i++ {
		id := []byte(fmt.Sprintf("idle-cache-%03d", i))
		got, err := doccodec.GetJSON(st.RepoChunks, id)
		if err != nil {
			t.Fatalf("GetJSON(%s): %v", id, err)
		}
		if len(got) == 0 {
			t.Fatalf("GetJSON(%s) returned empty payload", id)
		}
	}
	if !st.HasRetainedReadCaches() {
		t.Fatalf("expected store to have retained read caches after warm reads")
	}
}

func TestMultiDaemon_IdleReadCachePurge_HotVsIdleAndBackgroundPolls(t *testing.T) {
	tmp := t.TempDir()
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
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

	makeNamedRepo := func(slug string, pinned bool, explicitAddedAt time.Time) config.NamedRepoConfig {
		repoDir := filepath.Join(tmp, "mirrors", slug)
		m3InitGitRepo(t, repoDir)
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatalf("DefaultConfig(%s): %v", slug, err)
		}
		cfg.DataDir = filepath.Join(tmp, "data", slug+"-db")
		cfg.GitHubRepo = "acme/" + slug
		cfg.DisableGitHub = false
		cfg.DisableWatch = true
		cfg.MaintainInterval = 0
		cfg.GitPollInterval = 0
		cfg.GitHubPollInterval = 0
		return config.NamedRepoConfig{
			Name:    "acme/" + slug,
			Config:  cfg,
			Pinned:  pinned,
			AddedAt: explicitAddedAt,
		}
	}

	// 1. Static config-pinned repo without AddedAt (item.AddedAt.IsZero()) -> query-idle from t=0.
	// 2. Dynamically added repo with explicit AddedAt == t=0 -> hot for first 15m.
	idlePinnedCfg := makeNamedRepo("idle-pinned", true, time.Time{})
	hotExplicitCfg := makeNamedRepo("hot-explicit", false, nowFn())

	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
	}
	sockPath := config.DefaultSocketPath(tmp, "w14-idle.sock", "w14-idle")
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{idlePinnedCfg, hotExplicitCfg}, sockPath, "", Options{
		GitHubClient:             &ingest.GitHubClient{Token: "test-token"},
		Logf:                     func(string, ...any) {},
		DisablePollStartupJitter: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	md.nowFn = nowFn

	mrIdle, err := md.resolveRepoHTTP("acme/idle-pinned")
	if err != nil || mrIdle == nil {
		t.Fatalf("resolveRepoHTTP(idle-pinned): %v", err)
	}
	mrHot, err := md.resolveRepoHTTP("acme/hot-explicit")
	if err != nil || mrHot == nil {
		t.Fatalf("resolveRepoHTTP(hot-explicit): %v", err)
	}

	// Verify initial query-idle classification at t=0.
	if !md.isMountedRepoQueryIdle(mrIdle, nowFn()) {
		t.Fatalf("expected static config-pinned repo without RepoLastUsedAt to be query-idle at t=0")
	}
	if md.isMountedRepoQueryIdle(mrHot, nowFn()) {
		t.Fatalf("expected explicit-AddedAt repo to be hot (<15m) at t=0")
	}

	// Seed and warm both stores.
	seedAndWarmStoreReadCaches(t, mrIdle.ActiveStore())
	seedAndWarmStoreReadCaches(t, mrHot.ActiveStore())

	// Periodic fleet sweep at t+5m must purge idlePinned (1 repo purged) while preserving hotExplicit.
	t5 := advanceClock(5 * time.Minute)
	if got := md.purgeFleetIdleReadCaches(context.Background(), t5); got != 1 {
		t.Fatalf("purgeFleetIdleReadCaches at t+5m = %d, want 1", got)
	}
	if mrIdle.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected idle-pinned read caches to be purged to empty at t+5m")
	}
	if !mrHot.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected hot-explicit read caches to remain warm at t+5m")
	}

	// Repeat sweep while idle-pinned is already empty performs 0 purges.
	if got := md.purgeFleetIdleReadCaches(context.Background(), t5); got != 0 {
		t.Fatalf("repeat purgeFleetIdleReadCaches on empty idle store = %d, want 0", got)
	}

	// Background git poll & GitHub poll on query-idle repo must purge any caches warmed during the poll,
	// while background polls on hotExplicit must leave caches warm.
	mrIdle.Daemon.pollGitFn = func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
		warmStoreReadCachesOnly(t, mrIdle.ActiveStore())
		return &ingest.GitPullResult{}, &ingest.RepoSyncStats{}, nil, nil
	}
	mrIdle.Daemon.syncGitHubFn = func(_ context.Context, st *store.Store, _ *ingest.GitHubClient, _ bool, _ ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
		warmStoreReadCachesOnly(t, st)
		return ingest.GitHubSyncStats{}, nil
	}
	mrHot.Daemon.pollGitFn = func(_ context.Context, _ bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
		warmStoreReadCachesOnly(t, mrHot.ActiveStore())
		return &ingest.GitPullResult{}, &ingest.RepoSyncStats{}, nil, nil
	}

	if !mrIdle.Daemon.runGitPollTickGated(context.Background()) {
		t.Fatalf("mrIdle.runGitPollTickGated returned false")
	}
	if mrIdle.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected background git poll on query-idle repo to purge read caches on exit")
	}
	if !mrIdle.Daemon.runGitHubPollTickGated(context.Background()) {
		t.Fatalf("mrIdle.runGitHubPollTickGated returned false")
	}
	if mrIdle.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected background GitHub poll on query-idle repo to purge read caches on exit")
	}
	if !mrHot.Daemon.runGitPollTickGated(context.Background()) {
		t.Fatalf("mrHot.runGitPollTickGated returned false")
	}
	if !mrHot.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected background git poll on hot repo (<15m) to preserve read caches")
	}

	// Unscoped fan-out read (bypassing NoteRepoActivity on an already-purged idle repo)
	// warms caches and must still be reclaimed by the next 5m fleet sweep via HasRetainedReadCaches().
	warmStoreReadCachesOnly(t, mrIdle.ActiveStore())
	t10 := advanceClock(5 * time.Minute)
	if got := md.purgeFleetIdleReadCaches(context.Background(), t10); got != 1 {
		t.Fatalf("purgeFleetIdleReadCaches after unscoped read on idle repo = %d, want 1", got)
	}
	if mrIdle.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected unscoped-read caches on idle repo to be reclaimed on fleet sweep")
	}

	// Touching mrIdle transitions it immediately to hot; background polls & sweeps must now preserve its caches,
	// whereas mrHot crosses 15m of inactivity at t+16m and has its caches reclaimed!
	md.TouchRepo("acme/idle-pinned", "test-agent", "search_code")
	warmStoreReadCachesOnly(t, mrIdle.ActiveStore())
	if !mrIdle.Daemon.runGitPollTickGated(context.Background()) {
		t.Fatalf("mrIdle.runGitPollTickGated after TouchRepo returned false")
	}
	if !mrIdle.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected newly touched repo (<15m) to retain read caches after background poll")
	}

	t16 := advanceClock(6 * time.Minute) // t+16m total: mrHot idle 16m (>=15m), mrIdle idle 6m (<15m)
	if got := md.purgeFleetIdleReadCaches(context.Background(), t16); got != 1 {
		t.Fatalf("purgeFleetIdleReadCaches at t+16m = %d, want 1 (mrHot only)", got)
	}
	if mrHot.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected mrHot (>=15m idle) read caches to be reclaimed at t+16m")
	}
	if !mrIdle.ActiveStore().HasRetainedReadCaches() {
		t.Fatalf("expected mrIdle (6m since TouchRepo) read caches to remain warm at t+16m")
	}
}

func TestMultiDaemon_IdleSweepReleasesTreeSitterPools(t *testing.T) {
	symbols.ReleaseIdlePools()
	t.Cleanup(symbols.ReleaseIdlePools)

	tmp := t.TempDir()
	baseNow := time.Now().UTC()
	curNow := baseNow

	repoDir := filepath.Join(tmp, "mirrors", "ts-idle")
	m3InitGitRepo(t, repoDir)
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "data", "ts-idle-db")
	cfg.GitHubRepo = "acme/ts-idle"
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.MaintainInterval = 0
	cfg.GitPollInterval = 0
	cfg.GitHubPollInterval = 0

	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
	}
	sockPath := config.DefaultSocketPath(tmp, "w16-ts-idle.sock", "w16-ts-idle")
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{{
		Name:    "acme/ts-idle",
		Config:  cfg,
		Pinned:  false,
		AddedAt: baseNow,
	}}, sockPath, "", Options{
		Logf:                     func(string, ...any) {},
		DisablePollStartupJitter: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()
	md.nowFn = func() time.Time { return curNow }

	// Simulate an overlay / review_context tree-sitter parse that leaves a pool allocated.
	beforeParse := time.Now().UTC()
	if _, _, err := symbols.ExtractWithEdges("python", "service/app.py", []byte("def f():\n    return 42\n")); err != nil {
		t.Fatalf("ExtractWithEdges(python): %v", err)
	}
	if !symbols.HasRetainedIdlePools() {
		t.Fatal("expected tree-sitter pool to be retained after parse")
	}

	// Sweep at +30s (< 2m defaultTreeSitterPoolIdleTTL): anchor to beforeParse so runner stalls cannot flake.
	curNow = beforeParse.Add(30 * time.Second)
	if got := md.purgeFleetIdleReadCaches(context.Background(), curNow); got != 0 {
		t.Fatalf("purgeFleetIdleReadCaches at +30s = %d, want 0", got)
	}
	if !symbols.HasRetainedIdlePools() {
		t.Fatal("expected tree-sitter pool to remain warm before 2m idle TTL")
	}

	// Sweep at +3m (>= 2m defaultTreeSitterPoolIdleTTL): pool is released without inflating the purged-repo count.
	curNow = time.Now().UTC().Add(3 * time.Minute)
	if got := md.purgeFleetIdleReadCaches(context.Background(), curNow); got != 0 {
		t.Fatalf("purgeFleetIdleReadCaches at +3m = %d, want 0 mounted repos purged", got)
	}
	if symbols.HasRetainedIdlePools() {
		t.Fatal("expected idle sweep to release tree-sitter pools after 2m inactivity")
	}
}
