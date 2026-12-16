package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func initTestGitRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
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
		return string(out)
	}
	run("init", "-b", "main")
	for rel, body := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run("add", ".")
	run("commit", "-m", "initial")
	return run("rev-parse", "HEAD")
}

func TestMultiDaemonSyncStatusAndLag(t *testing.T) {
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "gomap")
	repoB := filepath.Join(tmp, "physics")
	initTestGitRepo(t, repoA, map[string]string{
		"main.go": "package main\nfunc AtomicSwap() int { return 42 }\n",
	})
	initTestGitRepo(t, repoB, map[string]string{
		"notes.md": "# Gauge Field\nHolonomy curvature note.\n",
	})

	cfgA, err := config.DefaultConfig(repoA)
	if err != nil {
		t.Fatal(err)
	}
	cfgA.DataDir = filepath.Join(tmp, "data-a")
	cfgA.DisableGitHub = true
	cfgA.DisableWatch = true
	cfgA.GitPollInterval = 0

	cfgB, err := config.DefaultConfig(repoB)
	if err != nil {
		t.Fatal(err)
	}
	cfgB.DataDir = filepath.Join(tmp, "data-b")
	cfgB.DisableGitHub = true
	cfgB.DisableWatch = true
	cfgB.GitPollInterval = 0

	sockPath := config.DefaultSocketPath(tmp, "multi.sock", "multi-test")
	md, err := NewMulti([]config.NamedRepoConfig{
		{Name: "snissn/gomap", Config: cfgA},
		{Name: "snissn/physics", Config: cfgB},
	}, sockPath, "", Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMulti: %v", err)
	}
	defer md.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Sync all mounted repos
	if _, err := md.TriggerSyncAll(ctx, true, false, false); err != nil {
		t.Fatalf("TriggerSyncAll: %v", err)
	}

	st := md.MultiStatus()
	if !st.MultiRepo || st.RepoCount != 2 {
		t.Fatalf("unexpected multi status: %+v", st)
	}
	if st.OverallHealth != "green" {
		t.Fatalf("overall_health = %q, want green (summaries=%+v)", st.OverallHealth, st.Summaries)
	}

	// Serve Unix socket and query via FetchMultiStatusOverUnix
	readyCh := make(chan struct{})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- md.ServeWithReady(ctx, http.NotFoundHandler(), func() { close(readyCh) })
	}()
	select {
	case <-readyCh:
	case err := <-serveErrCh:
		t.Fatalf("ServeWithReady failed before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for multi-daemon listener")
	}

	liveSt, err := FetchMultiStatusOverUnix(ctx, sockPath)
	if err != nil {
		t.Fatalf("FetchMultiStatusOverUnix: %v", err)
	}
	if liveSt.RepoCount != 2 || liveSt.OverallHealth != "green" {
		t.Fatalf("unexpected live status: %+v", liveSt)
	}

	// Add a new commit to repoA without syncing to verify lag_commits & stale detection.
	if err := os.WriteFile(filepath.Join(repoA, "extra.go"), []byte("package main\nfunc NewFunc() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-C", repoA, "add", ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	cmd = exec.Command("git", "-C", repoA, "commit", "-m", "second")
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}

	staleSt := md.MultiStatus()
	if staleSt.OverallHealth != "stale" {
		t.Fatalf("expected stale overall health after unindexed commit, got %q", staleSt.OverallHealth)
	}
	if staleSt.Summaries[0].LagCommits != 1 || staleSt.Summaries[0].Health != "stale" {
		t.Fatalf("expected lag=1 stale for gomap, got %+v", staleSt.Summaries[0])
	}
	if staleSt.Summaries[1].Health != "green" {
		t.Fatalf("expected physics still green, got %+v", staleSt.Summaries[1])
	}

	cancel()
	if err := <-serveErrCh; err != nil {
		t.Fatalf("ServeWithReady error: %v", err)
	}
}

func TestMultiDaemonRepoAliasesResolutionRegisterAndRemove(t *testing.T) {
	tmp := t.TempDir()
	makeRepo := func(dirName string) config.Config {
		t.Helper()
		dir := filepath.Join(tmp, dirName)
		initTestGitRepo(t, dir, map[string]string{
			"README.md": "# " + dirName + "\n",
		})
		cfg, err := config.DefaultConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = filepath.Join(tmp, "data-"+dirName)
		cfg.DisableGitHub = true
		cfg.DisableWatch = true
		cfg.GitPollInterval = 0
		return cfg
	}

	cfgAstra := makeRepo("astra-work")
	cfgOther := makeRepo("other-repo")
	cfgShared := makeRepo("shared-primary")

	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		AllowRepoAdmin:    true,
		ManagedMirrorsDir: filepath.Join(tmp, "mirrors"),
		ManagedDataDir:    filepath.Join(tmp, "managed-data"),
		Repos: []config.RepoEntry{
			{Name: "snissn/astra-work", Path: cfgAstra.RepoDir, GitHubRepo: "snissn/astra-work", Aliases: []string{"snissn/kpx-work", "snissn/shared-alias", "org1/astra-work", "snissn/shared-primary"}},
			{Name: "snissn/other-repo", Path: cfgOther.RepoDir, GitHubRepo: "snissn/other-repo", Aliases: []string{"snissn/shared-alias", "org2/ambig-sfx"}},
			{Name: "snissn/shared-primary", Path: cfgShared.RepoDir, GitHubRepo: "snissn/shared-primary", Aliases: []string{"org3/ambig-sfx"}},
		},
	}

	md, err := NewMultiWithRegistry(regPath, reg, []config.NamedRepoConfig{
		{Name: "snissn/astra-work", Aliases: []string{"snissn/kpx-work", "snissn/shared-alias", "org1/astra-work", "snissn/shared-primary"}, Config: cfgAstra},
		{Name: "snissn/other-repo", Aliases: []string{"snissn/shared-alias", "org2/ambig-sfx"}, Config: cfgOther},
		{Name: "snissn/shared-primary", Aliases: []string{"org3/ambig-sfx"}, Config: cfgShared},
	}, config.DefaultSocketPath(tmp, "alias.sock", "alias-test"), "", Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	// 1. Primary exact match (case-insensitive)
	mr, err := md.GetRepo("SNISSN/ASTRA-WORK")
	if err != nil || mr.Name != "snissn/astra-work" {
		t.Fatalf("GetRepo primary = (%v, %v), want snissn/astra-work", mr, err)
	}

	// 2. Exact alias match (case-insensitive)
	mr, err = md.GetRepo("SNISSN/KPX-WORK")
	if err != nil || mr.Name != "snissn/astra-work" {
		t.Fatalf("GetRepo exact alias = (%v, %v), want snissn/astra-work", mr, err)
	}

	// 3. Unambiguous suffix match across aliases ("kpx-work")
	mr, err = md.GetRepo("kpx-work")
	if err != nil || mr.Name != "snissn/astra-work" {
		t.Fatalf("GetRepo alias suffix = (%v, %v), want snissn/astra-work", mr, err)
	}

	// 4. Suffix matching both primary and alias of the SAME repo is deduplicated (unambiguous)
	mr, err = md.GetRepo("astra-work")
	if err != nil || mr.Name != "snissn/astra-work" {
		t.Fatalf("GetRepo dedup suffix = (%v, %v), want snissn/astra-work", mr, err)
	}

	// 5. Primary-over-alias precedence: "snissn/shared-primary" is primary of repo 3 AND alias of repo 1
	mr, err = md.GetRepo("snissn/shared-primary")
	if err != nil || mr.Name != "snissn/shared-primary" {
		t.Fatalf("GetRepo primary-over-alias = (%v, %v), want snissn/shared-primary", mr, err)
	}

	// 6. Ambiguous exact alias rejection
	if _, err := md.GetRepo("snissn/shared-alias"); err == nil || !strings.Contains(err.Error(), "ambiguous repo") {
		t.Fatalf("expected ambiguous repo error for shared alias, got %v", err)
	}

	// 7. Ambiguous suffix across aliases rejection
	if _, err := md.GetRepo("ambig-sfx"); err == nil || !strings.Contains(err.Error(), "ambiguous repo") {
		t.Fatalf("expected ambiguous repo error for ambig-sfx, got %v", err)
	}

	// 8. MultiStatus exposes aliases in RepoSummary
	st := md.MultiStatus()
	foundAstra := false
	for _, s := range st.Summaries {
		if s.Name == "snissn/astra-work" {
			foundAstra = true
			want := []string{"snissn/kpx-work", "snissn/shared-alias", "org1/astra-work", "snissn/shared-primary"}
			if !reflect.DeepEqual(s.Aliases, want) {
				t.Fatalf("MultiStatus astra-work aliases = %v, want %v", s.Aliases, want)
			}
		}
	}
	if !foundAstra {
		t.Fatal("expected snissn/astra-work in MultiStatus summaries")
	}

	// 9. RegisterRepo with aliased slug returns AlreadyMounted: true without cloning
	ctx := context.Background()
	regRes, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		GitHubRepo: "snissn/kpx-work",
	})
	if err != nil {
		t.Fatalf("RegisterRepo aliased github_repo: %v", err)
	}
	if !regRes.AlreadyMounted || regRes.Name != "snissn/astra-work" {
		t.Fatalf("expected AlreadyMounted=true Name=snissn/astra-work, got %+v", regRes)
	}

	// Also when Name differs from GitHubRepo and GitHubRepo matches an alias
	regRes2, err := md.RegisterRepo(ctx, RegisterRepoRequest{
		Name:       "custom-new-name",
		GitHubRepo: "snissn/kpx-work",
	})
	if err != nil {
		t.Fatalf("RegisterRepo custom name + aliased github_repo: %v", err)
	}
	if !regRes2.AlreadyMounted || regRes2.Name != "snissn/astra-work" {
		t.Fatalf("expected AlreadyMounted=true Name=snissn/astra-work for ghSlug alias, got %+v", regRes2)
	}

	// 10. RemoveRepo cleans up aliasToRepos so unmounted repo's aliases no longer resolve,
	// and previously ambiguous shared alias now resolves cleanly to the remaining repo.
	if err := md.RemoveRepo(ctx, "snissn/astra-work", true, false); err != nil {
		t.Fatalf("RemoveRepo astra-work: %v", err)
	}
	if _, err := md.GetRepo("snissn/kpx-work"); err == nil {
		t.Fatal("expected unknown repo for removed alias snissn/kpx-work")
	}
	if _, err := md.GetRepo("kpx-work"); err == nil {
		t.Fatal("expected unknown repo for removed alias suffix kpx-work")
	}
	mr, err = md.GetRepo("snissn/shared-alias")
	if err != nil || mr.Name != "snissn/other-repo" {
		t.Fatalf("after removing astra-work, snissn/shared-alias = (%v, %v), want snissn/other-repo", mr, err)
	}
}

func TestMultiDaemon_MaintainControlStorePostPruneAndPeriodic(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Control Maintenance\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/demo",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/demo",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "demo-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	var logMu sync.Mutex
	var logs []string
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer md.Close()

	cs := md.ControlStore()
	pad := strings.Repeat("daemon-churn-", 32)
	// Populate the secondary-indexed event fields so post-prune index debt is
	// structurally deterministic (CollectionRootPages >= 16 and span ratio >> 1.2x)
	// even on slower CI runners where TreeDB's 250ms background pruner recycles
	// index pages during the write loop and keeps freelist reclaimable pages < 64.
	for i := 0; i < 600; i++ {
		if err := cs.RecordEvent(telemetry.EventInput{
			Tool:            "search_code",
			Repo:            "org/demo",
			AgentID:         fmt.Sprintf("agent-%03d", i%64),
			SessionID:       fmt.Sprintf("sess-%03d", i%64),
			ClientName:      fmt.Sprintf("client-%02d", i%8),
			Model:           fmt.Sprintf("model-%02d", i%8),
			ErrorType:       fmt.Sprintf("err-%02d", i%8),
			QueryPreview:    fmt.Sprintf("query-%04d-%s", i, pad[:64]),
			ArgsSanitized:   fmt.Sprintf(`{"i":%d,"p":"%s"}`, i, pad),
			ResponsePreview: fmt.Sprintf(`{"i":%d,"r":"%s"}`, i, pad[:256]),
			LatencyMs:       3,
			IsError:         i%2 == 0,
			ZeroHits:        i%3 == 0,
		}); err != nil {
			t.Fatalf("RecordEvent %d: %v", i, err)
		}
		if (i+1)%150 == 0 {
			if err := cs.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable: %v", err)
			}
		}
	}

	// Prune path: future timestamp prunes all 600 expired events and runs
	// CompactIfNeeded so post-prune debt is reclaimed deterministically even
	// under continuous writes (where background auto-maintenance can starve on
	// stale audit plans).
	md.maintainControlStore(context.Background(), time.Now().UTC().Add(100*24*time.Hour), true)

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "pruned 600 old mcp_events") {
		t.Fatalf("expected prune log entry, got:\n%s", joined)
	}
	if !strings.Contains(joined, "compacted control-db:") {
		t.Fatalf("expected maintainControlStore to compact post-prune debt, got:\n%s", joined)
	}

	// Non-prune pass must be an idempotent no-op once debt is cleared.
	logMu.Lock()
	logs = nil
	logMu.Unlock()
	md.maintainControlStore(context.Background(), time.Now().UTC().Add(100*24*time.Hour), false)
	logMu.Lock()
	periodicLogs := strings.Join(logs, "\n")
	logMu.Unlock()
	if strings.Contains(periodicLogs, "compacted control-db") || strings.Contains(periodicLogs, "deferred control-db") || strings.Contains(periodicLogs, "failed") {
		t.Fatalf("expected clean no-op when doPrune=false after compaction, got:\n%s", periodicLogs)
	}

	// Explicit follow-up CompactIfNeeded must also be an idempotent no-op.
	if st, err := cs.CompactIfNeeded(context.Background()); err != nil {
		t.Fatalf("explicit CompactIfNeeded after maintainControlStore: %v", err)
	} else if st.Compacted {
		t.Fatalf("expected zero remaining debt after maintainControlStore compaction, got %+v", st)
	}
}

func TestMultiDaemon_MaintainTraceStoreAndGlobalMemory(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Trace & Global Memory Maintenance\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/demo",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/demo",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "demo-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	var logMu sync.Mutex
	var logs []string
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logs = append(logs, fmt.Sprintf(format, args...))
			logMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer md.Close()

	ts := md.TraceStore()
	if ts == nil {
		t.Fatal("expected Traces store to be initialized")
	}
	ctx := context.Background()
	now := time.Now().UTC()
	for b := 0; b < 5; b++ {
		batch := make([]traces.SpanRecord, 0, 6)
		for i := 0; i < 6; i++ {
			idx := b*6 + i
			start := now.Add(-time.Duration(idx) * time.Second).UnixNano()
			batch = append(batch, traces.SpanRecord{
				TraceID:    fmt.Sprintf("tr-%02d", b),
				SpanID:     fmt.Sprintf("sp-%03d", idx),
				TenantID:   "default",
				SessionID:  "sess-1",
				AgentID:    "agent-1",
				Client:     "codex",
				Repo:       "org/demo",
				Model:      "gpt-5",
				Status:     "ok",
				StartNs:    start,
				DurationMs: 10,
				InputText:  fmt.Sprintf("input %d", idx),
				OutputText: fmt.Sprintf("output %d", idx),
			})
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("WriteSpans batch %d: %v", b, err)
		}
	}

	// Periodic (doPrune=false) pass must automatically compact traces-db column parts.
	md.maintainTraceStore(ctx, now, false)
	logMu.Lock()
	firstLogs := strings.Join(logs, "\n")
	logs = nil
	logMu.Unlock()
	if !strings.Contains(firstLogs, "compacted traces-db column parts: rows=30") {
		t.Fatalf("expected automatic column-part compaction log, got:\n%s", firstLogs)
	}
	if strings.Contains(firstLogs, "failed") {
		t.Fatalf("unexpected error in maintainTraceStore logs:\n%s", firstLogs)
	}

	// Second periodic pass must be an idempotent no-op with zero compaction logs.
	md.maintainTraceStore(ctx, now, false)
	logMu.Lock()
	secondLogs := strings.Join(logs, "\n")
	logs = nil
	logMu.Unlock()
	if strings.Contains(secondLogs, "compacted traces-db column parts") || strings.Contains(secondLogs, "failed") {
		t.Fatalf("expected idempotent no-op on second maintainTraceStore pass, got:\n%s", secondLogs)
	}

	// Global memory periodic maintenance must execute cleanly without errors.
	if md.GlobalMemory() == nil {
		t.Fatal("expected GlobalMemory to be initialized")
	}
	if _, err := md.GlobalMemory().Retain(ctx, memory.RetainInput{
		Namespace: "global",
		Kind:      "fact",
		Title:     "Periodic maintenance test",
		Body:      "Verify MultiDaemon.maintainGlobalMemory runs text_v2 maintenance cleanly.",
	}); err != nil {
		t.Fatalf("GlobalMemory.Retain: %v", err)
	}
	md.maintainGlobalMemory(ctx)
	logMu.Lock()
	globalLogs := strings.Join(logs, "\n")
	logMu.Unlock()
	if strings.Contains(globalLogs, "failed") {
		t.Fatalf("unexpected error in maintainGlobalMemory logs:\n%s", globalLogs)
	}
}

func TestMultiStatusCached_CacheHitAndInvalidation(t *testing.T) {
	var calls atomic.Int64
	md := &MultiDaemon{
		multiStatusFn: func() MultiStatusReport {
			n := int(calls.Add(1))
			return MultiStatusReport{
				MultiRepo:     true,
				RepoCount:     n,
				OverallHealth: "green",
			}
		},
	}

	// First call populates synchronously.
	r1 := md.MultiStatusCached(5 * time.Second)
	if r1.RepoCount != 1 || calls.Load() != 1 {
		t.Fatalf("first call: repo_count=%d calls=%d, want 1/1", r1.RepoCount, calls.Load())
	}

	// Second call within TTL must hit cache without invoking multiStatusFn.
	r2 := md.MultiStatusCached(5 * time.Second)
	if r2.RepoCount != 1 || calls.Load() != 1 {
		t.Fatalf("cache hit: repo_count=%d calls=%d, want 1/1", r2.RepoCount, calls.Load())
	}

	// Invalidation must force fresh computation on next call.
	md.invalidateStatusCache()
	r3 := md.MultiStatusCached(5 * time.Second)
	if r3.RepoCount != 2 || calls.Load() != 2 {
		t.Fatalf("post-invalidation: repo_count=%d calls=%d, want 2/2", r3.RepoCount, calls.Load())
	}

	// maxAge <= 0 bypasses cache and computes fresh status.
	r4 := md.MultiStatusCached(0)
	if r4.RepoCount != 3 || calls.Load() != 3 {
		t.Fatalf("maxAge=0: repo_count=%d calls=%d, want 3/3", r4.RepoCount, calls.Load())
	}
}

func TestMultiStatusCached_StaleWhileRevalidate(t *testing.T) {
	var calls atomic.Int64
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})

	md := &MultiDaemon{
		multiStatusFn: func() MultiStatusReport {
			n := int(calls.Add(1))
			if n == 2 {
				close(refreshStarted)
				<-releaseRefresh
			}
			return MultiStatusReport{
				MultiRepo:     true,
				RepoCount:     n,
				OverallHealth: "green",
			}
		},
	}

	// Populate initial cache entry.
	r1 := md.MultiStatusCached(5 * time.Second)
	if r1.RepoCount != 1 {
		t.Fatalf("initial repo_count=%d, want 1", r1.RepoCount)
	}

	// Backdate cachedAt so the entry is expired.
	cur := md.statusCache.Load()
	md.statusCache.Store(&multiStatusCacheEntry{
		report:   cur.report,
		cachedAt: time.Now().Add(-10 * time.Second),
		gen:      cur.gen,
	})

	// Expired cache must return stale snapshot immediately without blocking
	// while triggering exactly one background refresh goroutine.
	start := time.Now()
	rStale1 := md.MultiStatusCached(5 * time.Second)
	rStale2 := md.MultiStatusCached(5 * time.Second)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("SWR call blocked for %v, expected immediate stale return", elapsed)
	}
	if rStale1.RepoCount != 1 || rStale2.RepoCount != 1 {
		t.Fatalf("expected stale repo_count=1, got %d / %d", rStale1.RepoCount, rStale2.RepoCount)
	}

	select {
	case <-refreshStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("background SWR refresh did not start")
	}

	// Only one background refresh should have been launched.
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls during SWR=%d, want 2", got)
	}

	close(releaseRefresh)

	// Wait for background refresh to complete and update cache.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r := md.MultiStatusCached(5 * time.Second); r.RepoCount == 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("cache did not update after SWR refresh completed (calls=%d)", calls.Load())
}

func TestMultiStatusCached_StaleWhileRevalidate_NoSpuriousDuplicateRefresh(t *testing.T) {
	for iter := 0; iter < 25; iter++ {
		var calls atomic.Int64
		refreshStarted := make(chan struct{})
		releaseRefresh := make(chan struct{})

		md := &MultiDaemon{
			multiStatusFn: func() MultiStatusReport {
				n := int(calls.Add(1))
				if n == 2 {
					close(refreshStarted)
					<-releaseRefresh
				}
				return MultiStatusReport{
					MultiRepo:     true,
					RepoCount:     n,
					OverallHealth: "green",
				}
			},
		}

		if r := md.MultiStatusCached(5 * time.Second); r.RepoCount != 1 {
			t.Fatalf("iter %d: initial repo_count=%d, want 1", iter, r.RepoCount)
		}
		cur := md.statusCache.Load()
		md.statusCache.Store(&multiStatusCacheEntry{
			report:   cur.report,
			cachedAt: time.Now().Add(-10 * time.Second),
			gen:      cur.gen,
		})

		_ = md.MultiStatusCached(5 * time.Second)
		<-refreshStarted

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						_ = md.MultiStatusCached(5 * time.Second)
					}
				}
			}()
		}

		close(releaseRefresh)
		deadline := time.Now().Add(2 * time.Second)
		updated := false
		for time.Now().Before(deadline) {
			if r := md.MultiStatusCached(5 * time.Second); r.RepoCount == 2 {
				updated = true
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(stop)
		wg.Wait()
		md.statusRefreshWg.Wait()

		if !updated {
			t.Fatalf("iter %d: cache did not update to RepoCount=2 (calls=%d)", iter, calls.Load())
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("iter %d: spurious duplicate SWR refresh launched: calls=%d, want 2", iter, got)
		}
	}
}

func TestMultiStatusCached_InvalidateDropsInFlightRefresh(t *testing.T) {
	var calls atomic.Int64
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})

	md := &MultiDaemon{
		multiStatusFn: func() MultiStatusReport {
			n := int(calls.Add(1))
			if n == 2 {
				close(refreshStarted)
				<-releaseRefresh
			}
			return MultiStatusReport{
				MultiRepo:     true,
				RepoCount:     n,
				OverallHealth: "green",
			}
		},
	}

	_ = md.MultiStatusCached(5 * time.Second)
	cur := md.statusCache.Load()
	md.statusCache.Store(&multiStatusCacheEntry{
		report:   cur.report,
		cachedAt: time.Now().Add(-10 * time.Second),
		gen:      cur.gen,
	})

	// Trigger background refresh (call #2).
	_ = md.MultiStatusCached(5 * time.Second)
	<-refreshStarted

	// Invalidate while call #2 is still in flight.
	md.invalidateStatusCache()
	close(releaseRefresh)

	// Wait until background refresh goroutine exits.
	deadline := time.Now().Add(2 * time.Second)
	for md.statusRefreshRunning.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if md.statusCache.Load() != nil {
		t.Fatal("in-flight pre-invalidation refresh should not repopulate invalidated cache")
	}

	// Next call must compute call #3 synchronously.
	r := md.MultiStatusCached(5 * time.Second)
	if r.RepoCount != 3 {
		t.Fatalf("post-invalidation repo_count=%d, want 3", r.RepoCount)
	}
}

func TestMultiStatusCached_CloseWaitsForInFlightAndSuppressesNewSWR(t *testing.T) {
	var calls atomic.Int64
	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})

	md := &MultiDaemon{
		multiStatusFn: func() MultiStatusReport {
			n := int(calls.Add(1))
			if n == 2 {
				close(refreshStarted)
				<-releaseRefresh
			}
			return MultiStatusReport{
				MultiRepo:     true,
				RepoCount:     n,
				OverallHealth: "green",
			}
		},
	}

	// Populate initial entry, then expire it so SWR spawns call #2.
	_ = md.MultiStatusCached(5 * time.Second)
	cur := md.statusCache.Load()
	md.statusCache.Store(&multiStatusCacheEntry{
		report:   cur.report,
		cachedAt: time.Now().Add(-10 * time.Second),
		gen:      cur.gen,
	})
	_ = md.MultiStatusCached(5 * time.Second)
	<-refreshStarted

	// Close() must block until in-flight SWR goroutine completes.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- md.Close()
	}()

	select {
	case err := <-closeDone:
		t.Fatalf("Close() returned early while SWR refresh was still in flight (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseRefresh)

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not return after in-flight SWR refresh exited")
	}

	// After Close(), expired cache entries must not spawn new SWR goroutines.
	md.statusCache.Store(&multiStatusCacheEntry{
		report:   MultiStatusReport{MultiRepo: true, RepoCount: 99, OverallHealth: "green"},
		cachedAt: time.Now().Add(-10 * time.Second),
		gen:      md.statusCacheGen.Load(),
	})
	beforeCalls := calls.Load()
	r := md.MultiStatusCached(5 * time.Second)
	if r.RepoCount != 99 {
		t.Fatalf("post-close expired cache returned repo_count=%d, want 99", r.RepoCount)
	}
	time.Sleep(30 * time.Millisecond)
	if got := calls.Load(); got != beforeCalls {
		t.Fatalf("expected no new SWR launch after Close(); calls increased from %d to %d", beforeCalls, got)
	}
	if md.statusRefreshRunning.Load() {
		t.Fatal("statusRefreshRunning should be false when SWR launch is suppressed after Close()")
	}
}
