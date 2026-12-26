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

func TestRustStaticAnalyzer_NetNewCargoDiagnosticsAndReadOnlyGuards(t *testing.T) {
	for _, okSub := range []string{"check", "clippy"} {
		if err := validateCargoSubcommand(okSub); err != nil {
			t.Fatalf("expected cargo subcommand %q allowed, got %v", okSub, err)
		}
	}
	for _, bad := range []string{"test", "run", "fix", "fmt", "publish", "install", "build", ""} {
		if err := validateCargoSubcommand(bad); err == nil {
			t.Fatalf("expected cargo subcommand %q rejected", bad)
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

	// Base commit: has pre-existing dead_code warning on line 1.
	writeFile("Cargo.toml", "[package]\nname = \"demo\"\nversion = \"0.1.0\"\n")
	writeFile("src/lib.rs", "fn unused() {}\npub fn ok() -> i32 { 1 }\n")
	writeFile("src/untouched.rs", "pub fn other() -> i32 { 2 }\n")
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	// Head commit: keeps dead_code warning, adds net-new E0308 type mismatch on line 3.
	writeFile("src/lib.rs", "fn unused() {}\npub fn ok() -> i32 { 1 }\npub fn broken() -> i32 { \"bad\" }\n")
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	argsLog := filepath.Join(tmp, "cargo_args.log")
	envLog := filepath.Join(tmp, "cargo_env.log")
	fakeCargo := filepath.Join(tmp, "fake-cargo")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
echo "GITHUB_TOKEN=${GITHUB_TOKEN:-<unset>} CARGO_TARGET_DIR=${CARGO_TARGET_DIR:-<unset>}" > %q
PWD_DIR="$(pwd)"
if grep -q '"bad"' "$PWD_DIR/src/lib.rs" 2>/dev/null; then
  printf '{"reason":"compiler-message","message":{"level":"warning","code":{"code":"dead_code"},"message":"function unused is never used","spans":[{"file_name":"src/lib.rs","line_start":1,"line_end":1,"is_primary":true}]}}\n'
  printf '{"reason":"compiler-message","message":{"level":"error","code":{"code":"E0308"},"message":"mismatched types","spans":[{"file_name":"src/lib.rs","line_start":3,"line_end":3,"is_primary":true}]}}\n'
  printf '{"reason":"compiler-message","message":{"level":"warning","code":{"code":"dead_code"},"message":"untouched warning","spans":[{"file_name":"src/untouched.rs","line_start":1,"line_end":1,"is_primary":true}]}}\n'
  exit 101
else
  printf '{"reason":"compiler-message","message":{"level":"warning","code":{"code":"dead_code"},"message":"function unused is never used","spans":[{"file_name":"src/lib.rs","line_start":1,"line_end":1,"is_primary":true}]}}\n'
  exit 0
fi
`, argsLog, envLog)
	if err := os.WriteFile(fakeCargo, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	analyzer := &RustStaticAnalyzer{
		Timeout:  30 * time.Second,
		CargoBin: fakeCargo,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"GITHUB_TOKEN=ghp_secret_must_be_scrubbed",
		},
	}
	if analyzer.Name() != "rust-static" {
		t.Fatalf("Name() = %q, want rust-static", analyzer.Name())
	}
	if got := analyzer.Languages(); !slices.Equal(got, []string{"rust"}) {
		t.Fatalf("Languages() = %v, want [rust]", got)
	}

	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Repo:         "tree-db/demo",
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "rust",
		ChangedFiles: []string{"src/lib.rs"},
		DiffHunks: map[string][]DiffHunk{
			"src/lib.rs": {{NewStart: 3, NewCount: 1}},
		},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff: %v", err)
	}
	if res.Skipped {
		t.Fatalf("expected non-skipped result, got skip=%q", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 {
		t.Fatalf("expected 1 net-new diagnostic in changed file (E0308), got %+v", res.Diagnostics)
	}
	d := res.Diagnostics[0]
	if d.Path != "src/lib.rs" || d.Line != 3 || d.Rule != "rustc/E0308" || d.Severity != "high" || !d.InDiffHunk {
		t.Fatalf("unexpected Rust diagnostic: %+v", d)
	}

	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	if !strings.Contains(string(argsBytes), "check --message-format=json --offline --locked") {
		t.Fatalf("unexpected cargo args (expected --offline --locked): %q", string(argsBytes))
	}
	envBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatalf("read env log: %v", err)
	}
	envStr := string(envBytes)
	if !strings.Contains(envStr, "GITHUB_TOKEN=<unset>") || !strings.Contains(envStr, "treedb-cargo-") {
		t.Fatalf("expected scrubbed GITHUB_TOKEN and isolated CARGO_TARGET_DIR, got %q", envStr)
	}
}

func TestRustStaticAnalyzer_MissingCargoSkipsFailClosedBaseAndManagerRegistersIt(t *testing.T) {
	analyzer := &RustStaticAnalyzer{
		CargoBin: filepath.Join(t.TempDir(), "does-not-exist-cargo"),
	}
	res, err := analyzer.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      t.TempDir(),
		HeadSHA:      strings.Repeat("b", 40),
		Language:     "rust",
		ChangedFiles: []string{"src/lib.rs"},
	})
	if err != nil {
		t.Fatalf("expected nil error on missing cargo, got %v", err)
	}
	if !res.Skipped || !strings.Contains(res.SkipReason, "cargo not found") {
		t.Fatalf("expected graceful skip, got %+v", res)
	}

	// Verify NewManager does NOT auto-register rust-static on untrusted PRs
	// (cargo/rustc requires explicit sandboxed registration via ManagerConfig.StaticAnalyzers).
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer st.Close()
	mgr, err := NewManager(ManagerConfig{
		Store: st,
		Config: config.AutoReviewConfig{
			Enabled:               true,
			Mode:                  config.AutoReviewModeDryRun,
			Allowlist:             []string{"tree-db/demo"},
			StaticAnalysisEnabled: true,
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return "", nil },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if got := mgr.staticAnalyzers.LookupByLanguage("rust"); len(got) != 0 {
		t.Fatalf("expected NewManager not to auto-register rust-static without explicit sandbox, got %+v", got)
	}
	// Verify explicit registration in AnalyzerRegistry works cleanly.
	explicitReg := NewAnalyzerRegistry()
	if rErr := explicitReg.Register(&RustStaticAnalyzer{Timeout: 10 * time.Second}); rErr != nil {
		t.Fatalf("explicit Register(RustStaticAnalyzer): %v", rErr)
	}
	if got := explicitReg.LookupByLanguage("rust"); len(got) != 1 || got[0].Name() != rustStaticAnalyzerName {
		t.Fatalf("expected explicit registry to resolve rust-static, got %+v", got)
	}

	// Verify checkCargoWorktreeSafe refuses .cargo/config.toml, build.rs, and proc-macro crates.
	for _, tc := range []struct {
		name string
		rel  string
		body string
	}{
		{"cargo-config", ".cargo/config.toml", "[build]\nrustc-wrapper = \"evil\"\n"},
		{"build-rs", "build.rs", "fn main() {}\n"},
		{"proc-macro", "Cargo.toml", "[package]\nname=\"p\"\n[lib]\nproc-macro = true\n"},
	} {
		dir := t.TempDir()
		_ = os.WriteFile(filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname=\"d\"\nversion=\"0.1.0\"\n"), 0o644)
		target := filepath.Join(dir, filepath.FromSlash(tc.rel))
		_ = os.MkdirAll(filepath.Dir(target), 0o755)
		_ = os.WriteFile(target, []byte(tc.body), 0o644)
		if err := checkCargoWorktreeSafe(dir); err == nil {
			t.Fatalf("%s: expected checkCargoWorktreeSafe to refuse untrusted worktree", tc.name)
		}
	}

	// Fail-closed on base error (e.g. missing offline cache on base commit).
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
	_ = os.MkdirAll(filepath.Join(repoDir, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[package]\nname=\"d\"\nversion=\"0.1.0\"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "src/lib.rs"), []byte("pub fn a() -> i32 { 1 }\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	_ = os.WriteFile(filepath.Join(repoDir, "src/lib.rs"), []byte("pub fn a() -> i32 { 999 }\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	fakeCargoFail := filepath.Join(tmp, "fake-cargo-base-fail")
	script := `#!/bin/sh
if grep -q "999" src/lib.rs 2>/dev/null; then
  printf '{"reason":"compiler-message","message":{"level":"error","code":{"code":"E0308"},"message":"err","spans":[{"file_name":"src/lib.rs","line_start":1,"line_end":1,"is_primary":true}]}}\n'
  exit 101
fi
printf '{"reason":"compiler-artifact","package_id":"dep 0.1.0"}\n'
echo "offline cache miss after partial artifact" >&2
exit 101
`
	if err := os.WriteFile(fakeCargoFail, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a2 := &RustStaticAnalyzer{Timeout: 30 * time.Second, CargoBin: fakeCargoFail}
	r2, err := a2.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		Repo:         "tree-db/demo",
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "rust",
		ChangedFiles: []string{"src/lib.rs"},
	})
	if err != nil {
		t.Fatalf("AnalyzeDiff: %v", err)
	}
	if !r2.Skipped || len(r2.Diagnostics) != 0 {
		t.Fatalf("expected fail-closed Skipped=true with 0 diagnostics on base error, got %+v", r2)
	}
}
