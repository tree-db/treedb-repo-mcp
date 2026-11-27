package ingest_test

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

	"github.com/snissn/gomap/TreeDB/collections/embedding"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const benchEmbedProviderName = "bench_det_fast"

var registerBenchEmbedOnce sync.Once

type benchDeterministicEmbedder struct {
	dims int
}

func (e *benchDeterministicEmbedder) Dimensions() int { return e.dims }

func (e *benchDeterministicEmbedder) EmbedBatch(ctx context.Context, texts [][]byte) ([][]float32, error) {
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

func ensureBenchEmbedProvider() {
	registerBenchEmbedOnce.Do(func() {
		_ = embedding.DefaultRegistry().Register(benchEmbedProviderName, func(cfg embedding.Config) (embedding.Embedder, error) {
			return &benchDeterministicEmbedder{dims: cfg.Dimensions}, nil
		})
	})
}

func prepare1024ChunkRepoFixture(b *testing.B) string {
	b.Helper()
	repoDir := b.TempDir()
	const numFiles = 1024
	for i := 0; i < numFiles; i++ {
		dir := filepath.Join(repoDir, fmt.Sprintf("section_%02d", i%16))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		body := fmt.Sprintf(
			"# Research Note %04d\n\n## Lattice Transport %02d\n\n"+
				"Deterministic analysis of elastic electron carrier dispersion, reciprocal waveguide coupling, "+
				"and Bell inequality CHSH witness bounds for configuration alpha_%04d beta_%02d.\n\n"+
				"Measured phase stability and residual variance across run %d confirm consistent convergence.\n",
			i, i%32, i, i%64, i,
		)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("note_%04d.md", i)), []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	return repoDir
}

func BenchmarkIngest1024Chunks768d(b *testing.B) {
	ensureBenchEmbedProvider()
	repoDir := prepare1024ChunkRepoFixture(b)
	ctx := context.Background()

	var totalDiskBytes int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		cfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			b.Fatal(err)
		}
		cfg.DataDir = filepath.Join(b.TempDir(), fmt.Sprintf("bench-ingest-%d", i))
		cfg.DisableGitHub = true
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   benchEmbedProviderName,
			Dimensions: 768,
		}
		st, err := store.Open(cfg, false)
		if err != nil {
			b.Fatalf("store.Open: %v", err)
		}
		b.StartTimer()

		stats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 128})
		if err != nil {
			b.Fatalf("SyncRepo: %v", err)
		}
		if stats.ChunksWritten != 1024 {
			b.Fatalf("expected 1024 chunks written, got %+v", stats)
		}

		b.StopTimer()
		if err := st.Close(); err != nil {
			b.Fatalf("store.Close: %v", err)
		}
		totalDiskBytes += dirSizeBytes(cfg.DBDir())
	}
	b.ReportMetric(float64(totalDiskBytes)/float64(b.N), "db_bytes/op")
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}
