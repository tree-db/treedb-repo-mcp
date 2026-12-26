package autoreview

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	pythonStaticAnalyzerName = "python-static"
	maxPythonStaticFiles     = 128
	maxPythonStaticOutBytes  = 4 * 1024 * 1024
)

// pythonToolAllowedEnvKeys are non-credential environment variables preserved
// for read-only ruff execution. All credentials remain blocked by
// BuildSubprocessEnv's neverForwardEnvKeys.
var pythonToolAllowedEnvKeys = []string{
	"RUFF_CACHE_DIR",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// PythonStaticAnalyzer implements an opt-in, strictly read-only StaticAnalyzer
// for Python repositories. It runs `ruff check --output-format json --no-cache
// --no-fix` on changed Python files (.py, .pyi, .pyw) in short-lived detached
// git worktrees at head_sha and (when diagnostics exist) base_sha, filtering
// strictly to net-new findings.
//
// Hard guard: PythonStaticAnalyzer NEVER executes `pytest`, `unittest`, or any
// Python user code, and NEVER mutates repository files (`--no-fix --no-cache`).
type PythonStaticAnalyzer struct {
	Timeout time.Duration
	RuffBin string
	Env     []string // optional override for tests; defaults to os.Environ()
	Logf    func(string, ...any)
}

func (a *PythonStaticAnalyzer) Name() string {
	return pythonStaticAnalyzerName
}

func (a *PythonStaticAnalyzer) Languages() []string {
	return []string{"python"}
}

func (a *PythonStaticAnalyzer) effectiveTimeout() time.Duration {
	if a != nil && a.Timeout > 0 {
		return a.Timeout
	}
	return config.DefaultAutoReviewStaticAnalysisTimeout
}

func (a *PythonStaticAnalyzer) baseEnv() []string {
	if a != nil && a.Env != nil {
		return a.Env
	}
	return os.Environ()
}

func validateRuffSubcommand(sub string) error {
	if strings.EqualFold(strings.TrimSpace(sub), "check") {
		return nil
	}
	return fmt.Errorf("autoreview: disallowed ruff subcommand %q (read-only check only)", sub)
}

func skippedPythonResult(start time.Time, reason string) StaticAnalyzeResult {
	return StaticAnalyzeResult{
		Analyzer:   pythonStaticAnalyzerName,
		Language:   "python",
		Skipped:    true,
		SkipReason: strings.TrimSpace(reason),
		DurationMs: time.Since(start).Milliseconds(),
	}
}

func (a *PythonStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return skippedPythonResult(start, fmt.Sprintf("canceled before start: %v", err)), nil
	}

	timeout := a.effectiveTimeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ruffName := "ruff"
	if a != nil && strings.TrimSpace(a.RuffBin) != "" {
		ruffName = strings.TrimSpace(a.RuffBin)
	}
	ruffBin, err := exec.LookPath(ruffName)
	if err != nil {
		return skippedPythonResult(start, fmt.Sprintf("ruff not found in PATH (%s)", ruffName)), nil
	}

	repoDir := strings.TrimSpace(req.RepoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return skippedPythonResult(start, "invalid repo_dir"), nil
	}
	headNorm, err := normalizeCommitSHA("head_sha", req.HeadSHA)
	if err != nil {
		return skippedPythonResult(start, err.Error()), nil
	}
	var baseNorm string
	if strings.TrimSpace(req.BaseSHA) != "" {
		if bn, bErr := normalizeCommitSHA("base_sha", req.BaseSHA); bErr == nil && bn != headNorm {
			baseNorm = bn
		}
	}

	changedPyFiles := collectChangedPythonFiles(req.ChangedFiles, req.DiffHunks)
	if len(changedPyFiles) == 0 {
		return skippedPythonResult(start, "no changed Python files"), nil
	}
	if len(changedPyFiles) > maxPythonStaticFiles {
		changedPyFiles = changedPyFiles[:maxPythonStaticFiles]
	}

	headDir, headCleanup, err := createTempWorktree(runCtx, repoDir, headNorm, "treedb-py-head-*")
	if err != nil {
		return skippedPythonResult(start, fmt.Sprintf("prepare head worktree failed: %v", err)), nil
	}
	defer headCleanup()

	headFiles := filterExistingWorktreeFiles(headDir, changedPyFiles)
	if len(headFiles) == 0 {
		return skippedPythonResult(start, "no changed Python files exist at head_sha"), nil
	}

	env := BuildSubprocessEnv("", a.baseEnv(), pythonToolAllowedEnvKeys)
	headDiags, headErr := runRuffCheckJSON(runCtx, ruffBin, env, headDir, headFiles)
	if headErr != nil {
		return skippedPythonResult(start, fmt.Sprintf("ruff check (head): %v", headErr)), nil
	}

	netNew := headDiags
	if len(headDiags) > 0 && baseNorm != "" {
		if runCtx.Err() != nil {
			return skippedPythonResult(start, fmt.Sprintf("baseline comparison skipped: %v", runCtx.Err())), nil
		}
		baseDir, baseCleanup, bErr := createTempWorktree(runCtx, repoDir, baseNorm, "treedb-py-base-*")
		if bErr != nil {
			return skippedPythonResult(start, fmt.Sprintf("prepare base worktree failed: %v", bErr)), nil
		}
		defer baseCleanup()

		// Map renamed head paths back to their base paths so pure renames do not
		// surface pre-existing findings as net-new diagnostics.
		renameOldToNew := collectPythonRenameMap(runCtx, repoDir, baseNorm, headNorm)
		baseCandidates := make([]string, 0, len(changedPyFiles))
		baseSeen := make(map[string]struct{}, len(changedPyFiles))
		addBase := func(p string) {
			if p == "" {
				return
			}
			if _, ok := baseSeen[p]; !ok {
				baseSeen[p] = struct{}{}
				baseCandidates = append(baseCandidates, p)
			}
		}
		for _, f := range changedPyFiles {
			addBase(f)
		}
		for oldPath, newPath := range renameOldToNew {
			for _, f := range changedPyFiles {
				if f == newPath {
					addBase(oldPath)
					break
				}
			}
		}
		sort.Strings(baseCandidates)

		baseFiles := filterExistingWorktreeFiles(baseDir, baseCandidates)
		if len(baseFiles) > 0 {
			baseDiags, rErr := runRuffCheckJSON(runCtx, ruffBin, env, baseDir, baseFiles)
			if rErr != nil {
				return skippedPythonResult(start, fmt.Sprintf("ruff check (base): %v", rErr)), nil
			}
			for i := range baseDiags {
				if newPath, renamed := renameOldToNew[baseDiags[i].Path]; renamed {
					baseDiags[i].Path = newPath
				}
			}
			if len(baseDiags) > 0 {
				netNew = filterNetNewDiagnostics(headDiags, baseDiags, req.DiffHunks)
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
		Analyzer:    pythonStaticAnalyzerName,
		Language:    "python",
		Diagnostics: combined,
		DurationMs:  time.Since(start).Milliseconds(),
	}, nil
}

func collectPythonRenameMap(ctx context.Context, repoDir, baseSHA, headSHA string) map[string]string {
	out, err := runGitCommand(ctx, repoDir, "diff-tree", "-r", "--no-commit-id", "-M", "--name-status", "-z", baseSHA, headSHA)
	if err != nil || len(out) == 0 {
		return nil
	}
	res := make(map[string]string)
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
			if strings.HasPrefix(status, "R") {
				oldPath, ok1 := validateCitedPath(tokens[i+1])
				newPath, ok2 := validateCitedPath(tokens[i+2])
				if ok1 && ok2 {
					res[oldPath] = newPath
				}
			}
			i += 3
			continue
		}
		i += 2
	}
	return res
}

func collectChangedPythonFiles(changedFiles []string, diffHunks map[string][]DiffHunk) []string {
	seen := make(map[string]struct{})
	add := func(raw string) {
		clean, ok := validateCitedPath(raw)
		if !ok {
			return
		}
		low := strings.ToLower(clean)
		if !strings.HasSuffix(low, ".py") && !strings.HasSuffix(low, ".pyi") && !strings.HasSuffix(low, ".pyw") {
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

func filterExistingWorktreeFiles(worktreeDir string, relFiles []string) []string {
	resolvedRoot, err := filepath.EvalSymlinks(worktreeDir)
	if err != nil {
		return nil
	}
	resolvedRoot = filepath.Clean(resolvedRoot)
	rootPrefix := resolvedRoot + string(filepath.Separator)

	out := make([]string, 0, len(relFiles))
	for _, rel := range relFiles {
		full := filepath.Join(worktreeDir, filepath.FromSlash(rel))
		if !fileExists(full) {
			continue
		}
		// Reject symlinks (or symlinked parent directories) resolving outside the worktree.
		resolvedFile, err := filepath.EvalSymlinks(full)
		if err != nil {
			continue
		}
		resolvedFile = filepath.Clean(resolvedFile)
		if !strings.HasPrefix(resolvedFile, rootPrefix) {
			continue
		}
		out = append(out, rel)
	}
	return out
}

func runRuffCheckJSON(ctx context.Context, ruffBin string, env []string, worktreeRoot string, relFiles []string) ([]StaticDiagnostic, error) {
	if err := validateRuffSubcommand("check"); err != nil {
		return nil, err
	}
	args := make([]string, 0, len(relFiles)+8)
	args = append(args, "check", "--output-format", "json", "--no-cache", "--no-fix", "--no-fix-only", "--")
	args = append(args, relFiles...)

	cmd := exec.CommandContext(ctx, ruffBin, args...)
	cmd.Dir = worktreeRoot
	cmd.Env = env
	configureProcessGroup(cmd)

	stdout := &limitedBuffer{limit: maxPythonStaticOutBytes}
	stderr := &limitedBuffer{limit: maxGoStaticStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	rawOut := strings.TrimSpace(stdout.String())
	if rawOut == "" {
		if runErr != nil {
			errMsg := strings.TrimSpace(stderr.String())
			if errMsg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, errMsg)
			}
			return nil, runErr
		}
		return nil, nil
	}
	// ruff exits 0 (no findings) or 1 (findings reported) with valid JSON array on stdout;
	// exit 2 indicates config/CLI error.
	diags, err := parseRuffJSONOutput([]byte(rawOut), worktreeRoot)
	if err != nil {
		if runErr != nil {
			errMsg := strings.TrimSpace(stderr.String())
			if errMsg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, errMsg)
			}
			return nil, fmt.Errorf("%w (parse json: %v)", runErr, err)
		}
		return nil, err
	}
	return diags, nil
}

func parseRuffJSONOutput(data []byte, worktreeRoot string) ([]StaticDiagnostic, error) {
	var diags []StaticDiagnostic
	var scratch []byte
	err := jsoncodec.DecodeArray(data, func(item []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		var code, filename, message string
		var row, endRow int
		if dErr := jsoncodec.DecodeObject(item, func(k, v []byte, vdt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "code":
				if vdt != jsonparser.Null {
					code, fErr = jsoncodec.String(v, vdt, &scratch)
				}
			case "filename":
				filename, fErr = jsoncodec.String(v, vdt, &scratch)
			case "message":
				message, fErr = jsoncodec.String(v, vdt, &scratch)
			case "location":
				if vdt == jsonparser.Object {
					fErr = jsoncodec.DecodeObject(v, func(lk, lv []byte, ldt jsonparser.ValueType) error {
						if string(lk) == "row" {
							n, iErr := jsoncodec.Int64(lv, ldt)
							if iErr == nil {
								row = int(n)
							}
						}
						return nil
					})
				}
			case "end_location":
				if vdt == jsonparser.Object {
					fErr = jsoncodec.DecodeObject(v, func(lk, lv []byte, ldt jsonparser.ValueType) error {
						if string(lk) == "row" {
							n, iErr := jsoncodec.Int64(lv, ldt)
							if iErr == nil {
								endRow = int(n)
							}
						}
						return nil
					})
				}
			}
			return fErr
		}); dErr != nil {
			return dErr
		}
		relPath := relWorktreePath(filename, worktreeRoot)
		message = strings.TrimSpace(message)
		code = strings.TrimSpace(code)
		if relPath == "" || message == "" {
			return nil
		}
		if endRow < row {
			endRow = 0
		}
		sev, cat := classifyRuffRule(code)
		title := "ruff"
		if code != "" {
			title = fmt.Sprintf("ruff (%s)", code)
		}
		diags = append(diags, StaticDiagnostic{
			Analyzer: "ruff",
			Path:     relPath,
			Line:     row,
			EndLine:  endRow,
			Severity: sev,
			Category: cat,
			Rule:     code,
			Title:    title,
			Message:  message,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return diags, nil
}

func classifyRuffRule(code string) (severity, category string) {
	c := strings.ToUpper(strings.TrimSpace(code))
	switch {
	case c == "" || strings.HasPrefix(c, "E9") || c == "F821" || c == "F822" || c == "F823" || strings.HasPrefix(c, "PLE"):
		return "high", "bug"
	case isBanditSecurityCode(c):
		return "high", "security"
	case strings.HasPrefix(c, "B") || strings.HasPrefix(c, "ASYNC") || strings.HasPrefix(c, "F"):
		return "medium", "bug"
	default:
		return "low", "correctness"
	}
}

// isBanditSecurityCode matches Ruff's flake8-bandit rules (`S` followed by digits,
// e.g. S101, S602) without misclassifying unrelated `S*` prefixes like SIM or STY.
func isBanditSecurityCode(code string) bool {
	if len(code) < 2 || code[0] != 'S' {
		return false
	}
	for i := 1; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}
