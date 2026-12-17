package snapshot_test

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/snapshot"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestExportImportRoundTripHybridVectors(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "engine.go"), []byte("package demo\n// PortableSnapshotSentinel validates logical snapshot vector export.\nfunc PortableSnapshotSentinel() int { return 42 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	embedCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Model:      "hashing-test",
		Dimensions: 64,
	}
	srcCfg := config.Config{
		RepoDir:       repoDir,
		GitHubRepo:    "snissn/demo",
		DataDir:       filepath.Join(tmp, "src-data"),
		DisableGitHub: true,
		DisableWatch:  true,
		Embedding:     embedCfg,
	}
	srcSt, err := store.Open(srcCfg, false)
	if err != nil {
		t.Fatalf("store.Open src: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, srcSt, ingest.RepoSyncOptions{}); err != nil {
		_ = srcSt.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	if _, err := srcSt.Maintain(ctx, true, true); err != nil {
		_ = srcSt.Close()
		t.Fatalf("Maintain src: %v", err)
	}

	outDir := filepath.Join(tmp, "out")
	m, err := snapshot.ExportStore(ctx, srcSt, outDir, snapshot.Manifest{
		GitHubRepo:       "snissn/demo",
		IndexedSHA:       "abcdef1234567890",
		EmbedPreset:      "embeddinggemma-2",
		EmbedProvider:    embedCfg.Provider,
		EmbedModel:       embedCfg.Model,
		EmbedDims:        embedCfg.Dimensions,
		EmbedFingerprint: embedCfg.Fingerprint(),
	})
	_ = srcSt.Close()
	if err != nil {
		t.Fatalf("ExportStore: %v", err)
	}
	if m.ArchiveSHA256 == "" || m.ArchiveBytes <= 0 || m.CollectionCounts[store.ColRepoChunks] == 0 {
		t.Fatalf("unexpected manifest: %+v", m)
	}

	// Import into a brand-new DataDir (fresh local inodes!)
	dstCfg := srcCfg
	dstCfg.DataDir = filepath.Join(tmp, "dst-data")
	archivePath := filepath.Join(outDir, m.ArchiveName)

	// Wrong SHA-256 must fail
	if _, err := snapshot.ImportStore(ctx, archivePath, "0000000000000000000000000000000000000000000000000000000000000000", dstCfg); err == nil {
		t.Fatalf("expected checksum mismatch error")
	}

	// Valid import succeeds and supports hybrid vector + symbol search!
	if _, err := snapshot.ImportStore(ctx, archivePath, m.ArchiveSHA256, dstCfg); err != nil {
		t.Fatalf("ImportStore: %v", err)
	}
	dstSt, err := store.Open(dstCfg, false)
	if err != nil {
		t.Fatalf("store.Open imported: %v", err)
	}
	defer dstSt.Close()

	eng := search.NewEngine(dstSt)
	res, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "PortableSnapshotSentinel logical snapshot vector export",
		Mode:  "hybrid",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode hybrid on imported store: %v", err)
	}
	if res.Mode != "hybrid" || len(res.Hits) == 0 || res.Hits[0].Path != "engine.go" {
		t.Fatalf("expected hybrid hit for engine.go after import, got mode=%q hits=%+v", res.Mode, res.Hits)
	}
	symRes, err := eng.SearchSymbols(ctx, search.SymbolOptions{Name: "PortableSnapshotSentinel", TopK: 5})
	if err != nil || len(symRes.Hits) == 0 {
		t.Fatalf("expected AST symbol PortableSnapshotSentinel after import, got hits=%+v err=%v", symRes.Hits, err)
	}
}

func TestImportRejectsPathTraversal(t *testing.T) {
	tmp := t.TempDir()
	badArchive := filepath.Join(tmp, "evil.tar.gz")
	f, err := os.Create(badArchive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	data := []byte("pwn")
	if err := tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()

	if _, err := snapshot.ImportStore(context.Background(), badArchive, "", config.Config{DataDir: filepath.Join(tmp, "dest")}); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
}

func TestPullFromGitHubRelease(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "hello.go"), []byte("package hello\nfunc HelloPull() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcSt, err := store.Open(config.Config{
		RepoDir:       repoDir,
		GitHubRepo:    "snissn/demo",
		DataDir:       filepath.Join(tmp, "src-data"),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(ctx, srcSt, ingest.RepoSyncOptions{}); err != nil {
		_ = srcSt.Close()
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "out")
	m, err := snapshot.ExportStore(ctx, srcSt, outDir, snapshot.Manifest{
		GitHubRepo:       "snissn/demo",
		IndexedSHA:       "1111222233334444",
		EmbedFingerprint: "v1|fp-match",
	})
	_ = srcSt.Close()
	if err != nil {
		t.Fatalf("ExportStore: %v", err)
	}
	manifestBytes, _ := os.ReadFile(filepath.Join(outDir, snapshot.ManifestFileName))
	archiveBytes, _ := os.ReadFile(filepath.Join(outDir, m.ArchiveName))

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/snissn/demo/releases/tags/treedb-index-latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "treedb-index-latest",
				"assets": []map[string]any{
					{"name": snapshot.ManifestFileName, "browser_download_url": srv.URL + "/assets/manifest"},
					{"name": m.ArchiveName, "browser_download_url": srv.URL + "/assets/archive"},
				},
			})
		case "/assets/manifest":
			_, _ = w.Write(manifestBytes)
		case "/assets/archive":
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Fingerprint mismatch fails cleanly
	_, err = snapshot.PullFromGitHubRelease(ctx, snapshot.PullOptions{
		GitHubRepo:               "snissn/demo",
		DestDataDir:              filepath.Join(tmp, "mismatch-dst"),
		ExpectedEmbedFingerprint: "v1|other-fp",
		APIBaseURL:               srv.URL,
	})
	if !errors.Is(err, snapshot.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch, got %v", err)
	}

	// Missing release returns ErrSnapshotNotFound
	_, err = snapshot.PullFromGitHubRelease(ctx, snapshot.PullOptions{
		GitHubRepo:  "snissn/missing",
		DestDataDir: filepath.Join(tmp, "missing-dst"),
		APIBaseURL:  srv.URL,
	})
	if !errors.Is(err, snapshot.ErrSnapshotNotFound) {
		t.Fatalf("expected ErrSnapshotNotFound, got %v", err)
	}

	// Matching fingerprint hydrates cleanly into fresh Store
	dst := filepath.Join(tmp, "hydrated-dst")
	res, err := snapshot.PullFromGitHubRelease(ctx, snapshot.PullOptions{
		GitHubRepo:               "snissn/demo",
		DestDataDir:              dst,
		StoreConfig:              config.Config{RepoDir: repoDir, DataDir: dst, DisableGitHub: true, DisableWatch: true},
		ExpectedEmbedFingerprint: "v1|fp-match",
		APIBaseURL:               srv.URL,
	})
	if err != nil {
		t.Fatalf("PullFromGitHubRelease: %v", err)
	}
	if res.Manifest.IndexedSHA != "1111222233334444" {
		t.Fatalf("unexpected manifest: %+v", res.Manifest)
	}
	st2, err := store.Open(config.Config{RepoDir: repoDir, DataDir: dst, DisableGitHub: true, DisableWatch: true}, false)
	if err != nil {
		t.Fatalf("store.Open hydrated: %v", err)
	}
	defer st2.Close()
	eng := search.NewEngine(st2)
	syms, err := eng.SearchSymbols(ctx, search.SymbolOptions{Name: "HelloPull", TopK: 5})
	if err != nil || len(syms.Hits) == 0 {
		t.Fatalf("expected HelloPull symbol in hydrated store, got %+v err=%v", syms.Hits, err)
	}

	// Config-derived ExpectedEmbedding accepts compatible legacy v1 manifests,
	// whereas an explicit ExpectedEmbedFingerprint pin requires exact match
	// even when StoreConfig has a compatible EmbeddingConfig.
	embCfg := config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 1024,
		BaseURL:    "http://192.168.0.171:8089/v1",
		Model:      "BAAI/bge-m3",
		Normalize:  true,
	}
	legacyV1Manifest := m
	legacyV1Manifest.EmbedFingerprint = embCfg.LegacyV1Fingerprint("http://127.0.0.1:8089/v1")
	legacyManifestRaw, err := jsoncodec.Marshal(legacyV1Manifest)
	if err != nil {
		t.Fatal(err)
	}
	legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/snissn/demo/releases/tags/" + snapshot.DefaultReleaseTag:
			_ = jsoncodec.NewEncoder(w).Encode(map[string]any{
				"tag_name": snapshot.DefaultReleaseTag,
				"assets": []map[string]any{
					{"name": snapshot.ManifestFileName, "browser_download_url": "http://" + r.Host + "/dl/manifest.json"},
					{"name": legacyV1Manifest.ArchiveName, "browser_download_url": "http://" + r.Host + "/dl/archive.tar.gz"},
				},
			})
		case "/dl/manifest.json":
			_, _ = w.Write(legacyManifestRaw)
		case "/dl/archive.tar.gz":
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer legacySrv.Close()

	storeWithEmb := config.Config{
		RepoDir:       repoDir,
		DataDir:       filepath.Join(tmp, "legacy-explicit-pin"),
		DisableGitHub: true,
		DisableWatch:  true,
		Embedding:     embCfg,
	}
	_, err = snapshot.PullFromGitHubRelease(ctx, snapshot.PullOptions{
		GitHubRepo:               "snissn/demo",
		DestDataDir:              storeWithEmb.DataDir,
		StoreConfig:              storeWithEmb,
		ExpectedEmbedFingerprint: embCfg.Fingerprint(),
		APIBaseURL:               legacySrv.URL,
	})
	if !errors.Is(err, snapshot.ErrFingerprintMismatch) {
		t.Fatalf("expected explicit ExpectedEmbedFingerprint pin to reject legacy v1 manifest with ErrFingerprintMismatch, got %v", err)
	}

	legacyCompatDir := filepath.Join(tmp, "legacy-config-derived")
	if _, err := snapshot.PullFromGitHubRelease(ctx, snapshot.PullOptions{
		GitHubRepo:        "snissn/demo",
		DestDataDir:       legacyCompatDir,
		StoreConfig:       config.Config{RepoDir: repoDir, DataDir: legacyCompatDir, DisableGitHub: true, DisableWatch: true},
		ExpectedEmbedding: &embCfg,
		APIBaseURL:        legacySrv.URL,
	}); err != nil {
		t.Fatalf("expected config-derived ExpectedEmbedding to accept compatible legacy v1 manifest, got %v", err)
	}
}
