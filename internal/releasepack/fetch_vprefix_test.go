package releasepack_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestFetch_VPrefix404Fallback_BothDirectionsAndFetchIntoDir(t *testing.T) {
	ctx := context.Background()

	t.Run("bare-to-v-prefix-Fetch-and-FetchIntoDir", func(t *testing.T) {
		pack := buildPhysicalPackFixture(t, "acme/demo", "v1.2.3", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "VPrefixSentinelAlpha", "")
		srv := newMockGitHubReleaseServer(t)
		srv.setRelease("acme/demo", "v1.2.3", &mockReleaseAsset{pack: pack, etag: `"etag-v123"`})

		cacheDir := t.TempDir()
		res, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
			Spec:       "acme/demo@1.2.3",
			CacheDir:   cacheDir,
			APIBaseURL: srv.srv.URL,
		})
		if err != nil {
			t.Fatalf("Fetch(1.2.3 -> v1.2.3 fallback) failed: %v", err)
		}
		if res.Tag != "v1.2.3" {
			t.Fatalf("res.Tag = %q, want v1.2.3", res.Tag)
		}
		if res.CacheHit {
			t.Fatalf("expected cold fetch CacheHit=false")
		}

		// Verify .current.json was written under the resolved v1.2.3 target dir with Tag=v1.2.3.
		targetV, err := releasepack.ParsePackTarget("acme/demo", "v1.2.3")
		if err != nil {
			t.Fatal(err)
		}
		targetDir, err := releasepack.TargetCacheDir(cacheDir, targetV)
		if err != nil {
			t.Fatal(err)
		}
		ptr, err := releasepack.ReadCurrentPointer(targetDir)
		if err != nil {
			t.Fatalf("ReadCurrentPointer(v1.2.3): %v", err)
		}
		if ptr.Tag != "v1.2.3" {
			t.Fatalf("CurrentPointer.Tag = %q, want v1.2.3", ptr.Tag)
		}

		// Second Fetch requesting 1.2.3 hits 404 -> falls back to v1.2.3 -> hits local cache with 0 archive GETs!
		prevArchiveReqs := srv.archiveReqs.Load()
		res2, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
			Spec:       "acme/demo@1.2.3",
			CacheDir:   cacheDir,
			APIBaseURL: srv.srv.URL,
		})
		if err != nil {
			t.Fatalf("second Fetch(1.2.3) failed: %v", err)
		}
		if res2.Tag != "v1.2.3" || !res2.CacheHit {
			t.Fatalf("second Fetch: Tag=%q CacheHit=%v, want v1.2.3 / true", res2.Tag, res2.CacheHit)
		}
		if srv.archiveReqs.Load() != prevArchiveReqs {
			t.Fatalf("expected 0 extra archive downloads on fallback cache hit")
		}

		// FetchIntoDir with 1.2.3 -> v1.2.3 fallback.
		destDir := filepath.Join(t.TempDir(), "direct-install")
		intoRes, err := releasepack.FetchIntoDir(ctx, releasepack.FetchOptions{
			Spec:       "acme/demo@1.2.3",
			APIBaseURL: srv.srv.URL,
		}, destDir)
		if err != nil {
			t.Fatalf("FetchIntoDir(1.2.3 -> v1.2.3) failed: %v", err)
		}
		if intoRes.Tag != "v1.2.3" {
			t.Fatalf("intoRes.Tag = %q, want v1.2.3", intoRes.Tag)
		}
	})

	t.Run("v-prefix-to-bare", func(t *testing.T) {
		pack := buildPhysicalPackFixture(t, "acme/bare", "2.4.0", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "VPrefixSentinelBeta", "")
		srv := newMockGitHubReleaseServer(t)
		srv.setRelease("acme/bare", "2.4.0", &mockReleaseAsset{pack: pack, etag: `"etag-240"`})

		res, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
			Spec:       "acme/bare@v2.4.0",
			CacheDir:   t.TempDir(),
			APIBaseURL: srv.srv.URL,
		})
		if err != nil {
			t.Fatalf("Fetch(v2.4.0 -> 2.4.0 fallback) failed: %v", err)
		}
		if res.Tag != "2.4.0" {
			t.Fatalf("res.Tag = %q, want 2.4.0", res.Tag)
		}
	})
}

func TestFetch_VPrefixFallback_NeverOnLatestOrNon404OrChecksumError(t *testing.T) {
	ctx := context.Background()

	t.Run("no-fallback-on-403-or-500", func(t *testing.T) {
		for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
			var reqCount atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reqCount.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte("error"))
			}))
			t.Cleanup(ts.Close)

			_, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
				Spec:       "acme/err@1.2.3",
				CacheDir:   t.TempDir(),
				APIBaseURL: ts.URL,
			})
			if err == nil {
				t.Fatalf("status %d: expected error, got nil", status)
			}
			if got := reqCount.Load(); got != 1 {
				t.Fatalf("status %d: expected exactly 1 HTTP request (no fallback), got %d", status, got)
			}
		}
	})

	t.Run("no-fallback-on-default-latest-tag", func(t *testing.T) {
		var reqCount atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			http.NotFound(w, r)
		}))
		t.Cleanup(ts.Close)

		_, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
			Spec:       "acme/latest",
			CacheDir:   t.TempDir(),
			APIBaseURL: ts.URL,
		})
		if !errors.Is(err, releasepack.ErrPackNotFound) {
			t.Fatalf("expected ErrPackNotFound, got %v", err)
		}
		if got := reqCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 HTTP request for treedb-index-latest, got %d", got)
		}
	})

	t.Run("no-fallback-on-checksum-mismatch", func(t *testing.T) {
		badPack := buildPhysicalPackFixture(t, "acme/cs", "1.0.0", "cccccccccccccccccccccccccccccccccccccccc", "CSBad", "")
		goodPack := buildPhysicalPackFixture(t, "acme/cs", "v1.0.0", "dddddddddddddddddddddddddddddddddddddddd", "CSGood", "")
		srv := newMockGitHubReleaseServer(t)
		srv.setRelease("acme/cs", "1.0.0", &mockReleaseAsset{pack: badPack, badChecksum: true})
		srv.setRelease("acme/cs", "v1.0.0", &mockReleaseAsset{pack: goodPack})

		_, err := releasepack.Fetch(ctx, releasepack.FetchOptions{
			Spec:       "acme/cs@1.0.0",
			CacheDir:   t.TempDir(),
			APIBaseURL: srv.srv.URL,
		})
		if err == nil {
			t.Fatalf("expected checksum mismatch error, got nil")
		}
	})
}

func TestFetchRemoteRange_VPrefix404Fallback(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "src-data")
	outDir := filepath.Join(t.TempDir(), "pack-out")
	repoSlug := "acme/rrdemo"
	tag := "v3.1.4"
	indexedSHA := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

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
	doc := `{"path":"lib/core.go","title":"core.go","heading":"Core","body":"package lib\nfunc RemoteRangeFallbackSentinel() string { return \"ok\" }\n","chunk_parent":"lib/core.go","meta":{"top_dir":"lib","sub_dir":"lib","ext":"go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("lib/core.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    repoSlug,
		HeadSHA:       indexedSHA,
		FilesIndexed:  1,
		ChunksIndexed: 1,
		SyncedAt:      time.Date(2026, 4, 3, 1, 2, 3, 0, time.UTC),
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

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		Repo:             repoSlug,
		Tag:              tag,
		IndexedSHA:       indexedSHA,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		BuiltAt:          time.Date(2026, 4, 3, 1, 2, 3, 0, time.UTC),
		EmitRemoteLayout: true,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/rrdemo/releases/tags/v3.1.4":
			assets := []map[string]string{
				{"name": releasepack.ManifestFileName, "browser_download_url": ts.URL + "/assets/" + releasepack.ManifestFileName},
				{"name": packRes.Manifest.RemoteIndexArchiveName, "browser_download_url": ts.URL + "/assets/" + packRes.Manifest.RemoteIndexArchiveName},
			}
			for _, seg := range packRes.Manifest.RemoteSegments {
				assets = append(assets, map[string]string{
					"name":                 seg.AssetName,
					"browser_download_url": ts.URL + "/assets/" + seg.AssetName,
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v3.1.4",
				"assets":   assets,
			})
		case strings.HasPrefix(r.URL.Path, "/assets/"):
			name := strings.TrimPrefix(r.URL.Path, "/assets/")
			full := filepath.Join(outDir, name)
			f, fErr := os.Open(full)
			if fErr != nil {
				http.NotFound(w, r)
				return
			}
			defer f.Close()
			fi, _ := f.Stat()
			http.ServeContent(w, r, name, fi.ModTime(), f)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)

	rrRes, err := releasepack.FetchRemoteRange(ctx, releasepack.FetchRemoteRangeOptions{
		FetchOptions: releasepack.FetchOptions{
			Spec:       "acme/rrdemo@3.1.4",
			CacheDir:   t.TempDir(),
			APIBaseURL: ts.URL,
		},
	})
	if err != nil {
		t.Fatalf("FetchRemoteRange(3.1.4 -> v3.1.4) failed: %v", err)
	}
	defer rrRes.CloseReaders()
	if rrRes.Tag != "v3.1.4" {
		t.Fatalf("rrRes.Tag = %q, want v3.1.4", rrRes.Tag)
	}
	if len(rrRes.RemoteSegments) == 0 {
		t.Fatalf("expected non-empty RemoteSegments")
	}
}
