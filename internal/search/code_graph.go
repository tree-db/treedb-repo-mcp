package search

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// CodeGraphOptions configures Engine.CodeGraph / the code_graph MCP tool.
type CodeGraphOptions struct {
	Symbol       string   `json:"symbol,omitempty"`        // target symbol name or qualified name (e.g. "SearchSymbols" or "Engine.SearchSymbols")
	Symbols      []string `json:"symbols,omitempty"`       // batch root symbols (up to 8, used with mode="call_tree"|"summary")
	Name         string   `json:"name,omitempty"`          // alias for symbol
	Query        string   `json:"query,omitempty"`         // alias for symbol
	Target       string   `json:"target,omitempty"`        // destination symbol for mode="call_path"
	Path         string   `json:"path,omitempty"`          // optional file path filter/disambiguator (or HTTP route path for mode="contracts")
	PathPrefix   string   `json:"path_prefix,omitempty"`   // optional directory/path prefix filter (or HTTP route prefix for mode="contracts")
	Method       string   `json:"method,omitempty"`        // optional HTTP method filter for mode="contracts" (GET, POST, ...)
	Ref          string   `json:"ref,omitempty"`           // optional git commit SHA/ref for commit-exact fail-closed traversal
	Mode         string   `json:"mode,omitempty"`          // summary (default) | call_tree | callers | callees | blast_radius | impact | call_path | contracts
	Depth        int      `json:"depth,omitempty"`         // blast_radius/call_tree: 1..3 (default 2); call_path: 1..6 (default 5)
	IncludeBody  bool     `json:"include_body,omitempty"`  // attach target symbol source body
	IncludeTests *bool    `json:"include_tests,omitempty"` // default true; set false to hide test-file callers
	SummaryOnly  bool     `json:"summary_only,omitempty"`  // blast_radius/impact: return compact by_depth_counts/total/truncated without node lists
	TopK         int      `json:"top_k,omitempty"`         // max callers/callees/impact nodes (default 25, max 100)
}

// CodeGraphEdgeHit represents one AST call site in the call graph.
type CodeGraphEdgeHit struct {
	CallerName          string `json:"caller_name,omitempty"`
	CallerQualifiedName string `json:"caller_qualified_name,omitempty"`
	CallerKind          string `json:"caller_kind,omitempty"`
	CallerStartLine     int    `json:"caller_start_line,omitempty"`
	CallerEndLine       int    `json:"caller_end_line,omitempty"`
	CalleeName          string `json:"callee_name,omitempty"`
	CalleeQualifiedName string `json:"callee_qualified_name,omitempty"`
	Kind                string `json:"kind,omitempty"`
	Lang                string `json:"lang,omitempty"`
	Path                string `json:"path"`
	Line                int    `json:"line"`
	Snippet             string `json:"snippet,omitempty"`
	IsTest              bool   `json:"is_test,omitempty"`
	Hop                 int    `json:"hop,omitempty"`
	TargetDefSymbol     string `json:"target_def_symbol,omitempty"`
	TargetDefPath       string `json:"target_def_path,omitempty"`
	TargetDefLine       int    `json:"target_def_line,omitempty"`
}

// ImpactSummary summarizes the blast radius of changing a symbol.
type ImpactSummary struct {
	Depth                  int            `json:"depth"`
	TotalImpactedSymbols   int            `json:"total_impacted_symbols"`
	TotalImpactedCallSites int            `json:"total_impacted_call_sites,omitempty"`
	Total                  int            `json:"total,omitempty"`
	ByDepthCounts          map[string]int `json:"by_depth_counts,omitempty"`
	ImpactedFiles          []string       `json:"impacted_files,omitempty"`
	ImpactedTestFiles      []string       `json:"impacted_test_files,omitempty"`
	ExportedEntrypoints    []string       `json:"exported_entrypoints,omitempty"`
	Truncated              bool           `json:"truncated,omitempty"`
}

// CallPathStep is one directed hop along a call path or call tree.
type CallPathStep struct {
	Hop        int    `json:"hop"`
	From       string `json:"from"`
	To         string `json:"to"`
	Path       string `json:"path"`
	Line       int    `json:"line"`
	TargetPath string `json:"target_path,omitempty"`
	TargetLine int    `json:"target_line,omitempty"`
	Snippet    string `json:"snippet,omitempty"`
}

// CodeGraphResponse is returned by Engine.CodeGraph.
type CodeGraphResponse struct {
	Repo           string                `json:"repo,omitempty"`
	Symbol         string                `json:"symbol,omitempty"`
	Target         string                `json:"target,omitempty"`
	Mode           string                `json:"mode"`
	ElapsedMs      float64               `json:"elapsed_ms"`
	Snapshot       *SnapshotInfo         `json:"snapshot,omitempty"`
	Definitions    []SymbolHit           `json:"definitions,omitempty"`
	Callers        []CodeGraphEdgeHit    `json:"callers,omitempty"`
	Callees        []CodeGraphEdgeHit    `json:"callees,omitempty"`
	CallTree       []CallPathStep        `json:"call_tree,omitempty"`
	BlastRadius    []CodeGraphEdgeHit    `json:"blast_radius,omitempty"`
	Impact         *ImpactSummary        `json:"impact,omitempty"`
	CallPath       []CallPathStep        `json:"call_path,omitempty"`
	PathFound      *bool                 `json:"path_found,omitempty"`
	Contracts      *ContractMatchReport  `json:"contracts,omitempty"`
	ContractLookup *ContractLookupResult `json:"contract_lookup,omitempty"`
	Notes          []string              `json:"notes,omitempty"`
}

// MarshalJSON preserves compact omitempty behavior for unrelated fields while
// always emitting an explicit "callers": [] when mode == "callers" has no hits.
func (r CodeGraphResponse) MarshalJSON() ([]byte, error) {
	type alias CodeGraphResponse
	if r.Mode == "callers" && len(r.Callers) == 0 {
		type callersWire struct {
			alias
			Callers []CodeGraphEdgeHit `json:"callers"`
		}
		return jsoncodec.Marshal(callersWire{
			alias:   alias(r),
			Callers: []CodeGraphEdgeHit{},
		})
	}
	return jsoncodec.Marshal(alias(r))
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
	CallerName          string                          `json:"cn"`
	CallerLower         string                          `json:"cl"`
	CallerQualifiedName string                          `json:"cq"`
	CallerKind          string                          `json:"ck"`
	CallerStartLine     int                             `json:"cs"`
	CallerEndLine       int                             `json:"ce"`
	Lang                string                          `json:"lg"`
	Path                string                          `json:"p"`
	TopDir              string                          `json:"td"`
	ChunkParent         string                          `json:"chunk_parent"`
	Callees             []string                        `json:"callees"`
	CallsRaw            map[string]jsoncodec.RawMessage `json:"m"`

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
	if decodeStoredPackedCalls(raw, &calls) != nil {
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

const (
	maxCallerMemoEntries    = 256
	maxCallerMemoBytes      = 2 << 20   // 2 MiB aggregate per-request caller memo cap
	maxCallerMemoEntryBytes = 256 << 10 // 256 KiB per-symbol caller memo cap
)

type callerMemoKey struct {
	symLower         string
	isQualified      bool
	includeTests     bool
	callerPathPrefix string
}

type edgeQueryCtx struct {
	view                    *collections.CollectionReadView
	nativeView              *store.NativeGraphView
	packedV2                bool
	masked                  map[string]struct{}
	maskedIDs               map[string]struct{}
	ov                      *commitOverlay
	docCache                map[string]*storedCallerEdgesDoc
	callerMemo              map[callerMemoKey][]CodeGraphEdgeHit
	callerMemoBytes         int64
	maxCallerMemoBytes      int64
	maxCallerMemoEntryBytes int64
	calleePathPrefix        string
	callerPathPrefix        string
}

func (eqc *edgeQueryCtx) effectiveMaxCallerMemoBytes() int64 {
	if eqc != nil && eqc.maxCallerMemoBytes > 0 {
		return eqc.maxCallerMemoBytes
	}
	return maxCallerMemoBytes
}

func (eqc *edgeQueryCtx) effectiveMaxCallerMemoEntryBytes() int64 {
	if eqc != nil && eqc.maxCallerMemoEntryBytes > 0 {
		return eqc.maxCallerMemoEntryBytes
	}
	return maxCallerMemoEntryBytes
}

func estimateCallerMemoEntryBytes(key callerMemoKey, hits []CodeGraphEdgeHit) int64 {
	total := int64(unsafe.Sizeof(key)) + int64(unsafe.Sizeof(hits)) + 32
	total += int64(len(key.symLower) + len(key.callerPathPrefix))
	total += int64(cap(hits)) * int64(unsafe.Sizeof(CodeGraphEdgeHit{}))
	for i := range hits {
		h := &hits[i]
		total += int64(len(h.CallerName) +
			len(h.CallerQualifiedName) +
			len(h.CallerKind) +
			len(h.CalleeName) +
			len(h.CalleeQualifiedName) +
			len(h.Kind) +
			len(h.Lang) +
			len(h.Path) +
			len(h.Snippet) +
			len(h.TargetDefSymbol) +
			len(h.TargetDefPath))
	}
	return total
}

// equalFoldMemoKey canonicalizes pure-ASCII symbol names to lowercase so ASCII
// case variants (e.g. "Store.Close" and "store.close") share one memo entry,
// while preserving the exact input string whenever any non-ASCII byte (>= 0x80)
// is present so distinct Unicode symbols under strings.EqualFold (such as 'I'
// vs 'İ', both of which strings.ToLower maps to "i") never collide.
func equalFoldMemoKey(sym string) string {
	hasUpper := false
	for i := 0; i < len(sym); i++ {
		b := sym[i]
		if b >= 0x80 {
			return sym
		}
		if b >= 'A' && b <= 'Z' {
			hasUpper = true
		}
	}
	if !hasUpper {
		return sym
	}
	buf := make([]byte, len(sym))
	for i := 0; i < len(sym); i++ {
		b := sym[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		buf[i] = b
	}
	return string(buf)
}

// CallerMemoProbeReport summarizes request-scoped callerMemo retention after a
// sequence of unlimited lookupCallers queries on a single edgeQueryCtx.
type CallerMemoProbeReport struct {
	MemoizedSymbols map[string]bool
	MemoEntries     int
	MemoBytes       int64
	ReturnedCounts  map[string]int
}

// ProbeCallerMemoBudget runs unlimited lookupCallers queries against a single
// request-scoped edgeQueryCtx configured with optional byte caps (0 uses
// package defaults) and reports which symbols were retained in callerMemo.
func (e *Engine) ProbeCallerMemoBudget(
	ctx context.Context,
	syms []string,
	includeTests bool,
	maxTotalBytes, maxEntryBytes int64,
) (CallerMemoProbeReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	eqc, closeEQC, err := e.openReviewEdgeQueryCtx(nil)
	if err != nil {
		return CallerMemoProbeReport{}, err
	}
	if closeEQC != nil {
		defer closeEQC()
	}
	if eqc == nil {
		eqc = &edgeQueryCtx{}
	}
	eqc.maxCallerMemoBytes = maxTotalBytes
	eqc.maxCallerMemoEntryBytes = maxEntryBytes

	rep := CallerMemoProbeReport{
		MemoizedSymbols: make(map[string]bool, len(syms)),
		ReturnedCounts:  make(map[string]int, len(syms)),
	}
	for _, sym := range syms {
		hits, callErr := e.lookupCallers(ctx, sym, includeTests, 0, eqc)
		if callErr != nil {
			return CallerMemoProbeReport{}, callErr
		}
		rep.ReturnedCounts[sym] = len(hits)
	}
	for k := range eqc.callerMemo {
		rep.MemoizedSymbols[k.symLower] = true
	}
	rep.MemoEntries = len(eqc.callerMemo)
	rep.MemoBytes = eqc.callerMemoBytes
	return rep, nil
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

func hasSymQual(sym string) bool {
	_, _, ok := store.SplitQualifiedSymbolName(sym)
	return ok
}

func bareSymbolName(sym string) string {
	return store.BareSymbolName(sym)
}

func forEachEdgeDocWithView(ctx context.Context, col *collections.Collection, view *collections.CollectionReadView, ids [][]byte, fn func(storedEdgeDoc)) error {
	if len(ids) == 0 || view == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fetchOpts := excludeEmbeddingFetchOpts(ctx, col)
	for start := 0; start < len(ids); start += edgeFetchBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+edgeFetchBatchSize, len(ids))
		resp, err := view.FetchDocumentsByID(ids[start:end], fetchOpts)
		if err != nil {
			return err
		}
		if err := doccodec.MaterializeFetchResults(col, resp.Results); err != nil {
			return err
		}
		for _, r := range resp.Results {
			if !r.Found || len(r.Document) == 0 {
				continue
			}
			var doc storedEdgeDoc
			if decodeStoredEdgeDoc(r.Document, &doc) != nil {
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

// Store returns the underlying TreeDB store for cross-repo operations.
func (e *Engine) Store() *store.Store {
	if e == nil {
		return nil
	}
	return e.store
}

// CodeGraphContracts runs mode="contracts" across one or more repository stores,
// returning either a specific endpoint lookup (when path or an HTTP path/ID query
// is provided) or a matched provider <-> consumer bridge report (optionally
// filtered by method and path_prefix).
func CodeGraphContracts(ctx context.Context, stores []RepoContractStore, opts CodeGraphOptions) (CodeGraphResponse, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CodeGraphResponse{}, err
	}
	if ref := strings.TrimSpace(opts.Ref); ref != "" {
		hasOverlay := false
		for _, rs := range stores {
			if rs.Overlay != nil {
				hasOverlay = true
				break
			}
		}
		if !hasOverlay {
			return CodeGraphResponse{}, fmt.Errorf("code_graph mode=contracts does not support ref %q yet; omit ref to query indexed contracts", ref)
		}
	}
	normalizeContractInput := func(s string) string {
		if strings.HasPrefix(s, "http::") {
			return s
		}
		return strings.TrimSpace(s)
	}
	sym := normalizeContractInput(opts.Symbol)
	if sym == "" {
		sym = normalizeContractInput(opts.Name)
	}
	if sym == "" {
		sym = normalizeContractInput(opts.Query)
	}
	method := strings.TrimSpace(opts.Method)
	rawPath := normalizeContractInput(opts.Path)
	pathPrefix := strings.TrimSpace(opts.PathPrefix)
	if rawPath == "" && sym != "" {
		if strings.HasPrefix(sym, "http::") || strings.HasPrefix(sym, "/") {
			rawPath = sym
		} else if parts := strings.Fields(sym); len(parts) == 2 && strings.HasPrefix(parts[1], "/") {
			if method == "" {
				method = parts[0]
			}
			rawPath = parts[1]
		}
	}

	topK := opts.TopK
	if topK > 100 {
		topK = 100
	}

	resp := CodeGraphResponse{
		Symbol: sym,
		Mode:   "contracts",
	}

	if rawPath != "" {
		lookup, err := LookupContract(stores, method, rawPath)
		if err != nil {
			return CodeGraphResponse{}, err
		}
		if topK > 0 {
			if len(lookup.Providers) > topK {
				lookup.Providers = lookup.Providers[:topK]
			}
			if len(lookup.Consumers) > topK {
				lookup.Consumers = lookup.Consumers[:topK]
			}
			if len(lookup.Bridges) > topK {
				lookup.Bridges = lookup.Bridges[:topK]
			}
		}
		resp.ContractLookup = &lookup
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}

	report, err := CrossRepoContractBridges(stores, CrossRepoMatchOptions{
		PathPrefix: pathPrefix,
		Method:     method,
	})
	if err != nil {
		return CodeGraphResponse{}, err
	}
	if topK > 0 {
		if len(report.Bridges) > topK {
			report.Bridges = report.Bridges[:topK]
		}
		if len(report.UnmatchedProviders) > topK {
			report.UnmatchedProviders = report.UnmatchedProviders[:topK]
		}
		if len(report.UnmatchedConsumers) > topK {
			report.UnmatchedConsumers = report.UnmatchedConsumers[:topK]
		}
	}
	resp.Contracts = &report
	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

// CodeGraph traverses the AST call graph for a symbol, supporting callers,
// callees, multi-hop blast_radius/impact, shortest call_path, contracts, and
// one-shot summary modes with optional commit-pinned fail-closed ref overlays.
func (e *Engine) CodeGraph(ctx context.Context, opts CodeGraphOptions) (CodeGraphResponse, error) {
	start := time.Now()
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "contracts" {
		if ctx == nil {
			ctx = context.Background()
		}
		if err := ctx.Err(); err != nil {
			return CodeGraphResponse{}, err
		}
		if e == nil || e.store == nil {
			return CodeGraphResponse{Mode: "contracts"}, errors.New("store is unavailable")
		}
		if strings.TrimSpace(opts.Ref) != "" {
			for attempt := 0; attempt < 2; attempt++ {
				ov, err := e.resolveCommitOverlay(ctx, opts.Ref)
				if err != nil {
					return CodeGraphResponse{Mode: "contracts"}, err
				}
				resp, err := CodeGraphContracts(ctx, []RepoContractStore{{Store: e.store, Overlay: ov}}, opts)
				if err != nil {
					return CodeGraphResponse{}, err
				}
				if !e.verifyOverlayBaseStable(ov) {
					if attempt == 0 {
						continue
					}
					return CodeGraphResponse{Mode: "contracts"}, errors.New("commit-pinned ref failed closed: base index changed concurrently during query; retry")
				}
				resp.Snapshot = ov.stampSnapshot(e.currentSnapshot())
				resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
				return resp, nil
			}
		}
		resp, err := CodeGraphContracts(ctx, []RepoContractStore{{Store: e.store}}, opts)
		if err != nil {
			return CodeGraphResponse{}, err
		}
		resp.Snapshot = e.currentSnapshot()
		resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return resp, nil
	}
	sym := strings.TrimSpace(opts.Symbol)
	if sym == "" {
		sym = strings.TrimSpace(opts.Name)
	}
	if sym == "" {
		sym = strings.TrimSpace(opts.Query)
	}
	nonEmptySymbols := 0
	for _, s := range opts.Symbols {
		if t := strings.TrimSpace(s); t != "" {
			nonEmptySymbols++
			if sym == "" {
				sym = t
			}
		}
	}
	if sym == "" {
		return CodeGraphResponse{}, errors.New("symbol is required")
	}
	opts.Symbol = sym
	if mode == "" {
		if nonEmptySymbols > 1 {
			mode = "call_tree"
		} else {
			mode = "summary"
		}
	} else if nonEmptySymbols > 1 && mode != "call_tree" {
		return CodeGraphResponse{}, errors.New("batch symbols requires mode=call_tree (or omit mode)")
	}
	switch mode {
	case "summary", "call_tree", "callers", "callees", "blast_radius", "impact", "call_path":
	default:
		return CodeGraphResponse{}, fmt.Errorf("unsupported mode %q (want summary, call_tree, callers, callees, blast_radius, impact, call_path, or contracts)", opts.Mode)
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
	pathPrefix := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(opts.PathPrefix)), "./")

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
		masked:           masked,
		ov:               ov,
		callerPathPrefix: pathPrefix,
	}
	if mode != "call_tree" {
		eqc.calleePathPrefix = pathPrefix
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
	if mode == "summary" || (mode == "blast_radius" && !opts.SummaryOnly) || opts.IncludeBody {
		defTopK := 5
		if pathFilter != "" {
			defTopK = 50
		}
		defOpts := SymbolOptions{
			Name:        sym,
			PathPrefix:  pathPrefix,
			Ref:         opts.Ref,
			DefsOnly:    true,
			IncludeBody: opts.IncludeBody,
			TopK:        defTopK,
		}
		if symRes, err := e.SearchSymbols(ctx, defOpts); err == nil && len(symRes.Hits) > 0 {
			for _, h := range symRes.Hits {
				if !matchesPathFilter(h.Path, pathFilter) || (pathPrefix != "" && !strings.HasPrefix(h.Path, pathPrefix)) {
					continue
				}
				resp.Definitions = append(resp.Definitions, h)
				if len(resp.Definitions) >= 5 {
					break
				}
			}
			if len(resp.Definitions) == 0 && pathFilter == "" && pathPrefix == "" {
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
		if len(resp.Callers) == 0 {
			resp.Notes = append(resp.Notes, "no call edges found; for type-only references, dynamic dispatch, or string/config mentions, try phrase_search")
		}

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
		nodes, summary, err := e.computeBlastRadius(ctx, sym, depth, topK, includeTests, opts.SummaryOnly, eqc)
		if err != nil {
			return resp, err
		}
		if !opts.SummaryOnly {
			resp.BlastRadius = nodes
		}
		resp.Impact = summary
		if summary != nil && summary.TotalImpactedSymbols == 0 {
			resp.Notes = append(resp.Notes, "no impacted callers found in call graph; for type-only references, dynamic dispatch, or string/config mentions, try phrase_search")
		}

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
		_, impact, err := e.computeBlastRadius(ctx, sym, depth, topK, includeTests, false, eqc)
		if err == nil {
			resp.Impact = impact
		}

	case "call_tree":
		roots := make([]string, 0, len(opts.Symbols)+1)
		seenRoots := make(map[string]struct{}, len(opts.Symbols)+1)
		addRoot := func(s string) {
			s = strings.TrimSpace(s)
			if s == "" {
				return
			}
			if _, ok := seenRoots[s]; ok {
				return
			}
			seenRoots[s] = struct{}{}
			roots = append(roots, s)
		}
		addRoot(sym)
		for _, s := range opts.Symbols {
			addRoot(s)
			if len(roots) >= 8 {
				break
			}
		}

		maxDepth := opts.Depth
		if maxDepth <= 0 {
			maxDepth = 2
		}
		if maxDepth > 3 {
			maxDepth = 3
		}
		callerLimit := max(topK, 20)
		if callerLimit > 32 {
			callerLimit = 32
		}
		treeCap := 45
		defSeen := make(map[string]struct{}, 16)
		callerSeen := make(map[string]struct{}, 32)
		callerFileCounts := make(map[string]int, 24)
		stepSeen := make(map[string]int, 48)
		impactedFiles := make(map[string]struct{}, 24)

		for _, root := range roots {
			type expandedRoot struct {
				sym  string
				path string
			}
			expandedRoots := []expandedRoot{{sym: root}}
			seenExpanded := map[string]struct{}{root + "\x00": {}}
			addExpanded := func(s, defPath string) {
				s = strings.TrimSpace(s)
				if s == "" {
					return
				}
				key := s + "\x00" + defPath
				if _, ok := seenExpanded[key]; ok {
					return
				}
				seenExpanded[key] = struct{}{}
				expandedRoots = append(expandedRoots, expandedRoot{sym: s, path: defPath})
			}

			// 1. Definitions for each root symbol (and expand struct/class/interface/trait roots to their methods).
			rootDefTopK := 3
			if pathFilter != "" {
				rootDefTopK = 50
			}
			if symRes, err := e.SearchSymbols(ctx, SymbolOptions{
				Name:        root,
				PathPrefix:  pathPrefix,
				Ref:         opts.Ref,
				DefsOnly:    true,
				IncludeBody: opts.IncludeBody,
				TopK:        rootDefTopK,
			}); err == nil {
				rootDefPaths := make(map[string]struct{}, 3)
				rootDefsAdded := 0
				for _, h := range symRes.Hits {
					if pathFilter != "" && !matchesPathFilter(h.Path, pathFilter) {
						continue
					}
					if h.Path != "" {
						rootDefPaths[h.Path] = struct{}{}
					}
					dk := h.Path + "#" + h.QualifiedName + "#" + fmt.Sprintf("%d", h.StartLine)
					if _, dup := defSeen[dk]; dup {
						continue
					}
					defSeen[dk] = struct{}{}
					resp.Definitions = append(resp.Definitions, h)
					rootDefsAdded++
					impactedFiles[h.Path] = struct{}{}
					switch strings.ToLower(h.Kind) {
					case "struct", "class", "interface", "trait", "enum", "type":
						for _, m := range e.expandReceiverMethodsInPackage(ctx, h, opts.Ref, includeTests, 12, start) {
							addExpanded(m.QualifiedName, m.Path)
						}
					}
					if rootDefsAdded >= 3 || len(resp.Definitions) >= 16 {
						break
					}
				}
				if len(rootDefPaths) == 1 {
					for p := range rootDefPaths {
						expandedRoots[0].path = p
					}
				}
			}

			// 2. Upstream callers (2-hop blast radius, filtered by pathPrefix, max 2 callers per file).
			seenUpstreamSym := make(map[string]struct{}, len(expandedRoots))
			for _, er := range expandedRoots {
				if len(resp.Callers) >= callerLimit {
					break
				}
				if _, done := seenUpstreamSym[er.sym]; done {
					continue
				}
				seenUpstreamSym[er.sym] = struct{}{}
				if upNodes, _, err := e.computeBlastRadius(ctx, er.sym, 2, min(topK, 12), includeTests, false, eqc); err == nil {
					for _, u := range upNodes {
						if pathPrefix != "" && !strings.HasPrefix(u.Path, pathPrefix) {
							continue
						}
						if callerFileCounts[u.Path] >= 2 {
							continue
						}
						ck := u.Path + "#" + u.CallerQualifiedName + "#" + u.CalleeName
						if _, dup := callerSeen[ck]; dup {
							continue
						}
						callerSeen[ck] = struct{}{}
						callerFileCounts[u.Path]++
						resp.Callers = append(resp.Callers, u)
						impactedFiles[u.Path] = struct{}{}
						if len(resp.Callers) >= callerLimit {
							break
						}
					}
				}
			}

			// 3. Downstream 2-hop callee tree with resolved TargetDefSymbol & TargetDefPath.
			type frontierNode struct {
				sym  string
				path string
			}
			frontier := make([]frontierNode, 0, len(expandedRoots))
			visitedDown := make(map[string]struct{}, len(expandedRoots)*2)
			for _, er := range expandedRoots {
				ep := er.path
				if ep == "" {
					ep = pathFilter
				}
				key := er.sym + "|" + ep
				if _, seen := visitedDown[key]; seen {
					continue
				}
				visitedDown[key] = struct{}{}
				frontier = append(frontier, frontierNode{sym: er.sym, path: ep})
			}
			for hop := 1; hop <= maxDepth && len(frontier) > 0 && len(resp.CallTree) < treeCap; hop++ {
				var nextFrontier []frontierNode
				for _, cur := range frontier {
					if len(resp.CallTree) >= treeCap {
						break
					}
					curPath := cur.path
					if curPath == "" {
						curPath = pathFilter
					}
					rawCallees, err := e.lookupCallees(ctx, cur.sym, curPath, eqc)
					if err != nil || len(rawCallees) == 0 {
						continue
					}
					// Deduplicate by (caller, callee), prioritizing non-builtin callees before capping at 48
					// so trivial builtins (e.g. 25 len() calls) never crowd out repo calls, while still
					// allowing repo-defined functions sharing a builtin spelling (e.g. C/C++ copy/min/max)
					// to resolve via attachCalleeDefs in any remaining capacity.
					callees := make([]CodeGraphEdgeHit, 0, min(len(rawCallees), 48))
					var builtinCallees []CodeGraphEdgeHit
					seenCalleePair := make(map[string]struct{}, 32)
					for _, c := range rawCallees {
						if hop == 1 && pathPrefix != "" && !strings.HasPrefix(c.Path, pathPrefix) {
							continue
						}
						pk := c.Path + "|" + c.CallerQualifiedName + "->" + c.CalleeQualifiedName
						if _, dup := seenCalleePair[pk]; dup {
							continue
						}
						seenCalleePair[pk] = struct{}{}
						if !hasSymQual(c.CalleeQualifiedName) && isTrivialLanguageBuiltin(c.Lang, c.CalleeName) {
							if len(builtinCallees) < 48 {
								builtinCallees = append(builtinCallees, c)
							}
							continue
						}
						callees = append(callees, c)
						if len(callees) >= 48 {
							break
						}
					}
					for _, bc := range builtinCallees {
						if len(callees) >= 48 {
							break
						}
						callees = append(callees, bc)
					}
					if len(callees) == 0 {
						continue
					}
					e.attachCalleeDefs(ctx, callees, opts.Ref)
					expandedForNode := 0
					for _, c := range callees {
						if c.TargetDefPath == "" {
							continue
						}
						if pathPrefix != "" && !strings.HasPrefix(c.TargetDefPath, pathPrefix) && !strings.HasPrefix(c.Path, pathPrefix) {
							continue
						}
						if !includeTests && (c.IsTest || isTestSourcePath(c.TargetDefPath)) {
							continue
						}
						fromSym := c.CallerQualifiedName
						if fromSym == "" {
							fromSym = c.CallerName
						}
						toSym := c.TargetDefSymbol
						if toSym == "" {
							toSym = c.CalleeQualifiedName
						}
						if toSym == "" {
							toSym = c.CalleeName
						}
						sk := c.Path + "|" + fromSym + "->" + toSym + "@" + c.TargetDefPath
						if prevIdx, dup := stepSeen[sk]; dup {
							if hop < resp.CallTree[prevIdx].Hop {
								resp.CallTree[prevIdx].Hop = hop
							}
						} else if len(resp.CallTree) < treeCap {
							stepSeen[sk] = len(resp.CallTree)
							resp.CallTree = append(resp.CallTree, CallPathStep{
								Hop:        hop,
								From:       fromSym,
								To:         toSym,
								Path:       c.Path,
								Line:       c.Line,
								TargetPath: c.TargetDefPath,
								TargetLine: c.TargetDefLine,
							})
							impactedFiles[c.Path] = struct{}{}
							impactedFiles[c.TargetDefPath] = struct{}{}
						}
						if hop < maxDepth && expandedForNode < 6 {
							nk := toSym + "|" + c.TargetDefPath
							if _, seen := visitedDown[nk]; !seen {
								visitedDown[nk] = struct{}{}
								nextFrontier = append(nextFrontier, frontierNode{sym: toSym, path: c.TargetDefPath})
								expandedForNode++
							}
						}
						if len(resp.CallTree) >= treeCap {
							break
						}
					}
				}
				frontier = nextFrontier
			}
		}
		if len(impactedFiles) > 0 {
			resp.Impact = &ImpactSummary{
				Depth:                  maxDepth,
				TotalImpactedSymbols:   len(resp.Definitions) + len(resp.Callers) + len(resp.CallTree),
				TotalImpactedCallSites: len(resp.Callers) + len(resp.CallTree),
				ImpactedFiles:          sortedKeys(impactedFiles),
			}
		}
	}

	resp.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return resp, nil
}

const maxPackedCallerDocCache = 256

func (e *Engine) fetchPackedCallerDocs(ctx context.Context, eqc *edgeQueryCtx, ids [][]byte) ([]*storedCallerEdgesDoc, error) {
	if len(ids) == 0 || eqc == nil || eqc.view == nil {
		return nil, nil
	}
	if eqc.docCache == nil {
		eqc.docCache = make(map[string]*storedCallerEdgesDoc, min(len(ids), maxPackedCallerDocCache))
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
	fetched := make(map[string]*storedCallerEdgesDoc, len(missingIDs))
	if len(missingIDs) > 0 {
		if ctx == nil {
			ctx = context.Background()
		}
		fetchOpts := excludeEmbeddingFetchOpts(ctx, e.store.RepoEdges)
		for start := 0; start < len(missingIDs); start += edgeFetchBatchSize {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+edgeFetchBatchSize, len(missingIDs))
			resp, err := eqc.view.FetchDocumentsByID(missingIDs[start:end], fetchOpts)
			if err != nil {
				return nil, err
			}
			if err := doccodec.MaterializeFetchResults(e.store.RepoEdges, resp.Results); err != nil {
				return nil, err
			}
			for _, r := range resp.Results {
				docID := string(r.ID)
				if !r.Found || len(r.Document) == 0 {
					fetched[docID] = nil
					if len(eqc.docCache) < maxPackedCallerDocCache {
						eqc.docCache[docID] = nil
					}
					continue
				}
				var callerDoc storedCallerEdgesDoc
				if decodeStoredCallerEdgesDoc(r.Document, &callerDoc) != nil {
					fetched[docID] = nil
					if len(eqc.docCache) < maxPackedCallerDocCache {
						eqc.docCache[docID] = nil
					}
					continue
				}
				fetched[docID] = &callerDoc
				if len(eqc.docCache) < maxPackedCallerDocCache {
					eqc.docCache[docID] = &callerDoc
				}
			}
		}
	}
	out := make([]*storedCallerEdgesDoc, 0, len(orderedIDs))
	for _, docID := range orderedIDs {
		doc, ok := eqc.docCache[docID]
		if !ok {
			doc = fetched[docID]
		}
		if doc != nil {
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
	err := forEachEdgeDocWithView(ctx, e.store.RepoEdges, eqc.view, ids, func(doc storedEdgeDoc) {
		if len(eqc.masked) > 0 {
			if _, skip := eqc.masked[doc.Path]; skip {
				return
			}
		}
		out = append(out, doc)
	})
	return out, err
}

type callerDedupKey struct {
	callerQual string
	path       string
	line       int
}

const (
	maxPooledCallerSeenEntries = 8192
	maxPooledCallerStageCap    = 4096
	defaultCallerSeenCap       = 64
	defaultCallerStageCap      = 64
)

var callerSeenPool = sync.Pool{
	New: func() any {
		return make(map[callerDedupKey]struct{}, defaultCallerSeenCap)
	},
}

var callerStagePool = sync.Pool{
	New: func() any {
		buf := make([]CodeGraphEdgeHit, 0, defaultCallerStageCap)
		return &buf
	},
}

func (e *Engine) lookupCallers(ctx context.Context, sym string, includeTests bool, maxResults int, eqc *edgeQueryCtx) ([]CodeGraphEdgeHit, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bare := bareSymbolName(sym)
	lowerBare := strings.ToLower(bare)
	isQualified := hasSymQual(sym)

	var memoKey callerMemoKey
	useMemo := eqc != nil && maxResults <= 0
	if useMemo {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		memoKey = callerMemoKey{
			symLower:         equalFoldMemoKey(sym),
			isQualified:      isQualified,
			includeTests:     includeTests,
			callerPathPrefix: eqc.callerPathPrefix,
		}
		if cached, ok := eqc.callerMemo[memoKey]; ok {
			return cached, nil
		}
	}

	seen := callerSeenPool.Get().(map[callerDedupKey]struct{})
	defer func() {
		if len(seen) <= maxPooledCallerSeenEntries {
			clear(seen)
			callerSeenPool.Put(seen)
		}
	}()
	stagePtr := callerStagePool.Get().(*[]CodeGraphEdgeHit)
	staging := (*stagePtr)[:0]
	defer func() {
		if cap(staging) <= maxPooledCallerStageCap {
			clear(staging)
			*stagePtr = staging[:0]
			callerStagePool.Put(stagePtr)
		}
	}()
	appendFiltered := func(docs []storedEdgeDoc) {
		for _, d := range docs {
			if d.Kind != "calls" {
				continue
			}
			// Retains exact qualified matches (e.g. Store.Close) and bare-name calls
			// (e.g. obj.Close() where receiver type wasn't statically known).
			if !strings.EqualFold(d.CalleeName, bare) && !strings.EqualFold(d.CalleeQualifiedName, sym) {
				continue
			}
			if isQualified && hasSymQual(d.CalleeQualifiedName) && !qualReceiversCompatible(sym, d.CalleeQualifiedName) {
				continue
			}
			if eqc != nil && eqc.callerPathPrefix != "" && !strings.HasPrefix(d.Path, eqc.callerPathPrefix) {
				continue
			}
			isTest := isTestSourcePath(d.Path)
			if !includeTests && isTest {
				continue
			}
			dk := callerDedupKey{callerQual: d.CallerQualifiedName, path: d.Path, line: d.Line}
			if _, dup := seen[dk]; dup {
				continue
			}
			seen[dk] = struct{}{}
			staging = append(staging, CodeGraphEdgeHit{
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
			if isQualified && hasSymQual(ed.CalleeQualifiedName) && !qualReceiversCompatible(sym, ed.CalleeQualifiedName) {
				return true
			}
			if eqc.callerPathPrefix != "" && !strings.HasPrefix(ed.Path, eqc.callerPathPrefix) {
				return true
			}
			if !includeTests && ed.IsTest {
				return true
			}
			dk := callerDedupKey{callerQual: ed.CallerQualifiedName, path: ed.Path, line: ed.Line}
			if _, dup := seen[dk]; dup {
				return true
			}
			seen[dk] = struct{}{}
			staging = append(staging, CodeGraphEdgeHit{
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
		if includeTests && (maxResults <= 0 || len(staging) < maxResults) {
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
			if includeTests && (maxResults <= 0 || len(staging) < maxResults) {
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
			if includeTests && (maxResults <= 0 || len(staging) < maxResults) {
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

	var out []CodeGraphEdgeHit
	if len(staging) > 0 {
		sort.SliceStable(staging, func(i, j int) bool {
			// Non-test callers before test callers; exact qualified match before bare match.
			if staging[i].IsTest != staging[j].IsTest {
				return !staging[i].IsTest
			}
			iExact := strings.EqualFold(staging[i].CalleeQualifiedName, sym)
			jExact := strings.EqualFold(staging[j].CalleeQualifiedName, sym)
			if iExact != jExact {
				return iExact
			}
			if staging[i].Path != staging[j].Path {
				return staging[i].Path < staging[j].Path
			}
			return staging[i].Line < staging[j].Line
		})
		out = make([]CodeGraphEdgeHit, len(staging))
		copy(out, staging)
	}
	if useMemo && ctx.Err() == nil && len(eqc.callerMemo) < maxCallerMemoEntries {
		out = out[:len(out):len(out)]
		entryBytes := estimateCallerMemoEntryBytes(memoKey, out)
		if entryBytes <= eqc.effectiveMaxCallerMemoEntryBytes() &&
			eqc.callerMemoBytes+entryBytes <= eqc.effectiveMaxCallerMemoBytes() {
			if eqc.callerMemo == nil {
				eqc.callerMemo = make(map[callerMemoKey][]CodeGraphEdgeHit, 32)
			}
			if _, exists := eqc.callerMemo[memoKey]; !exists {
				eqc.callerMemo[memoKey] = out
				eqc.callerMemoBytes += entryBytes
			}
		}
	}
	return out, nil
}

func (e *Engine) lookupCallees(ctx context.Context, sym, pathFilter string, eqc *edgeQueryCtx) ([]CodeGraphEdgeHit, error) {
	bare := bareSymbolName(sym)
	lowerBare := strings.ToLower(bare)
	isQualified := hasSymQual(sym)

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
			if !matchesPathFilter(ed.Path, pathFilter) || (eqc != nil && eqc.calleePathPrefix != "" && !strings.HasPrefix(ed.Path, eqc.calleePathPrefix)) {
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
					if !matchesPathFilter(d.Path, pathFilter) || (eqc != nil && eqc.calleePathPrefix != "" && !strings.HasPrefix(d.Path, eqc.calleePathPrefix)) {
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
		if !matchesPathFilter(d.Path, pathFilter) || (eqc != nil && eqc.calleePathPrefix != "" && !strings.HasPrefix(d.Path, eqc.calleePathPrefix)) {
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
		callerDir := filepath.Dir(callees[i].Path)
		key := callees[i].CalleeQualifiedName
		if key == "" {
			key = callees[i].CalleeName
		}
		cacheKey := key + "|" + callerDir
		if hit, ok := cache[cacheKey]; ok {
			if hit.Path != "" {
				callees[i].TargetDefPath = hit.Path
				callees[i].TargetDefLine = hit.StartLine
				if hit.QualifiedName != "" {
					callees[i].TargetDefSymbol = hit.QualifiedName
				} else {
					callees[i].TargetDefSymbol = hit.Name
				}
			}
			continue
		}
		calleeHasQual := hasSymQual(callees[i].CalleeQualifiedName)
		var res SymbolResponse
		var err error
		if calleeHasQual {
			res, err = e.SearchSymbols(ctx, SymbolOptions{
				Name:     callees[i].CalleeQualifiedName,
				Ref:      ref,
				DefsOnly: true,
				TopK:     8,
			})
		}
		if err != nil || len(res.Hits) == 0 {
			res, err = e.SearchSymbols(ctx, SymbolOptions{
				Name:     callees[i].CalleeName,
				Ref:      ref,
				DefsOnly: true,
				TopK:     8,
			})
		}
		if err == nil && len(res.Hits) > 0 {
			bestIdx := -1
			bestScore := -1
			for idx, h := range res.Hits {
				if !strings.EqualFold(h.Name, callees[i].CalleeName) {
					continue
				}
				_, _, candHasQual := store.SplitQualifiedSymbolName(h.QualifiedName)
				if calleeHasQual && candHasQual && !qualReceiversCompatible(callees[i].CalleeQualifiedName, h.QualifiedName) {
					continue
				}
				sc := 0
				if calleeHasQual && candHasQual && qualReceiversCompatible(callees[i].CalleeQualifiedName, h.QualifiedName) {
					sc += 100
				} else if !calleeHasQual && !candHasQual {
					sc += 30
				}
				if filepath.Dir(h.Path) == callerDir {
					sc += 50
				} else if h.TopDir != "" && strings.HasPrefix(callees[i].Path, h.TopDir+"/") {
					sc += 20
				}
				if !isTestSourcePath(h.Path) {
					sc += 10
				}
				if bestIdx < 0 || sc > bestScore {
					bestIdx = idx
					bestScore = sc
				}
			}
			if bestIdx >= 0 {
				best := res.Hits[bestIdx]
				cache[cacheKey] = best
				callees[i].TargetDefPath = best.Path
				callees[i].TargetDefLine = best.StartLine
				if best.QualifiedName != "" {
					callees[i].TargetDefSymbol = best.QualifiedName
				} else {
					callees[i].TargetDefSymbol = best.Name
				}
			} else {
				cache[cacheKey] = SymbolHit{}
			}
		} else {
			cache[cacheKey] = SymbolHit{}
		}
	}
}

// Attribution: Precomputed depth-1/2/3 incoming reach lookup with fail-closed
// fallback to live BFS on overlay diffs is inspired by zzet/gortex/internal/reach
// (Apache-2.0).
func (e *Engine) computeBlastRadius(
	ctx context.Context,
	sym string,
	maxDepth, topK int,
	includeTests bool,
	summaryOnly bool,
	eqc *edgeQueryCtx,
) ([]CodeGraphEdgeHit, *ImpactSummary, error) {
	isQualified := strings.ContainsAny(sym, ".:")
	canUsePrecomputed := !isQualified &&
		eqc != nil &&
		eqc.nativeView != nil &&
		eqc.callerPathPrefix == "" &&
		(eqc.ov == nil || eqc.ov.isFastPath()) &&
		len(eqc.masked) == 0 &&
		len(eqc.maskedIDs) == 0 &&
		eqc.nativeView.HasReachIndex()
	if canUsePrecomputed {
		if hits, summary, ok, err := computeBlastRadiusFromReach(sym, maxDepth, topK, includeTests, summaryOnly, eqc.nativeView); err != nil {
			return nil, nil, err
		} else if ok {
			return hits, summary, nil
		}
	}
	return e.computeBlastRadiusBFS(ctx, sym, maxDepth, topK, includeTests, summaryOnly, eqc)
}

func computeBlastRadiusFromReach(
	sym string,
	maxDepth, topK int,
	includeTests bool,
	summaryOnly bool,
	nv *store.NativeGraphView,
) ([]CodeGraphEdgeHit, *ImpactSummary, bool, error) {
	rec, _, err := nv.GetCodeGraphReach(strings.ToLower(strings.TrimSpace(sym)))
	if err != nil {
		return nil, nil, false, err
	}

	byDepthCounts := make(map[string]int, maxDepth)
	for h := 1; h <= maxDepth; h++ {
		byDepthCounts[strconv.Itoa(h)] = 0
	}
	tiers := [3][]store.NativeReachEntry{rec.D1, rec.D2, rec.D3}
	total := 0
	truncated := rec.Truncated && (rec.TruncatedDepth == 0 || maxDepth >= int(rec.TruncatedDepth))

	if summaryOnly {
		for hop := 1; hop <= maxDepth && hop <= 3; hop++ {
			count := 0
			if includeTests {
				count = len(tiers[hop-1])
			} else {
				for _, entry := range tiers[hop-1] {
					if !entry.IsTest {
						count++
					}
				}
			}
			byDepthCounts[strconv.Itoa(hop)] = count
			total += count
		}
		return nil, &ImpactSummary{
			Depth:                maxDepth,
			TotalImpactedSymbols: total,
			Total:                total,
			ByDepthCounts:        byDepthCounts,
			Truncated:            truncated,
		}, true, nil
	}

	allHits := make([]CodeGraphEdgeHit, 0, min(topK, len(rec.D1)+len(rec.D2)+len(rec.D3)))
	impactedFiles := make(map[string]struct{})
	impactedTests := make(map[string]struct{})
	exportedEntry := make(map[string]struct{})

	for hop := 1; hop <= maxDepth && hop <= 3; hop++ {
		hopCount := 0
		for _, entry := range tiers[hop-1] {
			if !includeTests && entry.IsTest {
				continue
			}
			hopCount++
			total++
			if len(allHits) < topK {
				allHits = append(allHits, CodeGraphEdgeHit{
					CallerName:          entry.CallerName,
					CallerQualifiedName: entry.CallerQualifiedName,
					CallerKind:          entry.CallerKind,
					CallerStartLine:     entry.CallerStartLine,
					CallerEndLine:       entry.CallerEndLine,
					CalleeName:          entry.CalleeName,
					CalleeQualifiedName: entry.CalleeQualifiedName,
					Kind:                "calls",
					Lang:                entry.Lang,
					Path:                entry.Path,
					Line:                entry.Line,
					Snippet:             entry.Snippet,
					IsTest:              entry.IsTest,
					Hop:                 hop,
				})
			} else {
				truncated = true
			}
			if entry.IsTest {
				impactedTests[entry.Path] = struct{}{}
			} else {
				impactedFiles[entry.Path] = struct{}{}
				if len(entry.CallerName) > 0 && entry.CallerName[0] >= 'A' && entry.CallerName[0] <= 'Z' {
					exportedEntry[entry.CallerQualifiedName] = struct{}{}
				}
			}
		}
		byDepthCounts[strconv.Itoa(hop)] = hopCount
	}

	files := sortedKeys(impactedFiles)
	tests := sortedKeys(impactedTests)
	entry := sortedKeys(exportedEntry)
	if len(entry) > 25 {
		entry = entry[:25]
	}
	return allHits, &ImpactSummary{
		Depth:                  maxDepth,
		TotalImpactedSymbols:   total,
		TotalImpactedCallSites: len(allHits),
		Total:                  total,
		ByDepthCounts:          byDepthCounts,
		ImpactedFiles:          files,
		ImpactedTestFiles:      tests,
		ExportedEntrypoints:    entry,
		Truncated:              truncated,
	}, true, nil
}

type callerSymKey struct {
	qual string
	path string
}

func (e *Engine) computeBlastRadiusBFS(
	ctx context.Context,
	sym string,
	maxDepth, topK int,
	includeTests bool,
	summaryOnly bool,
	eqc *edgeQueryCtx,
) ([]CodeGraphEdgeHit, *ImpactSummary, error) {
	seedLower := strings.ToLower(sym)
	seedBareLower := strings.ToLower(bareSymbolName(sym))
	isQualified := strings.ContainsAny(sym, ".:")
	visitedSym := map[string]struct{}{
		seedLower:     {},
		seedBareLower: {},
	}
	frontier := []string{sym}
	var allHits []CodeGraphEdgeHit
	impactedFiles := make(map[string]struct{})
	impactedTests := make(map[string]struct{})
	exportedEntry := make(map[string]struct{})
	impactedSyms := make(map[callerSymKey]struct{})
	byDepthCounts := make(map[string]int, maxDepth)
	for h := 1; h <= maxDepth; h++ {
		byDepthCounts[strconv.Itoa(h)] = 0
	}
	truncated := false

	for hop := 1; hop <= maxDepth && len(frontier) > 0; hop++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		var nextFrontier []string
		hopKey := strconv.Itoa(hop)
		for _, cur := range frontier {
			callers, err := e.lookupCallers(ctx, cur, includeTests, 0, eqc)
			if err != nil {
				return nil, nil, err
			}
			for _, c := range callers {
				if eqc != nil && eqc.callerPathPrefix != "" && !strings.HasPrefix(c.Path, eqc.callerPathPrefix) {
					continue
				}
				callerQual := c.CallerQualifiedName
				if callerQual == "" {
					callerQual = c.CallerName
				}
				if strings.EqualFold(callerQual, seedLower) || (!isQualified && strings.EqualFold(c.CallerName, seedBareLower)) {
					continue
				}
				symKey := callerSymKey{qual: callerQual, path: c.Path}
				if _, seen := impactedSyms[symKey]; seen {
					continue
				}
				impactedSyms[symKey] = struct{}{}
				byDepthCounts[hopKey]++
				c.Hop = hop
				if !summaryOnly {
					if len(allHits) < topK {
						allHits = append(allHits, c)
					} else {
						truncated = true
					}
					if c.IsTest {
						impactedTests[c.Path] = struct{}{}
					} else {
						impactedFiles[c.Path] = struct{}{}
						if len(c.CallerName) > 0 && c.CallerName[0] >= 'A' && c.CallerName[0] <= 'Z' {
							exportedEntry[callerQual] = struct{}{}
						}
					}
				}
				if hop < maxDepth {
					nextKey := strings.ToLower(callerQual)
					if _, seen := visitedSym[nextKey]; !seen && c.CallerKind != "file" && !c.IsTest {
						visitedSym[nextKey] = struct{}{}
						if len(nextFrontier) < maxBlastRadiusFrontier {
							nextFrontier = append(nextFrontier, callerQual)
						} else {
							truncated = true
						}
					}
				}
			}
		}
		frontier = nextFrontier
	}

	total := len(impactedSyms)
	if summaryOnly {
		return nil, &ImpactSummary{
			Depth:                maxDepth,
			TotalImpactedSymbols: total,
			Total:                total,
			ByDepthCounts:        byDepthCounts,
			Truncated:            truncated,
		}, nil
	}

	files := sortedKeys(impactedFiles)
	tests := sortedKeys(impactedTests)
	entry := sortedKeys(exportedEntry)
	if len(entry) > 25 {
		entry = entry[:25]
	}

	return allHits, &ImpactSummary{
		Depth:                  maxDepth,
		TotalImpactedSymbols:   total,
		TotalImpactedCallSites: len(allHits),
		Total:                  total,
		ByDepthCounts:          byDepthCounts,
		ImpactedFiles:          files,
		ImpactedTestFiles:      tests,
		ExportedEntrypoints:    entry,
		Truncated:              truncated,
	}, nil
}

func splitSymQualifier(sym string) (qual, bare string, hasQual bool) {
	return store.SplitQualifiedSymbolName(sym)
}

func isDistinctTypeQualifier(q string) bool {
	q = strings.TrimSpace(q)
	q = strings.TrimPrefix(q, "(")
	q = strings.TrimSuffix(q, ")")
	q = strings.TrimPrefix(q, "*")
	if q == "" {
		return false
	}
	if strings.Contains(q, "::") || strings.Contains(q, "\\") {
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
	if (isDistinctTypeQualifier(na) || strings.Contains(a, "::") || strings.Contains(a, "\\")) &&
		(isDistinctTypeQualifier(nb) || strings.Contains(b, "::") || strings.Contains(b, "\\")) {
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
	fromIsQualified := hasSymQual(fromSym)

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
				if len(callees) == 0 && fwdDepth > 0 && hasSymQual(cur.sym) {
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

func isTrivialLanguageBuiltin(lang, name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return false
	}
	l := strings.ToLower(strings.TrimSpace(lang))
	switch l {
	case "go":
		switch n {
		case "len", "cap", "make", "append", "copy", "delete", "close", "panic", "recover",
			"new", "min", "max", "clear", "print", "println":
			return true
		}
		return false
	case "python":
		switch n {
		case "len", "print", "isinstance", "issubclass", "getattr", "setattr", "hasattr",
			"str", "int", "float", "bool", "bytes", "list", "dict", "set", "tuple", "super",
			"type", "range", "enumerate", "zip", "min", "max", "sum", "abs", "sorted":
			return true
		}
		return false
	case "rust":
		switch n {
		case "Some", "None", "Ok", "Err", "unwrap", "clone", "into", "from", "as_ref":
			return true
		}
		return false
	default:
		switch n {
		case "len", "cap", "make", "append", "copy", "delete", "close", "panic", "recover",
			"print", "println", "isinstance", "issubclass", "getattr", "setattr", "hasattr",
			"str", "int", "float", "bool", "bytes", "list", "dict", "set", "tuple", "super",
			"type", "range", "enumerate", "zip", "min", "max", "sum", "abs", "sorted":
			return true
		}
		return false
	}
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
