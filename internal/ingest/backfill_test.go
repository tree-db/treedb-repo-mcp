package ingest_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestLexicalFirstThenBackfillEmbeddings(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\n// HybridVectorBackfill verifies two-stage lexical-first indexing.\nfunc HybridVectorBackfill() string {\n\treturn \"treedb lexical first then gpu backfill\"\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Backfill Demo\n\nTwo-stage indexing makes new repositories searchable immediately.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "db")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 64,
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if !st.NeedsEmbeddingBackfill() {
		t.Fatalf("expected fresh embedding-enabled store to report NeedsEmbeddingBackfill=true")
	}

	// Stage 1: lexical-first ingest (SkipEmbeddings=true).
	st1, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{SkipEmbeddings: true})
	if err != nil {
		t.Fatalf("Stage 1 SyncRepo(SkipEmbeddings=true): %v", err)
	}
	if st1.FilesIndexed != 2 || st1.ChunksWritten < 2 {
		t.Fatalf("Stage 1 unexpected stats: %+v", st1)
	}
	if !st.EmbeddingPending("repo") {
		t.Fatalf("expected EmbeddingPending(repo)=true after Stage 1")
	}
	if !st.NeedsEmbeddingBackfill() {
		t.Fatalf("expected NeedsEmbeddingBackfill()=true after Stage 1")
	}

	eng := search.NewEngine(st)

	// Default mode ("") and explicit "hybrid" must gracefully fall back to lexical during Stage 1.
	for _, mode := range []string{"", "hybrid"} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "HybridVectorBackfill",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("Stage 1 SearchCode(mode=%q) failed: %v", mode, err)
		}
		if resp.Mode != "lexical" {
			t.Fatalf("Stage 1 SearchCode(mode=%q) mode=%q, want lexical", mode, resp.Mode)
		}
		if len(resp.Hits) == 0 {
			t.Fatalf("Stage 1 SearchCode(mode=%q) returned 0 hits", mode)
		}
		hasNote := false
		for _, n := range resp.Notes {
			if strings.Contains(n, "embedding_backfill_in_progress") {
				hasNote = true
			}
		}
		if !hasNote {
			t.Fatalf("Stage 1 SearchCode(mode=%q) missing backfill note: %v", mode, resp.Notes)
		}
	}

	// Explicit "vector" mode must return a clear pending error.
	if _, err := eng.SearchCode(ctx, search.CodeOptions{Query: "HybridVectorBackfill", Mode: "vector", TopK: 5}); err == nil || !strings.Contains(err.Error(), "backfill") {
		t.Fatalf("Stage 1 SearchCode(mode=vector) err=%v, want backfill pending error", err)
	}

	// Maintain during Stage 1 must succeed without building vector graph over placeholders.
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("Stage 1 Maintain failed: %v", err)
	}

	// Stage 2: background GPU backfill (SkipEmbeddings=false).
	progressCalls := 0
	st2, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{
		SkipEmbeddings: false,
		ProgressFn: func(done, total int) {
			progressCalls++
		},
	})
	if err != nil {
		t.Fatalf("Stage 2 SyncRepo(SkipEmbeddings=false): %v", err)
	}
	if st2.FilesIndexed != 2 || progressCalls == 0 {
		t.Fatalf("Stage 2 expected re-embed of 2 files with progress callbacks, got stats=%+v progressCalls=%d", st2, progressCalls)
	}
	if st.EmbeddingPending("repo") {
		t.Fatalf("expected EmbeddingPending(repo)=false after Stage 2")
	}
	if st.NeedsEmbeddingBackfill() {
		t.Fatalf("expected NeedsEmbeddingBackfill()=false after Stage 2")
	}
	if _, err := st.Maintain(ctx, true, true); err != nil {
		t.Fatalf("Stage 2 Maintain failed: %v", err)
	}

	// Both hybrid and vector search must now succeed with real vector scoring.
	for _, mode := range []string{"hybrid", "vector"} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: "HybridVectorBackfill",
			Mode:  mode,
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("Stage 2 SearchCode(mode=%q) failed: %v", mode, err)
		}
		if resp.Mode != mode {
			t.Fatalf("Stage 2 SearchCode(mode=%q) mode=%q", mode, resp.Mode)
		}
		if len(resp.Hits) == 0 {
			t.Fatalf("Stage 2 SearchCode(mode=%q) returned 0 hits", mode)
		}
	}
}

func TestLegacyV1FingerprintMetadataUpgradeZeroReindex(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nfunc LegacyV1Upgrade() int { return 7 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "other.go"), []byte("package main\n\nfunc LegacyV1Other() int { return 9 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var embedCalls atomic.Int32
	newMockEmbedServer := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			embedCalls.Add(1)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			reqMap, err := jsoncodec.DecodeMap(body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			inputs, _ := reqMap["input"].([]any)
			data := make([]map[string]any, len(inputs))
			for i := range inputs {
				data[i] = map[string]any{"index": i, "embedding": []float32{0.5, 0.5, 0.5, 0.5}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = jsoncodec.NewEncoder(w).Encode(map[string]any{"data": data})
		}))
	}

	srv1 := newMockEmbedServer()
	defer srv1.Close()

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "db")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "openai_compat",
		Dimensions: 4,
		BaseURL:    srv1.URL + "/v1",
		Model:      "BAAI/bge-m3",
		Normalize:  true,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("initial SyncRepo: %v", err)
	}
	if embedCalls.Load() == 0 {
		_ = st.Close()
		t.Fatal("expected initial SyncRepo to invoke mock embedder")
	}

	// Simulate an existing corpus persisted under the legacy v1 fingerprint.
	legacyV1 := cfg.Embedding.LegacyV1Fingerprint(cfg.Embedding.BaseURL)
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		_ = st.Close()
		t.Fatalf("GetSyncState: ok=%v err=%v", ok, err)
	}
	rec.EmbedFingerprint = legacyV1
	if err := st.PutSyncState("repo", rec); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState(legacy v1): %v", err)
	}
	for _, name := range []string{"main.go", "other.go"} {
		rawMeta, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(name))
		if err != nil {
			_ = st.Close()
			t.Fatalf("GetJSON(%s): %v", name, err)
		}
		metaMap, err := jsoncodec.DecodeMap(rawMeta)
		if err != nil {
			_ = st.Close()
			t.Fatalf("DecodeMap(%s): %v", name, err)
		}
		metaMap["embed_fingerprint"] = legacyV1
		downgradedRaw, err := jsoncodec.Marshal(metaMap)
		if err != nil {
			_ = st.Close()
			t.Fatalf("Marshal(downgraded %s): %v", name, err)
		}
		if _, _, err := doccodec.UpdateJSON(st.RepoFilesMeta, []byte(name), downgradedRaw); err != nil {
			_ = st.Close()
			t.Fatalf("UpdateJSON(downgraded %s): %v", name, err)
		}
	}

	// Incremental SyncRepoPaths of only one file on the compatible endpoint must
	// promote to a one-time metadata reconciliation so BOTH files upgrade to v2
	// with FilesIndexed == 0, ChunksWritten == 0, and zero embedder HTTP calls.
	embedCalls.Store(0)
	stUpgrade, err := ingest.SyncRepoPaths(ctx, st, []string{"main.go"}, ingest.RepoSyncOptions{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("upgrade SyncRepoPaths: %v", err)
	}
	if stUpgrade.FilesIndexed != 0 || stUpgrade.ChunksWritten != 0 || stUpgrade.FilesUnchanged != 2 {
		_ = st.Close()
		t.Fatalf("expected 0 indexed / 0 chunks / 2 unchanged on compatible v1->v2 upgrade, got %+v", stUpgrade)
	}
	if embedCalls.Load() != 0 {
		_ = st.Close()
		t.Fatalf("expected 0 embedder calls on compatible v1->v2 upgrade, got %d", embedCalls.Load())
	}
	for _, name := range []string{"main.go", "other.go"} {
		rawMetaAfter, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(name))
		if err != nil {
			_ = st.Close()
			t.Fatalf("GetJSON(%s after upgrade): %v", name, err)
		}
		metaAfter, err := jsoncodec.DecodeMap(rawMetaAfter)
		if err != nil {
			_ = st.Close()
			t.Fatalf("DecodeMap(%s after upgrade): %v", name, err)
		}
		if gotFP, _ := metaAfter["embed_fingerprint"].(string); gotFP != cfg.Embedding.Fingerprint() {
			_ = st.Close()
			t.Fatalf("expected %s repo_files_meta upgraded to v2 %q, got %q", name, cfg.Embedding.Fingerprint(), gotFP)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close after upgrade: %v", err)
	}

	// Switching to a completely different endpoint (new port) must now also keep
	// 0 indexed files and 0 embedder calls because metadata was upgraded to v2.
	srv2 := newMockEmbedServer()
	defer srv2.Close()
	cfg2 := cfg
	cfg2.Embedding.BaseURL = srv2.URL + "/v1"
	st2, err := store.Open(cfg2, false)
	if err != nil {
		t.Fatalf("store.Open(cfg2): %v", err)
	}
	defer st2.Close()

	embedCalls.Store(0)
	stMoved, err := ingest.SyncRepo(ctx, st2, ingest.RepoSyncOptions{})
	if err != nil {
		t.Fatalf("SyncRepo after second endpoint move: %v", err)
	}
	if stMoved.FilesIndexed != 0 || stMoved.ChunksWritten != 0 || stMoved.FilesUnchanged != 2 {
		t.Fatalf("expected 0 indexed / 0 chunks / 2 unchanged after second endpoint move, got %+v", stMoved)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("expected 0 embedder calls after second endpoint move, got %d", embedCalls.Load())
	}
}
