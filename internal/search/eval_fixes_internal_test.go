package search

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestFilterSingleDigitTokens(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"0.497092635", "497092635", true},
		{"0.046 bits", "046 bits", true},
		{"x 0.5 y", "x y", true},
		{"0 1 2", "", false},
		{"bell inequality", "", false},
		{"0.497092635 extra_token", "497092635 extra_token", true},
	}
	for _, tc := range cases {
		got, ok := filterSingleDigitTokens(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("filterSingleDigitTokens(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestIsLexicalBudgetErrorNarrowed(t *testing.T) {
	budgetErr := fmt.Errorf("%w: collection \"repo_chunks\" text-v2 index \"lexical\" exceeded bounded candidate generation", collections.ErrTextIndexUnavailable)
	if !isLexicalBudgetError(budgetErr) {
		t.Fatalf("expected budget error to match")
	}
	hybridBudgetErr := fmt.Errorf("%w: candidate_limit_exceeded", collections.ErrHybridSearchIndexUnavailable)
	if !isLexicalBudgetError(hybridBudgetErr) {
		t.Fatalf("expected hybrid candidate_limit_exceeded to match")
	}
	corruptErr := fmt.Errorf("%w: corrupt posting block checksum mismatch", collections.ErrTextIndexUnavailable)
	if isLexicalBudgetError(corruptErr) {
		t.Fatalf("corrupt index error must NOT trigger lexical budget retry")
	}
	otherErr := errors.New("exceeded bounded candidate generation")
	if isLexicalBudgetError(otherErr) {
		t.Fatalf("untyped error must NOT trigger lexical budget retry")
	}
}

func TestMergeRankedListsDeterministicSourcePriority(t *testing.T) {
	// Four lists with a single rank-1 hit each => identical RRF score 1/(60+1).
	// Notice IDs are deliberately ordered inversely to sourcePriority so alphabetical
	// ID sorting alone would put comment before repo.
	lists := [][]Hit{
		{{ID: "a_comment#0", Source: "comment"}},
		{{ID: "b_pr#0", Source: "pr"}},
		{{ID: "c_issue#0", Source: "issue"}},
		{{ID: "z_repo.md#0", Source: "repo"}},
		{{ID: "a_repo.md#0", Source: "repo"}},
	}
	merged, more := mergeRankedListsDetailed(lists, 10)
	if more {
		t.Fatalf("unexpected more=true")
	}
	wantOrder := []string{"a_repo.md#0", "z_repo.md#0", "c_issue#0", "b_pr#0", "a_comment#0"}
	if len(merged) != len(wantOrder) {
		t.Fatalf("len(merged)=%d want %d", len(merged), len(wantOrder))
	}
	for i, wantID := range wantOrder {
		if merged[i].ID != wantID {
			t.Fatalf("rank %d: got ID=%q (source=%s), want %q (full=%+v)", i+1, merged[i].ID, merged[i].Source, wantID, merged)
		}
	}
}

func TestDefaultTextCandidateBudgetsPreserveWANDAndPostingsHeadroom(t *testing.T) {
	directCand, directPostings := defaultDirectTextCandidateBudget(10)
	if directCand < 4096 {
		t.Fatalf("direct candidate limit = %d, want >= 4096", directCand)
	}
	if directPostings < 1<<20 {
		t.Fatalf("direct maxPostings = %d, want >= %d", directPostings, 1<<20)
	}

	unfilteredCand, unfilteredPostings := defaultHybridTextCandidateBudget(10, false)
	if unfilteredCand != 256 {
		t.Fatalf("unfiltered hybrid candidate limit = %d, want 256 (compact WAND heap)", unfilteredCand)
	}
	if unfilteredPostings < 1<<20 {
		t.Fatalf("unfiltered hybrid maxPostings = %d, want >= %d", unfilteredPostings, 1<<20)
	}

	filteredCand, filteredPostings := defaultHybridTextCandidateBudget(10, true)
	if filteredCand != 1024 {
		t.Fatalf("filtered hybrid candidate limit = %d, want 1024", filteredCand)
	}
	if filteredPostings < 1<<20 {
		t.Fatalf("filtered hybrid maxPostings = %d, want >= %d", filteredPostings, 1<<20)
	}
}

func TestDefaultVectorCandidateBudget(t *testing.T) {
	cases := []struct {
		reqTopK   int
		hasFilter bool
		wantCand  int
		wantEf    int
		wantRer   int
	}{
		{reqTopK: 0, hasFilter: false, wantCand: 64, wantEf: 128, wantRer: 64},
		{reqTopK: 1, hasFilter: false, wantCand: 64, wantEf: 128, wantRer: 64},
		{reqTopK: 10, hasFilter: false, wantCand: 64, wantEf: 128, wantRer: 64},
		{reqTopK: 19, hasFilter: false, wantCand: 76, wantEf: 152, wantRer: 76},
		{reqTopK: 30, hasFilter: false, wantCand: 120, wantEf: 240, wantRer: 120},
		{reqTopK: 64, hasFilter: false, wantCand: 256, wantEf: 384, wantRer: 256},
		{reqTopK: 100, hasFilter: false, wantCand: 256, wantEf: 384, wantRer: 256},
		{reqTopK: 256, hasFilter: false, wantCand: 256, wantEf: 384, wantRer: 256},
		{reqTopK: 600, hasFilter: false, wantCand: 600, wantEf: 600, wantRer: 600},
		{reqTopK: 0, hasFilter: true, wantCand: 512, wantEf: 512, wantRer: 512},
		{reqTopK: 10, hasFilter: true, wantCand: 512, wantEf: 512, wantRer: 512},
		{reqTopK: 30, hasFilter: true, wantCand: 512, wantEf: 512, wantRer: 512},
		{reqTopK: 50, hasFilter: true, wantCand: 800, wantEf: 800, wantRer: 800},
		{reqTopK: 100, hasFilter: true, wantCand: 1600, wantEf: 1600, wantRer: 1600},
		{reqTopK: 200, hasFilter: true, wantCand: 2048, wantEf: 2048, wantRer: 2048},
		{reqTopK: 2048, hasFilter: true, wantCand: 2048, wantEf: 2048, wantRer: 2048},
		{reqTopK: 2500, hasFilter: true, wantCand: 2500, wantEf: 2500, wantRer: 2500},
	}
	for _, tc := range cases {
		cand, ef, rer := defaultVectorCandidateBudget(tc.reqTopK, tc.hasFilter)
		if cand != tc.wantCand || ef != tc.wantEf || rer != tc.wantRer {
			t.Fatalf("defaultVectorCandidateBudget(%d, %v) = (%d, %d, %d), want (%d, %d, %d)",
				tc.reqTopK, tc.hasFilter, cand, ef, rer, tc.wantCand, tc.wantEf, tc.wantRer)
		}
		if cand < tc.reqTopK || ef < cand || rer != cand {
			t.Fatalf("defaultVectorCandidateBudget(%d, %v) violated budget invariants: cand=%d ef=%d rer=%d", tc.reqTopK, tc.hasFilter, cand, ef, rer)
		}
	}
	for _, hasFilter := range []bool{false, true} {
		for k := 0; k <= 3000; k++ {
			cand, ef, rer := defaultVectorCandidateBudget(k, hasFilter)
			if cand < k || rer != cand || ef < cand || cand <= 0 {
				t.Fatalf("invariant broken at k=%d hasFilter=%v: cand=%d ef=%d rer=%d", k, hasFilter, cand, ef, rer)
			}
		}
	}
}

func TestBuildVectorSearchOptionsWiringAndInvariants(t *testing.T) {
	qVec := []float32{1, 0, 0, 0}

	cand, ef, rer := defaultVectorCandidateBudget(19, false)
	qOpts := buildVectorSearchOptions(qVec, cand, ef, rer, config.VectorModeQuantizedRerank)
	if qOpts.TopK != 76 || qOpts.EfSearch != 152 || qOpts.QuantizedRerankCandidates != 76 ||
		qOpts.QueryMode != collections.VectorIndexQueryModeQuantizedRerank ||
		qOpts.QuantizedIndexName != store.VectorQuantizedIndexName ||
		qOpts.StatsMode != collections.VectorIndexSearchStatsModeProduction {
		t.Fatalf("unexpected unfiltered quantized_rerank options: %+v", qOpts)
	}

	fCand, fEf, fRer := defaultVectorCandidateBudget(100, true)
	fOpts := buildVectorSearchOptions(qVec, fCand, fEf, fRer, config.VectorModeQuantizedRerank)
	if fOpts.TopK != 1600 || fOpts.EfSearch != 1600 || fOpts.QuantizedRerankCandidates != 1600 {
		t.Fatalf("unexpected filtered quantized_rerank options: %+v", fOpts)
	}

	eOpts := buildVectorSearchOptions(qVec, cand, ef, rer, config.VectorModeExact)
	if eOpts.TopK != 76 || eOpts.EfSearch != 152 || eOpts.QuantizedRerankCandidates != 0 || eOpts.QueryMode != "" {
		t.Fatalf("unexpected exact mode options: %+v", eOpts)
	}

	// Fallback clamps efSearch <= 0 and rerankCands < candLimit.
	clamped := buildVectorSearchOptions(qVec, 64, 0, 16, config.VectorModeQuantizedRerank)
	if clamped.EfSearch != 128 || clamped.QuantizedRerankCandidates != 64 {
		t.Fatalf("expected clamped EfSearch=128 and QuantizedRerankCandidates=64, got %+v", clamped)
	}
}

func TestVectorCandidateBudgetWiringSearchCodeAndCollectionHybrid(t *testing.T) {
	ctx := context.Background()
	st := openBudgetTestStore(t, true)
	insertUbiquitousChunks(t, st, 200, true)
	if _, err := st.Maintain(ctx, true, false); err != nil {
		t.Fatalf("Maintain: %v", err)
	}
	eng := NewEngine(st)

	// Unfiltered SearchCode TopK=3 -> reqTopK = 19 -> candLimit = 76, rerank = 76.
	res3, err := eng.SearchCode(ctx, CodeOptions{Query: "ubiquitousword", Mode: "hybrid", TopK: 3})
	if err != nil {
		t.Fatalf("SearchCode(TopK=3): %v", err)
	}
	if res3.HybridStats == nil || res3.HybridStats.VectorCandidatesRequested != 76 || res3.HybridStats.VectorQuantizedRerankCandidates != 76 {
		t.Fatalf("SearchCode(TopK=3) expected vectorCand=76 rerank=76, got %+v", res3.HybridStats)
	}

	// Unfiltered SearchCode TopK=10 -> reqTopK = 30 -> candLimit = 120, rerank = 120.
	res10, err := eng.SearchCode(ctx, CodeOptions{Query: "ubiquitousword", Mode: "hybrid", TopK: 10})
	if err != nil {
		t.Fatalf("SearchCode(TopK=10): %v", err)
	}
	if res10.HybridStats == nil || res10.HybridStats.VectorCandidatesRequested != 120 || res10.HybridStats.VectorQuantizedRerankCandidates != 120 {
		t.Fatalf("SearchCode(TopK=10) expected vectorCand=120 rerank=120, got %+v", res10.HybridStats)
	}

	// Filtered SearchCode TopK=10 -> reqTopK = max(30, 100) = 100 -> candLimit = 1600, rerank = 1600
	// (capped at 200 live docs by the quantized scorer).
	resFilt10, err := eng.SearchCode(ctx, CodeOptions{Query: "ubiquitousword", Mode: "hybrid", TopDir: "pkg", TopK: 10})
	if err != nil {
		t.Fatalf("SearchCode(filtered TopK=10): %v", err)
	}
	if resFilt10.HybridStats == nil || resFilt10.HybridStats.VectorCandidatesRequested != 1600 || resFilt10.HybridStats.VectorQuantizedRerankCandidates != 200 {
		t.Fatalf("SearchCode(filtered TopK=10) expected vectorCand=1600 rerank=200 (corpus=200), got %+v", resFilt10.HybridStats)
	}
	if !slices.Contains(resFilt10.Notes, "vector_hybrid_postfiltered_on_returned_candidates") {
		t.Fatalf("expected postfilter note on filtered hybrid SearchCode, got %v", resFilt10.Notes)
	}

	// runCollectionHybrid unfiltered TopK=10 -> reqTopK = 10 -> candLimit = 64, rerank = 64.
	qVec := []float32{1, 0, 0, 0, 0, 0, 0, 0}
	colUnfilt, _, err := eng.runCollectionHybrid(ctx, st.RepoChunks, "ubiquitousword", qVec, "hybrid", config.VectorModeQuantizedRerank, "", "", collections.TextSearchFuzzyOff, nil, 10, 2)
	if err != nil {
		t.Fatalf("runCollectionHybrid(unfiltered): %v", err)
	}
	if colUnfilt.Stats.VectorCandidatesRequested != 64 || colUnfilt.Stats.VectorQuantizedRerankCandidates != 64 {
		t.Fatalf("runCollectionHybrid(unfiltered TopK=10) expected vectorCand=64 rerank=64, got %+v", colUnfilt.Stats)
	}

	// runCollectionHybrid filtered TopK=10 -> reqTopK = 100 -> candLimit = 1600, rerank = 1600
	// (capped at 200 live docs by the quantized scorer).
	leaves := []collections.HybridScalarFilter{{IndexName: "top_dir", Value: "pkg"}}
	colFilt, _, err := eng.runCollectionHybrid(ctx, st.RepoChunks, "ubiquitousword", qVec, "hybrid", config.VectorModeQuantizedRerank, "", "", collections.TextSearchFuzzyOff, leaves, 10, 2)
	if err != nil {
		t.Fatalf("runCollectionHybrid(filtered): %v", err)
	}
	if colFilt.Stats.VectorCandidatesRequested != 1600 || colFilt.Stats.VectorQuantizedRerankCandidates != 200 {
		t.Fatalf("runCollectionHybrid(filtered TopK=10) expected vectorCand=1600 rerank=200 (corpus=200), got %+v", colFilt.Stats)
	}
}

func TestExecuteVectorOrHybridSearch_ConcurrentEmbedOverlapAndErrorHandling(t *testing.T) {
	t.Run("concurrent_overlap_rendezvous", func(t *testing.T) {
		st := openBudgetTestStore(t, true)
		insertUbiquitousChunks(t, st, 24, true)
		if _, err := st.Maintain(context.Background(), true, false); err != nil {
			t.Fatalf("Maintain: %v", err)
		}

		// The two searches wait for each other, so running them one by one ends here.
		// The setup above is not part of the limit, as it is slow on a busy machine.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		embedStarted := make(chan struct{})
		lexicalStarted := make(chan struct{})

		hResp, _, err := executeVectorOrHybridSearch(ctx, vectorHybridRequest{
			col:        st.RepoChunks,
			mode:       "hybrid",
			vectorMode: config.VectorModeQuantizedRerank,
			query:      "ubiquitousword",
			queryMode:  collections.TextSearchQueryModeLiteral,
			operator:   collections.TextSearchOperatorOR,
			fuzzy:      collections.TextSearchFuzzyOff,
			embedFn: func(embedCtx context.Context) ([]float32, error) {
				close(embedStarted)
				select {
				case <-lexicalStarted:
				case <-embedCtx.Done():
					return nil, embedCtx.Err()
				}
				return []float32{1, 0, 0, 0, 0, 0, 0, 0}, nil
			},
			lexicalSearchFn: func(col *collections.Collection, opts collections.HybridSearchOptions) (collections.HybridSearchResponse, []string, error) {
				close(lexicalStarted)
				select {
				case <-embedStarted:
				case <-opts.Context.Done():
					return collections.HybridSearchResponse{}, nil, opts.Context.Err()
				}
				return searchHybridWithBudgetRetry(col, opts)
			},
			textCandLimit:      64,
			textMaxPostings:    1 << 20,
			vectorCandLimit:    64,
			efSearch:           128,
			rerankCands:        64,
			topK:               5,
			maxChunksPerParent: 2,
		})
		if err != nil {
			t.Fatalf("executeVectorOrHybridSearch rendezvous failed: %v", err)
		}
		if len(hResp.Results) != 5 {
			t.Fatalf("expected 5 fused results, got %d", len(hResp.Results))
		}
	})

	t.Run("embed_error_fails_closed_no_lexical_fallback", func(t *testing.T) {
		ctx := context.Background()
		st := openBudgetTestStore(t, true)
		insertUbiquitousChunks(t, st, 16, true)
		if _, err := st.Maintain(ctx, true, false); err != nil {
			t.Fatalf("Maintain: %v", err)
		}

		// Even if the embed error message mimics column_graph_rebuild_needed and
		// lexical search succeeds, embed failures must fail closed without lexicalFallback.
		injectedErr := fmt.Errorf("%w: column_graph_rebuild_needed (simulated embed outage)", collections.ErrVectorIndexSearchUnavailable)
		_, _, err := executeVectorOrHybridSearch(ctx, vectorHybridRequest{
			col:        st.RepoChunks,
			mode:       "hybrid",
			vectorMode: config.VectorModeQuantizedRerank,
			query:      "ubiquitousword",
			queryMode:  collections.TextSearchQueryModeLiteral,
			operator:   collections.TextSearchOperatorOR,
			fuzzy:      collections.TextSearchFuzzyOff,
			embedFn: func(context.Context) ([]float32, error) {
				return nil, injectedErr
			},
			textCandLimit:      64,
			textMaxPostings:    1 << 20,
			vectorCandLimit:    64,
			efSearch:           128,
			rerankCands:        64,
			topK:               5,
			maxChunksPerParent: 2,
		})
		if !errors.Is(err, injectedErr) {
			t.Fatalf("expected injected embed error, got %v", err)
		}
	})

	t.Run("empty_embed_vector_fails_closed", func(t *testing.T) {
		ctx := context.Background()
		st := openBudgetTestStore(t, true)
		insertUbiquitousChunks(t, st, 16, true)
		if _, err := st.Maintain(ctx, true, false); err != nil {
			t.Fatalf("Maintain: %v", err)
		}

		_, _, err := executeVectorOrHybridSearch(ctx, vectorHybridRequest{
			col:        st.RepoChunks,
			mode:       "hybrid",
			vectorMode: config.VectorModeQuantizedRerank,
			query:      "ubiquitousword",
			queryMode:  collections.TextSearchQueryModeLiteral,
			operator:   collections.TextSearchOperatorOR,
			fuzzy:      collections.TextSearchFuzzyOff,
			embedFn: func(context.Context) ([]float32, error) {
				return []float32{}, nil
			},
			textCandLimit:      64,
			textMaxPostings:    1 << 20,
			vectorCandLimit:    64,
			efSearch:           128,
			rerankCands:        64,
			topK:               5,
			maxChunksPerParent: 2,
		})
		if err == nil || !strings.Contains(err.Error(), "empty vector") {
			t.Fatalf("expected empty vector error, got %v", err)
		}
	})

	t.Run("empty_collection_live_documents_zero_short_circuit", func(t *testing.T) {
		ctx := context.Background()
		st := openBudgetTestStore(t, true)
		embedCalled := false
		lexicalCalled := false
		resp, _, err := executeVectorOrHybridSearch(ctx, vectorHybridRequest{
			col:        st.RepoChunks,
			mode:       "hybrid",
			vectorMode: config.VectorModeQuantizedRerank,
			query:      "ubiquitousword",
			queryMode:  collections.TextSearchQueryModeLiteral,
			operator:   collections.TextSearchOperatorOR,
			fuzzy:      collections.TextSearchFuzzyOff,
			embedFn: func(context.Context) ([]float32, error) {
				embedCalled = true
				return []float32{1, 0, 0, 0, 0, 0, 0, 0}, nil
			},
			lexicalSearchFn: func(*collections.Collection, collections.HybridSearchOptions) (collections.HybridSearchResponse, []string, error) {
				lexicalCalled = true
				return collections.HybridSearchResponse{}, nil, nil
			},
			textCandLimit:      64,
			textMaxPostings:    1 << 20,
			vectorCandLimit:    64,
			efSearch:           128,
			rerankCands:        64,
			topK:               5,
			maxChunksPerParent: 2,
		})
		if err != nil {
			t.Fatalf("expected nil error on empty collection, got %v", err)
		}
		if len(resp.Results) != 0 || embedCalled || lexicalCalled {
			t.Fatalf("expected short-circuit on LiveDocuments==0 without calling embed/lexical, got results=%d embedCalled=%v lexicalCalled=%v",
				len(resp.Results), embedCalled, lexicalCalled)
		}
	})
}
