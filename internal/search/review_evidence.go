package search

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"sort"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// Review evidence search internal contract (consumed by Engine.ReviewContext
// when ReviewContextOptions.IncludeEvidence is true, and wired to view=evidence
// by internal/mcpserver in #568):
//
//   - Opt-in only: when ReviewContextOptions.IncludeEvidence is false,
//     ReviewContextResponse.Evidence is nil (omitted from JSON) and no extra
//     snapshot, graph, or syntax work is performed.
//   - Independent bounds: max hops (default 3), max seeds (default 32), max
//     inspected edges (default 128), and page size (default 16) are bounded
//     independently of legacy ReviewImpact (depth <= 2, UntouchedCallers).
//   - Pre-materialization bounds: native B+Tree scan callbacks stop at the
//     inspection limit; packed/legacy secondary index lookups use
//     FindByIndexValueLimit and bound fetched document count and decoded bytes
//     BEFORE decoding; overlay scans are deterministically ordered and capped.
//   - No source proof from clipped snippets: candidates report exact 1-based
//     file/line/column locations (CallSpan, Arguments[].Location, Enclosing*)
//     derived from bounded exact-blob syntax inspection so downstream callers
//     (#568) can render verified source snippets. No runtime value inference.
//   - Explicit partiality: missing indexes, budget exhaustion, hop-limit
//     frontiers, backend errors, overload ambiguity, dynamic dispatch, deleted
//     definitions, excluded/generated files, unresolved symbols, and
//     unsupported languages surface in Status ("partial" | "unavailable") and
//     PartialReasons; absence of findings under partial status is never clean.

const (
	defaultEvidenceMaxHops            = 3
	maxEvidenceMaxHops                = 6
	defaultEvidenceMaxSeeds           = 32
	maxEvidenceMaxSeeds               = 64
	defaultEvidenceMaxInspectedEdges  = 128
	maxEvidenceMaxInspectedEdges      = 512
	defaultEvidencePageSize           = 16
	maxEvidencePageSize               = 64
	defaultEvidenceMaxParseBytes      = 256 * 1024
	maxEvidenceMaxParseBytes          = 2 * 1024 * 1024
	defaultEvidenceMaxTotalParseBytes = 2 * 1024 * 1024
	maxEvidenceMaxTotalParseBytes     = 8 * 1024 * 1024
	defaultEvidenceMaxFetchedDocs     = 128
	maxEvidenceMaxFetchedDocs         = 512
	defaultEvidenceMaxFetchedDocBytes = 4 * 1024 * 1024
	maxEvidenceMaxFetchedDocBytes     = 16 * 1024 * 1024
	maxEvidenceArgExprBytes           = 120
	maxEvidenceFrontierEntries        = 32
)

// ReviewEvidenceStatus classifies completeness of evidence collection.
type ReviewEvidenceStatus string

const (
	ReviewEvidenceStatusComplete    ReviewEvidenceStatus = "complete"
	ReviewEvidenceStatusPartial     ReviewEvidenceStatus = "partial"
	ReviewEvidenceStatusUnavailable ReviewEvidenceStatus = "unavailable"
)

// ReviewEvidenceOptions configures opt-in review evidence search when
// ReviewContextOptions.IncludeEvidence is true. Zero values use safe defaults.
type ReviewEvidenceOptions struct {
	MaxHops            int `json:"max_hops,omitempty"`              // default 3 (clamped 1..6)
	MaxSeeds           int `json:"max_seeds,omitempty"`             // default 32 (clamped 1..64)
	MaxInspectedEdges  int `json:"max_inspected_edges,omitempty"`   // default 128 (clamped 1..512)
	PageSize           int `json:"page_size,omitempty"`             // default 16 ranked candidates per page (clamped 1..64)
	Offset             int `json:"offset,omitempty"`                // 0-based page offset into ranked candidates
	MaxParseBytes      int `json:"max_parse_bytes,omitempty"`       // per-file byte cap before syntax inspection (default 256 KiB)
	MaxTotalParseBytes int `json:"max_total_parse_bytes,omitempty"` // aggregate byte cap before syntax inspection (default 2 MiB)
	MaxFetchedDocs     int `json:"max_fetched_docs,omitempty"`      // cap on packed/legacy docs fetched before decode (default 128)
	MaxFetchedDocBytes int `json:"max_fetched_doc_bytes,omitempty"` // cap on packed/legacy doc bytes decoded (default 4 MiB)
}

// ReviewEvidenceSpan is a 1-based inclusive source span within a repository file.
type ReviewEvidenceSpan struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	StartCol  int    `json:"start_col,omitempty"`
	EndCol    int    `json:"end_col,omitempty"`
}

// ReviewEvidenceArgExpr records one call argument expression located via
// bounded syntax inspection without runtime value inference.
type ReviewEvidenceArgExpr struct {
	Index     int                `json:"index"`
	Kind      string             `json:"kind"` // "literal" | "ident" | "selector" | "expr"
	Expr      string             `json:"expr,omitempty"`
	Location  ReviewEvidenceSpan `json:"location"`
	IsBoolLit bool               `json:"is_bool_lit,omitempty"`
	IsNilLit  bool               `json:"is_nil_lit,omitempty"`
	IsZeroLit bool               `json:"is_zero_lit,omitempty"`
}

// ReviewEvidenceRouteStep is one directed call edge along a wrapper chain from
// an upstream caller down to a review seed.
type ReviewEvidenceRouteStep struct {
	CallerName          string `json:"caller_name"`
	CallerQualifiedName string `json:"caller_qualified_name"`
	CallerKind          string `json:"caller_kind,omitempty"`
	CalleeName          string `json:"callee_name"`
	CalleeQualifiedName string `json:"callee_qualified_name"`
	Path                string `json:"path"`
	CallLine            int    `json:"call_line"`
	CallEndLine         int    `json:"call_end_line,omitempty"`
	EnclosingStartLine  int    `json:"enclosing_start_line,omitempty"`
	EnclosingEndLine    int    `json:"enclosing_end_line,omitempty"`
	LineChanged         bool   `json:"line_changed,omitempty"`
	FileChanged         bool   `json:"file_changed,omitempty"`
	IsTest              bool   `json:"is_test,omitempty"`
}

// ReviewEvidenceCandidate is one ranked call-site candidate for review evidence.
type ReviewEvidenceCandidate struct {
	Path                string `json:"path"`
	CallerName          string `json:"caller_name"`
	CallerQualifiedName string `json:"caller_qualified_name"`
	CallerKind          string `json:"caller_kind,omitempty"`
	CalleeName          string `json:"callee_name"`
	CalleeQualifiedName string `json:"callee_qualified_name"`
	CallLine            int    `json:"call_line"`
	CallEndLine         int    `json:"call_end_line,omitempty"`
	EnclosingStartLine  int    `json:"enclosing_start_line,omitempty"`
	EnclosingEndLine    int    `json:"enclosing_end_line,omitempty"`

	Relation    string `json:"relation"` // "former_target_caller" | "unchanged_line_in_changed_file" | "wrapper_forwarder" | "migrated_caller" | "direct_caller" | "indirect_caller" | "test_caller"
	IsTest      bool   `json:"is_test,omitempty"`
	FileChanged bool   `json:"file_changed,omitempty"`
	LineChanged bool   `json:"line_changed,omitempty"`
	Hop         int    `json:"hop"`
	SeedSymbol  string `json:"seed_symbol"`
	SeedKind    string `json:"seed_kind"` // "removed_call_target" | "changed_symbol" | "added_symbol" | "removed_symbol"
	SeedPath    string `json:"seed_path,omitempty"`
	RouteKind   string `json:"route_kind,omitempty"` // "default_literal" | "forwarded_expr" | "wrapper" | "direct"

	Route []ReviewEvidenceRouteStep `json:"route,omitempty"`

	CallSpan  *ReviewEvidenceSpan     `json:"call_span,omitempty"`
	Arguments []ReviewEvidenceArgExpr `json:"arguments,omitempty"`

	AmbiguousMatches int    `json:"ambiguous_matches,omitempty"`
	SyntaxStatus     string `json:"syntax_status,omitempty"` // "parsed" | "skipped_size" | "unsupported_lang" | "parse_error" | "blob_unavailable" | "excluded" | "not_found"
}

// ReviewEvidenceSeed records one starting symbol used for reverse traversal.
type ReviewEvidenceSeed struct {
	Symbol        string `json:"symbol"`
	BareName      string `json:"bare_name"`
	Kind          string `json:"kind"` // "removed_call_target" | "changed_symbol" | "added_symbol" | "removed_symbol"
	Path          string `json:"path,omitempty"`
	ReplacedBy    string `json:"replaced_by,omitempty"`
	StillExists   bool   `json:"still_exists,omitempty"`
	AmbiguousDefs int    `json:"ambiguous_defs,omitempty"`
}

// ReviewEvidenceFrontierEntry marks an unexpanded upstream caller when a hop or
// budget bound stopped reverse traversal.
type ReviewEvidenceFrontierEntry struct {
	Symbol   string `json:"symbol"`
	Path     string `json:"path,omitempty"`
	Line     int    `json:"line,omitempty"`
	Hop      int    `json:"hop"`
	Reason   string `json:"reason"` // "max_hops" | "edge_budget" | "doc_budget" | "backend_unbounded" | "backend_error"
	FollowUp string `json:"follow_up,omitempty"`
}

// ReviewEvidencePartialReason explains why evidence status is partial or unavailable.
type ReviewEvidencePartialReason struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Path     string `json:"path,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
	FollowUp string `json:"follow_up,omitempty"`
}

// ReviewEvidenceWork reports bounded evidence work counters independently of legacy ReviewImpact.
type ReviewEvidenceWork struct {
	Backend             string `json:"backend"` // "native" | "packed_v2" | "legacy_index" | "overlay_only" | "unavailable"
	SeedsConsidered     int    `json:"seeds_considered"`
	SeedsExpanded       int    `json:"seeds_expanded"`
	SeedsOmitted        int    `json:"seeds_omitted,omitempty"`
	EdgesInspected      int    `json:"edges_inspected"`
	EdgesRejected       int    `json:"edges_rejected,omitempty"`
	EdgesMasked         int    `json:"edges_masked,omitempty"`
	OverlayEdgesScanned int    `json:"overlay_edges_scanned,omitempty"`
	DocsFetched         int    `json:"docs_fetched,omitempty"`
	DocsDecoded         int    `json:"docs_decoded,omitempty"`
	DocBytesDecoded     int64  `json:"doc_bytes_decoded,omitempty"`
	FilesParsed         int    `json:"files_parsed,omitempty"`
	SourceBytesParsed   int64  `json:"source_bytes_parsed,omitempty"`
	MaxHops             int    `json:"max_hops"`
	MaxSeeds            int    `json:"max_seeds"`
	MaxInspectedEdges   int    `json:"max_inspected_edges"`
}

// ReviewEvidence is the opt-in bounded evidence-search result attached to
// ReviewContextResponse when ReviewContextOptions.IncludeEvidence is true.
type ReviewEvidence struct {
	Status          ReviewEvidenceStatus          `json:"status"`
	Seeds           []ReviewEvidenceSeed          `json:"seeds,omitempty"`
	Candidates      []ReviewEvidenceCandidate     `json:"candidates,omitempty"`
	TotalCandidates int                           `json:"total_candidates"`
	Offset          int                           `json:"offset,omitempty"`
	PageSize        int                           `json:"page_size"`
	OmittedCount    int                           `json:"omitted_count,omitempty"`
	AmbiguityCount  int                           `json:"ambiguity_count,omitempty"`
	Truncated       bool                          `json:"truncated,omitempty"`
	Frontier        []ReviewEvidenceFrontierEntry `json:"frontier,omitempty"`
	PartialReasons  []ReviewEvidencePartialReason `json:"partial_reasons,omitempty"`
	Work            ReviewEvidenceWork            `json:"work"`
	OrderedDigest   string                        `json:"ordered_digest,omitempty"`
}

type normalizedEvidenceOpts struct {
	maxHops            int
	maxSeeds           int
	maxInspectedEdges  int
	pageSize           int
	offset             int
	maxParseBytes      int
	maxTotalParseBytes int
	maxFetchedDocs     int
	maxFetchedDocBytes int64
}

func normalizeEvidenceOpts(in *ReviewEvidenceOptions) normalizedEvidenceOpts {
	out := normalizedEvidenceOpts{
		maxHops:            defaultEvidenceMaxHops,
		maxSeeds:           defaultEvidenceMaxSeeds,
		maxInspectedEdges:  defaultEvidenceMaxInspectedEdges,
		pageSize:           defaultEvidencePageSize,
		offset:             0,
		maxParseBytes:      defaultEvidenceMaxParseBytes,
		maxTotalParseBytes: defaultEvidenceMaxTotalParseBytes,
		maxFetchedDocs:     defaultEvidenceMaxFetchedDocs,
		maxFetchedDocBytes: defaultEvidenceMaxFetchedDocBytes,
	}
	if in == nil {
		return out
	}
	if in.MaxHops > 0 {
		out.maxHops = min(in.MaxHops, maxEvidenceMaxHops)
	}
	if in.MaxSeeds > 0 {
		out.maxSeeds = min(in.MaxSeeds, maxEvidenceMaxSeeds)
	}
	if in.MaxInspectedEdges > 0 {
		out.maxInspectedEdges = min(in.MaxInspectedEdges, maxEvidenceMaxInspectedEdges)
	}
	if in.PageSize > 0 {
		out.pageSize = min(in.PageSize, maxEvidencePageSize)
	}
	if in.Offset > 0 {
		out.offset = in.Offset
	}
	if in.MaxParseBytes > 0 {
		out.maxParseBytes = min(in.MaxParseBytes, maxEvidenceMaxParseBytes)
	}
	if in.MaxTotalParseBytes > 0 {
		out.maxTotalParseBytes = min(in.MaxTotalParseBytes, maxEvidenceMaxTotalParseBytes)
	}
	if in.MaxFetchedDocs > 0 {
		out.maxFetchedDocs = min(in.MaxFetchedDocs, maxEvidenceMaxFetchedDocs)
	}
	if in.MaxFetchedDocBytes > 0 {
		out.maxFetchedDocBytes = int64(min(in.MaxFetchedDocBytes, maxEvidenceMaxFetchedDocBytes))
	}
	return out
}

func emptyReviewEvidence(in *ReviewEvidenceOptions) *ReviewEvidence {
	n := normalizeEvidenceOpts(in)
	return &ReviewEvidence{
		Status:   ReviewEvidenceStatusComplete,
		PageSize: n.pageSize,
		Offset:   n.offset,
		Work: ReviewEvidenceWork{
			Backend:           "none",
			MaxHops:           n.maxHops,
			MaxSeeds:          n.maxSeeds,
			MaxInspectedEdges: n.maxInspectedEdges,
		},
	}
}

type reviewEvidenceInput struct {
	entries           []reviewDiffEntry
	changedFilesSet   map[string]struct{}
	hunksByPath       map[string]*fileHunkInfo
	allChangedSymbols []ChangedSymbolDelta
	headSymsByPath    map[string][]reviewSymbol
	headBlobsByPath   map[string][]byte
	partialReasons    []ReviewEvidencePartialReason
}

func classifyASTSkipReason(path, reason string) ReviewEvidencePartialReason {
	lower := strings.ToLower(reason)
	code := "parse_error"
	switch {
	case strings.Contains(lower, "size limit"):
		code = "parse_byte_limit"
	case strings.Contains(lower, "binary"):
		code = "excluded_source"
	case strings.Contains(lower, "missing") || strings.Contains(lower, "unreadable"):
		code = "blob_unavailable"
	}
	return ReviewEvidencePartialReason{
		Code:    code,
		Path:    path,
		Message: fmt.Sprintf("incomplete AST analysis for %s: %s", path, reason),
	}
}

type evidenceBudget struct {
	maxInspectedEdges    int
	maxOverlayEdgesScan  int
	maxFetchedDocs       int
	maxFetchedDocBytes   int64
	edgesInspected       int
	edgesRejected        int
	edgesMasked          int
	overlayEdgesScanned  int
	docsFetched          int
	docsDecoded          int
	docBytesDecoded      int64
	exhausted            bool
	exhaustReason        string
	sortedOverlayPaths   []string
	overlayPathsPrepared bool
}

func newEvidenceBudget(opts normalizedEvidenceOpts) *evidenceBudget {
	return &evidenceBudget{
		maxInspectedEdges:   opts.maxInspectedEdges,
		maxOverlayEdgesScan: max(opts.maxInspectedEdges*16, 4096),
		maxFetchedDocs:      opts.maxFetchedDocs,
		maxFetchedDocBytes:  opts.maxFetchedDocBytes,
	}
}

func (b *evidenceBudget) remainingEdges() int {
	rem := b.maxInspectedEdges - b.edgesInspected
	if rem < 0 {
		return 0
	}
	return rem
}

func (b *evidenceBudget) remainingDocs() int {
	rem := b.maxFetchedDocs - b.docsFetched
	if rem < 0 {
		return 0
	}
	return rem
}

func (b *evidenceBudget) markExhausted(reason string) {
	b.exhausted = true
	if b.exhaustReason == "" {
		b.exhaustReason = reason
	}
}

func (b *evidenceBudget) prepareOverlayPaths(ov *commitOverlay) []string {
	if b.overlayPathsPrepared {
		return b.sortedOverlayPaths
	}
	b.overlayPathsPrepared = true
	if ov == nil || ov.isFastPath() || len(ov.Files) == 0 {
		return nil
	}
	paths := make([]string, 0, len(ov.Files))
	for p, f := range ov.Files {
		if f != nil && f.Status == "indexed" && len(f.Edges) > 0 {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	b.sortedOverlayPaths = paths
	return paths
}

type boundedCallerResult struct {
	hits         []CodeGraphEdgeHit
	truncated    bool
	truncReason  string // "edge_budget" | "doc_budget" | "backend_error" | "missing_index"
	partialError error
}

// boundedLookupCallers enumerates direct callers of sym while enforcing hard
// pre-materialization work bounds on native scans, packed V2 / legacy V1
// secondary indexes, document fetch/decode counts/bytes, and overlay scans.
// Unlike lookupCallers, it never fetches all matches then slices, and it
// distinguishes backend errors from empty match sets.
func (e *Engine) boundedLookupCallers(
	ctx context.Context,
	sym string,
	includeTests bool,
	eqc *edgeQueryCtx,
	b *evidenceBudget,
) (boundedCallerResult, error) {
	var res boundedCallerResult
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if b.edgesInspected >= b.maxInspectedEdges {
		b.markExhausted("edge_budget")
		res.truncated = true
		res.truncReason = "edge_budget"
		return res, nil
	}

	bare := bareSymbolName(sym)
	lowerSym := strings.ToLower(sym)
	lowerBare := strings.ToLower(bare)
	isQualified := hasSymQual(sym)
	if lowerBare == "" {
		return res, nil
	}

	type dedupKey struct {
		callerQual string
		path       string
		line       int
	}
	seen := make(map[dedupKey]struct{}, 16)
	var out []CodeGraphEdgeHit

	acceptEdge := func(
		callerName, callerQual, callerKind string,
		callerStart, callerEnd int,
		calleeName, calleeQual, kind, lang, path string,
		line int,
		snippet string,
		isTest bool,
	) bool {
		if b.edgesInspected >= b.maxInspectedEdges {
			b.markExhausted("edge_budget")
			res.truncated = true
			res.truncReason = "edge_budget"
			return false
		}
		b.edgesInspected++

		if kind != "" && kind != "calls" {
			b.edgesRejected++
			return true
		}
		if !strings.EqualFold(calleeName, bare) && !strings.EqualFold(calleeQual, sym) {
			b.edgesRejected++
			return true
		}
		if isQualified {
			if hasSymQual(calleeQual) && !qualReceiversCompatible(sym, calleeQual) {
				b.edgesRejected++
				return true
			}
			qLow := strings.ToLower(calleeQual)
			if qLow != lowerSym && strings.ToLower(calleeName) != lowerBare {
				b.edgesRejected++
				return true
			}
		}
		if eqc != nil && eqc.callerPathPrefix != "" && !strings.HasPrefix(path, eqc.callerPathPrefix) {
			b.edgesRejected++
			return true
		}
		if !includeTests && isTest {
			b.edgesRejected++
			return true
		}
		if callerQual == "" {
			callerQual = callerName
		}
		dk := dedupKey{callerQual: callerQual, path: path, line: line}
		if _, dup := seen[dk]; dup {
			b.edgesRejected++
			return true
		}
		seen[dk] = struct{}{}
		out = append(out, CodeGraphEdgeHit{
			CallerName:          callerName,
			CallerQualifiedName: callerQual,
			CallerKind:          callerKind,
			CallerStartLine:     callerStart,
			CallerEndLine:       callerEnd,
			CalleeName:          calleeName,
			CalleeQualifiedName: calleeQual,
			Kind:                "calls",
			Lang:                lang,
			Path:                path,
			Line:                line,
			Snippet:             snippet,
			IsTest:              isTest,
			Hop:                 1,
		})
		return true
	}

	// Collect matching overlay edges deterministically in path order, bounded.
	var ovNonTest, ovTest []storedEdgeDoc
	if eqc != nil && eqc.ov != nil && !eqc.ov.isFastPath() {
		ovPaths := b.prepareOverlayPaths(eqc.ov)
		for _, p := range ovPaths {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			f := eqc.ov.Files[p]
			if f == nil || f.Status != "indexed" {
				continue
			}
			for _, ed := range f.Edges {
				if b.overlayEdgesScanned >= b.maxOverlayEdgesScan {
					b.markExhausted("edge_budget")
					res.truncated = true
					res.truncReason = "edge_budget"
					break
				}
				b.overlayEdgesScanned++
				if ed.Kind != "" && ed.Kind != "calls" {
					continue
				}
				if strings.EqualFold(ed.CalleeName, bare) || strings.EqualFold(ed.CalleeQualifiedName, sym) {
					if isTestSourcePath(ed.Path) {
						ovTest = append(ovTest, ed)
					} else {
						ovNonTest = append(ovNonTest, ed)
					}
				}
			}
			if res.truncated {
				break
			}
		}
	}

	consumeOverlay := func(docs []storedEdgeDoc) {
		for _, d := range docs {
			if !acceptEdge(
				d.CallerName, d.CallerQualifiedName, d.CallerKind,
				d.CallerStartLine, d.CallerEndLine,
				d.CalleeName, d.CalleeQualifiedName,
				d.Kind, d.Lang, d.Path, d.Line, d.Snippet,
				isTestSourcePath(d.Path),
			) {
				return
			}
		}
	}

	// 1. Native B+Tree graph view: callback stops immediately at edge budget.
	if eqc != nil && eqc.nativeView != nil {
		nativeCB := func(ed store.NativeCodeGraphEdge) bool {
			if ctx.Err() != nil {
				return false
			}
			return acceptEdge(
				ed.CallerName, ed.CallerQualifiedName, ed.CallerKind,
				ed.CallerStartLine, ed.CallerEndLine,
				ed.CalleeName, ed.CalleeQualifiedName,
				"calls", ed.Lang, ed.Path, ed.Line, ed.Snippet,
				ed.IsTest,
			)
		}
		if err := eqc.nativeView.ScanCallers(lowerBare, false, eqc.maskedIDs, nativeCB); err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.truncated = true
			res.truncReason = "backend_error"
			res.partialError = err
			return res, nil
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		consumeOverlay(ovNonTest)
		if includeTests && !res.truncated {
			if b.remainingEdges() == 0 {
				b.markExhausted("edge_budget")
				res.truncated = true
				res.truncReason = "edge_budget"
			} else {
				if err := eqc.nativeView.ScanTestCallers(lowerBare, eqc.maskedIDs, nativeCB); err != nil {
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					res.truncated = true
					res.truncReason = "backend_error"
					res.partialError = err
					return res, nil
				}
				if err := ctx.Err(); err != nil {
					return res, err
				}
				consumeOverlay(ovTest)
			}
		}
	} else if eqc != nil && eqc.packedV2 && e.store != nil && e.store.RepoEdges != nil && eqc.view != nil {
		// 2. Packed V2 secondary index: strictly bounded ID lookup + bounded doc fetch/decode.
		idLimit := min(b.remainingDocs(), b.remainingEdges())
		if idLimit <= 0 {
			b.markExhausted("doc_budget")
			res.truncated = true
			res.truncReason = "doc_budget"
			return res, nil
		}
		// Allow small headroom for masked IDs while remaining strictly bounded.
		fetchIDCap := min(idLimit+len(eqc.maskedIDs), maxEvidenceMaxFetchedDocs)
		if fetchIDCap <= 0 {
			fetchIDCap = idLimit
		}
		rawIDs, hasMore, idxErr := e.store.RepoEdges.FindByIndexValueLimit("callees", lowerBare, fetchIDCap)
		if idxErr != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.truncated = true
			res.truncReason = "backend_error"
			res.partialError = idxErr
			// Still surface overlay matches if any, while preserving backend_error.
			consumeOverlay(ovNonTest)
			if includeTests && !res.truncated {
				consumeOverlay(ovTest)
			}
			res.hits = sortEvidenceEdgeHits(out, sym)
			return res, nil
		}
		if hasMore {
			res.truncated = true
			res.truncReason = "doc_budget"
		}

		idSet := make(map[string]struct{}, len(rawIDs))
		var nonTestIDs, testIDs [][]byte
		for _, id := range rawIDs {
			s := string(id)
			parent := s
			if idx := strings.IndexByte(s, '#'); idx >= 0 {
				parent = s[:idx]
			}
			if len(eqc.maskedIDs) > 0 {
				if _, skip := eqc.maskedIDs[parent]; skip {
					b.edgesMasked++
					continue
				}
			}
			if _, dup := idSet[s]; dup {
				continue
			}
			idSet[s] = struct{}{}
			if isTestSourcePath(decodeParentID(parent)) {
				if includeTests {
					testIDs = append(testIDs, id)
				}
			} else {
				nonTestIDs = append(nonTestIDs, id)
			}
		}

		consumePackedIDs := func(ids [][]byte) error {
			if len(ids) == 0 || b.remainingDocs() <= 0 || b.remainingEdges() <= 0 {
				return nil
			}
			if eqc.docCache == nil {
				eqc.docCache = make(map[string]*storedCallerEdgesDoc, min(len(ids), maxPackedCallerDocCache))
			}
			fetchOpts := excludeEmbeddingFetchOpts(ctx, e.store.RepoEdges)
			const batchCap = 32
			for pos := 0; pos < len(ids); {
				if err := ctx.Err(); err != nil {
					return err
				}
				if b.remainingDocs() <= 0 {
					b.markExhausted("doc_budget")
					res.truncated = true
					res.truncReason = "doc_budget"
					return nil
				}
				if b.remainingEdges() <= 0 {
					b.markExhausted("edge_budget")
					res.truncated = true
					res.truncReason = "edge_budget"
					return nil
				}
				step := min(batchCap, min(len(ids)-pos, b.remainingDocs()))
				batch := ids[pos : pos+step]
				pos += step

				var missing [][]byte
				for _, id := range batch {
					if _, cached := eqc.docCache[string(id)]; !cached {
						missing = append(missing, id)
					}
				}
				fetched := make(map[string]*storedCallerEdgesDoc, len(missing))
				if len(missing) > 0 {
					resp, fErr := eqc.view.FetchDocumentsByID(missing, fetchOpts)
					if fErr != nil {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						res.truncated = true
						res.truncReason = "backend_error"
						res.partialError = fErr
						return nil
					}
					if mErr := doccodec.MaterializeFetchResults(e.store.RepoEdges, resp.Results); mErr != nil {
						res.truncated = true
						res.truncReason = "backend_error"
						res.partialError = mErr
						return nil
					}
					for _, r := range resp.Results {
						docID := string(r.ID)
						b.docsFetched++
						if !r.Found || len(r.Document) == 0 {
							fetched[docID] = nil
							continue
						}
						if b.docBytesDecoded+int64(len(r.Document)) > b.maxFetchedDocBytes {
							b.markExhausted("doc_budget")
							res.truncated = true
							res.truncReason = "doc_budget"
							break
						}
						var callerDoc storedCallerEdgesDoc
						if decodeStoredCallerEdgesDoc(r.Document, &callerDoc) != nil {
							fetched[docID] = nil
							continue
						}
						b.docsDecoded++
						b.docBytesDecoded += int64(len(r.Document))
						fetched[docID] = &callerDoc
						if len(eqc.docCache) < maxPackedCallerDocCache {
							eqc.docCache[docID] = &callerDoc
						}
					}
				}

				for _, id := range batch {
					docID := string(id)
					callerDoc, ok := eqc.docCache[docID]
					if !ok {
						callerDoc = fetched[docID]
					}
					if callerDoc == nil {
						continue
					}
					if len(eqc.masked) > 0 {
						if _, skip := eqc.masked[callerDoc.Path]; skip {
							b.edgesMasked++
							continue
						}
					}
					callerQual := callerDoc.CallerQualifiedName
					if callerQual == "" {
						callerQual = callerDoc.CallerName
					}
					isTest := isTestSourcePath(callerDoc.Path)
					for _, call := range callerDoc.callsForCallee(lowerBare) {
						calleeQual := call.CalleeQualifiedName
						if calleeQual == "" {
							calleeQual = call.CalleeName
						}
						if !acceptEdge(
							callerDoc.CallerName, callerQual, callerDoc.CallerKind,
							callerDoc.CallerStartLine, callerDoc.CallerEndLine,
							call.CalleeName, calleeQual,
							"calls", callerDoc.Lang, callerDoc.Path, call.Line, call.Snippet,
							isTest,
						) {
							return nil
						}
					}
				}
				if res.truncated && (res.truncReason == "doc_budget" || res.truncReason == "edge_budget") {
					return nil
				}
			}
			return nil
		}

		if err := consumePackedIDs(nonTestIDs); err != nil {
			return res, err
		}
		consumeOverlay(ovNonTest)
		if includeTests && res.truncReason != "backend_error" {
			if b.remainingEdges() == 0 {
				b.markExhausted("edge_budget")
				res.truncated = true
				res.truncReason = "edge_budget"
			} else if b.remainingDocs() > 0 {
				if err := consumePackedIDs(testIDs); err != nil {
					return res, err
				}
				consumeOverlay(ovTest)
			}
		}
	} else if eqc != nil && e.store != nil && e.store.RepoEdges != nil && eqc.view != nil {
		// 3. Legacy V1 RepoEdges index: strictly bounded FindByIndexValueLimit + bounded doc fetch/decode.
		idLimit := min(b.remainingDocs(), b.remainingEdges())
		if idLimit <= 0 {
			b.markExhausted("doc_budget")
			res.truncated = true
			res.truncReason = "doc_budget"
			return res, nil
		}
		rawIDs, hasMore, idxErr := e.store.RepoEdges.FindByIndexValueLimit("callee_lower", lowerBare, idLimit)
		if idxErr != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.truncated = true
			res.truncReason = "backend_error"
			res.partialError = idxErr
			consumeOverlay(ovNonTest)
			if includeTests && !res.truncated {
				consumeOverlay(ovTest)
			}
			res.hits = sortEvidenceEdgeHits(out, sym)
			return res, nil
		}
		if hasMore {
			res.truncated = true
			res.truncReason = "doc_budget"
		}
		if len(rawIDs) > 0 {
			fetchOpts := excludeEmbeddingFetchOpts(ctx, e.store.RepoEdges)
			const batchCap = 32
			for pos := 0; pos < len(rawIDs); {
				if err := ctx.Err(); err != nil {
					return res, err
				}
				if b.remainingDocs() <= 0 {
					b.markExhausted("doc_budget")
					res.truncated = true
					res.truncReason = "doc_budget"
					break
				}
				step := min(batchCap, min(len(rawIDs)-pos, b.remainingDocs()))
				batch := rawIDs[pos : pos+step]
				pos += step
				resp, fErr := eqc.view.FetchDocumentsByID(batch, fetchOpts)
				if fErr != nil {
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					res.truncated = true
					res.truncReason = "backend_error"
					res.partialError = fErr
					break
				}
				if mErr := doccodec.MaterializeFetchResults(e.store.RepoEdges, resp.Results); mErr != nil {
					res.truncated = true
					res.truncReason = "backend_error"
					res.partialError = mErr
					break
				}
				stopped := false
				for _, r := range resp.Results {
					b.docsFetched++
					if !r.Found || len(r.Document) == 0 {
						continue
					}
					if b.docBytesDecoded+int64(len(r.Document)) > b.maxFetchedDocBytes {
						b.markExhausted("doc_budget")
						res.truncated = true
						res.truncReason = "doc_budget"
						stopped = true
						break
					}
					var doc storedEdgeDoc
					if decodeStoredEdgeDoc(r.Document, &doc) != nil {
						continue
					}
					b.docsDecoded++
					b.docBytesDecoded += int64(len(r.Document))
					if len(eqc.masked) > 0 {
						if _, skip := eqc.masked[doc.Path]; skip {
							b.edgesMasked++
							continue
						}
					}
					if !acceptEdge(
						doc.CallerName, doc.CallerQualifiedName, doc.CallerKind,
						doc.CallerStartLine, doc.CallerEndLine,
						doc.CalleeName, doc.CalleeQualifiedName,
						doc.Kind, doc.Lang, doc.Path, doc.Line, doc.Snippet,
						isTestSourcePath(doc.Path),
					) {
						stopped = true
						break
					}
				}
				if stopped {
					break
				}
			}
		}
		consumeOverlay(ovNonTest)
		if includeTests && !res.truncated {
			consumeOverlay(ovTest)
		}
	} else {
		// Overlay-only or missing index.
		consumeOverlay(ovNonTest)
		if includeTests && !res.truncated {
			consumeOverlay(ovTest)
		}
		if eqc == nil || (eqc.nativeView == nil && e.store.RepoEdges == nil) {
			res.truncated = true
			res.truncReason = "missing_index"
		}
	}

	res.hits = sortEvidenceEdgeHits(out, sym)
	return res, nil
}

func sortEvidenceEdgeHits(out []CodeGraphEdgeHit, sym string) []CodeGraphEdgeHit {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsTest != out[j].IsTest {
			return !out[i].IsTest
		}
		iExact := strings.EqualFold(out[i].CalleeQualifiedName, sym)
		jExact := strings.EqualFold(out[j].CalleeQualifiedName, sym)
		if iExact != jExact {
			return iExact
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].CallerQualifiedName < out[j].CallerQualifiedName
	})
	return out
}

func evidenceBackendName(e *Engine, eqc *edgeQueryCtx) string {
	if eqc != nil && eqc.nativeView != nil {
		return "native"
	}
	if eqc != nil && eqc.packedV2 && eqc.view != nil {
		return "packed_v2"
	}
	if eqc != nil && eqc.view != nil && e != nil && e.store != nil && e.store.RepoEdges != nil {
		return "legacy_index"
	}
	if eqc != nil && eqc.ov != nil && !eqc.ov.isFastPath() {
		return "overlay_only"
	}
	return "unavailable"
}

func (e *Engine) computeReviewEvidence(
	ctx context.Context,
	cfg config.Config,
	repoDir, subdirPrefix, baseSHA, headSHA string,
	rawOpts *ReviewEvidenceOptions,
	includeTests bool,
	in *reviewEvidenceInput,
	eqc *edgeQueryCtx,
) (*ReviewEvidence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts := normalizeEvidenceOpts(rawOpts)
	budget := newEvidenceBudget(opts)
	backend := evidenceBackendName(e, eqc)

	ev := &ReviewEvidence{
		Status:   ReviewEvidenceStatusComplete,
		PageSize: opts.pageSize,
		Offset:   opts.offset,
		Work: ReviewEvidenceWork{
			Backend:           backend,
			MaxHops:           opts.maxHops,
			MaxSeeds:          opts.maxSeeds,
			MaxInspectedEdges: opts.maxInspectedEdges,
		},
	}

	partialSet := make(map[string]struct{})
	addPartial := func(r ReviewEvidencePartialReason) {
		k := r.Code + "|" + r.Path + "|" + r.Symbol
		if _, dup := partialSet[k]; dup {
			return
		}
		partialSet[k] = struct{}{}
		ev.PartialReasons = append(ev.PartialReasons, r)
	}

	if in != nil {
		for _, r := range in.partialReasons {
			addPartial(r)
		}
	}

	if backend == "unavailable" {
		ev.Status = ReviewEvidenceStatusUnavailable
		addPartial(ReviewEvidencePartialReason{
			Code:     "missing_index",
			Message:  "code graph edge index and commit overlay are unavailable; evidence search cannot traverse callers",
			FollowUp: "sync repository index before requesting review evidence",
		})
		return ev, nil
	}
	if backend == "overlay_only" {
		addPartial(ReviewEvidencePartialReason{
			Code:     "missing_index",
			Message:  "persistent code graph edge index is unavailable; traversal is limited to changed overlay files",
			FollowUp: "sync repository index to include callers in unchanged files",
		})
	}

	if in == nil || len(in.allChangedSymbols) == 0 {
		ev.finalizeStatus()
		return ev, nil
	}

	// Build head symbol lookup index for changed files (for StillExists & ambiguity checks).
	headByBare := make(map[string][]string, 64) // lowerBare -> []"qual@path"
	headByQual := make(map[string][]string, 64) // lowerQual -> []path
	removedSyms := make(map[string]struct{}, 16)
	headSymPaths := make([]string, 0, len(in.headSymsByPath))
	for path := range in.headSymsByPath {
		headSymPaths = append(headSymPaths, path)
	}
	sort.Strings(headSymPaths)
	for _, path := range headSymPaths {
		syms := in.headSymsByPath[path]
		for _, s := range syms {
			if s.Name == "" {
				continue
			}
			lb := strings.ToLower(s.Name)
			qual := s.QualifiedName
			if qual == "" {
				qual = s.Name
			}
			lq := strings.ToLower(qual)
			headByBare[lb] = append(headByBare[lb], qual+"@"+path)
			headByQual[lq] = append(headByQual[lq], path)
		}
	}
	for _, d := range in.allChangedSymbols {
		if d.ChangeKind == "removed" {
			qn := d.QualifiedName
			if qn == "" {
				qn = d.Name
			}
			removedSyms[strings.ToLower(qn)] = struct{}{}
			removedSyms[strings.ToLower(d.Name)] = struct{}{}
		}
	}

	// Bounded symbol existence & overload ambiguity check at head.
	checkHeadDef := func(sym, contextPath string) (stillExists bool, defPath string, ambiguousCount int) {
		bare := bareSymbolName(sym)
		lowerSym := strings.ToLower(sym)
		lowerBare := strings.ToLower(bare)

		found := make(map[string]struct{}, 4)
		var firstPath string
		contextDir := ""
		if contextPath != "" {
			contextDir = path.Dir(contextPath)
		}
		pathRank := func(p string) int {
			if p == "" {
				return 3
			}
			if contextPath != "" && p == contextPath {
				return 0
			}
			if contextDir != "" && path.Dir(p) == contextDir {
				return 1
			}
			return 2
		}
		considerPath := func(p string) {
			if p == "" {
				return
			}
			if firstPath == "" {
				firstPath = p
				return
			}
			rNew, rCur := pathRank(p), pathRank(firstPath)
			if rNew < rCur || (rNew == rCur && p < firstPath) {
				firstPath = p
			}
		}
		if paths := headByQual[lowerSym]; len(paths) > 0 {
			for _, p := range paths {
				found[lowerSym+"@"+p] = struct{}{}
				considerPath(p)
			}
		} else if entries := headByBare[lowerBare]; len(entries) > 0 {
			for _, ent := range entries {
				found[strings.ToLower(ent)] = struct{}{}
				if at := strings.LastIndexByte(ent, '@'); at >= 0 {
					considerPath(ent[at+1:])
				}
			}
		}

		// Also check indexed unchanged files via bounded RepoSymbols lookup.
		if e.store != nil && e.store.RepoSymbols != nil && bare != "" {
			ids, _, idxErr := e.store.RepoSymbols.FindByIndexValueLimit("name", bare, 8)
			if idxErr == nil && len(ids) > 0 {
				var unmasked [][]byte
				for _, id := range ids {
					s := string(id)
					parent := s
					if hash := strings.IndexByte(s, '#'); hash >= 0 {
						parent = s[:hash]
					}
					if eqc != nil && len(eqc.maskedIDs) > 0 {
						if _, masked := eqc.maskedIDs[parent]; masked {
							continue
						}
					}
					unmasked = append(unmasked, id)
				}
				if len(unmasked) > 0 {
					fetchOpts := excludeEmbeddingFetchOpts(ctx, e.store.RepoSymbols)
					if view, vErr := e.store.RepoSymbols.OpenCollectionReadView(); vErr == nil {
						resp, fErr := view.FetchDocumentsByID(unmasked, fetchOpts)
						if fErr == nil && doccodec.MaterializeFetchResults(e.store.RepoSymbols, resp.Results) == nil {
							for _, r := range resp.Results {
								if !r.Found || len(r.Document) == 0 {
									continue
								}
								var sdoc storedSymbolDoc
								if decodeStoredSymbolDoc(r.Document, &sdoc) != nil {
									continue
								}
								if eqc != nil && len(eqc.masked) > 0 {
									if _, masked := eqc.masked[sdoc.Path]; masked {
										continue
									}
								}
								if !sdoc.IsDef {
									continue
								}
								qn := sdoc.QualifiedName
								if qn == "" {
									qn = sdoc.Name
								}
								if hasSymQual(sym) && !strings.EqualFold(qn, sym) && !strings.EqualFold(sdoc.Name, bare) {
									continue
								}
								found[strings.ToLower(qn)+"@"+sdoc.Path] = struct{}{}
								considerPath(sdoc.Path)
							}
						}
						view.Close()
					}
				}
			}
		}

		if len(found) == 0 {
			return false, "", 0
		}
		if len(found) > 1 {
			return true, firstPath, len(found)
		}
		return true, firstPath, 0
	}

	// 1. Build prioritized, deduplicated seeds from:
	//    (a) RemovedCallees (former targets in migrations, e.g. short wrapper still existing at head)
	//    (b) All changed symbols (signature changed, removed, added, modified)
	type seedEntry struct {
		seed     ReviewEvidenceSeed
		priority int
		isTest   bool
	}
	seedByKey := make(map[string]seedEntry, 32)
	addSeed := func(se seedEntry) {
		k := strings.ToLower(se.seed.Symbol) + "|" + se.seed.Path
		if prev, exists := seedByKey[k]; exists {
			if se.priority < prev.priority {
				seedByKey[k] = se
			}
			return
		}
		seedByKey[k] = se
	}

	for _, sym := range in.allChangedSymbols {
		if !includeTests && isTestSourcePath(sym.Path) {
			continue
		}
		symIsTest := isTestSourcePath(sym.Path)
		// (a) Removed call targets (highest priority when still existing at head!)
		for _, remCallee := range sym.RemovedCallees {
			remCallee = strings.TrimSpace(remCallee)
			if remCallee == "" {
				continue
			}
			bare := bareSymbolName(remCallee)
			if bare == "" {
				continue
			}
			stillExists, defPath, ambig := checkHeadDef(remCallee, sym.Path)
			replacedBy := pickReplacementCallee(remCallee, sym.AddedCallees)
			if ambig > 1 {
				ev.AmbiguityCount += ambig - 1
				addPartial(ReviewEvidencePartialReason{
					Code:    "overload_ambiguity",
					Symbol:  remCallee,
					Path:    defPath,
					Message: fmt.Sprintf("removed call target %q matches %d definitions at head", remCallee, ambig),
				})
			}
			wasRemoved := false
			if !stillExists {
				if _, ok := removedSyms[strings.ToLower(remCallee)]; ok {
					wasRemoved = true
					addPartial(ReviewEvidencePartialReason{
						Code:    "deleted_definition",
						Symbol:  remCallee,
						Path:    sym.Path,
						Message: fmt.Sprintf("former call target %q was removed at head", remCallee),
					})
				} else if _, ok := removedSyms[strings.ToLower(bare)]; ok {
					wasRemoved = true
					addPartial(ReviewEvidencePartialReason{
						Code:    "deleted_definition",
						Symbol:  remCallee,
						Path:    sym.Path,
						Message: fmt.Sprintf("former call target %q was removed at head", remCallee),
					})
				} else {
					addPartial(ReviewEvidencePartialReason{
						Code:    "unresolved_symbol",
						Symbol:  remCallee,
						Path:    sym.Path,
						Message: fmt.Sprintf("former call target %q could not be resolved to a definition at head", remCallee),
					})
					continue
				}
			}
			prio := 1
			switch {
			case ambig > 1:
				prio = 5
			case !stillExists && wasRemoved:
				prio = 3
			case defPath == sym.Path || (defPath != "" && path.Dir(defPath) == path.Dir(sym.Path)):
				prio = 0
			default:
				prio = 1
			}
			addSeed(seedEntry{
				seed: ReviewEvidenceSeed{
					Symbol:        remCallee,
					BareName:      bare,
					Kind:          "removed_call_target",
					Path:          defPath,
					ReplacedBy:    replacedBy,
					StillExists:   stillExists,
					AmbiguousDefs: ambig,
				},
				priority: prio,
				isTest:   symIsTest,
			})
		}

		// (b) Changed symbols themselves (only functions/methods/types/vars that can be called).
		if sym.Kind == "file" {
			continue
		}
		targetSym := sym.QualifiedName
		if targetSym == "" {
			targetSym = sym.Name
		}
		if targetSym == "" {
			continue
		}
		seedKind := "changed_symbol"
		prio := 3
		switch {
		case sym.SignatureChanged:
			seedKind = "changed_symbol"
			prio = 1
		case sym.ChangeKind == "added":
			seedKind = "added_symbol"
			prio = 1
		case sym.ChangeKind == "removed":
			seedKind = "removed_symbol"
			prio = 2
		}
		_, _, ambig := checkHeadDef(targetSym, sym.Path)
		if ambig > 1 {
			ev.AmbiguityCount += ambig - 1
			prio += 3
			addPartial(ReviewEvidencePartialReason{
				Code:    "overload_ambiguity",
				Symbol:  targetSym,
				Path:    sym.Path,
				Message: fmt.Sprintf("changed symbol %q matches %d definitions at head", targetSym, ambig),
			})
		}
		addSeed(seedEntry{
			seed: ReviewEvidenceSeed{
				Symbol:        targetSym,
				BareName:      bareSymbolName(targetSym),
				Kind:          seedKind,
				Path:          sym.Path,
				StillExists:   sym.ChangeKind != "removed",
				AmbiguousDefs: ambig,
			},
			priority: prio,
			isTest:   symIsTest,
		})
	}

	allSeeds := make([]seedEntry, 0, len(seedByKey))
	for _, se := range seedByKey {
		allSeeds = append(allSeeds, se)
	}
	sort.Slice(allSeeds, func(i, j int) bool {
		if allSeeds[i].isTest != allSeeds[j].isTest {
			return !allSeeds[i].isTest
		}
		if allSeeds[i].priority != allSeeds[j].priority {
			return allSeeds[i].priority < allSeeds[j].priority
		}
		if allSeeds[i].seed.StillExists != allSeeds[j].seed.StillExists {
			return allSeeds[i].seed.StillExists
		}
		if allSeeds[i].seed.Path != allSeeds[j].seed.Path {
			return allSeeds[i].seed.Path < allSeeds[j].seed.Path
		}
		return allSeeds[i].seed.Symbol < allSeeds[j].seed.Symbol
	})

	ev.Work.SeedsConsidered = len(allSeeds)
	if len(allSeeds) > opts.maxSeeds {
		ev.Work.SeedsOmitted = len(allSeeds) - opts.maxSeeds
		allSeeds = allSeeds[:opts.maxSeeds]
		ev.Truncated = true
		addPartial(ReviewEvidencePartialReason{
			Code:    "seed_budget_exhausted",
			Message: fmt.Sprintf("seed limit %d reached (%d additional seeds omitted)", opts.maxSeeds, ev.Work.SeedsOmitted),
		})
	}

	ev.Seeds = make([]ReviewEvidenceSeed, 0, len(allSeeds))
	for _, se := range allSeeds {
		ev.Seeds = append(ev.Seeds, se.seed)
	}

	// Track which symbols are known "removed_call_target" seeds so we can classify
	// callers of them as "former_target_caller" even when discovered via a longer chain.
	formerTargets := make(map[string]struct{}, 8)
	migratedTargets := make(map[string]struct{}, 8)
	for _, se := range allSeeds {
		if se.seed.Kind == "removed_call_target" {
			formerTargets[strings.ToLower(se.seed.Symbol)] = struct{}{}
			formerTargets[strings.ToLower(se.seed.BareName)] = struct{}{}
			if se.seed.ReplacedBy != "" {
				migratedTargets[strings.ToLower(se.seed.ReplacedBy)] = struct{}{}
				migratedTargets[strings.ToLower(bareSymbolName(se.seed.ReplacedBy))] = struct{}{}
			}
		}
	}

	// 2. Bounded reverse BFS from each seed, including unchanged lines inside changed files.
	type candKey struct {
		callerQual string
		path       string
		line       int
		calleeQual string
	}
	candByKey := make(map[candKey]ReviewEvidenceCandidate, 32)
	frontierSeen := make(map[string]struct{}, 32)
	addFrontier := func(fe ReviewEvidenceFrontierEntry) {
		if len(ev.Frontier) >= maxEvidenceFrontierEntries {
			return
		}
		fk := strings.ToLower(fe.Symbol) + "|" + fe.Path + "|" + fe.Reason
		if _, dup := frontierSeen[fk]; dup {
			return
		}
		frontierSeen[fk] = struct{}{}
		if fe.FollowUp == "" && fe.Symbol != "" {
			fe.FollowUp = fmt.Sprintf(`code_graph(mode="callers", symbol=%q)`, fe.Symbol)
		}
		ev.Frontier = append(ev.Frontier, fe)
	}

	isLineChanged := func(path string, line int) bool {
		hi := in.hunksByPath[path]
		if hi == nil || line <= 0 {
			return false
		}
		return spanOverlapsAny(line, line, hi.headHunks)
	}

	type bfsNode struct {
		symbol string
		path   string
		line   int
		route  []ReviewEvidenceRouteStep
	}
	type seedBFSState struct {
		se          seedEntry
		visitedNode map[string]struct{}
		frontier    []bfsNode
	}

	seedStates := make([]seedBFSState, 0, len(allSeeds))
	for _, se := range allSeeds {
		seedStates = append(seedStates, seedBFSState{
			se: se,
			visitedNode: map[string]struct{}{
				strings.ToLower(se.seed.Symbol) + "|" + se.seed.Path: {},
			},
			frontier: []bfsNode{{
				symbol: se.seed.Symbol,
				path:   se.seed.Path,
			}},
		})
	}

	// Level-by-level BFS across all prioritized seeds so every seed expands
	// hop-1 callers before any single seed consumes budget on hop-2/3.
	for hop := 1; hop <= opts.maxHops; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		anyActive := false
		for si := range seedStates {
			st := &seedStates[si]
			se := st.se
			if len(st.frontier) == 0 {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if budget.exhausted {
				ev.Truncated = true
				for _, rem := range st.frontier {
					addFrontier(ReviewEvidenceFrontierEntry{
						Symbol: rem.symbol,
						Path:   rem.path,
						Line:   rem.line,
						Hop:    hop,
						Reason: budget.exhaustReason,
					})
				}
				st.frontier = nil
				continue
			}
			anyActive = true
			if hop == 1 {
				ev.Work.SeedsExpanded++
			}
			visitedNode := st.visitedNode
			frontier := st.frontier
			var nextFrontier []bfsNode
			for idx, cur := range frontier {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if budget.exhausted {
					ev.Truncated = true
					for _, rem := range frontier[idx:] {
						addFrontier(ReviewEvidenceFrontierEntry{
							Symbol: rem.symbol,
							Path:   rem.path,
							Line:   rem.line,
							Hop:    hop,
							Reason: budget.exhaustReason,
						})
					}
					break
				}

				origMaxEdges := budget.maxInspectedEdges
				origExhausted := budget.exhausted
				origExhaustReason := budget.exhaustReason
				if len(seedStates) > 1 {
					remSeeds := 0
					for sj := si; sj < len(seedStates); sj++ {
						if len(seedStates[sj].frontier) > 0 {
							remSeeds++
						}
					}
					if remSeeds > 1 {
						fairShare := max(1, budget.remainingEdges()/remSeeds)
						if budget.edgesInspected+fairShare < budget.maxInspectedEdges {
							budget.maxInspectedEdges = budget.edgesInspected + fairShare
						}
					}
				}
				callRes, err := e.boundedLookupCallers(ctx, cur.symbol, includeTests, eqc, budget)
				budget.maxInspectedEdges = origMaxEdges
				if err != nil {
					return nil, err
				}
				if len(seedStates) > 1 {
					if budget.exhausted && !origExhausted && budget.exhaustReason == "edge_budget" &&
						budget.edgesInspected < budget.maxInspectedEdges &&
						budget.overlayEdgesScanned < budget.maxOverlayEdgesScan {
						budget.exhausted = false
						budget.exhaustReason = origExhaustReason
					}
				}
				if callRes.truncated {
					ev.Truncated = true
					switch callRes.truncReason {
					case "edge_budget":
						addPartial(ReviewEvidencePartialReason{
							Code:     "edge_budget_exhausted",
							Symbol:   cur.symbol,
							Path:     cur.path,
							Message:  fmt.Sprintf("edge inspection limit %d reached while expanding %q", opts.maxInspectedEdges, cur.symbol),
							FollowUp: fmt.Sprintf(`code_graph(mode="callers", symbol=%q)`, cur.symbol),
						})
						addFrontier(ReviewEvidenceFrontierEntry{
							Symbol: cur.symbol,
							Path:   cur.path,
							Line:   cur.line,
							Hop:    hop,
							Reason: "edge_budget",
						})
					case "doc_budget":
						addPartial(ReviewEvidencePartialReason{
							Code:     "doc_budget_exhausted",
							Symbol:   cur.symbol,
							Path:     cur.path,
							Message:  fmt.Sprintf("document fetch/decode budget reached while expanding %q", cur.symbol),
							FollowUp: fmt.Sprintf(`code_graph(mode="callers", symbol=%q)`, cur.symbol),
						})
						addFrontier(ReviewEvidenceFrontierEntry{
							Symbol: cur.symbol,
							Path:   cur.path,
							Line:   cur.line,
							Hop:    hop,
							Reason: "doc_budget",
						})
					case "backend_error":
						msg := "graph backend error"
						if callRes.partialError != nil {
							msg = callRes.partialError.Error()
						}
						addPartial(ReviewEvidencePartialReason{
							Code:     "backend_error",
							Symbol:   cur.symbol,
							Path:     cur.path,
							Message:  fmt.Sprintf("caller lookup failed for %q: %s", cur.symbol, msg),
							FollowUp: fmt.Sprintf(`code_graph(mode="callers", symbol=%q)`, cur.symbol),
						})
						addFrontier(ReviewEvidenceFrontierEntry{
							Symbol: cur.symbol,
							Path:   cur.path,
							Line:   cur.line,
							Hop:    hop,
							Reason: "backend_error",
						})
					case "missing_index":
						addPartial(ReviewEvidencePartialReason{
							Code:    "missing_index",
							Symbol:  cur.symbol,
							Message: "code graph edge index unavailable during reverse traversal",
						})
					}
				}

				for _, h := range callRes.hits {
					callerQual := h.CallerQualifiedName
					if callerQual == "" {
						callerQual = h.CallerName
					}
					calleeQual := h.CalleeQualifiedName
					if calleeQual == "" {
						calleeQual = h.CalleeName
					}
					if callerQual == "" {
						continue
					}
					// Skip self-recursion to the exact same symbol in the same file.
					if strings.EqualFold(callerQual, cur.symbol) && (cur.path == "" || h.Path == cur.path) {
						continue
					}
					// Cycle check against current route.
					if routeContainsCaller(cur.route, callerQual, h.Path, h.Line) {
						continue
					}

					_, fileChanged := in.changedFilesSet[h.Path]
					lineChanged := fileChanged && isLineChanged(h.Path, h.Line)
					isTest := h.IsTest || isTestSourcePath(h.Path)

					step := ReviewEvidenceRouteStep{
						CallerName:          h.CallerName,
						CallerQualifiedName: callerQual,
						CallerKind:          h.CallerKind,
						CalleeName:          h.CalleeName,
						CalleeQualifiedName: calleeQual,
						Path:                h.Path,
						CallLine:            h.Line,
						EnclosingStartLine:  h.CallerStartLine,
						EnclosingEndLine:    h.CallerEndLine,
						LineChanged:         lineChanged,
						FileChanged:         fileChanged,
						IsTest:              isTest,
					}
					route := make([]ReviewEvidenceRouteStep, 0, len(cur.route)+1)
					route = append(route, step)
					route = append(route, cur.route...)

					rel := classifyEvidenceRelation(se.seed, hop, isTest, fileChanged, lineChanged, calleeQual, h.CalleeName, formerTargets, migratedTargets)
					cand := ReviewEvidenceCandidate{
						Path:                h.Path,
						CallerName:          h.CallerName,
						CallerQualifiedName: callerQual,
						CallerKind:          h.CallerKind,
						CalleeName:          h.CalleeName,
						CalleeQualifiedName: calleeQual,
						CallLine:            h.Line,
						EnclosingStartLine:  h.CallerStartLine,
						EnclosingEndLine:    h.CallerEndLine,
						Relation:            rel,
						IsTest:              isTest,
						FileChanged:         fileChanged,
						LineChanged:         lineChanged,
						Hop:                 hop,
						SeedSymbol:          se.seed.Symbol,
						SeedKind:            se.seed.Kind,
						SeedPath:            se.seed.Path,
						Route:               route,
						AmbiguousMatches:    se.seed.AmbiguousDefs,
					}

					ck := candKey{
						callerQual: strings.ToLower(callerQual),
						path:       h.Path,
						line:       h.Line,
						calleeQual: strings.ToLower(calleeQual),
					}
					if prev, exists := candByKey[ck]; !exists {
						candByKey[ck] = cand
					} else {
						candByKey[ck] = mergeEvidenceCandidate(prev, cand)
					}

					// Expand production non-file callers up to MaxHops.
					if !isTest && h.CallerKind != "file" {
						nk := strings.ToLower(callerQual) + "|" + h.Path
						if _, seenN := visitedNode[nk]; !seenN {
							visitedNode[nk] = struct{}{}
							if hop < opts.maxHops {
								nextFrontier = append(nextFrontier, bfsNode{
									symbol: callerQual,
									path:   h.Path,
									line:   h.Line,
									route:  route,
								})
							} else {
								ev.Truncated = true
								addPartial(ReviewEvidencePartialReason{
									Code:     "hop_limit_reached",
									Symbol:   callerQual,
									Path:     h.Path,
									Message:  fmt.Sprintf("reverse hop limit %d reached at %s (%s:%d)", opts.maxHops, callerQual, h.Path, h.Line),
									FollowUp: fmt.Sprintf(`code_graph(mode="callers", symbol=%q)`, callerQual),
								})
								addFrontier(ReviewEvidenceFrontierEntry{
									Symbol: callerQual,
									Path:   h.Path,
									Line:   h.Line,
									Hop:    hop,
									Reason: "max_hops",
								})
							}
						}
					}
				}
			}
			st.frontier = nextFrontier
		}
		if !anyActive {
			break
		}
	}

	// 3. Sort all candidates deterministically, enrich top window via bounded syntax
	// inspection (call spans + argument expressions), then apply final sort & pagination.
	ranked := make([]ReviewEvidenceCandidate, 0, len(candByKey))
	for _, c := range candByKey {
		ranked = append(ranked, c)
	}
	sortEvidenceCandidates(ranked, in.changedFilesSet)

	// Enrich a fixed, offset-independent prefix via bounded syntax inspection
	// (call spans + argument expressions) so pagination never reorders, repeats,
	// or skips candidates as Offset advances. Any remaining candidates beyond
	// the fixed enrichment cap still receive syntax enrichment on their page
	// without re-sorting the already-ordered list.
	fixedEnrichCap := min(len(ranked), maxEvidencePageSize)
	if fixedEnrichCap > 0 {
		if err := e.enrichEvidenceCandidatesSyntax(ctx, cfg, repoDir, subdirPrefix, headSHA, opts, in.headBlobsByPath, ranked[:fixedEnrichCap], &ev.Work, addPartial); err != nil {
			return nil, err
		}
		sortEvidenceCandidates(ranked[:fixedEnrichCap], in.changedFilesSet)
	}

	ev.TotalCandidates = len(ranked)
	// Compute an offset-independent digest over the full ordered candidate list
	// (after the fixed-prefix enrichment/sort) so pagination tokens stay identical
	// across engine-sliced continuation pages while still detecting any mutation.
	{
		h := sha256.New()
		if err := jsoncodec.NewEncoder(h).Encode(ranked); err == nil {
			ev.OrderedDigest = hex.EncodeToString(h.Sum(nil))
		}
	}
	if opts.offset >= len(ranked) {
		ev.Candidates = nil
		ev.OmittedCount = len(ranked)
	} else {
		end := min(opts.offset+opts.pageSize, len(ranked))
		if end > fixedEnrichCap {
			start := max(opts.offset, fixedEnrichCap)
			if err := e.enrichEvidenceCandidatesSyntax(ctx, cfg, repoDir, subdirPrefix, headSHA, opts, in.headBlobsByPath, ranked[start:end], &ev.Work, addPartial); err != nil {
				return nil, err
			}
		}
		ev.Candidates = ranked[opts.offset:end]
		ev.OmittedCount = len(ranked) - len(ev.Candidates)
	}

	ev.Work.EdgesInspected = budget.edgesInspected
	ev.Work.EdgesRejected = budget.edgesRejected
	ev.Work.EdgesMasked = budget.edgesMasked
	ev.Work.OverlayEdgesScanned = budget.overlayEdgesScanned
	ev.Work.DocsFetched = budget.docsFetched
	ev.Work.DocsDecoded = budget.docsDecoded
	ev.Work.DocBytesDecoded = budget.docBytesDecoded

	// Sort frontier and partial reasons deterministically.
	sort.Slice(ev.Frontier, func(i, j int) bool {
		if ev.Frontier[i].Hop != ev.Frontier[j].Hop {
			return ev.Frontier[i].Hop < ev.Frontier[j].Hop
		}
		if ev.Frontier[i].Path != ev.Frontier[j].Path {
			return ev.Frontier[i].Path < ev.Frontier[j].Path
		}
		if ev.Frontier[i].Line != ev.Frontier[j].Line {
			return ev.Frontier[i].Line < ev.Frontier[j].Line
		}
		return ev.Frontier[i].Symbol < ev.Frontier[j].Symbol
	})
	sort.Slice(ev.PartialReasons, func(i, j int) bool {
		if ev.PartialReasons[i].Code != ev.PartialReasons[j].Code {
			return ev.PartialReasons[i].Code < ev.PartialReasons[j].Code
		}
		if ev.PartialReasons[i].Path != ev.PartialReasons[j].Path {
			return ev.PartialReasons[i].Path < ev.PartialReasons[j].Path
		}
		return ev.PartialReasons[i].Symbol < ev.PartialReasons[j].Symbol
	})

	ev.finalizeStatus()
	return ev, nil
}

func (ev *ReviewEvidence) finalizeStatus() {
	if ev == nil {
		return
	}
	if ev.Work.Backend == "unavailable" {
		ev.Status = ReviewEvidenceStatusUnavailable
		return
	}
	if ev.Truncated || len(ev.PartialReasons) > 0 {
		ev.Status = ReviewEvidenceStatusPartial
		return
	}
	ev.Status = ReviewEvidenceStatusComplete
}

func pickReplacementCallee(removed string, added []string) string {
	if len(added) == 0 {
		return ""
	}
	remBare := strings.ToLower(bareSymbolName(removed))
	best := ""
	bestScore := -1
	for _, a := range added {
		aBare := strings.ToLower(bareSymbolName(a))
		score := 0
		if strings.HasPrefix(aBare, remBare) || strings.HasPrefix(remBare, aBare) {
			score = 3
		} else if strings.Contains(aBare, remBare) || strings.Contains(remBare, aBare) {
			score = 2
		} else if len(added) == 1 {
			score = 1
		}
		if score > bestScore || (score == bestScore && score > 0 && a < best) {
			bestScore = score
			best = a
		}
	}
	return best
}

func routeContainsCaller(route []ReviewEvidenceRouteStep, callerQual, path string, line int) bool {
	for _, st := range route {
		if strings.EqualFold(st.CallerQualifiedName, callerQual) && st.Path == path && st.CallLine == line {
			return true
		}
	}
	return false
}

func classifyEvidenceRelation(
	seed ReviewEvidenceSeed,
	hop int,
	isTest, fileChanged, lineChanged bool,
	calleeQual, calleeName string,
	formerTargets, migratedTargets map[string]struct{},
) string {
	if isTest {
		return "test_caller"
	}
	_, callsFormer := formerTargets[strings.ToLower(calleeQual)]
	if !callsFormer {
		_, callsFormer = formerTargets[strings.ToLower(calleeName)]
	}
	if callsFormer && !lineChanged {
		return "former_target_caller"
	}
	if seed.Kind == "removed_call_target" && !lineChanged {
		return "former_target_caller"
	}
	_, callsMigrated := migratedTargets[strings.ToLower(calleeQual)]
	if !callsMigrated {
		_, callsMigrated = migratedTargets[strings.ToLower(calleeName)]
	}
	if lineChanged && (callsMigrated || seed.Kind == "added_symbol" || seed.Kind == "changed_symbol") {
		return "migrated_caller"
	}
	if fileChanged && !lineChanged {
		return "unchanged_line_in_changed_file"
	}
	if hop == 1 {
		return "direct_caller"
	}
	return "indirect_caller"
}

func relationPriority(rel string) int {
	switch rel {
	case "former_target_caller":
		return 0
	case "unchanged_line_in_changed_file":
		return 1
	case "wrapper_forwarder":
		return 2
	case "migrated_caller":
		return 3
	case "direct_caller":
		return 4
	case "indirect_caller":
		return 5
	case "test_caller":
		return 6
	default:
		return 7
	}
}

func routeKindPriority(rk string) int {
	switch rk {
	case "default_literal":
		return 0
	case "forwarded_expr":
		return 1
	case "wrapper":
		return 2
	case "direct":
		return 3
	default:
		return 4
	}
}

func mergeEvidenceCandidate(prev, cand ReviewEvidenceCandidate) ReviewEvidenceCandidate {
	// Keep higher-priority relation, but preserve the richer/longer wrapper route
	// so a former_target_caller at hop 1 also carries its downstream wrapper chain
	// when discovered via the new/changed target at hop 2..3.
	best := prev
	other := cand
	if relationPriority(cand.Relation) < relationPriority(prev.Relation) {
		best = cand
		other = prev
	}
	if len(other.Route) > len(best.Route) {
		best.Route = other.Route
	}
	if other.AmbiguousMatches > best.AmbiguousMatches {
		best.AmbiguousMatches = other.AmbiguousMatches
	}
	return best
}

func sortEvidenceCandidates(cands []ReviewEvidenceCandidate, changedFiles map[string]struct{}) {
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.IsTest != b.IsTest {
			return !a.IsTest
		}
		aAmbig := a.AmbiguousMatches > 1
		bAmbig := b.AmbiguousMatches > 1
		if aAmbig != bAmbig {
			return !aAmbig
		}
		if len(changedFiles) > 0 {
			_, aSeedChanged := changedFiles[a.SeedPath]
			_, bSeedChanged := changedFiles[b.SeedPath]
			if aSeedChanged != bSeedChanged {
				return aSeedChanged
			}
		}
		ra, rb := relationPriority(a.Relation), relationPriority(b.Relation)
		if ra != rb {
			return ra < rb
		}
		rka, rkb := routeKindPriority(a.RouteKind), routeKindPriority(b.RouteKind)
		if rka != rkb {
			return rka < rkb
		}
		if a.Hop != b.Hop {
			return a.Hop < b.Hop
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.CallLine != b.CallLine {
			return a.CallLine < b.CallLine
		}
		if a.CallerQualifiedName != b.CallerQualifiedName {
			return a.CallerQualifiedName < b.CallerQualifiedName
		}
		if a.CalleeQualifiedName != b.CalleeQualifiedName {
			return a.CalleeQualifiedName < b.CalleeQualifiedName
		}
		return a.SeedSymbol < b.SeedSymbol
	})
}

// --- Bounded exact-blob syntax inspection for call spans & argument expressions ---

type parsedGoFileCache struct {
	src  []byte
	fset *token.FileSet
	file *ast.File
	sf   *token.File
	err  error
}

func (e *Engine) enrichEvidenceCandidatesSyntax(
	ctx context.Context,
	cfg config.Config,
	repoDir, subdirPrefix, headSHA string,
	opts normalizedEvidenceOpts,
	preloadedBlobs map[string][]byte,
	cands []ReviewEvidenceCandidate,
	work *ReviewEvidenceWork,
	addPartial func(ReviewEvidencePartialReason),
) error {
	if len(cands) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Collect unique paths needed for syntax inspection.
	needFetchPaths := make([]string, 0, len(cands))
	seenPath := make(map[string]struct{}, len(cands))
	for i := range cands {
		p := cands[i].Path
		if p == "" {
			continue
		}
		if _, dup := seenPath[p]; dup {
			continue
		}
		seenPath[p] = struct{}{}
		_, lang, include, _ := cfg.ClassifyRepoFile(p)
		if !include {
			addPartial(ReviewEvidencePartialReason{
				Code:    "excluded_source",
				Path:    p,
				Message: fmt.Sprintf("candidate file %s is excluded from indexing", p),
			})
			continue
		}
		if lang != "go" {
			addPartial(ReviewEvidencePartialReason{
				Code:    "unsupported_language",
				Path:    p,
				Message: fmt.Sprintf("syntax argument extraction is not supported for language %q (%s)", lang, p),
			})
			continue
		}
		if _, ok := preloadedBlobs[p]; !ok {
			needFetchPaths = append(needFetchPaths, p)
		}
	}
	sort.Strings(needFetchPaths)

	// Read remaining head blobs with pre-read size checks via git cat-file --batch-check.
	blobs := make(map[string][]byte, len(seenPath))
	skippedSize := make(map[string]string)
	unavailable := make(map[string]string)
	var totalBytes int64

	preloadedPaths := make([]string, 0, len(seenPath))
	for p := range seenPath {
		if _, ok := preloadedBlobs[p]; ok {
			preloadedPaths = append(preloadedPaths, p)
		}
	}
	sort.Strings(preloadedPaths)
	for _, p := range preloadedPaths {
		raw := preloadedBlobs[p]
		if len(raw) > opts.maxParseBytes {
			skippedSize[p] = fmt.Sprintf("file exceeds per-file syntax parse limit (%d > %d bytes)", len(raw), opts.maxParseBytes)
			continue
		}
		if totalBytes+int64(len(raw)) > int64(opts.maxTotalParseBytes) {
			skippedSize[p] = fmt.Sprintf("aggregate syntax parse byte limit (%d bytes) reached", opts.maxTotalParseBytes)
			continue
		}
		totalBytes += int64(len(raw))
		blobs[p] = raw
	}

	if len(needFetchPaths) > 0 && headSHA != "" && repoDir != "" {
		specs := make([]string, len(needFetchPaths))
		specToPath := make(map[string]string, len(needFetchPaths))
		for i, p := range needFetchPaths {
			sp := headSHA + ":" + subdirPrefix + p
			specs[i] = sp
			specToPath[sp] = p
		}
		sizes, err := gitBatchCheckBlobSizesScrubbed(ctx, repoDir, specs)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, p := range needFetchPaths {
				unavailable[p] = err.Error()
			}
		} else {
			var toReadSpecs []string
			for _, sp := range specs {
				p := specToPath[sp]
				sz, ok := sizes[sp]
				if !ok {
					unavailable[p] = "head blob not found"
					continue
				}
				if sz > int64(opts.maxParseBytes) {
					skippedSize[p] = fmt.Sprintf("file exceeds per-file syntax parse limit (%d > %d bytes)", sz, opts.maxParseBytes)
					continue
				}
				if totalBytes+sz > int64(opts.maxTotalParseBytes) {
					skippedSize[p] = fmt.Sprintf("aggregate syntax parse byte limit (%d bytes) reached", opts.maxTotalParseBytes)
					continue
				}
				totalBytes += sz
				toReadSpecs = append(toReadSpecs, sp)
			}
			if len(toReadSpecs) > 0 {
				fetched, rErr := gitBatchReadBlobsByOIDScrubbed(ctx, repoDir, toReadSpecs)
				if rErr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					for _, sp := range toReadSpecs {
						unavailable[specToPath[sp]] = rErr.Error()
					}
				} else {
					for _, sp := range toReadSpecs {
						p := specToPath[sp]
						if raw, ok := fetched[sp]; ok {
							blobs[p] = raw
						} else {
							unavailable[p] = "head blob unreadable"
						}
					}
				}
			}
		}
	}

	parsedCache := make(map[string]*parsedGoFileCache, len(blobs))
	for i := range cands {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := &cands[i]
		p := c.Path
		_, lang, include, _ := cfg.ClassifyRepoFile(p)
		if !include {
			c.SyntaxStatus = "excluded"
			continue
		}
		if lang != "go" {
			c.SyntaxStatus = "unsupported_lang"
			continue
		}
		if reason, ok := skippedSize[p]; ok {
			c.SyntaxStatus = "skipped_size"
			addPartial(ReviewEvidencePartialReason{
				Code:    "parse_byte_limit",
				Path:    p,
				Message: fmt.Sprintf("%s: %s", p, reason),
			})
			continue
		}
		if reason, ok := unavailable[p]; ok {
			c.SyntaxStatus = "blob_unavailable"
			addPartial(ReviewEvidencePartialReason{
				Code:    "blob_unavailable",
				Path:    p,
				Message: fmt.Sprintf("%s: %s", p, reason),
			})
			continue
		}
		raw, ok := blobs[p]
		if !ok {
			c.SyntaxStatus = "blob_unavailable"
			continue
		}
		if isGeneratedGoSource(raw) {
			addPartial(ReviewEvidencePartialReason{
				Code:    "excluded_source",
				Path:    p,
				Message: fmt.Sprintf("candidate file %s contains a generated-code header", p),
			})
		}

		pc, cached := parsedCache[p]
		if !cached {
			fset := token.NewFileSet()
			file, parseErr := parser.ParseFile(fset, p, raw, 0)
			var sf *token.File
			if file != nil {
				sf = fset.File(file.Pos())
			}
			pc = &parsedGoFileCache{src: raw, fset: fset, file: file, sf: sf, err: parseErr}
			parsedCache[p] = pc
			work.FilesParsed++
			work.SourceBytesParsed += int64(len(raw))
		}
		if pc.file == nil || pc.sf == nil {
			c.SyntaxStatus = "parse_error"
			addPartial(ReviewEvidencePartialReason{
				Code:    "parse_error",
				Path:    p,
				Message: fmt.Sprintf("failed to parse Go AST for %s", p),
			})
			continue
		}
		if pc.err != nil {
			addPartial(ReviewEvidencePartialReason{
				Code:    "parse_error",
				Path:    p,
				Message: fmt.Sprintf("partial Go AST parse error in %s: %v", p, pc.err),
			})
		}

		matched, dynamic := extractGoCallArgsForCandidate(pc, c)
		if dynamic {
			addPartial(ReviewEvidencePartialReason{
				Code:    "dynamic_dispatch",
				Path:    p,
				Symbol:  c.CallerQualifiedName,
				Message: fmt.Sprintf("dynamic or indirect call expression encountered at %s:%d", p, c.CallLine),
			})
		}
		if !matched {
			c.SyntaxStatus = "not_found"
			continue
		}
		c.SyntaxStatus = "parsed"
		if len(c.Route) > 0 && c.CallEndLine > 0 {
			c.Route[0].CallEndLine = c.CallEndLine
		}
		// Refine relation & route kind syntactically (no runtime value inference).
		// A boolean literal default (false/true) or a purely zero/nil-literal call
		// classifies as "default_literal"; when forwarded identifiers/selectors are
		// present alongside a trailing nil observer (e.g. f(root, optA, optB, nil)),
		// classify as "forwarded_expr".
		hasBoolLit := false
		hasZeroOrNilLit := false
		hasForwardedExpr := false
		for _, arg := range c.Arguments {
			if arg.IsBoolLit {
				hasBoolLit = true
			}
			if arg.IsNilLit || arg.IsZeroLit {
				hasZeroOrNilLit = true
			}
			if arg.Kind == "ident" || arg.Kind == "selector" {
				hasForwardedExpr = true
			}
		}
		switch {
		case (hasBoolLit || (hasZeroOrNilLit && !hasForwardedExpr)) && len(c.Arguments) > 0:
			c.RouteKind = "default_literal"
			if c.Relation == "migrated_caller" || c.Relation == "direct_caller" {
				// A modified/direct wrapper that passes literal defaults (e.g. false, false)
				// into a newly parameterized helper is a wrapper_forwarder.
				if isWrapperForwarderCandidate(c) {
					c.Relation = "wrapper_forwarder"
				}
			}
		case hasForwardedExpr:
			c.RouteKind = "forwarded_expr"
		case len(c.Route) > 1:
			c.RouteKind = "wrapper"
		default:
			c.RouteKind = "direct"
		}
	}
	return ctx.Err()
}

func isGeneratedGoSource(src []byte) bool {
	head := src
	if len(head) > 512 {
		head = head[:512]
	}
	return bytes.Contains(head, []byte("Code generated")) && bytes.Contains(head, []byte("DO NOT EDIT"))
}

func isWrapperForwarderCandidate(c *ReviewEvidenceCandidate) bool {
	if c == nil || c.IsTest {
		return false
	}
	// If the caller's line was changed and passes literal bool/nil defaults (like false, false)
	// while its enclosing function is small or shares a name prefix with the callee, it is
	// a wrapper forwarder.
	for _, arg := range c.Arguments {
		if arg.IsBoolLit {
			return true
		}
	}
	return false
}

func extractGoCallArgsForCandidate(pc *parsedGoFileCache, c *ReviewEvidenceCandidate) (matched bool, dynamic bool) {
	baseOffset := pc.sf.Base()
	bareCallee := bareSymbolName(c.CalleeName)
	if bareCallee == "" {
		bareCallee = bareSymbolName(c.CalleeQualifiedName)
	}

	sliceExpr := func(start, end token.Pos) string {
		if !start.IsValid() || !end.IsValid() {
			return ""
		}
		s := int(start) - baseOffset
		e := int(end) - baseOffset
		if s < 0 {
			s = 0
		}
		if e > len(pc.src) {
			e = len(pc.src)
		}
		if s >= e {
			return ""
		}
		sub := strings.TrimSpace(string(pc.src[s:e]))
		if len(sub) > maxEvidenceArgExprBytes {
			sub = sub[:maxEvidenceArgExprBytes]
		}
		return sub
	}

	spanOf := func(start, end token.Pos) ReviewEvidenceSpan {
		sp := pc.fset.PositionFor(start, false)
		ep := pc.fset.PositionFor(end, false)
		return ReviewEvidenceSpan{
			Path:      c.Path,
			StartLine: sp.Line,
			EndLine:   ep.Line,
			StartCol:  sp.Column,
			EndCol:    ep.Column,
		}
	}

	var bestCall *ast.CallExpr
	bestExactStart := false
	bestSpanLen := int(^uint(0) >> 1)
	ast.Inspect(pc.file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || call == nil {
			return true
		}
		startPos := pc.fset.PositionFor(call.Pos(), false)
		endPos := pc.fset.PositionFor(call.End(), false)
		if c.CallLine < startPos.Line || c.CallLine > endPos.Line {
			return true
		}
		// Match callee name syntactically.
		funName := extractGoCallExprCalleeName(call.Fun)
		if funName == "" {
			if startPos.Line == c.CallLine {
				dynamic = true
			}
			return true
		}
		if bareCallee != "" && !strings.EqualFold(funName, bareCallee) {
			return true
		}
		exactStart := startPos.Line == c.CallLine
		spanLen := int(call.End() - call.Pos())
		if bestCall == nil || (exactStart && !bestExactStart) || (exactStart == bestExactStart && spanLen < bestSpanLen) {
			bestCall = call
			bestExactStart = exactStart
			bestSpanLen = spanLen
		}
		return true
	})

	if bestCall == nil {
		return false, dynamic
	}

	cs := spanOf(bestCall.Pos(), bestCall.End())
	c.CallSpan = &cs
	c.CallEndLine = cs.EndLine

	if len(bestCall.Args) > 0 {
		args := make([]ReviewEvidenceArgExpr, 0, len(bestCall.Args))
		for idx, arg := range bestCall.Args {
			ae := ReviewEvidenceArgExpr{
				Index:    idx,
				Expr:     sliceExpr(arg.Pos(), arg.End()),
				Location: spanOf(arg.Pos(), arg.End()),
			}
			switch x := arg.(type) {
			case *ast.BasicLit:
				ae.Kind = "literal"
				if x.Value == "0" || x.Value == `""` || x.Value == "``" || x.Value == "0.0" {
					ae.IsZeroLit = true
				}
			case *ast.Ident:
				switch x.Name {
				case "true", "false":
					ae.Kind = "literal"
					ae.IsBoolLit = true
					if x.Name == "false" {
						ae.IsZeroLit = true
					}
				case "nil":
					ae.Kind = "literal"
					ae.IsNilLit = true
					ae.IsZeroLit = true
				case "iota":
					ae.Kind = "literal"
				default:
					ae.Kind = "ident"
				}
			case *ast.SelectorExpr:
				ae.Kind = "selector"
			default:
				ae.Kind = "expr"
			}
			args = append(args, ae)
		}
		c.Arguments = args
	}

	return true, dynamic
}

func extractGoCallExprCalleeName(fun ast.Expr) string {
	switch g := fun.(type) {
	case *ast.IndexExpr:
		fun = g.X
	case *ast.IndexListExpr:
		fun = g.X
	}
	switch e := fun.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		if e.Sel != nil {
			return e.Sel.Name
		}
		return ""
	default:
		return ""
	}
}
