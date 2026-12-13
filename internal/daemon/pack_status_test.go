package daemon_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestBuildStatusReportRepoLessPack(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "pack-data")
	const indexedSHA = "abcdef0123456789abcdef0123456789abcdef01"

	// Seed a minimal store with repo sync_state.
	stRW, err := store.Open(config.Config{
		DataDir:       dataDir,
		GitHubRepo:    "snissn/repoless-demo",
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open RW: %v", err)
	}
	if err := stRW.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "snissn/repoless-demo",
		HeadSHA:       indexedSHA,
		FilesIndexed:  2,
		ChunksIndexed: 4,
		SyncedAt:      time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = stRW.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := stRW.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}

	// Poison PATH with a git binary that writes a marker file if invoked.
	poisonDir := t.TempDir()
	marker := filepath.Join(poisonDir, "git-was-called")
	gitShim := filepath.Join(poisonDir, "git")
	if err := os.WriteFile(gitShim, []byte("#!/bin/sh\necho called > "+marker+"\nexit 99\n"), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", poisonDir)

	packCfg := config.ReadOnlyPackConfig(dataDir, "snissn/repoless-demo", "treedb-index-latest")
	packCfg.PackSource = "snissn/repoless-demo@treedb-index-latest"
	stRO, err := store.Open(packCfg, true)
	if err != nil {
		t.Fatalf("store.Open RO: %v", err)
	}
	defer stRO.Close()

	rep := daemon.BuildStatusReport(stRO, nil)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expected zero git invocations in repo-less pack status, but git shim was executed")
	}
	if !rep.ReadOnly {
		t.Fatalf("expected ReadOnly=true")
	}
	if rep.RepoDir != "" {
		t.Fatalf("expected empty RepoDir, got %q", rep.RepoDir)
	}
	if rep.PackTag != "treedb-index-latest" {
		t.Fatalf("PackTag = %q, want treedb-index-latest", rep.PackTag)
	}
	if rep.CurrentHeadSHA != indexedSHA {
		t.Fatalf("CurrentHeadSHA = %q, want %q", rep.CurrentHeadSHA, indexedSHA)
	}
	if rep.GitHubRepo != "snissn/repoless-demo" {
		t.Fatalf("GitHubRepo = %q, want snissn/repoless-demo", rep.GitHubRepo)
	}
}
