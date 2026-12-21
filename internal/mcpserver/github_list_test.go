package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

type fakeGHRefreshCtrl struct {
	mu           sync.Mutex
	calls        atomic.Int64
	lastDoRepo   atomic.Bool
	lastDoGitHub atomic.Bool
	lastDoMaint  atomic.Bool
	onSync       func(ctx context.Context) error
}

func (f *fakeGHRefreshCtrl) Status() daemon.StatusReport {
	return daemon.StatusReport{}
}

func (f *fakeGHRefreshCtrl) TriggerSync(ctx context.Context, doRepo, doGitHub, doMaintain bool) (daemon.SyncResult, error) {
	f.calls.Add(1)
	f.lastDoRepo.Store(doRepo)
	f.lastDoGitHub.Store(doGitHub)
	f.lastDoMaint.Store(doMaintain)
	f.mu.Lock()
	fn := f.onSync
	f.mu.Unlock()
	if fn != nil {
		if err := fn(ctx); err != nil {
			return daemon.SyncResult{}, err
		}
	}
	return daemon.SyncResult{}, nil
}

func openSeededGHStore(t *testing.T, repoSlug string, syncedAt time.Time, items []ingest.GitHubItem) *store.Store {
	t.Helper()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = repoSlug
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if len(items) > 0 {
		if _, _, err := ingest.IndexGitHubItems(context.Background(), st, items); err != nil {
			t.Fatalf("IndexGitHubItems: %v", err)
		}
	}
	if !syncedAt.IsZero() {
		if err := st.PutSyncState("github", store.SyncStateRecord{
			SchemaVersion: store.SchemaVersion,
			GitHubRepo:    repoSlug,
			IssuesCount:   len(items),
			SyncedAt:      syncedAt.UTC(),
		}); err != nil {
			t.Fatalf("PutSyncState: %v", err)
		}
	}
	return st
}

func TestMCPListGitHubOpenSingleAndMultiRepo(t *testing.T) {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	stA := openSeededGHStore(t, "snissn/repo-a", time.Now().UTC().Add(-10*time.Second), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "A_1",
			Number:    1,
			Title:     "Repo A older open issue",
			Body:      "Repo A issue #1 body",
			State:     "open",
			Author:    "alice",
			URL:       "https://github.com/snissn/repo-a/issues/1",
			Labels:    []string{"bug"},
			CreatedAt: base.Add(-4 * time.Hour),
			UpdatedAt: base.Add(-3 * time.Hour),
		},
		{
			Kind:      "pr",
			NodeID:    "A_2",
			Number:    2,
			Title:     "Repo A newest open PR",
			Body:      "Repo A PR #2 body",
			State:     "open",
			Author:    "bob",
			URL:       "https://github.com/snissn/repo-a/pull/2",
			Labels:    []string{"perf"},
			CreatedAt: base.Add(-2 * time.Hour),
			UpdatedAt: base,
		},
		{
			Kind:      "issue",
			NodeID:    "A_3",
			Number:    3,
			Title:     "Repo A closed issue",
			Body:      "Closed",
			State:     "closed",
			Author:    "alice",
			URL:       "https://github.com/snissn/repo-a/issues/3",
			CreatedAt: base.Add(-10 * time.Hour),
			UpdatedAt: base.Add(-9 * time.Hour),
		},
	})
	stB := openSeededGHStore(t, "snissn/repo-b", time.Now().UTC().Add(-20*time.Second), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "B_10",
			Number:    10,
			Title:     "Repo B middle open issue",
			Body:      "Repo B issue #10 body",
			State:     "open",
			Author:    "carol",
			URL:       "https://github.com/snissn/repo-b/issues/10",
			Labels:    []string{"bug"},
			CreatedAt: base.Add(-2 * time.Hour),
			UpdatedAt: base.Add(-1 * time.Hour),
		},
	})

	// 1. Single-repo mode.
	singleSrv := New(stA, nil)
	txt, isErr := callToolJSON(t, singleSrv, "list_github_open", map[string]any{
		"include_body_preview": true,
	})
	if isErr {
		t.Fatalf("single-repo list_github_open error: %s", txt)
	}
	var singleResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &singleResp); err != nil {
		t.Fatalf("unmarshal singleResp: %v", err)
	}
	if len(singleResp.Items) != 2 || singleResp.Items[0].Number != 2 || singleResp.Items[1].Number != 1 {
		t.Fatalf("unexpected single-repo items: %+v", singleResp.Items)
	}
	if singleResp.Items[0].BodyPreview == "" {
		t.Fatalf("expected body_preview populated")
	}

	// 2. Multi-repo fan-out mode (list_github_open).
	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/repo-a", Store: stA},
		{Name: "snissn/repo-b", Store: stB},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr = callToolJSON(t, multiSrv, "list_github_open", map[string]any{})
	if isErr {
		t.Fatalf("multi-repo list_github_open error: %s", txt)
	}
	var multiResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &multiResp); err != nil {
		t.Fatalf("unmarshal multiResp: %v", err)
	}
	if multiResp.TotalMatching != 3 || len(multiResp.Items) != 3 {
		t.Fatalf("expected 3 merged open items across repos, got total=%d len=%d items=%+v", multiResp.TotalMatching, len(multiResp.Items), multiResp.Items)
	}
	// Expected cross-repo order: repo-a #2 (base) > repo-b #10 (base-1h) > repo-a #1 (base-3h).
	if multiResp.Items[0].Repo != "snissn/repo-a" || multiResp.Items[0].Number != 2 ||
		multiResp.Items[1].Repo != "snissn/repo-b" || multiResp.Items[1].Number != 10 ||
		multiResp.Items[2].Repo != "snissn/repo-a" || multiResp.Items[2].Number != 1 {
		t.Fatalf("unexpected cross-repo order: %+v", multiResp.Items)
	}

	// Single-repo filter inside multi-repo server.
	txt, isErr = callToolJSON(t, multiSrv, "list_github_open", map[string]any{
		"repo": "snissn/repo-b",
	})
	if isErr {
		t.Fatalf("multi-repo single target error: %s", txt)
	}
	var oneResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &oneResp); err != nil {
		t.Fatalf("unmarshal oneResp: %v", err)
	}
	if len(oneResp.Items) != 1 || oneResp.Items[0].Repo != "snissn/repo-b" || oneResp.Items[0].Number != 10 {
		t.Fatalf("unexpected single-target multi-repo result: %+v", oneResp)
	}

	// 3. Empty-query multi-repo search_github preserves exact cross-repo updated_at DESC ordering!
	txt, isErr = callToolJSON(t, multiSrv, "search_github", map[string]any{
		"state": "open",
	})
	if isErr {
		t.Fatalf("empty-query multi-repo search_github error: %s", txt)
	}
	var ghResp search.Response
	if err := json.Unmarshal([]byte(txt), &ghResp); err != nil {
		t.Fatalf("unmarshal ghResp: %v", err)
	}
	if ghResp.Mode != "indexed_list" {
		t.Fatalf("expected mode=indexed_list, got %q", ghResp.Mode)
	}
	if len(ghResp.Hits) != 3 {
		t.Fatalf("expected 3 hits, got %d: %+v", len(ghResp.Hits), ghResp.Hits)
	}
	if ghResp.Hits[0].Repo != "snissn/repo-a" || ghResp.Hits[0].Number != 2 ||
		ghResp.Hits[1].Repo != "snissn/repo-b" || ghResp.Hits[1].Number != 10 ||
		ghResp.Hits[2].Repo != "snissn/repo-a" || ghResp.Hits[2].Number != 1 {
		t.Fatalf("empty-query multi-repo search_github cross-repo order mismatch: %+v", ghResp.Hits)
	}

	// 4. Multi-repo equal-timestamp tie-break: Number DESC on indexed_list (even when higher number is in lexicographically later repo).
	tieTS := time.Date(2026, 11, 1, 18, 0, 0, 0, time.UTC)
	stTieA := openSeededGHStore(t, "snissn/alpha", time.Now().UTC(), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "TA_5",
			Number:    5,
			Title:     "Alpha issue #5 at tie timestamp",
			Body:      "Body #5",
			State:     "open",
			Author:    "alice",
			CreatedAt: tieTS,
			UpdatedAt: tieTS,
		},
	})
	stTieB := openSeededGHStore(t, "snissn/zeta", time.Now().UTC(), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "TB_50",
			Number:    50,
			Title:     "Zeta issue #50 at tie timestamp",
			Body:      "Body #50",
			State:     "open",
			Author:    "bob",
			CreatedAt: tieTS,
			UpdatedAt: tieTS,
		},
	})
	tieSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/alpha", Store: stTieA},
		{Name: "snissn/zeta", Store: stTieB},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti tieSrv: %v", err)
	}
	txt, isErr = callToolJSON(t, tieSrv, "search_github", map[string]any{"state": "open"})
	if isErr {
		t.Fatalf("tie-break search_github error: %s", txt)
	}
	var tieResp search.Response
	if err := json.Unmarshal([]byte(txt), &tieResp); err != nil {
		t.Fatalf("unmarshal tieResp: %v", err)
	}
	if tieResp.Mode != "indexed_list" || len(tieResp.Hits) != 2 {
		t.Fatalf("unexpected tieResp: mode=%q hits=%+v", tieResp.Mode, tieResp.Hits)
	}
	if tieResp.Hits[0].Number != 50 || tieResp.Hits[0].Repo != "snissn/zeta" ||
		tieResp.Hits[1].Number != 5 || tieResp.Hits[1].Repo != "snissn/alpha" {
		t.Fatalf("expected Number DESC tie-break (#50 zeta before #5 alpha), got %+v", tieResp.Hits)
	}
}

func TestMCPListGitHubOpenMaxAgeSecAndSingleFlight(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	st := openSeededGHStore(t, "snissn/sf-repo", time.Now().UTC().Add(-5*time.Second), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "SF_1",
			Number:    1,
			Title:     "Cached open issue",
			Body:      "Initial cached issue.",
			State:     "open",
			Author:    "alice",
			URL:       "https://github.com/snissn/sf-repo/issues/1",
			CreatedAt: base.Add(-2 * time.Hour),
			UpdatedAt: base.Add(-1 * time.Hour),
		},
	})

	ctrl := &fakeGHRefreshCtrl{}
	srv := New(st, ctrl)

	// 1. Fresh cache (age ~5s < max_age_sec=60) skips TriggerSync.
	txt, isErr := callToolJSON(t, srv, "list_github_open", map[string]any{
		"max_age_sec": 60,
	})
	if isErr {
		t.Fatalf("fresh list_github_open error: %s", txt)
	}
	var freshResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &freshResp); err != nil {
		t.Fatalf("unmarshal freshResp: %v", err)
	}
	if freshResp.Refreshed || ctrl.calls.Load() != 0 {
		t.Fatalf("expected fresh cache to skip TriggerSync: refreshed=%v calls=%d", freshResp.Refreshed, ctrl.calls.Load())
	}

	// 1b. Huge max_age_sec (9223372037, which overflows int64 time.Duration if multiplied by time.Second)
	// must NOT treat a fresh cache as stale.
	txt, isErr = callToolJSON(t, srv, "list_github_open", map[string]any{
		"max_age_sec": int64(9223372037),
	})
	if isErr {
		t.Fatalf("large max_age_sec list_github_open error: %s", txt)
	}
	var hugeAgeResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &hugeAgeResp); err != nil {
		t.Fatalf("unmarshal hugeAgeResp: %v", err)
	}
	if hugeAgeResp.Refreshed || ctrl.calls.Load() != 0 || len(hugeAgeResp.Notes) != 0 {
		t.Fatalf("expected huge max_age_sec=9223372037 to stay fresh without TriggerSync: refreshed=%v calls=%d notes=%v", hugeAgeResp.Refreshed, ctrl.calls.Load(), hugeAgeResp.Notes)
	}

	// 2. Stale cache (age 120s > max_age_sec=30) triggers single-flight sync with 5 concurrent callers -> EXACTLY 1 TriggerSync!
	if err := st.PutSyncState("github", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "snissn/sf-repo",
		IssuesCount:   1,
		SyncedAt:      time.Now().UTC().Add(-120 * time.Second),
	}); err != nil {
		t.Fatalf("rewind PutSyncState: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	ctrl.onSync = func(syncCtx context.Context) error {
		close(entered)
		<-release
		if _, _, err := ingest.IndexGitHubItems(syncCtx, st, []ingest.GitHubItem{{
			Kind:      "pr",
			NodeID:    "SF_2",
			Number:    2,
			Title:     "Freshly synced PR",
			Body:      "Arrived during refresh.",
			State:     "open",
			Author:    "bob",
			URL:       "https://github.com/snissn/sf-repo/pull/2",
			CreatedAt: base,
			UpdatedAt: base,
		}}); err != nil {
			return err
		}
		return st.PutSyncState("github", store.SyncStateRecord{
			SchemaVersion: store.SchemaVersion,
			GitHubRepo:    "snissn/sf-repo",
			IssuesCount:   1,
			PRsCount:      1,
			SyncedAt:      time.Now().UTC(),
		})
	}

	const concurrency = 5
	startGate := make(chan struct{})
	results := make([]search.GitHubOpenResponse, concurrency)
	errs := make([]error, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			rawReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_github_open","arguments":{"max_age_sec":30}}}`)
			respBytes, err := srv.HandleMessage(ctx, rawReq)
			if err != nil {
				errs[idx] = err
				return
			}
			var env struct {
				Result toolCallResult `json:"result"`
				Error  *rpcError      `json:"error"`
			}
			if err := json.Unmarshal(respBytes, &env); err != nil {
				errs[idx] = err
				return
			}
			if env.Error != nil || env.Result.IsError || len(env.Result.Content) == 0 {
				errs[idx] = fmt.Errorf("unexpected tool error: %s", string(respBytes))
				return
			}
			if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &results[idx]); err != nil {
				errs[idx] = err
			}
		}(i)
	}

	close(startGate)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for TriggerSync leader to start")
	}
	// Deterministically wait until all remaining 4 callers have joined the active single-flight call.
	waitDeadline := time.After(5 * time.Second)
	waitTicker := time.NewTicker(1 * time.Millisecond)
	defer waitTicker.Stop()
	for srv.inflightGitHubRefreshWaiters("snissn/sf-repo") < concurrency-1 {
		select {
		case <-waitDeadline:
			t.Fatalf("timed out waiting for %d coalesced waiters (got %d)", concurrency-1, srv.inflightGitHubRefreshWaiters("snissn/sf-repo"))
		case <-waitTicker.C:
		}
	}
	close(release)
	wg.Wait()

	if got := ctrl.calls.Load(); got != 1 {
		t.Fatalf("expected 5 concurrent callers to coalesce into 1 TriggerSync call, got %d", got)
	}
	if ctrl.lastDoRepo.Load() || !ctrl.lastDoGitHub.Load() || ctrl.lastDoMaint.Load() {
		t.Fatalf("expected TriggerSync(ctx, false, true, false), got (%v, %v, %v)", ctrl.lastDoRepo.Load(), ctrl.lastDoGitHub.Load(), ctrl.lastDoMaint.Load())
	}
	for i := 0; i < concurrency; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d failed: %v", i, errs[i])
		}
		if !results[i].Refreshed {
			t.Fatalf("caller %d expected refreshed=true, got false", i)
		}
		if len(results[i].Items) != 2 || results[i].Items[0].Number != 2 {
			t.Fatalf("caller %d expected 2 items with #2 first, got %+v", i, results[i].Items)
		}
	}

	// 3. Refresh failure fails open: IsError=false, returns cached items + stale-cache note.
	if err := st.PutSyncState("github", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "snissn/sf-repo",
		IssuesCount:   1,
		PRsCount:      1,
		SyncedAt:      time.Now().UTC().Add(-200 * time.Second),
	}); err != nil {
		t.Fatalf("rewind PutSyncState for fail-open: %v", err)
	}
	ctrl.mu.Lock()
	ctrl.onSync = func(context.Context) error {
		return errors.New("github rate limit exceeded")
	}
	ctrl.mu.Unlock()

	txt, isErr = callToolJSON(t, srv, "list_github_open", map[string]any{
		"max_age_sec": 30,
	})
	if isErr {
		t.Fatalf("expected fail-open (isError=false) on refresh failure, got error: %s", txt)
	}
	var failOpenResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &failOpenResp); err != nil {
		t.Fatalf("unmarshal failOpenResp: %v", err)
	}
	if failOpenResp.Refreshed {
		t.Fatalf("expected refreshed=false when refresh failed")
	}
	if len(failOpenResp.Items) != 2 {
		t.Fatalf("expected cached 2 items served on fail-open, got %+v", failOpenResp.Items)
	}
	joinedNotes := strings.Join(failOpenResp.Notes, "\n")
	if !strings.Contains(joinedNotes, "stale cache served: github refresh failed") || !strings.Contains(joinedNotes, "rate limit exceeded") {
		t.Fatalf("expected stale cache note with error reason, got notes=%v", failOpenResp.Notes)
	}
}

func buildGHSwapPackDir(t *testing.T, repoSlug string, syncedAt time.Time, items []ingest.GitHubItem) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "gh-pack")
	st, err := store.Open(config.Config{
		DataDir:           dataDir,
		GitHubRepo:        repoSlug,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}, false)
	if err != nil {
		t.Fatalf("store.Open RW: %v", err)
	}
	if _, _, err := ingest.IndexGitHubItems(context.Background(), st, items); err != nil {
		_ = st.Close()
		t.Fatalf("IndexGitHubItems: %v", err)
	}
	if err := st.PutSyncState("github", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    repoSlug,
		IssuesCount:   len(items),
		SyncedAt:      syncedAt.UTC(),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}
	return dataDir
}

func TestMCPListGitHubOpenSwapStoreNoDeadlock(t *testing.T) {
	base := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	dirA := buildGHSwapPackDir(t, "snissn/swap-gh", time.Now().UTC().Add(-10*time.Minute), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "S_10",
			Number:    10,
			Title:     "Pack A issue",
			Body:      "From pack A",
			State:     "open",
			Author:    "alice",
			URL:       "https://github.com/snissn/swap-gh/issues/10",
			CreatedAt: base.Add(-2 * time.Hour),
			UpdatedAt: base.Add(-2 * time.Hour),
		},
	})
	dirB := buildGHSwapPackDir(t, "snissn/swap-gh", time.Now().UTC(), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "S_10",
			Number:    10,
			Title:     "Pack A issue",
			Body:      "From pack A",
			State:     "open",
			Author:    "alice",
			URL:       "https://github.com/snissn/swap-gh/issues/10",
			CreatedAt: base.Add(-2 * time.Hour),
			UpdatedAt: base.Add(-2 * time.Hour),
		},
		{
			Kind:      "pr",
			NodeID:    "S_20",
			Number:    20,
			Title:     "Pack B swapped-in PR",
			Body:      "Arrived via SwapStore",
			State:     "open",
			Author:    "bob",
			URL:       "https://github.com/snissn/swap-gh/pull/20",
			CreatedAt: base,
			UpdatedAt: base,
		},
	})

	openRO := func(dir, tag string) *store.Store {
		t.Helper()
		st, err := store.Open(config.ReadOnlyPackConfig(dir, "snissn/swap-gh", tag), true)
		if err != nil {
			t.Fatalf("store.Open RO %s: %v", dir, err)
		}
		return st
	}

	st0 := openRO(dirA, "v1")
	st1 := openRO(dirB, "v2")
	var swapped atomic.Bool
	defer func() {
		if swapped.Load() {
			_ = st1.Close()
		} else {
			_ = st0.Close()
			_ = st1.Close()
		}
	}()

	ctrl := &fakeGHRefreshCtrl{}
	srv := New(st0, ctrl)

	ctrl.onSync = func(context.Context) error {
		if err := srv.SwapStore(st1); err != nil {
			return err
		}
		swapped.Store(true)
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		raw, err := srv.HandleMessage(ctx, []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_github_open","arguments":{"max_age_sec":30}}}`))
		if err != nil {
			errCh <- err
			return
		}
		done <- raw
	}()

	var rawResp []byte
	select {
	case err := <-errCh:
		t.Fatalf("HandleMessage error: %v", err)
	case rawResp = <-done:
	case <-ctx.Done():
		t.Fatalf("DEADLOCK: list_github_open with SwapStore timed out after 5s")
	}

	var env struct {
		Result toolCallResult `json:"result"`
		Error  *rpcError      `json:"error"`
	}
	if err := json.Unmarshal(rawResp, &env); err != nil {
		t.Fatalf("unmarshal env: %v", err)
	}
	if env.Error != nil || env.Result.IsError {
		t.Fatalf("unexpected error after SwapStore: %s", string(rawResp))
	}
	var resp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &resp); err != nil {
		t.Fatalf("unmarshal resp: %v", err)
	}
	if !resp.Refreshed {
		t.Fatalf("expected refreshed=true after SwapStore refresh")
	}
	if len(resp.Items) != 2 || resp.Items[0].Number != 20 {
		t.Fatalf("expected re-resolved post-SwapStore items including #20, got %+v", resp.Items)
	}
}

func TestMCPListGitHubOpenTelemetryAndSchema(t *testing.T) {
	// 1. Direct decodeTelemetryOutPeek check for "items" and "truncated".
	var peek telemetryOutPeek
	sample := []byte(`{"repo":"acme/demo","state":"open","scope":"all","total_matching":5,"truncated":true,"items":[{"number":1},{"number":2},{"number":3}]}`)
	if err := decodeTelemetryOutPeek(sample, &peek); err != nil {
		t.Fatalf("decodeTelemetryOutPeek: %v", err)
	}
	if peek.HitCount != 3 || !peek.Truncated {
		t.Fatalf("expected HitCount=3 Truncated=true, got HitCount=%d Truncated=%v", peek.HitCount, peek.Truncated)
	}
	var emptyPeek telemetryOutPeek
	if err := decodeTelemetryOutPeek([]byte(`{"state":"open","scope":"all","total_matching":0,"items":[]}`), &emptyPeek); err != nil {
		t.Fatalf("decodeTelemetryOutPeek empty: %v", err)
	}
	if emptyPeek.HitCount != 0 || emptyPeek.Truncated {
		t.Fatalf("expected HitCount=0 Truncated=false, got HitCount=%d Truncated=%v", emptyPeek.HitCount, emptyPeek.Truncated)
	}

	// 2. End-to-end ControlStore telemetry recording for list_github_open (non-zero & zero hits).
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "snissn/demo",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:       "snissn/demo",
			GitHubRepo: "snissn/demo",
			Path:       repoDir,
			DataDir:    filepath.Join(tmp, "repo-db"),
			Pinned:     true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	base := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	st := md.Repos()[0].ActiveStore()
	if _, _, err := ingest.IndexGitHubItems(context.Background(), st, []ingest.GitHubItem{{
		Kind:      "issue",
		NodeID:    "T_1",
		Number:    1,
		Title:     "Telemetry test issue",
		Body:      "Body",
		State:     "open",
		Author:    "alice",
		Labels:    []string{"bug"},
		CreatedAt: base,
		UpdatedAt: base,
	}}); err != nil {
		t.Fatalf("IndexGitHubItems: %v", err)
	}

	srv, err := NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	if txt, isErr := callToolJSON(t, srv, "list_github_open", map[string]any{"repo": "snissn/demo"}); isErr {
		t.Fatalf("list_github_open non-empty failed: %s", txt)
	}
	if txt, isErr := callToolJSON(t, srv, "list_github_open", map[string]any{"repo": "snissn/demo", "label": "nonexistent"}); isErr {
		t.Fatalf("list_github_open empty failed: %s", txt)
	}

	evs, err := md.ControlStore().ListEvents(telemetry.EventFilter{Tool: "list_github_open", Limit: 10})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("expected 2 list_github_open telemetry events, got %d: %+v", len(evs), evs)
	}
	foundNonZero, foundZero := false, false
	for _, ev := range evs {
		if ev.Hits == 1 && !ev.ZeroHits {
			foundNonZero = true
		}
		if ev.Hits == 0 && ev.ZeroHits {
			foundZero = true
		}
	}
	if !foundNonZero || !foundZero {
		t.Fatalf("expected 1 non-zero hit event and 1 zero-hit event, got %+v", evs)
	}

	// 3. Verify search_github schema has no required "query" and list_github_open is exposed properly.
	rawList, err := srv.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var listResp struct {
		Result struct {
			Tools []toolDefinition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawList, &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 35 {
		t.Fatalf("expected 35 tools, got %d", len(listResp.Result.Tools))
	}
	foundListTool, foundSearchGH := false, false
	for _, td := range listResp.Result.Tools {
		switch td.Name {
		case "list_github_open":
			foundListTool = true
		case "search_github":
			foundSearchGH = true
			if req, ok := td.InputSchema["required"]; ok {
				t.Fatalf("expected search_github to have no required fields, got required=%v", req)
			}
		}
	}
	if !foundListTool || !foundSearchGH {
		t.Fatalf("missing tools in tools/list: list_github_open=%v search_github=%v", foundListTool, foundSearchGH)
	}
}

func TestMCPListGitHubOpenBlockedRefreshTimeoutAndSingleFlight(t *testing.T) {
	base := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	st := openSeededGHStore(t, "snissn/blocked-sync", time.Now().UTC().Add(-120*time.Second), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "BL_1",
			Number:    1,
			Title:     "Cached issue while TriggerSync blocks",
			Body:      "Cached body",
			State:     "open",
			Author:    "alice",
			CreatedAt: base,
			UpdatedAt: base,
		},
	})

	started := make(chan struct{})
	unblock := make(chan struct{})
	finished := make(chan struct{})
	ctrl := &fakeGHRefreshCtrl{
		onSync: func(context.Context) error {
			// Deliberately ignore syncCtx to simulate daemon.Daemon.TriggerSync
			// blocked on syncMu during a long-running background sync.
			close(started)
			<-unblock
			err := st.PutSyncState("github", store.SyncStateRecord{
				SchemaVersion: store.SchemaVersion,
				GitHubRepo:    "snissn/blocked-sync",
				IssuesCount:   1,
				SyncedAt:      time.Now().UTC(),
			})
			close(finished)
			return err
		},
	}
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
		select {
		case <-started:
			<-finished
		default:
		}
	}()

	srv := New(st, ctrl)
	rawReq := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_github_open","arguments":{"max_age_sec":30}}}`)

	callWithShortTimeout := func(label string) search.GitHubOpenResponse {
		t.Helper()
		shortCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		t0 := time.Now()
		respBytes, err := srv.HandleMessage(shortCtx, rawReq)
		elapsed := time.Since(t0)
		if err != nil {
			t.Fatalf("%s HandleMessage error: %v", label, err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("%s did not respect short caller timeout (took %v)", label, elapsed)
		}
		var env struct {
			Result toolCallResult `json:"result"`
			Error  *rpcError      `json:"error"`
		}
		if err := json.Unmarshal(respBytes, &env); err != nil {
			t.Fatalf("%s unmarshal env: %v", label, err)
		}
		if env.Error != nil || env.Result.IsError || len(env.Result.Content) == 0 {
			t.Fatalf("%s expected fail-open cached result, got: %s", label, string(respBytes))
		}
		var resp search.GitHubOpenResponse
		if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &resp); err != nil {
			t.Fatalf("%s unmarshal resp: %v", label, err)
		}
		return resp
	}

	// 1. Leader caller times out promptly while TriggerSync remains blocked and serves cached items + stale note.
	resp1 := callWithShortTimeout("caller-1")
	if resp1.Refreshed {
		t.Fatalf("caller-1 expected refreshed=false after timeout")
	}
	if len(resp1.Items) != 1 || resp1.Items[0].Number != 1 {
		t.Fatalf("caller-1 expected cached issue #1, got %+v", resp1.Items)
	}
	if !strings.Contains(strings.Join(resp1.Notes, "\n"), "stale cache served: github refresh failed") {
		t.Fatalf("caller-1 expected stale-cache note, got %v", resp1.Notes)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected TriggerSync owner goroutine to have started")
	}

	// 2. Second concurrent caller arriving while the first TriggerSync is STILL blocked
	// must join the existing single-flight entry without starting a duplicate sync.
	resp2 := callWithShortTimeout("caller-2")
	if resp2.Refreshed || len(resp2.Items) != 1 || resp2.Items[0].Number != 1 {
		t.Fatalf("caller-2 unexpected response: %+v", resp2)
	}
	if !strings.Contains(strings.Join(resp2.Notes, "\n"), "stale cache served: github refresh failed") {
		t.Fatalf("caller-2 expected stale-cache note, got %v", resp2.Notes)
	}
	if got := ctrl.calls.Load(); got != 1 {
		t.Fatalf("expected single-flight ownership to block duplicate TriggerSync while first is blocked, got %d calls", got)
	}

	// 3. Unblock the owner goroutine and verify clean completion before test cleanup.
	close(unblock)
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for unblocked TriggerSync owner goroutine to finish")
	}
	// Wait until inflight entry is cleared and verify subsequent call sees fresh cache with 0 extra TriggerSync calls.
	deadline := time.After(5 * time.Second)
	for {
		srv.ghRefreshMu.Lock()
		_, stillInflight := srv.ghRefreshInflight[canonicalGHRefreshKey("snissn/blocked-sync")]
		srv.ghRefreshMu.Unlock()
		if !stillInflight {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for inflight refresh entry cleanup")
		case <-time.After(1 * time.Millisecond):
		}
	}
	txt, isErr := callToolJSON(t, srv, "list_github_open", map[string]any{"max_age_sec": 30})
	if isErr {
		t.Fatalf("post-completion list_github_open error: %s", txt)
	}
	if got := ctrl.calls.Load(); got != 1 {
		t.Fatalf("expected fresh post-completion call not to trigger another sync, got %d calls", got)
	}
}

func TestMCPListGitHubOpenNoSyncControllerAndPostRefreshStaleNotes(t *testing.T) {
	base := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

	// Part A: target.Ctrl == nil behavior.
	stRO := openSeededGHStore(t, "snissn/ro-repo", time.Now().UTC().Add(-5*time.Second), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "RO_1",
			Number:    1,
			Title:     "Read-only cached issue",
			Body:      "Body",
			State:     "open",
			Author:    "alice",
			CreatedAt: base,
			UpdatedAt: base,
		},
	})
	srvRO := New(stRO, nil)

	// Fresh cache with max_age_sec=60 -> NO stale note.
	txt, isErr := callToolJSON(t, srvRO, "list_github_open", map[string]any{"max_age_sec": 60})
	if isErr {
		t.Fatalf("ro fresh error: %s", txt)
	}
	var roFresh search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &roFresh); err != nil {
		t.Fatal(err)
	}
	if len(roFresh.Notes) != 0 {
		t.Fatalf("expected no stale note for fresh cache with nil Ctrl, got %v", roFresh.Notes)
	}

	// Rewind to stale: max_age_sec omitted -> NO stale note.
	if err := stRO.PutSyncState("github", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "snissn/ro-repo",
		IssuesCount:   1,
		SyncedAt:      time.Now().UTC().Add(-120 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	txt, isErr = callToolJSON(t, srvRO, "list_github_open", map[string]any{})
	if isErr {
		t.Fatalf("ro no max_age_sec error: %s", txt)
	}
	var roNoMax search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &roNoMax); err != nil {
		t.Fatal(err)
	}
	if len(roNoMax.Notes) != 0 {
		t.Fatalf("expected no stale note when max_age_sec <= 0, got %v", roNoMax.Notes)
	}

	// Stale cache with max_age_sec=30 and Ctrl==nil -> non-fatal stale note!
	txt, isErr = callToolJSON(t, srvRO, "list_github_open", map[string]any{"max_age_sec": 30})
	if isErr {
		t.Fatalf("ro stale max_age_sec error: %s", txt)
	}
	var roStale search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &roStale); err != nil {
		t.Fatal(err)
	}
	if roStale.Refreshed || len(roStale.Items) != 1 {
		t.Fatalf("expected cached item served with refreshed=false, got %+v", roStale)
	}
	if !strings.Contains(strings.Join(roStale.Notes, "\n"), "stale cache served: refresh unavailable (no sync controller)") {
		t.Fatalf("expected refresh unavailable stale note, got %v", roStale.Notes)
	}

	// Unsynced store (no github sync_state) with max_age_sec=30 and Ctrl==nil -> non-fatal stale note!
	stUnsynced := openSeededGHStore(t, "snissn/unsynced-repo", time.Time{}, []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "U_1",
			Number:    1,
			Title:     "Unsynced issue",
			Body:      "Body",
			State:     "open",
			Author:    "alice",
			CreatedAt: base,
			UpdatedAt: base,
		},
	})
	srvUnsynced := New(stUnsynced, nil)
	txt, isErr = callToolJSON(t, srvUnsynced, "list_github_open", map[string]any{"max_age_sec": 30})
	if isErr {
		t.Fatalf("unsynced max_age_sec error: %s", txt)
	}
	var unsyncedResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &unsyncedResp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(unsyncedResp.Notes, "\n"), "stale cache served: refresh unavailable (no sync controller)") {
		t.Fatalf("expected refresh unavailable stale note for unsynced repo, got %v", unsyncedResp.Notes)
	}

	// Part B: Multi-repo post-refresh age check when Repo B becomes stale while Repo A refreshes.
	stA := openSeededGHStore(t, "snissn/multi-a", time.Now().UTC().Add(-120*time.Second), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "MA_1",
			Number:    1,
			Title:     "Multi A open issue",
			Body:      "Body A",
			State:     "open",
			Author:    "alice",
			CreatedAt: base,
			UpdatedAt: base,
		},
	})
	stB := openSeededGHStore(t, "snissn/multi-b", time.Now().UTC().Add(-5*time.Second), []ingest.GitHubItem{
		{
			Kind:      "issue",
			NodeID:    "MB_2",
			Number:    2,
			Title:     "Multi B open issue",
			Body:      "Body B",
			State:     "open",
			Author:    "bob",
			CreatedAt: base.Add(-time.Hour),
			UpdatedAt: base.Add(-time.Hour),
		},
	})
	ctrlA := &fakeGHRefreshCtrl{
		onSync: func(context.Context) error {
			// Repo A refreshes cleanly; meanwhile simulate Repo B aging past max_age_sec=30 before Step 3 read.
			if err := stB.PutSyncState("github", store.SyncStateRecord{
				SchemaVersion: store.SchemaVersion,
				GitHubRepo:    "snissn/multi-b",
				IssuesCount:   1,
				SyncedAt:      time.Now().UTC().Add(-90 * time.Second),
			}); err != nil {
				return err
			}
			return stA.PutSyncState("github", store.SyncStateRecord{
				SchemaVersion: store.SchemaVersion,
				GitHubRepo:    "snissn/multi-a",
				IssuesCount:   1,
				SyncedAt:      time.Now().UTC(),
			})
		},
	}
	ctrlB := &fakeGHRefreshCtrl{}
	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "snissn/multi-a", Store: stA, Ctrl: ctrlA},
		{Name: "snissn/multi-b", Store: stB, Ctrl: ctrlB},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}

	txt, isErr = callToolJSON(t, multiSrv, "list_github_open", map[string]any{"max_age_sec": 30})
	if isErr {
		t.Fatalf("multi post-refresh stale check error: %s", txt)
	}
	var multiResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &multiResp); err != nil {
		t.Fatal(err)
	}
	if !multiResp.Refreshed || len(multiResp.Items) != 2 {
		t.Fatalf("expected refreshed=true and 2 items, got %+v", multiResp)
	}
	if ctrlA.calls.Load() != 1 || ctrlB.calls.Load() != 0 {
		t.Fatalf("expected only Repo A refreshed (A=%d B=%d)", ctrlA.calls.Load(), ctrlB.calls.Load())
	}
	joinedNotes := strings.Join(multiResp.Notes, "\n")
	if !strings.Contains(joinedNotes, "[snissn/multi-b] stale cache served:") || !strings.Contains(joinedNotes, "exceeds max_age_sec=30") {
		t.Fatalf("expected post-refresh stale-cache note for snissn/multi-b, got notes=%v", multiResp.Notes)
	}
	if strings.Contains(joinedNotes, "[snissn/multi-a]") {
		t.Fatalf("did not expect stale note for freshly refreshed snissn/multi-a, got notes=%v", multiResp.Notes)
	}
}

type fakeGHDisabledCtrl struct {
	fakeGHRefreshCtrl
	allowed bool
}

func (f *fakeGHDisabledCtrl) GitHubSyncAllowed() bool {
	return f.allowed
}

func TestMCPListGitHubOpenDisableGitHubNoteAndNoFalseRefresh(t *testing.T) {
	// Part A: real MultiDaemon with disable_github = true (matches live host185 #651 repro).
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Frontier\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	disableGH := true
	disableWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "tree-db/frontier-math",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &disableGH, DisableWatch: &disableWatch},
		Repos: []config.RepoEntry{{
			Name:       "tree-db/frontier-math",
			GitHubRepo: "tree-db/frontier-math",
			Path:       repoDir,
			DataDir:    filepath.Join(tmp, "repo-db"),
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	srv, err := NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "without max_age_sec", args: map[string]any{"repo": "tree-db/frontier-math"}},
		{name: "with max_age_sec", args: map[string]any{"repo": "tree-db/frontier-math", "max_age_sec": 60}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			txt, isErr := callToolJSON(t, srv, "list_github_open", tc.args)
			if isErr {
				t.Fatalf("list_github_open error: %s", txt)
			}
			var resp search.GitHubOpenResponse
			if err := json.Unmarshal([]byte(txt), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Refreshed {
				t.Fatalf("expected refreshed=false when disable_github=true, got %+v", resp)
			}
			joined := strings.Join(resp.Notes, "\n")
			if !strings.Contains(joined, "disable_github = true") {
				t.Fatalf("expected explicit disable_github = true note, got %v", resp.Notes)
			}
			if strings.Contains(joined, "github cache still unsynced") {
				t.Fatalf("did not expect misleading unsynced note when disable_github=true, got %v", resp.Notes)
			}
		})
	}

	// Part B: multi-repo fan-out skips TriggerSync on disabled target while refreshing enabled target.
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	stEnabled := openSeededGHStore(t, "org/enabled", time.Now().UTC().Add(-120*time.Second), []ingest.GitHubItem{{
		Kind:      "issue",
		NodeID:    "EN_1",
		Number:    1,
		Title:     "Enabled issue",
		Body:      "Body",
		State:     "open",
		Author:    "alice",
		CreatedAt: base,
		UpdatedAt: base,
	}})
	stDisabled := openSeededGHStore(t, "org/disabled", time.Time{}, nil)
	ctrlEnabled := &fakeGHRefreshCtrl{
		onSync: func(context.Context) error {
			return stEnabled.PutSyncState("github", store.SyncStateRecord{
				SchemaVersion: store.SchemaVersion,
				GitHubRepo:    "org/enabled",
				IssuesCount:   1,
				SyncedAt:      time.Now().UTC(),
			})
		},
	}
	ctrlDisabled := &fakeGHDisabledCtrl{allowed: false}
	multiSrv, err := NewMulti([]RepoTarget{
		{Name: "org/enabled", Store: stEnabled, Ctrl: ctrlEnabled},
		{Name: "org/disabled", Store: stDisabled, Ctrl: ctrlDisabled},
	}, nil)
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	txt, isErr := callToolJSON(t, multiSrv, "list_github_open", map[string]any{"max_age_sec": 30})
	if isErr {
		t.Fatalf("multi list_github_open error: %s", txt)
	}
	var multiResp search.GitHubOpenResponse
	if err := json.Unmarshal([]byte(txt), &multiResp); err != nil {
		t.Fatal(err)
	}
	if ctrlEnabled.calls.Load() != 1 {
		t.Fatalf("expected enabled repo refreshed once, got %d", ctrlEnabled.calls.Load())
	}
	if ctrlDisabled.calls.Load() != 0 {
		t.Fatalf("expected disabled repo TriggerSync skipped, got %d calls", ctrlDisabled.calls.Load())
	}
	joined := strings.Join(multiResp.Notes, "\n")
	if !strings.Contains(joined, "[org/disabled] github polling/indexing is disabled (disable_github = true)") {
		t.Fatalf("expected prefixed disable_github note, got %v", multiResp.Notes)
	}
	if strings.Contains(joined, "github cache still unsynced") {
		t.Fatalf("did not expect misleading unsynced note for disabled repo, got %v", multiResp.Notes)
	}
}
