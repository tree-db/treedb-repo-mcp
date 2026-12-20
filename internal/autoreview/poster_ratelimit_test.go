package autoreview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestGitHubPoster_RateLimitBackoffShortCircuitsUntilReset(t *testing.T) {
	now := time.Date(2026, 12, 20, 1, 45, 0, 0, time.UTC)
	resetAt := now.Add(120 * time.Second)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded for user ID 1981537"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	poster := &GitHubPoster{
		APIBase:    srv.URL,
		HTTPClient: srv.Client(),
		nowFn:      func() time.Time { return now },
	}

	// First call hits server, observes 403 + X-RateLimit-Reset, and sets backoff.
	_, _, _, err := poster.doJSON(context.Background(), http.MethodGet, srv.URL+"/repos/tree-db/treedb/issues/745/comments", nil)
	if err == nil {
		t.Fatal("expected 403 rate limit error")
	}
	until, limited := IsGitHubRateLimitError(err)
	if !limited {
		t.Fatalf("expected IsGitHubRateLimitError=true, got err=%v", err)
	}
	if !until.Equal(resetAt.Add(2 * time.Second)) {
		t.Fatalf("until=%v, want %v", until, resetAt.Add(2*time.Second))
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP hit, got %d", hits.Load())
	}

	// Second call during backoff window MUST short-circuit with zero HTTP requests.
	now = now.Add(30 * time.Second)
	_, _, _, err2 := poster.doJSON(context.Background(), http.MethodGet, srv.URL+"/repos/tree-db/treedb/issues/746/comments", nil)
	if err2 == nil {
		t.Fatal("expected local backoff error")
	}
	if _, ok := IsGitHubRateLimitError(err2); !ok {
		t.Fatalf("expected IsGitHubRateLimitError=true on local short-circuit, got %v", err2)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected still 1 HTTP hit during backoff, got %d", hits.Load())
	}

	// After reset window passes, requests resume normally.
	now = resetAt.Add(3 * time.Second)
	body, _, status, err3 := poster.doJSON(context.Background(), http.MethodGet, srv.URL+"/repos/tree-db/treedb/issues/746/comments", nil)
	if err3 != nil || status != http.StatusOK || string(body) != "[]" {
		t.Fatalf("expected 200 [] after reset, got status=%d body=%q err=%v", status, string(body), err3)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 HTTP hits after reset, got %d", hits.Load())
	}
}

func TestGitHubPoster_RateLimitRetryAfterHeader(t *testing.T) {
	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
	}))
	defer srv.Close()

	poster := &GitHubPoster{
		APIBase:    srv.URL,
		HTTPClient: srv.Client(),
		nowFn:      func() time.Time { return now },
	}

	_, _, _, err := poster.doJSON(context.Background(), http.MethodGet, srv.URL+"/user", nil)
	until, limited := IsGitHubRateLimitError(err)
	if !limited || !until.Equal(now.Add(45*time.Second)) {
		t.Fatalf("expected Retry-After=45s backoff, got limited=%v until=%v err=%v", limited, until, err)
	}
	_, _, _, err2 := poster.doJSON(context.Background(), http.MethodGet, srv.URL+"/user", nil)
	if _, ok := IsGitHubRateLimitError(err2); !ok || hits.Load() != 1 {
		t.Fatalf("expected local short-circuit with hits=1, got hits=%d err=%v", hits.Load(), err2)
	}
}
