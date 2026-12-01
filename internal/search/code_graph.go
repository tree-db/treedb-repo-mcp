package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"
)

// CodeGraphOptions configures Engine.CodeGraph / the code_graph MCP tool.
type CodeGraphOptions struct {
	Symbol       string `json:"symbol"`                  // target symbol name or qualified name (e.g. "SearchSymbols" or "Engine.SearchSymbols")
	Target       string `json:"target,omitempty"`        // destination symbol for mode="call_path"
	Path         string `json:"path,omitempty"`          // optional file path filter/disambiguator
	Ref          string `json:"ref,omitempty"`           // optional git commit SHA/ref for commit-exact fail-closed traversal
	Mode         string `json:"mode,omitempty"`          // summary (default) | callers | callees | blast_radius | impact | call_path
	Depth        int    `json:"depth,omitempty"`         // blast_radius: 1..3 (default 2); call_path: 1..6 (default 5)
	IncludeBody  bool   `json:"include_body,omitempty"`  // attach target symbol source body
	IncludeTests *bool  `json:"include_tests,omitempty"` // default true; set false to hide test-file callers
	TopK         int    `json:"top_k,omitempty"`         // max callers/callees/impact nodes (default 25, max 100)
}

// CodeGraphEdgeHit represents one AST call site in the call graph.
type CodeGraphEdgeHit struct {
	CallerName          string `json:"caller_name"`
	CallerQualifiedName string `json:"caller_qualified_name"`
	CallerKind          string `json:"caller_kind"`
	CallerStartLine     int    `json:"caller_start_line,omitempty"`
	CallerEndLine       int    `json:"caller_end_line,omitempty"`
	CalleeName          string `json:"callee_name"`
	CalleeQualifiedName string `json:"callee_qualified_name"`
	Kind                string `json:"kind"`
	Lang                string `json:"lang,omitempty"`
	Path                string `json:"path"`
	Line                int    `json:"line"`
	Snippet             string `json:"snippet,omitempty"`
	IsTest              bool   `json:"is_test,omitempty"`
	Hop                 int    `json:"hop,omitempty"`
	TargetDefPath       string `json:"target_def_path,omitempty"`
	TargetDefLine       int    `json:"target_def_line,omitempty"`
}

// ImpactSummary summarizes the blast radius of changing a symbol.
type ImpactSummary struct {
	Depth                  int      `json:"depth"`
	TotalImpactedSymbols   int      `json:"total_impacted_symbols"`
	TotalImpactedCallSites int      `json:"total_impacted_call_sites"`
	ImpactedFiles          []string `json:"impacted_files"`
	ImpactedTestFiles      []string `json:"impacted_test_files,omitempty"`
	ExportedEntrypoints    []string `json:"exported_entrypoints,omitempty"`
	Truncated              bool     `json:"truncated,omitempty"`
}

// CallPathStep is one directed hop along a shortest call path from Symbol -> Target.
type CallPathStep struct {
	Hop     int    `json:"hop"`
	From    string `json:"from"`
	To      string `json:"to"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Snippet string `json:"snippet,omitempty"`
}

// CodeGraphResponse is returned by Engine.CodeGraph.
type CodeGraphResponse struct {
	Repo        string             `json:"repo,omitempty"`
	Symbol      string             `json:"symbol"`
	Target      string             `json:"target,omitempty"`
	Mode        string             `json:"mode"`
	ElapsedMs   float64            `json:"elapsed_ms"`
	Snapshot    *SnapshotInfo      `json:"snapshot,omitempty"`
	Definitions []SymbolHit        `json:"definitions,omitempty"`
	Callers     []CodeGraphEdgeHit `json:"callers,omitempty"`
	Callees     []CodeGraphEdgeHit `json:"callees,omitempty"`
	BlastRadius []CodeGraphEdgeHit `json:"blast_radius,omitempty"`
	Impact      *ImpactSummary     `json:"impact,omitempty"`
	CallPath    []CallPathStep     `json:"call_path,omitempty"`
	PathFound   *bool              `json:"path_found,omitempty"`
	Notes       []string           `json:"notes,omitempty"`
}

type storedEdgeDoc struct {
	ID                  string `json:"id"`
	CallerName          string `json:"caller_name"`
	CallerLower         string `json:"caller_lower"`
	CallerQualifiedName string `json:"caller_qualified_name"`
	CallerKind          string `json:"caller_kind"`
	CallerStartLine     int    `json:"caller_start_line"`
	CallerEndLine       int    `json:"caller_end_line"`
	CalleeName          string `json:"callee_name"`
	CalleeLower         string `json:"callee_lower"`
	CalleeQualifiedName string `json:"callee_qualified_name"`
	Kind                string `json:"kind"`
	Lang                string `json:"lang"`
	Path                string `json:"path"`
	TopDir              string `json:"top_dir"`
	Line                int    `json:"line"`
	Snippet             string `json:"snippet"`
}

const (
	edgeFetchBatchSize     = 256
	defaultCodeGraphTopK   = 25
	maxCodeGraphTopK       = 100
	maxBlastRadiusDepth    = 3
	maxBlastRadiusFrontier = 40
	maxCallPathDepth       = 6
	maxCallPathVisited     = 500
)

func normalizeCodeGraphTopK(k int) int {
	if k <= 0 {
		return defaultCodeGraphTopK
	}
	if k > maxCodeGraphTopK {
		return maxCodeGraphTopK
	}
	return k
}

func isTestSourcePath(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasPrefix(base, "test_") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") {
		return true
	}
	norm := "/" + strings.ToLower(filepath.ToSlash(p)) + "/"
	return strings.Contains(norm, "/test/") || strings.Contains(norm, "/tests/") || strings.Contains(norm, "/__tests__/")
}

func bareSymbolName(sym string) string {
	sym = strings.TrimSpace(sym)
	for _, sep := range []string{"::", "."} {
		if idx := strings.LastIndex(sym, sep); idx >= 0 && idx+len(sep) < len(sym) {
			return sym[idx+len(sep):]
		}
	}
	return sym
}

func forEachEdgeDoc(ctx context.Context, col *collections.Collection, ids [][]byte, fn func(storedEdgeDoc)) error {
	if len(ids) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	view, err := col.OpenCollectionReadView()
	if err != nil {
		return err
	}
	defer view.Close()
	fetchOpts := excludeEmbeddingFetchOpts(ctx)
	for start := 0; start < len(ids); start += edgeFetchBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+edgeFetchBatchSize, len(ids))
		resp, err := view.FetchDocumentsByID(ids[start:end], fetchOpts)
		if err != nil {
			return err
		}
		for _, r := range resp.Results {
			if !r.Found || len(r.Document) == 0 {
				continue
			}
			var doc storedEdgeDoc
			if json.Unmarshal(r.Document, &doc) != nil {
				continue
			}
			if doc.ID == "" {
				doc.ID = string(r.ID)
			}
			fn(doc)
		}
	}
	return nil
}

// CodeGraph traverses the AST call graph for a symbol, supporting callers,
// callees, multi-hop blast_radius/impact, shortest call_path, and one-shot
// summary modes with optional commit-pinned fail-closed ref overlays.
func (e *Engine) CodeGraph(ctx context.Context, opts CodeGraphOptions) (CodeGraphResponse, error) {
	start := time.Now()
	sym := strings.TrimSpace(opts.Symbol)
	if sym == "" {
		return CodeGraphResponse{}, errors.New("symbol is required")
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "summary"
	}
	switch mode {
	case "summary", "callers", "callees", "blast_radius", "impact", "call_path":
	default:
		return CodeGraphResponse{}, fmt.Errorf("unsupported mode %q (want summary, callers, callees, blast_radius, impact, or call_path)", opts.Mode)
	}
	if mode == "impact" {
		mode = "blast_radius"
	}
	target := strings.TrimSpace(opts.Target)
	if mode == "call_path" && target == "" {
		return CodeGraphResponse{}, errors.New("target is required for mode=call_path")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CodeGraphResponse{}, err
	}

	if strings.TrimSpace(opts.Ref) != "" {
		for attempt := 0; attempt < 2; attempt++ {
			ov, ovErr := e.resolveCommitOverlay(ctx, opts.Ref)
			if ovErr != nil {
				return CodeGraphResponse{}, ovErr
			}
			res, err := e.codeGraphWithOverlay(ctx, opts, sym, target, mode, ov, start)
			if err != nil {
				return CodeGraphResponse{}, err
			}
			if !e.verifyOverlayBaseStable(ov) {
				if attempt == 0 {
					continue
				}
				return CodeGraphResponse{}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
			}
			res.Snapshot = ov.stampSnapshot(res.Snapshot)
			res.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
			return res, nil
		}
	}
	return e.codeGraphWithOverlay(ctx, opts, sym, target, mode, nil, start)
}

func (e *Engine) codeGraphWithOverlay(
	ctx context.Context,
	opts CodeGraphOptions,
	sym, target, mode string,
	ov *commitOverlay,
	start time.Time,
) (CodeGraphResponse, error) {
	includeTests := true
	if opts.IncludeTests != nil {
		includeTests = *opts.IncludeTests
	}
	topK := normalizeCodeGraphTopK(opts.TopK)
	pathFilter := filepath.ToSlash(strings.TrimSpace(opts.Path))

	resp := CodeGraphResponse{
		Symbol:   sym,
		Target:   target,
		Mode:     mode,
		Snapshot: e.currentSnapshot(),
	}

	if e == nil || e.store == nil {
		return resp, errors.New("store is unavailable")
	}
	if e.store.RepoEdges == nil && (ov == nil || ov.isFastPath()) {
		resp.Notes = append(resp.Notes, "repo_edges collection unavailable (legacy read-only store); re-sync repo to build AST call graph")
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	var masked map[string]struct{}
	if ov != nil && !ov.isFastPath() {
		masked = ov.MaskedPaths
	}

	// Fetch target symbol definitions for summary / blast_radius / callees disambiguation.
	if mode == "summary" || mode == "blast_radius" || opts.IncludeBody {
		defOpts := SymbolOptions{
			Name:        sym,
			Ref:         opts.Ref,
			DefsOnly:    true,
			IncludeBody: opts.IncludeBody,
			TopK:        5,
		}
		if symRes, err := e.SearchSymbols(ctx, defOpts); err == nil && len(symRes.Hits) > 0 {
			for _, h := range symRes.Hits {
				if pathFilter != "" && h.Path != pathFilter && !strings.HasSuffix(h.Path, "/"+pathFilter) {
					continue
				}
				resp.Definitions = append(resp.Definitions, h)
			}
			if len(resp.Definitions) == 0 {
				resp.Definitions = symRes.Hits[:min(3, len(symRes.Hits))]
			}
		}
	}

	switch mode {
	case "callers":
		callers, err := e.lookupCallers(ctx, sym, includeTests, masked, ov)
		if err != nil {
			return resp, err
		}
		if len(callers) > topK {
			callers = callers[:topK]
		}
		resp.Callers = callers

	case "callees":
		callees, err := e.lookupCallees(ctx, sym, pathFilter, masked, ov)
		if err != nil {
			return resp, err
		}
		if len(callees) > topK {
			callees = callees[:topK]
		}
		e.attachCalleeDefs(ctx, callees, opts.Ref)
		resp.Callees = callees

	case "blast_radius":
		depth := opts.Depth
		if depth <= 0 {
			depth = 2
		}
		if depth > maxBlastRadiusDepth {
			depth = maxBlastRadiusDepth
		}
		nodes, summary, err := e.computeBlastRadius(ctx, sym, depth, topK, includeTests, masked, ov)
		if err != nil {
			return resp, err
		}
		resp.BlastRadius = nodes
		resp.Impact = summary

	case "call_path":
		depth := opts.Depth
		if depth <= 0 {
			depth = 5
		}
		if depth > maxCallPathDepth {
			depth = maxCallPathDepth
		}
		steps, found, err := e.computeCallPath(ctx, sym, target, pathFilter, depth, masked, ov)
		if err != nil {
			return resp, err
		}
		resp.CallPath = steps
		resp.PathFound = &found

	case "summary":
		callers, err := e.lookupCallers(ctx, sym, includeTests, masked, ov)
		if err != nil {
			return resp, err
		}
		callees, err := e.lookupCallees(ctx, sym, pathFilter, masked, ov)
		if err != nil {
			return resp, err
		}
		summaryTop := min(topK, 15)
		if len(callers) > summaryTop {
			callers = callers[:summaryTop]
		}
		if len(callees) > summaryTop {
			callees = callees[:summaryTop]
		}
		e.attachCalleeDefs(ctx, callees, opts.Ref)
		resp.Callers = callers
		resp.Callees = callees

		depth := opts.Depth
		if depth <= 0 {
			depth = 2
		}
		if depth > maxBlastRadiusDepth {
			depth = maxBlastRadiusDepth
		}
		_, impact, err := e.computeBlastRadius(ctx, sym, depth, topK, includeTests, masked, ov)
		if err == nil {
			resp.Impact = impact
		}
	}

	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

func (e *Engine) queryEdgesByIndex(ctx context.Context, exactIdx, lowerIdx, key string, masked map[string]struct{}) ([]storedEdgeDoc, error) {
	if e.store == nil || e.store.RepoEdges == nil {
		return nil, nil
	}
	bare := bareSymbolName(key)
	lower := strings.ToLower(bare)
	idSet := make(map[string]struct{}, 32)
	var ids [][]byte
	addIDs := func(raw [][]byte) {
		for _, id := range raw {
			s := string(id)
			if _, ok := idSet[s]; ok {
				continue
			}
			idSet[s] = struct{}{}
			ids = append(ids, id)
		}
	}
	if raw, err := e.store.RepoEdges.FindByIndex(exactIdx, bare); err == nil {
		addIDs(raw)
	}
	if lower != bare {
		if raw, err := e.store.RepoEdges.FindByIndex(exactIdx, lower); err == nil {
			addIDs(raw)
		}
		if raw, err := e.store.RepoEdges.FindByIndex(lowerIdx, lower); err == nil {
			addIDs(raw)
		}
	} else {
		if raw, err := e.store.RepoEdges.FindByIndex(lowerIdx, lower); err == nil {
			addIDs(raw)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	out := make([]storedEdgeDoc, 0, len(ids))
	err := forEachEdgeDoc(ctx, e.store.RepoEdges, ids, func(doc storedEdgeDoc) {
		if len(masked) > 0 {
			if _, skip := masked[doc.Path]; skip {
				return
			}
		}
		out = append(out, doc)
	})
	return out, err
}

func (e *Engine) lookupCallers(ctx context.Context, sym string, includeTests bool, masked map[string]struct{}, ov *commitOverlay) ([]CodeGraphEdgeHit, error) {
	bare := bareSymbolName(sym)
	lowerSym := strings.ToLower(sym)
	lowerBare := strings.ToLower(bare)
	isQualified := strings.ContainsAny(sym, ".:")

	docs, err := e.queryEdgesByIndex(ctx, "callee_name", "callee_lower", sym, masked)
	if err != nil {
		return nil, err
	}
	if ov != nil && !ov.isFastPath() {
		for _, f := range ov.Files {
			if f == nil || f.Status != "indexed" {
				continue
			}
			for _, ed := range f.Edges {
				if strings.EqualFold(ed.CalleeName, bare) || strings.EqualFold(ed.CalleeQualifiedName, sym) {
					docs = append(docs, ed)
				}
			}
		}
	}

	type dedupKey struct {
		callerQual string
		path       string
		line       int
	}
	seen := make(map[dedupKey]struct{}, len(docs))
	out := make([]CodeGraphEdgeHit, 0, len(docs))
	for _, d := range docs {
		if d.Kind != "calls" {
			continue
		}
		if !strings.EqualFold(d.CalleeName, bare) && !strings.EqualFold(d.CalleeQualifiedName, sym) {
			continue
		}
		if isQualified {
			// When caller asked for a qualified symbol (e.g. Store.Close), keep exact
			// qualified match or bare-name calls (e.g. obj.Close() where receiver type wasn't known).
			qLow := strings.ToLower(d.CalleeQualifiedName)
			if qLow != lowerSym && strings.ToLower(d.CalleeName) != lowerBare {
				continue
			}
		}
		isTest := isTestSourcePath(d.Path)
		if !includeTests && isTest {
			continue
		}
		dk := dedupKey{callerQual: d.CallerQualifiedName, path: d.Path, line: d.Line}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}
		out = append(out, CodeGraphEdgeHit{
			CallerName:          d.CallerName,
			CallerQualifiedName: d.CallerQualifiedName,
			CallerKind:          d.CallerKind,
			CallerStartLine:     d.CallerStartLine,
			CallerEndLine:       d.CallerEndLine,
			CalleeName:          d.CalleeName,
			CalleeQualifiedName: d.CalleeQualifiedName,
			Kind:                d.Kind,
			Lang:                d.Lang,
			Path:                d.Path,
			Line:                d.Line,
			Snippet:             d.Snippet,
			IsTest:              isTest,
			Hop:                 1,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		// Non-test callers before test callers; exact qualified match before bare match.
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
		return out[i].Line < out[j].Line
	})
	return out, nil
}

func (e *Engine) lookupCallees(ctx context.Context, sym, pathFilter string, masked map[string]struct{}, ov *commitOverlay) ([]CodeGraphEdgeHit, error) {
	bare := bareSymbolName(sym)
	isQualified := strings.ContainsAny(sym, ".:")

	docs, err := e.queryEdgesByIndex(ctx, "caller_name", "caller_lower", sym, masked)
	if err != nil {
		return nil, err
	}
	if ov != nil && !ov.isFastPath() {
		for _, f := range ov.Files {
			if f == nil || f.Status != "indexed" {
				continue
			}
			for _, ed := range f.Edges {
				if strings.EqualFold(ed.CallerName, bare) || strings.EqualFold(ed.CallerQualifiedName, sym) {
					docs = append(docs, ed)
				}
			}
		}
	}

	type dedupKey struct {
		calleeQual string
		path       string
		line       int
	}
	seen := make(map[dedupKey]struct{}, len(docs))
	out := make([]CodeGraphEdgeHit, 0, len(docs))
	for _, d := range docs {
		if d.Kind != "calls" {
			continue
		}
		if isQualified && !strings.EqualFold(d.CallerQualifiedName, sym) {
			continue
		}
		if !isQualified && !strings.EqualFold(d.CallerName, bare) {
			continue
		}
		if pathFilter != "" && d.Path != pathFilter && !strings.HasSuffix(d.Path, "/"+pathFilter) {
			continue
		}
		dk := dedupKey{calleeQual: d.CalleeQualifiedName, path: d.Path, line: d.Line}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}
		out = append(out, CodeGraphEdgeHit{
			CallerName:          d.CallerName,
			CallerQualifiedName: d.CallerQualifiedName,
			CallerKind:          d.CallerKind,
			CallerStartLine:     d.CallerStartLine,
			CallerEndLine:       d.CallerEndLine,
			CalleeName:          d.CalleeName,
			CalleeQualifiedName: d.CalleeQualifiedName,
			Kind:                d.Kind,
			Lang:                d.Lang,
			Path:                d.Path,
			Line:                d.Line,
			Snippet:             d.Snippet,
			IsTest:              isTestSourcePath(d.Path),
			Hop:                 1,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Line < out[j].Line
	})
	return out, nil
}

func (e *Engine) attachCalleeDefs(ctx context.Context, callees []CodeGraphEdgeHit, ref string) {
	if len(callees) == 0 || e.store == nil || e.store.RepoSymbols == nil {
		return
	}
	cache := make(map[string]SymbolHit, len(callees))
	for i := range callees {
		key := callees[i].CalleeQualifiedName
		if key == "" {
			key = callees[i].CalleeName
		}
		if hit, ok := cache[key]; ok {
			if hit.Path != "" {
				callees[i].TargetDefPath = hit.Path
				callees[i].TargetDefLine = hit.StartLine
			}
			continue
		}
		res, err := e.SearchSymbols(ctx, SymbolOptions{
			Name:     callees[i].CalleeName,
			Ref:      ref,
			DefsOnly: true,
			TopK:     1,
		})
		if err == nil && len(res.Hits) > 0 && strings.EqualFold(res.Hits[0].Name, callees[i].CalleeName) {
			cache[key] = res.Hits[0]
			callees[i].TargetDefPath = res.Hits[0].Path
			callees[i].TargetDefLine = res.Hits[0].StartLine
		} else {
			cache[key] = SymbolHit{}
		}
	}
}

func (e *Engine) computeBlastRadius(
	ctx context.Context,
	sym string,
	maxDepth, topK int,
	includeTests bool,
	masked map[string]struct{},
	ov *commitOverlay,
) ([]CodeGraphEdgeHit, *ImpactSummary, error) {
	visitedSym := map[string]struct{}{
		strings.ToLower(sym):                 {},
		strings.ToLower(bareSymbolName(sym)): {},
	}
	frontier := []string{sym}
	var allHits []CodeGraphEdgeHit
	impactedFiles := make(map[string]struct{})
	impactedTests := make(map[string]struct{})
	exportedEntry := make(map[string]struct{})
	impactedSyms := make(map[string]struct{})
	truncated := false

	for hop := 1; hop <= maxDepth && len(frontier) > 0; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var nextFrontier []string
		for _, cur := range frontier {
			callers, err := e.lookupCallers(ctx, cur, includeTests, masked, ov)
			if err != nil {
				return nil, nil, err
			}
			for _, c := range callers {
				c.Hop = hop
				if len(allHits) < topK {
					allHits = append(allHits, c)
				} else {
					truncated = true
				}
				impactedSyms[c.CallerQualifiedName+"@"+c.Path] = struct{}{}
				if c.IsTest {
					impactedTests[c.Path] = struct{}{}
				} else {
					impactedFiles[c.Path] = struct{}{}
					if len(c.CallerName) > 0 && c.CallerName[0] >= 'A' && c.CallerName[0] <= 'Z' {
						exportedEntry[c.CallerQualifiedName] = struct{}{}
					}
				}
				nextKey := strings.ToLower(c.CallerQualifiedName)
				if _, seen := visitedSym[nextKey]; !seen && c.CallerKind != "file" && !c.IsTest {
					visitedSym[nextKey] = struct{}{}
					if len(nextFrontier) < maxBlastRadiusFrontier {
						nextFrontier = append(nextFrontier, c.CallerQualifiedName)
					} else {
						truncated = true
					}
				}
			}
		}
		frontier = nextFrontier
	}

	files := sortedKeys(impactedFiles)
	tests := sortedKeys(impactedTests)
	entry := sortedKeys(exportedEntry)
	if len(entry) > 25 {
		entry = entry[:25]
	}

	return allHits, &ImpactSummary{
		Depth:                  maxDepth,
		TotalImpactedSymbols:   len(impactedSyms),
		TotalImpactedCallSites: len(allHits),
		ImpactedFiles:          files,
		ImpactedTestFiles:      tests,
		ExportedEntrypoints:    entry,
		Truncated:              truncated,
	}, nil
}

func (e *Engine) computeCallPath(
	ctx context.Context,
	fromSym, toSym, pathFilter string,
	maxDepth int,
	masked map[string]struct{},
	ov *commitOverlay,
) ([]CallPathStep, bool, error) {
	targetBare := strings.ToLower(bareSymbolName(toSym))
	targetLower := strings.ToLower(toSym)
	matchesTarget := func(h CodeGraphEdgeHit) bool {
		return strings.EqualFold(h.CalleeQualifiedName, toSym) ||
			strings.ToLower(h.CalleeName) == targetBare ||
			strings.ToLower(h.CalleeQualifiedName) == targetLower
	}

	type queueItem struct {
		sym   string
		steps []CallPathStep
	}
	visited := map[string]struct{}{
		strings.ToLower(fromSym): {},
	}
	queue := []queueItem{{sym: fromSym}}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		cur := queue[0]
		queue = queue[1:]
		if len(cur.steps) >= maxDepth {
			continue
		}
		pf := ""
		if len(cur.steps) == 0 {
			pf = pathFilter
		}
		callees, err := e.lookupCallees(ctx, cur.sym, pf, masked, ov)
		if err != nil {
			return nil, false, err
		}
		for _, c := range callees {
			step := CallPathStep{
				Hop:     len(cur.steps) + 1,
				From:    c.CallerQualifiedName,
				To:      c.CalleeQualifiedName,
				Path:    c.Path,
				Line:    c.Line,
				Snippet: c.Snippet,
			}
			nextSteps := make([]CallPathStep, len(cur.steps)+1)
			copy(nextSteps, cur.steps)
			nextSteps[len(cur.steps)] = step
			if matchesTarget(c) {
				return nextSteps, true, nil
			}
			nextKey := strings.ToLower(c.CalleeQualifiedName)
			if _, seen := visited[nextKey]; seen {
				continue
			}
			if len(visited) >= maxCallPathVisited {
				continue
			}
			visited[nextKey] = struct{}{}
			queue = append(queue, queueItem{
				sym:   c.CalleeQualifiedName,
				steps: nextSteps,
			})
		}
	}
	return nil, false, nil
}

func sortedKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
