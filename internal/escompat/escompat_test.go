package escompat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/escompat"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func setupTestRepoStore(t *testing.T, withHashingEmbed bool) (*store.Store, *search.Engine, config.Config) {
	t.Helper()
	root := t.TempDir()
	repoDir := filepath.Join(root, "repo")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(repoDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		"pkg/alpha.go": `package pkg

// AlphaScheduler coordinates distributed consensus and durable snapshots.
func AlphaScheduler() string {
	return "alpha quick brown fox consensus"
}
`,
		"pkg/beta.go": `package pkg

// BetaWorker handles telemetry metrics and background compaction.
func BetaWorker() string {
	return "beta quick lazy fox compaction"
}
`,
		"docs/guide.md": `# Guide

Distributed snapshot recovery works reliably when WAL durability is enabled.
This guide covers consensus, snapshots, and query routing without legacy slabs.
`,
	}
	for rel, body := range files {
		full := filepath.Join(repoDir, rel)
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.EnableESCompat = true
	cfg.EnableESWrite = true
	if withHashingEmbed {
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 64,
			Normalize:  true,
		}
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	if _, err := st.Maintain(context.Background(), true, false); err != nil {
		t.Fatalf("Maintain: %v", err)
	}

	eng := search.NewEngine(st)
	return st, eng, cfg
}

func doJSONReq(t *testing.T, h http.Handler, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

func extractHitIDs(resp map[string]any) []string {
	hitsObj, _ := resp["hits"].(map[string]any)
	arr, _ := hitsObj["hits"].([]any)
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		m, _ := item.(map[string]any)
		if id, ok := m["_id"].(string); ok {
			out = append(out, id)
		}
	}
	return out
}

func extractHits(resp map[string]any) []map[string]any {
	hitsObj, _ := resp["hits"].(map[string]any)
	arr, _ := hitsObj["hits"].([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func TestConfigValidateESCompatFailClosed(t *testing.T) {
	cfg := config.Config{
		EnableESCompat: false,
		EnableESWrite:  true,
	}
	if err := cfg.ValidateESCompat(); err == nil {
		t.Fatalf("expected error when EnableESWrite=true and EnableESCompat=false")
	}
	cfg.EnableESCompat = true
	if err := cfg.ValidateESCompat(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRootClusterStubAndNoShadow(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{
		Config:        cfg,
		Store:         st,
		Engine:        eng,
		ServeRootStub: true,
	})

	rec, body := doJSONReq(t, h, http.MethodGet, "/", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status=%d body=%s", rec.Code, rec.Body.String())
	}
	if body["tagline"] != "You Know, for Search" {
		t.Fatalf("unexpected cluster stub: %+v", body)
	}
	ver, _ := body["version"].(map[string]any)
	if ver["build_type"] != "treedb" {
		t.Fatalf("expected build_type=treedb, got %+v", ver)
	}

	// Ensure ServeRootStub=false does not serve GET / (preserves MultiDaemon / -> /dashboard)
	hMulti := escompat.NewHandler(escompat.Options{
		Config:        cfg,
		Store:         st,
		Engine:        eng,
		ServeRootStub: false,
	})
	recMulti, _ := doJSONReq(t, hMulti, http.MethodGet, "/", "")
	if recMulti.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on GET / when ServeRootStub=false, got %d", recMulti.Code)
	}

	// Ensure core endpoints are never shadowed by escompat.Handler
	for _, p := range []string{"/mcp", "/health", "/status", "/dashboard", "/cli/query", "/api/status"} {
		recP, _ := doJSONReq(t, h, http.MethodGet, p, "")
		if recP.Code != http.StatusNotFound {
			t.Fatalf("expected 404 from escompat handler for guarded path %s, got %d", p, recP.Code)
		}
	}
}

func TestSimpleQueryStringOperatorsAndSlop(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// (alpha | beta) + fox -lazy -> should match pkg/alpha.go only
	rec, resp := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {
			"simple_query_string": {
				"query": "(alpha | beta) + fox -lazy",
				"default_operator": "or"
			}
		}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	hits := extractHits(resp)
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit for (alpha | beta) + fox -lazy, got %d: %+v", len(hits), hits)
	}
	src := hits[0]["_source"].(map[string]any)
	if src["path"] != "pkg/alpha.go" {
		t.Fatalf("expected pkg/alpha.go, got %v", src["path"])
	}

	// Phrase with slop: "quick fox"~1 should match both alpha.go ("quick brown fox") and beta.go ("quick lazy fox")
	rec2, resp2 := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {
			"simple_query_string": {
				"query": "\"quick fox\"~1"
			}
		}
	}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	hits2 := extractHits(resp2)
	if len(hits2) < 2 {
		t.Fatalf("expected >= 2 hits for \"quick fox\"~1, got %d: %+v", len(hits2), hits2)
	}

	// Exact phrase without slop: "quick fox" should match 0
	rec3, resp3 := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {
			"simple_query_string": {
				"query": "\"quick fox\""
			}
		}
	}`)
	if rec3.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	if len(extractHits(resp3)) != 0 {
		t.Fatalf("expected 0 hits for exact \"quick fox\", got %d", len(extractHits(resp3)))
	}
}

func TestMatchPhraseAndSlop(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	rec, resp := doJSONReq(t, h, http.MethodPost, "/repo_chunks/_search", `{
		"query": {
			"match_phrase": {
				"body": {
					"query": "quick fox",
					"slop": 1
				}
			}
		}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(extractHits(resp)) < 2 {
		t.Fatalf("expected >=2 hits for match_phrase with slop=1, got %d", len(extractHits(resp)))
	}
}

func TestBoolFiltersAndNestedBoolRejection(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// bool.filter with term, terms, prefix, range, must_not
	rec, resp := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {
			"bool": {
				"must": [{"match": {"body": "consensus"}}],
				"filter": [
					{"term": {"lang": "go"}},
					{"terms": {"ext": ["go", "md"]}},
					{"prefix": {"path": "pkg/"}},
					{"range": {"start_line": {"gte": 1, "lte": 100}}}
				],
				"must_not": [
					{"term": {"path": "pkg/beta.go"}}
				]
			}
		}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	hits := extractHits(resp)
	if len(hits) != 1 {
		t.Fatalf("expected 1 filtered hit, got %d: %+v", len(hits), hits)
	}
	if hits[0]["_source"].(map[string]any)["path"] != "pkg/alpha.go" {
		t.Fatalf("expected pkg/alpha.go, got %v", hits[0]["_source"])
	}

	// Nested bool must be rejected with HTTP 400 parsing_exception
	recNested, errResp := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {
			"bool": {
				"must": [
					{
						"bool": {
							"should": [{"term": {"lang": "go"}}]
						}
					}
				]
			}
		}
	}`)
	if recNested.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nested bool, got %d: %s", recNested.Code, recNested.Body.String())
	}
	errObj := errResp["error"].(map[string]any)
	if errObj["type"] != "parsing_exception" {
		t.Fatalf("expected parsing_exception, got %v", errObj["type"])
	}
}

func TestKNNDisabledEmbedder400AndHybridRRF(t *testing.T) {
	// 1. Embeddings disabled -> knn returns ES-shaped 400
	stNoEmb, engNoEmb, cfgNoEmb := setupTestRepoStore(t, false)
	hNoEmb := escompat.NewHandler(escompat.Options{Config: cfgNoEmb, Store: stNoEmb, Engine: engNoEmb})

	rec, errResp := doJSONReq(t, hNoEmb, http.MethodPost, "/repo/_search", `{
		"knn": {
			"field": "embedding",
			"query": "distributed consensus",
			"k": 5
		}
	}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for knn when embedder disabled, got %d: %s", rec.Code, rec.Body.String())
	}
	if errResp["error"] == nil {
		t.Fatalf("expected ES-shaped error envelope, got %+v", errResp)
	}

	// 2. Embeddings enabled (hashing) -> hybrid RRF & rank.rrf & knn work
	stEmb, engEmb, cfgEmb := setupTestRepoStore(t, true)
	hEmb := escompat.NewHandler(escompat.Options{Config: cfgEmb, Store: stEmb, Engine: engEmb})

	recHyb, respHyb := doJSONReq(t, hEmb, http.MethodPost, "/repo/_search", `{
		"query": {
			"hybrid": {
				"fusion": "rrf",
				"queries": [
					{"match": {"body": "consensus"}},
					{"knn": {"query": "distributed consensus", "k": 5}}
				]
			}
		}
	}`)
	if recHyb.Code != http.StatusOK {
		t.Fatalf("hybrid RRF failed: status=%d body=%s", recHyb.Code, recHyb.Body.String())
	}
	if len(extractHits(respHyb)) == 0 {
		t.Fatalf("expected hits from hybrid RRF search")
	}

	recRankRRF, respRankRRF := doJSONReq(t, hEmb, http.MethodPost, "/repo/_search", `{
		"query": {"match": {"body": "snapshot"}},
		"rank": {"rrf": {"rank_constant": 60}}
	}`)
	if recRankRRF.Code != http.StatusOK {
		t.Fatalf("rank.rrf failed: status=%d body=%s", recRankRRF.Code, recRankRRF.Body.String())
	}
	if len(extractHits(respRankRRF)) == 0 {
		t.Fatalf("expected hits from rank.rrf search")
	}
}

func TestAbsentIndex404SourceFilterPassageHighlightAndPaginationCap(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// Absent optional index -> 404 index_not_found_exception
	rec404, err404 := doJSONReq(t, h, http.MethodPost, "/es_does_not_exist/_search", `{"query":{"match_all":{}}}`)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for absent index, got %d: %s", rec404.Code, rec404.Body.String())
	}
	if err404["error"].(map[string]any)["type"] != "index_not_found_exception" {
		t.Fatalf("expected index_not_found_exception, got %+v", err404)
	}

	// _source allowlist + fields: ["_passage"] + highlight
	rec, resp := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {"match": {"body": "consensus"}},
		"_source": ["path", "lang"],
		"fields": ["_passage"],
		"highlight": {"fields": {"body": {}}}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	hits := extractHits(resp)
	if len(hits) == 0 {
		t.Fatalf("expected >=1 hit")
	}
	src := hits[0]["_source"].(map[string]any)
	if _, hasBody := src["body"]; hasBody {
		t.Fatalf("expected _source allowlist to exclude body, got %+v", src)
	}
	if src["path"] == nil {
		t.Fatalf("expected path in filtered _source, got %+v", src)
	}
	flds, _ := hits[0]["fields"].(map[string]any)
	passages, _ := flds["_passage"].([]any)
	if len(passages) == 0 || passages[0] == "" {
		t.Fatalf("expected non-empty fields._passage, got %+v", hits[0])
	}
	hl, _ := hits[0]["highlight"].(map[string]any)
	if len(hl) == 0 {
		t.Fatalf("expected highlight map, got %+v", hits[0])
	}

	// _source: false omits _source
	recNoSrc, respNoSrc := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {"match": {"body": "consensus"}},
		"_source": false,
		"fields": ["_passage"]
	}`)
	if recNoSrc.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recNoSrc.Code, recNoSrc.Body.String())
	}
	if _, hasSrc := extractHits(respNoSrc)[0]["_source"]; hasSrc {
		t.Fatalf("expected _source omitted when _source=false")
	}

	// from + size > 1000 -> 400 parsing_exception
	recCap, errCap := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"from": 900,
		"size": 101,
		"query": {"match_all": {}}
	}`)
	if recCap.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for from+size>1000, got %d: %s", recCap.Code, recCap.Body.String())
	}
	if errCap["error"].(map[string]any)["type"] != "parsing_exception" {
		t.Fatalf("expected parsing_exception, got %+v", errCap)
	}
}

func TestUnsupportedFeaturesReturn400(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"aggs", http.MethodPost, "/_search", `{"query":{"match_all":{}},"aggs":{"by_lang":{"terms":{"field":"lang"}}}}`},
		{"aggregations", http.MethodPost, "/_search", `{"aggregations":{"x":{"terms":{"field":"lang"}}}}`},
		{"script_top", http.MethodPost, "/_search", `{"script_fields":{"s":{"script":"1+1"}}}`},
		{"script_query", http.MethodPost, "/_search", `{"query":{"script":{"script":"true"}}}`},
		{"nested", http.MethodPost, "/_search", `{"query":{"nested":{"path":"a","query":{"match_all":{}}}}}`},
		{"has_child", http.MethodPost, "/_search", `{"query":{"has_child":{"type":"c","query":{"match_all":{}}}}}`},
		{"has_parent", http.MethodPost, "/_search", `{"query":{"has_parent":{"parent_type":"p","query":{"match_all":{}}}}}`},
		{"percolate", http.MethodPost, "/_search", `{"query":{"percolate":{"field":"q","document":{}}}}`},
		{"scroll_param", http.MethodPost, "/_search?scroll=1m", `{"query":{"match_all":{}}}`},
		{"pit_body", http.MethodPost, "/_search", `{"pit":{"id":"abc"}}`},
		{"cluster_admin", http.MethodGet, "/_cluster/health", ``},
		{"mapping_admin", http.MethodGet, "/repo/_mapping", ``},
		{"cat_admin", http.MethodGet, "/_cat/indices", ``},
		{"delete_index_admin", http.MethodDelete, "/es_new_index", ``},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, resp := doJSONReq(t, h, tc.method, tc.path, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
			errObj, _ := resp["error"].(map[string]any)
			if errObj["type"] != "parsing_exception" {
				t.Fatalf("%s: expected parsing_exception, got %+v", tc.name, resp)
			}
		})
	}
}

func TestBulkDisabledProtectionCRUDAndBodyLimit(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)

	// 1. /_bulk returns 403 when EnableESWrite=false
	cfgRO := cfg
	cfgRO.EnableESWrite = false
	hDisabled := escompat.NewHandler(escompat.Options{Config: cfgRO, Store: st, Engine: eng})
	recDis, errDis := doJSONReq(t, hDisabled, http.MethodPost, "/es_test/_bulk",
		"{\"index\":{\"_id\":\"1\"}}\n{\"title\":\"hello\"}\n")
	if recDis.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when EnableESWrite=false, got %d: %s", recDis.Code, recDis.Body.String())
	}
	if errDis["error"].(map[string]any)["type"] != "security_exception" {
		t.Fatalf("expected security_exception, got %+v", errDis)
	}

	// 2. Protected indices rejected with 403 even when EnableESWrite=true
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})
	for _, forbidden := range []string{"repo_chunks", "repo_files_meta", "gh_items", "gh_comments", "repo_symbols", "facts", "agent_memories", "doc_outlines"} {
		recForb, _ := doJSONReq(t, h, http.MethodPost, "/"+forbidden+"/_bulk",
			"{\"index\":{\"_id\":\"1\"}}\n{\"title\":\"bad\"}\n")
		if recForb.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for protected index %s, got %d: %s", forbidden, recForb.Code, recForb.Body.String())
		}
		// Also test specifying protected _index inside NDJSON body on /_bulk
		recBodyForb, _ := doJSONReq(t, h, http.MethodPost, "/_bulk",
			fmt.Sprintf("{\"index\":{\"_index\":%q,\"_id\":\"1\"}}\n{\"title\":\"bad\"}\n", forbidden))
		if recBodyForb.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for protected _index=%s in body, got %d: %s", forbidden, recBodyForb.Code, recBodyForb.Body.String())
		}
	}

	// 3. Index + search + delete on es_test when enabled
	ndjson := strings.Join([]string{
		`{"index":{"_index":"es_test","_id":"doc1"}}`,
		`{"title":"Rocket Propulsion","category":"aerospace","priority":10,"body":"liquid oxygen rocket engine"}`,
		`{"index":{"_index":"es_test","_id":"doc2"}}`,
		`{"title":"Solar Panel","category":"energy","priority":5,"body":"photovoltaic silicon array"}`,
		"",
	}, "\n")
	recBulk, bulkResp := doJSONReq(t, h, http.MethodPost, "/_bulk", ndjson)
	if recBulk.Code != http.StatusOK {
		t.Fatalf("bulk index status=%d body=%s", recBulk.Code, recBulk.Body.String())
	}
	if bulkResp["errors"] != false {
		t.Fatalf("expected errors=false, got %+v", bulkResp)
	}

	// Search es_test
	recSearch, searchResp := doJSONReq(t, h, http.MethodPost, "/es_test/_search", `{
		"query": {
			"bool": {
				"must": [{"match": {"body": "rocket"}}],
				"filter": [{"range": {"priority": {"gte": 8}}}]
			}
		}
	}`)
	if recSearch.Code != http.StatusOK {
		t.Fatalf("es_test search status=%d body=%s", recSearch.Code, recSearch.Body.String())
	}
	hits := extractHits(searchResp)
	if len(hits) != 1 || hits[0]["_id"] != "doc1" {
		t.Fatalf("expected doc1, got %+v", hits)
	}
	src := hits[0]["_source"].(map[string]any)
	if _, hasInternal := src["_all_text"]; hasInternal {
		t.Fatalf("_all_text must be stripped from _source: %+v", src)
	}

	// Delete doc1 via /es_test/_bulk
	recDel, delResp := doJSONReq(t, h, http.MethodPost, "/es_test/_bulk",
		"{\"delete\":{\"_id\":\"doc1\"}}\n")
	if recDel.Code != http.StatusOK || delResp["errors"] != false {
		t.Fatalf("bulk delete failed: status=%d body=%s", recDel.Code, recDel.Body.String())
	}

	// Confirm doc1 is gone and only doc2 remains
	recAfter, afterResp := doJSONReq(t, h, http.MethodPost, "/es_test/_search", `{"query":{"match_all":{}}}`)
	if recAfter.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recAfter.Code, recAfter.Body.String())
	}
	idsAfter := extractHitIDs(afterResp)
	if len(idsAfter) != 1 || idsAfter[0] != "doc2" {
		t.Fatalf("expected only [doc2] after delete, got %v", idsAfter)
	}

	// 4. 16 MiB body limit enforced via http.MaxBytesReader -> 413
	oversized := bytes.Repeat([]byte("a"), int(escompat.MaxBulkBodyBytes)+1024)
	reqBig := httptest.NewRequest(http.MethodPost, "/es_test/_bulk", bytes.NewReader(oversized))
	recBig := httptest.NewRecorder()
	h.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >16MiB bulk body, got %d: %s", recBig.Code, recBig.Body.String())
	}
}

func TestDaemonIntegrationESCompatUnixAndTCP(t *testing.T) {
	st, _, cfg := setupTestRepoStore(t, false)
	sockPath := filepath.Join(t.TempDir(), "daemon.sock")

	// Pick an ephemeral TCP port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr := ln.Addr().String()
	_ = ln.Close()

	cfg.SocketPath = sockPath
	cfg.HTTPAddr = tcpAddr
	cfg.EnableESCompat = true
	cfg.EnableESWrite = true
	_ = st.Close()

	st2, err := store.OpenForDaemon(cfg)
	if err != nil {
		t.Fatalf("OpenForDaemon: %v", err)
	}
	d, err := daemon.New(st2, daemon.Options{Logf: func(string, ...any) {}})
	if err != nil {
		_ = st2.Close()
		t.Fatalf("daemon.New: %v", err)
	}
	defer d.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ready := make(chan struct{})
	mcpStub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"mcp":true}`))
	})
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.ServeWithReady(ctx, mcpStub, func() { close(ready) })
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not become ready")
	}

	// Verify TCP: /health, /mcp, GET /, POST /es_live/_bulk, POST /es_live/_search
	httpClient := &http.Client{Timeout: 5 * time.Second}

	respHealth, err := httpClient.Get("http://" + tcpAddr + "/health")
	if err != nil || respHealth.StatusCode != http.StatusOK {
		t.Fatalf("GET /health failed: err=%v resp=%v", err, respHealth)
	}
	_ = respHealth.Body.Close()

	respMCP, err := httpClient.Get("http://" + tcpAddr + "/mcp")
	if err != nil || respMCP.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp shadowed or failed: err=%v resp=%v", err, respMCP)
	}
	mcpBody, _ := io.ReadAll(respMCP.Body)
	_ = respMCP.Body.Close()
	if !strings.Contains(string(mcpBody), `"mcp":true`) {
		t.Fatalf("expected MCP handler response, got %s", string(mcpBody))
	}

	respRoot, err := httpClient.Get("http://" + tcpAddr + "/")
	if err != nil || respRoot.StatusCode != http.StatusOK {
		t.Fatalf("GET / failed: err=%v resp=%v", err, respRoot)
	}
	rootBody, _ := io.ReadAll(respRoot.Body)
	_ = respRoot.Body.Close()
	if !strings.Contains(string(rootBody), "You Know, for Search") {
		t.Fatalf("expected ES cluster stub on GET /, got %s", string(rootBody))
	}

	// Write via Unix socket /es_live/_bulk
	unixClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}
	bulkPayload := "{\"index\":{\"_id\":\"u1\"}}\n{\"msg\":\"hello from unix socket\"}\n"
	respBulk, err := unixClient.Post("http://unix/es_live/_bulk", "application/x-ndjson", strings.NewReader(bulkPayload))
	if err != nil || respBulk.StatusCode != http.StatusOK {
		t.Fatalf("unix POST /es_live/_bulk failed: err=%v resp=%v", err, respBulk)
	}
	_ = respBulk.Body.Close()

	// Search via TCP /es_live/_search
	respSearch, err := httpClient.Post("http://"+tcpAddr+"/es_live/_search", "application/json",
		strings.NewReader(`{"query":{"match":{"msg":"unix"}}}`))
	if err != nil || respSearch.StatusCode != http.StatusOK {
		t.Fatalf("TCP POST /es_live/_search failed: err=%v resp=%v", err, respSearch)
	}
	sBody, _ := io.ReadAll(respSearch.Body)
	_ = respSearch.Body.Close()
	if !strings.Contains(string(sBody), "hello from unix socket") {
		t.Fatalf("expected indexed doc in search response, got %s", string(sBody))
	}

	cancel()
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("daemon serve error: %v", serveErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down cleanly")
	}
}

func TestBoolMinimumShouldMatch(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// minimum_should_match: 2 with 2 should clauses requires BOTH to match.
	// pkg/alpha.go has both "alpha" and "consensus"; docs/guide.md has only "consensus".
	rec, resp := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {
			"bool": {
				"should": [
					{"match": {"body": "alpha"}},
					{"match": {"body": "consensus"}}
				],
				"minimum_should_match": 2
			}
		}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("minimum_should_match=2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	hits := extractHits(resp)
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit matching both should clauses, got %d: %+v", len(hits), hits)
	}
	if hits[0]["_source"].(map[string]any)["path"] != "pkg/alpha.go" {
		t.Fatalf("expected pkg/alpha.go, got %v", hits[0]["_source"])
	}

	// minimum_should_match: 1 matches both pkg/alpha.go and docs/guide.md.
	rec1, resp1 := doJSONReq(t, h, http.MethodPost, "/repo/_search", `{
		"query": {
			"bool": {
				"should": [
					{"match": {"body": "alpha"}},
					{"match": {"body": "consensus"}}
				],
				"minimum_should_match": 1
			}
		}
	}`)
	if rec1.Code != http.StatusOK {
		t.Fatalf("minimum_should_match=1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if len(extractHits(resp1)) < 2 {
		t.Fatalf("expected >=2 hits with minimum_should_match=1, got %d", len(extractHits(resp1)))
	}

	// Unsupported string / percentage / negative minimum_should_match returns 400 parsing_exception.
	for _, bad := range []string{`"75%"`, `"2<75%"`, `"invalid"`, `-1`, `1.5`} {
		recBad, errResp := doJSONReq(t, h, http.MethodPost, "/repo/_search", fmt.Sprintf(`{
			"query": {
				"bool": {
					"should": [{"match": {"body": "alpha"}}],
					"minimum_should_match": %s
				}
			}
		}`, bad))
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("minimum_should_match=%s: expected 400, got %d: %s", bad, recBad.Code, recBad.Body.String())
		}
		errObj, _ := errResp["error"].(map[string]any)
		if errObj["type"] != "parsing_exception" {
			t.Fatalf("minimum_should_match=%s: expected parsing_exception, got %+v", bad, errResp)
		}
	}
}

func TestBulkUpdateDeepMergeNestedObjects(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	indexPayload := strings.Join([]string{
		`{"index":{"_index":"es_nested","_id":"u1"}}`,
		`{"profile":{"name":"old","role":"admin","meta":{"tier":"gold","active":true}},"tags":["a","b"]}`,
		"",
	}, "\n")
	recIdx, respIdx := doJSONReq(t, h, http.MethodPost, "/_bulk", indexPayload)
	if recIdx.Code != http.StatusOK || respIdx["errors"] != false {
		t.Fatalf("bulk index failed: status=%d body=%s", recIdx.Code, recIdx.Body.String())
	}

	updatePayload := strings.Join([]string{
		`{"update":{"_index":"es_nested","_id":"u1"}}`,
		`{"doc":{"profile":{"name":"new","meta":{"tier":"platinum"}},"tags":["c"]}}`,
		"",
	}, "\n")
	recUpd, respUpd := doJSONReq(t, h, http.MethodPost, "/_bulk", updatePayload)
	if recUpd.Code != http.StatusOK || respUpd["errors"] != false {
		t.Fatalf("bulk update failed: status=%d body=%s", recUpd.Code, recUpd.Body.String())
	}

	recSearch, searchResp := doJSONReq(t, h, http.MethodPost, "/es_nested/_search", `{"query":{"match_all":{}}}`)
	if recSearch.Code != http.StatusOK {
		t.Fatalf("search failed: status=%d body=%s", recSearch.Code, recSearch.Body.String())
	}
	hits := extractHits(searchResp)
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
	src := hits[0]["_source"].(map[string]any)
	profile, ok := src["profile"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested profile object, got %#v", src["profile"])
	}
	if profile["name"] != "new" {
		t.Fatalf("expected profile.name=new, got %v", profile["name"])
	}
	if profile["role"] != "admin" {
		t.Fatalf("expected profile.role=admin to be preserved, got %v (full profile=%+v)", profile["role"], profile)
	}
	meta, ok := profile["meta"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested profile.meta object, got %#v", profile["meta"])
	}
	if meta["tier"] != "platinum" || meta["active"] != true {
		t.Fatalf("expected profile.meta={tier:platinum, active:true}, got %+v", meta)
	}
	tags, ok := src["tags"].([]any)
	if !ok || len(tags) != 1 || tags[0] != "c" {
		t.Fatalf("expected tags array replaced with [c], got %#v", src["tags"])
	}
}

func TestSearchTotalRelationGTEWhenTruncated(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	var b strings.Builder
	const totalDocs = 120
	for i := 0; i < totalDocs; i++ {
		fmt.Fprintf(&b, "{\"index\":{\"_index\":\"es_trunc\",\"_id\":\"doc_%03d\"}}\n", i)
		fmt.Fprintf(&b, "{\"title\":\"Item %d\",\"body\":\"quantum entanglement benchmark payload %d\"}\n", i, i)
	}
	recBulk, bulkResp := doJSONReq(t, h, http.MethodPost, "/_bulk", b.String())
	if recBulk.Code != http.StatusOK || bulkResp["errors"] != false {
		t.Fatalf("bulk index failed: status=%d body=%s", recBulk.Code, recBulk.Body.String())
	}

	// size=10 with field-scoped match (post-filter) -> initial fetchK=100 < 120 -> truncated, so relation must be "gte".
	recTrunc, respTrunc := doJSONReq(t, h, http.MethodPost, "/es_trunc/_search", `{
		"size": 10,
		"query": {"match": {"body": "quantum"}}
	}`)
	if recTrunc.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", recTrunc.Code, recTrunc.Body.String())
	}
	totalObj := respTrunc["hits"].(map[string]any)["total"].(map[string]any)
	if totalObj["relation"] != "gte" {
		t.Fatalf("expected hits.total.relation=\"gte\" when truncated, got %+v", totalObj)
	}
	if int(totalObj["value"].(float64)) != 100 {
		t.Fatalf("expected hits.total.value=100 (fetchK cap), got %+v", totalObj)
	}

	// size=100 -> fetchK=1000 > 120 -> not truncated, so relation must be "eq" and value=120.
	recExact, respExact := doJSONReq(t, h, http.MethodPost, "/es_trunc/_search", `{
		"size": 100,
		"query": {"match": {"body": "quantum"}}
	}`)
	if recExact.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", recExact.Code, recExact.Body.String())
	}
	totalExact := respExact["hits"].(map[string]any)["total"].(map[string]any)
	if totalExact["relation"] != "eq" {
		t.Fatalf("expected hits.total.relation=\"eq\" when untruncated, got %+v", totalExact)
	}
	if int(totalExact["value"].(float64)) != totalDocs {
		t.Fatalf("expected hits.total.value=%d, got %+v", totalDocs, totalExact)
	}
}

func TestSelectiveFilterExpandsCandidatesBeyondInitialFetchK(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// Index 70 high-TF "noise" docs and 1 lower-TF "signal" doc so the first >50
	// text hits fail the filter and the later-ranked hit passes.
	var b strings.Builder
	for i := 0; i < 70; i++ {
		fmt.Fprintf(&b, "{\"index\":{\"_index\":\"es_selective\",\"_id\":\"noise_%03d\"}}\n", i)
		fmt.Fprintf(&b, "{\"category\":\"noise\",\"body\":\"telemetry telemetry telemetry telemetry noise record %d\"}\n", i)
	}
	b.WriteString("{\"index\":{\"_index\":\"es_selective\",\"_id\":\"signal_rare\"}}\n")
	b.WriteString("{\"category\":\"signal\",\"body\":\"background archive note mentioning telemetry once among many other unrelated words for lower score\"}\n")

	recBulk, bulkResp := doJSONReq(t, h, http.MethodPost, "/_bulk", b.String())
	if recBulk.Code != http.StatusOK || bulkResp["errors"] != false {
		t.Fatalf("bulk index failed: status=%d body=%s", recBulk.Code, recBulk.Body.String())
	}

	// Query with size=5 (initial fetchK=50) and selective bool.filter.
	rec, resp := doJSONReq(t, h, http.MethodPost, "/es_selective/_search", `{
		"size": 5,
		"query": {
			"bool": {
				"must": [{"match": {"body": "telemetry"}}],
				"filter": [{"term": {"category": "signal"}}]
			}
		}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("selective filter search status=%d body=%s", rec.Code, rec.Body.String())
	}
	ids := extractHitIDs(resp)
	if len(ids) != 1 || ids[0] != "signal_rare" {
		t.Fatalf("expected [signal_rare] after expanding candidates past initial fetchK, got %v", ids)
	}
	totalObj := resp["hits"].(map[string]any)["total"].(map[string]any)
	if totalObj["relation"] != "eq" || int(totalObj["value"].(float64)) != 1 {
		t.Fatalf("expected exact total=1 after full candidate expansion, got %+v", totalObj)
	}

	// Also verify selective must_not finds signal_rare past >50 excluded hits.
	recMN, respMN := doJSONReq(t, h, http.MethodPost, "/es_selective/_search", `{
		"size": 5,
		"query": {
			"bool": {
				"must": [{"match": {"body": "telemetry"}}],
				"must_not": [{"term": {"category": "noise"}}]
			}
		}
	}`)
	if recMN.Code != http.StatusOK {
		t.Fatalf("selective must_not search status=%d body=%s", recMN.Code, recMN.Body.String())
	}
	idsMN := extractHitIDs(respMN)
	if len(idsMN) != 1 || idsMN[0] != "signal_rare" {
		t.Fatalf("expected [signal_rare] with must_not filter, got %v", idsMN)
	}
}

func TestRangeExactBigIntAndMultivaluedArrays(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// 2^53 = 9007199254740992. float64 cannot distinguish 9007199254740992 vs 9007199254740993.
	bulk := strings.Join([]string{
		`{"index":{"_index":"es_range_ext","_id":"big_0"}}`,
		`{"snowflake_id":9007199254740992,"scores":[5,95],"dates":["2025-01-10","2025-12-20"]}`,
		`{"index":{"_index":"es_range_ext","_id":"big_1"}}`,
		`{"snowflake_id":9007199254740993,"scores":[10,50,90],"dates":["2025-06-15"]}`,
		`{"index":{"_index":"es_range_ext","_id":"big_2"}}`,
		`{"snowflake_id":9007199254740994,"scores":[40,60],"dates":["2025-03-01","2025-09-01"]}`,
		`{"index":{"_index":"es_range_ext","_id":"big_3"}}`,
		`{"snowflake_id":9007199254740995,"scores":[100,200],"dates":["2026-01-01"]}`,
	}, "\n") + "\n"

	recBulk, bulkResp := doJSONReq(t, h, http.MethodPost, "/_bulk", bulk)
	if recBulk.Code != http.StatusOK || bulkResp["errors"] != false {
		t.Fatalf("bulk failed: status=%d body=%s", recBulk.Code, recBulk.Body.String())
	}

	// Exact >2^53 range: gt 9007199254740992 and lt 9007199254740995 -> big_1, big_2 only.
	rec1, resp1 := doJSONReq(t, h, http.MethodPost, "/es_range_ext/_search", `{
		"query": {
			"range": {
				"snowflake_id": {
					"gt": 9007199254740992,
					"lt": 9007199254740995
				}
			}
		}
	}`)
	if rec1.Code != http.StatusOK {
		t.Fatalf("big int range search failed: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	ids1 := extractHitIDs(resp1)
	if len(ids1) != 2 || !containsString(ids1, "big_1") || !containsString(ids1, "big_2") {
		t.Fatalf("expected [big_1, big_2] for exact >2^53 range, got %v", ids1)
	}

	// Exact >2^53 single-value inclusive range using string bounds: gte/lte 9007199254740993 -> big_1 only.
	rec2, resp2 := doJSONReq(t, h, http.MethodPost, "/es_range_ext/_search", `{
		"query": {
			"range": {
				"snowflake_id": {
					"gte": "9007199254740993",
					"lte": "9007199254740993"
				}
			}
		}
	}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("big int string bound range failed: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	ids2 := extractHitIDs(resp2)
	if len(ids2) != 1 || ids2[0] != "big_1" {
		t.Fatalf("expected [big_1] for exact >2^53 string bound, got %v", ids2)
	}

	// Multivalued numeric array range: scores in [45, 55].
	// big_0 has [5, 95] (no single element in [45,55] -> must NOT match).
	// big_1 has [10, 50, 90] (50 matches).
	// big_2 has [40, 60] (neither in [45,55] -> must NOT match).
	rec3, resp3 := doJSONReq(t, h, http.MethodPost, "/es_range_ext/_search", `{
		"query": {
			"range": {
				"scores": {
					"gte": 45,
					"lte": 55
				}
			}
		}
	}`)
	if rec3.Code != http.StatusOK {
		t.Fatalf("multivalued numeric range failed: status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	ids3 := extractHitIDs(resp3)
	if len(ids3) != 1 || ids3[0] != "big_1" {
		t.Fatalf("expected [big_1] for multivalued numeric range [45,55], got %v", ids3)
	}

	// Multivalued date string array range: dates in [2025-05-01, 2025-08-01] -> big_1 only.
	rec4, resp4 := doJSONReq(t, h, http.MethodPost, "/es_range_ext/_search", `{
		"query": {
			"range": {
				"dates": {
					"gte": "2025-05-01",
					"lte": "2025-08-01"
				}
			}
		}
	}`)
	if rec4.Code != http.StatusOK {
		t.Fatalf("multivalued date range failed: status=%d body=%s", rec4.Code, rec4.Body.String())
	}
	ids4 := extractHitIDs(resp4)
	if len(ids4) != 1 || ids4[0] != "big_1" {
		t.Fatalf("expected [big_1] for multivalued date range, got %v", ids4)
	}
}

func TestBulkBatchedMixedIndexCreateConflictsAndDuplicates(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// 1. Mixed index + create with in-batch duplicate IDs and 409 conflicts alongside valid creates.
	bulk1 := strings.Join([]string{
		`{"index":{"_index":"es_batch_mix","_id":"doc_a"}}`,
		`{"ver":1,"body":"alpha initial"}`,
		`{"create":{"_index":"es_batch_mix","_id":"doc_b"}}`,
		`{"ver":1,"body":"beta initial"}`,
		`{"index":{"_index":"es_batch_mix","_id":"doc_a"}}`,
		`{"ver":2,"body":"alpha updated"}`,
		`{"create":{"_index":"es_batch_mix","_id":"doc_b"}}`,
		`{"ver":2,"body":"beta conflict"}`,
		`{"index":{"_index":"es_batch_mix","_id":"doc_c"}}`,
		`{"ver":1,"body":"gamma initial"}`,
		`{"create":{"_index":"es_batch_mix","_id":"doc_c"}}`,
		`{"ver":2,"body":"gamma conflict"}`,
		`{"create":{"_index":"es_batch_mix","_id":"doc_d"}}`,
		`{"ver":1,"body":"delta valid"}`,
		"",
	}, "\n")

	rec1, resp1 := doJSONReq(t, h, http.MethodPost, "/_bulk", bulk1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("bulk1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if resp1["errors"] != true {
		t.Fatalf("bulk1 expected errors=true, got %+v", resp1)
	}
	items1, ok := resp1["items"].([]any)
	if !ok || len(items1) != 7 {
		t.Fatalf("bulk1 expected 7 items, got %+v", resp1["items"])
	}

	assertBulkItem := func(idx int, op, id, wantResult string, wantStatus int, wantErrType string) {
		t.Helper()
		entry, _ := items1[idx].(map[string]any)
		item, _ := entry[op].(map[string]any)
		if item == nil {
			t.Fatalf("item[%d]: missing op %q in %+v", idx, op, entry)
		}
		if item["_id"] != id {
			t.Fatalf("item[%d]: got _id=%v want %q", idx, item["_id"], id)
		}
		if int(item["status"].(float64)) != wantStatus {
			t.Fatalf("item[%d] (%s %s): got status=%v want %d (item=%+v)", idx, op, id, item["status"], wantStatus, item)
		}
		if wantResult != "" && item["result"] != wantResult {
			t.Fatalf("item[%d] (%s %s): got result=%v want %q", idx, op, id, item["result"], wantResult)
		}
		if wantErrType != "" {
			errObj, _ := item["error"].(map[string]any)
			if errObj == nil || errObj["type"] != wantErrType {
				t.Fatalf("item[%d] (%s %s): got error=%+v want type %q", idx, op, id, errObj, wantErrType)
			}
		} else if item["error"] != nil {
			t.Fatalf("item[%d] (%s %s): unexpected error %+v", idx, op, id, item["error"])
		}
	}

	assertBulkItem(0, "index", "doc_a", "created", http.StatusCreated, "")
	assertBulkItem(1, "create", "doc_b", "created", http.StatusCreated, "")
	assertBulkItem(2, "index", "doc_a", "updated", http.StatusOK, "")
	assertBulkItem(3, "create", "doc_b", "", http.StatusConflict, "version_conflict_engine_exception")
	assertBulkItem(4, "index", "doc_c", "created", http.StatusCreated, "")
	assertBulkItem(5, "create", "doc_c", "", http.StatusConflict, "version_conflict_engine_exception")
	assertBulkItem(6, "create", "doc_d", "created", http.StatusCreated, "")

	// 2. Second bulk request: batch update existing docs alongside pre-existing create conflict and new creates/indexes.
	bulk2 := strings.Join([]string{
		`{"index":{"_index":"es_batch_mix","_id":"doc_a"}}`,
		`{"ver":3,"body":"alpha v3"}`,
		`{"create":{"_index":"es_batch_mix","_id":"doc_d"}}`,
		`{"ver":2,"body":"delta conflict"}`,
		`{"index":{"_index":"es_batch_mix","_id":"doc_e"}}`,
		`{"ver":1,"body":"epsilon new"}`,
		`{"create":{"_index":"es_batch_mix","_id":"doc_f"}}`,
		`{"ver":1,"body":"zeta new"}`,
		`{"update":{"_index":"es_batch_mix","_id":"doc_e"}}`,
		`{"not_doc":{"ver":99}}`,
		`{"index":{"_index":"es_batch_mix","_id":"doc_g"}}`,
		`{"ver":1,"body":"eta valid after error"}`,
		"",
	}, "\n")

	rec2, resp2 := doJSONReq(t, h, http.MethodPost, "/_bulk", bulk2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("bulk2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if resp2["errors"] != true {
		t.Fatalf("bulk2 expected errors=true, got %+v", resp2)
	}
	items1 = resp2["items"].([]any)
	if len(items1) != 6 {
		t.Fatalf("bulk2 expected 6 items, got %d", len(items1))
	}
	assertBulkItem(0, "index", "doc_a", "updated", http.StatusOK, "")
	assertBulkItem(1, "create", "doc_d", "", http.StatusConflict, "version_conflict_engine_exception")
	assertBulkItem(2, "index", "doc_e", "created", http.StatusCreated, "")
	assertBulkItem(3, "create", "doc_f", "created", http.StatusCreated, "")
	assertBulkItem(4, "update", "doc_e", "", http.StatusBadRequest, "parsing_exception")
	assertBulkItem(5, "index", "doc_g", "created", http.StatusCreated, "")

	// Verify final stored document versions.
	recSearch, respSearch := doJSONReq(t, h, http.MethodPost, "/es_batch_mix/_search", `{"size":20,"query":{"match_all":{}}}`)
	if recSearch.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", recSearch.Code, recSearch.Body.String())
	}
	gotVer := make(map[string]int)
	for _, hit := range extractHits(respSearch) {
		id := hit["_id"].(string)
		src := hit["_source"].(map[string]any)
		gotVer[id] = int(src["ver"].(float64))
	}
	wantVer := map[string]int{
		"doc_a": 3,
		"doc_b": 1,
		"doc_c": 1,
		"doc_d": 1,
		"doc_e": 1,
		"doc_f": 1,
		"doc_g": 1,
	}
	for id, want := range wantVer {
		if gotVer[id] != want {
			t.Fatalf("doc %s: got ver=%d want %d (all=%+v)", id, gotVer[id], want, gotVer)
		}
	}

	// 3. Batched deletes including missing ID and duplicate ID in the same bulk request.
	bulkDel := strings.Join([]string{
		`{"delete":{"_index":"es_batch_mix","_id":"doc_a"}}`,
		`{"delete":{"_index":"es_batch_mix","_id":"doc_missing"}}`,
		`{"delete":{"_index":"es_batch_mix","_id":"doc_b"}}`,
		`{"delete":{"_index":"es_batch_mix","_id":"doc_a"}}`,
		"",
	}, "\n")
	recDel, respDel := doJSONReq(t, h, http.MethodPost, "/_bulk", bulkDel)
	if recDel.Code != http.StatusOK || respDel["errors"] != false {
		t.Fatalf("bulkDel failed: status=%d body=%s", recDel.Code, recDel.Body.String())
	}
	items1 = respDel["items"].([]any)
	if len(items1) != 4 {
		t.Fatalf("bulkDel expected 4 items, got %d", len(items1))
	}
	assertBulkItem(0, "delete", "doc_a", "deleted", http.StatusOK, "")
	assertBulkItem(1, "delete", "doc_missing", "not_found", http.StatusNotFound, "")
	assertBulkItem(2, "delete", "doc_b", "deleted", http.StatusOK, "")
	assertBulkItem(3, "delete", "doc_a", "not_found", http.StatusNotFound, "")
}

func TestBigIntRange10kDocsMappedAndUnmapped(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	const totalDocs = 10000
	const baseID int64 = 9007199254740992 // 2^53

	runCase := func(t *testing.T, indexName string, createMapping bool) {
		t.Helper()
		if createMapping {
			rec, resp := doJSONReq(t, h, http.MethodPut, "/"+indexName, `{
				"mappings": {
					"properties": {
						"snowflake_id": {"type": "long"},
						"category": {"type": "keyword"},
						"title": {"type": "text"}
					}
				}
			}`)
			if rec.Code != http.StatusOK || resp["acknowledged"] != true {
				t.Fatalf("PUT /%s failed: status=%d body=%s", indexName, rec.Code, rec.Body.String())
			}
			// Verify native TreeDB secondary index was created.
			col, err := st.Manager().OpenCollection(indexName)
			if err != nil {
				t.Fatalf("OpenCollection(%s): %v", indexName, err)
			}
			meta := col.Meta()
			if !meta.Options.AllowArrayValuesInIndex {
				t.Fatalf("expected AllowArrayValuesInIndex=true on %s", indexName)
			}
			foundSnowflake := false
			for _, idx := range meta.Indexes {
				if idx.Field == "snowflake_id" {
					foundSnowflake = true
				}
			}
			if !foundSnowflake {
				t.Fatalf("expected secondary index on snowflake_id, got %+v", meta.Indexes)
			}
		}

		// Bulk ingest 10,000 docs in chunks of 2,000.
		for start := 0; start < totalDocs; start += 2000 {
			var b strings.Builder
			for i := start; i < start+2000; i++ {
				fmt.Fprintf(&b, "{\"index\":{\"_index\":%q,\"_id\":\"doc_%05d\"}}\n", indexName, i)
				fmt.Fprintf(&b, "{\"snowflake_id\":%d,\"category\":\"cat_%d\",\"title\":\"incident %d\"}\n", baseID+int64(i), i%5, i)
			}
			rec, resp := doJSONReq(t, h, http.MethodPost, "/_bulk", b.String())
			if rec.Code != http.StatusOK || resp["errors"] != false {
				t.Fatalf("bulk chunk %d failed: status=%d body=%s", start, rec.Code, rec.Body.String())
			}
		}

		// Query docs 5000..5009 (snowflake_id 9007199254745992..9007199254746001) => exact 10 hits.
		q := fmt.Sprintf(`{"size":20,"query":{"range":{"snowflake_id":{"gte":%d,"lte":%d}}}}`, baseID+5000, baseID+5009)
		rec, resp := doJSONReq(t, h, http.MethodPost, "/"+indexName+"/_search", q)
		if rec.Code != http.StatusOK {
			t.Fatalf("search failed: status=%d body=%s", rec.Code, rec.Body.String())
		}
		hits := extractHits(resp)
		if len(hits) != 10 {
			t.Fatalf("mapped=%v: expected 10 hits, got %d (resp=%+v)", createMapping, len(hits), resp)
		}
		totalObj := resp["hits"].(map[string]any)["total"].(map[string]any)
		if int(totalObj["value"].(float64)) != 10 || totalObj["relation"] != "eq" {
			t.Fatalf("mapped=%v: expected total={value:10,relation:eq}, got %+v", createMapping, totalObj)
		}
		if hits[0]["_id"] != "doc_05000" || hits[9]["_id"] != "doc_05009" {
			t.Fatalf("mapped=%v: unexpected boundary IDs: first=%v last=%v", createMapping, hits[0]["_id"], hits[9]["_id"])
		}

		// Strict gt/lt bounds: gt 9007199254745992, lt 9007199254746001 => docs 5001..5008 => 8 hits.
		qStrict := fmt.Sprintf(`{"size":20,"query":{"range":{"snowflake_id":{"gt":%d,"lt":%d}}}}`, baseID+5000, baseID+5009)
		recS, respS := doJSONReq(t, h, http.MethodPost, "/"+indexName+"/_search", qStrict)
		if recS.Code != http.StatusOK {
			t.Fatalf("strict search failed: status=%d body=%s", recS.Code, recS.Body.String())
		}
		if got := len(extractHits(respS)); got != 8 {
			t.Fatalf("mapped=%v: strict gt/lt expected 8 hits, got %d", createMapping, got)
		}
	}

	t.Run("mapped_long_index", func(t *testing.T) {
		runCase(t, "es_bigint_10k_mapped", true)
	})
	t.Run("unmapped_scan_cap_50k", func(t *testing.T) {
		runCase(t, "es_bigint_10k_unmapped", false)
	})
}

func TestMappedArrayFieldRangeDedup(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	rec, resp := doJSONReq(t, h, http.MethodPut, "/es_arr_idx", `{
		"mappings": {
			"properties": {
				"latency_ms": {"type": "integer"},
				"title": {"type": "text"}
			}
		}
	}`)
	if rec.Code != http.StatusOK || resp["acknowledged"] != true {
		t.Fatalf("PUT /es_arr_idx failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	bulk := strings.Join([]string{
		`{"index":{"_index":"es_arr_idx","_id":"d1"}}`,
		`{"latency_ms":[10,50,200],"title":"multi match"}`,
		`{"index":{"_index":"es_arr_idx","_id":"d2"}}`,
		`{"latency_ms":[40,45,55,60],"title":"all four elements in range"}`,
		`{"index":{"_index":"es_arr_idx","_id":"d3"}}`,
		`{"latency_ms":[5,12,250],"title":"outside range"}`,
		`{"index":{"_index":"es_arr_idx","_id":"d4"}}`,
		`{"latency_ms":[50],"title":"single in range"}`,
		"",
	}, "\n")
	recB, respB := doJSONReq(t, h, http.MethodPost, "/_bulk", bulk)
	if recB.Code != http.StatusOK || respB["errors"] != false {
		t.Fatalf("bulk failed: status=%d body=%s", recB.Code, recB.Body.String())
	}

	recS, respS := doJSONReq(t, h, http.MethodPost, "/es_arr_idx/_search", `{
		"size": 10,
		"query": {
			"range": {
				"latency_ms": {"gte": 40, "lte": 60}
			}
		}
	}`)
	if recS.Code != http.StatusOK {
		t.Fatalf("search failed: status=%d body=%s", recS.Code, recS.Body.String())
	}
	hits := extractHits(respS)
	if len(hits) != 3 {
		t.Fatalf("expected 3 deduplicated hits (d1, d2, d4), got %d: %+v", len(hits), hits)
	}
	totalObj := respS["hits"].(map[string]any)["total"].(map[string]any)
	if int(totalObj["value"].(float64)) != 3 {
		t.Fatalf("expected total.value=3, got %+v", totalObj)
	}
	gotIDs := []string{hits[0]["_id"].(string), hits[1]["_id"].(string), hits[2]["_id"].(string)}
	if gotIDs[0] != "d1" || gotIDs[1] != "d2" || gotIDs[2] != "d4" {
		t.Fatalf("unexpected hit IDs: %v", gotIDs)
	}
}

func TestMappedKeywordTermAndNumericRangeBoolFilter(t *testing.T) {
	// Scalar/range collection catalog index mutations (PUT /_mapping creating
	// es_idx_latency_ms) are currently rejected under command_wal_v2; see
	// https://github.com/tree-db/treedb/issues/860.
	repoDir := t.TempDir()
	dataDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.DisableGitHub = true
	cfg.DisableWatch = true
	cfg.EnableESCompat = true
	cfg.EnableESWrite = true
	cfg.DurabilityProfile = config.DurabilityProfileNoWALFast
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	// Create index with keyword + nested dotted properties mapping.
	rec, resp := doJSONReq(t, h, http.MethodPut, "/es_bool_idx", `{
		"mappings": {
			"properties": {
				"category": {"type": "keyword"},
				"active": {"type": "boolean"},
				"metrics": {
					"properties": {
						"score": {"type": "double"}
					}
				}
			}
		}
	}`)
	if rec.Code != http.StatusOK || resp["acknowledged"] != true {
		t.Fatalf("PUT /es_bool_idx failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Duplicate PUT /es_bool_idx should return 400 resource_already_exists_exception.
	recDup, respDup := doJSONReq(t, h, http.MethodPut, "/es_bool_idx", `{}`)
	if recDup.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for duplicate create index, got %d: %s", recDup.Code, recDup.Body.String())
	}
	if respDup["error"].(map[string]any)["type"] != "resource_already_exists_exception" {
		t.Fatalf("expected resource_already_exists_exception, got %+v", respDup)
	}

	bulk := strings.Join([]string{
		`{"index":{"_index":"es_bool_idx","_id":"a"}}`,
		`{"category":"storage","active":true,"latency_ms":45,"metrics":{"score":9.5}}`,
		`{"index":{"_index":"es_bool_idx","_id":"b"}}`,
		`{"category":"storage","active":false,"latency_ms":120,"metrics":{"score":4.2}}`,
		`{"index":{"_index":"es_bool_idx","_id":"c"}}`,
		`{"category":"payments","active":true,"latency_ms":50,"metrics":{"score":8.8}}`,
		`{"index":{"_index":"es_bool_idx","_id":"d"}}`,
		`{"category":"storage","active":true,"latency_ms":55,"metrics":{"score":7.1}}`,
		"",
	}, "\n")
	recB, respB := doJSONReq(t, h, http.MethodPost, "/_bulk", bulk)
	if recB.Code != http.StatusOK || respB["errors"] != false {
		t.Fatalf("bulk failed: status=%d body=%s", recB.Code, recB.Body.String())
	}

	// Dynamically add latency_ms integer index via PUT /<index>/_mapping.
	recM, respM := doJSONReq(t, h, http.MethodPut, "/es_bool_idx/_mapping", `{
		"properties": {
			"latency_ms": {"type": "integer"},
			"category": {"type": "keyword"}
		}
	}`)
	if recM.Code != http.StatusOK || respM["acknowledged"] != true {
		t.Fatalf("PUT /es_bool_idx/_mapping failed: status=%d body=%s", recM.Code, recM.Body.String())
	}

	// Combined bool.filter: keyword term + integer range + boolean term.
	recS, respS := doJSONReq(t, h, http.MethodPost, "/es_bool_idx/_search", `{
		"size": 10,
		"query": {
			"bool": {
				"filter": [
					{"term": {"category": "storage"}},
					{"range": {"latency_ms": {"gte": 40, "lte": 60}}},
					{"term": {"active": true}}
				]
			}
		}
	}`)
	if recS.Code != http.StatusOK {
		t.Fatalf("search failed: status=%d body=%s", recS.Code, recS.Body.String())
	}
	hits := extractHits(respS)
	if len(hits) != 2 || hits[0]["_id"] != "a" || hits[1]["_id"] != "d" {
		t.Fatalf("expected hits [a, d], got %+v", hits)
	}

	// Query nested dotted double index metrics.score.
	recN, respN := doJSONReq(t, h, http.MethodPost, "/es_bool_idx/_search", `{
		"size": 10,
		"query": {
			"range": {
				"metrics.score": {"gt": 8.0, "lte": 9.5}
			}
		}
	}`)
	if recN.Code != http.StatusOK {
		t.Fatalf("nested double range search failed: status=%d body=%s", recN.Code, recN.Body.String())
	}
	nHits := extractHits(respN)
	if len(nHits) != 2 || nHits[0]["_id"] != "a" || nHits[1]["_id"] != "c" {
		t.Fatalf("expected nested double range hits [a, c], got %+v", nHits)
	}
}

func TestHugeBigRatRangeFallback(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	rec, resp := doJSONReq(t, h, http.MethodPut, "/es_bigrat_fb", `{
		"mappings": {
			"properties": {
				"snowflake_id": {"type": "long"}
			}
		}
	}`)
	if rec.Code != http.StatusOK || resp["acknowledged"] != true {
		t.Fatalf("PUT /es_bigrat_fb failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	bulk := strings.Join([]string{
		`{"index":{"_index":"es_bigrat_fb","_id":"small"}}`,
		`{"snowflake_id":100}`,
		`{"index":{"_index":"es_bigrat_fb","_id":"big"}}`,
		`{"snowflake_id":9223372036854775807}`,
		`{"index":{"_index":"es_bigrat_fb","_id":"neg"}}`,
		`{"snowflake_id":-9223372036854775808}`,
		"",
	}, "\n")
	recB, respB := doJSONReq(t, h, http.MethodPost, "/_bulk", bulk)
	if recB.Code != http.StatusOK || respB["errors"] != false {
		t.Fatalf("bulk failed: status=%d body=%s", recB.Code, recB.Body.String())
	}

	// Upper bound > MaxInt64: must safely fall back to exact big.Rat scan and return [small, big].
	rec1, resp1 := doJSONReq(t, h, http.MethodPost, "/es_bigrat_fb/_search", `{
		"size": 10,
		"query": {
			"range": {
				"snowflake_id": {"gte": 100, "lte": 99999999999999999999999}
			}
		}
	}`)
	if rec1.Code != http.StatusOK {
		t.Fatalf("huge upper bound search failed: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	hits1 := extractHits(resp1)
	if len(hits1) != 2 || hits1[0]["_id"] != "big" || hits1[1]["_id"] != "small" {
		t.Fatalf("expected hits [big, small], got %+v", hits1)
	}

	// Lower bound > MaxInt64: must safely fall back and return 0 hits.
	rec2, resp2 := doJSONReq(t, h, http.MethodPost, "/es_bigrat_fb/_search", `{
		"size": 10,
		"query": {
			"range": {
				"snowflake_id": {"gt": 9223372036854775807}
			}
		}
	}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("gt MaxInt64 search failed: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if got := len(extractHits(resp2)); got != 0 {
		t.Fatalf("expected 0 hits for gt MaxInt64, got %d", got)
	}

	// Lower bound < MinInt64: must safely fall back and return [neg, small].
	rec3, resp3 := doJSONReq(t, h, http.MethodPost, "/es_bigrat_fb/_search", `{
		"size": 10,
		"query": {
			"range": {
				"snowflake_id": {"gte": -99999999999999999999999, "lte": 100}
			}
		}
	}`)
	if rec3.Code != http.StatusOK {
		t.Fatalf("huge lower bound search failed: status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	hits3 := extractHits(resp3)
	if len(hits3) != 2 || hits3[0]["_id"] != "neg" || hits3[1]["_id"] != "small" {
		t.Fatalf("expected hits [neg, small], got %+v", hits3)
	}

	// Mapped double strict boundary rounding: 0.99999999999999999 rounds to 1.0
	// in float64, so lt: 1 must still include it via inclusive index scan +
	// exact big.Rat post-filter, while excluding 1.0 itself.
	recD, respD := doJSONReq(t, h, http.MethodPut, "/es_double_round", `{
		"mappings": {"properties": {"val": {"type": "double"}}}
	}`)
	if recD.Code != http.StatusOK || respD["acknowledged"] != true {
		t.Fatalf("PUT /es_double_round failed: status=%d body=%s", recD.Code, recD.Body.String())
	}
	bulkD := strings.Join([]string{
		`{"index":{"_index":"es_double_round","_id":"below"}}`,
		`{"val":0.99999999999999999}`,
		`{"index":{"_index":"es_double_round","_id":"exact"}}`,
		`{"val":1}`,
		`{"index":{"_index":"es_double_round","_id":"above"}}`,
		`{"val":1.00000000000000001}`,
		"",
	}, "\n")
	recDB, respDB := doJSONReq(t, h, http.MethodPost, "/_bulk", bulkD)
	if recDB.Code != http.StatusOK || respDB["errors"] != false {
		t.Fatalf("double bulk failed: status=%d body=%s", recDB.Code, recDB.Body.String())
	}
	recLT, respLT := doJSONReq(t, h, http.MethodPost, "/es_double_round/_search", `{"size":10,"query":{"range":{"val":{"lt":1}}}}`)
	if recLT.Code != http.StatusOK {
		t.Fatalf("double lt search failed: status=%d body=%s", recLT.Code, recLT.Body.String())
	}
	if hitsLT := extractHits(respLT); len(hitsLT) != 1 || hitsLT[0]["_id"] != "below" {
		t.Fatalf("expected [below] for val < 1, got %+v", hitsLT)
	}
	recGT, respGT := doJSONReq(t, h, http.MethodPost, "/es_double_round/_search", `{"size":10,"query":{"range":{"val":{"gt":1}}}}`)
	if recGT.Code != http.StatusOK {
		t.Fatalf("double gt search failed: status=%d body=%s", recGT.Code, recGT.Body.String())
	}
	if hitsGT := extractHits(respGT); len(hitsGT) != 1 || hitsGT[0]["_id"] != "above" {
		t.Fatalf("expected [above] for val > 1, got %+v", hitsGT)
	}
	recTerm, respTerm := doJSONReq(t, h, http.MethodPost, "/es_double_round/_search", `{"size":10,"query":{"term":{"val":1}}}`)
	if recTerm.Code != http.StatusOK {
		t.Fatalf("double term search failed: status=%d body=%s", recTerm.Code, recTerm.Body.String())
	}
	if hitsTerm := extractHits(respTerm); len(hitsTerm) != 1 || hitsTerm[0]["_id"] != "exact" {
		t.Fatalf("expected [exact] for term val=1, got %+v", hitsTerm)
	}
	recGTE, respGTE := doJSONReq(t, h, http.MethodPost, "/es_double_round/_search", `{"size":10,"query":{"range":{"val":{"gte":1}}}}`)
	if recGTE.Code != http.StatusOK {
		t.Fatalf("double gte search failed: status=%d body=%s", recGTE.Code, recGTE.Body.String())
	}
	if hitsGTE := extractHits(respGTE); len(hitsGTE) != 2 || hitsGTE[0]["_id"] != "above" || hitsGTE[1]["_id"] != "exact" {
		t.Fatalf("expected [above, exact] for val >= 1, got %+v", hitsGTE)
	}
}

func TestExactCoveredArrayRange10kParityAndPagination(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	const totalDocs = 10000
	const mappedIndex = "es_arr_10k_mapped"
	const unmappedIndex = "es_arr_10k_unmapped"

	recCreate, respCreate := doJSONReq(t, h, http.MethodPut, "/"+mappedIndex, `{
		"mappings": {
			"properties": {
				"latency_ms": {"type": "integer"},
				"category": {"type": "keyword"},
				"title": {"type": "text"}
			}
		}
	}`)
	if recCreate.Code != http.StatusOK || respCreate["acknowledged"] != true {
		t.Fatalf("PUT /%s failed: status=%d body=%s", mappedIndex, recCreate.Code, recCreate.Body.String())
	}

	categories := []string{"payments", "storage", "auth", "search", "telemetry"}
	ingestIndexSingleBulk := func(idxName string) {
		t.Helper()
		var b strings.Builder
		b.Grow(totalDocs * 160)
		for i := 0; i < totalDocs; i++ {
			cat := categories[i%len(categories)]
			fmt.Fprintf(&b, "{\"index\":{\"_index\":%q,\"_id\":\"doc_%06d\"}}\n", idxName, i)
			fmt.Fprintf(&b, "{\"category\":%q,\"latency_ms\":[%d,%d],\"title\":\"Incident %d in %s\"}\n",
				cat, 12+(i%40), 50+(i%100), i, cat)
		}
		rec, resp := doJSONReq(t, h, http.MethodPost, "/_bulk", b.String())
		if rec.Code != http.StatusOK || resp["errors"] != false {
			t.Fatalf("single 10k bulk on %s failed: status=%d body=%s", idxName, rec.Code, rec.Body.String())
		}
		items, _ := resp["items"].([]any)
		if len(items) != totalDocs {
			t.Fatalf("single 10k bulk on %s returned %d items, want %d", idxName, len(items), totalDocs)
		}
	}
	ingestIndexSingleBulk(mappedIndex)
	ingestIndexSingleBulk(unmappedIndex)

	assertParity := func(name, queryBody string, wantTotal int, wantPageLen int) {
		t.Helper()
		recM, respM := doJSONReq(t, h, http.MethodPost, "/"+mappedIndex+"/_search", queryBody)
		if recM.Code != http.StatusOK {
			t.Fatalf("%s mapped search failed: status=%d body=%s", name, recM.Code, recM.Body.String())
		}
		recU, respU := doJSONReq(t, h, http.MethodPost, "/"+unmappedIndex+"/_search", queryBody)
		if recU.Code != http.StatusOK {
			t.Fatalf("%s unmapped search failed: status=%d body=%s", name, recU.Code, recU.Body.String())
		}
		totM := respM["hits"].(map[string]any)["total"].(map[string]any)
		totU := respU["hits"].(map[string]any)["total"].(map[string]any)
		if int(totM["value"].(float64)) != int(totU["value"].(float64)) || totM["relation"] != totU["relation"] {
			t.Fatalf("%s total mismatch: mapped=%+v unmapped=%+v", name, totM, totU)
		}
		if wantTotal > 0 && int(totM["value"].(float64)) != wantTotal {
			t.Fatalf("%s total=%d want %d", name, int(totM["value"].(float64)), wantTotal)
		}
		if int(totM["value"].(float64)) == 0 {
			t.Fatalf("%s expected non-zero total hits", name)
		}
		hitsM := extractHits(respM)
		hitsU := extractHits(respU)
		if len(hitsM) != len(hitsU) || len(hitsM) != wantPageLen {
			t.Fatalf("%s hit count mismatch: mapped=%d unmapped=%d want=%d", name, len(hitsM), len(hitsU), wantPageLen)
		}
		for i := range hitsM {
			if hitsM[i]["_id"] != hitsU[i]["_id"] {
				t.Fatalf("%s hit[%d] ID mismatch: mapped=%v unmapped=%v", name, i, hitsM[i]["_id"], hitsU[i]["_id"])
			}
			srcM, _ := json.Marshal(hitsM[i]["_source"])
			srcU, _ := json.Marshal(hitsU[i]["_source"])
			if !bytes.Equal(srcM, srcU) {
				t.Fatalf("%s hit[%d] _source mismatch:\nmapped:   %s\nunmapped: %s", name, i, srcM, srcU)
			}
		}
	}

	assertParity("top10_range", `{"size":10,"query":{"range":{"latency_ms":{"gte":40,"lte":60}}}}`, 3950, 10)
	assertParity("page2_from10_size10", `{"from":10,"size":10,"query":{"range":{"latency_ms":{"gte":40,"lte":60}}}}`, 3950, 10)
	assertParity("size0_count_only", `{"size":0,"query":{"range":{"latency_ms":{"gte":40,"lte":60}}}}`, 3950, 0)
	assertParity("single_bool_filter", `{"from":10,"size":10,"query":{"bool":{"filter":[{"range":{"latency_ms":{"gte":40,"lte":60}}}]}}}`, 3950, 10)
	assertParity("multi_clause_bool", `{"size":10,"query":{"bool":{"filter":[{"term":{"category":"storage"}},{"range":{"latency_ms":{"gte":40,"lte":60}}}]}}}`, 0, 10)

	// Multi-index search must keep exact total and deterministic tie-breaking
	// across both mapped and unmapped indices.
	recMulti, respMulti := doJSONReq(t, h, http.MethodPost, "/"+mappedIndex+","+unmappedIndex+"/_search", `{"size":10,"query":{"range":{"latency_ms":{"gte":40,"lte":60}}}}`)
	if recMulti.Code != http.StatusOK {
		t.Fatalf("multi-index search failed: status=%d body=%s", recMulti.Code, recMulti.Body.String())
	}
	totMulti := respMulti["hits"].(map[string]any)["total"].(map[string]any)
	if int(totMulti["value"].(float64)) != 7900 || totMulti["relation"] != "eq" {
		t.Fatalf("multi-index total=%+v want value=7900 relation=eq", totMulti)
	}
	multiHits := extractHits(respMulti)
	if len(multiHits) != 10 {
		t.Fatalf("multi-index hit count=%d want 10", len(multiHits))
	}
	for i, hit := range multiHits {
		if hit["_index"] != mappedIndex {
			t.Fatalf("multi-index hit[%d] _index=%v want %s (lexicographically first index)", i, hit["_index"], mappedIndex)
		}
		if hit["_source"] == nil {
			t.Fatalf("multi-index hit[%d] missing _source", i)
		}
	}
}

func TestMatchFilterSinglePassScoreOnly(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	categories := []string{"payments", "storage", "auth", "search", "telemetry"}
	var b strings.Builder
	for i := 0; i < 200; i++ {
		cat := categories[i%len(categories)]
		fmt.Fprintf(&b, "{\"index\":{\"_index\":\"es_match_filter\",\"_id\":\"doc_%04d\"}}\n", i)
		fmt.Fprintf(&b, "{\"category\":%q,\"body\":\"Service %s recorded durable checkpoint verification batch %d with snapshot isolation\"}\n", cat, cat, i)
	}
	recB, respB := doJSONReq(t, h, http.MethodPost, "/_bulk", b.String())
	if recB.Code != http.StatusOK || respB["errors"] != false {
		t.Fatalf("bulk failed: status=%d body=%s", recB.Code, recB.Body.String())
	}

	rec, resp := doJSONReq(t, h, http.MethodPost, "/es_match_filter/_search", `{
		"size": 10,
		"query": {
			"bool": {
				"must": [{"match": {"body": "checkpoint snapshot"}}],
				"filter": [{"term": {"category": "storage"}}]
			}
		}
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("match_filter search failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	hits := extractHits(resp)
	if len(hits) != 10 {
		t.Fatalf("expected 10 hits, got %d", len(hits))
	}
	prevScore := hits[0]["_score"].(float64)
	if prevScore <= 0 {
		t.Fatalf("expected positive BM25 score, got %v", prevScore)
	}
	for i, hit := range hits {
		src := hit["_source"].(map[string]any)
		if src["category"] != "storage" {
			t.Fatalf("hit[%d] category=%v want storage", i, src["category"])
		}
		sc := hit["_score"].(float64)
		if sc <= 0 || sc > prevScore {
			t.Fatalf("hit[%d] score=%v out of non-increasing positive order (prev=%v)", i, sc, prevScore)
		}
		prevScore = sc
	}
}

func TestTrackTotalHitsExactCoveredRange(t *testing.T) {
	st, eng, cfg := setupTestRepoStore(t, false)
	h := escompat.NewHandler(escompat.Options{Config: cfg, Store: st, Engine: eng})

	const idxName = "es_track_total_hits"
	recCreate, respCreate := doJSONReq(t, h, http.MethodPut, "/"+idxName, `{
		"mappings": {
			"properties": {
				"val": {"type": "integer"}
			}
		}
	}`)
	if recCreate.Code != http.StatusOK || respCreate["acknowledged"] != true {
		t.Fatalf("PUT /%s failed: status=%d body=%s", idxName, recCreate.Code, recCreate.Body.String())
	}

	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "{\"index\":{\"_index\":%q,\"_id\":\"doc_%04d\"}}\n", idxName, i)
		fmt.Fprintf(&b, "{\"val\":%d}\n", 50)
	}
	recB, respB := doJSONReq(t, h, http.MethodPost, "/_bulk", b.String())
	if recB.Code != http.StatusOK || respB["errors"] != false {
		t.Fatalf("bulk failed: status=%d body=%s", recB.Code, recB.Body.String())
	}

	cases := []struct {
		name         string
		body         string
		wantTotal    int
		wantRelation string
		wantHits     int
	}{
		{
			name:         "omitted_default_exact",
			body:         `{"size":10,"query":{"range":{"val":{"gte":40,"lte":60}}}}`,
			wantTotal:    200,
			wantRelation: "eq",
			wantHits:     10,
		},
		{
			name:         "true_exact",
			body:         `{"size":10,"track_total_hits":true,"query":{"range":{"val":{"gte":40,"lte":60}}}}`,
			wantTotal:    200,
			wantRelation: "eq",
			wantHits:     10,
		},
		{
			name:         "false_early_stop",
			body:         `{"size":10,"track_total_hits":false,"query":{"range":{"val":{"gte":40,"lte":60}}}}`,
			wantTotal:    10,
			wantRelation: "gte",
			wantHits:     10,
		},
		{
			name:         "int_cap_25",
			body:         `{"size":10,"track_total_hits":25,"query":{"range":{"val":{"gte":40,"lte":60}}}}`,
			wantTotal:    25,
			wantRelation: "gte",
			wantHits:     10,
		},
		{
			name:         "int_cap_below_size",
			body:         `{"size":10,"track_total_hits":5,"query":{"range":{"val":{"gte":40,"lte":60}}}}`,
			wantTotal:    10,
			wantRelation: "gte",
			wantHits:     10,
		},
		{
			name:         "int_cap_above_total",
			body:         `{"size":10,"track_total_hits":500,"query":{"range":{"val":{"gte":40,"lte":60}}}}`,
			wantTotal:    200,
			wantRelation: "eq",
			wantHits:     10,
		},
		{
			name:         "false_with_pagination",
			body:         `{"from":5,"size":10,"track_total_hits":false,"query":{"range":{"val":{"gte":40,"lte":60}}}}`,
			wantTotal:    15,
			wantRelation: "gte",
			wantHits:     10,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, resp := doJSONReq(t, h, http.MethodPost, "/"+idxName+"/_search", tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("search failed: status=%d body=%s", rec.Code, rec.Body.String())
			}
			tot := resp["hits"].(map[string]any)["total"].(map[string]any)
			gotTotal := int(tot["value"].(float64))
			gotRel := tot["relation"].(string)
			gotHits := len(extractHits(resp))
			if gotTotal != tc.wantTotal || gotRel != tc.wantRelation || gotHits != tc.wantHits {
				t.Fatalf("got total=%d (%s) hits=%d, want total=%d (%s) hits=%d",
					gotTotal, gotRel, gotHits, tc.wantTotal, tc.wantRelation, tc.wantHits)
			}
		})
	}

	// Invalid track_total_hits values must return HTTP 400.
	for _, badBody := range []string{
		`{"size":10,"track_total_hits":-1,"query":{"match_all":{}}}`,
		`{"size":10,"track_total_hits":"yes","query":{"match_all":{}}}`,
	} {
		rec, _ := doJSONReq(t, h, http.MethodPost, "/"+idxName+"/_search", badBody)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected HTTP 400 for %s, got %d (%s)", badBody, rec.Code, rec.Body.String())
		}
	}

	// Regression: pagination with track_total_hits:false must preserve
	// deterministic index scan order when field values are not ordered like
	// document IDs (no duplicate or omitted hits across pages).
	const pageIdx = "es_track_total_hits_page_order"
	recPC, respPC := doJSONReq(t, h, http.MethodPut, "/"+pageIdx, `{
		"mappings": {"properties": {"val": {"type": "integer"}}}
	}`)
	if recPC.Code != http.StatusOK || respPC["acknowledged"] != true {
		t.Fatalf("PUT /%s failed: status=%d body=%s", pageIdx, recPC.Code, recPC.Body.String())
	}
	pageBulk := strings.Join([]string{
		`{"index":{"_index":"` + pageIdx + `","_id":"a"}}`,
		`{"val":100}`,
		`{"index":{"_index":"` + pageIdx + `","_id":"b"}}`,
		`{"val":1}`,
		`{"index":{"_index":"` + pageIdx + `","_id":"c"}}`,
		`{"val":50}`,
		"",
	}, "\n")
	recPB, respPB := doJSONReq(t, h, http.MethodPost, "/_bulk", pageBulk)
	if recPB.Code != http.StatusOK || respPB["errors"] != false {
		t.Fatalf("bulk failed: status=%d body=%s", recPB.Code, recPB.Body.String())
	}
	wantPages := []struct {
		from     int
		wantID   string
		wantTot  int
		wantRel  string
	}{
		{from: 0, wantID: "b", wantTot: 1, wantRel: "gte"},
		{from: 1, wantID: "c", wantTot: 2, wantRel: "gte"},
		{from: 2, wantID: "a", wantTot: 3, wantRel: "eq"},
	}
	for _, wp := range wantPages {
		body := fmt.Sprintf(`{"from":%d,"size":1,"track_total_hits":false,"query":{"range":{"val":{"gte":1,"lte":100}}}}`, wp.from)
		recP, respP := doJSONReq(t, h, http.MethodPost, "/"+pageIdx+"/_search", body)
		if recP.Code != http.StatusOK {
			t.Fatalf("page from=%d failed: status=%d body=%s", wp.from, recP.Code, recP.Body.String())
		}
		hitsP := extractHits(respP)
		totP := respP["hits"].(map[string]any)["total"].(map[string]any)
		if len(hitsP) != 1 || hitsP[0]["_id"] != wp.wantID || int(totP["value"].(float64)) != wp.wantTot || totP["relation"] != wp.wantRel {
			t.Fatalf("page from=%d got hits=%+v total=%+v, want id=%q total=%d (%s)",
				wp.from, hitsP, totP, wp.wantID, wp.wantTot, wp.wantRel)
		}
	}
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
