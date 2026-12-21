package ingest

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ResolveGitHeadFast returns the current git HEAD commit SHA for repoDir.
// It resolves standard loose refs, detached HEADs, worktree gitdir pointers,
// and packed-refs directly via filesystem reads (avoiding a ~7ms git subprocess
// fork+exec per call), falling back to `git rev-parse --verify HEAD^{commit}`
// only for exotic layouts (reftable, chained symbolic refs, etc.).
//
// Returns ("", false) when repoDir is not inside a git repository.
func ResolveGitHeadFast(ctx context.Context, repoDir string) (string, bool) {
	dir := strings.TrimSpace(repoDir)
	if dir == "" {
		return "", false
	}
	// Ultra-fast 2-syscall path for standard repos whose root is repoDir:
	// directly read <repoDir>/.git/HEAD + loose ref without os.Getwd/os.Stat/commondir.
	if sha, ok := readGitHeadDirect(filepath.Join(dir, ".git")); ok {
		return sha, true
	}
	gitDir, isGitRepo := findGitDir(dir)
	if !isGitRepo {
		return "", false
	}
	if sha, ok := readGitHeadDirect(gitDir); ok {
		return sha, true
	}
	// Fallback to git subprocess for reftable, symbolic-ref chains, or unusual layouts.
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "-C", dir, "rev-parse", "--verify", "HEAD^{commit}")
	cmd.Env = scrubbedGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	sha := strings.TrimSpace(string(out))
	if !isHexCommitSHA(sha) {
		return "", false
	}
	return strings.ToLower(sha), true
}

func findGitDir(startDir string) (string, bool) {
	cur := filepath.Clean(startDir)
	if !filepath.IsAbs(cur) {
		if abs, err := filepath.Abs(cur); err == nil {
			cur = abs
		}
	}
	for {
		dotGit := filepath.Join(cur, ".git")
		fi, err := os.Stat(dotGit)
		if err == nil {
			if fi.IsDir() {
				return dotGit, true
			}
			// Worktree / submodule: .git is a file containing "gitdir: <path>".
			raw, rErr := os.ReadFile(dotGit)
			if rErr != nil {
				return "", true
			}
			line := strings.TrimSpace(string(raw))
			if strings.HasPrefix(line, "gitdir:") {
				target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
				if target != "" {
					if !filepath.IsAbs(target) {
						target = filepath.Join(cur, target)
					}
					return filepath.Clean(target), true
				}
			}
			return "", true
		}
		// Check bare repository layout (HEAD + objects + refs at root).
		if _, hErr := os.Stat(filepath.Join(cur, "HEAD")); hErr == nil {
			if fiObj, oErr := os.Stat(filepath.Join(cur, "objects")); oErr == nil && fiObj.IsDir() {
				return cur, true
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func readGitHeadDirect(gitDir string) (string, bool) {
	if gitDir == "" {
		return "", false
	}
	raw, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return "", false
	}
	head := strings.TrimSpace(string(raw))
	if isHexCommitSHA(head) {
		return strings.ToLower(head), true
	}
	if !strings.HasPrefix(head, "ref:") {
		return "", false
	}
	refName := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
	if refName == "" || strings.Contains(refName, "..") || filepath.IsAbs(refName) || strings.ContainsAny(refName, "\\\x00") {
		return "", false
	}

	// 1. Loose ref under gitDir (e.g. .git/refs/heads/main) — hits on 99%+ of repos.
	if sha, ok := readLooseRef(filepath.Join(gitDir, filepath.FromSlash(refName))); ok {
		return sha, true
	}

	// Only check commondir & packed-refs if loose ref wasn't found under gitDir.
	commonDir := gitDir
	if rawCommon, cErr := os.ReadFile(filepath.Join(gitDir, "commondir")); cErr == nil {
		cd := strings.TrimSpace(string(rawCommon))
		if cd != "" {
			if !filepath.IsAbs(cd) {
				cd = filepath.Join(gitDir, cd)
			}
			commonDir = filepath.Clean(cd)
		}
	}

	// 2. Loose ref under commonDir (worktree pointing to shared refs).
	if commonDir != gitDir {
		if sha, ok := readLooseRef(filepath.Join(commonDir, filepath.FromSlash(refName))); ok {
			return sha, true
		}
	}
	// 3. Packed refs (<commonDir>/packed-refs).
	if sha, ok := readPackedRef(filepath.Join(commonDir, "packed-refs"), refName); ok {
		return sha, true
	}
	return "", false
}

func readLooseRef(refPath string) (string, bool) {
	raw, err := os.ReadFile(refPath)
	if err != nil {
		return "", false
	}
	val := strings.TrimSpace(string(raw))
	if isHexCommitSHA(val) {
		return strings.ToLower(val), true
	}
	return "", false
}

func readPackedRef(packedPath, refName string) (string, bool) {
	f, err := os.Open(packedPath)
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		sp := strings.IndexByte(line, ' ')
		if sp <= 0 || sp+1 >= len(line) {
			continue
		}
		sha := line[:sp]
		name := strings.TrimSpace(line[sp+1:])
		if name == refName && isHexCommitSHA(sha) {
			return strings.ToLower(sha), true
		}
	}
	return "", false
}

func isHexCommitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
