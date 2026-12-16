package releasepack_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type builtTestPack struct {
	Result        releasepack.PackResult
	ManifestBytes []byte
	ArchiveBytes  []byte
	ChecksumBytes []byte
}

func buildPhysicalPackFixture(t *testing.T, repoSlug, tag, indexedSHA, sentinelSymbol, embedFP string) builtTestPack {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "src-data")
	outDir := filepath.Join(t.TempDir(), "pack-out")

	st, err := store.Open(config.Config{
		DataDir:           dataDir,
		GitHubRepo:        repoSlug,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	doc := fmt.Sprintf(`{"path":"pkg/mod.go","title":"mod.go","heading":"Mod","body":"package pkg\nfunc %s() int { return 7 }\n","chunk_parent":"pkg/mod.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":"go","lang":"go","updated_at":1700000000}}`, sentinelSymbol)
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("pkg/mod.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion:    store.SchemaVersion,
		GitHubRepo:       repoSlug,
		HeadSHA:          indexedSHA,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		EmbedFingerprint: embedFP,
		SyncedAt:         time.Date(2026, 4, 3, 1, 2, 3, 0, time.UTC),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	res, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		Repo:             repoSlug,
		Tag:              tag,
		IndexedSHA:       indexedSHA,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		EmbedFingerprint: embedFP,
		BuiltAt:          time.Date(2026, 4, 3, 1, 2, 3, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	mBytes, err := os.ReadFile(res.ManifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	aBytes, err := os.ReadFile(res.ArchivePath)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	cBytes, err := os.ReadFile(res.ChecksumPath)
	if err != nil {
		t.Fatalf("read checksum: %v", err)
	}
	return builtTestPack{
		Result:        res,
		ManifestBytes: mBytes,
		ArchiveBytes:  aBytes,
		ChecksumBytes: cBytes,
	}
}

type mockReleaseAsset struct {
	pack         builtTestPack
	etag         string
	omitManifest bool
	omitChecksum bool
	corruptArch  bool
	badChecksum  bool
	ignoreETag   bool
}

type mockGitHubReleaseServer struct {
	mu           sync.RWMutex
	releases     map[string]*mockReleaseAsset // key: "owner/repo@tag"
	totalReqs    atomic.Int64
	releaseReqs  atomic.Int64
	manifestReqs atomic.Int64
	archiveReqs  atomic.Int64
	srv          *httptest.Server
}

func newMockGitHubReleaseServer(t *testing.T) *mockGitHubReleaseServer {
	t.Helper()
	m := &mockGitHubReleaseServer{
		releases: make(map[string]*mockReleaseAsset),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockGitHubReleaseServer) setRelease(repo, tag string, asset *mockReleaseAsset) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releases[repo+"@"+tag] = asset
}

func (m *mockGitHubReleaseServer) handle(w http.ResponseWriter, r *http.Request) {
	m.totalReqs.Add(1)
	p := r.URL.Path

	if strings.HasPrefix(p, "/repos/") && strings.Contains(p, "/releases/tags/") {
		m.releaseReqs.Add(1)
		rest := strings.TrimPrefix(p, "/repos/")
		parts := strings.SplitN(rest, "/releases/tags/", 2)
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		repo := parts[0]
		tag := parts[1]
		key := repo + "@" + tag

		m.mu.RLock()
		asset, ok := m.releases[key]
		m.mu.RUnlock()
		if !ok || asset == nil {
			http.NotFound(w, r)
			return
		}
		assets := []map[string]any{}
		if !asset.omitManifest {
			assets = append(assets, map[string]any{
				"name":                 releasepack.ManifestFileName,
				"browser_download_url": m.srv.URL + "/dl/" + key + "/" + releasepack.ManifestFileName,
			})
		}
		assets = append(assets, map[string]any{
			"name":                 asset.pack.Result.Manifest.ArchiveName,
			"browser_download_url": m.srv.URL + "/dl/" + key + "/" + asset.pack.Result.Manifest.ArchiveName,
		})
		if !asset.omitChecksum {
			assets = append(assets, map[string]any{
				"name":                 releasepack.ChecksumFileName,
				"browser_download_url": m.srv.URL + "/dl/" + key + "/" + releasepack.ChecksumFileName,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": tag,
			"assets":   assets,
		})
		return
	}

	if strings.HasPrefix(p, "/dl/") {
		rest := strings.TrimPrefix(p, "/dl/")
		lastSlash := strings.LastIndex(rest, "/")
		if lastSlash <= 0 {
			http.NotFound(w, r)
			return
		}
		key := rest[:lastSlash]
		name := rest[lastSlash+1:]

		m.mu.RLock()
		asset, ok := m.releases[key]
		m.mu.RUnlock()
		if !ok || asset == nil {
			http.NotFound(w, r)
			return
		}

		switch name {
		case releasepack.ManifestFileName:
			m.manifestReqs.Add(1)
			if asset.etag != "" {
				w.Header().Set("ETag", asset.etag)
				if !asset.ignoreETag && r.Header.Get("If-None-Match") == asset.etag {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(asset.pack.ManifestBytes)
			return
		case releasepack.ChecksumFileName:
			if asset.badChecksum {
				_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  " + asset.pack.Result.Manifest.ArchiveName + "\n"))
				return
			}
			_, _ = w.Write(asset.pack.ChecksumBytes)
			return
		case asset.pack.Result.Manifest.ArchiveName:
			m.archiveReqs.Add(1)
			data := append([]byte(nil), asset.pack.ArchiveBytes...)
			if asset.corruptArch && len(data) > 16 {
				data[len(data)/2] ^= 0xFF
			}
			_, _ = w.Write(data)
			return
		}
	}

	http.NotFound(w, r)
}

func assertPackSearchable(t *testing.T, packDir, repoSlug, tag, wantSymbol string) {
	t.Helper()
	cfg := config.ReadOnlyPackConfig(packDir, repoSlug, tag)
	st, err := store.Open(cfg, true)
	if err != nil {
		t.Fatalf("store.Open RO %q: %v", packDir, err)
	}
	defer st.Close()
	eng := search.NewEngine(st)
	resp, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: wantSymbol,
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode %q: %v", wantSymbol, err)
	}
	if len(resp.Hits) == 0 {
		t.Fatalf("expected search hit for %q in %q", wantSymbol, packDir)
	}
}

func TestFetchIdempotentAndSafePaths(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "pack-cache")
	gh := newMockGitHubReleaseServer(t)

	packV1 := buildPhysicalPackFixture(t, "snissn/demo", "v1.0.0", "1111111111111111111111111111111111111111", "VersionedSentinelV1", "")
	packLatestV1 := buildPhysicalPackFixture(t, "snissn/demo", releasepack.DefaultReleaseTag, "2222222222222222222222222222222222222222", "LatestSentinelV1", "")
	packLatestV2 := buildPhysicalPackFixture(t, "snissn/demo", releasepack.DefaultReleaseTag, "3333333333333333333333333333333333333333", "LatestSentinelV2", "")
	packSub := buildPhysicalPackFixture(t, "snissn/demo", "sub/v1.2.3", "4444444444444444444444444444444444444444", "SubmoduleTagSentinel", "")

	gh.setRelease("snissn/demo", "v1.0.0", &mockReleaseAsset{pack: packV1, etag: `"v1"`})
	gh.setRelease("snissn/demo", releasepack.DefaultReleaseTag, &mockReleaseAsset{pack: packLatestV1, etag: `"latest-v1"`})
	gh.setRelease("snissn/demo", "sub/v1.2.3", &mockReleaseAsset{pack: packSub, etag: `"sub-v1"`})

	// 1. Versioned tag: 1st fetch downloads, 2nd fetch makes ZERO HTTP requests.
	res1, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo@v1.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch v1.0.0 #1: %v", err)
	}
	if res1.CacheHit {
		t.Fatalf("expected CacheHit=false on cold fetch")
	}
	assertPackSearchable(t, res1.PackDir, "snissn/demo", "v1.0.0", "VersionedSentinelV1")

	reqsAfterV1 := gh.totalReqs.Load()
	res2, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo@v1.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch v1.0.0 #2: %v", err)
	}
	if !res2.CacheHit {
		t.Fatalf("expected CacheHit=true on warm versioned fetch")
	}
	if res2.PackDir != res1.PackDir {
		t.Fatalf("PackDir mismatch: %q vs %q", res2.PackDir, res1.PackDir)
	}
	if gh.totalReqs.Load() != reqsAfterV1 {
		t.Fatalf("expected 0 HTTP requests on warm versioned fetch, got %d", gh.totalReqs.Load()-reqsAfterV1)
	}

	// 2. Rolling tag: 1st fetch downloads archive; 2nd fetch hits 304 Not Modified (0 archive GETs);
	// 3rd fetch without ETag matches archive_sha256 (0 archive GETs); offline hits cache with 0 HTTP requests.
	archBeforeLatest := gh.archiveReqs.Load()
	l1, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch latest #1: %v", err)
	}
	if l1.CacheHit || gh.archiveReqs.Load() != archBeforeLatest+1 {
		t.Fatalf("expected 1 archive GET on cold latest fetch, got cacheHit=%v archReqs=%d", l1.CacheHit, gh.archiveReqs.Load()-archBeforeLatest)
	}
	assertPackSearchable(t, l1.PackDir, "snissn/demo", releasepack.DefaultReleaseTag, "LatestSentinelV1")

	// 304 Not Modified path.
	l2, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch latest #2 (304): %v", err)
	}
	if !l2.CacheHit {
		t.Fatalf("expected CacheHit=true on 304 Not Modified")
	}
	if gh.archiveReqs.Load() != archBeforeLatest+1 {
		t.Fatalf("expected 0 new archive GETs on 304, got %d", gh.archiveReqs.Load()-(archBeforeLatest+1))
	}

	// Same archive_sha256 without 304.
	gh.setRelease("snissn/demo", releasepack.DefaultReleaseTag, &mockReleaseAsset{pack: packLatestV1, etag: `"latest-v1-retag"`, ignoreETag: true})
	l3, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch latest #3 (sha match): %v", err)
	}
	if !l3.CacheHit {
		t.Fatalf("expected CacheHit=true when archive_sha256 matches")
	}
	if gh.archiveReqs.Load() != archBeforeLatest+1 {
		t.Fatalf("expected 0 new archive GETs on archive_sha256 match, got %d", gh.archiveReqs.Load()-(archBeforeLatest+1))
	}

	// Offline mode on cached rolling tag makes 0 HTTP requests.
	reqsBeforeOffline := gh.totalReqs.Load()
	lOff, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo",
		CacheDir:   cacheDir,
		Offline:    true,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch latest offline: %v", err)
	}
	if !lOff.CacheHit || gh.totalReqs.Load() != reqsBeforeOffline {
		t.Fatalf("expected offline cache hit with 0 HTTP requests")
	}

	// Offline mode on uncached tag fails closed.
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo@v9.9.9",
		CacheDir:   cacheDir,
		Offline:    true,
		APIBaseURL: gh.srv.URL,
	}); !errors.Is(err, releasepack.ErrOfflineCacheMiss) {
		t.Fatalf("expected ErrOfflineCacheMiss, got %v", err)
	}

	// Publish new release SHA on rolling tag -> installs new immutable gen-<sha16>, leaving old gen intact.
	gh.setRelease("snissn/demo", releasepack.DefaultReleaseTag, &mockReleaseAsset{pack: packLatestV2, etag: `"latest-v2"`})
	lNew, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch latest updated: %v", err)
	}
	if lNew.CacheHit || lNew.PackDir == l1.PackDir {
		t.Fatalf("expected new immutable generation dir on updated latest, old=%q new=%q cacheHit=%v", l1.PackDir, lNew.PackDir, lNew.CacheHit)
	}
	assertPackSearchable(t, l1.PackDir, "snissn/demo", releasepack.DefaultReleaseTag, "LatestSentinelV1")
	assertPackSearchable(t, lNew.PackDir, "snissn/demo", releasepack.DefaultReleaseTag, "LatestSentinelV2")

	// 3. Submodule tag with '/' escapes safely inside cache root.
	subRes, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/demo@sub/v1.2.3",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch submodule tag: %v", err)
	}
	rel, err := filepath.Rel(cacheDir, subRes.PackDir)
	if err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("submodule pack dir %q escaped cache root %q", subRes.PackDir, cacheDir)
	}
	if !strings.Contains(filepath.ToSlash(rel), "sub%2fv1.2.3") {
		t.Fatalf("expected escaped submodule tag directory, got rel=%q", rel)
	}
	assertPackSearchable(t, subRes.PackDir, "snissn/demo", "sub/v1.2.3", "SubmoduleTagSentinel")

	// 4. Traversal / malformed specs fail closed.
	badSpecs := []string{
		"",
		"noslash",
		"../evil/repo",
		"owner/../evil",
		"owner/repo@../evil",
		"owner/repo@sub/../evil",
		"owner/repo@/abs",
		"owner/repo@a\\b",
		"owner/repo@",
		"owner/repo@.",
		"owner/repo@..",
	}
	for _, bad := range badSpecs {
		if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
			Spec:       bad,
			CacheDir:   cacheDir,
			APIBaseURL: gh.srv.URL,
		}); err == nil {
			t.Fatalf("expected error for invalid spec %q, got nil", bad)
		}
	}
}

func TestFetchGuardrailAndTamperFailClosed(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "pack-cache")
	gh := newMockGitHubReleaseServer(t)

	packOK := buildPhysicalPackFixture(t, "snissn/guard", "v1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "GuardOKSentinel", "")
	packBad := buildPhysicalPackFixture(t, "snissn/guard", "v2", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "GuardBadSentinel", "")
	packVec := buildPhysicalPackFixture(t, "snissn/guard", "vec", "cccccccccccccccccccccccccccccccccccccccc", "GuardVecSentinel", "v1|hashing|64")

	// 1. Oversized pack rejected BEFORE archive GET.
	gh.setRelease("snissn/guard", "v1", &mockReleaseAsset{pack: packOK, etag: `"v1"`})
	archBefore := gh.archiveReqs.Load()
	_, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/guard@v1",
		CacheDir:   cacheDir,
		MaxBytes:   16, // tiny limit
		APIBaseURL: gh.srv.URL,
	})
	if !errors.Is(err, releasepack.ErrSizeLimitExceeded) {
		t.Fatalf("expected ErrSizeLimitExceeded, got %v", err)
	}
	if gh.archiveReqs.Load() != archBefore {
		t.Fatalf("expected 0 archive GETs when max-bytes guardrail triggers, got %d", gh.archiveReqs.Load()-archBefore)
	}

	// --yes bypasses guardrail.
	okRes, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/guard@v1",
		CacheDir:   cacheDir,
		MaxBytes:   16,
		Yes:        true,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch with Yes=true failed: %v", err)
	}

	// 2. Tampered archive fails closed, leaves zero partial gen dirs, and leaves .current.json untouched.
	targetDir := filepath.Dir(okRes.PackDir)
	curBefore, err := os.ReadFile(filepath.Join(targetDir, releasepack.CurrentPointerFileName))
	if err != nil {
		t.Fatalf("read .current.json before tamper: %v", err)
	}
	gh.setRelease("snissn/guard", "v1", &mockReleaseAsset{pack: packBad, etag: `"v1-tampered"`, corruptArch: true})
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/guard@v1",
		CacheDir:   cacheDir,
		Refresh:    true,
		APIBaseURL: gh.srv.URL,
	}); err == nil {
		t.Fatalf("expected tampered archive fetch to fail closed")
	}
	curAfter, err := os.ReadFile(filepath.Join(targetDir, releasepack.CurrentPointerFileName))
	if err != nil {
		t.Fatalf("read .current.json after tamper: %v", err)
	}
	if string(curBefore) != string(curAfter) {
		t.Fatalf(".current.json changed after failed tampered fetch")
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		t.Fatalf("readdir targetDir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-") {
			t.Fatalf("leftover staging dir after tampered fetch: %s", e.Name())
		}
		if strings.HasPrefix(e.Name(), "gen-") && e.Name() != filepath.Base(okRes.PackDir) {
			t.Fatalf("unexpected partial generation dir after tampered fetch: %s", e.Name())
		}
	}

	// 3. Checksum sidecar mismatch fails closed.
	gh.setRelease("snissn/guard", "v2", &mockReleaseAsset{pack: packBad, badChecksum: true})
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/guard@v2",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	}); err == nil {
		t.Fatalf("expected checksum mismatch to fail closed")
	}

	// 4. Missing release (404) and missing manifest asset both return ErrPackNotFound.
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/missing@v1",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	}); !errors.Is(err, releasepack.ErrPackNotFound) {
		t.Fatalf("expected ErrPackNotFound on 404, got %v", err)
	}
	gh.setRelease("snissn/guard", "legacy-only", &mockReleaseAsset{pack: packOK, omitManifest: true})
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/guard@legacy-only",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	}); !errors.Is(err, releasepack.ErrPackNotFound) {
		t.Fatalf("expected ErrPackNotFound when manifest asset is absent, got %v", err)
	}

	// 5. Fingerprint mismatch fails closed unless AllowFingerprintMismatch=true.
	gh.setRelease("snissn/guard", "vec", &mockReleaseAsset{pack: packVec})
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:                     "snissn/guard@vec",
		CacheDir:                 cacheDir,
		ExpectedEmbedFingerprint: "v1|hashing|128",
		APIBaseURL:               gh.srv.URL,
	}); !errors.Is(err, releasepack.ErrFingerprintMismatch) {
		t.Fatalf("expected ErrFingerprintMismatch, got %v", err)
	}
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:                     "snissn/guard@vec",
		CacheDir:                 cacheDir,
		ExpectedEmbedFingerprint: "v1|hashing|128",
		AllowFingerprintMismatch: true,
		APIBaseURL:               gh.srv.URL,
	}); err != nil {
		t.Fatalf("expected AllowFingerprintMismatch=true to succeed, got %v", err)
	}

	// 6. FetchIntoDir installs directly into destDataDir cleanly.
	intoDir := filepath.Join(t.TempDir(), "ci-into-db")
	intoRes, err := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
		Spec:       "snissn/guard@vec",
		APIBaseURL: gh.srv.URL,
	}, intoDir)
	if err != nil {
		t.Fatalf("FetchIntoDir: %v", err)
	}
	if intoRes.PackDir != intoDir {
		t.Fatalf("FetchIntoDir PackDir = %q, want %q", intoRes.PackDir, intoDir)
	}
	assertPackSearchable(t, intoDir, "snissn/guard", "vec", "GuardVecSentinel")
}

func TestCacheLRUPrune(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "lru-cache")
	gh := newMockGitHubReleaseServer(t)

	pOld1 := buildPhysicalPackFixture(t, "snissn/old", releasepack.DefaultReleaseTag, "1000000000000000000000000000000000000001", "OldSentinel1", "")
	pOld2 := buildPhysicalPackFixture(t, "snissn/old", releasepack.DefaultReleaseTag, "1000000000000000000000000000000000000002", "OldSentinel2", "")
	pNew := buildPhysicalPackFixture(t, "snissn/new", "v1", "2000000000000000000000000000000000000001", "NewSentinel1", "")

	// Populate superseded generation on snissn/old + active generation on snissn/old + active generation on snissn/new.
	gh.setRelease("snissn/old", releasepack.DefaultReleaseTag, &mockReleaseAsset{pack: pOld1, etag: `"o1"`})
	rOld1, err := releasepack.Fetch(ctx, releasepack.FetchOptions{Spec: "snissn/old", CacheDir: cacheDir, APIBaseURL: gh.srv.URL})
	if err != nil {
		t.Fatalf("fetch old v1: %v", err)
	}
	gh.setRelease("snissn/old", releasepack.DefaultReleaseTag, &mockReleaseAsset{pack: pOld2, etag: `"o2"`})
	rOld2, err := releasepack.Fetch(ctx, releasepack.FetchOptions{Spec: "snissn/old", CacheDir: cacheDir, APIBaseURL: gh.srv.URL})
	if err != nil {
		t.Fatalf("fetch old v2: %v", err)
	}

	// Ensure snissn/new has a strictly newer LastAccessedAt timestamp.
	time.Sleep(15 * time.Millisecond)
	gh.setRelease("snissn/new", "v1", &mockReleaseAsset{pack: pNew, etag: `"n1"`})
	rNew, err := releasepack.Fetch(ctx, releasepack.FetchOptions{Spec: "snissn/new@v1", CacheDir: cacheDir, APIBaseURL: gh.srv.URL})
	if err != nil {
		t.Fatalf("fetch new v1: %v", err)
	}

	list, err := releasepack.CacheList(cacheDir)
	if err != nil {
		t.Fatalf("CacheList: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("expected 3 cached generations (1 superseded + 2 active), got %d: %+v", len(list), list)
	}

	// Find size of snissn/new so budget fits only snissn/new.
	var newBytes int64
	for _, e := range list {
		if e.PackDir == rNew.PackDir {
			newBytes = e.Bytes
		}
	}
	if newBytes <= 0 {
		t.Fatalf("expected positive bytes for snissn/new")
	}

	pruneRes, err := releasepack.CachePrune(cacheDir, newBytes+1024)
	if err != nil {
		t.Fatalf("CachePrune: %v", err)
	}
	if pruneRes.BytesAfter > newBytes+1024 {
		t.Fatalf("BytesAfter %d exceeds budget %d", pruneRes.BytesAfter, newBytes+1024)
	}
	if len(pruneRes.Removed) != 2 || len(pruneRes.Kept) != 1 {
		t.Fatalf("expected 2 removed (superseded + oldest active) and 1 kept, got removed=%d kept=%d", len(pruneRes.Removed), len(pruneRes.Kept))
	}
	if pruneRes.Kept[0].PackDir != rNew.PackDir {
		t.Fatalf("expected newest pack %q to be kept, got %q", rNew.PackDir, pruneRes.Kept[0].PackDir)
	}
	if _, err := os.Stat(rOld1.PackDir); !os.IsNotExist(err) {
		t.Fatalf("expected superseded generation %q removed", rOld1.PackDir)
	}
	if _, err := os.Stat(rOld2.PackDir); !os.IsNotExist(err) {
		t.Fatalf("expected oldest active generation %q removed", rOld2.PackDir)
	}
}

func TestFetchConcurrentSameTargetRace(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "conc-cache")
	gh := newMockGitHubReleaseServer(t)

	p := buildPhysicalPackFixture(t, "snissn/conc", "v1", "5555555555555555555555555555555555555555", "ConcurrentSentinel", "")
	gh.setRelease("snissn/conc", "v1", &mockReleaseAsset{pack: p, etag: `"c1"`})

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	dirs := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
				Spec:       "snissn/conc@v1",
				CacheDir:   cacheDir,
				APIBaseURL: gh.srv.URL,
			})
			if err != nil {
				errs <- err
				return
			}
			dirs <- res.PackDir
		}()
	}
	wg.Wait()
	close(errs)
	close(dirs)

	for err := range errs {
		t.Fatalf("concurrent Fetch error: %v", err)
	}
	var first string
	for d := range dirs {
		if first == "" {
			first = d
		} else if d != first {
			t.Fatalf("concurrent Fetch returned differing PackDirs: %q vs %q", first, d)
		}
	}
	assertPackSearchable(t, first, "snissn/conc", "v1", "ConcurrentSentinel")
}

func TestFetchIntoDirValidatesTargetIdentityAndExactMaxBytesAndSelfHealsCorruptGen(t *testing.T) {
	ctx := context.Background()
	gh := newMockGitHubReleaseServer(t)

	packV1 := buildPhysicalPackFixture(t, "snissn/upgrade", "v1.0.0", "1111111111111111111111111111111111111111", "UpgradeSentinelV1", "")
	packV2 := buildPhysicalPackFixture(t, "snissn/upgrade", "v2.0.0", "2222222222222222222222222222222222222222", "UpgradeSentinelV2", "")
	gh.setRelease("snissn/upgrade", "v1.0.0", &mockReleaseAsset{pack: packV1, etag: `"u1"`})
	gh.setRelease("snissn/upgrade", "v2.0.0", &mockReleaseAsset{pack: packV2, etag: `"u2"`})

	// 1. FetchIntoDir v1, then verify offline v2 fails closed, then online v2 replaces v1 cleanly.
	intoDir := filepath.Join(t.TempDir(), "into-target")
	res1, err := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
		Spec:       "snissn/upgrade@v1.0.0",
		APIBaseURL: gh.srv.URL,
	}, intoDir)
	if err != nil || res1.CacheHit {
		t.Fatalf("FetchIntoDir v1 = (%+v, %v), want fresh download", res1, err)
	}
	assertPackSearchable(t, intoDir, "snissn/upgrade", "v1.0.0", "UpgradeSentinelV1")

	if _, err := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
		Spec:       "snissn/upgrade@v2.0.0",
		Offline:    true,
		APIBaseURL: gh.srv.URL,
	}, intoDir); !errors.Is(err, releasepack.ErrOfflineCacheMiss) {
		t.Fatalf("FetchIntoDir offline v2 over v1 err = %v, want ErrOfflineCacheMiss", err)
	}

	res2, err := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
		Spec:       "snissn/upgrade@v2.0.0",
		APIBaseURL: gh.srv.URL,
	}, intoDir)
	if err != nil || res2.CacheHit {
		t.Fatalf("FetchIntoDir v2 over v1 = (%+v, %v), want fresh v2 install (not stale v1 cache hit)", res2, err)
	}
	assertPackSearchable(t, intoDir, "snissn/upgrade", "v2.0.0", "UpgradeSentinelV2")

	// 2. Exact MaxBytes == manifest.UnpackedBytes must succeed (embedded manifest headroom).
	cacheDir := filepath.Join(t.TempDir(), "tight-cache")
	exactLimit := packV1.Result.Manifest.UnpackedBytes
	if packV1.Result.Manifest.ArchiveBytes > exactLimit {
		exactLimit = packV1.Result.Manifest.ArchiveBytes
	}
	rExact, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/upgrade@v1.0.0",
		CacheDir:   cacheDir,
		MaxBytes:   exactLimit,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch with exact MaxBytes == UnpackedBytes (%d) failed: %v", exactLimit, err)
	}
	assertPackSearchable(t, rExact.PackDir, "snissn/upgrade", "v1.0.0", "UpgradeSentinelV1")

	// 3. Corrupt existing gen-<sha16> directory (remove treedb/index.db leaving other files)
	// and verify Fetch self-heals by replacing the invalid generation directory cleanly.
	if err := os.Remove(filepath.Join(rExact.PackDir, "treedb", "index.db")); err != nil {
		t.Fatalf("corrupt cached generation: %v", err)
	}
	rHealed, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/upgrade@v1.0.0",
		CacheDir:   cacheDir,
		Refresh:    true,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch failed to self-heal corrupt generation dir: %v", err)
	}
	if rHealed.CacheHit {
		t.Fatalf("expected CacheHit=false when self-healing corrupt generation")
	}
	assertPackSearchable(t, rHealed.PackDir, "snissn/upgrade", "v1.0.0", "UpgradeSentinelV1")
}

func TestFetchTargetLockHonorsContextCancelInProcess(t *testing.T) {
	cacheDir := filepath.Join(t.TempDir(), "pack-cache")
	pack := buildPhysicalPackFixture(t, "snissn/lockcancel", "v1.0.0", "5555555555555555555555555555555555555555", "LockCancelSentinel", "")

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var enteredOnce sync.Once

	gh := newMockGitHubReleaseServer(t)
	gh.setRelease("snissn/lockcancel", "v1.0.0", &mockReleaseAsset{pack: pack, etag: `"lc-v1"`})

	blockingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			enteredOnce.Do(func() { close(firstEntered) })
			<-releaseFirst
		}
		gh.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer blockingSrv.Close()

	firstErrCh := make(chan error, 1)
	go func() {
		_, err := releasepack.Fetch(context.Background(), releasepack.FetchOptions{
			Spec:       "snissn/lockcancel@v1.0.0",
			CacheDir:   cacheDir,
			APIBaseURL: blockingSrv.URL,
		})
		firstErrCh <- err
	}()

	select {
	case <-firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first Fetch to reach asset download")
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel2()
	start := time.Now()
	_, err2 := releasepack.Fetch(ctx2, releasepack.FetchOptions{
		Spec:       "snissn/lockcancel@v1.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: blockingSrv.URL,
	})
	elapsed := time.Since(start)
	close(releaseFirst)

	if !errors.Is(err2, context.DeadlineExceeded) {
		t.Fatalf("second Fetch err = %v, want context.DeadlineExceeded", err2)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("second Fetch waited %v instead of honoring context deadline", elapsed)
	}
	if err1 := <-firstErrCh; err1 != nil {
		t.Fatalf("first Fetch failed after unblock: %v", err1)
	}
}

func TestPinnedGenerationNotPrunedBySupersededOrCachePrune(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "pack-cache")
	gh := newMockGitHubReleaseServer(t)

	packV1 := buildPhysicalPackFixture(t, "snissn/pintarget", releasepack.DefaultReleaseTag, "6666666666666666666666666666666666666666", "PinSentinelV1", "")
	packV2 := buildPhysicalPackFixture(t, "snissn/pintarget", releasepack.DefaultReleaseTag, "7777777777777777777777777777777777777777", "PinSentinelV2", "")
	gh.setRelease("snissn/pintarget", releasepack.DefaultReleaseTag, &mockReleaseAsset{pack: packV1, etag: `"pin-v1"`})

	r1, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:          "snissn/pintarget",
		CacheDir:      cacheDir,
		APIBaseURL:    gh.srv.URL,
		PinGeneration: true,
	})
	if err != nil {
		t.Fatalf("Fetch v1 pinned: %v", err)
	}
	if r1.ReleasePin == nil {
		t.Fatal("expected non-nil ReleasePin for v1")
	}
	defer func() {
		if r1.ReleasePin != nil {
			r1.ReleasePin()
		}
	}()

	gh.setRelease("snissn/pintarget", releasepack.DefaultReleaseTag, &mockReleaseAsset{pack: packV2, etag: `"pin-v2"`})
	r2, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:          "snissn/pintarget",
		CacheDir:      cacheDir,
		APIBaseURL:    gh.srv.URL,
		PinGeneration: true,
	})
	if err != nil {
		t.Fatalf("Fetch v2 pinned: %v", err)
	}
	if r2.ReleasePin == nil {
		t.Fatal("expected non-nil ReleasePin for v2")
	}
	defer func() {
		if r2.ReleasePin != nil {
			r2.ReleasePin()
		}
	}()

	targetDir := filepath.Dir(r2.PackDir)
	if err := releasepack.PruneTargetSuperseded(targetDir, filepath.Base(r2.PackDir)); err != nil {
		t.Fatalf("PruneTargetSuperseded while v1 pinned: %v", err)
	}
	if _, err := os.Stat(r1.PackDir); err != nil {
		t.Fatalf("pinned superseded generation v1 was pruned unexpectedly: %v", err)
	}

	pruneRes, err := releasepack.CachePrune(cacheDir, 0)
	if err != nil {
		t.Fatalf("CachePrune(0) while both pinned: %v", err)
	}
	if len(pruneRes.Removed) != 0 {
		t.Fatalf("expected 0 removed generations while pinned, removed=%d", len(pruneRes.Removed))
	}
	assertPackSearchable(t, r1.PackDir, "snissn/pintarget", releasepack.DefaultReleaseTag, "PinSentinelV1")
	assertPackSearchable(t, r2.PackDir, "snissn/pintarget", releasepack.DefaultReleaseTag, "PinSentinelV2")

	// Releasing v1 pin lets PruneTargetSuperseded reclaim v1 while keeping pinned v2.
	r1.ReleasePin()
	r1.ReleasePin = nil
	if err := releasepack.PruneTargetSuperseded(targetDir, filepath.Base(r2.PackDir)); err != nil {
		t.Fatalf("PruneTargetSuperseded after unpinning v1: %v", err)
	}
	if _, err := os.Stat(r1.PackDir); !os.IsNotExist(err) {
		t.Fatalf("expected unpinned superseded v1 to be removed, stat err=%v", err)
	}
	assertPackSearchable(t, r2.PackDir, "snissn/pintarget", releasepack.DefaultReleaseTag, "PinSentinelV2")

	// Releasing v2 pin lets CachePrune(0) reclaim v2 as well.
	r2.ReleasePin()
	r2.ReleasePin = nil
	pruneRes2, err := releasepack.CachePrune(cacheDir, 0)
	if err != nil {
		t.Fatalf("CachePrune(0) after unpinning v2: %v", err)
	}
	if len(pruneRes2.Removed) != 1 {
		t.Fatalf("expected 1 removed generation after unpinning v2, got %d", len(pruneRes2.Removed))
	}
	if _, err := os.Stat(r2.PackDir); !os.IsNotExist(err) {
		t.Fatalf("expected unpinned v2 to be removed, stat err=%v", err)
	}
}

func TestCodeRabbitHardeningRegressions(t *testing.T) {
	ctx := context.Background()

	// 1. Case-distinct tags encode distinctly even on case-insensitive volumes.
	low, err := releasepack.EscapeCacheTag("v1")
	if err != nil {
		t.Fatalf("EscapeCacheTag(v1): %v", err)
	}
	high, err := releasepack.EscapeCacheTag("V1")
	if err != nil {
		t.Fatalf("EscapeCacheTag(V1): %v", err)
	}
	if strings.EqualFold(low, high) {
		t.Fatalf("expected case-distinct cache tags for v1 vs V1, got %q vs %q", low, high)
	}

	// 2. Truncated treedb/index.db fails ValidateGenerationDir -> offline miss & online self-heal.
	cacheDir := filepath.Join(t.TempDir(), "pack-cache")
	gh := newMockGitHubReleaseServer(t)
	pack := buildPhysicalPackFixture(t, "snissn/trunc", "v1.0.0", "8888888888888888888888888888888888888888", "TruncSentinel", "")
	gh.setRelease("snissn/trunc", "v1.0.0", &mockReleaseAsset{pack: pack, etag: `"t1"`})

	r1, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/trunc@v1.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch trunc #1: %v", err)
	}
	if err := os.Truncate(filepath.Join(r1.PackDir, "treedb", "index.db"), 0); err != nil {
		t.Fatalf("truncate index.db: %v", err)
	}
	if _, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/trunc@v1.0.0",
		CacheDir:   cacheDir,
		Offline:    true,
		APIBaseURL: gh.srv.URL,
	}); !errors.Is(err, releasepack.ErrOfflineCacheMiss) {
		t.Fatalf("offline Fetch after 0-byte index.db err = %v, want ErrOfflineCacheMiss", err)
	}
	rHealed, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/trunc@v1.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil || rHealed.CacheHit {
		t.Fatalf("online Fetch self-heal after 0-byte index.db = (%+v, %v), want fresh repair", rHealed, err)
	}
	assertPackSearchable(t, rHealed.PackDir, "snissn/trunc", "v1.0.0", "TruncSentinel")

	// 3. Remote manifest targeting a different repo/tag is rejected (not ErrPackNotFound).
	wrongPack := buildPhysicalPackFixture(t, "other/repo", "v9.9.9", "9999999999999999999999999999999999999999", "WrongTargetSentinel", "")
	gh.setRelease("snissn/trunc", "v2.0.0", &mockReleaseAsset{pack: wrongPack, etag: `"wrong"`})
	_, mismatchErr := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/trunc@v2.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if mismatchErr == nil || errors.Is(mismatchErr, releasepack.ErrPackNotFound) {
		t.Fatalf("expected explicit target mismatch error (not ErrPackNotFound), got %v", mismatchErr)
	}

	// 4. Cross-origin asset URL does NOT receive Authorization bearer token,
	//    and slash-containing release tag encodes "/" as "%2F" on the wire.
	var sawAssetAuth atomic.Bool
	var sawEncodedSlash atomic.Bool
	crossAssetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawAssetAuth.Store(true)
		}
		gh.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer crossAssetSrv.Close()

	slashPack := buildPhysicalPackFixture(t, "snissn/authscope", "sub/v1.0.0", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "AuthScopeSentinel", "")
	gh.setRelease("snissn/authscope", "sub/v1.0.0", &mockReleaseAsset{pack: slashPack, etag: `"a1"`})
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.EscapedPath(), "sub%2Fv1.0.0") {
			sawEncodedSlash.Store(true)
		}
		if strings.HasPrefix(r.URL.Path, "/repos/") && strings.Contains(r.URL.Path, "/releases/tags/") {
			if r.Header.Get("Authorization") != "Bearer secret-test-token" {
				http.Error(w, "missing expected api auth", http.StatusUnauthorized)
				return
			}
			// Point asset URLs to the separate cross-origin server (different port).
			mName := releasepack.ManifestFileName
			cName := releasepack.ChecksumFileName
			aName := slashPack.Result.Manifest.ArchiveName
			base := crossAssetSrv.URL + "/dl/snissn/authscope@sub/v1.0.0/"
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"tag_name":"sub/v1.0.0","assets":[`+
				`{"name":%q,"url":%q,"browser_download_url":%q},`+
				`{"name":%q,"url":%q,"browser_download_url":%q},`+
				`{"name":%q,"url":%q,"browser_download_url":%q}`+
				`]}`,
				mName, base+mName, base+mName,
				cName, base+cName, base+cName,
				aName, base+aName, base+aName,
			)
			return
		}
		http.NotFound(w, r)
	}))
	defer apiSrv.Close()

	rAuth, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/authscope@sub/v1.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: apiSrv.URL,
		Token:      "secret-test-token",
	})
	if err != nil {
		t.Fatalf("Fetch with cross-origin asset server: %v", err)
	}
	if !sawEncodedSlash.Load() {
		t.Fatal("expected slash tag to be percent-encoded (%2F) in GitHub release API URL")
	}
	if sawAssetAuth.Load() {
		t.Fatal("Authorization bearer token leaked to cross-origin asset server")
	}
	assertPackSearchable(t, rAuth.PackDir, "snissn/authscope", "sub/v1.0.0", "AuthScopeSentinel")

	// 5. Unreadable/corrupt .current.json fails closed during prune instead of deleting active gen.
	targetDir := filepath.Dir(rAuth.PackDir)
	if err := os.WriteFile(filepath.Join(targetDir, releasepack.CurrentPointerFileName), []byte("{corrupt"), 0o644); err != nil {
		t.Fatalf("corrupt .current.json: %v", err)
	}
	if err := releasepack.PruneTargetSuperseded(targetDir, "gen-nonexistent"); err == nil {
		t.Fatal("expected PruneTargetSuperseded to fail closed on corrupt .current.json")
	}
	if _, err := os.Stat(rAuth.PackDir); err != nil {
		t.Fatalf("expected active generation to survive failed prune on corrupt pointer: %v", err)
	}
}

func TestFetchIntoDirRejectsOpenDestinationStore(t *testing.T) {
	ctx := context.Background()
	gh := newMockGitHubReleaseServer(t)

	packV1 := buildPhysicalPackFixture(t, "snissn/openlock", "v1.0.0", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "OpenLockV1", "")
	packV2 := buildPhysicalPackFixture(t, "snissn/openlock", "v2.0.0", "cccccccccccccccccccccccccccccccccccccccc", "OpenLockV2", "")
	gh.setRelease("snissn/openlock", "v1.0.0", &mockReleaseAsset{pack: packV1, etag: `"ol-v1"`})
	gh.setRelease("snissn/openlock", "v2.0.0", &mockReleaseAsset{pack: packV2, etag: `"ol-v2"`})

	intoDir := filepath.Join(t.TempDir(), "into-open")
	if _, err := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
		Spec:       "snissn/openlock@v1.0.0",
		APIBaseURL: gh.srv.URL,
	}, intoDir); err != nil {
		t.Fatalf("FetchIntoDir v1: %v", err)
	}

	// Open the destination store in RW mode (holding TreeDB's LOCK file).
	cfg := config.ReadOnlyPackConfig(intoDir, "snissn/openlock", "v1.0.0")
	rwStore, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open RW destination store: %v", err)
	}

	// Installing v2 over an open RW store must fail closed without replacing v1.
	_, lockErr := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
		Spec:       "snissn/openlock@v2.0.0",
		APIBaseURL: gh.srv.URL,
	}, intoDir)
	if lockErr == nil || !strings.Contains(strings.ToLower(lockErr.Error()), "locked") {
		_ = rwStore.Close()
		t.Fatalf("expected locked error when replacing open store, got %v", lockErr)
	}
	if err := rwStore.Close(); err != nil {
		t.Fatalf("close RW destination store: %v", err)
	}

	// Original v1 must still be intact.
	assertPackSearchable(t, intoDir, "snissn/openlock", "v1.0.0", "OpenLockV1")

	// Once closed, installing v2 succeeds cleanly.
	if _, err := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
		Spec:       "snissn/openlock@v2.0.0",
		APIBaseURL: gh.srv.URL,
	}, intoDir); err != nil {
		t.Fatalf("FetchIntoDir v2 after close: %v", err)
	}
	assertPackSearchable(t, intoDir, "snissn/openlock", "v2.0.0", "OpenLockV2")
}

func TestValidateGenerationDir_FormatJSONRebindSizeChange(t *testing.T) {
	ctx := context.Background()
	cacheDir := filepath.Join(t.TempDir(), "pack-cache")
	gh := newMockGitHubReleaseServer(t)
	pack := buildPhysicalPackFixture(t, "snissn/fmtjson", "v1.0.0", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "FmtJSONSentinel", "")
	gh.setRelease("snissn/fmtjson", "v1.0.0", &mockReleaseAsset{pack: pack, etag: `"f1"`})

	res, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
		Spec:       "snissn/fmtjson@v1.0.0",
		CacheDir:   cacheDir,
		APIBaseURL: gh.srv.URL,
	})
	if err != nil {
		t.Fatalf("Fetch #1: %v", err)
	}

	fmtPath := filepath.Join(res.PackDir, "treedb", "format.json")
	orig, err := os.ReadFile(fmtPath)
	if err != nil {
		t.Fatalf("read format.json: %v", err)
	}
	// Simulate store_id decimal width changing by 2 bytes while remaining valid JSON.
	padded := append(append([]byte(nil), orig...), ' ', ' ')
	if err := os.WriteFile(fmtPath, padded, 0o644); err != nil {
		t.Fatalf("write padded format.json: %v", err)
	}
	if _, err := releasepack.ValidateGenerationDir(res.PackDir, res.ArchiveSHA256); err != nil {
		t.Fatalf("ValidateGenerationDir rejected valid size-shifted format.json: %v", err)
	}

	// Corrupt/truncated format.json must still fail validation.
	if err := os.WriteFile(fmtPath, orig[:len(orig)/2], 0o644); err != nil {
		t.Fatalf("write truncated format.json: %v", err)
	}
	if _, err := releasepack.ValidateGenerationDir(res.PackDir, res.ArchiveSHA256); err == nil {
		t.Fatalf("ValidateGenerationDir accepted truncated invalid format.json")
	}
}
