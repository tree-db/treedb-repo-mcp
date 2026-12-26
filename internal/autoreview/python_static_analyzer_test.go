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

func TestPythonStaticAnalyzer_NetNewRuffDiagnosticsAndReadOnlyGuards(t *testing.T) {
	if err := validateRuffSubcommand("check"); err != nil {
		t.Fatalf("expected check subcommand allowed, got %v", err)
	}
	for _, bad := range []string{"format", "fix", "server", ""} {
		if err := validateRuffSubcommand(bad); err == nil {
			t.Fatalf("expected subcommand %q to be rejected", bad)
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

	// Base commit: has pre-existing F401 unused import on line 1.
	writeFile("pkg/app.py", "import os\n\ndef ok():\n    return 1\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	// Head commit: retains pre-existing F401 on line 1, adds net-new F821 undefined name on line 5.
	writeFile("pkg/app.py", "import os\n\ndef ok():\n    return 1\n\ndef broken():\n    return undefined_var\n")
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	// Fake ruff binary that records args + scrubbed env and returns realistic Ruff JSON.
	argsLog := filepath.Join(tmp, "ruff_args.log")
	envLog := filepath.Join(tmp, "ruff_env.log")
	fakeRuff := filepath.Join(tmp, "fake-ruff")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
echo "GITHUB_TOKEN=${GITHUB_TOKEN:-<unset>}" > %q
PWD_DIR="$(pwd)"
if grep -q "undefined_var" "$PWD_DIR/pkg/app.py" 2>/dev/null; then
  printf '[{"code":"F401","filename":"%%s/pkg/app.py","message":"os imported but unused","location":{"row":1,"column":8},"end_location":{"row":1,"column":10}},{"code":"F821","filename":"%%s/pkg/app.py","message":"Undefined name undefined_var","location":{"row":7,"column":12},"end_location":{"row":7,"column":25}}]\n' "$PWD_DIR" "$PWD_DIR"
  exit 1
else
  printf '[{"code":"F401","filename":"%%s/pkg/app.py","message":"os imported but unused","location":{"row":1,"column":8},"end_location":{"row":1,"column":10}}]\n' "$PWD_DIR"
  exit 1
fi
`, argsLog, envLog)
	if err := os.WriteFile(fakeRuff, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	analyzer := &PythonStaticAnalyzer{
		Timeout: 30 * time.Second,
		RuffBin: fakeRuff,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"GITHUB_TOKEN=ghp_secret_must_be_scrubbed",
		},
	}
	if analyzer.Name() != "python-static" {
		t.Fatalf("Name() = %q, want python-static", analyzer.Name())
	}
	if got := analyzer.Languages(); !slices.Equal(got, []string{"python"}) {
		t.Fatalf("Languages() = %v, want [python]", got)
	}

	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Repo:         "tree-db/demo",
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "python",
		ChangedFiles: []string{"pkg/app.py"},
		DiffHunks: map[string][]DiffHunk{
			"pkg/app.py": {{NewStart: 6, NewCount: 2}},
		},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff: %v", err)
	}
	if res.Skipped {
		t.Fatalf("expected non-skipped result, got skip=%q", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 {
		t.Fatalf("expected 1 net-new diagnostic (F821, filtering pre-existing F401), got %+v", res.Diagnostics)
	}
	d := res.Diagnostics[0]
	if d.Rule != "F821" || d.Path != "pkg/app.py" || d.Line != 7 || d.Severity != "high" || !d.InDiffHunk {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}

	// Verify read-only flags (--no-cache --no-fix --no-fix-only) and scrubbed env.
	argsRaw, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(argsRaw), "check --output-format json --no-cache --no-fix --no-fix-only -- pkg/app.py") {
		t.Fatalf("unexpected ruff args:\n%s", argsRaw)
	}
	envRaw, _ := os.ReadFile(envLog)
	if !strings.Contains(string(envRaw), "GITHUB_TOKEN=<unset>") {
		t.Fatalf("expected GITHUB_TOKEN scrubbed, got:\n%s", envRaw)
	}
}

func TestPythonStaticAnalyzer_MissingRuffSkipsGracefullyAndManagerRegistersIt(t *testing.T) {
	analyzer := &PythonStaticAnalyzer{
		RuffBin: "/nonexistent/path/to/ruff-definitely-missing",
	}
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      t.TempDir(),
		HeadSHA:      strings.Repeat("a", 40),
		ChangedFiles: []string{"a.py"},
	})
	if err != nil {
		t.Fatalf("expected nil error on missing ruff, got %v", err)
	}
	if !res.Skipped || !strings.Contains(res.SkipReason, "ruff not found") {
		t.Fatalf("expected skipped missing-ruff result, got %+v", res)
	}

	// Confirm NewManager registers both go-static and python-static when StaticAnalysisEnabled=true.
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	mgr, err := NewManager(ManagerConfig{
		Store: st,
		Config: config.AutoReviewConfig{
			Enabled:               true,
			Mode:                  config.AutoReviewModeDryRun,
			Allowlist:             []string{"org/repo"},
			StaticAnalysisEnabled: true,
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return "", nil },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if mgr.staticAnalyzers == nil {
		t.Fatal("expected non-nil staticAnalyzers registry")
	}
	if got := mgr.staticAnalyzers.LookupByLanguage("python"); len(got) != 1 || got[0].Name() != "python-static" {
		t.Fatalf("expected python-static registered for python, got %+v", got)
	}
	if got := mgr.staticAnalyzers.LookupByLanguage("go"); len(got) != 1 || got[0].Name() != "go-static" {
		t.Fatalf("expected go-static registered for go, got %+v", got)
	}
}

func TestPythonStaticAnalyzer_RejectsEscapingSymlinksFailClosedBaseAndHandlesRenames(t *testing.T) {
	// 1. Symlink escaping worktree must be excluded before invoking ruff.
	tmp := t.TempDir()
	outsideFile := filepath.Join(tmp, "outside_secret.py")
	if err := os.WriteFile(outsideFile, []byte("SECRET = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "safe.py"), []byte("x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(wtDir, "leak.py")); err != nil {
		t.Fatal(err)
	}
	kept := filterExistingWorktreeFiles(wtDir, []string{"safe.py", "leak.py"})
	if !slices.Equal(kept, []string{"safe.py"}) {
		t.Fatalf("expected only safe.py retained (escaping symlink rejected), got %v", kept)
	}

	// 2. Pure rename maps base diagnostic path old.py -> new.py so existing finding is filtered out.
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
	if err := os.WriteFile(filepath.Join(repoDir, "old.py"), []byte("def f():\n    return missing_name\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	runGit("mv", "old.py", "new.py")
	runGit("commit", "-m", "rename old.py to new.py")
	headSHA := runGit("rev-parse", "HEAD")

	fakeRuff := filepath.Join(tmp, "fake-ruff-rename")
	renameScript := `#!/bin/sh
PWD_DIR="$(pwd)"
if [ -f "$PWD_DIR/new.py" ]; then
  printf '[{"code":"F821","filename":"%s/new.py","message":"Undefined name missing_name","location":{"row":2,"column":12}}]\n' "$PWD_DIR"
  exit 1
elif [ -f "$PWD_DIR/old.py" ]; then
  printf '[{"code":"F821","filename":"%s/old.py","message":"Undefined name missing_name","location":{"row":2,"column":12}}]\n' "$PWD_DIR"
  exit 1
fi
printf '[]\n'
`
	if err := os.WriteFile(fakeRuff, []byte(renameScript), 0o755); err != nil {
		t.Fatal(err)
	}
	analyzer := &PythonStaticAnalyzer{Timeout: 30 * time.Second, RuffBin: fakeRuff}
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "python",
		ChangedFiles: []string{"new.py"},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff rename: %v", err)
	}
	if res.Skipped || len(res.Diagnostics) != 0 {
		t.Fatalf("expected 0 net-new diagnostics on pure rename, got skipped=%v diags=%+v", res.Skipped, res.Diagnostics)
	}

	// 3. Base ruff failure fails closed (Skipped=true, 0 unfiltered diagnostics).
	fakeFailBase := filepath.Join(tmp, "fake-ruff-failbase")
	failBaseScript := `#!/bin/sh
PWD_DIR="$(pwd)"
if [ -f "$PWD_DIR/new.py" ]; then
  printf '[{"code":"F821","filename":"%s/new.py","message":"Undefined name missing_name","location":{"row":2,"column":12}}]\n' "$PWD_DIR"
  exit 1
fi
echo "invalid ruff.toml" >&2
exit 2
`
	if err := os.WriteFile(fakeFailBase, []byte(failBaseScript), 0o755); err != nil {
		t.Fatal(err)
	}
	analyzerFailBase := &PythonStaticAnalyzer{Timeout: 30 * time.Second, RuffBin: fakeFailBase}
	resFail, err := analyzerFailBase.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "python",
		ChangedFiles: []string{"new.py"},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff failbase: %v", err)
	}
	if !resFail.Skipped || len(resFail.Diagnostics) != 0 {
		t.Fatalf("expected fail-closed Skipped=true with 0 diagnostics when base ruff fails, got %+v", resFail)
	}
}

func TestPythonStaticAnalyzer_BanditRuleClassificationAndNonASCIIRenameAndDiff(t *testing.T) {
	// 1. Only S+digits (Bandit) codes are high-severity security; SIM/STY are low correctness.
	if sev, cat := classifyRuffRule("S101"); sev != "high" || cat != "security" {
		t.Fatalf("classifyRuffRule(S101) = (%q,%q), want (high,security)", sev, cat)
	}
	if sev, cat := classifyRuffRule("S602"); sev != "high" || cat != "security" {
		t.Fatalf("classifyRuffRule(S602) = (%q,%q), want (high,security)", sev, cat)
	}
	for _, nonSec := range []string{"SIM102", "STY001", "SLF001"} {
		if sev, cat := classifyRuffRule(nonSec); sev != "low" || cat != "correctness" {
			t.Fatalf("classifyRuffRule(%s) = (%q,%q), want (low,correctness)", nonSec, sev, cat)
		}
	}

	// 2. Non-ASCII filename (café.py) survives NUL-delimited diff + rename map without Git quoting.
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
	runGit("config", "core.quotePath", "true")

	if err := os.WriteFile(filepath.Join(repoDir, "café.py"), []byte("def f():\n    return missing_name\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base non-ascii")
	baseSHA := runGit("rev-parse", "HEAD")

	// Modify non-ASCII file and check worker collectChangedFilesFromDiff decodes it cleanly.
	if err := os.WriteFile(filepath.Join(repoDir, "café.py"), []byte("def f():\n    return missing_name + 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "edit non-ascii")
	editSHA := runGit("rev-parse", "HEAD")

	changed := collectChangedFilesFromDiff(context.Background(), repoDir, baseSHA, editSHA, nil)
	if !slices.Equal(changed, []string{"café.py"}) {
		t.Fatalf("collectChangedFilesFromDiff(non-ASCII) = %v, want [café.py]", changed)
	}
	if langs := detectDistinctCodeLanguages(changed); !slices.Equal(langs, []string{"python"}) {
		t.Fatalf("detectDistinctCodeLanguages([café.py]) = %v, want [python]", langs)
	}

	// Pure rename café.py -> cafe.py must map old -> new in collectPythonRenameMap.
	runGit("mv", "café.py", "cafe.py")
	runGit("commit", "-m", "rename non-ascii")
	renameSHA := runGit("rev-parse", "HEAD")

	renames := collectPythonRenameMap(context.Background(), repoDir, editSHA, renameSHA)
	if got := renames["café.py"]; got != "cafe.py" {
		t.Fatalf("collectPythonRenameMap(café.py -> cafe.py) = %+v", renames)
	}
}
