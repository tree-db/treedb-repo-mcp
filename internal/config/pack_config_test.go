package config_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestReadOnlyPackConfig(t *testing.T) {
	// Ensure ambient embedding env vars do not affect ReadOnlyPackConfig.
	t.Setenv("TREEDB_MCP_EMBED_PROVIDER", "openai_compat")
	t.Setenv("TREEDB_MCP_EMBED_PRESET", "jina-code-v2")
	t.Setenv("TREEDB_MCP_EMBED_DIMS", "768")

	dataDir := filepath.Join(t.TempDir(), "pack-dir")
	cfg := config.ReadOnlyPackConfig(dataDir, "snissn/demo", "v1.2.3")
	if cfg.RepoDir != "" {
		t.Fatalf("expected empty RepoDir, got %q", cfg.RepoDir)
	}
	if cfg.DataDir != dataDir {
		t.Fatalf("DataDir = %q, want %q", cfg.DataDir, dataDir)
	}
	if cfg.GitHubRepo != "snissn/demo" {
		t.Fatalf("GitHubRepo = %q, want snissn/demo", cfg.GitHubRepo)
	}
	if cfg.PackTag != "v1.2.3" {
		t.Fatalf("PackTag = %q, want v1.2.3", cfg.PackTag)
	}
	if !cfg.DisableGitHub {
		t.Fatalf("expected DisableGitHub=true")
	}
	if !cfg.DisableWatch {
		t.Fatalf("expected DisableWatch=true")
	}
	if cfg.Embedding.Enabled() || cfg.Embedding.Provider != "" || cfg.Embedding.Preset != "" || cfg.Embedding.Dimensions != 0 {
		t.Fatalf("expected zero EmbeddingConfig, got %+v", cfg.Embedding)
	}

	cacheDir := config.DefaultPackCacheDir()
	wantSuffix := filepath.Join(".cache", "treedb-repo-mcp", "packs")
	if !strings.HasSuffix(cacheDir, wantSuffix) {
		t.Fatalf("DefaultPackCacheDir() = %q, want suffix %q", cacheDir, wantSuffix)
	}
}
