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

	"github.com/snissn/treedb-repo-mcp/internal/store"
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

type storedCallerEdgesDoc struct {
	CallerName          string                     `json:"cn"`
	CallerLower         string                     `json:"cl"`
	CallerQualifiedName string                     `json:"cq"`
	CallerKind          string                     `json:"ck"`
	CallerStartLine     int                        `json:"cs"`
	CallerEndLine       int                        `json:"ce"`
	Lang                string                     `json:"lg"`
	Path                string                     `json:"p"`
	TopDir              string                     `json:"td"`
	ChunkParent         string                     `json:"chunk_parent"`
	Callees             []string                   `json:"callees"`
	CallsRaw            map[string]json.RawMessage `json:"m"`

	decoded map[string][]storedPackedCall
}

func (d *storedCallerEdgesDoc) callsForCallee(lower string) []storedPackedCall {
	if d == nil {
		return nil
	}
	if d.decoded != nil {
		if calls, ok := d.decoded[lower]; ok {
			return calls
		}
	}
	raw, ok := d.CallsRaw[lower]
	if !ok || len(raw) == 0 {
		return nil
	}
	var calls []storedPackedCall
	if json.Unmarshal(raw, &calls) != nil {
		return nil
	}
	if d.decoded == nil {
		d.decoded = make(map[string][]storedPackedCall, 2)
	}
	d.decoded[lower] = calls
	return calls
}

func decodeParentID(enc string) string {
	if !strings.ContainsRune(enc, '%') {
		return enc
	}
	var b strings.Builder
	b.Grow(len(enc))
	for i := 0; i < len(enc); i++ {
		if enc[i] == '%' && i+2 < len(enc) {
			if enc[i+1] == '2' && enc[i+2] == '3' {
				b.WriteByte('#')
				i += 2
				continue
			}
			if enc[i+1] == '2' && enc[i+2] == '5' {
				b.WriteByte('%')
				i += 2
				continue
			}
		}
		b.WriteByte(enc[i])
	}
	return b.String()
}

type storedPackedCall struct {
	CalleeName          string `json:"n"`
	CalleeQualifiedName string `json:"q"`
	Line                int    `json:"l"`
	Snippet             string `json:"s"`
}

type edgeQueryCtx struct {
	view       *collections.CollectionReadView
	nativeView *store.NativeGraphView
	packedV2   bool
	masked     map[string]struct{}
	maskedIDs  map[string]struct{}
	ov         *commitOverlay
	docCache   map[string]*storedCallerEdgesDoc
}

func isPackedEdgesV2(col *collections.Collection) bool {
	if col == nil {
		return false
	}
	hasCallees, hasCallerLower, hasChunkParent := false, false, false
	for _, idx := range col.Meta().Indexes {
		switch idx.Name {
		case "callees":
			hasCallees = true
		case "caller_lower":
			if idx.Field == "cl" {
				hasCallerLower = true
			}
		case "chunk_parent":
			hasChunkParent = true
		}
	}
	return hasCallees && hasCallerLower && hasChunkParent
}

func matchesPathFilter(path, pathFilter string) bool {
	if pathFilter == "" {
		return true
	}
	return path == pathFilter || strings.HasSuffix(path, "/"+pathFilter)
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
	return store.IsTestSourcePath(p)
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

func forEachEdgeDocWithView(ctx context.Context, view *collections.CollectionReadView, ids [][]byte, fn func(storedEdgeDoc)) error {
	if len(ids) == 0 || view == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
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
	if rec, ok, err := e.store.GetSyncState("repo"); err == nil && ok && rec.EdgesBackfillPending {
		resp.Notes = append(resp.Notes, "repo_edges schema upgraded to v2; run full SyncRepo to backfill AST call graph")
	}

	var masked map[string]struct{}
	if ov != nil && !ov.isFastPath() {
		masked = ov.MaskedPaths
	}

	eqc := &edgeQueryCtx{
		masked: masked,
		ov:     ov,
	}
	if len(masked) > 0 {
		maskedIDs := make(map[string]struct{}, len(masked))
		for p := range masked {
			maskedIDs[store.EncodeParentID(p)] = struct{}{}
		}
		eqc.maskedIDs = maskedIDs
	}
	if e.store != nil {
		if nv, nvErr := e.store.AcquireNativeGraphSnapshot(); nvErr == nil && nv != nil {
			if nv.HasNativeData() {
				eqc.nativeView = nv
				defer func() { _ = nv.Close() }()
			} else {
				_ = nv.Close()
			}
		}
	}
	if eqc.nativeView == nil && e.store != nil && e.store.RepoEdges != nil {
		eqc.packedV2 = isPackedEdgesV2(e.store.RepoEdges)
		if eqc.packedV2 {
			eqc.docCache = make(map[string]*storedCallerEdgesDoc, 64)
		}
		view, viewErr := e.store.RepoEdges.OpenCollectionReadView()
		if viewErr != nil {
			return resp, viewErr
		}
		defer view.Close()
		eqc.view = view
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
				if !matchesPathFilter(h.Path, pathFilter) {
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
		callers, err := e.lookupCallers(ctx, sym, includeTests, topK, eqc)
		if err != nil {
			return resp, err
		}
		if len(callers) > topK {
			callers = callers[:topK]
		}
		resp.Callers = callers

	case "callees":
		callees, err := e.lookupCallees(ctx, sym, pathFilter, eqc)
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
		nodes, summary, err := e.computeBlastRadius(ctx, sym, depth, topK, includeTests, eqc)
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
		steps, found, err := e.computeCallPath(ctx, sym, target, pathFilter, depth, eqc)
		if err != nil {
			return resp, err
		}
		resp.CallPath = steps
		resp.PathFound = &found

	case "summary":
		summaryTop := min(topK, 15)
		callers, err := e.lookupCallers(ctx, sym, includeTests, summaryTop, eqc)
		if err != nil {
			return resp, err
		}
		callees, err := e.lookupCallees(ctx, sym, pathFilter, eqc)
		if err != nil {
			return resp, err
		}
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
		_, impact, err := e.computeBlastRadius(ctx, sym, depth, topK, includeTests, eqc)
		if err == nil {
			resp.Impact = impact
		}
	}

	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

func (e *Engine) fetchPackedCallerDocs(ctx context.Context, eqc *edgeQueryCtx, ids [][]byte) ([]*storedCallerEdgesDoc, error) {
	if len(ids) == 0 || eqc == nil || eqc.view == nil {
		return nil, nil
	}
	if eqc.docCache == nil {
		eqc.docCache = make(map[string]*storedCallerEdgesDoc, len(ids))
	}
	orderedIDs := make([]string, len(ids))
	var missingIDs [][]byte
	for i, id := range ids {
		s := string(id)
		orderedIDs[i] = s
		if _, cached := eqc.docCache[s]; !cached {
			missingIDs = append(missingIDs, id)
		}
	}
	if len(missingIDs) > 0 {
		if ctx == nil {
			ctx = context.Background()
		}
		fetchOpts := excludeEmbeddingFetchOpts(ctx)
		for start := 0; start < len(missingIDs); start += edgeFetchBatchSize {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+edgeFetchBatchSize, len(missingIDs))
			resp, err := eqc.view.FetchDocumentsByID(missingIDs[start:end], fetchOpts)
			if err != nil {
				return nil, err
			}
			for _, r := range resp.Results {
				docID := string(r.ID)
				if !r.Found || len(r.Document) == 0 {
					eqc.docCache[docID] = nil
					continue
				}
				var callerDoc storedCallerEdgesDoc
				if json.Unmarshal(r.Document, &callerDoc) != nil {
					eqc.docCache[docID] = nil
					continue
				}
				eqc.docCache[docID] = &callerDoc
			}
		}
	}
	out := make([]*storedCallerEdgesDoc, 0, len(orderedIDs))
	for _, docID := range orderedIDs {
		if doc := eqc.docCache[docID]; doc != nil {
			out = append(out, doc)
		}
	}
	return out, nil
}

func appendPackedCallerEdgeDocs(out []storedEdgeDoc, callerDocs []*storedCallerEdgesDoc, masked map[string]struct{}, matchCallee bool, lower, bare, key string) []storedEdgeDoc {
	for _, callerDoc := range callerDocs {
		if callerDoc == nil {
			continue
		}
		if len(masked) > 0 {
			if _, skip := masked[callerDoc.Path]; skip {
				continue
			}
		}
		callerQual := callerDoc.CallerQualifiedName
		if callerQual == "" {
			callerQual = callerDoc.CallerName
		}
		if matchCallee {
			for _, call := range callerDoc.callsForCallee(lower) {
				calleeQual := call.CalleeQualifiedName
				if calleeQual == "" {
					calleeQual = call.CalleeName
				}
				if !strings.EqualFold(call.CalleeName, bare) && !strings.EqualFold(calleeQual, key) {
					continue
				}
				out = append(out, storedEdgeDoc{
					CallerName:          callerDoc.CallerName,
					CallerQualifiedName: callerQual,
					CallerKind:          callerDoc.CallerKind,
					CallerStartLine:     callerDoc.CallerStartLine,
					CallerEndLine:       callerDoc.CallerEndLine,
					CalleeName:          call.CalleeName,
					CalleeQualifiedName: calleeQual,
					Kind:                "calls",
					Lang:                callerDoc.Lang,
					Path:                callerDoc.Path,
					TopDir:              callerDoc.TopDir,
					Line:                call.Line,
					Snippet:             call.Snippet,
				})
			}
			continue
		}
		if !strings.EqualFold(callerDoc.CallerName, bare) && !strings.EqualFold(callerQual, key) {
			continue
		}
		calleeKeys := callerDoc.Callees
		if len(calleeKeys) == 0 && len(callerDoc.CallsRaw) > 0 {
			calleeKeys = make([]string, 0, len(callerDoc.CallsRaw))
			for k := range callerDoc.CallsRaw {
				calleeKeys = append(calleeKeys, k)
			}
			sort.Strings(calleeKeys)
		}
		for _, calleeKey := range calleeKeys {
			for _, call := range callerDoc.callsForCallee(calleeKey) {
				calleeQual := call.CalleeQualifiedName
				if calleeQual == "" {
					calleeQual = call.CalleeName
				}
				out = append(out, storedEdgeDoc{
					CallerName:          callerDoc.CallerName,
					CallerQualifiedName: callerQual,
					CallerKind:          callerDoc.CallerKind,
					CallerStartLine:     callerDoc.CallerStartLine,
					CallerEndLine:       callerDoc.CallerEndLine,
					CalleeName:          call.CalleeName,
					CalleeQualifiedName: calleeQual,
					Kind:                "calls",
					Lang:                callerDoc.Lang,
					Path:                callerDoc.Path,
					TopDir:              callerDoc.TopDir,
					Line:                call.Line,
					Snippet:             call.Snippet,
				})
			}
		}
	}
	return out
}

func (e *Engine) queryEdgesByIndex(ctx context.Context, eqc *edgeQueryCtx, v2Idx, exactIdx, lowerIdx, key string) ([]storedEdgeDoc, error) {
	if e.store == nil || e.store.RepoEdges == nil || eqc == nil || eqc.view == nil {
		return nil, nil
	}
	bare := bareSymbolName(key)
	lower := strings.ToLower(bare)

	if eqc.packedV2 {
		rawIDs, err := e.store.RepoEdges.FindByIndex(v2Idx, lower)
		if err != nil || len(rawIDs) == 0 {
			return nil, nil
		}
		idSet := make(map[string]struct{}, len(rawIDs))
		ids := make([][]byte, 0, len(rawIDs))
		for _, id := range rawIDs {
			s := string(id)
			if len(eqc.maskedIDs) > 0 {
				parent := s
				if idx := strings.IndexByte(s, '#'); idx >= 0 {
					parent = s[:idx]
				}
				if _, skip := eqc.maskedIDs[parent]; skip {
					continue
				}
			}
			if _, ok := idSet[s]; ok {
				continue
			}
			idSet[s] = struct{}{}
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			return nil, nil
		}
		callerDocs, err := e.fetchPackedCallerDocs(ctx, eqc, ids)
		if err != nil {
			return nil, err
		}
		out := make([]storedEdgeDoc, 0, len(callerDocs))
		return appendPackedCallerEdgeDocs(out, callerDocs, eqc.masked, v2Idx == "callees", lower, bare, key), nil
	}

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
	err := forEachEdgeDocWithView(ctx, eqc.view, ids, func(doc storedEdgeDoc) {
		if len(eqc.masked) > 0 {
			if _, skip := eqc.masked[doc.Path]; skip {
				return
			}
		}
		out = append(out, doc)
	})
	return out, err
}

func (e *Engine) lookupCallers(ctx context.Context, sym string, includeTests bool, maxResults int, eqc *edgeQueryCtx) ([]CodeGraphEdgeHit, error) {
	bare := bareSymbolName(sym)
	lowerSym := strings.ToLower(sym)
	lowerBare := strings.ToLower(bare)
	isQualified := strings.ContainsAny(sym, ".:")

	type dedupKey struct {
		callerQual string
		path       string
		line       int
	}
	seen := make(map[dedupKey]struct{}, 32)
	var out []CodeGraphEdgeHit
	appendFiltered := func(docs []storedEdgeDoc) {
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
	}

	var ovNonTest, ovTest []storedEdgeDoc
	if eqc != nil && eqc.ov != nil && !eqc.ov.isFastPath() {
		for _, f := range eqc.ov.Files {
			if f == nil || f.Status != "indexed" {
				continue
			}
			for _, ed := range f.Edges {
				if strings.EqualFold(ed.CalleeName, bare) || strings.EqualFold(ed.CalleeQualifiedName, sym) {
					if isTestSourcePath(ed.Path) {
						ovTest = append(ovTest, ed)
					} else {
						ovNonTest = append(ovNonTest, ed)
					}
				}
			}
		}
	}

	if eqc != nil && eqc.nativeView != nil {
		appendNativeEdge := func(ed store.NativeCodeGraphEdge) bool {
			if ctx.Err() != nil {
				return false
			}
			if !strings.EqualFold(ed.CalleeName, bare) && !strings.EqualFold(ed.CalleeQualifiedName, sym) {
				return true
			}
			if isQualified {
				qLow := strings.ToLower(ed.CalleeQualifiedName)
				if qLow != lowerSym && strings.ToLower(ed.CalleeName) != lowerBare {
					return true
				}
			}
			if !includeTests && ed.IsTest {
				return true
			}
			dk := dedupKey{callerQual: ed.CallerQualifiedName, path: ed.Path, line: ed.Line}
			if _, dup := seen[dk]; dup {
				return true
			}
			seen[dk] = struct{}{}
			out = append(out, CodeGraphEdgeHit{
				CallerName:          ed.CallerName,
				CallerQualifiedName: ed.CallerQualifiedName,
				CallerKind:          ed.CallerKind,
				CallerStartLine:     ed.CallerStartLine,
				CallerEndLine:       ed.CallerEndLine,
				CalleeName:          ed.CalleeName,
				CalleeQualifiedName: ed.CalleeQualifiedName,
				Kind:                "calls",
				Lang:                ed.Lang,
				Path:                ed.Path,
				Line:                ed.Line,
				Snippet:             ed.Snippet,
				IsTest:              ed.IsTest,
				Hop:                 1,
			})
			return true
		}
		if err := eqc.nativeView.ScanCallers(lowerBare, false, eqc.maskedIDs, appendNativeEdge); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		appendFiltered(ovNonTest)
		if includeTests && (maxResults <= 0 || len(out) < maxResults) {
			if err := eqc.nativeView.ScanTestCallers(lowerBare, eqc.maskedIDs, appendNativeEdge); err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			appendFiltered(ovTest)
		}
	} else if eqc != nil && eqc.packedV2 && e.store != nil && e.store.RepoEdges != nil && eqc.view != nil {
		rawIDs, err := e.store.RepoEdges.FindByIndex("callees", lowerBare)
		if err == nil && len(rawIDs) > 0 {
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
			if len(nonTestIDs) > 0 {
				callerDocs, err := e.fetchPackedCallerDocs(ctx, eqc, nonTestIDs)
				if err != nil {
					return nil, err
				}
				nonTestDocs := appendPackedCallerEdgeDocs(make([]storedEdgeDoc, 0, len(callerDocs)), callerDocs, eqc.masked, true, lowerBare, bare, sym)
				appendFiltered(nonTestDocs)
			}
			appendFiltered(ovNonTest)
			if includeTests && (maxResults <= 0 || len(out) < maxResults) {
				if len(testIDs) > 0 {
					callerDocs, err := e.fetchPackedCallerDocs(ctx, eqc, testIDs)
					if err != nil {
						return nil, err
					}
					testDocs := appendPackedCallerEdgeDocs(make([]storedEdgeDoc, 0, len(callerDocs)), callerDocs, eqc.masked, true, lowerBare, bare, sym)
					appendFiltered(testDocs)
				}
				appendFiltered(ovTest)
			}
		} else {
			appendFiltered(ovNonTest)
			if includeTests && (maxResults <= 0 || len(out) < maxResults) {
				appendFiltered(ovTest)
			}
		}
	} else {
		docs, err := e.queryEdgesByIndex(ctx, eqc, "callees", "callee_name", "callee_lower", sym)
		if err != nil {
			return nil, err
		}
		appendFiltered(docs)
		appendFiltered(ovNonTest)
		if includeTests {
			appendFiltered(ovTest)
		}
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

func (e *Engine) lookupCallees(ctx context.Context, sym, pathFilter string, eqc *edgeQueryCtx) ([]CodeGraphEdgeHit, error) {
	bare := bareSymbolName(sym)
	lowerBare := strings.ToLower(bare)
	isQualified := strings.ContainsAny(sym, ".:")

	type dedupKey struct {
		calleeQual string
		path       string
		line       int
	}

	if eqc != nil && eqc.nativeView != nil {
		seen := make(map[dedupKey]struct{}, 16)
		out := make([]CodeGraphEdgeHit, 0, 16)
		if err := eqc.nativeView.ScanCallees(lowerBare, eqc.maskedIDs, func(ed store.NativeCodeGraphEdge) bool {
			if ctx.Err() != nil {
				return false
			}
			if isQualified && !strings.EqualFold(ed.CallerQualifiedName, sym) {
				return true
			}
			if !isQualified && !strings.EqualFold(ed.CallerName, bare) {
				return true
			}
			if !matchesPathFilter(ed.Path, pathFilter) {
				return true
			}
			dk := dedupKey{calleeQual: ed.CalleeQualifiedName, path: ed.Path, line: ed.Line}
			if _, dup := seen[dk]; dup {
				return true
			}
			seen[dk] = struct{}{}
			out = append(out, CodeGraphEdgeHit{
				CallerName:          ed.CallerName,
				CallerQualifiedName: ed.CallerQualifiedName,
				CallerKind:          ed.CallerKind,
				CallerStartLine:     ed.CallerStartLine,
				CallerEndLine:       ed.CallerEndLine,
				CalleeName:          ed.CalleeName,
				CalleeQualifiedName: ed.CalleeQualifiedName,
				Kind:                "calls",
				Lang:                ed.Lang,
				Path:                ed.Path,
				Line:                ed.Line,
				Snippet:             ed.Snippet,
				IsTest:              ed.IsTest,
				Hop:                 1,
			})
			return true
		}); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if eqc.ov != nil && !eqc.ov.isFastPath() {
			for _, f := range eqc.ov.Files {
				if f == nil || f.Status != "indexed" {
					continue
				}
				for _, d := range f.Edges {
					if d.Kind != "calls" {
						continue
					}
					if isQualified && !strings.EqualFold(d.CallerQualifiedName, sym) {
						continue
					}
					if !isQualified && !strings.EqualFold(d.CallerName, bare) {
						continue
					}
					if !matchesPathFilter(d.Path, pathFilter) {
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
			}
		}
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].Path != out[j].Path {
				return out[i].Path < out[j].Path
			}
			if out[i].Line != out[j].Line {
				return out[i].Line < out[j].Line
			}
			return out[i].CalleeQualifiedName < out[j].CalleeQualifiedName
		})
		return out, nil
	}

	docs, err := e.queryEdgesByIndex(ctx, eqc, "caller_lower", "caller_name", "caller_lower", sym)
	if err != nil {
		return nil, err
	}
	if eqc != nil && eqc.ov != nil && !eqc.ov.isFastPath() {
		for _, f := range eqc.ov.Files {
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
		if !matchesPathFilter(d.Path, pathFilter) {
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
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].CalleeQualifiedName < out[j].CalleeQualifiedName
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
	eqc *edgeQueryCtx,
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
			callers, err := e.lookupCallers(ctx, cur, includeTests, 0, eqc)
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

func splitSymQualifier(sym string) (qual, bare string, hasQual bool) {
	sym = strings.TrimSpace(sym)
	for _, sep := range []string{"::", "."} {
		if idx := strings.LastIndex(sym, sep); idx >= 0 && idx+len(sep) < len(sym) {
			return sym[:idx], sym[idx+len(sep):], true
		}
	}
	return "", sym, false
}

func isDistinctTypeQualifier(q string) bool {
	q = strings.TrimSpace(q)
	q = strings.TrimPrefix(q, "(")
	q = strings.TrimSuffix(q, ")")
	q = strings.TrimPrefix(q, "*")
	if q == "" {
		return false
	}
	if strings.Contains(q, "::") {
		return true
	}
	last := q
	if dot := strings.LastIndexByte(q, '.'); dot >= 0 && dot+1 < len(q) {
		last = q[dot+1:]
	}
	return len(last) > 0 && last[0] >= 'A' && last[0] <= 'Z'
}

func qualReceiversCompatible(a, b string) bool {
	qa, _, hasA := splitSymQualifier(a)
	qb, _, hasB := splitSymQualifier(b)
	if !hasA || !hasB {
		return true
	}
	norm := func(s string) string {
		s = strings.TrimSpace(s)
		s = strings.TrimPrefix(s, "(")
		s = strings.TrimSuffix(s, ")")
		s = strings.TrimPrefix(s, "*")
		return s
	}
	na, nb := norm(qa), norm(qb)
	if strings.EqualFold(na, nb) {
		return true
	}
	if (isDistinctTypeQualifier(na) || strings.Contains(a, "::")) &&
		(isDistinctTypeQualifier(nb) || strings.Contains(b, "::")) {
		return false
	}
	return true
}

func combineCallPathSteps(fwd, bwdRev []CallPathStep) []CallPathStep {
	total := len(fwd) + len(bwdRev)
	out := make([]CallPathStep, 0, total)
	for _, s := range fwd {
		s.Hop = len(out) + 1
		out = append(out, s)
	}
	for i := len(bwdRev) - 1; i >= 0; i-- {
		s := bwdRev[i]
		s.Hop = len(out) + 1
		out = append(out, s)
	}
	return out
}

func (e *Engine) computeCallPath(
	ctx context.Context,
	fromSym, toSym, pathFilter string,
	maxDepth int,
	eqc *edgeQueryCtx,
) ([]CallPathStep, bool, error) {
	fromBare := bareSymbolName(fromSym)
	fromLower := strings.ToLower(fromSym)
	fromBareLower := strings.ToLower(fromBare)
	fromIsQualified := strings.ContainsAny(fromSym, ".:")

	targetBareLower := strings.ToLower(bareSymbolName(toSym))
	targetLower := strings.ToLower(toSym)

	type bfsNode struct {
		sym   string
		steps []CallPathStep
	}
	type bareVisitedEntry struct {
		sym   string
		steps []CallPathStep
	}

	fwdVisitedQual := map[string][]CallPathStep{fromLower: nil}
	fwdVisitedBare := map[string][]bareVisitedEntry{}
	if !fromIsQualified {
		fwdVisitedBare[fromBareLower] = []bareVisitedEntry{{sym: fromSym}}
	}
	bwdVisitedQual := map[string][]CallPathStep{targetLower: nil}
	bwdVisitedBare := map[string][]bareVisitedEntry{
		targetBareLower: {{sym: toSym}},
	}

	fwdFrontier := []bfsNode{{sym: fromSym}}
	bwdFrontier := []bfsNode{{sym: toSym}}
	fwdDepth, bwdDepth := 0, 0

	for (len(fwdFrontier) > 0 || len(bwdFrontier) > 0) && fwdDepth+bwdDepth < maxDepth {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		var bestSteps []CallPathStep
		bestExact := false
		considerCandidate := func(fwd, bwdRev []CallPathStep, exact bool) {
			total := len(fwd) + len(bwdRev)
			if total == 0 || total > maxDepth {
				return
			}
			if len(bestSteps) == 0 || total < len(bestSteps) || (total == len(bestSteps) && exact && !bestExact) {
				bestSteps = combineCallPathSteps(fwd, bwdRev)
				bestExact = exact
			}
		}

		var expandForward bool
		switch {
		case len(fwdFrontier) == 0:
			expandForward = false
		case len(bwdFrontier) == 0:
			expandForward = true
		case len(fwdFrontier) < len(bwdFrontier):
			expandForward = true
		case len(bwdFrontier) < len(fwdFrontier):
			expandForward = false
		default:
			expandForward = fwdDepth <= bwdDepth
		}

		if expandForward {
			nextFrontier := make([]bfsNode, 0, len(fwdFrontier)*2)
			for _, cur := range fwdFrontier {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
				pf := ""
				if fwdDepth == 0 {
					pf = pathFilter
				}
				callees, err := e.lookupCallees(ctx, cur.sym, pf, eqc)
				if err != nil {
					return nil, false, err
				}
				usedBareFallback := false
				if len(callees) == 0 && fwdDepth > 0 && strings.ContainsAny(cur.sym, ".:") {
					callees, err = e.lookupCallees(ctx, bareSymbolName(cur.sym), "", eqc)
					if err != nil {
						return nil, false, err
					}
					usedBareFallback = true
				}
				for _, c := range callees {
					if usedBareFallback && !qualReceiversCompatible(cur.sym, c.CallerQualifiedName) {
						continue
					}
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

					qualKey := strings.ToLower(c.CalleeQualifiedName)
					bareKey := strings.ToLower(c.CalleeName)
					if bwdSteps, ok := bwdVisitedQual[qualKey]; ok {
						considerCandidate(nextSteps, bwdSteps, true)
					} else if entries, ok := bwdVisitedBare[bareKey]; ok {
						for _, entry := range entries {
							if qualReceiversCompatible(c.CalleeQualifiedName, entry.sym) {
								considerCandidate(nextSteps, entry.steps, false)
							}
						}
					}

					if _, seen := fwdVisitedQual[qualKey]; seen {
						continue
					}
					if len(fwdVisitedQual)+len(bwdVisitedQual) >= maxCallPathVisited {
						continue
					}
					fwdVisitedQual[qualKey] = nextSteps
					if len(fwdVisitedBare[bareKey]) < 8 {
						fwdVisitedBare[bareKey] = append(fwdVisitedBare[bareKey], bareVisitedEntry{
							sym:   c.CalleeQualifiedName,
							steps: nextSteps,
						})
					}
					nextFrontier = append(nextFrontier, bfsNode{
						sym:   c.CalleeQualifiedName,
						steps: nextSteps,
					})
				}
			}
			if len(bestSteps) > 0 {
				return bestSteps, true, nil
			}
			fwdFrontier = nextFrontier
			if len(fwdFrontier) > 0 {
				fwdDepth++
			} else if fwdDepth == 0 {
				// No outgoing edges from fromSym (matching pathFilter): unreachable.
				return nil, false, nil
			}
		} else {
			nextFrontier := make([]bfsNode, 0, len(bwdFrontier)*2)
			for _, cur := range bwdFrontier {
				if err := ctx.Err(); err != nil {
					return nil, false, err
				}
				callers, err := e.lookupCallers(ctx, cur.sym, true, 0, eqc)
				if err != nil {
					return nil, false, err
				}
				for _, c := range callers {
					if !qualReceiversCompatible(c.CalleeQualifiedName, cur.sym) {
						continue
					}
					step := CallPathStep{
						From:    c.CallerQualifiedName,
						To:      c.CalleeQualifiedName,
						Path:    c.Path,
						Line:    c.Line,
						Snippet: c.Snippet,
					}
					nextBwdSteps := make([]CallPathStep, len(cur.steps)+1)
					copy(nextBwdSteps, cur.steps)
					nextBwdSteps[len(cur.steps)] = step

					checkFwdMeet := func(fwdSteps []CallPathStep, exact bool) {
						if len(fwdSteps) == 0 {
							if !matchesPathFilter(c.Path, pathFilter) {
								return
							}
							if fromIsQualified && !strings.EqualFold(c.CallerQualifiedName, fromSym) {
								return
							}
							if !fromIsQualified && !strings.EqualFold(c.CallerName, fromBare) {
								return
							}
						}
						considerCandidate(fwdSteps, nextBwdSteps, exact)
					}

					qualKey := strings.ToLower(c.CallerQualifiedName)
					bareKey := strings.ToLower(c.CallerName)
					if fwdSteps, ok := fwdVisitedQual[qualKey]; ok {
						checkFwdMeet(fwdSteps, true)
					} else if entries, ok := fwdVisitedBare[bareKey]; ok {
						for _, entry := range entries {
							if qualReceiversCompatible(entry.sym, c.CallerQualifiedName) {
								checkFwdMeet(entry.steps, false)
							}
						}
					}

					if _, seen := bwdVisitedQual[qualKey]; seen {
						continue
					}
					if len(fwdVisitedQual)+len(bwdVisitedQual) >= maxCallPathVisited {
						continue
					}
					bwdVisitedQual[qualKey] = nextBwdSteps
					if len(bwdVisitedBare[bareKey]) < 8 {
						bwdVisitedBare[bareKey] = append(bwdVisitedBare[bareKey], bareVisitedEntry{
							sym:   c.CallerQualifiedName,
							steps: nextBwdSteps,
						})
					}
					nextFrontier = append(nextFrontier, bfsNode{
						sym:   c.CallerQualifiedName,
						steps: nextBwdSteps,
					})
				}
			}
			if len(bestSteps) > 0 {
				return bestSteps, true, nil
			}
			bwdFrontier = nextFrontier
			if len(bwdFrontier) > 0 {
				bwdDepth++
			} else if bwdDepth == 0 {
				// No incoming edges to toSym: unreachable.
				return nil, false, nil
			}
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
