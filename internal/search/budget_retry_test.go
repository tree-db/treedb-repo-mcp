package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func openBudgetTestStore(t *testing.T, withVectors bool) *store.Store {
	t.Helper()
	repoDir := t.TempDir()
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatalf("DefaultConfig: %v", err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.GitHubRepo = "acme/budget-test"
	if withVectors {
		cfg.Embedding = config.EmbeddingConfig{
			Provider:   "hashing",
			Dimensions: 8,
			Model:      "hashing-8d",
			Normalize:  true,
		}
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func insertUbiquitousChunks(t *testing.T, st *store.Store, count int, withVec bool) {
	t.Helper()
	ids := make([][]byte, count)
	docs := make([][]byte, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("pkg/file_%04d.go#0", i)
		ids[i] = []byte(id)
		// Decrease body length slightly as ordinal grows so later blocks have higher
		// BM25 scores and Block-Max WAND must evaluate across all 4,200 candidates.
		pad := strings.Repeat(" x", (count-i)/150)
		path := fmt.Sprintf("pkg/file_%04d.go", i)
		rec := map[string]any{
			"id":            id,
			"parent_id":     store.EncodeParentID(path),
			"path":          path,
			"top_dir":       "pkg",
			"ext":           "go",
			"lang":          "go",
			"title":         fmt.Sprintf("file_%04d.go", i),
			"heading":       "package pkg",
			"chunk_ordinal": 0,
			"chunk_count":   1,
			"start_line":    1,
			"end_line":      5,
			"body":          fmt.Sprintf("package pkg\n// ubiquitousword marker %d%s\nfunc F%04d() {}\n", i, pad, i),
		}
		if withVec {
			rec["embedding"] = []float32{1, 0, 0, 0, 0, 0, 0, 0}
		}
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal chunk %d: %v", i, err)
		}
		docs[i] = b
	}
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, docs); err != nil {
		t.Fatalf("InsertBatch(%d): %v", count, err)
	}
}

func TestSearchTextWithBudgetRetry_ExpandedStepUp(t *testing.T) {
	st := openBudgetTestStore(t, false)
	insertUbiquitousChunks(t, st, 200, false)

	for _, op := range []collections.TextSearchOperator{collections.TextSearchOperatorOR, collections.TextSearchOperatorAND} {
		t.Run("operator_"+string(op), func(t *testing.T) {
			resp, notes, err := searchTextWithBudgetRetry(st.RepoChunks, collections.TextSearchOptions{
				IndexName:          store.TextIndexName,
				Query:              "ubiquitousword marker",
				QueryMode:          collections.TextSearchQueryModeLiteral,
				Operator:           op,
				TopK:               3,
				CandidateLimit:     50, // intentionally below 200 to trigger candidate_limit_exceeded
				MaxPostingsScanned: 50,
				Explain:            true,
			})
			if err != nil {
				t.Fatalf("searchTextWithBudgetRetry(op=%s) failed: %v", op, err)
			}
			if len(resp.Results) != 3 {
				t.Fatalf("searchTextWithBudgetRetry(op=%s) results=%d want 3", op, len(resp.Results))
			}
			if resp.Explain == nil {
				t.Fatalf("searchTextWithBudgetRetry(op=%s) expected non-nil Explain", op)
			}
			if !slices.Contains(notes, "lexical_budget_retried_expanded") {
				t.Fatalf("searchTextWithBudgetRetry(op=%s) notes=%v want lexical_budget_retried_expanded", op, notes)
			}
		})
	}
}

func TestSearchHybridWithBudgetRetry_ExpandedStepUp(t *testing.T) {
	st := openBudgetTestStore(t, false)
	insertUbiquitousChunks(t, st, 200, false)

	resp, notes, err := searchHybridWithBudgetRetry(st.RepoChunks, collections.HybridSearchOptions{
		TopK:             3,
		ResultMode:       collections.HybridResultModeCompact,
		IncludeDocuments: false,
		Text: &collections.HybridTextQuery{
			IndexName:          store.TextIndexName,
			Query:              "ubiquitousword",
			QueryMode:          collections.TextSearchQueryModeLiteral,
			Operator:           collections.TextSearchOperatorOR,
			CandidateLimit:     16,
			MaxPostingsScanned: 10, // intentionally below CandidateLimit to trigger postings_scan_limit_exceeded
		},
	})
	if err != nil {
		t.Fatalf("searchHybridWithBudgetRetry failed: %v", err)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("results=%d want 3", len(resp.Results))
	}
	if !slices.Contains(notes, "lexical_budget_retried_expanded") {
		t.Fatalf("notes=%v want lexical_budget_retried_expanded", notes)
	}
}

func TestExecuteVectorOrHybridSearch_LexicalBudgetStepUp(t *testing.T) {
	ctx := context.Background()
	st := openBudgetTestStore(t, true)
	insertUbiquitousChunks(t, st, 200, true)
	if _, err := st.Maintain(ctx, true, false); err != nil {
		t.Fatalf("Maintain: %v", err)
	}

	hResp, notes, err := executeVectorOrHybridSearch(ctx, vectorHybridRequest{
		col:                st.RepoChunks,
		mode:               "hybrid",
		vectorMode:         "exact",
		query:              "ubiquitousword",
		queryMode:          collections.TextSearchQueryModeLiteral,
		operator:           collections.TextSearchOperatorOR,
		fuzzy:              collections.TextSearchFuzzyOff,
		qVec:               []float32{1, 0, 0, 0, 0, 0, 0, 0},
		textCandLimit:      16,
		textMaxPostings:    10,
		vectorCandLimit:    16,
		topK:               3,
		maxChunksPerParent: 2,
	})
	if err != nil {
		t.Fatalf("executeVectorOrHybridSearch(hybrid) failed: %v", err)
	}
	if len(hResp.Results) != 3 {
		t.Fatalf("results=%d want 3 (stats=%+v notes=%v)", len(hResp.Results), hResp.Stats, notes)
	}
	if !slices.Contains(notes, "lexical_budget_retried_expanded") {
		t.Fatalf("notes=%v want lexical_budget_retried_expanded", notes)
	}
}

func TestSearchHybridWithRetry_SlowFirstAttemptAndLateBudget(t *testing.T) {
	t.Run("first_three_attempts_use_caller_context_without_helper_deadline", func(t *testing.T) {
		ctx := context.Background()
		attempts := 0
		resp, err := searchHybridWithRetryFunc(nil, collections.HybridSearchOptions{Context: ctx}, func(opts collections.HybridSearchOptions) (collections.HybridSearchResponse, error) {
			attempts++
			if _, hasDeadline := opts.Context.Deadline(); hasDeadline {
				t.Fatalf("attempt %d unexpectedly received helper deadline", attempts)
			}
			if attempts < 3 {
				return collections.HybridSearchResponse{}, collections.ErrHybridSearchStaleIndex
			}
			// Third attempt (attempt index 2) must finish even after >150 ms
			// when the caller's context still has time.
			time.Sleep(170 * time.Millisecond)
			return collections.HybridSearchResponse{
				Results: []collections.HybridSearchResult{{ID: []byte("doc-1")}},
			}, nil
		})
		if err != nil {
			t.Fatalf("expected third attempt to succeed under caller context, got %v", err)
		}
		if attempts != 3 || len(resp.Results) != 1 {
			t.Fatalf("attempts=%d results=%d want 3, 1", attempts, len(resp.Results))
		}
	})

	t.Run("later_retries_bounded_by_retry_deadline", func(t *testing.T) {
		ctx := context.Background()
		attempts := 0
		_, err := searchHybridWithRetryFunc(nil, collections.HybridSearchOptions{Context: ctx}, func(opts collections.HybridSearchOptions) (collections.HybridSearchResponse, error) {
			attempts++
			if attempts <= 3 {
				if _, hasDeadline := opts.Context.Deadline(); hasDeadline {
					t.Fatalf("attempt %d unexpectedly received helper deadline", attempts)
				}
			} else {
				if _, hasDeadline := opts.Context.Deadline(); !hasDeadline {
					t.Fatalf("attempt %d expected helper retry deadline", attempts)
				}
				time.Sleep(160 * time.Millisecond)
			}
			return collections.HybridSearchResponse{}, collections.ErrHybridSearchStaleIndex
		})
		if !errors.Is(err, collections.ErrHybridSearchStaleIndex) {
			t.Fatalf("expected ErrHybridSearchStaleIndex, got %v", err)
		}
		if attempts != 4 {
			t.Fatalf("expected retry budget to stop after attempt 4 (0, 1, 2, + 1 slow bounded retry), got %d", attempts)
		}
	})

	t.Run("preserves_joined_close_error_with_late_retry_timeout", func(t *testing.T) {
		ctx := context.Background()
		closeErr := errors.New("read view close failed")
		attempts := 0
		_, err := searchHybridWithRetryFunc(nil, collections.HybridSearchOptions{Context: ctx}, func(opts collections.HybridSearchOptions) (collections.HybridSearchResponse, error) {
			attempts++
			if attempts <= 3 {
				return collections.HybridSearchResponse{}, collections.ErrHybridSearchStaleIndex
			}
			<-opts.Context.Done()
			return collections.HybridSearchResponse{}, errors.Join(opts.Context.Err(), closeErr)
		})
		if !errors.Is(err, closeErr) {
			t.Fatalf("expected joined close error to be preserved, got %v", err)
		}
		if errors.Is(err, collections.ErrHybridSearchStaleIndex) {
			t.Fatalf("must not replace composite timeout+close error with ErrHybridSearchStaleIndex, got %v", err)
		}
	})
}
