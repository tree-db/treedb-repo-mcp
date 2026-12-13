package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func runInternalGit(t *testing.T, dir string, args ...string) string {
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

func setupInternalMirror(t *testing.T) (authorDir, mirrorDir string) {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "origin.git")
	authorDir = filepath.Join(root, "author")
	mirrorDir = filepath.Join(root, "mirror")

	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runInternalGit(t, bareDir, "init", "--bare", "-b", "main")
	if out, err := exec.Command("git", "clone", "-q", bareDir, authorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone author: %v\n%s", err, string(out))
	}
	runInternalGit(t, authorDir, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(authorDir, "base.md"), []byte("# Base\n\nBaseline internal_base_101.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runInternalGit(t, authorDir, "add", "base.md")
	runInternalGit(t, authorDir, "commit", "-q", "-m", "initial")
	runInternalGit(t, authorDir, "push", "-q", "-u", "origin", "main")
	if out, err := exec.Command("git", "clone", "-q", "-b", "main", bareDir, mirrorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone mirror: %v\n%s", err, string(out))
	}
	return authorDir, mirrorDir
}

func openInternalDaemon(t *testing.T, repoDir string, gitPoll time.Duration, initialSync bool) (*store.Store, *Daemon) {
	t.Helper()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "db")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.MaintainInterval = 0
	cfg.GitPollInterval = gitPoll

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if initialSync {
		if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("initial SyncRepo: %v", err)
		}
	}
	d, err := New(st, Options{Logf: t.Logf})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return st, d
}

func TestPollGitAndSync_RetriesTransientPostFFSyncFailureWithoutWatch(t *testing.T) {
	authorDir, mirrorDir := setupInternalMirror(t)
	_, d := openInternalDaemon(t, mirrorDir, 100*time.Millisecond, true)

	// Push an upstream commit.
	if err := os.WriteFile(filepath.Join(authorDir, "retry.md"), []byte("# Retry\n\nMarker transient_retry_token_81818.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runInternalGit(t, authorDir, "add", "retry.md")
	runInternalGit(t, authorDir, "commit", "-q", "-m", "add retry")
	runInternalGit(t, authorDir, "push", "-q", "origin", "main")
	wantHead := runInternalGit(t, authorDir, "rev-parse", "HEAD")

	// Inject a transient failure on the first SyncRepo call after ApplyRepoFastForward.
	var calls atomic.Int32
	d.syncRepoFn = func(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
		if calls.Add(1) == 1 {
			return ingest.RepoSyncStats{}, errors.New("injected transient embedder 503")
		}
		return ingest.SyncRepo(ctx, st, opts)
	}

	// First poll fast-forwards HEAD to wantHead, then fails SyncRepo.
	pull1, stats1, gitErr1, repoErr1 := d.pollGitAndSync(context.Background(), false)
	if gitErr1 != nil || pull1 == nil || !pull1.Updated || pull1.NewHeadSHA != wantHead {
		t.Fatalf("expected fast-forward to %s, got pull=%+v gitErr=%v", wantHead, pull1, gitErr1)
	}
	if repoErr1 == nil || stats1 != nil {
		t.Fatalf("expected injected repoErr on first poll, got stats=%+v repoErr=%v", stats1, repoErr1)
	}
	if !d.isGitSyncPending() {
		t.Fatalf("expected gitSyncPending=true after failed post-FF SyncRepo")
	}

	// Second poll has no new remote commits (TargetSHA == HEAD), yet MUST retry SyncRepo.
	pull2, stats2, gitErr2, repoErr2 := d.pollGitAndSync(context.Background(), false)
	if gitErr2 != nil || repoErr2 != nil || stats2 == nil {
		t.Fatalf("expected second poll to retry SyncRepo cleanly, got pull=%+v stats=%+v gitErr=%v repoErr=%v", pull2, stats2, gitErr2, repoErr2)
	}
	if d.isGitSyncPending() {
		t.Fatalf("expected gitSyncPending=false after retry succeeded")
	}
	resp, err := d.Engine().SearchCode(context.Background(), search.CodeOptions{Query: "transient_retry_token_81818"})
	if err != nil || len(resp.Hits) == 0 {
		t.Fatalf("expected retry.md indexed after recovery, err=%v hits=%d", err, len(resp.Hits))
	}
	st := d.Status()
	if st.RepoSyncState == nil || st.RepoSyncState.HeadSHA != wantHead {
		t.Fatalf("expected repo_sync_state.head_sha=%s, got %+v", wantHead, st.RepoSyncState)
	}
}

func TestPollGitAndSync_NoOpAndSkippedDoNotAcquireSyncMu(t *testing.T) {
	_, mirrorDir := setupInternalMirror(t)
	_, d := openInternalDaemon(t, mirrorDir, 60*time.Second, true)

	// Hold syncMu across a no-op poll; if pollGitAndSync tried to lock syncMu it would deadlock.
	d.syncMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		pull, stats, gitErr, repoErr := d.pollGitAndSync(context.Background(), false)
		if gitErr != nil || repoErr != nil || stats != nil || pull == nil || pull.Updated {
			t.Errorf("unexpected no-op poll result: pull=%+v stats=%+v gitErr=%v repoErr=%v", pull, stats, gitErr, repoErr)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		d.syncMu.Unlock()
		t.Fatalf("no-op background poll blocked on syncMu")
	}
	d.syncMu.Unlock()
}

func TestStartInitialSync_DecoupledFromRemoteGitErrors(t *testing.T) {
	_, mirrorDir := setupInternalMirror(t)
	// Break the remote URL so git fetch would fail immediately if StartInitialSync invoked it.
	runInternalGit(t, mirrorDir, "remote", "set-url", "origin", "/nonexistent/offline/origin.git")

	_, d := openInternalDaemon(t, mirrorDir, 60*time.Second, false)
	waitInit := d.StartInitialSync(context.Background())
	waitInit()

	st := d.Status()
	if st.RepoSyncState == nil || st.RepoSyncState.FilesIndexed == 0 {
		t.Fatalf("expected StartInitialSync to index local repo immediately despite broken remote, got %+v", st.RepoSyncState)
	}
	if st.Daemon == nil || st.Daemon.LastGitError != "" {
		t.Fatalf("expected StartInitialSync not to invoke remote git poll, got last_git_error=%q", st.Daemon.LastGitError)
	}
}

func TestTriggerSync_CanceledContextDoesNotPolluteLastGitError(t *testing.T) {
	_, mirrorDir := setupInternalMirror(t)
	_, d := openInternalDaemon(t, mirrorDir, 60*time.Second, true)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _ = d.TriggerSync(canceledCtx, true, false, false)
	st := d.Status()
	if st.Daemon != nil && st.Daemon.LastGitError != "" {
		t.Fatalf("canceled caller context must not overwrite last_git_error, got %q", st.Daemon.LastGitError)
	}
}
