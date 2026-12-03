package search_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func countColumnAssetSegmentFiles(t *testing.T, dbDir, colName string) int {
	t.Helper()
	segDir := filepath.Join(dbDir, "column_assets", colName, "column-assets", "assets", "segments")
	entries, err := os.ReadDir(segDir)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", segDir, err)
	}
	count := 0
	for _, e := range entries {
		if !e.IsDir() {
			count++
		}
	}
	return count
}

func TestIncrementalSyncPreservesLiveVectorAndHybridSearch(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	docPath := filepath.Join(repoDir, "notes.md")
	if err := os.WriteFile(docPath, []byte("# Initial Pilot Wave Note\n\nQuantum guidance distributes kinetic energy across elastic modes.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = "snissn/test-physics"
	cfg.DisableGitHub = false
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)

	assertCodeHitsContain := func(stage, query, wantPath string) {
		t.Helper()
		for _, mode := range []string{"vector", "hybrid"} {
			resp, err := eng.SearchCode(ctx, search.CodeOptions{
				Query: query,
				Mode:  mode,
				TopK:  5,
			})
			if err != nil {
				t.Fatalf("%s SearchCode(mode=%s): %v", stage, mode, err)
			}
			found := false
			for _, h := range resp.Hits {
				if h.Path == wantPath {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s SearchCode(mode=%s) hits=%+v missing expected path %q", stage, mode, resp.Hits, wantPath)
			}
		}
	}

	assertCodeHitsContain("after initial SyncRepo", "quantum guidance kinetic energy", "notes.md")

	// Incremental full-walk SyncRepo after editing a file must rebuild the
	// column_graph vector index so vector/hybrid queries stay live without
	// waiting for Maintain().
	if err := os.WriteFile(docPath, []byte("# Updated Pilot Wave Note\n\nSuperfluid vortex momentum transfer and chiral phonon dispersion.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("incremental SyncRepo: %v", err)
	}
	assertCodeHitsContain("after incremental SyncRepo", "superfluid vortex chiral phonon", "notes.md")

	// Incremental SyncRepoPaths (fsnotify add) must keep vector and hybrid
	// search live and surface the newly added file.
	extraPath := filepath.Join(repoDir, "extra.md")
	if err := os.WriteFile(extraPath, []byte("# Bell Nonlocality Bound\n\nCommon-past preparation constrains local measurement correlations.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"extra.md"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("incremental SyncRepoPaths add: %v", err)
	}
	assertCodeHitsContain("after incremental SyncRepoPaths add", "common-past preparation measurement correlations", "extra.md")

	// Incremental SyncRepoPaths (fsnotify delete) must rebuild and remove the
	// deleted file from vector/hybrid results.
	if err := os.Remove(extraPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"extra.md"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("incremental SyncRepoPaths delete: %v", err)
	}
	for _, mode := range []string{"vector", "hybrid"} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "common-past preparation measurement correlations",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("after SyncRepoPaths delete SearchCode(mode=%s): %v", mode, err)
		}
		for _, h := range resp.Hits {
			if h.Path == "extra.md" {
				t.Fatalf("after SyncRepoPaths delete SearchCode(mode=%s) still returned deleted extra.md", mode)
			}
		}
	}

	// Online-delta & self-healing test: insert directly into RepoChunks without
	// calling RebuildVectorIndexes; with OnlineDeltaMaxVectors > 0, online_delta
	// serves the new vector live immediately under quantized_rerank, and a
	// zero-delta SyncRepo keeps the index consistent.
	vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte("direct stale mutation test")})
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	rawDoc, err := json.Marshal(map[string]any{
		"id":            "direct.md#0",
		"path":          "direct.md",
		"title":         "Direct",
		"heading":       "",
		"body":          "direct stale mutation test",
		"chunk_parent":  "direct.md",
		"chunk_ordinal": 0,
		"meta":          map[string]any{"updated_at": time.Now().Unix()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, [][]byte{[]byte("direct.md#0")}, [][]byte{rawDoc}, vecs); err != nil {
		t.Fatalf("direct InsertBatchWithVectors: %v", err)
	}
	statusBefore, err := st.RepoChunks.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("VectorIndexStatus before heal: %v", err)
	}
	if !statusBefore.OnlineDeltaActive || statusBefore.OnlineDeltaVectors != 1 {
		t.Fatalf("expected active online_delta with 1 vector after direct mutation, got %+v", statusBefore)
	}
	assertCodeHitsContain("via online_delta before SyncRepo", "direct stale mutation test", "direct.md")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("self-healing SyncRepo: %v", err)
	}
	assertCodeHitsContain("after self-healing SyncRepo", "superfluid vortex chiral phonon", "notes.md")
	// Remove direct.md#0 cleanly so the final empty-repo check below starts clean.
	if _, err := st.RepoChunks.DeleteBatch([][]byte{[]byte("direct.md#0")}); err != nil {
		t.Fatalf("delete direct.md#0: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo after direct cleanup: %v", err)
	}

	// GitHub cache sync path (SyncGitHub with fromCacheOnly=true) must leave
	// both gh_items and gh_comments live for vector and hybrid SearchGitHub.
	ghItem := ingest.GitHubItem{
		Kind:      "issue",
		Number:    42,
		Title:     "Cosmological torsion bound",
		Body:      "Analyze spin-torsion coupling and birefringence limits.",
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/snissn/test-physics/issues/42",
		CreatedAt: time.Now().UTC().Add(-time.Hour),
		UpdatedAt: time.Now().UTC(),
		Comments: []ingest.GitHubComment{{
			ID:          "IC_1",
			CommentKind: "issue_comment",
			Author:      "bob",
			Body:        "Birefringence constraint tightens under axial torsion.",
			URL:         "https://github.com/snissn/test-physics/issues/42#issuecomment-1",
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		}},
	}
	if err := ingest.AppendGitHubCache(cfg.GitHubCacheDir(), []ingest.GitHubItem{ghItem}); err != nil {
		t.Fatalf("AppendGitHubCache: %v", err)
	}
	if _, err := ingest.SyncGitHub(ctx, st, nil, true); err != nil {
		t.Fatalf("SyncGitHub fromCacheOnly: %v", err)
	}
	for _, mode := range []string{"vector", "hybrid"} {
		resp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
			Query: "spin-torsion coupling birefringence limits",
			Scope: "all",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("after SyncGitHub SearchGitHub(mode=%s): %v", mode, err)
		}
		if len(resp.Hits) == 0 {
			t.Fatalf("after SyncGitHub SearchGitHub(mode=%s) returned 0 hits", mode)
		}
	}

	// Verify ColumnAssetGC bounds superseded column_assets segments across
	// repeated edit + rebuild + Maintain cycles.
	var segsCycle1 int
	for cycle := 0; cycle < 4; cycle++ {
		body := "# Cycle Note\n\nCycle content iteration with chiral phonon dispersion and torsion coupling " + string(rune('A'+cycle)) + "\n"
		if err := os.WriteFile(docPath, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("cycle %d SyncRepo: %v", cycle, err)
		}
		if _, err := st.Maintain(ctx, true, true); err != nil {
			t.Fatalf("cycle %d Maintain: %v", cycle, err)
		}
		assertCodeHitsContain("after cycle Maintain", "chiral phonon dispersion", "notes.md")
		// After the search above refreshes any cached prepared search handle to
		// the latest generation, a follow-up Maintain GC pass must reclaim the
		// previous generation's unpinned assets, keeping segment count bounded.
		if cycle == 3 {
			if _, err := st.Maintain(ctx, false, false); err != nil {
				t.Fatalf("final settle Maintain: %v", err)
			}
			dry, err := st.RepoChunks.ColumnAssetGC(ctx, collections.ColumnAssetGCOptions{DryRun: true})
			if err != nil {
				t.Fatalf("final ColumnAssetGC(DryRun): %v", err)
			}
			if dry.SegmentsEligible != 0 {
				t.Fatalf("expected 0 reclaimable column_assets segments after settle GC, got %+v", dry)
			}
		}
		segs := countColumnAssetSegmentFiles(t, cfg.DBDir(), store.ColRepoChunks)
		if cycle == 1 {
			segsCycle1 = segs
		} else if cycle > 1 && segs > segsCycle1+4 {
			t.Fatalf("cycle %d repo_chunks column_assets segments grew unbounded: %d (cycle1=%d)", cycle, segs, segsCycle1)
		}
	}

	// Deleting all repo files must keep vector/hybrid search returning 0 hits
	// cleanly rather than failing with column_graph_rebuild_needed.
	if err := os.Remove(docPath); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("empty repo SyncRepo: %v", err)
	}
	for _, mode := range []string{"vector", "hybrid"} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "chiral phonon dispersion",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("after deleting all files SearchCode(mode=%s): %v", mode, err)
		}
		if len(resp.Hits) != 0 {
			t.Fatalf("expected 0 hits after deleting all files (mode=%s), got %d", mode, len(resp.Hits))
		}
	}
}
