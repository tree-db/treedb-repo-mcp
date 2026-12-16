package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func classifyGQLQuery(q string) string {
	switch {
	case strings.Contains(q, "issues(first: 1,") && strings.Contains(q, "pullRequests(first: 5,"):
		return "probe"
	case strings.Contains(q, "issues(first: 50,"):
		return "issues"
	case strings.Contains(q, "pullRequests(first: 30,"):
		return "prs"
	default:
		return "other"
	}
}

func TestGitHubClientFetchUpdatedSince_WatermarkProbeSkipsWhenUnchanged(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var probeHits, issuesHits, prsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch classifyGQLQuery(req.Query) {
		case "probe":
			probeHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4950},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q}]}}}}`,
				t0.Add(-10*time.Second).Format(time.RFC3339),
				t0.Add(-15*time.Second).Format(time.RFC3339),
			)
		case "issues":
			issuesHits.Add(1)
			http.Error(w, "unexpected issuesPageQuery", http.StatusInternalServerError)
		case "prs":
			prsHits.Add(1)
			http.Error(w, "unexpected prsPageQuery", http.StatusInternalServerError)
		default:
			http.Error(w, "unexpected query: "+req.Query, http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:   srv.URL,
		Token:      "test-token",
		HTTPClient: srv.Client(),
	}
	var batchCalls atomic.Int32
	stats, err := client.FetchUpdatedSince(context.Background(), "tree-db/treedb-repo-mcp", t0, t0, func(items []GitHubItem) error {
		batchCalls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("FetchUpdatedSince: %v", err)
	}
	if probeHits.Load() != 1 || issuesHits.Load() != 0 || prsHits.Load() != 0 {
		t.Fatalf("hits probe=%d issues=%d prs=%d, want 1/0/0", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}
	if batchCalls.Load() != 0 {
		t.Fatalf("batchCalls=%d, want 0", batchCalls.Load())
	}
	if stats.GraphQLRequests != 1 || stats.GraphQLCostTotal != 1 || stats.RateRemaining != 4950 {
		t.Fatalf("stats=%+v, want req=1 cost=1 rem=4950", stats)
	}
	client.rateMu.Lock()
	observed, rem := client.rateObserved, client.rateRemaining
	client.rateMu.Unlock()
	if !observed || rem != 4950 {
		t.Fatalf("observed=%v rem=%d, want true/4950", observed, rem)
	}
}

func TestGitHubClientFetchUpdatedSince_WatermarkProbeSelectiveFetch(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	t.Run("issues_only_updated", func(t *testing.T) {
		var probeHits, issuesHits, prsHits atomic.Int32
		newer := t0.Add(30 * time.Second)
		older := t0.Add(-30 * time.Second)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch classifyGQLQuery(req.Query) {
			case "probe":
				probeHits.Add(1)
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4900},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q}]}}}}`,
					newer.Format(time.RFC3339), older.Format(time.RFC3339))
			case "issues":
				issuesHits.Add(1)
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4899},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"I_9","number":9,"title":"Updated issue","body":"body","state":"OPEN","url":"https://example/issues/9","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`,
					newer.Format(time.RFC3339), newer.Format(time.RFC3339))
			case "prs":
				prsHits.Add(1)
				http.Error(w, "unexpected prsPageQuery", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		client := &GitHubClient{Endpoint: srv.URL, Token: "tok", HTTPClient: srv.Client()}
		var got []GitHubItem
		stats, err := client.FetchUpdatedSince(context.Background(), "acme/repo", t0, t0, func(items []GitHubItem) error {
			got = append(got, items...)
			return nil
		})
		if err != nil {
			t.Fatalf("FetchUpdatedSince: %v", err)
		}
		if probeHits.Load() != 1 || issuesHits.Load() != 1 || prsHits.Load() != 0 {
			t.Fatalf("hits probe=%d issues=%d prs=%d, want 1/1/0", probeHits.Load(), issuesHits.Load(), prsHits.Load())
		}
		if len(got) != 1 || got[0].Kind != "issue" || got[0].Number != 9 {
			t.Fatalf("got items=%+v, want single issue #9", got)
		}
		if stats.GraphQLRequests != 2 || stats.GraphQLCostTotal != 2 || stats.RateRemaining != 4899 || !stats.LatestIssueAt.Equal(newer) {
			t.Fatalf("unexpected stats: %+v", stats)
		}
	})

	t.Run("prs_only_updated", func(t *testing.T) {
		var probeHits, issuesHits, prsHits atomic.Int32
		newer := t0.Add(45 * time.Second)
		older := t0.Add(-45 * time.Second)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch classifyGQLQuery(req.Query) {
			case "probe":
				probeHits.Add(1)
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4800},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q}]}}}}`,
					older.Format(time.RFC3339), newer.Format(time.RFC3339))
			case "issues":
				issuesHits.Add(1)
				http.Error(w, "unexpected issuesPageQuery", http.StatusInternalServerError)
			case "prs":
				prsHits.Add(1)
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":2,"remaining":4798},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PR_42","number":42,"title":"Updated PR","body":"body","state":"OPEN","url":"https://example/pull/42","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"bob"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`,
					newer.Format(time.RFC3339), newer.Format(time.RFC3339))
			}
		}))
		defer srv.Close()

		client := &GitHubClient{Endpoint: srv.URL, Token: "tok", HTTPClient: srv.Client()}
		var got []GitHubItem
		stats, err := client.FetchUpdatedSince(context.Background(), "acme/repo", t0, t0, func(items []GitHubItem) error {
			got = append(got, items...)
			return nil
		})
		if err != nil {
			t.Fatalf("FetchUpdatedSince: %v", err)
		}
		if probeHits.Load() != 1 || issuesHits.Load() != 0 || prsHits.Load() != 1 {
			t.Fatalf("hits probe=%d issues=%d prs=%d, want 1/0/1", probeHits.Load(), issuesHits.Load(), prsHits.Load())
		}
		if len(got) != 1 || got[0].Kind != "pr" || got[0].Number != 42 {
			t.Fatalf("got items=%+v, want single PR #42", got)
		}
		if stats.GraphQLRequests != 2 || stats.GraphQLCostTotal != 3 || stats.RateRemaining != 4798 || !stats.LatestPRAt.Equal(newer) {
			t.Fatalf("unexpected stats: %+v", stats)
		}
	})
}

func TestGitHubClientFetchUpdatedSince_WatermarkProbeBoundaryTolerance(t *testing.T) {
	since := time.Date(2026, 12, 16, 12, 0, 10, 0, time.UTC)

	cases := []struct {
		name      string
		updatedAt time.Time
		wantFetch bool
	}{
		{
			name:      "within_minus_1s_tolerance_fetches",
			updatedAt: since.Add(-500 * time.Millisecond),
			wantFetch: true,
		},
		{
			name:      "exact_minus_1s_boundary_fetches",
			updatedAt: since.Add(-time.Second),
			wantFetch: true,
		},
		{
			name:      "strictly_before_minus_1s_skips",
			updatedAt: since.Add(-time.Second - time.Millisecond),
			wantFetch: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var probeHits, issuesHits, prsHits atomic.Int32
			tsStr := tc.updatedAt.Format(time.RFC3339Nano)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req graphQLRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				switch classifyGQLQuery(req.Query) {
				case "probe":
					probeHits.Add(1)
					_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4900},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q}]}}}}`, tsStr, tsStr)
				case "issues":
					issuesHits.Add(1)
					_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4899},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"I_1","number":1,"title":"Boundary","body":"","state":"OPEN","url":"https://example/issues/1","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, tsStr, tsStr)
				case "prs":
					prsHits.Add(1)
					_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4898},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PR_1","number":1,"title":"Boundary PR","body":"","state":"OPEN","url":"https://example/pull/1","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, tsStr, tsStr)
				}
			}))
			defer srv.Close()

			client := &GitHubClient{Endpoint: srv.URL, Token: "tok", HTTPClient: srv.Client()}
			var fetched int
			_, err := client.FetchUpdatedSince(context.Background(), "acme/repo", since, since, func(items []GitHubItem) error {
				fetched += len(items)
				return nil
			})
			if err != nil {
				t.Fatalf("FetchUpdatedSince: %v", err)
			}
			wantPages := int32(0)
			wantFetched := 0
			if tc.wantFetch {
				wantPages = 1
				wantFetched = 2
			}
			if probeHits.Load() != 1 || issuesHits.Load() != wantPages || prsHits.Load() != wantPages || fetched != wantFetched {
				t.Fatalf("probe=%d issues=%d prs=%d fetched=%d, want 1/%d/%d/%d",
					probeHits.Load(), issuesHits.Load(), prsHits.Load(), fetched, wantPages, wantPages, wantFetched)
			}
		})
	}
}

func TestGitHubClientFetchUpdatedSince_WatermarkProbeEmptyAndMixedAndCold(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	t.Run("empty_repo_skips_both_pages", func(t *testing.T) {
		var probeHits, issuesHits, prsHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch classifyGQLQuery(req.Query) {
			case "probe":
				probeHits.Add(1)
				_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4999},"repository":{"issues":{"nodes":[]},"pullRequests":{"nodes":[]}}}}`)
			case "issues":
				issuesHits.Add(1)
			case "prs":
				prsHits.Add(1)
			}
		}))
		defer srv.Close()

		client := &GitHubClient{Endpoint: srv.URL, Token: "tok", HTTPClient: srv.Client()}
		stats, err := client.FetchUpdatedSince(context.Background(), "acme/empty", t0, t0, nil)
		if err != nil {
			t.Fatalf("FetchUpdatedSince: %v", err)
		}
		if probeHits.Load() != 1 || issuesHits.Load() != 0 || prsHits.Load() != 0 || stats.GraphQLRequests != 1 {
			t.Fatalf("probe=%d issues=%d prs=%d stats=%+v, want 1/0/0/req=1", probeHits.Load(), issuesHits.Load(), prsHits.Load(), stats)
		}
	})

	t.Run("mixed_warm_issues_cold_prs", func(t *testing.T) {
		var probeHits, issuesHits, prsHits atomic.Int32
		older := t0.Add(-10 * time.Second)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch classifyGQLQuery(req.Query) {
			case "probe":
				probeHits.Add(1)
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4990},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q}]}}}}`,
					older.Format(time.RFC3339), older.Format(time.RFC3339))
			case "issues":
				issuesHits.Add(1)
				http.Error(w, "unexpected issuesPageQuery", http.StatusInternalServerError)
			case "prs":
				prsHits.Add(1)
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4989},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
			}
		}))
		defer srv.Close()

		client := &GitHubClient{Endpoint: srv.URL, Token: "tok", HTTPClient: srv.Client()}
		// sinceIssue is warm (unchanged), sincePR is cold (zero): must skip issues and backfill PRs.
		if _, err := client.FetchUpdatedSince(context.Background(), "acme/mixed", t0, time.Time{}, nil); err != nil {
			t.Fatalf("FetchUpdatedSince: %v", err)
		}
		if probeHits.Load() != 1 || issuesHits.Load() != 0 || prsHits.Load() != 1 {
			t.Fatalf("probe=%d issues=%d prs=%d, want 1/0/1", probeHits.Load(), issuesHits.Load(), prsHits.Load())
		}
	})

	t.Run("mixed_cold_empty_issues_warm_prs_skips_backfill", func(t *testing.T) {
		var probeHits, issuesHits, prsHits atomic.Int32
		older := t0.Add(-10 * time.Second)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch classifyGQLQuery(req.Query) {
			case "probe":
				probeHits.Add(1)
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":1200},"repository":{"issues":{"nodes":[]},"pullRequests":{"nodes":[{"updatedAt":%q}]}}}}`,
					older.Format(time.RFC3339))
			case "issues":
				issuesHits.Add(1)
			case "prs":
				prsHits.Add(1)
			}
		}))
		defer srv.Close()

		// Even at remaining=1200 (below 1500 backfill reserve, above 500 incremental reserve),
		// a repo with 0 issues and warm unchanged PRs succeeds in 1 probe without hitting backfill reserve.
		client := &GitHubClient{
			Endpoint:               srv.URL,
			Token:                  "tok",
			HTTPClient:             srv.Client(),
			BackfillRateReserve:    1500,
			IncrementalRateReserve: 500,
			rateObserved:           true,
			rateRemaining:          1200,
			rateResetAt:            time.Now().Add(30 * time.Minute),
		}
		if _, err := client.FetchUpdatedSince(context.Background(), "acme/prs-only", time.Time{}, t0, nil); err != nil {
			t.Fatalf("FetchUpdatedSince: %v", err)
		}
		if probeHits.Load() != 1 || issuesHits.Load() != 0 || prsHits.Load() != 0 {
			t.Fatalf("probe=%d issues=%d prs=%d, want 1/0/0", probeHits.Load(), issuesHits.Load(), prsHits.Load())
		}
	})

	t.Run("cold_backfill_skips_probe_and_honors_backfill_reserve", func(t *testing.T) {
		var probeHits, issuesHits, prsHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req graphQLRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch classifyGQLQuery(req.Query) {
			case "probe":
				probeHits.Add(1)
				http.Error(w, "unexpected probe on cold backfill", http.StatusInternalServerError)
			case "issues":
				issuesHits.Add(1)
				_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4999},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
			case "prs":
				prsHits.Add(1)
				_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4998},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
			}
		}))
		defer srv.Close()

		client := &GitHubClient{Endpoint: srv.URL, Token: "tok", HTTPClient: srv.Client()}
		if _, err := client.FetchUpdatedSince(context.Background(), "acme/cold", time.Time{}, time.Time{}, nil); err != nil {
			t.Fatalf("cold FetchUpdatedSince: %v", err)
		}
		if probeHits.Load() != 0 || issuesHits.Load() != 1 || prsHits.Load() != 1 {
			t.Fatalf("cold hits probe=%d issues=%d prs=%d, want 0/1/1", probeHits.Load(), issuesHits.Load(), prsHits.Load())
		}

		// With remaining <= 1500, cold backfill must fail fast with 0 additional HTTP hits.
		client.rateMu.Lock()
		client.rateObserved = true
		client.rateRemaining = 1200
		client.rateResetAt = time.Now().Add(20 * time.Minute)
		client.rateMu.Unlock()
		_, err := client.FetchUpdatedSince(context.Background(), "acme/cold", time.Time{}, time.Time{}, nil)
		if !errors.Is(err, ErrGitHubRateLimitReserve) {
			t.Fatalf("cold backfill under reserve err=%v, want ErrGitHubRateLimitReserve", err)
		}
		if probeHits.Load() != 0 || issuesHits.Load() != 1 || prsHits.Load() != 1 {
			t.Fatalf("cold reserve violated: probe=%d issues=%d prs=%d", probeHits.Load(), issuesHits.Load(), prsHits.Load())
		}
	})
}

func TestGitHubClientFetchUpdatedSince_WatermarkProbeHonorsIncrementalRateReserve(t *testing.T) {
	var hits atomic.Int32
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	resetAt := now.Add(25 * time.Minute)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-RateLimit-Remaining", "400")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
		_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":400},"repository":{"issues":{"nodes":[]},"pullRequests":{"nodes":[]}}}}`)
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:               srv.URL,
		Token:                  "tok",
		HTTPClient:             srv.Client(),
		BackfillRateReserve:    1500,
		IncrementalRateReserve: 500,
		nowFn:                  func() time.Time { return now },
	}
	// First probe succeeds and observes remaining=400 (below incremental reserve 500).
	if _, err := client.FetchUpdatedSince(context.Background(), "acme/repo", now, now, nil); err != nil {
		t.Fatalf("first probe failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d, want 1", hits.Load())
	}

	// Second incremental poll must defer BEFORE issuing the probe itself (0 HTTP hits).
	_, err := client.FetchUpdatedSince(context.Background(), "acme/repo", now, now, nil)
	if !errors.Is(err, ErrGitHubRateLimitReserve) {
		t.Fatalf("second probe err=%v, want ErrGitHubRateLimitReserve", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("probe violated incremental reserve: hits=%d, want 1", hits.Load())
	}
}

func TestSyncGitHubWithOptions_SettledWatermarkUsesProbeFastPathAndCatchesNextSecond(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "acme/probe-e2e"
	cfg.DisableGitHub = false
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	if err := st.PutSyncState("github", store.SyncStateRecord{
		GitHubRepo:             "acme/probe-e2e",
		IssuesCount:            1,
		PRsCount:               1,
		LastIssueAt:            t0,
		LastPRAt:               t0,
		LastIssueObservedAt:    t0.Add(time.Minute), // >= 30s settle margin
		LastPRObservedAt:       t0.Add(time.Minute), // >= 30s settle margin
		SyncedAt:               t0.Add(time.Minute),
		BotConfigFingerprint:   cfg.BotConfigFingerprint(),
		ChunkConfigFingerprint: cfg.ChunkConfigFingerprint(),
	}); err != nil {
		t.Fatalf("PutSyncState: %v", err)
	}

	var issueUpdatedAt atomic.Int64
	issueUpdatedAt.Store(t0.Unix())
	var probeHits, issuesHits, prsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		issTS := time.Unix(issueUpdatedAt.Load(), 0).UTC().Format(time.RFC3339)
		prTS := t0.Format(time.RFC3339)
		switch classifyGQLQuery(req.Query) {
		case "probe":
			probeHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4990},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q}]}}}}`, issTS, prTS)
		case "issues":
			issuesHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4989},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"I_2","number":2,"title":"Next-second issue","body":"created at t0+1s","state":"OPEN","url":"https://example/issues/2","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, issTS, issTS)
		case "prs":
			prsHits.Add(1)
			http.Error(w, "unexpected prsPageQuery", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := &GitHubClient{Endpoint: srv.URL, Token: "tok", HTTPClient: srv.Client()}

	// 1. Unchanged settled poll: MUST issue ONLY the 1-point probe.
	stats1, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("poll 1 failed: %v", err)
	}
	if probeHits.Load() != 1 || issuesHits.Load() != 0 || prsHits.Load() != 0 {
		t.Fatalf("poll 1 hits probe=%d issues=%d prs=%d, want 1/0/0", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}
	if stats1.GraphQLRequests != 1 || stats1.IssuesFetched != 0 || stats1.PRsFetched != 0 {
		t.Fatalf("poll 1 stats=%+v, want req=1 issues=0 prs=0", stats1)
	}

	// 2. An issue updated at t0 + 1s (the very next GitHub timestamp) MUST be caught,
	//    while PRs remain skipped via the probe.
	nextSec := t0.Add(time.Second)
	issueUpdatedAt.Store(nextSec.Unix())
	stats2, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("poll 2 failed: %v", err)
	}
	if probeHits.Load() != 2 || issuesHits.Load() != 1 || prsHits.Load() != 0 {
		t.Fatalf("poll 2 hits probe=%d issues=%d prs=%d, want 2/1/0", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}
	if stats2.IssuesFetched != 1 || stats2.PRsFetched != 0 {
		t.Fatalf("poll 2 stats=%+v, want issues=1 prs=0", stats2)
	}
	rec, ok, err := st.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	if !rec.LastIssueAt.Equal(nextSec) || !rec.LastPRAt.Equal(t0) {
		t.Fatalf("watermarks issue=%v pr=%v, want %v / %v", rec.LastIssueAt, rec.LastPRAt, nextSec, t0)
	}
}

func TestSyncGitHubWithOptions_LongSyncDoesNotPrematurelySettleSameSecondIssue(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "acme/long-sync"
	cfg.DisableGitHub = false
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	var clockUnix atomic.Int64
	clockUnix.Store(t0.Unix())
	var includeSecondIssue atomic.Bool
	var probeHits, issuesHits, prsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		ts := t0.Format(time.RFC3339)
		prTS := t0.Add(-time.Hour).Format(time.RFC3339)
		switch classifyGQLQuery(req.Query) {
		case "probe":
			probeHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4990},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q,"id":"PR_1","state":"OPEN","isDraft":false,"headRefOid":"aaaa","baseRefOid":"bbbb","headRefName":"feat","baseRefName":"main"}]}}}}`, ts, prTS)
		case "issues":
			issuesHits.Add(1)
			if includeSecondIssue.Load() {
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4989},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"I_2","number":2,"title":"Same-second issue #2","body":"arrived after initial issues fetch","state":"OPEN","url":"https://example/issues/2","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"bob"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}},{"id":"I_1","number":1,"title":"Issue #1","body":"first","state":"OPEN","url":"https://example/issues/1","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, ts, ts, ts, ts)
				return
			}
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4989},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"I_1","number":1,"title":"Issue #1","body":"first","state":"OPEN","url":"https://example/issues/1","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, ts, ts)
		case "prs":
			prsHits.Add(1)
			// Simulate PR backfill taking 45 seconds (> 30s settle margin) while a
			// second issue arrives in the same second t0 after fetchIssues finished.
			if !includeSecondIssue.Swap(true) {
				clockUnix.Store(t0.Add(45 * time.Second).Unix())
			}
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4988},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PR_1","number":1,"title":"PR #1","body":"body","state":"OPEN","isDraft":false,"headRefOid":"aaaa","baseRefOid":"bbbb","headRefName":"feat","baseRefName":"main","url":"https://example/pull/1","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, prTS, prTS)
		}
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:   srv.URL,
		Token:      "tok",
		HTTPClient: srv.Client(),
		nowFn:      func() time.Time { return time.Unix(clockUnix.Load(), 0).UTC() },
	}

	// Sync 1 starts at t0, fetches Issue #1 (updatedAt=t0), then PR fetch takes 45s
	// so SyncedAt=t0+45s while LastIssueObservedAt remains t0.
	stats1, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 1 failed: %v", err)
	}
	if stats1.IssuesFetched != 1 || stats1.PRsFetched != 1 {
		t.Fatalf("sync 1 stats=%+v, want 1 issue and 1 PR", stats1)
	}
	rec1, ok, err := st.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState after sync 1: ok=%v err=%v", ok, err)
	}
	if !rec1.LastIssueObservedAt.Equal(t0) {
		t.Fatalf("LastIssueObservedAt=%v, want fetchStart %v (not SyncedAt %v)", rec1.LastIssueObservedAt, t0, rec1.SyncedAt)
	}

	// Sync 2 starts at t0+2m: issue watermark MUST still be unsettled (0s < 30s),
	// so it overlaps t0 and catches Issue #2 while skipping already-settled PRs.
	clockUnix.Store(t0.Add(2 * time.Minute).Unix())
	stats2, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 2 failed: %v", err)
	}
	if stats2.IssuesFetched != 1 || stats2.PRsFetched != 0 {
		t.Fatalf("sync 2 stats=%+v, want Issue #2 fetched (issues=1, prs=0)", stats2)
	}
	if probeHits.Load() != 1 || issuesHits.Load() != 2 || prsHits.Load() != 1 {
		t.Fatalf("sync 2 hits probe=%d issues=%d prs=%d, want 1/2/1", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}

	// Sync 3 starts at t0+3m: Sync 2 observed t0 at t0+2m (>= 30s settle margin),
	// so Sync 3 takes the 1-point probe fast path with 0 page queries.
	clockUnix.Store(t0.Add(3 * time.Minute).Unix())
	stats3, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 3 failed: %v", err)
	}
	if stats3.GraphQLRequests != 1 || stats3.IssuesFetched != 0 || stats3.PRsFetched != 0 {
		t.Fatalf("sync 3 stats=%+v, want 1 probe request and 0 fetched", stats3)
	}
	if probeHits.Load() != 2 || issuesHits.Load() != 2 || prsHits.Load() != 1 {
		t.Fatalf("sync 3 hits probe=%d issues=%d prs=%d, want 2/2/1", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}
}

func TestSyncGitHubWithOptions_SettledPRMetadataChangeDetectedAtUnchangedUpdatedAt(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "acme/pr-meta-probe"
	cfg.DisableGitHub = false
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t1 := time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)
	var headSHA atomic.Value
	headSHA.Store("1111111111111111111111111111111111111111")
	var isDraft atomic.Bool
	isDraft.Store(true)
	var probeHits, issuesHits, prsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		issTS := t1.Add(-time.Hour).Format(time.RFC3339)
		prTS := t1.Format(time.RFC3339)
		sha := headSHA.Load().(string)
		draft := isDraft.Load()
		switch classifyGQLQuery(req.Query) {
		case "probe":
			probeHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4990},"repository":{"issues":{"nodes":[{"updatedAt":%q}]},"pullRequests":{"nodes":[{"updatedAt":%q,"id":"PR_42","state":"OPEN","isDraft":%t,"headRefOid":%q,"baseRefOid":"aaaa","headRefName":"feat/meta","baseRefName":"main"}]}}}}`,
				issTS, prTS, draft, sha)
		case "issues":
			issuesHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4989},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"I_7","number":7,"title":"Issue","body":"body","state":"OPEN","url":"https://example/issues/7","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"bob"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`,
				issTS, issTS)
		case "prs":
			prsHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":2,"remaining":4987},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PR_42","number":42,"title":"PR","body":"body","state":"OPEN","isDraft":%t,"headRefOid":%q,"baseRefOid":"aaaa","headRefName":"feat/meta","baseRefName":"main","url":"https://example/pull/42","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`,
				draft, sha, prTS, prTS)
		}
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:   srv.URL,
		Token:      "tok",
		HTTPClient: srv.Client(),
		nowFn:      func() time.Time { return now },
	}

	// 1. Cold sync indexes PR #42 with a 6-day-old settled watermark.
	if _, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{}); err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if probeHits.Load() != 0 || issuesHits.Load() != 1 || prsHits.Load() != 1 {
		t.Fatalf("sync 1 hits probe=%d issues=%d prs=%d, want 0/1/1", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}

	// 2. Unchanged poll takes 1-point probe fast path (0 page fetches).
	if stats, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{}); err != nil || stats.GraphQLRequests != 1 || stats.PRsFetched != 0 {
		t.Fatalf("sync 2 err=%v stats=%+v, want req=1 prs=0", err, stats)
	}
	if probeHits.Load() != 1 || issuesHits.Load() != 1 || prsHits.Load() != 1 {
		t.Fatalf("sync 2 hits probe=%d issues=%d prs=%d, want 1/1/1", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}

	// 3. Change ONLY headRefOid with identical updatedAt -> probe detects metadata drift and re-indexes PR only.
	headSHA.Store("2222222222222222222222222222222222222222")
	stats3, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 3: %v", err)
	}
	if stats3.PRsFetched != 1 || stats3.IssuesFetched != 0 {
		t.Fatalf("sync 3 stats=%+v, want prs=1 issues=0", stats3)
	}
	if probeHits.Load() != 2 || issuesHits.Load() != 1 || prsHits.Load() != 2 {
		t.Fatalf("sync 3 hits probe=%d issues=%d prs=%d, want 2/1/2", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}

	// 4. Change ONLY isDraft with identical updatedAt -> probe detects metadata drift and re-indexes PR only.
	isDraft.Store(false)
	stats4, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 4: %v", err)
	}
	if stats4.PRsFetched != 1 || stats4.IssuesFetched != 0 {
		t.Fatalf("sync 4 stats=%+v, want prs=1 issues=0", stats4)
	}
	if probeHits.Load() != 3 || issuesHits.Load() != 1 || prsHits.Load() != 3 {
		t.Fatalf("sync 4 hits probe=%d issues=%d prs=%d, want 3/1/3", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}

	// 5. Subsequent unchanged poll returns to 1-point probe fast path.
	if stats, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{}); err != nil || stats.GraphQLRequests != 1 || stats.PRsFetched != 0 {
		t.Fatalf("sync 5 err=%v stats=%+v, want req=1 prs=0", err, stats)
	}
	if probeHits.Load() != 4 || issuesHits.Load() != 1 || prsHits.Load() != 3 {
		t.Fatalf("sync 5 hits probe=%d issues=%d prs=%d, want 4/1/3", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}
}

func TestSyncGitHubWithOptions_TwoPRsSameTimestampSecondPRMetadataDriftDetected(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "acme/two-prs-tie"
	cfg.DisableGitHub = false
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t1 := time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)
	var prBHeadSHA atomic.Value
	prBHeadSHA.Store("bbbb111111111111111111111111111111111111")
	var probeHits, issuesHits, prsHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		prTS := t1.Format(time.RFC3339)
		shaB := prBHeadSHA.Load().(string)
		switch classifyGQLQuery(req.Query) {
		case "probe":
			probeHits.Add(1)
			// PR A stays first with unchanged metadata; PR B shares the exact same updatedAt.
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4990},"repository":{"issues":{"nodes":[]},"pullRequests":{"nodes":[{"updatedAt":%q,"id":"PR_A","state":"OPEN","isDraft":false,"headRefOid":"aaaa1111","baseRefOid":"base0","headRefName":"feat/a","baseRefName":"main"},{"updatedAt":%q,"id":"PR_B","state":"OPEN","isDraft":false,"headRefOid":%q,"baseRefOid":"base0","headRefName":"feat/b","baseRefName":"main"}]}}}}`,
				prTS, prTS, shaB)
		case "issues":
			issuesHits.Add(1)
			_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4989},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
		case "prs":
			prsHits.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":2,"remaining":4987},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PR_A","number":10,"title":"PR A","body":"a","state":"OPEN","isDraft":false,"headRefOid":"aaaa1111","baseRefOid":"base0","headRefName":"feat/a","baseRefName":"main","url":"https://example/pull/10","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}},{"id":"PR_B","number":11,"title":"PR B","body":"b","state":"OPEN","isDraft":false,"headRefOid":%q,"baseRefOid":"base0","headRefName":"feat/b","baseRefName":"main","url":"https://example/pull/11","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"bob"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`,
				prTS, prTS, shaB, prTS, prTS)
		}
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:   srv.URL,
		Token:      "tok",
		HTTPClient: srv.Client(),
		nowFn:      func() time.Time { return now },
	}

	// 1. Initial sync indexes both PR A and PR B at t1 (6 days old -> settled).
	stats1, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 1: %v", err)
	}
	if stats1.PRsFetched != 2 {
		t.Fatalf("sync 1 PRsFetched=%d, want 2", stats1.PRsFetched)
	}

	// 2. Unchanged poll takes the 1-point probe fast path (0 page fetches).
	stats2, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if stats2.GraphQLRequests != 1 || stats2.PRsFetched != 0 {
		t.Fatalf("sync 2 stats=%+v, want req=1 prs=0", stats2)
	}

	// 3. Change ONLY PR B's headRefOid while PR A remains first and updatedAt is unchanged.
	prBHeadSHA.Store("bbbb222222222222222222222222222222222222")
	stats3, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 3: %v", err)
	}
	if stats3.PRsFetched != 1 {
		t.Fatalf("sync 3 PRsFetched=%d, want 1 (PR B re-indexed)", stats3.PRsFetched)
	}
	if probeHits.Load() != 2 || issuesHits.Load() != 1 || prsHits.Load() != 2 {
		t.Fatalf("sync 3 hits probe=%d issues=%d prs=%d, want 2/1/2", probeHits.Load(), issuesHits.Load(), prsHits.Load())
	}

	// 4. Subsequent unchanged poll returns to 1-point probe fast path.
	stats4, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 4: %v", err)
	}
	if stats4.GraphQLRequests != 1 || stats4.PRsFetched != 0 {
		t.Fatalf("sync 4 stats=%+v, want req=1 prs=0", stats4)
	}
}

func TestSyncGitHubWithOptions_NewerPRUpdatePreservesOverlapForMetadataDriftAtPreviousWatermark(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = dataDir
	cfg.GitHubRepo = "acme/overlap-coincide"
	cfg.DisableGitHub = false
	cfg.DisableWatch = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t1 := time.Date(2026, 12, 10, 15, 30, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Second)
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	var phase atomic.Int32 // 1 = initial (only PR A at t1), 2 = PR B arrives at t2 AND PR A headRefOid drifts at unchanged t1
	phase.Store(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req graphQLRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		p := phase.Load()
		t1Str := t1.Format(time.RFC3339)
		t2Str := t2.Format(time.RFC3339)
		switch classifyGQLQuery(req.Query) {
		case "probe":
			if p == 1 {
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4990},"repository":{"issues":{"nodes":[]},"pullRequests":{"nodes":[{"updatedAt":%q,"id":"PR_A","state":"OPEN","isDraft":false,"headRefOid":"aaaa1111","baseRefOid":"base0","headRefName":"feat/a","baseRefName":"main"}]}}}}`, t1Str)
				return
			}
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":1,"remaining":4990},"repository":{"issues":{"nodes":[]},"pullRequests":{"nodes":[{"updatedAt":%q,"id":"PR_B","state":"OPEN","isDraft":false,"headRefOid":"bbbb1111","baseRefOid":"base0","headRefName":"feat/b","baseRefName":"main"},{"updatedAt":%q,"id":"PR_A","state":"OPEN","isDraft":false,"headRefOid":"aaaa2222","baseRefOid":"base0","headRefName":"feat/a","baseRefName":"main"}]}}}}`, t2Str, t1Str)
		case "issues":
			_, _ = fmt.Fprint(w, `{"data":{"rateLimit":{"cost":1,"remaining":4989},"repository":{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
		case "prs":
			if p == 1 {
				_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":2,"remaining":4987},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PR_A","number":10,"title":"PR A","body":"a","state":"OPEN","isDraft":false,"headRefOid":"aaaa1111","baseRefOid":"base0","headRefName":"feat/a","baseRefName":"main","url":"https://example/pull/10","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, t1Str, t1Str)
				return
			}
			_, _ = fmt.Fprintf(w, `{"data":{"rateLimit":{"cost":2,"remaining":4987},"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PR_B","number":11,"title":"PR B","body":"b","state":"OPEN","isDraft":false,"headRefOid":"bbbb1111","baseRefOid":"base0","headRefName":"feat/b","baseRefName":"main","url":"https://example/pull/11","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"bob"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}},{"id":"PR_A","number":10,"title":"PR A","body":"a","state":"OPEN","isDraft":false,"headRefOid":"aaaa2222","baseRefOid":"base0","headRefName":"feat/a","baseRefName":"main","url":"https://example/pull/10","createdAt":%q,"updatedAt":%q,"author":{"__typename":"User","login":"alice"},"labels":{"pageInfo":{"hasNextPage":false},"nodes":[]},"files":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}]}}}}`, t2Str, t2Str, t1Str, t1Str)
		}
	}))
	defer srv.Close()

	client := &GitHubClient{
		Endpoint:   srv.URL,
		Token:      "tok",
		HTTPClient: srv.Client(),
		nowFn:      func() time.Time { return now },
	}

	// 1. Initial sync indexes PR A at settled watermark t1.
	stats1, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil || stats1.PRsFetched != 1 {
		t.Fatalf("sync 1 err=%v stats=%+v, want prs=1", err, stats1)
	}

	// 2. Simultaneously: PR B arrives at t2 (newer -> skipPRs=false) AND PR A's
	//    headRefOid drifts at unchanged t1. fetchPRs MUST use rawSincePR (t1) so
	//    both PR B and PR A are re-indexed.
	phase.Store(2)
	stats2, err := SyncGitHubWithOptions(ctx, st, client, false, GitHubSyncOptions{})
	if err != nil {
		t.Fatalf("sync 2: %v", err)
	}
	if stats2.PRsFetched != 2 {
		t.Fatalf("sync 2 PRsFetched=%d, want 2 (both newer PR B and metadata-drifted PR A at previous watermark t1)", stats2.PRsFetched)
	}
	rec, ok, err := st.GetSyncState("github")
	if err != nil || !ok {
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	if !rec.LastPRAt.Equal(t2) {
		t.Fatalf("LastPRAt=%v, want %v", rec.LastPRAt, t2)
	}
}
