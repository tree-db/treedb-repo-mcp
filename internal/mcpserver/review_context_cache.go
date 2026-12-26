package mcpserver

import (
	"container/list"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	defaultReviewContextCacheMaxEntries = 16
	defaultReviewContextCacheTTL        = 60 * time.Second

	reviewCacheDefaultDepth      = 2
	reviewCacheMaxDepth          = 2
	reviewCacheDefaultMaxSymbols = 20
	reviewCacheMaxSymbols        = 50
	reviewCacheDefaultMaxCallers = 40
	reviewCacheMaxCallers        = 100
)

type reviewContextCacheKey struct {
	repoName         string
	baseSHA          string
	headSHA          string
	indexedHeadSHA   string
	syncedAtUnixNano int64
	depth            int
	maxSymbols       int
	maxCallers       int
	includeTests     bool
	includeEvidence  bool
	evidencePageSize int
	evidenceOffset   int
}

type reviewContextCacheEntry struct {
	key       reviewContextCacheKey
	res       search.ReviewContextResponse
	expiresAt time.Time
}

type reviewContextFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	res     search.ReviewContextResponse
	err     error
}

// reviewContextCache provides singleflight request coalescing with detached
// waiter-refcounted cancellation and a strictly bounded short-TTL LRU cache
// for commit-exact Engine.ReviewContext results. Zero value is ready to use.
type reviewContextCache struct {
	mu         sync.Mutex
	maxEntries int
	ttl        time.Duration
	nowFn      func() time.Time

	gen      uint64
	entries  map[reviewContextCacheKey]*list.Element
	order    *list.List
	inflight map[reviewContextCacheKey]*reviewContextFlight
	running  map[*reviewContextFlight]struct{}
}

func (c *reviewContextCache) effectiveMaxEntries() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultReviewContextCacheMaxEntries
}

func (c *reviewContextCache) effectiveTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return defaultReviewContextCacheTTL
}

func (c *reviewContextCache) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *reviewContextCache) getLocked(key reviewContextCacheKey, now time.Time) (search.ReviewContextResponse, bool) {
	if c.entries == nil || c.order == nil {
		return search.ReviewContextResponse{}, false
	}
	elem, ok := c.entries[key]
	if !ok {
		return search.ReviewContextResponse{}, false
	}
	ent := elem.Value.(*reviewContextCacheEntry)
	if !now.Before(ent.expiresAt) {
		c.order.Remove(elem)
		delete(c.entries, key)
		return search.ReviewContextResponse{}, false
	}
	c.order.MoveToFront(elem)
	return cloneReviewContextResponse(ent.res), true
}

func (c *reviewContextCache) putLocked(key reviewContextCacheKey, res search.ReviewContextResponse, now time.Time) {
	if c.entries == nil {
		c.entries = make(map[reviewContextCacheKey]*list.Element, c.effectiveMaxEntries())
	}
	if c.order == nil {
		c.order = list.New()
	}
	expiresAt := now.Add(c.effectiveTTL())
	if elem, ok := c.entries[key]; ok {
		ent := elem.Value.(*reviewContextCacheEntry)
		ent.res = res
		ent.expiresAt = expiresAt
		c.order.MoveToFront(elem)
		return
	}
	maxEntries := c.effectiveMaxEntries()
	for c.order.Len() >= maxEntries {
		back := c.order.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*reviewContextCacheEntry)
		c.order.Remove(back)
		delete(c.entries, ent.key)
	}
	ent := &reviewContextCacheEntry{
		key:       key,
		res:       res,
		expiresAt: expiresAt,
	}
	c.entries[key] = c.order.PushFront(ent)
}

// clear empties the LRU cache, bumps the generation so in-flight pre-swap
// computations cannot repopulate the cache, cancels any remaining flights, and
// returns done channels for all currently running flight goroutines so callers
// (e.g. SwapStore) can drain them before closing an old Store.
func (c *reviewContextCache) clear() []<-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.entries = nil
	c.order = nil
	for k, f := range c.inflight {
		f.cancel()
		delete(c.inflight, k)
	}
	if len(c.running) == 0 {
		return nil
	}
	draining := make([]<-chan struct{}, 0, len(c.running))
	for f := range c.running {
		f.cancel()
		draining = append(draining, f.done)
	}
	return draining
}

func (c *reviewContextCache) do(
	ctx context.Context,
	key reviewContextCacheKey,
	compute func(context.Context) (search.ReviewContextResponse, error),
	shouldCache func(search.ReviewContextResponse) bool,
) (search.ReviewContextResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return search.ReviewContextResponse{}, err
	}

	c.mu.Lock()
	if cached, ok := c.getLocked(key, c.now()); ok {
		c.mu.Unlock()
		return cached, nil
	}

	flight, joined := c.inflight[key]
	if joined {
		flight.waiters++
		c.mu.Unlock()
	} else {
		flightCtx, flightCancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &reviewContextFlight{
			done:    make(chan struct{}),
			cancel:  flightCancel,
			waiters: 1,
		}
		if c.inflight == nil {
			c.inflight = make(map[reviewContextCacheKey]*reviewContextFlight)
		}
		if c.running == nil {
			c.running = make(map[*reviewContextFlight]struct{})
		}
		c.inflight[key] = flight
		c.running[flight] = struct{}{}
		startGen := c.gen
		c.mu.Unlock()

		go func() {
			defer flightCancel()
			var (
				res search.ReviewContextResponse
				err error
			)
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("review_context singleflight panic: %v", r)
				}
				cacheable := err == nil && flightCtx.Err() == nil && shouldCache != nil && shouldCache(res)
				var toCache search.ReviewContextResponse
				if cacheable {
					toCache = cloneReviewContextResponse(res)
				}
				c.mu.Lock()
				if c.inflight[key] == flight {
					delete(c.inflight, key)
				}
				delete(c.running, flight)
				if cacheable && c.gen == startGen && flightCtx.Err() == nil {
					c.putLocked(key, toCache, c.now())
				}
				flight.res = res
				flight.err = err
				close(flight.done)
				c.mu.Unlock()
			}()
			res, err = compute(flightCtx)
		}()
	}

	select {
	case <-flight.done:
		if flight.err != nil {
			return search.ReviewContextResponse{}, flight.err
		}
		return cloneReviewContextResponse(flight.res), nil
	case <-ctx.Done():
		c.mu.Lock()
		flight.waiters--
		if flight.waiters == 0 {
			flight.cancel()
			if c.inflight[key] == flight {
				delete(c.inflight, key)
			}
		}
		c.mu.Unlock()
		return search.ReviewContextResponse{}, ctx.Err()
	}
}

func reviewSyncStateCacheable(st *store.Store) (indexedHeadSHA string, syncedAtUnixNano int64, ok bool) {
	if st == nil {
		return "", 0, false
	}
	rec, found, err := st.GetSyncState("repo")
	if err != nil || !found || rec.BaseInvalidated || rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
		return "", 0, false
	}
	head := strings.ToLower(strings.TrimSpace(rec.HeadSHA))
	if head == "" {
		return "", 0, false
	}
	return head, rec.SyncedAt.UnixNano(), true
}

func reviewContextResponseCacheable(
	res search.ReviewContextResponse,
	st *store.Store,
	expectedHeadSHA string,
	expectedSyncedAt int64,
) bool {
	if res.Snapshot == nil || res.Snapshot.Drift {
		return false
	}
	if strings.TrimSpace(res.Snapshot.VerifiedCommit) == "" || strings.TrimSpace(res.Snapshot.BaseCommit) == "" {
		return false
	}
	head, syncedAt, ok := reviewSyncStateCacheable(st)
	return ok && head == expectedHeadSHA && syncedAt == expectedSyncedAt
}

func normalizeReviewContextCacheKey(
	repoName string,
	indexedHeadSHA string,
	syncedAtUnixNano int64,
	params reviewContextParams,
	isEvidence bool,
	evOpts *search.ReviewEvidenceOptions,
) reviewContextCacheKey {
	depth := params.Depth
	if depth == 0 {
		depth = reviewCacheDefaultDepth
	}
	if depth > reviewCacheMaxDepth {
		depth = reviewCacheMaxDepth
	}

	maxSymbols := params.MaxSymbols
	if maxSymbols <= 0 {
		maxSymbols = reviewCacheDefaultMaxSymbols
	}
	if maxSymbols > reviewCacheMaxSymbols {
		maxSymbols = reviewCacheMaxSymbols
	}

	maxCallers := params.MaxCallers
	if maxCallers <= 0 {
		maxCallers = reviewCacheDefaultMaxCallers
	}
	if maxCallers > reviewCacheMaxCallers {
		maxCallers = reviewCacheMaxCallers
	}

	includeTests := params.IncludeTests == nil || *params.IncludeTests

	evPageSize, evOffset := 0, 0
	if isEvidence && evOpts != nil {
		evPageSize = evOpts.PageSize
		evOffset = evOpts.Offset
	}

	return reviewContextCacheKey{
		repoName:         strings.ToLower(strings.TrimSpace(repoName)),
		baseSHA:          strings.ToLower(strings.TrimSpace(params.BaseRef)),
		headSHA:          strings.ToLower(strings.TrimSpace(params.Ref)),
		indexedHeadSHA:   indexedHeadSHA,
		syncedAtUnixNano: syncedAtUnixNano,
		depth:            depth,
		maxSymbols:       maxSymbols,
		maxCallers:       maxCallers,
		includeTests:     includeTests,
		includeEvidence:  isEvidence,
		evidencePageSize: evPageSize,
		evidenceOffset:   evOffset,
	}
}

func (s *Server) getReviewContext(
	ctx context.Context,
	target RepoTarget,
	params reviewContextParams,
	isEvidence bool,
	evOpts *search.ReviewEvidenceOptions,
) (search.ReviewContextResponse, error) {
	opts := search.ReviewContextOptions{
		BaseRef:         params.BaseRef,
		Ref:             params.Ref,
		Depth:           params.Depth,
		MaxSymbols:      params.MaxSymbols,
		MaxCallers:      params.MaxCallers,
		IncludeTests:    params.IncludeTests,
		IncludeMemory:   params.IncludeMemory,
		MaxMemoryTokens: params.MaxMemoryTokens,
		IncludeEvidence: isEvidence,
		Evidence:        evOpts,
	}
	callEngine := func(callCtx context.Context, callOpts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		if s.reviewContextFn != nil {
			return s.reviewContextFn(callCtx, target, callOpts)
		}
		return target.Engine.ReviewContext(callCtx, callOpts)
	}

	// Fail-closed bypass conditions: nil store, invalid/unclean/missing sync state,
	// non-SHA symbolic refs, or invalid negative depth bypass cache & singleflight.
	indexedHead, syncedAt, syncOK := reviewSyncStateCacheable(target.Store)
	if !syncOK || !isReviewSHA(params.BaseRef) || !isReviewSHA(params.Ref) || params.Depth < 0 {
		return callEngine(ctx, opts)
	}

	key := normalizeReviewContextCacheKey(target.Name, indexedHead, syncedAt, params, isEvidence, evOpts)
	flightOpts := opts
	flightOpts.IncludeMemory = nil
	flightOpts.MaxMemoryTokens = 0

	return s.reviewCache.do(
		ctx,
		key,
		func(flightCtx context.Context) (search.ReviewContextResponse, error) {
			return callEngine(flightCtx, flightOpts)
		},
		func(res search.ReviewContextResponse) bool {
			return reviewContextResponseCacheable(res, target.Store, indexedHead, syncedAt)
		},
	)
}

// cloneReviewContextResponse performs a pure-Go deep copy of every pointer,
// slice, and map in search.ReviewContextResponse without using encoding/json.
func cloneReviewContextResponse(in search.ReviewContextResponse) search.ReviewContextResponse {
	out := in

	if in.Snapshot != nil {
		snap := *in.Snapshot
		out.Snapshot = &snap
	}

	if in.ChangedFiles != nil {
		out.ChangedFiles = make([]search.ChangedFileSummary, len(in.ChangedFiles))
		for i, cf := range in.ChangedFiles {
			cf.Hunks = slices.Clone(cf.Hunks)
			out.ChangedFiles[i] = cf
		}
	}

	if in.ChangedSymbols != nil {
		out.ChangedSymbols = make([]search.ChangedSymbolDelta, len(in.ChangedSymbols))
		for i, cs := range in.ChangedSymbols {
			cs.AddedCallees = slices.Clone(cs.AddedCallees)
			cs.RemovedCallees = slices.Clone(cs.RemovedCallees)
			out.ChangedSymbols[i] = cs
		}
	}

	if in.PackageGraphDelta != nil {
		pg := *in.PackageGraphDelta
		pg.AddedEdges = slices.Clone(pg.AddedEdges)
		pg.RemovedEdges = slices.Clone(pg.RemovedEdges)
		out.PackageGraphDelta = &pg
	}

	if in.Impact != nil {
		imp := *in.Impact
		imp.ByDepthCounts = maps.Clone(imp.ByDepthCounts)
		imp.UntouchedCallers = slices.Clone(imp.UntouchedCallers)
		imp.UntouchedTestFiles = slices.Clone(imp.UntouchedTestFiles)
		out.Impact = &imp
	}

	if in.TestCoverage != nil {
		tc := *in.TestCoverage
		tc.PRTestCallers = slices.Clone(tc.PRTestCallers)
		tc.ExistingTestCallers = slices.Clone(tc.ExistingTestCallers)
		tc.UntestedChangedSymbols = slices.Clone(tc.UntestedChangedSymbols)
		tc.UncoveredBranches = slices.Clone(tc.UncoveredBranches)
		out.TestCoverage = &tc
	}

	if in.CIGates != nil {
		ci := *in.CIGates
		ci.Warnings = slices.Clone(ci.Warnings)
		if ci.Workflows != nil {
			workflows := make([]store.CIWorkflowSummary, len(ci.Workflows))
			for i, wf := range ci.Workflows {
				wf.Triggers = slices.Clone(wf.Triggers)
				wf.Commands = slices.Clone(wf.Commands)
				workflows[i] = wf
			}
			ci.Workflows = workflows
		}
		out.CIGates = &ci
	}

	out.MissingCoChanges = slices.Clone(in.MissingCoChanges)

	if in.Evidence != nil {
		ev := *in.Evidence
		ev.Seeds = slices.Clone(ev.Seeds)
		ev.Frontier = slices.Clone(ev.Frontier)
		ev.PartialReasons = slices.Clone(ev.PartialReasons)
		if ev.Candidates != nil {
			cands := make([]search.ReviewEvidenceCandidate, len(ev.Candidates))
			for i, cand := range ev.Candidates {
				cand.Route = slices.Clone(cand.Route)
				if cand.CallSpan != nil {
					span := *cand.CallSpan
					cand.CallSpan = &span
				}
				cand.Arguments = slices.Clone(cand.Arguments)
				cands[i] = cand
			}
			ev.Candidates = cands
		}
		out.Evidence = &ev
	}

	out.PotentialClones = slices.Clone(in.PotentialClones)

	if in.Memories != nil {
		out.Memories = make([]search.ReviewMemorySummary, len(in.Memories))
		for i, m := range in.Memories {
			m.LinkedPaths = slices.Clone(m.LinkedPaths)
			m.ChangedPaths = slices.Clone(m.ChangedPaths)
			out.Memories[i] = m
		}
	}

	out.Notes = slices.Clone(in.Notes)

	return out
}
