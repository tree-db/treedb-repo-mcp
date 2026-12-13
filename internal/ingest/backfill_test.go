package ingest_test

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

func TestLexicalFirstThenBackfillEmbeddings(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\n// HybridVectorBackfill verifies two-stage lexical-first indexing.\nfunc HybridVectorBackfill() string {\n\treturn \"treedb lexical first then gpu backfill\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Backfill Demo\n\nTwo-stage indexing makes new repositories searchable immediately.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "db")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 64,
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if !st.NeedsEmbeddingBackfill() {
		t.Fatalf("expected fresh embedding-enabled store to report NeedsEmbeddingBackfill=true")
	}

	// Stage 1: lexical-first ingest (SkipEmbeddings=true).
	st1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{SkipEmbeddings: true})
	if err != nil {
		t.Fatalf("Stage 1 SyncRepo(SkipEmbeddings=true): %v", err)
	}
	if st1.FilesIndexed != 2 || st1.ChunksWritten < 2 {
		t.Fatalf("Stage 1 unexpected stats: %+v", st1)
	}
	if !st.EmbeddingPending("repo") {
		t.Fatalf("expected EmbeddingPending(repo)=true after Stage 1")
	}
	if !st.NeedsEmbeddingBackfill() {
		t.Fatalf("expected NeedsEmbeddingBackfill()=true after Stage 1")
	}

	eng := search.NewEngine(st)

	// Default mode ("") and explicit "hybrid" must gracefully fall back to lexical during Stage 1.
	for _, mode := range []string{"", "hybrid"} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "HybridVectorBackfill",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("Stage 1 SearchCode(mode=%q) failed: %v", mode, err)
		}
		if resp.Mode != "lexical" {
			t.Fatalf("Stage 1 SearchCode(mode=%q) mode=%q, want lexical", mode, resp.Mode)
		}
		if len(resp.Hits) == 0 {
			t.Fatalf("Stage 1 SearchCode(mode=%q) returned 0 hits", mode)
		}
		hasNote := false
		for _, n := range resp.Notes {
			if strings.Contains(n, "embedding_backfill_in_progress") {
				hasNote = true
			}
		}
		if !hasNote {
			t.Fatalf("Stage 1 SearchCode(mode=%q) missing backfill note: %v", mode, resp.Notes)
		}
	}

	// Explicit "vector" mode must return a clear pending error.
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "HybridVectorBackfill", Mode: "vector", TopK: 5}); err == nil || !strings.Contains(err.Error(), "backfill") {
		t.Fatalf("Stage 1 SearchCode(mode=vector) err=%v, want backfill pending error", err)
	}

	// Maintain during Stage 1 must succeed without building vector graph over placeholders.
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("Stage 1 Maintain failed: %v", err)
	}

	// Stage 2: background GPU backfill (SkipEmbeddings=false).
	progressCalls := 0
	st2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{
		SkipEmbeddings: false,
		ProgressFn: func(done, total int) {
			progressCalls++
		},
	})
	if err != nil {
		t.Fatalf("Stage 2 SyncRepo(SkipEmbeddings=false): %v", err)
	}
	if st2.FilesIndexed != 2 || progressCalls == 0 {
		t.Fatalf("Stage 2 expected re-embed of 2 files with progress callbacks, got stats=%+v progressCalls=%d", st2, progressCalls)
	}
	if st.EmbeddingPending("repo") {
		t.Fatalf("expected EmbeddingPending(repo)=false after Stage 2")
	}
	if st.NeedsEmbeddingBackfill() {
		t.Fatalf("expected NeedsEmbeddingBackfill()=false after Stage 2")
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("Stage 2 Maintain failed: %v", err)
	}

	// Both hybrid and vector search must now succeed with real vector scoring.
	for _, mode := range []string{"hybrid", "vector"} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "HybridVectorBackfill",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("Stage 2 SearchCode(mode=%q) failed: %v", mode, err)
		}
		if resp.Mode != mode {
			t.Fatalf("Stage 2 SearchCode(mode=%q) mode=%q", mode, resp.Mode)
		}
		if len(resp.Hits) == 0 {
			t.Fatalf("Stage 2 SearchCode(mode=%q) returned 0 hits", mode)
		}
	}
}
