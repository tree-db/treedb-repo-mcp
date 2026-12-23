package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func warmStoreRepoChunksPreparedSearch(t *testing.T, st *store.Store, query string) {
	t.Helper()
	vecs, err := st.EmbedTexts(context.Background(), [][]byte{[]byte(query)})
	if err != nil {
		t.Fatalf("EmbedTexts(%q): %v", query, err)
	}
	res, err := st.RepoChunks.SearchVectorIndex(collections.VectorIndexSearchOptions{
		IndexName:                 store.VectorIndexName,
		Query:                     vecs[0],
		TopK:                      3,
		EfSearch:                  16,
		QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName:        store.VectorQuantizedIndexName,
		QuantizedRerankCandidates: 8,
	})
	if err != nil || len(res.Results) == 0 {
		t.Fatalf("SearchVectorIndex(RepoChunks): results=%d err=%v", len(res.Results), err)
	}
}

func TestSyncRepoAndSyncRepoPaths_ZeroDeltaHealsPreExistingRepoChunksColumnDebt(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{
		"pkg/alpha.go": "package pkg\nfunc Alpha() string { return \"alpha vector hygiene\" }\n",
		"pkg/beta.go":  "package pkg\nfunc Beta() string { return \"beta vector hygiene\" }\n",
	})

	cfg := config.Config{
		RepoDir:       repoDir,
		DataDir:       filepath.Join(tmp, "data"),
		DisableGitHub: true,
		DisableWatch:  true,
		Embedding: config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 32,
		},
	}
	st, err := store.OpenForDaemon(cfg)
	if err != nil {
		t.Fatalf("store.OpenForDaemon: %v", err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("initial SyncRepo: %v", err)
	}

	// Subcase 1: SyncRepoPaths on an unchanged file after an out-of-band
	// RebuildVectorIndex must NOT poison MarkRepoVectorPolicyHealthy; it must
	// detect and reclaim the superseded RepoChunks .tca segments.
	warmStoreRepoChunksPreparedSearch(t, st, "alpha vector hygiene")
	if _, err := st.RepoChunks.RebuildVectorIndex(store.VectorIndexName); err != nil {
		t.Fatalf("out-of-band RebuildVectorIndex #1: %v", err)
	}
	st.InvalidateRepoVectorPolicyCache()

	if _, err := ingest.SyncRepoPaths(ctx, st, []string{"pkg/alpha.go"}, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("zero-delta SyncRepoPaths: %v", err)
	}
	snap1 := st.InspectStorageHygiene(ctx)
	if snap1.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected 0 reclaimable segments after zero-delta SyncRepoPaths, got %d (%d bytes)",
			snap1.ReclaimableColumnSegments, snap1.ReclaimableColumnBytes)
	}

	// Subcase 2: Zero-delta SyncRepo at startup after an out-of-band
	// RebuildVectorIndex must likewise detect and reclaim superseded segments.
	warmStoreRepoChunksPreparedSearch(t, st, "beta vector hygiene")
	if _, err := st.RepoChunks.RebuildVectorIndex(store.VectorIndexName); err != nil {
		t.Fatalf("out-of-band RebuildVectorIndex #2: %v", err)
	}
	st.InvalidateRepoVectorPolicyCache()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("zero-delta SyncRepo: %v", err)
	}
	snap2 := st.InspectStorageHygiene(ctx)
	if snap2.ReclaimableColumnSegments != 0 {
		t.Fatalf("expected 0 reclaimable segments after zero-delta SyncRepo, got %d (%d bytes)",
			snap2.ReclaimableColumnSegments, snap2.ReclaimableColumnBytes)
	}
}

func TestMultiDaemon_MaintainFleetColumnHygiene_HealsRepoAndGlobalMemoryBeforeHygieneScan(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	files := make(map[string]string, 12)
	for i := 0; i < 12; i++ {
		files[fmt.Sprintf("pkg/f%02d.go", i)] = fmt.Sprintf("package pkg\nfunc F%02d() int { return %d }\n", i, i)
	}
	initTestGitRepo(t, repoDir, files)

	noGH := true
	noWatch := true
	embCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:     "org/hygiene",
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
			Embedding:     &embCfg,
		},
		Repos: []config.RepoEntry{{
			Name:    "org/hygiene",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "hygiene-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	mr, err := md.GetRepo("org/hygiene")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if _, err := mr.Daemon.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("initial TriggerSync: %v", err)
	}

	st := mr.ActiveStore()
	warmStoreRepoChunksPreparedSearch(t, st, "func F00")

	// Induce superseded HNSW generations on the mounted repo store (pinned by
	// both PreparedSearchCache and durable fallback) plus churn on global-memory.
	for i := 0; i < 2; i++ {
		if _, err := st.RepoChunks.RebuildVectorIndex(store.VectorIndexName); err != nil {
			t.Fatalf("RebuildVectorIndex(%d): %v", i, err)
		}
	}
	if gm := md.GlobalMemory(); gm != nil {
		for i := 0; i < 5; i++ {
			rec, err := gm.Retain(ctx, memory.RetainInput{
				Namespace: "global",
				Title:     fmt.Sprintf("Fleet hygiene note %d", i),
				Body:      fmt.Sprintf("Testing global-memory compaction in fleet sweep %d", i),
				Kind:      "fact",
			})
			if err != nil {
				t.Fatalf("GlobalMemory.Retain(%d): %v", i, err)
			}
			if i < 4 {
				if _, err := gm.Invalidate(ctx, memory.InvalidateInput{ID: rec.ID, Reason: "test churn"}); err != nil {
					t.Fatalf("GlobalMemory.Invalidate(%d): %v", i, err)
				}
			}
		}
	}

	// Prime Daemon's cached DiskUsageBytes before fleet column hygiene runs so we
	// verify invalidateStorageCache() refreshes Status().DiskUsageBytes immediately.
	diskBefore := mr.Daemon.Status().DiskUsageBytes
	segsBefore, err := store.CountDBColumnAssetSegmentFilesContext(ctx, st.Config().DBDir())
	if err != nil {
		t.Fatalf("CountDBColumnAssetSegmentFilesContext before: %v", err)
	}

	md.maintainFleetColumnHygiene(ctx)

	rep, err := md.CollectFleetStorageHygiene(ctx)
	if err != nil {
		t.Fatalf("CollectFleetStorageHygiene: %v", err)
	}
	for _, w := range rep.Warnings {
		if w.Kind != "vma_map_pressure" && w.Kind != "open_fd_pressure" {
			t.Fatalf("expected 0 DB storage hygiene warnings after maintainFleetColumnHygiene, got %+v", rep.Warnings)
		}
	}
	segsAfter, err := store.CountDBColumnAssetSegmentFilesContext(ctx, st.Config().DBDir())
	if err != nil {
		t.Fatalf("CountDBColumnAssetSegmentFilesContext after: %v", err)
	}
	if segsAfter >= segsBefore {
		t.Fatalf("expected repo .tca segment files to shrink (%d -> %d)", segsBefore, segsAfter)
	}
	diskAfter := mr.Daemon.Status().DiskUsageBytes
	if diskAfter >= diskBefore {
		t.Fatalf("expected refreshed Daemon.Status().DiskUsageBytes < %d after reclamation, got %d", diskBefore, diskAfter)
	}

	// Verify live repo files and vector search remain healthy, and a second
	// maintainFleetColumnHygiene pass is an idempotent no-op.
	if _, err := os.Stat(filepath.Join(repoDir, "pkg/f00.go")); err != nil {
		t.Fatalf("stat repo file: %v", err)
	}
	warmStoreRepoChunksPreparedSearch(t, st, "func F01")
	if st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected NeedsColumnHygiene=false after fleet hygiene sweep")
	}
	md.maintainFleetColumnHygiene(ctx)
}

func TestMultiDaemon_TryAcquireMaintainSlot_NonBlockingWhenBusy(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir, map[string]string{
		"pkg/busy.go": "package pkg\nfunc Busy() int { return 1 }\n",
	})

	noGH := true
	noWatch := true
	embCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:     "org/busy",
		ControlDBDir:    filepath.Join(tmp, "control-db"),
		DisableTracesDB: true,
		Defaults: config.RepoSettings{
			DisableGitHub: &noGH,
			DisableWatch:  &noWatch,
			Embedding:     &embCfg,
		},
		Repos: []config.RepoEntry{{
			Name:    "org/busy",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "busy-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	resolved, sock, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
	md, err := NewMultiWithRegistry(regPath, reg, resolved, sock, httpAddr, Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	mr, err := md.GetRepo("org/busy")
	if err != nil {
		t.Fatalf("GetRepo: %v", err)
	}
	if _, err := mr.Daemon.TriggerSync(ctx, true, false, false); err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}

	// Induce column hygiene debt on org/busy, then hold the shared fleet
	// maintenance semaphore token; maintainFleetColumnHygiene must skip
	// immediately without blocking while notifyAndPruneLeasesOnce remains fast.
	st := mr.ActiveStore()
	warmStoreRepoChunksPreparedSearch(t, st, "func Busy")
	if _, err := st.RepoChunks.RebuildVectorIndex(store.VectorIndexName); err != nil {
		t.Fatalf("RebuildVectorIndex: %v", err)
	}
	if !st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected NeedsColumnHygiene=true before busy sweep")
	}

	releaseSem, ok := mr.Daemon.acquireMaintainSlot(ctx)
	if !ok {
		t.Fatalf("acquireMaintainSlot failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		md.maintainFleetColumnHygiene(ctx)
		md.notifyAndPruneLeasesOnce(ctx)
	}()
	<-done
	releaseSem()

	// Debt was deferred while the token was held, and heals as soon as the token frees.
	if !st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected NeedsColumnHygiene to remain true when maintainSem was busy")
	}
	md.maintainFleetColumnHygiene(ctx)
	if st.NeedsColumnHygiene(ctx) {
		t.Fatalf("expected NeedsColumnHygiene=false once maintainSem freed")
	}
}
