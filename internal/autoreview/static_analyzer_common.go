package autoreview

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

const (
	defaultWave4MaxFiles    = 128
	defaultWave4MaxOutBytes = 4 * 1024 * 1024
)

type wave4RunFunc func(
	ctx context.Context,
	binPath string,
	worktreeDir string,
	relFiles []string,
	allowedFiles map[string]struct{},
) ([]StaticDiagnostic, error)

type wave4AnalyzerSpec struct {
	Name           string
	DefaultLang    string
	DefaultBin     string
	BinOverride    string
	Timeout        time.Duration
	Extensions     []string
	MaxFiles       int
	AllowedEnvKeys []string
	BaseEnv        []string
	// ExtraWorktreeGuard optionally rejects untrusted worktree contents before
	// invoking the CLI (e.g., MSBuild props/targets or PHP bootstrap files).
	ExtraWorktreeGuard func(worktreeDir string) error
	// BuildRunner prepares any trusted temporary config/state outside the
	// worktree and returns the per-invocation runner plus cleanup callback.
	BuildRunner func(env []string) (wave4RunFunc, func(), error)
}

func skippedStaticResult(name, lang string, start time.Time, reason string) StaticAnalyzeResult {
	return StaticAnalyzeResult{
		Analyzer:   name,
		Language:   lang,
		Skipped:    true,
		SkipReason: strings.TrimSpace(reason),
		DurationMs: time.Since(start).Milliseconds(),
	}
}

func runWave4StaticAnalyzer(ctx context.Context, req StaticAnalyzeRequest, spec wave4AnalyzerSpec) (StaticAnalyzeResult, error) {
	start := time.Now()
	effLang := normalizeLanguage(req.Language)
	if effLang == "" {
		effLang = spec.DefaultLang
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("canceled before start: %v", err)), nil
	}

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = config.DefaultAutoReviewStaticAnalysisTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	binName := strings.TrimSpace(spec.DefaultBin)
	if strings.TrimSpace(spec.BinOverride) != "" {
		binName = strings.TrimSpace(spec.BinOverride)
	}
	binPath, err := exec.LookPath(binName)
	if err != nil {
		return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("%s not found in PATH (%s)", spec.DefaultBin, binName)), nil
	}

	repoDir := strings.TrimSpace(req.RepoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return skippedStaticResult(spec.Name, effLang, start, "invalid repo_dir"), nil
	}
	headNorm, err := normalizeCommitSHA("head_sha", req.HeadSHA)
	if err != nil {
		return skippedStaticResult(spec.Name, effLang, start, err.Error()), nil
	}
	var baseNorm string
	if strings.TrimSpace(req.BaseSHA) != "" {
		bn, bErr := normalizeCommitSHA("base_sha", req.BaseSHA)
		if bErr != nil {
			return skippedStaticResult(spec.Name, effLang, start, bErr.Error()), nil
		}
		if bn != headNorm {
			baseNorm = bn
		}
	}

	changedFiles := collectChangedFilesByExt(req.ChangedFiles, req.DiffHunks, spec.Extensions)
	if len(changedFiles) == 0 {
		return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("no changed %s files", effLang)), nil
	}

	headDir, headCleanup, err := createTempWorktree(runCtx, repoDir, headNorm, "treedb-"+spec.Name+"-head-*")
	if err != nil {
		return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("prepare head worktree failed: %v", err)), nil
	}
	defer headCleanup()

	if spec.ExtraWorktreeGuard != nil {
		if guardErr := spec.ExtraWorktreeGuard(headDir); guardErr != nil {
			return skippedStaticResult(spec.Name, effLang, start, guardErr.Error()), nil
		}
	}
	// Filter existing head files BEFORE applying the file cap so deletions do not
	// consume the analysis budget.
	headFiles := filterExistingWorktreeFiles(headDir, changedFiles)
	if len(headFiles) == 0 {
		return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("no changed %s files exist at head_sha", effLang)), nil
	}
	maxFiles := spec.MaxFiles
	if maxFiles <= 0 {
		maxFiles = defaultWave4MaxFiles
	}
	if len(headFiles) > maxFiles {
		headFiles = headFiles[:maxFiles]
	}
	headAllowed := makePathSet(headFiles)

	baseEnv := spec.BaseEnv
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	env := BuildSubprocessEnv("", baseEnv, spec.AllowedEnvKeys)
	runFn, cleanupRunner, err := spec.BuildRunner(env)
	if err != nil {
		return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("prepare analyzer runner failed: %v", err)), nil
	}
	if cleanupRunner != nil {
		defer cleanupRunner()
	}

	headDiags, headErr := runFn(runCtx, binPath, headDir, headFiles, headAllowed)
	if headErr != nil {
		return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("%s (head): %v", spec.DefaultBin, headErr)), nil
	}

	netNew := headDiags
	if len(headDiags) > 0 && baseNorm != "" {
		if runCtx.Err() != nil {
			return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("baseline comparison skipped: %v", runCtx.Err())), nil
		}
		baseDir, baseCleanup, bErr := createTempWorktree(runCtx, repoDir, baseNorm, "treedb-"+spec.Name+"-base-*")
		if bErr != nil {
			return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("prepare base worktree failed: %v", bErr)), nil
		}
		defer baseCleanup()

		// Resolve and filter baseline inputs BEFORE running the baseline worktree guard
		// so adding a repo's first project file (e.g. .csproj) does not discard valid
		// head diagnostics when there are zero base files to analyze.
		copyOldToNews, renameErr := collectGitRenameCopyMapStrict(runCtx, repoDir, baseNorm, headNorm)
		if renameErr != nil {
			return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("baseline rename lookup failed: %v", renameErr)), nil
		}
		baseCandidates := make([]string, 0, len(headFiles))
		baseSeen := make(map[string]struct{}, len(headFiles))
		addBase := func(p string) {
			if p == "" {
				return
			}
			if _, ok := baseSeen[p]; !ok {
				baseSeen[p] = struct{}{}
				baseCandidates = append(baseCandidates, p)
			}
		}
		for _, f := range headFiles {
			addBase(f)
		}
		for oldPath, newPaths := range copyOldToNews {
			if !matchesAnyExt(oldPath, spec.Extensions) {
				continue
			}
			for _, np := range newPaths {
				if _, ok := headAllowed[np]; ok {
					addBase(oldPath)
					break
				}
			}
		}
		sort.Strings(baseCandidates)

		baseFiles := filterExistingWorktreeFiles(baseDir, baseCandidates)
		if len(baseFiles) > 0 {
			if spec.ExtraWorktreeGuard != nil {
				if guardErr := spec.ExtraWorktreeGuard(baseDir); guardErr != nil {
					return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("base worktree blocked: %v", guardErr)), nil
				}
			}
			baseAllowed := makePathSet(baseFiles)
			baseDiags, rErr := runFn(runCtx, binPath, baseDir, baseFiles, baseAllowed)
			if rErr != nil {
				return skippedStaticResult(spec.Name, effLang, start, fmt.Sprintf("%s (base): %v", spec.DefaultBin, rErr)), nil
			}
			// Keep oldPath's own baseline entry when it still exists at head, and emit
			// mapped entries for every renamed/copied destination present in headAllowed.
			expandedBase := make([]StaticDiagnostic, 0, len(baseDiags))
			for _, bd := range baseDiags {
				if _, stillInHead := headAllowed[bd.Path]; stillInHead || len(copyOldToNews[bd.Path]) == 0 {
					expandedBase = append(expandedBase, bd)
				}
				for _, np := range copyOldToNews[bd.Path] {
					if _, ok := headAllowed[np]; ok {
						mapped := bd
						mapped.Path = np
						expandedBase = append(expandedBase, mapped)
					}
				}
			}
			if len(expandedBase) > 0 {
				netNew = filterNetNewDiagnostics(headDiags, expandedBase, req.DiffHunks)
			}
		}
	}

	combined := make([]StaticDiagnostic, 0, len(netNew))
	for _, d := range netNew {
		if req.DiffHunks != nil {
			d.InDiffHunk = IsLineInDiffHunk(req.DiffHunks, d.Path, d.Line)
		}
		combined = append(combined, d)
	}
	sortStaticDiagnostics(combined)

	return StaticAnalyzeResult{
		Analyzer:    spec.Name,
		Language:    effLang,
		Diagnostics: combined,
		DurationMs:  time.Since(start).Milliseconds(),
	}, nil
}

func collectGitRenameCopyMapStrict(ctx context.Context, repoDir, baseSHA, headSHA string) (map[string][]string, error) {
	out, err := runGitCommand(ctx, repoDir, "diff-tree", "-r", "--no-commit-id", "-M", "-C", "--find-copies-harder", "--name-status", "-z", baseSHA, headSHA)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	res := make(map[string][]string)
	tokens := strings.Split(string(out), "\x00")
	for i := 0; i < len(tokens); {
		status := tokens[i]
		if status == "" {
			i++
			continue
		}
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+2 >= len(tokens) {
				break
			}
			oldClean, okOld := validateCitedPath(tokens[i+1])
			newClean, okNew := validateCitedPath(tokens[i+2])
			if okOld && okNew && oldClean != newClean {
				res[oldClean] = append(res[oldClean], newClean)
			}
			i += 3
			continue
		}
		i += 2
	}
	return res, nil
}

func makePathSet(files []string) map[string]struct{} {
	s := make(map[string]struct{}, len(files))
	for _, f := range files {
		s[f] = struct{}{}
	}
	return s
}

func matchesAnyExt(path string, exts []string) bool {
	low := strings.ToLower(path)
	for _, ext := range exts {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	return false
}

func collectChangedFilesByExt(changedFiles []string, diffHunks map[string][]DiffHunk, exts []string) []string {
	seen := make(map[string]struct{})
	add := func(raw string) {
		clean, ok := validateCitedPath(raw)
		if !ok || !matchesAnyExt(clean, exts) {
			return
		}
		seen[clean] = struct{}{}
	}
	for _, f := range changedFiles {
		add(f)
	}
	for f := range diffHunks {
		add(f)
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func writeTempFileWithContent(pattern, content string) (string, func(), error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", nil, err
	}
	return path, func() { _ = os.Remove(path) }, nil
}

func writeTempFileList(pattern string, relFiles []string) (string, func(), error) {
	var b strings.Builder
	for _, f := range relFiles {
		b.WriteString(f)
		b.WriteByte('\n')
	}
	return writeTempFileWithContent(pattern, b.String())
}

func execReadOnlyToolWithSandbox(
	ctx context.Context,
	sandbox StaticSandboxConfig,
	binPath string,
	args []string,
	env []string,
	worktreeRoot string,
	roExtra []string,
	rwExtra []string,
	maxStdoutBytes int,
	maxStderrBytes int,
) (stdoutStr, stderrStr string, stdoutTrunc, stderrTrunc bool, runErr error) {
	if sandbox.enabled() {
		bBin, bArgs, err := buildBwrapCommand(sandbox, binPath, args, worktreeRoot, roExtra, rwExtra)
		if err != nil {
			return "", "", false, false, err
		}
		binPath = bBin
		args = bArgs
	}
	return execReadOnlyTool(ctx, binPath, args, env, worktreeRoot, maxStdoutBytes, maxStderrBytes)
}

func execReadOnlyTool(
	ctx context.Context,
	binPath string,
	args []string,
	env []string,
	worktreeRoot string,
	maxStdoutBytes int,
	maxStderrBytes int,
) (stdoutStr, stderrStr string, stdoutTrunc, stderrTrunc bool, runErr error) {
	if maxStdoutBytes <= 0 {
		maxStdoutBytes = defaultWave4MaxOutBytes
	}
	if maxStderrBytes <= 0 {
		maxStderrBytes = maxGoStaticStderrBytes
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = worktreeRoot
	cmd.Env = env
	configureProcessGroup(cmd)

	stdout := &limitedBuffer{limit: maxStdoutBytes}
	stderr := &limitedBuffer{limit: maxStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr = cmd.Run()
	return stdout.String(), stderr.String(), stdout.truncated, stderr.truncated, runErr
}

func validateNoDisallowedFlags(tool string, args []string, forbidden ...string) error {
	for _, arg := range args {
		trimmed := strings.TrimSpace(arg)
		low := strings.ToLower(trimmed)
		if low == "--" {
			break
		}
		for _, bad := range forbidden {
			if low == bad || strings.HasPrefix(low, bad+"=") {
				return fmt.Errorf("autoreview: disallowed %s flag %q (read-only analysis only)", tool, arg)
			}
			// Reject attached or bundled single-dash short flags (e.g. `-revil.rb`, `-nA`).
			if len(bad) == 2 && bad[0] == '-' && len(trimmed) > 2 && trimmed[0] == '-' && trimmed[1] != '-' {
				if strings.HasPrefix(trimmed, bad) || strings.ContainsRune(trimmed[1:], rune(bad[1])) {
					return fmt.Errorf("autoreview: disallowed %s short flag in %q (read-only analysis only)", tool, arg)
				}
			}
		}
	}
	return nil
}
