package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
)

func TestMultiRepoCLIFlow(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "gomap")
	repoB := filepath.Join(tmp, "physics")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoB, "b.md"), []byte("# Beta\nnotes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "repos.toml")
	// Test operand-first flag ordering matching documented usage.
	if err := runRepoAdd([]string{repoA, "--config", cfgPath, "--name", "snissn/gomap", "--no-github", "--no-watch", "--data-dir", filepath.Join(tmp, "d-a")}); err != nil {
		t.Fatalf("repo add A (operand-first): %v", err)
	}
	if err := runRepoAdd([]string{"--config", cfgPath, "--name", "snissn/physics", "--no-github", "--no-watch", "--data-dir", filepath.Join(tmp, "d-b"), repoB}); err != nil {
		t.Fatalf("repo add B (flags-first): %v", err)
	}

	if err := runMultiSync(context.Background(), cfgPath, false, false, true); err != nil {
		t.Fatalf("runMultiSync: %v", err)
	}

	if err := runReposStatus([]string{"--config", cfgPath, "--json"}); err != nil {
		t.Fatalf("repos status --json: %v", err)
	}
	if err := runReposStatus([]string{"--config", cfgPath}); err != nil {
		t.Fatalf("repos status table: %v", err)
	}

	if err := runRepoRemove([]string{"snissn/gomap", "--config", cfgPath}); err != nil {
		t.Fatalf("repo remove (operand-first): %v", err)
	}
	reg, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Repos) != 1 || reg.Repos[0].Name != "snissn/physics" {
		t.Fatalf("unexpected repos after remove: %+v", reg.Repos)
	}
}

func TestRepoAdd_AppleSiliconDefaultManagedEmbedding(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "repos.toml")
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "")
	if err := runRepoAdd([]string{repoDir, "--config", cfgPath, "--no-github"}); err != nil {
		t.Fatalf("runRepoAdd: %v", err)
	}
	reg, err := config.LoadRegistry(cfgPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" {
		if reg.Defaults.Embedding == nil || !reg.Defaults.Embedding.Managed || reg.Defaults.Embedding.Provider != "managed_llama" || reg.Defaults.Embedding.Preset != config.DefaultEmbedPreset {
			t.Fatalf("expected Apple Silicon auto-default managed embedding, got %+v", reg.Defaults.Embedding)
		}
	}

	// Verify --lexical-only disables auto-embedding cleanly.
	cfgLex := filepath.Join(tmp, "repos-lex.toml")
	if err := runRepoAdd([]string{repoDir, "--config", cfgLex, "--no-github", "--lexical-only"}); err != nil {
		t.Fatalf("runRepoAdd --lexical-only: %v", err)
	}
	regLex, err := config.LoadRegistry(cfgLex)
	if err != nil {
		t.Fatalf("LoadRegistry lex: %v", err)
	}
	if regLex.Defaults.Embedding != nil {
		t.Fatalf("expected nil embedding with --lexical-only, got %+v", regLex.Defaults.Embedding)
	}
}

func TestRepoAdd_OptInDashboardHTTP(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "demo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Default new registry stays private 0600 Unix-socket-only (http_addr empty).
	cfgDef := filepath.Join(tmp, "repos-default.toml")
	if err := runRepoAdd([]string{repoDir, "--config", cfgDef, "--no-github"}); err != nil {
		t.Fatalf("runRepoAdd default: %v", err)
	}
	regDef, err := config.LoadRegistry(cfgDef)
	if err != nil {
		t.Fatalf("LoadRegistry default: %v", err)
	}
	if regDef.HTTPAddr != "" {
		t.Fatalf("expected empty default http_addr for Unix-socket-only isolation, got %q", regDef.HTTPAddr)
	}

	// --http opts in and persists http_addr in repos.toml.
	if err := runRepoAdd([]string{repoDir, "--config", cfgDef, "--no-github", "--http", "127.0.0.1:7337"}); err != nil {
		t.Fatalf("runRepoAdd --http: %v", err)
	}
	regHTTP, err := config.LoadRegistry(cfgDef)
	if err != nil {
		t.Fatalf("LoadRegistry --http: %v", err)
	}
	if regHTTP.HTTPAddr != "127.0.0.1:7337" {
		t.Fatalf("expected http_addr=127.0.0.1:7337, got %q", regHTTP.HTTPAddr)
	}

	// --no-http clears http_addr cleanly.
	if err := runRepoAdd([]string{repoDir, "--config", cfgDef, "--no-github", "--no-http"}); err != nil {
		t.Fatalf("runRepoAdd --no-http: %v", err)
	}
	regCleared, err := config.LoadRegistry(cfgDef)
	if err != nil {
		t.Fatalf("LoadRegistry --no-http: %v", err)
	}
	if regCleared.HTTPAddr != "" {
		t.Fatalf("expected cleared http_addr with --no-http, got %q", regCleared.HTTPAddr)
	}
}

func TestMultiSyncContinuesAfterRepoError(t *testing.T) {
	t.Setenv("TREEDB_MCP_DISABLE_AUTO_EMBED", "1")
	tmp := t.TempDir()
	repoA := filepath.Join(tmp, "repo-a")
	repoB := filepath.Join(tmp, "repo-b")
	repoC := filepath.Join(tmp, "repo-c")
	for _, dir := range []string{repoA, repoB, repoC} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoA, "a.go"), []byte("package a\nfunc Alpha() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoB, "b.go"), []byte("package b\nfunc Beta() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoC, "c.go"), []byte("package c\nfunc Gamma() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "repos.toml")
	for _, tc := range []struct {
		name string
		dir  string
		data string
	}{
		{"org/repo-a", repoA, filepath.Join(tmp, "d-a")},
		{"org/repo-b", repoB, filepath.Join(tmp, "d-b")},
		{"org/repo-c", repoC, filepath.Join(tmp, "d-c")},
	} {
		if err := runRepoAdd([]string{tc.dir, "--config", cfgPath, "--name", tc.name, "--no-github", "--no-watch", "--data-dir", tc.data}); err != nil {
			t.Fatalf("repo add %s: %v", tc.name, err)
		}
	}

	// Remove repo-b's directory so syncing repo-b fails, while repo-a and repo-c are valid.
	if err := os.RemoveAll(repoB); err != nil {
		t.Fatal(err)
	}

	err := runMultiSync(context.Background(), cfgPath, false, false, true)
	if err == nil {
		t.Fatalf("expected runMultiSync to report error for missing repo-b")
	}
	if !strings.Contains(err.Error(), "org/repo-b") {
		t.Fatalf("expected error to mention org/repo-b, got: %v", err)
	}

	// Verify repo-a AND repo-c were both synced despite repo-b failing in the middle.
	reg, loadErr := config.LoadRegistry(cfgPath)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	resolved, sockPath, httpAddr, resErr := config.ResolveRepoConfigs(reg, cfgPath)
	if resErr != nil {
		t.Fatal(resErr)
	}
	rep := buildOfflineMultiStatus(resolved, sockPath, httpAddr)
	indexedByName := make(map[string]int, len(rep.Summaries))
	for _, s := range rep.Summaries {
		indexedByName[s.Name] = s.FilesIndexed
	}
	if indexedByName["org/repo-a"] != 1 {
		t.Fatalf("expected org/repo-a FilesIndexed=1, got %d", indexedByName["org/repo-a"])
	}
	if indexedByName["org/repo-c"] != 1 {
		t.Fatalf("expected org/repo-c FilesIndexed=1 (sync must continue past repo-b error), got %d", indexedByName["org/repo-c"])
	}
}
