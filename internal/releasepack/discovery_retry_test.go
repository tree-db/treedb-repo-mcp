package releasepack

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestManifestDiscoveryRefreshesDeletedAssetURL(t *testing.T) {
	var relReads, oldReads, newReads atomic.Int32
	target, err := ParsePackTarget("acme/index", DefaultReleaseTag)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/index/releases/tags/" + DefaultReleaseTag:
			relReads.Add(1)
			fmt.Fprintf(w, `{"tag_name":%q,"assets":[{"name":%q,"browser_download_url":"http://%s/new"}]}`,
				DefaultReleaseTag, ManifestFileName, r.Host)
		case "/new":
			newReads.Add(1)
			w.Header().Set("ETag", `"committed"`)
			fmt.Fprint(w, "candidate")
		case "/old":
			oldReads.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	stale := ghReleasePayload{Assets: []ghReleaseAsset{{Name: ManifestFileName, BrowserDownloadURL: srv.URL + "/old"}}}
	discovered, err := discoverReleaseManifest(t.Context(), srv.Client(), srv.URL, target, stale, "", "")
	if err != nil || string(discovered.raw) != "candidate" || discovered.etag != `"committed"` {
		t.Fatalf("discovery did not read the new asset: %+v, %v", discovered, err)
	}
	if relReads.Load() != 1 || oldReads.Load() != 1 || newReads.Load() != 1 {
		t.Fatalf("unexpected request counts release=%d deleted=%d new=%d", relReads.Load(), oldReads.Load(), newReads.Load())
	}
}

func TestManifestDiscoveryPermanentAbsenceRespectsDeadline(t *testing.T) {
	target, err := ParsePackTarget("acme/index", DefaultReleaseTag)
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		fmt.Fprint(w, `{"assets":[{"name":"treedb-index-rollback-fixture.json"}]}`)
	}))
	defer srv.Close()

	gap := ghReleasePayload{Assets: []ghReleaseAsset{{Name: "treedb-index-rollback-fixture.json"}}}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if _, err := discoverReleaseManifest(ctx, srv.Client(), srv.URL, target, gap, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected caller deadline for permanent gap, got %v", err)
	}
	if reads.Load() != 1 {
		t.Fatalf("expected one rediscovery request, got %d", reads.Load())
	}

	legacy := ghReleasePayload{Assets: []ghReleaseAsset{{Name: "treedb-index.tar.gz"}}}
	if _, err := discoverReleaseManifest(t.Context(), srv.Client(), srv.URL, target, legacy, "", ""); !errors.Is(err, ErrPackNotFound) {
		t.Fatalf("expected immediate physical absence on legacy-only tag, got %v", err)
	}
	if reads.Load() != 1 {
		t.Fatal("legacy-only release should not trigger retries")
	}
}

func TestReleaseDiscoveryIgnoresStarterSidecar(t *testing.T) {
	rel, err := decodeGHReleasePayload([]byte(`{
		"assets": [
			{"name": "treedb-index-abcdef.tar.zst.sha256", "state": "starter", "url": "https://example.com/starter"},
			{"name": "treedb-index.sha256", "state": "uploaded", "url": "https://example.com/alias"}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := rel.assetURL("treedb-index-abcdef.tar.zst.sha256", "token"); got != "" {
		t.Fatalf("starter sidecar should be absent from discovery, got %q", got)
	}
	if got := rel.assetURL(ChecksumFileName, "token"); got != "https://example.com/alias" {
		t.Fatalf("expected the usable checksum alias, got %q", got)
	}
}
