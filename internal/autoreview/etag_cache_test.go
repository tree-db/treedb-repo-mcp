package autoreview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestETagCache_LRUEvictionAndTokenIsolation(t *testing.T) {
	c := NewETagCache(2, 1024)
	c.Put("tokA", "https://api.github.com/r1", `"e1"`, []byte(`{"v":1}`))
	c.Put("tokA", "https://api.github.com/r2", `"e2"`, []byte(`{"v":2}`))

	// Token isolation: tokB must not see tokA cached body.
	if _, _, ok := c.Get("tokB", "https://api.github.com/r1"); ok {
		t.Fatal("expected token isolation between tokA and tokB")
	}

	// Touch r1 so r2 becomes LRU, then insert r3 -> r2 evicted, r1 retained.
	if etag, body, ok := c.Get("tokA", "https://api.github.com/r1"); !ok || etag != `"e1"` || string(body) != `{"v":1}` {
		t.Fatalf("unexpected r1 get: ok=%v etag=%q body=%q", ok, etag, string(body))
	}
	c.Put("tokA", "https://api.github.com/r3", `"e3"`, []byte(`{"v":3}`))
	if _, _, ok := c.Get("tokA", "https://api.github.com/r2"); ok {
		t.Fatal("expected r2 to be evicted")
	}
	if _, _, ok := c.Get("tokA", "https://api.github.com/r1"); !ok {
		t.Fatal("expected r1 to remain after LRU promotion")
	}
}

func TestGitHubPoster_ETagConditionalGET304AndRefresh(t *testing.T) {
	var hits, notModifiedHits atomic.Int32
	currentETag := `"v1"`
	currentBody := `[{"id":1}]`
	page2Link := `<https://api.github.com/repos/tree-db/treedb/issues/1/comments?page=2>; rel="next"`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == currentETag {
			notModifiedHits.Add(1)
			// Intentionally omit Link header on 304 to verify cached Link preservation.
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", currentETag)
		w.Header().Set("Link", page2Link)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(currentBody))
	}))
	defer srv.Close()

	poster := &GitHubPoster{APIBase: srv.URL, HTTPClient: srv.Client()}
	targetURL := srv.URL + "/repos/tree-db/treedb/issues/1/comments?per_page=100"

	// 1st GET: 200 OK with ETag "v1" + Link -> cached.
	b1, h1, s1, err := poster.doJSON(context.Background(), http.MethodGet, targetURL, nil)
	if err != nil || s1 != http.StatusOK || string(b1) != `[{"id":1}]` || h1.Get("Link") != page2Link {
		t.Fatalf("1st GET failed: s=%d body=%q link=%q err=%v", s1, string(b1), h1.Get("Link"), err)
	}

	// 2nd GET: sends If-None-Match: "v1" -> 304 Not Modified -> preserves body AND Link header.
	b2, h2, s2, err := poster.doJSON(context.Background(), http.MethodGet, targetURL, nil)
	if err != nil || s2 != http.StatusOK || string(b2) != `[{"id":1}]` || h2.Get("Link") != page2Link {
		t.Fatalf("2nd GET (304) failed: s=%d body=%q link=%q err=%v", s2, string(b2), h2.Get("Link"), err)
	}
	if notModifiedHits.Load() != 1 {
		t.Fatalf("expected 1 conditional 304 hit, got %d", notModifiedHits.Load())
	}

	// Server updates ETag to "v2" -> 3rd GET refreshes cache; 4th GET hits 304 on "v2".
	currentETag = `"v2"`
	currentBody = `[{"id":1},{"id":2}]`
	b3, _, s3, err := poster.doJSON(context.Background(), http.MethodGet, targetURL, nil)
	if err != nil || s3 != http.StatusOK || string(b3) != `[{"id":1},{"id":2}]` {
		t.Fatalf("3rd GET (refresh) failed: s=%d body=%q err=%v", s3, string(b3), err)
	}
	b4, _, s4, err := poster.doJSON(context.Background(), http.MethodGet, targetURL, nil)
	if err != nil || s4 != http.StatusOK || string(b4) != `[{"id":1},{"id":2}]` {
		t.Fatalf("4th GET (304 v2) failed: s=%d body=%q err=%v", s4, string(b4), err)
	}
	if hits.Load() != 4 || notModifiedHits.Load() != 2 {
		t.Fatalf("expected 4 HTTP calls and 2 304s, got hits=%d 304s=%d", hits.Load(), notModifiedHits.Load())
	}
}
