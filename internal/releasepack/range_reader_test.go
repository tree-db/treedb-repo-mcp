package releasepack

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestHTTPRangeReaderAt_BlockCacheSingleFlightAndRedirectRefresh(t *testing.T) {
	payload := make([]byte, 256<<10)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	var signedGen atomic.Int64
	signedGen.Store(1)
	var redirectHits atomic.Int64
	var rangeHits atomic.Int64

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cdn/seg.log" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization header leaked to redirected CDN URL: %q", got)
		}
		gen, _ := strconv.ParseInt(r.URL.Query().Get("gen"), 10, 64)
		if gen < signedGen.Load() {
			http.Error(w, "signed URL expired", http.StatusForbidden)
			return
		}
		rangeHits.Add(1)
		serveRangeBytes(w, r, payload)
	}))
	defer cdnSrv.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/asset/seg.log" {
			redirectHits.Add(1)
			gen := signedGen.Load()
			http.Redirect(w, r, fmt.Sprintf("%s/cdn/seg.log?gen=%d", cdnSrv.URL, gen), http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	rr, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:           srv.URL + "/asset/seg.log",
		Size:          int64(len(payload)),
		BlockSize:     16 << 10,
		MaxCacheBytes: 64 << 10,
		Token:         "ghp_secret_test_token",
		APIBaseURL:    srv.URL,
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt: %v", err)
	}
	defer rr.Close()

	// Concurrent reads to the same block should single-flight into a single Range miss.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 4096)
			n, err := rr.ReadAt(buf, 1024)
			if err != nil {
				t.Errorf("ReadAt concurrent: %v", err)
				return
			}
			if n != len(buf) || !bytes.Equal(buf, payload[1024:1024+4096]) {
				t.Errorf("ReadAt concurrent mismatch")
			}
		}()
	}
	wg.Wait()

	if got := redirectHits.Load(); got != 1 {
		t.Fatalf("expected 1 redirect resolution, got %d", got)
	}
	if got := rangeHits.Load(); got != 1 {
		t.Fatalf("expected 1 single-flight Range fetch, got %d", got)
	}

	// Cross-block read should reuse the cached redirect URL without hitting /asset/seg.log again.
	cross := make([]byte, 20<<10)
	if n, err := rr.ReadAt(cross, (16<<10)-1024); err != nil || n != len(cross) {
		t.Fatalf("cross-block ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(cross, payload[(16<<10)-1024:(16<<10)-1024+len(cross)]) {
		t.Fatalf("cross-block ReadAt data mismatch")
	}
	if got := redirectHits.Load(); got != 1 {
		t.Fatalf("expected cached redirect reuse (1 redirect hit), got %d", got)
	}

	// Expire the signed URL: next uncached block read should transparently refresh once!
	signedGen.Store(2)
	tail := make([]byte, 8192)
	off := int64(len(payload) - 4096)
	n, err := rr.ReadAt(tail, off)
	if err != io.EOF {
		t.Fatalf("expected io.EOF at tail, got err=%v", err)
	}
	if n != 4096 || !bytes.Equal(tail[:n], payload[off:]) {
		t.Fatalf("tail ReadAt mismatch: n=%d", n)
	}
	st := rr.Stats()
	if st.RedirectRefreshes != 1 {
		t.Fatalf("expected 1 redirect refresh after 403 expiry, got %d", st.RedirectRefreshes)
	}
	if st.CacheHits == 0 || st.BytesFetched == 0 {
		t.Fatalf("expected non-zero stats, got %+v", st)
	}
}

func TestFetchRemoteRange_DirectHTTPAndGitHubReleaseEndToEnd(t *testing.T) {
	// 1. Build a real indexed repo with Go code & symbols and pack it with EmitRemoteLayout=true.
	repoDir := t.TempDir()
	srcCode := strings.Join([]string{
		"package demo",
		"",
		"// RemoteRangeTargetSymbol is searched over HTTP Range segments.",
		"func RemoteRangeTargetSymbol(x int) int {",
		"\treturn remoteHelperValue(x) + 42",
		"}",
		"",
		"func remoteHelperValue(n int) int {",
		"\t// " + strings.Repeat("padding-to-force-value-log-pointer-storage-", 20),
		"\treturn n * 2",
		"}",
	}, "\n")
	if err := os.WriteFile(filepath.Join(repoDir, "demo.go"), []byte(srcCode), 0o644); err != nil {
		t.Fatalf("write demo.go: %v", err)
	}
	for i := 0; i < 24; i++ {
		pad := fmt.Sprintf("package demo\n// file %d %s\nfunc PaddingFunc%02d() int { return RemoteRangeTargetSymbol(%d) }\n",
			i, strings.Repeat("filler-payload-for-leaf-and-value-logs-", 24), i, i)
		if err := os.WriteFile(filepath.Join(repoDir, fmt.Sprintf("pad_%02d.go", i)), []byte(pad), 0o644); err != nil {
			t.Fatalf("write pad_%02d.go: %v", i, err)
		}
	}

	dataDir := t.TempDir()
	cfg := config.Config{
		RepoDir:       repoDir,
		DataDir:       dataDir,
		GitHubRepo:    "acme/demo",
		DisableGitHub: true,
	}
	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo: %v", err)
	}
	if err := st.PreparePortableSnapshot(context.Background()); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW store: %v", err)
	}

	outDir := t.TempDir()
	packRes, err := PackPhysicalStore(context.Background(), PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		Repo:             "acme/demo",
		Tag:              "treedb-index-latest",
		IndexedSHA:       "0123456789abcdef0123456789abcdef01234567",
		EmitRemoteLayout: true,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore(EmitRemoteLayout): %v", err)
	}
	if packRes.Manifest.RemoteIndexArchiveName == "" || len(packRes.Manifest.RemoteSegments) == 0 {
		t.Fatalf("expected remote index archive & segments, got archive=%q segs=%d",
			packRes.Manifest.RemoteIndexArchiveName, len(packRes.Manifest.RemoteSegments))
	}
	if packRes.Manifest.RemoteIndexArchiveBytes >= packRes.Manifest.ArchiveBytes {
		t.Logf("note: tiny synthetic test DB meta=%d vs full=%d", packRes.Manifest.RemoteIndexArchiveBytes, packRes.Manifest.ArchiveBytes)
	}

	// 2A. Test Direct HTTP / S3-style prefix hosting (serving unpacked treedb/ + manifest).
	// Also verify ambient GITHUB_TOKEN / GH_TOKEN env vars are NEVER sent to direct HTTP hosts,
	// and that CacheBytes is strictly bounded across all segment readers.
	t.Run("direct-http-s3-prefix", func(t *testing.T) {
		t.Setenv("GITHUB_TOKEN", "ghp_ambient_must_not_leak_to_http_host")
		t.Setenv("GH_TOKEN", "ghp_ambient_must_not_leak_to_http_host")
		var rangeReqCount atomic.Int64
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("ambient GitHub token leaked to direct HTTP pack host: %q", got)
			}
			rel := strings.TrimPrefix(r.URL.Path, "/")
			if rel == ManifestFileName {
				http.ServeFile(w, r, packRes.ManifestPath)
				return
			}
			if strings.HasPrefix(rel, "treedb/") {
				if r.Header.Get("Range") != "" {
					rangeReqCount.Add(1)
				}
				http.ServeFile(w, r, filepath.Join(dataDir, filepath.FromSlash(rel)))
				return
			}
			http.NotFound(w, r)
		}))
		defer httpSrv.Close()

		cacheDir := t.TempDir()
		const cacheBudget = 32 << 10
		rr, err := FetchRemoteRange(context.Background(), FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:          httpSrv.URL,
				CacheDir:      cacheDir,
				HTTPClient:    httpSrv.Client(),
				PinGeneration: true,
			},
			BlockSize:  8 << 10,
			CacheBytes: cacheBudget,
		})
		if err != nil {
			t.Fatalf("FetchRemoteRange(HTTP): %v", err)
		}
		defer func() {
			if rr.ReleasePin != nil {
				rr.ReleasePin()
			}
		}()

		assertZeroLocalLogFiles(t, rr.PackDir)
		verifyRemoteRangeQueries(t, rr)
		if rangeReqCount.Load() == 0 {
			t.Fatal("expected HTTP Range requests against direct HTTP/S3 server")
		}
		if rr.SharedBlockCache != nil && rr.SharedBlockCache.Bytes() > cacheBudget {
			t.Fatalf("shared block cache exceeded budget: got %d > %d", rr.SharedBlockCache.Bytes(), cacheBudget)
		}
		// Verify generation uses standard gen-* layout discoverable by CacheList.
		if !strings.HasPrefix(filepath.Base(rr.PackDir), "gen-") {
			t.Fatalf("expected gen-* generation dir name, got %q", rr.PackDir)
		}
	})

	// 2B. Test GitHub Releases --remote-range mode (full archive MUST NEVER be fetched!).
	t.Run("github-release-remote-range", func(t *testing.T) {
		var ghSrv *httptest.Server
		ghSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/repos/acme/demo/releases/tags/treedb-index-latest":
				assets := []map[string]any{
					{
						"name":                 ManifestFileName,
						"browser_download_url": ghSrv.URL + "/dl/" + ManifestFileName,
					},
					{
						"name":                 packRes.Manifest.ArchiveName,
						"browser_download_url": ghSrv.URL + "/dl/" + packRes.Manifest.ArchiveName,
					},
					{
						"name":                 packRes.Manifest.RemoteIndexArchiveName,
						"browser_download_url": ghSrv.URL + "/dl/" + packRes.Manifest.RemoteIndexArchiveName,
					},
				}
				for _, seg := range packRes.Manifest.RemoteSegments {
					assets = append(assets, map[string]any{
						"name":                 seg.AssetName,
						"browser_download_url": ghSrv.URL + "/dl/" + seg.AssetName,
					})
				}
				body, _ := jsoncodec.Marshal(map[string]any{
					"tag_name": "treedb-index-latest",
					"assets":   assets,
				})
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
				return

			case r.URL.Path == "/dl/"+packRes.Manifest.ArchiveName:
				t.Errorf("full archive %s must NOT be downloaded in --remote-range mode!", packRes.Manifest.ArchiveName)
				http.Error(w, "full archive forbidden in remote-range mode", http.StatusForbidden)
				return

			case strings.HasPrefix(r.URL.Path, "/dl/"):
				name := strings.TrimPrefix(r.URL.Path, "/dl/")
				if strings.HasSuffix(name, ".log") {
					// Simulate GitHub Releases 302 redirect to CDN!
					http.Redirect(w, r, ghSrv.URL+"/cdn/"+name, http.StatusFound)
					return
				}
				http.ServeFile(w, r, filepath.Join(outDir, name))
				return

			case strings.HasPrefix(r.URL.Path, "/cdn/"):
				name := strings.TrimPrefix(r.URL.Path, "/cdn/")
				http.ServeFile(w, r, filepath.Join(outDir, name))
				return

			default:
				http.NotFound(w, r)
			}
		}))
		defer ghSrv.Close()

		rr, err := FetchRemoteRange(context.Background(), FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:       "acme/demo@treedb-index-latest",
				CacheDir:   t.TempDir(),
				APIBaseURL: ghSrv.URL,
				HTTPClient: ghSrv.Client(),
			},
			BlockSize:  16 << 10,
			CacheBytes: 1 << 20,
		})
		if err != nil {
			t.Fatalf("FetchRemoteRange(GitHub): %v", err)
		}
		defer func() {
			if rr.ReleasePin != nil {
				rr.ReleasePin()
			}
		}()

		assertZeroLocalLogFiles(t, rr.PackDir)
		verifyRemoteRangeQueries(t, rr)
		st := rr.AggregateRangeStats()
		if st.Requests == 0 || st.BytesFetched == 0 {
			t.Fatalf("expected non-zero remote range stats, got %+v", st)
		}
		t.Logf("GitHub Release --remote-range stats: local_dl=%d B, remote_total=%d B, range_reqs=%d, range_bytes=%d B, cache_hits=%d",
			rr.LocalBytesDownloaded, rr.RemoteSegmentBytes, st.Requests, st.BytesFetched, st.CacheHits)
	})

	// 2C. Test persistent disk block cache across FetchRemoteRange restarts (0 HTTP Range requests on 2nd open).
	t.Run("direct-http-disk-cache-restart", func(t *testing.T) {
		var rangeReqCount atomic.Int64
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rel := strings.TrimPrefix(r.URL.Path, "/")
			if rel == ManifestFileName {
				http.ServeFile(w, r, packRes.ManifestPath)
				return
			}
			if strings.HasPrefix(rel, "treedb/") {
				if r.Header.Get("Range") != "" {
					rangeReqCount.Add(1)
				}
				http.ServeFile(w, r, filepath.Join(dataDir, filepath.FromSlash(rel)))
				return
			}
			http.NotFound(w, r)
		}))
		defer httpSrv.Close()

		cacheDir := t.TempDir()
		opts := FetchRemoteRangeOptions{
			FetchOptions: FetchOptions{
				Spec:          httpSrv.URL,
				CacheDir:      cacheDir,
				HTTPClient:    httpSrv.Client(),
				PinGeneration: true,
			},
			BlockSize:      8 << 10,
			CacheBytes:     1 << 20,
			DiskCacheBytes: 4 << 20,
		}

		rr1, err := FetchRemoteRange(context.Background(), opts)
		if err != nil {
			t.Fatalf("FetchRemoteRange(1): %v", err)
		}
		verifyRemoteRangeQueries(t, rr1)
		if rr1.ReleasePin != nil {
			rr1.ReleasePin()
		}
		if rangeReqCount.Load() == 0 {
			t.Fatal("expected HTTP Range requests on cold first open")
		}
		if rr1.DiskBlockCache == nil || rr1.DiskBlockCache.Bytes() == 0 {
			t.Fatal("expected populated disk block cache after cold queries")
		}

		// Reset Range request counter and reopen fresh readers against the same cacheDir.
		rangeReqCount.Store(0)
		rr2, err := FetchRemoteRange(context.Background(), opts)
		if err != nil {
			t.Fatalf("FetchRemoteRange(2): %v", err)
		}
		defer func() {
			if rr2.ReleasePin != nil {
				rr2.ReleasePin()
			}
		}()
		verifyRemoteRangeQueries(t, rr2)
		st2 := rr2.AggregateRangeStats()
		if got := rangeReqCount.Load(); got != 0 {
			t.Fatalf("expected 0 HTTP Range requests on warm disk-cached restart, got %d (stats=%+v)", got, st2)
		}
		if st2.DiskCacheHits == 0 {
			t.Fatalf("expected non-zero DiskCacheHits on warm restart, got %+v", st2)
		}
	})
}

func TestHTTPRangeReaderAt_DiskCachePersistence(t *testing.T) {
	// Include a non-block-aligned tail so partial tail block persistence is verified too.
	const blockSize = 8 << 10
	payload := make([]byte, 3*blockSize+1234)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	var rangeReqs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeReqs.Add(1)
		serveRangeBytes(w, r, payload)
	}))
	defer srv.Close()

	diskDir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	dc1 := NewDiskRangeBlockCache(diskDir, 1<<20)
	if dc1 == nil {
		t.Fatal("expected non-nil DiskRangeBlockCache")
	}

	// Reader 1: cold HTTP fetches populate the disk block cache.
	rr1, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:        srv.URL + "/seg.log",
		Size:       int64(len(payload)),
		BlockSize:  blockSize,
		DiskCache:  dc1,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(1): %v", err)
	}
	got1 := make([]byte, len(payload))
	if n, err := rr1.ReadAt(got1, 0); err != nil || n != len(payload) {
		t.Fatalf("rr1.ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(got1, payload) {
		t.Fatal("rr1 payload mismatch")
	}
	if err := rr1.Close(); err != nil {
		t.Fatalf("rr1.Close: %v", err)
	}
	if rangeReqs.Load() == 0 {
		t.Fatal("expected HTTP Range requests from cold reader 1")
	}
	wantDiskBytes := int64(len(payload) + 4*diskBlockHeaderBytes)
	if dc1.Bytes() != wantDiskBytes {
		t.Fatalf("expected disk cache bytes %d, got %d", wantDiskBytes, dc1.Bytes())
	}

	// Reader 2: fresh reader + fresh DiskRangeBlockCache handle -> 100% DiskCacheHits, 0 HTTP requests!
	rangeReqs.Store(0)
	dc2 := NewDiskRangeBlockCache(diskDir, 1<<20)
	rr2, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:        srv.URL + "/seg.log",
		Size:       int64(len(payload)),
		BlockSize:  blockSize,
		DiskCache:  dc2,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(2): %v", err)
	}
	defer rr2.Close()

	got2 := make([]byte, len(payload))
	if n, err := rr2.ReadAt(got2, 0); err != nil || n != len(payload) {
		t.Fatalf("rr2.ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(got2, payload) {
		t.Fatal("rr2 payload mismatch")
	}
	st2 := rr2.Stats()
	if st2.Requests != 0 || rangeReqs.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests on warm disk cache, got stats=%+v server=%d", st2, rangeReqs.Load())
	}
	if st2.DiskCacheHits != 4 {
		t.Fatalf("expected 4 DiskCacheHits (3 full + 1 tail block), got %+v", st2)
	}
	if st2.CacheMisses != 0 {
		t.Fatalf("expected 0 CacheMisses, got %+v", st2)
	}

	// Second read on reader 2 should now be served from promoted RAM LRU.
	got2Again := make([]byte, blockSize)
	if n, err := rr2.ReadAt(got2Again, 0); err != nil || n != blockSize || !bytes.Equal(got2Again, payload[:blockSize]) {
		t.Fatalf("rr2 second ReadAt failed: n=%d err=%v", n, err)
	}
	if rr2.Stats().CacheHits == 0 {
		t.Fatalf("expected RAM CacheHits after disk promotion, got %+v", rr2.Stats())
	}
}

func TestDiskRangeBlockCache_EvictionAndDisable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	if NewDiskRangeBlockCache(dir, 0) != nil {
		t.Fatal("expected maxBytes=0 to disable disk cache")
	}
	if NewDiskRangeBlockCache(dir, -100) != nil {
		t.Fatal("expected maxBytes<0 to disable disk cache")
	}

	const blockSize = 8 << 10
	const entrySize = blockSize + diskBlockHeaderBytes
	const capBytes = 3 * entrySize
	dc := NewDiskRangeBlockCache(dir, capBytes)
	segHash := diskCacheSegHash("seg-evict", 8*blockSize, blockSize)

	for i := int64(0); i < 8; i++ {
		blk := bytes.Repeat([]byte{byte(i + 1)}, blockSize)
		if err := dc.Put(segHash, i, blk); err != nil {
			t.Fatalf("Put(%d): %v", i, err)
		}
		// Ensure monotonic mtimes so oldest-mtime eviction order is deterministic.
		p := dc.blockPath(segHash, i)
		ts := time.Now().Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("Chtimes(%d): %v", i, err)
		}
		if got := dc.Bytes(); got > capBytes {
			t.Fatalf("after Put(%d): disk cache bytes %d exceeded cap %d", i, got, capBytes)
		}
	}

	if got := dc.Bytes(); got != capBytes {
		t.Fatalf("expected final disk cache bytes %d, got %d", capBytes, got)
	}
	// Oldest blocks (0..4) should have been evicted; newest 3 (5, 6, 7) should remain.
	for i := int64(0); i < 5; i++ {
		if _, ok := dc.Get(segHash, i, blockSize); ok {
			t.Fatalf("expected oldest block %d to be evicted", i)
		}
	}
	for i := int64(5); i < 8; i++ {
		got, ok := dc.Get(segHash, i, blockSize)
		if !ok || len(got) != blockSize || got[0] != byte(i+1) {
			t.Fatalf("expected newest block %d to remain cached, ok=%v len=%d", i, ok, len(got))
		}
	}
}

func TestDiskRangeBlockCache_SharedDirMultiHandleAccounting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	const blkSize = 8
	const entrySize = blkSize + diskBlockHeaderBytes
	const budget = 3 * entrySize
	dc1 := NewDiskRangeBlockCache(dir, budget)
	dc2 := NewDiskRangeBlockCache(dir, budget)
	segHash := diskCacheSegHash("seg-multi-handle", 64, blkSize)

	// Four alternating writes across two independent handles with a 3-block budget
	// must never leave > budget bytes on disk.
	handles := []*DiskRangeBlockCache{dc1, dc2, dc1, dc2}
	for i, h := range handles {
		blk := bytes.Repeat([]byte{byte(i + 1)}, blkSize)
		if err := h.Put(segHash, int64(i), blk); err != nil {
			t.Fatalf("handle %d Put(%d): %v", i%2, i, err)
		}
		p := h.blockPath(segHash, int64(i))
		ts := time.Now().Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("Chtimes(%d): %v", i, err)
		}
		if got := dc1.Bytes(); got > budget {
			t.Fatalf("after alternating write %d: disk bytes %d > budget %d", i, got, budget)
		}
	}
	if got := dc2.Bytes(); got != budget {
		t.Fatalf("expected exact final disk bytes %d across handles, got %d", budget, got)
	}

	// Also stress concurrent writes from two independent handles under -race.
	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(1)
		h := dc1
		if g == 1 {
			h = dc2
		}
		go func(id int, cache *DiskRangeBlockCache) {
			defer wg.Done()
			for j := 0; j < 16; j++ {
				blkIdx := int64(id*100 + j)
				blk := bytes.Repeat([]byte{byte(j + 1)}, blkSize)
				if err := cache.Put(segHash, blkIdx, blk); err != nil {
					t.Errorf("concurrent Put(%d): %v", blkIdx, err)
					return
				}
			}
		}(g, h)
	}
	wg.Wait()
	if got := dc1.Bytes(); got > budget {
		t.Fatalf("after concurrent multi-handle writes: disk bytes %d > budget %d", got, budget)
	}
}

func TestDiskRangeBlockCache_ReopenWithSmallerBudgetEnforcesCap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	const blkSize = 8
	const entrySize = blkSize + diskBlockHeaderBytes
	dc1 := NewDiskRangeBlockCache(dir, 8*entrySize)
	segHash := diskCacheSegHash("seg-shrink", 64, blkSize)

	for i := int64(0); i < 4; i++ {
		blk := bytes.Repeat([]byte{byte(i + 1)}, blkSize)
		if err := dc1.Put(segHash, i, blk); err != nil {
			t.Fatalf("Put(%d): %v", i, err)
		}
		p := dc1.blockPath(segHash, i)
		ts := time.Now().Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("Chtimes(%d): %v", i, err)
		}
	}
	if got := dc1.Bytes(); got != 4*entrySize {
		t.Fatalf("expected %d bytes populated before shrink, got %d", 4*entrySize, got)
	}

	// Reopen the warm cache with a 1-block budget: must enforce cap immediately without any Put.
	dc2 := NewDiskRangeBlockCache(dir, entrySize)
	if got := dc2.Bytes(); got > entrySize {
		t.Fatalf("expected disk bytes <= %d immediately after reopen with smaller budget, got %d", entrySize, got)
	}
	for i := int64(0); i < 3; i++ {
		if _, ok := dc2.Get(segHash, i, blkSize); ok {
			t.Fatalf("expected older block %d to be evicted on reopen", i)
		}
	}
	got, ok := dc2.Get(segHash, 3, blkSize)
	if !ok || len(got) != blkSize || got[0] != 4 {
		t.Fatalf("expected newest block 3 to remain after shrink, ok=%v len=%d", ok, len(got))
	}
	if gotBytes := dc2.Bytes(); gotBytes != entrySize {
		t.Fatalf("expected exact %d bytes on disk after read, got %d", entrySize, gotBytes)
	}
}

func TestDiskRangeBlockCache_UpgradeReclaimsLegacyBlkFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	legacySegDir := filepath.Join(dir, "0123456789abcdef01234567")
	if err := os.MkdirAll(legacySegDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy seg dir: %v", err)
	}
	const blockSize = 4 << 10
	legacyPayload := bytes.Repeat([]byte("L"), blockSize+4)
	legacy0 := filepath.Join(legacySegDir, "0.blk")
	legacy1 := filepath.Join(legacySegDir, "1.blk")
	if err := os.WriteFile(legacy0, legacyPayload, 0o644); err != nil {
		t.Fatalf("write legacy 0.blk: %v", err)
	}
	if err := os.WriteFile(legacy1, legacyPayload, 0o644); err != nil {
		t.Fatalf("write legacy 1.blk: %v", err)
	}

	// Reopening an existing cache directory with a smaller budget must immediately
	// reclaim legacy .blk files and prune the empty legacy subdirectory.
	const capBytes = blockSize + diskBlockHeaderBytes
	dc := NewDiskRangeBlockCache(dir, capBytes)
	if dc == nil {
		t.Fatal("expected non-nil DiskRangeBlockCache")
	}
	if got := dc.Bytes(); got != 0 {
		t.Fatalf("expected legacy .blk files to be reclaimed on open, got %d bytes", got)
	}
	if _, err := os.Stat(legacy0); !os.IsNotExist(err) {
		t.Fatalf("expected legacy 0.blk to be removed, stat err=%v", err)
	}
	if _, err := os.Stat(legacySegDir); !os.IsNotExist(err) {
		t.Fatalf("expected empty legacy seg dir to be pruned, stat err=%v", err)
	}

	// If a legacy .blk file appears later, Bytes() accounts for it and Put() reclaims it
	// so total on-disk bytes strictly stay within capBytes.
	if err := os.MkdirAll(legacySegDir, 0o755); err != nil {
		t.Fatalf("re-mkdir legacy seg dir: %v", err)
	}
	if err := os.WriteFile(legacy0, legacyPayload, 0o644); err != nil {
		t.Fatalf("re-write legacy 0.blk: %v", err)
	}
	if got := dc.Bytes(); got != int64(len(legacyPayload)) {
		t.Fatalf("expected Bytes() to account for legacy .blk (%d), got %d", len(legacyPayload), got)
	}
	segHash := diskCacheSegHash("seg-upgrade", 2*blockSize, blockSize)
	if err := dc.Put(segHash, 0, bytes.Repeat([]byte("N"), blockSize)); err != nil {
		t.Fatalf("Put after legacy .blk: %v", err)
	}
	if got := dc.Bytes(); got != capBytes {
		t.Fatalf("expected disk bytes == %d after Put reclaimed legacy .blk, got %d", capBytes, got)
	}
	if _, err := os.Stat(legacy0); !os.IsNotExist(err) {
		t.Fatalf("expected legacy 0.blk to be removed during Put eviction, stat err=%v", err)
	}
	if _, err := os.Stat(legacySegDir); !os.IsNotExist(err) {
		t.Fatalf("expected empty legacy seg dir to be pruned during Put eviction, stat err=%v", err)
	}
	got, ok := dc.Get(segHash, 0, blockSize)
	if !ok || len(got) != blockSize || got[0] != 'N' {
		t.Fatalf("expected newly cached .bin block to remain readable, ok=%v len=%d", ok, len(got))
	}
}

func TestDiskRangeBlockCache_LockAcquisitionRespectsContextCancellation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	dc := NewDiskRangeBlockCache(dir, 1<<20)
	segHash := diskCacheSegHash("seg-cancel", 64, 8)

	// Hold the directory lock so subsequent PutContext must wait and observe cancellation.
	unlock, err := dc.lockDir(context.Background())
	if err != nil {
		t.Fatalf("lockDir: %v", err)
	}
	defer unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := dc.PutContext(ctx, segHash, 0, []byte("12345678")); err == nil {
		t.Fatal("expected PutContext to fail when context is cancelled while lock is held")
	}
}

func TestHTTPRangeReaderAt_DiskCacheCorruptedBlockSelfHeals(t *testing.T) {
	const blockSize = 8 << 10
	payload := make([]byte, 2*blockSize)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	var rangeReqs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeReqs.Add(1)
		serveRangeBytes(w, r, payload)
	}))
	defer srv.Close()

	diskDir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	dc := NewDiskRangeBlockCache(diskDir, 1<<20)
	segURL := srv.URL + "/corrupt-test.log"

	// Populate block 0 on disk.
	rr1, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:        segURL,
		Size:       int64(len(payload)),
		BlockSize:  blockSize,
		DiskCache:  dc,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(1): %v", err)
	}
	buf := make([]byte, blockSize)
	if n, err := rr1.ReadAt(buf, 0); err != nil || n != blockSize {
		t.Fatalf("rr1.ReadAt: n=%d err=%v", n, err)
	}
	_ = rr1.Close()

	// Truncate the cached .blk file to simulate corruption.
	blkPath := dc.blockPath(rr1.diskSegHash, 0)
	if err := os.WriteFile(blkPath, []byte("truncated"), 0o644); err != nil {
		t.Fatalf("corrupt .blk file: %v", err)
	}

	// Reader 2 should detect length mismatch, remove the bad file, refetch via HTTP, and heal disk cache.
	rangeReqs.Store(0)
	rr2, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:        segURL,
		Size:       int64(len(payload)),
		BlockSize:  blockSize,
		DiskCache:  dc,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(2): %v", err)
	}
	got2 := make([]byte, blockSize)
	if n, err := rr2.ReadAt(got2, 0); err != nil || n != blockSize {
		t.Fatalf("rr2.ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(got2, payload[:blockSize]) {
		t.Fatal("rr2 data mismatch after self-heal")
	}
	st2 := rr2.Stats()
	if st2.DiskCacheHits != 0 || st2.Requests != 1 || rangeReqs.Load() != 1 {
		t.Fatalf("expected 0 disk hits and 1 HTTP refetch on corrupted block, got stats=%+v server=%d", st2, rangeReqs.Load())
	}
	_ = rr2.Close()

	// Reader 3 should now hit the healed disk cache with 0 HTTP requests.
	rangeReqs.Store(0)
	rr3, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:        segURL,
		Size:       int64(len(payload)),
		BlockSize:  blockSize,
		DiskCache:  dc,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(3): %v", err)
	}
	defer rr3.Close()
	got3 := make([]byte, blockSize)
	if n, err := rr3.ReadAt(got3, 0); err != nil || n != blockSize || !bytes.Equal(got3, payload[:blockSize]) {
		t.Fatalf("rr3.ReadAt failed: n=%d err=%v", n, err)
	}
	st3 := rr3.Stats()
	if st3.DiskCacheHits != 1 || st3.Requests != 0 || rangeReqs.Load() != 0 {
		t.Fatalf("expected healed disk cache hit (0 HTTP reqs), got stats=%+v server=%d", st3, rangeReqs.Load())
	}
	_ = rr3.Close()

	// Same-length bit-flip corruption (CRC32C mismatch) must also be detected, removed, and self-healed.
	rawBlk, err := os.ReadFile(blkPath)
	if err != nil {
		t.Fatalf("ReadFile(.blk): %v", err)
	}
	rawBlk[0] ^= 0xFF
	if err := os.WriteFile(blkPath, rawBlk, 0o644); err != nil {
		t.Fatalf("write bit-flipped .blk: %v", err)
	}
	rangeReqs.Store(0)
	rr4, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:        segURL,
		Size:       int64(len(payload)),
		BlockSize:  blockSize,
		DiskCache:  dc,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(4): %v", err)
	}
	defer rr4.Close()
	got4 := make([]byte, blockSize)
	if n, err := rr4.ReadAt(got4, 0); err != nil || n != blockSize || !bytes.Equal(got4, payload[:blockSize]) {
		t.Fatalf("rr4.ReadAt after bit-flip failed: n=%d err=%v", n, err)
	}
	st4 := rr4.Stats()
	if st4.DiskCacheHits != 0 || st4.Requests != 1 || rangeReqs.Load() != 1 {
		t.Fatalf("expected 0 disk hits and 1 HTTP refetch on bit-flipped header, got stats=%+v server=%d", st4, rangeReqs.Load())
	}
	_ = rr4.Close()

	// Payload bit-flip (valid TDB1 magic, invalid CRC32C) must also be detected, removed, and self-healed.
	rawBlk, err = os.ReadFile(blkPath)
	if err != nil {
		t.Fatalf("ReadFile(.bin): %v", err)
	}
	if len(rawBlk) != blockSize+diskBlockHeaderBytes || string(rawBlk[:4]) != "TDB1" {
		t.Fatalf("unexpected objstore disk block format: len=%d magic=%q", len(rawBlk), string(rawBlk[:4]))
	}
	rawBlk[len(rawBlk)-1] ^= 0xFF
	if err := os.WriteFile(blkPath, rawBlk, 0o644); err != nil {
		t.Fatalf("write payload-corrupted .bin: %v", err)
	}
	rangeReqs.Store(0)
	rr5, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:        segURL,
		Size:       int64(len(payload)),
		BlockSize:  blockSize,
		DiskCache:  dc,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(5): %v", err)
	}
	defer rr5.Close()
	got5 := make([]byte, blockSize)
	if n, err := rr5.ReadAt(got5, 0); err != nil || n != blockSize || !bytes.Equal(got5, payload[:blockSize]) {
		t.Fatalf("rr5.ReadAt after payload bit-flip failed: n=%d err=%v", n, err)
	}
	st5 := rr5.Stats()
	if st5.DiskCacheHits != 0 || st5.Requests != 1 || rangeReqs.Load() != 1 {
		t.Fatalf("expected 0 disk hits and 1 HTTP refetch on CRC32C payload mismatch, got stats=%+v server=%d", st5, rangeReqs.Load())
	}
}

func TestObjstoreDelegation_SharedCacheAndAggregateRangeStats(t *testing.T) {
	const blockSize = 8 << 10
	segA := bytes.Repeat([]byte("A"), 2*blockSize)
	segB := bytes.Repeat([]byte("B"), 2*blockSize)

	var reqsA, reqsB atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.log":
			reqsA.Add(1)
			serveRangeBytes(w, r, segA)
		case "/b.log":
			reqsB.Add(1)
			serveRangeBytes(w, r, segB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	shared := NewSharedRangeBlockCache(4 * blockSize)
	diskDir := filepath.Join(t.TempDir(), rangeDiskBlocksDirName)
	dc := NewDiskRangeBlockCache(diskDir, 1<<20)

	rrA1, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:          srv.URL + "/a.log",
		Size:         int64(len(segA)),
		BlockSize:    blockSize,
		SharedCache:  shared,
		DiskCache:    dc,
		DiskCacheKey: "treedb/value_vlog/value-000001.log\x00" + strings.Repeat("a", 64),
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(A1): %v", err)
	}
	defer rrA1.Close()

	rrA2, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:          srv.URL + "/a.log",
		Size:         int64(len(segA)),
		BlockSize:    blockSize,
		SharedCache:  shared,
		DiskCache:    dc,
		DiskCacheKey: "treedb/value_vlog/value-000001.log\x00" + strings.Repeat("a", 64),
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(A2): %v", err)
	}
	defer rrA2.Close()

	rrB, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:          srv.URL + "/b.log",
		Size:         int64(len(segB)),
		BlockSize:    blockSize,
		SharedCache:  shared,
		DiskCache:    dc,
		DiskCacheKey: "treedb/value_vlog/value-000002.log\x00" + strings.Repeat("b", 64),
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(B): %v", err)
	}
	defer rrB.Close()

	buf := make([]byte, blockSize)
	if _, err := rrA1.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, segA[:blockSize]) {
		t.Fatalf("rrA1.ReadAt: %v", err)
	}
	// rrA2 shares the same content-addressed objstore.SharedRangeBlockCache key -> RAM hit, 0 HTTP requests!
	if _, err := rrA2.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, segA[:blockSize]) {
		t.Fatalf("rrA2.ReadAt: %v", err)
	}
	if reqsA.Load() != 1 {
		t.Fatalf("expected 1 HTTP request for shared segment A, got %d", reqsA.Load())
	}
	if _, err := rrB.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, segB[:blockSize]) {
		t.Fatalf("rrB.ReadAt: %v", err)
	}
	if reqsB.Load() != 1 {
		t.Fatalf("expected 1 HTTP request for segment B, got %d", reqsB.Load())
	}

	// Fresh reader with empty RAM cache against segment B should hit DiskRangeBlockCache.
	rrBDisk, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:          srv.URL + "/b.log",
		Size:         int64(len(segB)),
		BlockSize:    blockSize,
		DiskCache:    dc,
		DiskCacheKey: "treedb/value_vlog/value-000002.log\x00" + strings.Repeat("b", 64),
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(BDisk): %v", err)
	}
	defer rrBDisk.Close()
	if _, err := rrBDisk.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, segB[:blockSize]) {
		t.Fatalf("rrBDisk.ReadAt: %v", err)
	}

	res := FetchRemoteRangeResult{
		RangeReaders:     []*HTTPRangeReaderAt{rrA1, rrA2, rrB, rrBDisk},
		SharedBlockCache: shared,
		DiskBlockCache:   dc,
	}
	agg := res.AggregateRangeStats()
	if agg.Requests != 2 || agg.BytesFetched != 2*blockSize || agg.CacheHits != 1 || agg.DiskCacheHits != 1 || agg.CacheMisses != 2 {
		t.Fatalf("AggregateRangeStats mismatch: got %+v, want Requests=2 BytesFetched=%d CacheHits=1 DiskCacheHits=1 CacheMisses=2",
			agg, 2*blockSize)
	}
}

func TestHTTPRangeReaderAt_ParallelMultiBlockAndStridePrefetch(t *testing.T) {
	const blockSize = 8 << 10
	const numBlocks = 10
	payload := make([]byte, numBlocks*blockSize)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	var curInFlight atomic.Int64
	var maxInFlight atomic.Int64
	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		cur := curInFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		curInFlight.Add(-1)
		serveRangeBytes(w, r, payload)
	}))
	defer srv.Close()

	// 1. Parallel multi-block ReadAt spanning 6 blocks with MaxConcurrency=4.
	rr, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:            srv.URL + "/parallel.log",
		Size:           int64(len(payload)),
		BlockSize:      blockSize,
		MaxCacheBytes:  1 << 20,
		MaxConcurrency: 4,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(parallel): %v", err)
	}
	multi := make([]byte, 6*blockSize)
	if n, err := rr.ReadAt(multi, 0); err != nil || n != len(multi) {
		t.Fatalf("multi-block ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(multi, payload[:len(multi)]) {
		t.Fatal("multi-block ReadAt payload mismatch")
	}
	if got := maxInFlight.Load(); got < 2 || got > 4 {
		t.Fatalf("expected concurrent multi-block fetch in [2, 4], got maxInFlight=%d", got)
	}
	if err := rr.Close(); err != nil {
		t.Fatalf("rr.Close: %v", err)
	}

	// 2. Sequential-stride read-ahead: reading block 0 then block 1 triggers async prefetch of blocks 2 and 3.
	reqCount.Store(0)
	rrSeq, err := NewHTTPRangeReaderAt(HTTPRangeReaderOptions{
		URL:            srv.URL + "/stride.log",
		Size:           int64(len(payload)),
		BlockSize:      blockSize,
		MaxCacheBytes:  1 << 20,
		MaxConcurrency: 4,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPRangeReaderAt(stride): %v", err)
	}

	blkBuf := make([]byte, 4096)
	if _, err := rrSeq.ReadAt(blkBuf, 0); err != nil || !bytes.Equal(blkBuf, payload[:4096]) {
		t.Fatalf("ReadAt(block 0): %v", err)
	}
	if _, err := rrSeq.ReadAt(blkBuf, blockSize); err != nil || !bytes.Equal(blkBuf, payload[blockSize:blockSize+4096]) {
		t.Fatalf("ReadAt(block 1): %v", err)
	}

	// Wait up to 1s for async prefetch of blocks 2 and 3 to populate RAM cache.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if reqCount.Load() >= 4 && rrSeq.cache.Bytes() >= 4*blockSize {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := reqCount.Load(); got < 4 {
		t.Fatalf("expected stride prefetch to fetch blocks 2 & 3 (total >= 4 reqs), got %d", got)
	}

	// Subsequent reads to blocks 2 and 3 should be served directly from RAM cache with 0 new HTTP requests.
	beforeReqs := reqCount.Load()
	for _, idx := range []int64{2, 3} {
		off := idx * blockSize
		if _, err := rrSeq.ReadAt(blkBuf, off); err != nil || !bytes.Equal(blkBuf, payload[off:off+4096]) {
			t.Fatalf("ReadAt(block %d): %v", idx, err)
		}
	}
	if got := reqCount.Load(); got != beforeReqs {
		t.Fatalf("expected prefetched blocks 2 & 3 to hit RAM (0 new reqs), got +%d", got-beforeReqs)
	}

	// Trigger another stride prefetch (blocks 4 -> 5 -> prefetch 6, 7) and immediately Close() to verify clean drain under -race.
	_, _ = rrSeq.ReadAt(blkBuf, 4*blockSize)
	_, _ = rrSeq.ReadAt(blkBuf, 5*blockSize)
	if err := rrSeq.Close(); err != nil {
		t.Fatalf("rrSeq.Close: %v", err)
	}
}

func assertZeroLocalLogFiles(t *testing.T, packDir string) {
	t.Helper()
	_ = filepath.WalkDir(packDir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".log") {
			t.Fatalf("unexpected local .log file in remote-range cache dir: %s", p)
		}
		return nil
	})
}

func verifyRemoteRangeQueries(t *testing.T, rr FetchRemoteRangeResult) {
	t.Helper()
	roCfg := config.ReadOnlyPackConfig(rr.PackDir, rr.Repo, rr.Tag)
	roStore, err := store.OpenReadOnlyWithRemoteSegments(roCfg, rr.RemoteSegments)
	if err != nil {
		rr.CloseReaders()
		t.Fatalf("OpenReadOnlyWithRemoteSegments: %v", err)
	}
	defer roStore.Close()

	eng := search.NewEngine(roStore)
	symRes, err := eng.SearchSymbols(context.Background(), search.SymbolOptions{
		Query:    "RemoteRangeTargetSymbol",
		DefsOnly: true,
		TopK:     5,
	})
	if err != nil {
		t.Fatalf("SearchSymbols: %v", err)
	}
	if len(symRes.Hits) == 0 {
		t.Fatalf("SearchSymbols returned 0 hits for RemoteRangeTargetSymbol")
	}

	codeRes, err := eng.SearchCode(context.Background(), search.CodeOptions{
		Query: "RemoteRangeTargetSymbol",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode: %v", err)
	}
	if len(codeRes.Hits) == 0 {
		t.Fatalf("SearchCode returned 0 hits for RemoteRangeTargetSymbol")
	}
}

func serveRangeBytes(w http.ResponseWriter, r *http.Request, data []byte) {
	rng := strings.TrimSpace(r.Header.Get("Range"))
	if !strings.HasPrefix(rng, "bytes=") {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(rng, "bytes="), "-", 2)
	start, err1 := strconv.Atoi(parts[0])
	end, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || start < 0 || end < start || start >= len(data) {
		http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if end >= len(data) {
		end = len(data) - 1
	}
	chunk := data[start : end+1]
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
	w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(chunk)
}
