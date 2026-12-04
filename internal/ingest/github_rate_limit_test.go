package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestGitHubClientTwoTierRateLimitReserve(t *testing.T) {
	var hits atomic.Int32
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	resetAt := now.Add(30 * time.Minute)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// First call reports 1200 remaining: below backfill reserve (1500),
		// above incremental reserve (500).
		rem := 1200
		if n >= 2 {
			// Second call (incremental) drops to 400 remaining: below incremental reserve.
			rem = 400
		}
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(rem))
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
		_, _ = fmt.Fprintf(w, `{"data":{"ok":true}}`)
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:               srv.URL,
		Token:                  "test-token",
		HTTPClient:             srv.Client(),
		BackfillRateReserve:    1500,
		IncrementalRateReserve: 500,
		nowFn:                  func() time.Time { return now },
	}

	// 1. Initial backfill call succeeds and observes remaining=1200.
	if err := client.doGraphQL(withGitHubSyncTier(context.Background(), true), "query { ok }", nil, func([]byte) error { return nil }, nil); err != nil {
		t.Fatalf("first backfill call failed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits=%d, want 1", got)
	}

	// 2. Second backfill call MUST fail fast without making an HTTP request (1200 <= 1500).
	err := client.doGraphQL(withGitHubSyncTier(context.Background(), true), "query { ok }", nil, func([]byte) error { return nil }, nil)
	if !errors.Is(err, ErrGitHubRateLimitReserve) {
		t.Fatalf("second backfill err=%v, want ErrGitHubRateLimitReserve", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("backfill reserve violated: hits=%d, want 1", got)
	}

	// 3. Incremental poll STILL succeeds at remaining=1200 (> 500) and observes remaining=400.
	if err := client.doGraphQL(withGitHubSyncTier(context.Background(), false), "query { ok }", nil, func([]byte) error { return nil }, nil); err != nil {
		t.Fatalf("incremental call at 1200 remaining failed: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("hits=%d, want 2", got)
	}

	// 4. Next incremental poll MUST fail fast without HTTP request (400 <= 500).
	err = client.doGraphQL(withGitHubSyncTier(context.Background(), false), "query { ok }", nil, func([]byte) error { return nil }, nil)
	if !errors.Is(err, ErrGitHubRateLimitReserve) {
		t.Fatalf("incremental call at 400 remaining err=%v, want ErrGitHubRateLimitReserve", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("incremental reserve violated: hits=%d, want 2", got)
	}

	// 5. Once reset window elapses, requests resume cleanly.
	now = resetAt.Add(time.Second)
	if err := client.doGraphQL(withGitHubSyncTier(context.Background(), false), "query { ok }", nil, func([]byte) error { return nil }, nil); err != nil {
		t.Fatalf("call after reset window failed: %v", err)
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("hits=%d, want 3", got)
	}
}

func TestGitHubClientRateLimitErrorFailsFastWithoutRetryStorm(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(10*time.Minute).Unix(), 10))
		_, _ = fmt.Fprint(w, `{"errors":[{"message":"API rate limit already exceeded for user ID 1981537."}]}`)
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:   srv.URL,
		Token:      "test-token",
		HTTPClient: srv.Client(),
	}

	err := client.doGraphQL(context.Background(), "query { ok }", nil, func([]byte) error { return nil }, nil)
	if !errors.Is(err, ErrGitHubRateLimitReserve) {
		t.Fatalf("err=%v, want ErrGitHubRateLimitReserve", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("rate-limit error triggered retry storm: hits=%d, want 1", got)
	}
}
