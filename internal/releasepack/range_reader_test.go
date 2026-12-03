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

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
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
