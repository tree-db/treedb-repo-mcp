package daemon

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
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
