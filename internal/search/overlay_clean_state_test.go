package search_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestCommitPinnedOverlayDistinguishesInvalidatedSyncFromDirtyTree(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package demo\nfunc Hello() string { return \"clean_marker\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	// Baseline: clean synced repo serves commit-pinned queries.
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "clean_marker", Ref: baseSHA}); err != nil {
		t.Fatalf("clean SearchCode failed: %v", err)
	}

	// Simulate mid-sync / interrupted-sync invalidation (clean git tree on disk).
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	dirty := false
	invRec := rec
	invRec.WorkingTreeClean = &dirty
	invRec.BaseInvalidated = true
	if err := st.PutSyncState("repo", invRec); err != nil {
		t.Fatalf("PutSyncState invalidated: %v", err)
	}
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "clean_marker", Ref: baseSHA}); err == nil ||
		!strings.Contains(err.Error(), "invalidated by an in-progress or interrupted sync") ||
		strings.Contains(err.Error(), "was not synced from a clean git working tree") {
		t.Fatalf("expected mid-sync invalidation error for SearchCode, got: %v", err)
	}
	if _, err := eng.GetFileContextAtRef(ctx, "main.go", baseSHA, 1, 10, 0); err == nil ||
		!strings.Contains(err.Error(), "invalidated by an in-progress or interrupted sync") {
		t.Fatalf("expected mid-sync invalidation error for GetFileContextAtRef, got: %v", err)
	}
	if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: baseSHA}); err == nil ||
		!strings.Contains(err.Error(), "invalidated by an in-progress or interrupted sync") ||
		strings.Contains(err.Error(), "was not synced from a clean git working tree") {
		t.Fatalf("expected mid-sync invalidation error for ReviewContext, got: %v", err)
	}

	// Simulate truly dirty working tree sync (WorkingTreeClean=false, BaseInvalidated=false).
	dirtyRec := rec
	dirtyRec.WorkingTreeClean = &dirty
	dirtyRec.BaseInvalidated = false
	if err := st.PutSyncState("repo", dirtyRec); err != nil {
		t.Fatalf("PutSyncState dirty: %v", err)
	}
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "clean_marker", Ref: baseSHA}); err == nil ||
		!strings.Contains(err.Error(), "was not synced from a clean git working tree") {
		t.Fatalf("expected dirty working tree error for SearchCode, got: %v", err)
	}
	if _, err := eng.ReviewContext(ctx, search.ReviewContextOptions{Ref: baseSHA}); err == nil ||
		!strings.Contains(err.Error(), "was not synced from a clean git working tree") {
		t.Fatalf("expected dirty working tree error for ReviewContext, got: %v", err)
	}

	// Clean full SyncRepo clears BaseInvalidated and restores commit-pinned queries.
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo restore: %v", err)
	}
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "clean_marker", Ref: baseSHA}); err != nil {
		t.Fatalf("restored SearchCode failed: %v", err)
	}
}
