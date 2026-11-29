package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/snissn/treedb-repo-mcp/internal/config"
)

func TestMultiRepoCLIFlow(t *testing.T) {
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
