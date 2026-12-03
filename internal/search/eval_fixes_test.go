package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	treedb "github.com/snissn/gomap/TreeDB"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/ingest"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func TestDecimalLiteralQueryDoesNotFailCandidateBudget(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-decimal")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	// Insert 1200 chunks containing high-DF token "0" (via decimal numbers) and one target
	// chunk at the end containing "0.497092635". On unfixed code, SearchCode(Explain:true)
	// uses CandidateLimit=1024 and crashes with "exceeded bounded candidate generation".
	const totalDocs = 1200
	ids := make([][]byte, 0, totalDocs+1)
	docs := make([][]byte, 0, totalDocs+1)
	for i := 0; i < totalDocs; i++ {
		p := fmt.Sprintf("docs/sample_%04d.md", i)
		id := p + "#0"
		// Decreasing document length with ordinal causes BM25F score for "0" to rise
		// monotonically across blocks, defeating WAND block-max pruning before reaching
		// the rare token "497092635" at the tail.
		padWords := (totalDocs - i) / 4
		body := fmt.Sprintf("Measured ratio 0.%06d in run %d.%s", i+100, i, strings.Repeat(" filler", padWords))
		raw, err := json.Marshal(map[string]any{
			"id":            id,
			"path":          p,
			"title":         fmt.Sprintf("Sample %04d", i),
			"heading":       fmt.Sprintf("# Sample %04d", i),
			"body":          body,
			"chunk_parent":  p,
			"chunk_ordinal": 0,
			"chunk_kind":    "chunk",
			"meta": map[string]any{
				"top_dir":     "docs",
				"sub_dir":     "docs",
				"ext":         "md",
				"lang":        "markdown",
				"start_line":  1,
				"end_line":    3,
				"chunk_count": 1,
				"updated_at":  int64(1700000000 + i),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, []byte(id))
		docs = append(docs, raw)
	}
	targetID := "docs/zzz_target.md#0"
	targetRaw, err := json.Marshal(map[string]any{
		"id":            targetID,
		"path":          "docs/zzz_target.md",
		"title":         "Target Constant",
		"heading":       "# Target Constant",
		"body":          "Observed threshold is 0.497092635 bits per trial.",
		"chunk_parent":  "docs/zzz_target.md",
		"chunk_ordinal": 0,
		"chunk_kind":    "chunk",
		"meta": map[string]any{
			"top_dir":     "docs",
			"sub_dir":     "docs",
			"ext":         "md",
			"lang":        "markdown",
			"start_line":  1,
			"end_line":    3,
			"chunk_count": 1,
			"updated_at":  int64(1700009999),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids = append(ids, []byte(targetID))
	docs = append(docs, targetRaw)

	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
		t.Fatalf("InsertBatch: %v", err)
	}

	eng := search.NewEngine(st)
	for _, explain := range []bool{true, false} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:    "0.497092635",
			Mode:     "lexical",
			Operator: "or",
			TopK:     10,
			Explain:  explain,
		})
		if err != nil {
			t.Fatalf("SearchCode(0.497092635, explain=%v) failed: %v", explain, err)
		}
		if len(resp.Hits) == 0 || resp.Hits[0].Path != "docs/zzz_target.md" {
			t.Fatalf("explain=%v: expected docs/zzz_target.md as top hit for 0.497092635, got %+v", explain, resp.Hits)
		}
	}
}

func TestHitChunkOrdinalZeroSerialized(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "single.md"), []byte("# Single Chunk\n\nUnique token alpha_ordinal_zero_check.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-ord-zero")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	eng := search.NewEngine(st)
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "alpha_ordinal_zero_check",
		Mode:  "lexical",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode: %v", err)
	}
	if len(resp.Hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(resp.Hits))
	}
	raw, err := json.Marshal(resp.Hits[0])
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	v, ok := decoded["chunk_ordinal"]
	if !ok {
		t.Fatalf("expected chunk_ordinal key to be present for chunk 0, got JSON: %s", string(raw))
	}
	if v != float64(0) {
		t.Fatalf("expected chunk_ordinal == 0, got %#v", v)
	}
}

// openLegacyNoOnlineDeltaStore pre-creates repo_chunks, gh_items, and gh_comments
// with legacy JSON + OnlineDeltaMaxVectors=0 so fallback-to-lexical tests can
// deterministically trigger column_graph_rebuild_needed on a 1-doc mutation.
func openLegacyNoOnlineDeltaStore(t *testing.T, cfg config.Config) *store.Store {
	t.Helper()
	dbDir := cfg.DBDir()
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatalf("mkdir db dir: %v", err)
	}
	opts := treedb.OptionsForSemantic(treedb.ProfileCommandWALDurable, dbDir)
	opts.IndexOuterLeavesInValueLog = true
	opts.ValueLog.PointerThreshold = 512
	opts.BackgroundCheckpointInterval = -1
	opts.BackgroundCheckpointIdleDuration = -1
	opts.BackgroundIndexVacuumInterval = -1
	opts.ValueLog.Generational.Policy = treedb.ValueLogGenerationOff
	backend, closeDB, err := treedb.OpenBackendWithCachedLeafLog(opts)
	if err != nil {
		t.Fatalf("open legacy backend: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	dims := cfg.Embedding.Dimensions
	colStore := func() *collections.ColumnStoreConfig {
		return &collections.ColumnStoreConfig{
			Enabled:                 true,
			RetainedPayload:         collections.ColumnRetainedPayloadNonColumn,
			RetainedPayloadEncoding: collections.ColumnRetainedPayloadEncodingJSON,
			Columns: []collections.ColumnStoreColumn{{
				Name:       "embedding",
				Path:       "embedding",
				Owner:      collections.TypedStorageOwnerColumnPart,
				ValueType:  collections.ColumnStoreValueFloat32Vector,
				VectorDims: dims,
			}},
		}
	}
	vecIndexes := func() []collections.VectorIndexDefinition {
		return []collections.VectorIndexDefinition{{
			Name:                  store.VectorIndexName,
			Field:                 "embedding",
			Dimensions:            dims,
			Metric:                collections.VectorMetricCosine,
			Strategy:              collections.VectorIndexStrategyColumnGraph,
			M:                     24,
			EfConstruction:        200,
			OnlineDeltaMaxVectors: 1, // Tiny delta cap so a 2-doc mutation overflows into rebuild-needed.
			QuantizedIndexes: []collections.QuantizedVectorIndexDefinition{{
				Name:    store.VectorQuantizedIndexName,
				Codec:   collections.QuantizedVectorCodecScalarU8,
				Version: 1,
				ScalarU8Calibration: &collections.ScalarU8CalibrationConfig{
					Mode:     collections.ScalarU8CalibrationModePerGranuleAlpha,
					Grouping: collections.ScalarU8CalibrationGroupingStorageLayoutGranule,
					AlphaPolicy: collections.ScalarU8AlphaPolicy{
						Name:        collections.ScalarU8AlphaPolicyAbsQuantile,
						QuantilePPM: collections.ScalarU8AlphaPolicyAbsQuantilePPM999,
					},
				},
			}},
		}}
	}
	legacyMetas := []*collections.CollectionMeta{
		{
			Name: store.ColRepoChunks,
			Options: collections.CollectionOptions{
				DocumentFormat: collections.DocumentFormatJSON,
				ColumnStore:    colStore(),
			},
			Indexes: []collections.IndexDefinition{
				{Name: "top_dir", Field: "meta.top_dir", ValueType: collections.IndexValueString},
				{Name: "sub_dir", Field: "meta.sub_dir", ValueType: collections.IndexValueString},
				{Name: "ext", Field: "meta.ext", ValueType: collections.IndexValueString},
				{Name: "lang", Field: "meta.lang", ValueType: collections.IndexValueString},
				{Name: "path", Field: "path", ValueType: collections.IndexValueString},
				{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
				{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name:            store.TextIndexName,
				Version:         collections.TextIndexVersionV2,
				Analyzer:        store.TextAnalyzer,
				AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions:  true,
				Fields: []collections.TextIndexField{
					{Field: "title", Weight: 3.0},
					{Field: "heading", Weight: 2.5},
					{Field: "path", Weight: 2.0},
					{Field: "body", Weight: 1.0},
				},
			}},
			VectorIndexes: vecIndexes(),
		},
		{
			Name: store.ColGHItems,
			Options: collections.CollectionOptions{
				DocumentFormat:          collections.DocumentFormatJSON,
				AllowArrayValuesInIndex: true,
				ColumnStore:             colStore(),
			},
			Indexes: []collections.IndexDefinition{
				{Name: "kind", Field: "meta.kind", ValueType: collections.IndexValueString},
				{Name: "number", Field: "meta.number", ValueType: collections.IndexValueInt64},
				{Name: "state", Field: "meta.state", ValueType: collections.IndexValueString},
				{Name: "author", Field: "meta.author", ValueType: collections.IndexValueString},
				{Name: "is_bot", Field: "meta.is_bot", ValueType: collections.IndexValueBool},
				{Name: "labels", Field: "meta.labels", ValueType: collections.IndexValueString},
				{Name: "created_at", Field: "meta.created_at", ValueType: collections.IndexValueInt64},
				{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
				{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name:            store.TextIndexName,
				Version:         collections.TextIndexVersionV2,
				Analyzer:        store.TextAnalyzer,
				AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions:  true,
				Fields: []collections.TextIndexField{
					{Field: "title", Weight: 3.5},
					{Field: "labels_text", Weight: 2.0},
					{Field: "files_changed", Weight: 1.5},
					{Field: "body", Weight: 1.0},
				},
			}},
			VectorIndexes: vecIndexes(),
		},
		{
			Name: store.ColGHComments,
			Options: collections.CollectionOptions{
				DocumentFormat: collections.DocumentFormatJSON,
				ColumnStore:    colStore(),
			},
			Indexes: []collections.IndexDefinition{
				{Name: "parent_kind", Field: "meta.parent_kind", ValueType: collections.IndexValueString},
				{Name: "parent_number", Field: "meta.parent_number", ValueType: collections.IndexValueInt64},
				{Name: "comment_kind", Field: "meta.comment_kind", ValueType: collections.IndexValueString},
				{Name: "author", Field: "meta.author", ValueType: collections.IndexValueString},
				{Name: "is_bot", Field: "meta.is_bot", ValueType: collections.IndexValueBool},
				{Name: "created_at", Field: "meta.created_at", ValueType: collections.IndexValueInt64},
				{Name: "updated_at", Field: "meta.updated_at", ValueType: collections.IndexValueInt64},
				{Name: "chunk_parent", Field: "chunk_parent", ValueType: collections.IndexValueString},
			},
			TextIndexes: []collections.TextIndexDefinition{{
				Name:            store.TextIndexName,
				Version:         collections.TextIndexVersionV2,
				Analyzer:        store.TextAnalyzer,
				AnalyzerOptions: store.TextAnalyzerOptions(),
				StorePositions:  true,
				Fields: []collections.TextIndexField{
					{Field: "parent_title", Weight: 1.5},
					{Field: "review_path", Weight: 1.5},
					{Field: "body", Weight: 1.0},
				},
			}},
			VectorIndexes: vecIndexes(),
		},
	}
	for _, m := range legacyMetas {
		if _, err := mgr.CreateCollection(m); err != nil {
			_ = mgr.Close()
			_ = closeDB()
			t.Fatalf("create legacy %s: %v", m.Name, err)
		}
	}
	if err := mgr.Close(); err != nil {
		_ = closeDB()
		t.Fatalf("close legacy mgr: %v", err)
	}
	if err := closeDB(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("reopen legacy store: %v", err)
	}
	return st
}

func TestHybridFallbackOnColumnGraphRebuildNeeded(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "doc.md"), []byte("# Waveguide\n\nChiral phonon waveguide dispersion analysis.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-rebuild-fallback")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}

	st := openLegacyNoOnlineDeltaStore(t, cfg)
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Mutate RepoChunks directly with 2 docs (overflowing OnlineDeltaMaxVectors=1)
	// without rebuilding the vector graph so it enters the rebuild-needed window.
	vecs, err := st.EmbedTexts(ctx, [][]byte{
		[]byte("direct stale mutation for rebuild window 1"),
		[]byte("direct stale mutation for rebuild window 2"),
	})
	if err != nil {
		t.Fatal(err)
	}
	rawDoc1, err := json.Marshal(map[string]any{
		"id":            "stale1.md#0",
		"path":          "stale1.md",
		"title":         "Stale 1",
		"heading":       "",
		"body":          "direct stale mutation for rebuild window 1",
		"chunk_parent":  "stale1.md",
		"chunk_ordinal": 0,
		"meta":          map[string]any{"chunk_count": 1, "updated_at": 1700000000},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawDoc2, err := json.Marshal(map[string]any{
		"id":            "stale2.md#0",
		"path":          "stale2.md",
		"title":         "Stale 2",
		"heading":       "",
		"body":          "direct stale mutation for rebuild window 2",
		"chunk_parent":  "stale2.md",
		"chunk_ordinal": 0,
		"meta":          map[string]any{"chunk_count": 1, "updated_at": 1700000001},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertBatchWithVectors(st.RepoChunks, [][]byte{[]byte("stale1.md#0"), []byte("stale2.md#0")}, [][]byte{rawDoc1, rawDoc2}, vecs); err != nil {
		t.Fatalf("InsertBatchWithVectors: %v", err)
	}

	eng := search.NewEngine(st)
	// Hybrid mode must gracefully fall back to lexical with note.
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "chiral phonon waveguide",
		Mode:  "hybrid",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("expected hybrid fallback to lexical during rebuild window, got error: %v", err)
	}
	if len(resp.Hits) == 0 || resp.Hits[0].Path != "doc.md" {
		t.Fatalf("expected doc.md via lexical fallback, got %+v", resp.Hits)
	}
	if !slices.Contains(resp.Notes, "vector_index_rebuilding_fallback_to_lexical") {
		t.Fatalf("expected vector_index_rebuilding_fallback_to_lexical note, got %v", resp.Notes)
	}

	// Pure vector mode must still return an explicit error.
	if _, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "chiral phonon waveguide",
		Mode:  "vector",
		TopK:  5,
	}); err == nil {
		t.Fatalf("expected vector mode to return explicit error during rebuild window")
	}

	// SearchUnified must also propagate the deduplicated fallback note from SearchCode.
	uResp, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query:   "chiral phonon waveguide",
		Sources: []string{"repo"},
		Mode:    "hybrid",
		TopK:    5,
	})
	if err != nil {
		t.Fatalf("SearchUnified hybrid fallback failed: %v", err)
	}
	if !slices.Contains(uResp.Notes, "vector_index_rebuilding_fallback_to_lexical") {
		t.Fatalf("expected SearchUnified to propagate fallback note, got %v", uResp.Notes)
	}
}

func TestSearchUnifiedPropagatesNotes(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "alpha.md"), []byte("# Alpha\n\nTorsion coupling constant alpha_unified_note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-notes-prop")
	cfg.GitHubRepo = "snissn/test-notes"
	cfg.DisableGitHub = false
	cfg.Embedding = config.EmbeddingConfig{
		Provider:   "hashing",
		Dimensions: 32,
	}

	st := openLegacyNoOnlineDeltaStore(t, cfg)
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	ghItem := ingest.GitHubItem{
		Kind:      "issue",
		Number:    11,
		Title:     "Torsion coupling note",
		Body:      "Inspect alpha_unified_note across issues.",
		State:     "open",
		Author:    "alice",
		URL:       "https://github.com/snissn/test-notes/issues/11",
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
		Comments: []ingest.GitHubComment{{
			ID:          "IC_11",
			CommentKind: "issue_comment",
			Author:      "bob",
			Body:        "Comment mentioning alpha_unified_note.",
			URL:         "https://github.com/snissn/test-notes/issues/11#ic11",
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		}},
	}
	if err := ingest.AppendGitHubCache(cfg.GitHubCacheDir(), []ingest.GitHubItem{ghItem}); err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncGitHub(ctx, st, nil, true); err != nil {
		t.Fatal(err)
	}

	// Put BOTH RepoChunks and GHItems into delta-overflow rebuild-needed window (OnlineDeltaMaxVectors=1).
	vecs, err := st.EmbedTexts(ctx, [][]byte{[]byte("trigger rebuild 1"), []byte("trigger rebuild 2")})
	if err != nil {
		t.Fatal(err)
	}
	staleRepoDoc1, _ := json.Marshal(map[string]any{
		"id": "stale_r1.md#0", "path": "stale_r1.md", "title": "Stale 1", "body": "trigger rebuild 1",
		"chunk_parent": "stale_r1.md", "chunk_ordinal": 0, "meta": map[string]any{"chunk_count": 1},
	})
	staleRepoDoc2, _ := json.Marshal(map[string]any{
		"id": "stale_r2.md#0", "path": "stale_r2.md", "title": "Stale 2", "body": "trigger rebuild 2",
		"chunk_parent": "stale_r2.md", "chunk_ordinal": 0, "meta": map[string]any{"chunk_count": 1},
	})
	if err := st.InsertBatchWithVectors(st.RepoChunks, [][]byte{[]byte("stale_r1.md#0"), []byte("stale_r2.md#0")}, [][]byte{staleRepoDoc1, staleRepoDoc2}, vecs); err != nil {
		t.Fatal(err)
	}
	staleGHDoc1, _ := json.Marshal(map[string]any{
		"id": "issue:998#0", "kind": "issue", "number": 998, "title": "Stale GH 1", "body": "trigger rebuild 1",
		"chunk_parent": "issue:998", "chunk_ordinal": 0, "meta": map[string]any{"kind": "issue", "number": int64(998), "chunk_count": 1},
	})
	staleGHDoc2, _ := json.Marshal(map[string]any{
		"id": "issue:999#0", "kind": "issue", "number": 999, "title": "Stale GH 2", "body": "trigger rebuild 2",
		"chunk_parent": "issue:999", "chunk_ordinal": 0, "meta": map[string]any{"kind": "issue", "number": int64(999), "chunk_count": 1},
	})
	if err := st.InsertBatchWithVectors(st.GHItems, [][]byte{[]byte("issue:998#0"), []byte("issue:999#0")}, [][]byte{staleGHDoc1, staleGHDoc2}, vecs); err != nil {
		t.Fatal(err)
	}

	eng := search.NewEngine(st)
	ghResp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
		Query: "alpha_unified_note",
		Scope: "all",
		Mode:  "hybrid",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchGitHub hybrid fallback failed: %v", err)
	}
	if !slices.Contains(ghResp.Notes, "vector_index_rebuilding_fallback_to_lexical") {
		t.Fatalf("SearchGitHub did not propagate fallback note: %v", ghResp.Notes)
	}
	if len(ghResp.Hits) == 0 {
		t.Fatalf("SearchGitHub expected lexical fallback hits")
	}
	// Verify chunk_ordinal == 0 serialized on GitHub hits too.
	ghRaw, _ := json.Marshal(ghResp.Hits[0])
	if !strings.Contains(string(ghRaw), `"chunk_ordinal":0`) {
		t.Fatalf("expected chunk_ordinal:0 on GitHub hit JSON, got %s", string(ghRaw))
	}

	uResp, err := eng.SearchUnified(ctx, search.UnifiedOptions{
		Query: "alpha_unified_note",
		Mode:  "hybrid",
		TopK:  10,
	})
	if err != nil {
		t.Fatalf("SearchUnified hybrid fallback failed: %v", err)
	}
	count := 0
	for _, n := range uResp.Notes {
		if n == "vector_index_rebuilding_fallback_to_lexical" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected deduplicated fallback note once in SearchUnified, got notes=%v", uResp.Notes)
	}
}

func TestWeightedRRFAndQueryPrefix(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var queryInputs []string
	var docInputs []string

	// Deterministic mock embedder:
	// - "bj_verify.py" (exact lexical match) gets orthogonal vector [0, 1, 0, 0]
	// - "semantic_other.md" (no lexical match) gets query-aligned vector [1, 0, 0, 0]
	// - Query gets [1, 0, 0, 0]
	// Under equal RRF (1.0 vs 1.0), both rank-1 hits would tie at 1/61 and alphabetical ID
	// ("docs/..." vs "scripts/...") would decide. Under Weighted RRF (1.02 text vs 1.0 vector),
	// exact lexical rank-1 (1.02/61) MUST strictly beat vector-only rank-1 (1.0/61)!
	const wantPrefix = "Represent this sentence for searching relevant passages: "
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(req.Input))
		mu.Lock()
		for i, text := range req.Input {
			var vec []float32
			if strings.HasPrefix(text, wantPrefix) {
				queryInputs = append(queryInputs, text)
				vec = []float32{1, 0, 0, 0}
			} else {
				docInputs = append(docInputs, text)
				if strings.Contains(text, "semantic_only_neighbor") {
					vec = []float32{1, 0, 0, 0}
				} else {
					vec = []float32{0, 1, 0, 0}
				}
			}
			data[i] = map[string]any{"index": i, "embedding": vec}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	repoDir := t.TempDir()
	// Give the vector-only file a lexicographically EARLIER path ("a_semantic.md" < "z_bj_verify.py")
	// so ONLY Weighted RRF (1.02 > 1.0) can rank z_bj_verify.py #1!
	if err := os.WriteFile(filepath.Join(repoDir, "a_semantic.md"), []byte("# Semantic Neighbor\n\nsemantic_only_neighbor prose about abstract concepts.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "z_bj_verify.py"), []byte("def bj_verify_symbol():\n    return 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-weighted-rrf")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:    "openai_compat",
		Dimensions:  4,
		BaseURL:     srv.URL,
		Model:       "test-weighted-4d",
		Normalize:   true,
		QueryPrefix: wantPrefix,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatal(err)
	}

	// Verify corpus documents NEVER received the query prefix.
	mu.Lock()
	if len(docInputs) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 corpus doc embeddings, got %d", len(docInputs))
	}
	for _, s := range docInputs {
		if strings.HasPrefix(s, wantPrefix) {
			mu.Unlock()
			t.Fatalf("corpus document unexpectedly received QueryPrefix: %q", s)
		}
	}
	mu.Unlock()

	eng := search.NewEngine(st)
	resp, err := eng.SearchCode(ctx, search.CodeOptions{
		Query: "bj_verify_symbol",
		Mode:  "hybrid",
		TopK:  5,
	})
	if err != nil {
		t.Fatalf("SearchCode(hybrid): %v", err)
	}

	// Verify query DID receive QueryPrefix.
	mu.Lock()
	gotQueries := append([]string(nil), queryInputs...)
	mu.Unlock()
	if len(gotQueries) != 1 || gotQueries[0] != wantPrefix+"bj_verify_symbol" {
		t.Fatalf("expected query embed input %q, got %#v", wantPrefix+"bj_verify_symbol", gotQueries)
	}

	if len(resp.Hits) < 2 {
		t.Fatalf("expected >=2 hybrid hits, got %+v", resp.Hits)
	}
	if resp.Hits[0].Path != "z_bj_verify.py" {
		t.Fatalf("expected weighted RRF (1.02 text vs 1.0 vector) to rank exact lexical hit z_bj_verify.py #1 over vector-only a_semantic.md, got: %+v", resp.Hits)
	}
	// Verify weighted RRF scores explicitly: 1.02/61 + 1.0/62 (or 1.02/61) vs 1.0/61.
	if resp.Hits[0].Score <= resp.Hits[1].Score {
		t.Fatalf("expected top hit score > second hit score, got %v <= %v", resp.Hits[0].Score, resp.Hits[1].Score)
	}

	// Also verify PhraseSearch chunk_ordinal == 0 serialization.
	pResp, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase: "abstract concepts",
		TopK:   5,
	})
	if err != nil || len(pResp.Hits) != 1 {
		t.Fatalf("PhraseSearch failed: resp=%+v err=%v", pResp, err)
	}
	pRaw, _ := json.Marshal(pResp.Hits[0])
	if !strings.Contains(string(pRaw), `"chunk_ordinal":0`) {
		t.Fatalf("expected chunk_ordinal:0 on PhraseSearch hit JSON, got %s", string(pRaw))
	}
}

func TestSearchTextBudgetRetryFlow(t *testing.T) {
	// Exercise both OR->AND retry AND AND-zero->single-digit-filter OR retry directly
	// against a real TreeDB collection when CandidateLimit is exceeded.
	ctx := context.Background()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data-retry-flow")
	cfg.DisableGitHub = true

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Insert 4200 chunks containing "0" with monotonically decreasing length so
	// SearchCode(Explain:true) with CandidateLimit=4096 exceeds candidate budget on OR,
	// triggering OR->AND retry and (when a second query term is missing) single-digit filter!
	const totalDocs = 4200
	const batchSize = 500
	for base := 0; base < totalDocs; base += batchSize {
		end := min(base+batchSize, totalDocs)
		ids := make([][]byte, 0, end-base)
		docs := make([][]byte, 0, end-base)
		for i := base; i < end; i++ {
			p := fmt.Sprintf("docs/s_%04d.md", i)
			id := p + "#0"
			pad := (totalDocs - i) / 8
			raw, _ := json.Marshal(map[string]any{
				"id":            id,
				"path":          p,
				"title":         fmt.Sprintf("S %04d", i),
				"body":          fmt.Sprintf("val 0.%05d %s", i+1, strings.Repeat(" w", pad)),
				"chunk_parent":  p,
				"chunk_ordinal": 0,
				"chunk_kind":    "chunk",
				"meta":          map[string]any{"chunk_count": 1, "top_dir": "docs", "ext": "md", "lang": "markdown"},
			})
			ids = append(ids, []byte(id))
			docs = append(docs, raw)
		}
		if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
			t.Fatalf("InsertBatch %d..%d: %v", base, end, err)
		}
	}
	targetID := "docs/zzz_decimal_target.md#0"
	targetRaw, _ := json.Marshal(map[string]any{
		"id":            targetID,
		"path":          "docs/zzz_decimal_target.md",
		"title":         "Target",
		"body":          "Exact constant 0.497092635 recorded.",
		"chunk_parent":  "docs/zzz_decimal_target.md",
		"chunk_ordinal": 0,
		"chunk_kind":    "chunk",
		"meta":          map[string]any{"chunk_count": 1, "top_dir": "docs", "ext": "md", "lang": "markdown"},
	})
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte(targetID)}, [][]byte{targetRaw}); err != nil {
		t.Fatal(err)
	}

	eng := search.NewEngine(st)

	// 1. Query "0.497092635" hits CandidateLimit=4096 under OR -> retries with AND -> succeeds!
	respAND, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:    "0.497092635",
		Mode:     "lexical",
		Operator: "or",
		TopK:     5,
		Explain:  true,
	})
	if err != nil {
		t.Fatalf("SearchCode(0.497092635, explain=true) failed: %v", err)
	}
	if len(respAND.Hits) == 0 || respAND.Hits[0].Path != "docs/zzz_decimal_target.md" {
		t.Fatalf("expected target doc via OR->AND retry, got %+v", respAND.Hits)
	}
	if !slices.Contains(respAND.Notes, "lexical_or_budget_retried_with_and") {
		t.Fatalf("expected lexical_or_budget_retried_with_and note, got %v", respAND.Notes)
	}

	// 2. Query "0.497092635 nonexistent_suffix_term" hits OR budget -> AND returns 0 ->
	// filters single-digit "0" and retries OR on "497092635 nonexistent_suffix_term" -> succeeds!
	respFilt, err := eng.SearchCode(ctx, search.CodeOptions{
		Query:    "0.497092635 nonexistent_suffix_term",
		Mode:     "lexical",
		Operator: "or",
		TopK:     5,
		Explain:  true,
	})
	if err != nil {
		t.Fatalf("SearchCode(filtered single-digit retry) failed: %v", err)
	}
	if len(respFilt.Hits) == 0 || respFilt.Hits[0].Path != "docs/zzz_decimal_target.md" {
		t.Fatalf("expected target doc via single-digit filter retry, got %+v", respFilt.Hits)
	}
	if !slices.Contains(respFilt.Notes, "lexical_or_budget_retried_with_and") ||
		!slices.Contains(respFilt.Notes, "lexical_or_budget_filtered_single_digit_tokens") {
		t.Fatalf("expected both retry notes, got %v", respFilt.Notes)
	}

	// 3. Boolean query mode must NOT silently retry with AND when exceeding budget.
	_, boolErr := eng.SearchCode(ctx, search.CodeOptions{
		Query:     "0 OR 497092635",
		Mode:      "lexical",
		QueryMode: "boolean",
		Operator:  "or",
		TopK:      5,
		Explain:   true,
	})
	if boolErr == nil {
		t.Fatalf("expected boolean query exceeding candidate budget to fail closed without OR->AND rewrite")
	}
	if !strings.Contains(boolErr.Error(), "exceeded bounded candidate generation") {
		t.Fatalf("unexpected boolean error: %v", boolErr)
	}

	// Silence unused import warning if collections sentinel checked elsewhere.
	_ = collections.ErrTextIndexUnavailable
}
