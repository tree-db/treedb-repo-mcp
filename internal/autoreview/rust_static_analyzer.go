package autoreview

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	rustStaticAnalyzerName = "rust-static"
	maxRustStaticOutBytes  = 8 * 1024 * 1024
)

// rustToolAllowedEnvKeys are non-credential environment variables preserved for
// read-only cargo check/clippy execution. All credentials remain blocked by
// BuildSubprocessEnv's neverForwardEnvKeys.
var rustToolAllowedEnvKeys = []string{
	"CARGO_HOME",
	"RUSTUP_HOME",
	"RUSTC",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// RustStaticAnalyzer implements an opt-in, explicitly sandboxed StaticAnalyzer
// for Rust Cargo repositories. It runs `cargo check --message-format=json
// --offline --locked` into a short-lived temporary CARGO_TARGET_DIR against
// detached git worktrees at head_sha and (when diagnostics exist) base_sha,
// filtering strictly to net-new compiler diagnostics in changed `.rs` files.
//
// Security note: because `cargo check` / `rustc` can execute build scripts,
// proc-macros, or compile-time file reads (`include_str!`), RustStaticAnalyzer
// is NOT auto-registered by NewManager on untrusted PRs. Register it explicitly
// via ManagerConfig.StaticAnalyzers only inside an OS/container sandbox. By
// default (AllowUntrustedCargo=false) it also refuses worktrees containing
// `.cargo/config*`, `build.rs`, or `proc-macro` crates.
type RustStaticAnalyzer struct {
	Timeout             time.Duration
	CargoBin            string
	Subcommand          string              // "check" (default) or "clippy"
	AllowUntrustedCargo bool                // default false: refuse .cargo/config*, build.rs, proc-macro crates
	Sandbox             StaticSandboxConfig // optional bwrap OS sandbox
	Env                 []string            // optional override for tests; defaults to os.Environ()
	Logf                func(string, ...any)
}

func (a *RustStaticAnalyzer) Name() string {
	return rustStaticAnalyzerName
}

func (a *RustStaticAnalyzer) Languages() []string {
	return []string{"rust"}
}

func (a *RustStaticAnalyzer) effectiveTimeout() time.Duration {
	if a != nil && a.Timeout > 0 {
		return a.Timeout
	}
	return config.DefaultAutoReviewStaticAnalysisTimeout
}

func (a *RustStaticAnalyzer) effectiveSubcommand() string {
	if a != nil && strings.TrimSpace(a.Subcommand) != "" {
		return strings.ToLower(strings.TrimSpace(a.Subcommand))
	}
	return "check"
}

func (a *RustStaticAnalyzer) baseEnv() []string {
	if a != nil && a.Env != nil {
		return a.Env
	}
	return os.Environ()
}

func validateCargoSubcommand(sub string) error {
	switch strings.ToLower(strings.TrimSpace(sub)) {
	case "check", "clippy":
		return nil
	default:
		return fmt.Errorf("autoreview: disallowed cargo subcommand %q (read-only check/clippy only)", sub)
	}
}

func skippedRustResult(start time.Time, reason string) StaticAnalyzeResult {
	return StaticAnalyzeResult{
		Analyzer:   rustStaticAnalyzerName,
		Language:   "rust",
		Skipped:    true,
		SkipReason: strings.TrimSpace(reason),
		DurationMs: time.Since(start).Milliseconds(),
	}
}

func (a *RustStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return skippedRustResult(start, fmt.Sprintf("canceled before start: %v", err)), nil
	}

	sub := a.effectiveSubcommand()
	if err := validateCargoSubcommand(sub); err != nil {
		return skippedRustResult(start, err.Error()), nil
	}

	timeout := a.effectiveTimeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cargoName := "cargo"
	if a != nil && strings.TrimSpace(a.CargoBin) != "" {
		cargoName = strings.TrimSpace(a.CargoBin)
	}
	cargoBin, err := exec.LookPath(cargoName)
	if err != nil {
		return skippedRustResult(start, fmt.Sprintf("cargo not found in PATH (%s)", cargoName)), nil
	}

	repoDir := strings.TrimSpace(req.RepoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return skippedRustResult(start, "invalid repo_dir"), nil
	}
	headNorm, err := normalizeCommitSHA("head_sha", req.HeadSHA)
	if err != nil {
		return skippedRustResult(start, err.Error()), nil
	}
	var baseNorm string
	if strings.TrimSpace(req.BaseSHA) != "" {
		bn, bErr := normalizeCommitSHA("base_sha", req.BaseSHA)
		if bErr != nil {
			return skippedRustResult(start, bErr.Error()), nil
		}
		if bn != headNorm {
			baseNorm = bn
		}
	}

	changedRsFiles := collectChangedRustFiles(req.ChangedFiles, req.DiffHunks)
	if len(changedRsFiles) == 0 {
		return skippedRustResult(start, "no changed Rust files"), nil
	}

	headDir, headCleanup, err := createTempWorktree(runCtx, repoDir, headNorm, "treedb-rs-head-*")
	if err != nil {
		return skippedRustResult(start, fmt.Sprintf("prepare head worktree failed: %v", err)), nil
	}
	defer headCleanup()

	if len(filterExistingWorktreeFiles(headDir, []string{"Cargo.toml"})) == 0 {
		return skippedRustResult(start, "Cargo.toml not found at repo root"), nil
	}
	if a == nil || !a.AllowUntrustedCargo {
		if guardErr := checkCargoWorktreeSafe(headDir); guardErr != nil {
			return skippedRustResult(start, guardErr.Error()), nil
		}
	}
	headFiles := filterExistingWorktreeFiles(headDir, changedRsFiles)
	if len(headFiles) == 0 {
		return skippedRustResult(start, "no changed Rust files exist at head_sha"), nil
	}
	headFileSet := make(map[string]struct{}, len(headFiles))
	for _, f := range headFiles {
		headFileSet[f] = struct{}{}
	}

	// Dedicated temporary target dir so build metadata never mutates the worktree.
	targetDir, err := os.MkdirTemp("", "treedb-cargo-target-*")
	if err != nil {
		return skippedRustResult(start, fmt.Sprintf("create temp CARGO_TARGET_DIR failed: %v", err)), nil
	}
	defer os.RemoveAll(targetDir)

	env := BuildSubprocessEnv("", a.baseEnv(), rustToolAllowedEnvKeys)
	env = append(env,
		"CARGO_TARGET_DIR="+targetDir,
		"CARGO_TERM_COLOR=never",
		"CARGO_BUILD_RUSTC_WRAPPER=",
		"CARGO_BUILD_RUSTC_WORKSPACE_WRAPPER=",
	)

	var sandbox StaticSandboxConfig
	if a != nil {
		sandbox = a.Sandbox
	}
	headDiags, headErr := runCargoCheckJSON(runCtx, sandbox, cargoBin, sub, env, headDir, targetDir, headFileSet)
	if headErr != nil {
		return skippedRustResult(start, fmt.Sprintf("cargo %s (head): %v", sub, headErr)), nil
	}

	netNew := headDiags
	if len(headDiags) > 0 && baseNorm != "" {
		if runCtx.Err() != nil {
			return skippedRustResult(start, fmt.Sprintf("baseline comparison skipped: %v", runCtx.Err())), nil
		}
		baseDir, baseCleanup, bErr := createTempWorktree(runCtx, repoDir, baseNorm, "treedb-rs-base-*")
		if bErr != nil {
			return skippedRustResult(start, fmt.Sprintf("prepare base worktree failed: %v", bErr)), nil
		}
		defer baseCleanup()

		if len(filterExistingWorktreeFiles(baseDir, []string{"Cargo.toml"})) > 0 {
			if a == nil || !a.AllowUntrustedCargo {
				if guardErr := checkCargoWorktreeSafe(baseDir); guardErr != nil {
					return skippedRustResult(start, fmt.Sprintf("base worktree blocked: %v", guardErr)), nil
				}
			}
			renameOldToNew, renameErr := collectGitRenameMapStrict(runCtx, repoDir, baseNorm, headNorm)
			if renameErr != nil {
				return skippedRustResult(start, fmt.Sprintf("baseline rename lookup failed: %v", renameErr)), nil
			}
			baseAllowed := make(map[string]struct{}, len(changedRsFiles)*2)
			for _, f := range changedRsFiles {
				baseAllowed[f] = struct{}{}
			}
			for oldPath, newPath := range renameOldToNew {
				if _, ok := headFileSet[newPath]; ok {
					baseAllowed[oldPath] = struct{}{}
				}
			}

			baseTargetDir, tErr := os.MkdirTemp("", "treedb-cargo-base-target-*")
			if tErr != nil {
				return skippedRustResult(start, fmt.Sprintf("create base CARGO_TARGET_DIR failed: %v", tErr)), nil
			}
			defer os.RemoveAll(baseTargetDir)
			baseEnv := BuildSubprocessEnv("", a.baseEnv(), rustToolAllowedEnvKeys)
			baseEnv = append(baseEnv,
				"CARGO_TARGET_DIR="+baseTargetDir,
				"CARGO_TERM_COLOR=never",
				"CARGO_BUILD_RUSTC_WRAPPER=",
				"CARGO_BUILD_RUSTC_WORKSPACE_WRAPPER=",
			)

			baseDiags, rErr := runCargoCheckJSON(runCtx, sandbox, cargoBin, sub, baseEnv, baseDir, baseTargetDir, baseAllowed)
			if rErr != nil {
				return skippedRustResult(start, fmt.Sprintf("cargo %s (base): %v", sub, rErr)), nil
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
		Analyzer:    rustStaticAnalyzerName,
		Language:    "rust",
		Diagnostics: combined,
		DurationMs:  time.Since(start).Milliseconds(),
	}, nil
}

func collectChangedRustFiles(changedFiles []string, diffHunks map[string][]DiffHunk) []string {
	seen := make(map[string]struct{})
	add := func(raw string) {
		clean, ok := validateCitedPath(raw)
		if !ok {
			return
		}
		if !strings.HasSuffix(strings.ToLower(clean), ".rs") {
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

func checkCargoWorktreeSafe(worktreeDir string) error {
	// Refuse untrusted .cargo/config* files (which can set rustc-wrapper or linker)
	// and top-level build.rs build scripts.
	for _, forbidden := range []string{".cargo/config", ".cargo/config.toml", "build.rs"} {
		if fileExists(worktreeDir + "/" + forbidden) {
			return fmt.Errorf("skipped untrusted cargo worktree containing %s", forbidden)
		}
	}
	cargoToml, err := os.ReadFile(worktreeDir + "/Cargo.toml")
	if err != nil {
		return fmt.Errorf("read Cargo.toml: %w", err)
	}
	lowToml := strings.ToLower(string(cargoToml))
	if strings.Contains(lowToml, "proc-macro") {
		return fmt.Errorf("skipped untrusted cargo worktree declaring proc-macro")
	}
	return nil
}

func resolveRustSandboxROBinds(env []string) []string {
	var cargoHome, rustupHome, homeDir string
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "CARGO_HOME="):
			cargoHome = strings.TrimSpace(kv[len("CARGO_HOME="):])
		case strings.HasPrefix(kv, "RUSTUP_HOME="):
			rustupHome = strings.TrimSpace(kv[len("RUSTUP_HOME="):])
		case strings.HasPrefix(kv, "HOME="):
			homeDir = strings.TrimSpace(kv[len("HOME="):])
		}
	}
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if cargoHome == "" && homeDir != "" {
		cargoHome = homeDir + "/.cargo"
	}
	if rustupHome == "" && homeDir != "" {
		rustupHome = homeDir + "/.rustup"
	}
	var ro []string
	// Bind ONLY non-credential Cargo cache subdirs (never CARGO_HOME root, which
	// can contain credentials.toml or credentials).
	if cargoHome != "" {
		ro = append(ro, cargoHome+"/registry", cargoHome+"/git")
	}
	if rustupHome != "" {
		ro = append(ro, rustupHome+"/toolchains", rustupHome+"/settings.toml")
	}
	return ro
}

func runCargoCheckJSON(
	ctx context.Context,
	sandbox StaticSandboxConfig,
	cargoBin, subcommand string,
	env []string,
	worktreeRoot string,
	targetDir string,
	allowedFiles map[string]struct{},
) ([]StaticDiagnostic, error) {
	if err := validateCargoSubcommand(subcommand); err != nil {
		return nil, err
	}
	args := []string{subcommand, "--message-format=json", "--offline", "--locked", "--quiet"}
	binPath := cargoBin
	if sandbox.enabled() {
		roExtra := resolveRustSandboxROBinds(env)
		bBin, bArgs, bErr := buildBwrapCommand(sandbox, cargoBin, args, worktreeRoot, roExtra, []string{targetDir})
		if bErr != nil {
			return nil, bErr
		}
		binPath = bBin
		args = bArgs
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = worktreeRoot
	cmd.Env = env
	configureProcessGroup(cmd)

	stdout := &limitedBuffer{limit: maxRustStaticOutBytes}
	stderr := &limitedBuffer{limit: maxGoStaticStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdout.truncated {
		return nil, fmt.Errorf("cargo %s json output exceeded %d byte limit", subcommand, maxRustStaticOutBytes)
	}

	rawOut := []byte(stdout.String())
	diags, sawCompilerErr, parseErr := parseCargoJSONLines(rawOut, worktreeRoot, allowedFiles)
	if parseErr != nil {
		return nil, parseErr
	}
	// Cargo exits non-zero when compiler errors exist. Only treat a non-zero exit
	// as a valid diagnostic run if we actually parsed a compiler-message error;
	// partial compiler-artifact JSON followed by an offline/build failure must
	// fail closed rather than returning 0 diagnostics.
	if runErr != nil && !sawCompilerErr {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("%w: %s", runErr, errMsg)
		}
		return nil, runErr
	}
	return diags, nil
}

func parseCargoJSONLines(data []byte, worktreeRoot string, allowedFiles map[string]struct{}) ([]StaticDiagnostic, bool, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, false, nil
	}
	var diags []StaticDiagnostic
	var scratch []byte
	sawCompilerErr := false

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		reason, rErr := jsonparser.GetString(line, "reason")
		if rErr != nil {
			continue
		}
		if reason != "compiler-message" {
			continue
		}
		msgObj, msgType, _, mErr := jsonparser.Get(line, "message")
		if mErr != nil || msgType != jsonparser.Object {
			continue
		}

		var level, code, text string
		var fileName, suggestion string
		var lineStart, lineEnd int

		_ = jsoncodec.DecodeObject(msgObj, func(k, v []byte, vdt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "level":
				level, fErr = jsoncodec.String(v, vdt, &scratch)
			case "message":
				text, fErr = jsoncodec.String(v, vdt, &scratch)
			case "code":
				if vdt == jsonparser.Object {
					if c, cErr := jsonparser.GetString(v, "code"); cErr == nil {
						code = c
					}
				}
			case "spans":
				if vdt == jsonparser.Array {
					_ = jsoncodec.DecodeArray(v, func(sp []byte, sdt jsonparser.ValueType) error {
						if sdt != jsonparser.Object || fileName != "" {
							return nil
						}
						isPrimary, _ := jsonparser.GetBoolean(sp, "is_primary")
						if !isPrimary {
							return nil
						}
						if fn, fnErr := jsonparser.GetString(sp, "file_name"); fnErr == nil {
							fileName = fn
						}
						if ls, lsErr := jsonparser.GetInt(sp, "line_start"); lsErr == nil && ls > 0 {
							lineStart = int(ls)
						}
						if le, leErr := jsonparser.GetInt(sp, "line_end"); leErr == nil && le > 0 {
							lineEnd = int(le)
						}
						if rep, repErr := jsonparser.GetString(sp, "suggested_replacement"); repErr == nil {
							suggestion = strings.TrimSpace(rep)
						}
						return nil
					})
				}
			}
			return fErr
		})

		lowLevel := strings.ToLower(strings.TrimSpace(level))
		if lowLevel == "error" {
			sawCompilerErr = true
		}
		if lowLevel != "error" && lowLevel != "warning" {
			continue
		}
		relPath := relWorktreePath(fileName, worktreeRoot)
		if relPath == "" {
			continue
		}
		if len(allowedFiles) > 0 {
			if _, ok := allowedFiles[relPath]; !ok {
				continue
			}
		}
		text = strings.TrimSpace(text)
		code = strings.TrimSpace(code)
		if text == "" {
			continue
		}
		if lineStart <= 0 {
			lineStart = 1
		}
		if lineEnd < lineStart {
			lineEnd = lineStart
		}
		sev, cat := classifyRustDiagnostic(code, lowLevel)
		rule := "rustc"
		if code != "" {
			rule = "rustc/" + code
		}
		title := "cargo"
		if code != "" {
			title = fmt.Sprintf("cargo (%s)", code)
		}
		diags = append(diags, StaticDiagnostic{
			Analyzer:   rustStaticAnalyzerName,
			Path:       relPath,
			Line:       lineStart,
			EndLine:    lineEnd,
			Severity:   sev,
			Category:   cat,
			Rule:       rule,
			Title:      title,
			Message:    text,
			Suggestion: suggestion,
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, sawCompilerErr, err
	}
	return diags, sawCompilerErr, nil
}

func classifyRustDiagnostic(code, level string) (severity, category string) {
	lowCode := strings.ToLower(strings.TrimSpace(code))
	if strings.Contains(lowCode, "unsafe") || strings.Contains(lowCode, "transmute") {
		return "high", "security"
	}
	if level == "error" {
		return "high", "bug"
	}
	return "medium", "correctness"
}
