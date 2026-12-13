package escompat_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/escompat"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func setupBenchHandler(b *testing.B) (*escompat.Handler, *store.Store) {
	b.Helper()
	root := b.TempDir()
	repoDir := filepath.Join(root, "repo")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		b.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		b.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.EnableESCompat = true
	cfg.EnableESWrite = true

	st, err := store.Open(cfg, false)
	if err != nil {
		b.Fatalf("store.Open: %v", err)
	}
	b.Cleanup(func() { _ = st.Close() })

	eng := search.NewEngine(st)
	h := escompat.NewHandler(escompat.Options{
		Config: cfg,
		Store:  st,
		Engine: eng,
	})
	return h, st
}

func makeBenchBulkPayload(indexName string, count int) []byte {
	categories := [...]string{"payments", "storage", "auth", "search", "telemetry"}
	regions := [...]string{"us-east", "us-west", "eu-central", "ap-south"}
	var sb strings.Builder
	sb.Grow(count * 260)
	const baseID int64 = 9007199254740992
	for i := 0; i < count; i++ {
		cat := categories[i%len(categories)]
		reg := regions[i%len(regions)]
		fmt.Fprintf(&sb, "{\"index\":{\"_index\":%q,\"_id\":\"doc_%06d\"}}\n", indexName, i)
		fmt.Fprintf(&sb,
			"{\"snowflake_id\":%d,\"category\":%q,\"region\":%q,\"latency_ms\":[%d,%d],\"title\":\"Incident %d in %s service (%s)\",\"body\":\"Service %s in %s recorded durable checkpoint verification batch %d with snapshot isolation and range scan telemetry.\"}\n",
			baseID+int64(i), cat, reg, 12+(i%40), 50+(i%100), i, cat, reg, cat, reg, i,
		)
	}
	return []byte(sb.String())
}

func BenchmarkESBulkIndex200(b *testing.B) {
	h, _ := setupBenchHandler(b)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx := fmt.Sprintf("es_bench_bulk_%d", i)
		payload := makeBenchBulkPayload(idx, 200)
		req := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/x-ndjson")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("bulk status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkESSearchMatchFilter(b *testing.B) {
	h, _ := setupBenchHandler(b)
	const indexName = "es_bench_search"
	payload := makeBenchBulkPayload(indexName, 2000)

	reqBulk := httptest.NewRequest(http.MethodPost, "/_bulk", bytes.NewReader(payload))
	reqBulk.Header.Set("Content-Type", "application/x-ndjson")
	recBulk := httptest.NewRecorder()
	h.ServeHTTP(recBulk, reqBulk)
	if recBulk.Code != http.StatusOK {
		b.Fatalf("bulk seed status=%d body=%s", recBulk.Code, recBulk.Body.String())
	}

	queryBody := []byte(`{
		"size": 10,
		"query": {
			"bool": {
				"must": [{"match": {"body": "checkpoint snapshot"}}],
				"filter": [{"term": {"category": "storage"}}]
			}
		}
	}`)

	// Sanity check once before timing.
	recCheck := httptest.NewRecorder()
	h.ServeHTTP(recCheck, httptest.NewRequest(http.MethodPost, "/"+indexName+"/_search", bytes.NewReader(queryBody)))
	if recCheck.Code != http.StatusOK {
		b.Fatalf("search check status=%d body=%s", recCheck.Code, recCheck.Body.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(recCheck.Body.Bytes(), &parsed); err != nil {
		b.Fatalf("unmarshal check: %v", err)
	}
	if len(extractHits(parsed)) != 10 {
		b.Fatalf("expected 10 hits, got %d", len(extractHits(parsed)))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/"+indexName+"/_search", bytes.NewReader(queryBody))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
}
