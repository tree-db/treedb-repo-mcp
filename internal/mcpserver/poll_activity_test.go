package mcpserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
)

func m3RunGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=M3MCPTest",
		"GIT_AUTHOR_EMAIL=m3mcp@example.com",
		"GIT_COMMITTER_NAME=M3MCPTest",
		"GIT_COMMITTER_EMAIL=m3mcp@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
}

func m3SetupMirrorPair(t *testing.T, root, slug, initFile, initBody string) (authorDir, mirrorDir string) {
	t.Helper()
	bareDir := filepath.Join(root, slug+"-origin.git")
	authorDir = filepath.Join(root, slug+"-author")
	mirrorDir = filepath.Join(root, "mirrors", slug)
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	m3RunGitCmd(t, bareDir, "init", "--bare", "-b", "main")
	if out, err := exec.Command("git", "clone", "-q", bareDir, authorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone author: %v\n%s", err, string(out))
	}
	m3RunGitCmd(t, authorDir, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(authorDir, initFile), []byte(initBody), 0o644); err != nil {
		t.Fatal(err)
	}
	m3RunGitCmd(t, authorDir, "add", initFile)
	m3RunGitCmd(t, authorDir, "commit", "-q", "-m", "v1")
	m3RunGitCmd(t, authorDir, "push", "-q", "-u", "origin", "main")
	if err := os.MkdirAll(filepath.Dir(mirrorDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "clone", "-q", "-b", "main", bareDir, mirrorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone mirror: %v\n%s", err, string(out))
	}
	return authorDir, mirrorDir
}

func m3PushCommit(t *testing.T, authorDir, relFile, body, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(authorDir, relFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	m3RunGitCmd(t, authorDir, "add", relFile)
	m3RunGitCmd(t, authorDir, "commit", "-q", "-m", msg)
	m3RunGitCmd(t, authorDir, "push", "-q", "origin", "main")
}

func m3WaitCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestMCPNoteRepoActivity_WakesIdleUnpinnedGitPollerOnlyOnCadenceShorten(t *testing.T) {
	tmp := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)

	activeAuthor, activeMirror := m3SetupMirrorPair(
		t, tmp, "acme__active", "active.go",
		"package active\nfunc M3ActiveBaselineV1() {}\n",
	)
	idleAuthor, idleMirror := m3SetupMirrorPair(
		t, tmp, "acme__idle", "idle.go",
		"package idle\nfunc M3IdleBaselineV1() {}\n",
	)

	cfgActive, err := config.DefaultConfig(activeMirror)
	if err != nil {
		t.Fatal(err)
	}
	cfgActive.DataDir = filepath.Join(tmp, "data", "active-db")
	cfgActive.GitHubRepo = "acme/active"
	cfgActive.DisableGitHub = true
	cfgActive.DisableWatch = true
	cfgActive.MaintainInterval = 0
	cfgActive.GitPollInterval = 60 * time.Second

	cfgIdle, err := config.DefaultConfig(idleMirror)
	if err != nil {
		t.Fatal(err)
	}
	cfgIdle.DataDir = filepath.Join(tmp, "data", "idle-db")
	cfgIdle.GitHubRepo = "acme/idle"
	cfgIdle.DisableGitHub = true
	cfgIdle.DisableWatch = true
	cfgIdle.MaintainInterval = 0
	cfgIdle.GitPollInterval = 60 * time.Second

	reg := config.RegistryConfig{
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
	}
	items := []config.NamedRepoConfig{
		{
			Name:        "acme/active",
			Config:      cfgActive,
			Pinned:      false,
			AutoManaged: true,
			AddedAt:     now.Add(-5 * time.Minute), // already in <1h active 2m tier
		},
		{
			Name:        "acme/idle",
			Config:      cfgIdle,
			Pinned:      false,
			AutoManaged: true,
			AddedAt:     now.Add(-48 * time.Hour), // >=24h cold 30m tier
		},
	}

	sockPath := config.DefaultSocketPath(tmp, "m3-mcp-wake.sock", "m3-mcp-wake")
	md, err := daemon.NewMultiWithRegistry("", reg, items, sockPath, "", daemon.Options{
		Logf:                     func(string, ...any) {},
		GitPollSem:               make(chan struct{}, 2),
		DisablePollStartupJitter: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() { _ = md.Close() }()

	srv, err := NewMultiFromDaemon(md)
	if err != nil {
		t.Fatalf("NewMultiFromDaemon: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	waitInit := md.StartInitialSync(ctx)
	waitInit()
	waitBG := md.StartBackgroundSync(ctx)
	defer func() {
		cancel()
		waitBG()
	}()

	mrActive, err := md.GetRepo("acme/active")
	if err != nil {
		t.Fatal(err)
	}
	mrIdle, err := md.GetRepo("acme/idle")
	if err != nil {
		t.Fatal(err)
	}

	// Wait until both repos record their initial startup git poll.
	m3WaitCondition(t, 5*time.Second, "initial startup git polls recorded", func() bool {
		stA := mrActive.Daemon.Status()
		stI := mrIdle.Daemon.Status()
		return stA.Daemon != nil && stA.Daemon.LastGitPoll != "" &&
			stI.Daemon != nil && stI.Daemon.LastGitPoll != ""
	})

	// Push new upstream commits to both origins while both pollers are sleeping
	// (2m on acme/active, 30m on acme/idle).
	m3PushCommit(t, activeAuthor, "active_v2.go", "package active\nfunc M3ActiveNoWakeV2() {}\n", "active v2")
	m3PushCommit(t, idleAuthor, "idle_v2.go", "package idle\nfunc M3IdleWakeOnceV2() {}\n", "idle v2")

	// 1. Unscoped all-repo fan-out search_code MUST skip NoteRepoActivity and NOT wake acme/idle.
	_, isErr := callToolJSON(t, srv, "search_code", map[string]any{
		"query": "M3IdleWakeOnceV2",
	})
	if isErr {
		t.Fatalf("unscoped search_code returned error")
	}
	time.Sleep(80 * time.Millisecond)
	if stI := mrIdle.Daemon.Status(); stI.Daemon == nil || stI.Daemon.GitPullsApplied != 0 {
		t.Fatalf("unscoped search_code unexpectedly woke 30m-idle git poller: %+v", stI.Daemon)
	}

	// 2. Scoped query on already-active 2m acme/active MUST NOT trigger WakeGitPoller.
	_, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "acme/active",
		"query": "M3ActiveBaselineV1",
	})
	if isErr {
		t.Fatalf("scoped search_code on acme/active returned error")
	}
	time.Sleep(80 * time.Millisecond)
	if stA := mrActive.Daemon.Status(); stA.Daemon == nil || stA.Daemon.GitPullsApplied != 0 {
		t.Fatalf("querying already-active 2m repo triggered spurious WakeGitPoller: %+v", stA.Daemon)
	}

	// 3. Scoped query on 30m-idle acme/idle MUST trigger NoteRepoActivity -> WakeGitPoller
	// once as cadence shortens (30m -> 2m), pulling and indexing M3IdleWakeOnceV2 immediately.
	_, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "acme/idle",
		"query": "M3IdleBaselineV1",
	})
	if isErr {
		t.Fatalf("scoped search_code on acme/idle returned error")
	}
	m3WaitCondition(t, 5*time.Second, "acme/idle woken immediately to pull and index M3IdleWakeOnceV2", func() bool {
		out, callErr := callToolJSON(t, srv, "search_code", map[string]any{
			"repo":  "acme/idle",
			"query": "M3IdleWakeOnceV2",
		})
		return !callErr && strings.Contains(out, "idle_v2.go")
	})
	if stI := mrIdle.Daemon.Status(); stI.Daemon == nil || stI.Daemon.GitPullsApplied != 1 {
		t.Fatalf("expected exactly 1 woken git pull on acme/idle, got %+v", stI.Daemon)
	}

	// 4. Push v3 to acme/idle and query again immediately: since acme/idle is now
	// already in the 2m active tier (newGit == prevGit == 2m), it MUST NOT re-wake.
	m3PushCommit(t, idleAuthor, "idle_v3.go", "package idle\nfunc M3IdleNoStormV3() {}\n", "idle v3")
	_, isErr = callToolJSON(t, srv, "search_code", map[string]any{
		"repo":  "acme/idle",
		"query": "M3IdleWakeOnceV2",
	})
	if isErr {
		t.Fatalf("second scoped search_code on acme/idle returned error")
	}
	time.Sleep(80 * time.Millisecond)
	if stI := mrIdle.Daemon.Status(); stI.Daemon == nil || stI.Daemon.GitPullsApplied != 1 {
		t.Fatalf("repeated query on now-active 2m repo triggered spurious WakeGitPoller: %+v", stI.Daemon)
	}
}
