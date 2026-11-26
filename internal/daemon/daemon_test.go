package daemon_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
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
