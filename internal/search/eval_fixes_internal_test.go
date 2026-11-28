package search

import (
	"errors"
	"fmt"
	"testing"

	"github.com/snissn/gomap/TreeDB/collections"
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
