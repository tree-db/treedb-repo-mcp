package mem0api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/mem0api"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openTestStore(t *testing.T, dataDir string, readOnly bool) *store.Store {
	t.Helper()
	cfg := config.Config{
		DataDir:           dataDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}
	st, err := store.OpenForMemory(cfg, readOnly, false)
	if err != nil {
		t.Fatalf("store.OpenForMemory: %v", err)
	}
	return st
}

func doJSON(t *testing.T, srv *httptest.Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, srv.URL+path, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	var out map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s %s: invalid JSON (%d): %s", method, path, resp.StatusCode, string(raw))
		}
	}
	return resp.StatusCode, out
}

func TestVectorAndGraphHTTPWorkflow(t *testing.T) {
	dataDir := t.TempDir()
	st := openTestStore(t, dataDir, false)
	defer st.Close()

	h, err := mem0api.NewHandler(st)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. Create collection
	code, info := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "mem0_test",
		"vector_size": 4,
		"metric":      "cosine",
	})
	if code != http.StatusOK {
		t.Fatalf("create col status=%d body=%v", code, info)
	}
	if info["name"] != "mem0_test" || int(info["vector_size"].(float64)) != 4 || info["metric"] != "cosine" {
		t.Fatalf("unexpected col info: %v", info)
	}

	// Idempotent re-create with same vector_size succeeds
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "mem0_test",
		"vector_size": 4,
	})
	if code != http.StatusOK {
		t.Fatalf("idempotent create col status=%d", code)
	}

	// Mismatched vector_size returns 409 Conflict
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "mem0_test",
		"vector_size": 8,
	})
	if code != http.StatusConflict {
		t.Fatalf("mismatched vector_size status=%d, want 409", code)
	}

	// List collections
	code, listed := doJSON(t, srv, http.MethodGet, "/api/v1/mem0/collections", nil)
	if code != http.StatusOK {
		t.Fatalf("list cols status=%d", code)
	}
	cols := listed["collections"].([]any)
	if len(cols) != 1 || cols[0] != "mem0_test" {
		t.Fatalf("unexpected collections: %v", cols)
	}

	// 2. Upsert batch
	code, up := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/mem0_test/upsert", map[string]any{
		"points": []map[string]any{
			{"id": "p1", "vector": []float32{1, 0, 0, 0}, "payload": map[string]any{"user_id": "alice", "category": "pref", "rank": 10, "data": "loves espresso"}},
			{"id": "p2", "vector": []float32{0.9, 0.1, 0, 0}, "payload": map[string]any{"user_id": "bob", "category": "pref", "rank": 5, "data": "likes tea"}},
			{"id": "p3", "vector": []float32{0, 1, 0, 0}, "payload": map[string]any{"user_id": "alice", "category": "work", "rank": 20, "data": "builds treedb"}},
			{"id": "p4", "vector": []float32{0, 0, 1, 0}, "payload": map[string]any{"user_id": "alice", "category": "hobby", "rank": 3, "data": "plays chess"}},
		},
	})
	if code != http.StatusOK || int(up["upserted"].(float64)) != 4 {
		t.Fatalf("upsert status=%d body=%v", code, up)
	}

	// Verify collection info points_count
	code, info = doJSON(t, srv, http.MethodGet, "/api/v1/mem0/collections/mem0_test", nil)
	if code != http.StatusOK || int(info["points_count"].(float64)) != 4 {
		t.Fatalf("col info status=%d body=%v", code, info)
	}

	// 3. Unfiltered search
	code, sResp := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/mem0_test/search", map[string]any{
		"vector": []float32{1, 0, 0, 0},
		"limit":  2,
	})
	if code != http.StatusOK {
		t.Fatalf("search status=%d body=%v", code, sResp)
	}
	hits := sResp["results"].([]any)
	if len(hits) != 2 || hits[0].(map[string]any)["id"] != "p1" || hits[1].(map[string]any)["id"] != "p2" {
		t.Fatalf("unexpected unfiltered search hits: %v", hits)
	}

	// 4. Filtered search (user_id=alice excludes p2)
	code, sResp = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/mem0_test/search", map[string]any{
		"vector":  []float32{1, 0, 0, 0},
		"limit":   2,
		"filters": map[string]any{"user_id": "alice"},
	})
	if code != http.StatusOK {
		t.Fatalf("filtered search status=%d body=%v", code, sResp)
	}
	hits = sResp["results"].([]any)
	if len(hits) != 2 || hits[0].(map[string]any)["id"] != "p1" {
		t.Fatalf("unexpected filtered search hits: %v", hits)
	}
	for _, rawHit := range hits {
		pl := rawHit.(map[string]any)["payload"].(map[string]any)
		if pl["user_id"] != "alice" {
			t.Fatalf("leaked non-alice hit: %v", rawHit)
		}
	}

	// 5. Operator filter (rank >= 10 and category in ["pref", "work"])
	code, sResp = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/mem0_test/search", map[string]any{
		"vector": []float32{0, 1, 0, 0},
		"limit":  5,
		"filters": map[string]any{
			"user_id":  "alice",
			"rank":     map[string]any{"gte": 10},
			"category": map[string]any{"in": []string{"pref", "work"}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("operator filter search status=%d body=%v", code, sResp)
	}
	hits = sResp["results"].([]any)
	if len(hits) != 2 || hits[0].(map[string]any)["id"] != "p3" {
		t.Fatalf("unexpected operator filter hits: %v", hits)
	}

	// 6. Get point & Update point (payload-only preserves vector)
	code, pt := doJSON(t, srv, http.MethodGet, "/api/v1/mem0/collections/mem0_test/points/p1", nil)
	if code != http.StatusOK || pt["id"] != "p1" {
		t.Fatalf("get point status=%d body=%v", code, pt)
	}
	code, pt = doJSON(t, srv, http.MethodPut, "/api/v1/mem0/collections/mem0_test/points/p1", map[string]any{
		"payload": map[string]any{"user_id": "alice", "category": "pref", "rank": 99, "data": "loves double espresso"},
	})
	if code != http.StatusOK || pt["payload"].(map[string]any)["data"] != "loves double espresso" {
		t.Fatalf("update point status=%d body=%v", code, pt)
	}

	// 7. List points with filter
	code, lResp := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/mem0_test/list", map[string]any{
		"filters": map[string]any{"user_id": "alice"},
		"limit":   10,
	})
	if code != http.StatusOK || len(lResp["results"].([]any)) != 3 {
		t.Fatalf("list points status=%d body=%v", code, lResp)
	}

	// 8. Delete point
	code, dResp := doJSON(t, srv, http.MethodDelete, "/api/v1/mem0/collections/mem0_test/points/p4", nil)
	if code != http.StatusOK || dResp["deleted"] != true {
		t.Fatalf("delete point status=%d body=%v", code, dResp)
	}
	code, _ = doJSON(t, srv, http.MethodGet, "/api/v1/mem0/collections/mem0_test/points/p4", nil)
	if code != http.StatusNotFound {
		t.Fatalf("deleted point still found: status=%d", code)
	}

	// 9. Reset collection
	code, rResp := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/mem0_test/reset", nil)
	if code != http.StatusOK || int(rResp["points_count"].(float64)) != 0 {
		t.Fatalf("reset status=%d body=%v", code, rResp)
	}
	code, sResp = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/mem0_test/search", map[string]any{
		"vector": []float32{1, 0, 0, 0},
		"limit":  5,
	})
	if code != http.StatusOK || len(sResp["results"].([]any)) != 0 {
		t.Fatalf("search after reset status=%d body=%v", code, sResp)
	}

	// 10. Delete collection and recreate with DIFFERENT vector_size
	code, _ = doJSON(t, srv, http.MethodDelete, "/api/v1/mem0/collections/mem0_test", nil)
	if code != http.StatusOK {
		t.Fatalf("delete col status=%d", code)
	}
	code, info = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "mem0_test",
		"vector_size": 8,
		"metric":      "cosine",
	})
	if code != http.StatusOK || int(info["vector_size"].(float64)) != 8 {
		t.Fatalf("recreate col with new dims status=%d body=%v", code, info)
	}

	// 11. Graph add / search / get_all / delete_all
	code, gAdd := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
		"filters": map[string]any{"user_id": "alice"},
		"relations": []map[string]any{
			{"source": "Alice", "relationship": "works_at", "destination": "Acme", "source_type": "person", "destination_type": "org"},
			{"source": "Alice", "relationship": "uses", "destination": "TreeDB", "source_type": "person", "destination_type": "db"},
		},
	})
	if code != http.StatusOK || int(gAdd["added"].(float64)) != 2 {
		t.Fatalf("graph add alice status=%d body=%v", code, gAdd)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
		"filters": map[string]any{"user_id": "bob"},
		"relations": []map[string]any{
			{"source": "Alice", "relationship": "knows", "destination": "Bob"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("graph add bob status=%d", code)
	}

	// Scoped entity search for alice must NOT see bob's edge
	code, gSearch := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/search", map[string]any{
		"filters":  map[string]any{"user_id": "alice"},
		"entities": []string{"alice"},
		"limit":    10,
	})
	if code != http.StatusOK {
		t.Fatalf("graph search status=%d body=%v", code, gSearch)
	}
	rels := gSearch["relations"].([]any)
	if len(rels) != 2 {
		t.Fatalf("expected 2 alice relations, got %d: %v", len(rels), rels)
	}

	// Query-text fallback search
	code, gSearch = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/search", map[string]any{
		"filters": map[string]any{"user_id": "alice"},
		"query":   "works_at",
		"limit":   10,
	})
	if code != http.StatusOK || len(gSearch["relations"].([]any)) != 1 {
		t.Fatalf("graph query fallback status=%d body=%v", code, gSearch)
	}

	// Scoped get_all & delete_all
	code, gAll := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/get_all", map[string]any{
		"filters": map[string]any{"user_id": "bob"},
	})
	if code != http.StatusOK || len(gAll["relations"].([]any)) != 1 {
		t.Fatalf("graph get_all bob status=%d body=%v", code, gAll)
	}
	code, gDel := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/delete_all", map[string]any{
		"filters": map[string]any{"user_id": "bob"},
	})
	if code != http.StatusOK || int(gDel["deleted"].(float64)) != 1 {
		t.Fatalf("graph delete_all bob status=%d body=%v", code, gDel)
	}
	code, gAll = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/get_all", map[string]any{
		"filters": map[string]any{"user_id": "alice"},
	})
	if code != http.StatusOK || len(gAll["relations"].([]any)) != 2 {
		t.Fatalf("alice edges should survive bob delete_all: status=%d body=%v", code, gAll)
	}
}

func TestReopenDurability(t *testing.T) {
	dataDir := t.TempDir()

	// Session 1: write vectors + graph edges, then close
	st1 := openTestStore(t, dataDir, false)
	h1, err := mem0api.NewHandler(st1)
	if err != nil {
		t.Fatalf("NewHandler 1: %v", err)
	}
	srv1 := httptest.NewServer(h1)

	code, _ := doJSON(t, srv1, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "durable_col",
		"vector_size": 4,
		"metric":      "cosine",
	})
	if code != http.StatusOK {
		t.Fatalf("create durable_col status=%d", code)
	}
	code, _ = doJSON(t, srv1, http.MethodPost, "/api/v1/mem0/collections/durable_col/upsert", map[string]any{
		"points": []map[string]any{
			{"id": "d1", "vector": []float32{1, 0, 0, 0}, "payload": map[string]any{"user_id": "u1", "text": "alpha"}},
			{"id": "d2", "vector": []float32{0, 1, 0, 0}, "payload": map[string]any{"user_id": "u2", "text": "beta"}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("upsert durable_col status=%d", code)
	}
	code, _ = doJSON(t, srv1, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
		"filters": map[string]any{"user_id": "u1"},
		"relations": []map[string]any{
			{"source": "NodeA", "relationship": "connects_to", "destination": "NodeB"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("graph add durable status=%d", code)
	}
	srv1.Close()
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}

	// Session 2: reopen and assert exact persistence
	st2 := openTestStore(t, dataDir, false)
	defer st2.Close()
	h2, err := mem0api.NewHandler(st2)
	if err != nil {
		t.Fatalf("NewHandler 2: %v", err)
	}
	srv2 := httptest.NewServer(h2)
	defer srv2.Close()

	code, info := doJSON(t, srv2, http.MethodGet, "/api/v1/mem0/collections/durable_col", nil)
	if code != http.StatusOK || int(info["points_count"].(float64)) != 2 {
		t.Fatalf("reopen col info status=%d body=%v", code, info)
	}
	code, sResp := doJSON(t, srv2, http.MethodPost, "/api/v1/mem0/collections/durable_col/search", map[string]any{
		"vector":  []float32{1, 0, 0, 0},
		"limit":   1,
		"filters": map[string]any{"user_id": "u1"},
	})
	if code != http.StatusOK {
		t.Fatalf("reopen search status=%d body=%v", code, sResp)
	}
	hits := sResp["results"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["id"] != "d1" {
		t.Fatalf("reopen search mismatch: %v", hits)
	}
	code, gResp := doJSON(t, srv2, http.MethodPost, "/api/v1/mem0/graph/search", map[string]any{
		"filters":  map[string]any{"user_id": "u1"},
		"entities": []string{"nodea"},
		"limit":    5,
	})
	if code != http.StatusOK || len(gResp["relations"].([]any)) != 1 {
		t.Fatalf("reopen graph search status=%d body=%v", code, gResp)
	}
}

func TestConcurrentRace(t *testing.T) {
	dataDir := t.TempDir()
	st := openTestStore(t, dataDir, false)
	defer st.Close()

	h, err := mem0api.NewHandler(st)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	code, _ := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "race_col",
		"vector_size": 4,
	})
	if code != http.StatusOK {
		t.Fatalf("create race_col status=%d", code)
	}

	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			user := fmt.Sprintf("u%d", worker)
			for i := 0; i < 8; i++ {
				id := fmt.Sprintf("w%d_%d", worker, i)
				c1, _ := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/race_col/upsert", map[string]any{
					"points": []map[string]any{
						{"id": id, "vector": []float32{1, float32(worker + 1) * 0.1, float32(i + 1) * 0.1, 0.5}, "payload": map[string]any{"user_id": user, "iter": i}},
					},
				})
				if c1 != http.StatusOK {
					t.Errorf("worker %d upsert status=%d", worker, c1)
					return
				}
				c2, _ := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/race_col/search", map[string]any{
					"vector":  []float32{1, float32(worker + 1) * 0.1, 0.2, 0.5},
					"limit":   3,
					"filters": map[string]any{"user_id": user},
				})
				if c2 != http.StatusOK {
					t.Errorf("worker %d search status=%d", worker, c2)
					return
				}
				c3, _ := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
					"filters": map[string]any{"user_id": user},
					"relations": []map[string]any{
						{"source": id, "relationship": "belongs_to", "destination": user},
					},
				})
				if c3 != http.StatusOK {
					t.Errorf("worker %d graph add status=%d", worker, c3)
					return
				}
				c4, _ := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/search", map[string]any{
					"filters":  map[string]any{"user_id": user},
					"entities": []string{user},
					"limit":    10,
				})
				if c4 != http.StatusOK {
					t.Errorf("worker %d graph search status=%d", worker, c4)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestReviewRegressions(t *testing.T) {
	dataDir := t.TempDir()
	st := openTestStore(t, dataDir, false)
	defer st.Close()

	h, err := mem0api.NewHandler(st)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 1. Storage ownership check: recreating "foo" with dim=3 must NOT clobber live "foo_g2" (dim=3).
	code, _ := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name": "foo_g2", "vector_size": 3, "metric": "cosine",
	})
	if code != http.StatusOK {
		t.Fatalf("create foo_g2 status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/foo_g2/upsert", map[string]any{
		"points": []map[string]any{
			{"id": "live1", "vector": []float32{1, 0, 0}, "payload": map[string]any{"owner": "foo_g2"}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("upsert foo_g2 status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name": "foo", "vector_size": 2, "metric": "cosine",
	})
	if code != http.StatusOK {
		t.Fatalf("create foo(dim=2) status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodDelete, "/api/v1/mem0/collections/foo", nil)
	if code != http.StatusOK {
		t.Fatalf("delete foo status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name": "foo", "vector_size": 3, "metric": "cosine",
	})
	if code != http.StatusOK {
		t.Fatalf("recreate foo(dim=3) status=%d", code)
	}
	code, pt := doJSON(t, srv, http.MethodGet, "/api/v1/mem0/collections/foo_g2/points/live1", nil)
	if code != http.StatusOK || pt["payload"].(map[string]any)["owner"] != "foo_g2" {
		t.Fatalf("foo_g2 data was clobbered: status=%d body=%v", code, pt)
	}

	// 2. Non-cosine L2 metric selects true nearest neighbor ([1,1] beats [100,0] for query [1,0]).
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name": "l2_col", "vector_size": 2, "metric": "l2",
	})
	if code != http.StatusOK {
		t.Fatalf("create l2_col status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/l2_col/upsert", map[string]any{
		"points": []map[string]any{
			{"id": "far_collinear", "vector": []float32{100, 0}, "payload": map[string]any{"k": "far"}},
			{"id": "near_diag", "vector": []float32{1, 1}, "payload": map[string]any{"k": "near"}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("upsert l2_col status=%d", code)
	}
	code, sResp := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/l2_col/search", map[string]any{
		"vector": []float32{1, 0}, "limit": 1,
	})
	if code != http.StatusOK {
		t.Fatalf("search l2_col status=%d", code)
	}
	hits := sResp["results"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["id"] != "near_diag" {
		t.Fatalf("L2 search returned %v, want near_diag", hits)
	}

	// 3. Partial-filter graph get_all and delete_all include all matching scopes.
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
		"filters":   map[string]any{"user_id": "alice"},
		"relations": []map[string]any{{"source": "Alice", "relationship": "likes", "destination": "Go"}},
	})
	if code != http.StatusOK {
		t.Fatalf("graph add user scope status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
		"filters":   map[string]any{"user_id": "alice", "run_id": "r1"},
		"relations": []map[string]any{{"source": "Alice", "relationship": "uses", "destination": "TreeDB"}},
	})
	if code != http.StatusOK {
		t.Fatalf("graph add run scope status=%d", code)
	}
	code, gAll := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/get_all", map[string]any{
		"filters": map[string]any{"user_id": "alice"},
	})
	if code != http.StatusOK || len(gAll["relations"].([]any)) != 2 {
		t.Fatalf("partial-filter get_all got %v, want 2 relations", gAll)
	}
	// Entity-based graph search with partial filter must also include run_id=r1 relation.
	code, gSearch := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/search", map[string]any{
		"filters":  map[string]any{"user_id": "alice"},
		"entities": []string{"Alice"},
		"limit":    10,
	})
	if code != http.StatusOK || len(gSearch["relations"].([]any)) != 2 {
		t.Fatalf("partial-filter entity search got %v, want 2 relations", gSearch)
	}
	code, gDel := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/delete_all", map[string]any{
		"filters": map[string]any{"user_id": "alice"},
	})
	if code != http.StatusOK || int(gDel["deleted"].(float64)) != 2 {
		t.Fatalf("partial-filter delete_all got %v, want deleted=2", gDel)
	}
	code, gAll = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/get_all", map[string]any{
		"filters": map[string]any{"user_id": "alice", "run_id": "r1"},
	})
	if code != http.StatusOK || len(gAll["relations"].([]any)) != 0 {
		t.Fatalf("run_id=r1 relation survived partial delete_all: %v", gAll)
	}

	// 4. Delimiter-safe scope encoding: {"user_id":"alice|z=x"} vs {"user_id":"alice","z":"x"} must not collide.
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
		"filters":   map[string]any{"user_id": "alice|z=x"},
		"relations": []map[string]any{{"source": "A", "relationship": "r", "destination": "B"}},
	})
	if code != http.StatusOK {
		t.Fatalf("graph add delimiter scope 1 status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/add", map[string]any{
		"filters":   map[string]any{"user_id": "alice", "z": "x"},
		"relations": []map[string]any{{"source": "A", "relationship": "r", "destination": "B"}},
	})
	if code != http.StatusOK {
		t.Fatalf("graph add delimiter scope 2 status=%d", code)
	}
	code, gAll1 := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/get_all", map[string]any{
		"filters": map[string]any{"user_id": "alice|z=x"},
	})
	if code != http.StatusOK || len(gAll1["relations"].([]any)) != 1 {
		t.Fatalf("delimiter scope 1 lost its relation: %v", gAll1)
	}
	code, gAll2 := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/get_all", map[string]any{
		"filters": map[string]any{"user_id": "alice", "z": "x"},
	})
	if code != http.StatusOK || len(gAll2["relations"].([]any)) != 1 {
		t.Fatalf("delimiter scope 2 lost its relation: %v", gAll2)
	}

	// 5. Reject invalid empty/null graph filter on delete_all (must NOT wipe other tenants).
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/delete_all", map[string]any{
		"filters": map[string]any{"user_id": ""},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("empty graph filter delete_all status=%d, want 400", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/delete_all", map[string]any{
		"filters": map[string]any{"user_id": nil},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("null graph filter delete_all status=%d, want 400", code)
	}
	code, gAllSurvive := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/graph/get_all", map[string]any{
		"filters": map[string]any{"user_id": "alice", "z": "x"},
	})
	if code != http.StatusOK || len(gAllSurvive["relations"].([]any)) != 1 {
		t.Fatalf("invalid delete_all wiped tenant data: %v", gAllSurvive)
	}

	// 6. Metric mismatch on existing collection returns 409 Conflict.
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name": "l2_col", "vector_size": 2, "metric": "dot",
	})
	if code != http.StatusConflict {
		t.Fatalf("mismatched metric create status=%d, want 409", code)
	}
}

func TestLazyBuildBatchedUpsertAndQuantizedFilteredParity(t *testing.T) {
	dataDir := t.TempDir()
	st := openTestStore(t, dataDir, false)
	defer st.Close()

	h, err := mem0api.NewHandler(st)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	const dims = 16
	code, _ := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "lazy_quant_col",
		"vector_size": dims,
		"metric":      "cosine",
	})
	if code != http.StatusOK {
		t.Fatalf("create col status=%d", code)
	}

	makeVec := func(seed int) []float32 {
		v := make([]float32, dims)
		v[seed%dims] = 1.0
		v[(seed*3+1)%dims] += 0.35
		v[(seed*7+2)%dims] += 0.15
		return v
	}

	// Upsert 2 batches of 40 points without searching yet.
	for batch := 0; batch < 2; batch++ {
		pts := make([]map[string]any, 0, 40)
		for i := 0; i < 40; i++ {
			idx := batch*40 + i
			pts = append(pts, map[string]any{
				"id":     fmt.Sprintf("pt_%03d", idx),
				"vector": makeVec(idx),
				"payload": map[string]any{
					"user_id":  fmt.Sprintf("user_%d", idx%4),
					"agent_id": fmt.Sprintf("agent_%d", idx%2),
					"run_id":   fmt.Sprintf("run_%d", idx%3),
					"rank":     idx,
					"tag":      fmt.Sprintf("tag_%d", idx%5),
				},
			})
		}
		code, resp := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/lazy_quant_col/upsert", map[string]any{
			"points": pts,
		})
		if code != http.StatusOK || int(resp["upserted"].(float64)) != 40 {
			t.Fatalf("upsert batch %d status=%d body=%v", batch, code, resp)
		}
	}

	// Verify lazy build: vector index base graph must NOT have been built during upserts.
	col, err := st.Manager().OpenCollection("mem0_vec_lazy_quant_col")
	if err != nil {
		t.Fatalf("open underlying collection: %v", err)
	}
	statusBefore, err := col.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("VectorIndexStatus before search: %v", err)
	}
	if statusBefore.BaseGraphGeneration != 0 {
		t.Fatalf("expected lazy vector build (BaseGraphGeneration=0 before search), got %d", statusBefore.BaseGraphGeneration)
	}
	meta := col.MetaView()
	if len(meta.VectorIndexes) != 1 || meta.VectorIndexes[0].M != 16 || meta.VectorIndexes[0].EfConstruction != 64 {
		t.Fatalf("unexpected vector index params: %+v", meta.VectorIndexes)
	}
	if len(meta.VectorIndexes[0].QuantizedIndexes) != 1 || meta.VectorIndexes[0].QuantizedIndexes[0].Name != store.VectorQuantizedIndexName {
		t.Fatalf("expected scalar_u8 quantized index %q, got %+v", store.VectorQuantizedIndexName, meta.VectorIndexes[0].QuantizedIndexes)
	}

	// Mixed batched upsert: update pt_000 + insert pt_080 in one batch.
	code, resp := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/lazy_quant_col/upsert", map[string]any{
		"points": []map[string]any{
			{
				"id":     "pt_000",
				"vector": makeVec(0),
				"payload": map[string]any{
					"user_id":  "user_0",
					"agent_id": "agent_0",
					"run_id":   "run_0",
					"rank":     999,
					"tag":      "updated",
				},
			},
			{
				"id":     "pt_080",
				"vector": makeVec(80),
				"payload": map[string]any{
					"user_id":  "user_0",
					"agent_id": "agent_0",
					"run_id":   "run_0",
					"rank":     80,
					"tag":      "new_point",
				},
			},
		},
	})
	if code != http.StatusOK || int(resp["upserted"].(float64)) != 2 {
		t.Fatalf("mixed upsert status=%d body=%v", code, resp)
	}

	// Verify total points_count == 81 (80 original + 1 new, 1 updated in place).
	code, info := doJSON(t, srv, http.MethodGet, "/api/v1/mem0/collections/lazy_quant_col", nil)
	if code != http.StatusOK || int(info["points_count"].(float64)) != 81 {
		t.Fatalf("points_count status=%d body=%v, want 81", code, info)
	}

	// First search triggers lazy single-flight HNSW + scalar_u8 build.
	code, sResp := doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/lazy_quant_col/search", map[string]any{
		"vector":  makeVec(0),
		"limit":   5,
		"filters": map[string]any{"user_id": "user_0"},
	})
	if code != http.StatusOK {
		t.Fatalf("filtered search status=%d body=%v", code, sResp)
	}
	hits := sResp["results"].([]any)
	if len(hits) != 5 {
		t.Fatalf("expected 5 hits, got %d: %v", len(hits), hits)
	}
	foundUpdated := false
	for _, rawHit := range hits {
		m := rawHit.(map[string]any)
		pl := m["payload"].(map[string]any)
		if pl["user_id"] != "user_0" {
			t.Fatalf("filter leak: got user_id=%v", pl["user_id"])
		}
		if m["id"] == "pt_000" && pl["tag"] == "updated" && int(pl["rank"].(float64)) == 999 {
			foundUpdated = true
		}
	}
	if !foundUpdated {
		t.Fatalf("expected updated pt_000 in top-5 hits, got %v", hits)
	}

	statusAfter, err := col.VectorIndexStatus(store.VectorIndexName)
	if err != nil {
		t.Fatalf("VectorIndexStatus after search: %v", err)
	}
	if statusAfter.BaseGraphGeneration == 0 {
		t.Fatalf("expected BaseGraphGeneration > 0 after lazy build on search")
	}

	// Scope-key filter (user_id + agent_id + run_id) pushdown.
	code, sResp = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/lazy_quant_col/search", map[string]any{
		"vector": makeVec(80),
		"limit":  3,
		"filters": map[string]any{
			"user_id":  "user_0",
			"agent_id": "agent_0",
			"run_id":   "run_0",
		},
	})
	if code != http.StatusOK {
		t.Fatalf("scope_key filtered search status=%d body=%v", code, sResp)
	}
	hits = sResp["results"].([]any)
	if len(hits) == 0 {
		t.Fatalf("expected scope_key hits, got 0")
	}
	for _, rawHit := range hits {
		pl := rawHit.(map[string]any)["payload"].(map[string]any)
		if pl["user_id"] != "user_0" || pl["agent_id"] != "agent_0" || pl["run_id"] != "run_0" {
			t.Fatalf("scope_key filter leak: %v", pl)
		}
	}

	// Combined indexed + non-indexed operator filter.
	code, sResp = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/lazy_quant_col/search", map[string]any{
		"vector": makeVec(0),
		"limit":  5,
		"filters": map[string]any{
			"user_id": "user_0",
			"rank":    map[string]any{"gte": 50},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("combined filter search status=%d body=%v", code, sResp)
	}
	hits = sResp["results"].([]any)
	if len(hits) == 0 {
		t.Fatalf("expected combined filter hits, got 0")
	}
	for _, rawHit := range hits {
		pl := rawHit.(map[string]any)["payload"].(map[string]any)
		if pl["user_id"] != "user_0" || int(pl["rank"].(float64)) < 50 {
			t.Fatalf("combined filter leak: %v", pl)
		}
	}

	// Non-existent user_id short-circuits cleanly to empty slice.
	code, sResp = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/lazy_quant_col/search", map[string]any{
		"vector":  makeVec(0),
		"limit":   5,
		"filters": map[string]any{"user_id": "user_does_not_exist"},
	})
	if code != http.StatusOK || len(sResp["results"].([]any)) != 0 {
		t.Fatalf("empty-filter search status=%d body=%v", code, sResp)
	}

	// Whitespace-padded scope ID regression: nearer " alice " point must not
	// suppress exact "alice" point when searching with limit=1.
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections", map[string]any{
		"name":        "ws_filter_col",
		"vector_size": 4,
		"metric":      "cosine",
	})
	if code != http.StatusOK {
		t.Fatalf("create ws_filter_col status=%d", code)
	}
	code, _ = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/ws_filter_col/upsert", map[string]any{
		"points": []map[string]any{
			{"id": "ws_near", "vector": []float32{1, 0, 0, 0}, "payload": map[string]any{"user_id": " alice "}},
			{"id": "exact_match", "vector": []float32{0.8, 0.6, 0, 0}, "payload": map[string]any{"user_id": "alice"}},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("upsert ws_filter_col status=%d", code)
	}
	code, sResp = doJSON(t, srv, http.MethodPost, "/api/v1/mem0/collections/ws_filter_col/search", map[string]any{
		"vector":  []float32{1, 0, 0, 0},
		"limit":   1,
		"filters": map[string]any{"user_id": "alice"},
	})
	if code != http.StatusOK {
		t.Fatalf("ws_filter_col search status=%d body=%v", code, sResp)
	}
	hits = sResp["results"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["id"] != "exact_match" {
		t.Fatalf("ws_filter_col search got %v, want exact_match", hits)
	}
}
