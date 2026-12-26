package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zeebo/xxh3"
	"treedb.dev/collections"
	"treedb.dev/collections/chunking"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// Hit is one normalized search result across repo code/docs, GitHub issues,
// GitHub PRs, or GitHub comments/reviews.
type Hit struct {
	ID                     string                        `json:"id,omitempty"`
	Repo                   string                        `json:"repo,omitempty"`
	Source                 string                        `json:"source,omitempty"` // "repo", "issue", "pr", "comment"
	Rank                   int                           `json:"rank"`
	Score                  float64                       `json:"score,omitempty"`
	ScoreKind              string                        `json:"score_kind,omitempty"`
	Title                  string                        `json:"title,omitempty"`
	Path                   string                        `json:"path,omitempty"`
	Ext                    string                        `json:"ext,omitempty"`
	Lang                   string                        `json:"lang,omitempty"`
	Heading                string                        `json:"heading,omitempty"`
	StartLine              int                           `json:"start_line,omitempty"`
	EndLine                int                           `json:"end_line,omitempty"`
	StartPage              int                           `json:"start_page,omitempty"`
	EndPage                int                           `json:"end_page,omitempty"`
	PageLabel              string                        `json:"page_label,omitempty"`
	BBox                   *extract.BBox                 `json:"bbox,omitempty"`
	DocTitle               string                        `json:"doc_title,omitempty"`
	MediaKind              string                        `json:"media_kind,omitempty"`
	IsReferences           bool                          `json:"is_references,omitempty"`
	ChunkOrdinal           *int                          `json:"chunk_ordinal,omitempty"`
	ChunkCount             int                           `json:"chunk_count,omitempty"`
	Number                 int                           `json:"number,omitempty"`
	State                  string                        `json:"state,omitempty"`
	Author                 string                        `json:"author,omitempty"`
	IsBot                  bool                          `json:"is_bot,omitempty"`
	CommentKind            string                        `json:"comment_kind,omitempty"`
	ReviewPath             string                        `json:"review_path,omitempty"`
	ReviewLine             int                           `json:"review_line,omitempty"`
	Labels                 []string                      `json:"labels,omitempty"`
	URL                    string                        `json:"url,omitempty"`
	UpdatedAt              string                        `json:"updated_at,omitempty"`
	Snippet                string                        `json:"snippet,omitempty"`
	Body                   string                        `json:"body,omitempty"`
	Passage                string                        `json:"passage,omitempty"`
	PassageStartLine       int                           `json:"passage_start_line,omitempty"`
	PassageEndLine         int                           `json:"passage_end_line,omitempty"`
	Symbol                 string                        `json:"symbol,omitempty"`
	MatchedTerms           []string                      `json:"matched_terms,omitempty"`
	TextMatches            []collections.HybridTextMatch `json:"text_matches,omitempty"`
	MatchFields            []string                      `json:"match_fields,omitempty"`
	MatchLine              int                           `json:"match_line,omitempty"`
	MatchEndLine           int                           `json:"match_end_line,omitempty"`
	MatchCount             int                           `json:"match_count,omitempty"`
	MatchLines             []int                         `json:"match_lines,omitempty"`
	MoreChunksInFile       int                           `json:"more_chunks_in_file,omitempty"`
	MatchExcerpt           string                        `json:"match_excerpt,omitempty"`
	DuplicatePaths         []string                      `json:"duplicate_paths,omitempty"`
	OKFType                string                        `json:"okf_type,omitempty"`
	OKFTrust               string                        `json:"okf_trust,omitempty"`
	OKFStatus              string                        `json:"okf_status,omitempty"`
	OKFStale               bool                          `json:"okf_stale,omitempty"`
	OKFSupersededBy        string                        `json:"okf_superseded_by,omitempty"`
	contentHash            string
	okfIsConcept           bool
	okfBundle              string
	okfTags                []string
	okfRawStatus           string
	okfStaleAfter          int64
	okfHasStaleAfter       bool
	okfStaleMalformed      bool
	okfDeprecatedPenalized bool
	exactLiteralMatch      bool
	chunkKey               string
}

// ExactLiteralMatch reports whether this phrase_search hit contained the exact
// query literal substring (used to rank exact matches ahead of token-only hits).
func (h Hit) ExactLiteralMatch() bool { return h.exactLiteralMatch }

// ChunkIdentity returns the stable internal chunk identifier for this hit,
// preserved even when response_mode="locations" omits Hit.ID on the wire.
func (h Hit) ChunkIdentity() string { return hitChunkIdentity(h) }

func hitChunkIdentity(h Hit) string {
	if h.chunkKey != "" {
		return h.chunkKey
	}
	if h.ID != "" {
		return h.ID
	}
	if h.ChunkOrdinal != nil {
		return fmt.Sprintf("%s#%d", h.Path, *h.ChunkOrdinal)
	}
	return fmt.Sprintf("%s:%d:%d", h.Path, h.StartLine, h.EndLine)
}

// SnapshotInfo identifies the indexed repository and sync watermarks attached
// to search and context responses so callers can verify provenance inline.
type SnapshotInfo struct {
	Repo           string `json:"repo,omitempty"`
	PackTag        string `json:"pack_tag,omitempty"`
	IndexedHeadSHA string `json:"indexed_head_sha,omitempty"`
	RepoSyncedAt   string `json:"repo_synced_at,omitempty"`
	GitHubSyncedAt string `json:"github_synced_at,omitempty"`
	VerifiedCommit string `json:"verified_commit,omitempty"`
	BaseCommit     string `json:"base_commit,omitempty"`
	OverlayFiles   int    `json:"overlay_files,omitempty"`
	Drift          *bool  `json:"drift,omitempty"`
}

// ResultStats reports rank, parent-collapse, post-filter, and truncation
// counters on search responses.
type ResultStats struct {
	ReturnedHits             int  `json:"returned_hits"`
	UniqueParents            int  `json:"unique_parents"`
	CandidatesEvaluated      int  `json:"candidates_evaluated,omitempty"`
	OmittedByParentCap       int  `json:"omitted_by_parent_cap,omitempty"`
	OmittedByPostFilter      int  `json:"omitted_by_post_filter,omitempty"`
	Truncated                bool `json:"truncated"`
	CandidateBudgetExhausted bool `json:"candidate_budget_exhausted"`
}

// Response is returned by all search endpoints.
type Response struct {
	Query                       string                         `json:"query"`
	Mode                        string                         `json:"mode"`
	ElapsedMs                   float64                        `json:"elapsed_ms"`
	Snapshot                    *SnapshotInfo                  `json:"snapshot,omitempty"`
	Snapshots                   []SnapshotInfo                 `json:"snapshots,omitempty"`
	Stats                       *ResultStats                   `json:"stats,omitempty"`
	Hits                        []Hit                          `json:"hits"`
	Explain                     *collections.TextSearchExplain `json:"explain,omitempty"`
	HybridStats                 *collections.HybridSearchStats `json:"hybrid_stats,omitempty"`
	TextStats                   *collections.TextSearchStats   `json:"text_stats,omitempty"`
	Notes                       []string                       `json:"notes,omitempty"`
	phraseMatchedChunksByParent map[string]map[string]struct{}
}

// CodeOptions filters repo_chunks search.
type CodeOptions struct {
	Query                      string   `json:"query"`
	Queries                    []string `json:"queries,omitempty"`     // batch queries (up to 6) searched in parallel in one call
	Ref                        string   `json:"ref,omitempty"`         // optional git commit SHA/ref for commit-exact fail-closed search
	Mode                       string   `json:"mode,omitempty"`        // "lexical" (default), "hybrid", "vector"
	VectorMode                 string   `json:"vector_mode,omitempty"` // "quantized_rerank" (default), "exact"
	Operator                   string   `json:"operator,omitempty"`    // "or" (default), "and"
	QueryMode                  string   `json:"query_mode,omitempty"`  // "literal" (default), "boolean"
	Fuzzy                      string   `json:"fuzzy,omitempty"`       // "auto" (default), "off", "variants"
	TopDir                     string   `json:"top_dir,omitempty"`
	SubDir                     string   `json:"sub_dir,omitempty"`
	Ext                        string   `json:"ext,omitempty"`
	Lang                       string   `json:"lang,omitempty"`
	Path                       string   `json:"path,omitempty"`
	PathPrefix                 string   `json:"path_prefix,omitempty"`
	PathGlob                   string   `json:"path_glob,omitempty"`
	ExcludeTests               bool     `json:"exclude_tests,omitempty"`
	Author                     string   `json:"author,omitempty"`
	PageMin                    int      `json:"page_min,omitempty"`
	PageMax                    int      `json:"page_max,omitempty"`
	TopK                       int      `json:"top_k,omitempty"`
	MaxChunksPerFile           int      `json:"max_chunks_per_file,omitempty"`
	ResponseMode               string   `json:"response_mode,omitempty"`     // "compact" (default), "passage", "chunk"
	MaxPassageRunes            int      `json:"max_passage_runes,omitempty"` // default 900 (clamped 120..4000)
	DedupeContent              *bool    `json:"dedupe_content,omitempty"`    // default true: collapse verbatim duplicate/mirror hits
	Explain                    bool     `json:"explain,omitempty"`
	internalFetchTopK          int
	internalSkipArchivePenalty bool
	internalDeferRefCollapse   bool
}

// GitHubOptions filters gh_items and/or gh_comments search.
type GitHubOptions struct {
	Query           string `json:"query"`
	Scope           string `json:"scope,omitempty"`       // "all" (default), "issues", "prs", "comments"
	Mode            string `json:"mode,omitempty"`        // "lexical" (default), "hybrid", "vector"
	VectorMode      string `json:"vector_mode,omitempty"` // "quantized_rerank" (default), "exact"
	Operator        string `json:"operator,omitempty"`    // "or" (default), "and"
	QueryMode       string `json:"query_mode,omitempty"`  // "literal" (default), "boolean"
	Fuzzy           string `json:"fuzzy,omitempty"`       // "auto" (default), "off", "variants"
	State           string `json:"state,omitempty"`       // "open", "closed", "merged"
	Author          string `json:"author,omitempty"`
	ExcludeBots     bool   `json:"exclude_bots,omitempty"`
	Label           string `json:"label,omitempty"`
	CommentKind     string `json:"comment_kind,omitempty"` // "issue_comment", "review", "review_comment"
	NumberMin       int    `json:"number_min,omitempty"`
	NumberMax       int    `json:"number_max,omitempty"`
	UpdatedAfter    string `json:"updated_after,omitempty"`  // RFC3339 or YYYY-MM-DD
	UpdatedBefore   string `json:"updated_before,omitempty"` // RFC3339 or YYYY-MM-DD
	TopK            int    `json:"top_k,omitempty"`
	MaxPerThread    int    `json:"max_per_thread,omitempty"`
	ResponseMode    string `json:"response_mode,omitempty"`     // "compact" (default), "passage", "chunk"
	MaxPassageRunes int    `json:"max_passage_runes,omitempty"` // default 900 (clamped 120..4000)
	Explain         bool   `json:"explain,omitempty"`
}

// PhraseOptions configures exact phrase/proximity search over TreeDB text-v2 positions.
type PhraseOptions struct {
	Phrase                     string   `json:"phrase,omitempty"`
	Phrases                    []string `json:"phrases,omitempty"` // batch exact phrases (up to 6) searched in one call
	Ref                        string   `json:"ref,omitempty"`     // optional git commit SHA/ref for commit-exact fail-closed search (collection=repo)
	Slop                       int      `json:"slop,omitempty"`
	Collection                 string   `json:"collection,omitempty"` // "repo" (default), "gh_items", "gh_comments"
	TopDir                     string   `json:"top_dir,omitempty"`
	Ext                        string   `json:"ext,omitempty"`
	ExcludeBots                bool     `json:"exclude_bots,omitempty"`
	ExcludeTests               bool     `json:"exclude_tests,omitempty"`
	State                      string   `json:"state,omitempty"`
	BodyOnly                   bool     `json:"body_only,omitempty"`
	ExactLiteral               bool     `json:"exact_literal,omitempty"`
	DedupeContent              bool     `json:"dedupe_content,omitempty"`
	TopK                       int      `json:"top_k,omitempty"`
	MaxPerParent               int      `json:"max_per_parent,omitempty"`
	ResponseMode               string   `json:"response_mode,omitempty"`     // "locations", "compact" (default), "passage", "chunk"
	MaxPassageRunes            int      `json:"max_passage_runes,omitempty"` // default 900 (clamped 120..4000)
	Explain                    bool     `json:"explain,omitempty"`
	internalFetchTopK          int
	internalOverlay            *commitOverlay
	internalTrackMatchedChunks bool
}

// UnifiedOptions searches across repo files, GitHub issues, PRs, and comments concurrently.
type UnifiedOptions struct {
	Query           string   `json:"query"`
	Queries         []string `json:"queries,omitempty"`     // batch queries (up to 6) searched in parallel in one call
	Ref             string   `json:"ref,omitempty"`         // optional git commit SHA/ref for commit-exact fail-closed repo search
	Sources         []string `json:"sources,omitempty"`     // default ["repo","issues","prs","comments"]
	Mode            string   `json:"mode,omitempty"`        // "lexical" (default), "hybrid", "vector"
	VectorMode      string   `json:"vector_mode,omitempty"` // "quantized_rerank" (default), "exact"
	Operator        string   `json:"operator,omitempty"`
	QueryMode       string   `json:"query_mode,omitempty"`
	Fuzzy           string   `json:"fuzzy,omitempty"` // "auto" (default), "off", "variants"
	ExcludeBots     bool     `json:"exclude_bots,omitempty"`
	Author          string   `json:"author,omitempty"`
	PageMin         int      `json:"page_min,omitempty"`
	PageMax         int      `json:"page_max,omitempty"`
	TopK            int      `json:"top_k,omitempty"`
	MaxPerParent    int      `json:"max_per_parent,omitempty"`
	ResponseMode    string   `json:"response_mode,omitempty"`     // "compact" (default), "passage", "chunk"
	MaxPassageRunes int      `json:"max_passage_runes,omitempty"` // default 900 (clamped 120..4000)
	DedupeContent   *bool    `json:"dedupe_content,omitempty"`    // default true: collapse verbatim duplicate/mirror repo hits
	Explain         bool     `json:"explain,omitempty"`
}

// Engine executes searches against a Store using TreeDB text-v2, hybrid, and snippet APIs.
type Engine struct {
	store         *store.Store
	enclosingSpan atomic.Pointer[EnclosingSpanFunc]
	overlays      *engineOverlayView
}

func NewEngine(st *store.Store) *Engine {
	return NewEngineWithOverlayCache(st, SharedCommitOverlayCache())
}

// NewEngineWithOverlayCache constructs an Engine wired to an explicit commit
// overlay cache (or nil to disable commit-overlay caching), preserving isolated
// cache injection for unit tests with custom byte budgets or TTLs.
func NewEngineWithOverlayCache(st *store.Store, cache *CommitOverlayCache) *Engine {
	eng := &Engine{
		store: st,
	}
	eng.SetOverlayCache(cache)
	if st != nil && st.RepoSymbols != nil {
		eng.SetEnclosingSpanFunc(eng.defaultEnclosingSpan)
	}
	return eng
}

// SetOverlayCache configures the commit overlay cache used by e (or disables
// caching when cache is nil). Configure before starting concurrent queries.
func (e *Engine) SetOverlayCache(cache *CommitOverlayCache) {
	if e == nil {
		return
	}
	if cache == nil {
		e.overlays = nil
		return
	}
	var repoDir, scope string
	if e.store != nil {
		cfg := e.store.Config()
		repoDir = strings.TrimSpace(cfg.RepoDir)
		scope = buildEngineOverlayScope(cfg)
	}
	e.overlays = &engineOverlayView{
		cache:     cache,
		store:     e.store,
		repoDir:   canonicalOverlayPath(repoDir),
		repoScope: scope,
	}
	e.pruneStaleOverlaysIfNeeded()
}

// OverlayCache returns the CommitOverlayCache wired to e, or nil if disabled.
func (e *Engine) OverlayCache() *CommitOverlayCache {
	if e == nil || e.overlays == nil {
		return nil
	}
	return e.overlays.cache
}

// SetEnclosingSpanFunc attaches an optional symbol-span resolver used by
// response_mode="passage" to snap passages cleanly to enclosing AST symbol spans.
// Safe for concurrent use with active searches.
func (e *Engine) SetEnclosingSpanFunc(fn EnclosingSpanFunc) {
	if e == nil {
		return
	}
	if fn == nil {
		e.enclosingSpan.Store(nil)
		return
	}
	e.enclosingSpan.Store(&fn)
}

func (e *Engine) getEnclosingSpanFunc() EnclosingSpanFunc {
	if e == nil {
		return nil
	}
	if ptr := e.enclosingSpan.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

func (e *Engine) currentSnapshot() *SnapshotInfo {
	if e == nil || e.store == nil {
		return nil
	}
	cfg := e.store.Config()
	snap := &SnapshotInfo{
		PackTag: strings.TrimSpace(cfg.PackTag),
	}
	var repoRec, ghRec store.SyncStateRecord
	hasRepoRec := false
	if rec, ok, err := e.store.GetSyncState("repo"); err == nil && ok {
		repoRec = rec
		hasRepoRec = true
		snap.IndexedHeadSHA = rec.HeadSHA
		if !rec.SyncedAt.IsZero() {
			snap.RepoSyncedAt = rec.SyncedAt.UTC().Format(time.RFC3339)
		}
		e.maybePruneStaleOverlays(cfg.RepoDir, rec)
	}
	if rec, ok, err := e.store.GetSyncState("github"); err == nil && ok {
		ghRec = rec
		if !rec.SyncedAt.IsZero() {
			snap.GitHubSyncedAt = rec.SyncedAt.UTC().Format(time.RFC3339)
		}
	}
	// Prefer persisted sync-state repository identity over runtime config so a
	// store opened read-only with a different --github-repo flag still labels
	// results with the repository that was actually indexed.
	switch {
	case strings.TrimSpace(ghRec.GitHubRepo) != "":
		snap.Repo = strings.TrimSpace(ghRec.GitHubRepo)
	case strings.TrimSpace(repoRec.GitHubRepo) != "":
		snap.Repo = strings.TrimSpace(repoRec.GitHubRepo)
	case strings.TrimSpace(cfg.GitHubRepo) != "":
		snap.Repo = strings.TrimSpace(cfg.GitHubRepo)
	case hasRepoRec && strings.TrimSpace(repoRec.RepoDir) != "":
		snap.Repo = filepath.Base(repoRec.RepoDir)
	case strings.TrimSpace(cfg.RepoDir) != "":
		snap.Repo = filepath.Base(cfg.RepoDir)
	}
	return snap
}

// CountUniqueParents returns the number of distinct parent documents (files or
// GitHub threads, scoped by Repo when set) represented in hits.
func CountUniqueParents(hits []Hit) int { return countUniqueParents(hits) }

func countUniqueParents(hits []Hit) int {
	if len(hits) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(hits))
	for _, h := range hits {
		var key string
		if h.Source == "repo" {
			key = "repo:" + h.Path
		} else if h.Number > 0 {
			key = fmt.Sprintf("gh:%d", h.Number)
		} else {
			key = h.Source + ":" + h.ID
		}
		if h.Repo != "" {
			key = h.Repo + "\x00" + key
		}
		seen[key] = struct{}{}
	}
	return len(seen)
}

func buildResultStats(
	hits []Hit,
	candidatesEvaluated int,
	omittedByParentCap int,
	omittedByPostFilter int,
	hasMoreAfterTopK bool,
	budgetExhausted bool,
) *ResultStats {
	truncated := hasMoreAfterTopK || budgetExhausted
	return &ResultStats{
		ReturnedHits:             len(hits),
		UniqueParents:            countUniqueParents(hits),
		CandidatesEvaluated:      candidatesEvaluated,
		OmittedByParentCap:       omittedByParentCap,
		OmittedByPostFilter:      omittedByPostFilter,
		Truncated:                truncated,
		CandidateBudgetExhausted: budgetExhausted,
	}
}

func hybridStatsSummary(st *collections.HybridSearchStats, candLimit int) (evaluated int, afterFilter int, collapseRej int, truncated bool, budgetHit bool) {
	if st == nil {
		return 0, 0, 0, false, false
	}
	evaluated = int(st.TextCandidatesScored)
	if evaluated == 0 {
		evaluated = int(st.TextCandidatesReturned)
	}
	if evaluated == 0 {
		evaluated = int(st.VectorCandidatesExamined)
	}
	if evaluated == 0 {
		evaluated = int(st.VectorCandidatesReturned)
	}
	afterFilter = int(st.CandidatesAfterFilter)
	collapseRej = int(st.CollapseRejections)
	blockMaxScorePruned := st.TextBlockMaxThresholds > 0 && st.TextPostingBlocksSkipped > st.TextScalarPostingBlocksSkipped
	truncated = st.Truncated > st.CollapseRejections || blockMaxScorePruned
	if st.CandidateBudgetStopReason == collections.HybridCandidateBudgetStopReasonRequestedBudgetReached {
		budgetHit = true
	}
	if st.TextCandidatesRequested > 0 && st.TextCandidatesReturned >= st.TextCandidatesRequested {
		budgetHit = true
	}
	if st.VectorCandidatesRequested > 0 && st.VectorCandidatesReturned >= st.VectorCandidatesRequested {
		budgetHit = true
	}
	if candLimit > 0 && (int(st.TextCandidatesReturned) >= candLimit || int(st.VectorCandidatesReturned) >= candLimit) {
		budgetHit = true
	}
	if st.ScalarFilterProbeTruncated > 0 {
		budgetHit = true
	}
	return evaluated, afterFilter, collapseRej, truncated, budgetHit
}

func intPtr(v int) *int {
	return &v
}

func chunkOrdinalPtr(ordinal, chunkCount int, docID string) *int {
	if chunkCount > 0 || ordinal > 0 || strings.Contains(docID, "#") {
		return intPtr(ordinal)
	}
	return nil
}

func appendUniqueNotes(dst []string, src ...string) []string {
	for _, note := range src {
		if note == "" {
			continue
		}
		dst = appendUniqueString(dst, note)
	}
	return dst
}

// defaultDirectTextCandidateBudget returns bounded candidate/postings limits for
// direct Collection.SearchText calls (Explain paths). CandidateLimit here is the
// candidate-generation ceiling before fail-closed (with a small TopK heap so
// Block-Max WAND prunes aggressively), while MaxPostingsScanned matches TreeDB's
// 1<<20 default so multi-term natural-language OR queries do not prematurely trip
// OR->AND retries.
func defaultDirectTextCandidateBudget(topK int) (candLimit int, maxPostings int) {
	candLimit = max(4096, topK*64)
	maxPostings = max(1<<20, candLimit*256)
	return candLimit, maxPostings
}

// defaultHybridTextCandidateBudget returns bounded candidate/postings limits for
// collections.HybridTextQuery. Note that gomap maps HybridTextQuery.CandidateLimit
// to the underlying Block-Max WAND TopK heap size (and automatically raises the
// internal scan CandidateLimit to max(8192, requested*64)), so keeping candLimit
// compact preserves WAND block skipping while MaxPostingsScanned=1<<20 matches
// TreeDB's default postings budget.
func defaultHybridTextCandidateBudget(topK int, filtered bool) (candLimit int, maxPostings int) {
	candLimit = max(256, topK*16)
	if filtered {
		candLimit = max(1024, topK*40)
	}
	maxPostings = max(1<<20, candLimit*256)
	return candLimit, maxPostings
}

func isLexicalBudgetError(err error) bool {
	if err == nil {
		return false
	}
	if !errors.Is(err, collections.ErrTextIndexUnavailable) && !errors.Is(err, collections.ErrHybridSearchIndexUnavailable) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "exceeded bounded candidate generation") ||
		strings.Contains(msg, "postings_scan_limit_exceeded") ||
		strings.Contains(msg, "candidate_limit_exceeded")
}

func isColumnGraphRebuildNeededError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// gomap#6057 online incremental HNSW overlay serves exact float32 only while
	// quantized_rerank requires rebuilt quantized graph assets; treat both as a
	// rebuild-needed window for hybrid lexical fallback.
	if strings.Contains(msg, "hnsw_search_pack_v1 search supports only exact no-document mode") ||
		strings.Contains(msg, "online_delta serves exact float32 only") {
		return true
	}
	if !errors.Is(err, collections.ErrHybridSearchIndexUnavailable) && !errors.Is(err, collections.ErrVectorIndexSearchUnavailable) {
		return false
	}
	return strings.Contains(msg, "column_graph_rebuild_needed") ||
		strings.Contains(msg, "exceeded OnlineDeltaMaxVectors") ||
		strings.Contains(msg, "compact or rebuild index")
}

func filterSingleDigitTokens(query string) (string, bool) {
	var kept []string
	removed := false
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		tok := query[start:end]
		start = -1
		if len(tok) == 1 && tok[0] >= '0' && tok[0] <= '9' {
			removed = true
			return
		}
		kept = append(kept, tok)
	}
	for i, r := range query {
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
		} else {
			flush(i)
		}
	}
	flush(len(query))
	if !removed || len(kept) == 0 {
		return "", false
	}
	return strings.Join(kept, " "), true
}

func searchTextWithBudgetRetry(col *collections.Collection, opts collections.TextSearchOptions) (collections.TextSearchResponse, []string, error) {
	finalize := func(r collections.TextSearchResponse, notes []string, err error) (collections.TextSearchResponse, []string, error) {
		if err == nil && opts.IncludeDocuments {
			if mErr := doccodec.MaterializeTextResults(col, r.Results); mErr != nil {
				return r, notes, mErr
			}
		}
		return r, notes, err
	}
	resp, err := col.SearchText(opts)
	if err == nil {
		return finalize(resp, nil, nil)
	}
	if opts.Phrase != nil || opts.QueryMode != collections.TextSearchQueryModeLiteral || !isLexicalBudgetError(err) {
		return resp, nil, err
	}
	var notes []string
	curResp, curErr := resp, err
	if opts.QueryMode == collections.TextSearchQueryModeLiteral &&
		opts.Operator == collections.TextSearchOperatorOR {
		andOpts := opts
		andOpts.Operator = collections.TextSearchOperatorAND
		andResp, andErr := col.SearchText(andOpts)
		notes = append(notes, "lexical_or_budget_retried_with_and")
		if andErr == nil {
			if len(andResp.Results) == 0 {
				if filtered, ok := filterSingleDigitTokens(opts.Query); ok {
					filtOpts := opts
					filtOpts.Query = filtered
					filtOpts.Operator = collections.TextSearchOperatorOR
					if filtResp, filtErr := col.SearchText(filtOpts); filtErr == nil {
						notes = append(notes, "lexical_or_budget_filtered_single_digit_tokens")
						return finalize(filtResp, notes, nil)
					}
				}
			}
			return finalize(andResp, notes, nil)
		}
		curResp, curErr = andResp, andErr
	}
	if isLexicalBudgetError(curErr) {
		expOpts := opts
		expOpts.CandidateLimit = max(131072, opts.CandidateLimit*16)
		expOpts.MaxPostingsScanned = max(2<<20, opts.MaxPostingsScanned*2)
		if expOpts.CandidateLimit > opts.CandidateLimit || expOpts.MaxPostingsScanned > opts.MaxPostingsScanned {
			expResp, expErr := col.SearchText(expOpts)
			if expErr == nil {
				notes = appendUniqueNotes(notes, "lexical_budget_retried_expanded")
				return finalize(expResp, notes, nil)
			}
			curResp, curErr = expResp, expErr
		}
	}
	return curResp, notes, curErr
}

func searchHybridWithRetry(col *collections.Collection, opts collections.HybridSearchOptions) (collections.HybridSearchResponse, error) {
	return searchHybridWithRetryFunc(col, opts, func(attemptOpts collections.HybridSearchOptions) (collections.HybridSearchResponse, error) {
		return col.SearchHybrid(attemptOpts)
	})
}

func searchHybridWithRetryFunc(
	col *collections.Collection,
	opts collections.HybridSearchOptions,
	run func(collections.HybridSearchOptions) (collections.HybridSearchResponse, error),
) (collections.HybridSearchResponse, error) {
	const (
		maxAttempts     = 8
		maxLateRetryDur = 150 * time.Millisecond
	)
	baseCtx := opts.Context
	var (
		retryDeadline time.Time
		resp          collections.HybridSearchResponse
		err           error
		lastErr       error
	)
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if baseCtx != nil {
			if ctxErr := baseCtx.Err(); ctxErr != nil {
				return collections.HybridSearchResponse{}, ctxErr
			}
		}
		attemptOpts := opts
		var (
			retryCtx context.Context
			cancel   context.CancelFunc
		)
		// Preserve attempts 0..2 immediately under the caller's context
		// (matching the previous 3-attempt behavior) so slow queries interrupted
		// by concurrent writes keep full caller-deadline coverage. Apply
		// backoff and the 150 ms helper budget to later retries (attempt >= 3).
		if attempt >= 3 {
			if retryDeadline.IsZero() {
				retryDeadline = time.Now().Add(maxLateRetryDur)
			}
			remaining := time.Until(retryDeadline)
			if remaining <= 0 {
				return resp, lastErr
			}
			delay := time.Duration(attempt-2) * 2 * time.Millisecond
			if delay > remaining {
				delay = remaining
			}
			timer := time.NewTimer(delay)
			if baseCtx != nil {
				select {
				case <-baseCtx.Done():
					timer.Stop()
					return collections.HybridSearchResponse{}, baseCtx.Err()
				case <-timer.C:
				}
			} else {
				<-timer.C
			}
			if time.Until(retryDeadline) <= 0 {
				return resp, lastErr
			}
			parent := baseCtx
			if parent == nil {
				parent = context.Background()
			}
			retryCtx, cancel = context.WithDeadline(parent, retryDeadline)
			attemptOpts.Context = retryCtx
		}
		resp, err = run(attemptOpts)
		retryTimedOut := retryCtx != nil && errors.Is(retryCtx.Err(), context.DeadlineExceeded)
		if cancel != nil {
			cancel()
		}
		if err == nil || !errors.Is(err, collections.ErrHybridSearchStaleIndex) {
			if err != nil && retryTimedOut &&
				isPureContextDeadlineExceeded(err) &&
				(baseCtx == nil || baseCtx.Err() == nil) {
				return resp, lastErr
			}
			if err == nil && opts.IncludeDocuments && col != nil {
				if mErr := doccodec.MaterializeHybridResults(col, resp.Results); mErr != nil {
					return resp, mErr
				}
			}
			return resp, err
		}
		lastErr = err
	}
	return resp, err
}

// isPureContextDeadlineExceeded reports whether err represents exclusively
// context.DeadlineExceeded (possibly wrapped), returning false for composite
// joined errors that carry any additional failure such as a read-view close error.
func isPureContextDeadlineExceeded(err error) bool {
	if err == nil {
		return false
	}
	if err == context.DeadlineExceeded {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		errs := multi.Unwrap()
		if len(errs) == 0 {
			return false
		}
		for _, sub := range errs {
			if !isPureContextDeadlineExceeded(sub) {
				return false
			}
		}
		return true
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return isPureContextDeadlineExceeded(wrapped)
	}
	return false
}

func searchHybridWithBudgetRetry(col *collections.Collection, opts collections.HybridSearchOptions) (collections.HybridSearchResponse, []string, error) {
	resp, err := searchHybridWithRetry(col, opts)
	if err == nil {
		return resp, nil, nil
	}
	if opts.Text == nil || opts.Text.Phrase != nil || opts.Text.QueryMode != collections.TextSearchQueryModeLiteral || !isLexicalBudgetError(err) {
		return resp, nil, err
	}
	var notes []string
	curResp, curErr := resp, err
	if opts.Text.QueryMode == collections.TextSearchQueryModeLiteral &&
		opts.Text.Operator == collections.TextSearchOperatorOR {
		andOpts := opts
		andText := *opts.Text
		andText.Operator = collections.TextSearchOperatorAND
		andOpts.Text = &andText
		andResp, andErr := searchHybridWithRetry(col, andOpts)
		notes = append(notes, "lexical_or_budget_retried_with_and")
		if andErr == nil {
			if andResp.Stats.TextCandidatesReturned == 0 {
				if filtered, ok := filterSingleDigitTokens(opts.Text.Query); ok {
					filtOpts := opts
					filtText := *opts.Text
					filtText.Query = filtered
					filtText.Operator = collections.TextSearchOperatorOR
					filtOpts.Text = &filtText
					if filtResp, filtErr := searchHybridWithRetry(col, filtOpts); filtErr == nil {
						notes = append(notes, "lexical_or_budget_filtered_single_digit_tokens")
						return filtResp, notes, nil
					}
				}
			}
			return andResp, notes, nil
		}
		curResp, curErr = andResp, andErr
	}
	if isLexicalBudgetError(curErr) {
		// One bounded step-up retry for ubiquitous high-DF terms (e.g. searching
		// a repo's own name). Uses gomap's HybridTextQuery.ScanCandidateLimit so
		// CandidateLimit (the Block-Max WAND top-K heap) stays compact while the
		// internal text-v2 scoring ceiling expands to 262,144.
		expOpts := opts
		expText := *opts.Text
		expText.ScanCandidateLimit = max(262144, opts.Text.ScanCandidateLimit*4)
		expText.MaxPostingsScanned = max(2<<20, opts.Text.MaxPostingsScanned*2)
		if expText.ScanCandidateLimit > opts.Text.ScanCandidateLimit || expText.MaxPostingsScanned > opts.Text.MaxPostingsScanned {
			expOpts.Text = &expText
			expResp, expErr := searchHybridWithRetry(col, expOpts)
			if expErr == nil {
				notes = appendUniqueNotes(notes, "lexical_budget_retried_expanded")
				return expResp, notes, nil
			}
			curResp, curErr = expResp, expErr
		}
	}
	return curResp, notes, curErr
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

// effectiveOperator resolves the query boolean operator. When the caller leaves
// operator unset in literal mode and supplies a single whitespace-free compound
// identifier (without pipe '|' alternation) that the collection's persisted analyzer
// splits into >= 2 distinct terms (e.g. "ComputeBellCHSH" or "nested_dir_token_44201"),
// default to AND so the search requires all parts of the identifier instead of
// matching every document with any single subtoken. Single-term / duplicate-stem
// inputs (e.g. "test_testing"), pipe-separated queries ("a|b|c"), and multi-word
// natural-language queries keep OR by default so fuzzy expansion and Block-Max WAND
// remain active.
func effectiveOperator(rawOp, query string, qMode collections.TextSearchQueryMode, spec store.TextAnalyzerSpec) collections.TextSearchOperator {
	if strings.TrimSpace(rawOp) != "" {
		return normalizeOperator(rawOp)
	}
	if qMode == collections.TextSearchQueryModeLiteral {
		trimmed := strings.TrimSpace(query)
		if trimmed != "" && !strings.ContainsFunc(trimmed, unicode.IsSpace) && !strings.ContainsRune(trimmed, '|') {
			toks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, trimmed)
			if err == nil && len(toks) >= 2 {
				first := toks[0].Term
				for _, tok := range toks[1:] {
					if tok.Term != first {
						return collections.TextSearchOperatorAND
					}
				}
			}
		}
	}
	return collections.TextSearchOperatorOR
}

func normalizeQueryMode(mode string) collections.TextSearchQueryMode {
	if strings.EqualFold(strings.TrimSpace(mode), "boolean") {
		return collections.TextSearchQueryModeBoolean
	}
	return collections.TextSearchQueryModeLiteral
}

const embeddingBackfillNote = "embedding_backfill_in_progress: using lexical search until background GPU embeddings complete"

var errVectorBackfillPending = errors.New(`vector search unavailable while background GPU embedding backfill is in progress; omit mode or use mode="lexical"`)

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

func (e *Engine) resolveVectorMode(requested string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(requested))
	if m == "" {
		return e.store.Config().Embedding.EffectiveVectorMode(), nil
	}
	switch m {
	case config.VectorModeQuantizedRerank, config.VectorModeExact:
		return m, nil
	default:
		return "", fmt.Errorf("unsupported vector_mode %q (want %q or %q)", requested, config.VectorModeQuantizedRerank, config.VectorModeExact)
	}
}

var vectorSearchBufPool = sync.Pool{
	New: func() any {
		return new(collections.VectorIndexSearchBuffer)
	},
}

func defaultVectorCandidateBudget(reqTopK int, hasFilter bool) (candLimit, efSearch, rerankCands int) {
	if hasFilter {
		candLimit = max(reqTopK, min(2048, max(512, reqTopK*16)))
		efSearch = max(candLimit, min(2048, max(512, candLimit)))
		rerankCands = candLimit
		return candLimit, efSearch, rerankCands
	}
	candLimit = max(reqTopK, min(256, max(64, reqTopK*4)))
	efSearch = max(candLimit, min(384, max(128, candLimit*2)))
	rerankCands = candLimit
	return candLimit, efSearch, rerankCands
}

func buildVectorSearchOptions(qVec []float32, vectorCandLimit, efSearch, rerankCands int, vectorMode string) collections.VectorIndexSearchOptions {
	if efSearch <= 0 {
		efSearch = max(128, vectorCandLimit*2)
	}
	if rerankCands < vectorCandLimit {
		rerankCands = vectorCandLimit
	}
	opts := collections.VectorIndexSearchOptions{
		IndexName: store.VectorIndexName,
		Query:     qVec,
		TopK:      vectorCandLimit,
		EfSearch:  efSearch,
		StatsMode: collections.VectorIndexSearchStatsModeProduction,
	}
	if vectorMode == config.VectorModeQuantizedRerank {
		opts.QueryMode = collections.VectorIndexQueryModeQuantizedRerank
		opts.QuantizedIndexName = store.VectorQuantizedIndexName
		opts.QuantizedRerankCandidates = rerankCands
	}
	return opts
}

const (
	rrfFusionK = 60.0
	// Slight lexical edge (1.02 vs 1.00) ensures exact lexical rank-1 beats
	// vector-only rank-1 on ties (1.02/61 > 1.00/61) while keeping top semantic
	// vector matches in the top-3 instead of burying them beneath 30 lexical ranks.
	hybridTextRRFWeight   = 1.02
	hybridVectorRRFWeight = 1.0
)

func normalizeFuzzyMode(raw string) (collections.TextSearchFuzzyMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return collections.TextSearchFuzzyAuto, nil
	case "off", "none", "false":
		return collections.TextSearchFuzzyOff, nil
	case "variants":
		return collections.TextSearchFuzzyVariants, nil
	default:
		return "", fmt.Errorf("unsupported fuzzy mode %q (want auto, off, or variants)", raw)
	}
}

type vectorHybridRequest struct {
	col                *collections.Collection
	mode               string // "vector" or "hybrid"
	vectorMode         string // "quantized_rerank" or "exact"
	query              string
	queryMode          collections.TextSearchQueryMode
	operator           collections.TextSearchOperator
	fuzzy              collections.TextSearchFuzzyMode
	qVec               []float32
	embedFn            func(context.Context) ([]float32, error)
	lexicalSearchFn    func(*collections.Collection, collections.HybridSearchOptions) (collections.HybridSearchResponse, []string, error)
	textCandLimit      int
	textMaxPostings    int
	vectorCandLimit    int
	efSearch           int
	rerankCands        int
	topK               int
	maxChunksPerParent int
}

type ownedVectorCandidate struct {
	id    string
	score float64
}

func chunkParentFromID(docID string) string {
	if idx := strings.LastIndexByte(docID, '#'); idx > 0 {
		return docID[:idx]
	}
	return docID
}

func chunkParentBytesFromID(docID []byte) []byte {
	if idx := bytes.LastIndexByte(docID, '#'); idx > 0 {
		return docID[:idx]
	}
	return docID
}

func isRetryablePreparedVectorErr(err error, st collections.VectorIndexSearchStats) bool {
	return errors.Is(err, collections.ErrVectorIndexSearchUnavailable) &&
		(st.QuantizedAssetClosed > 0 || st.HNSWSearchPackClosed > 0 ||
			st.QuantizedAssetStale > 0 || st.HNSWSearchPackStale > 0)
}

func executeVectorOrHybridSearch(ctx context.Context, req vectorHybridRequest) (collections.HybridSearchResponse, []string, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return collections.HybridSearchResponse{}, nil, err
		}
	}
	// An empty collection (e.g. gh_items / gh_comments in --no-github stores that
	// have never been synced or rebuilt) has zero lexical or vector candidates.
	if ts, err := req.col.TextIndexStatus(store.TextIndexName); err == nil && ts.Ready && !ts.FailClosed && ts.LiveDocuments == 0 {
		return collections.HybridSearchResponse{
			Results: []collections.HybridSearchResult{},
		}, nil, nil
	}

	var (
		tResp    collections.HybridSearchResponse
		tNotes   []string
		tErr     error
		vecCands []ownedVectorCandidate
		vStats   collections.VectorIndexSearchStats
		embedErr error
		vErr     error
		wg       sync.WaitGroup
	)

	// Vector leg: in hybrid mode when no precomputed vector was provided, run
	// query embedding inside this goroutine so embedding HTTP/compute overlaps
	// with lexical WAND search from t=0. Uses TreeDB's promoted 0-alloc
	// SearchVectorIndexWithBuffer (Production stats mode) uniformly for both
	// quantized_rerank and exact, with a bounded 2-attempt retry on transient
	// prepared-cache close/stale races.
	wg.Add(1)
	go func() {
		defer wg.Done()
		qVec := req.qVec
		if len(qVec) == 0 {
			if req.embedFn == nil {
				embedErr = errors.New("vector query embedding is required")
				return
			}
			var err error
			qVec, err = req.embedFn(ctx)
			if err != nil {
				embedErr = err
				return
			}
			if len(qVec) == 0 {
				embedErr = errors.New("query embedder returned empty vector")
				return
			}
		}
		vOpts := buildVectorSearchOptions(qVec, req.vectorCandLimit, req.efSearch, req.rerankCands, req.vectorMode)
		const maxVectorAttempts = 2
		for attempt := 0; attempt < maxVectorAttempts; attempt++ {
			if ctx != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					vErr = ctxErr
					return
				}
			}
			buf := vectorSearchBufPool.Get().(*collections.VectorIndexSearchBuffer)
			buf.Reset()
			vResp, err := req.col.SearchVectorIndexWithBuffer(vOpts, buf)
			vStats = vResp.Stats
			if err == nil {
				// Copy buffer-aliased IDs into owned strings before releasing buf.
				vecCands = make([]ownedVectorCandidate, len(vResp.Results))
				for i, r := range vResp.Results {
					vecCands[i] = ownedVectorCandidate{
						id:    string(r.ID),
						score: r.Score,
					}
				}
				buf.Reset()
				vectorSearchBufPool.Put(buf)
				vErr = nil
				return
			}
			buf.Reset()
			vectorSearchBufPool.Put(buf)
			vErr = err
			if !isRetryablePreparedVectorErr(err, vStats) {
				return
			}
		}
	}()

	// Lexical leg (hybrid mode only): text-only compact search with zero doc reads.
	if req.mode == "hybrid" {
		lexicalSearch := req.lexicalSearchFn
		if lexicalSearch == nil {
			lexicalSearch = searchHybridWithBudgetRetry
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			tResp, tNotes, tErr = lexicalSearch(req.col, collections.HybridSearchOptions{
				Context:          ctx,
				TopK:             req.textCandLimit,
				ResultMode:       collections.HybridResultModeCompact,
				IncludeDocuments: false,
				Text: &collections.HybridTextQuery{
					IndexName:          store.TextIndexName,
					Query:              req.query,
					QueryMode:          req.queryMode,
					Operator:           req.operator,
					Fuzzy:              req.fuzzy,
					CandidateLimit:     req.textCandLimit,
					MaxPostingsScanned: req.textMaxPostings,
					IncludeTextMatches: true,
				},
			})
		}()
	}

	wg.Wait()
	notes := appendUniqueNotes(nil, tNotes...)
	lexicalFallback := false
	vectorFallback := false
	if embedErr != nil {
		return collections.HybridSearchResponse{}, notes, embedErr
	}
	if vErr != nil {
		if req.mode == "hybrid" && isColumnGraphRebuildNeededError(vErr) {
			if tErr != nil {
				return collections.HybridSearchResponse{}, notes, tErr
			}
			lexicalFallback = true
			notes = appendUniqueNotes(notes, "vector_index_rebuilding_fallback_to_lexical")
		} else {
			return collections.HybridSearchResponse{}, notes, vErr
		}
	}
	if tErr != nil {
		if req.mode == "hybrid" && vErr == nil && isLexicalBudgetError(tErr) {
			vectorFallback = true
			notes = appendUniqueNotes(notes, "lexical_budget_exhausted_vector_fallback")
		} else {
			return collections.HybridSearchResponse{}, notes, tErr
		}
	}

	type fusedEntry struct {
		id         string
		fusedScore float64
		sources    []collections.HybridSourceContribution
		hasText    bool
		hasVector  bool
	}

	var (
		fused            []*fusedEntry
		fusionTextOnly   int
		fusionVectorOnly int
		fusionBoth       int
		fusionMethod     collections.HybridFusionMethod
	)

	if lexicalFallback {
		fused = make([]*fusedEntry, len(tResp.Results))
		for i, r := range tResp.Results {
			sources := r.Sources
			if len(sources) == 0 {
				sources = []collections.HybridSourceContribution{{
					Source:      collections.HybridCandidateSourceText,
					IndexName:   store.TextIndexName,
					SourceRank:  i + 1,
					Score:       r.FusedScore,
					ScoreKind:   collections.HybridScoreKindBM25F,
					FusionScore: r.FusedScore,
				}}
			}
			fused[i] = &fusedEntry{
				id:         string(r.ID),
				fusedScore: r.FusedScore,
				sources:    sources,
				hasText:    true,
			}
		}
		fusionTextOnly = len(tResp.Results)
	} else if req.mode == "vector" || vectorFallback {
		fused = make([]*fusedEntry, len(vecCands))
		for i, vc := range vecCands {
			fused[i] = &fusedEntry{
				id:         vc.id,
				fusedScore: vc.score,
				sources: []collections.HybridSourceContribution{{
					Source:      collections.HybridCandidateSourceVector,
					IndexName:   store.VectorIndexName,
					SourceRank:  i + 1,
					Score:       vc.score,
					ScoreKind:   collections.HybridScoreKindVectorSimilarity,
					FusionScore: vc.score,
				}},
				hasVector: true,
			}
		}
		fusionVectorOnly = len(vecCands)
	} else {
		fusionMethod = collections.HybridFusionMethodWeightedRRF
		byID := make(map[string]*fusedEntry, len(tResp.Results)+len(vecCands))
		fused = make([]*fusedEntry, 0, len(tResp.Results)+len(vecCands))
		for i, r := range tResp.Results {
			id := string(r.ID)
			rank := i + 1
			rrf := hybridTextRRFWeight / (rrfFusionK + float64(rank))
			var contrib collections.HybridSourceContribution
			if len(r.Sources) > 0 {
				contrib = r.Sources[0]
				contrib.SourceRank = rank
				contrib.FusionScore = rrf
			} else {
				contrib = collections.HybridSourceContribution{
					Source:      collections.HybridCandidateSourceText,
					IndexName:   store.TextIndexName,
					SourceRank:  rank,
					Score:       r.FusedScore,
					ScoreKind:   collections.HybridScoreKindBM25F,
					FusionScore: rrf,
				}
			}
			entry := &fusedEntry{
				id:         id,
				fusedScore: rrf,
				sources:    []collections.HybridSourceContribution{contrib},
				hasText:    true,
			}
			byID[id] = entry
			fused = append(fused, entry)
		}
		for i, vc := range vecCands {
			rank := i + 1
			rrf := hybridVectorRRFWeight / (rrfFusionK + float64(rank))
			contrib := collections.HybridSourceContribution{
				Source:      collections.HybridCandidateSourceVector,
				IndexName:   store.VectorIndexName,
				SourceRank:  rank,
				Score:       vc.score,
				ScoreKind:   collections.HybridScoreKindVectorSimilarity,
				FusionScore: rrf,
			}
			if entry, ok := byID[vc.id]; ok {
				entry.fusedScore += rrf
				entry.sources = append(entry.sources, contrib)
				entry.hasVector = true
			} else {
				entry = &fusedEntry{
					id:         vc.id,
					fusedScore: rrf,
					sources:    []collections.HybridSourceContribution{contrib},
					hasVector:  true,
				}
				byID[vc.id] = entry
				fused = append(fused, entry)
			}
		}
		for _, entry := range fused {
			switch {
			case entry.hasText && entry.hasVector:
				fusionBoth++
			case entry.hasText:
				fusionTextOnly++
			default:
				fusionVectorOnly++
			}
		}
		sort.Slice(fused, func(i, j int) bool {
			if fused[i].fusedScore != fused[j].fusedScore {
				return fused[i].fusedScore > fused[j].fusedScore
			}
			return fused[i].id < fused[j].id
		})
	}

	// Apply MaxChunksPerParent before document materialization.
	kept := make([]*fusedEntry, 0, min(req.topK, len(fused)))
	var parentCounts map[string]int
	if req.maxChunksPerParent > 0 {
		parentCounts = make(map[string]int, min(req.topK, len(fused)))
	}
	collapseRejections := 0
	truncatedCount := 0
	for _, entry := range fused {
		if req.maxChunksPerParent > 0 {
			parent := chunkParentFromID(entry.id)
			if parentCounts[parent] >= req.maxChunksPerParent {
				collapseRejections++
				continue
			}
			if len(kept) >= req.topK {
				truncatedCount++
				continue
			}
			parentCounts[parent]++
		} else if len(kept) >= req.topK {
			truncatedCount++
			continue
		}
		kept = append(kept, entry)
	}

	fetchIDs := make([][]byte, len(kept))
	for i, entry := range kept {
		fetchIDs[i] = []byte(entry.id)
	}
	fetched, fetchStats, err := fetchProjectedDocs(ctx, req.col, fetchIDs)
	if err != nil {
		return collections.HybridSearchResponse{}, notes, err
	}

	results := make([]collections.HybridSearchResult, len(kept))
	for i, entry := range kept {
		var doc []byte
		found := false
		if i < len(fetched) && fetched[i].Found {
			doc = fetched[i].Document
			found = true
		}
		results[i] = collections.HybridSearchResult{
			ID:            []byte(entry.id),
			Rank:          i + 1,
			FusedScore:    entry.fusedScore,
			Sources:       entry.sources,
			Document:      doc,
			DocumentFound: found,
		}
	}

	stats := tResp.Stats
	if !lexicalFallback {
		stats.VectorCandidatesRequested = uint64(max(0, req.vectorCandLimit))
		stats.VectorCandidateBudgetEffective = uint64(max(0, req.vectorCandLimit))
		stats.VectorCandidatesReturned = uint64(len(vecCands))
		stats.VectorCandidatesExamined = max(
			vStats.Candidates,
			vStats.VisitedNodes,
			vStats.CandidateFetches,
			vStats.ScoreBatchCandidates,
			vStats.PreparedScoreCalls,
			vStats.QuantizedScoreCalls,
			vStats.QuantizedRerankExactScoreCalls,
		)
		stats.VectorEdgesVisited = max(
			vStats.VisitedEdges,
			vStats.Edges,
			vStats.UpperLayerEdgeVisits+vStats.Layer0EdgeVisits,
		)
		if vStats.ColumnGraphReceipt.Available {
			receipt := vStats.ColumnGraphReceipt
			stats.VectorRoute = &receipt
		}
		stats.VectorQuantizedScoreCalls = vStats.QuantizedScoreCalls
		stats.VectorQuantizedCodeBytesRead = vStats.QuantizedCodeBytesRead
		stats.VectorQuantizedRerankCandidates = vStats.QuantizedRerankCandidates
		stats.VectorQuantizedRerankExactScoreCalls = vStats.QuantizedRerankExactScoreCalls
		stats.VectorPackedExactScoreCalls = vStats.PackedExactScoreCalls
		stats.VectorPackedExactScoreCandidates = vStats.PackedExactScoreCandidates
		stats.VectorPackedExactVectorBytesRead = vStats.PackedExactVectorBytesRead
		stats.CandidatesFused = uint64(len(tResp.Results) + len(vecCands))
		if vStats.CandidateRows > uint64(len(vecCands)) {
			stats.Truncated += vStats.CandidateRows - uint64(len(vecCands))
		}
	} else {
		stats.CandidatesFused = uint64(len(tResp.Results))
	}
	stats.CandidatesAfterFusion = uint64(len(fused))
	stats.FusionTextOnly = uint64(fusionTextOnly)
	stats.FusionVectorOnly = uint64(fusionVectorOnly)
	stats.FusionBoth = uint64(fusionBoth)
	stats.CollapseRejections = uint64(collapseRejections)
	stats.CandidatesAfterFilter = uint64(len(fused))
	stats.DocumentsFetched = fetchStats.DocumentsFetched
	stats.DocumentsMissing = fetchStats.DocumentsMissing
	stats.EmbeddingOutputBytes = fetchStats.EmbeddingOutputBytes
	stats.Truncated += uint64(truncatedCount)

	plan := tResp.Plan
	if fusionMethod != "" {
		plan.FusionMethod = fusionMethod
	}
	return collections.HybridSearchResponse{
		Results: results,
		Plan:    plan,
		Stats:   stats,
	}, notes, nil
}

func excludeEmbeddingFetchOpts(ctx context.Context, col *collections.Collection) collections.DocumentFetchOptions {
	return doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, col)
}

func fetchProjectedDocs(ctx context.Context, col *collections.Collection, ids [][]byte) ([]collections.DocumentFetchResult, collections.DocumentMaterializationStats, error) {
	if len(ids) == 0 {
		return nil, collections.DocumentMaterializationStats{}, nil
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, collections.DocumentMaterializationStats{}, err
	}
	defer view.Close()
	return fetchProjectedDocsFromView(ctx, col, view, ids)
}

func fetchProjectedDocsFromView(ctx context.Context, col *collections.Collection, view *collections.CollectionReadView, ids [][]byte) ([]collections.DocumentFetchResult, collections.DocumentMaterializationStats, error) {
	if len(ids) == 0 || view == nil {
		return nil, collections.DocumentMaterializationStats{}, nil
	}
	resp, err := view.FetchDocumentsByID(ids, excludeEmbeddingFetchOpts(ctx, col))
	if err != nil {
		return nil, resp.Stats, err
	}
	if err := doccodec.MaterializeFetchResults(col, resp.Results); err != nil {
		return nil, resp.Stats, err
	}
	return resp.Results, resp.Stats, nil
}

func chunkChildrenFromReadView(view *collections.CollectionReadView, parentID string) ([][]byte, error) {
	if view == nil {
		return nil, errors.New("collection read view is nil")
	}
	if err := chunking.ValidateParentID(parentID); err != nil {
		return nil, err
	}
	type childEntry struct {
		id  []byte
		ord int
	}
	var children []childEntry
	if err := view.VisitIndexValueIDs("chunk_parent", parentID, func(id []byte) error {
		idStr := string(id)
		parsedParent, ord, ok := chunking.ParseChildID(idStr)
		if !ok || parsedParent != parentID {
			return fmt.Errorf("collections: chunk child %q does not match parent %q", idStr, parentID)
		}
		cp := make([]byte, len(id))
		copy(cp, id)
		children = append(children, childEntry{id: cp, ord: ord})
		return nil
	}); err != nil {
		return nil, err
	}
	sort.Slice(children, func(i, j int) bool {
		return children[i].ord < children[j].ord
	})
	out := make([][]byte, len(children))
	for i, ch := range children {
		out[i] = ch.id
	}
	return out, nil
}

func (e *Engine) embedQuery(ctx context.Context, query string) ([]float32, error) {
	if prefix := e.store.QueryPrefix(); prefix != "" {
		return e.store.EmbedQuery(ctx, prefix+query)
	}
	return e.store.EmbedQuery(ctx, query)
}

func (e *Engine) embedQueryBatch(ctx context.Context, queries []string) ([][]float32, error) {
	if len(queries) == 0 {
		return nil, nil
	}
	prefix := e.store.QueryPrefix()
	if prefix == "" {
		return e.store.EmbedQueryBatch(ctx, queries)
	}
	prefixed := make([]string, len(queries))
	for i, q := range queries {
		prefixed[i] = prefix + q
	}
	return e.store.EmbedQueryBatch(ctx, prefixed)
}

func dedupeBatchQueries(primary string, queries []string, maxCount int) []string {
	seen := make(map[string]struct{}, len(queries)+1)
	out := make([]string, 0, len(queries)+1)
	add := func(raw string) {
		q := strings.TrimSpace(raw)
		if q == "" {
			return
		}
		key := strings.ToLower(q)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, q)
	}
	if primary != "" {
		add(primary)
	}
	for _, q := range queries {
		add(q)
		if len(out) >= maxCount {
			break
		}
	}
	return out
}

func mergeBatchResponses(start time.Time, uniqueQueries []string, mode string, topK int, maxPerParent int, dedupeContent bool, responseMode string, subResults []Response, baseNotes []string) Response {
	if maxPerParent <= 0 {
		maxPerParent = 2
	}
	locUniqueFile := strings.EqualFold(strings.TrimSpace(responseMode), ResponseModeLocations) && maxPerParent == 1
	type mergedHit struct {
		hit     Hit
		matches int
	}
	byKey := make(map[string]int, topK)
	entries := make([]mergedHit, 0, topK)
	var unionByParent map[string]map[string]struct{}
	addUnionChunk := func(parentID, chunkID string) {
		if parentID == "" || chunkID == "" {
			return
		}
		if unionByParent == nil {
			unionByParent = make(map[string]map[string]struct{})
		}
		set := unionByParent[parentID]
		if set == nil {
			set = make(map[string]struct{})
			unionByParent[parentID] = set
		}
		set[chunkID] = struct{}{}
	}
	var snap *SnapshotInfo
	notes := appendUniqueNotes(nil, baseNotes...)
	sumCands, sumOmitCap, sumOmitPost := 0, 0, 0
	anySubTrunc, anyBudgetHit := false, false
	for _, subRes := range subResults {
		if snap == nil {
			snap = subRes.Snapshot
		}
		notes = appendUniqueNotes(notes, subRes.Notes...)
		if subRes.Stats != nil {
			sumCands += subRes.Stats.CandidatesEvaluated
			sumOmitCap += subRes.Stats.OmittedByParentCap
			sumOmitPost += subRes.Stats.OmittedByPostFilter
			if subRes.Stats.Truncated {
				anySubTrunc = true
			}
			if subRes.Stats.CandidateBudgetExhausted {
				anyBudgetHit = true
			}
		}
		if mode == "phrase" && len(subRes.phraseMatchedChunksByParent) > 0 {
			for parentID, chunkSet := range subRes.phraseMatchedChunksByParent {
				for ck := range chunkSet {
					addUnionChunk(parentID, ck)
				}
			}
		}
		for _, h := range subRes.Hits {
			if mode == "phrase" && h.Source == "repo" && h.Path != "" {
				addUnionChunk(store.EncodeParentID(h.Path), hitChunkIdentity(h))
			}
			var key string
			if h.Path != "" {
				key = h.Path
				if !locUniqueFile {
					if h.MatchLine > 0 {
						key = fmt.Sprintf("%s#%d", h.Path, h.MatchLine)
					} else {
						key = fmt.Sprintf("%s#%d#%d", h.Path, h.StartLine, h.EndLine)
					}
				}
			} else if locUniqueFile && h.Number > 0 {
				key = fmt.Sprintf("gh:%d", h.Number)
			} else {
				key = fmt.Sprintf("%s:%d:%s:%s", h.Source, h.Number, h.ID, h.URL)
			}
			if idx, exists := byKey[key]; exists {
				entries[idx].matches++
				if h.Score > entries[idx].hit.Score {
					entries[idx].hit.Score = h.Score
				}
				for _, dp := range h.DuplicatePaths {
					if dp != "" && dp != entries[idx].hit.Path {
						entries[idx].hit.DuplicatePaths = appendUniqueString(entries[idx].hit.DuplicatePaths, dp)
					}
				}
			} else {
				byKey[key] = len(entries)
				entries = append(entries, mergedHit{hit: h, matches: 1})
			}
		}
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].matches != entries[j].matches {
			return entries[i].matches > entries[j].matches
		}
		iTest := isTestSourcePath(entries[i].hit.Path)
		jTest := isTestSourcePath(entries[j].hit.Path)
		if iTest != jTest {
			return !iTest
		}
		return entries[i].hit.Score > entries[j].hit.Score
	})
	merged := make([]Hit, len(entries))
	for i, ent := range entries {
		merged[i] = ent.hit
	}
	if dedupeContent && len(merged) > 1 {
		preDedup := merged
		usePassageHash := strings.EqualFold(strings.TrimSpace(responseMode), ResponseModePassage)
		var omittedDedup int
		merged, omittedDedup = dedupeCodeHits(merged, usePassageHash)
		sumOmitPost += omittedDedup
		if mode == "phrase" && omittedDedup > 0 && len(unionByParent) > 0 {
			surviving := make(map[string]map[string]struct{}, len(merged))
			for _, h := range merged {
				if h.Source != "repo" || h.Path == "" {
					continue
				}
				p := store.EncodeParentID(h.Path)
				if surviving[p] == nil {
					surviving[p] = make(map[string]struct{})
				}
				surviving[p][hitChunkIdentity(h)] = struct{}{}
			}
			for _, h := range preDedup {
				if h.Source != "repo" || h.Path == "" {
					continue
				}
				p := store.EncodeParentID(h.Path)
				ck := hitChunkIdentity(h)
				if _, kept := surviving[p][ck]; !kept {
					delete(unionByParent[p], ck)
				}
			}
		}
	}
	if maxPerParent > 0 && len(merged) > 0 {
		parentCounts := make(map[string]int, len(merged))
		capped := make([]Hit, 0, len(merged))
		for _, h := range merged {
			var parentKey string
			if h.Path != "" {
				parentKey = "repo:" + h.Path
			} else if h.Number > 0 {
				parentKey = fmt.Sprintf("gh:%d", h.Number)
			}
			if parentKey != "" {
				if parentCounts[parentKey] >= maxPerParent {
					sumOmitCap++
					continue
				}
				parentCounts[parentKey]++
			}
			capped = append(capped, h)
		}
		merged = capped
	}
	totalEntries := len(merged)
	more := totalEntries > topK
	if more {
		merged = merged[:topK]
	}
	if mode == "phrase" && len(merged) > 0 {
		retainedByParent := make(map[string]map[string]struct{}, len(merged))
		for _, h := range merged {
			if h.Source != "repo" || h.Path == "" {
				continue
			}
			p := store.EncodeParentID(h.Path)
			set := retainedByParent[p]
			if set == nil {
				set = make(map[string]struct{})
				retainedByParent[p] = set
			}
			set[hitChunkIdentity(h)] = struct{}{}
		}
		for i := range merged {
			if merged[i].Source != "repo" || merged[i].Path == "" {
				merged[i].MoreChunksInFile = 0
				continue
			}
			p := store.EncodeParentID(merged[i].Path)
			omitted := 0
			retained := retainedByParent[p]
			for ck := range unionByParent[p] {
				if _, kept := retained[ck]; !kept {
					omitted++
				}
			}
			merged[i].MoreChunksInFile = omitted
		}
	}
	for i := range merged {
		merged[i].Rank = i + 1
	}
	return Response{
		Query:     strings.Join(uniqueQueries, " | "),
		Mode:      mode,
		ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		Snapshot:  snap,
		Notes:     notes,
		Stats:     buildResultStats(merged, max(sumCands, totalEntries), sumOmitCap, sumOmitPost, more || anySubTrunc, anyBudgetHit),
		Hits:      merged,
	}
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

func extractSnippet(body, query string, analyzer collections.TextAnalyzer, analyzerOpts *collections.TextAnalyzerOptions) (string, []string) {
	snips, err := collections.ExtractTextSnippets(
		analyzer,
		analyzerOpts,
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
	if len(opts.Queries) > 0 {
		uniqueQ := dedupeBatchQueries(opts.Query, opts.Queries, 6)
		if len(uniqueQ) == 1 {
			opts.Query = uniqueQ[0]
			opts.Queries = nil
		} else if len(uniqueQ) > 1 {
			return e.searchCodeBatch(ctx, opts, uniqueQ)
		}
	}
	if strings.TrimSpace(opts.Query) == "" && len(opts.Queries) == 0 && hasFileListFilter(opts) {
		return e.listCodeFiles(ctx, opts, time.Now())
	}
	return e.searchCodeWithVec(ctx, opts, nil, false, nil)
}

func (e *Engine) searchCodeBatch(ctx context.Context, opts CodeOptions, uniqueQ []string) (Response, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	topK := normalizeTopK(opts.TopK)
	perQTopK := min(max(topK, 10), 25)
	mode, err := e.resolveSearchMode(opts.Mode)
	if err != nil {
		return Response{}, err
	}
	pinnedRef := opts.Ref
	if strings.TrimSpace(opts.Ref) != "" {
		ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
		if ovErr != nil {
			return Response{}, ovErr
		}
		if ov != nil && ov.TargetSHA != "" {
			pinnedRef = ov.TargetSHA
		}
	}
	var preVecs [][]float32
	var baseNotes []string
	scopeVerified := false
	embedQueries := make([]string, 0, len(uniqueQ))
	embedIndices := make([]int, 0, len(uniqueQ))
	for idx, q := range uniqueQ {
		parsed := parseOKFQuery(q)
		if strings.TrimSpace(parsed.ResidualQuery) != "" {
			embedQueries = append(embedQueries, parsed.ResidualQuery)
			embedIndices = append(embedIndices, idx)
		}
	}
	if (mode == "hybrid" || mode == "vector") && e.store != nil && e.store.HasEmbedder() && len(embedQueries) > 0 {
		if err := e.store.VerifyEmbeddingForScope("repo"); err != nil {
			if errors.Is(err, store.ErrEmbeddingBackfillPending) {
				if mode == "vector" {
					return Response{}, errVectorBackfillPending
				}
				mode = "lexical"
				baseNotes = appendUniqueNotes(baseNotes, embeddingBackfillNote)
			} else {
				return Response{}, err
			}
		} else {
			scopeVerified = true
			vecs, embedErr := e.embedQueryBatch(ctx, embedQueries)
			if embedErr != nil {
				return Response{}, embedErr
			}
			preVecs = make([][]float32, len(uniqueQ))
			for i, origIdx := range embedIndices {
				if i < len(vecs) {
					preVecs[origIdx] = vecs[i]
				}
			}
		}
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	subResponses := make([]Response, len(uniqueQ))
	subErrs := make([]error, len(uniqueQ))
	var wg sync.WaitGroup
	for i, q := range uniqueQ {
		wg.Add(1)
		go func(idx int, query string) {
			defer wg.Done()
			sub := opts
			sub.Ref = pinnedRef
			sub.Query = query
			sub.Queries = nil
			sub.Mode = mode
			sub.TopK = perQTopK
			var vec []float32
			if idx < len(preVecs) {
				vec = preVecs[idx]
			}
			res, subErr := e.searchCodeWithVec(subCtx, sub, vec, scopeVerified, nil)
			subResponses[idx] = res
			subErrs[idx] = subErr
			if subErr != nil {
				cancel()
			}
		}(i, q)
	}
	wg.Wait()

	var firstErr error
	for _, subErr := range subErrs {
		if subErr == nil {
			continue
		}
		if firstErr == nil || (errors.Is(firstErr, context.Canceled) && !errors.Is(subErr, context.Canceled)) {
			firstErr = subErr
		}
	}
	if firstErr != nil {
		return Response{}, firstErr
	}
	return mergeBatchResponses(start, uniqueQ, mode, topK, opts.MaxChunksPerFile, effectiveDedupeContent(opts.DedupeContent), opts.ResponseMode, subResponses, baseNotes), nil
}

func (e *Engine) searchCodeWithVec(ctx context.Context, opts CodeOptions, precomputedVec []float32, scopeVerified bool, preResolvedOv *commitOverlay) (Response, error) {
	start := time.Now()
	requestedTopK := normalizeTopK(opts.TopK)
	topK := requestedTopK
	if opts.internalFetchTopK > 0 {
		topK = opts.internalFetchTopK
	}
	maxPerFile := opts.MaxChunksPerFile
	if maxPerFile <= 0 {
		maxPerFile = 2
	}
	mode, err := e.resolveSearchMode(opts.Mode)
	if err != nil {
		return Response{}, err
	}
	vectorMode, err := e.resolveVectorMode(opts.VectorMode)
	if err != nil {
		return Response{}, err
	}
	df, err := makeDecodeFormatForTopK(opts.ResponseMode, opts.MaxPassageRunes, requestedTopK, opts.Explain, e.getEnclosingSpanFunc())
	if err != nil {
		return Response{}, err
	}

	dedupeContent := effectiveDedupeContent(opts.DedupeContent)
	okfQ := parseOKFQuery(opts.Query)
	effectiveQuery := okfQ.ResidualQuery
	if okfQ.HasQualifiers && strings.TrimSpace(effectiveQuery) == "" {
		return e.searchCodeOKFQualifiersOnly(ctx, opts, okfQ, df, topK, preResolvedOv, start)
	}

	if preResolvedOv != nil || strings.TrimSpace(opts.Ref) != "" {
		for attempt := 0; attempt < 2; attempt++ {
			ov := preResolvedOv
			if ov == nil || attempt > 0 {
				var ovErr error
				ov, ovErr = e.resolveCommitOverlay(ctx, opts.Ref)
				if ovErr != nil {
					return Response{}, ovErr
				}
			}
			if ov.isFastPath() {
				baseOpts := opts
				baseOpts.Ref = ""
				res, err := e.searchCodeWithVec(ctx, baseOpts, precomputedVec, scopeVerified, nil)
				if err != nil {
					return Response{}, err
				}
				if !e.verifyOverlayBaseStable(ov) {
					if attempt == 0 && preResolvedOv == nil {
						continue
					}
					return Response{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
				}
				res.Snapshot = ov.stampSnapshot(res.Snapshot)
				return res, nil
			}
			if mode == "vector" && !ov.onlyHides() {
				return Response{}, errors.New("commit-pinned ref failed closed: pure vector mode cannot search uncommitted/diffed overlay files without drift; use lexical or hybrid mode")
			}
			hasPDFMetaFilter := strings.TrimSpace(opts.Author) != "" || opts.PageMin > 0 || opts.PageMax > 0
			if hasPDFMetaFilter {
				includeHTML := e.store != nil && e.store.Config().EffectiveIndexRichDocs()
				if docPath, hasChangedDoc := ov.firstChangedStructuredDoc(includeHTML); hasChangedDoc {
					refLabel := strings.TrimSpace(opts.Ref)
					if refLabel == "" {
						refLabel = ov.TargetSHA
					}
					return Response{}, fmt.Errorf(
						"commit-pinned ref failed closed: page/author filters cannot be served for ref %q because document %q changed relative to indexed commit %s",
						refLabel, docPath, ov.BaseSHA,
					)
				}
			}
			baseOpts := opts
			baseOpts.Ref = ""
			// Defer content deduplication and archive/references down-weighting until after
			// masking ov.MaskedPaths and merging overlay hits so deleted duplicates
			// never hide surviving files or leak into DuplicatePaths.
			baseOpts.DedupeContent = boolPtr(false)
			baseOpts.internalSkipArchivePenalty = true
			overlayDeferRefCollapse := e.hasIndexedPDFs() && !queryRequestsReferences(opts.Query) && maxPerFile > 0
			baseTopK := topK
			if dedupeContent {
				baseTopK = dedupeOverfetchTopK(topK)
			}
			outerMaxPerFile := 0
			maskedCap := max(maxPerFile, 1)
			if overlayDeferRefCollapse {
				expandedPerParent := max(maxPerFile*3, 6)
				baseOpts.internalDeferRefCollapse = true
				baseTopK = max(baseTopK, deferredRefOverfetchTopK(topK, maxPerFile, expandedPerParent))
				outerMaxPerFile = maxPerFile
				maskedCap = expandedPerParent
			}
			overfetch := min(baseTopK+len(ov.MaskedPaths)*maskedCap+16, 2000)
			baseOpts.internalFetchTopK = overfetch
			baseRes, err := e.searchCodeWithVec(ctx, baseOpts, precomputedVec, scopeVerified, nil)
			if err != nil {
				return Response{}, err
			}
			if !e.verifyOverlayBaseStable(ov) {
				if attempt == 0 && preResolvedOv == nil {
					continue
				}
				return Response{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
			}
			filtered := make([]Hit, 0, len(baseRes.Hits))
			for _, h := range baseRes.Hits {
				if _, masked := ov.MaskedPaths[h.Path]; masked {
					continue
				}
				filtered = append(filtered, h)
			}
			spec := e.store.TextAnalyzerFor(e.store.RepoChunks)
			var ovHits []Hit
			if strings.TrimSpace(opts.Author) == "" && opts.PageMin <= 0 && opts.PageMax <= 0 {
				ovHits = e.searchOverlayCode(ov, opts, okfQ, df, spec, maxPerFile)
			}
			if mode == "hybrid" && len(ovHits) > 0 {
				sort.SliceStable(ovHits, func(i, j int) bool {
					if ovHits[i].Score != ovHits[j].Score {
						return ovHits[i].Score > ovHits[j].Score
					}
					if ovHits[i].Path != ovHits[j].Path {
						return ovHits[i].Path < ovHits[j].Path
					}
					return ovHits[i].StartLine < ovHits[j].StartLine
				})
				for i := range ovHits {
					ovHits[i].Score = 1.0 / (60.0 + float64(i+1))
					ovHits[i].ScoreKind = "overlay_rrf"
				}
			}
			merged := append(filtered, ovHits...)
			applyOKFDeprecatedDownWeight(merged, okfQ)
			merged, omittedCapOverlay, omittedDedup, hasMore := finalizeCodeHits(merged, topK, outerMaxPerFile, dedupeContent, df.mode == ResponseModePassage, false, effectiveQuery)
			baseRes.Hits = merged
			projectResponseForMode(&baseRes, df)
			baseRes.Snapshot = ov.stampSnapshot(baseRes.Snapshot)
			baseRes.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			var budgetHit, baseTruncated bool
			var cands, omitCap, omitPost int
			if baseRes.Stats != nil {
				budgetHit = baseRes.Stats.CandidateBudgetExhausted
				baseTruncated = baseRes.Stats.Truncated
				cands = baseRes.Stats.CandidatesEvaluated
				omitCap = baseRes.Stats.OmittedByParentCap
				omitPost = baseRes.Stats.OmittedByPostFilter
			}
			omitCap += omittedCapOverlay
			omitPost += omittedDedup
			baseRes.Stats = buildResultStats(merged, cands+len(ovHits), omitCap, omitPost, hasMore || baseTruncated, budgetHit)
			projectResponseForMode(&baseRes, df)
			return baseRes, nil
		}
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

	resp := Response{Query: opts.Query, Mode: mode, Snapshot: e.currentSnapshot(), Hits: []Hit{}}
	qMode := normalizeQueryMode(opts.QueryMode)
	repoSpec := e.store.TextAnalyzerFor(e.store.RepoChunks)
	op := effectiveOperator(opts.Operator, effectiveQuery, qMode, repoSpec)
	fuzzyMode, err := normalizeFuzzyMode(opts.Fuzzy)
	if err != nil {
		return Response{}, err
	}

	pathGlob := strings.TrimSpace(opts.PathGlob)
	if opts.PageMin < 0 || opts.PageMax < 0 {
		return Response{}, errors.New("page_min and page_max must be >= 0")
	}
	if opts.PageMin > 0 && opts.PageMax > 0 && opts.PageMax < opts.PageMin {
		return Response{}, fmt.Errorf("page_max (%d) must be >= page_min (%d)", opts.PageMax, opts.PageMin)
	}
	authorFilter := strings.ToLower(strings.TrimSpace(opts.Author))
	hasPDFMetaFilter := authorFilter != "" || opts.PageMin > 0 || opts.PageMax > 0

	// Pure lexical with Explain requested and no scalar filter/pathPrefix/pathGlob/excludeTests/PDF meta filter/OKF qualifiers -> direct SearchText to surface full TextSearchExplain!
	if mode == "lexical" && opts.Explain && filter == nil && pathPrefix == "" && pathGlob == "" && !opts.ExcludeTests && !hasPDFMetaFilter && !okfQ.HasQualifiers {
		reqTopK := topK
		if dedupeContent {
			reqTopK = dedupeOverfetchTopK(topK)
		}
		explainFetchTopK := reqTopK * maxPerFile
		explainExpandForRefs := e.hasIndexedPDFs() && !queryRequestsReferences(effectiveQuery) && maxPerFile > 0 && (!opts.internalSkipArchivePenalty || opts.internalDeferRefCollapse)
		explainCollapsePerFile := maxPerFile
		if explainExpandForRefs {
			expandedPerParent := max(maxPerFile*3, 6)
			explainFetchTopK = max(explainFetchTopK, deferredRefOverfetchTopK(topK, maxPerFile, expandedPerParent))
			if opts.internalDeferRefCollapse {
				explainCollapsePerFile = expandedPerParent
			}
		}
		candLimit, maxPostings := defaultDirectTextCandidateBudget(max(reqTopK, explainFetchTopK))
		tResp, notes, err := searchTextWithBudgetRetry(e.store.RepoChunks, collections.TextSearchOptions{
			IndexName:            store.TextIndexName,
			Query:                effectiveQuery,
			QueryMode:            qMode,
			Operator:             op,
			Fuzzy:                fuzzyMode,
			TopK:                 explainFetchTopK,
			CandidateLimit:       candLimit,
			MaxPostingsScanned:   maxPostings,
			IncludeDocuments:     true,
			DocumentFetchOptions: excludeEmbeddingFetchOpts(ctx, e.store.RepoChunks),
			Explain:              true,
		})
		if err != nil {
			if strings.Contains(err.Error(), "text phrase query must be non-empty") {
				resp.Hits = []Hit{}
				resp.Notes = append(resp.Notes, "phrase_search requires at least one alphanumeric token; include a surrounding identifier or inspect via get_file_context")
				resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
				return resp, nil
			}
			return resp, err
		}
		resp.Notes = appendUniqueNotes(resp.Notes, notes...)
		resp.Explain = tResp.Explain
		resp.TextStats = &tResp.Stats
		decoded := decodeRepoTextResultsWithFormat(repoSpec, tResp.Results, effectiveQuery, df)
		if !opts.internalSkipArchivePenalty {
			applyOKFDeprecatedDownWeight(decoded, okfQ)
			if !queryRequestsReferences(effectiveQuery) {
				applyReferencesDownWeight(decoded)
			}
			sortCodeHits(decoded)
		}
		collapsed, omittedCap, moreAfterCollapse := collapseCodeHitsDetailed(decoded, reqTopK, explainCollapsePerFile)
		collapsed = e.boostSingleIdentifierDefs(ctx, opts, collapsed, max(reqTopK, len(collapsed)+maxSingleIdentBoost), explainCollapsePerFile, repoSpec, df)
		collapsed, _, omittedDedup, moreAfterFinal := finalizeCodeHits(collapsed, topK, 0, dedupeContent, df.mode == ResponseModePassage, opts.internalSkipArchivePenalty, "")
		resp.Hits = collapsed
		projectResponseForMode(&resp, df)
		cands := int(tResp.Stats.CandidatesScored)
		if cands == 0 {
			cands = len(decoded)
		}
		budgetHit := tResp.Stats.Truncated || (candLimit > 0 && int(tResp.Stats.TextCandidatesReturned) >= candLimit)
		blockMaxScorePruned := tResp.Stats.TextBlockMaxThresholds > 0 && tResp.Stats.TextPostingBlocksSkipped > tResp.Stats.TextScalarPostingBlocksSkipped
		retrievalTruncated := int(tResp.Stats.CandidatesScored) > len(tResp.Results) || blockMaxScorePruned
		resp.Stats = buildResultStats(resp.Hits, cands, omittedCap, omittedDedup, moreAfterCollapse || moreAfterFinal || retrievalTruncated, budgetHit)
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	if (mode == "vector" || mode == "hybrid") && !scopeVerified {
		if err := e.store.VerifyEmbeddingForScope("repo"); err != nil {
			if errors.Is(err, store.ErrEmbeddingBackfillPending) {
				if mode == "vector" {
					return resp, errVectorBackfillPending
				}
				mode = "lexical"
				resp.Mode = "lexical"
				resp.Notes = appendUniqueNotes(resp.Notes, embeddingBackfillNote)
			} else {
				return resp, err
			}
		}
	}

	hasFilter := pathPrefix != "" || filter != nil
	reqTopK := topK
	if dedupeContent {
		reqTopK = max(reqTopK, dedupeOverfetchTopK(topK))
	}
	if pathPrefix != "" || pathGlob != "" || opts.ExcludeTests || hasPDFMetaFilter || okfQ.HasQualifiers {
		reqTopK = max(reqTopK, min(topK*8, 200))
	}
	hasPageFilter := opts.PageMin > 0 || opts.PageMax > 0
	expandParentForRefs := !hasPageFilter && e.hasIndexedPDFs() && !queryRequestsReferences(effectiveQuery) && maxPerFile > 0 && (!opts.internalSkipArchivePenalty || opts.internalDeferRefCollapse)
	deferParentCollapseForRefs := expandParentForRefs && !opts.internalSkipArchivePenalty
	hybridMaxPerParent := maxPerFile
	if hasPageFilter {
		// Defer per-file collapse until after page-range post-filtering so
		// higher-scoring chunks on other pages cannot shadow chunks in [PageMin, PageMax].
		hybridMaxPerParent = 0
		reqTopK = max(reqTopK, min(topK*16, 400))
	} else if expandParentForRefs {
		// Allow extra per-PDF candidates before doc fetch so high-scoring
		// bibliography chunks cannot evict main-body chunks prior to
		// is_references down-weighting and final per-file collapse.
		hybridMaxPerParent = max(maxPerFile*3, 6)
		reqTopK = max(reqTopK, deferredRefOverfetchTopK(topK, maxPerFile, hybridMaxPerParent))
	}
	if filter != nil && (mode == "vector" || mode == "hybrid") {
		// Ordinary filtered vector hybrid is not yet supported in TreeDB; fetch larger
		// unfiltered hybrid pool and apply filter on returned metadata honestly.
		reqTopK = max(reqTopK, min(topK*10, 200))
		resp.Notes = appendUniqueNotes(resp.Notes, "vector_hybrid_postfiltered_on_returned_candidates")
	}
	textCandLimit, textMaxPostings := defaultHybridTextCandidateBudget(reqTopK, hasFilter)
	vectorCandLimit, vectorEfSearch, vectorRerankCands := defaultVectorCandidateBudget(reqTopK, hasFilter)

	var (
		hResp      collections.HybridSearchResponse
		execNotes  []string
		usedVector bool
	)
	if mode == "vector" || mode == "hybrid" {
		usedVector = true
		qVec := precomputedVec
		var embedFn func(context.Context) ([]float32, error)
		if len(qVec) == 0 {
			if mode == "hybrid" {
				query := effectiveQuery
				embedFn = func(embedCtx context.Context) ([]float32, error) {
					return e.embedQuery(embedCtx, query)
				}
			} else {
				qVec, err = e.embedQuery(ctx, effectiveQuery)
				if err != nil {
					return resp, err
				}
				if len(qVec) == 0 {
					return resp, errors.New("query embedder returned empty vector")
				}
			}
		}
		hResp, execNotes, err = executeVectorOrHybridSearch(ctx, vectorHybridRequest{
			col:                e.store.RepoChunks,
			mode:               mode,
			vectorMode:         vectorMode,
			query:              effectiveQuery,
			queryMode:          qMode,
			operator:           op,
			fuzzy:              fuzzyMode,
			qVec:               qVec,
			embedFn:            embedFn,
			textCandLimit:      textCandLimit,
			textMaxPostings:    textMaxPostings,
			vectorCandLimit:    vectorCandLimit,
			efSearch:           vectorEfSearch,
			rerankCands:        vectorRerankCands,
			topK:               reqTopK,
			maxChunksPerParent: hybridMaxPerParent,
		})
	} else {
		hOpts := collections.HybridSearchOptions{
			Context:              ctx,
			TopK:                 reqTopK,
			MaxChunksPerParent:   hybridMaxPerParent,
			IncludeDocuments:     true,
			DocumentFetchOptions: excludeEmbeddingFetchOpts(ctx, e.store.RepoChunks),
			Text: &collections.HybridTextQuery{
				IndexName:          store.TextIndexName,
				Query:              effectiveQuery,
				QueryMode:          qMode,
				Operator:           op,
				Fuzzy:              fuzzyMode,
				CandidateLimit:     textCandLimit,
				MaxPostingsScanned: textMaxPostings,
				IncludeTextMatches: true,
			},
		}
		if filter != nil {
			// Use gomap's O(1) index-state postfilter on JSON collections and
			// secondary-index prefilter on TemplateV1 collections.
			hOpts.ScalarFilter = filter
			hOpts.ScalarFilterStrategy = doccodec.HybridScalarFilterStrategy(e.store.RepoChunks)
		}
		hResp, execNotes, err = searchHybridWithBudgetRetry(e.store.RepoChunks, hOpts)
	}
	if err != nil {
		return resp, err
	}
	resp.Notes = appendUniqueNotes(resp.Notes, execNotes...)
	resp.HybridStats = &hResp.Stats
	hits := decodeRepoHybridResultsWithFormat(repoSpec, hResp.Results, effectiveQuery, df)
	omittedPost := 0
	moreAfterTopK := false
	nowUnix := time.Now().UTC().Unix()
	if pathPrefix != "" || pathGlob != "" || opts.ExcludeTests || hasPDFMetaFilter || okfQ.HasQualifiers || (filter != nil && usedVector) {
		filtered := make([]Hit, 0, len(hits))
		for _, h := range hits {
			if pathPrefix != "" && !strings.HasPrefix(h.Path, pathPrefix) {
				omittedPost++
				continue
			}
			if pathGlob != "" && !matchPathGlob(h.Path, pathGlob) {
				omittedPost++
				continue
			}
			if opts.ExcludeTests && isTestSourcePath(h.Path) {
				omittedPost++
				continue
			}
			if authorFilter != "" && !strings.Contains(strings.ToLower(h.Author), authorFilter) {
				omittedPost++
				continue
			}
			if opts.PageMin > 0 && (h.StartPage <= 0 || max(h.EndPage, h.StartPage) < opts.PageMin) {
				omittedPost++
				continue
			}
			if opts.PageMax > 0 && (h.StartPage <= 0 || h.StartPage > opts.PageMax) {
				omittedPost++
				continue
			}
			if okfQ.HasQualifiers && !okfQ.matchesHit(h, nowUnix) {
				omittedPost++
				continue
			}
			if filter != nil && usedVector && !hitMatchesCodeOpts(h, e.store.Config(), opts) {
				omittedPost++
				continue
			}
			filtered = append(filtered, h)
		}
		hits = filtered
	}
	omittedCapExtra := 0
	if hasPageFilter {
		if !opts.internalSkipArchivePenalty {
			applyOKFDeprecatedDownWeight(hits, okfQ)
			if !queryRequestsReferences(effectiveQuery) {
				applyReferencesDownWeight(hits)
			}
			sortCodeHits(hits)
		}
		collapsePerFile := maxPerFile
		if opts.internalDeferRefCollapse {
			collapsePerFile = max(maxPerFile*3, 6)
		}
		var moreAfterCap bool
		hits, omittedCapExtra, moreAfterCap = collapseCodeHitsDetailed(hits, reqTopK, collapsePerFile)
		if moreAfterCap {
			moreAfterTopK = true
		}
	}
	if mode != "vector" && !hasPDFMetaFilter && !okfQ.HasQualifiers {
		boostMaxPerFile := maxPerFile
		if deferParentCollapseForRefs && !hasPageFilter && hybridMaxPerParent > boostMaxPerFile {
			boostMaxPerFile = hybridMaxPerParent
		}
		hits = e.boostSingleIdentifierDefs(ctx, opts, hits, max(reqTopK, len(hits)+maxSingleIdentBoost), boostMaxPerFile, repoSpec, df)
	}
	finalMaxPerFile := 0
	finalRefQuery := effectiveQuery
	if hasPageFilter {
		// Already applied references down-weighting before page-filtered collapse.
		finalRefQuery = ""
	} else if deferParentCollapseForRefs {
		finalMaxPerFile = maxPerFile
	}
	if !opts.internalSkipArchivePenalty {
		applyOKFDeprecatedDownWeight(hits, okfQ)
	}
	var omittedCapFinal int
	hits, omittedCapFinal, omittedDedup, moreAfterFinal := finalizeCodeHits(hits, topK, finalMaxPerFile, dedupeContent, df.mode == ResponseModePassage, opts.internalSkipArchivePenalty, finalRefQuery)
	omittedCapExtra += omittedCapFinal
	omittedPost += omittedDedup
	if moreAfterFinal {
		moreAfterTopK = true
	}
	resp.Hits = hits
	summaryLimit := textCandLimit
	if mode == "vector" {
		summaryLimit = vectorCandLimit
	}
	cands, afterFilter, collapseRej, hybridTrunc, budgetHit := hybridStatsSummary(&hResp.Stats, summaryLimit)
	if cands == 0 {
		cands = len(hResp.Results)
	}
	if !moreAfterTopK && (hybridTrunc || afterFilter > len(hResp.Results)+collapseRej) {
		moreAfterTopK = true
	}
	if !moreAfterTopK && (pathPrefix != "" || hasPDFMetaFilter || okfQ.HasQualifiers || (filter != nil && usedVector)) && len(hResp.Results) >= reqTopK {
		moreAfterTopK = true
	}
	resp.Stats = buildResultStats(resp.Hits, cands, collapseRej+omittedCapExtra, omittedPost, moreAfterTopK, budgetHit)
	if opts.Explain && mode == "lexical" {
		// Also attach lightweight lexical explain for query terms/path diagnostics
		// without re-fetching documents.
		exCandLimit, exMaxPostings := defaultDirectTextCandidateBudget(1)
		if exResp, _, exErr := searchTextWithBudgetRetry(e.store.RepoChunks, collections.TextSearchOptions{
			IndexName:          store.TextIndexName,
			Query:              effectiveQuery,
			QueryMode:          qMode,
			Operator:           op,
			Fuzzy:              fuzzyMode,
			TopK:               1,
			CandidateLimit:     exCandLimit,
			MaxPostingsScanned: exMaxPostings,
			IncludeDocuments:   false,
			Explain:            true,
		}); exErr == nil {
			resp.Explain = exResp.Explain
		}
	}
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	projectResponseForMode(&resp, df)
	return resp, nil
}

// SearchGitHub searches gh_items and/or gh_comments with full scalar filtering
// (including broad exclude_bots via TreeDB index_state_postfilter).
func (e *Engine) SearchGitHub(ctx context.Context, opts GitHubOptions) (Response, error) {
	if strings.TrimSpace(opts.Query) == "" {
		return e.searchGitHubEmptyQuery(ctx, opts)
	}
	return e.searchGitHubWithVec(ctx, opts, nil, false)
}

func (e *Engine) searchGitHubWithVec(ctx context.Context, opts GitHubOptions, precomputedVec []float32, scopeVerified bool) (Response, error) {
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
	vectorMode, err := e.resolveVectorMode(opts.VectorMode)
	if err != nil {
		return Response{}, err
	}
	df, err := makeDecodeFormatForTopK(opts.ResponseMode, opts.MaxPassageRunes, topK, opts.Explain, e.getEnclosingSpanFunc())
	if err != nil {
		return Response{}, err
	}
	fuzzyMode, err := normalizeFuzzyMode(opts.Fuzzy)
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
	var backfillNotes []string
	if mode == "vector" || mode == "hybrid" {
		if !scopeVerified {
			if err := e.store.VerifyEmbeddingForScope("github"); err != nil {
				if errors.Is(err, store.ErrEmbeddingBackfillPending) {
					if mode == "vector" {
						return Response{}, errVectorBackfillPending
					}
					mode = "lexical"
					backfillNotes = append(backfillNotes, embeddingBackfillNote)
				} else {
					return Response{}, err
				}
			}
		}
		if mode == "vector" || mode == "hybrid" {
			qVec = precomputedVec
			if len(qVec) == 0 {
				qVec, err = e.embedQuery(ctx, opts.Query)
				if err != nil {
					return Response{}, err
				}
			}
		}
	}

	var itemHits, commentHits []Hit
	var itemNotes, commentNotes []string
	itemNotes = append(itemNotes, backfillNotes...)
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

			hResp, notes, err := e.runCollectionHybrid(ctx, e.store.GHItems, opts.Query, qVec, mode, vectorMode, opts.Operator, opts.QueryMode, fuzzyMode, leaves, topK, max(1, opts.MaxPerThread))
			if err != nil {
				itemErr = err
				return
			}
			itemNotes = notes
			stCopy := hResp.Stats
			itemStats = &stCopy
			itemSpec := e.store.TextAnalyzerFor(e.store.GHItems)
			itemHits = decodeGHItemHybridResultsWithFormat(itemSpec, hResp.Results, opts.Query, df)
			if opts.Explain && mode == "lexical" {
				exCandLimit, exMaxPostings := defaultDirectTextCandidateBudget(1)
				exQMode := normalizeQueryMode(opts.QueryMode)
				if ex, _, exErr := searchTextWithBudgetRetry(e.store.GHItems, collections.TextSearchOptions{
					IndexName:          store.TextIndexName,
					Query:              opts.Query,
					QueryMode:          exQMode,
					Operator:           effectiveOperator(opts.Operator, opts.Query, exQMode, itemSpec),
					Fuzzy:              fuzzyMode,
					TopK:               1,
					CandidateLimit:     exCandLimit,
					MaxPostingsScanned: exMaxPostings,
					IncludeDocuments:   false,
					Explain:            true,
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
			hResp, notes, err := e.runCollectionHybrid(ctx, e.store.GHComments, opts.Query, qVec, mode, vectorMode, opts.Operator, opts.QueryMode, fuzzyMode, leaves, topK, 1)
			if err != nil {
				commentErr = err
				return
			}
			commentNotes = notes
			stCopy := hResp.Stats
			commentStats = &stCopy
			commentHits = decodeGHCommentHybridResultsWithFormat(e.store.TextAnalyzerFor(e.store.GHComments), hResp.Results, opts.Query, df)
		}()
	}

	wg.Wait()
	if itemErr != nil {
		return Response{}, itemErr
	}
	if commentErr != nil {
		return Response{}, commentErr
	}

	rawItemStats, rawCommentStats := itemStats, commentStats
	if itemStats == nil {
		itemStats = commentStats
	}
	omittedPost := 0
	postFilterWindowFull := false
	if mode == "vector" || mode == "hybrid" {
		beforeItems, beforeComments := len(itemHits), len(commentHits)
		reqTopK := min(topK*10, 200)
		if beforeItems >= reqTopK || beforeComments >= reqTopK {
			postFilterWindowFull = true
		}
		itemHits = filterGitHubHits(itemHits, opts, scope, afterUnix, hasAfter, beforeUnix, hasBefore)
		commentHits = filterGitHubHits(commentHits, opts, scope, afterUnix, hasAfter, beforeUnix, hasBefore)
		omittedPost = (beforeItems - len(itemHits)) + (beforeComments - len(commentHits))
	}
	maxPerThread := opts.MaxPerThread
	if maxPerThread <= 0 {
		maxPerThread = 2
	}
	var omittedCap int
	var moreComments bool
	commentHits, omittedCap, moreComments = collapseHitsByThreadDetailed(commentHits, topK, maxPerThread)
	merged, moreMerged := mergeRankedListsDetailed([][]Hit{itemHits, commentHits}, topK)
	cands := 0
	totalAfterFilter := 0
	totalCollapseRej := 0
	anyHybridTrunc := false
	budgetHit := false
	for _, st := range []*collections.HybridSearchStats{rawItemStats, rawCommentStats} {
		ev, af, cr, tr, bh := hybridStatsSummary(st, 0)
		cands += ev
		totalAfterFilter += af
		totalCollapseRej += cr
		anyHybridTrunc = anyHybridTrunc || tr
		budgetHit = budgetHit || bh
	}
	totalOmittedCap := omittedCap + totalCollapseRej
	if cands == 0 {
		cands = len(itemHits) + len(commentHits) + omittedCap + omittedPost
	}
	moreAfterTopK := moreComments || moreMerged || anyHybridTrunc || postFilterWindowFull || (totalAfterFilter > len(merged)+totalOmittedCap+omittedPost)
	var notes []string
	notes = appendUniqueNotes(notes, itemNotes...)
	notes = appendUniqueNotes(notes, commentNotes...)
	resp := Response{
		Query:       opts.Query,
		Mode:        mode,
		ElapsedMs:   float64(time.Since(start).Microseconds()) / 1000.0,
		Snapshot:    e.currentSnapshot(),
		Stats:       buildResultStats(merged, cands, totalOmittedCap, omittedPost, moreAfterTopK, budgetHit),
		Hits:        merged,
		Explain:     itemExplain,
		HybridStats: itemStats,
		Notes:       notes,
	}
	projectResponseForMode(&resp, df)
	return resp, nil
}

// PhraseSearch runs exact phrase/proximity search over TreeDB text-v2 position
// lanes, optionally combined with scalar filters and MaxChunksPerParent.
func (e *Engine) PhraseSearch(ctx context.Context, opts PhraseOptions) (Response, error) {
	start := time.Now()
	if len(opts.Phrases) > 0 {
		seenP := make(map[string]struct{}, len(opts.Phrases)+1)
		uniqueP := make([]string, 0, len(opts.Phrases)+1)
		addP := func(raw string) {
			p := strings.TrimSpace(raw)
			if p == "" {
				return
			}
			keyP := p
			if !opts.ExactLiteral {
				keyP = strings.ToLower(p)
			}
			if _, ok := seenP[keyP]; ok {
				return
			}
			seenP[keyP] = struct{}{}
			uniqueP = append(uniqueP, p)
		}
		if opts.Phrase != "" {
			addP(opts.Phrase)
		}
		for _, p := range opts.Phrases {
			addP(p)
			if len(uniqueP) >= 6 {
				break
			}
		}
		if len(uniqueP) > 0 {
			if ctx == nil {
				ctx = context.Background()
			}
			topK := normalizeTopK(opts.TopK)
			perPTopK := min(max(topK, 10), 25)
			pinnedRef := opts.Ref
			if strings.TrimSpace(opts.Ref) != "" {
				ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
				if ovErr != nil {
					return Response{}, ovErr
				}
				if ov != nil && ov.TargetSHA != "" {
					pinnedRef = ov.TargetSHA
				}
			}
			subResponses := make([]Response, len(uniqueP))
			subErrs := make([]error, len(uniqueP))
			if len(uniqueP) == 1 {
				sub := opts
				sub.Ref = pinnedRef
				sub.Phrase = uniqueP[0]
				sub.Phrases = nil
				sub.TopK = perPTopK
				sub.internalTrackMatchedChunks = true
				subResponses[0], subErrs[0] = e.PhraseSearch(ctx, sub)
			} else {
				subCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				var wg sync.WaitGroup
				for i, p := range uniqueP {
					wg.Add(1)
					go func(idx int, phrase string) {
						defer wg.Done()
						sub := opts
						sub.Ref = pinnedRef
						sub.Phrase = phrase
						sub.Phrases = nil
						sub.TopK = perPTopK
						sub.internalTrackMatchedChunks = true
						res, err := e.PhraseSearch(subCtx, sub)
						subResponses[idx] = res
						subErrs[idx] = err
						if err != nil {
							cancel()
						}
					}(i, p)
				}
				wg.Wait()
			}
			var firstErr error
			for _, subErr := range subErrs {
				if subErr == nil {
					continue
				}
				if firstErr == nil || (errors.Is(firstErr, context.Canceled) && !errors.Is(subErr, context.Canceled)) {
					firstErr = subErr
				}
			}
			if firstErr != nil {
				return Response{}, firstErr
			}
			return mergeBatchResponses(start, uniqueP, "phrase", topK, opts.MaxPerParent, opts.DedupeContent, opts.ResponseMode, subResponses, nil), nil
		}
	}
	topK := normalizeTopK(opts.TopK)
	if opts.internalFetchTopK > 0 {
		topK = opts.internalFetchTopK
	}
	df, dfErr := makeDecodeFormatForTopK(opts.ResponseMode, opts.MaxPassageRunes, topK, opts.Explain, e.getEnclosingSpanFunc())
	if dfErr != nil {
		return Response{}, dfErr
	}
	colName := strings.ToLower(strings.TrimSpace(opts.Collection))
	if colName == "" {
		colName = "repo"
	}

	if strings.TrimSpace(opts.Ref) != "" {
		if colName != "repo" && colName != store.ColRepoChunks {
			return Response{}, fmt.Errorf("commit-pinned ref is only supported for collection=repo (got %q)", opts.Collection)
		}
		for attempt := 0; attempt < 2; attempt++ {
			ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
			if ovErr != nil {
				return Response{}, ovErr
			}
			if ov.isFastPath() {
				baseOpts := opts
				baseOpts.Ref = ""
				baseOpts.internalOverlay = ov
				res, err := e.PhraseSearch(ctx, baseOpts)
				if err != nil {
					return Response{}, err
				}
				if !e.verifyOverlayBaseStable(ov) {
					if attempt == 0 {
						continue
					}
					return Response{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
				}
				res.Snapshot = ov.stampSnapshot(res.Snapshot)
				return res, nil
			}
			maxPerParent := opts.MaxPerParent
			if maxPerParent <= 0 {
				maxPerParent = 2
			}
			baseOpts := opts
			baseOpts.Ref = ""
			baseOpts.internalOverlay = ov
			// Defer content deduplication until after masking and merging overlay hits
			// so deleted duplicates neither hide surviving files nor leak in DuplicatePaths.
			baseOpts.DedupeContent = false
			baseOpts.internalFetchTopK = min(topK+len(ov.MaskedPaths)*maxPerParent+16, 2000)
			baseRes, err := e.PhraseSearch(ctx, baseOpts)
			if err != nil {
				return Response{}, err
			}
			if !e.verifyOverlayBaseStable(ov) {
				if attempt == 0 {
					continue
				}
				return Response{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
			}
			filtered := make([]Hit, 0, len(baseRes.Hits))
			for _, h := range baseRes.Hits {
				if _, masked := ov.MaskedPaths[h.Path]; masked {
					continue
				}
				filtered = append(filtered, h)
			}
			spec := e.store.TextAnalyzerFor(e.store.RepoChunks)
			ovHits, ovOmittedCap, ovMatchedChunks := e.searchOverlayPhrase(ov, opts, df, spec, maxPerParent, opts.internalTrackMatchedChunks)
			var combinedMatchedChunks map[string]map[string]struct{}
			if opts.internalTrackMatchedChunks {
				combinedMatchedChunks = make(map[string]map[string]struct{}, len(baseRes.phraseMatchedChunksByParent)+len(ovMatchedChunks))
				maskedParents := make(map[string]struct{}, len(ov.MaskedPaths))
				for mp := range ov.MaskedPaths {
					maskedParents[store.EncodeParentID(mp)] = struct{}{}
				}
				for parentID, chunkSet := range baseRes.phraseMatchedChunksByParent {
					if _, masked := maskedParents[parentID]; masked {
						continue
					}
					cp := make(map[string]struct{}, len(chunkSet))
					for ck := range chunkSet {
						cp[ck] = struct{}{}
					}
					combinedMatchedChunks[parentID] = cp
				}
				for parentID, chunkSet := range ovMatchedChunks {
					cp := make(map[string]struct{}, len(chunkSet))
					for ck := range chunkSet {
						cp[ck] = struct{}{}
					}
					combinedMatchedChunks[parentID] = cp
				}
			}
			merged := append(filtered, ovHits...)
			sort.SliceStable(merged, func(i, j int) bool {
				if merged[i].exactLiteralMatch != merged[j].exactLiteralMatch {
					return merged[i].exactLiteralMatch
				}
				if merged[i].Score != merged[j].Score {
					return merged[i].Score > merged[j].Score
				}
				if merged[i].Path != merged[j].Path {
					return merged[i].Path < merged[j].Path
				}
				return merged[i].StartLine < merged[j].StartLine
			})
			if opts.DedupeContent && len(merged) > 1 {
				seen := make(map[string]int, len(merged))
				deduped := make([]Hit, 0, len(merged))
				for _, h := range merged {
					if h.contentHash != "" {
						if prevIdx, dup := seen[h.contentHash]; dup {
							if h.Path != "" && deduped[prevIdx].Path != h.Path {
								deduped[prevIdx].DuplicatePaths = appendUniqueString(deduped[prevIdx].DuplicatePaths, h.Path)
							}
							if len(combinedMatchedChunks) > 0 && h.Source == "repo" && h.Path != "" {
								delete(combinedMatchedChunks[store.EncodeParentID(h.Path)], hitChunkIdentity(h))
							}
							continue
						}
						seen[h.contentHash] = len(deduped)
					}
					deduped = append(deduped, h)
				}
				merged = deduped
			}
			hasMore := len(merged) > topK
			if hasMore {
				retainedByPath := make(map[string]map[string]struct{}, topK)
				for _, h := range merged[:topK] {
					if h.Source == "repo" && h.Path != "" {
						if retainedByPath[h.Path] == nil {
							retainedByPath[h.Path] = make(map[string]struct{})
						}
						retainedByPath[h.Path][hitChunkIdentity(h)] = struct{}{}
					}
				}
				var droppedByPath map[string]map[string]struct{}
				for _, h := range merged[topK:] {
					if h.Source == "repo" && h.Path != "" {
						ck := hitChunkIdentity(h)
						if _, kept := retainedByPath[h.Path][ck]; kept {
							continue
						}
						if droppedByPath == nil {
							droppedByPath = make(map[string]map[string]struct{})
						}
						if droppedByPath[h.Path] == nil {
							droppedByPath[h.Path] = make(map[string]struct{})
						}
						droppedByPath[h.Path][ck] = struct{}{}
					}
				}
				merged = merged[:topK]
				if len(droppedByPath) > 0 {
					for i := range merged {
						if merged[i].Source == "repo" && merged[i].Path != "" {
							if extra := len(droppedByPath[merged[i].Path]); extra > 0 {
								merged[i].MoreChunksInFile += extra
							}
						}
					}
				}
			}
			for i := range merged {
				merged[i].Rank = i + 1
			}
			baseRes.Hits = merged
			baseRes.phraseMatchedChunksByParent = combinedMatchedChunks
			projectResponseForMode(&baseRes, df)
			baseRes.Snapshot = ov.stampSnapshot(baseRes.Snapshot)
			baseRes.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			var budgetHit, baseTruncated bool
			var cands, omitCap, omitPost int
			if baseRes.Stats != nil {
				budgetHit = baseRes.Stats.CandidateBudgetExhausted
				baseTruncated = baseRes.Stats.Truncated
				cands = baseRes.Stats.CandidatesEvaluated
				omitCap = baseRes.Stats.OmittedByParentCap
				omitPost = baseRes.Stats.OmittedByPostFilter
			}
			baseRes.Stats = buildResultStats(merged, cands+len(ovHits), omitCap+ovOmittedCap, omitPost, hasMore || baseTruncated, budgetHit)
			return baseRes, nil
		}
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

	resp := Response{Query: opts.Phrase, Mode: "phrase", Snapshot: e.currentSnapshot(), Hits: []Hit{}}
	allowUnderscore := e.store != nil && e.store.TextAnalyzerFor(col).Analyzer == collections.TextAnalyzerSimple
	hasIndexableToken := false
	for _, r := range opts.Phrase {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || (allowUnderscore && r == '_') {
			hasIndexableToken = true
			break
		}
	}
	if !hasIndexableToken {
		resp.Notes = append(resp.Notes, "phrase_search requires at least one alphanumeric token; include a surrounding identifier or inspect via get_file_context")
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}
	effSlop := opts.Slop
	if opts.ExactLiteral {
		effSlop = 0
	}
	phraseQ := &collections.TextSearchPhraseQuery{Query: opts.Phrase, Slop: effSlop}

	maxPerParent := opts.MaxPerParent
	if maxPerParent <= 0 {
		maxPerParent = 2
	}
	needsPostFilter := opts.BodyOnly || opts.ExactLiteral || opts.DedupeContent || opts.ExcludeTests
	reqTopK := topK
	if needsPostFilter {
		reqTopK = min(max(topK*8, 64), 400)
	} else {
		reqTopK = min(max(topK*4, 64), 200)
	}

	const phraseCandLimit = 4096
	const phraseMaxPostings = 262144

	if opts.Explain && len(leaves) == 0 {
		const maxExplainFetchTopK = 2000
		fetchTopK := reqTopK
		if topK > 0 && maxPerParent > 0 {
			if topK > maxExplainFetchTopK/maxPerParent {
				fetchTopK = max(fetchTopK, maxExplainFetchTopK)
			} else {
				fetchTopK = max(fetchTopK, topK*maxPerParent)
			}
		}
		fetchTopK = min(fetchTopK, maxExplainFetchTopK)
		tResp, err := col.SearchText(collections.TextSearchOptions{
			IndexName:            store.TextIndexName,
			Phrase:               phraseQ,
			TopK:                 fetchTopK,
			MaxPostingsScanned:   phraseMaxPostings,
			IncludeDocuments:     true,
			DocumentFetchOptions: excludeEmbeddingFetchOpts(ctx, col),
			Explain:              true,
		})
		if err != nil {
			if strings.Contains(err.Error(), "text phrase query must be non-empty") {
				resp.Hits = []Hit{}
				resp.Notes = append(resp.Notes, "phrase_search requires at least one alphanumeric token; include a surrounding identifier or inspect via get_file_context")
				resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
				return resp, nil
			}
			return resp, err
		}
		if err := doccodec.MaterializeTextResults(col, tResp.Results); err != nil {
			return resp, err
		}
		resp.Explain = tResp.Explain
		resp.TextStats = &tResp.Stats
		hits, omittedCap, omittedPost, moreAfterTopK, matchedChunks := decodePhraseTextResultsForCollection(e.store.CollectionName(col), e.store.TextAnalyzerFor(col), df, tResp.Results, opts, effSlop, topK, maxPerParent)
		resp.Hits = hits
		resp.phraseMatchedChunksByParent = matchedChunks
		cands := int(tResp.Stats.TextPhraseCandidatesChecked)
		if cands == 0 {
			cands = int(tResp.Stats.CandidatesScored)
		}
		if cands == 0 {
			cands = len(tResp.Results)
		}
		budgetHit := tResp.Stats.Truncated ||
			tResp.Stats.TextPostingsScanned >= phraseMaxPostings
		// Detect retrieval window truncation independently of final hit count so
		// post-filters that underfill topK never report an incomplete scan as exhaustive,
		// while gating Block-Max skips on threshold activation so disjoint non-overlapping
		// posting blocks on 0-hit / <topK queries do not falsely report truncation.
		blockMaxScorePruned := tResp.Stats.TextBlockMaxThresholds > 0 && tResp.Stats.TextPostingBlocksSkipped > tResp.Stats.TextScalarPostingBlocksSkipped
		retrievalTruncated := int(tResp.Stats.TextPhraseCandidatesMatched) > len(tResp.Results) ||
			int(tResp.Stats.CandidatesScored) > len(tResp.Results) ||
			blockMaxScorePruned ||
			(needsPostFilter && len(tResp.Results) >= fetchTopK)
		resp.Stats = buildResultStats(resp.Hits, cands, omittedCap, omittedPost, moreAfterTopK || retrievalTruncated, budgetHit)
		projectResponseForMode(&resp, df)
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	hOpts := collections.HybridSearchOptions{
		Context: ctx,
		TopK:    reqTopK,
		Text: &collections.HybridTextQuery{
			IndexName:          store.TextIndexName,
			Phrase:             phraseQ,
			CandidateLimit:     phraseCandLimit,
			MaxPostingsScanned: phraseMaxPostings,
			IncludeTextMatches: true,
		},
		MaxChunksPerParent:   maxPerParent,
		IncludeDocuments:     true,
		DocumentFetchOptions: excludeEmbeddingFetchOpts(ctx, col),
	}
	if needsPostFilter {
		// Defer parent collapsing until after body_only / exact_literal / dedupe_content
		// so a non-body hit on the same file does not crowd out a true body hit.
		hOpts.MaxChunksPerParent = 0
	}
	if len(leaves) > 0 {
		hOpts.ScalarFilter = buildScalarFilter(leaves)
		hOpts.ScalarFilterStrategy = doccodec.HybridScalarFilterStrategy(col)
	}
	hResp, err := searchHybridWithRetry(col, hOpts)
	if err != nil {
		if strings.Contains(err.Error(), "text phrase query must be non-empty") {
			resp.Hits = []Hit{}
			resp.Notes = append(resp.Notes, "phrase_search requires at least one alphanumeric token; include a surrounding identifier or inspect via get_file_context")
			resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			return resp, nil
		}
		return resp, err
	}
	resp.HybridStats = &hResp.Stats
	applyParentCap := 0
	if needsPostFilter {
		applyParentCap = maxPerParent
	}
	hits, omittedCap, omittedPost, moreAfterTopK, matchedChunks := decodePhraseHybridResultsForCollection(e.store.CollectionName(col), e.store.TextAnalyzerFor(col), df, hResp.Results, opts, effSlop, topK, applyParentCap)
	if df.mode == ResponseModeLocations && colName == "repo" && !opts.ExcludeTests && len(hits) > 1 {
		// Surface production files ahead of test files while preserving BM25 order within each group.
		sort.SliceStable(hits, func(i, j int) bool {
			if hits[i].exactLiteralMatch != hits[j].exactLiteralMatch {
				return hits[i].exactLiteralMatch
			}
			return !isTestSourcePath(hits[i].Path) && isTestSourcePath(hits[j].Path)
		})
		for i := range hits {
			hits[i].Rank = i + 1
		}
	}
	cands := int(hResp.Stats.TextPhraseCandidatesChecked)
	if cands == 0 {
		cands = int(hResp.Stats.TextCandidatesScored)
	}
	if cands == 0 {
		cands = len(hResp.Results)
	}
	_, afterFilter, collapseRej, hybridTrunc, hybridBudget := hybridStatsSummary(&hResp.Stats, phraseCandLimit)
	if !needsPostFilter && col == e.store.RepoChunks && (len(hits) > 0 || opts.internalTrackMatchedChunks) && (collapseRej > 0 || afterFilter > len(hResp.Results)) {
		if probeChunks, err := populatePhraseMoreChunksInFile(col, hOpts, hits, int(hResp.Stats.CandidatesAfterFusion), afterFilter, reqTopK, phraseCandLimit, opts.internalTrackMatchedChunks); err != nil {
			return resp, err
		} else if len(probeChunks) > 0 {
			if matchedChunks == nil {
				matchedChunks = probeChunks
			} else {
				for parentID, chunkSet := range probeChunks {
					dst := matchedChunks[parentID]
					if dst == nil {
						dst = make(map[string]struct{}, len(chunkSet))
						matchedChunks[parentID] = dst
					}
					for ck := range chunkSet {
						dst[ck] = struct{}{}
					}
				}
			}
		}
	}
	resp.Hits = hits
	resp.phraseMatchedChunksByParent = matchedChunks
	totalOmittedCap := omittedCap + collapseRej
	budgetHit := hybridBudget || hResp.Stats.TextPostingsScanned >= phraseMaxPostings
	retrievalTruncated := hybridTrunc ||
		afterFilter > len(hResp.Results)+collapseRej ||
		(len(leaves) == 0 && int(hResp.Stats.TextPhraseCandidatesMatched) > len(hResp.Results)+collapseRej) ||
		(needsPostFilter && len(hResp.Results) >= reqTopK)
	resp.Stats = buildResultStats(resp.Hits, cands, totalOmittedCap, omittedPost, moreAfterTopK || retrievalTruncated, budgetHit)
	projectResponseForMode(&resp, df)
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

func (e *Engine) searchUnifiedBatch(ctx context.Context, opts UnifiedOptions, uniqueQ []string, start time.Time) (Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	topK := normalizeTopK(opts.TopK)
	perQTopK := min(max(topK, 10), 25)
	mode, err := e.resolveSearchMode(opts.Mode)
	if err != nil {
		return Response{}, err
	}
	wantRepo, wantGH := false, false
	if len(opts.Sources) == 0 {
		wantRepo, wantGH = true, true
	} else {
		for _, src := range opts.Sources {
			switch strings.ToLower(strings.TrimSpace(src)) {
			case "repo", "code":
				wantRepo = true
			case "issue", "issues", "pr", "prs", "comment", "comments":
				wantGH = true
			default:
				return Response{}, fmt.Errorf("unsupported source %q (want repo, issues, prs, or comments)", src)
			}
		}
	}
	if opts.PageMin > 0 || opts.PageMax > 0 {
		wantGH = false
	}
	allOKFQualified := len(uniqueQ) > 0
	embedQueries := make([]string, 0, len(uniqueQ))
	for _, q := range uniqueQ {
		parsed := parseOKFQuery(q)
		if !parsed.HasQualifiers {
			allOKFQualified = false
		}
		if strings.TrimSpace(parsed.ResidualQuery) != "" && (wantRepo || (!parsed.HasQualifiers && wantGH)) {
			embedQueries = append(embedQueries, parsed.ResidualQuery)
		}
	}
	if allOKFQualified {
		wantGH = false
	}
	pinnedRef := opts.Ref
	if strings.TrimSpace(opts.Ref) != "" {
		if !wantRepo {
			return Response{}, errors.New("commit-pinned ref is only supported when repo source is included")
		}
		ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
		if ovErr != nil {
			return Response{}, ovErr
		}
		if ov != nil && ov.TargetSHA != "" {
			pinnedRef = ov.TargetSHA
		}
	}
	var baseNotes []string
	if (mode == "hybrid" || mode == "vector") && e.store != nil && e.store.HasEmbedder() && len(embedQueries) > 0 && (wantRepo || wantGH) {
		backfillPending := false
		if wantRepo {
			if err := e.store.VerifyEmbeddingForScope("repo"); err != nil {
				if errors.Is(err, store.ErrEmbeddingBackfillPending) {
					backfillPending = true
				} else {
					return Response{}, err
				}
			}
		}
		if wantGH {
			if err := e.store.VerifyEmbeddingForScope("github"); err != nil {
				if errors.Is(err, store.ErrEmbeddingBackfillPending) {
					backfillPending = true
				} else {
					return Response{}, err
				}
			}
		}
		if backfillPending {
			if mode == "vector" {
				return Response{}, errVectorBackfillPending
			}
			mode = "lexical"
			baseNotes = appendUniqueNotes(baseNotes, embeddingBackfillNote)
		} else {
			// Pre-warm query embedding cache in a single batch RPC so concurrent
			// SearchUnified sub-queries hit the cache in O(1), using qualifier-stripped
			// residual text and skipping empty qualifier-only sub-queries.
			if _, err := e.embedQueryBatch(ctx, embedQueries); err != nil {
				return Response{}, err
			}
		}
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	subResponses := make([]Response, len(uniqueQ))
	subErrs := make([]error, len(uniqueQ))
	var wg sync.WaitGroup
	for i, q := range uniqueQ {
		wg.Add(1)
		go func(idx int, query string) {
			defer wg.Done()
			sub := opts
			sub.Ref = pinnedRef
			sub.Query = query
			sub.Queries = nil
			sub.Mode = mode
			sub.TopK = perQTopK
			res, subErr := e.SearchUnified(subCtx, sub)
			subResponses[idx] = res
			subErrs[idx] = subErr
			if subErr != nil {
				cancel()
			}
		}(i, q)
	}
	wg.Wait()

	var firstErr error
	for _, subErr := range subErrs {
		if subErr == nil {
			continue
		}
		if firstErr == nil || (errors.Is(firstErr, context.Canceled) && !errors.Is(subErr, context.Canceled)) {
			firstErr = subErr
		}
	}
	if firstErr != nil {
		return Response{}, firstErr
	}
	return mergeBatchResponses(start, uniqueQ, mode, topK, opts.MaxPerParent, effectiveDedupeContent(opts.DedupeContent), opts.ResponseMode, subResponses, baseNotes), nil
}

// SearchUnified fans out across repo code/docs, GitHub issues, PRs, and comments concurrently.
func (e *Engine) SearchUnified(ctx context.Context, opts UnifiedOptions) (Response, error) {
	start := time.Now()
	if len(opts.Queries) > 0 {
		uniqueQ := dedupeBatchQueries(opts.Query, opts.Queries, 6)
		if len(uniqueQ) == 1 {
			opts.Query = uniqueQ[0]
			opts.Queries = nil
		} else if len(uniqueQ) > 1 {
			return e.searchUnifiedBatch(ctx, opts, uniqueQ, start)
		}
	}
	if strings.TrimSpace(opts.Query) == "" {
		return Response{}, errors.New("query is required")
	}
	okfQ := parseOKFQuery(opts.Query)
	topK := normalizeTopK(opts.TopK)
	mode, err := e.resolveSearchMode(opts.Mode)
	if err != nil {
		return Response{}, err
	}
	vectorMode, err := e.resolveVectorMode(opts.VectorMode)
	if err != nil {
		return Response{}, err
	}
	df, err := makeDecodeFormatForTopK(opts.ResponseMode, opts.MaxPassageRunes, topK, opts.Explain, e.getEnclosingSpanFunc())
	if err != nil {
		return Response{}, err
	}
	if _, err := normalizeFuzzyMode(opts.Fuzzy); err != nil {
		return Response{}, err
	}
	if opts.PageMin < 0 || opts.PageMax < 0 {
		return Response{}, errors.New("page_min and page_max must be >= 0")
	}
	if opts.PageMin > 0 && opts.PageMax > 0 && opts.PageMax < opts.PageMin {
		return Response{}, fmt.Errorf("page_max (%d) must be >= page_min (%d)", opts.PageMax, opts.PageMin)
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
	if opts.PageMin > 0 || opts.PageMax > 0 {
		// GitHub issues/PRs/comments do not carry PDF page numbers; exclude them
		// whenever page_min or page_max is requested, even when explicitly listed in sources.
		wantIssues, wantPRs, wantComments = false, false, false
	}
	if okfQ.HasQualifiers {
		// GitHub items are never OKF concepts; automatically restrict to repo source.
		wantIssues, wantPRs, wantComments = false, false, false
		if !wantRepo {
			resp := Response{
				Query:     opts.Query,
				Mode:      mode,
				ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
				Snapshot:  e.currentSnapshot(),
				Stats:     buildResultStats(nil, 0, 0, 0, false, false),
				Hits:      []Hit{},
			}
			projectResponseForMode(&resp, df)
			return resp, nil
		}
	}
	maxPerParent := opts.MaxPerParent
	if maxPerParent <= 0 {
		maxPerParent = 2
	}

	needEmbed := !(okfQ.HasQualifiers && strings.TrimSpace(okfQ.ResidualQuery) == "")
	var pinnedOverlay *commitOverlay
	if strings.TrimSpace(opts.Ref) != "" {
		if !wantRepo {
			return Response{}, errors.New("commit-pinned ref is only supported when repo source is included")
		}
		ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
		if ovErr != nil {
			return Response{}, ovErr
		}
		if mode == "vector" && needEmbed && !ov.onlyHides() {
			return Response{}, errors.New("commit-pinned ref failed closed: pure vector mode cannot search uncommitted/diffed overlay files without drift; use lexical or hybrid mode")
		}
		if !ov.isFastPath() && (strings.TrimSpace(opts.Author) != "" || opts.PageMin > 0 || opts.PageMax > 0) {
			includeHTML := e.store != nil && e.store.Config().EffectiveIndexRichDocs()
			if docPath, hasChangedDoc := ov.firstChangedStructuredDoc(includeHTML); hasChangedDoc {
				return Response{}, fmt.Errorf(
					"commit-pinned ref failed closed: page/author filters cannot be served for ref %q because document %q changed relative to indexed commit %s",
					strings.TrimSpace(opts.Ref), docPath, ov.BaseSHA,
				)
			}
		}
		pinnedOverlay = ov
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

	var qVec []float32
	var notes []string
	scopeVerified := false
	if (mode == "hybrid" || mode == "vector") && needEmbed {
		// Pre-verify requested embedding scopes before making any embedding HTTP call
		// so scope mismatches fail closed immediately without wasted work.
		backfillPending := false
		if wantRepo {
			if err := e.store.VerifyEmbeddingForScope("repo"); err != nil {
				if errors.Is(err, store.ErrEmbeddingBackfillPending) {
					backfillPending = true
				} else {
					return Response{}, err
				}
			}
		}
		if len(ghScopes) > 0 {
			if err := e.store.VerifyEmbeddingForScope("github"); err != nil {
				if errors.Is(err, store.ErrEmbeddingBackfillPending) {
					backfillPending = true
				} else {
					return Response{}, err
				}
			}
		}
		if backfillPending {
			if mode == "vector" {
				return Response{}, errVectorBackfillPending
			}
			mode = "lexical"
			notes = appendUniqueNotes(notes, embeddingBackfillNote)
		} else {
			scopeVerified = true
			qVec, err = e.embedQuery(ctx, okfQ.ResidualQuery)
			if err != nil {
				return Response{}, err
			}
		}
	}

	var mu sync.Mutex
	var lists [][]Hit
	var totalCands, totalOmittedCap, totalOmittedPost int
	var anyBudgetHit, anySubTruncated bool
	var firstErr error
	var wg sync.WaitGroup

	addResp := func(r Response, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil && firstErr == nil {
			firstErr = err
			return
		}
		if len(r.Notes) > 0 {
			notes = appendUniqueNotes(notes, r.Notes...)
		}
		if r.Stats != nil {
			totalCands += r.Stats.CandidatesEvaluated
			totalOmittedCap += r.Stats.OmittedByParentCap
			totalOmittedPost += r.Stats.OmittedByPostFilter
			anyBudgetHit = anyBudgetHit || r.Stats.CandidateBudgetExhausted
			anySubTruncated = anySubTruncated || r.Stats.Truncated
		}
		if len(r.Hits) > 0 {
			lists = append(lists, r.Hits)
		}
	}

	if wantRepo {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.searchCodeWithVec(ctx, CodeOptions{
				Query:            opts.Query,
				Mode:             mode,
				VectorMode:       vectorMode,
				Operator:         opts.Operator,
				QueryMode:        opts.QueryMode,
				Fuzzy:            opts.Fuzzy,
				Author:           opts.Author,
				PageMin:          opts.PageMin,
				PageMax:          opts.PageMax,
				TopK:             topK,
				MaxChunksPerFile: maxPerParent,
				ResponseMode:     df.mode,
				MaxPassageRunes:  df.maxPassageRunes,
				DedupeContent:    opts.DedupeContent,
				Explain:          opts.Explain,
			}, qVec, scopeVerified, pinnedOverlay)
			addResp(r, err)
		}()
	}

	for _, sc := range ghScopes {
		scope := sc
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.searchGitHubWithVec(ctx, GitHubOptions{
				Query:           opts.Query,
				Scope:           scope,
				Mode:            mode,
				VectorMode:      vectorMode,
				Operator:        opts.Operator,
				QueryMode:       opts.QueryMode,
				Fuzzy:           opts.Fuzzy,
				Author:          opts.Author,
				ExcludeBots:     opts.ExcludeBots,
				TopK:            topK,
				MaxPerThread:    maxPerParent,
				ResponseMode:    df.mode,
				MaxPassageRunes: df.maxPassageRunes,
				Explain:         opts.Explain,
			}, qVec, scopeVerified)
			addResp(r, err)
		}()
	}

	wg.Wait()
	if firstErr != nil {
		return Response{}, firstErr
	}
	merged, moreMerged := mergeRankedListsDetailed(lists, topK)
	snap := e.currentSnapshot()
	if pinnedOverlay != nil {
		snap = pinnedOverlay.stampSnapshot(snap)
	}
	resp := Response{
		Query:     opts.Query,
		Mode:      mode,
		ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		Snapshot:  snap,
		Stats:     buildResultStats(merged, totalCands, totalOmittedCap, totalOmittedPost, moreMerged || anySubTruncated, anyBudgetHit),
		Hits:      merged,
		Notes:     notes,
	}
	projectResponseForMode(&resp, df)
	return resp, nil
}

// DefaultPDFPageSliceCap limits default page-range slices returned by
// GetFileContextWithOptions unless Full is true.
const DefaultPDFPageSliceCap = 10

// FileChunkView is returned by GetFileContext.
type FileChunkView struct {
	Path         string        `json:"path,omitempty"`
	ChunkOrdinal int           `json:"chunk_ordinal"`
	ChunkCount   int           `json:"chunk_count"`
	Heading      string        `json:"heading,omitempty"`
	StartLine    int           `json:"start_line"`
	EndLine      int           `json:"end_line"`
	StartPage    int           `json:"start_page,omitempty"`
	EndPage      int           `json:"end_page,omitempty"`
	PageLabel    string        `json:"page_label,omitempty"`
	BBox         *extract.BBox `json:"bbox,omitempty"`
	MediaKind    string        `json:"media_kind,omitempty"`
	IsReferences bool          `json:"is_references,omitempty"`
	Body         string        `json:"body"`
}

// PageChunkSummary summarizes one indexed PDF page inside DocOutlineView.
type PageChunkSummary struct {
	PageNum    int    `json:"page_num"`
	PageLabel  string `json:"page_label,omitempty"`
	FirstChunk string `json:"first_chunk,omitempty"`
	LastChunk  string `json:"last_chunk,omitempty"`
	ChunkCount int    `json:"chunk_count,omitempty"`
	StartLine  int    `json:"start_line,omitempty"`
	EndLine    int    `json:"end_line,omitempty"`
	OCRUsed    bool   `json:"ocr_used,omitempty"`
	Complex    bool   `json:"complex,omitempty"`
}

// DocOutlineView is the O(1) PDF table-of-contents and page-map summary served
// directly from TreeDB's doc_outlines collection.
type DocOutlineView struct {
	DocTitle         string                  `json:"doc_title,omitempty"`
	DocAuthor        string                  `json:"doc_author,omitempty"`
	PageCount        int                     `json:"page_count"`
	ExtractorVersion string                  `json:"extractor_version,omitempty"`
	DocIDs           []string                `json:"doc_ids,omitempty"`
	ComplexPages     []int                   `json:"complex_pages,omitempty"`
	Outline          []extract.OutlineNode   `json:"outline,omitempty"`
	Captions         []extract.CaptionAnchor `json:"captions,omitempty"`
	Pages            []PageChunkSummary      `json:"pages,omitempty"`
}

// FileContextOptions configures GetFileContextWithOptions for both code files
// (line/chunk slicing) and PDF documents (O(1) doc_outlines outline & page slicing).
type FileContextOptions struct {
	Path         string `json:"path"`
	Ref          string `json:"ref,omitempty"`
	ChunkOrdinal *int   `json:"chunk_ordinal,omitempty"`
	StartLine    int    `json:"start_line,omitempty"`
	EndLine      int    `json:"end_line,omitempty"`
	StartPage    int    `json:"start_page,omitempty"`
	EndPage      int    `json:"end_page,omitempty"`
	Outline      bool   `json:"outline,omitempty"`
	Full         bool   `json:"full,omitempty"`
}

// FileContextResponse is returned by GetFileContextDetailed, GetFileContextWithOptions,
// and the MCP get_file_context tool. It distinguishes indexed files from excluded,
// missing, and not-yet-indexed paths.
type FileContextResponse struct {
	Path         string          `json:"path"`
	Status       string          `json:"status"`                // "indexed", "excluded", "not_found", "unindexed"
	SkipReason   string          `json:"skip_reason,omitempty"` // e.g. "excluded_extension", "too_large", "empty_or_binary", "not_found", "not_indexed_yet"
	Detail       string          `json:"detail,omitempty"`
	Snapshot     *SnapshotInfo   `json:"snapshot,omitempty"`
	Outline      *DocOutlineView `json:"outline,omitempty"`
	PageCount    int             `json:"page_count,omitempty"`
	StartPage    int             `json:"start_page,omitempty"`
	EndPage      int             `json:"end_page,omitempty"`
	ComplexPages []int           `json:"complex_pages,omitempty"`
	Notes        []string        `json:"notes,omitempty"`
	Chunks       []FileChunkView `json:"chunks"`
}

// MaxFileContextBatch is the maximum number of paths supported by GetFilesContextAtRef.
const MaxFileContextBatch = 16

// FileContextRequest specifies one file or line/chunk slice inside GetFilesContextAtRef.
type FileContextRequest struct {
	Path         string `json:"path"`
	StartLine    int    `json:"start_line,omitempty"`
	EndLine      int    `json:"end_line,omitempty"`
	ChunkOrdinal *int   `json:"chunk_ordinal,omitempty"`
	// ExactSource uses indexed eligibility and reads lines from the pinned Git blob.
	ExactSource bool `json:"-"`
}

// FileContextItem is one per-file result entry returned by GetFilesContextAtRef.
type FileContextItem struct {
	Path            string `json:"path"`
	StartLine       int    `json:"start_line,omitempty"`
	EndLine         int    `json:"end_line,omitempty"`
	TotalLines      int    `json:"total_lines,omitempty"`
	Content         string `json:"content,omitempty"`
	ChunkOrdinal    *int   `json:"chunk_ordinal,omitempty"`
	Status          string `json:"status,omitempty"`
	SkipReason      string `json:"skip_reason,omitempty"`
	Error           string `json:"error,omitempty"`
	sourceNeedsBlob bool
	// SourceDeferred tells the page encoder to resume at this path on a fresh budget.
	SourceDeferred bool `json:"-"`
}

// BatchFileContextResponse is returned by GetFilesContextAtRef and batch MCP
// get_file_context calls.
type BatchFileContextResponse struct {
	Repo     string            `json:"repo,omitempty"`
	Ref      string            `json:"ref,omitempty"`
	Snapshot *SnapshotInfo     `json:"snapshot,omitempty"`
	Files    []FileContextItem `json:"files"`
}

// GetFilesContextAtRef fetches file context for up to MaxFileContextBatch
// requests under a single consistent snapshot / commit overlay, resolving
// resolveCommitOverlay once before reading and running verifyOverlayBaseStable
// once afterward. Missing or excluded files populate per-item Error without
// discarding valid sibling files, while invalid arguments or bad refs fail upfront.
func (e *Engine) GetFilesContextAtRef(ctx context.Context, reqs []FileContextRequest, ref string) (BatchFileContextResponse, error) {
	if e == nil || e.store == nil || e.store.RepoChunks == nil {
		return BatchFileContextResponse{}, errors.New("search engine store is unavailable")
	}
	if len(reqs) == 0 {
		return BatchFileContextResponse{}, errors.New("paths is required")
	}
	if len(reqs) > MaxFileContextBatch {
		return BatchFileContextResponse{}, fmt.Errorf("paths exceeds maximum batch size of %d (got %d)", MaxFileContextBatch, len(reqs))
	}
	for i, req := range reqs {
		if strings.TrimSpace(req.Path) == "" {
			return BatchFileContextResponse{}, fmt.Errorf("paths[%d].path is required", i)
		}
		if req.StartLine < 0 || req.EndLine < 0 {
			return BatchFileContextResponse{}, fmt.Errorf("paths[%d]: start_line and end_line must be >= 0", i)
		}
		if req.StartLine > 0 && req.EndLine > 0 && req.EndLine < req.StartLine {
			return BatchFileContextResponse{}, fmt.Errorf("paths[%d]: end_line (%d) must be >= start_line (%d)", i, req.EndLine, req.StartLine)
		}
		if req.ExactSource {
			if norm, ok := normalizeSafeRelPath(req.Path); !ok || norm != req.Path || strings.ContainsRune(req.Path, 0) {
				return BatchFileContextResponse{}, fmt.Errorf("paths[%d]: exact source requires a canonical repository-relative path", i)
			}
		}
		if req.ExactSource && (strings.TrimSpace(ref) == "" || req.StartLine == 0 || req.EndLine == 0 || req.ChunkOrdinal != nil) {
			return BatchFileContextResponse{}, fmt.Errorf("paths[%d]: exact source requires a ref and explicit line range", i)
		}
		if req.ChunkOrdinal != nil && *req.ChunkOrdinal < 0 {
			return BatchFileContextResponse{}, fmt.Errorf("paths[%d]: chunk_ordinal must be >= 0", i)
		}
	}

	trimmedRef, err := validateCommitRefArg(ref)
	if err != nil {
		return BatchFileContextResponse{}, err
	}

	maxAttempts := 1
	if trimmedRef != "" {
		maxAttempts = 2
	}

	type itemPlan struct {
		trimmed     string
		lookupPath  string
		masked      bool
		ovFile      *overlayFile
		baseIDs     [][]byte
		wantedIDs   [][]byte
		lastID      []byte
		missingBase bool
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		var ov *commitOverlay
		if trimmedRef != "" {
			ov, err = e.resolveCommitOverlay(ctx, trimmedRef)
			if err != nil {
				return BatchFileContextResponse{}, err
			}
		}

		var plans []itemPlan
		var docsByID map[string]repoChunkDoc
		if err := func() error {
			var view *collections.CollectionReadView
			ensureView := func() (*collections.CollectionReadView, error) {
				if view != nil {
					return view, nil
				}
				v, err := e.store.RepoChunks.OpenCollectionReadView()
				if err != nil {
					return nil, err
				}
				view = v
				return view, nil
			}
			defer func() {
				if view != nil {
					_ = view.Close()
				}
			}()

			plans = make([]itemPlan, len(reqs))
			var uniqueIDs [][]byte
			seenID := make(map[string]struct{})
			addID := func(id []byte) {
				k := string(id)
				if _, ok := seenID[k]; ok {
					return
				}
				seenID[k] = struct{}{}
				uniqueIDs = append(uniqueIDs, id)
			}

			for i, req := range reqs {
				trimmed := strings.TrimSpace(req.Path)
				lookupPath := trimmed
				if norm, ok := normalizeSafeRelPath(trimmed); ok {
					lookupPath = norm
				}
				plan := itemPlan{
					trimmed:    trimmed,
					lookupPath: lookupPath,
				}

				if ov != nil && !ov.isFastPath() {
					if ovFile, masked := ov.Files[lookupPath]; masked {
						plan.masked = true
						plan.ovFile = ovFile
						plans[i] = plan
						continue
					}
				}

				v, err := ensureView()
				if err != nil {
					return err
				}
				ids, err := chunkChildrenFromReadView(v, store.EncodeParentID(lookupPath))
				if err != nil {
					return err
				}
				if len(ids) == 0 && lookupPath != trimmed {
					if rawIDs, rawErr := chunkChildrenFromReadView(v, store.EncodeParentID(trimmed)); rawErr == nil && len(rawIDs) > 0 {
						ids = rawIDs
						plan.lookupPath = trimmed
					}
				}
				if len(ids) == 0 {
					plan.missingBase = true
					plans[i] = plan
					continue
				}

				// Index chunks can be sanitized or omit Markdown frontmatter.
				// For exact source only the eligibility check is needed here.
				if req.ExactSource {
					plans[i] = plan
					continue
				}
				plan.baseIDs = ids
				plan.lastID = ids[len(ids)-1]
				addID(plan.lastID)

				if req.ChunkOrdinal != nil {
					ord := *req.ChunkOrdinal
					for idx, id := range ids {
						if idx < ord-1 || idx > ord+1 {
							continue
						}
						plan.wantedIDs = append(plan.wantedIDs, id)
						addID(id)
					}
				} else {
					plan.wantedIDs = ids
					for _, id := range ids {
						addID(id)
					}
				}
				plans[i] = plan
			}

			docsByID = make(map[string]repoChunkDoc, len(uniqueIDs))
			if len(uniqueIDs) > 0 {
				v, err := ensureView()
				if err != nil {
					return err
				}
				fetched, _, err := fetchProjectedDocsFromView(ctx, e.store.RepoChunks, v, uniqueIDs)
				if err != nil {
					return err
				}
				for _, r := range fetched {
					if !r.Found || len(r.Document) == 0 {
						continue
					}
					var doc repoChunkDoc
					if err := decodeRepoChunkDoc(r.Document, &doc); err != nil {
						continue
					}
					docsByID[string(r.ID)] = doc
				}
			}
			return nil
		}(); err != nil {
			return BatchFileContextResponse{}, err
		}

		if ov != nil && !e.verifyOverlayBaseStable(ov) {
			if attempt+1 < maxAttempts {
				continue
			}
			return BatchFileContextResponse{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
		}

		cfg := e.store.Config()
		var subdirPrefix string
		subdirResolved := false

		files := make([]FileContextItem, len(reqs))
		for i, req := range reqs {
			plan := plans[i]
			if req.ExactSource && !plan.missingBase && (!plan.masked || (plan.ovFile != nil && plan.ovFile.Status == "indexed")) {
				files[i] = FileContextItem{Path: plan.lookupPath, Status: "indexed", sourceNeedsBlob: true}
				continue
			}
			if plan.masked {
				ovFile := plan.ovFile
				if ovFile == nil || ovFile.Status == "deleted" {
					detail := ""
					if ovFile != nil && ovFile.Detail != "" {
						detail = ovFile.Detail
					} else {
						detail = fmt.Sprintf("file does not exist at commit %s", ov.TargetSHA)
					}
					files[i] = FileContextItem{
						Path:       plan.lookupPath,
						Status:     "not_found",
						SkipReason: "not_found",
						Error:      detail,
					}
					continue
				}
				if ovFile.Status != "indexed" {
					files[i] = FileContextItem{
						Path:       plan.lookupPath,
						Status:     ovFile.Status,
						SkipReason: ovFile.SkipReason,
						Error:      formatFileContextError(ovFile.Status, ovFile.SkipReason, ovFile.Detail),
					}
					continue
				}
				totalLines := 0
				if len(ovFile.Chunks) > 0 {
					totalLines = ovFile.Chunks[len(ovFile.Chunks)-1].EndLine
				}
				matched := make([]FileChunkView, 0, len(ovFile.Chunks))
				for idx, ch := range ovFile.Chunks {
					if req.ChunkOrdinal != nil {
						ord := *req.ChunkOrdinal
						if idx < ord-1 || idx > ord+1 {
							continue
						}
					}
					if req.StartLine > 0 && ch.EndLine < req.StartLine {
						continue
					}
					if req.EndLine > 0 && ch.StartLine > req.EndLine {
						continue
					}
					matched = append(matched, FileChunkView{
						Path:         ch.Path,
						ChunkOrdinal: ch.ChunkOrdinal,
						ChunkCount:   ch.ChunkCount,
						Heading:      ch.Heading,
						StartLine:    ch.StartLine,
						EndLine:      ch.EndLine,
						Body:         ch.Body,
					})
				}
				files[i] = buildFileContextItem(plan.lookupPath, totalLines, req, matched)
				continue
			}

			if plan.missingBase {
				var status, skipReason, detail string
				itemPath := plan.lookupPath
				if ov != nil {
					if !subdirResolved {
						subdirPrefix, _ = gitRepoSubdirPrefix(ctx, cfg.RepoDir)
						subdirResolved = true
					}
					status, skipReason, detail = classifyCommitPathWithPrefix(ctx, cfg, cfg.RepoDir, subdirPrefix, ov.TargetSHA, plan.lookupPath)
				} else {
					itemPath = plan.trimmed
					if norm, ok := normalizeSafeRelPath(plan.trimmed); ok {
						itemPath = norm
					}
					status, skipReason, detail = classifyUnindexedFileWithStore(e.store, cfg, plan.trimmed)
				}
				files[i] = FileContextItem{
					Path:       itemPath,
					Status:     status,
					SkipReason: skipReason,
					Error:      formatFileContextError(status, skipReason, detail),
				}
				continue
			}

			totalLines := 0
			if lastDoc, ok := docsByID[string(plan.lastID)]; ok {
				totalLines = lastDoc.Meta.EndLine
			}
			matched := make([]FileChunkView, 0, len(plan.wantedIDs))
			for _, id := range plan.wantedIDs {
				doc, ok := docsByID[string(id)]
				if !ok {
					continue
				}
				if req.StartLine > 0 && doc.Meta.EndLine < req.StartLine {
					continue
				}
				if req.EndLine > 0 && doc.Meta.StartLine > req.EndLine {
					continue
				}
				matched = append(matched, FileChunkView{
					Path:         doc.Path,
					ChunkOrdinal: doc.ChunkOrdinal,
					ChunkCount:   doc.Meta.ChunkCount,
					Heading:      doc.Heading,
					StartLine:    doc.Meta.StartLine,
					EndLine:      doc.Meta.EndLine,
					Body:         doc.Body,
				})
			}
			files[i] = buildFileContextItem(plan.lookupPath, totalLines, req, matched)
		}

		if ov != nil {
			fillExactSourceRanges(ctx, cfg.RepoDir, ov.TargetSHA, reqs, files)
		}
		snap := e.currentSnapshot()
		if ov != nil {
			snap = ov.stampSnapshot(snap)
		}
		repoName := ""
		if snap != nil {
			repoName = snap.Repo
		}
		return BatchFileContextResponse{
			Repo:     repoName,
			Ref:      trimmedRef,
			Snapshot: snap,
			Files:    files,
		}, nil
	}
	return BatchFileContextResponse{}, errors.New("commit-pinned ref failed closed: unable to obtain stable base snapshot")
}

func formatFileContextError(status, skipReason, detail string) string {
	switch {
	case skipReason != "" && detail != "":
		return skipReason + ": " + detail
	case detail != "":
		return detail
	case skipReason != "":
		return skipReason
	case status != "":
		return status
	default:
		return "file context unavailable"
	}
}

func buildFileContextItem(path string, totalLines int, req FileContextRequest, matched []FileChunkView) FileContextItem {
	item := FileContextItem{
		Path:       path,
		TotalLines: totalLines,
		Status:     "indexed",
	}
	if len(matched) == 0 {
		item.Error = "file is indexed but no chunks match the requested ordinal or line range"
		return item
	}
	if req.ChunkOrdinal == nil && (req.StartLine > 0 || req.EndLine > 0) {
		content, actualStart, actualEnd := sliceStitchedChunksToRange(matched, req.StartLine, req.EndLine)
		item.StartLine = actualStart
		item.EndLine = actualEnd
		item.Content = content
	} else {
		item.StartLine = matched[0].StartLine
		item.EndLine = matched[len(matched)-1].EndLine
		item.Content = stitchChunkContents(matched)
	}
	if item.TotalLines < matched[len(matched)-1].EndLine {
		item.TotalLines = matched[len(matched)-1].EndLine
	}
	ord := matched[0].ChunkOrdinal
	if req.ChunkOrdinal != nil {
		ord = *req.ChunkOrdinal
	}
	item.ChunkOrdinal = &ord
	return item
}

func sliceStitchedChunksToRange(chunks []FileChunkView, startLine, endLine int) (string, int, int) {
	if len(chunks) == 0 {
		return "", 0, 0
	}
	stitched := stitchChunkContents(chunks)
	baseStart := chunks[0].StartLine
	if baseStart <= 0 {
		baseStart = 1
	}
	lines := strings.Split(stitched, "\n")
	// Avoid counting a trailing empty element from a final '\n' as an extra line.
	hasTrailingNL := len(lines) > 1 && lines[len(lines)-1] == ""
	if hasTrailingNL {
		lines = lines[:len(lines)-1]
	}
	totalSpan := len(lines)
	if totalSpan == 0 {
		return "", baseStart, baseStart
	}
	baseEnd := baseStart + totalSpan - 1
	lo := baseStart
	if startLine > lo {
		lo = startLine
	}
	hi := baseEnd
	if endLine > 0 && endLine < hi {
		hi = endLine
	}
	if lo > hi {
		lo = baseStart
		hi = baseEnd
	}
	fromIdx := lo - baseStart
	toIdx := hi - baseStart + 1
	if fromIdx < 0 {
		fromIdx = 0
	}
	if toIdx > len(lines) {
		toIdx = len(lines)
	}
	return strings.Join(lines[fromIdx:toIdx], "\n"), lo, hi
}

func stitchChunkContents(chunks []FileChunkView) string {
	if len(chunks) == 0 {
		return ""
	}
	if len(chunks) == 1 {
		return chunks[0].Body
	}
	var b strings.Builder
	b.WriteString(chunks[0].Body)
	prevEnd := chunks[0].EndLine
	for i := 1; i < len(chunks); i++ {
		next := chunks[i]
		body := next.Body
		if body == "" {
			continue
		}
		if next.StartLine > 0 && prevEnd > 0 && next.StartLine <= prevEnd {
			cur := b.String()
			if next.StartLine == prevEnd && cur != "" && !strings.HasSuffix(cur, "\n") && !strings.HasPrefix(body, "\n") && lastLineOf(cur) != firstLineOf(body) {
				overlap := longestSuffixPrefixOverlap(lastLineOf(cur), firstLineOf(body))
				b.WriteString(body[overlap:])
			} else {
				overlapLines := prevEnd - next.StartLine + 1
				trimmed := dropMatchingOverlapPrefix(cur, body, overlapLines)
				if trimmed != "" {
					if cur != "" && !strings.HasSuffix(cur, "\n") && !strings.HasPrefix(trimmed, "\n") {
						b.WriteByte('\n')
					}
					b.WriteString(trimmed)
				}
			}
		} else {
			cur := b.String()
			if cur != "" && !strings.HasSuffix(cur, "\n") && !strings.HasPrefix(body, "\n") {
				b.WriteByte('\n')
			}
			b.WriteString(body)
		}
		if next.EndLine > prevEnd {
			prevEnd = next.EndLine
		}
	}
	return b.String()
}

func lastLineOf(s string) string {
	if idx := strings.LastIndexByte(s, '\n'); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func firstLineOf(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

func longestSuffixPrefixOverlap(a, b string) int {
	limit := min(len(a), len(b))
	for n := limit; n >= 1; n-- {
		if (n == len(b) || utf8.RuneStart(b[n])) && a[len(a)-n:] == b[:n] {
			return n
		}
	}
	return 0
}

func dropMatchingOverlapPrefix(prevText, nextText string, maxOverlapLines int) string {
	if maxOverlapLines <= 0 || prevText == "" || nextText == "" {
		return nextText
	}
	prevLines := strings.Split(strings.TrimSuffix(prevText, "\n"), "\n")

	// Under SeparatorPlacementStart, a chunk can begin on the trailing '\n'
	// separator of non-empty line StartLine rather than at the start of line
	// StartLine. In that layout, nextText[0] belongs to StartLine and only the
	// lines after it (StartLine+1..prevEnd, i.e. maxOverlapLines-1 lines) can
	// overlap with prevText.
	if strings.HasPrefix(nextText, "\n") && maxOverlapLines <= len(prevLines) && prevLines[len(prevLines)-maxOverlapLines] != "" {
		remOverlap := maxOverlapLines - 1
		if remOverlap == 0 {
			if strings.HasSuffix(prevText, "\n") {
				return nextText[1:]
			}
			return nextText
		}
		trimmed, matched := dropPrefixLines(prevLines, prevText, nextText[1:], remOverlap)
		if matched > 0 {
			return trimmed
		}
		return nextText
	}

	trimmed, _ := dropPrefixLines(prevLines, prevText, nextText, maxOverlapLines)
	return trimmed
}

func dropPrefixLines(prevLines []string, prevText, candidate string, maxLines int) (string, int) {
	if maxLines <= 0 || candidate == "" {
		return candidate, 0
	}
	candLines := strings.Split(strings.TrimSuffix(candidate, "\n"), "\n")
	limit := min(maxLines, min(len(prevLines), len(candLines)))
	for k := limit; k >= 1; k-- {
		match := true
		prevOff := len(prevLines) - k
		for j := 0; j < k; j++ {
			if prevLines[prevOff+j] != candLines[j] {
				match = false
				break
			}
		}
		if match {
			pos := 0
			for j := 0; j < k; j++ {
				nl := strings.IndexByte(candidate[pos:], '\n')
				if nl < 0 {
					return "", k
				}
				pos += nl + 1
			}
			if pos == len(candidate) && !strings.HasSuffix(prevText, "\n") && strings.HasSuffix(candidate, "\n") {
				return "\n", k
			}
			return candidate[pos:], k
		}
	}
	return candidate, 0
}

// GetFileContextAtRef returns file chunks pinned to git ref when ref is non-empty,
// failing closed if ref cannot be resolved, or delegates to GetFileContextDetailed when empty.
func (e *Engine) GetFileContextAtRef(ctx context.Context, path, ref string, ordinal int, startLine, endLine int) (FileContextResponse, error) {
	if strings.TrimSpace(ref) == "" {
		return e.GetFileContextDetailed(path, ordinal, startLine, endLine)
	}
	for attempt := 0; attempt < 2; attempt++ {
		ov, err := e.resolveCommitOverlay(ctx, ref)
		if err != nil {
			return FileContextResponse{}, err
		}
		trimmed := strings.TrimSpace(path)
		lookupPath := trimmed
		if norm, ok := normalizeSafeRelPath(trimmed); ok {
			lookupPath = norm
		}
		if !ov.isFastPath() {
			if ovFile, masked := ov.Files[lookupPath]; masked {
				resp := FileContextResponse{
					Path:     lookupPath,
					Snapshot: ov.stampSnapshot(e.currentSnapshot()),
					Chunks:   []FileChunkView{},
				}
				if ovFile == nil || ovFile.Status == "deleted" {
					resp.Status = "not_found"
					resp.SkipReason = "not_found"
					if ovFile != nil && ovFile.Detail != "" {
						resp.Detail = ovFile.Detail
					} else {
						resp.Detail = fmt.Sprintf("file does not exist at commit %s", ov.TargetSHA)
					}
					return resp, nil
				}
				if ovFile.Status != "indexed" {
					resp.Status = ovFile.Status
					resp.SkipReason = ovFile.SkipReason
					resp.Detail = ovFile.Detail
					return resp, nil
				}
				resp.Status = "indexed"
				out := make([]FileChunkView, 0, len(ovFile.Chunks))
				for idx, ch := range ovFile.Chunks {
					if ordinal >= 0 && (idx < ordinal-1 || idx > ordinal+1) {
						continue
					}
					if startLine > 0 && ch.EndLine < startLine {
						continue
					}
					if endLine > 0 && ch.StartLine > endLine {
						continue
					}
					out = append(out, FileChunkView{
						Path:         ch.Path,
						ChunkOrdinal: ch.ChunkOrdinal,
						ChunkCount:   ch.ChunkCount,
						Heading:      ch.Heading,
						StartLine:    ch.StartLine,
						EndLine:      ch.EndLine,
						Body:         ch.Body,
					})
				}
				if ordinal < 0 && (startLine > 0 || endLine > 0) && len(out) > 0 {
					content, actualStart, actualEnd := sliceStitchedChunksToRange(out, startLine, endLine)
					out = []FileChunkView{{
						Path:         lookupPath,
						ChunkOrdinal: out[0].ChunkOrdinal,
						ChunkCount:   out[0].ChunkCount,
						StartLine:    actualStart,
						EndLine:      actualEnd,
						Body:         content,
					}}
				}
				resp.Chunks = out
				if len(out) == 0 {
					resp.Detail = "file is indexed at commit but no chunks match the requested ordinal or line range"
				}
				return resp, nil
			}
		}

		// Query base TreeDB directly through a single snapshot without falling back
		// to live filesystem classification.
		resolvedPath, chunks, found, err := func() (string, []FileChunkView, bool, error) {
			view, err := e.store.RepoChunks.OpenCollectionReadView()
			if err != nil {
				return "", nil, false, err
			}
			defer view.Close()
			return readFileContextFromView(ctx, e.store.RepoChunks, view, lookupPath, trimmed, ordinal, startLine, endLine)
		}()
		if err != nil {
			return FileContextResponse{}, err
		}
		if !e.verifyOverlayBaseStable(ov) {
			if attempt == 0 {
				continue
			}
			return FileContextResponse{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
		}
		if !found {
			cfg := e.store.Config()
			status, skipReason, detail := classifyCommitPath(ctx, cfg, cfg.RepoDir, ov.TargetSHA, lookupPath)
			return FileContextResponse{
				Path:       lookupPath,
				Status:     status,
				SkipReason: skipReason,
				Detail:     detail,
				Snapshot:   ov.stampSnapshot(e.currentSnapshot()),
				Chunks:     []FileChunkView{},
			}, nil
		}
		resp := FileContextResponse{
			Path:     resolvedPath,
			Status:   "indexed",
			Snapshot: ov.stampSnapshot(e.currentSnapshot()),
			Chunks:   chunks,
		}
		if len(chunks) == 0 {
			resp.Detail = "file is indexed but no chunks match the requested ordinal or line range"
		}
		return resp, nil
	}
	return FileContextResponse{}, errors.New("commit-pinned ref failed closed: unable to obtain stable base snapshot")
}

// isPDFPath reports whether path has a .pdf extension (case-insensitive).
func isPDFPath(p string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimSpace(p)), ".pdf")
}

// isRichDocBinaryPath reports whether path has a binary non-PDF rich document
// extension (.docx, .xlsx, .pptx, .epub) that requires structured extraction.
func isRichDocBinaryPath(p string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(p))) {
	case ".docx", ".xlsx", ".pptx", ".epub":
		return true
	default:
		return false
	}
}

// isHTMLDocPath reports whether path has an .html or .htm extension.
func isHTMLDocPath(p string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(p))) {
	case ".html", ".htm":
		return true
	default:
		return false
	}
}

// HasDocOutline reports whether path has a persisted doc_outlines record in
// TreeDB (O(1) key lookup), allowing MCP callers to bypass code-line clamps
// for both PDFs and extracted non-PDF rich documents.
func (e *Engine) HasDocOutline(path string) bool {
	if e == nil || e.store == nil || e.store.DocOutlines == nil {
		return false
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	lookupPath := trimmed
	if norm, ok := normalizeSafeRelPath(trimmed); ok {
		lookupPath = norm
	}
	_, rec, ok, err := e.lookupDocOutline(lookupPath, trimmed)
	return err == nil && ok && rec != nil && (len(rec.Pages) > 0 || rec.PageCount > 0)
}

func (e *Engine) lookupDocOutline(lookupPath, trimmed string) (string, *storedDocOutline, bool, error) {
	if e == nil || e.store == nil || e.store.DocOutlines == nil {
		return lookupPath, nil, false, nil
	}
	raw, err := doccodec.GetJSON(e.store.DocOutlines, []byte(store.EncodeParentID(lookupPath)))
	resolved := lookupPath
	if (err != nil || len(raw) == 0) && lookupPath != trimmed {
		if raw2, err2 := doccodec.GetJSON(e.store.DocOutlines, []byte(store.EncodeParentID(trimmed))); err2 == nil && len(raw2) > 0 {
			raw = raw2
			err = nil
			resolved = trimmed
		}
	}
	if err != nil {
		return resolved, nil, false, err
	}
	if len(raw) == 0 {
		return resolved, nil, false, nil
	}
	var rec storedDocOutline
	if err := decodeStoredDocOutline(raw, &rec); err != nil {
		return resolved, nil, false, err
	}
	if rec.Path != "" {
		resolved = rec.Path
	}
	return resolved, &rec, true, nil
}

func buildDocOutlineView(rec *storedDocOutline) (*DocOutlineView, []int) {
	if rec == nil {
		return nil, nil
	}
	pages := make([]PageChunkSummary, 0, len(rec.Pages))
	complexSet := make(map[int]struct{}, len(rec.ComplexPages))
	var complexPages []int
	for _, cp := range rec.ComplexPages {
		if cp > 0 {
			if _, ok := complexSet[cp]; !ok {
				complexSet[cp] = struct{}{}
				complexPages = append(complexPages, cp)
			}
		}
	}
	for _, pm := range rec.Pages {
		sum := PageChunkSummary{
			PageNum:    pm.PageNum,
			PageLabel:  pm.PageLabel,
			ChunkCount: len(pm.ChunkIDs),
			StartLine:  pm.StartLine,
			EndLine:    pm.EndLine,
			OCRUsed:    pm.OCRUsed,
			Complex:    pm.Complex,
		}
		if len(pm.ChunkIDs) > 0 {
			sum.FirstChunk = pm.ChunkIDs[0]
			sum.LastChunk = pm.ChunkIDs[len(pm.ChunkIDs)-1]
		}
		if pm.Complex && pm.PageNum > 0 {
			if _, ok := complexSet[pm.PageNum]; !ok {
				complexSet[pm.PageNum] = struct{}{}
				complexPages = append(complexPages, pm.PageNum)
			}
		}
		pages = append(pages, sum)
	}
	sort.Ints(complexPages)
	outlineNodes := make([]extract.OutlineNode, len(rec.Outline))
	copy(outlineNodes, rec.Outline)
	var captions []extract.CaptionAnchor
	if len(rec.Captions) > 0 {
		captions = make([]extract.CaptionAnchor, len(rec.Captions))
		copy(captions, rec.Captions)
	}
	var docIDs []string
	if len(rec.DocIDs) > 0 {
		docIDs = make([]string, len(rec.DocIDs))
		copy(docIDs, rec.DocIDs)
	}
	return &DocOutlineView{
		DocTitle:         rec.DocTitle,
		DocAuthor:        rec.DocAuthor,
		PageCount:        rec.PageCount,
		ExtractorVersion: rec.ExtractorVersion,
		DocIDs:           docIDs,
		ComplexPages:     complexPages,
		Outline:          outlineNodes,
		Captions:         captions,
		Pages:            pages,
	}, complexPages
}

// appendPDFCaptionHint appends a concise diagnostic hint suggesting visual page
// inspection strictly for PDF documents that have extracted caption anchors.
func appendPDFCaptionHint(resp *FileContextResponse) {
	if resp == nil || resp.Outline == nil || len(resp.Outline.Captions) == 0 || !isPDFPath(resp.Path) {
		return
	}
	firstPage := resp.Outline.Captions[0].Page
	if firstPage <= 0 {
		firstPage = 1
	}
	resp.Notes = appendUniqueNotes(resp.Notes, fmt.Sprintf(
		"found %d figure/table caption anchor(s); inspect rendered visuals via get_file_context(start_page=%d, end_page=%d, include_image=true)",
		len(resp.Outline.Captions), firstPage, firstPage,
	))
}

// selectChunkIDsForPageRange extracts the exact deduplicated chunk IDs covering
// [startPage, endPage] directly from a doc_outlines record in O(1) TreeDB reads
// (no repo_chunks prefix scan required).
func selectChunkIDsForPageRange(rec *storedDocOutline, startPage, endPage int) [][]byte {
	if rec == nil || len(rec.Pages) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var ids [][]byte
	// Binary search to first page >= startPage when Pages is sorted.
	lo := sort.Search(len(rec.Pages), func(i int) bool {
		return rec.Pages[i].PageNum >= startPage
	})
	for i := lo; i < len(rec.Pages); i++ {
		pm := rec.Pages[i]
		if pm.PageNum > endPage {
			break
		}
		for _, cid := range pm.ChunkIDs {
			if _, dup := seen[cid]; dup {
				continue
			}
			seen[cid] = struct{}{}
			ids = append(ids, []byte(cid))
		}
	}
	return ids
}

func fetchChunksByIDs(ctx context.Context, col *collections.Collection, wantedIDs [][]byte) ([]FileChunkView, error) {
	if len(wantedIDs) == 0 {
		return []FileChunkView{}, nil
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return nil, err
	}
	defer func() { _ = view.Close() }()
	fetched, _, err := fetchProjectedDocsFromView(ctx, col, view, wantedIDs)
	if err != nil {
		return nil, err
	}
	out := make([]FileChunkView, 0, len(fetched))
	for _, r := range fetched {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		var doc repoChunkDoc
		if err := decodeRepoChunkDoc(r.Document, &doc); err != nil {
			continue
		}
		out = append(out, fileChunkViewFromDoc(doc))
	}
	return out, nil
}

func fileChunkViewFromDoc(doc repoChunkDoc) FileChunkView {
	return FileChunkView{
		Path:         doc.Path,
		ChunkOrdinal: doc.ChunkOrdinal,
		ChunkCount:   doc.Meta.ChunkCount,
		Heading:      doc.Heading,
		StartLine:    doc.Meta.StartLine,
		EndLine:      doc.Meta.EndLine,
		StartPage:    doc.Meta.StartPage,
		EndPage:      doc.Meta.EndPage,
		PageLabel:    doc.Meta.PageLabel,
		BBox:         doc.Meta.BBox,
		MediaKind:    doc.Meta.MediaKind,
		IsReferences: doc.Meta.IsReferences,
		Body:         doc.Body,
	}
}

// GetFileContextWithOptions returns indexed chunks, PDF outlines, and/or O(1)
// page-range slices strictly from TreeDB (compatible with zero-clone --pack).
func (e *Engine) GetFileContextWithOptions(ctx context.Context, opts FileContextOptions) (FileContextResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.StartLine < 0 || opts.EndLine < 0 {
		return FileContextResponse{}, errors.New("start_line and end_line must be >= 0")
	}
	if opts.StartLine > 0 && opts.EndLine > 0 && opts.EndLine < opts.StartLine {
		return FileContextResponse{}, fmt.Errorf("end_line (%d) must be >= start_line (%d)", opts.EndLine, opts.StartLine)
	}
	if opts.StartPage < 0 || opts.EndPage < 0 {
		return FileContextResponse{}, errors.New("start_page and end_page must be >= 0")
	}
	if opts.StartPage > 0 && opts.EndPage > 0 && opts.EndPage < opts.StartPage {
		return FileContextResponse{}, fmt.Errorf("end_page (%d) must be >= start_page (%d)", opts.EndPage, opts.StartPage)
	}
	if opts.ChunkOrdinal != nil && *opts.ChunkOrdinal < 0 {
		return FileContextResponse{}, errors.New("chunk_ordinal must be >= 0")
	}

	trimmed := strings.TrimSpace(opts.Path)
	lookupPath := trimmed
	if norm, ok := normalizeSafeRelPath(trimmed); ok {
		lookupPath = norm
	}

	hasExplicitLine := opts.StartLine > 0 || opts.EndLine > 0
	hasExplicitPage := opts.StartPage > 0 || opts.EndPage > 0
	hasExplicitOrdinal := opts.ChunkOrdinal != nil
	pdfPath := isPDFPath(lookupPath)
	richBinaryPath := isRichDocBinaryPath(lookupPath)
	structuredBinaryPath := pdfPath || richBinaryPath
	trimmedRef := strings.TrimSpace(opts.Ref)

	// If commit-pinned ref is requested and no outline/page/binary-doc feature is requested, delegate directly
	// (allowing text files such as .html to fall back to git raw text at ref when modified).
	if trimmedRef != "" && !opts.Outline && !hasExplicitPage && !structuredBinaryPath {
		ord := -1
		if opts.ChunkOrdinal != nil {
			ord = *opts.ChunkOrdinal
		}
		return e.GetFileContextAtRef(ctx, opts.Path, opts.Ref, ord, opts.StartLine, opts.EndLine)
	}

	// Honor commit-pinned ref BEFORE any doc_outlines fast path: validate ref,
	// fail closed if the document differs from indexed HEAD, and verify base stability.
	var pinnedOv *commitOverlay
	if trimmedRef != "" {
		ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
		if ovErr != nil {
			return FileContextResponse{}, ovErr
		}
		if !ov.isFastPath() {
			if _, changed := ov.Files[lookupPath]; changed {
				return FileContextResponse{}, fmt.Errorf(
					"commit-pinned ref %q failed closed: document outline/page context is unavailable because %q differs from indexed HEAD %s",
					trimmedRef, lookupPath, ov.BaseSHA,
				)
			}
		}
		pinnedOv = ov
	}

	var savedOutline *DocOutlineView
	var usedPersistedOutline bool
	var savedPageCount int
	var savedComplexPages []int

	finalizeRef := func(resp FileContextResponse) (FileContextResponse, error) {
		if pinnedOv == nil {
			return resp, nil
		}
		if resp.Status == "indexed" && (structuredBinaryPath || usedPersistedOutline || isPDFPath(resp.Path) || isRichDocBinaryPath(resp.Path) || savedOutline != nil || resp.Outline != nil) {
			verifyPath := resp.Path
			if norm, ok := normalizeSafeRelPath(verifyPath); ok {
				verifyPath = norm
			}
			if verifyErr := e.verifyIndexedPDFMatchesCommit(ctx, trimmedRef, pinnedOv.TargetSHA, verifyPath); verifyErr != nil {
				return FileContextResponse{}, verifyErr
			}
		}
		if !e.verifyOverlayBaseStable(pinnedOv) {
			return FileContextResponse{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
		}
		resp.Snapshot = pinnedOv.stampSnapshot(resp.Snapshot)
		return resp, nil
	}

	// Fast O(1) doc_outlines path for any indexed document with a doc_outlines
	// record (PDF, DOCX, XLSX, PPTX, HTML, EPUB), outline requests, or page slices.
	if opts.Outline || hasExplicitPage || (!hasExplicitLine && !hasExplicitOrdinal && !opts.Full) {
		resolvedPath, rec, hasOutline, err := e.lookupDocOutline(lookupPath, trimmed)
		if err != nil {
			return FileContextResponse{}, err
		}
		if hasOutline && rec != nil && (len(rec.Pages) > 0 || rec.PageCount > 0) {
			usedPersistedOutline = true
			outlineView, complexPages := buildDocOutlineView(rec)
			if opts.Outline {
				savedOutline = outlineView
			}
			savedPageCount = rec.PageCount
			savedComplexPages = complexPages
			resp := FileContextResponse{
				Path:         resolvedPath,
				Status:       "indexed",
				Snapshot:     e.currentSnapshot(),
				PageCount:    rec.PageCount,
				ComplexPages: complexPages,
				Chunks:       []FileChunkView{},
			}

			// Pure outline request without page/line/chunk/full args: O(1) read, zero chunk fetches.
			if opts.Outline && !hasExplicitPage && !hasExplicitLine && !hasExplicitOrdinal && !opts.Full {
				resp.Outline = outlineView
				appendPDFCaptionHint(&resp)
				return finalizeRef(resp)
			}

			// Smart document default (no explicit line/page/chunk/full): return outline + pages 1..2.
			smartDefault := !opts.Outline && !hasExplicitPage && !hasExplicitLine && !hasExplicitOrdinal && !opts.Full
			if opts.Outline || smartDefault {
				resp.Outline = outlineView
				appendPDFCaptionHint(&resp)
			}

			if smartDefault || hasExplicitPage {
				startP := opts.StartPage
				endP := opts.EndPage
				if smartDefault {
					startP = 1
					endP = 2
					if rec.PageCount > 0 && endP > rec.PageCount {
						endP = rec.PageCount
					}
				} else {
					if startP == 0 {
						startP = 1
					}
					if endP == 0 {
						endP = startP
					}
					if rec.PageCount > 0 && endP > rec.PageCount {
						endP = rec.PageCount
					}
					if !opts.Full && endP >= startP && endP-startP+1 > DefaultPDFPageSliceCap {
						endP = startP + DefaultPDFPageSliceCap - 1
						resp.Notes = append(resp.Notes, fmt.Sprintf("page range clamped to %d pages; pass full=true to fetch more", DefaultPDFPageSliceCap))
					}
				}
				wantedIDs := selectChunkIDsForPageRange(rec, startP, endP)
				chunks, err := fetchChunksByIDs(ctx, e.store.RepoChunks, wantedIDs)
				if err != nil {
					return FileContextResponse{}, err
				}
				resp.StartPage = startP
				resp.EndPage = endP
				resp.Chunks = chunks
				if len(chunks) == 0 {
					resp.Detail = fmt.Sprintf("document is indexed (%d pages) but no chunks match pages %d..%d", rec.PageCount, startP, endP)
				}
				return finalizeRef(resp)
			}
		} else if hasExplicitPage || opts.Outline {
			// Fallback for stores without doc_outlines (or non-PDF paths): read chunks from RepoChunks.
			view, err := e.store.RepoChunks.OpenCollectionReadView()
			if err != nil {
				return FileContextResponse{}, err
			}
			resolvedPath, allChunks, found, err := readFileContextFromView(ctx, e.store.RepoChunks, view, lookupPath, trimmed, -1, 0, 0)
			_ = view.Close()
			if err != nil {
				return FileContextResponse{}, err
			}
			if !found {
				if pinnedOv != nil {
					cfg := e.store.Config()
					status, skipReason, detail := classifyCommitPath(ctx, cfg, cfg.RepoDir, pinnedOv.TargetSHA, lookupPath)
					return finalizeRef(FileContextResponse{
						Path:       lookupPath,
						Status:     status,
						SkipReason: skipReason,
						Detail:     detail,
						Snapshot:   e.currentSnapshot(),
						Chunks:     []FileChunkView{},
					})
				}
				status, skipReason, detail := classifyUnindexedFileWithStore(e.store, e.store.Config(), trimmed)
				return FileContextResponse{
					Path:       trimmed,
					Status:     status,
					SkipReason: skipReason,
					Detail:     detail,
					Snapshot:   e.currentSnapshot(),
					Chunks:     []FileChunkView{},
				}, nil
			}
			resp := FileContextResponse{
				Path:     resolvedPath,
				Status:   "indexed",
				Snapshot: e.currentSnapshot(),
				Chunks:   []FileChunkView{},
			}
			if opts.Outline && !hasExplicitPage {
				resp.Detail = "no persisted doc_outline found for this path"
				return finalizeRef(resp)
			}
			startP := opts.StartPage
			if startP == 0 {
				startP = 1
			}
			endP := opts.EndPage
			if endP == 0 {
				endP = startP
			}
			if !opts.Full && endP-startP+1 > DefaultPDFPageSliceCap {
				endP = startP + DefaultPDFPageSliceCap - 1
				resp.Notes = append(resp.Notes, fmt.Sprintf("page range clamped to %d pages; pass full=true to fetch more", DefaultPDFPageSliceCap))
			}
			var filtered []FileChunkView
			for _, ch := range allChunks {
				if ch.StartPage <= 0 {
					continue
				}
				chEnd := max(ch.EndPage, ch.StartPage)
				if chEnd < startP || ch.StartPage > endP {
					continue
				}
				filtered = append(filtered, ch)
			}
			resp.StartPage = startP
			resp.EndPage = endP
			resp.Chunks = filtered
			if len(filtered) == 0 {
				resp.Detail = fmt.Sprintf("file is indexed but no chunks match pages %d..%d", startP, endP)
			}
			return finalizeRef(resp)
		}
	}

	// Standard line/ordinal/full path (preserving any Outline/PageCount/ComplexPages resolved above).
	ordinal := -1
	if opts.ChunkOrdinal != nil {
		ordinal = *opts.ChunkOrdinal
	}
	if trimmedRef != "" && pinnedOv == nil {
		resp, err := e.GetFileContextAtRef(ctx, opts.Path, opts.Ref, ordinal, opts.StartLine, opts.EndLine)
		if err != nil {
			return FileContextResponse{}, err
		}
		if savedOutline != nil {
			resp.Outline = savedOutline
			appendPDFCaptionHint(&resp)
		}
		if savedPageCount > 0 && resp.PageCount == 0 {
			resp.PageCount = savedPageCount
		}
		if len(savedComplexPages) > 0 && len(resp.ComplexPages) == 0 {
			resp.ComplexPages = savedComplexPages
		}
		return resp, nil
	}
	resp := FileContextResponse{
		Path:         trimmed,
		Snapshot:     e.currentSnapshot(),
		Outline:      savedOutline,
		PageCount:    savedPageCount,
		ComplexPages: savedComplexPages,
		Chunks:       []FileChunkView{},
	}
	view, err := e.store.RepoChunks.OpenCollectionReadView()
	if err != nil {
		return FileContextResponse{}, err
	}
	resolvedPath, chunks, found, err := readFileContextFromView(ctx, e.store.RepoChunks, view, lookupPath, trimmed, ordinal, opts.StartLine, opts.EndLine)
	_ = view.Close()
	if err != nil {
		return FileContextResponse{}, err
	}
	if !found {
		if pinnedOv != nil {
			cfg := e.store.Config()
			resp.Path = lookupPath
			resp.Status, resp.SkipReason, resp.Detail = classifyCommitPath(ctx, cfg, cfg.RepoDir, pinnedOv.TargetSHA, lookupPath)
			return finalizeRef(resp)
		}
		resp.Status, resp.SkipReason, resp.Detail = classifyUnindexedFileWithStore(e.store, e.store.Config(), trimmed)
		return resp, nil
	}
	resp.Path = resolvedPath
	resp.Status = "indexed"
	resp.Chunks = chunks
	appendPDFCaptionHint(&resp)
	if len(chunks) == 0 {
		resp.Detail = "file is indexed but no chunks match the requested ordinal or line range"
	}
	return finalizeRef(resp)
}

// GetFileContextDetailed returns indexed chunks for path along with snapshot
// identity and explicit status/skip_reason when no chunks are stored.
// When called on an indexed PDF with ordinal < 0 and startLine == endLine == 0,
// returns the smart PDF default (document outline + pages 1..2).
func (e *Engine) GetFileContextDetailed(path string, ordinal int, startLine, endLine int) (FileContextResponse, error) {
	opts := FileContextOptions{
		Path:      path,
		StartLine: startLine,
		EndLine:   endLine,
	}
	if ordinal >= 0 {
		o := ordinal
		opts.ChunkOrdinal = &o
	}
	return e.GetFileContextWithOptions(context.Background(), opts)
}

func readFileContextFromView(ctx context.Context, col *collections.Collection, view *collections.CollectionReadView, lookupPath, trimmed string, ordinal, startLine, endLine int) (string, []FileChunkView, bool, error) {
	parentID := store.EncodeParentID(lookupPath)
	ids, err := chunkChildrenFromReadView(view, parentID)
	if err != nil {
		return "", nil, false, err
	}
	if len(ids) == 0 && lookupPath != trimmed {
		if rawIDs, rawErr := chunkChildrenFromReadView(view, store.EncodeParentID(trimmed)); rawErr == nil && len(rawIDs) > 0 {
			ids = rawIDs
			lookupPath = trimmed
		}
	}
	if len(ids) == 0 {
		return lookupPath, nil, false, nil
	}
	wantedIDs := make([][]byte, 0, len(ids))
	for idx, id := range ids {
		if ordinal >= 0 && (idx < ordinal-1 || idx > ordinal+1) {
			continue
		}
		wantedIDs = append(wantedIDs, id)
	}
	fetched, _, err := fetchProjectedDocsFromView(ctx, col, view, wantedIDs)
	if err != nil {
		return "", nil, false, err
	}
	out := make([]FileChunkView, 0, len(fetched))
	for _, r := range fetched {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		var doc repoChunkDoc
		if err := decodeRepoChunkDoc(r.Document, &doc); err != nil {
			continue
		}
		if startLine > 0 && doc.Meta.EndLine < startLine {
			continue
		}
		if endLine > 0 && doc.Meta.StartLine > endLine {
			continue
		}
		out = append(out, fileChunkViewFromDoc(doc))
	}
	if ordinal < 0 && (startLine > 0 || endLine > 0) && len(out) > 0 {
		content, actualStart, actualEnd := sliceStitchedChunksToRange(out, startLine, endLine)
		out = []FileChunkView{{
			Path:         lookupPath,
			ChunkOrdinal: out[0].ChunkOrdinal,
			ChunkCount:   out[0].ChunkCount,
			StartLine:    actualStart,
			EndLine:      actualEnd,
			Body:         content,
		}}
	}
	return lookupPath, out, true, nil
}

// GetFileContext returns stored chunk(s) for a repo path, optionally filtered by
// ordinal (with ±neighbor expansion) or overlapping [startLine, endLine].
// Legacy chunk-only callers with ordinal < 0 and startLine <= 0 && endLine <= 0
// receive all indexed chunks (including full PDFs) rather than smart-default truncation.
func (e *Engine) GetFileContext(path string, ordinal int, startLine, endLine int) ([]FileChunkView, error) {
	opts := FileContextOptions{
		Path:      path,
		StartLine: startLine,
		EndLine:   endLine,
	}
	if ordinal >= 0 {
		o := ordinal
		opts.ChunkOrdinal = &o
	} else if startLine <= 0 && endLine <= 0 {
		opts.Full = true
	}
	resp, err := e.GetFileContextWithOptions(context.Background(), opts)
	if err != nil {
		return nil, err
	}
	return resp.Chunks, nil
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
	Snapshot      *SnapshotInfo       `json:"snapshot,omitempty"`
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

	itemFetched, _, err := fetchProjectedDocs(context.Background(), e.store.GHItems, itemIDs)
	if err != nil {
		return ThreadView{}, err
	}
	var itemDocs []ghItemDoc
	for _, r := range itemFetched {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		var d ghItemDoc
		if decodeGHItemDoc(r.Document, &d) == nil {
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
	cmFetched, _, err := fetchProjectedDocs(context.Background(), e.store.GHComments, cmIDs)
	if err != nil {
		return ThreadView{}, err
	}
	type cmGroup struct {
		meta   ghCommentMeta
		chunks []ghCommentDoc
	}
	byCM := make(map[string]*cmGroup)
	for _, r := range cmFetched {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		var d ghCommentDoc
		if decodeGHCommentDoc(r.Document, &d) != nil {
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
		Snapshot:      e.currentSnapshot(),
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
	mode, vectorMode, operator, queryMode string,
	fuzzy collections.TextSearchFuzzyMode,
	leaves []collections.HybridScalarFilter,
	topK, maxPerParent int,
) (collections.HybridSearchResponse, []string, error) {
	hasFilter := len(leaves) > 0
	useVector := (mode == "vector" || mode == "hybrid") && len(qVec) > 0
	reqTopK := topK
	if hasFilter && useVector {
		reqTopK = max(reqTopK, min(topK*10, 200))
	}
	textCandLimit, textMaxPostings := defaultHybridTextCandidateBudget(reqTopK, hasFilter)
	if hasFilter {
		textCandLimit = min(4096, max(2048, reqTopK*64))
		textMaxPostings = max(1<<20, textCandLimit*256)
	}
	vectorCandLimit, vectorEfSearch, vectorRerankCands := defaultVectorCandidateBudget(reqTopK, hasFilter)
	qMode := normalizeQueryMode(queryMode)
	op := effectiveOperator(operator, query, qMode, e.store.TextAnalyzerFor(col))
	if useVector {
		return executeVectorOrHybridSearch(ctx, vectorHybridRequest{
			col:                col,
			mode:               mode,
			vectorMode:         vectorMode,
			query:              query,
			queryMode:          qMode,
			operator:           op,
			fuzzy:              fuzzy,
			qVec:               qVec,
			textCandLimit:      textCandLimit,
			textMaxPostings:    textMaxPostings,
			vectorCandLimit:    vectorCandLimit,
			efSearch:           vectorEfSearch,
			rerankCands:        vectorRerankCands,
			topK:               reqTopK,
			maxChunksPerParent: maxPerParent,
		})
	}
	hOpts := collections.HybridSearchOptions{
		Context:              ctx,
		TopK:                 reqTopK,
		MaxChunksPerParent:   maxPerParent,
		IncludeDocuments:     true,
		DocumentFetchOptions: excludeEmbeddingFetchOpts(ctx, col),
		Text: &collections.HybridTextQuery{
			IndexName:          store.TextIndexName,
			Query:              query,
			QueryMode:          qMode,
			Operator:           op,
			Fuzzy:              fuzzy,
			CandidateLimit:     textCandLimit,
			MaxPostingsScanned: textMaxPostings,
			IncludeTextMatches: true,
		},
	}
	if len(leaves) > 0 {
		hOpts.ScalarFilter = buildScalarFilter(leaves)
		hOpts.ScalarFilterStrategy = doccodec.HybridScalarFilterStrategy(col)
	}
	return searchHybridWithBudgetRetry(col, hOpts)
}

type repoChunkDoc struct {
	Path         string `json:"path"`
	Title        string `json:"title"`
	Heading      string `json:"heading"`
	Body         string `json:"body"`
	ChunkParent  string `json:"chunk_parent"`
	ChunkOrdinal int    `json:"chunk_ordinal"`
	Meta         struct {
		TopDir            string        `json:"top_dir"`
		SubDir            string        `json:"sub_dir"`
		Ext               string        `json:"ext"`
		Lang              string        `json:"lang"`
		StartLine         int           `json:"start_line"`
		EndLine           int           `json:"end_line"`
		ChunkCount        int           `json:"chunk_count"`
		UpdatedAt         int64         `json:"updated_at"`
		MediaKind         string        `json:"media_kind,omitempty"`
		StartPage         int           `json:"start_page,omitempty"`
		EndPage           int           `json:"end_page,omitempty"`
		PageLabel         string        `json:"page_label,omitempty"`
		BBox              *extract.BBox `json:"bbox,omitempty"`
		Author            string        `json:"author,omitempty"`
		IsReferences      bool          `json:"is_references,omitempty"`
		OKFBundle         string        `json:"okf_bundle,omitempty"`
		OKFType           string        `json:"okf_type,omitempty"`
		OKFTags           []string      `json:"okf_tags,omitempty"`
		OKFStatus         string        `json:"okf_status,omitempty"`
		OKFTrust          string        `json:"okf_trust,omitempty"`
		OKFStaleAfter     int64         `json:"okf_stale_after,omitempty"`
		OKFHasStaleAfter  bool          `json:"okf_has_stale_after,omitempty"`
		OKFStaleMalformed bool          `json:"okf_stale_malformed,omitempty"`
		OKFSupersededBy   string        `json:"okf_superseded_by,omitempty"`
		OKFAttested       bool          `json:"okf_attested,omitempty"`
	} `json:"meta"`
}

func populateRepoHitPDFMeta(h *Hit, d *repoChunkDoc) {
	if h == nil || d == nil {
		return
	}
	if d.Meta.MediaKind == "" && d.Meta.StartPage == 0 && d.Meta.EndPage == 0 && d.Meta.Author == "" && !d.Meta.IsReferences && d.Meta.BBox == nil {
		return
	}
	h.MediaKind = d.Meta.MediaKind
	h.StartPage = d.Meta.StartPage
	h.EndPage = d.Meta.EndPage
	h.PageLabel = d.Meta.PageLabel
	h.BBox = d.Meta.BBox
	h.Author = d.Meta.Author
	h.IsReferences = d.Meta.IsReferences
	if d.Meta.MediaKind == "pdf" || d.Meta.StartPage > 0 {
		h.DocTitle = d.Title
	}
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
		IsDraft      bool     `json:"is_draft"`
		HeadSHA      string   `json:"head_sha"`
		BaseSHA      string   `json:"base_sha"`
		HeadRefName  string   `json:"head_ref_name"`
		BaseRefName  string   `json:"base_ref_name"`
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

func decodeRepoHybridResults(spec store.TextAnalyzerSpec, results []collections.HybridSearchResult, query string) []Hit {
	return decodeRepoHybridResultsWithFormat(spec, results, query, defaultDecodeFormat())
}

func decodeRepoHybridResultsWithFormat(spec store.TextAnalyzerSpec, results []collections.HybridSearchResult, query string, df decodeFormat) []Hit {
	out := make([]Hit, 0, len(results))
	nowUnix := time.Now().UTC().Unix()
	for _, r := range results {
		var d repoChunkDoc
		if !r.DocumentFound || decodeRepoChunkDoc(r.Document, &d) != nil {
			continue
		}
		sk, tm := firstScoreKind(r.Sources)
		h := Hit{
			ID:           string(r.ID),
			chunkKey:     string(r.ID),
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.ID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			TextMatches:  tm,
		}
		if strings.TrimSpace(d.Body) != "" {
			h.contentHash = contentBodyHash(d.Body)
		}
		populateRepoHitPDFMeta(&h, &d)
		populateRepoHitOKFMeta(&h, &d, nowUnix)
		applyHitBodyFormat(&h, d.Body, d.Meta.StartLine, d.Path, query, spec, df)
		out = append(out, h)
	}
	return out
}

func decodeRepoTextResults(spec store.TextAnalyzerSpec, results []collections.TextSearchResult, query string) []Hit {
	return decodeRepoTextResultsWithFormat(spec, results, query, defaultDecodeFormat())
}

func decodeRepoTextResultsWithFormat(spec store.TextAnalyzerSpec, results []collections.TextSearchResult, query string, df decodeFormat) []Hit {
	out := make([]Hit, 0, len(results))
	nowUnix := time.Now().UTC().Unix()
	for _, r := range results {
		var d repoChunkDoc
		if len(r.Document) == 0 || decodeRepoChunkDoc(r.Document, &d) != nil {
			continue
		}
		h := Hit{
			ID:           string(r.DocumentID),
			chunkKey:     string(r.DocumentID),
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.DocumentID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
		}
		if strings.TrimSpace(d.Body) != "" {
			h.contentHash = contentBodyHash(d.Body)
		}
		populateRepoHitPDFMeta(&h, &d)
		populateRepoHitOKFMeta(&h, &d, nowUnix)
		applyHitBodyFormat(&h, d.Body, d.Meta.StartLine, d.Path, query, spec, df)
		if (df.mode != ResponseModePassage || df.explain) && len(h.MatchedTerms) == 0 {
			h.MatchedTerms = r.MatchedTerms
		}
		out = append(out, h)
	}
	return out
}

func decodeGHItemHybridResults(spec store.TextAnalyzerSpec, results []collections.HybridSearchResult, query string) []Hit {
	return decodeGHItemHybridResultsWithFormat(spec, results, query, defaultDecodeFormat())
}

func decodeGHItemHybridResultsWithFormat(spec store.TextAnalyzerSpec, results []collections.HybridSearchResult, query string, df decodeFormat) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghItemDoc
		if !r.DocumentFound || decodeGHItemDoc(r.Document, &d) != nil {
			continue
		}
		sk, tm := firstScoreKind(r.Sources)
		h := Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.ID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			TextMatches:  tm,
		}
		applyHitBodyFormat(&h, d.Body, 0, "", query, spec, df)
		out = append(out, h)
	}
	return out
}

func decodeGHItemTextResults(spec store.TextAnalyzerSpec, results []collections.TextSearchResult, query string) []Hit {
	return decodeGHItemTextResultsWithFormat(spec, results, query, defaultDecodeFormat())
}

func decodeGHItemTextResultsWithFormat(spec store.TextAnalyzerSpec, results []collections.TextSearchResult, query string, df decodeFormat) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghItemDoc
		if len(r.Document) == 0 || decodeGHItemDoc(r.Document, &d) != nil {
			continue
		}
		h := Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.DocumentID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
		}
		applyHitBodyFormat(&h, d.Body, 0, "", query, spec, df)
		out = append(out, h)
	}
	return out
}

func decodeGHCommentHybridResults(spec store.TextAnalyzerSpec, results []collections.HybridSearchResult, query string) []Hit {
	return decodeGHCommentHybridResultsWithFormat(spec, results, query, defaultDecodeFormat())
}

func decodeGHCommentHybridResultsWithFormat(spec store.TextAnalyzerSpec, results []collections.HybridSearchResult, query string, df decodeFormat) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghCommentDoc
		if !r.DocumentFound || decodeGHCommentDoc(r.Document, &d) != nil {
			continue
		}
		sk, tm := firstScoreKind(r.Sources)
		h := Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.ID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			TextMatches:  tm,
		}
		applyHitBodyFormat(&h, d.Body, 0, "", query, spec, df)
		out = append(out, h)
	}
	return out
}

func decodeGHCommentTextResults(spec store.TextAnalyzerSpec, results []collections.TextSearchResult, query string) []Hit {
	return decodeGHCommentTextResultsWithFormat(spec, results, query, defaultDecodeFormat())
}

func decodeGHCommentTextResultsWithFormat(spec store.TextAnalyzerSpec, results []collections.TextSearchResult, query string, df decodeFormat) []Hit {
	out := make([]Hit, 0, len(results))
	for _, r := range results {
		var d ghCommentDoc
		if len(r.Document) == 0 || decodeGHCommentDoc(r.Document, &d) != nil {
			continue
		}
		h := Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.DocumentID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
		}
		applyHitBodyFormat(&h, d.Body, 0, "", query, spec, df)
		out = append(out, h)
	}
	return out
}

func decodeHybridResultsForCollection(colName string, spec store.TextAnalyzerSpec, results []collections.HybridSearchResult, query string) []Hit {
	switch colName {
	case store.ColRepoChunks:
		return decodeRepoHybridResults(spec, results, query)
	case store.ColGHItems:
		return decodeGHItemHybridResults(spec, results, query)
	case store.ColGHComments:
		return decodeGHCommentHybridResults(spec, results, query)
	default:
		return nil
	}
}

func decodeTextResultsForCollection(colName string, spec store.TextAnalyzerSpec, results []collections.TextSearchResult, query string) []Hit {
	switch colName {
	case store.ColRepoChunks:
		return decodeRepoTextResults(spec, results, query)
	case store.ColGHItems:
		return decodeGHItemTextResults(spec, results, query)
	case store.ColGHComments:
		return decodeGHCommentTextResults(spec, results, query)
	default:
		return nil
	}
}

func phraseParentKey(h Hit) string {
	if h.Source == "repo" {
		return "repo:" + h.Path
	}
	if h.Number > 0 {
		return fmt.Sprintf("gh:%d", h.Number)
	}
	return h.Source + ":" + h.ID
}

type phraseCandidate struct {
	hit       Hit
	body      string
	startLine int
	info      phraseMatchInfo
}

type phraseCollector struct {
	opts                  PhraseOptions
	spec                  store.TextAnalyzerSpec
	df                    decodeFormat
	effSlop               int
	topK                  int
	maxPerParent          int
	analyzer              collections.TextAnalyzer
	analyzerOpts          *collections.TextAnalyzerOptions
	exactCands            []phraseCandidate
	tokenCands            []phraseCandidate
	out                   []Hit
	seenBodies            map[string]int
	parentCounts          map[string]int
	parentOmitted         map[string]int
	trackChunks           bool
	matchedChunksByParent map[string]map[string]struct{}
	omittedCap            int
	omittedPost           int
	moreAfterTopK         bool
}

func newPhraseCollector(spec store.TextAnalyzerSpec, df decodeFormat, opts PhraseOptions, effSlop, topK, maxPerParent int) *phraseCollector {
	return &phraseCollector{
		opts:          opts,
		spec:          spec,
		df:            df,
		effSlop:       effSlop,
		topK:          topK,
		maxPerParent:  maxPerParent,
		analyzer:      spec.Analyzer,
		analyzerOpts:  spec.Options,
		out:           make([]Hit, 0, topK),
		seenBodies:    make(map[string]int),
		parentCounts:  make(map[string]int),
		parentOmitted: make(map[string]int),
		trackChunks:   opts.internalTrackMatchedChunks,
	}
}

func extractPhraseLocationLines(body string, chunkStartLine, matchLine, matchEndLine int, phrase string, maxRunes int) string {
	if body == "" || matchLine <= 0 {
		return ""
	}
	if chunkStartLine <= 0 {
		chunkStartLine = 1
	}
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	idx := matchLine - chunkStartLine
	if idx < 0 || idx >= len(lines) {
		return ""
	}
	endIdx := idx
	if matchEndLine > matchLine {
		endIdx = matchEndLine - chunkStartLine
		if endIdx > idx+1 {
			endIdx = idx + 1
		}
		if endIdx >= len(lines) {
			endIdx = len(lines) - 1
		}
	}
	ex := strings.TrimSpace(strings.Join(lines[idx:endIdx+1], "\n"))
	if maxRunes > 0 && utf8.RuneCountInString(ex) > maxRunes {
		anchorRune := 0
		anchorLen := 1
		needle := strings.TrimSpace(phrase)
		if needle != "" {
			lowEx := strings.ToLower(ex)
			lowNeedle := strings.ToLower(needle)
			pos := strings.Index(lowEx, lowNeedle)
			if pos < 0 {
				if fields := strings.Fields(lowNeedle); len(fields) > 0 {
					lowNeedle = fields[0]
					pos = strings.Index(lowEx, lowNeedle)
				}
			}
			if pos >= 0 {
				anchorRune = utf8.RuneCountInString(lowEx[:pos])
				anchorLen = max(1, utf8.RuneCountInString(lowNeedle))
			}
		}
		ex = cropRunesAroundAnchor(ex, anchorRune, anchorLen, maxRunes)
	}
	return ex
}

// add processes one decoded phrase candidate in a single pass: exact_literal &
// body_only checks, dedupe_content against already-accepted hits, max_per_parent
// enforcement (across repo, gh_items, and gh_comments), and topK capping.
func (c *phraseCollector) add(h Hit, body string, fields []struct{ name, text string }, startLine int) {
	if c.opts.ExcludeTests && h.Source == "repo" && isTestSourcePath(h.Path) {
		c.omittedPost++
		return
	}
	info := analyzePhraseMatch(fields, startLine, c.opts.Phrase, c.effSlop, c.opts.ExactLiteral, c.analyzer, c.analyzerOpts)
	if c.opts.ExactLiteral && !info.matched {
		c.omittedPost++
		return
	}
	if c.opts.BodyOnly && !info.bodyMatched {
		c.omittedPost++
		return
	}
	cand := phraseCandidate{hit: h, body: body, startLine: startLine, info: info}
	if info.exactMatched {
		c.exactCands = append(c.exactCands, cand)
	} else {
		c.tokenCands = append(c.tokenCands, cand)
	}
}

func (c *phraseCollector) emit(cand phraseCandidate) {
	h := cand.hit
	body := cand.body
	startLine := cand.startLine
	info := cand.info

	var bodyHash string
	if h.Source == "repo" && strings.TrimSpace(body) != "" {
		bodyHash = contentBodyHash(body)
		h.contentHash = bodyHash
		if c.opts.DedupeContent {
			if prevIdx, exists := c.seenBodies[bodyHash]; exists {
				if h.Path != "" && c.out[prevIdx].Path != h.Path {
					c.out[prevIdx].DuplicatePaths = appendUniqueString(c.out[prevIdx].DuplicatePaths, h.Path)
				}
				c.omittedPost++
				return
			}
		}
	}

	if c.trackChunks && h.Source == "repo" && h.Path != "" {
		ck := hitChunkIdentity(h)
		parentID := store.EncodeParentID(h.Path)
		if c.matchedChunksByParent == nil {
			c.matchedChunksByParent = make(map[string]map[string]struct{})
		}
		set := c.matchedChunksByParent[parentID]
		if set == nil {
			set = make(map[string]struct{})
			c.matchedChunksByParent[parentID] = set
		}
		set[ck] = struct{}{}
	}

	pkey := phraseParentKey(h)
	if c.maxPerParent > 0 {
		if c.parentCounts[pkey] >= c.maxPerParent {
			c.omittedCap++
			c.parentOmitted[pkey]++
			return
		}
		if len(c.out) >= c.topK {
			c.moreAfterTopK = true
			if c.parentCounts[pkey] > 0 {
				c.parentOmitted[pkey]++
			}
			return
		}
		c.parentCounts[pkey]++
	} else {
		if len(c.out) >= c.topK {
			c.moreAfterTopK = true
			if c.parentCounts[pkey] > 0 {
				c.parentOmitted[pkey]++
			}
			return
		}
		c.parentCounts[pkey]++
	}

	h.exactLiteralMatch = info.exactMatched
	if len(info.matchFields) > 0 {
		h.MatchFields = info.matchFields
	}
	if info.matchLine > 0 {
		h.MatchLine = info.matchLine
		h.MatchEndLine = info.matchEndLine
	}
	if info.matchCount > 1 {
		h.MatchCount = info.matchCount
		h.MatchLines = info.matchLines
	}
	switch c.df.mode {
	case ResponseModeLocations:
		if c.df.enclosing != nil && h.Path != "" && h.MatchLine > 0 {
			if _, _, sym, ok := c.df.enclosing(h.Path, h.MatchLine); ok && sym != "" {
				h.Symbol = sym
			}
		}
		if ex := extractPhraseLocationLines(body, startLine, h.MatchLine, h.MatchEndLine, c.opts.Phrase, locationsMaxExcerptRune); ex != "" {
			if prefix := formatPDFHitPrefix(&h); prefix != "" && !strings.HasPrefix(ex, prefix) {
				ex = prefix + " " + ex
			}
			h.MatchExcerpt = ex
		} else {
			applyHitBodyFormat(&h, body, startLine, h.Path, c.opts.Phrase, c.spec, c.df)
			if h.MatchExcerpt == "" && info.matchExcerpt != "" {
				ex := info.matchExcerpt
				if prefix := formatPDFHitPrefix(&h); prefix != "" && !strings.HasPrefix(ex, prefix) {
					ex = prefix + " " + ex
				}
				h.MatchExcerpt = ex
			}
		}
		h.Snippet = ""
		h.Passage = ""
		h.Body = ""
	case ResponseModePassage:
		applyHitBodyFormat(&h, body, startLine, h.Path, c.opts.Phrase, c.spec, c.df)
	default:
		if info.matchExcerpt != "" {
			h.MatchExcerpt = info.matchExcerpt
		}
		if info.snippet != "" {
			h.Snippet = info.snippet
		} else {
			snip, terms := extractSnippet(body, c.opts.Phrase, c.analyzer, c.analyzerOpts)
			h.Snippet = snip
			if len(h.MatchedTerms) == 0 {
				h.MatchedTerms = terms
			}
		}
		if c.df.mode == ResponseModeChunk {
			h.Body = body
		}
	}
	h.Rank = len(c.out) + 1
	if bodyHash != "" {
		c.seenBodies[bodyHash] = len(c.out)
	}
	c.out = append(c.out, h)
}

func (c *phraseCollector) finalize() ([]Hit, int, int, bool, map[string]map[string]struct{}) {
	for _, cand := range c.exactCands {
		c.emit(cand)
	}
	for _, cand := range c.tokenCands {
		c.emit(cand)
	}
	if len(c.parentOmitted) > 0 {
		for i := range c.out {
			if c.out[i].Source == "repo" && c.out[i].Path != "" {
				if omitted := c.parentOmitted[phraseParentKey(c.out[i])]; omitted > 0 {
					c.out[i].MoreChunksInFile = omitted
				}
			}
		}
	}
	return c.out, c.omittedCap, c.omittedPost, c.moreAfterTopK, c.matchedChunksByParent
}

func populatePhraseMoreChunksInFile(
	col *collections.Collection,
	baseOpts collections.HybridSearchOptions,
	hits []Hit,
	afterFusion, afterFilter, reqTopK, candLimit int,
	trackMatchedChunks bool,
) (map[string]map[string]struct{}, error) {
	if col == nil || (len(hits) == 0 && !trackMatchedChunks) {
		return nil, nil
	}
	type parentCount struct {
		returned int
		matched  int
	}
	byParent := make(map[string]*parentCount, len(hits))
	for _, h := range hits {
		if h.Source != "repo" || h.Path == "" {
			continue
		}
		parent := chunkParentFromID(h.ID)
		if parent == "" {
			parent = store.EncodeParentID(h.Path)
		}
		pc := byParent[parent]
		if pc == nil {
			pc = &parentCount{}
			byParent[parent] = pc
		}
		pc.returned++
	}
	if len(byParent) == 0 && !trackMatchedChunks {
		return nil, nil
	}
	idTopK := min(max(max(afterFusion, afterFilter), reqTopK), candLimit)
	if idTopK < len(hits) {
		idTopK = len(hits)
	}
	idOpts := baseOpts
	idOpts.TopK = idTopK
	idOpts.MaxChunksPerParent = 0
	idOpts.IncludeDocuments = false
	idOpts.DocumentFetchOptions = collections.DocumentFetchOptions{}
	if baseOpts.Text != nil {
		idText := *baseOpts.Text
		idText.IncludeTextMatches = false
		idOpts.Text = &idText
	}
	idResp, err := searchHybridWithRetry(col, idOpts)
	if err != nil {
		if baseOpts.Context != nil && baseOpts.Context.Err() != nil {
			return nil, err
		}
		return nil, nil
	}
	var matchedByParent map[string]map[string]struct{}
	if trackMatchedChunks {
		matchedByParent = make(map[string]map[string]struct{}, len(byParent))
	}
	for _, r := range idResp.Results {
		pb := chunkParentBytesFromID(r.ID)
		if pc := byParent[string(pb)]; pc != nil {
			pc.matched++
		}
		if trackMatchedChunks {
			parent := string(pb)
			set := matchedByParent[parent]
			if set == nil {
				set = make(map[string]struct{})
				matchedByParent[parent] = set
			}
			set[string(r.ID)] = struct{}{}
		}
	}
	for i := range hits {
		if hits[i].Source != "repo" || hits[i].Path == "" {
			continue
		}
		parent := chunkParentFromID(hits[i].ID)
		if parent == "" {
			parent = store.EncodeParentID(hits[i].Path)
		}
		if pc := byParent[parent]; pc != nil {
			if extra := pc.matched - pc.returned; extra > hits[i].MoreChunksInFile {
				hits[i].MoreChunksInFile = extra
			}
		}
	}
	return matchedByParent, nil
}

func decodePhraseHybridResultsForCollection(colName string, spec store.TextAnalyzerSpec, df decodeFormat, results []collections.HybridSearchResult, opts PhraseOptions, effSlop, topK, maxPerParent int) ([]Hit, int, int, bool, map[string]map[string]struct{}) {
	c := newPhraseCollector(spec, df, opts, effSlop, topK, maxPerParent)
	for _, r := range results {
		if !r.DocumentFound || len(r.Document) == 0 {
			continue
		}
		h, body, fields, startLine, ok := decodeOneHybridPhraseDoc(colName, r)
		if !ok {
			continue
		}
		c.add(h, body, fields, startLine)
	}
	return c.finalize()
}

func decodePhraseTextResultsForCollection(colName string, spec store.TextAnalyzerSpec, df decodeFormat, results []collections.TextSearchResult, opts PhraseOptions, effSlop, topK, maxPerParent int) ([]Hit, int, int, bool, map[string]map[string]struct{}) {
	c := newPhraseCollector(spec, df, opts, effSlop, topK, maxPerParent)
	for _, r := range results {
		if len(r.Document) == 0 {
			continue
		}
		h, body, fields, startLine, ok := decodeOneTextPhraseDoc(colName, r)
		if !ok {
			continue
		}
		c.add(h, body, fields, startLine)
	}
	return c.finalize()
}

func appendUniqueString(slice []string, v string) []string {
	for _, existing := range slice {
		if existing == v {
			return slice
		}
	}
	return append(slice, v)
}

func decodeOneHybridPhraseDoc(colName string, r collections.HybridSearchResult) (Hit, string, []struct{ name, text string }, int, bool) {
	switch colName {
	case store.ColRepoChunks:
		var d repoChunkDoc
		if decodeRepoChunkDoc(r.Document, &d) != nil {
			return Hit{}, "", nil, 0, false
		}
		sk, tm := firstScoreKind(r.Sources)
		fields := []struct{ name, text string }{
			{name: "body", text: d.Body},
			{name: "heading", text: d.Heading},
			{name: "title", text: d.Title},
			{name: "path", text: d.Path},
		}
		h := Hit{
			ID:           string(r.ID),
			chunkKey:     string(r.ID),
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.ID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			TextMatches:  tm,
		}
		populateRepoHitPDFMeta(&h, &d)
		return h, d.Body, fields, d.Meta.StartLine, true
	case store.ColGHItems:
		var d ghItemDoc
		if decodeGHItemDoc(r.Document, &d) != nil {
			return Hit{}, "", nil, 0, false
		}
		sk, tm := firstScoreKind(r.Sources)
		fields := []struct{ name, text string }{
			{name: "body", text: d.Body},
			{name: "title", text: d.Title},
			{name: "labels", text: d.LabelsText},
			{name: "files_changed", text: d.FilesChanged},
		}
		return Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.ID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			TextMatches:  tm,
		}, d.Body, fields, 0, true
	case store.ColGHComments:
		var d ghCommentDoc
		if decodeGHCommentDoc(r.Document, &d) != nil {
			return Hit{}, "", nil, 0, false
		}
		sk, tm := firstScoreKind(r.Sources)
		fields := []struct{ name, text string }{
			{name: "body", text: d.Body},
			{name: "title", text: d.ParentTitle},
			{name: "path", text: d.ReviewPath},
		}
		return Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.ID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			TextMatches:  tm,
		}, d.Body, fields, 0, true
	default:
		return Hit{}, "", nil, 0, false
	}
}

func decodeOneTextPhraseDoc(colName string, r collections.TextSearchResult) (Hit, string, []struct{ name, text string }, int, bool) {
	switch colName {
	case store.ColRepoChunks:
		var d repoChunkDoc
		if decodeRepoChunkDoc(r.Document, &d) != nil {
			return Hit{}, "", nil, 0, false
		}
		fields := []struct{ name, text string }{
			{name: "body", text: d.Body},
			{name: "heading", text: d.Heading},
			{name: "title", text: d.Title},
			{name: "path", text: d.Path},
		}
		h := Hit{
			ID:           string(r.DocumentID),
			chunkKey:     string(r.DocumentID),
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.DocumentID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			MatchedTerms: r.MatchedTerms,
		}
		populateRepoHitPDFMeta(&h, &d)
		return h, d.Body, fields, d.Meta.StartLine, true
	case store.ColGHItems:
		var d ghItemDoc
		if decodeGHItemDoc(r.Document, &d) != nil {
			return Hit{}, "", nil, 0, false
		}
		fields := []struct{ name, text string }{
			{name: "body", text: d.Body},
			{name: "title", text: d.Title},
			{name: "labels", text: d.LabelsText},
			{name: "files_changed", text: d.FilesChanged},
		}
		return Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.DocumentID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			MatchedTerms: r.MatchedTerms,
		}, d.Body, fields, 0, true
	case store.ColGHComments:
		var d ghCommentDoc
		if decodeGHCommentDoc(r.Document, &d) != nil {
			return Hit{}, "", nil, 0, false
		}
		fields := []struct{ name, text string }{
			{name: "body", text: d.Body},
			{name: "title", text: d.ParentTitle},
			{name: "path", text: d.ReviewPath},
		}
		return Hit{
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
			ChunkOrdinal: chunkOrdinalPtr(d.ChunkOrdinal, d.Meta.ChunkCount, string(r.DocumentID)),
			ChunkCount:   d.Meta.ChunkCount,
			UpdatedAt:    formatUnix(d.Meta.UpdatedAt),
			MatchedTerms: r.MatchedTerms,
		}, d.Body, fields, 0, true
	default:
		return Hit{}, "", nil, 0, false
	}
}

func collapseCodeHits(hits []Hit, topK, maxPerFile int) []Hit {
	out, _, _ := collapseCodeHitsDetailed(hits, topK, maxPerFile)
	return out
}

func collapseCodeHitsDetailed(hits []Hit, topK, maxPerFile int) ([]Hit, int, bool) {
	counts := make(map[string]int)
	out := make([]Hit, 0, topK)
	omittedCap := 0
	moreAfterTopK := false
	for _, h := range hits {
		if counts[h.Path] >= maxPerFile {
			omittedCap++
			continue
		}
		counts[h.Path]++
		if len(out) >= topK {
			moreAfterTopK = true
			continue
		}
		h.Rank = len(out) + 1
		out = append(out, h)
	}
	return out, omittedCap, moreAfterTopK
}

const (
	archivePathScoreMultiplier     = 0.85
	referencesChunkScoreMultiplier = 0.70
	minPassageDedupRunes           = 80
)

var errStopPDFProbe = errors.New("stop pdf probe")

func (e *Engine) hasIndexedPDFs() bool {
	if e == nil || e.store == nil || e.store.RepoChunks == nil {
		return false
	}
	syncStateHasPDF := false
	if rec, ok, err := e.store.GetSyncState("repo"); err == nil && ok && strings.Contains(rec.ChunkConfigFingerprint, "|pdf:") {
		syncStateHasPDF = true
	}
	if !e.store.Config().EffectiveIndexPDFs() && !syncStateHasPDF {
		return false
	}
	view, err := e.store.RepoChunks.OpenCollectionReadView()
	if err != nil {
		return syncStateHasPDF
	}
	defer view.Close()
	found := false
	_ = view.VisitIndexValueIDs("ext", "pdf", func(_ []byte) error {
		found = true
		return errStopPDFProbe
	})
	return found
}

// queryRequestsReferences reports whether the caller explicitly asks for
// references, bibliography, or citation entries (matching whole words only so
// unrelated terms like "preference" do not bypass bibliography down-weighting).
func queryRequestsReferences(query string) bool {
	if strings.TrimSpace(query) == "" {
		return false
	}
	start := -1
	checkWord := func(w string) bool {
		switch strings.ToLower(w) {
		case "reference", "references", "bibliography", "bibliographies",
			"citation", "citations", "cited", "citing", "bibtex":
			return true
		default:
			return false
		}
	}
	for i, r := range query {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			if checkWord(query[start:i]) {
				return true
			}
			start = -1
		}
	}
	if start >= 0 {
		return checkWord(query[start:])
	}
	return false
}

func applyReferencesDownWeight(hits []Hit) {
	for i := range hits {
		if hits[i].Source == "repo" && hits[i].IsReferences {
			if hits[i].Score > 0 {
				hits[i].Score *= referencesChunkScoreMultiplier
			} else if hits[i].Score < 0 {
				hits[i].Score /= referencesChunkScoreMultiplier
			}
		}
	}
}

// deferredRefOverfetchTopK scales the pre-collapse candidate pool proportionally
// to the temporary per-file cap expansion so down-weighted bibliography chunks
// cannot starve surviving documents after final collapse back to maxPerFile.
func deferredRefOverfetchTopK(topK, maxPerFile, expandedMaxPerParent int) int {
	if expandedMaxPerParent < 1 {
		expandedMaxPerParent = 1
	}
	if maxPerFile < 1 {
		maxPerFile = 1
	}
	scale := (expandedMaxPerParent + maxPerFile - 1) / maxPerFile
	if scale < 3 {
		scale = 3
	}
	need := topK * scale
	minFloor := max(expandedMaxPerParent*4, 24)
	if need < minFloor {
		need = minFloor
	}
	const maxOverfetch = 600
	if need > maxOverfetch {
		need = maxOverfetch
	}
	return need
}

func boolPtr(v bool) *bool {
	return &v
}

func effectiveDedupeContent(p *bool) bool {
	if p == nil {
		return true
	}
	return *p
}

func dedupeOverfetchTopK(topK int) int {
	if topK >= 200 {
		return topK
	}
	return min(max(topK*3, topK+16), 200)
}

// IsArchiveOrMirrorPath reports whether p resides inside a mirror/archive
// directory segment (sources/, historical/, archive/, archives/, vendor/,
// third_party/, snapshots/).
func IsArchiveOrMirrorPath(p string) bool {
	return isArchiveOrMirrorPath(p)
}

// isArchiveOrMirrorPath reports whether p resides inside a mirror/archive
// directory segment (sources/, historical/, archive/, archives/, vendor/,
// third_party/, snapshots/), matching both leading and nested segments
// case-insensitively on a slash-normalized path.
func isArchiveOrMirrorPath(p string) bool {
	if p == "" {
		return false
	}
	norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
	norm = strings.TrimPrefix(norm, "./")
	norm = strings.TrimPrefix(norm, "/")
	lastSlash := strings.LastIndexByte(norm, '/')
	if lastSlash < 0 {
		return false
	}
	for _, seg := range strings.Split(norm[:lastSlash], "/") {
		switch seg {
		case "sources", "historical", "archive", "archives", "vendor", "third_party", "snapshots":
			return true
		}
	}
	return false
}

func isProsePath(p string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(p))) {
	case ".md", ".mdx", ".markdown", ".txt", ".rst", ".tex", ".org", ".adoc":
		return true
	default:
		return false
	}
}

func normalizedPassageHash(path, passage string) string {
	if utf8.RuneCountInString(passage) < minPassageDedupRunes {
		return ""
	}
	if !isProsePath(path) {
		norm := strings.TrimSpace(strings.ReplaceAll(passage, "\r\n", "\n"))
		if utf8.RuneCountInString(norm) < minPassageDedupRunes {
			return ""
		}
		var h xxh3.Hasher
		_, _ = h.WriteString("code\x00")
		_, _ = h.WriteString(norm)
		return formatXXH3Hex128(h.Sum128())
	}
	var b strings.Builder
	b.Grow(len("prose\x00") + len(passage))
	b.WriteString("prose\x00")
	inSpace := true
	runeCount := 0
	for _, r := range passage {
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				runeCount++
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		runeCount++
		inSpace = false
	}
	norm := b.String()
	if strings.HasSuffix(norm, " ") {
		norm = norm[:len(norm)-1]
		runeCount--
	}
	if runeCount < minPassageDedupRunes {
		return ""
	}
	return formatXXH3Hex128(xxh3.HashString128(norm))
}

func applyArchiveDownWeight(hits []Hit) {
	for i := range hits {
		if hits[i].Source == "repo" && isArchiveOrMirrorPath(hits[i].Path) {
			if hits[i].Score > 0 {
				hits[i].Score *= archivePathScoreMultiplier
			} else if hits[i].Score < 0 {
				hits[i].Score /= archivePathScoreMultiplier
			}
		}
	}
}

func sortCodeHits(hits []Hit) {
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].Path != hits[j].Path {
			return hits[i].Path < hits[j].Path
		}
		return hits[i].StartLine < hits[j].StartLine
	})
}

func dedupeCodeHits(hits []Hit, usePassageHash bool) ([]Hit, int) {
	if len(hits) <= 1 {
		return hits, 0
	}
	seenContent := make(map[string]int, len(hits))
	var seenPassage map[string]int
	if usePassageHash {
		seenPassage = make(map[string]int, len(hits))
	}
	deduped := make([]Hit, 0, len(hits))
	omitted := 0
	for _, h := range hits {
		if h.Source != "repo" {
			deduped = append(deduped, h)
			continue
		}
		ch := h.contentHash
		var ph string
		if usePassageHash {
			ph = normalizedPassageHash(h.Path, h.Passage)
		}
		prevIdx := -1
		if ch != "" {
			if idx, ok := seenContent[ch]; ok {
				prevIdx = idx
			}
		}
		if prevIdx < 0 && ph != "" {
			if idx, ok := seenPassage[ph]; ok {
				prevIdx = idx
			}
		}
		if prevIdx >= 0 {
			omitted++
			prev := deduped[prevIdx]
			prevArchive := isArchiveOrMirrorPath(prev.Path)
			curArchive := isArchiveOrMirrorPath(h.Path)
			if prevArchive && !curArchive {
				bestScore := prev.Score
				if h.Score > bestScore {
					bestScore = h.Score
				}
				dups := append([]string(nil), prev.DuplicatePaths...)
				if prev.Path != "" && prev.Path != h.Path {
					dups = appendUniqueString(dups, prev.Path)
				}
				for _, dp := range h.DuplicatePaths {
					if dp != "" && dp != h.Path {
						dups = appendUniqueString(dups, dp)
					}
				}
				h.Score = bestScore
				h.DuplicatePaths = dups
				deduped[prevIdx] = h
			} else {
				if h.Score > prev.Score {
					deduped[prevIdx].Score = h.Score
				}
				if h.Path != "" && deduped[prevIdx].Path != h.Path {
					deduped[prevIdx].DuplicatePaths = appendUniqueString(deduped[prevIdx].DuplicatePaths, h.Path)
				}
				for _, dp := range h.DuplicatePaths {
					if dp != "" && dp != deduped[prevIdx].Path {
						deduped[prevIdx].DuplicatePaths = appendUniqueString(deduped[prevIdx].DuplicatePaths, dp)
					}
				}
			}
			if ch != "" {
				if _, ok := seenContent[ch]; !ok {
					seenContent[ch] = prevIdx
				}
			}
			if ph != "" {
				if _, ok := seenPassage[ph]; !ok {
					seenPassage[ph] = prevIdx
				}
			}
			continue
		}
		idx := len(deduped)
		deduped = append(deduped, h)
		if ch != "" {
			seenContent[ch] = idx
		}
		if ph != "" {
			seenPassage[ph] = idx
		}
	}
	return deduped, omitted
}

func finalizeCodeHits(hits []Hit, topK, maxPerFile int, dedupeContent, usePassageHash, skipArchivePenalty bool, query string) ([]Hit, int, int, bool) {
	if !skipArchivePenalty {
		applyArchiveDownWeight(hits)
		if query != "" && !queryRequestsReferences(query) {
			applyReferencesDownWeight(hits)
		}
	}
	sortCodeHits(hits)
	omittedCap := 0
	moreAfterCap := false
	if maxPerFile > 0 && len(hits) > 1 {
		hits, omittedCap, moreAfterCap = collapseCodeHitsDetailed(hits, len(hits), maxPerFile)
	}
	omittedDedup := 0
	if dedupeContent && len(hits) > 1 {
		hits, omittedDedup = dedupeCodeHits(hits, usePassageHash)
		if omittedDedup > 0 {
			sortCodeHits(hits)
		}
	}
	moreAfterTopK := moreAfterCap
	if topK > 0 && len(hits) > topK {
		hits = hits[:topK]
		moreAfterTopK = true
	}
	for i := range hits {
		hits[i].Rank = i + 1
	}
	return hits, omittedCap, omittedDedup, moreAfterTopK
}

func normalizeTopDirFilter(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "." {
		return "(root)"
	}
	return strings.Trim(v, "/")
}

func collapseHitsByThread(hits []Hit, topK, maxPerThread int) []Hit {
	out, _, _ := collapseHitsByThreadDetailed(hits, topK, maxPerThread)
	return out
}

func collapseHitsByThreadDetailed(hits []Hit, topK, maxPerThread int) ([]Hit, int, bool) {
	if maxPerThread <= 0 {
		if len(hits) > topK {
			return hits[:topK], 0, true
		}
		return hits, 0, false
	}
	counts := make(map[int]int)
	out := make([]Hit, 0, min(len(hits), topK))
	omittedCap := 0
	moreAfterTopK := false
	for _, h := range hits {
		if h.Number > 0 {
			if counts[h.Number] >= maxPerThread {
				omittedCap++
				continue
			}
			counts[h.Number]++
		}
		if len(out) >= topK {
			moreAfterTopK = true
			continue
		}
		h.Rank = len(out) + 1
		out = append(out, h)
	}
	return out, omittedCap, moreAfterTopK
}

func hitMatchesCodeOpts(h Hit, cfg config.Config, opts CodeOptions) bool {
	if opts.ExcludeTests && isTestSourcePath(h.Path) {
		return false
	}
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
	if v := strings.TrimSpace(opts.PathGlob); v != "" && !matchPathGlob(h.Path, v) {
		return false
	}
	return true
}

func sourcePriority(src string) int {
	switch src {
	case "repo":
		return 0
	case "issue":
		return 1
	case "pr":
		return 2
	case "comment":
		return 3
	default:
		return 4
	}
}

func mergeRankedLists(lists [][]Hit, topK int) []Hit {
	out, _ := mergeRankedListsDetailed(lists, topK)
	return out
}

func mergeRankedListsDetailed(lists [][]Hit, topK int) ([]Hit, bool) {
	nonEmpty := make([][]Hit, 0, len(lists))
	for _, l := range lists {
		if len(l) > 0 {
			nonEmpty = append(nonEmpty, l)
		}
	}
	if len(nonEmpty) == 0 {
		return []Hit{}, false
	}
	if len(nonEmpty) == 1 {
		out := nonEmpty[0]
		more := false
		if len(out) > topK {
			out = out[:topK]
			more = true
		}
		for i := range out {
			out[i].Rank = i + 1
		}
		return out, more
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
		pi, pj := sourcePriority(merged[i].hit.Source), sourcePriority(merged[j].hit.Source)
		if pi != pj {
			return pi < pj
		}
		return merged[i].hit.ID < merged[j].hit.ID
	})
	more := false
	if len(merged) > topK {
		merged = merged[:topK]
		more = true
	}
	out := make([]Hit, len(merged))
	for i, m := range merged {
		m.hit.Rank = i + 1
		m.hit.Score = m.score
		m.hit.ScoreKind = "cross_source_rrf"
		out[i] = m.hit
	}
	return out, more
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
