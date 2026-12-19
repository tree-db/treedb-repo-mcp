package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	maxEvidenceRelationsPerQuery  = 64
	maxEvidenceFilesPerPage       = search.MaxFileContextBatch
	maxEvidenceWirePartialReasons = 4
	maxEvidenceWireFrontier       = 4
	evidenceContextBefore         = 2
	evidenceContextAfter          = 2
	evidenceMaxEnclosingLookback  = 12
	evidenceMaxCoalescedWidth     = 48
)

type reviewEvidenceWireArg struct {
	Index     int                        `json:"index"`
	Kind      string                     `json:"kind"`
	Expr      string                     `json:"expr,omitempty"`
	StartCol  int                        `json:"start_col,omitempty"`
	EndCol    int                        `json:"end_col,omitempty"`
	Location  *search.ReviewEvidenceSpan `json:"location,omitempty"`
	IsNilLit  bool                       `json:"is_nil_lit,omitempty"`
	IsBoolLit bool                       `json:"is_bool_lit,omitempty"`
	IsZeroLit bool                       `json:"is_zero_lit,omitempty"`
}

type reviewEvidenceWireRouteStep struct {
	CallerName          string `json:"caller_name"`
	CallerQualifiedName string `json:"caller_qualified_name,omitempty"`
	CallerKind          string `json:"caller_kind,omitempty"`
	CalleeName          string `json:"callee_name"`
	CalleeQualifiedName string `json:"callee_qualified_name,omitempty"`
	Path                string `json:"path"`
	CallLine            int    `json:"call_line"`
	CallEndLine         int    `json:"call_end_line,omitempty"`
	EnclosingStartLine  int    `json:"enclosing_start_line,omitempty"`
	EnclosingEndLine    int    `json:"enclosing_end_line,omitempty"`
	FileChanged         bool   `json:"file_changed,omitempty"`
	LineChanged         bool   `json:"line_changed,omitempty"`
	IsTest              bool   `json:"is_test,omitempty"`
}

type reviewEvidenceRelation struct {
	ID                  int                           `json:"id"`
	FileIndex           int                           `json:"file_index"`
	Path                string                        `json:"path"`
	CallerName          string                        `json:"caller_name"`
	CallerQualifiedName string                        `json:"caller_qualified_name,omitempty"`
	CallerKind          string                        `json:"caller_kind,omitempty"`
	CalleeName          string                        `json:"callee_name"`
	CalleeQualifiedName string                        `json:"callee_qualified_name,omitempty"`
	CallLine            int                           `json:"call_line"`
	CallEndLine         int                           `json:"call_end_line,omitempty"`
	EnclosingStartLine  int                           `json:"enclosing_start_line,omitempty"`
	EnclosingEndLine    int                           `json:"enclosing_end_line,omitempty"`
	EnclosingSignature  string                        `json:"enclosing_signature,omitempty"`
	Relation            string                        `json:"relation"`
	RouteKind           string                        `json:"route_kind,omitempty"`
	Hop                 int                           `json:"hop"`
	SeedSymbol          string                        `json:"seed_symbol"`
	SeedKind            string                        `json:"seed_kind,omitempty"`
	FileChanged         bool                          `json:"file_changed,omitempty"`
	LineChanged         bool                          `json:"line_changed,omitempty"`
	IsTest              bool                          `json:"is_test,omitempty"`
	AmbiguousMatches    int                           `json:"ambiguous_matches,omitempty"`
	Route               []reviewEvidenceWireRouteStep `json:"route,omitempty"`
	CallSpan            *search.ReviewEvidenceSpan    `json:"call_span,omitempty"`
	Arguments           []reviewEvidenceWireArg       `json:"arguments,omitempty"`
}

type reviewEvidenceFile struct {
	Path        string `json:"path"`
	Ref         string `json:"ref"`
	StartLine   int    `json:"start_line,omitempty"`
	EndLine     int    `json:"end_line,omitempty"`
	TotalLines  int    `json:"total_lines,omitempty"`
	Content     string `json:"content,omitempty"`
	Status      string `json:"status"`
	Truncated   bool   `json:"truncated,omitempty"`
	Reason      string `json:"reason,omitempty"`
	RelationIDs []int  `json:"relation_ids"`
}

type reviewEvidencePage struct {
	Repo             string                               `json:"repo,omitempty"`
	View             string                               `json:"view"`
	BaseRef          string                               `json:"base_ref"`
	HeadRef          string                               `json:"head_ref"`
	Snapshot         *search.ReviewSnapshot               `json:"snapshot"`
	EvidenceStatus   search.ReviewEvidenceStatus          `json:"evidence_status"`
	PartialReasons   []search.ReviewEvidencePartialReason `json:"partial_reasons,omitempty"`
	Frontier         []search.ReviewEvidenceFrontierEntry `json:"frontier,omitempty"`
	Work             search.ReviewEvidenceWork            `json:"work"`
	Offset           int                                  `json:"offset"`
	NextOffset       int                                  `json:"next_offset,omitempty"`
	PageToken        string                               `json:"page_token,omitempty"`
	Truncated        bool                                 `json:"truncated,omitempty"`
	TruncationReason string                               `json:"truncation_reason,omitempty"`
	OmittedRelations int                                  `json:"omitted_relations,omitempty"`
	TotalRelations   int                                  `json:"total_relations"`
	Relations        []reviewEvidenceRelation             `json:"relations"`
	Files            []reviewEvidenceFile                 `json:"files"`
}

type exactSourceFetchFn func(ctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error)

func (s *Server) buildReviewEvidencePage(
	ctx context.Context,
	target RepoTarget,
	res search.ReviewContextResponse,
	params reviewContextParams,
) toolCallResult {
	fetchFn := func(fctx context.Context, ref string, reqs []search.FileContextRequest) (search.BatchFileContextResponse, error) {
		return fetchExactSourceBatch(fctx, target.Engine, ref, reqs)
	}
	var hasDocOutline func(string) bool
	if target.Engine != nil {
		hasDocOutline = target.Engine.HasDocOutline
	}
	return packReviewEvidencePage(ctx, res, params, fetchFn, hasDocOutline)
}

type candidateSpan struct {
	coreStart   int
	coreEnd     int
	origCoreEnd int
	coreClipped bool
	winStart    int
	winEnd      int
}

func computeCandidateSpan(c search.ReviewEvidenceCandidate) candidateSpan {
	coreStart := c.CallLine
	coreEnd := max(c.CallLine, c.CallEndLine)
	if c.CallSpan != nil {
		if c.CallSpan.StartLine > 0 && (coreStart == 0 || c.CallSpan.StartLine < coreStart) {
			coreStart = c.CallSpan.StartLine
		}
		if c.CallSpan.EndLine > coreEnd {
			coreEnd = c.CallSpan.EndLine
		}
	}
	for _, arg := range c.Arguments {
		if arg.Location.Path != "" && arg.Location.Path != c.Path {
			continue
		}
		if arg.Location.StartLine > 0 && (coreStart == 0 || arg.Location.StartLine < coreStart) {
			coreStart = arg.Location.StartLine
		}
		if arg.Location.EndLine > coreEnd {
			coreEnd = arg.Location.EndLine
		}
	}
	if coreStart < 1 {
		coreStart = 1
	}
	if coreEnd < coreStart {
		coreEnd = coreStart
	}
	origCoreEnd := coreEnd
	coreClipped := false
	if coreEnd-coreStart > maxSourcePageLineDelta {
		coreEnd = coreStart + maxSourcePageLineDelta
		coreClipped = true
	}

	winStart := max(1, coreStart-evidenceContextBefore)
	winEnd := coreEnd + evidenceContextAfter
	if c.EnclosingStartLine > 0 && c.EnclosingStartLine <= coreStart {
		if coreStart-c.EnclosingStartLine <= evidenceMaxEnclosingLookback {
			winStart = c.EnclosingStartLine
		} else {
			winStart = max(c.EnclosingStartLine, coreStart-evidenceContextBefore)
		}
	}
	if c.EnclosingEndLine > 0 && c.EnclosingEndLine >= coreEnd {
		winEnd = min(c.EnclosingEndLine, coreEnd+evidenceContextAfter)
	}
	if winEnd < winStart {
		winEnd = winStart
	}
	// Preserve the full core span before adding context; only trim leading/trailing
	// context when winEnd-winStart exceeds maxSourcePageLineDelta.
	if winEnd-winStart > maxSourcePageLineDelta {
		avail := maxSourcePageLineDelta - (coreEnd - coreStart)
		if avail <= 0 {
			winStart = coreStart
			winEnd = coreEnd
		} else {
			leadRoom := min(coreStart-winStart, avail/2)
			trailRoom := min(winEnd-coreEnd, avail-leadRoom)
			winStart = coreStart - leadRoom
			winEnd = coreEnd + trailRoom
		}
	}
	return candidateSpan{
		coreStart:   coreStart,
		coreEnd:     coreEnd,
		origCoreEnd: origCoreEnd,
		coreClipped: coreClipped,
		winStart:    winStart,
		winEnd:      winEnd,
	}
}

type evidenceWindow struct {
	path        string
	startLine   int
	endLine     int
	coreStart   int
	coreEnd     int
	relationIDs []int
	firstRank   int
	groupID     int
}

func coalesceEvidenceWindows(
	candidates []search.ReviewEvidenceCandidate,
	spans []candidateSpan,
	start, end int,
	useCore bool,
	groupIDs []int,
) ([]evidenceWindow, []int) {
	n := end - start
	if n <= 0 {
		return nil, nil
	}
	type item struct {
		relIdx    int
		relID     int
		path      string
		startLine int
		endLine   int
		coreStart int
		coreEnd   int
	}
	byPath := make(map[string][]item, n)
	pathOrder := make([]string, 0, n)
	for i := 0; i < n; i++ {
		idx := start + i
		c := candidates[idx]
		sp := spans[idx]
		sLine, eLine := sp.winStart, sp.winEnd
		if useCore {
			sLine, eLine = sp.coreStart, sp.coreEnd
		}
		if _, exists := byPath[c.Path]; !exists {
			pathOrder = append(pathOrder, c.Path)
		}
		byPath[c.Path] = append(byPath[c.Path], item{
			relIdx:    i,
			relID:     idx,
			path:      c.Path,
			startLine: sLine,
			endLine:   eLine,
			coreStart: sp.coreStart,
			coreEnd:   sp.coreEnd,
		})
	}

	mergeGap := 15
	if useCore {
		mergeGap = 1
	}

	var windows []evidenceWindow
	type winMapping struct {
		relIdx int
		winIdx int
	}
	var mappings []winMapping

	for _, path := range pathOrder {
		items := byPath[path]
		sort.Slice(items, func(i, j int) bool {
			if items[i].startLine != items[j].startLine {
				return items[i].startLine < items[j].startLine
			}
			if items[i].endLine != items[j].endLine {
				return items[i].endLine < items[j].endLine
			}
			return items[i].relID < items[j].relID
		})
		for _, it := range items {
			itGroup := -1
			if groupIDs != nil {
				itGroup = groupIDs[it.relIdx]
			}
			merged := false
			if len(windows) > 0 && windows[len(windows)-1].path == path && windows[len(windows)-1].groupID == itGroup {
				prev := &windows[len(windows)-1]
				newEnd := max(prev.endLine, it.endLine)
				withinGap := it.startLine <= prev.endLine+mergeGap
				withinSpan := newEnd-prev.startLine <= maxSourcePageLineDelta
				withinWidth := newEnd-prev.startLine <= evidenceMaxCoalescedWidth
				if withinGap && withinSpan && withinWidth {
					prev.endLine = newEnd
					prev.coreStart = min(prev.coreStart, it.coreStart)
					prev.coreEnd = max(prev.coreEnd, it.coreEnd)
					prev.relationIDs = append(prev.relationIDs, it.relID)
					if it.relID < prev.firstRank {
						prev.firstRank = it.relID
					}
					mappings = append(mappings, winMapping{relIdx: it.relIdx, winIdx: len(windows) - 1})
					merged = true
				}
			}
			if !merged {
				windows = append(windows, evidenceWindow{
					path:        path,
					startLine:   it.startLine,
					endLine:     it.endLine,
					coreStart:   it.coreStart,
					coreEnd:     it.coreEnd,
					relationIDs: []int{it.relID},
					firstRank:   it.relID,
					groupID:     itGroup,
				})
				mappings = append(mappings, winMapping{relIdx: it.relIdx, winIdx: len(windows) - 1})
			}
		}
	}

	// Order windows deterministically by their highest-priority relation rank.
	order := make([]int, len(windows))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		wi, wj := windows[order[i]], windows[order[j]]
		if wi.firstRank != wj.firstRank {
			return wi.firstRank < wj.firstRank
		}
		if wi.path != wj.path {
			return wi.path < wj.path
		}
		return wi.startLine < wj.startLine
	})

	sortedWindows := make([]evidenceWindow, len(windows))
	oldToNew := make([]int, len(windows))
	for newIdx, oldIdx := range order {
		w := windows[oldIdx]
		sort.Ints(w.relationIDs)
		sortedWindows[newIdx] = w
		oldToNew[oldIdx] = newIdx
	}

	relToWin := make([]int, n)
	for _, m := range mappings {
		relToWin[m.relIdx] = oldToNew[m.winIdx]
	}
	return sortedWindows, relToWin
}

type resolvedEvidenceSource struct {
	status     string
	startLine  int
	endLine    int
	totalLines int
	content    string
	reason     string
	deferred   bool
}

func isCanonicalEvidencePath(rawPath string) bool {
	if rawPath == "" || strings.ContainsRune(rawPath, 0) || strings.TrimSpace(rawPath) != rawPath {
		return false
	}
	if filepath.IsAbs(rawPath) || strings.HasPrefix(rawPath, "/") || strings.HasPrefix(rawPath, `\`) || strings.Contains(rawPath, `\`) {
		return false
	}
	norm := filepath.ToSlash(filepath.Clean(rawPath))
	if norm != rawPath || norm == "." || norm == ".." || strings.HasPrefix(norm, "../") || strings.HasPrefix(norm, "/") {
		return false
	}
	return true
}

func sliceVerifiedLines(content string, contentStart, contentEnd, wantStart, wantEnd int) (string, int, int) {
	s := max(contentStart, wantStart)
	e := min(contentEnd, wantEnd)
	if s > e {
		s = min(contentEnd, max(contentStart, wantStart))
		e = s
	}
	lo := 0
	for line := contentStart; line < s; line++ {
		idx := strings.IndexByte(content[lo:], '\n')
		if idx < 0 {
			return "", s, e
		}
		lo += idx + 1
	}
	hi := lo
	for line := s; line < e; line++ {
		idx := strings.IndexByte(content[hi:], '\n')
		if idx < 0 {
			return content[lo:], s, e
		}
		hi += idx + 1
	}
	if idx := strings.IndexByte(content[hi:], '\n'); idx >= 0 {
		hi += idx
	} else {
		hi = len(content)
	}
	return content[lo:hi], s, e
}

func formatGetFileContextHint(repo, path, ref string, startLine, endLine int) string {
	if repo != "" {
		return fmt.Sprintf("get_file_context(repo=%q, path=%q, ref=%q, start_line=%d, end_line=%d)", repo, path, ref, startLine, endLine)
	}
	return fmt.Sprintf("get_file_context(path=%q, ref=%q, start_line=%d, end_line=%d)", path, ref, startLine, endLine)
}

func deletedBaseHint(repo, path, baseSHA string, startLine, endLine int) string {
	return fmt.Sprintf("path deleted at head_ref; retrieve from base_ref with %s", formatGetFileContextHint(repo, path, baseSHA, startLine, endLine))
}

func oversizedLineHint(repo, path, headSHA string, startLine, endLine int) string {
	return fmt.Sprintf("line %d exceeds %d-byte page budget; retrieve directly with %s", startLine, reviewPageLimit, formatGetFileContextHint(repo, path, headSHA, startLine, endLine))
}

func combineTruncationReason(analysisTruncated, lineCapTruncated, byteTruncated bool) (bool, string) {
	switch {
	case analysisTruncated && byteTruncated:
		return true, "analysis_and_byte_budget"
	case analysisTruncated && lineCapTruncated:
		return true, "analysis_and_line_cap"
	case analysisTruncated:
		return true, "analysis_budget"
	case byteTruncated:
		return true, "byte_budget"
	case lineCapTruncated:
		return true, "line_cap"
	default:
		return false, ""
	}
}

func packReviewEvidencePage(
	ctx context.Context,
	r search.ReviewContextResponse,
	p reviewContextParams,
	fetchFn exactSourceFetchFn,
	hasDocOutlineFn func(string) bool,
) toolCallResult {
	if r.Snapshot == nil || r.Snapshot.Drift ||
		!strings.EqualFold(r.Snapshot.VerifiedCommit, p.Ref) ||
		!strings.EqualFold(r.Snapshot.BaseCommit, p.BaseRef) {
		return errToolResult("review_context: snapshot does not match requested commits or drifted")
	}

	ev := r.Evidence
	if ev == nil {
		ev = &search.ReviewEvidence{
			Status: search.ReviewEvidenceStatusUnavailable,
			Work:   search.ReviewEvidenceWork{Backend: "unavailable"},
		}
	}

	baseSHA := r.Snapshot.BaseCommit
	headSHA := r.Snapshot.VerifiedCommit

	deletedPaths := make(map[string]bool)
	livePaths := make(map[string]bool)
	for _, cf := range r.ChangedFiles {
		if cf.Status != "D" && cf.Path != "" {
			livePaths[cf.Path] = true
		}
	}
	var deletedPathList []string
	for _, cf := range r.ChangedFiles {
		if cf.Status == "D" && cf.Path != "" {
			if !deletedPaths[cf.Path] {
				deletedPaths[cf.Path] = true
				deletedPathList = append(deletedPathList, cf.Path)
			}
		} else if cf.Status == "R" && cf.OldPath != "" && !livePaths[cf.OldPath] {
			if !deletedPaths[cf.OldPath] {
				deletedPaths[cf.OldPath] = true
				deletedPathList = append(deletedPathList, cf.OldPath)
			}
		}
	}
	sort.Strings(deletedPathList)

	candidates := ev.Candidates
	// Support both full-slice responses (e.g. unit tests with Offset=0 and full Candidates)
	// and engine-sliced continuation pages (Offset > 0 where ev.Candidates starts at p.Offset).
	baseOffset := 0
	if ev.Offset > 0 {
		baseOffset = ev.Offset
	}
	totalCandidates := ev.TotalCandidates
	if totalCandidates < baseOffset+len(candidates) {
		totalCandidates = baseOffset + len(candidates)
	}
	localStart := p.Offset - baseOffset
	if p.Offset < 0 || localStart < 0 || (localStart >= len(candidates) && p.Offset != 0) {
		return errToolResult("review_context: offset outside view, restart at zero")
	}

	// Compute stateless SHA-256 continuation token bound to query, refs,
	// snapshot, and full ordered evidence (offset-independent, excluding volatile timings
	// and page-local syntax enrichment diagnostics).
	// When the engine populated ev.OrderedDigest, use that offset-independent digest;
	// otherwise (e.g. direct unit-test fixture with full Candidates slice), hash candidates directly.
	token := p.PageToken
	normParams := p
	normParams.Offset, normParams.PageToken = 0, ""
	h := sha256.New()
	orderedDigest := ev.OrderedDigest
	var fallbackCandidates []search.ReviewEvidenceCandidate
	if orderedDigest == "" {
		fallbackCandidates = candidates
	}
	if err := jsoncodec.NewEncoder(h).Encode(struct {
		Query           reviewContextParams
		Snapshot        search.ReviewSnapshot
		TotalCandidates int
		Truncated       bool
		Frontier        []search.ReviewEvidenceFrontierEntry
		OrderedDigest   string
		Candidates      []search.ReviewEvidenceCandidate
		DeletedPaths    []string
	}{normParams, *r.Snapshot, totalCandidates, ev.Truncated, ev.Frontier, orderedDigest, fallbackCandidates, deletedPathList}); err != nil {
		return errToolResult("review_context: cannot fingerprint evidence result")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if p.Offset > 0 && digest != token {
		return errToolResult("review_context: result or query changed, restart at zero")
	}

	analysisTruncated := ev.Truncated
	partialReasons := ev.PartialReasons
	if len(partialReasons) > maxEvidenceWirePartialReasons {
		partialReasons = partialReasons[:maxEvidenceWirePartialReasons]
	}
	frontier := ev.Frontier
	if len(frontier) > maxEvidenceWireFrontier {
		frontier = frontier[:maxEvidenceWireFrontier]
	}

	fitEmptyOrMetadata := func(page reviewEvidencePage) toolCallResult {
		res := jsonToolResult(page)
		if res.IsError || len(res.Content[0].Text) <= reviewPageLimit {
			return res
		}
		// Gracefully trim frontier then partial_reasons if metadata alone overflows 16 KiB.
		if len(page.Frontier) > 0 {
			for len(page.Frontier) > 0 {
				page.Frontier = page.Frontier[:len(page.Frontier)/2]
				page.Truncated, page.TruncationReason = combineTruncationReason(analysisTruncated, false, true)
				res = jsonToolResult(page)
				if !res.IsError && len(res.Content[0].Text) <= reviewPageLimit {
					return res
				}
			}
		}
		if len(page.PartialReasons) > 1 {
			for len(page.PartialReasons) > 1 {
				page.PartialReasons = page.PartialReasons[:len(page.PartialReasons)/2]
				page.Truncated, page.TruncationReason = combineTruncationReason(analysisTruncated, false, true)
				res = jsonToolResult(page)
				if !res.IsError && len(res.Content[0].Text) <= reviewPageLimit {
					return res
				}
			}
		}
		return errToolResult("review_context: evidence metadata exceeds 16384-byte page budget; use a narrower lookup")
	}

	total := len(candidates)
	start := localStart
	if total == 0 {
		trunc, truncReason := combineTruncationReason(analysisTruncated, false, false)
		return fitEmptyOrMetadata(reviewEvidencePage{
			Repo:             r.Repo,
			View:             "evidence",
			BaseRef:          baseSHA,
			HeadRef:          headSHA,
			Snapshot:         r.Snapshot,
			EvidenceStatus:   ev.Status,
			PartialReasons:   partialReasons,
			Frontier:         frontier,
			Work:             ev.Work,
			Offset:           p.Offset,
			Truncated:        trunc,
			TruncationReason: truncReason,
			OmittedRelations: max(0, totalCandidates),
			TotalRelations:   totalCandidates,
			Relations:        []reviewEvidenceRelation{},
			Files:            []reviewEvidenceFile{},
		})
	}

	spans := make([]candidateSpan, total)
	for i, c := range candidates {
		spans[i] = computeCandidateSpan(c)
	}

	// Cap selected source items at maxEvidenceFilesPerPage (16) per fetch.
	maxEnd := start + 1
	fullWindows, fullRelToWin := coalesceEvidenceWindows(candidates, spans, start, maxEnd, false, nil)
	for candEnd := start + 2; candEnd <= total; candEnd++ {
		w, r2w := coalesceEvidenceWindows(candidates, spans, start, candEnd, false, nil)
		if len(w) > maxEvidenceFilesPerPage {
			break
		}
		maxEnd = candEnd
		fullWindows = w
		fullRelToWin = r2w
	}

	// Fetch exact source blobs ONCE for the coalesced fullWindows via the
	// canonical source_page / source_range exact blob path.
	resolved := make([]resolvedEvidenceSource, len(fullWindows))
	fetchReqs := make([]search.FileContextRequest, 0, len(fullWindows))
	fetchWinIndices := make([]int, 0, len(fullWindows))

	for i, w := range fullWindows {
		if deletedPaths[w.path] {
			resolved[i] = resolvedEvidenceSource{
				status:    "deleted",
				startLine: w.coreStart,
				endLine:   w.coreEnd,
				reason:    deletedBaseHint(r.Repo, w.path, baseSHA, w.coreStart, w.coreEnd),
			}
			continue
		}
		if !isCanonicalEvidencePath(w.path) {
			resolved[i] = resolvedEvidenceSource{
				status:    "unavailable",
				startLine: w.coreStart,
				endLine:   w.coreEnd,
				reason:    "exact source requires a canonical repository-relative path",
			}
			continue
		}
		if isSourcePageDocExt(w.path) || (hasDocOutlineFn != nil && hasDocOutlineFn(w.path)) {
			resolved[i] = resolvedEvidenceSource{
				status:    "unavailable",
				startLine: w.coreStart,
				endLine:   w.coreEnd,
				reason:    "path is a document corpus file; use get_file_context document mode",
			}
			continue
		}
		fetchReqs = append(fetchReqs, search.FileContextRequest{
			Path:        w.path,
			StartLine:   w.startLine,
			EndLine:     w.startLine + min(w.endLine-w.startLine, maxSourcePageLineDelta),
			ExactSource: true,
		})
		fetchWinIndices = append(fetchWinIndices, i)
	}

	if len(fetchReqs) > 0 {
		if fetchFn == nil {
			return errToolResult("review_context: exact source reader is unavailable")
		}
		batch, err := fetchFn(ctx, headSHA, fetchReqs)
		if err != nil {
			return errToolResult("review_context: exact source fetch failed: " + err.Error())
		}
		for j, item := range batch.Files {
			winIdx := fetchWinIndices[j]
			req := fetchReqs[j]
			w := fullWindows[winIdx]
			if item.Path != req.Path {
				resolved[winIdx] = resolvedEvidenceSource{
					status:    "unavailable",
					startLine: w.coreStart,
					endLine:   w.coreEnd,
					reason:    "exact source returned a mismatched path",
				}
				continue
			}
			if item.SourceDeferred {
				resolved[winIdx] = resolvedEvidenceSource{
					status:    "unavailable",
					startLine: w.coreStart,
					endLine:   w.coreEnd,
					reason:    item.Error,
					deferred:  true,
				}
				continue
			}
			if item.Status == "indexed" && item.Error == "" {
				if !verifyExactSourceItem(req, item) {
					resolved[winIdx] = resolvedEvidenceSource{
						status:    "unavailable",
						startLine: w.coreStart,
						endLine:   w.coreEnd,
						reason:    "could not verify complete source lines from commit blob",
					}
					continue
				}
				resolved[winIdx] = resolvedEvidenceSource{
					status:     "indexed",
					startLine:  item.StartLine,
					endLine:    item.EndLine,
					totalLines: item.TotalLines,
					content:    item.Content,
				}
				continue
			}
			st := item.Status
			if st == "" || st == "indexed" {
				st = "unavailable"
			}
			reason := item.Error
			if reason == "" {
				reason = "exact source unavailable at head_ref"
			}
			if st == "not_found" {
				reason = reason + "; if deleted in this diff, retrieve from base_ref with " +
					formatGetFileContextHint(r.Repo, w.path, baseSHA, w.coreStart, w.coreEnd)
			}
			resolved[winIdx] = resolvedEvidenceSource{
				status:    st,
				startLine: w.coreStart,
				endLine:   w.coreEnd,
				reason:    reason,
			}
		}
	}

	// If per-batch blob budget deferred a later window, stop the page before the
	// first relation referencing that deferred window so next_offset resumes cleanly.
	for relOffset := 0; relOffset < maxEnd-start; relOffset++ {
		if resolved[fullRelToWin[relOffset]].deferred {
			if relOffset > 0 {
				maxEnd = start + relOffset
			}
			break
		}
	}

	type sigKey struct {
		path string
		line int
	}
	sigCache := make(map[sigKey]string)
	sigBudgetRemaining := maxEvidenceFilesPerPage

	buildPage := func(end int, useCore bool) (reviewEvidencePage, []int) {
		wins, r2w := coalesceEvidenceWindows(candidates, spans, start, end, useCore, fullRelToWin)
		files := make([]reviewEvidenceFile, len(wins))
		origCoreEnds := make([]int, len(wins))
		anyFileClipped := false
		for i, w := range wins {
			srcIdx := fullRelToWin[w.relationIDs[0]-start]
			src := resolved[srcIdx]
			maxOrigEnd := 0
			for _, relID := range w.relationIDs {
				if spans[relID].origCoreEnd > maxOrigEnd {
					maxOrigEnd = spans[relID].origCoreEnd
				}
			}
			origCoreEnds[i] = maxOrigEnd
			if src.status == "indexed" {
				sliced, sLine, eLine := sliceVerifiedLines(src.content, src.startLine, src.endLine, w.startLine, w.endLine)
				clipped := false
				clipReason := ""
				for _, relID := range w.relationIDs {
					sp := spans[relID]
					if sp.coreClipped || (sp.origCoreEnd > eLine && eLine < src.totalLines) {
						clipped = true
						anyFileClipped = true
						nextStart := eLine + 1
						clipReason = fmt.Sprintf("call span exceeds %d-line source cap (through line %d); retrieve remaining lines with %s", maxSourcePageLineDelta+1, sp.origCoreEnd, formatGetFileContextHint(r.Repo, w.path, headSHA, nextStart, sp.origCoreEnd))
						break
					}
				}
				files[i] = reviewEvidenceFile{
					Path:        w.path,
					Ref:         headSHA,
					StartLine:   sLine,
					EndLine:     eLine,
					TotalLines:  src.totalLines,
					Content:     sliced,
					Status:      "indexed",
					Truncated:   clipped,
					Reason:      clipReason,
					RelationIDs: w.relationIDs,
				}
			} else {
				files[i] = reviewEvidenceFile{
					Path:        w.path,
					Ref:         headSHA,
					StartLine:   src.startLine,
					EndLine:     src.endLine,
					Status:      src.status,
					Reason:      src.reason,
					RelationIDs: w.relationIDs,
				}
			}
		}

		rels := make([]reviewEvidenceRelation, end-start)
		for i := 0; i < end-start; i++ {
			c := candidates[start+i]
			callerQual := c.CallerQualifiedName
			if callerQual == c.CallerName {
				callerQual = ""
			}
			calleeQual := c.CalleeQualifiedName
			if calleeQual == c.CalleeName {
				calleeQual = ""
			}
			callEndLine := c.CallEndLine
			if callEndLine == c.CallLine {
				callEndLine = 0
			}
			var enclosingStart, enclosingEnd int
			var wireRoute []reviewEvidenceWireRouteStep
			if len(c.Route) > 1 || (len(c.Route) == 1 && (c.Route[0].CallerName != c.CallerName || c.Route[0].CalleeName != c.CalleeName || c.Route[0].Path != c.Path || c.Route[0].CallLine != c.CallLine)) {
				wireRoute = make([]reviewEvidenceWireRouteStep, len(c.Route))
				for ri, rs := range c.Route {
					rCallerQual := rs.CallerQualifiedName
					if rCallerQual == rs.CallerName {
						rCallerQual = ""
					}
					rCalleeQual := rs.CalleeQualifiedName
					if rCalleeQual == rs.CalleeName {
						rCalleeQual = ""
					}
					rCallEnd := rs.CallEndLine
					if rCallEnd == rs.CallLine {
						rCallEnd = 0
					}
					wireRoute[ri] = reviewEvidenceWireRouteStep{
						CallerName:          rs.CallerName,
						CallerQualifiedName: rCallerQual,
						CallerKind:          rs.CallerKind,
						CalleeName:          rs.CalleeName,
						CalleeQualifiedName: rCalleeQual,
						Path:                rs.Path,
						CallLine:            rs.CallLine,
						CallEndLine:         rCallEnd,
						EnclosingStartLine:  rs.EnclosingStartLine,
						EnclosingEndLine:    rs.EnclosingEndLine,
						FileChanged:         rs.FileChanged,
						LineChanged:         rs.LineChanged,
						IsTest:              rs.IsTest,
					}
				}
			} else if len(c.Route) == 1 {
				enclosingStart = c.Route[0].EnclosingStartLine
				enclosingEnd = c.Route[0].EnclosingEndLine
			}
			if enclosingStart == 0 && len(wireRoute) == 0 {
				enclosingStart = c.EnclosingStartLine
				enclosingEnd = c.EnclosingEndLine
			}
			var wireArgs []reviewEvidenceWireArg
			if len(c.Arguments) > 0 {
				wireArgs = make([]reviewEvidenceWireArg, len(c.Arguments))
				for ai, arg := range c.Arguments {
					var loc *search.ReviewEvidenceSpan
					var startCol, endCol int
					sameLine := (arg.Location.Path == "" || arg.Location.Path == c.Path) &&
						arg.Location.StartLine == c.CallLine &&
						(arg.Location.EndLine == 0 || arg.Location.EndLine == c.CallLine)
					if sameLine {
						startCol = arg.Location.StartCol
						endCol = arg.Location.EndCol
					} else if arg.Location.Path != "" || arg.Location.StartLine > 0 {
						locCopy := arg.Location
						loc = &locCopy
					}
					wireArgs[ai] = reviewEvidenceWireArg{
						Index:     arg.Index,
						Kind:      arg.Kind,
						Expr:      arg.Expr,
						StartCol:  startCol,
						EndCol:    endCol,
						Location:  loc,
						IsNilLit:  arg.IsNilLit,
						IsBoolLit: arg.IsBoolLit,
						IsZeroLit: arg.IsZeroLit,
					}
				}
			}
			rels[i] = reviewEvidenceRelation{
				ID:                  baseOffset + start + i,
				FileIndex:           r2w[i],
				Path:                c.Path,
				CallerName:          c.CallerName,
				CallerQualifiedName: callerQual,
				CallerKind:          c.CallerKind,
				CalleeName:          c.CalleeName,
				CalleeQualifiedName: calleeQual,
				CallLine:            c.CallLine,
				CallEndLine:         callEndLine,
				EnclosingStartLine:  enclosingStart,
				EnclosingEndLine:    enclosingEnd,
				Relation:            c.Relation,
				RouteKind:           c.RouteKind,
				Hop:                 c.Hop,
				SeedSymbol:          c.SeedSymbol,
				SeedKind:            c.SeedKind,
				FileChanged:         c.FileChanged,
				LineChanged:         c.LineChanged,
				IsTest:              c.IsTest,
				AmbiguousMatches:    c.AmbiguousMatches,
				Route:               wireRoute,
				CallSpan:            c.CallSpan,
				Arguments:           wireArgs,
			}
		}

		// Fetch enclosing function signature lines when EnclosingStartLine falls
		// outside the relation's fetched source window (cached across layout retries
		// and bounded to maxEvidenceFilesPerPage).
		if fetchFn != nil {
			var sigReqs []search.FileContextRequest
			sigQueued := make(map[sigKey]struct{})
			for i := range rels {
				fi := rels[i].FileIndex
				encLine := candidates[start+i].EnclosingStartLine
				if encLine <= 0 && len(candidates[start+i].Route) > 0 {
					encLine = candidates[start+i].Route[0].EnclosingStartLine
				}
				if encLine <= 0 || fi < 0 || fi >= len(files) || files[fi].Status != "indexed" {
					continue
				}
				if encLine >= files[fi].StartLine && encLine <= files[fi].EndLine {
					continue
				}
				sk := sigKey{path: rels[i].Path, line: encLine}
				if _, cached := sigCache[sk]; cached {
					continue
				}
				// Reuse line from already-resolved contextual source window if available.
				if srcIdx := fullRelToWin[i]; srcIdx >= 0 && srcIdx < len(resolved) {
					rsrc := resolved[srcIdx]
					if rsrc.status == "indexed" && encLine >= rsrc.startLine && encLine <= rsrc.endLine {
						lineTxt, _, _ := sliceVerifiedLines(rsrc.content, rsrc.startLine, rsrc.endLine, encLine, encLine)
						sigLine := strings.TrimSpace(strings.SplitN(lineTxt, "\n", 2)[0])
						if len(sigLine) > 200 {
							cut := 200
							for cut > 0 && !utf8.RuneStart(sigLine[cut]) {
								cut--
							}
							sigLine = sigLine[:cut]
						}
						sigCache[sk] = sigLine
						continue
					}
				}
				if _, dup := sigQueued[sk]; dup {
					continue
				}
				if len(sigReqs) >= sigBudgetRemaining {
					break
				}
				sigQueued[sk] = struct{}{}
				sigReqs = append(sigReqs, search.FileContextRequest{
					Path:        sk.path,
					StartLine:   sk.line,
					EndLine:     sk.line,
					ExactSource: true,
				})
			}
			if len(sigReqs) > 0 {
				sigBudgetRemaining -= len(sigReqs)
				for _, req := range sigReqs {
					sigCache[sigKey{path: req.Path, line: req.StartLine}] = ""
				}
				if sigBatch, sigErr := fetchFn(ctx, headSHA, sigReqs); sigErr == nil && sigBatch.Snapshot != nil &&
					strings.EqualFold(strings.TrimSpace(sigBatch.Snapshot.VerifiedCommit), headSHA) &&
					(sigBatch.Snapshot.Drift == nil || !*sigBatch.Snapshot.Drift) {
					for idx, item := range sigBatch.Files {
						if idx >= len(sigReqs) || item.Status != "indexed" || item.Content == "" {
							continue
						}
						if item.StartLine != sigReqs[idx].StartLine || item.EndLine != sigReqs[idx].EndLine {
							continue
						}
						sigLine := strings.TrimSpace(strings.SplitN(item.Content, "\n", 2)[0])
						if len(sigLine) > 200 {
							cut := 200
							for cut > 0 && !utf8.RuneStart(sigLine[cut]) {
								cut--
							}
							sigLine = sigLine[:cut]
						}
						if sigLine != "" {
							sigCache[sigKey{path: sigReqs[idx].Path, line: sigReqs[idx].StartLine}] = sigLine
						}
					}
				}
			}
			for i := range rels {
				encLine := candidates[start+i].EnclosingStartLine
				if encLine <= 0 && len(candidates[start+i].Route) > 0 {
					encLine = candidates[start+i].Route[0].EnclosingStartLine
				}
				if sig := sigCache[sigKey{path: rels[i].Path, line: encLine}]; sig != "" {
					rels[i].EnclosingSignature = sig
				}
			}
		}

		// Re-map file relation_ids to global candidate IDs when baseOffset > 0.
		if baseOffset > 0 {
			for fi := range files {
				gids := make([]int, len(files[fi].RelationIDs))
				for k, id := range files[fi].RelationIDs {
					gids[k] = baseOffset + id
				}
				files[fi].RelationIDs = gids
			}
		}

		globalEnd := baseOffset + end
		trunc, truncReason := combineTruncationReason(analysisTruncated, anyFileClipped, false)
		omitted := totalCandidates - len(rels)
		if omitted < 0 {
			omitted = 0
		}
		page := reviewEvidencePage{
			Repo:             r.Repo,
			View:             "evidence",
			BaseRef:          baseSHA,
			HeadRef:          headSHA,
			Snapshot:         r.Snapshot,
			EvidenceStatus:   ev.Status,
			PartialReasons:   partialReasons,
			Frontier:         frontier,
			Work:             ev.Work,
			Offset:           baseOffset + start,
			Truncated:        trunc,
			TruncationReason: truncReason,
			OmittedRelations: omitted,
			TotalRelations:   totalCandidates,
			Relations:        rels,
			Files:            files,
		}
		if globalEnd < totalCandidates {
			page.NextOffset = globalEnd
			page.PageToken = digest
		}
		return page, origCoreEnds
	}

	render := func(end int, useCore bool) (toolCallResult, int) {
		pg, _ := buildPage(end, useCore)
		res := jsonToolResult(pg)
		if res.IsError || len(res.Content) == 0 {
			return res, reviewPageLimit + 1
		}
		return res, len(res.Content[0].Text)
	}

	// Pass 1: try the full candidate batch with context windows.
	fullRes, fullLen := render(maxEnd, false)
	if fullRes.IsError || fullLen <= reviewPageLimit {
		return fullRes
	}

	// Pass 2: scan candidate prefixes in descending order (bounded by maxEnd <= start+64)
	// because coalesced window bridging or dropping the terminal cursor can make a larger
	// prefix smaller than a smaller prefix. Prioritize coverage diversity before window width.
	searchBest := func(useCore bool) (int, toolCallResult) {
		for end := maxEnd; end >= start+1; end-- {
			res, n := render(end, useCore)
			if res.IsError {
				return -1, res
			}
			if n <= reviewPageLimit {
				return end, res
			}
		}
		return 0, toolCallResult{}
	}

	bestFullEnd, bestFullRes := searchBest(false)
	if bestFullEnd < 0 {
		return bestFullRes
	}
	bestCoreEnd, bestCoreRes := searchBest(true)
	if bestCoreEnd < 0 {
		return bestCoreRes
	}
	if bestFullEnd > 0 && bestFullEnd >= bestCoreEnd {
		return bestFullRes
	}
	if bestCoreEnd > 0 {
		return bestCoreRes
	}

	// Pass 3: even a single relation's core span exceeded 16,384 bytes.
	// First try trimming optional frontier/partial_reasons metadata while keeping
	// the verified core excerpt intact before truncating lines or marking oversized.
	page, origCoreEnds := buildPage(start+1, true)
	if res := fitEmptyOrMetadata(page); !res.IsError {
		return res
	}
	if len(page.Files) == 1 && page.Files[0].Status == "indexed" {
		f := page.Files[0]
		hintEnd := f.EndLine
		if len(origCoreEnds) > 0 && origCoreEnds[0] > hintEnd {
			hintEnd = origCoreEnds[0]
		}
		if f.EndLine > f.StartLine {
			ends := make([]int, 0, min(maxSourcePageLineDelta, f.EndLine-f.StartLine))
			limit := min(reviewPageLimit, len(f.Content))
			for pos := 0; pos < limit; pos++ {
				if f.Content[pos] == '\n' {
					ends = append(ends, pos)
				}
			}
			var bestTrim toolCallResult
			for lo, hi := 1, len(ends); lo <= hi; {
				n := lo + (hi-lo)/2
				trimmed := f
				trimmed.EndLine = f.StartLine + (n - 1)
				trimmed.Content = f.Content[:ends[n-1]]
				trimmed.Truncated = true
				trimmed.Reason = fmt.Sprintf("excerpt truncated to fit %d-byte page budget; retrieve remaining lines with %s", reviewPageLimit, formatGetFileContextHint(r.Repo, f.Path, headSHA, trimmed.EndLine+1, hintEnd))
				pCopy := page
				pCopy.Files = []reviewEvidenceFile{trimmed}
				pCopy.Truncated, pCopy.TruncationReason = combineTruncationReason(analysisTruncated, false, true)
				cand := jsonToolResult(pCopy)
				if cand.IsError {
					return cand
				}
				if len(cand.Content[0].Text) <= reviewPageLimit {
					bestTrim = cand
					lo = n + 1
				} else {
					hi = n - 1
				}
			}
			if len(bestTrim.Content) > 0 {
				return bestTrim
			}
		}

		// Single line cannot fit in 16,384 bytes: never emit a success range.
		oversized := reviewEvidenceFile{
			Path:        f.Path,
			Ref:         headSHA,
			StartLine:   f.StartLine,
			EndLine:     f.EndLine,
			TotalLines:  f.TotalLines,
			Status:      "oversized",
			Truncated:   true,
			Reason:      oversizedLineHint(r.Repo, f.Path, headSHA, f.StartLine, hintEnd),
			RelationIDs: f.RelationIDs,
		}
		page.Files = []reviewEvidenceFile{oversized}
		page.Truncated, page.TruncationReason = combineTruncationReason(analysisTruncated, false, true)
		return fitEmptyOrMetadata(page)
	}

	return fitEmptyOrMetadata(page)
}
