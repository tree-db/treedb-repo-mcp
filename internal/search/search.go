package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

// Hit is one normalized search result across repo code/docs, GitHub issues,
// GitHub PRs, or GitHub comments/reviews.
type Hit struct {
	ID           string                        `json:"id"`
	Source       string                        `json:"source"` // "repo", "issue", "pr", "comment"
	Rank         int                           `json:"rank"`
	Score        float64                       `json:"score"`
	ScoreKind    string                        `json:"score_kind"`
	Title        string                        `json:"title,omitempty"`
	Path         string                        `json:"path,omitempty"`
	Ext          string                        `json:"ext,omitempty"`
	Lang         string                        `json:"lang,omitempty"`
	Heading      string                        `json:"heading,omitempty"`
	StartLine    int                           `json:"start_line,omitempty"`
	EndLine      int                           `json:"end_line,omitempty"`
	ChunkOrdinal int                           `json:"chunk_ordinal,omitempty"`
	ChunkCount   int                           `json:"chunk_count,omitempty"`
	Number       int                           `json:"number,omitempty"`
	State        string                        `json:"state,omitempty"`
	Author       string                        `json:"author,omitempty"`
	IsBot        bool                          `json:"is_bot,omitempty"`
	CommentKind  string                        `json:"comment_kind,omitempty"`
	ReviewPath   string                        `json:"review_path,omitempty"`
	ReviewLine   int                           `json:"review_line,omitempty"`
	Labels       []string                      `json:"labels,omitempty"`
	URL          string                        `json:"url,omitempty"`
	UpdatedAt    string                        `json:"updated_at,omitempty"`
	Snippet      string                        `json:"snippet"`
	MatchedTerms []string                      `json:"matched_terms,omitempty"`
	TextMatches  []collections.HybridTextMatch `json:"text_matches,omitempty"`
}

// Response is returned by all search endpoints.
type Response struct {
	Query       string                         `json:"query"`
	Mode        string                         `json:"mode"`
	ElapsedMs   float64                        `json:"elapsed_ms"`
	Hits        []Hit                          `json:"hits"`
	Explain     *collections.TextSearchExplain `json:"explain,omitempty"`
	HybridStats *collections.HybridSearchStats `json:"hybrid_stats,omitempty"`
	TextStats   *collections.TextSearchStats   `json:"text_stats,omitempty"`
	Notes       []string                       `json:"notes,omitempty"`
}

// CodeOptions filters repo_chunks search.
type CodeOptions struct {
	Query            string `json:"query"`
	Mode             string `json:"mode,omitempty"`       // "lexical" (default), "hybrid", "vector"
	Operator         string `json:"operator,omitempty"`   // "or" (default), "and"
	QueryMode        string `json:"query_mode,omitempty"` // "literal" (default), "boolean"
	TopDir           string `json:"top_dir,omitempty"`
	SubDir           string `json:"sub_dir,omitempty"`
	Ext              string `json:"ext,omitempty"`
	Lang             string `json:"lang,omitempty"`
	Path             string `json:"path,omitempty"`
	PathPrefix       string `json:"path_prefix,omitempty"`
	TopK             int    `json:"top_k,omitempty"`
	MaxChunksPerFile int    `json:"max_chunks_per_file,omitempty"`
	Explain          bool   `json:"explain,omitempty"`
}

// GitHubOptions filters gh_items and/or gh_comments search.
type GitHubOptions struct {
	Query         string `json:"query"`
	Scope         string `json:"scope,omitempty"`      // "all" (default), "issues", "prs", "comments"
	Mode          string `json:"mode,omitempty"`       // "lexical" (default), "hybrid", "vector"
	Operator      string `json:"operator,omitempty"`   // "or" (default), "and"
	QueryMode     string `json:"query_mode,omitempty"` // "literal" (default), "boolean"
	State         string `json:"state,omitempty"`      // "open", "closed", "merged"
	Author        string `json:"author,omitempty"`
	ExcludeBots   bool   `json:"exclude_bots,omitempty"`
	Label         string `json:"label,omitempty"`
	CommentKind   string `json:"comment_kind,omitempty"` // "issue_comment", "review", "review_comment"
	NumberMin     int    `json:"number_min,omitempty"`
	NumberMax     int    `json:"number_max,omitempty"`
	UpdatedAfter  string `json:"updated_after,omitempty"`  // RFC3339 or YYYY-MM-DD
	UpdatedBefore string `json:"updated_before,omitempty"` // RFC3339 or YYYY-MM-DD
	TopK          int    `json:"top_k,omitempty"`
	MaxPerThread  int    `json:"max_per_thread,omitempty"`
	Explain       bool   `json:"explain,omitempty"`
}

// PhraseOptions configures exact phrase/proximity search over TreeDB text-v2 positions.
type PhraseOptions struct {
	Phrase       string `json:"phrase"`
	Slop         int    `json:"slop,omitempty"`
	Collection   string `json:"collection,omitempty"` // "repo" (default), "gh_items", "gh_comments"
	TopDir       string `json:"top_dir,omitempty"`
	Ext          string `json:"ext,omitempty"`
	ExcludeBots  bool   `json:"exclude_bots,omitempty"`
	State        string `json:"state,omitempty"`
	TopK         int    `json:"top_k,omitempty"`
	MaxPerParent int    `json:"max_per_parent,omitempty"`
	Explain      bool   `json:"explain,omitempty"`
}

// UnifiedOptions searches across repo files, GitHub issues, PRs, and comments concurrently.
type UnifiedOptions struct {
	Query        string   `json:"query"`
	Sources      []string `json:"sources,omitempty"` // default ["repo","issues","prs","comments"]
	Mode         string   `json:"mode,omitempty"`    // "lexical" (default), "hybrid", "vector"
	Operator     string   `json:"operator,omitempty"`
	QueryMode    string   `json:"query_mode,omitempty"`
	ExcludeBots  bool     `json:"exclude_bots,omitempty"`
	TopK         int      `json:"top_k,omitempty"`
	MaxPerParent int      `json:"max_per_parent,omitempty"`
	Explain      bool     `json:"explain,omitempty"`
}

// Engine executes searches against a Store using TreeDB text-v2, hybrid, and snippet APIs.
type Engine struct {
	store *store.Store
}

func NewEngine(st *store.Store) *Engine {
	return &Engine{store: st}
}

func normalizeTopK(k int) int {
	if k <= 0 {
		return 10
	}
	if k > 100 {
		return 100
	}
	return k
}

func normalizeOperator(op string) collections.TextSearchOperator {
	if strings.EqualFold(strings.TrimSpace(op), "and") {
		return collections.TextSearchOperatorAND
	}
	return collections.TextSearchOperatorOR
}

func normalizeQueryMode(mode string) collections.TextSearchQueryMode {
	if strings.EqualFold(strings.TrimSpace(mode), "boolean") {
		return collections.TextSearchQueryModeBoolean
	}
	return collections.TextSearchQueryModeLiteral
}

func (e *Engine) resolveSearchMode(requested string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(requested))
	if m == "" {
		if e.store.HasEmbedder() {
			return "hybrid", nil
		}
		return "lexical", nil
	}
	switch m {
	case "lexical":
		return "lexical", nil
	case "hybrid", "vector":
		if !e.store.HasEmbedder() {
			return "", fmt.Errorf("mode %q requires an embedding provider; configure --embed-provider or use mode=\"lexical\"", m)
		}
		return m, nil
	default:
		return "", fmt.Errorf("unsupported search mode %q (want lexical, hybrid, or vector)", requested)
	}
}

func (e *Engine) embedQuery(ctx context.Context, query string) ([]float32, error) {
	vecs, err := e.store.EmbedTexts(ctx, [][]byte{[]byte(query)})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, errors.New("embedder returned unexpected query vector count")
	}
	return vecs[0], nil
}

func buildScalarFilter(leaves []collections.HybridScalarFilter) *collections.HybridScalarFilter {
	if len(leaves) == 0 {
		return nil
	}
	if len(leaves) == 1 {
		f := leaves[0]
		return &f
	}
	return &collections.HybridScalarFilter{And: leaves}
}

func extractSnippet(body, query string) (string, []string) {
	snips, err := collections.ExtractTextSnippets(
		collections.TextAnalyzerSimple,
		store.TextAnalyzerOptions(),
		body,
		query,
		collections.TextSnippetOptions{
			MaxSnippets:   1,
			WindowRunes:   240,
			HighlightPre:  "**",
			HighlightPost: "**",
		},
	)
	if err == nil && len(snips) > 0 {
		return strings.TrimSpace(snips[0].Text), snips[0].MatchedTerms
	}
	// Fallback lead excerpt for vector-only hits or empty lexical overlap.
	runes := []rune(strings.TrimSpace(body))
	if len(runes) > 240 {
		runes = append(runes[:240], []rune("...")...)
	}
	return string(runes), nil
}

// SearchCode searches repo_chunks using TreeDB Text-v2, IndexStatePostfilter,
// MaxChunksPerParent, and optional vector RRF.
func (e *Engine) SearchCode(ctx context.Context, opts CodeOptions) (Response, error) {
	start := time.Now()
	topK := normalizeTopK(opts.TopK)
	maxPerFile := opts.MaxChunksPerFile
	if maxPerFile <= 0 {
		maxPerFile = 2
	}
	mode, err := e.resolveSearchMode(opts.Mode)
	if err != nil {
		return Response{}, err
	}

	var leaves []collections.HybridScalarFilter
	if v := normalizeTopDirFilter(opts.TopDir); v != "" {
		leaves = append(leaves, collections.HybridScalarFilter{IndexName: "top_dir", Value: v})
	}
	if v := normalizeTopDirFilter(opts.SubDir); v != "" {
		leaves = append(leaves, collections.HybridScalarFilter{IndexName: "sub_dir", Value: v})
	}
	if v := strings.TrimSpace(strings.TrimPrefix(opts.Ext, ".")); v != "" {
		leaves = append(leaves, collections.HybridScalarFilter{IndexName: "ext", Value: strings.ToLower(v)})
	}
	if v := strings.TrimSpace(opts.Lang); v != "" {
		leaves = append(leaves, collections.HybridScalarFilter{IndexName: "lang", Value: strings.ToLower(v)})
	}
	if v := strings.TrimSpace(opts.Path); v != "" {
		leaves = append(leaves, collections.HybridScalarFilter{IndexName: "path", Value: v})
	}
	filter := buildScalarFilter(leaves)
	pathPrefix := strings.TrimSpace(opts.PathPrefix)

	resp := Response{Query: opts.Query, Mode: mode, Hits: []Hit{}}
	op := normalizeOperator(opts.Operator)
	qMode := normalizeQueryMode(opts.QueryMode)

	// Pure lexical with Explain requested and no scalar filter/pathPrefix -> direct SearchText to surface full TextSearchExplain!
	if mode == "lexical" && opts.Explain && filter == nil && pathPrefix == "" {
		tResp, err := e.store.RepoChunks.SearchText(collections.TextSearchOptions{
			IndexName:        store.TextIndexName,
			Query:            opts.Query,
			QueryMode:        qMode,
			Operator:         op,
			TopK:             topK * maxPerFile,
			CandidateLimit:   max(1024, topK*32),
			IncludeDocuments: true,
			Explain:          true,
		})
		if err != nil {
			return resp, err
		}
		resp.Explain = tResp.Explain
		resp.TextStats = &tResp.Stats
		resp.Hits = collapseCodeHits(decodeRepoTextResults(tResp.Results, opts.Query), topK, maxPerFile)
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	candLimit := max(256, topK*16)
	if pathPrefix != "" || filter != nil {
		candLimit = max(1024, topK*40)
	}
	hOpts := collections.HybridSearchOptions{
		Context:            ctx,
		TopK:               topK,
		MaxChunksPerParent: maxPerFile,
		IncludeDocuments:   true,
	}
	if pathPrefix != "" {
		hOpts.TopK = min(topK*8, 200)
	}
	if mode == "lexical" || mode == "hybrid" {
		hOpts.Text = &collections.HybridTextQuery{
			IndexName:          store.TextIndexName,
			Query:              opts.Query,
			QueryMode:          qMode,
			Operator:           op,
			CandidateLimit:     candLimit,
			IncludeTextMatches: true,
		}
	}
	if mode == "vector" || mode == "hybrid" {
		if err := e.store.VerifyEmbeddingForScope("repo"); err != nil {
			return resp, err
		}
		qVec, err := e.embedQuery(ctx, opts.Query)
		if err != nil {
			return resp, err
		}
		hOpts.Vector = &collections.HybridVectorQuery{
			IndexName:      store.VectorIndexName,
			Query:          qVec,
			CandidateLimit: candLimit,
			EfSearch:       64,
		}
	}
	if filter != nil {
		if hOpts.Vector == nil {
			// Use gomap's O(1) index-state postfilter so broad filters like ext="md"
			// or top_dir="qm-foundations" (>4096 chunks) succeed with zero primary scans!
			hOpts.ScalarFilter = filter
			hOpts.ScalarFilterStrategy = collections.HybridScalarFilterStrategyIndexStatePostfilter
		} else {
			// Ordinary filtered vector hybrid is not yet supported in TreeDB; fetch larger
			// unfiltered hybrid pool and apply filter on returned metadata honestly.
			hOpts.TopK = min(topK*10, 200)
			resp.Notes = append(resp.Notes, "vector_hybrid_postfiltered_on_returned_candidates")
		}
	}

	hResp, err := e.store.RepoChunks.SearchHybrid(hOpts)
	if err != nil {
		return resp, err
	}
	resp.HybridStats = &hResp.Stats
	hits := decodeRepoHybridResults(hResp.Results, opts.Query)
	if pathPrefix != "" || (filter != nil && hOpts.Vector != nil) {
		filtered := make([]Hit, 0, topK)
		for _, h := range hits {
			if pathPrefix != "" && !strings.HasPrefix(h.Path, pathPrefix) {
				continue
			}
			if filter != nil && hOpts.Vector != nil && !hitMatchesCodeOpts(h, e.store.Config(), opts) {
				continue
			}
			h.Rank = len(filtered) + 1
			filtered = append(filtered, h)
			if len(filtered) >= topK {
				break
			}
		}
		hits = filtered
	}
	resp.Hits = hits
	if opts.Explain && mode == "lexical" {
		// Also attach lexical explain for the query terms/path diagnostics.
		if exResp, exErr := e.store.RepoChunks.SearchText(collections.TextSearchOptions{
			IndexName:      store.TextIndexName,
			Query:          opts.Query,
			QueryMode:      qMode,
			Operator:       op,
			TopK:           topK,
			CandidateLimit: max(1024, topK*16),
			Explain:        true,
		}); exErr == nil {
			resp.Explain = exResp.Explain
		}
	}
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

// SearchGitHub searches gh_items and/or gh_comments with full scalar filtering
// (including broad exclude_bots via TreeDB index_state_postfilter).
func (e *Engine) SearchGitHub(ctx context.Context, opts GitHubOptions) (Response, error) {
	start := time.Now()
	topK := normalizeTopK(opts.TopK)
	scope := strings.ToLower(strings.TrimSpace(opts.Scope))
	switch scope {
	case "", "all":
		scope = "all"
	case "issue", "issues":
		scope = "issues"
	case "pr", "prs", "pull", "pulls":
		scope = "prs"
	case "comment", "comments":
		scope = "comments"
	default:
		return Response{}, fmt.Errorf("unsupported github scope %q (want all, issues, prs, or comments)", opts.Scope)
	}
	mode, err := e.resolveSearchMode(opts.Mode)
	if err != nil {
		return Response{}, err
	}

	afterUnix, hasAfter, err := parseTimeFilter(opts.UpdatedAfter, false)
	if err != nil {
		return Response{}, err
	}
	beforeUnix, hasBefore, err := parseTimeFilter(opts.UpdatedBefore, true)
	if err != nil {
		return Response{}, err
	}

	hasThreadOnlyFilter := strings.TrimSpace(opts.State) != "" || strings.TrimSpace(opts.Label) != ""
	if scope == "comments" && hasThreadOnlyFilter {
		return Response{}, errors.New(`state and label filters are only supported for issues/prs (use scope="all", "issues", or "prs")`)
	}
	wantItems := scope == "all" || scope == "issues" || scope == "prs"
	wantComments := (scope == "all" && !hasThreadOnlyFilter) || scope == "comments"
	if opts.CommentKind != "" {
		if hasThreadOnlyFilter {
			return Response{}, errors.New("comment_kind cannot be combined with thread-only state or label filters")
		}
		wantItems = false
		wantComments = true
	}

	var qVec []float32
	if mode == "vector" || mode == "hybrid" {
		if err := e.store.VerifyEmbeddingForScope("github"); err != nil {
			return Response{}, err
		}
		qVec, err = e.embedQuery(ctx, opts.Query)
		if err != nil {
			return Response{}, err
		}
	}

	var itemHits, commentHits []Hit
	var itemErr, commentErr error
	var itemStats, commentStats *collections.HybridSearchStats
	var itemExplain *collections.TextSearchExplain
	var wg sync.WaitGroup

	if wantItems {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var leaves []collections.HybridScalarFilter
			if scope == "issues" {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "kind", Value: "issue"})
			} else if scope == "prs" {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "kind", Value: "pr"})
			}
			if v := strings.ToLower(strings.TrimSpace(opts.State)); v != "" {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "state", Value: v})
			}
			if v := strings.ToLower(strings.TrimSpace(opts.Author)); v != "" {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "author", Value: v})
			}
			if opts.ExcludeBots {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "is_bot", Value: false})
			}
			if v := strings.ToLower(strings.TrimSpace(opts.Label)); v != "" {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "labels", Value: v})
			}
			if opts.NumberMin > 0 || opts.NumberMax > 0 {
				rng := &collections.IndexRangeOptions{}
				if opts.NumberMin > 0 {
					rng.Lower = collections.IndexRangeBound{Value: int64(opts.NumberMin), Inclusive: true}
				} else {
					rng.Lower.Unbounded = true
				}
				if opts.NumberMax > 0 {
					rng.Upper = collections.IndexRangeBound{Value: int64(opts.NumberMax), Inclusive: true}
				} else {
					rng.Upper.Unbounded = true
				}
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "number", Range: rng})
			}
			if hasAfter || hasBefore {
				rng := &collections.IndexRangeOptions{}
				if hasAfter {
					rng.Lower = collections.IndexRangeBound{Value: afterUnix, Inclusive: true}
				} else {
					rng.Lower.Unbounded = true
				}
				if hasBefore {
					rng.Upper = collections.IndexRangeBound{Value: beforeUnix, Inclusive: true}
				} else {
					rng.Upper.Unbounded = true
				}
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "updated_at", Range: rng})
			}

			hResp, err := e.runCollectionHybrid(ctx, e.store.GHItems, opts.Query, qVec, mode, opts.Operator, opts.QueryMode, leaves, topK, max(1, opts.MaxPerThread))
			if err != nil {
				itemErr = err
				return
			}
			stCopy := hResp.Stats
			itemStats = &stCopy
			itemHits = decodeGHItemHybridResults(hResp.Results, opts.Query)
			if opts.Explain && mode == "lexical" {
				if ex, exErr := e.store.GHItems.SearchText(collections.TextSearchOptions{
					IndexName:      store.TextIndexName,
					Query:          opts.Query,
					QueryMode:      normalizeQueryMode(opts.QueryMode),
					Operator:       normalizeOperator(opts.Operator),
					TopK:           topK,
					CandidateLimit: max(1024, topK*16),
					Explain:        true,
				}); exErr == nil {
					itemExplain = ex.Explain
				}
			}
		}()
	}

	if wantComments {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var leaves []collections.HybridScalarFilter
			if v := strings.ToLower(strings.TrimSpace(opts.Author)); v != "" {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "author", Value: v})
			}
			if opts.ExcludeBots {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "is_bot", Value: false})
			}
			if v := strings.ToLower(strings.TrimSpace(opts.CommentKind)); v != "" {
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "comment_kind", Value: v})
			}
			if opts.NumberMin > 0 || opts.NumberMax > 0 {
				rng := &collections.IndexRangeOptions{}
				if opts.NumberMin > 0 {
					rng.Lower = collections.IndexRangeBound{Value: int64(opts.NumberMin), Inclusive: true}
				} else {
					rng.Lower.Unbounded = true
				}
				if opts.NumberMax > 0 {
					rng.Upper = collections.IndexRangeBound{Value: int64(opts.NumberMax), Inclusive: true}
				} else {
					rng.Upper.Unbounded = true
				}
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "parent_number", Range: rng})
			}
			if hasAfter || hasBefore {
				rng := &collections.IndexRangeOptions{}
				if hasAfter {
					rng.Lower = collections.IndexRangeBound{Value: afterUnix, Inclusive: true}
				} else {
					rng.Lower.Unbounded = true
				}
				if hasBefore {
					rng.Upper = collections.IndexRangeBound{Value: beforeUnix, Inclusive: true}
				} else {
					rng.Upper.Unbounded = true
				}
				leaves = append(leaves, collections.HybridScalarFilter{IndexName: "updated_at", Range: rng})
			}
			hResp, err := e.runCollectionHybrid(ctx, e.store.GHComments, opts.Query, qVec, mode, opts.Operator, opts.QueryMode, leaves, topK, 1)
			if err != nil {
				commentErr = err
				return
			}
			stCopy := hResp.Stats
			commentStats = &stCopy
			commentHits = decodeGHCommentHybridResults(hResp.Results, opts.Query)
		}()
	}

	wg.Wait()
	if itemErr != nil {
		return Response{}, itemErr
	}
	if commentErr != nil {
		return Response{}, commentErr
	}

	if itemStats == nil {
		itemStats = commentStats
	}
	if mode == "vector" || mode == "hybrid" {
		itemHits = filterGitHubHits(itemHits, opts, scope, afterUnix, hasAfter, beforeUnix, hasBefore)
		commentHits = filterGitHubHits(commentHits, opts, scope, afterUnix, hasAfter, beforeUnix, hasBefore)
	}
	maxPerThread := opts.MaxPerThread
	if maxPerThread <= 0 {
		maxPerThread = 2
	}
	commentHits = collapseHitsByThread(commentHits, topK, maxPerThread)
	merged := mergeRankedLists([][]Hit{itemHits, commentHits}, topK)
	return Response{
		Query:       opts.Query,
		Mode:        mode,
		ElapsedMs:   float64(time.Since(start).Microseconds()) / 1000.0,
		Hits:        merged,
		Explain:     itemExplain,
		HybridStats: itemStats,
	}, nil
}

// PhraseSearch runs exact phrase/proximity search over TreeDB text-v2 position
// lanes, optionally combined with scalar filters and MaxChunksPerParent.
func (e *Engine) PhraseSearch(ctx context.Context, opts PhraseOptions) (Response, error) {
	start := time.Now()
	topK := normalizeTopK(opts.TopK)
	colName := strings.ToLower(strings.TrimSpace(opts.Collection))
	if colName == "" {
		colName = "repo"
	}

	var col *collections.Collection
	var leaves []collections.HybridScalarFilter
	switch colName {
	case "repo", store.ColRepoChunks:
		col = e.store.RepoChunks
		if v := normalizeTopDirFilter(opts.TopDir); v != "" {
			leaves = append(leaves, collections.HybridScalarFilter{IndexName: "top_dir", Value: v})
		}
		if v := strings.TrimSpace(strings.TrimPrefix(opts.Ext, ".")); v != "" {
			leaves = append(leaves, collections.HybridScalarFilter{IndexName: "ext", Value: strings.ToLower(v)})
		}
	case "gh_items", "issues", "prs":
		col = e.store.GHItems
		if colName == "issues" {
			leaves = append(leaves, collections.HybridScalarFilter{IndexName: "kind", Value: "issue"})
		} else if colName == "prs" {
			leaves = append(leaves, collections.HybridScalarFilter{IndexName: "kind", Value: "pr"})
		}
		if opts.ExcludeBots {
			leaves = append(leaves, collections.HybridScalarFilter{IndexName: "is_bot", Value: false})
		}
		if v := strings.ToLower(strings.TrimSpace(opts.State)); v != "" {
			leaves = append(leaves, collections.HybridScalarFilter{IndexName: "state", Value: v})
		}
	case "gh_comments", "comments":
		col = e.store.GHComments
		if opts.ExcludeBots {
			leaves = append(leaves, collections.HybridScalarFilter{IndexName: "is_bot", Value: false})
		}
	default:
		return Response{}, fmt.Errorf("unsupported phrase collection %q (want repo, gh_items, or gh_comments)", opts.Collection)
	}

	resp := Response{Query: opts.Phrase, Mode: "phrase", Hits: []Hit{}}
	phraseQ := &collections.TextSearchPhraseQuery{Query: opts.Phrase, Slop: opts.Slop}

	maxPerParent := opts.MaxPerParent
	if maxPerParent <= 0 {
		maxPerParent = 2
	}

	if opts.Explain && len(leaves) == 0 {
		tResp, err := col.SearchText(collections.TextSearchOptions{
			IndexName:          store.TextIndexName,
			Phrase:             phraseQ,
			TopK:               topK,
			CandidateLimit:     32768,
			MaxPostingsScanned: 262144,
			IncludeDocuments:   true,
			Explain:            true,
		})
		if err == nil {
			resp.Explain = tResp.Explain
			resp.TextStats = &tResp.Stats
			hits := decodeTextResultsForCollection(col.Meta().Name, tResp.Results, opts.Phrase)
			if col == e.store.RepoChunks {
				hits = collapseCodeHits(hits, topK, maxPerParent)
			} else if col == e.store.GHComments {
				hits = collapseHitsByThread(hits, topK, maxPerParent)
			}
			resp.Hits = hits
			resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			return resp, nil
		}
		if !strings.Contains(err.Error(), "exceeded bounded phrase candidate generation") {
			return resp, err
		}
	}

	hOpts := collections.HybridSearchOptions{
		Context: ctx,
		TopK:    topK,
		Text: &collections.HybridTextQuery{
			IndexName:          store.TextIndexName,
			Phrase:             phraseQ,
			CandidateLimit:     4096,
			IncludeTextMatches: true,
		},
		MaxChunksPerParent: maxPerParent,
		IncludeDocuments:   true,
	}
	if len(leaves) > 0 {
		hOpts.ScalarFilter = buildScalarFilter(leaves)
		hOpts.ScalarFilterStrategy = collections.HybridScalarFilterStrategyIndexStatePostfilter
	}
	hResp, err := col.SearchHybrid(hOpts)
	if err == nil {
		resp.HybridStats = &hResp.Stats
		resp.Hits = decodeHybridResultsForCollection(col.Meta().Name, hResp.Results, opts.Phrase)
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}
	if !strings.Contains(err.Error(), "exceeded bounded phrase candidate generation") {
		return resp, err
	}

	// High-document-frequency fallback: when even the rarest term in the phrase
	// exceeds TreeDB's bounded positional phrase candidate cap, run Block-Max WAND
	// Operator=AND over sealed posting blocks and verify the exact ordered phrase
	// (within slop) on the top ranked candidates.
	poolTopK := min(200, max(64, topK*12))
	andOpts := collections.HybridSearchOptions{
		Context: ctx,
		TopK:    poolTopK,
		Text: &collections.HybridTextQuery{
			IndexName:          store.TextIndexName,
			Query:              opts.Phrase,
			Operator:           collections.TextSearchOperatorAND,
			CandidateLimit:     4096,
			IncludeTextMatches: true,
		},
		MaxChunksPerParent: maxPerParent,
		IncludeDocuments:   true,
	}
	if len(leaves) > 0 {
		andOpts.ScalarFilter = buildScalarFilter(leaves)
		andOpts.ScalarFilterStrategy = collections.HybridScalarFilterStrategyIndexStatePostfilter
	}
	andResp, andErr := col.SearchHybrid(andOpts)
	if andErr != nil {
		return resp, andErr
	}
	phraseTerms := tokenizeSimpleAlphaNum(opts.Phrase)
	matched := make([]collections.HybridSearchResult, 0, topK)
	for _, r := range andResp.Results {
		if len(r.Document) == 0 {
			continue
		}
		if docMatchesPhrase(col.Meta().Name, r.Document, phraseTerms, max(0, opts.Slop)) {
			r.Rank = len(matched) + 1
			matched = append(matched, r)
			if len(matched) >= topK {
				break
			}
		}
	}
	resp.HybridStats = &andResp.Stats
	resp.Notes = append(resp.Notes, "phrase_verified_via_and_candidates_high_df")
	resp.Hits = decodeHybridResultsForCollection(col.Meta().Name, matched, opts.Phrase)
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

// SearchUnified fans out across repo code/docs, GitHub issues, PRs, and comments concurrently.
func (e *Engine) SearchUnified(ctx context.Context, opts UnifiedOptions) (Response, error) {
	start := time.Now()
	if strings.TrimSpace(opts.Query) == "" {
		return Response{}, errors.New("query is required")
	}
	topK := normalizeTopK(opts.TopK)
	mode, err := e.resolveSearchMode(opts.Mode)
	if err != nil {
		return Response{}, err
	}
	wantRepo, wantIssues, wantPRs, wantComments := false, false, false, false
	if len(opts.Sources) == 0 {
		wantRepo, wantIssues, wantPRs, wantComments = true, true, true, true
	} else {
		for _, src := range opts.Sources {
			switch strings.ToLower(strings.TrimSpace(src)) {
			case "repo", "code":
				wantRepo = true
			case "issue", "issues":
				wantIssues = true
			case "pr", "prs":
				wantPRs = true
			case "comment", "comments":
				wantComments = true
			default:
				return Response{}, fmt.Errorf("unsupported source %q (want repo, issues, prs, or comments)", src)
			}
		}
	}
	maxPerParent := opts.MaxPerParent
	if maxPerParent <= 0 {
		maxPerParent = 2
	}

	var mu sync.Mutex
	var lists [][]Hit
	var firstErr error
	var wg sync.WaitGroup

	addList := func(hits []Hit, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil && firstErr == nil {
			firstErr = err
			return
		}
		if len(hits) > 0 {
			lists = append(lists, hits)
		}
	}

	if wantRepo {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.SearchCode(ctx, CodeOptions{
				Query:            opts.Query,
				Mode:             mode,
				Operator:         opts.Operator,
				QueryMode:        opts.QueryMode,
				TopK:             topK,
				MaxChunksPerFile: maxPerParent,
				Explain:          opts.Explain,
			})
			addList(r.Hits, err)
		}()
	}

	var ghScopes []string
	switch {
	case wantIssues && wantPRs && wantComments:
		ghScopes = []string{"all"}
	case wantIssues && wantPRs:
		ghScopes = []string{"issues", "prs"}
	case wantIssues && wantComments:
		ghScopes = []string{"issues", "comments"}
	case wantPRs && wantComments:
		ghScopes = []string{"prs", "comments"}
	case wantIssues:
		ghScopes = []string{"issues"}
	case wantPRs:
		ghScopes = []string{"prs"}
	case wantComments:
		ghScopes = []string{"comments"}
	}

	for _, sc := range ghScopes {
		scope := sc
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.SearchGitHub(ctx, GitHubOptions{
				Query:        opts.Query,
				Scope:        scope,
				Mode:         mode,
				Operator:     opts.Operator,
				QueryMode:    opts.QueryMode,
				ExcludeBots:  opts.ExcludeBots,
				TopK:         topK,
				MaxPerThread: maxPerParent,
				Explain:      opts.Explain,
			})
			addList(r.Hits, err)
		}()
	}

	wg.Wait()
	if firstErr != nil {
		return Response{}, firstErr
	}
	merged := mergeRankedLists(lists, topK)
	return Response{
		Query:     opts.Query,
		Mode:      mode,
		ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		Hits:      merged,
	}, nil
}

// FileChunkView is returned by GetFileContext.
type FileChunkView struct {
	Path         string `json:"path"`
	ChunkOrdinal int    `json:"chunk_ordinal"`
	ChunkCount   int    `json:"chunk_count"`
	Heading      string `json:"heading,omitempty"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
	Body         string `json:"body"`
}

// GetFileContext returns stored chunk(s) for a repo path, optionally filtered by
// ordinal (with ±neighbor expansion) or overlapping [startLine, endLine].
func (e *Engine) GetFileContext(path string, ordinal int, startLine, endLine int) ([]FileChunkView, error) {
	parentID := store.EncodeParentID(strings.TrimSpace(path))
	ids, err := e.store.RepoChunks.ChunkChildren([]byte(parentID))
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []FileChunkView{}, nil
	}
	var out []FileChunkView
	for idx, id := range ids {
		if ordinal >= 0 && (idx < ordinal-1 || idx > ordinal+1) {
			continue
		}
		raw, err := e.store.RepoChunks.Get(id)
		if err != nil || len(raw) == 0 {
			continue
		}
		var doc repoChunkDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			continue
		}
		if startLine > 0 && doc.Meta.EndLine < startLine {
			continue
		}
		if endLine > 0 && doc.Meta.StartLine > endLine {
			continue
		}
		out = append(out, FileChunkView{
			Path:         doc.Path,
			ChunkOrdinal: doc.ChunkOrdinal,
			ChunkCount:   doc.Meta.ChunkCount,
			Heading:      doc.Heading,
			StartLine:    doc.Meta.StartLine,
			EndLine:      doc.Meta.EndLine,
			Body:         doc.Body,
		})
	}
	return out, nil
}

// ThreadCommentView is one comment/review entry returned by GetGitHubThread.
type ThreadCommentView struct {
	ID          string `json:"id"`
	CommentKind string `json:"comment_kind"`
	Author      string `json:"author"`
	IsBot       bool   `json:"is_bot"`
	State       string `json:"state,omitempty"`
	ReviewPath  string `json:"review_path,omitempty"`
	ReviewLine  int    `json:"review_line,omitempty"`
	URL         string `json:"url"`
	CreatedAt   string `json:"created_at"`
	Body        string `json:"body"`
}

// ThreadView is returned by GetGitHubThread.
type ThreadView struct {
	Kind          string              `json:"kind"`
	Number        int                 `json:"number"`
	Title         string              `json:"title"`
	State         string              `json:"state"`
	Author        string              `json:"author"`
	URL           string              `json:"url"`
	Labels        []string            `json:"labels,omitempty"`
	FilesChanged  []string            `json:"files_changed,omitempty"`
	CreatedAt     string              `json:"created_at"`
	UpdatedAt     string              `json:"updated_at"`
	Body          string              `json:"body"`
	TotalComments int                 `json:"total_comments"`
	Offset        int                 `json:"offset"`
	Comments      []ThreadCommentView `json:"comments"`
}

// GetGitHubThread reconstructs an issue or PR body + chronological comments/reviews.
func (e *Engine) GetGitHubThread(number int, excludeBots bool, offset, limit int) (ThreadView, error) {
	if number <= 0 {
		return ThreadView{}, errors.New("number must be positive")
	}
	if limit <= 0 {
		limit = 30
	}
	if offset < 0 {
		offset = 0
	}
	itemIDs, err := e.store.GHItems.FindByIndexValue("number", int64(number))
	if err != nil {
		return ThreadView{}, err
	}
	if len(itemIDs) == 0 {
		return ThreadView{}, fmt.Errorf("github issue/PR #%d not found", number)
	}

	var itemDocs []ghItemDoc
	for _, id := range itemIDs {
		raw, err := e.store.GHItems.Get(id)
		if err != nil || len(raw) == 0 {
			continue
		}
		var d ghItemDoc
		if json.Unmarshal(raw, &d) == nil {
			itemDocs = append(itemDocs, d)
		}
	}
	if len(itemDocs) == 0 {
		return ThreadView{}, fmt.Errorf("github issue/PR #%d unreadable", number)
	}
	sort.Slice(itemDocs, func(i, j int) bool { return itemDocs[i].ChunkOrdinal < itemDocs[j].ChunkOrdinal })
	itemSpans := make([]textChunkSpan, len(itemDocs))
	for i, d := range itemDocs {
		itemSpans[i] = textChunkSpan{
			ordinal:   d.ChunkOrdinal,
			body:      d.Body,
			startRune: d.Meta.StartRune,
			endRune:   d.Meta.EndRune,
		}
	}
	reconstructedBody := reconstructChunkedText(itemSpans)
	head := itemDocs[0]

	// Load all comments belonging to this issue/PR via scalar index parent_number.
	cmIDs, err := e.store.GHComments.FindByIndexValue("parent_number", int64(number))
	if err != nil {
		return ThreadView{}, err
	}
	type cmGroup struct {
		meta   ghCommentMeta
		chunks []ghCommentDoc
	}
	byCM := make(map[string]*cmGroup)
	for _, id := range cmIDs {
		raw, err := e.store.GHComments.Get(id)
		if err != nil || len(raw) == 0 {
			continue
		}
		var d ghCommentDoc
		if json.Unmarshal(raw, &d) != nil {
			continue
		}
		if excludeBots && d.Meta.IsBot {
			continue
		}
		g := byCM[d.Meta.CommentID]
		if g == nil {
			g = &cmGroup{meta: d.Meta}
			byCM[d.Meta.CommentID] = g
		}
		g.chunks = append(g.chunks, d)
	}
	allComments := make([]ThreadCommentView, 0, len(byCM))
	for _, g := range byCM {
		sort.Slice(g.chunks, func(i, j int) bool { return g.chunks[i].ChunkOrdinal < g.chunks[j].ChunkOrdinal })
		cmSpans := make([]textChunkSpan, len(g.chunks))
		for i, ch := range g.chunks {
			cmSpans[i] = textChunkSpan{
				ordinal:   ch.ChunkOrdinal,
				body:      ch.Body,
				startRune: ch.Meta.StartRune,
				endRune:   ch.Meta.EndRune,
			}
		}
		allComments = append(allComments, ThreadCommentView{
			ID:          g.meta.CommentID,
			CommentKind: g.meta.CommentKind,
			Author:      g.meta.Author,
			IsBot:       g.meta.IsBot,
			State:       g.meta.State,
			ReviewPath:  g.meta.ReviewPath,
			ReviewLine:  g.meta.ReviewLine,
			URL:         g.meta.URL,
			CreatedAt:   time.Unix(g.meta.CreatedAt, 0).UTC().Format(time.RFC3339),
			Body:        reconstructChunkedText(cmSpans),
		})
	}
	sort.Slice(allComments, func(i, j int) bool {
		if allComments[i].CreatedAt != allComments[j].CreatedAt {
			return allComments[i].CreatedAt < allComments[j].CreatedAt
		}
		return allComments[i].ID < allComments[j].ID
	})

	total := len(allComments)
	page := allComments
	if offset >= len(page) {
		page = []ThreadCommentView{}
	} else {
		end := len(page)
		if offset < len(page) && limit < len(page)-offset {
			end = offset + limit
		}
		page = page[offset:end]
	}

	return ThreadView{
		Kind:          head.Meta.Kind,
		Number:        int(head.Meta.Number),
		Title:         head.Title,
		State:         head.Meta.State,
		Author:        head.Meta.Author,
		URL:           head.Meta.URL,
		Labels:        head.Meta.Labels,
		FilesChanged:  head.Meta.FilesChanged,
		CreatedAt:     time.Unix(head.Meta.CreatedAt, 0).UTC().Format(time.RFC3339),
		UpdatedAt:     time.Unix(head.Meta.UpdatedAt, 0).UTC().Format(time.RFC3339),
		Body:          reconstructedBody,
		TotalComments: total,
		Offset:        offset,
		Comments:      page,
	}, nil
}

func (e *Engine) runCollectionHybrid(
	ctx context.Context,
	col *collections.Collection,
	query string,
	qVec []float32,
	mode, operator, queryMode string,
	leaves []collections.HybridScalarFilter,
	topK, maxPerParent int,
) (collections.HybridSearchResponse, error) {
	candLimit := max(256, topK*16)
	if len(leaves) > 0 {
		candLimit = min(4096, max(2048, topK*64))
	}
	reqTopK := topK
	if len(leaves) > 0 && (mode == "vector" || mode == "hybrid") && len(qVec) > 0 {
		reqTopK = min(topK*10, 200)
	}
	hOpts := collections.HybridSearchOptions{
		Context:            ctx,
		TopK:               reqTopK,
		MaxChunksPerParent: maxPerParent,
		IncludeDocuments:   true,
	}
	if mode == "lexical" || mode == "hybrid" {
		hOpts.Text = &collections.HybridTextQuery{
			IndexName:          store.TextIndexName,
			Query:              query,
			QueryMode:          normalizeQueryMode(queryMode),
			Operator:           normalizeOperator(operator),
			CandidateLimit:     candLimit,
			IncludeTextMatches: true,
		}
	}
	if (mode == "vector" || mode == "hybrid") && len(qVec) > 0 {
		hOpts.Vector = &collections.HybridVectorQuery{
			IndexName:      store.VectorIndexName,
			Query:          qVec,
			CandidateLimit: candLimit,
			EfSearch:       64,
		}
	}
	if len(leaves) > 0 && hOpts.Vector == nil {
		hOpts.ScalarFilter = buildScalarFilter(leaves)
		hOpts.ScalarFilterStrategy = collections.HybridScalarFilterStrategyIndexStatePostfilter
	}
	return col.SearchHybrid(hOpts)
}

type repoChunkDoc struct {
	Path         string `json:"path"`
	Title        string `json:"title"`
	Heading      string `json:"heading"`
	Body         string `json:"body"`
	ChunkParent  string `json:"chunk_parent"`
	ChunkOrdinal int    `json:"chunk_ordinal"`
	Meta         struct {
		TopDir     string `json:"top_dir"`
		SubDir     string `json:"sub_dir"`
		Ext        string `json:"ext"`
		Lang       string `json:"lang"`
		StartLine  int    `json:"start_line"`
		EndLine    int    `json:"end_line"`
		ChunkCount int    `json:"chunk_count"`
		UpdatedAt  int64  `json:"updated_at"`
	} `json:"meta"`
}

type ghItemDoc struct {
	Title        string `json:"title"`
	LabelsText   string `json:"labels_text"`
	FilesChanged string `json:"files_changed"`
	Body         string `json:"body"`
	ChunkOrdinal int    `json:"chunk_ordinal"`
	Meta         struct {
		Kind         string   `json:"kind"`
		Number       int64    `json:"number"`
		State        string   `json:"state"`
		Author       string   `json:"author"`
		IsBot        bool     `json:"is_bot"`
		URL          string   `json:"url"`
		Labels       []string `json:"labels"`
		FilesChanged []string `json:"files_changed"`
		ChunkCount   int      `json:"chunk_count"`
		StartRune    int      `json:"start_rune"`
		EndRune      int      `json:"end_rune"`
		CreatedAt    int64    `json:"created_at"`
		UpdatedAt    int64    `json:"updated_at"`
	} `json:"meta"`
}

type ghCommentMeta struct {
	ParentKind   string `json:"parent_kind"`
	ParentNumber int64  `json:"parent_number"`
	ParentURL    string `json:"parent_url"`
	CommentID    string `json:"comment_id"`
	CommentKind  string `json:"comment_kind"`
	Author       string `json:"author"`
	IsBot        bool   `json:"is_bot"`
	State        string `json:"state"`
	ReviewPath   string `json:"review_path"`
	ReviewLine   int    `json:"review_line"`
	URL          string `json:"url"`
	ChunkCount   int    `json:"chunk_count"`
	StartRune    int    `json:"start_rune"`
	EndRune      int    `json:"end_rune"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

type ghCommentDoc struct {
	ReviewPath   string        `json:"review_path"`
	ParentTitle  string        `json:"parent_title"`
	Body         string        `json:"body"`
	ChunkOrdinal int           `json:"chunk_ordinal"`
	Meta         ghCommentMeta `json:"meta"`
}

func firstScoreKind(sources []collections.HybridSourceContribution) (string, []collections.HybridTextMatch) {
	if len(sources) == 0 {
		return "rrf", nil
	}
	if len(sources) == 1 {
		return string(sources[0].ScoreKind), sources[0].TextMatches
	}
	for _, s := range sources {
		if len(s.TextMatches) > 0 {
			return "rrf", s.TextMatches
		}
	}
	return "rrf", nil
}

func decodeRepoHybridResults(results []collections.HybridSearchResult, query string) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d repoChunkDoc
		if !r.DocumentFound || json.Unmarshal(r.Document, &d) != nil {
			continue
		}
		snip, terms := extractSnippet(d.Body, query)
		sk, tm := firstScoreKind(r.Sources)
		out = append(out, Hit{
			ID:           string(r.ID),
			Source:       "repo",
			Rank:         r.Rank,
			Score:        r.FusedScore,
			ScoreKind:    sk,
			Title:        d.Title,
			Path:         d.Path,
			Ext:          d.Meta.Ext,
			Lang:         d.Meta.Lang,
			Heading:      d.Heading,
			StartLine:    d.Meta.StartLine,
			EndLine:      d.Meta.EndLine,
			ChunkOrdinal: d.ChunkOrdinal,
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			Snippet:      snip,
			MatchedTerms: terms,
			TextMatches:  tm,
		})
	}
	return out
}

func decodeRepoTextResults(results []collections.TextSearchResult, query string) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d repoChunkDoc
		if len(r.Document) == 0 || json.Unmarshal(r.Document, &d) != nil {
			continue
		}
		snip, terms := extractSnippet(d.Body, query)
		if len(terms) == 0 {
			terms = r.MatchedTerms
		}
		out = append(out, Hit{
			ID:           string(r.DocumentID),
			Source:       "repo",
			Rank:         r.Rank,
			Score:        r.Score,
			ScoreKind:    string(r.ScoreKind),
			Title:        d.Title,
			Path:         d.Path,
			Ext:          d.Meta.Ext,
			Lang:         d.Meta.Lang,
			Heading:      d.Heading,
			StartLine:    d.Meta.StartLine,
			EndLine:      d.Meta.EndLine,
			ChunkOrdinal: d.ChunkOrdinal,
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			Snippet:      snip,
			MatchedTerms: terms,
		})
	}
	return out
}

func decodeGHItemHybridResults(results []collections.HybridSearchResult, query string) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghItemDoc
		if !r.DocumentFound || json.Unmarshal(r.Document, &d) != nil {
			continue
		}
		snip, terms := extractSnippet(d.Body, query)
		sk, tm := firstScoreKind(r.Sources)
		out = append(out, Hit{
			ID:           string(r.ID),
			Source:       d.Meta.Kind,
			Rank:         r.Rank,
			Score:        r.FusedScore,
			ScoreKind:    sk,
			Title:        d.Title,
			Number:       int(d.Meta.Number),
			State:        d.Meta.State,
			Author:       d.Meta.Author,
			IsBot:        d.Meta.IsBot,
			Labels:       d.Meta.Labels,
			URL:          d.Meta.URL,
			ChunkOrdinal: d.ChunkOrdinal,
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			Snippet:      snip,
			MatchedTerms: terms,
			TextMatches:  tm,
		})
	}
	return out
}

func decodeGHItemTextResults(results []collections.TextSearchResult, query string) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghItemDoc
		if len(r.Document) == 0 || json.Unmarshal(r.Document, &d) != nil {
			continue
		}
		snip, terms := extractSnippet(d.Body, query)
		out = append(out, Hit{
			ID:           string(r.DocumentID),
			Source:       d.Meta.Kind,
			Rank:         r.Rank,
			Score:        r.Score,
			ScoreKind:    string(r.ScoreKind),
			Title:        d.Title,
			Number:       int(d.Meta.Number),
			State:        d.Meta.State,
			Author:       d.Meta.Author,
			IsBot:        d.Meta.IsBot,
			Labels:       d.Meta.Labels,
			URL:          d.Meta.URL,
			ChunkOrdinal: d.ChunkOrdinal,
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			Snippet:      snip,
			MatchedTerms: terms,
		})
	}
	return out
}

func decodeGHCommentHybridResults(results []collections.HybridSearchResult, query string) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghCommentDoc
		if !r.DocumentFound || json.Unmarshal(r.Document, &d) != nil {
			continue
		}
		snip, terms := extractSnippet(d.Body, query)
		sk, tm := firstScoreKind(r.Sources)
		out = append(out, Hit{
			ID:           string(r.ID),
			Source:       "comment",
			Rank:         r.Rank,
			Score:        r.FusedScore,
			ScoreKind:    sk,
			Title:        d.ParentTitle,
			Number:       int(d.Meta.ParentNumber),
			Author:       d.Meta.Author,
			IsBot:        d.Meta.IsBot,
			CommentKind:  d.Meta.CommentKind,
			ReviewPath:   d.Meta.ReviewPath,
			ReviewLine:   d.Meta.ReviewLine,
			URL:          d.Meta.URL,
			ChunkOrdinal: d.ChunkOrdinal,
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			Snippet:      snip,
			MatchedTerms: terms,
			TextMatches:  tm,
		})
	}
	return out
}

func decodeGHCommentTextResults(results []collections.TextSearchResult, query string) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghCommentDoc
		if len(r.Document) == 0 || json.Unmarshal(r.Document, &d) != nil {
			continue
		}
		snip, terms := extractSnippet(d.Body, query)
		out = append(out, Hit{
			ID:           string(r.DocumentID),
			Source:       "comment",
			Rank:         r.Rank,
			Score:        r.Score,
			ScoreKind:    string(r.ScoreKind),
			Title:        d.ParentTitle,
			Number:       int(d.Meta.ParentNumber),
			Author:       d.Meta.Author,
			IsBot:        d.Meta.IsBot,
			CommentKind:  d.Meta.CommentKind,
			ReviewPath:   d.Meta.ReviewPath,
			ReviewLine:   d.Meta.ReviewLine,
			URL:          d.Meta.URL,
			ChunkOrdinal: d.ChunkOrdinal,
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			Snippet:      snip,
			MatchedTerms: terms,
		})
	}
	return out
}

func decodeHybridResultsForCollection(colName string, results []collections.HybridSearchResult, query string) []Hit {
	switch colName {
	case store.ColRepoChunks:
		return decodeRepoHybridResults(results, query)
	case store.ColGHItems:
		return decodeGHItemHybridResults(results, query)
	case store.ColGHComments:
		return decodeGHCommentHybridResults(results, query)
	default:
		return nil
	}
}

func decodeTextResultsForCollection(colName string, results []collections.TextSearchResult, query string) []Hit {
	switch colName {
	case store.ColRepoChunks:
		return decodeRepoTextResults(results, query)
	case store.ColGHItems:
		return decodeGHItemTextResults(results, query)
	case store.ColGHComments:
		return decodeGHCommentTextResults(results, query)
	default:
		return nil
	}
}

func collapseCodeHits(hits []Hit, topK, maxPerFile int) []Hit {
	counts := make(map[string]int)
	out := make([]Hit, 0, topK)
	for _, h := range hits {
		if counts[h.Path] >= maxPerFile {
			continue
		}
		counts[h.Path]++
		h.Rank = len(out) + 1
		out = append(out, h)
		if len(out) >= topK {
			break
		}
	}
	return out
}

func normalizeTopDirFilter(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "." {
		return "(root)"
	}
	return strings.Trim(v, "/")
}

func collapseHitsByThread(hits []Hit, topK, maxPerThread int) []Hit {
	if maxPerThread <= 0 {
		return hits
	}
	counts := make(map[int]int)
	out := make([]Hit, 0, min(len(hits), topK))
	for _, h := range hits {
		if h.Number > 0 {
			if counts[h.Number] >= maxPerThread {
				continue
			}
			counts[h.Number]++
		}
		h.Rank = len(out) + 1
		out = append(out, h)
		if len(out) >= topK {
			break
		}
	}
	return out
}

func hitMatchesCodeOpts(h Hit, cfg config.Config, opts CodeOptions) bool {
	parts := strings.Split(strings.TrimPrefix(h.Path, "./"), "/")
	topDir := "(root)"
	subDir := "(root)"
	if len(parts) >= 2 {
		topDir = parts[0]
		if len(parts) >= 3 {
			subDir = parts[0] + "/" + parts[1]
		} else {
			subDir = parts[0]
		}
	}
	if v := normalizeTopDirFilter(opts.TopDir); v != "" && topDir != v {
		return false
	}
	if v := normalizeTopDirFilter(opts.SubDir); v != "" && subDir != v {
		return false
	}
	if v := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.Ext), ".")); v != "" {
		ext := strings.ToLower(strings.TrimSpace(h.Ext))
		if ext == "" {
			ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(h.Path), "."))
			if ext == "" {
				ext = "none"
			}
		}
		if ext != v {
			return false
		}
	}
	if v := strings.ToLower(strings.TrimSpace(opts.Lang)); v != "" {
		lang := strings.ToLower(strings.TrimSpace(h.Lang))
		if lang == "" {
			_, classifiedLang, _, _ := cfg.ClassifyRepoFile(h.Path)
			lang = strings.ToLower(strings.TrimSpace(classifiedLang))
		}
		if lang != v {
			return false
		}
	}
	if v := strings.TrimSpace(opts.Path); v != "" && h.Path != v {
		return false
	}
	return true
}

func mergeRankedLists(lists [][]Hit, topK int) []Hit {
	nonEmpty := make([][]Hit, 0, len(lists))
	for _, l := range lists {
		if len(l) > 0 {
			nonEmpty = append(nonEmpty, l)
		}
	}
	if len(nonEmpty) == 0 {
		return []Hit{}
	}
	if len(nonEmpty) == 1 {
		out := nonEmpty[0]
		if len(out) > topK {
			out = out[:topK]
		}
		for i := range out {
			out[i].Rank = i + 1
		}
		return out
	}
	// Deterministic cross-collection RRF (k=60) so repo & GitHub results blend fairly.
	type entry struct {
		hit   Hit
		score float64
	}
	byID := make(map[string]*entry)
	const rrfK = 60.0
	for _, list := range nonEmpty {
		for idx, h := range list {
			key := h.Source + ":" + h.ID
			rrf := 1.0 / (rrfK + float64(idx+1))
			if cur, ok := byID[key]; ok {
				cur.score += rrf
			} else {
				byID[key] = &entry{hit: h, score: rrf}
			}
		}
	}
	merged := make([]entry, 0, len(byID))
	for _, e := range byID {
		merged = append(merged, *e)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].score != merged[j].score {
			return merged[i].score > merged[j].score
		}
		return merged[i].hit.ID < merged[j].hit.ID
	})
	if len(merged) > topK {
		merged = merged[:topK]
	}
	out := make([]Hit, len(merged))
	for i, m := range merged {
		m.hit.Rank = i + 1
		m.hit.Score = m.score
		m.hit.ScoreKind = "cross_source_rrf"
		out[i] = m.hit
	}
	return out
}

func formatUnix(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

func parseTimeFilter(raw string, endOfDay bool) (int64, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Unix(), true, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		if endOfDay {
			t = t.Add(24*time.Hour - time.Second)
		}
		return t.UTC().Unix(), true, nil
	}
	return 0, false, fmt.Errorf("invalid timestamp %q (use RFC3339 or YYYY-MM-DD)", raw)
}

func filterGitHubHits(hits []Hit, opts GitHubOptions, scope string, afterUnix int64, hasAfter bool, beforeUnix int64, hasBefore bool) []Hit {
	out := make([]Hit, 0, len(hits))
	for _, h := range hits {
		if scope == "issues" && h.Source != "issue" {
			continue
		}
		if scope == "prs" && h.Source != "pr" {
			continue
		}
		if opts.ExcludeBots && h.IsBot {
			continue
		}
		if v := strings.ToLower(strings.TrimSpace(opts.State)); v != "" && h.Source != "comment" && strings.ToLower(h.State) != v {
			continue
		}
		if v := strings.TrimSpace(opts.Author); v != "" && !strings.EqualFold(h.Author, v) {
			continue
		}
		if v := strings.ToLower(strings.TrimSpace(opts.CommentKind)); v != "" && h.Source == "comment" && strings.ToLower(h.CommentKind) != v {
			continue
		}
		if v := strings.TrimSpace(opts.Label); v != "" && h.Source != "comment" {
			found := false
			for _, lbl := range h.Labels {
				if strings.EqualFold(lbl, v) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		if opts.NumberMin > 0 && h.Number < opts.NumberMin {
			continue
		}
		if opts.NumberMax > 0 && h.Number > opts.NumberMax {
			continue
		}
		if (hasAfter || hasBefore) && h.UpdatedAt != "" {
			if t, err := time.Parse(time.RFC3339, h.UpdatedAt); err == nil {
				u := t.Unix()
				if hasAfter && u < afterUnix {
					continue
				}
				if hasBefore && u > beforeUnix {
					continue
				}
			}
		}
		h.Rank = len(out) + 1
		out = append(out, h)
	}
	return out
}

var conservativeStopWordSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(store.ConservativeStopWords))
	for _, w := range store.ConservativeStopWords {
		m[strings.ToLower(w)] = struct{}{}
	}
	return m
}()

func tokenizeSimpleAlphaNum(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if _, stop := conservativeStopWordSet[tok]; !stop {
			out = append(out, tok)
		}
	}
	for _, r := range s {
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return out
}

func textMatchesPhrase(text string, phraseTerms []string, slop int) bool {
	if len(phraseTerms) == 0 {
		return false
	}
	tokens := tokenizeSimpleAlphaNum(text)
	if len(tokens) < len(phraseTerms) {
		return false
	}
	var matchFrom func(ti, prevPos int) bool
	matchFrom = func(ti, prevPos int) bool {
		if ti == len(phraseTerms) {
			return true
		}
		limit := min(len(tokens)-1, prevPos+1+slop)
		for j := prevPos + 1; j <= limit; j++ {
			if tokens[j] == phraseTerms[ti] && matchFrom(ti+1, j) {
				return true
			}
		}
		return false
	}
	first := phraseTerms[0]
	for i := 0; i < len(tokens); i++ {
		if tokens[i] == first && matchFrom(1, i) {
			return true
		}
	}
	return false
}

func docMatchesPhrase(colName string, raw []byte, phraseTerms []string, slop int) bool {
	switch colName {
	case store.ColRepoChunks:
		var d repoChunkDoc
		if json.Unmarshal(raw, &d) != nil {
			return false
		}
		return textMatchesPhrase(d.Title, phraseTerms, slop) ||
			textMatchesPhrase(d.Heading, phraseTerms, slop) ||
			textMatchesPhrase(d.Path, phraseTerms, slop) ||
			textMatchesPhrase(d.Body, phraseTerms, slop)
	case store.ColGHItems:
		var d ghItemDoc
		if json.Unmarshal(raw, &d) != nil {
			return false
		}
		return textMatchesPhrase(d.Title, phraseTerms, slop) ||
			textMatchesPhrase(d.LabelsText, phraseTerms, slop) ||
			textMatchesPhrase(d.FilesChanged, phraseTerms, slop) ||
			textMatchesPhrase(d.Body, phraseTerms, slop)
	case store.ColGHComments:
		var d ghCommentDoc
		if json.Unmarshal(raw, &d) != nil {
			return false
		}
		return textMatchesPhrase(d.ParentTitle, phraseTerms, slop) ||
			textMatchesPhrase(d.ReviewPath, phraseTerms, slop) ||
			textMatchesPhrase(d.Body, phraseTerms, slop)
	default:
		return textMatchesPhrase(string(raw), phraseTerms, slop)
	}
}

type textChunkSpan struct {
	ordinal   int
	body      string
	startRune int
	endRune   int
}

func reconstructChunkedText(chunks []textChunkSpan) string {
	if len(chunks) == 0 {
		return ""
	}
	if len(chunks) == 1 {
		return chunks[0].body
	}
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].ordinal < chunks[j].ordinal })
	hasOffsets := false
	for _, ch := range chunks {
		if ch.endRune > 0 || ch.startRune > 0 {
			hasOffsets = true
			break
		}
	}
	var sb strings.Builder
	if !hasOffsets {
		for i, ch := range chunks {
			if i > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(ch.body)
		}
		return sb.String()
	}
	emitted := 0
	for i, ch := range chunks {
		runes := []rune(ch.body)
		if i == 0 {
			sb.WriteString(ch.body)
			emitted = ch.startRune + len(runes)
			if ch.endRune > emitted {
				emitted = ch.endRune
			}
			continue
		}
		if ch.startRune < emitted {
			skip := emitted - ch.startRune
			if skip >= len(runes) {
				continue
			}
			sb.WriteString(string(runes[skip:]))
			emitted = ch.startRune + len(runes)
		} else {
			sb.WriteString(ch.body)
			emitted = ch.startRune + len(runes)
		}
		if ch.endRune > emitted {
			emitted = ch.endRune
		}
	}
	return sb.String()
}
