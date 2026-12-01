package search

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const csrNoSymID = ^uint32(0)

// csrEdge is a compact integer-ID representation of one AST call edge.
type csrEdge struct {
	callerNameID uint32
	callerQualID uint32
	callerKindID uint32
	calleeNameID uint32
	calleeQualID uint32
	langID       uint32
	pathID       uint32
	callerStart  int32
	callerEnd    int32
	line         int32
	isTest       bool
	snippet      string
}

// csrCallGraph is an immutable, compact integer-ID Compressed Sparse Row (CSR)
// snapshot of the packed v2 repo_edges collection.
//
// Forward CSR maps lowercased bare caller name ID -> outgoing edge indices.
// Reverse CSR maps lowercased bare callee name ID -> incoming edge indices,
// partitioned with non-test edges in [revOffsets[id] : revSplit[id]) and test
// edges in [revSplit[id] : revOffsets[id+1]) so top-K callers queries can
// short-circuit test edges in O(1).
type csrCallGraph struct {
	gen          uint64
	baseHeadSHA  string
	baseSyncedAt time.Time
	strings      []string
	pathToID     map[string]uint32
	symLowerToID map[string]uint32
	edges        []csrEdge

	fwdOffsets []uint32
	fwdEdges   []uint32

	revOffsets []uint32
	revSplit   []uint32
	revEdges   []uint32
}

type csrScanCallerDoc struct {
	CallerName          string                        `json:"cn"`
	CallerLower         string                        `json:"cl"`
	CallerQualifiedName string                        `json:"cq"`
	CallerKind          string                        `json:"ck"`
	CallerStartLine     int                           `json:"cs"`
	CallerEndLine       int                           `json:"ce"`
	Lang                string                        `json:"lg"`
	Path                string                        `json:"p"`
	Calls               map[string][]storedPackedCall `json:"m"`
}

// EnableGraphCache enables the lazy in-memory CSR call-graph cache on this
// Engine. Intended for long-lived daemon engines; one-shot read-only CLI opens
// should leave it disabled to avoid full-collection scan cost on cold runs.
func (e *Engine) EnableGraphCache() {
	if e == nil {
		return
	}
	e.graphCacheEnabled.Store(true)
}

// InvalidateGraphCache increments the graph cache generation counter and drops
// any published CSR snapshot so subsequent CodeGraph queries rebuild lazily and
// in-flight builds from earlier generations are discarded without publishing.
func (e *Engine) InvalidateGraphCache() {
	if e == nil {
		return
	}
	e.graphCacheGen.Add(1)
	e.graphCacheMu.Lock()
	e.graphCache = nil
	e.graphCacheMu.Unlock()
}

// RefreshGraphCacheWatermark updates the cached CSR snapshot's sync watermark
// after a no-op repository sync that only advanced SyncedAt while HeadSHA
// stayed unchanged. Clones the small header struct so concurrent readers remain
// race-free and the CSR cache stays warm for subsequent --ref queries.
func (e *Engine) RefreshGraphCacheWatermark(headSHA string, syncedAt time.Time) {
	if e == nil {
		return
	}
	headSHA = strings.TrimSpace(headSHA)
	e.graphCacheMu.Lock()
	g := e.graphCache
	if g != nil && headSHA != "" && g.baseHeadSHA == headSHA {
		cp := *g
		cp.baseSyncedAt = syncedAt
		e.graphCache = &cp
		e.graphCacheMu.Unlock()
		return
	}
	e.graphCacheMu.Unlock()
	if g != nil {
		e.InvalidateGraphCache()
	}
}

func (e *Engine) getOrBuildGraphCache(ctx context.Context) (*csrCallGraph, error) {
	if e == nil || !e.graphCacheEnabled.Load() || e.store == nil || e.store.RepoEdges == nil {
		return nil, nil
	}
	gen := e.graphCacheGen.Load()
	e.graphCacheMu.RLock()
	g := e.graphCache
	e.graphCacheMu.RUnlock()
	if g != nil && g.gen == gen {
		return g, nil
	}
	if !isPackedEdgesV2(e.store.RepoEdges) {
		return nil, nil
	}

	e.graphBuildMu.Lock()
	defer e.graphBuildMu.Unlock()

	genBefore := e.graphCacheGen.Load()
	e.graphCacheMu.RLock()
	g = e.graphCache
	e.graphCacheMu.RUnlock()
	if g != nil && g.gen == genBefore {
		return g, nil
	}

	built, err := buildCSRCallGraph(ctx, e.store, genBefore)
	if err != nil {
		return nil, err
	}
	if built == nil {
		return nil, nil
	}

	e.graphCacheMu.Lock()
	if e.graphCacheGen.Load() == genBefore {
		e.graphCache = built
		e.graphCacheMu.Unlock()
		return built, nil
	}
	e.graphCacheMu.Unlock()

	// Generation changed while scanning RepoEdges; discard the stale snapshot
	// and let the caller fall back to the uncached DB path.
	return nil, nil
}

func readRepoSyncWatermark(st *store.Store) (string, time.Time, bool) {
	if st == nil {
		return "", time.Time{}, false
	}
	rec, ok, err := st.GetSyncState("repo")
	if err != nil || !ok {
		return "", time.Time{}, false
	}
	return strings.TrimSpace(rec.HeadSHA), rec.SyncedAt, true
}

func buildCSRCallGraph(ctx context.Context, st *store.Store, gen uint64) (*csrCallGraph, error) {
	if st == nil || st.RepoEdges == nil {
		return nil, nil
	}
	col := st.RepoEdges
	if ctx == nil {
		ctx = context.Background()
	}

	headBefore, syncedBefore, okBefore := readRepoSyncWatermark(st)

	strs := make([]string, 1, 1024) // index 0 is ""
	strMap := make(map[string]uint32, 1024)
	intern := func(s string) uint32 {
		if s == "" {
			return 0
		}
		if id, ok := strMap[s]; ok {
			return id
		}
		id := uint32(len(strs))
		strs = append(strs, s)
		strMap[s] = id
		return id
	}

	pathToID := make(map[string]uint32, 256)
	symLowerToID := make(map[string]uint32, 512)
	var fwdDeg []uint32
	var revNonTestDeg []uint32
	var revTestDeg []uint32

	internSymLower := func(lower string) uint32 {
		if lower == "" {
			return csrNoSymID
		}
		if id, ok := symLowerToID[lower]; ok {
			return id
		}
		id := uint32(len(fwdDeg))
		symLowerToID[lower] = id
		fwdDeg = append(fwdDeg, 0)
		revNonTestDeg = append(revNonTestDeg, 0)
		revTestDeg = append(revTestDeg, 0)
		return id
	}

	var edges []csrEdge
	var edgeCallerLower []uint32
	var edgeCalleeLower []uint32

	// Scan the entire RepoEdges collection in a single consistent snapshot via
	// ScanDocumentsFunc(math.MaxInt, ...) instead of multi-page cursor scans.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	docsScanned := 0
	truncated, err := col.ScanDocumentsFunc(math.MaxInt, func(rec collections.DocumentRecord) (bool, error) {
		docsScanned++
		if docsScanned&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		if len(rec.Document) == 0 {
			return true, nil
		}
		var doc csrScanCallerDoc
		if json.Unmarshal(rec.Document, &doc) != nil || len(doc.Calls) == 0 {
			return true, nil
		}

		callerQual := doc.CallerQualifiedName
		if callerQual == "" {
			callerQual = doc.CallerName
		}
		callerLower := doc.CallerLower
		if callerLower == "" {
			callerLower = strings.ToLower(bareSymbolName(doc.CallerName))
		}

		callerNameID := intern(doc.CallerName)
		callerQualID := intern(callerQual)
		callerKindID := intern(doc.CallerKind)
		langID := intern(doc.Lang)
		pathID := intern(doc.Path)
		if doc.Path != "" {
			pathToID[doc.Path] = pathID
		}
		isTest := isTestSourcePath(doc.Path)
		callerSymID := internSymLower(callerLower)

		calleeKeys := make([]string, 0, len(doc.Calls))
		for k := range doc.Calls {
			calleeKeys = append(calleeKeys, k)
		}
		sort.Strings(calleeKeys)

		for _, calleeLowerKey := range calleeKeys {
			calls := doc.Calls[calleeLowerKey]
			for _, call := range calls {
				calleeQual := call.CalleeQualifiedName
				if calleeQual == "" {
					calleeQual = call.CalleeName
				}
				cl := calleeLowerKey
				if cl == "" {
					cl = strings.ToLower(bareSymbolName(call.CalleeName))
				}
				calleeSymID := internSymLower(cl)

				edges = append(edges, csrEdge{
					callerNameID: callerNameID,
					callerQualID: callerQualID,
					callerKindID: callerKindID,
					calleeNameID: intern(call.CalleeName),
					calleeQualID: intern(calleeQual),
					langID:       langID,
					pathID:       pathID,
					callerStart:  int32(doc.CallerStartLine),
					callerEnd:    int32(doc.CallerEndLine),
					line:         int32(call.Line),
					isTest:       isTest,
					snippet:      call.Snippet,
				})
				edgeCallerLower = append(edgeCallerLower, callerSymID)
				edgeCalleeLower = append(edgeCalleeLower, calleeSymID)

				if callerSymID != csrNoSymID {
					fwdDeg[callerSymID]++
				}
				if calleeSymID != csrNoSymID {
					if isTest {
						revTestDeg[calleeSymID]++
					} else {
						revNonTestDeg[calleeSymID]++
					}
				}
			}
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, nil
	}

	numSyms := len(fwdDeg)
	fwdOffsets := make([]uint32, numSyms+1)
	revOffsets := make([]uint32, numSyms+1)
	revSplit := make([]uint32, numSyms)
	for s := 0; s < numSyms; s++ {
		fwdOffsets[s+1] = fwdOffsets[s] + fwdDeg[s]
		revSplit[s] = revOffsets[s] + revNonTestDeg[s]
		revOffsets[s+1] = revSplit[s] + revTestDeg[s]
	}

	fwdEdges := make([]uint32, fwdOffsets[numSyms])
	revEdges := make([]uint32, revOffsets[numSyms])
	fwdCur := make([]uint32, numSyms)
	copy(fwdCur, fwdOffsets[:numSyms])
	revNonTestCur := make([]uint32, numSyms)
	copy(revNonTestCur, revOffsets[:numSyms])
	revTestCur := make([]uint32, numSyms)
	copy(revTestCur, revSplit)

	for i := uint32(0); i < uint32(len(edges)); i++ {
		if cID := edgeCallerLower[i]; cID != csrNoSymID {
			fwdEdges[fwdCur[cID]] = i
			fwdCur[cID]++
		}
		if eID := edgeCalleeLower[i]; eID != csrNoSymID {
			if edges[i].isTest {
				revEdges[revTestCur[eID]] = i
				revTestCur[eID]++
			} else {
				revEdges[revNonTestCur[eID]] = i
				revNonTestCur[eID]++
			}
		}
	}

	headAfter, syncedAfter, okAfter := readRepoSyncWatermark(st)
	if okBefore != okAfter || headBefore != headAfter || !syncedBefore.Equal(syncedAfter) {
		return nil, nil
	}

	return &csrCallGraph{
		gen:          gen,
		baseHeadSHA:  headBefore,
		baseSyncedAt: syncedBefore,
		strings:      strs,
		pathToID:     pathToID,
		symLowerToID: symLowerToID,
		edges:        edges,
		fwdOffsets:   fwdOffsets,
		fwdEdges:     fwdEdges,
		revOffsets:   revOffsets,
		revSplit:     revSplit,
		revEdges:     revEdges,
	}, nil
}

func (g *csrCallGraph) maskPaths(masked map[string]struct{}) map[uint32]struct{} {
	if g == nil || len(masked) == 0 {
		return nil
	}
	var out map[uint32]struct{}
	for p := range masked {
		if id, ok := g.pathToID[p]; ok {
			if out == nil {
				out = make(map[uint32]struct{}, len(masked))
			}
			out[id] = struct{}{}
		}
	}
	return out
}

func (g *csrCallGraph) callerEdgeIndices(lowerBare string) (nonTest, test []uint32) {
	if g == nil {
		return nil, nil
	}
	id, ok := g.symLowerToID[lowerBare]
	if !ok {
		return nil, nil
	}
	return g.revEdges[g.revOffsets[id]:g.revSplit[id]], g.revEdges[g.revSplit[id]:g.revOffsets[id+1]]
}

func (g *csrCallGraph) calleeEdgeIndices(lowerBare string) []uint32 {
	if g == nil {
		return nil
	}
	id, ok := g.symLowerToID[lowerBare]
	if !ok {
		return nil
	}
	return g.fwdEdges[g.fwdOffsets[id]:g.fwdOffsets[id+1]]
}

func (g *csrCallGraph) edgeHit(edge csrEdge) CodeGraphEdgeHit {
	return CodeGraphEdgeHit{
		CallerName:          g.strings[edge.callerNameID],
		CallerQualifiedName: g.strings[edge.callerQualID],
		CallerKind:          g.strings[edge.callerKindID],
		CallerStartLine:     int(edge.callerStart),
		CallerEndLine:       int(edge.callerEnd),
		CalleeName:          g.strings[edge.calleeNameID],
		CalleeQualifiedName: g.strings[edge.calleeQualID],
		Kind:                "calls",
		Lang:                g.strings[edge.langID],
		Path:                g.strings[edge.pathID],
		Line:                int(edge.line),
		Snippet:             edge.snippet,
		IsTest:              edge.isTest,
		Hop:                 1,
	}
}
