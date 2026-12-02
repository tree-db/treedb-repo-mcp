package ingest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestDoGraphQLRetriesTruncatedEnvelope(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Simulate transient truncated HTTP 200 body from GitHub GraphQL edge.
			_, _ = w.Write([]byte(`{"data":{"viewer":{"login":`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"snissn"}}}`))
	}))
	defer srv.Close()

	client := &GitHubClient{
		Token:      "test-token",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	}
	var out struct {
		Viewer struct {
			Login string `json:"login"`
		} `json:"viewer"`
	}
	var stats GitHubSyncStats
	if err := client.doGraphQL(context.Background(), "query { viewer { login } }", nil, func(data []byte) error {
		return json.Unmarshal(data, &out)
	}, &stats); err != nil {
		t.Fatalf("doGraphQL failed after retry: %v", err)
	}
	if out.Viewer.Login != "snissn" || attempts.Load() != 2 {
		t.Fatalf("unexpected result login=%q attempts=%d", out.Viewer.Login, attempts.Load())
	}
}
