package ingest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func runTestGit(t *testing.T, dir string, args ...string) string {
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
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

// setupMirrorFixture creates a bare origin repo, an author clone to push commits,
// and a clean mirror clone tracking origin/main.
func setupMirrorFixture(t *testing.T) (bareDir, authorDir, mirrorDir string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "origin.git")
	authorDir = filepath.Join(root, "author")
	mirrorDir = filepath.Join(root, "mirror")

	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bareDir, "init", "--bare", "-b", "main")

	if out, err := exec.Command("git", "clone", "-q", bareDir, authorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone author: %v\n%s", err, string(out))
	}
	runTestGit(t, authorDir, "checkout", "-B", "main")
	if err := os.WriteFile(filepath.Join(authorDir, "README.md"), []byte("# Initial\n\nBaseline note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, authorDir, "add", "README.md")
	runTestGit(t, authorDir, "commit", "-q", "-m", "initial commit")
	runTestGit(t, authorDir, "push", "-q", "-u", "origin", "main")

	if out, err := exec.Command("git", "clone", "-q", "-b", "main", bareDir, mirrorDir).CombinedOutput(); err != nil {
		t.Fatalf("clone mirror: %v\n%s", err, string(out))
	}
	return bareDir, authorDir, mirrorDir
}

func pushCommit(t *testing.T, authorDir, relPath, content, msg string) string {
	t.Helper()
	abs := filepath.Join(authorDir, relPath)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, authorDir, "add", relPath)
	runTestGit(t, authorDir, "commit", "-q", "-m", msg)
	runTestGit(t, authorDir, "push", "-q", "origin", "main")
	return runTestGit(t, authorDir, "rev-parse", "HEAD")
}

func TestPullRepoFastForward_AdvancesCleanMirror(t *testing.T) {
	_, authorDir, mirrorDir := setupMirrorFixture(t)
	ctx := context.Background()

	oldHead := GitHeadSHA(mirrorDir)
	newHead := pushCommit(t, authorDir, "docs/update.md", "# Update\n\nFresh commit landed.\n", "add update")

	res, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil {
		t.Fatalf("PullRepoFastForward: %v", err)
	}
	if !res.Updated || res.OldHeadSHA != oldHead || res.NewHeadSHA != newHead || res.Remote != "origin" || res.Branch != "main" {
		t.Fatalf("unexpected pull result: %+v (want %s -> %s)", res, oldHead, newHead)
	}
	if got := GitHeadSHA(mirrorDir); got != newHead {
		t.Fatalf("mirror HEAD = %s, want %s", got, newHead)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "docs/update.md")); err != nil {
		t.Fatalf("expected docs/update.md after fast-forward: %v", err)
	}

	// Second call with no new commits must be a clean no-op.
	res2, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil {
		t.Fatalf("second PullRepoFastForward: %v", err)
	}
	if res2.Updated || res2.Skipped != "" || res2.NewHeadSHA != newHead {
		t.Fatalf("expected no-op second pull, got %+v", res2)
	}
}

func TestPullRepoFastForward_CustomUpstreamBranchTracking(t *testing.T) {
	_, authorDir, mirrorDir := setupMirrorFixture(t)
	ctx := context.Background()

	// Local branch "local-main" tracking remote "origin/main".
	runTestGit(t, mirrorDir, "checkout", "-q", "-b", "local-main", "--track", "origin/main")
	newHead := pushCommit(t, authorDir, "docs/custom_track.md", "# Custom Track\n", "upstream commit")

	// Works both with auto-detected upstream and with explicit --git-branch local-main.
	res, err := PullRepoFastForward(ctx, mirrorDir, "", "local-main")
	if err != nil {
		t.Fatalf("PullRepoFastForward custom upstream: %v", err)
	}
	if !res.Updated || res.Branch != "local-main" || res.RemoteBranch != "main" || res.NewHeadSHA != newHead {
		t.Fatalf("unexpected custom-track pull result: %+v", res)
	}
}

func TestPullRepoFastForward_SkipsDirtyWorktree(t *testing.T) {
	_, authorDir, mirrorDir := setupMirrorFixture(t)
	ctx := context.Background()
	oldHead := GitHeadSHA(mirrorDir)
	_ = pushCommit(t, authorDir, "new.md", "# New\n", "upstream commit")

	// 1. Tracked modification.
	readme := filepath.Join(mirrorDir, "README.md")
	dirtyContent := "# Local uncommitted edit\n"
	if err := os.WriteFile(readme, []byte(dirtyContent), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil {
		t.Fatalf("dirty pull returned error: %v", err)
	}
	if res.Updated || res.Skipped != "dirty_worktree" {
		t.Fatalf("expected skipped=dirty_worktree, got %+v", res)
	}
	if got := GitHeadSHA(mirrorDir); got != oldHead {
		t.Fatalf("dirty checkout HEAD mutated: got %s want %s", got, oldHead)
	}
	raw, _ := os.ReadFile(readme)
	if string(raw) != dirtyContent {
		t.Fatalf("dirty file content was altered: %q", string(raw))
	}

	// 2. Staged-only change (index differs from HEAD, worktree matches index).
	runTestGit(t, mirrorDir, "add", "README.md")
	resStaged, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil {
		t.Fatalf("staged pull returned error: %v", err)
	}
	if resStaged.Updated || resStaged.Skipped != "dirty_worktree" {
		t.Fatalf("expected skipped=dirty_worktree for staged edit, got %+v", resStaged)
	}

	// 3. Untracked non-ignored file.
	runTestGit(t, mirrorDir, "reset", "-q", "--hard", "HEAD")
	untracked := filepath.Join(mirrorDir, "scratch.md")
	if err := os.WriteFile(untracked, []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil {
		t.Fatalf("untracked pull returned error: %v", err)
	}
	if res2.Updated || res2.Skipped != "dirty_worktree" {
		t.Fatalf("expected skipped=dirty_worktree for untracked file, got %+v", res2)
	}
}

func TestPullRepoFastForward_ProtectsIgnoredLocalFiles(t *testing.T) {
	_, authorDir, mirrorDir := setupMirrorFixture(t)
	ctx := context.Background()

	// Add .gitignore ignoring *.local on origin and fast-forward mirror so it ignores secret.local.
	_ = pushCommit(t, authorDir, ".gitignore", "*.local\n", "add gitignore")
	if res, err := PullRepoFastForward(ctx, mirrorDir, "", ""); err != nil || !res.Updated {
		t.Fatalf("pull .gitignore: res=%+v err=%v", res, err)
	}
	oldHead := GitHeadSHA(mirrorDir)

	// Create an ignored local file in mirror.
	localPath := filepath.Join(mirrorDir, "secret.local")
	localBody := "precious-local-data\n"
	if err := os.WriteFile(localPath, []byte(localBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// Upstream force-adds secret.local so it becomes tracked.
	authorSecret := filepath.Join(authorDir, "secret.local")
	if err := os.WriteFile(authorSecret, []byte("upstream-overwrite\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, authorDir, "add", "-f", "secret.local")
	runTestGit(t, authorDir, "commit", "-q", "-m", "track secret.local")
	runTestGit(t, authorDir, "push", "-q", "origin", "main")

	res, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err == nil {
		t.Fatalf("expected --no-overwrite-ignore abort error, got res=%+v", res)
	}
	if res.Updated || GitHeadSHA(mirrorDir) != oldHead {
		t.Fatalf("expected HEAD unchanged at %s, got %s (res=%+v)", oldHead, GitHeadSHA(mirrorDir), res)
	}
	raw, readErr := os.ReadFile(localPath)
	if readErr != nil || string(raw) != localBody {
		t.Fatalf("ignored local file was overwritten or lost: body=%q err=%v", string(raw), readErr)
	}
}

func TestPullRepoFastForward_SkipsDetachedUnpushedAndMismatch(t *testing.T) {
	_, authorDir, mirrorDir := setupMirrorFixture(t)
	ctx := context.Background()
	oldHead := GitHeadSHA(mirrorDir)
	_ = pushCommit(t, authorDir, "next.md", "# Next\n", "upstream")

	// Branch mismatch when --git-branch explicitly pins another branch.
	runTestGit(t, mirrorDir, "checkout", "-q", "-b", "local-feature")
	resMismatch, err := PullRepoFastForward(ctx, mirrorDir, "", "main")
	if err != nil || resMismatch.Updated || resMismatch.Skipped != "branch_mismatch" {
		t.Fatalf("expected branch_mismatch skip, got %+v, err=%v", resMismatch, err)
	}

	// Unpushed local branch with no upstream and no --git-branch override.
	resNoUp, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil || resNoUp.Updated || resNoUp.Skipped != "no_upstream" {
		t.Fatalf("expected no_upstream skip, got %+v, err=%v", resNoUp, err)
	}

	// Detached HEAD.
	runTestGit(t, mirrorDir, "checkout", "-q", "--detach", oldHead)
	resDetached, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil || resDetached.Updated || resDetached.Skipped != "detached_head" {
		t.Fatalf("expected detached_head skip, got %+v, err=%v", resDetached, err)
	}
}

func TestPullRepoFastForward_SkipsNonGitSubdirBareUnbornNoRemoteAndInProgress(t *testing.T) {
	ctx := context.Background()

	// Non-git directory.
	resNonGit, err := PullRepoFastForward(ctx, t.TempDir(), "", "")
	if err != nil || resNonGit.Skipped != "not_a_git_repo" {
		t.Fatalf("expected not_a_git_repo skip, got %+v, err=%v", resNonGit, err)
	}

	// Bare repository must skip cleanly instead of failing git status.
	bareDir, authorDir, mirrorDir := setupMirrorFixture(t)
	_ = pushCommit(t, authorDir, "sub/file.md", "# Sub\n", "add sub")
	resBare, err := PullRepoFastForward(ctx, bareDir, "", "")
	if err != nil || resBare.Skipped != "not_a_git_worktree" {
		t.Fatalf("expected not_a_git_worktree skip for bare repo, got %+v, err=%v", resBare, err)
	}

	// Subdirectory of an enclosing git repo must skip cleanly without mutating parent.
	subDir := filepath.Join(mirrorDir, "nested")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentHeadBefore := GitHeadSHA(mirrorDir)
	resSub, err := PullRepoFastForward(ctx, subDir, "", "")
	if err != nil || resSub.Updated || resSub.Skipped != "not_repo_root" {
		t.Fatalf("expected not_repo_root skip for subdirectory, got %+v, err=%v", resSub, err)
	}
	if got := GitHeadSHA(mirrorDir); got != parentHeadBefore {
		t.Fatalf("parent repo mutated by subdirectory poll: %s != %s", got, parentHeadBefore)
	}

	// Unborn HEAD (git init without commits).
	unbornDir := t.TempDir()
	runTestGit(t, unbornDir, "init", "-q", "-b", "main")
	resUnborn, err := PullRepoFastForward(ctx, unbornDir, "", "")
	if err != nil || resUnborn.Skipped != "unborn_head" {
		t.Fatalf("expected unborn_head skip, got %+v, err=%v", resUnborn, err)
	}

	// Repo with commit and explicit branch, but missing remote.
	if err := os.WriteFile(filepath.Join(unbornDir, "a.md"), []byte("# A\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, unbornDir, "add", "a.md")
	runTestGit(t, unbornDir, "commit", "-q", "-m", "first")
	resNoRemote, err := PullRepoFastForward(ctx, unbornDir, "origin", "main")
	if err != nil || resNoRemote.Skipped != "no_remote" {
		t.Fatalf("expected no_remote skip, got %+v, err=%v", resNoRemote, err)
	}

	// Merge in progress marker.
	if err := os.WriteFile(filepath.Join(mirrorDir, ".git", "MERGE_HEAD"), []byte(GitHeadSHA(mirrorDir)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resMerge, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil || resMerge.Skipped != "git_operation_in_progress" {
		t.Fatalf("expected git_operation_in_progress skip, got %+v, err=%v", resMerge, err)
	}
}

func TestPullRepoFastForward_LocalAheadDivergedAndArgValidation(t *testing.T) {
	_, authorDir, mirrorDir := setupMirrorFixture(t)
	ctx := context.Background()

	// Reject flag-like and colon-containing remote/branch arguments immediately.
	for _, tc := range [][2]string{
		{"--upload-pack=evil", "main"},
		{"origin", "-main"},
		{"ext::sh", "main"},
		{"origin", "main:other"},
	} {
		if _, err := PullRepoFastForward(ctx, mirrorDir, tc[0], tc[1]); err == nil {
			t.Fatalf("expected error for remote=%q branch=%q", tc[0], tc[1])
		}
	}

	// 1. Local branch ahead of upstream: skip cleanly as local_ahead without NeedsMerge.
	if err := os.WriteFile(filepath.Join(mirrorDir, "local.md"), []byte("# Local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, mirrorDir, "add", "local.md")
	runTestGit(t, mirrorDir, "commit", "-q", "-m", "local unpushed commit")
	localHead := GitHeadSHA(mirrorDir)

	planAhead, err := FetchRepoForFastForward(ctx, mirrorDir, "", "")
	if err != nil {
		t.Fatalf("FetchRepoForFastForward local_ahead: %v", err)
	}
	if planAhead.NeedsMerge || planAhead.Skipped != "local_ahead" {
		t.Fatalf("expected NeedsMerge=false skipped=local_ahead, got %+v", planAhead)
	}

	// 2. Diverged history: skip cleanly as diverged without mutating checkout or returning error.
	_ = pushCommit(t, authorDir, "upstream.md", "# Upstream\n", "upstream commit")
	resDiv, err := PullRepoFastForward(ctx, mirrorDir, "", "")
	if err != nil {
		t.Fatalf("expected diverged history to skip without error, got err=%v res=%+v", err, resDiv)
	}
	if resDiv.Updated || resDiv.Skipped != "diverged" || GitHeadSHA(mirrorDir) != localHead {
		t.Fatalf("diverged checkout must skip cleanly and remain untouched: head=%s want=%s res=%+v", GitHeadSHA(mirrorDir), localHead, resDiv)
	}
}

func TestApplyRepoFastForward_DetectsTOCTOUChanges(t *testing.T) {
	_, authorDir, mirrorDir := setupMirrorFixture(t)
	ctx := context.Background()

	_ = pushCommit(t, authorDir, "next.md", "# Next\n", "upstream commit")
	plan, err := FetchRepoForFastForward(ctx, mirrorDir, "", "")
	if err != nil || !plan.NeedsMerge {
		t.Fatalf("expected fetch plan with NeedsMerge=true, got %+v err=%v", plan, err)
	}

	// Dirty worktree AFTER fetch, BEFORE apply.
	readme := filepath.Join(mirrorDir, "README.md")
	if err := os.WriteFile(readme, []byte("# Dirty TOCTOU\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resDirty, err := ApplyRepoFastForward(ctx, mirrorDir, plan)
	if err != nil || resDirty.Updated || resDirty.Skipped != "dirty_worktree" {
		t.Fatalf("expected TOCTOU dirty_worktree skip, got %+v err=%v", resDirty, err)
	}

	// Clean worktree, then switch to an unpushed branch AFTER fetch, BEFORE apply.
	runTestGit(t, mirrorDir, "checkout", "--", "README.md")
	runTestGit(t, mirrorDir, "checkout", "-q", "-b", "side-branch")
	resSwitched, err := ApplyRepoFastForward(ctx, mirrorDir, plan)
	if err != nil || resSwitched.Updated || resSwitched.Skipped != "no_upstream" {
		t.Fatalf("expected TOCTOU no_upstream skip after switching to unpushed branch, got %+v err=%v", resSwitched, err)
	}

	// Switch to a branch tracking origin/main under a different local name -> checkout_changed.
	runTestGit(t, mirrorDir, "checkout", "-q", "-b", "other-main", "--track", "origin/main")
	resChanged, err := ApplyRepoFastForward(ctx, mirrorDir, plan)
	if err != nil || resChanged.Updated || resChanged.Skipped != "checkout_changed" {
		t.Fatalf("expected TOCTOU checkout_changed skip, got %+v err=%v", resChanged, err)
	}
}

func TestRunGit_KillsChildProcessGroupOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}
	dir := t.TempDir()
	runTestGit(t, dir, "init", "-q", "-b", "main")

	// Simulate a git command (like git fetch -> ssh) that spawns a child holding stdout/stderr open.
	start := time.Now()
	_, err := runGit(context.Background(), 200*time.Millisecond, dir, "-c", "alias.hang=!sh -c 'sleep 30'", "hang")
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected wrapped context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("runGit hung waiting for child process pipe EOF: took %s", elapsed)
	}
}
