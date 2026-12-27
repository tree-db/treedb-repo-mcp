package autoreview

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestBuildBwrapCommand_IsolatesAndBinds(t *testing.T) {
	fakeBwrap := writeFakeTool(t, `exit 0`)
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	roCfg := filepath.Join(tmp, "cfg.neon")
	if err := os.WriteFile(roCfg, []byte("parameters:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rwOut := filepath.Join(tmp, "out")
	if err := os.MkdirAll(rwOut, 0o755); err != nil {
		t.Fatal(err)
	}
	toolBin := filepath.Join(tmp, "tools", "bin", "phpstan")
	if err := os.MkdirAll(filepath.Dir(toolBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(toolBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	bBin, bArgs, err := buildBwrapCommand(
		StaticSandboxConfig{Mode: "bwrap", BwrapBin: fakeBwrap},
		toolBin,
		[]string{"analyse", "--no-progress"},
		wt,
		[]string{roCfg},
		[]string{rwOut},
	)
	if err != nil {
		t.Fatalf("buildBwrapCommand: %v", err)
	}
	if bBin != fakeBwrap {
		t.Fatalf("bBin = %q, want %q", bBin, fakeBwrap)
	}
	for _, want := range []string{"--unshare-net", "--unshare-pid", "--die-with-parent", "--new-session", "--tmpfs", "--chdir"} {
		if !slices.Contains(bArgs, want) {
			t.Fatalf("missing required bwrap flag %q in %v", want, bArgs)
		}
	}
	joined := strings.Join(bArgs, " ")
	if strings.Contains(joined, "--ro-bind /home /home") ||
		strings.Contains(joined, "--ro-bind /etc/shadow") ||
		strings.Contains(joined, "--ro-bind /etc/ssl /etc/ssl") ||
		strings.Contains(joined, "--ro-bind /etc/ssl/private") {
		t.Fatalf("sandbox must never mount /home, /etc/shadow, or /etc/ssl (private): %s", joined)
	}
	if strings.Contains(joined, "--ro-bind "+filepath.Join(tmp, "tools")+" ") {
		t.Fatalf("sandbox must not bind parent dir of bin/ directly: %s", joined)
	}
	if !strings.Contains(joined, "--ro-bind "+wt+" "+wt) {
		t.Fatalf("missing read-only worktree bind: %s", joined)
	}
	if !strings.Contains(joined, "--ro-bind "+roCfg+" "+roCfg) {
		t.Fatalf("missing read-only config bind: %s", joined)
	}
	if !strings.Contains(joined, "--bind "+rwOut+" "+rwOut) {
		t.Fatalf("missing read-write output bind: %s", joined)
	}

	// Verify Cargo/Rustup RO binds never mount CARGO_HOME root (credentials.toml)
	// and still resolve default $HOME/.rustup when RUSTUP_HOME is unset.
	fakeHome := t.TempDir()
	roBinds := resolveRustSandboxROBinds([]string{"HOME=" + fakeHome})
	for _, b := range roBinds {
		if b == fakeHome+"/.cargo" || strings.HasSuffix(b, "credentials.toml") {
			t.Fatalf("must not bind CARGO_HOME root or credentials.toml: %v", roBinds)
		}
	}
	if !slices.Contains(roBinds, fakeHome+"/.rustup/toolchains") {
		t.Fatalf("expected default $HOME/.rustup/toolchains bind, got %v", roBinds)
	}

	// Verify JSON/programmatic Validate() rejects unsupported sandbox mode.
	badCfg := config.AutoReviewConfig{
		Enabled:               true,
		Allowlist:             []string{"org/repo"},
		StaticAnalysisEnabled: true,
		StaticAnalysisSandbox: "bwarp",
	}
	if err := badCfg.Validate(); err == nil {
		t.Fatal("expected Validate() to reject unsupported static_analysis_sandbox \"bwarp\"")
	}
}

func TestNewManager_StaticAnalysisSandboxBwrapRegistersOptInAnalyzers(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	mOff, err := NewManager(ManagerConfig{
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
		t.Fatalf("NewManager (no sandbox): %v", err)
	}
	for _, lang := range []string{"rust", "cpp", "csharp", "php"} {
		if got := mOff.staticAnalyzers.LookupByLanguage(lang); len(got) != 0 {
			t.Fatalf("without bwrap sandbox, %s should not be auto-registered; got %v", lang, got)
		}
	}

	mOn, err := NewManager(ManagerConfig{
		Store: st,
		Config: config.AutoReviewConfig{
			Enabled:               true,
			Mode:                  config.AutoReviewModeDryRun,
			Allowlist:             []string{"org/repo"},
			StaticAnalysisEnabled: true,
			StaticAnalysisSandbox: "bwrap",
		},
		RepoDirResolver: func(context.Context, string) (string, error) { return "", nil },
	})
	if err != nil {
		t.Fatalf("NewManager (bwrap): %v", err)
	}
	for _, lang := range []string{"go", "python", "typescript", "javascript", "java", "kotlin", "swift", "ruby", "scala", "rust", "c", "cpp", "csharp", "php"} {
		if got := mOn.staticAnalyzers.LookupByLanguage(lang); len(got) == 0 {
			t.Fatalf("with bwrap sandbox, expected analyzer registered for %s", lang)
		}
	}
}
