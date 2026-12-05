package escompat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const (
	maxSearchBodyBytes int64 = 4 << 20 // 4 MiB cap on /_search JSON body
	maxScanDocsCap           = 50000   // bounded scan cap for match_all / filter-only queries
)

// Options configures an ES-compatible HTTP handler.
type Options struct {
	Config        config.Config
	Store         *store.Store
	Engine        *search.Engine
	StoreFn       func() *store.Store
	EngineFn      func() *search.Engine
	WriteFn       func(ctx context.Context, fn func(*store.Store) error) error
	ServeRootStub bool
}

// Handler serves the opt-in Elasticsearch-compatible /_search and /_bulk subset.
type Handler struct {
	cfg           config.Config
	store         *store.Store
	engine        *search.Engine
	storeFn       func() *store.Store
	engineFn      func() *search.Engine
	writeFn       func(ctx context.Context, fn func(*store.Store) error) error
	serveRootStub bool
}

// NewHandler creates a new ES-compatible HTTP handler.
func NewHandler(opts Options) *Handler {
	return &Handler{
		cfg:           opts.Config,
		store:         opts.Store,
		engine:        opts.Engine,
		storeFn:       opts.StoreFn,
		engineFn:      opts.EngineFn,
		writeFn:       opts.WriteFn,
		serveRootStub: opts.ServeRootStub,
	}
}

func (h *Handler) getStore() *store.Store {
	if h == nil {
		return nil
	}
	if h.storeFn != nil {
		return h.storeFn()
	}
	return h.store
}

func (h *Handler) getEngine() *search.Engine {
	if h == nil {
		return nil
	}
	if h.engineFn != nil {
		return h.engineFn()
	}
	if h.engine != nil {
		return h.engine
	}
	if st := h.getStore(); st != nil {
		return search.NewEngine(st)
	}
	return nil
}

// ServeHTTP dispatches ES-compatible routes while never shadowing MCP/daemon endpoints.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// Guard: never shadow core daemon / MCP / dashboard endpoints.
	if path == "/mcp" || path == "/health" || path == "/status" ||
		path == "/dashboard" || strings.HasPrefix(path, "/cli/") || strings.HasPrefix(path, "/api/") {
		http.NotFound(w, r)
		return
	}

	if path == "/" {
		if h.serveRootStub && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			writeJSON(w, http.StatusOK, defaultClusterStub())
			return
		}
		http.NotFound(w, r)
		return
	}

	if path == "/_search" {
		h.handleSearch(w, r, "_all")
		return
	}
	if path == "/_bulk" {
		h.handleBulk(w, r, "")
		return
	}
	if strings.HasSuffix(path, "/_search") {
		idx := strings.Trim(strings.TrimSuffix(path, "/_search"), "/")
		if idx == "" || strings.Contains(idx, "/") {
			writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("invalid search path %q", path))
			return
		}
		h.handleSearch(w, r, idx)
		return
	}
	if strings.HasSuffix(path, "/_bulk") {
		idx := strings.Trim(strings.TrimSuffix(path, "/_bulk"), "/")
		if idx == "" || strings.Contains(idx, "/") {
			writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("invalid bulk path %q", path))
			return
		}
		h.handleBulk(w, r, idx)
		return
	}

	if r.Method == http.MethodPut && strings.HasSuffix(path, "/_mapping") {
		idx := strings.Trim(strings.TrimSuffix(path, "/_mapping"), "/")
		if idx != "" && !strings.Contains(idx, "/") && !strings.HasPrefix(idx, "_") {
			h.handlePutMapping(w, r, idx)
			return
		}
	}
	if r.Method == http.MethodPut && strings.Count(strings.Trim(path, "/"), "/") == 0 {
		idx := strings.Trim(path, "/")
		if idx != "" && !strings.HasPrefix(idx, "_") {
			h.handleCreateIndex(w, r, idx)
			return
		}
	}

	if isUnsupportedESAdminPath(path, r.Method) {
		writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("unsupported Elasticsearch endpoint %s %s", r.Method, path))
		return
	}

	http.NotFound(w, r)
}

func isUnsupportedESAdminPath(path, method string) bool {
	if strings.HasPrefix(path, "/_cluster") ||
		strings.HasPrefix(path, "/_nodes") ||
		strings.HasPrefix(path, "/_cat") ||
		strings.HasPrefix(path, "/_mapping") ||
		strings.HasPrefix(path, "/_mappings") ||
		strings.HasPrefix(path, "/_settings") ||
		strings.HasPrefix(path, "/_aliases") ||
		strings.HasPrefix(path, "/_alias") ||
		strings.HasPrefix(path, "/_pit") ||
		strings.HasPrefix(path, "/_search/scroll") ||
		strings.HasPrefix(path, "/_tasks") ||
		strings.HasPrefix(path, "/_reindex") ||
		strings.HasPrefix(path, "/_ingest") ||
		strings.HasPrefix(path, "/_snapshot") ||
		strings.HasPrefix(path, "/_ilm") ||
		strings.HasPrefix(path, "/_template") ||
		strings.HasPrefix(path, "/_index_template") ||
		strings.HasPrefix(path, "/_scripts") {
		return true
	}
	if strings.HasSuffix(path, "/_mapping") ||
		strings.HasSuffix(path, "/_mappings") ||
		strings.HasSuffix(path, "/_settings") ||
		strings.HasSuffix(path, "/_alias") ||
		strings.HasSuffix(path, "/_aliases") ||
		strings.HasSuffix(path, "/_pit") ||
		strings.HasSuffix(path, "/_open") ||
		strings.HasSuffix(path, "/_close") ||
		strings.HasSuffix(path, "/_refresh") ||
		strings.HasSuffix(path, "/_flush") {
		return true
	}
	if (method == http.MethodPut || method == http.MethodDelete) && strings.Count(strings.Trim(path, "/"), "/") == 0 {
		// Index creation/deletion admin calls like PUT /my_index or DELETE /my_index.
		return true
	}
	return false
}

type targetIndex struct {
	Name string
	Kind string // "repo_chunks", "gh_items", "gh_comments", "repo_symbols", "facts", "es_custom"
	Col  *collections.Collection
}

func resolveTargetIndices(st *store.Store, rawIndex string) ([]targetIndex, error) {
	if st == nil {
		return nil, errors.New("store is unavailable")
	}
	raw := strings.TrimSpace(rawIndex)
	if raw == "" || raw == "_all" || raw == "*" {
		return listAllPresentIndices(st), nil
	}

	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]targetIndex, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			continue
		}
		if name == "_all" || name == "*" {
			for _, t := range listAllPresentIndices(st) {
				if _, dup := seen[t.Name]; !dup {
					seen[t.Name] = struct{}{}
					out = append(out, t)
				}
			}
			continue
		}
		ti, ok := resolveSingleIndex(st, name)
		if !ok {
			return nil, &indexNotFoundError{index: name}
		}
		if _, dup := seen[ti.Name]; !dup {
			seen[ti.Name] = struct{}{}
			out = append(out, ti)
		}
	}
	if len(out) == 0 {
		return nil, &indexNotFoundError{index: raw}
	}
	return out, nil
}

type indexNotFoundError struct {
	index string
}

func (e *indexNotFoundError) Error() string {
	return fmt.Sprintf("no such index [%s]", e.index)
}

func resolveSingleIndex(st *store.Store, name string) (targetIndex, bool) {
	switch name {
	case "repo", store.ColRepoChunks:
		if st.RepoChunks == nil {
			return targetIndex{}, false
		}
		return targetIndex{Name: store.ColRepoChunks, Kind: store.ColRepoChunks, Col: st.RepoChunks}, true
	case store.ColGHItems:
		if st.GHItems == nil {
			return targetIndex{}, false
		}
		return targetIndex{Name: store.ColGHItems, Kind: store.ColGHItems, Col: st.GHItems}, true
	case store.ColGHComments:
		if st.GHComments == nil {
			return targetIndex{}, false
		}
		return targetIndex{Name: store.ColGHComments, Kind: store.ColGHComments, Col: st.GHComments}, true
	case store.ColRepoSymbols:
		if st.RepoSymbols == nil {
			return targetIndex{}, false
		}
		return targetIndex{Name: store.ColRepoSymbols, Kind: store.ColRepoSymbols, Col: st.RepoSymbols}, true
	case store.ColFacts:
		if st.Facts == nil {
			return targetIndex{}, false
		}
		return targetIndex{Name: store.ColFacts, Kind: store.ColFacts, Col: st.Facts}, true
	default:
		if isValidESCollectionName(name) && st.Manager() != nil {
			col, err := st.Manager().OpenCollection(name)
			if err == nil && col != nil {
				return targetIndex{Name: name, Kind: "es_custom", Col: col}, true
			}
		}
		return targetIndex{}, false
	}
}

func listAllPresentIndices(st *store.Store) []targetIndex {
	var out []targetIndex
	if st.RepoChunks != nil {
		out = append(out, targetIndex{Name: store.ColRepoChunks, Kind: store.ColRepoChunks, Col: st.RepoChunks})
	}
	if st.GHItems != nil {
		out = append(out, targetIndex{Name: store.ColGHItems, Kind: store.ColGHItems, Col: st.GHItems})
	}
	if st.GHComments != nil {
		out = append(out, targetIndex{Name: store.ColGHComments, Kind: store.ColGHComments, Col: st.GHComments})
	}
	if st.RepoSymbols != nil {
		out = append(out, targetIndex{Name: store.ColRepoSymbols, Kind: store.ColRepoSymbols, Col: st.RepoSymbols})
	}
	if st.Facts != nil {
		out = append(out, targetIndex{Name: store.ColFacts, Kind: store.ColFacts, Col: st.Facts})
	}
	if mgr := st.Manager(); mgr != nil {
		if metas, err := mgr.ListCollections(); err == nil {
			for _, m := range metas {
				if isValidESCollectionName(m.Name) {
					if col, err := mgr.OpenCollection(m.Name); err == nil && col != nil {
						out = append(out, targetIndex{Name: m.Name, Kind: "es_custom", Col: col})
					}
				}
			}
		}
	}
	return out
}

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request, rawIndex string) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		writeESError(w, http.StatusMethodNotAllowed, "method_not_allowed_exception", "only POST or GET is allowed on /_search")
		return
	}
	if r.URL.Query().Has("scroll") {
		writeESError(w, http.StatusBadRequest, "parsing_exception", "scroll pagination is not supported")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSearchBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeESError(w, http.StatusRequestEntityTooLarge, "content_too_large_exception", "search request body exceeds limit")
			return
		}
		writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("read search body: %v", err))
		return
	}

	req, err := parseSearchRequest(rawBody)
	if err != nil {
		writeESError(w, http.StatusBadRequest, "parsing_exception", err.Error())
		return
	}

	// Support URL query params ?size=&from= if not set in body.
	if qSize := strings.TrimSpace(r.URL.Query().Get("size")); qSize != "" && !req.SizeSet {
		n, convErr := strconv.Atoi(qSize)
		if convErr != nil || n < 0 {
			writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("invalid size query param %q", qSize))
			return
		}
		req.Size = n
	}
	if qFrom := strings.TrimSpace(r.URL.Query().Get("from")); qFrom != "" && req.From == 0 {
		n, convErr := strconv.Atoi(qFrom)
		if convErr != nil || n < 0 {
			writeESError(w, http.StatusBadRequest, "parsing_exception", fmt.Sprintf("invalid from query param %q", qFrom))
			return
		}
		req.From = n
	}
	if err := validateResultWindow(req.From, req.Size, maxResultWindow); err != nil {
		writeESError(w, http.StatusBadRequest, "parsing_exception", err.Error())
		return
	}

	st := h.getStore()
	eng := h.getEngine()
	if st == nil || eng == nil {
		writeESError(w, http.StatusServiceUnavailable, "unavailable_shards_exception", "store or search engine is unavailable")
		return
	}

	targets, err := resolveTargetIndices(st, rawIndex)
	if err != nil {
		var nf *indexNotFoundError
		if errors.As(err, &nf) {
			writeESError(w, http.StatusNotFound, "index_not_found_exception", nf.Error())
			return
		}
		writeESError(w, http.StatusInternalServerError, "internal_server_error", err.Error())
		return
	}

	// Built-in search engine indices clamp native TopK to 100; reject larger
	// result windows explicitly rather than returning empty pages past hit 100.
	const maxBuiltinResultWindow = 100
	for _, t := range targets {
		if t.Kind != "es_custom" {
			if err := validateResultWindow(req.From, req.Size, maxBuiltinResultWindow); err != nil {
				writeESError(w, http.StatusBadRequest, "parsing_exception",
					fmt.Sprintf("Result window is too large for built-in index %q: from + size must be <= %d (es_* indices support up to %d)", t.Name, maxBuiltinResultWindow, maxResultWindow))
				return
			}
			break
		}
	}

	// Reject knn queries cleanly with HTTP 400 when embeddings are disabled.
	if (req.KNN != nil || clauseContainsKNN(req.Query)) && !st.HasEmbedder() {
		writeESError(w, http.StatusBadRequest, "illegal_argument_exception", "knn search requires embeddings to be enabled on this server")
		return
	}

	start := time.Now()
	wantPassage := slicesContain(req.Fields, "_passage")
	respMode := "chunk"
	if wantPassage && !clauseNeedsPostFilter(req.Query) {
		respMode = "passage"
	}

	window := req.From + req.Size
	if window <= 0 {
		window = 10
	}
	fetchK := window * 4
	if fetchK < 50 {
		fetchK = 50
	}
	if clauseNeedsPostFilter(req.Query) {
		fetchK = window * 10
		if fetchK < 100 {
			fetchK = 100
		}
	}
	if fetchK > maxResultWindow {
		fetchK = maxResultWindow
	}

	allHits, totalOverride, truncated, err := executeSearchAcrossTargets(r.Context(), st, eng, targets, req, fetchK, window, respMode)
	if err != nil {
		var badReq *badRequestError
		if errors.As(err, &badReq) {
			writeESError(w, http.StatusBadRequest, badReq.errType, badReq.msg)
			return
		}
		writeESError(w, http.StatusInternalServerError, "internal_server_error", err.Error())
		return
	}

	sort.Slice(allHits, func(i, j int) bool {
		if allHits[i].Score != allHits[j].Score {
			return allHits[i].Score > allHits[j].Score
		}
		if allHits[i].Index != allHits[j].Index {
			return allHits[i].Index < allHits[j].Index
		}
		if allHits[i].ScanOrder > 0 && allHits[j].ScanOrder > 0 && allHits[i].ScanOrder != allHits[j].ScanOrder {
			return allHits[i].ScanOrder < allHits[j].ScanOrder
		}
		return allHits[i].ID < allHits[j].ID
	})

	total := len(allHits)
	if totalOverride > total {
		total = totalOverride
	}
	var maxScore *float64
	if len(allHits) > 0 {
		s := allHits[0].Score
		maxScore = &s
	}

	var page []internalHit
	if req.From < len(allHits) && req.Size > 0 {
		end := req.From + req.Size
		if end > len(allHits) {
			end = len(allHits)
		}
		page = allHits[req.From:end]
	}

	hlTerms := extractHighlightTerms(req.Query, req.KNN)
	esHits := make([]esHit, 0, len(page))
	for _, h := range page {
		eh := esHit{
			Index:     h.Index,
			ID:        h.ID,
			Score:     h.Score,
			Source:    applySourceFilter(h.Source, req.Source),
			Fields:    buildHitFields(h, req.Fields),
			Highlight: buildHitHighlight(h, req.Highlight, hlTerms),
		}
		esHits = append(esHits, eh)
	}

	relation := "eq"
	if truncated {
		relation = "gte"
	}

	resp := esSearchResponse{
		Took:     time.Since(start).Milliseconds(),
		TimedOut: false,
		Shards: esShardsInfo{
			Total:      len(targets),
			Successful: len(targets),
		},
		Hits: esHitsSection{
			Total: esHitsTotal{
				Value:    total,
				Relation: relation,
			},
			MaxScore: maxScore,
			Hits:     esHits,
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

type badRequestError struct {
	errType string
	msg     string
}

func (e *badRequestError) Error() string { return e.msg }

func clauseContainsKNN(c *QueryClause) bool {
	if c == nil {
		return false
	}
	if c.Kind == QueryKNN {
		return true
	}
	if c.Hybrid != nil {
		for _, sub := range c.Hybrid.Queries {
			if clauseContainsKNN(sub) {
				return true
			}
		}
	}
	if c.Bool != nil {
		for _, sub := range c.Bool.Must {
			if clauseContainsKNN(sub) {
				return true
			}
		}
		for _, sub := range c.Bool.Should {
			if clauseContainsKNN(sub) {
				return true
			}
		}
		for _, sub := range c.Bool.Filter {
			if clauseContainsKNN(sub) {
				return true
			}
		}
	}
	return false
}

func executeSearchAcrossTargets(
	ctx context.Context,
	st *store.Store,
	eng *search.Engine,
	targets []targetIndex,
	req *SearchRequest,
	fetchK int,
	minNeeded int,
	respMode string,
) ([]internalHit, int, bool, error) {
	exactCountCap := req.effectiveExactCountCap(minNeeded)

	// Case 1: top-level rank.rrf with both query and knn -> execute both and RRF fuse.
	if req.RankRRF && req.Query != nil && req.KNN != nil {
		lexHits, _, lexTrunc, err := executeClauseAcrossTargets(ctx, st, eng, targets, req.Query, "lexical", fetchK, minNeeded, exactCountCap, respMode, true)
		if err != nil {
			return nil, 0, false, err
		}
		vecHits, vecTrunc, err := executeKNNAcrossTargets(ctx, st, eng, targets, req.KNN, fetchK, minNeeded, respMode)
		if err != nil {
			return nil, 0, false, err
		}
		return fuseRRF([][]internalHit{lexHits, vecHits}, req.RRFK), 0, lexTrunc || vecTrunc, nil
	}

	// Case 2: top-level knn without query (or with match_all).
	if req.KNN != nil && (req.Query == nil || req.Query.Kind == QueryMatchAll) {
		hits, trunc, err := executeKNNAcrossTargets(ctx, st, eng, targets, req.KNN, fetchK, minNeeded, respMode)
		return hits, 0, trunc, err
	}
	if req.KNN != nil {
		return nil, 0, false, &badRequestError{
			errType: "parsing_exception",
			msg:     "combining non-match_all query and top-level knn requires rank.rrf",
		}
	}

	// Case 3: query.hybrid with fusion="rrf".
	if req.Query != nil && req.Query.Kind == QueryHybrid && req.Query.Hybrid != nil {
		hc := req.Query.Hybrid
		if len(hc.Queries) >= 2 {
			lists := make([][]internalHit, 0, len(hc.Queries))
			anyTrunc := false
			for _, sub := range hc.Queries {
				if sub.Kind == QueryKNN && sub.KNN != nil {
					vh, vt, err := executeKNNAcrossTargets(ctx, st, eng, targets, sub.KNN, fetchK, minNeeded, respMode)
					if err != nil {
						return nil, 0, false, err
					}
					anyTrunc = anyTrunc || vt
					lists = append(lists, vh)
					continue
				}
				subMode := "lexical"
				if st.HasEmbedder() && len(hc.Queries) == 1 {
					subMode = "hybrid"
				}
				lh, _, lt, err := executeClauseAcrossTargets(ctx, st, eng, targets, sub, subMode, fetchK, minNeeded, exactCountCap, respMode, true)
				if err != nil {
					return nil, 0, false, err
				}
				anyTrunc = anyTrunc || lt
				lists = append(lists, lh)
			}
			return fuseRRF(lists, hc.RRFK), 0, anyTrunc, nil
		}
		mode := "lexical"
		if st.HasEmbedder() {
			mode = "hybrid"
		}
		if len(hc.Queries) == 1 {
			if hc.Queries[0].Kind == QueryKNN && hc.Queries[0].KNN != nil {
				hits, trunc, err := executeKNNAcrossTargets(ctx, st, eng, targets, hc.Queries[0].KNN, fetchK, minNeeded, respMode)
				return hits, 0, trunc, err
			}
			return executeClauseAcrossTargets(ctx, st, eng, targets, hc.Queries[0], mode, fetchK, minNeeded, exactCountCap, respMode, false)
		}
		synthetic := &QueryClause{Kind: QueryMatch, Query: hc.Query, Operator: "or"}
		return executeClauseAcrossTargets(ctx, st, eng, targets, synthetic, mode, fetchK, minNeeded, exactCountCap, respMode, false)
	}

	// Case 4: top-level rank.rrf with query only -> Mode: "hybrid" when embedder enabled.
	mode := "lexical"
	if req.RankRRF && st.HasEmbedder() {
		mode = "hybrid"
	}

	// Case 5: query is a single knn clause.
	if req.Query != nil && req.Query.Kind == QueryKNN && req.Query.KNN != nil {
		hits, trunc, err := executeKNNAcrossTargets(ctx, st, eng, targets, req.Query.KNN, fetchK, minNeeded, respMode)
		return hits, 0, trunc, err
	}

	return executeClauseAcrossTargets(ctx, st, eng, targets, req.Query, mode, fetchK, minNeeded, exactCountCap, respMode, false)
}

func fuseRRF(lists [][]internalHit, k int) []internalHit {
	if k <= 0 {
		k = 60
	}
	type fused struct {
		hit   internalHit
		score float64
	}
	byKey := make(map[string]*fused)
	for _, list := range lists {
		sort.Slice(list, func(i, j int) bool {
			return list[i].Score > list[j].Score
		})
		for rank, h := range list {
			key := h.Index + "\x00" + h.ID
			contrib := 1.0 / float64(k+rank+1)
			if existing, ok := byKey[key]; ok {
				existing.score += contrib
				if existing.hit.Passage == "" && h.Passage != "" {
					existing.hit.Passage = h.Passage
				}
				if existing.hit.Source == nil && h.Source != nil {
					existing.hit.Source = h.Source
				}
			} else {
				cp := h
				byKey[key] = &fused{hit: cp, score: contrib}
			}
		}
	}
	out := make([]internalHit, 0, len(byKey))
	for _, f := range byKey {
		f.hit.Score = f.score
		out = append(out, f.hit)
	}
	return out
}

func executeKNNAcrossTargets(
	ctx context.Context,
	st *store.Store,
	eng *search.Engine,
	targets []targetIndex,
	knn *KNNClause,
	fetchK int,
	minNeeded int,
	respMode string,
) ([]internalHit, bool, error) {
	if !st.HasEmbedder() {
		return nil, false, &badRequestError{errType: "illegal_argument_exception", msg: "knn search requires embeddings to be enabled on this server"}
	}
	baseK := fetchK
	if knn.K > 0 && knn.K < baseK {
		baseK = knn.K
	}
	targetNeeded := minNeeded
	if targetNeeded < 1 {
		targetNeeded = 1
	}
	var all []internalHit
	anyTruncated := false
	for _, t := range targets {
		curK := baseK
		prevRaw := -1
		for {
			hits, rawTrunc, err := executeKNNOnTarget(ctx, st, eng, t, knn, curK, respMode)
			if err != nil {
				return nil, false, err
			}
			rawCount := len(hits)
			if knn.Filter != nil {
				filtered := make([]internalHit, 0, len(hits))
				for _, h := range hits {
					if matchesFilterClause(h.Source, knn.Filter) {
						filtered = append(filtered, h)
					}
				}
				hits = filtered
			}
			if !rawTrunc || knn.Filter == nil || len(hits) >= targetNeeded || curK >= maxScanDocsCap || (prevRaw >= 0 && rawCount <= prevRaw) {
				if rawTrunc {
					anyTruncated = true
				}
				all = append(all, hits...)
				break
			}
			prevRaw = rawCount
			nextK := curK * 4
			if nextK > maxScanDocsCap {
				nextK = maxScanDocsCap
			}
			curK = nextK
		}
	}
	if knn.K > 0 && len(all) > knn.K {
		sort.SliceStable(all, func(i, j int) bool {
			if all[i].Score != all[j].Score {
				return all[i].Score > all[j].Score
			}
			if all[i].Index != all[j].Index {
				return all[i].Index < all[j].Index
			}
			return all[i].ID < all[j].ID
		})
		all = all[:knn.K]
	}
	return all, anyTruncated, nil
}

func executeKNNOnTarget(
	ctx context.Context,
	st *store.Store,
	eng *search.Engine,
	t targetIndex,
	knn *KNNClause,
	topK int,
	respMode string,
) ([]internalHit, bool, error) {
	// Text-based knn query: route through Engine vector mode for built-in vector collections.
	if len(knn.QueryVector) == 0 && strings.TrimSpace(knn.Query) != "" {
		switch t.Kind {
		case store.ColRepoChunks:
			resp, err := eng.SearchCode(ctx, search.CodeOptions{
				Query:        knn.Query,
				Mode:         "vector",
				TopK:         topK,
				ResponseMode: respMode,
			})
			if err != nil {
				return nil, false, err
			}
			trunc := (resp.Stats != nil && resp.Stats.Truncated) || len(resp.Hits) >= topK
			return convertSearchHits(store.ColRepoChunks, resp.Hits), trunc, nil
		case store.ColGHItems:
			resp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
				Query:        knn.Query,
				Scope:        "all",
				Mode:         "vector",
				TopK:         topK,
				ResponseMode: respMode,
			})
			if err != nil {
				return nil, false, err
			}
			trunc := (resp.Stats != nil && resp.Stats.Truncated) || len(resp.Hits) >= topK
			return filterGHItemHits(resp.Hits), trunc, nil
		case store.ColGHComments:
			resp, err := eng.SearchGitHub(ctx, search.GitHubOptions{
				Query:        knn.Query,
				Scope:        "comments",
				Mode:         "vector",
				TopK:         topK,
				ResponseMode: respMode,
			})
			if err != nil {
				return nil, false, err
			}
			trunc := (resp.Stats != nil && resp.Stats.Truncated) || len(resp.Hits) >= topK
			return convertSearchHits(store.ColGHComments, resp.Hits), trunc, nil
		default:
			return nil, false, nil
		}
	}

	// Explicit query_vector: run vector search directly on vector-indexed collections.
	if t.Col == nil || (t.Kind != store.ColRepoChunks && t.Kind != store.ColGHItems && t.Kind != store.ColGHComments) {
		return nil, false, nil
	}
	wantDims := st.Config().Embedding.Dimensions
	if wantDims > 0 && len(knn.QueryVector) != wantDims {
		return nil, false, &badRequestError{
			errType: "illegal_argument_exception",
			msg:     fmt.Sprintf("knn query_vector dimension mismatch: got %d, want %d", len(knn.QueryVector), wantDims),
		}
	}
	var ids [][]byte
	scores := make(map[string]float64)
	if vResp, vErr := t.Col.SearchVectorIndex(collections.VectorIndexSearchOptions{
		Context:          ctx,
		IndexName:        store.VectorIndexName,
		Query:            knn.QueryVector,
		TopK:             topK,
		IncludeDocuments: false,
	}); vErr == nil && len(vResp.Results) > 0 {
		ids = make([][]byte, len(vResp.Results))
		for i, r := range vResp.Results {
			ids[i] = r.ID
			scores[string(r.ID)] = r.Score
		}
	} else {
		exactRes, err := t.Col.SearchVectorsExact(knn.QueryVector, collections.VectorSearchOptions{
			Field:  knn.Field,
			TopK:   topK,
			Metric: collections.VectorMetricCosine,
		})
		if err != nil {
			return nil, false, err
		}
		if len(exactRes) == 0 {
			return nil, false, nil
		}
		ids = make([][]byte, len(exactRes))
		for i, r := range exactRes {
			ids[i] = r.DocumentID
			scores[string(r.DocumentID)] = 1.0 - float64(r.Distance)
		}
	}
	if len(ids) == 0 {
		return nil, false, nil
	}
	truncated := len(ids) >= topK
	view, err := t.Col.OpenCollectionReadView()
	if err != nil {
		return nil, false, err
	}
	defer view.Close()
	fetched, err := view.FetchDocumentsByID(ids, doccodec.DocumentFetchOptionsExcludingEmbedding(ctx, t.Col))
	if err != nil {
		return nil, false, err
	}
	if err := doccodec.MaterializeFetchResults(t.Col, fetched.Results); err != nil {
		return nil, false, err
	}
	out := make([]internalHit, 0, len(fetched.Results))
	for _, fr := range fetched.Results {
		if !fr.Found || len(fr.Document) == 0 {
			continue
		}
		m, err := decodeLosslessSourceMap(fr.Document)
		if err != nil {
			continue
		}
		idStr := string(fr.ID)
		out = append(out, internalHit{
			Index:  t.Name,
			ID:     idStr,
			Score:  scores[idStr],
			Source: m,
		})
	}
	return out, truncated, nil
}

func executeClauseAcrossTargets(
	ctx context.Context,
	st *store.Store,
	eng *search.Engine,
	targets []targetIndex,
	clause *QueryClause,
	mode string,
	fetchK int,
	minNeeded int,
	exactCountCap int,
	respMode string,
	retainAllSources bool,
) ([]internalHit, int, bool, error) {
	var all []internalHit
	anyTruncated := false
	totalOverride := 0
	retain := retainAllSources || len(targets) > 1
	for _, t := range targets {
		hits, targetTotal, trunc, err := executeClauseOnTarget(ctx, st, eng, t, clause, mode, fetchK, minNeeded, exactCountCap, respMode, retain)
		if err != nil {
			return nil, 0, false, err
		}
		if trunc {
			anyTruncated = true
		}
		if !retain && len(targets) == 1 && targetTotal > 0 {
			totalOverride = targetTotal
		}
		all = append(all, hits...)
	}
	return all, totalOverride, anyTruncated, nil
}

type queryPlan struct {
	isMatchAll bool
	isPhrase   bool
	phrase     string
	slop       int
	textQuery  string
	operator   string
}

func buildQueryPlan(c *QueryClause) queryPlan {
	if c == nil || c.Kind == QueryMatchAll {
		return queryPlan{isMatchAll: true}
	}
	switch c.Kind {
	case QueryMatchPhrase:
		return queryPlan{isPhrase: true, phrase: c.Query, slop: c.Slop}
	case QueryMatch, QueryMultiMatch:
		return queryPlan{textQuery: strings.TrimSpace(c.Query), operator: defaultOpOr(c.Operator)}
	case QuerySimpleQueryString:
		if c.SQS.CanMatchWithoutPositive() {
			return queryPlan{isMatchAll: true}
		}
		if p, ok := c.SQS.SinglePhrase(); ok {
			return queryPlan{isPhrase: true, phrase: p.Text, slop: p.Slop}
		}
		op := c.SQS.DefaultOperator
		if c.SQS.HasOr() {
			op = "or"
		}
		q := strings.TrimSpace(c.SQS.PositiveQuery())
		if q == "" {
			return queryPlan{isMatchAll: true}
		}
		return queryPlan{textQuery: q, operator: defaultOpOr(op)}
	case QueryBool:
		if c.Bool == nil {
			return queryPlan{isMatchAll: true}
		}
		// If there's a single phrase clause in Must (and no other text queries), route to PhraseSearch.
		var textParts []string
		singleOp := "or"
		var singlePhrase *QueryClause
		textClauseCount := 0
		for _, m := range c.Bool.Must {
			switch m.Kind {
			case QueryMatchPhrase:
				textClauseCount++
				singlePhrase = m
				textParts = append(textParts, m.Query)
			case QueryMatch, QueryMultiMatch:
				textClauseCount++
				textParts = append(textParts, m.Query)
				if textClauseCount == 1 {
					singleOp = defaultOpOr(m.Operator)
				}
			case QuerySimpleQueryString:
				if m.SQS.CanMatchWithoutPositive() {
					continue
				}
				textClauseCount++
				if p, ok := m.SQS.SinglePhrase(); ok {
					singlePhrase = &QueryClause{Kind: QueryMatchPhrase, Query: p.Text, Slop: p.Slop}
					textParts = append(textParts, p.Text)
				} else if pq := strings.TrimSpace(m.SQS.PositiveQuery()); pq != "" {
					textParts = append(textParts, pq)
				}
			}
		}
		op := "or"
		if textClauseCount == 1 {
			op = singleOp
		}
		shouldRequired := len(c.Bool.Must) == 0 && len(c.Bool.Filter) == 0 && len(c.Bool.MustNot) == 0
		minShould := 0
		if c.Bool.HasMinimumShouldMatch {
			minShould = c.Bool.MinimumShouldMatch
			shouldRequired = minShould > 0
		} else if shouldRequired && len(c.Bool.Should) > 0 {
			minShould = 1
		}
		if textClauseCount == 1 && singlePhrase != nil && (!shouldRequired || len(c.Bool.Should) == 0) {
			return queryPlan{isPhrase: true, phrase: singlePhrase.Query, slop: singlePhrase.Slop}
		}
		if shouldRequired && len(c.Bool.Should) > 0 {
			nonTextShould := 0
			var shouldTextParts []string
			for _, s := range c.Bool.Should {
				switch s.Kind {
				case QueryMatch, QueryMultiMatch, QueryMatchPhrase:
					shouldTextParts = append(shouldTextParts, s.Query)
				case QuerySimpleQueryString:
					if !s.SQS.CanMatchWithoutPositive() {
						if pq := strings.TrimSpace(s.SQS.PositiveQuery()); pq != "" {
							shouldTextParts = append(shouldTextParts, pq)
							continue
						}
					}
					nonTextShould++
				default:
					nonTextShould++
				}
			}
			// Only use should text clauses to restrict candidates when non-text
			// should clauses cannot independently satisfy minShould.
			if nonTextShould < minShould && len(shouldTextParts) > 0 {
				textParts = append(textParts, shouldTextParts...)
				op = "or"
			}
		}
		q := strings.TrimSpace(strings.Join(textParts, " "))
		if q == "" {
			return queryPlan{isMatchAll: true}
		}
		return queryPlan{textQuery: q, operator: op}
	default:
		// Pure filter clause (term, terms, range, prefix) -> scan + post-filter.
		return queryPlan{isMatchAll: true}
	}
}

func defaultOpOr(op string) string {
	if strings.EqualFold(op, "and") {
		return "and"
	}
	return "or"
}

func clauseNeedsPostFilter(c *QueryClause) bool {
	if c == nil || c.Kind == QueryMatchAll {
		return false
	}
	switch c.Kind {
	case QueryBool:
		if c.Bool == nil {
			return false
		}
		if len(c.Bool.Filter) > 0 || len(c.Bool.MustNot) > 0 {
			return true
		}
		if len(c.Bool.Must) > 1 || len(c.Bool.Should) > 1 {
			return true
		}
		if c.Bool.HasMinimumShouldMatch && c.Bool.MinimumShouldMatch > 0 && len(c.Bool.Should) > 0 {
			return true
		}
		for _, m := range c.Bool.Must {
			if clauseNeedsPostFilter(m) {
				return true
			}
		}
		for _, s := range c.Bool.Should {
			if clauseNeedsPostFilter(s) {
				return true
			}
		}
		return false
	case QueryTerm, QueryTerms, QueryRange, QueryPrefix, QuerySimpleQueryString:
		return true
	case QueryMatch, QueryMultiMatch, QueryMatchPhrase:
		return (c.Field != "" && c.Field != "*") || len(c.Fields) > 0
	default:
		return false
	}
}

func executeClauseOnTarget(
	ctx context.Context,
	st *store.Store,
	eng *search.Engine,
	t targetIndex,
	clause *QueryClause,
	mode string,
	fetchK int,
	minNeeded int,
	exactCountCap int,
	respMode string,
	retainAllSources bool,
) ([]internalHit, int, bool, error) {
	plan := buildQueryPlan(clause)
	if plan.isMatchAll {
		maxDecode := minNeeded
		if retainAllSources {
			maxDecode = 0
		}
		if t.Kind == "es_custom" && t.Col != nil && clause != nil && clause.Kind != QueryMatchAll {
			if hits, totalOverride, trunc, handled, err := tryIndexedESCustomQuery(t.Col, t.Name, maxDecode, exactCountCap, clause); err != nil {
				return nil, 0, false, err
			} else if handled {
				return hits, totalOverride, trunc, nil
			}
		}
		hits, trunc, err := scanCollectionHitsFiltered(t.Col, t.Name, maxScanDocsCap, maxDecode, clause)
		return hits, 0, trunc, err
	}

	needsPostFilter := clauseNeedsPostFilter(clause)
	curFetchK := fetchK
	if curFetchK <= 0 {
		curFetchK = 50
	}
	if curFetchK > maxScanDocsCap {
		curFetchK = maxScanDocsCap
	}
	targetNeeded := minNeeded
	if targetNeeded < 1 {
		targetNeeded = 1
	}

	var preFilterClause *QueryClause
	if needsPostFilter && mode != "hybrid" {
		preFilterClause = clause
	}

	prevRawCount := -1
	for {
		candidates, rawCount, rawTruncated, err := fetchClauseCandidatesOnTarget(ctx, eng, t, plan, mode, curFetchK, respMode, preFilterClause)
		if err != nil {
			return nil, 0, false, err
		}
		var filtered []internalHit
		skipLexicalRecheck := mode == "hybrid" && isPureHybridTextClause(clause)
		if clause == nil || clause.Kind == QueryMatchAll || skipLexicalRecheck {
			filtered = candidates
		} else {
			filtered = make([]internalHit, 0, len(candidates))
			for _, h := range candidates {
				if mode == "hybrid" {
					if matchesHybridPostFilter(h.Source, clause) {
						filtered = append(filtered, h)
					}
				} else if matchesFilterClause(h.Source, clause) {
					filtered = append(filtered, h)
				}
			}
		}
		if !rawTruncated || !needsPostFilter {
			return filtered, 0, rawTruncated, nil
		}
		if len(filtered) >= targetNeeded || curFetchK >= maxScanDocsCap {
			return filtered, 0, true, nil
		}
		if prevRawCount >= 0 && rawCount <= prevRawCount {
			return filtered, 0, true, nil
		}
		prevRawCount = rawCount
		nextFetchK := curFetchK * 4
		if nextFetchK > maxScanDocsCap {
			nextFetchK = maxScanDocsCap
		}
		curFetchK = nextFetchK
	}
}

func fetchClauseCandidatesOnTarget(
	ctx context.Context,
	eng *search.Engine,
	t targetIndex,
	plan queryPlan,
	mode string,
	fetchK int,
	respMode string,
	preFilterClause *QueryClause,
) ([]internalHit, int, bool, error) {
	switch t.Kind {
	case store.ColRepoChunks:
		if plan.isPhrase {
			resp, pErr := eng.PhraseSearch(ctx, search.PhraseOptions{
				Phrase:       plan.phrase,
				Slop:         plan.slop,
				Collection:   "repo",
				TopK:         fetchK,
				ResponseMode: respMode,
			})
			if pErr != nil {
				return nil, 0, false, pErr
			}
			rawCount := len(resp.Hits)
			trunc := (resp.Stats != nil && resp.Stats.Truncated) || rawCount >= fetchK
			return convertSearchHits(store.ColRepoChunks, resp.Hits), rawCount, trunc, nil
		}
		resp, sErr := eng.SearchCode(ctx, search.CodeOptions{
			Query:        plan.textQuery,
			Mode:         mode,
			Operator:     plan.operator,
			TopK:         fetchK,
			ResponseMode: respMode,
		})
		if sErr != nil {
			return nil, 0, false, sErr
		}
		rawCount := len(resp.Hits)
		trunc := (resp.Stats != nil && resp.Stats.Truncated) || rawCount >= fetchK
		return convertSearchHits(store.ColRepoChunks, resp.Hits), rawCount, trunc, nil

	case store.ColGHItems:
		if plan.isPhrase {
			resp, pErr := eng.PhraseSearch(ctx, search.PhraseOptions{
				Phrase:       plan.phrase,
				Slop:         plan.slop,
				Collection:   "gh_items",
				TopK:         fetchK,
				ResponseMode: respMode,
			})
			if pErr != nil {
				return nil, 0, false, pErr
			}
			rawCount := len(resp.Hits)
			trunc := (resp.Stats != nil && resp.Stats.Truncated) || rawCount >= fetchK
			return convertSearchHits(store.ColGHItems, resp.Hits), rawCount, trunc, nil
		}
		issueResp, sErr := eng.SearchGitHub(ctx, search.GitHubOptions{
			Query:        plan.textQuery,
			Scope:        "issues",
			Mode:         mode,
			Operator:     plan.operator,
			TopK:         fetchK,
			ResponseMode: respMode,
		})
		if sErr != nil {
			return nil, 0, false, sErr
		}
		prResp, sErr := eng.SearchGitHub(ctx, search.GitHubOptions{
			Query:        plan.textQuery,
			Scope:        "prs",
			Mode:         mode,
			Operator:     plan.operator,
			TopK:         fetchK,
			ResponseMode: respMode,
		})
		if sErr != nil {
			return nil, 0, false, sErr
		}
		seen := make(map[string]struct{}, len(issueResp.Hits)+len(prResp.Hits))
		merged := make([]internalHit, 0, len(issueResp.Hits)+len(prResp.Hits))
		for _, h := range filterGHItemHits(issueResp.Hits) {
			if _, ok := seen[h.ID]; !ok {
				seen[h.ID] = struct{}{}
				merged = append(merged, h)
			}
		}
		for _, h := range filterGHItemHits(prResp.Hits) {
			if _, ok := seen[h.ID]; !ok {
				seen[h.ID] = struct{}{}
				merged = append(merged, h)
			}
		}
		sort.SliceStable(merged, func(i, j int) bool {
			if merged[i].Score != merged[j].Score {
				return merged[i].Score > merged[j].Score
			}
			return merged[i].ID < merged[j].ID
		})
		rawCount := len(merged)
		trunc := (issueResp.Stats != nil && issueResp.Stats.Truncated) ||
			(prResp.Stats != nil && prResp.Stats.Truncated) ||
			len(issueResp.Hits) >= fetchK || len(prResp.Hits) >= fetchK
		if len(merged) > fetchK {
			merged = merged[:fetchK]
			trunc = true
		}
		return merged, rawCount, trunc, nil

	case store.ColGHComments:
		if plan.isPhrase {
			resp, pErr := eng.PhraseSearch(ctx, search.PhraseOptions{
				Phrase:       plan.phrase,
				Slop:         plan.slop,
				Collection:   "gh_comments",
				TopK:         fetchK,
				ResponseMode: respMode,
			})
			if pErr != nil {
				return nil, 0, false, pErr
			}
			rawCount := len(resp.Hits)
			trunc := (resp.Stats != nil && resp.Stats.Truncated) || rawCount >= fetchK
			return convertSearchHits(store.ColGHComments, resp.Hits), rawCount, trunc, nil
		}
		resp, sErr := eng.SearchGitHub(ctx, search.GitHubOptions{
			Query:        plan.textQuery,
			Scope:        "comments",
			Mode:         mode,
			Operator:     plan.operator,
			TopK:         fetchK,
			ResponseMode: respMode,
		})
		if sErr != nil {
			return nil, 0, false, sErr
		}
		rawCount := len(resp.Hits)
		trunc := (resp.Stats != nil && resp.Stats.Truncated) || rawCount >= fetchK
		return convertSearchHits(store.ColGHComments, resp.Hits), rawCount, trunc, nil

	case store.ColRepoSymbols:
		q := plan.textQuery
		if plan.isPhrase {
			q = plan.phrase
		}
		resp, sErr := eng.SearchSymbols(ctx, search.SymbolOptions{
			Query: q,
			TopK:  fetchK,
		})
		if sErr != nil {
			return nil, 0, false, sErr
		}
		rawCount := len(resp.Hits)
		trunc := rawCount >= fetchK
		return convertSymbolHits(resp.Hits), rawCount, trunc, nil

	case store.ColFacts:
		q := plan.textQuery
		if plan.isPhrase {
			q = plan.phrase
		}
		resp, sErr := eng.QueryFacts(ctx, search.FactQueryOptions{
			Query: q,
			TopK:  fetchK,
		})
		if sErr != nil {
			return nil, 0, false, sErr
		}
		rawCount := len(resp.Hits)
		trunc := rawCount >= fetchK || rawCount >= 100
		return convertFactHits(resp.Hits), rawCount, trunc, nil

	case "es_custom":
		return searchESCustomCollection(ctx, t.Col, t.Name, plan, fetchK, preFilterClause)
	}
	return nil, 0, false, nil
}

func searchESCustomCollection(
	ctx context.Context,
	col *collections.Collection,
	indexName string,
	plan queryPlan,
	fetchK int,
	preFilterClause *QueryClause,
) ([]internalHit, int, bool, error) {
	if col == nil {
		return nil, 0, false, nil
	}
	if plan.isMatchAll {
		hits, trunc, err := scanCollectionHitsFiltered(col, indexName, maxScanDocsCap, fetchK, preFilterClause)
		return hits, len(hits), trunc, err
	}
	probeK := fetchK + 1
	opts := collections.TextSearchOptions{
		IndexName:        store.TextIndexName,
		TopK:             probeK,
		ResultMode:       collections.TextSearchResultModeScoreOnly,
		IncludeDocuments: true,
		DocumentFetchOptions: collections.DocumentFetchOptions{
			Context: ctx,
		},
	}
	if plan.isPhrase {
		opts.Phrase = &collections.TextSearchPhraseQuery{
			Query: plan.phrase,
			Slop:  plan.slop,
		}
	} else {
		opts.Query = plan.textQuery
		if plan.operator == "and" {
			opts.Operator = collections.TextSearchOperatorAND
		} else {
			opts.Operator = collections.TextSearchOperatorOR
		}
	}
	resp, err := col.SearchText(opts)
	if err != nil {
		return nil, 0, false, err
	}
	truncated := len(resp.Results) > fetchK
	results := resp.Results
	if truncated {
		results = results[:fetchK]
	}
	rawCount := len(results)
	if err := doccodec.MaterializeTextResults(col, results); err != nil {
		return nil, 0, false, err
	}
	out := make([]internalHit, 0, len(results))
	for _, r := range results {
		if preFilterClause != nil && len(r.Document) > 0 && !rawJSONMatchesBoolPreFilters(r.Document, preFilterClause) {
			continue
		}
		var m map[string]any
		if len(r.Document) > 0 {
			decoded, dErr := decodeLosslessSourceMap(r.Document)
			if dErr == nil {
				m = decoded
			}
		}
		if m == nil {
			m = map[string]any{}
		}
		out = append(out, internalHit{
			Index:  indexName,
			ID:     string(r.DocumentID),
			Score:  r.Score,
			Source: m,
		})
	}
	return out, rawCount, truncated, nil
}

func scanCollectionHitsFiltered(col *collections.Collection, indexName string, limit int, maxDecodeHits int, clause *QueryClause) ([]internalHit, bool, error) {
	if col == nil {
		return nil, false, nil
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return nil, false, err
	}
	defer reader.Close()

	filterActive := clause != nil && clause.Kind != QueryMatchAll
	var out []internalHit
	scanned := 0
	truncated := false
	_, err = col.ScanDocumentsFunc(limit+1, func(rec collections.DocumentRecord) (bool, error) {
		if scanned >= limit {
			truncated = true
			return false, nil
		}
		raw, mErr := reader.JSON(rec.Document)
		if mErr != nil || len(raw) == 0 {
			return true, nil
		}
		scanned++
		if filterActive {
			if matched, handled := rawJSONMatchesFilterClause(raw, clause); handled {
				if !matched {
					return true, nil
				}
				var m map[string]any
				if maxDecodeHits <= 0 || len(out) < maxDecodeHits {
					decoded, dErr := decodeLosslessSourceMap(raw)
					if dErr != nil {
						return true, nil
					}
					m = decoded
				}
				out = append(out, internalHit{
					Index:  indexName,
					ID:     string(rec.ID),
					Score:  1.0,
					Source: m,
				})
				return true, nil
			}
			if !rawJSONMatchesBoolPreFilters(raw, clause) {
				return true, nil
			}
		} else if maxDecodeHits > 0 && len(out) >= maxDecodeHits {
			// ScanDocumentsFunc yields records in ascending primary-key ID order,
			// so hits beyond maxDecodeHits (from+size) cannot appear in the page
			// and only need their ID/count retained for total hits.
			out = append(out, internalHit{
				Index: indexName,
				ID:    string(rec.ID),
				Score: 1.0,
			})
			return true, nil
		}
		m, dErr := decodeLosslessSourceMap(raw)
		if dErr != nil {
			return true, nil
		}
		if filterActive && !matchesFilterClause(m, clause) {
			return true, nil
		}
		if maxDecodeHits > 0 && len(out) >= maxDecodeHits {
			m = nil
		}
		out = append(out, internalHit{
			Index:  indexName,
			ID:     string(rec.ID),
			Score:  1.0,
			Source: m,
		})
		return true, nil
	})
	return out, truncated, err
}

func convertSearchHits(indexName string, hits []search.Hit) []internalHit {
	out := make([]internalHit, 0, len(hits))
	for _, h := range hits {
		src := hitToSourceMap(h)
		id := h.ID
		if id == "" {
			id = h.Path
		}
		out = append(out, internalHit{
			Index:   indexName,
			ID:      id,
			Score:   h.Score,
			Source:  src,
			Passage: h.Passage,
			Snippet: h.Snippet,
		})
	}
	return out
}

func filterGHItemHits(hits []search.Hit) []internalHit {
	out := make([]internalHit, 0, len(hits))
	for _, h := range hits {
		if h.Source == "comment" {
			continue
		}
		src := hitToSourceMap(h)
		out = append(out, internalHit{
			Index:   store.ColGHItems,
			ID:      h.ID,
			Score:   h.Score,
			Source:  src,
			Passage: h.Passage,
			Snippet: h.Snippet,
		})
	}
	return out
}

func hitToSourceMap(h search.Hit) map[string]any {
	m := make(map[string]any, 16)
	if h.Title != "" {
		m["title"] = h.Title
	}
	if h.Path != "" {
		m["path"] = h.Path
	}
	if h.Ext != "" {
		m["ext"] = h.Ext
	}
	if h.Lang != "" {
		m["lang"] = h.Lang
	}
	if h.Heading != "" {
		m["heading"] = h.Heading
	}
	if h.StartLine > 0 {
		m["start_line"] = h.StartLine
	}
	if h.EndLine > 0 {
		m["end_line"] = h.EndLine
	}
	if h.StartPage > 0 {
		m["start_page"] = h.StartPage
	}
	if h.EndPage > 0 {
		m["end_page"] = h.EndPage
	}
	if h.Number > 0 {
		m["number"] = h.Number
	}
	if h.State != "" {
		m["state"] = h.State
	}
	if h.Author != "" {
		m["author"] = h.Author
	}
	if h.Source != "" {
		m["source"] = h.Source
	}
	if h.CommentKind != "" {
		m["comment_kind"] = h.CommentKind
	}
	if len(h.Labels) > 0 {
		m["labels"] = h.Labels
	}
	if h.URL != "" {
		m["url"] = h.URL
	}
	if h.UpdatedAt != "" {
		m["updated_at"] = h.UpdatedAt
	}
	if h.Body != "" {
		m["body"] = h.Body
	} else if h.Passage != "" {
		m["body"] = h.Passage
	} else if h.Snippet != "" {
		m["body"] = h.Snippet
	}
	if h.Snippet != "" {
		m["snippet"] = h.Snippet
	}
	return m
}

func convertSymbolHits(hits []search.SymbolHit) []internalHit {
	out := make([]internalHit, 0, len(hits))
	for i, h := range hits {
		id := fmt.Sprintf("%s:%d:%s", h.Path, h.StartLine, h.Name)
		score := h.Score
		if score == 0 {
			score = float64(len(hits) - i)
		}
		src := map[string]any{
			"name":           h.Name,
			"qualified_name": h.QualifiedName,
			"kind":           h.Kind,
			"lang":           h.Lang,
			"path":           h.Path,
			"top_dir":        h.TopDir,
			"start_line":     h.StartLine,
			"end_line":       h.EndLine,
			"sig":            h.Sig,
			"is_def":         h.IsDef,
			"is_exported":    h.IsExported,
		}
		if h.Body != "" {
			src["body"] = h.Body
		}
		out = append(out, internalHit{
			Index:  store.ColRepoSymbols,
			ID:     id,
			Score:  score,
			Source: src,
		})
	}
	return out
}

func convertFactHits(hits []search.FactHit) []internalHit {
	out := make([]internalHit, 0, len(hits))
	for i, h := range hits {
		id := fmt.Sprintf("%s:%s:%s:%d", h.Namespace, h.SubjectID, h.Attr, h.RowNum)
		score := h.Score
		if score == 0 {
			score = float64(len(hits) - i)
		}
		src := map[string]any{
			"namespace":  h.Namespace,
			"source":     h.Source,
			"subject_id": h.SubjectID,
			"attr":       h.Attr,
			"value":      h.Value,
			"row_num":    h.RowNum,
		}
		if h.ValueNum != nil {
			src["value_num"] = *h.ValueNum
		}
		out = append(out, internalHit{
			Index:  store.ColFacts,
			ID:     id,
			Score:  score,
			Source: src,
		})
	}
	return out
}

func extractHighlightTerms(q *QueryClause, knn *KNNClause) []string {
	var out []string
	var walk func(*QueryClause)
	walk = func(c *QueryClause) {
		if c == nil {
			return
		}
		switch c.Kind {
		case QueryMatch, QueryMultiMatch, QueryMatchPhrase:
			if c.Query != "" {
				out = append(out, c.Query)
			}
		case QuerySimpleQueryString:
			if c.SQS != nil {
				out = append(out, c.SQS.PositiveTerms()...)
			}
		case QueryBool:
			if c.Bool != nil {
				for _, m := range c.Bool.Must {
					walk(m)
				}
				for _, s := range c.Bool.Should {
					walk(s)
				}
			}
		case QueryHybrid:
			if c.Hybrid != nil {
				if c.Hybrid.Query != "" {
					out = append(out, c.Hybrid.Query)
				}
				for _, sub := range c.Hybrid.Queries {
					walk(sub)
				}
			}
		}
	}
	walk(q)
	if knn != nil && knn.Query != "" {
		out = append(out, knn.Query)
	}
	return out
}

func slicesContain(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func isPureHybridTextClause(c *QueryClause) bool {
	if c == nil {
		return true
	}
	switch c.Kind {
	case QueryMatch, QueryMultiMatch, QueryHybrid:
		return true
	default:
		return false
	}
}

// matchesHybridPostFilter evaluates non-text filter constraints (filter,
// must_not, and non-text must/should predicates) while allowing vector-only
// candidates to survive lexical text clauses during hybrid retrieval.
func matchesHybridPostFilter(src map[string]any, c *QueryClause) bool {
	if c == nil || c.Kind == QueryMatchAll || isPureHybridTextClause(c) {
		return true
	}
	if c.Kind != QueryBool || c.Bool == nil {
		return matchesFilterClause(src, c)
	}
	for _, f := range c.Bool.Filter {
		if !matchesFilterClause(src, f) {
			return false
		}
	}
	for _, mn := range c.Bool.MustNot {
		if matchesFilterClause(src, mn) {
			return false
		}
	}
	for _, m := range c.Bool.Must {
		if isPureHybridTextClause(m) {
			continue
		}
		if !matchesFilterClause(src, m) {
			return false
		}
	}
	minShould := 0
	if c.Bool.HasMinimumShouldMatch {
		minShould = c.Bool.MinimumShouldMatch
	} else if len(c.Bool.Should) > 0 && len(c.Bool.Must) == 0 && len(c.Bool.Filter) == 0 {
		minShould = 1
	}
	if len(c.Bool.Should) > 0 && minShould > 0 {
		hasTextShould := false
		matched := 0
		for _, s := range c.Bool.Should {
			if isPureHybridTextClause(s) {
				hasTextShould = true
				continue
			}
			if matchesFilterClause(src, s) {
				matched++
			}
		}
		if !hasTextShould && matched < minShould {
			return false
		}
	}
	return true
}
