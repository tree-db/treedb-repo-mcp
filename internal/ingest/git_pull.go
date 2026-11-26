package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const (
	defaultGitLocalTimeout = 30 * time.Second
	defaultGitFetchTimeout = 60 * time.Second
)

// GitPullResult reports the outcome of a safe fast-forward poll against a git remote.
type GitPullResult struct {
	Remote       string `json:"remote,omitempty"`
	Branch       string `json:"branch,omitempty"`
	RemoteBranch string `json:"remote_branch,omitempty"`
	OldHeadSHA   string `json:"old_head_sha,omitempty"`
	NewHeadSHA   string `json:"new_head_sha,omitempty"`
	Updated      bool   `json:"updated"`
	Skipped      string `json:"skipped,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// GitFetchPlan holds the lock-free precheck and fetch result before applying a
// local fast-forward merge under the daemon's sync lock.
type GitFetchPlan struct {
	ConfigRemote string
	ConfigBranch string
	Remote       string
	Branch       string
	RemoteBranch string
	OldHeadSHA   string
	TargetSHA    string
	NeedsMerge   bool
	Skipped      string
	Reason       string
}

// FetchRepoForFastForward validates that repoDir is a clean checkout on the
// expected branch with a valid remote target and fetches remote updates without
// mutating the working tree. Safe to call without holding the daemon's sync lock.
func FetchRepoForFastForward(ctx context.Context, repoDir, remote, branch string) (GitFetchPlan, error) {
	remote = strings.TrimSpace(remote)
	branch = strings.TrimSpace(branch)
	if err := validateGitArg("remote", remote); err != nil {
		return GitFetchPlan{}, err
	}
	if err := validateGitArg("branch", branch); err != nil {
		return GitFetchPlan{}, err
	}

	state, err := inspectCleanMirrorState(ctx, repoDir, remote, branch)
	if err != nil {
		return GitFetchPlan{}, err
	}
	plan := GitFetchPlan{
		ConfigRemote: remote,
		ConfigBranch: branch,
		Remote:       state.remote,
		Branch:       state.branch,
		RemoteBranch: state.remoteBranch,
		OldHeadSHA:   state.headSHA,
		Skipped:      state.skipped,
		Reason:       state.reason,
	}
	if plan.Skipped != "" {
		return plan, nil
	}

	refspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", state.remoteBranch, state.remote, state.remoteBranch)
	if _, err := runGit(ctx, defaultGitFetchTimeout, repoDir, "fetch", "--no-tags", "--quiet", state.remote, refspec); err != nil {
		return plan, fmt.Errorf("git fetch %s %s: %w", state.remote, state.remoteBranch, err)
	}

	targetRef := fmt.Sprintf("refs/remotes/%s/%s", state.remote, state.remoteBranch)
	targetSHA, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "rev-parse", "--verify", targetRef+"^{commit}")
	if err != nil {
		return plan, fmt.Errorf("resolve fetched ref %s: %w", targetRef, err)
	}
	plan.TargetSHA = strings.TrimSpace(targetSHA)
	rel, err := classifyCommitRelation(ctx, repoDir, state.headSHA, plan.TargetSHA)
	if err != nil {
		return plan, fmt.Errorf("compare HEAD with %s/%s: %w", state.remote, state.remoteBranch, err)
	}
	switch rel {
	case "behind":
		plan.NeedsMerge = true
	case "ahead":
		plan.Skipped = "local_ahead"
		plan.Reason = fmt.Sprintf("local branch %q has unpushed commits ahead of %s/%s (%s)", state.branch, state.remote, state.remoteBranch, shortSHA(plan.TargetSHA))
	case "diverged":
		plan.Skipped = "diverged"
		plan.Reason = fmt.Sprintf("local branch %q has diverged from %s/%s (%s)", state.branch, state.remote, state.remoteBranch, shortSHA(plan.TargetSHA))
	}
	return plan, nil
}

// ApplyRepoFastForward re-verifies mirror cleanliness and applies a fast-forward
// merge to plan.TargetSHA. Callers should hold the repo sync mutex so SyncRepo
// cannot observe a half-checked-out working tree.
func ApplyRepoFastForward(ctx context.Context, repoDir string, plan GitFetchPlan) (GitPullResult, error) {
	res := GitPullResult{
		Remote:       plan.Remote,
		Branch:       plan.Branch,
		RemoteBranch: plan.RemoteBranch,
		OldHeadSHA:   plan.OldHeadSHA,
		NewHeadSHA:   plan.OldHeadSHA,
		Skipped:      plan.Skipped,
		Reason:       plan.Reason,
	}
	if plan.Skipped != "" || !plan.NeedsMerge {
		return res, nil
	}

	state, err := inspectCleanMirrorState(ctx, repoDir, plan.ConfigRemote, plan.ConfigBranch)
	if err != nil {
		return res, err
	}
	res.OldHeadSHA = state.headSHA
	res.NewHeadSHA = state.headSHA
	if state.skipped != "" {
		res.Skipped = state.skipped
		res.Reason = state.reason
		return res, nil
	}
	if state.branch != plan.Branch || state.remote != plan.Remote || state.remoteBranch != plan.RemoteBranch {
		res.Skipped = "checkout_changed"
		res.Reason = fmt.Sprintf("checkout target changed during fetch (%s -> %s/%s on %s)", plan.Branch, state.remote, state.remoteBranch, state.branch)
		return res, nil
	}

	rel, err := classifyCommitRelation(ctx, repoDir, state.headSHA, plan.TargetSHA)
	if err != nil {
		return res, fmt.Errorf("compare HEAD with %s/%s: %w", plan.Remote, plan.RemoteBranch, err)
	}
	switch rel {
	case "same":
		return res, nil
	case "ahead":
		res.Skipped = "local_ahead"
		res.Reason = fmt.Sprintf("local branch %q has unpushed commits ahead of %s/%s (%s)", state.branch, plan.Remote, plan.RemoteBranch, shortSHA(plan.TargetSHA))
		return res, nil
	case "diverged":
		res.Skipped = "diverged"
		res.Reason = fmt.Sprintf("local branch %q has diverged from %s/%s (%s)", state.branch, plan.Remote, plan.RemoteBranch, shortSHA(plan.TargetSHA))
		return res, nil
	}

	if _, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "merge", "--ff-only", "--no-overwrite-ignore", "--quiet", plan.TargetSHA); err != nil {
		return res, fmt.Errorf("git merge --ff-only %s/%s (%s): %w", plan.Remote, plan.RemoteBranch, shortSHA(plan.TargetSHA), err)
	}

	newHead, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "rev-parse", "HEAD")
	if err != nil {
		return res, fmt.Errorf("resolve HEAD after fast-forward: %w", err)
	}
	res.NewHeadSHA = strings.TrimSpace(newHead)
	res.Updated = res.NewHeadSHA != "" && res.NewHeadSHA != state.headSHA
	return res, nil
}

// PullRepoFastForward performs FetchRepoForFastForward followed by ApplyRepoFastForward.
func PullRepoFastForward(ctx context.Context, repoDir, remote, branch string) (GitPullResult, error) {
	plan, err := FetchRepoForFastForward(ctx, repoDir, remote, branch)
	if err != nil {
		return GitPullResult{
			Remote:       plan.Remote,
			Branch:       plan.Branch,
			RemoteBranch: plan.RemoteBranch,
			OldHeadSHA:   plan.OldHeadSHA,
			NewHeadSHA:   plan.OldHeadSHA,
		}, err
	}
	return ApplyRepoFastForward(ctx, repoDir, plan)
}

type mirrorState struct {
	remote       string
	branch       string
	remoteBranch string
	headSHA      string
	skipped      string
	reason       string
}

func inspectCleanMirrorState(ctx context.Context, repoDir, wantRemote, wantBranch string) (mirrorState, error) {
	inWorkTreeRaw, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		if !isGitExitError(err) {
			return mirrorState{}, err
		}
		return mirrorState{
			skipped: "not_a_git_repo",
			reason:  "repository directory is not a git checkout",
		}, nil
	}
	if strings.TrimSpace(inWorkTreeRaw) != "true" {
		return mirrorState{
			skipped: "not_a_git_worktree",
			reason:  "repository directory is not a git working tree (e.g. bare repository)",
		}, nil
	}

	topLevelRaw, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "rev-parse", "--show-toplevel")
	if err != nil {
		if !isGitExitError(err) {
			return mirrorState{}, err
		}
		return mirrorState{
			skipped: "not_a_git_worktree",
			reason:  "could not determine git working tree root",
		}, nil
	}
	if canonicalPath(strings.TrimSpace(topLevelRaw)) != canonicalPath(repoDir) {
		return mirrorState{
			skipped: "not_repo_root",
			reason:  "repository directory is a subdirectory of an enclosing git repository",
		}, nil
	}

	gitDirRaw, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "rev-parse", "--git-dir")
	if err != nil {
		if !isGitExitError(err) {
			return mirrorState{}, err
		}
		return mirrorState{
			skipped: "not_a_git_repo",
			reason:  "repository directory is not a git checkout",
		}, nil
	}
	gitDir := strings.TrimSpace(gitDirRaw)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoDir, gitDir)
	}
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "rebase-merge", "rebase-apply", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer", "BISECT_LOG"} {
		if _, statErr := os.Stat(filepath.Join(gitDir, marker)); statErr == nil {
			return mirrorState{
				skipped: "git_operation_in_progress",
				reason:  fmt.Sprintf("git state marker %s is present", marker),
			}, nil
		}
	}

	branchRaw, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		if !isGitExitError(err) {
			return mirrorState{}, err
		}
		return mirrorState{
			skipped: "detached_head",
			reason:  "checkout is on a detached HEAD",
		}, nil
	}
	curBranch := strings.TrimSpace(branchRaw)
	headRaw, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		if !isGitExitError(err) {
			return mirrorState{}, err
		}
		return mirrorState{
			branch:  curBranch,
			skipped: "unborn_head",
			reason:  "repository has no commits yet",
		}, nil
	}
	headSHA := strings.TrimSpace(headRaw)

	if wantBranch != "" && curBranch != wantBranch {
		return mirrorState{
			branch:  curBranch,
			headSHA: headSHA,
			skipped: "branch_mismatch",
			reason:  fmt.Sprintf("checked out branch %q does not match configured --git-branch %q", curBranch, wantBranch),
		}, nil
	}

	// Resolve target remote & remote branch. When neither --git-remote nor
	// --git-branch was explicitly specified, require a configured upstream
	// tracking branch so unpushed local feature branches are safely skipped.
	upstreamRemote, upstreamBranch, err := detectBranchUpstream(ctx, repoDir, curBranch)
	if err != nil {
		return mirrorState{}, err
	}
	resolvedRemote := wantRemote
	if resolvedRemote == "" {
		resolvedRemote = upstreamRemote
	}
	resolvedRemoteBranch := upstreamBranch
	if wantBranch != "" && resolvedRemoteBranch == "" {
		resolvedRemoteBranch = wantBranch
	}
	if wantBranch != "" && resolvedRemote == "" {
		resolvedRemote = "origin"
	}
	if wantRemote != "" && resolvedRemoteBranch == "" {
		resolvedRemoteBranch = curBranch
	}
	if resolvedRemote == "" || resolvedRemoteBranch == "" {
		return mirrorState{
			branch:  curBranch,
			headSHA: headSHA,
			skipped: "no_upstream",
			reason:  fmt.Sprintf("branch %q has no upstream tracking ref (set upstream or pass --git-branch)", curBranch),
		}, nil
	}
	if err := validateGitArg("remote", resolvedRemote); err != nil {
		return mirrorState{}, err
	}
	if err := validateGitArg("branch", resolvedRemoteBranch); err != nil {
		return mirrorState{}, err
	}

	if _, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "remote", "get-url", resolvedRemote); err != nil {
		if !isGitExitError(err) {
			return mirrorState{}, err
		}
		return mirrorState{
			remote:       resolvedRemote,
			branch:       curBranch,
			remoteBranch: resolvedRemoteBranch,
			headSHA:      headSHA,
			skipped:      "no_remote",
			reason:       fmt.Sprintf("git remote %q is not configured", resolvedRemote),
		}, nil
	}

	statusOut, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return mirrorState{}, fmt.Errorf("git status --porcelain: %w", err)
	}
	if strings.TrimSpace(statusOut) != "" {
		return mirrorState{
			remote:       resolvedRemote,
			branch:       curBranch,
			remoteBranch: resolvedRemoteBranch,
			headSHA:      headSHA,
			skipped:      "dirty_worktree",
			reason:       "working tree has uncommitted or untracked changes",
		}, nil
	}

	return mirrorState{
		remote:       resolvedRemote,
		branch:       curBranch,
		remoteBranch: resolvedRemoteBranch,
		headSHA:      headSHA,
	}, nil
}

func detectBranchUpstream(ctx context.Context, repoDir, branch string) (remote, remoteBranch string, err error) {
	remOut, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "config", "--get", "branch."+branch+".remote")
	if err != nil {
		if !isGitExitError(err) {
			return "", "", err
		}
		return "", "", nil
	}
	mergeOut, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "config", "--get", "branch."+branch+".merge")
	if err != nil {
		if !isGitExitError(err) {
			return "", "", err
		}
		return "", "", nil
	}
	remote = strings.TrimSpace(remOut)
	mergeRef := strings.TrimSpace(mergeOut)
	if !strings.HasPrefix(mergeRef, "refs/heads/") {
		return "", "", nil
	}
	remoteBranch = strings.TrimPrefix(mergeRef, "refs/heads/")
	if remote == "" || remote == "." || remoteBranch == "" {
		return "", "", nil
	}
	return remote, remoteBranch, nil
}

func classifyCommitRelation(ctx context.Context, repoDir, headSHA, targetSHA string) (string, error) {
	if headSHA == "" || targetSHA == "" || headSHA == targetSHA {
		return "same", nil
	}
	behind, err := isAncestor(ctx, repoDir, headSHA, targetSHA)
	if err != nil {
		return "", err
	}
	if behind {
		return "behind", nil
	}
	ahead, err := isAncestor(ctx, repoDir, targetSHA, headSHA)
	if err != nil {
		return "", err
	}
	if ahead {
		return "ahead", nil
	}
	return "diverged", nil
}

func isAncestor(ctx context.Context, repoDir, ancestor, descendant string) (bool, error) {
	_, err := runGit(ctx, defaultGitLocalTimeout, repoDir, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func isGitExitError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}

func validateGitArg(name, value string) error {
	if value == "" {
		return nil
	}
	if strings.HasPrefix(value, "-") {
		return fmt.Errorf("invalid git %s %q: must not start with '-'", name, value)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("invalid git %s %q: must not contain whitespace or control characters", name, value)
		}
		if r == ':' {
			return fmt.Errorf("invalid git %s %q: must not contain ':'", name, value)
		}
	}
	return nil
}

func runGit(ctx context.Context, timeout time.Duration, repoDir string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx := ctx
	var cancel context.CancelFunc
	appliedTimeout := false
	if timeout > 0 {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > timeout {
			runCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
			appliedTimeout = true
		}
	}
	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-C", repoDir)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(runCtx, "git", fullArgs...)
	configureGitCommand(cmd)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if appliedTimeout && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			sub := "command"
			if len(args) > 0 {
				sub = args[0]
			}
			return "", fmt.Errorf("git %s timed out after %s: %w", sub, timeout, context.DeadlineExceeded)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}
