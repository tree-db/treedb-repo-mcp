package search_test

import (
	"context"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

func BenchmarkHybridSearchCandidateBudget(b *testing.B) {
	_, eng := openBenchStore1024Chunks768d(b)
	ctx := context.Background()
	const query = "elastic electron photonic lattice waveguide resonance"

	cases := []struct {
		name   string
		topK   int
		topDir string
	}{
		{name: "top3_unfiltered", topK: 3},
		{name: "top10_unfiltered", topK: 10},
		{name: "top3_filtered_top_dir", topK: 3, topDir: "topic_00"},
		{name: "top10_filtered_top_dir", topK: 10, topDir: "topic_00"},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			opts := search.CodeOptions{
				Query:      query,
				Mode:       "hybrid",
				VectorMode: config.VectorModeQuantizedRerank,
				TopDir:     tc.topDir,
				TopK:       tc.topK,
			}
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

			b.ReportAllocs()
			b.ResetTimer()
			var candReqTotal, candExamTotal, rerankTotal, embedBytes uint64
			for i := 0; i < b.N; i++ {
				res, err := eng.SearchCode(ctx, opts)
				if err != nil {
					b.Fatalf("%s: %v", tc.name, err)
				}
				if res.HybridStats != nil {
					candReqTotal += res.HybridStats.VectorCandidatesRequested
					candExamTotal += res.HybridStats.VectorCandidatesExamined
					rerankTotal += res.HybridStats.VectorQuantizedRerankCandidates
					embedBytes += res.HybridStats.EmbeddingOutputBytes
				}
			}
			b.StopTimer()
			if embedBytes != 0 {
				b.Fatalf("expected zero embedding output bytes, got %d", embedBytes)
			}
			b.ReportMetric(float64(candReqTotal)/float64(b.N), "cand_req/op")
			b.ReportMetric(float64(candExamTotal)/float64(b.N), "cand_exam/op")
			b.ReportMetric(float64(rerankTotal)/float64(b.N), "rerank_cands/op")
			b.ReportMetric(float64(embedBytes)/float64(b.N), "embed_bytes/op")
		})
	}
}
