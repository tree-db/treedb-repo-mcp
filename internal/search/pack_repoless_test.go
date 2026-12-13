package search_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestSearchRepoLessPackZeroGitCallsAndRefFailClosed(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "pack-search-data")
	const indexedSHA = "11223344556677889900aabbccddeeff00112233"

	// Populate a minimal store and close it.
	stRW, err := store.Open(config.Config{
		DataDir:       dataDir,
		GitHubRepo:    "snissn/pack-search",
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open RW: %v", err)
	}
	doc := `{"path":"pkg/alpha.go","title":"alpha.go","heading":"Alpha","body":"package pkg\nfunc RepoLessPackSentinel() int { return 42 }\n","chunk_parent":"pkg/alpha.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":"go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(stRW.RepoChunks, [][]byte{[]byte("pkg/alpha.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = stRW.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := stRW.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    "snissn/pack-search",
		HeadSHA:       indexedSHA,
		FilesIndexed:  1,
		ChunksIndexed: 1,
		SyncedAt:      time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = stRW.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := stRW.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}

	// Poison PATH with a git binary that writes a marker file if executed.
	poisonDir := t.TempDir()
	marker := filepath.Join(poisonDir, "git-invoked")
	gitShim := filepath.Join(poisonDir, "git")
	if err := os.WriteFile(gitShim, []byte("#!/bin/sh\necho invoked > "+marker+"\nexit 99\n"), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", poisonDir)

	packCfg := config.ReadOnlyPackConfig(dataDir, "snissn/pack-search", "v2.0.0")
	stRO, err := store.Open(packCfg, true)
	if err != nil {
		t.Fatalf("store.Open RO: %v", err)
	}
	defer stRO.Close()

	eng := search.NewEngine(stRO)

	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "RepoLessPackSentinel",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode in repo-less pack: %v", err)
	}
	if len(resp.Hits) == 0 {
		t.Fatalf("expected hit for RepoLessPackSentinel")
	}
	if resp.Snapshot == nil {
		t.Fatalf("expected Snapshot info")
	}
	if resp.Snapshot.PackTag != "v2.0.0" {
		t.Fatalf("Snapshot.PackTag = %q, want v2.0.0", resp.Snapshot.PackTag)
	}
	if resp.Snapshot.IndexedHeadSHA != indexedSHA {
		t.Fatalf("Snapshot.IndexedHeadSHA = %q, want %q", resp.Snapshot.IndexedHeadSHA, indexedSHA)
	}

	// Missing file context should short-circuit without invoking git.
	fc, err := eng.GetFileContextAtRef(ctx, "pkg/missing.go", "", -1, 0, 0)
	if err != nil {
		t.Fatalf("GetFileContextAtRef missing: %v", err)
	}
	if fc.Status != "not_found" {
		t.Fatalf("expected not_found for missing file in repo-less pack, got %+v", fc)
	}

	// ref != "" MUST fail closed in repo-less pack mode.
	if _, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "RepoLessPackSentinel",
		Ref:   "HEAD",
		Mode:  "lexical",
		TopK:  5,
	}); err == nil || !strings.Contains(err.Error(), "configured repository directory") {
		t.Fatalf("expected fail-closed error for ref=HEAD in repo-less pack, got %v", err)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expected zero git subprocess calls in repo-less pack mode")
	}
}
