package search_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections"
	"github.com/snissn/gomap/TreeDB/collections/embedding"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const searchBenchEmbedProviderName = "search_bench_det_fast"

var registerSearchBenchEmbedOnce sync.Once

type searchBenchEmbedder struct {
	dims int
}

func (e *searchBenchEmbedder) Dimensions() int { return e.dims }

func (e *searchBenchEmbedder) EmbedBatch(ctx context.Context, texts [][]byte) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		h := fnv.New64a()
		_, _ = h.Write(text)
		seed := h.Sum64()
		vec := make([]float32, e.dims)
		var sumSq float64
		var buf [8]byte
		for d := 0; d < e.dims; d++ {
			seed ^= seed << 13
			seed ^= seed >> 7
			seed ^= seed << 17
			binary.LittleEndian.PutUint64(buf[:], seed)
			v := float32(int16(binary.LittleEndian.Uint16(buf[:2]))) / 32768.0
			vec[d] = v
			sumSq += float64(v) * float64(v)
		}
		if sumSq > 0 {
			inv := float32(1.0 / math.Sqrt(sumSq))
			for d := range vec {
				vec[d] *= inv
			}
		}
		out[i] = vec
	}
	return out, nil
}

func ensureSearchBenchEmbedProvider() {
	registerSearchBenchEmbedOnce.Do(func() {
		_ = embedding.DefaultRegistry().Register(searchBenchEmbedProviderName, func(cfg embedding.Config) (embedding.Embedder, error) {
			return &searchBenchEmbedder{dims: cfg.Dimensions}, nil
		})
	})
}

func openBenchStore1024Chunks768d(b *testing.B) (*store.Store, *search.Engine) {
	b.Helper()
	ensureSearchBenchEmbedProvider()
	ctx := context.Background()
	repoDir := b.TempDir()
	const numFiles = 1024
	for i := 0; i < numFiles; i++ {
		dir := filepath.Join(repoDir, fmt.Sprintf("topic_%02d", i%16))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		body := fmt.Sprintf(
			"# Topic %04d\n\n## Elastic Electron Dispersion %02d\n\n"+
				"Analysis of elastic electron carrier propagation, photonic lattice waveguide resonance, "+
				"and Bell CHSH correlation bounds for experiment exp_%04d cluster_%02d.\n",
			i, i%32, i, i%16,
		)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("doc_%04d.md", i)), []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg.DataDir = filepath.Join(b.TempDir(), "bench-search-data")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   searchBenchEmbedProviderName,
		Dimensions: 768,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 128}); err != nil {
		_ = st.Close()
		b.Fatalf("SyncRepo: %v", err)
	}
	if _, err := st.Maintain(ctx, true, false); err != nil {
		_ = st.Close()
		b.Fatalf("Maintain: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })
	return st, search.NewEngine(st)
}

func BenchmarkSearchHybridTop10_768d(b *testing.B) {
	st, eng := openBenchStore1024Chunks768d(b)
	ctx := context.Background()
	const query = "elastic electron photonic lattice waveguide resonance"

	// Measure recall@10 parity between exact and quantized_rerank outside the timed loop.
	exactVecRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:      query,
		Mode:       "vector",
		VectorMode: config.VectorModeExact,
		TopK:       10,
	})
	if err != nil || len(exactVecRes.Hits) != 10 {
		b.Fatalf("warmup exact vector search: hits=%d err=%v", len(exactVecRes.Hits), err)
	}
	quantVecRes, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:      query,
		Mode:       "vector",
		VectorMode: config.VectorModeQuantizedRerank,
		TopK:       10,
	})
	if err != nil || len(quantVecRes.Hits) != 10 {
		b.Fatalf("warmup quantized_rerank vector search: hits=%d err=%v", len(quantVecRes.Hits), err)
	}
	exactSet := make(map[string]struct{}, len(exactVecRes.Hits))
	for _, h := range exactVecRes.Hits {
		exactSet[h.ID] = struct{}{}
	}
	overlap := 0
	for _, h := range quantVecRes.Hits {
		if _, ok := exactSet[h.ID]; ok {
			overlap++
		}
	}
	recallAt10 := float64(overlap) / float64(len(exactVecRes.Hits))

	cases := []struct {
		name       string
		mode       string
		vectorMode string
	}{
		{name: "hybrid_quantized_rerank", mode: "hybrid", vectorMode: config.VectorModeQuantizedRerank},
		{name: "hybrid_exact", mode: "hybrid", vectorMode: config.VectorModeExact},
		{name: "vector_quantized_rerank", mode: "vector", vectorMode: config.VectorModeQuantizedRerank},
		{name: "vector_exact", mode: "vector", vectorMode: config.VectorModeExact},
		{name: "lexical", mode: "lexical", vectorMode: ""},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			opts := search.CodeOptions{
				Query:      query,
				Mode:       tc.mode,
				VectorMode: tc.vectorMode,
				TopK:       10,
			}
			// Warm prepared search caches before timing.
			warm, err := eng.SearchCode(ctx, opts)
			if err != nil {
				b.Fatalf("warmup %s: %v", tc.name, err)
			}
			if len(warm.Hits) == 0 {
				b.Fatalf("warmup %s returned 0 hits", tc.name)
			}
			if warm.HybridStats != nil && warm.HybridStats.EmbeddingOutputBytes != 0 {
				b.Fatalf("expected EmbeddingOutputBytes==0, got %d", warm.HybridStats.EmbeddingOutputBytes)
			}

			// Measure actual projected TreeDB document payload bytes for these top-K hits outside timing.
			hitIDs := make([][]byte, len(warm.Hits))
			for i, h := range warm.Hits {
				hitIDs[i] = []byte(h.ID)
			}
			view, err := st.RepoChunks.OpenCollectionReadView()
			if err != nil {
				b.Fatalf("OpenCollectionReadView: %v", err)
			}
			fetched, err := view.FetchDocumentsByID(hitIDs, collections.DocumentFetchOptions{
				ExcludePaths: []string{"embedding"},
			})
			_ = view.Close()
			if err != nil {
				b.Fatalf("FetchDocumentsByID: %v", err)
			}
			var docBytesPerQuery int
			for _, r := range fetched.Results {
				docBytesPerQuery += len(r.Document)
			}

			b.ReportAllocs()
			b.ResetTimer()
			var embedBytes uint64
			for i := 0; i < b.N; i++ {
				res, err := eng.SearchCode(ctx, opts)
				if err != nil {
					b.Fatalf("%s: %v", tc.name, err)
				}
				if res.HybridStats != nil {
					embedBytes += res.HybridStats.EmbeddingOutputBytes
				}
			}
			b.StopTimer()
			if embedBytes != 0 {
				b.Fatalf("expected zero embedding output bytes, got %d", embedBytes)
			}
			b.ReportMetric(float64(docBytesPerQuery), "doc_bytes/op")
			b.ReportMetric(float64(embedBytes)/float64(b.N), "embed_bytes/op")
			if tc.mode == "vector" && tc.vectorMode == config.VectorModeQuantizedRerank {
				b.ReportMetric(recallAt10, "recall@10_vs_exact")
			}
		})
	}
}
