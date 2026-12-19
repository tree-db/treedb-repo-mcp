package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func cloneTestWriteFile(t *testing.T, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func cloneTestMakeLongFunc(name, marker string) string {
	return fmt.Sprintf(`func %s(raw string) string {
	// %s
	s := raw
	if len(s) == 0 {
		return ""
	}
	out := s + "-norm"
	return out
}
`, name, marker)
}

func TestReviewContext_DetectsSemanticCloneHelper(t *testing.T) {
	const queryPrefix = "clone-query: "

	var (
		mu          sync.Mutex
		queryInputs []string
		failQueries atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		isQueryBatch := false
		for _, text := range req.Input {
			if strings.HasPrefix(text, queryPrefix) {
				isQueryBatch = true
				break
			}
		}
		if isQueryBatch && failQueries.Load() {
			http.Error(w, "embedder busy", http.StatusServiceUnavailable)
			return
		}
		data := make([]map[string]any, len(req.Input))
		mu.Lock()
		for i, text := range req.Input {
			var vec []float32
			if strings.HasPrefix(text, queryPrefix) {
				queryInputs = append(queryInputs, text)
				switch {
				case strings.Contains(text, "CanonicalizeSlug"):
					// cosine similarity vs [1,0,0,0] = 0.95 >= 0.88
					vec = []float32{0.95, float32(math.Sqrt(1.0 - 0.95*0.95)), 0, 0}
				case strings.Contains(text, "BelowThresholdHelper"):
					// cosine similarity vs [1,0,0,0] = 0.80 < 0.88, vs [0,1,0,0] = 0.60 < 0.88
					vec = []float32{0.80, 0.60, 0, 0}
				case strings.Contains(text, "CapHelper"):
					vec = []float32{0.95, float32(math.Sqrt(1.0 - 0.95*0.95)), 0, 0}
				default:
					// ShortClone and TestCloneIgnored must never be queried; if they were,
					// this vector would match NormalizeSlug with score 1.0.
					vec = []float32{1, 0, 0, 0}
				}
			} else {
				switch {
				case strings.Contains(text, "NormalizeSlug"), strings.Contains(text, "TouchedOther"):
					vec = []float32{1, 0, 0, 0}
				default:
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

	resetQueries := func() {
		mu.Lock()
		queryInputs = nil
		mu.Unlock()
	}
	snapshotQueries := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(queryInputs))
		copy(out, queryInputs)
		return out
	}

	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCommit(t, repoDir, "init", "-b", "main")

	// Commit 1: base indexed commit.
	cloneTestWriteFile(t, repoDir, "existing_util.go", "package demo\n\n"+cloneTestMakeLongFunc("NormalizeSlug", "existing slug normalizer"))
	cloneTestWriteFile(t, repoDir, "touched_other.go", "package demo\n\n"+cloneTestMakeLongFunc("TouchedOther", "file modified in PR"))
	cloneTestWriteFile(t, repoDir, "unrelated.go", "package demo\n\n"+cloneTestMakeLongFunc("UnrelatedBase", "orthogonal helper"))
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	// Open vector-enabled store and index baseSHA.
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data-vec")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:    "openai_compat",
		BaseURL:     srv.URL + "/v1",
		Model:       "clone-test-model-" + t.Name(),
		Dimensions:  4,
		QueryPrefix: queryPrefix,
		VectorMode:  config.VectorModeExact,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if !st.HasEmbedder() {
		t.Fatal("expected vector store to have embedder")
	}
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	// Commit 2: PR adds:
	// - CanonicalizeSlug (9 lines, cosine 0.95 -> HIT against existing_util.go)
	// - BelowThresholdHelper (9 lines, cosine 0.80 -> SILENT)
	// - ShortClone (5 lines -> SILENT, not queried)
	// - TestCloneIgnored in *_test.go (9 lines -> SILENT, not queried)
	// - Modifies touched_other.go (same vector [1,0,0,0], inside changed_files -> EXCLUDED)
	runGitCommit(t, repoDir, "checkout", "-b", "feat/add-helpers")
	cloneTestWriteFile(t, repoDir, "touched_other.go", "package demo\n\n"+cloneTestMakeLongFunc("TouchedOther", "file modified in PR v2"))
	cloneTestWriteFile(t, repoDir, "new_helpers.go", "package demo\n\n"+
		cloneTestMakeLongFunc("CanonicalizeSlug", "duplicate slug normalizer")+"\n"+
		cloneTestMakeLongFunc("BelowThresholdHelper", "below similarity threshold")+"\n"+
		`func ShortClone(raw string) string {
	// too short to check
	s := raw
	return s
}
`)
	cloneTestWriteFile(t, repoDir, "new_helpers_test.go", "package demo\n\n"+cloneTestMakeLongFunc("TestCloneIgnored", "test helper ignored"))
	runGitCommit(t, repoDir, "add", ".")
	runGitCommit(t, repoDir, "commit", "-m", "add helpers")
	headSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

	eng := search.NewEngine(st)

	t.Run("emits_clone_filters_below_threshold_changed_short_and_test", func(t *testing.T) {
		resetQueries()
		resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
			BaseRef: baseSHA,
			Ref:     headSHA,
		})
		if err != nil {
			t.Fatalf("ReviewContext: %v", err)
		}

		queries := snapshotQueries()
		if len(queries) != 2 {
			t.Fatalf("expected exactly 2 eligible query embeddings (CanonicalizeSlug, BelowThresholdHelper), got %d: %v", len(queries), queries)
		}
		for _, q := range queries {
			if strings.Contains(q, "ShortClone") || strings.Contains(q, "TestCloneIgnored") {
				t.Fatalf("unexpected query embedding for filtered symbol: %q", q)
			}
		}

		if len(resp.PotentialClones) != 1 {
			t.Fatalf("expected 1 PotentialClones hit, got %d: %+v", len(resp.PotentialClones), resp.PotentialClones)
		}
		hit := resp.PotentialClones[0]
		if hit.AddedSymbol != "CanonicalizeSlug" {
			t.Fatalf("AddedSymbol = %q, want CanonicalizeSlug", hit.AddedSymbol)
		}
		if hit.AddedPath != "new_helpers.go" {
			t.Fatalf("AddedPath = %q, want new_helpers.go", hit.AddedPath)
		}
		if hit.AddedStartLine <= 0 || hit.AddedEndLine-hit.AddedStartLine+1 < 8 {
			t.Fatalf("unexpected AddedStartLine..AddedEndLine: %d..%d", hit.AddedStartLine, hit.AddedEndLine)
		}
		if hit.MatchPath != "existing_util.go" {
			t.Fatalf("MatchPath = %q, want existing_util.go (touched_other.go must be excluded)", hit.MatchPath)
		}
		if hit.MatchStartLine <= 0 || hit.MatchEndLine < hit.MatchStartLine {
			t.Fatalf("unexpected MatchStartLine..MatchEndLine: %d..%d", hit.MatchStartLine, hit.MatchEndLine)
		}
		if hit.Score < 0.88 || math.Abs(hit.Score-0.95) > 0.02 {
			t.Fatalf("Score = %f, want ~0.95 (>= 0.88)", hit.Score)
		}
		if hit.MatchSnippet == "" {
			t.Fatalf("expected non-empty MatchSnippet in %+v", hit)
		}
	})

	t.Run("caps_queries_at_five", func(t *testing.T) {
		runGitCommit(t, repoDir, "checkout", "-b", "feat/many-helpers", baseSHA)
		var sb strings.Builder
		sb.WriteString("package demo\n\n")
		for i := 1; i <= 7; i++ {
			sb.WriteString(cloneTestMakeLongFunc(fmt.Sprintf("CapHelper%d", i), fmt.Sprintf("cap helper %d", i)))
			sb.WriteString("\n")
		}
		cloneTestWriteFile(t, repoDir, "many_helpers.go", sb.String())
		runGitCommit(t, repoDir, "add", ".")
		runGitCommit(t, repoDir, "commit", "-m", "add 7 helpers")
		capSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		resetQueries()
		resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
			BaseRef: baseSHA,
			Ref:     capSHA,
		})
		if err != nil {
			t.Fatalf("ReviewContext(cap): %v", err)
		}
		queries := snapshotQueries()
		if len(queries) != 5 {
			t.Fatalf("expected query cap of 5, got %d: %v", len(queries), queries)
		}
		if len(resp.PotentialClones) == 0 {
			t.Fatalf("expected PotentialClones hits for capped helpers")
		}
		for _, h := range resp.PotentialClones {
			if h.MatchPath != "existing_util.go" && h.MatchPath != "touched_other.go" {
				t.Fatalf("unexpected MatchPath %q", h.MatchPath)
			}
			if h.Score < 0.88 {
				t.Fatalf("expected Score >= 0.88, got %f", h.Score)
			}
		}
	})

	t.Run("fails_open_when_embedder_unavailable", func(t *testing.T) {
		runGitCommit(t, repoDir, "checkout", "-b", "feat/fail-open", baseSHA)
		cloneTestWriteFile(t, repoDir, "fail_open.go", "package demo\n\n"+cloneTestMakeLongFunc("UncachedFailOpenHelper", "fresh helper not in query cache"))
		runGitCommit(t, repoDir, "add", ".")
		runGitCommit(t, repoDir, "commit", "-m", "add uncached helper")
		failSHA := runGitCommit(t, repoDir, "rev-parse", "HEAD")

		failQueries.Store(true)
		defer failQueries.Store(false)
		resetQueries()
		resp, err := eng.ReviewContext(context.Background(), search.ReviewContextOptions{
			BaseRef: baseSHA,
			Ref:     failSHA,
		})
		if err != nil {
			t.Fatalf("expected fail-open ReviewContext, got error: %v", err)
		}
		if len(resp.PotentialClones) != 0 {
			t.Fatalf("expected empty PotentialClones when embedder fails, got %+v", resp.PotentialClones)
		}
	})

	t.Run("silent_when_has_embedder_is_false", func(t *testing.T) {
		lexCfg, err := config.DefaultConfig(repoDir)
		if err != nil {
			t.Fatal(err)
		}
		lexCfg.DataDir = filepath.Join(tmp, "data-lex")
		lexCfg.DisableGitHub = true
		lexCfg.Embedding.Provider = ""
		lexStore, err := store.Open(lexCfg, false)
		if err != nil {
			t.Fatal(err)
		}
		defer lexStore.Close()
		if lexStore.HasEmbedder() {
			t.Fatal("expected lexical-only store to have HasEmbedder() == false")
		}
		runGitCommit(t, repoDir, "checkout", baseSHA)
		if _, err := ingest.SyncRepo(context.Background(), lexStore, ingest.RepoSyncOptions{}); err != nil {
			t.Fatalf("SyncRepo(lex): %v", err)
		}

		resetQueries()
		lexEng := search.NewEngine(lexStore)
		resp, err := lexEng.ReviewContext(context.Background(), search.ReviewContextOptions{
			BaseRef: baseSHA,
			Ref:     headSHA,
		})
		if err != nil {
			t.Fatalf("ReviewContext(lex): %v", err)
		}
		if len(resp.PotentialClones) != 0 {
			t.Fatalf("expected empty PotentialClones for lexical-only repo, got %+v", resp.PotentialClones)
		}
		if got := snapshotQueries(); len(got) != 0 {
			t.Fatalf("expected zero embedder calls for lexical-only repo, got %v", got)
		}
	})
}
