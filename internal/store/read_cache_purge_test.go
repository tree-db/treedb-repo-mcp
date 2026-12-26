package store_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"treedb.dev/collections"
)

func TestStorePurgeReadCaches_ReclaimsAndRewarms(t *testing.T) {
	var nilStore *store.Store
	if nilStore.HasRetainedReadCaches() {
		t.Fatalf("nil Store reported retained read caches")
	}
	nilStore.PurgeReadCaches()

	tmp := t.TempDir()
	cfg := config.Config{
		DataDir:       filepath.Join(tmp, "repo-db"),
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.OpenForDaemon(cfg)
	if err != nil {
		t.Fatalf("OpenForDaemon: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = st.Close()
		}
	}()

	const docCount = 48
	docs := make([][]byte, docCount)
	ids := make([][]byte, docCount)
	payload := strings.Repeat("func exampleSymbolForReadCachePurgeTest() int { return 42 }\n", 32)
	for i := 0; i < docCount; i++ {
		id := []byte(fmt.Sprintf("chunk-%04d", i))
		raw := []byte(fmt.Sprintf(`{"id":%q,"path":"pkg/file_%02d.go","text":%q}`, string(id), i, payload))
		ids[i] = id
		docs[i] = raw
		if _, err := doccodec.InsertJSON(st.RepoChunks, id, raw); err != nil {
			t.Fatalf("InsertJSON(%s): %v", id, err)
		}
	}
	if err := st.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}

	// Warm both outer-leaf and grouped-frame read caches via point reads.
	for i := 0; i < docCount; i++ {
		got, err := doccodec.GetJSON(st.RepoChunks, ids[i])
		if err != nil {
			t.Fatalf("GetJSON(%s): %v", ids[i], err)
		}
		if len(got) == 0 || !bytes.Contains(got, []byte("exampleSymbolForReadCachePurgeTest")) {
			t.Fatalf("unexpected GetJSON(%s) payload: %q", ids[i], string(got))
		}
	}
	if !st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == true after warming reads")
	}

	st.PurgeReadCaches()
	if st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == false immediately after PurgeReadCaches()")
	}

	// Second purge on an already-empty store is an idempotent O(1) no-op.
	st.PurgeReadCaches()
	if st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == false after second PurgeReadCaches()")
	}

	// Subsequent reads transparently re-warm caches and preserve exact data parity.
	for i := 0; i < docCount; i++ {
		got, err := doccodec.GetJSON(st.RepoChunks, ids[i])
		if err != nil {
			t.Fatalf("GetJSON after purge (%s): %v", ids[i], err)
		}
		if !bytes.Contains(got, []byte(fmt.Sprintf("pkg/file_%02d.go", i))) {
			t.Fatalf("GetJSON(%s) after purge missing path: %q", ids[i], string(got))
		}
	}
	if !st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == true after re-warming reads")
	}

	// Concurrent readers + PurgeReadCaches under -race.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for iter := 0; iter < 32; iter++ {
				idx := (worker*13 + iter) % docCount
				got, rErr := doccodec.GetJSON(st.RepoChunks, ids[idx])
				if rErr != nil {
					t.Errorf("concurrent GetJSON(%s): %v", ids[idx], rErr)
					return
				}
				if len(got) == 0 {
					t.Errorf("concurrent GetJSON(%s) returned empty payload", ids[idx])
					return
				}
			}
		}(g)
	}
	for p := 0; p < 16; p++ {
		_ = st.HasRetainedReadCaches()
		st.PurgeReadCaches()
	}
	wg.Wait()

	closed = true
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st.HasRetainedReadCaches() {
		t.Fatalf("closed Store reported retained read caches")
	}
	st.PurgeReadCaches()
}

func TestStorePurgeReadCaches_ReleasesColumnAssetMmapsAndPreparedVectorCaches(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for i := 0; i < 8; i++ {
		body := fmt.Sprintf("package sample\n\n// ChiralPhononVectorPurge%d exercises vector column-asset mmaps.\nfunc ChiralPhononVectorPurge%d() int { return %d }\n", i, i, i)
		if err := os.WriteFile(filepath.Join(repoDir, fmt.Sprintf("f_%02d.go", i)), []byte(body), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(tmp, "repo-db")
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 16,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("Maintain: %v", err)
	}

	qVec, err := st.EmbedQuery(ctx, "ChiralPhononVectorPurge0")
	if err != nil {
		t.Fatalf("EmbedQuery: %v", err)
	}
	searchOpts := collections.VectorIndexSearchOptions{
		Context:                   ctx,
		IndexName:                 store.VectorIndexName,
		Query:                     qVec,
		TopK:                      3,
		EfSearch:                  32,
		QueryMode:                 collections.VectorIndexQueryModeQuantizedRerank,
		QuantizedIndexName:        store.VectorQuantizedIndexName,
		QuantizedRerankCandidates: 8,
		StatsMode:                 collections.VectorIndexSearchStatsModeProduction,
	}

	// 1. Warm prepared vector search cache + .tca mmaps via SearchVectorIndexWithBuffer
	// (matching Store.WarmupVectorIndex and search.Engine), then confirm a second
	// search hits the prepared vector search cache.
	var buf collections.VectorIndexSearchBuffer
	resp1, err := st.RepoChunks.SearchVectorIndexWithBuffer(searchOpts, &buf)
	if err != nil || len(resp1.Results) == 0 {
		t.Fatalf("SearchVectorIndexWithBuffer warmup: len=%d err=%v", len(resp1.Results), err)
	}
	wantTopID := string(resp1.Results[0].ID)
	buf.Reset()
	resp2, err := st.RepoChunks.SearchVectorIndexWithBuffer(searchOpts, &buf)
	if err != nil || len(resp2.Results) == 0 {
		t.Fatalf("SearchVectorIndexWithBuffer hit check: len=%d err=%v", len(resp2.Results), err)
	}
	if resp2.Stats.HNSWSearchPackCacheHits == 0 {
		t.Fatalf("expected HNSWSearchPackCacheHits > 0 before purge, got hits=%d misses=%d builds=%d",
			resp2.Stats.HNSWSearchPackCacheHits, resp2.Stats.HNSWSearchPackCacheMisses, resp2.Stats.HNSWSearchPackCacheBuilds)
	}

	// 2. A single PurgeReadCaches() call must close prepared vector search
	// caches BEFORE purging CollectionManager .tca mmap/header caches so zero
	// unreferenced .tca mmaps remain afterward (HasRetainedReadCaches() == false)
	// and the prepared vector search cache is genuinely invalidated.
	st.PurgeReadCaches()
	if st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == false immediately after PurgeReadCaches()")
	}

	buf.Reset()
	resp3, err := st.RepoChunks.SearchVectorIndexWithBuffer(searchOpts, &buf)
	if err != nil || len(resp3.Results) != len(resp1.Results) || string(resp3.Results[0].ID) != wantTopID {
		t.Fatalf("SearchVectorIndexWithBuffer post-purge re-warm: len=%d want=%d err=%v", len(resp3.Results), len(resp1.Results), err)
	}
	if resp3.Stats.HNSWSearchPackCacheMisses == 0 {
		t.Fatalf("expected prepared vector search cache to be closed by PurgeReadCaches() (HNSWSearchPackCacheMisses > 0), got hits=%d misses=%d builds=%d",
			resp3.Stats.HNSWSearchPackCacheHits, resp3.Stats.HNSWSearchPackCacheMisses, resp3.Stats.HNSWSearchPackCacheBuilds)
	}

	// 3. Even when prepared vector search handles are already closed (leaving
	// refs==0 .tca mmaps in globalColumnAssetMmapPool while backend leaf/frame
	// caches are empty), HasRetainedReadCaches() must report true via s.manager
	// and PurgeReadCaches() must reclaim them.
	if err := st.RepoChunks.CloseVectorIndexPreparedSearchCache(); err != nil {
		t.Fatalf("CloseVectorIndexPreparedSearchCache: %v", err)
	}
	if !st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == true when unreferenced .tca mmaps remain in CollectionManager pool")
	}
	st.PurgeReadCaches()
	if st.HasRetainedReadCaches() {
		t.Fatalf("expected HasRetainedReadCaches() == false after purging unreferenced .tca mmaps")
	}
}
