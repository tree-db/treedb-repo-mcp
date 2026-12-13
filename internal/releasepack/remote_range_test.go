package releasepack

import (
	"context"
	"fmt"
	"io/fs"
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

func TestFetchRemoteRange_HTTPDualLayoutAndCorpusSnapshot(t *testing.T) {
	ctx := context.Background()

	// Create a non-git corpus directory with enough text + hashing embeddings so
	// both .log (leaf_vlog/value_vlog) AND column_assets/ (.tca) are emitted.
	corpusDir := t.TempDir()
	docs := map[string]string{
		"notes/relativity.md": "# General Relativity Notes\n\nEinstein field equations relate spacetime curvature to the stress-energy tensor.\n" + strings.Repeat("curvature-geodesic-metric-payload ", 40),
		"notes/quantum.md":    "# Quantum Mechanics Notes\n\nBell inequality correlations violate local hidden variable bounds.\n" + strings.Repeat("entanglement-correlation-payload ", 40),
	}
	for i := 0; i < 16; i++ {
		docs[fmt.Sprintf("notes/doc_%02d.md", i)] = fmt.Sprintf(
			"# Appendix %02d\n\nDomain corpus fixture %d %s\n",
			i, i, strings.Repeat("corpus-document-filler-block-for-remote-range-", 16),
		)
	}
	for rel, body := range docs {
		full := filepath.Join(corpusDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	embedCfg := config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}
	dataDir := t.TempDir()
	cfg := config.Config{
		RepoDir:       corpusDir,
		DataDir:       dataDir,
		SourceKind:    config.SourceKindCorpus,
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
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		_ = st.Close()
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	if rec.SourceKind != config.SourceKindCorpus {
		_ = st.Close()
		t.Fatalf("sync_state SourceKind = %q, want %q", rec.SourceKind, config.SourceKindCorpus)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW store: %v", err)
	}

	// Pack as a corpus snapshot (Repo == "", IndexedSHA == "", stem == "snapshot") with EmitRemoteLayout=true.
	outDir := t.TempDir()
	packRes, err := PackPhysicalStore(ctx, PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		SourceKind:       config.SourceKindCorpus,
		FilesIndexed:     rec.FilesIndexed,
		ChunksIndexed:    rec.ChunksIndexed,
		EmbedProvider:    embedCfg.Provider,
		EmbedDims:        embedCfg.Dimensions,
		EmbedFingerprint: embedCfg.Fingerprint(),
		EmitRemoteLayout: true,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	if packRes.Manifest.Repo != "" || packRes.Manifest.IndexedSHA != "" {
		t.Fatalf("expected empty Repo/IndexedSHA for corpus snapshot, got repo=%q sha=%q", packRes.Manifest.Repo, packRes.Manifest.IndexedSHA)
	}
	if packRes.Manifest.ArchiveName != "treedb-index-snapshot.tar.zst" {
		t.Fatalf("ArchiveName = %q, want treedb-index-snapshot.tar.zst", packRes.Manifest.ArchiveName)
	}
	if packRes.Manifest.RemoteIndexArchiveName != "treedb-index-meta-snapshot.tar.zst" {
		t.Fatalf("RemoteIndexArchiveName = %q, want treedb-index-meta-snapshot.tar.zst", packRes.Manifest.RemoteIndexArchiveName)
	}
	if packRes.Manifest.SourceKind != config.SourceKindCorpus {
		t.Fatalf("SourceKind = %q, want %q", packRes.Manifest.SourceKind, config.SourceKindCorpus)
	}

	var hasLog, hasCol bool
	for _, seg := range packRes.Manifest.RemoteSegments {
		if IsRemoteValueLogPath(seg.Path) {
			hasLog = true
		}
		if IsRemoteColumnAssetPath(seg.Path) {
			hasCol = true
		}
	}
	if !hasLog || !hasCol {
		t.Fatalf("expected both .log and column_assets/ in RemoteSegments, got log=%v col=%v", hasLog, hasCol)
	}

	// 1. Pack-output HTTP layout: serve ONLY outDir (no /treedb/... paths exist!).
	t.Run("pack-output-layout-with-warm-restart", func(t *testing.T) {
		var metaReqs atomic.Int64
		var segRangeReqs atomic.Int64
		var colRangeReqs atomic.Int64
		var fullArchiveReqs atomic.Int64
		var unpackedReqs atomic.Int64
		fsHandler := http.FileServer(http.Dir(outDir))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.TrimPrefix(r.URL.Path, "/")
			if strings.HasPrefix(rel, "treedb/") {
				unpackedReqs.Add(1)
				http.NotFound(w, r)
				return
			}
			if rel == packRes.Manifest.ArchiveName {
				fullArchiveReqs.Add(1)
				http.Error(w, "full archive forbidden", http.StatusForbidden)
				return
			}
			if rel == packRes.Manifest.RemoteIndexArchiveName {
				metaReqs.Add(1)
			}
			if r.Header.Get("Range") != "" {
				segRangeReqs.Add(1)
				if strings.Contains(rel, "column_assets") {
					colRangeReqs.Add(1)
				}
			}
			fsHandler.ServeHTTP(w, r)
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		opts := FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:                     srv.URL,
				CacheDir:                 cacheDir,
				HTTPClient:               srv.Client(),
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
				PinGeneration:            true,
			},
			BlockSize:      32 << 10,
			CacheBytes:     2 << 20,
			DiskCacheBytes: 16 << 20,
		}

		// Cold fetch + queries.
		rr1, err := FetchRemoteRange(ctx, opts)
		if err != nil {
			t.Fatalf("FetchRemoteRange(cold): %v", err)
		}
		if rr1.LocalBytesDownloaded != packRes.Manifest.RemoteIndexArchiveBytes {
			t.Fatalf("LocalBytesDownloaded = %d, want RemoteIndexArchiveBytes %d", rr1.LocalBytesDownloaded, packRes.Manifest.RemoteIndexArchiveBytes)
		}
		if rr1.RemoteSegmentBytes == 0 || len(rr1.RemoteSegments) == 0 || len(rr1.RemoteColumnAssets) == 0 {
			t.Fatalf("unexpected remote segment wiring: bytes=%d segs=%d colAssets=%d",
				rr1.RemoteSegmentBytes, len(rr1.RemoteSegments), len(rr1.RemoteColumnAssets))
		}
		if metaReqs.Load() != 1 {
			t.Fatalf("expected 1 meta archive GET, got %d", metaReqs.Load())
		}
		if unpackedReqs.Load() != 0 || fullArchiveReqs.Load() != 0 {
			t.Fatalf("unexpected unpacked=%d or fullArchive=%d requests", unpackedReqs.Load(), fullArchiveReqs.Load())
		}

		// Verify zero .log and zero .tca files locally.
		assertZeroLocalRemoteFiles(t, rr1.PackDir)

		runHybridAndLexicalChecks := func(rr FetchRemoteRangeResult) {
			t.Helper()
			roCfg := config.ReadOnlyPackConfig(rr.PackDir, rr.Repo, rr.Tag)
			roCfg.SourceKind = rr.Manifest.SourceKind
			roCfg.Embedding = embedCfg
			roStore, err := store.OpenReadOnlyWithRemoteAssets(roCfg, rr.RemoteSegments, rr.RemoteColumnAssets)
			if err != nil {
				t.Fatalf("OpenReadOnlyWithRemoteAssets: %v", err)
			}
			defer roStore.Close()
			eng := search.NewEngine(roStore)
			for _, mode := range []string{"lexical", "hybrid", "vector"} {
				resp, err := eng.SearchCode(ctx, search.CodeOptions{
					Query: "spacetime curvature stress-energy tensor",
					Mode:  mode,
					TopK:  5,
				})
				if err != nil {
					t.Fatalf("SearchCode(mode=%s): %v", mode, err)
				}
				if len(resp.Hits) == 0 {
					t.Fatalf("SearchCode(mode=%s) returned 0 hits", mode)
				}
			}
		}

		runHybridAndLexicalChecks(rr1)
		if rr1.ReleasePin != nil {
			rr1.ReleasePin()
		}
		if segRangeReqs.Load() == 0 || colRangeReqs.Load() == 0 {
			t.Fatalf("expected non-zero segment and column_asset Range reqs, got seg=%d col=%d",
				segRangeReqs.Load(), colRangeReqs.Load())
		}

		// Warm restart: 0 meta downloads and 0 HTTP Range requests!
		metaReqs.Store(0)
		segRangeReqs.Store(0)
		colRangeReqs.Store(0)
		rr2, err := FetchRemoteRange(ctx, opts)
		if err != nil {
			t.Fatalf("FetchRemoteRange(warm): %v", err)
		}
		defer func() {
			if rr2.ReleasePin != nil {
				rr2.ReleasePin()
			}
		}()
		if !rr2.CacheHit {
			t.Fatalf("expected CacheHit=true on warm restart")
		}
		runHybridAndLexicalChecks(rr2)
		if metaReqs.Load() != 0 || segRangeReqs.Load() != 0 || colRangeReqs.Load() != 0 {
			t.Fatalf("expected 0 meta/range reqs on warm restart, got meta=%d seg=%d col=%d",
				metaReqs.Load(), segRangeReqs.Load(), colRangeReqs.Load())
		}
	})

	// 2. Unpacked layout (m.RemoteIndexArchiveName == ""): existing baseURL/treedb/... behavior preserved verbatim.
	t.Run("unpacked-layout-empty-remote-index-archive", func(t *testing.T) {
		unpackedManifest := packRes.Manifest
		unpackedManifest.RemoteIndexArchiveName = ""
		unpackedManifest.RemoteIndexArchiveSHA256 = ""
		unpackedManifest.RemoteIndexArchiveBytes = 0
		unpackedManifest.RemoteSegments = nil
		unpackedManifestRaw, err := EncodeManifestJSON(unpackedManifest)
		if err != nil {
			t.Fatalf("EncodeManifestJSON: %v", err)
		}

		var rangeReqs atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.TrimPrefix(r.URL.Path, "/")
			if rel == ManifestFileName {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(unpackedManifestRaw)
				return
			}
			if strings.HasPrefix(rel, "treedb/") {
				if r.Header.Get("Range") != "" {
					rangeReqs.Add(1)
				}
				http.ServeFile(w, r, filepath.Join(dataDir, filepath.FromSlash(rel)))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		rr, err := FetchRemoteRange(ctx, FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:                     srv.URL,
				CacheDir:                 t.TempDir(),
				HTTPClient:               srv.Client(),
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
			},
			BlockSize:  32 << 10,
			CacheBytes: 2 << 20,
		})
		if err != nil {
			t.Fatalf("FetchRemoteRange(unpacked): %v", err)
		}
		defer rr.CloseReaders()
		assertZeroLocalRemoteFiles(t, rr.PackDir)

		roCfg := config.ReadOnlyPackConfig(rr.PackDir, rr.Repo, rr.Tag)
		roCfg.Embedding = embedCfg
		roStore, err := store.OpenReadOnlyWithRemoteAssets(roCfg, rr.RemoteSegments, rr.RemoteColumnAssets)
		if err != nil {
			t.Fatalf("OpenReadOnlyWithRemoteAssets: %v", err)
		}
		defer roStore.Close()
		eng := search.NewEngine(roStore)
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "Bell inequality correlations",
			Mode:  "lexical",
			TopK:  5,
		})
		if err != nil || len(resp.Hits) == 0 {
			t.Fatalf("SearchCode(unpacked): hits=%d err=%v", len(resp.Hits), err)
		}
		if rangeReqs.Load() == 0 {
			t.Fatalf("expected non-zero HTTP Range requests on unpacked layout")
		}
	})

	// 3. Checksum failure on RemoteIndexArchiveName MUST fail closed (never fall back to unpacked!).
	t.Run("tampered-meta-archive-checksum-fails-closed", func(t *testing.T) {
		tamperedMeta, err := os.ReadFile(packRes.RemoteIndexArchivePath)
		if err != nil {
			t.Fatalf("read meta archive: %v", err)
		}
		tamperedMeta[len(tamperedMeta)/2] ^= 0xff

		var unpackedAttempted atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.TrimPrefix(r.URL.Path, "/")
			if rel == ManifestFileName {
				http.ServeFile(w, r, packRes.ManifestPath)
				return
			}
			if rel == packRes.Manifest.RemoteIndexArchiveName {
				_, _ = w.Write(tamperedMeta)
				return
			}
			if strings.HasPrefix(rel, "treedb/") {
				unpackedAttempted.Add(1)
				http.ServeFile(w, r, filepath.Join(dataDir, filepath.FromSlash(rel)))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		_, err = FetchRemoteRange(ctx, FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:                     srv.URL,
				CacheDir:                 t.TempDir(),
				HTTPClient:               srv.Client(),
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
			},
		})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "sha256") {
			t.Fatalf("expected sha256 verification error on tampered meta archive, got: %v", err)
		}
		if unpackedAttempted.Load() != 0 {
			t.Fatalf("tampered meta archive must NOT fall back to unpacked /treedb/... (got %d attempts)", unpackedAttempted.Load())
		}
	})

	// 4. Malicious RemoteSegmentEntry.AssetName rejected fail-closed.
	t.Run("unsafe-remote-segment-asset-name-rejected", func(t *testing.T) {
		badManifest := packRes.Manifest
		badManifest.RemoteSegments = append([]RemoteSegmentEntry(nil), packRes.Manifest.RemoteSegments...)
		badManifest.RemoteSegments[0].AssetName = "../escape.log"
		badRaw, err := EncodeManifestJSON(badManifest)
		if err != nil {
			t.Fatalf("EncodeManifestJSON: %v", err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.TrimPrefix(r.URL.Path, "/") == ManifestFileName {
				_, _ = w.Write(badRaw)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		_, err = FetchRemoteRange(ctx, FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:                     srv.URL,
				CacheDir:                 t.TempDir(),
				HTTPClient:               srv.Client(),
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
			},
		})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "unsafe") {
			t.Fatalf("expected unsafe asset_name rejection, got: %v", err)
		}
	})

	// 5. Existing pre-upgrade cache without .remote-layout-mode marker must
	// continue serving unpacked baseURL/treedb/... paths on cache hit.
	t.Run("legacy-unmarked-cache-preserves-unpacked-layout", func(t *testing.T) {
		var segAssetRequested atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.TrimPrefix(r.URL.Path, "/")
			if rel == ManifestFileName {
				http.ServeFile(w, r, packRes.ManifestPath)
				return
			}
			if strings.HasPrefix(rel, "treedb-seg-") {
				segAssetRequested.Add(1)
				http.NotFound(w, r)
				return
			}
			if strings.HasPrefix(rel, "treedb/") {
				http.ServeFile(w, r, filepath.Join(dataDir, filepath.FromSlash(rel)))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		cacheDir := t.TempDir()
		first, err := FetchRemoteRange(ctx, FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:                     srv.URL,
				CacheDir:                 cacheDir,
				HTTPClient:               srv.Client(),
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
			},
		})
		if err != nil {
			t.Fatalf("initial unpacked FetchRemoteRange: %v", err)
		}
		first.CloseReaders()

		// Simulate pre-upgrade cache by removing the layout mode marker file.
		if err := os.Remove(filepath.Join(first.PackDir, remoteLayoutModeFileName)); err != nil {
			t.Fatalf("remove %s: %v", remoteLayoutModeFileName, err)
		}

		second, err := FetchRemoteRange(ctx, FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:                     srv.URL,
				CacheDir:                 cacheDir,
				HTTPClient:               srv.Client(),
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
			},
		})
		if err != nil {
			t.Fatalf("legacy unmarked cache FetchRemoteRange: %v", err)
		}
		defer second.CloseReaders()
		if !second.CacheHit {
			t.Fatalf("expected cache hit on unmarked legacy cache dir")
		}
		if len(second.RangeReaders) == 0 {
			t.Fatalf("expected remote RangeReaders on legacy cache hit")
		}
		buf := make([]byte, 16)
		if _, err := second.RangeReaders[0].ReadAt(buf, 0); err != nil {
			t.Fatalf("ReadAt on legacy unmarked cache hit failed (should use baseURL/treedb/...): %v", err)
		}
		if segAssetRequested.Load() != 0 {
			t.Fatalf("legacy unmarked cache must NOT request flat treedb-seg-* paths, got %d requests", segAssetRequested.Load())
		}
	})
}

func assertZeroLocalRemoteFiles(t *testing.T, dir string) {
	t.Helper()
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		lower := strings.ToLower(d.Name())
		if strings.HasSuffix(lower, ".log") || strings.HasSuffix(lower, ".tca") {
			t.Fatalf("found unexpected local remote-range file: %s", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}
