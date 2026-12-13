package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestMultiDaemon_TraceStoreLifecycleAndDisable(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo-a")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo: "org/a",
		Defaults:    config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/a",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "a"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Default sibling traces-db opens automatically alongside repos.toml
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	ts := md.TraceStore()
	if ts == nil {
		_ = md.Close()
		t.Fatalf("expected default TraceStore to open")
	}
	wantDir := filepath.Join(tmp, "traces-db")
	if filepath.Clean(ts.Dir()) != filepath.Clean(wantDir) {
		_ = md.Close()
		t.Fatalf("TraceStore.Dir() = %q, want %q", ts.Dir(), wantDir)
	}

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:   "t-daemon",
		SpanID:    "s-old",
		StartNs:   now.Add(-100 * 24 * time.Hour).UnixNano(),
		InputText: "expired payload",
	}}); err != nil {
		_ = md.Close()
		t.Fatalf("WriteSpans: %v", err)
	}
	md.maintainTraceStore(ctx, now, true)
	if _, ok, err := ts.GetSpan(ctx, "t-daemon", "s-old"); err != nil || ok {
		_ = md.Close()
		t.Fatalf("expected expired span pruned by maintainTraceStore, got ok=%v err=%v", ok, err)
	}
	if err := md.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 2. Opt-out via Options.DisableTracesDB keeps TraceStore() == nil
	md2, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{
		Logf:            func(string, ...any) {},
		DisableTracesDB: true,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry(disabled): %v", err)
	}
	if md2.TraceStore() != nil {
		_ = md2.Close()
		t.Fatalf("expected TraceStore() == nil when DisableTracesDB=true")
	}
	if err := md2.Close(); err != nil {
		t.Fatalf("Close(md2): %v", err)
	}

	// 3. When ControlDBDir is configured in a separate directory from repos.toml,
	// default traces-db is derived as a sibling of ControlDBDir (not repos.toml).
	writableRoot := filepath.Join(tmp, "writable-state")
	customControlDir := filepath.Join(writableRoot, "control-db")
	reg3 := reg
	reg3.ControlDBDir = customControlDir
	md3, err := NewMultiWithRegistry(regPath, reg3, resolved, sock, httpAddr, Options{Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry(custom control_db_dir): %v", err)
	}
	defer md3.Close()
	if md3.TraceStore() == nil {
		t.Fatalf("expected TraceStore to open next to control_db_dir")
	}
	wantControlSibling := filepath.Join(writableRoot, "traces-db")
	if filepath.Clean(md3.TraceStore().Dir()) != filepath.Clean(wantControlSibling) {
		t.Fatalf("TraceStore.Dir() = %q, want %q", md3.TraceStore().Dir(), wantControlSibling)
	}
}
