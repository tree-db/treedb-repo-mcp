package mcpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const reviewPageLimit = 16 << 10

func isReviewSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (p reviewContextParams) pageError() string {
	switch p.View {
	case "":
		if p.Offset != 0 || p.PageToken != "" {
			return "review_context: offset and page_token require a view"
		}
		return ""
	case "outline", "hunks", "symbols", "callers", "tests", "memories", "evidence":
	default:
		return "review_context: unknown view (valid views: outline, hunks, evidence, symbols, callers, tests, memories)"
	}
	baseOK := isReviewSHA(p.BaseRef)
	refOK := isReviewSHA(p.Ref)
	if !baseOK || !refOK {
		var details []string
		if strings.TrimSpace(p.BaseRef) == "" {
			details = append(details, "missing base_ref")
		} else if !baseOK {
			details = append(details, "invalid base_ref (need 40- or 64-char hex SHA)")
		}
		if strings.TrimSpace(p.Ref) == "" {
			details = append(details, "missing ref")
		} else if !refOK {
			details = append(details, "invalid ref (need 40- or 64-char hex SHA)")
		}
		return "review_context: views require full base_ref and ref commit SHAs (" + strings.Join(details, "; ") + ")"
	}
	if p.Offset < 0 || (p.Offset > 0) != (p.PageToken != "") {
		return "review_context: use next_offset and page_token together, or start at zero"
	}
	return ""
}

type reviewCounts struct {
	Files             int `json:"files"`
	Symbols           int `json:"symbols"`
	Callers           int `json:"callers"`
	Tests             int `json:"tests"`
	PRTestCallers     int `json:"pr_test_callers,omitempty"`
	ExistingTests     int `json:"existing_test_callers,omitempty"`
	UntestedSymbols   int `json:"untested_changed_symbols,omitempty"`
	UncoveredBranches int `json:"uncovered_branches,omitempty"`
	Memories          int `json:"memories"`
	StaleMemories     int `json:"stale_memories"`
	MissingCoChanges  int `json:"missing_cochanges,omitempty"`
	PotentialClones   int `json:"potential_clones,omitempty"`
	Notes             int `json:"notes"`
}

type reviewPage struct {
	Repo              string                       `json:"repo,omitempty"`
	Snapshot          *search.ReviewSnapshot       `json:"snapshot"`
	View              string                       `json:"view"`
	Counts            reviewCounts                 `json:"counts"`
	Offset            int                          `json:"offset"`
	NextOffset        int                          `json:"next_offset,omitempty"`
	PageToken         string                       `json:"page_token,omitempty"`
	ChangedFiles      []search.ChangedFileSummary  `json:"changed_files,omitempty"`
	ChangedSymbols    []search.ChangedSymbolDelta  `json:"changed_symbols,omitempty"`
	PackageGraphDelta *search.PackageGraphDelta    `json:"package_graph_delta,omitempty"`
	Impact            *search.ReviewImpact         `json:"impact,omitempty"`
	TestCoverage      *search.ReviewTestCoverage   `json:"test_coverage,omitempty"`
	CIGates           *store.CITopologySummary     `json:"ci_gates,omitempty"`
	MissingCoChanges  []store.CoChangeHint         `json:"missing_cochanges,omitempty"`
	PotentialClones   []search.SemanticCloneHint   `json:"potential_clones,omitempty"`
	Memories          []search.ReviewMemorySummary `json:"memories,omitempty"`
	Notes             []string                     `json:"notes,omitempty"`
}

// reviewPageResult is a projection of the completed legacy result. Recompute on
// demand so no cursor cache or per-session state is needed. Bind the continuation
// to the ordered data too: the live memory set can change at a fixed SHA pair.
func reviewPageResult(r search.ReviewContextResponse, p reviewContextParams) toolCallResult {
	if r.Snapshot == nil || r.Snapshot.Drift || !strings.EqualFold(r.Snapshot.VerifiedCommit, p.Ref) || !strings.EqualFold(r.Snapshot.BaseCommit, p.BaseRef) {
		return errToolResult("review_context: snapshot does not match requested commits")
	}
	var impact search.ReviewImpact
	if r.Impact != nil {
		impact = *r.Impact
	}
	callers, tests := impact.UntouchedCallers, impact.UntouchedTestFiles
	impact.UntouchedCallers = nil
	impact.UntouchedTestFiles = nil
	counts := reviewCounts{Files: len(r.ChangedFiles), Symbols: len(r.ChangedSymbols), Callers: len(callers), Tests: len(tests), Memories: len(r.Memories), MissingCoChanges: len(r.MissingCoChanges), PotentialClones: len(r.PotentialClones), Notes: len(r.Notes)}
	var tc search.ReviewTestCoverage
	if r.TestCoverage != nil {
		tc = *r.TestCoverage
		counts.PRTestCallers = len(tc.PRTestCallers)
		counts.ExistingTests = len(tc.ExistingTestCallers)
		counts.UntestedSymbols = len(tc.UntestedChangedSymbols)
		counts.UncoveredBranches = len(tc.UncoveredBranches)
	}
	for _, m := range r.Memories {
		if m.StaleCodeWarning {
			counts.StaleMemories++
		}
	}
	testsTotal := counts.Tests + counts.PRTestCallers + counts.ExistingTests + counts.UntestedSymbols + counts.UncoveredBranches
	total := map[string]int{"outline": counts.Files + counts.Symbols + counts.Memories + counts.Notes, "symbols": counts.Symbols, "callers": counts.Callers, "tests": testsTotal, "memories": counts.Memories}[p.View]
	start := p.Offset
	if start < 0 || start >= total && start != 0 {
		return errToolResult("review_context: offset outside view, restart at zero")
	}
	// Keep elapsed time and pagination coordinates out of the digest.
	token := p.PageToken
	p.Offset, p.PageToken = 0, ""
	r.ElapsedMs = 0
	h := sha256.New()
	if err := jsoncodec.NewEncoder(h).Encode(struct {
		Query  reviewContextParams
		Result search.ReviewContextResponse
	}{p, r}); err != nil {
		return errToolResult("review_context: cannot fingerprint result")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if start > 0 && digest != token {
		return errToolResult("review_context: result or query changed, restart at zero")
	}

	if p.View == "outline" {
		r.ChangedSymbols = append([]search.ChangedSymbolDelta(nil), r.ChangedSymbols...)
		for i := range r.ChangedSymbols {
			s := &r.ChangedSymbols[i]
			s.BaseSig, s.HeadSig = "", ""
			s.AddedCallees, s.RemovedCallees = nil, nil
		}
		r.Memories = append([]search.ReviewMemorySummary(nil), r.Memories...)
		for i, m := range r.Memories {
			r.Memories[i] = search.ReviewMemorySummary{ID: m.ID, Title: m.Title, Kind: m.Kind, StaleCodeWarning: m.StaleCodeWarning}
		}
	}
	render := func(end int) toolCallResult {
		page := reviewPage{Repo: r.Repo, Snapshot: r.Snapshot, View: p.View, Counts: counts, Offset: start, Impact: &impact}
		if end < total {
			page.NextOffset = end
			page.PageToken = digest
		}
		switch p.View {
		case "outline":
			// One logical sequence in this order. Do not repeat earlier sections.
			pos := 0
			bounds := func(size int) (int, int) {
				lo, hi := min(size, max(0, start-pos)), min(size, max(0, end-pos))
				pos += size
				return lo, hi
			}
			lo, hi := bounds(counts.Files)
			page.ChangedFiles = r.ChangedFiles[lo:hi]
			lo, hi = bounds(counts.Symbols)
			page.ChangedSymbols = r.ChangedSymbols[lo:hi]
			lo, hi = bounds(counts.Memories)
			page.Memories = r.Memories[lo:hi]
			lo, hi = bounds(counts.Notes)
			page.Notes = r.Notes[lo:hi]
			if start == 0 {
				// Surface compact #610/#614/#618/#619 deterministic signals on outline page 1
				// only when they fit comfortably inside the 16 KiB page budget.
				withSignals := page
				withSignals.PackageGraphDelta = r.PackageGraphDelta
				withSignals.CIGates = r.CIGates
				if len(r.MissingCoChanges) > 5 {
					withSignals.MissingCoChanges = r.MissingCoChanges[:5]
				} else if len(r.MissingCoChanges) > 0 {
					withSignals.MissingCoChanges = r.MissingCoChanges
				}
				if len(r.PotentialClones) > 5 {
					withSignals.PotentialClones = r.PotentialClones[:5]
				} else if len(r.PotentialClones) > 0 {
					withSignals.PotentialClones = r.PotentialClones
				}
				cand := jsonToolResult(withSignals)
				if !cand.IsError && len(cand.Content) > 0 && len(cand.Content[0].Text) <= reviewPageLimit {
					return cand
				}
			}
		case "symbols":
			page.ChangedSymbols = r.ChangedSymbols[start:end]
		case "callers":
			c := impact
			c.UntouchedCallers = callers[start:end]
			page.Impact = &c
		case "tests":
			pos := 0
			bounds := func(size int) (int, int) {
				lo, hi := min(size, max(0, start-pos)), min(size, max(0, end-pos))
				pos += size
				return lo, hi
			}
			c := impact
			lo, hi := bounds(counts.Tests)
			c.UntouchedTestFiles = tests[lo:hi]
			page.Impact = &c
			if r.TestCoverage != nil {
				var ptc search.ReviewTestCoverage
				lo, hi = bounds(counts.PRTestCallers)
				ptc.PRTestCallers = tc.PRTestCallers[lo:hi]
				lo, hi = bounds(counts.ExistingTests)
				ptc.ExistingTestCallers = tc.ExistingTestCallers[lo:hi]
				lo, hi = bounds(counts.UntestedSymbols)
				ptc.UntestedChangedSymbols = tc.UntestedChangedSymbols[lo:hi]
				lo, hi = bounds(counts.UncoveredBranches)
				ptc.UncoveredBranches = tc.UncoveredBranches[lo:hi]
				ptc.Truncated = tc.Truncated
				if len(ptc.PRTestCallers) > 0 || len(ptc.ExistingTestCallers) > 0 || len(ptc.UntestedChangedSymbols) > 0 || len(ptc.UncoveredBranches) > 0 || ptc.Truncated {
					page.TestCoverage = &ptc
				}
			}
		case "memories":
			page.Memories = r.Memories[start:end]
		}
		return jsonToolResult(page)
	}
	// A terminal page omits continuation metadata, so try it before the
	// monotone search over nonterminal prefixes.
	full := render(total)
	if full.IsError || len(full.Content[0].Text) <= reviewPageLimit {
		return full
	}
	var best toolCallResult
	for lo, hi := start+1, total-1; lo <= hi; {
		mid := lo + (hi-lo)/2
		page := render(mid)
		if page.IsError {
			return page
		}
		if len(page.Content[0].Text) <= reviewPageLimit {
			best = page
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if len(best.Content) == 0 {
		return errToolResult("review_context: one record exceeds 16 KiB, use a narrower source lookup or omit view for the full response")
	}
	return best
}
