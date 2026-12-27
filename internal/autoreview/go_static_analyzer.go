package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	goStaticAnalyzerName      = "go-static"
	maxGoStaticPackages       = 32
	maxGoTypesPackages        = 16
	maxGoStaticOutputBytes    = 4 * 1024 * 1024
	maxGoStaticStderrBytes    = 256 * 1024
	goTypesHighFanoutMinCalls = 20
	goTypesMaxListedImpls     = 10
	worktreeCleanupTimeout    = 30 * time.Second
)

// goToolAllowedEnvKeys are non-credential Go toolchain variables required so
// compile/vet-only invocations reuse the host build/module caches cleanly.
// All credentials remain blocked by BuildSubprocessEnv's neverForwardEnvKeys.
var goToolAllowedEnvKeys = []string{
	"GOCACHE",
	"GOMODCACHE",
	"GOPATH",
	"GOROOT",
	"GOTMPDIR",
	"GOENV",
	"GOFLAGS",
	"GOPROXY",
	"GOSUMDB",
	"GOPRIVATE",
	"GONOPROXY",
	"GONOSUMDB",
	"CGO_ENABLED",
	"GOARCH",
	"GOOS",
	"CC",
	"CXX",
}

// GoStaticAnalyzer implements an opt-in, read-only, compile/vet-only
// StaticAnalyzer for Go repositories. It runs `GOWORK=off go vet` (and optional
// `staticcheck` when installed on PATH) against changed Go packages in a
// short-lived git worktree, filters to net-new findings relative to base_sha,
// and performs bounded stdlib `go/types` disambiguation for changed interfaces
// and high-fanout (>20 syntax-only callers) symbols.
//
// Hard guard: GoStaticAnalyzer NEVER invokes `go test`.
type GoStaticAnalyzer struct {
	Timeout            time.Duration
	GoBin              string
	Staticcheck        string
	DisableStaticcheck bool
	Env                []string // optional override for tests; defaults to os.Environ()
	Logf               func(string, ...any)
}

func (a *GoStaticAnalyzer) Name() string {
	return goStaticAnalyzerName
}

func (a *GoStaticAnalyzer) Languages() []string {
	return []string{"go"}
}

func (a *GoStaticAnalyzer) log(format string, args ...any) {
	if a != nil && a.Logf != nil {
		a.Logf(format, args...)
	}
}

func (a *GoStaticAnalyzer) effectiveTimeout() time.Duration {
	if a != nil && a.Timeout > 0 {
		return a.Timeout
	}
	return config.DefaultAutoReviewStaticAnalysisTimeout
}

func (a *GoStaticAnalyzer) baseEnv() []string {
	if a != nil && a.Env != nil {
		return a.Env
	}
	return os.Environ()
}

// buildGoToolEnv constructs a secret-scrubbed environment allowlist matching
// CLIRunner, preserving only non-credential Go toolchain cache variables and
// forcing GOWORK=off and GIT_TERMINAL_PROMPT=0.
func buildGoToolEnv(baseEnv []string) []string {
	env := BuildSubprocessEnv("", baseEnv, goToolAllowedEnvKeys)
	return setEnvKey(env, "GOWORK", "off")
}

// validateGoSubcommand enforces the hard guard that GoStaticAnalyzer NEVER
// executes `go test` or any subcommand outside compile/vet-only inspection.
func validateGoSubcommand(sub string) error {
	switch strings.ToLower(strings.TrimSpace(sub)) {
	case "vet", "build":
		return nil
	default:
		return fmt.Errorf("autoreview: forbidden go subcommand %q (only \"vet\" and \"build\" are allowed; go test is strictly prohibited)", sub)
	}
}

func skippedGoResult(start time.Time, reason string) StaticAnalyzeResult {
	return StaticAnalyzeResult{
		Analyzer:   goStaticAnalyzerName,
		Language:   "go",
		Skipped:    true,
		SkipReason: strings.TrimSpace(reason),
		DurationMs: time.Since(start).Milliseconds(),
	}
}

// AnalyzeDiff executes read-only, diff-scoped Go static analysis without
// running tests or mutating the repository checkout. It fails open on missing
// toolchains, missing go.mod, timeouts, or cancellation.
func (a *GoStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return skippedGoResult(start, fmt.Sprintf("canceled before start: %v", err)), nil
	}

	timeout := a.effectiveTimeout()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	goBinName := "go"
	if a != nil && strings.TrimSpace(a.GoBin) != "" {
		goBinName = strings.TrimSpace(a.GoBin)
	}
	goBin, err := exec.LookPath(goBinName)
	if err != nil {
		return skippedGoResult(start, fmt.Sprintf("go toolchain not found (%s)", goBinName)), nil
	}

	var staticcheckBin string
	if a == nil || !a.DisableStaticcheck {
		scName := "staticcheck"
		if a != nil && strings.TrimSpace(a.Staticcheck) != "" {
			scName = strings.TrimSpace(a.Staticcheck)
		}
		if resolved, scErr := exec.LookPath(scName); scErr == nil {
			staticcheckBin = resolved
		}
	}

	repoDir := strings.TrimSpace(req.RepoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return skippedGoResult(start, "invalid repo_dir"), nil
	}
	headNorm, err := normalizeCommitSHA("head_sha", req.HeadSHA)
	if err != nil {
		return skippedGoResult(start, err.Error()), nil
	}
	var baseNorm string
	if strings.TrimSpace(req.BaseSHA) != "" {
		if bn, bErr := normalizeCommitSHA("base_sha", req.BaseSHA); bErr == nil && bn != headNorm {
			baseNorm = bn
		}
	}

	changedGoFiles := collectChangedGoFiles(req.ChangedFiles, req.DiffHunks)
	if len(changedGoFiles) == 0 {
		return skippedGoResult(start, "no changed Go files"), nil
	}

	headDir, headCleanup, err := createTempWorktree(runCtx, repoDir, headNorm, "treedb-go-head-*")
	if err != nil {
		return skippedGoResult(start, fmt.Sprintf("prepare head worktree failed: %v", err)), nil
	}
	defer headCleanup()

	modGroups, skippedMods := groupPackagesByModule(headDir, changedGoFiles)
	if len(modGroups) == 0 {
		if skippedMods > 0 {
			return skippedGoResult(start, "no go.mod found for changed Go packages"), nil
		}
		return skippedGoResult(start, "no changed Go packages found at head_sha"), nil
	}

	env := buildGoToolEnv(a.baseEnv())
	var (
		warnings      []string
		headVet       []StaticDiagnostic
		headSC        []StaticDiagnostic
		vetPkgByMod   = make(map[string]map[string]struct{})
		scPkgByMod    = make(map[string]map[string]struct{})
		allDisambig   []StaticDiagnostic
		checkedModCnt int
	)

	if skippedMods > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d changed Go package(s) without go.mod", skippedMods))
	}

	for _, mg := range modGroups {
		if err := runCtx.Err(); err != nil {
			warnings = append(warnings, fmt.Sprintf("timed out/canceled: %v", err))
			break
		}
		checkedModCnt++

		vetDiags, vetErr := runGoVetJSON(runCtx, goBin, env, headDir, mg.modRoot, mg.pkgPatterns)
		if vetErr != nil {
			warnings = append(warnings, fmt.Sprintf("go vet (%s): %v", mg.modRel, vetErr))
		}
		if len(vetDiags) > 0 {
			headVet = append(headVet, vetDiags...)
			recordDiagPackages(vetPkgByMod, mg.modRel, vetDiags)
		}

		if staticcheckBin != "" && runCtx.Err() == nil {
			scDiags, scErr := runStaticcheckJSON(runCtx, staticcheckBin, env, headDir, mg.modRoot, mg.pkgPatterns)
			if scErr != nil {
				warnings = append(warnings, fmt.Sprintf("staticcheck (%s): %v", mg.modRel, scErr))
			} else {
				headSC = append(headSC, scDiags...)
				recordDiagPackages(scPkgByMod, mg.modRel, scDiags)
			}
		}
	}

	// Lazily create the base_sha worktree at most once, ONLY when head_sha
	// emitted at least one diagnostic/event that needs base_sha diffing.
	var (
		baseDir        string
		baseCleanup    func()
		baseCreateErr  error
		baseCreateDone bool
	)
	ensureBaseDir := func() (string, error) {
		if baseCreateDone {
			return baseDir, baseCreateErr
		}
		baseCreateDone = true
		if baseNorm == "" {
			baseCreateErr = errors.New("base_sha unavailable")
			return "", baseCreateErr
		}
		dir, cleanup, bErr := createTempWorktree(runCtx, repoDir, baseNorm, "treedb-go-base-*")
		if bErr != nil {
			baseCreateErr = bErr
			return "", bErr
		}
		baseDir = dir
		baseCleanup = cleanup
		return baseDir, nil
	}
	defer func() {
		if baseCleanup != nil {
			baseCleanup()
		}
	}()

	netNewVet := headVet
	netNewSC := headSC
	if baseNorm != "" && (len(headVet) > 0 || len(headSC) > 0) && runCtx.Err() == nil {
		bDir, bErr := ensureBaseDir()
		if bErr != nil {
			warnings = append(warnings, fmt.Sprintf("base worktree unavailable (diagnostics unfiltered): %v", bErr))
		} else {
			if len(headVet) > 0 && runCtx.Err() == nil {
				var baseVet []StaticDiagnostic
				for modRel, pkgSet := range vetPkgByMod {
					baseModRoot := joinModRoot(bDir, modRel)
					if !fileExists(filepath.Join(baseModRoot, "go.mod")) {
						continue
					}
					pkgs := sortedExistingPkgPatterns(bDir, modRel, pkgSet)
					if len(pkgs) == 0 {
						continue
					}
					diags, vErr := runGoVetJSON(runCtx, goBin, env, bDir, baseModRoot, pkgs)
					if len(diags) > 0 {
						baseVet = append(baseVet, diags...)
					}
					if vErr != nil {
						warnings = append(warnings, fmt.Sprintf("base go vet (%s): %v", modRel, vErr))
					}
				}
				if len(baseVet) > 0 {
					netNewVet = filterNetNewDiagnostics(headVet, baseVet, req.DiffHunks)
				}
			}

			if len(headSC) > 0 && staticcheckBin != "" && runCtx.Err() == nil {
				var baseSC []StaticDiagnostic
				scBaseOK := true
				for modRel, pkgSet := range scPkgByMod {
					baseModRoot := joinModRoot(bDir, modRel)
					if !fileExists(filepath.Join(baseModRoot, "go.mod")) {
						continue
					}
					pkgs := sortedExistingPkgPatterns(bDir, modRel, pkgSet)
					if len(pkgs) == 0 {
						continue
					}
					diags, sErr := runStaticcheckJSON(runCtx, staticcheckBin, env, bDir, baseModRoot, pkgs)
					if sErr != nil {
						warnings = append(warnings, fmt.Sprintf("base staticcheck (%s): %v", modRel, sErr))
						scBaseOK = false
						break
					}
					baseSC = append(baseSC, diags...)
				}
				if scBaseOK {
					netNewSC = filterNetNewDiagnostics(headSC, baseSC, req.DiffHunks)
				}
			}
		}
	}

	// Go -gcflags=-m escape/inlining diff and AST resource-lifecycle/taint checks
	// on modified functions in req.DiffHunks.
	var perfLifecycleDiags []StaticDiagnostic
	if runCtx.Err() == nil {
		plDiags, plWarnings := runGoPerfLifecycleChecks(runCtx, goBin, env, headDir, modGroups, changedGoFiles, req.DiffHunks, baseNorm, ensureBaseDir)
		perfLifecycleDiags = plDiags
		warnings = append(warnings, plWarnings...)
	}

	// Bounded stdlib go/types disambiguator for changed interface methods and
	// changed symbols with > 20 syntax-only callers.
	if runCtx.Err() == nil {
		disambigDiags, dErr := runBoundedGoTypesDisambiguator(runCtx, headDir, modGroups, changedGoFiles, req.DiffHunks)
		if dErr != nil {
			warnings = append(warnings, fmt.Sprintf("go/types disambiguator: %v", dErr))
		} else {
			allDisambig = append(allDisambig, disambigDiags...)
		}
	}

	combined := make([]StaticDiagnostic, 0, len(netNewVet)+len(netNewSC)+len(perfLifecycleDiags)+len(allDisambig))
	for _, d := range netNewVet {
		if req.DiffHunks != nil {
			d.InDiffHunk = IsLineInDiffHunk(req.DiffHunks, d.Path, d.Line)
		}
		combined = append(combined, d)
	}
	for _, d := range netNewSC {
		if req.DiffHunks != nil {
			d.InDiffHunk = IsLineInDiffHunk(req.DiffHunks, d.Path, d.Line)
		}
		combined = append(combined, d)
	}
	for _, d := range perfLifecycleDiags {
		if req.DiffHunks != nil {
			d.InDiffHunk = IsLineInDiffHunk(req.DiffHunks, d.Path, d.Line)
		}
		combined = append(combined, d)
	}
	for _, d := range allDisambig {
		if req.DiffHunks != nil {
			d.InDiffHunk = IsLineInDiffHunk(req.DiffHunks, d.Path, d.Line)
		}
		combined = append(combined, d)
	}
	sortStaticDiagnostics(combined)

	res := StaticAnalyzeResult{
		Analyzer:    goStaticAnalyzerName,
		Language:    "go",
		Diagnostics: combined,
		DurationMs:  time.Since(start).Milliseconds(),
	}
	if len(warnings) > 0 {
		res.SkipReason = strings.Join(warnings, "; ")
		if checkedModCnt == 0 && len(combined) == 0 {
			res.Skipped = true
		}
	}
	return res, nil
}

func collectChangedGoFiles(changedFiles []string, diffHunks map[string][]DiffHunk) []string {
	seen := make(map[string]struct{})
	add := func(raw string) {
		clean, ok := validateCitedPath(raw)
		if !ok {
			return
		}
		if !strings.HasSuffix(strings.ToLower(clean), ".go") {
			return
		}
		seen[clean] = struct{}{}
	}
	if len(changedFiles) > 0 {
		for _, f := range changedFiles {
			add(f)
		}
	} else {
		for f := range diffHunks {
			add(f)
		}
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

type goModuleGroup struct {
	modRel      string // "." for repo root, or slash-separated rel dir
	modRoot     string // absolute path inside worktree
	pkgDirs     []string
	pkgPatterns []string // relative to modRoot (e.g. ".", "./internal/foo")
}

func groupPackagesByModule(worktreeDir string, changedGoFiles []string) ([]goModuleGroup, int) {
	pkgSet := make(map[string]struct{})
	for _, relFile := range changedGoFiles {
		dir := path.Dir(relFile)
		if dir == "" {
			dir = "."
		}
		fullDir := filepath.Join(worktreeDir, filepath.FromSlash(dir))
		if info, err := os.Stat(fullDir); err != nil || !info.IsDir() {
			continue
		}
		pkgSet[dir] = struct{}{}
	}
	if len(pkgSet) == 0 {
		return nil, 0
	}

	dirs := make([]string, 0, len(pkgSet))
	for d := range pkgSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	if len(dirs) > maxGoStaticPackages {
		dirs = dirs[:maxGoStaticPackages]
	}

	byMod := make(map[string]*goModuleGroup)
	skipped := 0
	for _, relPkgDir := range dirs {
		modRel, ok := findEnclosingGoMod(worktreeDir, relPkgDir)
		if !ok {
			skipped++
			continue
		}
		mg, exists := byMod[modRel]
		if !exists {
			mg = &goModuleGroup{
				modRel:  modRel,
				modRoot: joinModRoot(worktreeDir, modRel),
			}
			byMod[modRel] = mg
		}
		mg.pkgDirs = append(mg.pkgDirs, relPkgDir)
		mg.pkgPatterns = append(mg.pkgPatterns, pkgPatternRelativeToMod(modRel, relPkgDir))
	}

	groups := make([]goModuleGroup, 0, len(byMod))
	for _, mg := range byMod {
		sort.Strings(mg.pkgDirs)
		sort.Strings(mg.pkgPatterns)
		groups = append(groups, *mg)
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].modRel < groups[j].modRel
	})
	return groups, skipped
}

func findEnclosingGoMod(worktreeDir, relPkgDir string) (string, bool) {
	cur := relPkgDir
	for {
		modPath := filepath.Join(joinModRoot(worktreeDir, cur), "go.mod")
		if fileExists(modPath) {
			return cur, true
		}
		if cur == "." || cur == "/" || cur == "" {
			return "", false
		}
		next := path.Dir(cur)
		if next == cur {
			return "", false
		}
		cur = next
	}
}

func joinModRoot(worktreeDir, modRel string) string {
	if modRel == "." || modRel == "" {
		return worktreeDir
	}
	return filepath.Join(worktreeDir, filepath.FromSlash(modRel))
}

func pkgPatternRelativeToMod(modRel, relPkgDir string) string {
	if modRel == "." || modRel == "" {
		if relPkgDir == "." {
			return "."
		}
		return "./" + relPkgDir
	}
	if relPkgDir == modRel {
		return "."
	}
	trimmed := strings.TrimPrefix(relPkgDir, modRel+"/")
	if trimmed == "" || trimmed == "." {
		return "."
	}
	return "./" + trimmed
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func createTempWorktree(ctx context.Context, repoDir, sha, prefix string) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", func() {}, err
	}
	parentDir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", func() {}, fmt.Errorf("mkdtemp: %w", err)
	}
	wtDir := filepath.Join(parentDir, "wt")
	cleanup := func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), worktreeCleanupTimeout)
		defer cancel()
		_, _ = runGitCommand(rmCtx, repoDir, "worktree", "remove", "--force", wtDir)
		_ = os.RemoveAll(parentDir)
		_, _ = runGitCommand(rmCtx, repoDir, "worktree", "prune")
	}

	if _, err := runGitCommand(ctx, repoDir, "worktree", "add", "--detach", wtDir, sha); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return wtDir, cleanup, nil
}

func runGoVetJSON(ctx context.Context, goBin string, env []string, worktreeRoot, modRoot string, pkgPatterns []string) ([]StaticDiagnostic, error) {
	if err := validateGoSubcommand("vet"); err != nil {
		return nil, err
	}
	args := make([]string, 0, len(pkgPatterns)+2)
	args = append(args, "vet", "-json")
	args = append(args, pkgPatterns...)

	cmd := exec.CommandContext(ctx, goBin, args...)
	cmd.Dir = modRoot
	cmd.Env = env
	configureProcessGroup(cmd)

	stdout := &limitedBuffer{limit: maxGoStaticOutputBytes}
	stderr := &limitedBuffer{limit: maxGoStaticOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// `go vet -json` writes concatenated JSON objects to stderr (and/or stdout in older setups),
	// and may also emit plaintext compile errors for broken packages in the same batch.
	combined := stderr.String()
	if strings.TrimSpace(combined) == "" {
		combined = stdout.String()
	}
	diags, parsedObjs := parseGoVetJSONStream(combined, worktreeRoot)
	nonJSON := strings.TrimSpace(stripJSONObjects(combined))
	if parsedObjs > 0 {
		if runErr != nil && nonJSON != "" {
			if len(nonJSON) > 512 {
				nonJSON = nonJSON[:512]
			}
			return diags, fmt.Errorf("%w: %s", runErr, nonJSON)
		}
		return diags, nil
	}
	if runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if len(msg) > 512 {
			msg = msg[:512]
		}
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", runErr, msg)
		}
		return nil, runErr
	}
	return nil, nil
}

// stripJSONObjects removes top-level `{...}` JSON objects from mixed `go vet -json`
// output so plaintext compilation errors emitted alongside valid JSON remain visible.
func stripJSONObjects(raw string) string {
	var b strings.Builder
	depth := 0
	inStr := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if depth > 0 {
			if inStr {
				if escaped {
					escaped = false
				} else if ch == '\\' {
					escaped = true
				} else if ch == '"' {
					inStr = false
				}
			} else if ch == '"' {
				inStr = true
			} else if ch == '{' {
				depth++
			} else if ch == '}' {
				depth--
			}
			continue
		}
		if ch == '{' {
			depth = 1
			inStr = false
			escaped = false
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// parseGoVetJSONStream splits concatenated pretty-printed JSON objects emitted
// by `go vet -json` and decodes them exclusively via internal/jsoncodec +
// github.com/buger/jsonparser (zero encoding/json imports).
func parseGoVetJSONStream(raw, worktreeRoot string) ([]StaticDiagnostic, int) {
	var (
		diags      []StaticDiagnostic
		parsedObjs int
		scratch    []byte
	)
	for _, objBytes := range splitTopLevelJSONObjects([]byte(raw)) {
		if len(objBytes) == 0 {
			continue
		}
		parsedAny := false
		err := jsoncodec.DecodeObject(objBytes, func(_ []byte, pkgVal []byte, pkgDT jsonparser.ValueType) error {
			if pkgDT != jsonparser.Object {
				return nil
			}
			parsedAny = true
			return jsoncodec.DecodeObject(pkgVal, func(analyzerKey, analyzerVal []byte, analyzerDT jsonparser.ValueType) error {
				if analyzerDT != jsonparser.Array {
					return nil
				}
				rule := strings.TrimSpace(string(analyzerKey))
				return jsoncodec.DecodeArray(analyzerVal, func(itemVal []byte, itemDT jsonparser.ValueType) error {
					if itemDT != jsonparser.Object {
						return nil
					}
					var posn, msg string
					if dErr := jsoncodec.DecodeObject(itemVal, func(k, v []byte, dt jsonparser.ValueType) error {
						var fErr error
						switch string(k) {
						case "posn":
							posn, fErr = jsoncodec.String(v, dt, &scratch)
						case "message":
							msg, fErr = jsoncodec.String(v, dt, &scratch)
						}
						return fErr
					}); dErr != nil {
						return dErr
					}
					relPath, line := parseToolPosition(posn, worktreeRoot)
					msg = strings.TrimSpace(msg)
					if relPath == "" || msg == "" {
						return nil
					}
					diags = append(diags, StaticDiagnostic{
						Analyzer: "go-vet",
						Path:     relPath,
						Line:     line,
						Severity: "medium",
						Category: "bug",
						Rule:     rule,
						Title:    fmt.Sprintf("go vet (%s)", rule),
						Message:  msg,
					})
					return nil
				})
			})
		})
		if err == nil && parsedAny {
			parsedObjs++
		}
	}
	return diags, parsedObjs
}

// splitTopLevelJSONObjects extracts consecutive top-level `{ ... }` JSON
// objects while skipping any leading non-JSON lines (such as `# pkg` headers).
func splitTopLevelJSONObjects(data []byte) [][]byte {
	var objs [][]byte
	i := 0
	for i < len(data) {
		start := bytes.IndexByte(data[i:], '{')
		if start < 0 {
			break
		}
		start += i
		depth := 0
		inStr := false
		escaped := false
		end := -1
		for j := start; j < len(data); j++ {
			c := data[j]
			if inStr {
				if escaped {
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
					continue
				}
				if c == '"' {
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					end = j + 1
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			break
		}
		objs = append(objs, data[start:end])
		i = end
	}
	return objs
}

func runStaticcheckJSON(ctx context.Context, staticcheckBin string, env []string, worktreeRoot, modRoot string, pkgPatterns []string) ([]StaticDiagnostic, error) {
	args := make([]string, 0, len(pkgPatterns)+2)
	args = append(args, "-f", "json")
	args = append(args, pkgPatterns...)

	cmd := exec.CommandContext(ctx, staticcheckBin, args...)
	cmd.Dir = modRoot
	cmd.Env = env
	configureProcessGroup(cmd)

	stdout := &limitedBuffer{limit: maxGoStaticOutputBytes}
	stderr := &limitedBuffer{limit: maxGoStaticStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	diags, parsedLines := parseStaticcheckNDJSON(stdout.String(), worktreeRoot)
	if parsedLines > 0 {
		return diags, nil
	}
	if runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 512 {
			msg = msg[:512]
		}
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", runErr, msg)
		}
		return nil, runErr
	}
	return nil, nil
}

func parseStaticcheckNDJSON(raw, worktreeRoot string) ([]StaticDiagnostic, int) {
	var (
		diags       []StaticDiagnostic
		parsedLines int
		scratch     []byte
	)
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "{") {
			continue
		}
		var (
			code     string
			severity string
			message  string
			filePath string
			lineNo   int
			endLine  int
		)
		err := jsoncodec.DecodeObject([]byte(trimmed), func(k, v []byte, dt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "code":
				code, fErr = jsoncodec.String(v, dt, &scratch)
			case "severity":
				severity, fErr = jsoncodec.String(v, dt, &scratch)
			case "message":
				message, fErr = jsoncodec.String(v, dt, &scratch)
			case "location":
				if dt == jsonparser.Object {
					fErr = jsoncodec.DecodeObject(v, func(lk, lv []byte, ldt jsonparser.ValueType) error {
						switch string(lk) {
						case "file":
							filePath, fErr = jsoncodec.String(lv, ldt, &scratch)
						case "line":
							lineNo, fErr = jsoncodec.Int(lv, ldt)
						}
						return fErr
					})
				}
			case "end":
				if dt == jsonparser.Object {
					fErr = jsoncodec.DecodeObject(v, func(ek, ev []byte, edt jsonparser.ValueType) error {
						if string(ek) == "line" {
							endLine, fErr = jsoncodec.Int(ev, edt)
						}
						return fErr
					})
				}
			}
			return fErr
		})
		if err != nil {
			continue
		}
		parsedLines++
		relPath := relWorktreePath(filePath, worktreeRoot)
		message = strings.TrimSpace(message)
		if relPath == "" || message == "" {
			continue
		}
		normSev := "medium"
		if strings.EqualFold(severity, "error") {
			normSev = "high"
		}
		if endLine < lineNo {
			endLine = 0
		}
		diags = append(diags, StaticDiagnostic{
			Analyzer: "staticcheck",
			Path:     relPath,
			Line:     lineNo,
			EndLine:  endLine,
			Severity: normSev,
			Category: "bug",
			Rule:     strings.TrimSpace(code),
			Title:    fmt.Sprintf("staticcheck (%s)", strings.TrimSpace(code)),
			Message:  message,
		})
	}
	return diags, parsedLines
}

func parseToolPosition(posn, worktreeRoot string) (string, int) {
	posn = strings.TrimSpace(posn)
	if posn == "" {
		return "", 0
	}
	// Format: /abs/path/file.go:line:col or /abs/path/file.go:line
	filePart := posn
	lineNo := 0
	parts := strings.Split(posn, ":")
	if len(parts) >= 3 {
		if l, err := strconvAtoiPos(parts[len(parts)-2]); err == nil {
			lineNo = l
			filePart = strings.Join(parts[:len(parts)-2], ":")
		}
	} else if len(parts) == 2 {
		if l, err := strconvAtoiPos(parts[1]); err == nil {
			lineNo = l
			filePart = parts[0]
		}
	}
	return relWorktreePath(filePart, worktreeRoot), lineNo
}

func strconvAtoiPos(s string) (int, error) {
	var n int
	if s == "" {
		return 0, errors.New("empty")
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, errors.New("not digits")
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

func relWorktreePath(filePath, worktreeRoot string) string {
	p := strings.TrimSpace(filePath)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) && worktreeRoot != "" {
		rel, err := filepath.Rel(worktreeRoot, p)
		if err == nil {
			if clean, ok := validateCitedPath(filepath.ToSlash(rel)); ok {
				return clean
			}
		}
		// Fallback for symlinked TMPDIR (e.g. macOS /var/folders -> /private/var/folders).
		if resolvedRoot, rErr := filepath.EvalSymlinks(worktreeRoot); rErr == nil {
			if resolvedFile, fErr := filepath.EvalSymlinks(p); fErr == nil {
				if rRel, relErr := filepath.Rel(resolvedRoot, resolvedFile); relErr == nil {
					if clean, ok := validateCitedPath(filepath.ToSlash(rRel)); ok {
						return clean
					}
				}
			}
		}
		return ""
	}
	clean, ok := validateCitedPath(filepath.ToSlash(p))
	if !ok {
		return ""
	}
	return clean
}

func recordDiagPackages(dst map[string]map[string]struct{}, modRel string, diags []StaticDiagnostic) {
	for _, d := range diags {
		if d.Path == "" {
			continue
		}
		pkgDir := path.Dir(d.Path)
		if pkgDir == "" {
			pkgDir = "."
		}
		set, ok := dst[modRel]
		if !ok {
			set = make(map[string]struct{})
			dst[modRel] = set
		}
		set[pkgDir] = struct{}{}
	}
}

func sortedExistingPkgPatterns(worktreeDir, modRel string, relPkgDirs map[string]struct{}) []string {
	var patterns []string
	for d := range relPkgDirs {
		full := joinModRoot(worktreeDir, d)
		if info, err := os.Stat(full); err == nil && info.IsDir() {
			patterns = append(patterns, pkgPatternRelativeToMod(modRel, d))
		}
	}
	sort.Strings(patterns)
	return patterns
}

type diagFingerprint struct {
	analyzer string
	rule     string
	path     string
	message  string
}

func fingerprintDiagnostic(d StaticDiagnostic) diagFingerprint {
	return diagFingerprint{
		analyzer: d.Analyzer,
		rule:     d.Rule,
		path:     d.Path,
		message:  strings.TrimSpace(d.Message),
	}
}

// filterNetNewDiagnostics subtracts pre-existing base_sha diagnostics from
// head_sha diagnostics using line-shift-tolerant multiset counting, preferring
// findings inside DiffHunks when duplicates exist.
func filterNetNewDiagnostics(headDiags, baseDiags []StaticDiagnostic, hunks map[string][]DiffHunk) []StaticDiagnostic {
	if len(headDiags) == 0 || len(baseDiags) == 0 {
		return headDiags
	}
	baseCounts := make(map[diagFingerprint]int, len(baseDiags))
	for _, d := range baseDiags {
		baseCounts[fingerprintDiagnostic(d)]++
	}

	// Sort copy so in-hunk duplicates survive suppression ahead of untouched duplicates.
	type indexedDiag struct {
		diag   StaticDiagnostic
		inHunk bool
	}
	grouped := make(map[diagFingerprint][]indexedDiag)
	var order []diagFingerprint
	for _, d := range headDiags {
		fp := fingerprintDiagnostic(d)
		if _, exists := grouped[fp]; !exists {
			order = append(order, fp)
		}
		inHunk := hunks != nil && IsLineInDiffHunk(hunks, d.Path, d.Line)
		grouped[fp] = append(grouped[fp], indexedDiag{diag: d, inHunk: inHunk})
	}

	var out []StaticDiagnostic
	for _, fp := range order {
		items := grouped[fp]
		sup := baseCounts[fp]
		if sup >= len(items) {
			continue
		}
		if sup > 0 {
			// Drop non-hunk duplicates first so net-new in-hunk duplicates are preserved.
			sort.SliceStable(items, func(i, j int) bool {
				return !items[i].inHunk && items[j].inHunk
			})
			items = items[sup:]
		}
		for _, it := range items {
			out = append(out, it.diag)
		}
	}
	return out
}

func staticDiagPriority(d StaticDiagnostic) int {
	switch strings.ToLower(strings.TrimSpace(d.Severity)) {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	case "info":
		return 5
	}
	if strings.EqualFold(strings.TrimSpace(d.Category), "context") {
		return 5
	}
	return 4
}

func sortStaticDiagnostics(diags []StaticDiagnostic) {
	slices.SortFunc(diags, func(a, b StaticDiagnostic) int {
		if pa, pb := staticDiagPriority(a), staticDiagPriority(b); pa != pb {
			return pa - pb
		}
		if c := strings.Compare(a.Analyzer, b.Analyzer); c != 0 {
			return c
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		if c := strings.Compare(a.Rule, b.Rule); c != 0 {
			return c
		}
		return strings.Compare(a.Message, b.Message)
	})
}

type localFallbackImporter struct {
	byPath   map[string]*types.Package
	fallback types.Importer
}

func (i *localFallbackImporter) Import(importPath string) (*types.Package, error) {
	if pkg, ok := i.byPath[importPath]; ok {
		return pkg, nil
	}
	if i.fallback != nil {
		return i.fallback.Import(importPath)
	}
	return nil, fmt.Errorf("importer unavailable for %s", importPath)
}

type parsedPkgInfo struct {
	relDir string
	files  []*ast.File
	paths  []string
	pkg    *types.Package
	info   *types.Info
}

// runBoundedGoTypesDisambiguator uses pure stdlib go/parser + go/types +
// go/importer (zero new go.mod deps) strictly on changed Go packages to resolve:
//  1. Concrete implementations of changed Go interfaces/methods.
//  2. Resolved receiver/signature context for changed symbols with >20 syntax-only callers.
func runBoundedGoTypesDisambiguator(
	ctx context.Context,
	worktreeDir string,
	modGroups []goModuleGroup,
	changedGoFiles []string,
	diffHunks map[string][]DiffHunk,
) ([]StaticDiagnostic, error) {
	changedSet := make(map[string]struct{}, len(changedGoFiles))
	for _, f := range changedGoFiles {
		changedSet[f] = struct{}{}
	}

	fset := token.NewFileSet()
	imp := &localFallbackImporter{
		byPath:   make(map[string]*types.Package),
		fallback: importer.Default(),
	}

	var (
		parsedPkgs []*parsedPkgInfo
		callCounts = make(map[string]int)
		pkgCount   int
	)

	for _, mg := range modGroups {
		modPath := readGoModModulePath(filepath.Join(mg.modRoot, "go.mod"))
		for _, relDir := range mg.pkgDirs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if pkgCount >= maxGoTypesPackages {
				break
			}
			pkgCount++

			absDir := joinModRoot(worktreeDir, relDir)
			entries, err := os.ReadDir(absDir)
			if err != nil {
				continue
			}

			var (
				files   []*ast.File
				relList []string
				pkgName string
			)
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				name := ent.Name()
				if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
					continue
				}
				if match, mErr := build.Default.MatchFile(absDir, name); mErr != nil || !match {
					continue
				}
				full := filepath.Join(absDir, name)
				af, pErr := parser.ParseFile(fset, full, nil, 0)
				if pErr != nil {
					continue
				}
				if pkgName == "" {
					pkgName = af.Name.Name
				} else if af.Name.Name != pkgName {
					continue
				}
				files = append(files, af)
				relList = append(relList, relWorktreePath(full, worktreeDir))

				ast.Inspect(af, func(n ast.Node) bool {
					ce, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					switch fun := ce.Fun.(type) {
					case *ast.Ident:
						callCounts[fun.Name]++
					case *ast.SelectorExpr:
						callCounts[fun.Sel.Name]++
					}
					return true
				})
			}
			if len(files) == 0 {
				continue
			}

			info := &types.Info{
				Defs: make(map[*ast.Ident]types.Object),
			}
			tcfg := types.Config{
				Importer: imp,
				Error:    func(error) {}, // soft-ignore missing third-party imports
			}
			impPath := canonicalGoImportPath(modPath, mg.modRel, relDir)
			tpkg, _ := tcfg.Check(impPath, fset, files, info)
			if tpkg != nil {
				imp.byPath[impPath] = tpkg
				if impPath != relDir {
					imp.byPath[relDir] = tpkg
				}
			}
			parsedPkgs = append(parsedPkgs, &parsedPkgInfo{
				relDir: relDir,
				files:  files,
				paths:  relList,
				pkg:    tpkg,
				info:   info,
			})
		}
	}

	if len(parsedPkgs) == 0 {
		return nil, nil
	}

	// Collect concrete named types across checked packages.
	var namedTypes []*types.Named
	for _, pp := range parsedPkgs {
		if pp.pkg == nil {
			continue
		}
		scope := pp.pkg.Scope()
		for _, name := range scope.Names() {
			obj := scope.Lookup(name)
			tn, ok := obj.(*types.TypeName)
			if !ok {
				continue
			}
			named, ok := tn.Type().(*types.Named)
			if !ok {
				continue
			}
			if _, isIface := named.Underlying().(*types.Interface); isIface {
				continue
			}
			namedTypes = append(namedTypes, named)
		}
	}

	lineChanged := func(relPath string, startLine, endLine int) bool {
		if _, ok := changedSet[relPath]; !ok {
			return false
		}
		if diffHunks == nil {
			return true
		}
		for ln := startLine; ln <= endLine; ln++ {
			if IsLineInDiffHunk(diffHunks, relPath, ln) {
				return true
			}
		}
		return false
	}

	var diags []StaticDiagnostic
	for _, pp := range parsedPkgs {
		if pp.pkg == nil {
			continue
		}
		for i, af := range pp.files {
			relPath := pp.paths[i]
			if _, isChanged := changedSet[relPath]; !isChanged {
				continue
			}
			for _, decl := range af.Decls {
				switch d := decl.(type) {
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok {
							continue
						}
						it, ok := ts.Type.(*ast.InterfaceType)
						if !ok {
							continue
						}
						startLine := fset.Position(ts.Pos()).Line
						endLine := fset.Position(it.End()).Line
						if !lineChanged(relPath, startLine, endLine) {
							continue
						}
						obj := pp.info.Defs[ts.Name]
						if obj == nil {
							continue
						}
						iface, ok := obj.Type().Underlying().(*types.Interface)
						if !ok || iface.NumMethods() == 0 || interfaceHasInvalidType(iface) {
							continue
						}
						impls := findInterfaceImplementations(iface, namedTypes)
						sort.Strings(impls)
						msg := formatInterfaceImplMessage(ts.Name.Name, impls)
						diags = append(diags, StaticDiagnostic{
							Analyzer:   "go-types",
							Path:       relPath,
							Line:       startLine,
							EndLine:    endLine,
							Severity:   "info",
							Category:   "context",
							Rule:       "interface-impl",
							Title:      fmt.Sprintf("Interface %s implementations (%d)", ts.Name.Name, len(impls)),
							Message:    msg,
							InDiffHunk: diffHunks != nil && IsLineInDiffHunk(diffHunks, relPath, startLine),
						})
					}

				case *ast.FuncDecl:
					if d.Name == nil {
						continue
					}
					sym := d.Name.Name
					callCount := callCounts[sym]
					if callCount <= goTypesHighFanoutMinCalls {
						continue
					}
					startLine := fset.Position(d.Pos()).Line
					endLine := fset.Position(d.End()).Line
					if !lineChanged(relPath, startLine, endLine) {
						continue
					}
					sigText := sym
					if obj := pp.info.Defs[d.Name]; obj != nil {
						sigText = obj.String()
					}
					diags = append(diags, StaticDiagnostic{
						Analyzer:   "go-types",
						Path:       relPath,
						Line:       startLine,
						EndLine:    endLine,
						Severity:   "info",
						Category:   "context",
						Rule:       "high-fanout-symbol",
						Title:      fmt.Sprintf("High-fanout symbol %s (%d syntax callers)", sym, callCount),
						Message:    fmt.Sprintf("Resolved via go/types: %s (%d syntax-only call sites in changed packages).", sigText, callCount),
						InDiffHunk: diffHunks != nil && IsLineInDiffHunk(diffHunks, relPath, startLine),
					})
				}
			}
		}
	}

	return diags, nil
}

func readGoModModulePath(goModFile string) string {
	data, err := os.ReadFile(goModFile)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "module ") {
			rest := strings.TrimSpace(strings.TrimPrefix(trim, "module "))
			if idx := strings.Index(rest, "//"); idx >= 0 {
				rest = strings.TrimSpace(rest[:idx])
			}
			return strings.Trim(rest, `"`)
		}
	}
	return ""
}

func canonicalGoImportPath(modPath, modDir, relDir string) string {
	if modPath == "" {
		return relDir
	}
	sub := relDir
	if modDir != "" && modDir != "." {
		sub = strings.TrimPrefix(relDir, modDir)
		sub = strings.TrimPrefix(sub, "/")
	}
	if sub == "" || sub == "." {
		return modPath
	}
	return modPath + "/" + sub
}

func interfaceHasInvalidType(iface *types.Interface) bool {
	if iface == nil {
		return true
	}
	for i := 0; i < iface.NumMethods(); i++ {
		if signatureHasInvalidType(iface.Method(i).Type()) {
			return true
		}
	}
	return false
}

func signatureHasInvalidType(t types.Type) bool {
	if t == nil {
		return true
	}
	if b, ok := t.(*types.Basic); ok && b.Kind() == types.Invalid {
		return true
	}
	switch v := t.(type) {
	case *types.Signature:
		for _, tuple := range []*types.Tuple{v.Params(), v.Results()} {
			if tuple == nil {
				continue
			}
			for i := 0; i < tuple.Len(); i++ {
				if signatureHasInvalidType(tuple.At(i).Type()) {
					return true
				}
			}
		}
	case *types.Pointer:
		return signatureHasInvalidType(v.Elem())
	case *types.Slice:
		return signatureHasInvalidType(v.Elem())
	case *types.Array:
		return signatureHasInvalidType(v.Elem())
	case *types.Map:
		return signatureHasInvalidType(v.Key()) || signatureHasInvalidType(v.Elem())
	case *types.Chan:
		return signatureHasInvalidType(v.Elem())
	}
	return false
}

func findInterfaceImplementations(iface *types.Interface, namedTypes []*types.Named) []string {
	var impls []string
	seen := make(map[string]struct{})
	for _, named := range namedTypes {
		name := named.Obj().Name()
		if named.Obj().Pkg() != nil {
			name = named.Obj().Pkg().Name() + "." + name
		}
		var label string
		switch {
		case types.Implements(named, iface):
			label = name
		case types.Implements(types.NewPointer(named), iface):
			label = "*" + name
		default:
			continue
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		impls = append(impls, label)
	}
	return impls
}

func formatInterfaceImplMessage(ifaceName string, impls []string) string {
	if len(impls) == 0 {
		return fmt.Sprintf("No concrete implementations of interface %s found in changed packages.", ifaceName)
	}
	shown := impls
	suffix := ""
	if len(impls) > goTypesMaxListedImpls {
		shown = impls[:goTypesMaxListedImpls]
		suffix = fmt.Sprintf(" (+%d more)", len(impls)-goTypesMaxListedImpls)
	}
	return fmt.Sprintf("Concrete implementations of %s in changed packages: %s%s.", ifaceName, strings.Join(shown, ", "), suffix)
}
