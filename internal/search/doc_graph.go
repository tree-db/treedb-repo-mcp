package search

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/okf"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

func isLocalPathEdgeKind(kind string) bool {
	return kind == "cites_path" || okf.IsOKFEdgeKind(kind)
}

const (
	defaultDocGraphTopK  = 20
	maxDocGraphTopK      = 100
	defaultDocGraphDepth = 4
	maxDocGraphDepth     = 4
	maxDocGraphBFSNodes  = 2048
)

// DocGraphOptions configures Engine.DocGraph queries over TreeDB's native
// doc_edges and doc_outlines collections.
type DocGraphOptions struct {
	Mode       string `json:"mode,omitempty"`
	Path       string `json:"path,omitempty"`
	Target     string `json:"target,omitempty"`
	TargetPath string `json:"target_path,omitempty"`
	Depth      int    `json:"depth,omitempty"`
	TopK       int    `json:"top_k,omitempty"`
}

// DocGraphEdge represents one directed citation edge annotated with dynamic
// local corpus resolution when the cited target exists in the indexed corpus.
type DocGraphEdge struct {
	SourcePath    string `json:"source_path"`
	TargetKey     string `json:"target_key"`
	Kind          string `json:"kind"`
	Page          int    `json:"page,omitempty"`
	Excerpt       string `json:"excerpt,omitempty"`
	ResolvedPath  string `json:"resolved_path,omitempty"`
	targetMissing bool
}

// DocGraphTargetSummary summarizes one frequently cited target in summary mode.
type DocGraphTargetSummary struct {
	TargetKey     string `json:"target_key"`
	Kind          string `json:"kind,omitempty"`
	Count         int    `json:"count"`
	ResolvedPath  string `json:"resolved_path,omitempty"`
	hasOKF        bool
	okfNonMissing bool
}

// DocGraphSummary reports corpus-level citation graph totals and top cited targets.
type DocGraphSummary struct {
	DocsWithIDs int                     `json:"docs_with_ids"`
	TotalEdges  int                     `json:"total_edges"`
	TopCited    []DocGraphTargetSummary `json:"top_cited,omitempty"`
}

// DocGraphResponse is the structured response for Engine.DocGraph.
type DocGraphResponse struct {
	Repo       string           `json:"repo,omitempty"`
	Mode       string           `json:"mode"`
	Path       string           `json:"path,omitempty"`
	Target     string           `json:"target,omitempty"`
	TargetPath string           `json:"target_path,omitempty"`
	DocIDs     []string         `json:"doc_ids,omitempty"`
	Found      bool             `json:"found,omitempty"`
	Summary    *DocGraphSummary    `json:"summary,omitempty"`
	Edges      []DocGraphEdge      `json:"edges,omitempty"`
	PathHops   []DocGraphEdge      `json:"path_hops,omitempty"`
	OKFBundles []okf.BundleSummary `json:"okf_bundles,omitempty"`
	TotalEdges int                 `json:"total_edges,omitempty"`
	Truncated  bool             `json:"truncated,omitempty"`
	Note       string           `json:"note,omitempty"`
}

// DocGraph queries the TreeDB-native document citation graph (doc_edges + doc_outlines)
// with zero persistent in-RAM sidecar indexes and dynamic query-time resolution of
// external IDs (arxiv/doi/rfc) to local corpus paths.
func (e *Engine) DocGraph(ctx context.Context, opts DocGraphOptions) (*DocGraphResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "summary"
	}
	switch mode {
	case "summary", "citations", "cited_by", "path", "okf":
	default:
		return nil, fmt.Errorf("invalid doc_graph mode %q (want summary, citations, cited_by, path, or okf)", opts.Mode)
	}

	topK := opts.TopK
	if topK <= 0 {
		topK = defaultDocGraphTopK
	} else if topK > maxDocGraphTopK {
		topK = maxDocGraphTopK
	}
	depth := opts.Depth
	if depth <= 0 {
		depth = defaultDocGraphDepth
	} else if depth > maxDocGraphDepth {
		depth = maxDocGraphDepth
	}

	rawPath := strings.TrimSpace(opts.Path)
	rawTarget := strings.TrimSpace(opts.Target)
	rawTargetPath := strings.TrimSpace(opts.TargetPath)

	switch mode {
	case "citations":
		if rawPath == "" {
			return nil, errors.New(`doc_graph mode "citations" requires non-empty path`)
		}
	case "cited_by":
		if rawPath == "" && rawTarget == "" {
			return nil, errors.New(`doc_graph mode "cited_by" requires non-empty path or target`)
		}
	case "path":
		if rawPath == "" || rawTargetPath == "" {
			return nil, errors.New(`doc_graph mode "path" requires non-empty path and target_path`)
		}
	}

	normPath := normalizeDocGraphPath(rawPath)
	if mode == "okf" && rawPath != "" && normPath == "" {
		// Preserve explicit root-bundle selector ("." / "./") so doc_graph(mode="okf", path=".")
		// scopes strictly to the repo-root bundle rather than returning all bundles.
		normPath = "."
	}
	canonTarget := normalizeDocGraphTarget(rawTarget)
	normTargetPath := normalizeDocGraphPath(rawTargetPath)

	if e == nil || e.store == nil || (e.store.DocEdges == nil && mode != "okf") {
		return &DocGraphResponse{
			Mode:       mode,
			Path:       normPath,
			Target:     canonTarget,
			TargetPath: normTargetPath,
			Note:       "doc_edges not populated in this store",
		}, nil
	}

	resolver := newDocTargetResolver(e.store)
	defer resolver.Close()

	switch mode {
	case "summary":
		return e.docGraphSummary(ctx, topK, resolver)
	case "citations":
		return e.docGraphCitations(ctx, normPath, topK, resolver)
	case "cited_by":
		return e.docGraphCitedBy(ctx, normPath, canonTarget, topK, resolver)
	case "path":
		return e.docGraphPath(ctx, normPath, normTargetPath, depth, resolver)
	case "okf":
		return e.docGraphOKF(ctx, normPath, topK, resolver)
	default:
		return nil, fmt.Errorf("invalid doc_graph mode %q (want summary, citations, cited_by, path, or okf)", opts.Mode)
	}
}

func (e *Engine) docGraphSummary(ctx context.Context, topK int, resolver *docTargetResolver) (*DocGraphResponse, error) {
	docsWithIDs := 0
	if e.store.DocOutlines != nil {
		if err := doccodec.ForEachJSON(e.store.DocOutlines, 4096, func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rec storedDocOutline
			if err := decodeStoredDocOutline(raw, &rec); err != nil {
				return nil
			}
			if len(rec.DocIDs) > 0 {
				docsWithIDs++
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	// Stream doc_edges in native TreeDB B-Tree target_key order so each distinct
	// target_key is counted contiguously and only the bounded top-K targets
	// (<= maxDocGraphTopK) are retained in heap — zero corpus-wide aggregation
	// maps or full-cardinality slices.
	edgeReader, err := doccodec.NewReader(e.store.DocEdges)
	if err != nil {
		return nil, err
	}
	defer edgeReader.Close()

	ranked := make([]DocGraphTargetSummary, 0, topK)
	totalEdges := 0
	distinctTargets := 0
	var curTarget, curKind string
	curCount := 0
	curHasOKF := false
	curOKFNonMissing := false
	flushGroup := func() {
		if curTarget == "" || curCount == 0 {
			return
		}
		distinctTargets++
		ranked = pushTopDocGraphTarget(ranked, DocGraphTargetSummary{
			TargetKey:     curTarget,
			Kind:          curKind,
			Count:         curCount,
			hasOKF:        curHasOKF,
			okfNonMissing: curOKFNonMissing,
		}, topK)
		curTarget = ""
		curKind = ""
		curCount = 0
		curHasOKF = false
		curOKFNonMissing = false
	}

	_, err = e.store.DocEdges.ScanBorrowedDocumentsByIndexRange("target_key", collections.IndexRangeOptions{
		Lower: collections.IndexRangeBound{Unbounded: true},
		Upper: collections.IndexRangeBound{Unbounded: true},
		Limit: math.MaxInt,
	}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
		if totalEdges&63 == 0 {
			if cErr := ctx.Err(); cErr != nil {
				return false, cErr
			}
		}
		jsonDoc, mErr := edgeReader.JSON(doc.Document)
		if mErr != nil || len(jsonDoc) == 0 {
			return true, nil
		}
		var edge storedDocEdge
		if decodeStoredDocEdge(jsonDoc, &edge) != nil || edge.TargetKey == "" {
			return true, nil
		}
		totalEdges++
		if edge.TargetKey == curTarget {
			curCount++
			if curKind == "" && edge.Kind != "" {
				curKind = edge.Kind
			}
			if okf.IsOKFEdgeKind(edge.Kind) {
				curHasOKF = true
				if !edge.TargetMissing {
					curOKFNonMissing = true
				}
			}
			return true, nil
		}
		flushGroup()
		curTarget = edge.TargetKey
		curKind = edge.Kind
		curCount = 1
		if okf.IsOKFEdgeKind(edge.Kind) {
			curHasOKF = true
			curOKFNonMissing = !edge.TargetMissing
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	flushGroup()

	sort.Slice(ranked, func(i, j int) bool {
		return docGraphTargetBetter(ranked[i], ranked[j])
	})
	truncated := distinctTargets > topK
	externalKeys := make([]string, 0, len(ranked))
	for i := range ranked {
		if !isLocalPathEdgeKind(ranked[i].Kind) && ranked[i].TargetKey != "" {
			externalKeys = append(externalKeys, ranked[i].TargetKey)
		}
	}
	resolvedExternal := resolver.resolveExternalIDs(ctx, externalKeys)
	for i := range ranked {
		if isLocalPathEdgeKind(ranked[i].Kind) {
			targetMissing := ranked[i].hasOKF && !ranked[i].okfNonMissing
			ranked[i].ResolvedPath = resolver.resolveEdgeTarget(ctx, ranked[i].Kind, ranked[i].TargetKey, targetMissing)
		} else if p, ok := resolvedExternal[ranked[i].TargetKey]; ok {
			ranked[i].ResolvedPath = p
		}
	}

	return &DocGraphResponse{
		Mode: "summary",
		Summary: &DocGraphSummary{
			DocsWithIDs: docsWithIDs,
			TotalEdges:  totalEdges,
			TopCited:    ranked,
		},
		TotalEdges: totalEdges,
		Truncated:  truncated,
	}, nil
}

func docGraphTargetBetter(a, b DocGraphTargetSummary) bool {
	if a.Count != b.Count {
		return a.Count > b.Count
	}
	return a.TargetKey < b.TargetKey
}

func pushTopDocGraphTarget(top []DocGraphTargetSummary, cand DocGraphTargetSummary, topK int) []DocGraphTargetSummary {
	if topK <= 0 {
		return top
	}
	if len(top) < topK {
		return append(top, cand)
	}
	worst := 0
	for i := 1; i < len(top); i++ {
		if docGraphTargetBetter(top[worst], top[i]) {
			worst = i
		}
	}
	if docGraphTargetBetter(cand, top[worst]) {
		top[worst] = cand
	}
	return top
}

func (e *Engine) docGraphCitations(ctx context.Context, normPath string, topK int, resolver *docTargetResolver) (*DocGraphResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	selfIDs := resolver.docIDsForPath(normPath)

	edgeReader, err := doccodec.NewReader(e.store.DocEdges)
	if err != nil {
		return nil, err
	}
	defer edgeReader.Close()

	edges := make([]DocGraphEdge, 0, topK)
	total := 0
	_, err = e.store.DocEdges.ScanBorrowedDocumentsByIndexRange("source_path", collections.IndexRangeOptions{
		Lower: collections.IndexRangeBound{Value: normPath, Inclusive: true},
		Upper: collections.IndexRangeBound{Value: normPath, Inclusive: true},
		Limit: math.MaxInt,
	}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
		if total&63 == 0 {
			if cErr := ctx.Err(); cErr != nil {
				return false, cErr
			}
		}
		jsonDoc, mErr := edgeReader.JSON(doc.Document)
		if mErr != nil || len(jsonDoc) == 0 {
			return true, nil
		}
		var stored storedDocEdge
		if decodeStoredDocEdge(jsonDoc, &stored) != nil {
			return true, nil
		}
		total++
		edges = pushTopDocGraphEdge(edges, DocGraphEdge{
			SourcePath:    stored.SourcePath,
			TargetKey:     stored.TargetKey,
			Kind:          stored.Kind,
			Page:          stored.Page,
			Excerpt:       stored.Excerpt,
			targetMissing: stored.TargetMissing,
		}, topK, docGraphCitationEdgeBetter)
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("query doc_edges by source_path: %w", err)
	}

	sort.Slice(edges, func(i, j int) bool {
		return docGraphCitationEdgeBetter(edges[i], edges[j])
	})
	truncated := total > topK

	externalKeys := make([]string, 0, len(edges))
	for i := range edges {
		if !isLocalPathEdgeKind(edges[i].Kind) && edges[i].TargetKey != "" {
			externalKeys = append(externalKeys, edges[i].TargetKey)
		}
	}
	resolvedExternal := resolver.resolveExternalIDs(ctx, externalKeys)
	for i := range edges {
		if isLocalPathEdgeKind(edges[i].Kind) {
			edges[i].ResolvedPath = resolver.resolveEdgeTarget(ctx, edges[i].Kind, edges[i].TargetKey, edges[i].targetMissing)
		} else {
			edges[i].ResolvedPath = resolvedExternal[edges[i].TargetKey]
		}
	}

	return &DocGraphResponse{
		Mode:       "citations",
		Path:       normPath,
		DocIDs:     selfIDs,
		Edges:      edges,
		TotalEdges: total,
		Truncated:  truncated,
	}, nil
}

func (e *Engine) docGraphCitedBy(ctx context.Context, normPath, canonTarget string, topK int, resolver *docTargetResolver) (*DocGraphResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var selfIDs []string
	targetKeySet := make(map[string]struct{}, 4)
	var targetKeys []string
	addKey := func(k string) {
		if k == "" {
			return
		}
		if _, dup := targetKeySet[k]; dup {
			return
		}
		targetKeySet[k] = struct{}{}
		targetKeys = append(targetKeys, k)
	}

	if normPath != "" {
		addKey(normPath)
		selfIDs = resolver.docIDsForPath(normPath)
		for _, id := range selfIDs {
			addKey(id)
		}
	}
	if canonTarget != "" {
		addKey(canonTarget)
	}

	// Stream each distinct target_key directly from TreeDB's native target_key
	// index, counting matches and retaining only bounded top-K edges in heap.
	// Because each doc_edges row holds one scalar target_key and targetKeys is
	// deduplicated, scans across distinct targetKeys are strictly disjoint.
	edgeReader, err := doccodec.NewReader(e.store.DocEdges)
	if err != nil {
		return nil, err
	}
	defer edgeReader.Close()

	edges := make([]DocGraphEdge, 0, topK)
	total := 0
	for _, tk := range targetKeys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		_, err := e.store.DocEdges.ScanBorrowedDocumentsByIndexRange("target_key", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: tk, Inclusive: true},
			Upper: collections.IndexRangeBound{Value: tk, Inclusive: true},
			Limit: math.MaxInt,
		}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
			if total&63 == 0 {
				if cErr := ctx.Err(); cErr != nil {
					return false, cErr
				}
			}
			jsonDoc, mErr := edgeReader.JSON(doc.Document)
			if mErr != nil || len(jsonDoc) == 0 {
				return true, nil
			}
			var stored storedDocEdge
			if decodeStoredDocEdge(jsonDoc, &stored) != nil {
				return true, nil
			}
			total++
			edges = pushTopDocGraphEdge(edges, DocGraphEdge{
				SourcePath:    stored.SourcePath,
				TargetKey:     stored.TargetKey,
				Kind:          stored.Kind,
				Page:          stored.Page,
				Excerpt:       stored.Excerpt,
				targetMissing: stored.TargetMissing,
			}, topK, docGraphCitedByEdgeBetter)
			return true, nil
		})
		if err != nil {
			return nil, fmt.Errorf("query doc_edges by target_key %q: %w", tk, err)
		}
	}

	sort.Slice(edges, func(i, j int) bool {
		return docGraphCitedByEdgeBetter(edges[i], edges[j])
	})
	truncated := total > topK

	selfKeySet := make(map[string]struct{}, len(selfIDs)+1)
	if normPath != "" {
		selfKeySet[normPath] = struct{}{}
		for _, id := range selfIDs {
			selfKeySet[id] = struct{}{}
		}
	}
	externalKeys := make([]string, 0, len(edges))
	for i := range edges {
		if _, matchesPath := selfKeySet[edges[i].TargetKey]; matchesPath && normPath != "" {
			continue
		}
		if !isLocalPathEdgeKind(edges[i].Kind) && edges[i].TargetKey != "" {
			externalKeys = append(externalKeys, edges[i].TargetKey)
		}
	}
	resolvedExternal := resolver.resolveExternalIDs(ctx, externalKeys)
	for i := range edges {
		if _, matchesPath := selfKeySet[edges[i].TargetKey]; matchesPath && normPath != "" {
			edges[i].ResolvedPath = normPath
		} else if isLocalPathEdgeKind(edges[i].Kind) {
			edges[i].ResolvedPath = resolver.resolveEdgeTarget(ctx, edges[i].Kind, edges[i].TargetKey, edges[i].targetMissing)
		} else {
			edges[i].ResolvedPath = resolvedExternal[edges[i].TargetKey]
		}
	}

	return &DocGraphResponse{
		Mode:       "cited_by",
		Path:       normPath,
		Target:     canonTarget,
		DocIDs:     selfIDs,
		Edges:      edges,
		TotalEdges: total,
		Truncated:  truncated,
	}, nil
}

func (e *Engine) docGraphPath(ctx context.Context, srcPath, dstPath string, depth int, resolver *docTargetResolver) (*DocGraphResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if srcPath == dstPath {
		return &DocGraphResponse{
			Mode:       "path",
			Path:       srcPath,
			TargetPath: dstPath,
			Found:      true,
		}, nil
	}

	edgeReader, err := doccodec.NewReader(e.store.DocEdges)
	if err != nil {
		return nil, err
	}
	defer edgeReader.Close()

	visited := map[string]bool{srcPath: true}
	parentEdge := make(map[string]DocGraphEdge)
	frontier := []string{srcPath}
	expanded := 0

	for hop := 1; hop <= depth && len(frontier) > 0; hop++ {
		var nextFrontier []string
		for _, cur := range frontier {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			expanded++
			if expanded > maxDocGraphBFSNodes {
				return &DocGraphResponse{
					Mode:       "path",
					Path:       srcPath,
					TargetPath: dstPath,
					Found:      false,
					Note:       fmt.Sprintf("path search exceeded expansion cap (%d nodes) within %d hops", maxDocGraphBFSNodes, depth),
				}, nil
			}
			var outEdges []DocGraphEdge
			_, err := e.store.DocEdges.ScanBorrowedDocumentsByIndexRange("source_path", collections.IndexRangeOptions{
				Lower: collections.IndexRangeBound{Value: cur, Inclusive: true},
				Upper: collections.IndexRangeBound{Value: cur, Inclusive: true},
				Limit: maxDocGraphBFSNodes,
			}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
				jsonDoc, mErr := edgeReader.JSON(doc.Document)
				if mErr != nil || len(jsonDoc) == 0 {
					return true, nil
				}
				var stored storedDocEdge
				if decodeStoredDocEdge(jsonDoc, &stored) != nil {
					return true, nil
				}
				outEdges = append(outEdges, DocGraphEdge{
					SourcePath:    stored.SourcePath,
					TargetKey:     stored.TargetKey,
					Kind:          stored.Kind,
					Page:          stored.Page,
					Excerpt:       stored.Excerpt,
					targetMissing: stored.TargetMissing,
				})
				return true, nil
			})
			if err != nil {
				return nil, fmt.Errorf("query doc_edges during path BFS for %q: %w", cur, err)
			}
			sort.Slice(outEdges, func(i, j int) bool {
				if outEdges[i].Page != outEdges[j].Page {
					return outEdges[i].Page < outEdges[j].Page
				}
				if outEdges[i].Kind != outEdges[j].Kind {
					return outEdges[i].Kind < outEdges[j].Kind
				}
				return outEdges[i].TargetKey < outEdges[j].TargetKey
			})
			for _, edge := range outEdges {
				nextPath := resolver.resolveEdgeTarget(ctx, edge.Kind, edge.TargetKey, edge.targetMissing)
				if nextPath == "" || visited[nextPath] {
					continue
				}
				edge.ResolvedPath = nextPath
				visited[nextPath] = true
				parentEdge[nextPath] = edge
				if nextPath == dstPath {
					// Reconstruct shortest directed path from dstPath back to srcPath.
					var hops []DocGraphEdge
					node := dstPath
					for node != srcPath {
						pe, ok := parentEdge[node]
						if !ok {
							break
						}
						hops = append(hops, pe)
						node = pe.SourcePath
					}
					for i, j := 0, len(hops)-1; i < j; i, j = i+1, j-1 {
						hops[i], hops[j] = hops[j], hops[i]
					}
					return &DocGraphResponse{
						Mode:       "path",
						Path:       srcPath,
						TargetPath: dstPath,
						Found:      true,
						PathHops:   hops,
						TotalEdges: len(hops),
					}, nil
				}
				nextFrontier = append(nextFrontier, nextPath)
			}
		}
		sort.Strings(nextFrontier)
		frontier = nextFrontier
	}

	return &DocGraphResponse{
		Mode:       "path",
		Path:       srcPath,
		TargetPath: dstPath,
		Found:      false,
		Note:       fmt.Sprintf("no directed citation path found from %q to %q within %d hops", srcPath, dstPath, depth),
	}, nil
}

func docGraphCitationEdgeBetter(a, b DocGraphEdge) bool {
	if a.Page != b.Page {
		return a.Page < b.Page
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.TargetKey < b.TargetKey
}

func docGraphCitedByEdgeBetter(a, b DocGraphEdge) bool {
	if a.SourcePath != b.SourcePath {
		return a.SourcePath < b.SourcePath
	}
	if a.Page != b.Page {
		return a.Page < b.Page
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.TargetKey < b.TargetKey
}

func pushTopDocGraphEdge(top []DocGraphEdge, cand DocGraphEdge, topK int, better func(a, b DocGraphEdge) bool) []DocGraphEdge {
	if topK <= 0 {
		return top
	}
	if len(top) < topK {
		return append(top, cand)
	}
	worst := 0
	for i := 1; i < len(top); i++ {
		if better(top[worst], top[i]) {
			worst = i
		}
	}
	if better(cand, top[worst]) {
		top[worst] = cand
	}
	return top
}

// docTargetResolver resolves target_key <-> local corpus path dynamically using
// TreeDB's doc_outlines and repo_files_meta collections, scoped strictly to one
// DocGraph call with strictly bounded request-local caches (zero corpus-wide
// maps or persistent in-RAM sidecar state).
type docTargetResolver struct {
	st              *store.Store
	outlineReader   *doccodec.Reader
	hasDocIDsIndex  bool
	resolvedCache   map[string]string
	pathExistsCache map[string]bool
	rawBuf          []byte
}

func newDocTargetResolver(st *store.Store) *docTargetResolver {
	r := &docTargetResolver{
		st:              st,
		resolvedCache:   make(map[string]string, 16),
		pathExistsCache: make(map[string]bool, 16),
	}
	if st != nil && st.DocOutlines != nil {
		for _, idx := range st.DocOutlines.MetaView().Indexes {
			if idx.Name == "doc_ids" {
				r.hasDocIDsIndex = true
				break
			}
		}
		if reader, err := doccodec.NewReader(st.DocOutlines); err == nil {
			r.outlineReader = reader
		}
	}
	return r
}

func (r *docTargetResolver) Close() {
	if r != nil && r.outlineReader != nil {
		_ = r.outlineReader.Close()
		r.outlineReader = nil
	}
}

func (r *docTargetResolver) docIDsForPath(normPath string) []string {
	if r == nil || r.st == nil || r.st.DocOutlines == nil || normPath == "" {
		return nil
	}
	var docJSON []byte
	var found bool
	var err error
	key := []byte(store.EncodeParentID(normPath))
	if r.outlineReader != nil {
		docJSON, r.rawBuf, found, err = r.outlineReader.GetIntoJSON(key, r.rawBuf)
	} else {
		docJSON, err = doccodec.GetJSON(r.st.DocOutlines, key)
		found = len(docJSON) > 0
	}
	if err != nil || !found || len(docJSON) == 0 {
		return nil
	}
	var rec storedDocOutline
	if decodeStoredDocOutline(docJSON, &rec) != nil || len(rec.DocIDs) == 0 {
		return nil
	}
	out := make([]string, len(rec.DocIDs))
	copy(out, rec.DocIDs)
	return out
}

func (r *docTargetResolver) pathExists(normPath string) bool {
	if r == nil || r.st == nil || r.st.RepoFilesMeta == nil || normPath == "" {
		return false
	}
	if cached, ok := r.pathExistsCache[normPath]; ok {
		return cached
	}
	raw, err := r.st.RepoFilesMeta.Get([]byte(store.EncodeParentID(normPath)))
	exists := err == nil && len(raw) > 0
	if len(r.pathExistsCache) < maxDocGraphBFSNodes {
		r.pathExistsCache[normPath] = exists
	}
	return exists
}

func (e *Engine) docGraphOKF(ctx context.Context, normPath string, topK int, resolver *docTargetResolver) (*DocGraphResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e == nil || e.store == nil || e.store.DocOutlines == nil {
		return &DocGraphResponse{
			Mode: "okf",
			Path: normPath,
			Note: "doc_outlines not populated in this store",
		}, nil
	}

	filterBundle := ""
	if normPath != "" {
		filterBundle = normalizeOKFBundleFilter(normPath)
	}
	matchesBundleFilter := func(bKey string) bool {
		if filterBundle == "" {
			return true
		}
		if filterBundle == "." {
			return bKey == "."
		}
		return bKey == filterBundle || strings.HasPrefix(bKey, filterBundle+"/")
	}

	// Pass 1: stream DocOutlines keeping ONLY a bounded set of at most topK
	// lexicographically smallest distinct bundle keys (O(topK) strings in heap,
	// never materializing full-corpus docs/edges before applying topK).
	selectedBundles := make([]string, 0, max(topK, 1))
	selectedSet := make(map[string]struct{}, max(topK, 1))
	truncated := false

	if err := doccodec.ForEachJSON(e.store.DocOutlines, 4096, func(_, raw []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rec storedDocOutline
		if decodeStoredDocOutline(raw, &rec) != nil || rec.Path == "" {
			return nil
		}
		if rec.OKFRole == "" && rec.OKFBundle == "" {
			return nil
		}
		bKey := normalizeOKFBundleFilter(rec.OKFBundle)
		if !matchesBundleFilter(bKey) {
			return nil
		}
		if _, exists := selectedSet[bKey]; exists {
			return nil
		}
		if topK <= 0 || len(selectedBundles) < topK {
			selectedBundles = append(selectedBundles, bKey)
			selectedSet[bKey] = struct{}{}
			return nil
		}
		truncated = true
		maxIdx := 0
		for i := 1; i < len(selectedBundles); i++ {
			if selectedBundles[i] > selectedBundles[maxIdx] {
				maxIdx = i
			}
		}
		if bKey < selectedBundles[maxIdx] {
			delete(selectedSet, selectedBundles[maxIdx])
			selectedBundles[maxIdx] = bKey
			selectedSet[bKey] = struct{}{}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	sort.Strings(selectedBundles)

	var edgeReader *doccodec.Reader
	if e.store.DocEdges != nil && len(selectedBundles) > 0 {
		var rErr error
		edgeReader, rErr = doccodec.NewReader(e.store.DocEdges)
		if rErr != nil {
			return nil, rErr
		}
		defer edgeReader.Close()
	}

	// Pass 2: summarize ONE selected bundle at a time so only a single bundle's
	// working doc/edge slices reside in memory at once.
	now := time.Now().UTC()
	bundles := make([]okf.BundleSummary, 0, len(selectedBundles))
	for _, bKey := range selectedBundles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bundleRoot := bKey
		if bundleRoot == "." {
			bundleRoot = ""
		}

		var bundleDocs []okf.IndexedDocSummary
		bundleDocPaths := make(map[string]struct{})
		if err := doccodec.ForEachJSON(e.store.DocOutlines, 4096, func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rec storedDocOutline
			if decodeStoredDocOutline(raw, &rec) != nil || rec.Path == "" {
				return nil
			}
			if rec.OKFRole == "" && rec.OKFBundle == "" {
				return nil
			}
			if normalizeOKFBundleFilter(rec.OKFBundle) != bKey {
				return nil
			}
			bundleDocs = append(bundleDocs, okf.IndexedDocSummary{
				Path:                rec.Path,
				BundleRoot:          bundleRoot,
				Role:                okf.FileRole(rec.OKFRole),
				Type:                rec.OKFType,
				Title:               rec.DocTitle,
				TrustTier:           okf.TrustTier(rec.OKFTrust),
				Status:              rec.OKFStatus,
				SupersededBy:        rec.OKFSupersededBy,
				StaleAfterUnix:      rec.OKFStaleAfter,
				HasStaleAfter:       rec.OKFHasStaleAfter || rec.OKFStaleAfter != 0,
				MalformedStaleAfter: rec.OKFStaleMalformed,
				OKFVersion:          rec.OKFSpecVersion,
				Findings:            rec.OKFFindings,
			})
			bundleDocPaths[rec.Path] = struct{}{}
			return nil
		}); err != nil {
			return nil, err
		}

		var bundleEdges []okf.IndexedEdgeSummary
		if e.store.DocEdges != nil && len(bundleDocPaths) > 0 {
			appendEdge := func(edge storedDocEdge) {
				if !okf.IsOKFEdgeKind(edge.Kind) {
					return
				}
				if _, ok := bundleDocPaths[edge.SourcePath]; !ok {
					return
				}
				bundleEdges = append(bundleEdges, okf.IndexedEdgeSummary{
					SourcePath:    edge.SourcePath,
					TargetPath:    edge.TargetKey,
					Kind:          edge.Kind,
					Line:          edge.Page,
					RawTarget:     edge.Excerpt,
					TargetMissing: edge.TargetMissing,
				})
			}

			if bKey != "." && edgeReader != nil {
				prefix := bKey + "/"
				upper := bKey + "0" // '/' (0x2f) + 1 == '0' (0x30)
				scanned := 0
				_, err := e.store.DocEdges.ScanBorrowedDocumentsByIndexRange("source_path", collections.IndexRangeOptions{
					Lower: collections.IndexRangeBound{Value: prefix, Inclusive: true},
					Upper: collections.IndexRangeBound{Value: upper, Inclusive: false},
					Limit: math.MaxInt,
				}, func(doc collections.BorrowedDocumentRecord) (bool, error) {
					if scanned&63 == 0 {
						if cErr := ctx.Err(); cErr != nil {
							return false, cErr
						}
					}
					scanned++
					jsonDoc, mErr := edgeReader.JSON(doc.Document)
					if mErr != nil || len(jsonDoc) == 0 {
						return true, nil
					}
					var edge storedDocEdge
					if decodeStoredDocEdge(jsonDoc, &edge) == nil {
						appendEdge(edge)
					}
					return true, nil
				})
				if err != nil {
					return nil, err
				}
			} else {
				if err := doccodec.ForEachJSON(e.store.DocEdges, 4096, func(_, raw []byte) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					var edge storedDocEdge
					if decodeStoredDocEdge(raw, &edge) == nil {
						appendEdge(edge)
					}
					return nil
				}); err != nil {
					return nil, err
				}
			}
		}

		sum := okf.SummarizeIndexedBundle(bundleDocs, bundleEdges, okf.ValidateOptions{
			Now:          now,
			TargetExists: resolver.pathExists,
			MaxItems:     okf.DefaultMaxValidateItems,
		})
		if sum.BundleRoot == "" {
			sum.BundleRoot = bKey
		}
		bundles = append(bundles, *sum)
	}

	return &DocGraphResponse{
		Mode:       "okf",
		Path:       normPath,
		OKFBundles: bundles,
		Truncated:  truncated,
	}, nil
}

func (r *docTargetResolver) resolveTarget(ctx context.Context, kind, targetKey string) string {
	return r.resolveEdgeTarget(ctx, kind, targetKey, false)
}

func (r *docTargetResolver) resolveEdgeTarget(ctx context.Context, kind, targetKey string, targetMissing bool) string {
	if r == nil || targetKey == "" {
		return ""
	}
	if isLocalPathEdgeKind(kind) {
		if r.pathExists(targetKey) {
			return targetKey
		}
		if okf.IsOKFEdgeKind(kind) && !targetMissing {
			return targetKey
		}
		return ""
	}
	if cached, ok := r.resolvedCache[targetKey]; ok {
		return cached
	}
	resolved := r.resolveExternalID(ctx, targetKey)
	if len(r.resolvedCache) < maxDocGraphBFSNodes {
		r.resolvedCache[targetKey] = resolved
	}
	return resolved
}

// resolveExternalIDs resolves a bounded batch of external citation target keys
// (e.g. top-K summary targets or page-capped citation lists) using TreeDB's
// native doc_ids index when present, or a single bounded scan retaining only
// requested keys on legacy stores lacking the doc_ids index.
func (r *docTargetResolver) resolveExternalIDs(ctx context.Context, targetKeys []string) map[string]string {
	out := make(map[string]string, len(targetKeys))
	if r == nil || r.st == nil || r.st.DocOutlines == nil || len(targetKeys) == 0 {
		return out
	}
	if r.hasDocIDsIndex {
		for _, k := range targetKeys {
			if k == "" {
				continue
			}
			if _, seen := out[k]; seen {
				continue
			}
			out[k] = r.resolveTarget(ctx, "", k)
		}
		return out
	}

	// Legacy store without native doc_ids index: scan DocOutlines once while
	// retaining ONLY entries matching the bounded requested set.
	want := make(map[string]struct{}, len(targetKeys))
	for _, k := range targetKeys {
		if k == "" {
			continue
		}
		if cached, ok := r.resolvedCache[k]; ok {
			out[k] = cached
			continue
		}
		want[k] = struct{}{}
	}
	if len(want) == 0 {
		return out
	}
	_ = doccodec.ForEachJSON(r.st.DocOutlines, 4096, func(_, raw []byte) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		var rec storedDocOutline
		if decodeStoredDocOutline(raw, &rec) != nil || rec.Path == "" {
			return nil
		}
		for _, id := range rec.DocIDs {
			if _, needed := want[id]; !needed {
				continue
			}
			if prev, ok := out[id]; !ok || rec.Path < prev {
				out[id] = rec.Path
			}
		}
		return nil
	})
	for k := range want {
		resolved := out[k]
		if len(r.resolvedCache) < maxDocGraphBFSNodes {
			r.resolvedCache[k] = resolved
		}
	}
	return out
}

func (r *docTargetResolver) resolveExternalID(ctx context.Context, targetKey string) string {
	if r == nil || r.st == nil || r.st.DocOutlines == nil || targetKey == "" {
		return ""
	}
	if r.hasDocIDsIndex {
		ids, err := r.st.DocOutlines.FindByIndexValue("doc_ids", targetKey)
		if err != nil || len(ids) == 0 {
			return ""
		}
		best := ""
		for _, id := range ids {
			var docJSON []byte
			var found bool
			var gErr error
			if r.outlineReader != nil {
				docJSON, r.rawBuf, found, gErr = r.outlineReader.GetIntoJSON(id, r.rawBuf)
			} else {
				docJSON, gErr = doccodec.GetJSON(r.st.DocOutlines, id)
				found = len(docJSON) > 0
			}
			if gErr != nil || !found || len(docJSON) == 0 {
				continue
			}
			var rec storedDocOutline
			if decodeStoredDocOutline(docJSON, &rec) != nil || rec.Path == "" {
				continue
			}
			if best == "" || rec.Path < best {
				best = rec.Path
			}
		}
		return best
	}

	// Legacy store without native doc_ids index: scan for only the requested
	// targetKey with O(1) memory (never materializing a corpus-wide ID map).
	best := ""
	_ = doccodec.ForEachJSON(r.st.DocOutlines, 4096, func(_, raw []byte) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		var rec storedDocOutline
		if decodeStoredDocOutline(raw, &rec) != nil || rec.Path == "" {
			return nil
		}
		for _, id := range rec.DocIDs {
			if id == targetKey && (best == "" || rec.Path < best) {
				best = rec.Path
			}
		}
		return nil
	})
	return best
}

func normalizeDocGraphPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	s = strings.TrimPrefix(s, "./")
	if s == "" {
		return ""
	}
	clean := path.Clean(s)
	if clean == "." {
		return ""
	}
	return clean
}

func normalizeDocGraphTarget(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "arxiv:"):
		rest := strings.TrimSpace(lower[len("arxiv:"):])
		if idx := strings.IndexByte(rest, 'v'); idx > 0 && isAllASCIIZerosToNines(rest[idx+1:]) {
			rest = rest[:idx]
		}
		return "arxiv:" + rest
	case strings.HasPrefix(lower, "https://arxiv.org/abs/"):
		rest := strings.TrimSpace(lower[len("https://arxiv.org/abs/"):])
		rest = strings.TrimSuffix(rest, ".pdf")
		if idx := strings.IndexByte(rest, 'v'); idx > 0 && isAllASCIIZerosToNines(rest[idx+1:]) {
			rest = rest[:idx]
		}
		return "arxiv:" + rest
	case strings.HasPrefix(lower, "doi:"):
		rest := strings.TrimSpace(lower[len("doi:"):])
		return "doi:" + strings.TrimRight(rest, ".,;:'\">!?")
	case strings.HasPrefix(lower, "https://doi.org/"):
		rest := strings.TrimSpace(lower[len("https://doi.org/"):])
		return "doi:" + strings.TrimRight(rest, ".,;:'\">!?")
	case strings.HasPrefix(lower, "http://dx.doi.org/"):
		rest := strings.TrimSpace(lower[len("http://dx.doi.org/"):])
		return "doi:" + strings.TrimRight(rest, ".,;:'\">!?")
	case strings.HasPrefix(lower, "rfc:") || strings.HasPrefix(lower, "rfc ") || strings.HasPrefix(lower, "rfc-"):
		rest := strings.TrimSpace(lower[4:])
		rest = strings.TrimLeft(rest, "0")
		if n, err := strconv.Atoi(rest); err == nil && n > 0 {
			return "rfc:" + strconv.Itoa(n)
		}
		return "rfc:" + rest
	default:
		if strings.HasPrefix(lower, "rfc") && len(lower) > 3 && isAllASCIIZerosToNines(lower[3:]) {
			rest := strings.TrimLeft(lower[3:], "0")
			if n, err := strconv.Atoi(rest); err == nil && n > 0 {
				return "rfc:" + strconv.Itoa(n)
			}
		}
		return normalizeDocGraphPath(s)
	}
}

func isAllASCIIZerosToNines(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
