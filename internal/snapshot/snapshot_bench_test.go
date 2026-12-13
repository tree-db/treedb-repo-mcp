package snapshot

import (
	"archive/tar"
	"bytes"
	stdgzip "compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	snissngzip "github.com/tree-db/compress/gzip"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func BenchmarkSnapshotGzipRoundTrip(b *testing.B) {
	ctx := context.Background()
	tmp := b.TempDir()

	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		b.Fatal(err)
	}

	const numFiles = 192
	bodyTemplate := strings.Repeat(
		"// ComputeWindowedScore aggregates lexical BM25 and dense cosine similarity scores.\n"+
			"func ComputeWindowedScore_%03d_%d(bm25, vec float64, boost int) float64 {\n"+
			"\tif boost <= 0 {\n\t\treturn bm25*0.6 + vec*0.4\n\t}\n"+
			"\treturn (bm25*0.6 + vec*0.4) * float64(boost)\n}\n\n",
		1,
	)
	for i := 0; i < numFiles; i++ {
		var sb strings.Builder
		fmt.Fprintf(&sb, "package pkg%02d\n\n", i%16)
		for j := 0; j < 12; j++ {
			fmt.Fprintf(&sb, bodyTemplate, i, j)
		}
		dir := filepath.Join(repoDir, fmt.Sprintf("pkg%02d", i%16))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file_%03d.go", i)), []byte(sb.String()), 0o644); err != nil {
			b.Fatal(err)
		}
	}

	cfg := config.Config{
		RepoDir:       repoDir,
		GitHubRepo:    "snissn/bench-snapshot",
		DataDir:       filepath.Join(tmp, "src-data"),
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{BatchChunks: 64}); err != nil {
		b.Fatalf("SyncRepo: %v", err)
	}
	if _, err := st.Maintain(ctx, true, false); err != nil {
		b.Fatalf("Maintain: %v", err)
	}

	outDir := filepath.Join(tmp, "export-out")
	extractDir := filepath.Join(tmp, "extract-out")
	manifestSeed := Manifest{
		GitHubRepo: "snissn/bench-snapshot",
		IndexedSHA: "168e3f8d7a05bd8b71f9ccd374c2b36145b0ce7f",
	}

	// Warm export once so extract sub-benchmark has a ready archive.
	warmManifest, err := ExportStore(ctx, st, outDir, manifestSeed)
	if err != nil {
		b.Fatalf("warmup ExportStore: %v", err)
	}
	archivePath := filepath.Join(outDir, warmManifest.ArchiveName)

	b.Run("ExportStore", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		var lastBytes int64
		for i := 0; i < b.N; i++ {
			m, err := ExportStore(ctx, st, outDir, manifestSeed)
			if err != nil {
				b.Fatalf("ExportStore: %v", err)
			}
			lastBytes = m.ArchiveBytes
		}
		b.ReportMetric(float64(lastBytes), "archive_B")
	})

	b.Run("ExtractTarGzSafe", func(b *testing.B) {
		if err := os.MkdirAll(extractDir, 0o755); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := extractTarGzSafe(archivePath, extractDir); err != nil {
				b.Fatalf("extractTarGzSafe: %v", err)
			}
		}
	})

	b.Run("RoundTrip", func(b *testing.B) {
		if err := os.MkdirAll(extractDir, 0o755); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		var lastBytes int64
		for i := 0; i < b.N; i++ {
			m, err := ExportStore(ctx, st, outDir, manifestSeed)
			if err != nil {
				b.Fatalf("ExportStore: %v", err)
			}
			if err := extractTarGzSafe(filepath.Join(outDir, m.ArchiveName), extractDir); err != nil {
				b.Fatalf("extractTarGzSafe: %v", err)
			}
			lastBytes = m.ArchiveBytes
		}
		b.ReportMetric(float64(lastBytes), "archive_B")
	})

	// Isolate pure gzip compress/decompress on the real snapshot tar payload
	// (no APFS disk I/O jitter) comparing stdlib compress/gzip vs snissn/compress/gzip.
	var tarPayload bytes.Buffer
	{
		if err := os.MkdirAll(extractDir, 0o755); err != nil {
			b.Fatal(err)
		}
		if err := extractTarGzSafe(archivePath, extractDir); err != nil {
			b.Fatalf("extract for tar payload: %v", err)
		}
		tw := tar.NewWriter(&tarPayload)
		walkErr := filepath.Walk(extractDir, func(p string, fi os.FileInfo, wErr error) error {
			if wErr != nil || !fi.Mode().IsRegular() {
				return wErr
			}
			rel, err := filepath.Rel(extractDir, p)
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(fi, "")
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			_, err = tw.Write(data)
			return err
		})
		if walkErr != nil {
			b.Fatalf("build tar payload: %v", walkErr)
		}
		if err := tw.Close(); err != nil {
			b.Fatalf("close tar payload: %v", err)
		}
	}
	rawTar := tarPayload.Bytes()

	var stdCompressed, snissnCompressed bytes.Buffer
	{
		gw, _ := stdgzip.NewWriterLevel(&stdCompressed, stdgzip.DefaultCompression)
		_, _ = gw.Write(rawTar)
		_ = gw.Close()
	}
	{
		gw, _ := snissngzip.NewWriterLevel(&snissnCompressed, snissngzip.DefaultCompression)
		_, _ = gw.Write(rawTar)
		_ = gw.Close()
	}

	b.Run("GzipCompress_stdlib", func(b *testing.B) {
		b.SetBytes(int64(len(rawTar)))
		b.ReportAllocs()
		var buf bytes.Buffer
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			buf.Reset()
			gw, err := stdgzip.NewWriterLevel(&buf, stdgzip.DefaultCompression)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := gw.Write(rawTar); err != nil {
				b.Fatal(err)
			}
			if err := gw.Close(); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(buf.Len()), "compressed_B")
	})

	b.Run("GzipCompress_snissn", func(b *testing.B) {
		b.SetBytes(int64(len(rawTar)))
		b.ReportAllocs()
		var buf bytes.Buffer
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			buf.Reset()
			gw, err := snissngzip.NewWriterLevel(&buf, snissngzip.DefaultCompression)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := gw.Write(rawTar); err != nil {
				b.Fatal(err)
			}
			if err := gw.Close(); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(buf.Len()), "compressed_B")
	})

	b.Run("GzipDecompress_stdlib", func(b *testing.B) {
		b.SetBytes(int64(len(rawTar)))
		b.ReportAllocs()
		comp := stdCompressed.Bytes()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			gr, err := stdgzip.NewReader(bytes.NewReader(comp))
			if err != nil {
				b.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, gr); err != nil {
				b.Fatal(err)
			}
			if err := gr.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("GzipDecompress_snissn", func(b *testing.B) {
		b.SetBytes(int64(len(rawTar)))
		b.ReportAllocs()
		comp := snissnCompressed.Bytes()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			gr, err := snissngzip.NewReader(bytes.NewReader(comp))
			if err != nil {
				b.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, gr); err != nil {
				b.Fatal(err)
			}
			if err := gr.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
