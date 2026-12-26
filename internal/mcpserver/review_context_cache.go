package mcpserver

import (
	"container/list"
	"context"
	"errors"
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
	defaultReviewContextCacheMaxBytes   = 16 << 20 // 16 MiB total retained budget across base + evidence entries
	defaultReviewContextCacheTTL        = 60 * time.Second

	reviewCacheDefaultDepth      = 2
	reviewCacheMaxDepth          = 2
	reviewCacheDefaultMaxSymbols = 20
	reviewCacheMaxSymbols        = 50
	reviewCacheDefaultMaxCallers = 40
	reviewCacheMaxCallers        = 100
)

var errReviewCacheStoreSwapped = errors.New("review_context store swapped concurrently; retry")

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
	prep      *search.PreparedReviewContext
	bytes     int64
	expiresAt time.Time
}

type reviewContextFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	hasPrep bool
	res     search.ReviewContextResponse
	prep    *search.PreparedReviewContext
	err     error
}

// reviewContextCache provides singleflight request coalescing with detached
// waiter-refcounted cancellation and a strictly bounded short-TTL LRU cache
// (capped by both entry count and 16 MiB total retained bytes) for commit-exact
// base PreparedReviewContext and incremental ReviewEvidence pages. Zero value is
// ready to use.
type reviewContextCache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	ttl        time.Duration
	nowFn      func() time.Time

	// Optional package-internal hooks for deterministic singleflight/drain tests.
	prepareContextFn  func(ctx context.Context, target RepoTarget, opts search.ReviewContextOptions) (*search.PreparedReviewContext, error)
	computeEvidenceFn func(ctx context.Context, target RepoTarget, prep *search.PreparedReviewContext, evOpts *search.ReviewEvidenceOptions) (*search.ReviewEvidence, error)

	gen        uint64
	totalBytes int64
	entries    map[reviewContextCacheKey]*list.Element
	order      *list.List
	inflight   map[reviewContextCacheKey]*reviewContextFlight
	running    map[*reviewContextFlight]struct{}
}

func (c *reviewContextCache) effectiveMaxEntries() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultReviewContextCacheMaxEntries
}

func (c *reviewContextCache) effectiveMaxBytes() int64 {
	if c.maxBytes > 0 {
		return c.maxBytes
	}
	return defaultReviewContextCacheMaxBytes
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

func (c *reviewContextCache) currentGen() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

func estimateReviewContextResponseBytes(res search.ReviewContextResponse) int64 {
	return search.EstimateReviewContextResponseBytes(res)
}

func reviewCacheEntryBytes(res search.ReviewContextResponse, prep *search.PreparedReviewContext) int64 {
	if prep != nil {
		if b := prep.RetainedBytes(); b > 0 {
			return b
		}
	}
	return estimateReviewContextResponseBytes(res)
}

func (c *reviewContextCache) getEntryLocked(key reviewContextCacheKey, now time.Time) (search.ReviewContextResponse, *search.PreparedReviewContext, bool) {
	if c.entries == nil || c.order == nil {
		return search.ReviewContextResponse{}, nil, false
	}
	elem, ok := c.entries[key]
	if !ok {
		return search.ReviewContextResponse{}, nil, false
	}
	ent := elem.Value.(*reviewContextCacheEntry)
	if !now.Before(ent.expiresAt) {
		c.order.Remove(elem)
		delete(c.entries, key)
		c.totalBytes -= ent.bytes
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
		return search.ReviewContextResponse{}, nil, false
	}
	c.order.MoveToFront(elem)
	return cloneReviewContextResponse(ent.res), ent.prep, true
}

func (c *reviewContextCache) getLocked(key reviewContextCacheKey, now time.Time) (search.ReviewContextResponse, bool) {
	res, _, ok := c.getEntryLocked(key, now)
	return res, ok
}

func (c *reviewContextCache) putLocked(key reviewContextCacheKey, res search.ReviewContextResponse, now time.Time) {
	c.putEntryLocked(key, res, nil, now)
}

func (c *reviewContextCache) putEntryLocked(
	key reviewContextCacheKey,
	res search.ReviewContextResponse,
	prep *search.PreparedReviewContext,
	now time.Time,
) {
	maxEntries := c.effectiveMaxEntries()
	maxBytes := c.effectiveMaxBytes()
	entryBytes := reviewCacheEntryBytes(res, prep)
	expiresAt := now.Add(c.effectiveTTL())

	if c.entries != nil && c.order != nil {
		if elem, ok := c.entries[key]; ok {
			oldEnt := elem.Value.(*reviewContextCacheEntry)
			c.totalBytes -= oldEnt.bytes
			if c.totalBytes < 0 {
				c.totalBytes = 0
			}
			if entryBytes > maxBytes {
				c.order.Remove(elem)
				delete(c.entries, key)
				return
			}
			oldEnt.res = res
			oldEnt.prep = prep
			oldEnt.bytes = entryBytes
			oldEnt.expiresAt = expiresAt
			c.totalBytes += entryBytes
			c.order.MoveToFront(elem)
			c.evictToBudgetLocked(maxEntries, maxBytes, elem)
			return
		}
	}

	// Skip caching single entries that exceed the total cache byte budget.
	if entryBytes > maxBytes {
		return
	}

	if c.entries == nil {
		c.entries = make(map[reviewContextCacheKey]*list.Element, maxEntries)
	}
	if c.order == nil {
		c.order = list.New()
	}

	for c.order.Len() > 0 && (c.order.Len() >= maxEntries || c.totalBytes+entryBytes > maxBytes) {
		back := c.order.Back()
		if back == nil {
			break
		}
		victim := back.Value.(*reviewContextCacheEntry)
		c.order.Remove(back)
		delete(c.entries, victim.key)
		c.totalBytes -= victim.bytes
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
	}

	ent := &reviewContextCacheEntry{
		key:       key,
		res:       res,
		prep:      prep,
		bytes:     entryBytes,
		expiresAt: expiresAt,
	}
	c.entries[key] = c.order.PushFront(ent)
	c.totalBytes += entryBytes
}

func (c *reviewContextCache) evictToBudgetLocked(maxEntries int, maxBytes int64, keep *list.Element) {
	if c.order == nil {
		return
	}
	for c.order.Len() > 0 && (c.order.Len() > maxEntries || c.totalBytes > maxBytes) {
		back := c.order.Back()
		if back == nil || back == keep {
			break
		}
		victim := back.Value.(*reviewContextCacheEntry)
		c.order.Remove(back)
		delete(c.entries, victim.key)
		c.totalBytes -= victim.bytes
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
	}
}

// clear empties the LRU cache, resets totalBytes to 0, bumps the generation so
// in-flight pre-swap computations cannot repopulate the cache, cancels any
// remaining flights, and returns done channels for all currently running flight
// goroutines (both base and evidence flights) so callers (e.g. SwapStore) can
// drain them before closing an old Store.
func (c *reviewContextCache) clear() []<-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.totalBytes = 0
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

func (c *reviewContextCache) waitFlight(
	ctx context.Context,
	key reviewContextCacheKey,
	flight *reviewContextFlight,
) (search.ReviewContextResponse, *search.PreparedReviewContext, error) {
	select {
	case <-flight.done:
		if flight.err != nil {
			return search.ReviewContextResponse{}, nil, flight.err
		}
		return cloneReviewContextResponse(flight.res), flight.prep, nil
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
		return search.ReviewContextResponse{}, nil, ctx.Err()
	}
}

func (c *reviewContextCache) tryGetOrJoin(
	ctx context.Context,
	enforceGen bool,
	expectedGen uint64,
	key reviewContextCacheKey,
) (search.ReviewContextResponse, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return search.ReviewContextResponse{}, true, err
	}
	c.mu.Lock()
	if enforceGen && c.gen != expectedGen {
		c.mu.Unlock()
		return search.ReviewContextResponse{}, true, errReviewCacheStoreSwapped
	}
	if cached, ok := c.getLocked(key, c.now()); ok {
		c.mu.Unlock()
		return cached, true, nil
	}
	if flight, ok := c.inflight[key]; ok {
		flight.waiters++
		c.mu.Unlock()
		res, _, err := c.waitFlight(ctx, key, flight)
		return res, true, err
	}
	c.mu.Unlock()
	return search.ReviewContextResponse{}, false, nil
}

func (c *reviewContextCache) do(
	ctx context.Context,
	key reviewContextCacheKey,
	compute func(context.Context) (search.ReviewContextResponse, error),
	shouldCache func(search.ReviewContextResponse) bool,
) (search.ReviewContextResponse, error) {
	return c.doWithGen(ctx, false, 0, key, compute, shouldCache)
}

func (c *reviewContextCache) doWithGen(
	ctx context.Context,
	enforceGen bool,
	expectedGen uint64,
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
	if enforceGen && c.gen != expectedGen {
		c.mu.Unlock()
		return search.ReviewContextResponse{}, errReviewCacheStoreSwapped
	}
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
					c.putEntryLocked(key, toCache, nil, c.now())
				}
				flight.res = res
				flight.err = err
				close(flight.done)
				c.mu.Unlock()
			}()
			res, err = compute(flightCtx)
		}()
	}

	res, _, err := c.waitFlight(ctx, key, flight)
	return res, err
}

func (c *reviewContextCache) doPrepared(
	ctx context.Context,
	key reviewContextCacheKey,
	compute func(context.Context) (*search.PreparedReviewContext, error),
	shouldCache func(search.ReviewContextResponse) bool,
) (search.ReviewContextResponse, *search.PreparedReviewContext, error) {
	return c.doPreparedWithGen(ctx, false, 0, key, compute, shouldCache)
}

func (c *reviewContextCache) doPreparedWithGen(
	ctx context.Context,
	enforceGen bool,
	expectedGen uint64,
	key reviewContextCacheKey,
	compute func(context.Context) (*search.PreparedReviewContext, error),
	shouldCache func(search.ReviewContextResponse) bool,
) (search.ReviewContextResponse, *search.PreparedReviewContext, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return search.ReviewContextResponse{}, nil, err
	}

	for {
		c.mu.Lock()
		if enforceGen && c.gen != expectedGen {
			c.mu.Unlock()
			return search.ReviewContextResponse{}, nil, errReviewCacheStoreSwapped
		}
		if cachedRes, cachedPrep, ok := c.getEntryLocked(key, c.now()); ok && cachedPrep != nil {
			c.mu.Unlock()
			return cachedRes, cachedPrep, nil
		}

		existing, hasInflight := c.inflight[key]
		if hasInflight && !existing.hasPrep {
			// Wait for a non-prepared flight on the same key to finish before starting a prepared flight.
			existing.waiters++
			c.mu.Unlock()
			if _, _, err := c.waitFlight(ctx, key, existing); err != nil && ctx.Err() != nil {
				return search.ReviewContextResponse{}, nil, ctx.Err()
			}
			continue
		}

		flight := existing
		if hasInflight {
			flight.waiters++
			c.mu.Unlock()
			return c.waitFlight(ctx, key, flight)
		}

		flightCtx, flightCancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &reviewContextFlight{
			done:    make(chan struct{}),
			cancel:  flightCancel,
			waiters: 1,
			hasPrep: true,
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
				prep *search.PreparedReviewContext
				res  search.ReviewContextResponse
				err  error
			)
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("review_context singleflight panic: %v", r)
				}
				if err == nil && prep == nil {
					err = errors.New("review_context failed closed: prepared review context is nil")
				}
				if err == nil {
					res = prep.Response
				}
				cacheable := err == nil && flightCtx.Err() == nil && shouldCache != nil && shouldCache(res)
				c.mu.Lock()
				if c.inflight[key] == flight {
					delete(c.inflight, key)
				}
				delete(c.running, flight)
				if cacheable && c.gen == startGen && flightCtx.Err() == nil {
					// Reuse immutable prep.Response directly for ent.res (all cache readers
					// deep-clone on handoff), avoiding an uncharged second heap copy.
					c.putEntryLocked(key, res, prep, c.now())
				}
				flight.res = res
				flight.prep = prep
				flight.err = err
				close(flight.done)
				c.mu.Unlock()
			}()
			prep, err = compute(flightCtx)
		}()

		return c.waitFlight(ctx, key, flight)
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
	callPrepare := func(callCtx context.Context, callOpts search.ReviewContextOptions) (*search.PreparedReviewContext, error) {
		if s.reviewCache.prepareContextFn != nil {
			return s.reviewCache.prepareContextFn(callCtx, target, callOpts)
		}
		return target.Engine.PrepareReviewContext(callCtx, callOpts)
	}
	callEvidence := func(callCtx context.Context, prep *search.PreparedReviewContext, callEvOpts *search.ReviewEvidenceOptions) (*search.ReviewEvidence, error) {
		if s.reviewCache.computeEvidenceFn != nil {
			return s.reviewCache.computeEvidenceFn(callCtx, target, prep, callEvOpts)
		}
		return target.Engine.ComputePreparedReviewEvidence(callCtx, prep, callEvOpts)
	}
	callEngine := func(callCtx context.Context, callOpts search.ReviewContextOptions) (search.ReviewContextResponse, error) {
		if s.reviewContextFn != nil {
			return s.reviewContextFn(callCtx, target, callOpts)
		}
		if s.reviewCache.prepareContextFn != nil || s.reviewCache.computeEvidenceFn != nil {
			prep, err := callPrepare(callCtx, callOpts)
			if err != nil {
				return search.ReviewContextResponse{}, err
			}
			res := cloneReviewContextResponse(prep.Response)
			if callOpts.IncludeEvidence {
				ev, evErr := callEvidence(callCtx, prep, callOpts.Evidence)
				if evErr != nil {
					return search.ReviewContextResponse{}, evErr
				}
				res.Evidence = ev
			}
			return res, nil
		}
		return target.Engine.ReviewContext(callCtx, callOpts)
	}

	flightOpts := opts
	flightOpts.IncludeMemory = nil
	flightOpts.MaxMemoryTokens = 0

	// Retry at most once if SyncRepo advances/invalidates sync_state between
	// base preparation (doPreparedWithGen) and evidence computation (doWithGen),
	// preserving Engine.ReviewContext's 2-attempt drift-recovery behavior.
	for attempt := 0; attempt < 2; attempt++ {
		// Fail-closed bypass conditions: nil store, invalid/unclean/missing sync state,
		// non-SHA symbolic refs, or invalid negative depth bypass cache & singleflight.
		indexedHead, syncedAt, syncOK := reviewSyncStateCacheable(target.Store)
		if !syncOK || !isReviewSHA(params.BaseRef) || !isReviewSHA(params.Ref) || params.Depth < 0 {
			return callEngine(ctx, opts)
		}

		// Preserve existing s.reviewContextFn test-injection hook dispatch unchanged.
		if s.reviewContextFn != nil {
			key := normalizeReviewContextCacheKey(target.Name, indexedHead, syncedAt, params, isEvidence, evOpts)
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

		entryGen := s.reviewCache.currentGen()
		var evKey reviewContextCacheKey
		if isEvidence {
			evKey = normalizeReviewContextCacheKey(target.Name, indexedHead, syncedAt, params, true, evOpts)
			if cachedOrJoined, handled, err := s.reviewCache.tryGetOrJoin(ctx, true, entryGen, evKey); handled {
				if err != nil && attempt == 0 && search.IsReviewBaseDriftError(err) {
					continue
				}
				return cachedOrJoined, err
			}
		}

		baseKey := normalizeReviewContextCacheKey(target.Name, indexedHead, syncedAt, params, false, nil)
		baseOpts := flightOpts
		baseOpts.IncludeEvidence = false
		baseOpts.Evidence = nil

		baseRes, prep, err := s.reviewCache.doPreparedWithGen(
			ctx,
			true,
			entryGen,
			baseKey,
			func(flightCtx context.Context) (*search.PreparedReviewContext, error) {
				return callPrepare(flightCtx, baseOpts)
			},
			func(res search.ReviewContextResponse) bool {
				return reviewContextResponseCacheable(res, target.Store, indexedHead, syncedAt)
			},
		)
		if err != nil {
			if attempt == 0 && search.IsReviewBaseDriftError(err) {
				continue
			}
			return baseRes, err
		}
		if !isEvidence {
			return baseRes, nil
		}

		evRes, evErr := s.reviewCache.doWithGen(
			ctx,
			true,
			entryGen,
			evKey,
			func(flightCtx context.Context) (search.ReviewContextResponse, error) {
				ev, cErr := callEvidence(flightCtx, prep, evOpts)
				if cErr != nil {
					return search.ReviewContextResponse{}, cErr
				}
				out := cloneReviewContextResponse(baseRes)
				out.Evidence = ev
				return out, nil
			},
			func(res search.ReviewContextResponse) bool {
				return res.Evidence != nil && reviewContextResponseCacheable(res, target.Store, indexedHead, syncedAt)
			},
		)
		if evErr != nil && attempt == 0 && search.IsReviewBaseDriftError(evErr) {
			continue
		}
		return evRes, evErr
	}
	return callEngine(ctx, opts)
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
