package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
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
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func newReopenTestDaemon(t *testing.T, disableWatch bool) (*Daemon, string) {
	t.Helper()
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "alpha.md"), []byte("# Alpha\n\nBaseline reopen_alpha_token.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.DisableWatch = disableWatch
	cfg.WatchDebounce = 80 * time.Millisecond
	cfg.GitPollInterval = 0
	cfg.MaintainInterval = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("initial SyncRepo: %v", err)
	}
	d, err := New(st, Options{Logf: t.Logf})
	if err != nil {
		_ = st.Close()
		t.Fatalf("daemon.New: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, repoDir
}

func TestDaemonAutoReopenOnRecoveryRequiredSyncAndSingleRetry(t *testing.T) {
	d, repoDir := newReopenTestDaemon(t, true)
	origStore := d.Store()
	origEngine := d.Engine()
	origMem := d.Memory()

	if err := os.WriteFile(filepath.Join(repoDir, "beta.md"), []byte("# Beta\n\nMarker reopen_recovery_token_771.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var openCalls atomic.Int32
	d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
		openCalls.Add(1)
		// Calling real store.Open proves the previous store closed and released TreeDB's exclusive LOCK.
		return store.Open(cfg, ro)
	}

	var syncCalls atomic.Int32
	d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		if syncCalls.Add(1) == 1 {
			return ingest.RepoSyncStats{}, errors.New("collectionwal: recovery required: command wal post-append failure; reopen required")
		}
		return ingest.SyncRepo(ctx, st, opts)
	}

	// Prime storage cache before reopen so we verify reopen invalidates it.
	_ = d.Status()
	genBefore := d.currentStorageGen()

	res, err := d.TriggerSync(context.Background(), true, false, false)
	if err != nil {
		t.Fatalf("TriggerSync failed after reopen+retry: %v", err)
	}
	if res.Repo == nil || res.Repo.FilesIndexed == 0 {
		t.Fatalf("expected repo sync stats after retry, got %+v", res)
	}
	if openCalls.Load() != 1 || syncCalls.Load() != 2 {
		t.Fatalf("expected openCalls=1 syncCalls=2, got open=%d sync=%d", openCalls.Load(), syncCalls.Load())
	}
	if d.Store() == nil || d.Store() == origStore {
		t.Fatalf("expected new active store after reopen")
	}
	if d.Engine() == nil || d.Engine() == origEngine {
		t.Fatalf("expected new active search engine after reopen")
	}
	if d.Memory() == nil || d.Memory() == origMem {
		t.Fatalf("expected new active memory service after reopen")
	}
	if d.storeNeedsReopen.Load() {
		t.Fatalf("expected storeNeedsReopen=false after successful reopen")
	}
	if d.currentStorageGen() <= genBefore {
		t.Fatalf("expected storageGen incremented after reopen (%d <= %d)", d.currentStorageGen(), genBefore)
	}

	st := d.Status()
	if st.Daemon == nil || st.Daemon.LastRepoError != "" {
		t.Fatalf("expected LastRepoError cleared after single retry, got %+v", st.Daemon)
	}

	// Post-reopen search via Daemon.Engine() and /cli/query must hit beta.md on the new store.
	searchRes, err := d.Engine().SearchCode(context.Background(), search.CodeOptions{Query: "reopen_recovery_token_771"})
	if err != nil || len(searchRes.Hits) == 0 || searchRes.Hits[0].Path != "beta.md" {
		t.Fatalf("expected beta.md from Daemon.Engine() after reopen, got res=%+v err=%v", searchRes, err)
	}
	req := httptest.NewRequest(http.MethodPost, "/cli/query", bytes.NewBufferString(`{"target":"code","query":"reopen_recovery_token_771"}`))
	rec := httptest.NewRecorder()
	d.handleCLIQuery(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "beta.md") {
		t.Fatalf("expected /cli/query 200 with beta.md after reopen, got status=%d body=%s", rec.Code, rec.Body.String())
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Daemon.Close after reopen: %v", err)
	}
	if d.Store() != nil || d.Engine() != nil || d.Memory() != nil {
		t.Fatalf("expected runtime cleared after Daemon.Close")
	}
}

func TestDaemonAutoReopenCooldownAndPostCooldownRecovery(t *testing.T) {
	d, _ := newReopenTestDaemon(t, true)
	ctx := context.Background()

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	d.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	advance := func(delta time.Duration) {
		mu.Lock()
		curNow = curNow.Add(delta)
		mu.Unlock()
	}

	var openCalls atomic.Int32
	d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
		openCalls.Add(1)
		return store.Open(cfg, ro)
	}

	var syncCalls atomic.Int32
	d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		switch syncCalls.Add(1) {
		case 1, 3:
			return ingest.RepoSyncStats{}, errors.New("collectionwal: recovery required: command wal post-append failure; reopen required")
		default:
			return ingest.SyncRepo(ctx, st, opts)
		}
	}

	// 1. First failure at t0 reopens and recovers in 1 retry.
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("first TriggerSync: %v", err)
	}
	if openCalls.Load() != 1 || d.storeNeedsReopen.Load() {
		t.Fatalf("expected openCalls=1 storeNeedsReopen=false, got open=%d needs=%v", openCalls.Load(), d.storeNeedsReopen.Load())
	}

	// 2. Second failure at t0 + 2s (< 5s cooldown) must suppress immediate reopen and set storeNeedsReopen=true.
	advance(2 * time.Second)
	if _, err := d.TriggerSync(ctx, true, false, false); err == nil {
		t.Fatal("expected cooldown-suppressed TriggerSync to return error")
	}
	if openCalls.Load() != 1 {
		t.Fatalf("expected reopen suppressed during 5s cooldown, got openCalls=%d", openCalls.Load())
	}
	if !d.storeNeedsReopen.Load() {
		t.Fatal("expected storeNeedsReopen=true after cooldown suppression")
	}

	// 3. Another tick at t0 + 4s (< 5s) must remain suppressed without touching openStoreFn.
	advance(2 * time.Second)
	if _, err := d.TriggerSync(ctx, true, false, false); err == nil {
		t.Fatal("expected still-in-cooldown TriggerSync to return error")
	}
	if openCalls.Load() != 1 || !d.storeNeedsReopen.Load() {
		t.Fatalf("expected openCalls=1 storeNeedsReopen=true at t0+4s, got open=%d needs=%v", openCalls.Load(), d.storeNeedsReopen.Load())
	}

	// 4. Post-cooldown tick at t0 + 6s (>= 5s) must reopen and succeed.
	advance(2 * time.Second)
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("post-cooldown TriggerSync failed: %v", err)
	}
	if openCalls.Load() != 2 || d.storeNeedsReopen.Load() {
		t.Fatalf("expected openCalls=2 storeNeedsReopen=false after cooldown, got open=%d needs=%v", openCalls.Load(), d.storeNeedsReopen.Load())
	}
	if st := d.Status(); st.Daemon == nil || st.Daemon.LastRepoError != "" {
		t.Fatalf("expected LastRepoError cleared after post-cooldown recovery, got %+v", st.Daemon)
	}
}

func TestDaemonAutoReopenFailedOpenRecoversWithoutWedging(t *testing.T) {
	d, repoDir := newReopenTestDaemon(t, true)
	ctx := context.Background()

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	d.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	advance := func(delta time.Duration) {
		mu.Lock()
		curNow = curNow.Add(delta)
		mu.Unlock()
	}

	var openCalls atomic.Int32
	d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
		if openCalls.Add(1) == 1 {
			return nil, errors.New("injected open failure")
		}
		return store.Open(cfg, ro)
	}

	var failSync atomic.Bool
	failSync.Store(true)
	d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		if failSync.Swap(false) {
			return ingest.RepoSyncStats{}, errors.New("collectionwal: recovery required; reopen required")
		}
		return ingest.SyncRepo(ctx, st, opts)
	}

	// 1. TriggerSync hits recovery required -> closes old store -> Open fails -> storeNeedsReopen=true, Store()=nil.
	if _, err := d.TriggerSync(ctx, true, false, false); err == nil || !strings.Contains(err.Error(), "injected open failure") {
		t.Fatalf("expected injected open failure error, got %v", err)
	}
	if d.Store() != nil || d.Engine() != nil {
		t.Fatalf("expected transient nil store/engine after failed open")
	}
	if !d.storeNeedsReopen.Load() {
		t.Fatal("expected storeNeedsReopen=true after failed open")
	}

	// Status() and /cli/query must guard cleanly when store/engine are transiently nil.
	st := d.Status()
	if st.RepoDir != repoDir || st.Daemon == nil || st.Daemon.LastRepoError == "" {
		t.Fatalf("unexpected Status() while store transiently nil: %+v", st)
	}
	req := httptest.NewRequest(http.MethodPost, "/cli/query", bytes.NewBufferString(`{"target":"code","query":"reopen_alpha_token"}`))
	rec := httptest.NewRecorder()
	d.handleCLIQuery(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected HTTP 500 when engine transiently nil, got %d", rec.Code)
	}

	// 2. Within cooldown, retry does not wedge in ErrClosed or panic.
	advance(2 * time.Second)
	if _, err := d.TriggerSync(ctx, true, false, false); err == nil || !strings.Contains(err.Error(), "cooldown") {
		t.Fatalf("expected cooldown error before 5s elapses, got %v", err)
	}
	if openCalls.Load() != 1 {
		t.Fatalf("expected openCalls=1 during cooldown, got %d", openCalls.Load())
	}

	// 3. After cooldown elapses, next tick reopens cleanly and searches work.
	advance(4 * time.Second)
	if err := os.WriteFile(filepath.Join(repoDir, "recovered.md"), []byte("# Recovered\n\nMarker post_failed_open_token_88.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("expected recovery after failed open + cooldown, got %v", err)
	}
	if openCalls.Load() != 2 || d.Store() == nil || d.storeNeedsReopen.Load() {
		t.Fatalf("expected openCalls=2 non-nil Store and storeNeedsReopen=false, got open=%d st=%v needs=%v",
			openCalls.Load(), d.Store(), d.storeNeedsReopen.Load())
	}
	if sRes, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "post_failed_open_token_88"}); err != nil || len(sRes.Hits) == 0 {
		t.Fatalf("expected post-recovery search hit, got res=%+v err=%v", sRes, err)
	}
}

func TestDaemonAutoReopenAllWritePaths(t *testing.T) {
	// Hermetic dummy token so CI runners without gh auth or GITHUB_TOKEN never shell out to gh.
	t.Setenv("GITHUB_TOKEN", "test-token")
	ctx := context.Background()
	reopenErr := errors.New("collectionwal: recovery required: command wal post-append failure; reopen required")

	t.Run("RunLexicalFirstSync_SyncRepo_GitHub_Maintain", func(t *testing.T) {
		d, _ := newReopenTestDaemon(t, true)
		d.reopenCooldown = 0
		d.cfg.SourceKind = config.SourceKindGitRepo
		d.cfg.DisableGitHub = false
		d.cfg.GitHubRepo = "org/repo"
		ghClient, err := ingest.NewGitHubClient("https://example.invalid/graphql")
		if err != nil {
			t.Fatal(err)
		}
		d.ghClient = ghClient

		var openCalls, repoCalls, ghCalls, maintCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}
		d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
			if repoCalls.Add(1) == 1 {
				return ingest.RepoSyncStats{}, reopenErr
			}
			return ingest.SyncRepo(ctx, st, opts)
		}
		d.syncGitHubFn = func(ctx context.Context, st *store.Store, client *ingest.GitHubClient, fromCache bool, opts ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
			if ghCalls.Add(1) == 1 {
				return ingest.GitHubSyncStats{}, reopenErr
			}
			return ingest.GitHubSyncStats{IssuesFetched: 1}, nil
		}
		d.maintainFn = func(ctx context.Context, st *store.Store, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
			if maintCalls.Add(1) == 1 {
				return collections.TextIndexMaintenanceManagerStats{}, reopenErr
			}
			return st.Maintain(ctx, force, compact)
		}

		if err := d.RunLexicalFirstSync(ctx); err != nil {
			t.Fatalf("RunLexicalFirstSync: %v", err)
		}
		if openCalls.Load() != 3 || repoCalls.Load() != 2 || ghCalls.Load() != 2 || maintCalls.Load() != 2 {
			t.Fatalf("unexpected call counts: open=%d repo=%d gh=%d maint=%d", openCalls.Load(), repoCalls.Load(), ghCalls.Load(), maintCalls.Load())
		}
		if st := d.Status(); st.Daemon.LastRepoError != "" || st.Daemon.LastGitHubError != "" {
			t.Fatalf("expected cleared errors after single retries, got %+v", st.Daemon)
		}
	})

	t.Run("RunEmbeddingBackfill_SyncRepo_GitHub_Maintain", func(t *testing.T) {
		d, _ := newReopenTestDaemon(t, true)
		d.reopenCooldown = 0
		d.cfg.SourceKind = config.SourceKindGitRepo
		d.cfg.DisableGitHub = false
		d.cfg.GitHubRepo = "org/repo"
		ghClient, err := ingest.NewGitHubClient("https://example.invalid/graphql")
		if err != nil {
			t.Fatal(err)
		}
		d.ghClient = ghClient

		var openCalls, repoCalls, ghCalls, maintCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}
		d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
			if repoCalls.Add(1) == 1 {
				return ingest.RepoSyncStats{}, reopenErr
			}
			return ingest.SyncRepo(ctx, st, opts)
		}
		d.syncGitHubFn = func(ctx context.Context, st *store.Store, client *ingest.GitHubClient, fromCache bool, opts ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
			if ghCalls.Add(1) == 1 {
				return ingest.GitHubSyncStats{}, reopenErr
			}
			return ingest.GitHubSyncStats{PRsFetched: 1}, nil
		}
		d.maintainFn = func(ctx context.Context, st *store.Store, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
			if maintCalls.Add(1) == 1 {
				return collections.TextIndexMaintenanceManagerStats{}, reopenErr
			}
			return st.Maintain(ctx, force, compact)
		}

		if err := d.RunEmbeddingBackfill(ctx, nil); err != nil {
			t.Fatalf("RunEmbeddingBackfill: %v", err)
		}
		if openCalls.Load() != 3 || repoCalls.Load() != 2 || ghCalls.Load() != 2 || maintCalls.Load() != 2 {
			t.Fatalf("unexpected call counts: open=%d repo=%d gh=%d maint=%d", openCalls.Load(), repoCalls.Load(), ghCalls.Load(), maintCalls.Load())
		}
	})

	t.Run("TriggerSync_GitHub_Maintain_And_Poller_And_Maintenance", func(t *testing.T) {
		d, _ := newReopenTestDaemon(t, true)
		d.reopenCooldown = 0
		d.cfg.SourceKind = config.SourceKindGitRepo
		d.cfg.DisableGitHub = false
		d.cfg.GitHubRepo = "org/repo"
		ghClient, err := ingest.NewGitHubClient("https://example.invalid/graphql")
		if err != nil {
			t.Fatal(err)
		}
		d.ghClient = ghClient

		var openCalls, ghCalls, maintCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}
		d.syncGitHubFn = func(ctx context.Context, st *store.Store, client *ingest.GitHubClient, fromCache bool, opts ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
			n := ghCalls.Add(1)
			if n == 1 || n == 3 {
				return ingest.GitHubSyncStats{}, reopenErr
			}
			return ingest.GitHubSyncStats{IssuesFetched: 1}, nil
		}
		d.maintainFn = func(ctx context.Context, st *store.Store, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
			n := maintCalls.Add(1)
			if n == 1 || n == 3 {
				return collections.TextIndexMaintenanceManagerStats{}, reopenErr
			}
			return st.Maintain(ctx, force, compact)
		}

		// TriggerSync GitHub + Maintain
		if _, err := d.TriggerSync(ctx, false, true, true); err != nil {
			t.Fatalf("TriggerSync(gh, maintain): %v", err)
		}
		if openCalls.Load() != 2 || ghCalls.Load() != 2 || maintCalls.Load() != 2 {
			t.Fatalf("TriggerSync unexpected counts: open=%d gh=%d maint=%d", openCalls.Load(), ghCalls.Load(), maintCalls.Load())
		}

		// runGitHubPollTick
		d.runGitHubPollTick(ctx)
		if openCalls.Load() != 3 || ghCalls.Load() != 4 {
			t.Fatalf("runGitHubPollTick unexpected counts: open=%d gh=%d", openCalls.Load(), ghCalls.Load())
		}
		if st := d.Status(); st.Daemon.LastGitHubError != "" {
			t.Fatalf("expected LastGitHubError cleared, got %+v", st.Daemon)
		}
	})

	t.Run("runRepoWatcher_SyncRepoPaths_NoRequeueOnSingleRetrySuccess", func(t *testing.T) {
		d, repoDir := newReopenTestDaemon(t, false)
		d.reopenCooldown = 0

		var openCalls, pathCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}
		d.syncRepoPathsFn = func(ctx context.Context, st *store.Store, paths []string, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
			if pathCalls.Add(1) == 1 {
				return ingest.RepoSyncStats{}, reopenErr
			}
			return ingest.SyncRepoPaths(ctx, st, paths, opts)
		}

		wCtx, cancel := context.WithCancel(ctx)
		waitBG := d.StartBackgroundSync(wCtx)
		defer func() {
			cancel()
			waitBG()
		}()

		// Wait until watcher is active before writing file.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if st := d.Status(); st.Daemon != nil && st.Daemon.Watching {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}

		if err := os.WriteFile(filepath.Join(repoDir, "watch_reopen.md"), []byte("# Watch\n\nToken watch_reopen_marker_512.\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		deadline = time.Now().Add(10 * time.Second)
		found := false
		for time.Now().Before(deadline) {
			if eng := d.Engine(); eng != nil {
				if res, err := eng.SearchCode(ctx, search.CodeOptions{Query: "watch_reopen_marker_512"}); err == nil && len(res.Hits) > 0 {
					found = true
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !found {
			t.Fatal("timed out waiting for watch_reopen.md to be indexed via SyncRepoPaths single-retry reopen")
		}
		// Wait slightly longer than debounce to verify pendingPaths were NOT requeued.
		time.Sleep(250 * time.Millisecond)
		if openCalls.Load() != 1 {
			t.Fatalf("expected openCalls=1, got %d", openCalls.Load())
		}
		if pathCalls.Load() != 2 {
			t.Fatalf("expected pathCalls=2 (1 failure + 1 immediate retry, no requeue), got %d", pathCalls.Load())
		}
		if st := d.Status(); st.Daemon == nil || st.Daemon.LastRepoError != "" {
			t.Fatalf("expected LastRepoError cleared after watcher single retry, got %+v", st.Daemon)
		}
	})
}

func TestDaemonAutoReopenConcurrentReadsAndCloseUnderRace(t *testing.T) {
	d, _ := newReopenTestDaemon(t, true)
	d.reopenCooldown = 0

	var failNext atomic.Bool
	d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		if failNext.Swap(false) {
			return ingest.RepoSyncStats{}, errors.New("collectionwal: recovery required; reopen required")
		}
		return ingest.SyncRepo(ctx, st, opts)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				_ = d.Status()
				_ = d.Store()
				_ = d.Memory()
				if eng := d.Engine(); eng != nil {
					_, _ = eng.SearchCode(ctx, search.CodeOptions{Query: "reopen_alpha_token"})
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}

	for i := 0; i < 3; i++ {
		failNext.Store(true)
		if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
			cancel()
			wg.Wait()
			t.Fatalf("TriggerSync #%d: %v", i, err)
		}
	}

	cancel()
	wg.Wait()
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestDaemonAutoReopenGitPollAndMaintenanceRecovery(t *testing.T) {
	t.Run("pollGitAndSync_recovers_pending_reopen_on_unchanged_remote", func(t *testing.T) {
		_, mirrorDir := setupInternalMirror(t)
		_, d := openInternalDaemon(t, mirrorDir, 0, true)
		t.Cleanup(func() { _ = d.Close() })

		var openCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}
		d.reopenCooldown = 0
		origStore := d.Store()
		d.storeNeedsReopen.Store(true)

		pullRes, _, pullErr, syncErr := d.pollGitAndSync(context.Background(), false)
		if pullErr != nil {
			t.Fatalf("pollGitAndSync pullErr: %v", pullErr)
		}
		if pullRes != nil && pullRes.Updated {
			t.Fatalf("expected unchanged remote pull result, got %+v", pullRes)
		}
		if syncErr != nil {
			t.Fatalf("pollGitAndSync syncErr after pending reopen: %v", syncErr)
		}
		if openCalls.Load() != 1 {
			t.Fatalf("expected openCalls=1, got %d", openCalls.Load())
		}
		if d.storeNeedsReopen.Load() {
			t.Fatal("expected storeNeedsReopen cleared after pollGitAndSync recovery")
		}
		if d.Store() == nil || d.Store() == origStore {
			t.Fatal("expected active store swapped after pollGitAndSync recovery")
		}
	})

	t.Run("recoverPendingStoreReopen_recovers_pending_reopen_when_clean", func(t *testing.T) {
		d, _ := newReopenTestDaemon(t, true)
		var openCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}
		d.reopenCooldown = 0
		origStore := d.Store()
		d.storeNeedsReopen.Store(true)

		d.recoverPendingStoreReopen(context.Background())

		if openCalls.Load() != 1 {
			t.Fatalf("expected openCalls=1 during recoverPendingStoreReopen, got %d", openCalls.Load())
		}
		if d.storeNeedsReopen.Load() {
			t.Fatal("expected storeNeedsReopen cleared after recoverPendingStoreReopen recovery")
		}
		if d.Store() == nil || d.Store() == origStore {
			t.Fatal("expected active store swapped after recoverPendingStoreReopen recovery")
		}
	})

	t.Run("StartBackgroundSync_event_driven_store_reopen_recovery", func(t *testing.T) {
		d, _ := newReopenTestDaemon(t, true)
		var openCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}
		d.reopenCooldown = 20 * time.Millisecond
		origStore := d.Store()

		bgCtx, cancel := context.WithCancel(context.Background())
		waitBG := d.StartBackgroundSync(bgCtx)
		defer func() {
			cancel()
			waitBG()
		}()

		d.storeNeedsReopen.Store(true)
		d.notifyStoreReopenPending()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if openCalls.Load() >= 1 && !d.storeNeedsReopen.Load() && d.Store() != nil && d.Store() != origStore {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if openCalls.Load() != 1 || d.storeNeedsReopen.Load() || d.Store() == nil || d.Store() == origStore {
			t.Fatalf("expected background reopen recovery, got openCalls=%d needsReopen=%v swapped=%v",
				openCalls.Load(), d.storeNeedsReopen.Load(), d.Store() != nil && d.Store() != origStore)
		}
	})
}

func TestDaemonAutoReopenPersistsStoreNeedsReopenOnCanceledContext(t *testing.T) {
	t.Run("runStoreWriteLocked_cancels_before_recoverStoreLocked", func(t *testing.T) {
		d, _ := newReopenTestDaemon(t, true)
		d.reopenCooldown = 0
		var openCalls atomic.Int32
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openCalls.Add(1)
			return store.Open(cfg, ro)
		}

		syncCtx, cancel := context.WithCancel(context.Background())
		var syncCalls atomic.Int32
		d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
			if syncCalls.Add(1) == 1 {
				cancel()
				return ingest.RepoSyncStats{}, errors.New("collectionwal: recovery required: command wal post-append failure; reopen required")
			}
			return ingest.SyncRepo(ctx, st, opts)
		}

		if _, err := d.TriggerSync(syncCtx, true, false, false); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
			t.Fatalf("expected context canceled error from TriggerSync when ctx cancels before reopen, got %v", err)
		}
		if openCalls.Load() != 0 {
			t.Fatalf("expected openCalls=0 while ctx was canceled, got %d", openCalls.Load())
		}
		if !d.storeNeedsReopen.Load() {
			t.Fatal("expected storeNeedsReopen=true to persist after canceled recovery")
		}

		// Subsequent tick with a fresh context must observe storeNeedsReopen=true, reopen, and clear it.
		if _, err := d.TriggerSync(context.Background(), true, false, false); err != nil {
			t.Fatalf("follow-up TriggerSync failed: %v", err)
		}
		if openCalls.Load() != 1 {
			t.Fatalf("expected follow-up TriggerSync to reopen once, got openCalls=%d", openCalls.Load())
		}
		if d.storeNeedsReopen.Load() {
			t.Fatal("expected storeNeedsReopen cleared after follow-up recovery")
		}
	})

	t.Run("direct_recoverStoreLocked_canceled_ctx_persists_flag", func(t *testing.T) {
		d, _ := newReopenTestDaemon(t, true)
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		d.syncMu.Lock()
		err := d.recoverStoreLocked(canceledCtx)
		d.syncMu.Unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !d.storeNeedsReopen.Load() {
			t.Fatal("expected storeNeedsReopen=true when recoverStoreLocked exits early on canceled ctx")
		}
	})
}

func TestDaemonVectorWarmupLifecycleAndCancellation(t *testing.T) {
	ctx := context.Background()

	t.Run("triggers_and_cancels_on_close_and_reopen", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "doc.md"), []byte("# Warmup\n\nLifecycle warmup test content.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db")
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.GitPollInterval = 0
		cfg.MaintainInterval = 0
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 16,
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			_ = st.Close()
			t.Fatalf("SyncRepo: %v", err)
		}
		if _, err := st.Maintain(ctx, true, false); err != nil {
			_ = st.Close()
			t.Fatalf("Maintain: %v", err)
		}

		d, err := New(st, Options{Logf: t.Logf})
		if err != nil {
			_ = st.Close()
			t.Fatalf("daemon.New: %v", err)
		}
		defer func() { _ = d.Close() }()
		d.reopenCooldown = 0

		var (
			mu            sync.Mutex
			warmupCalls   int
			warmupStores  []*store.Store
			blockCh       chan struct{}
			startedCh     chan struct{}
			exitedBefore  atomic.Bool
			openAfterExit atomic.Bool
		)
		d.warmupFn = func(wCtx context.Context, wSt *store.Store) error {
			mu.Lock()
			warmupCalls++
			callNum := warmupCalls
			warmupStores = append(warmupStores, wSt)
			blk := blockCh
			started := startedCh
			mu.Unlock()

			if started != nil {
				close(started)
			}
			if blk != nil {
				select {
				case <-blk:
				case <-wCtx.Done():
					if callNum == 1 {
						exitedBefore.Store(true)
					}
					return wCtx.Err()
				}
			}
			return wSt.WarmupVectorIndex(wCtx)
		}

		// 1. daemon.New must NEVER launch warm-up.
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		gotAtNew := warmupCalls
		mu.Unlock()
		if gotAtNew != 0 {
			t.Fatalf("expected 0 warm-up calls after daemon.New, got %d", gotAtNew)
		}

		// 2. StartBackgroundSync triggers warm-up (covers --skip-initial-sync).
		bgCtx, bgCancel := context.WithCancel(ctx)
		waitBG := d.StartBackgroundSync(bgCtx)
		bgCancel()
		waitBG()
		mu.Lock()
		gotAfterBG := warmupCalls
		mu.Unlock()
		if gotAfterBG != 1 {
			t.Fatalf("expected 1 warm-up call after StartBackgroundSync, got %d", gotAfterBG)
		}

		// 3. RunEmbeddingBackfill triggers warm-up.
		if err := d.RunEmbeddingBackfill(ctx, nil); err != nil {
			t.Fatalf("RunEmbeddingBackfill: %v", err)
		}
		d.cancelAndWaitWarmup()
		mu.Lock()
		gotAfterBackfill := warmupCalls
		mu.Unlock()
		if gotAfterBackfill != 2 {
			t.Fatalf("expected 2 warm-up calls after RunEmbeddingBackfill, got %d", gotAfterBackfill)
		}

		// 4. Blocking warm-up started by StartInitialSync cancels and finishes BEFORE oldStore.Close() in recoverStoreLocked().
		mu.Lock()
		warmupCalls = 0
		warmupStores = nil
		blockCh = make(chan struct{})
		startedCh = make(chan struct{})
		mu.Unlock()

		origStore := d.Store()
		d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
			openAfterExit.Store(exitedBefore.Load())
			return store.Open(cfg, ro)
		}

		waitInit := d.StartInitialSync(ctx)
		waitInit()
		<-startedCh

		// Reset started/block so post-reopen warm-up runs quickly or blocks until Close().
		postStarted := make(chan struct{})
		postBlock := make(chan struct{})
		mu.Lock()
		blockCh = postBlock
		startedCh = postStarted
		mu.Unlock()

		d.syncMu.Lock()
		recErr := d.recoverStoreLocked(ctx)
		d.syncMu.Unlock()
		if recErr != nil {
			t.Fatalf("recoverStoreLocked: %v", recErr)
		}
		if !exitedBefore.Load() || !openAfterExit.Load() {
			t.Fatalf("expected prior warm-up to cancel and exit before oldStore.Close/openStore (exited=%v openAfterExit=%v)",
				exitedBefore.Load(), openAfterExit.Load())
		}
		<-postStarted
		newStore := d.Store()
		if newStore == nil || newStore == origStore {
			t.Fatalf("expected new active store after reopen")
		}

		// 5. Daemon.Close() cancels the post-reopen blocking warm-up and awaits warmupWG cleanly.
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- d.Close()
		}()
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Daemon.Close: %v", err)
			}
		case <-time.After(5 * time.Second):
			close(postBlock)
			t.Fatal("Daemon.Close hung waiting for blocking warm-up cancellation")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(warmupStores) != 2 || warmupStores[0] != origStore || warmupStores[1] != newStore {
			t.Fatalf("expected warm-up on origStore then newStore, got %v", warmupStores)
		}
	})

	t.Run("real_store_warmup_end_to_end_race", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "real.md"), []byte("# Real\n\nReal WarmupVectorIndex race coverage.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(t.TempDir(), "db-real")
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.GitPollInterval = 0
		cfg.MaintainInterval = 0
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 16,
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		d, err := New(st, Options{Logf: t.Logf})
		if err != nil {
			_ = st.Close()
			t.Fatalf("daemon.New: %v", err)
		}
		defer func() { _ = d.Close() }()
		d.reopenCooldown = 0

		waitInit := d.StartInitialSync(ctx)
		waitInit()

		bgCtx, bgCancel := context.WithCancel(ctx)
		waitBG := d.StartBackgroundSync(bgCtx)

		d.syncMu.Lock()
		recErr := d.recoverStoreLocked(ctx)
		d.syncMu.Unlock()
		if recErr != nil {
			bgCancel()
			waitBG()
			t.Fatalf("recoverStoreLocked: %v", recErr)
		}

		bgCancel()
		waitBG()
		if err := d.Close(); err != nil {
			t.Fatalf("Daemon.Close: %v", err)
		}
	})
}

func TestDaemonReopenBackoffDelay(t *testing.T) {
	cases := []struct {
		name     string
		base     time.Duration
		max      time.Duration
		failures int64
		want     time.Duration
	}{
		{name: "zero_failures", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 0, want: 5 * time.Second},
		{name: "failure_1", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 1, want: 5 * time.Second},
		{name: "failure_2", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 2, want: 10 * time.Second},
		{name: "failure_3", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 3, want: 20 * time.Second},
		{name: "failure_4", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 4, want: 40 * time.Second},
		{name: "failure_5", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 5, want: 80 * time.Second},
		{name: "failure_6", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 6, want: 160 * time.Second},
		{name: "failure_7_capped", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 7, want: 5 * time.Minute},
		{name: "failure_100_capped", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: 100, want: 5 * time.Minute},
		{name: "max_int64_no_overflow", base: defaultReopenCooldown, max: defaultMaxReopenCooldown, failures: math.MaxInt64, want: 5 * time.Minute},
		{name: "disabled", base: 0, max: defaultMaxReopenCooldown, failures: 5, want: 0},
		{name: "max_below_base", base: 10 * time.Minute, max: 5 * time.Minute, failures: 3, want: 10 * time.Minute},
		{name: "odd_max_cap", base: 50 * time.Millisecond, max: 301 * time.Millisecond, failures: 4, want: 301 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Daemon{
				reopenCooldown:    tc.base,
				reopenMaxCooldown: tc.max,
			}
			if got := d.reopenBackoffDelay(tc.failures); got != tc.want {
				t.Fatalf("reopenBackoffDelay(%d) = %s, want %s", tc.failures, got, tc.want)
			}
		})
	}
}

func TestDaemonAutoReopenExponentialBackoffAndReset(t *testing.T) {
	d, _ := newReopenTestDaemon(t, true)
	ctx := context.Background()

	var mu sync.Mutex
	curNow := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
	d.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	advance := func(delta time.Duration) {
		mu.Lock()
		curNow = curNow.Add(delta)
		mu.Unlock()
	}

	var openCalls atomic.Int32
	var shouldFail atomic.Bool
	var openDuration atomic.Int64
	shouldFail.Store(true)
	d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
		openCalls.Add(1)
		if dur := time.Duration(openDuration.Load()); dur > 0 {
			advance(dur)
		}
		if shouldFail.Load() {
			return nil, errors.New("injected wal replay failure")
		}
		return store.Open(cfg, ro)
	}

	var failSync atomic.Bool
	failSync.Store(true)
	d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		if failSync.Swap(false) {
			return ingest.RepoSyncStats{}, errors.New("collectionwal: recovery required; reopen required")
		}
		return ingest.SyncRepo(ctx, st, opts)
	}

	wantBackoffs := []time.Duration{
		5 * time.Second,
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		80 * time.Second,
		160 * time.Second,
		5 * time.Minute,
		5 * time.Minute,
	}

	for i, wantWait := range wantBackoffs {
		failNum := i + 1
		var err error
		if i == 0 {
			_, err = d.TriggerSync(ctx, true, false, false)
		} else {
			d.syncMu.Lock()
			err = d.ensureStoreOpenLocked(ctx)
			d.syncMu.Unlock()
		}
		if err == nil || !strings.Contains(err.Error(), "injected wal replay failure") {
			t.Fatalf("failure %d: expected injected failure, got %v", failNum, err)
		}
		wantFailTag := fmt.Sprintf("failure %d", failNum)
		if !strings.Contains(err.Error(), wantFailTag) || !strings.Contains(err.Error(), wantWait.String()) {
			t.Fatalf("failure %d: expected error to contain %q and %q, got %v", failNum, wantFailTag, wantWait.String(), err)
		}
		if gotCalls := int(openCalls.Load()); gotCalls != failNum {
			t.Fatalf("failure %d: expected openCalls=%d, got %d", failNum, failNum, gotCalls)
		}
		if gotWait := d.nextReopenLoopWait(); gotWait != wantWait {
			t.Fatalf("failure %d: nextReopenLoopWait() = %s, want %s", failNum, gotWait, wantWait)
		}

		// Just before backoff expires, reopen must be suppressed.
		advance(wantWait - time.Second)
		d.syncMu.Lock()
		cdErr := d.ensureStoreOpenLocked(ctx)
		d.syncMu.Unlock()
		if cdErr == nil || !strings.Contains(cdErr.Error(), "store reopen cooldown active") || !strings.Contains(cdErr.Error(), wantFailTag) {
			t.Fatalf("failure %d: expected cooldown error containing %q, got %v", failNum, wantFailTag, cdErr)
		}
		if gotCalls := int(openCalls.Load()); gotCalls != failNum {
			t.Fatalf("failure %d: reopen was not suppressed during backoff (openCalls=%d)", failNum, gotCalls)
		}
		if gotWait := d.nextReopenLoopWait(); gotWait != time.Second {
			t.Fatalf("failure %d: remaining nextReopenLoopWait() = %s, want 1s", failNum, gotWait)
		}
		advance(time.Second)
	}

	// Simulate a slow failed replay (15s): backoff must measure from failure completion time.
	openDuration.Store(int64(15 * time.Second))
	d.syncMu.Lock()
	slowErr := d.ensureStoreOpenLocked(ctx)
	d.syncMu.Unlock()
	openDuration.Store(0)
	if slowErr == nil || !strings.Contains(slowErr.Error(), "failure 9") {
		t.Fatalf("expected slow failure 9 error, got %v", slowErr)
	}
	if gotWait := d.nextReopenLoopWait(); gotWait != 5*time.Minute {
		t.Fatalf("expected full 5m cooldown after slow failure completion, got %s", gotWait)
	}
	advance(5*time.Minute - time.Second)
	d.syncMu.Lock()
	stillCoolingErr := d.ensureStoreOpenLocked(ctx)
	d.syncMu.Unlock()
	if stillCoolingErr == nil || !strings.Contains(stillCoolingErr.Error(), "cooldown") {
		t.Fatalf("expected cooldown still active 1s before completion+5m, got %v", stillCoolingErr)
	}
	advance(time.Second)

	// Successful reopen resets failure count back to 0.
	shouldFail.Store(false)
	d.syncMu.Lock()
	okErr := d.ensureStoreOpenLocked(ctx)
	d.syncMu.Unlock()
	if okErr != nil {
		t.Fatalf("expected successful reopen after backoff, got %v", okErr)
	}
	d.reopenMu.Lock()
	failsAfterSuccess := d.reopenFailures
	d.reopenMu.Unlock()
	if failsAfterSuccess != 0 || d.storeNeedsReopen.Load() || d.Store() == nil {
		t.Fatalf("expected reopen state reset after success, got fails=%d needs=%v store=%v",
			failsAfterSuccess, d.storeNeedsReopen.Load(), d.Store())
	}

	// Next failure after the initial base cooldown must restart at failure 1 (5s), not 5m.
	advance(5 * time.Second)
	shouldFail.Store(true)
	failSync.Store(true)
	_, resetErr := d.TriggerSync(ctx, true, false, false)
	if resetErr == nil || !strings.Contains(resetErr.Error(), "failure 1") || !strings.Contains(resetErr.Error(), "5s") {
		t.Fatalf("expected backoff reset to failure 1 (5s) after prior success, got %v", resetErr)
	}
	if gotWait := d.nextReopenLoopWait(); gotWait != 5*time.Second {
		t.Fatalf("expected nextReopenLoopWait()=5s after reset, got %s", gotWait)
	}
}

func TestDaemonReopenBackoffConcurrentRace(t *testing.T) {
	d, _ := newReopenTestDaemon(t, true)
	d.reopenCooldown = 10 * time.Millisecond
	d.reopenMaxCooldown = 40 * time.Millisecond

	var openCalls atomic.Int32
	d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
		if openCalls.Add(1) <= 3 {
			return nil, errors.New("transient reopen failure")
		}
		return store.Open(cfg, ro)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runStoreReopenLoop(ctx)
	}()

	d.storeNeedsReopen.Store(true)
	d.notifyStoreReopenPending()

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = d.nextReopenLoopWait()
				d.recoverPendingStoreReopen(ctx)
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !d.storeNeedsReopen.Load() && d.Store() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	wg.Wait()

	if d.storeNeedsReopen.Load() || d.Store() == nil {
		t.Fatalf("expected eventual recovery under concurrent access, openCalls=%d needsReopen=%v store=%v",
			openCalls.Load(), d.storeNeedsReopen.Load(), d.Store())
	}
	d.reopenMu.Lock()
	fails := d.reopenFailures
	d.reopenMu.Unlock()
	if fails != 0 {
		t.Fatalf("expected reopenFailures=0 after recovery, got %d", fails)
	}
}

func TestDaemonReopenLoopInterruptsStaleBackoffTimerOnReset(t *testing.T) {
	d, _ := newReopenTestDaemon(t, true)
	d.reopenCooldown = 40 * time.Millisecond
	d.reopenMaxCooldown = 5 * time.Second

	var openCalls atomic.Int32
	d.openStoreFn = func(cfg config.Config, ro bool) (*store.Store, error) {
		openCalls.Add(1)
		return store.Open(cfg, ro)
	}

	// Put daemon in a capped long-backoff state (5s) so runStoreReopenLoop parks on a ~5s timer.
	d.reopenMu.Lock()
	d.reopenFailures = 8
	d.lastReopenAttempt = time.Now()
	d.reopenMu.Unlock()
	d.storeNeedsReopen.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		d.runStoreReopenLoop(ctx)
	}()

	// Give runStoreReopenLoop time to schedule the stale 5s timer.
	time.Sleep(30 * time.Millisecond)

	// Simulate a successful foreground reopen resetting backoff back to base (40ms).
	d.reopenMu.Lock()
	d.lastReopenAttempt = time.Now().Add(-6 * time.Second)
	d.reopenMu.Unlock()
	d.syncMu.Lock()
	err := d.recoverStoreLocked(ctx)
	d.syncMu.Unlock()
	if err != nil {
		t.Fatalf("foreground recoverStoreLocked failed: %v", err)
	}
	if openCalls.Load() != 1 {
		t.Fatalf("expected openCalls=1 after foreground reopen, got %d", openCalls.Load())
	}

	// Trigger a new pending reopen; the background loop must interrupt the stale 5s timer
	// and recover promptly on the reset 40ms cooldown (well before 1s).
	d.storeNeedsReopen.Store(true)
	d.notifyStoreReopenPending()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if openCalls.Load() >= 2 && !d.storeNeedsReopen.Load() && d.Store() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-loopDone

	if openCalls.Load() < 2 || d.storeNeedsReopen.Load() || d.Store() == nil {
		t.Fatalf("expected stale 5s backoff timer to be interrupted after reset, got openCalls=%d needsReopen=%v store=%v",
			openCalls.Load(), d.storeNeedsReopen.Load(), d.Store())
	}
}
