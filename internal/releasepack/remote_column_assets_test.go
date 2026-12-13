package releasepack

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestFetchRemoteRange_VectorAndColumnAssetsOverHTTPRange(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	files := map[string]string{
		"pilot_wave.go": `package physics

// QuantumGuidanceField computes pilot-wave guidance over elastic substrate modes.
func QuantumGuidanceField(amplitude float64) float64 {
	return amplitude * 1.6180339
}
`,
		"storage_engine.go": `package storage

// RemoteRangeVectorSearch streams column_assets packs over HTTP Range requests.
func RemoteRangeVectorSearch(query string) string {
	return "range:" + query
}
`,
	}
	for i := 0; i < 16; i++ {
		files[fmt.Sprintf("pad_%02d.go", i)] = fmt.Sprintf(
			"package pad\n\n// PadVectorDoc%02d provides filler payload %s.\nfunc PadVectorDoc%02d() int { return %d }\n",
			i, strings.Repeat("vector-column-asset-filler-payload-", 16), i, i,
		)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	embedCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}
	dataDir := t.TempDir()
	cfg := config.Config{
		RepoDir:       repoDir,
		DataDir:       dataDir,
		GitHubRepo:    "acme/vector-demo",
		DisableGitHub: true,
		Embedding:     embedCfg,
	}
	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW store: %v", err)
	}

	outDir := t.TempDir()
	packRes, err := PackPhysicalStore(ctx, PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		Repo:             "acme/vector-demo",
		Tag:              "treedb-index-latest",
		IndexedSHA:       "abcdef0123456789abcdef0123456789abcdef01",
		EmbedProvider:    embedCfg.Provider,
		EmbedDims:        embedCfg.Dimensions,
		EmbedFingerprint: embedCfg.Fingerprint(),
		EmitRemoteLayout: true,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore(EmitRemoteLayout): %v", err)
	}

	var hasRemoteLog, hasRemoteCol bool
	for _, seg := range packRes.Manifest.RemoteSegments {
		if IsRemoteValueLogPath(seg.Path) {
			hasRemoteLog = true
		}
		if IsRemoteColumnAssetPath(seg.Path) {
			hasRemoteCol = true
		}
	}
	if !hasRemoteLog || !hasRemoteCol {
		t.Fatalf("expected both remote .log and remote column_assets/ entries in manifest.RemoteSegments, got log=%v col=%v (total=%d)",
			hasRemoteLog, hasRemoteCol, len(packRes.Manifest.RemoteSegments))
	}

	var colAssetRangeReqs atomic.Int64
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/")
		if rel == ManifestFileName {
			http.ServeFile(w, r, packRes.ManifestPath)
			return
		}
		if strings.HasPrefix(rel, "treedb/") {
			if strings.HasPrefix(rel, "treedb/column_assets/") && r.Header.Get("Range") != "" {
				colAssetRangeReqs.Add(1)
			}
			http.ServeFile(w, r, filepath.Join(dataDir, filepath.FromSlash(rel)))
			return
		}
		http.NotFound(w, r)
	}))
	defer httpSrv.Close()

	cacheDir := t.TempDir()
	rr, err := FetchRemoteRange(ctx, FetchRemoteRangeOptions{
		FetchOptions: FetchOptions{
			Spec:                     httpSrv.URL,
			CacheDir:                 cacheDir,
			Yes:                      true,
			ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
		},
		BlockSize:      64 << 10,
		CacheBytes:     4 << 20,
		DiskCacheBytes: 16 << 20,
	})
	if err != nil {
		t.Fatalf("FetchRemoteRange: %v", err)
	}
	defer rr.CloseReaders()

	if len(rr.RemoteSegments) == 0 {
		t.Fatalf("expected non-empty RemoteSegments")
	}
	if len(rr.RemoteColumnAssets) == 0 {
		t.Fatalf("expected non-empty RemoteColumnAssets")
	}

	// Verify 0 local .log files and 0 local column_assets/ files exist on disk.
	assertZeroLocalLogFiles(t, rr.PackDir)
	if _, err := os.Stat(filepath.Join(rr.PackDir, "treedb", "column_assets")); !os.IsNotExist(err) {
		t.Fatalf("expected treedb/column_assets/ to be absent locally in remote-range cache dir, got err=%v", err)
	}

	roCfg := config.ReadOnlyPackConfig(rr.PackDir, rr.Repo, rr.Tag)
	roCfg.Embedding = embedCfg
	roStore, err := store.OpenReadOnlyWithRemoteAssets(roCfg, rr.RemoteSegments, rr.RemoteColumnAssets)
	if err != nil {
		t.Fatalf("OpenReadOnlyWithRemoteAssets: %v", err)
	}
	defer roStore.Close()

	eng := search.NewEngine(roStore)
	for _, mode := range []string{"vector", "hybrid"} {
		res, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "pilot-wave guidance elastic substrate modes",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("SearchCode(mode=%s): %v", mode, err)
		}
		if len(res.Hits) == 0 {
			t.Fatalf("SearchCode(mode=%s) returned 0 hits", mode)
		}
		found := false
		for _, h := range res.Hits {
			if h.Path == "pilot_wave.go" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("SearchCode(mode=%s) did not return pilot_wave.go; hits=%+v", mode, res.Hits)
		}
	}

	if got := colAssetRangeReqs.Load(); got == 0 {
		t.Fatalf("expected HTTP Range requests to treedb/column_assets/ during vector/hybrid search, got 0")
	}
	stats := rr.AggregateRangeStats()
	if stats.Requests == 0 || stats.BytesFetched == 0 {
		t.Fatalf("expected non-zero aggregate HTTP Range stats, got %+v", stats)
	}
}
