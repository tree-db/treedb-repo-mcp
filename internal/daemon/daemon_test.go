package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupDaemonMirror(t *testing.T) (authorDir, mirrorDir string) {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "origin.git")
	authorDir = filepath.Join(root, "author")
	mirrorDir = filepath.Join(root, "mirror")

	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, bareDir, "init", "--bare", "-b", "main")
	if out, err := exec.Command("git", "clone", "-q", bareDir, authorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone author: %v\n%s", err, string(out))
	}
	runGit(t, authorDir, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(authorDir, "base.md"), []byte("# Base\n\nInitial baseline alpha_token_101.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, authorDir, "add", "base.md")
	runGit(t, authorDir, "commit", "-q", "-m", "initial")
	runGit(t, authorDir, "push", "-q", "-u", "origin", "main")

	if out, err := exec.Command("git", "clone", "-q", "-b", "main", bareDir, mirrorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone mirror: %v\n%s", err, string(out))
	}
	return authorDir, mirrorDir
}

func openTestDaemon(t *testing.T, repoDir string, gitPoll time.Duration) (*store.Store, *daemon.Daemon) {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true // prove git poller indexes commits directly without relying on fsnotify
	cfg.MaintainInterval = 0
	cfg.GitPollInterval = gitPoll

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	d, err := daemon.New(st, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	return st, d
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func TestDaemonGitPollAutoIndexesNewAndDeletedUpstreamCommits(t *testing.T) {
	authorDir, mirrorDir := setupDaemonMirror(t)
	_, d := openTestDaemon(t, mirrorDir, 100*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := d.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	// Push a brand-new commit to origin/main.
	newFile := filepath.Join(authorDir, "papers", "wave2.md")
	if err := os.MkdirAll(filepath.Dir(newFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("# Wave 2\n\nUnique marker perimetric_hylleraas_88421.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, authorDir, "add", "papers/wave2.md")
	runGit(t, authorDir, "commit", "-q", "-m", "add wave2")
	runGit(t, authorDir, "push", "-q", "origin", "main")
	wantHead := runGit(t, authorDir, "rev-parse", "HEAD")

	waitForCondition(t, 10*time.Second, "git poller fast-forward and index wave2.md", func() bool {
		resp, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "perimetric_hylleraas_88421"})
		if err != nil || len(resp.Hits) == 0 {
			return false
		}
		st := d.Status()
		return st.CurrentHeadSHA == wantHead &&
			st.RepoSyncState != nil && st.RepoSyncState.HeadSHA == wantHead &&
			st.Daemon != nil && st.Daemon.GitPolling && st.Daemon.GitPullsApplied >= 1 &&
			st.Daemon.LastGitPoll != "" && st.Daemon.LastGitError == "" && st.Daemon.LastGitSkip == ""
	})

	// Push a commit deleting papers/wave2.md and verify index removes it automatically.
	runGit(t, authorDir, "rm", "-q", "papers/wave2.md")
	runGit(t, authorDir, "commit", "-q", "-m", "remove wave2")
	runGit(t, authorDir, "push", "-q", "origin", "main")
	delHead := runGit(t, authorDir, "rev-parse", "HEAD")

	waitForCondition(t, 10*time.Second, "git poller fast-forward and remove deleted wave2.md", func() bool {
		resp, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "perimetric_hylleraas_88421"})
		if err != nil || len(resp.Hits) != 0 {
			return false
		}
		st := d.Status()
		return st.CurrentHeadSHA == delHead &&
			st.RepoSyncState != nil && st.RepoSyncState.HeadSHA == delHead &&
			st.Daemon != nil && st.Daemon.GitPullsApplied >= 2
	})
}

func TestDaemonGitPollSkipsDirtyAndRecovers(t *testing.T) {
	authorDir, mirrorDir := setupDaemonMirror(t)
	_, d := openTestDaemon(t, mirrorDir, 100*time.Millisecond)

	// Dirty the mirror checkout before starting background polling.
	dirtyPath := filepath.Join(mirrorDir, "base.md")
	dirtyBody := "# Local dirty edit\n"
	if err := os.WriteFile(dirtyPath, []byte(dirtyBody), 0o644); err != nil {
		t.Fatal(err)
	}
	oldHead := ingest.GitHeadSHA(mirrorDir)

	if err := os.WriteFile(filepath.Join(authorDir, "fresh.md"), []byte("# Fresh\n\nMarker recovery_token_55991.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, authorDir, "add", "fresh.md")
	runGit(t, authorDir, "commit", "-q", "-m", "add fresh")
	runGit(t, authorDir, "push", "-q", "origin", "main")
	wantHead := runGit(t, authorDir, "rev-parse", "HEAD")

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := d.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	waitForCondition(t, 10*time.Second, "dirty_worktree skip recorded", func() bool {
		st := d.Status()
		return st.Daemon != nil && strings.Contains(st.Daemon.LastGitSkip, "dirty_worktree") && st.Daemon.LastGitError == ""
	})
	if got := ingest.GitHeadSHA(mirrorDir); got != oldHead {
		t.Fatalf("dirty mirror HEAD changed: %s != %s", got, oldHead)
	}
	if raw, _ := os.ReadFile(dirtyPath); string(raw) != dirtyBody {
		t.Fatalf("dirty file modified: %q", string(raw))
	}

	// Clean the worktree; poller should recover automatically.
	runGit(t, mirrorDir, "checkout", "--", "base.md")
	waitForCondition(t, 10*time.Second, "git poller recovery after cleaning worktree", func() bool {
		resp, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "recovery_token_55991"})
		if err != nil || len(resp.Hits) == 0 {
			return false
		}
		st := d.Status()
		return st.CurrentHeadSHA == wantHead && st.Daemon != nil && st.Daemon.LastGitSkip == "" && st.Daemon.LastGitError == ""
	})
}

func TestDaemonTriggerSyncPullsWhenEnabledAndSkipsWhenDisabled(t *testing.T) {
	// 1. Enabled (default 60s): TriggerSync pulls immediately.
	authorDir, mirrorDir := setupDaemonMirror(t)
	_, dEnabled := openTestDaemon(t, mirrorDir, 60*time.Second)

	if err := os.WriteFile(filepath.Join(authorDir, "sync_now.md"), []byte("# SyncNow\n\nImmediate marker syncnow_token_77112.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, authorDir, "add", "sync_now.md")
	runGit(t, authorDir, "commit", "-q", "-m", "add sync_now")
	runGit(t, authorDir, "push", "-q", "origin", "main")
	wantHead := runGit(t, authorDir, "rev-parse", "HEAD")

	res, err := dEnabled.TriggerSync(context.Background(), true, false, false)
	if err != nil {
		t.Fatalf("TriggerSync (enabled): %v", err)
	}
	if res.GitPull == nil || !res.GitPull.Updated || res.GitPull.NewHeadSHA != wantHead {
		t.Fatalf("expected TriggerSync to fast-forward to %s, got %+v", wantHead, res.GitPull)
	}
	if res.Repo == nil || res.Repo.HeadSHA != wantHead {
		t.Fatalf("expected SyncRepo at %s, got %+v", wantHead, res.Repo)
	}

	// 2. Disabled (--git-poll 0): TriggerSync does NOT touch remote.
	authorDir2, mirrorDir2 := setupDaemonMirror(t)
	_, dDisabled := openTestDaemon(t, mirrorDir2, 0)
	oldHead2 := ingest.GitHeadSHA(mirrorDir2)

	if err := os.WriteFile(filepath.Join(authorDir2, "remote_only.md"), []byte("# RemoteOnly\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, authorDir2, "add", "remote_only.md")
	runGit(t, authorDir2, "commit", "-q", "-m", "remote only")
	runGit(t, authorDir2, "push", "-q", "origin", "main")

	res2, err := dDisabled.TriggerSync(context.Background(), true, false, false)
	if err != nil {
		t.Fatalf("TriggerSync (disabled): %v", err)
	}
	if res2.GitPull != nil {
		t.Fatalf("expected nil GitPull when GitPollInterval=0, got %+v", res2.GitPull)
	}
	if got := ingest.GitHeadSHA(mirrorDir2); got != oldHead2 {
		t.Fatalf("HEAD changed despite GitPollInterval=0: got %s want %s", got, oldHead2)
	}
}

func TestDaemonGitPollWithFSNotifyWatcherIndexesNewDirectories(t *testing.T) {
	authorDir, mirrorDir := setupDaemonMirror(t)
	cfg, err := config.DefaultConfig(mirrorDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.DisableWatch = false
	cfg.WatchDebounce = 100 * time.Millisecond
	cfg.MaintainInterval = 0
	cfg.GitPollInterval = 100 * time.Millisecond

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	d, err := daemon.New(st, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waitBG := d.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	waitForCondition(t, 5*time.Second, "watcher active", func() bool {
		st := d.Status()
		return st.Daemon != nil && st.Daemon.Watching && st.Daemon.GitPolling
	})

	// Push a commit creating a new nested directory and file.
	nested := filepath.Join(authorDir, "newdir", "nested", "report.md")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("# Nested\n\nWatcher+GitPoll marker nested_dir_token_44201.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, authorDir, "add", "newdir/nested/report.md")
	runGit(t, authorDir, "commit", "-q", "-m", "add nested dir")
	runGit(t, authorDir, "push", "-q", "origin", "main")

	waitForCondition(t, 10*time.Second, "new directory file indexed by git poll + watcher", func() bool {
		resp, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "nested_dir_token_44201"})
		return err == nil && len(resp.Hits) > 0
	})

	// Verify local edit inside the newly created directory is also picked up by fsnotify.
	localEdit := filepath.Join(mirrorDir, "newdir", "nested", "local_followup.md")
	if err := os.WriteFile(localEdit, []byte("# Followup\n\nLocal edit marker local_watch_token_99312.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 10*time.Second, "local edit in FF-created dir indexed by fsnotify", func() bool {
		resp, err := d.Engine().SearchCode(ctx, search.CodeOptions{Query: "local_watch_token_99312"})
		return err == nil && len(resp.Hits) > 0
	})
}

func TestDaemonCLIProxyQueryAndGraphOverUnix(t *testing.T) {
	repoDir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("pkg/service.go", `package pkg

// Unique phrase: quantum telemetry beacon marker.
func LeafAction(x string) error {
	return nil
}

func MiddleStep(x string) error {
	return LeafAction(x)
}

func EntryHandler(x string) error {
	return MiddleStep(x)
}
`)
	write("pkg/service_test.go", `package pkg

import "testing"

func TestLeafAction(t *testing.T) {
	_ = LeafAction("test")
}
`)

	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-q", "-m", "initial")

	// Keep socket path short for macOS 104-byte sun_path limit.
	sockPath := filepath.Join(os.TempDir(), fmt.Sprintf("tdmcp-cli-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	// 1. Absent socket MUST return ErrDaemonUnavailable for both QueryOverUnix and GraphOverUnix.
	if _, err := daemon.QueryOverUnix(context.Background(), sockPath, daemon.CLIQueryRequest{
		Target: "code",
		Query:  "LeafAction",
	}); !errors.Is(err, daemon.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable for missing socket (query), got %v", err)
	}
	if _, err := daemon.GraphOverUnix(context.Background(), sockPath, search.CodeGraphOptions{
		Symbol: "LeafAction",
		Mode:   "callers",
	}); !errors.Is(err, daemon.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable for missing socket (graph), got %v", err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.SocketPath = sockPath
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.MaintainInterval = 0
	cfg.GitPollInterval = 0

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Commit a new caller WITHOUT re-syncing to verify --ref HEAD overlay through the daemon proxy.
	write("pkg/extra.go", `package pkg

func OverlayEntry(x string) error {
	return LeafAction(x)
}
`)
	runGit(t, repoDir, "add", "pkg/extra.go")
	runGit(t, repoDir, "commit", "-q", "-m", "add overlay caller")

	d, err := daemon.New(st, daemon.Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan struct{})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- d.ServeWithReady(ctx, http.NotFoundHandler(), func() {
			close(readyCh)
		})
	}()
	defer func() {
		cancel()
		if err := <-serveErrCh; err != nil {
			t.Errorf("ServeWithReady: %v", err)
		}
	}()
	<-readyCh

	// 2. /cli/query: all, code, phrase, symbol
	for _, target := range []string{"all", "code"} {
		raw, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
			Target: target,
			Query:  "LeafAction",
			TopK:   5,
		})
		if err != nil {
			t.Fatalf("QueryOverUnix target=%s: %v", target, err)
		}
		var res search.Response
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("decode target=%s response: %v", target, err)
		}
		if len(res.Hits) == 0 {
			t.Fatalf("expected hits for target=%s, got 0", target)
		}
	}

	phraseRaw, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
		Target: "phrase",
		Query:  "quantum telemetry beacon",
		TopK:   5,
	})
	if err != nil {
		t.Fatalf("QueryOverUnix phrase: %v", err)
	}
	var phraseRes search.Response
	if err := json.Unmarshal(phraseRaw, &phraseRes); err != nil {
		t.Fatalf("decode phrase response: %v", err)
	}
	if len(phraseRes.Hits) == 0 {
		t.Fatalf("expected phrase hits, got 0")
	}

	symRaw, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
		Target:   "symbol",
		Query:    "LeafAction",
		DefsOnly: true,
		TopK:     5,
	})
	if err != nil {
		t.Fatalf("QueryOverUnix symbol: %v", err)
	}
	var symRes search.SymbolResponse
	if err := json.Unmarshal(symRaw, &symRes); err != nil {
		t.Fatalf("decode symbol response: %v", err)
	}
	if len(symRes.Hits) == 0 || symRes.Hits[0].Name != "LeafAction" {
		t.Fatalf("expected LeafAction symbol hit, got %+v", symRes.Hits)
	}

	// 3. /cli/graph: summary, callers, callees, blast_radius, call_path, and ref=HEAD overlay
	for _, tc := range []struct {
		name  string
		opts  search.CodeGraphOptions
		check func(t *testing.T, r search.CodeGraphResponse)
	}{
		{
			name: "summary",
			opts: search.CodeGraphOptions{Symbol: "LeafAction", Mode: "summary"},
			check: func(t *testing.T, r search.CodeGraphResponse) {
				if len(r.Callers) < 2 {
					t.Fatalf("expected >=2 callers in summary, got %+v", r.Callers)
				}
			},
		},
		{
			name: "callers",
			opts: search.CodeGraphOptions{Symbol: "LeafAction", Mode: "callers"},
			check: func(t *testing.T, r search.CodeGraphResponse) {
				if len(r.Callers) != 2 || r.Callers[0].CallerName != "MiddleStep" {
					t.Fatalf("unexpected callers: %+v", r.Callers)
				}
			},
		},
		{
			name: "callees",
			opts: search.CodeGraphOptions{Symbol: "EntryHandler", Mode: "callees"},
			check: func(t *testing.T, r search.CodeGraphResponse) {
				if len(r.Callees) != 1 || r.Callees[0].CalleeName != "MiddleStep" {
					t.Fatalf("unexpected callees: %+v", r.Callees)
				}
			},
		},
		{
			name: "blast_radius",
			opts: search.CodeGraphOptions{Symbol: "LeafAction", Mode: "blast_radius", Depth: 2},
			check: func(t *testing.T, r search.CodeGraphResponse) {
				if r.Impact == nil || r.Impact.TotalImpactedSymbols < 3 {
					t.Fatalf("unexpected blast_radius impact: %+v", r.Impact)
				}
			},
		},
		{
			name: "call_path",
			opts: search.CodeGraphOptions{Symbol: "EntryHandler", Target: "LeafAction", Mode: "call_path", Depth: 5},
			check: func(t *testing.T, r search.CodeGraphResponse) {
				if r.PathFound == nil || !*r.PathFound || len(r.CallPath) != 2 {
					t.Fatalf("expected 2-hop call_path, got found=%v steps=%+v", r.PathFound, r.CallPath)
				}
			},
		},
		{
			name: "ref_head_overlay",
			opts: search.CodeGraphOptions{Symbol: "LeafAction", Mode: "callers", Ref: "HEAD"},
			check: func(t *testing.T, r search.CodeGraphResponse) {
				found := false
				for _, c := range r.Callers {
					if c.CallerName == "OverlayEntry" {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected OverlayEntry via ref=HEAD, got %+v", r.Callers)
				}
			},
		},
	} {
		t.Run("graph_"+tc.name, func(t *testing.T) {
			raw, err := daemon.GraphOverUnix(ctx, sockPath, tc.opts)
			if err != nil {
				t.Fatalf("GraphOverUnix %s: %v", tc.name, err)
			}
			var gr search.CodeGraphResponse
			if err := json.Unmarshal(raw, &gr); err != nil {
				t.Fatalf("decode %s: %v", tc.name, err)
			}
			tc.check(t, gr)
		})
	}

	// 4. HTTP 4xx/5xx daemon errors MUST propagate and MUST NOT wrap ErrDaemonUnavailable.
	if _, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
		Target: "bogus_target",
		Query:  "LeafAction",
	}); err == nil || errors.Is(err, daemon.ErrDaemonUnavailable) {
		t.Fatalf("expected non-ErrDaemonUnavailable error for bad target, got %v", err)
	}
	if _, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
		Target: "code",
		Query:  "LeafAction",
		Ref:    "nonexistent_ref_deadbeef123456",
	}); err == nil || errors.Is(err, daemon.ErrDaemonUnavailable) {
		t.Fatalf("expected non-ErrDaemonUnavailable error for invalid ref, got %v", err)
	}
	if _, err := daemon.GraphOverUnix(ctx, sockPath, search.CodeGraphOptions{
		Symbol: "LeafAction",
		Mode:   "invalid_mode",
	}); err == nil || errors.Is(err, daemon.ErrDaemonUnavailable) {
		t.Fatalf("expected non-ErrDaemonUnavailable error for bad graph mode, got %v", err)
	}

	// 5. Daemon TriggerSync must invalidate the CSR graph cache so newly synced callers appear without --ref.
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}
	postSyncRaw, err := daemon.GraphOverUnix(ctx, sockPath, search.CodeGraphOptions{
		Symbol: "LeafAction",
		Mode:   "callers",
	})
	if err != nil {
		t.Fatalf("GraphOverUnix post-sync: %v", err)
	}
	var postSyncRes search.CodeGraphResponse
	if err := json.Unmarshal(postSyncRaw, &postSyncRes); err != nil {
		t.Fatalf("decode post-sync graph: %v", err)
	}
	foundSynced := false
	for _, c := range postSyncRes.Callers {
		if c.CallerName == "OverlayEntry" {
			foundSynced = true
		}
	}
	if !foundSynced {
		t.Fatalf("expected OverlayEntry after daemon TriggerSync cache invalidation, got %+v", postSyncRes.Callers)
	}
	postSyncPhraseRaw, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
		Target: "phrase",
		Query:  "OverlayEntry",
		TopK:   5,
	})
	if err != nil {
		t.Fatalf("QueryOverUnix post-sync phrase: %v", err)
	}
	var postSyncPhraseRes search.Response
	if err := json.Unmarshal(postSyncPhraseRaw, &postSyncPhraseRes); err != nil {
		t.Fatalf("decode post-sync phrase: %v", err)
	}
	if len(postSyncPhraseRes.Hits) == 0 || postSyncPhraseRes.Hits[0].Path != "pkg/extra.go" {
		t.Fatalf("expected OverlayEntry phrase hit in pkg/extra.go after TriggerSync invalidation, got %+v", postSyncPhraseRes.Hits)
	}

	// 6. No-op TriggerSync (unchanged repo advancing SyncedAt) refreshes both CSR and hot text cache watermarks cleanly.
	if _, err := d.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("no-op TriggerSync: %v", err)
	}
	postNoopRaw, err := daemon.GraphOverUnix(ctx, sockPath, search.CodeGraphOptions{
		Symbol: "LeafAction",
		Mode:   "callers",
		Ref:    "HEAD",
	})
	if err != nil {
		t.Fatalf("GraphOverUnix post-noop ref=HEAD: %v", err)
	}
	var postNoopRes search.CodeGraphResponse
	if err := json.Unmarshal(postNoopRaw, &postNoopRes); err != nil {
		t.Fatalf("decode post-noop graph: %v", err)
	}
	if len(postNoopRes.Callers) < 3 {
		t.Fatalf("expected >=3 callers after no-op watermark refresh, got %+v", postNoopRes.Callers)
	}
	postNoopPhraseRaw, err := daemon.QueryOverUnix(ctx, sockPath, daemon.CLIQueryRequest{
		Target: "phrase",
		Query:  "OverlayEntry",
		Ref:    "HEAD",
		TopK:   5,
	})
	if err != nil {
		t.Fatalf("QueryOverUnix post-noop phrase ref=HEAD: %v", err)
	}
	var postNoopPhraseRes search.Response
	if err := json.Unmarshal(postNoopPhraseRaw, &postNoopPhraseRes); err != nil {
		t.Fatalf("decode post-noop phrase: %v", err)
	}
	if len(postNoopPhraseRes.Hits) == 0 || postNoopPhraseRes.Hits[0].Path != "pkg/extra.go" {
		t.Fatalf("expected OverlayEntry phrase hit after no-op watermark refresh, got %+v", postNoopPhraseRes.Hits)
	}
}
