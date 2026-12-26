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
	tsStaticAnalyzerName = "ts-static"
	maxTSStaticFiles     = 128
	maxTSStaticOutBytes  = 4 * 1024 * 1024
)

// tsToolAllowedEnvKeys are non-credential environment variables preserved for
// read-only oxlint execution. All credentials remain blocked by
// BuildSubprocessEnv's neverForwardEnvKeys.
var tsToolAllowedEnvKeys = []string{
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
	"NO_COLOR",
}

// TSStaticAnalyzer implements an opt-in, strictly read-only StaticAnalyzer for
// TypeScript and JavaScript repositories. It runs `oxlint --format json -- ...`
// on changed TS/JS files in short-lived detached git worktrees at head_sha and
// (when diagnostics exist) base_sha, filtering strictly to net-new findings.
//
// Hard guard: TSStaticAnalyzer NEVER executes `npm`, `pnpm`, `yarn`, `vitest`,
// `jest`, or any JS/TS user code, and NEVER passes `--fix*` flags.
type TSStaticAnalyzer struct {
	Timeout   time.Duration
	OxlintBin string
	Env       []string // optional override for tests; defaults to os.Environ()
	Logf      func(string, ...any)
}

func (a *TSStaticAnalyzer) Name() string {
	return tsStaticAnalyzerName
}

func (a *TSStaticAnalyzer) Languages() []string {
	return []string{"typescript", "javascript"}
}

func (a *TSStaticAnalyzer) effectiveTimeout() time.Duration {
	if a != nil && a.Timeout > 0 {
		return a.Timeout
	}
	return config.DefaultAutoReviewStaticAnalysisTimeout
}

func (a *TSStaticAnalyzer) baseEnv() []string {
	if a != nil && a.Env != nil {
		return a.Env
	}
	return os.Environ()
}

func validateOxlintArgs(args []string, trustedConfigPath string) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		low := strings.ToLower(strings.TrimSpace(arg))
		if low == "--" {
			break
		}
		if low == "--fix" || strings.HasPrefix(low, "--fix-") || strings.HasPrefix(low, "--fix=") {
			return fmt.Errorf("autoreview: disallowed mutating oxlint flag %q (read-only lint only)", arg)
		}
		if low == "--import-plugin" {
			return fmt.Errorf("autoreview: disallowed oxlint flag %q", arg)
		}
		if low == "-c" || low == "--config" {
			if trustedConfigPath == "" || i+1 >= len(args) || args[i+1] != trustedConfigPath {
				return fmt.Errorf("autoreview: disallowed untrusted oxlint config flag %q", arg)
			}
			i++
			continue
		}
		if strings.HasPrefix(low, "--config=") {
			val := strings.TrimSpace(arg[len("--config="):])
			if trustedConfigPath == "" || val != trustedConfigPath {
				return fmt.Errorf("autoreview: disallowed untrusted oxlint config flag %q", arg)
			}
		}
	}
	return nil
}

func writeTrustedOxlintConfig() (string, func(), error) {
	f, err := os.CreateTemp("", "treedb-oxlint-config-*.json")
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	if _, err := f.WriteString("{}\n"); err != nil {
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

func skippedTSResult(start time.Time, lang, reason string) StaticAnalyzeResult {
	if lang == "" {
		lang = "typescript"
	}
	return StaticAnalyzeResult{
		Analyzer:   tsStaticAnalyzerName,
		Language:   lang,
		Skipped:    true,
		SkipReason: strings.TrimSpace(reason),
		DurationMs: time.Since(start).Milliseconds(),
	}
}

func (a *TSStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	start := time.Now()
	effLang := normalizeLanguage(req.Language)
	if effLang != "typescript" && effLang != "javascript" {
		effLang = "typescript"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return skippedTSResult(start, effLang, fmt.Sprintf("canceled before start: %v", err)), nil
	}

	timeout := a.effectiveTimeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	oxlintName := "oxlint"
	if a != nil && strings.TrimSpace(a.OxlintBin) != "" {
		oxlintName = strings.TrimSpace(a.OxlintBin)
	}
	oxlintBin, err := exec.LookPath(oxlintName)
	if err != nil {
		return skippedTSResult(start, effLang, fmt.Sprintf("oxlint not found in PATH (%s)", oxlintName)), nil
	}

	repoDir := strings.TrimSpace(req.RepoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return skippedTSResult(start, effLang, "invalid repo_dir"), nil
	}
	headNorm, err := normalizeCommitSHA("head_sha", req.HeadSHA)
	if err != nil {
		return skippedTSResult(start, effLang, err.Error()), nil
	}
	var baseNorm string
	if strings.TrimSpace(req.BaseSHA) != "" {
		bn, bErr := normalizeCommitSHA("base_sha", req.BaseSHA)
		if bErr != nil {
			return skippedTSResult(start, effLang, bErr.Error()), nil
		}
		if bn != headNorm {
			baseNorm = bn
		}
	}

	changedFiles := collectChangedTSJSFiles(req.Language, req.ChangedFiles, req.DiffHunks)
	if len(changedFiles) == 0 {
		return skippedTSResult(start, effLang, fmt.Sprintf("no changed %s files", effLang)), nil
	}
	if len(changedFiles) > maxTSStaticFiles {
		changedFiles = changedFiles[:maxTSStaticFiles]
	}

	headDir, headCleanup, err := createTempWorktree(runCtx, repoDir, headNorm, "treedb-ts-head-*")
	if err != nil {
		return skippedTSResult(start, effLang, fmt.Sprintf("prepare head worktree failed: %v", err)), nil
	}
	defer headCleanup()

	headFiles := filterExistingWorktreeFiles(headDir, changedFiles)
	if len(headFiles) == 0 {
		return skippedTSResult(start, effLang, fmt.Sprintf("no changed %s files exist at head_sha", effLang)), nil
	}

	trustedCfgPath, cleanupCfg, cfgErr := writeTrustedOxlintConfig()
	if cfgErr != nil {
		return skippedTSResult(start, effLang, fmt.Sprintf("prepare trusted oxlint config failed: %v", cfgErr)), nil
	}
	defer cleanupCfg()

	env := BuildSubprocessEnv("", a.baseEnv(), tsToolAllowedEnvKeys)
	headDiags, headErr := runOxlintJSON(runCtx, oxlintBin, trustedCfgPath, env, headDir, headFiles)
	if headErr != nil {
		return skippedTSResult(start, effLang, fmt.Sprintf("oxlint (head): %v", headErr)), nil
	}

	netNew := headDiags
	if len(headDiags) > 0 && baseNorm != "" {
		if runCtx.Err() != nil {
			return skippedTSResult(start, effLang, fmt.Sprintf("baseline comparison skipped: %v", runCtx.Err())), nil
		}
		baseDir, baseCleanup, bErr := createTempWorktree(runCtx, repoDir, baseNorm, "treedb-ts-base-*")
		if bErr != nil {
			return skippedTSResult(start, effLang, fmt.Sprintf("prepare base worktree failed: %v", bErr)), nil
		}
		defer baseCleanup()

		// Map renamed head paths back to their base paths so pure renames do not
		// surface pre-existing findings as net-new diagnostics. Fail closed on error.
		renameOldToNew, renameErr := collectGitRenameMapStrict(runCtx, repoDir, baseNorm, headNorm)
		if renameErr != nil {
			return skippedTSResult(start, effLang, fmt.Sprintf("baseline rename lookup failed: %v", renameErr)), nil
		}
		baseCandidates := make([]string, 0, len(changedFiles))
		baseSeen := make(map[string]struct{}, len(changedFiles))
		addBase := func(p string) {
			if p == "" {
				return
			}
			if _, ok := baseSeen[p]; !ok {
				baseSeen[p] = struct{}{}
				baseCandidates = append(baseCandidates, p)
			}
		}
		for _, f := range changedFiles {
			addBase(f)
		}
		for oldPath, newPath := range renameOldToNew {
			for _, f := range changedFiles {
				if f == newPath {
					addBase(oldPath)
					break
				}
			}
		}
		sort.Strings(baseCandidates)

		baseFiles := filterExistingWorktreeFiles(baseDir, baseCandidates)
		if len(baseFiles) > 0 {
			baseDiags, rErr := runOxlintJSON(runCtx, oxlintBin, trustedCfgPath, env, baseDir, baseFiles)
			if rErr != nil {
				return skippedTSResult(start, effLang, fmt.Sprintf("oxlint (base): %v", rErr)), nil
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
		Analyzer:    tsStaticAnalyzerName,
		Language:    effLang,
		Diagnostics: combined,
		DurationMs:  time.Since(start).Milliseconds(),
	}, nil
}

func collectChangedTSJSFiles(reqLang string, changedFiles []string, diffHunks map[string][]DiffHunk) []string {
	normLang := normalizeLanguage(reqLang)
	matchesExt := func(low string) bool {
		switch normLang {
		case "typescript":
			return strings.HasSuffix(low, ".ts") || strings.HasSuffix(low, ".tsx") ||
				strings.HasSuffix(low, ".mts") || strings.HasSuffix(low, ".cts")
		case "javascript":
			return strings.HasSuffix(low, ".js") || strings.HasSuffix(low, ".jsx") ||
				strings.HasSuffix(low, ".mjs") || strings.HasSuffix(low, ".cjs")
		default:
			return strings.HasSuffix(low, ".ts") || strings.HasSuffix(low, ".tsx") ||
				strings.HasSuffix(low, ".mts") || strings.HasSuffix(low, ".cts") ||
				strings.HasSuffix(low, ".js") || strings.HasSuffix(low, ".jsx") ||
				strings.HasSuffix(low, ".mjs") || strings.HasSuffix(low, ".cjs")
		}
	}
	seen := make(map[string]struct{})
	add := func(raw string) {
		clean, ok := validateCitedPath(raw)
		if !ok {
			return
		}
		if !matchesExt(strings.ToLower(clean)) {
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

func collectGitRenameMapStrict(ctx context.Context, repoDir, baseSHA, headSHA string) (map[string]string, error) {
	out, err := runGitCommand(ctx, repoDir, "diff-tree", "-r", "--no-commit-id", "-M", "--name-status", "-z", baseSHA, headSHA)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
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
			oldClean, okOld := validateCitedPath(tokens[i+1])
			newClean, okNew := validateCitedPath(tokens[i+2])
			if okOld && okNew && oldClean != newClean {
				res[oldClean] = newClean
			}
			i += 3
			continue
		}
		i += 2
	}
	return res, nil
}

func runOxlintJSON(ctx context.Context, oxlintBin, trustedConfigPath string, env []string, worktreeRoot string, relFiles []string) ([]StaticDiagnostic, error) {
	// Always pass an explicit trusted empty JSON config outside the worktree plus
	// --disable-nested-config so PR-controlled .oxlintrc.json, oxlint.config.*,
	// jsPlugins, and nested subdirectory configs are never discovered or executed.
	args := make([]string, 0, len(relFiles)+7)
	args = append(args, "--config", trustedConfigPath, "--disable-nested-config", "--format", "json", "--")
	args = append(args, relFiles...)
	if err := validateOxlintArgs(args, trustedConfigPath); err != nil {
		return nil, err
	}

	cmd := exec.CommandContext(ctx, oxlintBin, args...)
	cmd.Dir = worktreeRoot
	cmd.Env = env
	configureProcessGroup(cmd)

	stdout := &limitedBuffer{limit: maxTSStaticOutBytes}
	stderr := &limitedBuffer{limit: maxGoStaticStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdout.truncated {
		return nil, fmt.Errorf("oxlint json output exceeded %d byte limit", maxTSStaticOutBytes)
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

	allowed := make(map[string]struct{}, len(relFiles))
	for _, f := range relFiles {
		allowed[f] = struct{}{}
	}
	diags, totalParsed, err := parseOxlintJSONOutputWithAllowlist([]byte(rawOut), worktreeRoot, allowed)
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
	// If oxlint exited non-zero without emitting any diagnostics at all, treat it
	// as a CLI/runtime error rather than a clean 0-diagnostic result so baseline
	// comparison fails closed.
	if runErr != nil && totalParsed == 0 {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("%w: %s", runErr, errMsg)
		}
		return nil, runErr
	}
	return diags, nil
}

func parseOxlintJSONOutput(data []byte, worktreeRoot string) ([]StaticDiagnostic, error) {
	diags, _, err := parseOxlintJSONOutputWithAllowlist(data, worktreeRoot, nil)
	return diags, err
}

func parseOxlintJSONOutputWithAllowlist(data []byte, worktreeRoot string, allowedFiles map[string]struct{}) ([]StaticDiagnostic, int, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, 0, nil
	}
	rawBytes := []byte(trimmed)
	var arrBytes []byte
	if rawBytes[0] == '{' {
		val, dt, _, err := jsonparser.Get(rawBytes, "diagnostics")
		if err != nil {
			return nil, 0, fmt.Errorf("missing diagnostics field in oxlint json: %w", err)
		}
		if dt != jsonparser.Array {
			return nil, 0, fmt.Errorf("expected diagnostics array, got %s", dt)
		}
		arrBytes = val
	} else if rawBytes[0] == '[' {
		arrBytes = rawBytes
	} else {
		return nil, 0, fmt.Errorf("unexpected oxlint json root %q", string(rawBytes[:min(16, len(rawBytes))]))
	}

	fileBytesCache := make(map[string][]byte)
	var diags []StaticDiagnostic
	totalParsed := 0
	var scratch []byte
	err := jsoncodec.DecodeArray(arrBytes, func(item []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		var code, filename, message, severity, help string
		var line, offset int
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
			case "severity":
				if vdt != jsonparser.Null {
					severity, fErr = jsoncodec.String(v, vdt, &scratch)
				}
			case "help":
				if vdt != jsonparser.Null {
					help, fErr = jsoncodec.String(v, vdt, &scratch)
				}
			case "labels":
				if vdt == jsonparser.Array {
					_ = jsoncodec.DecodeArray(v, func(lbl []byte, ldt jsonparser.ValueType) error {
						if ldt != jsonparser.Object || line > 0 {
							return nil
						}
						if lVal, lErr := jsonparser.GetInt(lbl, "span", "line"); lErr == nil && lVal > 0 {
							line = int(lVal)
						} else if oVal, oErr := jsonparser.GetInt(lbl, "span", "offset"); oErr == nil && oVal >= 0 && offset == 0 {
							offset = int(oVal)
						}
						return nil
					})
				}
			}
			return fErr
		}); dErr != nil {
			return dErr
		}

		totalParsed++
		relPath := relWorktreePath(filename, worktreeRoot)
		if relPath == "" {
			return nil
		}
		if len(allowedFiles) > 0 {
			if _, ok := allowedFiles[relPath]; !ok {
				return nil
			}
		}
		if line <= 0 && offset > 0 {
			line = lineNumberFromOffset(worktreeRoot, relPath, offset, fileBytesCache)
		}
		if line <= 0 {
			line = 1
		}
		code = strings.TrimSpace(code)
		message = strings.TrimSpace(message)
		if message == "" {
			return nil
		}
		sev, cat := classifyOxlintDiagnostic(code, severity)
		rule := "oxlint"
		if code != "" {
			rule = "oxlint/" + code
		}
		title := "oxlint"
		if code != "" {
			title = fmt.Sprintf("oxlint (%s)", code)
		}
		diags = append(diags, StaticDiagnostic{
			Analyzer:   tsStaticAnalyzerName,
			Path:       relPath,
			Line:       line,
			EndLine:    line,
			Severity:   sev,
			Category:   cat,
			Rule:       rule,
			Title:      title,
			Message:    message,
			Suggestion: strings.TrimSpace(help),
		})
		return nil
	})
	if err != nil {
		return nil, totalParsed, err
	}
	return diags, totalParsed, nil
}

func lineNumberFromOffset(worktreeRoot, relPath string, offset int, cache map[string][]byte) int {
	data, ok := cache[relPath]
	if !ok {
		resolvedRoot, err := filepath.EvalSymlinks(worktreeRoot)
		if err != nil {
			cache[relPath] = nil
			return 1
		}
		full := filepath.Join(worktreeRoot, filepath.FromSlash(relPath))
		resolvedFile, err := filepath.EvalSymlinks(full)
		if err != nil {
			cache[relPath] = nil
			return 1
		}
		rootPrefix := filepath.Clean(resolvedRoot) + string(filepath.Separator)
		if !strings.HasPrefix(filepath.Clean(resolvedFile), rootPrefix) {
			cache[relPath] = nil
			return 1
		}
		data, err = os.ReadFile(resolvedFile)
		if err != nil {
			cache[relPath] = nil
			return 1
		}
		cache[relPath] = data
	}
	if len(data) == 0 {
		return 1
	}
	if offset > len(data) {
		offset = len(data)
	}
	line := 1
	for i := 0; i < offset; i++ {
		if data[i] == '\n' {
			line++
		}
	}
	return line
}

func classifyOxlintDiagnostic(code, rawSeverity string) (severity, category string) {
	lowCode := strings.ToLower(strings.TrimSpace(code))
	lowSev := strings.ToLower(strings.TrimSpace(rawSeverity))

	if strings.Contains(lowCode, "security") ||
		strings.Contains(lowCode, "no-eval") ||
		strings.Contains(lowCode, "no-implied-eval") ||
		strings.Contains(lowCode, "no-danger") ||
		strings.Contains(lowCode, "jsx-no-target-blank") ||
		strings.Contains(lowCode, "no-script-url") {
		return "high", "security"
	}
	if lowSev == "error" ||
		strings.Contains(lowCode, "no-undef") ||
		strings.Contains(lowCode, "no-unreachable") ||
		strings.Contains(lowCode, "no-const-assign") ||
		strings.Contains(lowCode, "no-dupe-") ||
		strings.Contains(lowCode, "no-unsafe-") ||
		strings.Contains(lowCode, "valid-typeof") {
		return "high", "bug"
	}
	return "medium", "correctness"
}
