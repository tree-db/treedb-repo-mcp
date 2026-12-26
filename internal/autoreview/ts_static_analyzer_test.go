package autoreview

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestTSStaticAnalyzer_NetNewOxlintDiagnosticsAndReadOnlyGuards(t *testing.T) {
	if err := validateOxlintArgs([]string{"--config", "/tmp/trusted.json", "--disable-nested-config", "--format", "json", "--", "src/app.ts"}, "/tmp/trusted.json"); err != nil {
		t.Fatalf("expected read-only oxlint args allowed, got %v", err)
	}
	for _, bad := range [][]string{{"--fix", "a.ts"}, {"--fix-suggestions", "a.ts"}, {"--fix-dangerously", "a.ts"}, {"--config", "bad.json", "a.ts"}, {"-c", "bad.json", "a.ts"}} {
		if err := validateOxlintArgs(bad, "/tmp/trusted.json"); err == nil {
			t.Fatalf("expected mutating/untrusted-config args %v to be rejected", bad)
		}
	}

	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		out, err := runGitCommand(context.Background(), repoDir, args...)
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")

	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repoDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Base commit: has pre-existing no-unused-vars on line 1.
	writeFile("src/app.ts", "const unused = 1;\nexport function ok() { return 1; }\n")
	writeFile("src/legacy.js", "export const legacy = 1;\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	// Head commit: keeps pre-existing warning on line 1, adds net-new no-eval security finding on line 4.
	writeFile("src/app.ts", "const unused = 1;\nexport function ok() { return 1; }\nexport function bad(x: string) {\n  return eval(x);\n}\n")
	writeFile("src/legacy.js", "export const legacy = 2;\n")
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	argsLog := filepath.Join(tmp, "oxlint_args.log")
	envLog := filepath.Join(tmp, "oxlint_env.log")
	fakeOxlint := filepath.Join(tmp, "fake-oxlint")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
echo "GITHUB_TOKEN=${GITHUB_TOKEN:-<unset>}" > %q
PWD_DIR="$(pwd)"
if grep -q "eval(x)" "$PWD_DIR/src/app.ts" 2>/dev/null; then
  printf '{"diagnostics":[{"code":"eslint(no-unused-vars)","severity":"warning","message":"unused is declared but never read","filename":"src/app.ts","labels":[{"span":{"line":1,"column":7}}]},{"code":"eslint(no-eval)","severity":"warning","message":"eval can be harmful","help":"avoid eval","filename":"src/app.ts","labels":[{"span":{"line":4,"column":10}}]}]}\n'
  exit 1
else
  printf '{"diagnostics":[{"code":"eslint(no-unused-vars)","severity":"warning","message":"unused is declared but never read","filename":"src/app.ts","labels":[{"span":{"line":1,"column":7}}]}]}\n'
  exit 1
fi
`, argsLog, envLog)
	if err := os.WriteFile(fakeOxlint, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	analyzer := &TSStaticAnalyzer{
		Timeout:   30 * time.Second,
		OxlintBin: fakeOxlint,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"GITHUB_TOKEN=ghp_secret_must_be_scrubbed",
		},
	}
	if analyzer.Name() != "ts-static" {
		t.Fatalf("Name() = %q, want ts-static", analyzer.Name())
	}
	if got := analyzer.Languages(); !slices.Equal(got, []string{"typescript", "javascript"}) {
		t.Fatalf("Languages() = %v, want [typescript javascript]", got)
	}

	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Repo:         "tree-db/demo",
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "typescript",
		ChangedFiles: []string{"src/app.ts", "src/legacy.js"},
		DiffHunks: map[string][]DiffHunk{
			"src/app.ts":    {{NewStart: 3, NewCount: 3}},
			"src/legacy.js": {{NewStart: 1, NewCount: 1}},
		},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff: %v", err)
	}
	if res.Skipped {
		t.Fatalf("expected non-skipped result, got skip=%q", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 {
		t.Fatalf("expected 1 net-new diagnostic (no-eval), got %+v", res.Diagnostics)
	}
	d := res.Diagnostics[0]
	if d.Path != "src/app.ts" || d.Line != 4 || d.Rule != "oxlint/eslint(no-eval)" || d.Category != "security" || !d.InDiffHunk {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}

	// Verify args only passed TS files (not legacy.js) and never passed --fix.
	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	argsStr := string(argsBytes)
	if !strings.Contains(argsStr, "--disable-nested-config") || !strings.Contains(argsStr, "--config ") {
		t.Fatalf("oxlint must pass trusted --config and --disable-nested-config, got %q", argsStr)
	}
	if strings.Contains(argsStr, "--fix") {
		t.Fatalf("oxlint must never receive --fix, got %q", argsStr)
	}
	if strings.Contains(argsStr, "legacy.js") {
		t.Fatalf("typescript pass must not lint legacy.js, got %q", argsStr)
	}
	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatalf("read env log: %v", err)
	}
	if !strings.Contains(string(envBytes), "GITHUB_TOKEN=<unset>") {
		t.Fatalf("expected GITHUB_TOKEN scrubbed, got %q", string(envBytes))
	}
}

func TestTSStaticAnalyzer_MissingOxlintSkipsAndManagerRegistersIt(t *testing.T) {
	analyzer := &TSStaticAnalyzer{
		OxlintBin: filepath.Join(t.TempDir(), "does-not-exist-oxlint"),
	}
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      t.TempDir(),
		HeadSHA:      strings.Repeat("a", 40),
		Language:     "typescript",
		ChangedFiles: []string{"src/app.ts"},
	})
	if err != nil {
		t.Fatalf("expected nil error on missing oxlint, got %v", err)
	}
	if !res.Skipped || !strings.Contains(res.SkipReason, "oxlint not found") {
		t.Fatalf("expected graceful skip, got %+v", res)
	}

	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer st.Close()
	cfg := config.AutoReviewConfig{
		Enabled:               true,
		Mode:                  config.AutoReviewModeDryRun,
		Allowlist:             []string{"tree-db/demo"},
		StaticAnalysisEnabled: true,
	}
	mgr, err := NewManager(ManagerConfig{
		Store:           st,
		Config:          cfg,
		RepoDirResolver: func(context.Context, string) (string, error) { return "", nil },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	for _, lang := range []string{"typescript", "javascript"} {
		found := false
		for _, a := range mgr.staticAnalyzers.LookupByLanguage(lang) {
			if a.Name() == tsStaticAnalyzerName {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected Manager to register %q for %s", tsStaticAnalyzerName, lang)
		}
	}
}

func TestParseOxlintJSONOutput_OffsetFallbackAndArrayRoot(t *testing.T) {
	dir := t.TempDir()
	src := "const a = 1;\nconst b = 2;\nconst c = eval('x');\n"
	if err := os.WriteFile(filepath.Join(dir, "app.js"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	offset := strings.Index(src, "eval")
	raw := fmt.Sprintf(`[{"code":"eslint(no-eval)","severity":"error","message":"no eval","filename":"app.js","labels":[{"span":{"offset":%d,"length":4}}]}]`, offset)
	diags, err := parseOxlintJSONOutput([]byte(raw), dir)
	if err != nil {
		t.Fatalf("parseOxlintJSONOutput: %v", err)
	}
	if len(diags) != 1 || diags[0].Line != 3 || diags[0].Category != "security" {
		t.Fatalf("expected line=3 security diag from offset fallback, got %+v", diags)
	}
}

func TestTSStaticAnalyzer_RejectsEscapingSymlinksAndFailsClosedOnBaseError(t *testing.T) {
	tmp := t.TempDir()
	outsideFile := filepath.Join(tmp, "outside_secret.ts")
	if err := os.WriteFile(outsideFile, []byte("export const SECRET = 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(wtDir, "escape.ts")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "safe.ts"), []byte("export const ok = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	filtered := filterExistingWorktreeFiles(wtDir, []string{"escape.ts", "safe.ts"})
	if !slices.Equal(filtered, []string{"safe.ts"}) {
		t.Fatalf("expected escaping symlink excluded, got %v", filtered)
	}
	// lineNumberFromOffset must also refuse escaping symlinks cleanly.
	if got := lineNumberFromOffset(wtDir, "escape.ts", 10, map[string][]byte{}); got != 1 {
		t.Fatalf("expected escaping symlink offset lookup to return 1, got %d", got)
	}

	// Fail-closed when baseline comparison fails on base_sha.
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		out, err := runGitCommand(context.Background(), repoDir, args...)
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repoDir, "a.ts"), []byte("export const v = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "a.ts"), []byte("export const v = 2;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	fakeOxlint := filepath.Join(tmp, "fake-oxlint-base-fail")
	script := `#!/bin/sh
if grep -q "v = 2" a.ts 2>/dev/null; then
  printf '{"diagnostics":[{"code":"eslint(no-eval)","severity":"error","message":"bad","filename":"a.ts","labels":[{"span":{"line":1,"column":1}}]}]}\n'
  exit 1
fi
echo "base lint failed" >&2
exit 2
`
	if err := os.WriteFile(fakeOxlint, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	analyzer := &TSStaticAnalyzer{Timeout: 30 * time.Second, OxlintBin: fakeOxlint}
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Repo:         "tree-db/demo",
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "typescript",
		ChangedFiles: []string{"a.ts"},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff: %v", err)
	}
	if !res.Skipped || len(res.Diagnostics) != 0 {
		t.Fatalf("expected fail-closed Skipped=true with 0 diagnostics on base error, got %+v", res)
	}

	// Invalid non-empty base_sha must fail closed instead of silently skipping baseline.
	badBaseRes, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Repo:         "tree-db/demo",
		RepoDir:      repoDir,
		BaseSHA:      "not-a-valid-sha!!",
		HeadSHA:      headSHA,
		Language:     "typescript",
		ChangedFiles: []string{"a.ts"},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff(bad base): %v", err)
	}
	if !badBaseRes.Skipped || len(badBaseRes.Diagnostics) != 0 {
		t.Fatalf("expected fail-closed skip on invalid BaseSHA, got %+v", badBaseRes)
	}

	// Out-of-scope diagnostics for files not in the invoked list must be filtered out.
	outOfScope := `{"diagnostics":[{"code":"eslint(no-eval)","severity":"error","message":"bad","filename":"other.js","labels":[{"span":{"line":1}}]},{"code":"eslint(no-eval)","severity":"error","message":"bad","filename":"a.ts","labels":[{"span":{"line":1}}]}]}`
	filteredDiags, _, err := parseOxlintJSONOutputWithAllowlist([]byte(outOfScope), repoDir, map[string]struct{}{"a.ts": {}})
	if err != nil || len(filteredDiags) != 1 || filteredDiags[0].Path != "a.ts" {
		t.Fatalf("expected only a.ts diagnostic after allowlist filter, got %+v err=%v", filteredDiags, err)
	}
}
