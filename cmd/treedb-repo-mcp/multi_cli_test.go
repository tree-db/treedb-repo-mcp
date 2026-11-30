package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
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
