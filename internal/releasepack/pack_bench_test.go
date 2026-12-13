package releasepack_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func seedBenchmarkStore(b *testing.B, numDocs int) (string, string) {
	b.Helper()
	ctx := context.Background()
	const headSHA = "abcdef0123456789abcdef0123456789abcdef01"
	dataDir := filepath.Join(b.TempDir(), "bench-data")
	cfg := config.Config{
		DataDir:           dataDir,
		GitHubRepo:        "snissn/releasepack-bench",
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}

	ids := make([][]byte, 0, numDocs)
	docs := make([][]byte, 0, numDocs)
	bodyTemplate := strings.Repeat("func BenchmarkSolverStep(ctx context.Context, input []byte, idx int) (int, error) { return len(input) + idx, nil }\n", 8)
	for i := 0; i < numDocs; i++ {
		path := fmt.Sprintf("pkg/mod%02d/file_%04d.go", i%10, i)
		id := fmt.Sprintf("%s#0", path)
		raw := fmt.Sprintf(
			`{"path":%q,"title":"file_%04d.go","heading":"Solver","body":%q,"chunk_parent":%q,"meta":{"top_dir":"pkg","sub_dir":"pkg/mod%02d","ext":".go","lang":"go","updated_at":1700000000}}`,
			path, i, fmt.Sprintf("package mod%02d\n\n// File %d\n%s", i%10, i, bodyTemplate), path, i%10,
		)
		ids = append(ids, []byte(id))
		docs = append(docs, []byte(raw))
	}

	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
		_ = st.Close()
		b.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    cfg.GitHubRepo,
		HeadSHA:       headSHA,
		FilesIndexed:  numDocs,
		ChunksIndexed: numDocs,
		SyncedAt:      time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = st.Close()
		b.Fatalf("PutSyncState: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		b.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		b.Fatalf("Close: %v", err)
	}
	return dataDir, headSHA
}

func BenchmarkPackPhysicalStore(b *testing.B) {
	ctx := context.Background()
	dataDir, headSHA := seedBenchmarkStore(b, 120)
	fixedTime := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)

	b.Run("Pack", func(b *testing.B) {
		outDir := b.TempDir()
		opts := releasepack.PackOptions{
			DataDir:              dataDir,
			OutDir:               outDir,
			SchemaVersion:        store.SchemaVersion,
			TreeDBRepoMCPVersion: "0.9.0-bench",
			Repo:                 "snissn/releasepack-bench",
			IndexedSHA:           headSHA,
			BuiltAt:              fixedTime,
			FilesIndexed:         120,
			ChunksIndexed:        120,
		}
		var lastRes releasepack.PackResult
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := releasepack.PackPhysicalStore(ctx, opts)
			if err != nil {
				b.Fatalf("PackPhysicalStore: %v", err)
			}
			lastRes = res
		}
		b.StopTimer()
		if lastRes.Manifest.ArchiveBytes > 0 {
			b.SetBytes(lastRes.Manifest.UnpackedBytes)
			ratio := float64(lastRes.Manifest.UnpackedBytes) / float64(lastRes.Manifest.ArchiveBytes)
			b.ReportMetric(ratio, "x_ratio")
			b.ReportMetric(float64(lastRes.Manifest.UnpackedBytes), "unpacked_B")
			b.ReportMetric(float64(lastRes.Manifest.ArchiveBytes), "archive_B")
		}
	})

	b.Run("Verify", func(b *testing.B) {
		outDir := b.TempDir()
		packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
			DataDir:              dataDir,
			OutDir:               outDir,
			SchemaVersion:        store.SchemaVersion,
			TreeDBRepoMCPVersion: "0.9.0-bench",
			Repo:                 "snissn/releasepack-bench",
			IndexedSHA:           headSHA,
			BuiltAt:              fixedTime,
			FilesIndexed:         120,
			ChunksIndexed:        120,
		})
		if err != nil {
			b.Fatalf("PackPhysicalStore setup: %v", err)
		}
		b.SetBytes(packRes.Manifest.UnpackedBytes)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			vres, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
				Dir:        outDir,
				SmokeQuery: "BenchmarkSolverStep",
			})
			if err != nil {
				b.Fatalf("VerifyPack: %v", err)
			}
			if !vres.OK || vres.SmokeHits == 0 {
				b.Fatalf("unexpected verify result: %+v", vres)
			}
		}
	})
}
