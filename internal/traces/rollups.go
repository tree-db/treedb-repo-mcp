package traces

import (
	"context"
	"errors"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections"
	"github.com/zeebo/xxh3"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

// Execution path labels reported on TraceRollups.
const (
	ExecutionPathRowScan                 = "row_scan"
	ExecutionPathTypedColumnPart         = "typed_column_part"
	ExecutionPathTypedColumnPartHybrid   = "typed_column_part+sample_doc_fetch"
	ExecutionPathTypedColumnPartQuantile = "typed_column_part_scan"
)

// DefaultAdaptiveSelectiveSpanThreshold is the maximum equality-index posting
// count for which ComputeRollups routes a long-window (>24h) filtered query
// through row_scan instead of scanning all columnar parts. Verified on 20k–100k
// spans: row_scan is 5.4x–19.2x faster at <=1% selectivity, while columnar is
// 2.9x–15.1x faster at >=10% selectivity.
const DefaultAdaptiveSelectiveSpanThreshold = 512

// defaultMaxScanSpans is a package-internal test hook that always equals
// DefaultMaxScanSpans in production.
var defaultMaxScanSpans = DefaultMaxScanSpans

// ComputeRollups aggregates token, cache-hit, cost, latency percentile, and top
// error group KPIs over a time window while enforcing Stage 0 RLS Scope.
//
// Adaptive execution routing:
//   - Windows with effective span <= DefaultAdaptiveColumnarMinWindow (24h)
//     route to the start_ns_desc B+Tree row scan unless q.ForceColumnar is true,
//     avoiding fixed uncompacted columnar part-header overhead on short windows.
//   - Longer windows (> 24h, e.g. 7d/30d, or unbounded lower bounds) and queries
//     with q.ForceColumnar=true execute through gomap's native
//     ScanProjectedColumnsParallel path when typed_column_part sidecars are
//     active and Scope does not require array-valued ACLGroups matching.
func (s *TraceStore) ComputeRollups(ctx context.Context, q RollupQuery) (TraceRollups, error) {
	res := TraceRollups{TopErrors: []ErrorGroup{}}
	if s == nil {
		return res, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	now := time.Now().UTC()
	nowNs := now.UnixNano()
	sinceNs := q.SinceNs
	if sinceNs == 0 {
		win := q.Window
		if win <= 0 {
			win = DefaultRollupWindow
		}
		sinceNs = now.Add(-win).UnixNano()
	}
	maxScan := q.MaxScanSpans
	if maxScan <= 0 {
		maxScan = defaultMaxScanSpans
	}

	cs := compileScope(q.Scope)
	f := spanScanFilter{
		agentID:      strings.TrimSpace(q.AgentID),
		sessionID:    strings.TrimSpace(q.SessionID),
		repo:         strings.TrimSpace(q.Repo),
		client:       strings.TrimSpace(q.Client),
		model:        strings.TrimSpace(q.Model),
		sinceNs:      sinceNs,
		untilNs:      q.UntilNs,
		maxScanSpans: maxScan,
		needPayloads: false, // metadata-only scan: never allocate heavy payload strings
		scope:        cs,
	}

	// Columnar fast path: eligible when typed_column_part sidecars are active
	// and Stage 0 RLS Scope does not require array-valued ACLGroups matching.
	// Never uses unsafe unfiltered metadata-direct shortcuts when Scope != nil:
	// every row is checked against Scope predicates on projected columns.
	columnarEligible := s.columnarEnabled && (cs == nil || len(cs.aclGroups) == 0)
	useColumnarFirst := shouldUseColumnarRollups(q, sinceNs, nowNs)
	if columnarEligible && useColumnarFirst && !q.ForceColumnar && s.isSelectiveEqualityFilter(ctx, f, DefaultAdaptiveSelectiveSpanThreshold) {
		useColumnarFirst = false
	}
	if columnarEligible && useColumnarFirst {
		colRes, fallback, err := s.computeRollupsColumnar(ctx, f)
		if err != nil {
			return res, err
		}
		if !fallback {
			return colRes, nil
		}
	}

	rowRes, err := s.computeRollupsRowScan(ctx, f)
	if err != nil {
		return rowRes, err
	}
	// If the short-window row_scan shortcut exhausted its 5*maxScanSpans
	// timestamp inspection budget before reaching maxScanSpans matching spans,
	// fall back to columnar dictionary scanning to preserve exact filtered completeness.
	if columnarEligible && !useColumnarFirst && rowRes.Truncated && rowRes.TotalSpans < maxScan {
		colRes, fallback, colErr := s.computeRollupsColumnar(ctx, f)
		if colErr != nil {
			return res, colErr
		}
		if !fallback {
			return colRes, nil
		}
	}
	return rowRes, nil
}

func shouldUseColumnarRollups(q RollupQuery, sinceNs, nowNs int64) bool {
	if q.ForceColumnar {
		return true
	}
	// Client and Scope.AllowedRepos have no B+Tree equality index, so row_scan's
	// 5*maxScanSpans timestamp inspection budget could miss selective matches in
	// busy short windows; retain columnar dictionary scanning for those filters.
	if strings.TrimSpace(q.Client) != "" || (q.Scope != nil && len(q.Scope.AllowedRepos) > 0) {
		return true
	}
	if sinceNs <= 0 {
		return true
	}
	effectiveUntilNs := q.UntilNs
	if effectiveUntilNs <= 0 {
		effectiveUntilNs = nowNs
	}
	return time.Duration(effectiveUntilNs-sinceNs) > DefaultAdaptiveColumnarMinWindow
}

// isSelectiveEqualityFilter probes the most selective present indexed equality
// predicate (session_id, agent_id, repo, model, tenant_id) with a strict upper
// bound of threshold spans. If any indexed predicate matches <= threshold spans,
// row_scan avoids scanning every columnar part and is 5x–19x faster even on
// 7d/30d windows.
func (s *TraceStore) isSelectiveEqualityFilter(ctx context.Context, f spanScanFilter, threshold int) bool {
	if s == nil || threshold <= 0 {
		return false
	}
	type probe struct {
		index string
		val   string
	}
	var probes [5]probe
	n := 0
	if f.sessionID != "" {
		probes[n] = probe{index: "session_id", val: f.sessionID}
		n++
	}
	if f.agentID != "" {
		probes[n] = probe{index: "agent_id", val: f.agentID}
		n++
	}
	if f.repo != "" {
		probes[n] = probe{index: "repo", val: f.repo}
		n++
	}
	if f.model != "" {
		probes[n] = probe{index: "model", val: f.model}
		n++
	}
	if f.scope != nil && f.scope.tenantID != "" {
		probes[n] = probe{index: "tenant_id", val: f.scope.tenantID}
		n++
	}
	if n == 0 {
		return false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return false
	}
	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	for i := 0; i < n; i++ {
		if ctx.Err() != nil {
			return false
		}
		if s.opts.EnableEngineRLS {
			qRes, err := col.QueryRowsWithIndexes(rlsCtx, collections.IndexedRowQueryRequest{
				Predicates: []collections.IndexedScalarPredicate{{
					IndexName: probes[i].index,
					Op:        collections.IndexedPredicateEq,
					Value:     probes[i].val,
				}},
				Limit: threshold + 1,
			})
			if err == nil && len(qRes.Rows) <= threshold {
				return true
			}
			continue
		}
		_, more, err := col.FindByIndexValueLimit(probes[i].index, probes[i].val, threshold)
		if err == nil && !more {
			return true
		}
	}
	return false
}

type columnarErrGroupAcc struct {
	count         int
	bestStartNs   int64
	bestTraceID   string
	bestSpanID    string
	hasBestSample bool
}

func (a *columnarErrGroupAcc) consider(startNs int64, traceID, spanID string) {
	a.count++
	if !a.hasBestSample || startNs > a.bestStartNs || (startNs == a.bestStartNs && (traceID < a.bestTraceID || (traceID == a.bestTraceID && spanID < a.bestSpanID))) {
		a.hasBestSample = true
		a.bestStartNs = startNs
		a.bestTraceID = strings.Clone(traceID)
		a.bestSpanID = strings.Clone(spanID)
	}
}

func (a *columnarErrGroupAcc) merge(other *columnarErrGroupAcc) {
	a.count += other.count
	if other.hasBestSample {
		if !a.hasBestSample || other.bestStartNs > a.bestStartNs || (other.bestStartNs == a.bestStartNs && (other.bestTraceID < a.bestTraceID || (other.bestTraceID == a.bestTraceID && other.bestSpanID < a.bestSpanID))) {
			a.hasBestSample = true
			a.bestStartNs = other.bestStartNs
			a.bestTraceID = other.bestTraceID
			a.bestSpanID = other.bestSpanID
		}
	}
}

type columnarRollupWorkerAcc struct {
	totalSpans        int
	errorSpans        int
	inputTokens       int64
	outputTokens      int64
	reasoningTokens   int64
	cacheReadTokens   int64
	cacheCreateTokens int64
	costUSD           float64
	traceHashes       map[uint64]struct{}
	durations         []int64
	errGroups         map[string]*columnarErrGroupAcc
}

func (s *TraceStore) computeRollupsColumnar(ctx context.Context, f spanScanFilter) (TraceRollups, bool, error) {
	for attempt := 0; attempt < 6; attempt++ {
		res, fallback, err := s.computeRollupsColumnarOnce(ctx, f)
		if err != nil && isRetriableReadSpanErr(err) && attempt < 5 {
			select {
			case <-ctx.Done():
				return res, false, ctx.Err()
			case <-time.After(writeSpanRetryBackoff(attempt)):
			}
			continue
		}
		return res, fallback, err
	}
	return TraceRollups{TopErrors: []ErrorGroup{}}, false, nil
}

func (s *TraceStore) computeRollupsColumnarOnce(ctx context.Context, f spanScanFilter) (TraceRollups, bool, error) {
	res := TraceRollups{TopErrors: []ErrorGroup{}}

	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return res, false, errors.New("traces: store is closed")
	}
	if f.sinceNs > 0 && f.untilNs > 0 && f.sinceNs > f.untilNs {
		res.ColumnarAggUsed = true
		res.DocFetches = 0
		res.ExecutionPath = ExecutionPathTypedColumnPart
		res.MetricPaths = columnarMetricPaths(0)
		return res, false, nil
	}

	// Always-projected metric columns (indices 0..11).
	colNames := make([]string, 0, 18)
	colNames = append(colNames,
		"start_ns",            // 0
		"trace_id",            // 1
		"span_id",             // 2
		"status",              // 3
		"error_type",          // 4
		"duration_ms",         // 5
		"input_tokens",        // 6
		"output_tokens",       // 7
		"reasoning_tokens",    // 8
		"cache_read_tokens",   // 9
		"cache_create_tokens", // 10
		"cost_usd",            // 11
	)
	const (
		idxStartNs     = 0
		idxTraceID     = 1
		idxSpanID      = 2
		idxStatus      = 3
		idxErrorType   = 4
		idxDurationMs  = 5
		idxInputTok    = 6
		idxOutputTok   = 7
		idxReasonTok   = 8
		idxCacheRead   = 9
		idxCacheCreate = 10
		idxCostUSD     = 11
	)

	idxRepo := -1
	if f.repo != "" || (f.scope != nil && len(f.scope.allowedRepos) > 0) {
		idxRepo = len(colNames)
		colNames = append(colNames, "repo")
	}
	idxClient := -1
	if f.client != "" {
		idxClient = len(colNames)
		colNames = append(colNames, "client")
	}
	idxModel := -1
	if f.model != "" {
		idxModel = len(colNames)
		colNames = append(colNames, "model")
	}
	idxAgentID := -1
	if f.agentID != "" {
		idxAgentID = len(colNames)
		colNames = append(colNames, "agent_id")
	}
	idxSessionID := -1
	if f.sessionID != "" {
		idxSessionID = len(colNames)
		colNames = append(colNames, "session_id")
	}
	idxTenantID := -1
	if f.scope != nil && f.scope.tenantID != "" {
		idxTenantID = len(colNames)
		colNames = append(colNames, "tenant_id")
	}

	// Zone-map predicates on non-nullable start_ns and dictionary string columns
	// prune entire out-of-window / non-matching typed_column_part parts before
	// decoding any column payloads.
	var zonePreds []collections.ColumnZonePredicate
	if f.sinceNs > 0 {
		zonePreds = append(zonePreds, collections.ColumnZonePredicate{
			Column: "start_ns",
			Op:     collections.ColumnZoneOpGte,
			IntVal: f.sinceNs,
		})
	}
	if f.untilNs > 0 {
		zonePreds = append(zonePreds, collections.ColumnZonePredicate{
			Column: "start_ns",
			Op:     collections.ColumnZoneOpLte,
			IntVal: f.untilNs,
		})
	}
	if f.repo != "" {
		zonePreds = append(zonePreds, collections.ColumnZonePredicate{
			Column:   "repo",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.repo,
		})
	}
	if f.model != "" {
		zonePreds = append(zonePreds, collections.ColumnZonePredicate{
			Column:   "model",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.model,
		})
	}
	if f.agentID != "" {
		zonePreds = append(zonePreds, collections.ColumnZonePredicate{
			Column:   "agent_id",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.agentID,
		})
	}
	if f.sessionID != "" {
		zonePreds = append(zonePreds, collections.ColumnZonePredicate{
			Column:   "session_id",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.sessionID,
		})
	}
	if f.scope != nil && f.scope.tenantID != "" {
		zonePreds = append(zonePreds, collections.ColumnZonePredicate{
			Column:   "tenant_id",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.scope.tenantID,
		})
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > 8 {
		workers = 8
	}

	var accMu sync.Mutex
	workerAccs := make([]*columnarRollupWorkerAcc, workers)
	getWorkerAcc := func(workerID int) *columnarRollupWorkerAcc {
		if workerID >= 0 && workerID < len(workerAccs) {
			if acc := workerAccs[workerID]; acc != nil {
				return acc
			}
			acc := &columnarRollupWorkerAcc{
				traceHashes: make(map[uint64]struct{}, 256),
				durations:   make([]int64, 0, 256),
				errGroups:   make(map[string]*columnarErrGroupAcc, 8),
			}
			workerAccs[workerID] = acc
			return acc
		}
		accMu.Lock()
		defer accMu.Unlock()
		acc := &columnarRollupWorkerAcc{
			traceHashes: make(map[uint64]struct{}, 256),
			durations:   make([]int64, 0, 256),
			errGroups:   make(map[string]*columnarErrGroupAcc, 8),
		}
		workerAccs = append(workerAccs, acc)
		return acc
	}

	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	_, err := col.ScanProjectedColumnsParallel(rlsCtx, colNames, collections.ColumnarBatchScanOptions{
		Workers:        workers,
		ZonePredicates: zonePreds,
	}, func(workerID int, batch *collections.ProjectedColumnBatch) error {
		if batch == nil || batch.Rows == 0 {
			return nil
		}
		rows := batch.Rows
		cols := batch.Columns
		vis := batch.Visible

		// Precompute dictionary match tables per batch for fast O(1) per-row filtering.
		// If any required filter dictionary has 0 matching codes in this part, skip
		// the entire batch immediately.
		var repoMask, clientMask, modelMask, agentMask, sessionMask, tenantMask []bool
		if idxRepo >= 0 {
			var anyMatch bool
			repoMask, anyMatch = buildStringColFilterMask(&cols[idxRepo], func(v string) bool {
				if f.repo != "" && v != f.repo {
					return false
				}
				if f.scope != nil && len(f.scope.allowedRepos) > 0 {
					_, ok := f.scope.allowedRepos[strings.ToLower(strings.TrimSpace(v))]
					return ok
				}
				return true
			})
			if repoMask != nil && !anyMatch {
				return nil
			}
		}
		if idxClient >= 0 {
			var anyMatch bool
			clientMask, anyMatch = buildStringColFilterMask(&cols[idxClient], func(v string) bool {
				return strings.EqualFold(v, f.client)
			})
			if clientMask != nil && !anyMatch {
				return nil
			}
		}
		if idxModel >= 0 {
			var anyMatch bool
			modelMask, anyMatch = buildStringColFilterMask(&cols[idxModel], func(v string) bool {
				return v == f.model
			})
			if modelMask != nil && !anyMatch {
				return nil
			}
		}
		if idxAgentID >= 0 {
			var anyMatch bool
			agentMask, anyMatch = buildStringColFilterMask(&cols[idxAgentID], func(v string) bool {
				return v == f.agentID
			})
			if agentMask != nil && !anyMatch {
				return nil
			}
		}
		if idxSessionID >= 0 {
			var anyMatch bool
			sessionMask, anyMatch = buildStringColFilterMask(&cols[idxSessionID], func(v string) bool {
				return v == f.sessionID
			})
			if sessionMask != nil && !anyMatch {
				return nil
			}
		}
		if idxTenantID >= 0 {
			var anyMatch bool
			tenantMask, anyMatch = buildStringColFilterMask(&cols[idxTenantID], func(v string) bool {
				return v == f.scope.tenantID
			})
			if tenantMask != nil && !anyMatch {
				return nil
			}
		}

		// Precompute status == "error" dictionary mask.
		statusErrMask, _ := buildStringColFilterMask(&cols[idxStatus], func(v string) bool {
			return strings.EqualFold(v, "error")
		})

		acc := getWorkerAcc(workerID)
		cStart := &cols[idxStartNs]
		cTrace := &cols[idxTraceID]
		cSpan := &cols[idxSpanID]
		cStatus := &cols[idxStatus]
		cErrType := &cols[idxErrorType]
		cDur := &cols[idxDurationMs]
		cInTok := &cols[idxInputTok]
		cOutTok := &cols[idxOutputTok]
		cReasTok := &cols[idxReasonTok]
		cCacheR := &cols[idxCacheRead]
		cCacheC := &cols[idxCacheCreate]
		cCost := &cols[idxCostUSD]

		for r := 0; r < rows; r++ {
			if vis != nil && !vis[r] {
				continue
			}
			startNs := projectedInt64At(cStart, r)
			if f.sinceNs > 0 && startNs < f.sinceNs {
				continue
			}
			if f.untilNs > 0 && startNs > f.untilNs {
				continue
			}
			if idxTenantID >= 0 && !matchStringColAt(&cols[idxTenantID], r, tenantMask, func(v string) bool { return v == f.scope.tenantID }) {
				continue
			}
			if idxRepo >= 0 && !matchStringColAt(&cols[idxRepo], r, repoMask, func(v string) bool {
				if f.repo != "" && v != f.repo {
					return false
				}
				if f.scope != nil && len(f.scope.allowedRepos) > 0 {
					_, ok := f.scope.allowedRepos[strings.ToLower(strings.TrimSpace(v))]
					return ok
				}
				return true
			}) {
				continue
			}
			if idxClient >= 0 && !matchStringColAt(&cols[idxClient], r, clientMask, func(v string) bool { return strings.EqualFold(v, f.client) }) {
				continue
			}
			if idxModel >= 0 && !matchStringColAt(&cols[idxModel], r, modelMask, func(v string) bool { return v == f.model }) {
				continue
			}
			if idxAgentID >= 0 && !matchStringColAt(&cols[idxAgentID], r, agentMask, func(v string) bool { return v == f.agentID }) {
				continue
			}
			if idxSessionID >= 0 && !matchStringColAt(&cols[idxSessionID], r, sessionMask, func(v string) bool { return v == f.sessionID }) {
				continue
			}

			acc.totalSpans++
			acc.traceHashes[projectedStringHashAt(cTrace, r)] = struct{}{}
			acc.inputTokens += projectedInt64At(cInTok, r)
			acc.outputTokens += projectedInt64At(cOutTok, r)
			acc.reasoningTokens += projectedInt64At(cReasTok, r)
			acc.cacheReadTokens += projectedInt64At(cCacheR, r)
			acc.cacheCreateTokens += projectedInt64At(cCacheC, r)
			acc.costUSD += projectedFloat64At(cCost, r)

			if dur := projectedInt64At(cDur, r); dur >= 0 {
				acc.durations = append(acc.durations, dur)
			}

			isErrStatus := matchStringColAt(cStatus, r, statusErrMask, func(v string) bool { return strings.EqualFold(v, "error") })
			errType := projectedStringAt(cErrType, r)
			if isErrStatus || errType != "" {
				acc.errorSpans++
				et := strings.TrimSpace(errType)
				if et == "" {
					et = "error"
				}
				g, ok := acc.errGroups[et]
				if !ok {
					etCopy := strings.Clone(et)
					g = &columnarErrGroupAcc{}
					acc.errGroups[etCopy] = g
				}
				g.consider(startNs, projectedStringAt(cTrace, r), projectedStringAt(cSpan, r))
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, collections.ErrColumnQueryPlanUnsupported) {
			return res, true, nil
		}
		return res, false, err
	}

	// Merge worker-local accumulators.
	totalDur := 0
	totalTracesEst := 0
	for _, acc := range workerAccs {
		if acc == nil {
			continue
		}
		res.TotalSpans += acc.totalSpans
		res.ErrorSpans += acc.errorSpans
		res.InputTokens += acc.inputTokens
		res.OutputTokens += acc.outputTokens
		res.ReasoningTokens += acc.reasoningTokens
		res.CacheReadTokens += acc.cacheReadTokens
		res.CacheCreateTokens += acc.cacheCreateTokens
		res.CostUSD += acc.costUSD
		totalDur += len(acc.durations)
		totalTracesEst += len(acc.traceHashes)
	}

	// If the window contains more matching spans than the effective scan cap
	// (f.maxScanSpans, defaulting to DefaultMaxScanSpans), fall back to
	// newest-first row-scan to preserve exact newest-N truncation semantics and
	// Truncated=true parity with computeRollupsRowScan.
	if f.maxScanSpans > 0 && res.TotalSpans > f.maxScanSpans {
		return res, true, nil
	}

	// Distinct trace count.
	mergedTraces := make(map[uint64]struct{}, totalTracesEst)
	durations := make([]int64, 0, totalDur)
	mergedErrs := make(map[string]*columnarErrGroupAcc, 16)
	for _, acc := range workerAccs {
		if acc == nil {
			continue
		}
		for h := range acc.traceHashes {
			mergedTraces[h] = struct{}{}
		}
		durations = append(durations, acc.durations...)
		for et, g := range acc.errGroups {
			dst, ok := mergedErrs[et]
			if !ok {
				cp := *g
				mergedErrs[et] = &cp
			} else {
				dst.merge(g)
			}
		}
	}

	res.TotalTraces = len(mergedTraces)
	if denom := res.InputTokens + res.CacheReadTokens + res.CacheCreateTokens; denom > 0 {
		pct := float64(res.CacheReadTokens) * 100.0 / float64(denom)
		res.CacheHitPct = math.Round(pct*10) / 10
	}

	if len(durations) > 0 {
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		res.P50LatencyMs = float64(percentileInt64(durations, 0.50))
		res.P95LatencyMs = float64(percentileInt64(durations, 0.95))
	}

	docFetches := 0
	if len(mergedErrs) > 0 {
		type rankedErr struct {
			errorType string
			acc       *columnarErrGroupAcc
		}
		ranked := make([]rankedErr, 0, len(mergedErrs))
		for et, g := range mergedErrs {
			ranked = append(ranked, rankedErr{errorType: et, acc: g})
		}
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].acc.count != ranked[j].acc.count {
				return ranked[i].acc.count > ranked[j].acc.count
			}
			return ranked[i].errorType < ranked[j].errorType
		})
		if len(ranked) > maxTopErrorGroups {
			ranked = ranked[:maxTopErrorGroups]
		}

		groups := make([]ErrorGroup, 0, len(ranked))
		needSampleMsg := f.scope == nil || !f.scope.redactPayloads
		var reader *doccodec.Reader
		var rawBuf, scratch []byte
		if needSampleMsg {
			var rErr error
			reader, rErr = doccodec.NewReader(col)
			if rErr != nil {
				return res, false, rErr
			}
			defer reader.Close()
		}

		for _, item := range ranked {
			eg := ErrorGroup{
				ErrorType:     item.errorType,
				Count:         item.acc.count,
				SampleTraceID: item.acc.bestTraceID,
			}
			if needSampleMsg && item.acc.hasBestSample {
				doc, buf, found, gErr := reader.GetIntoJSONContext(rlsCtx, SpanKey(item.acc.bestTraceID, item.acc.bestSpanID), rawBuf)
				rawBuf = buf
				docFetches++
				if gErr != nil {
					return res, false, gErr
				}
				if found && len(doc) > 0 {
					sampleMsg, encAlg, tenantID, dErr := extractErrorMessageEncAlgAndTenant(doc, &scratch)
					if dErr != nil {
						return res, false, dErr
					}
					if sampleMsg != "" && encAlg != "" {
						if s.opts.PayloadCipher == nil {
							sampleMsg = ""
						} else {
							dec, decErr := decryptSpanField(ctx, s.opts.PayloadCipher, tenantID, item.acc.bestTraceID, item.acc.bestSpanID, "error_message", sampleMsg)
							if decErr != nil {
								return res, false, decErr
							}
							sampleMsg = dec
						}
					}
					eg.SampleMessage = sampleMsg
				}
			}
			groups = append(groups, eg)
		}
		res.TopErrors = groups
	}

	res.ColumnarAggUsed = true
	res.DocFetches = docFetches
	if docFetches == 0 {
		res.ExecutionPath = ExecutionPathTypedColumnPart
	} else {
		res.ExecutionPath = ExecutionPathTypedColumnPartHybrid
	}
	res.MetricPaths = columnarMetricPaths(docFetches)
	return res, false, nil
}

func columnarMetricPaths(docFetches int) map[string]string {
	topErrorsPath := ExecutionPathTypedColumnPart
	if docFetches > 0 {
		topErrorsPath = ExecutionPathTypedColumnPartHybrid
	}
	return map[string]string{
		"totals_and_tokens": ExecutionPathTypedColumnPart,
		"cost_usd":          ExecutionPathTypedColumnPart,
		"latency_quantiles": ExecutionPathTypedColumnPartQuantile,
		"top_errors":        topErrorsPath,
	}
}

func rowScanMetricPaths() map[string]string {
	return map[string]string{
		"totals_and_tokens": ExecutionPathRowScan,
		"cost_usd":          ExecutionPathRowScan,
		"latency_quantiles": ExecutionPathRowScan,
		"top_errors":        ExecutionPathRowScan,
	}
}

func (s *TraceStore) computeRollupsRowScan(ctx context.Context, f spanScanFilter) (TraceRollups, error) {
	res := TraceRollups{
		TopErrors:     []ErrorGroup{},
		ExecutionPath: ExecutionPathRowScan,
		MetricPaths:   rowScanMetricPaths(),
	}

	traceIDs := make(map[string]struct{})
	durations := make([]int64, 0, 256)
	type rowErrGroupAcc struct {
		group       ErrorGroup
		bestStartNs int64
		bestSpanID  string
		hasSample   bool
	}
	errGroups := make(map[string]*rowErrGroupAcc)
	var sampleDecErr error

	_, docFetches, truncated, err := s.scanFilteredSpansWithStats(ctx, f, func(rec *SpanRecord) {
		res.TotalSpans++
		traceIDs[rec.TraceID] = struct{}{}
		res.InputTokens += rec.InputTokens
		res.OutputTokens += rec.OutputTokens
		res.ReasoningTokens += rec.ReasoningTokens
		res.CacheReadTokens += rec.CacheReadTokens
		res.CacheCreateTokens += rec.CacheCreateTokens
		res.CostUSD += rec.CostUSD
		if rec.DurationMs >= 0 {
			durations = append(durations, rec.DurationMs)
		}
		if strings.EqualFold(rec.Status, "error") || rec.ErrorType != "" {
			res.ErrorSpans++
			et := strings.TrimSpace(rec.ErrorType)
			if et == "" {
				et = "error"
			}
			g, ok := errGroups[et]
			if !ok {
				g = &rowErrGroupAcc{
					group: ErrorGroup{ErrorType: et},
				}
				errGroups[et] = g
			}
			g.group.Count++
			isNewer := !g.hasSample || rec.StartNs > g.bestStartNs || (rec.StartNs == g.bestStartNs && (rec.TraceID < g.group.SampleTraceID || (rec.TraceID == g.group.SampleTraceID && rec.SpanID < g.bestSpanID)))
			if isNewer {
				sampleMsg := rec.ErrorMessage
				if f.scope != nil && f.scope.redactPayloads {
					sampleMsg = ""
				} else if sampleMsg != "" && rec.PayloadEncAlg != "" {
					if s.opts.PayloadCipher == nil {
						sampleMsg = ""
					} else if sampleDecErr == nil {
						dec, decErr := decryptSpanField(ctx, s.opts.PayloadCipher, rec.TenantID, rec.TraceID, rec.SpanID, "error_message", sampleMsg)
						if decErr != nil {
							sampleDecErr = decErr
						} else {
							sampleMsg = dec
						}
					}
				}
				g.hasSample = true
				g.bestStartNs = rec.StartNs
				g.bestSpanID = rec.SpanID
				g.group.SampleTraceID = rec.TraceID
				g.group.SampleMessage = sampleMsg
			}
		}
	})
	if err != nil {
		return res, err
	}
	if sampleDecErr != nil {
		return res, sampleDecErr
	}

	res.TotalTraces = len(traceIDs)
	res.Truncated = truncated
	res.DocFetches = docFetches

	if denom := res.InputTokens + res.CacheReadTokens + res.CacheCreateTokens; denom > 0 {
		pct := float64(res.CacheReadTokens) * 100.0 / float64(denom)
		res.CacheHitPct = math.Round(pct*10) / 10
	}

	if len(durations) > 0 {
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		res.P50LatencyMs = float64(percentileInt64(durations, 0.50))
		res.P95LatencyMs = float64(percentileInt64(durations, 0.95))
	}

	if len(errGroups) > 0 {
		groups := make([]ErrorGroup, 0, len(errGroups))
		for _, g := range errGroups {
			groups = append(groups, g.group)
		}
		sort.Slice(groups, func(i, j int) bool {
			if groups[i].Count != groups[j].Count {
				return groups[i].Count > groups[j].Count
			}
			return groups[i].ErrorType < groups[j].ErrorType
		})
		if len(groups) > maxTopErrorGroups {
			groups = groups[:maxTopErrorGroups]
		}
		res.TopErrors = groups
	}
	return res, nil
}

func extractErrorMessageEncAlgAndTenant(raw []byte, scratch *[]byte) (string, string, string, error) {
	var msg, alg, tenantID string
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "error_message":
			msg, err = jsoncodec.String(val, dt, scratch)
		case "payload_enc_alg":
			alg, err = jsoncodec.String(val, dt, scratch)
		case "tenant_id":
			tenantID, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
	return msg, alg, tenantID, err
}

func projectedInt64At(col *collections.ProjectedColumnSlice, row int) int64 {
	if col.Valid != nil && !col.Valid[row] {
		return 0
	}
	if col.Missing != nil && col.Missing[row] {
		return 0
	}
	if row < len(col.Int64s) {
		return col.Int64s[row]
	}
	return 0
}

func projectedFloat64At(col *collections.ProjectedColumnSlice, row int) float64 {
	if col.Valid != nil && !col.Valid[row] {
		return 0
	}
	if col.Missing != nil && col.Missing[row] {
		return 0
	}
	if row < len(col.Float64s) {
		return col.Float64s[row]
	}
	return 0
}

func projectedStringAt(col *collections.ProjectedColumnSlice, row int) string {
	if col.Valid != nil && !col.Valid[row] {
		return ""
	}
	if col.Missing != nil && col.Missing[row] {
		return ""
	}
	if len(col.DictCodes) > 0 {
		code := int(col.DictCodes[row])
		if code >= 0 && code < len(col.Dict) {
			return col.Dict[code]
		}
		if code >= 0 && code < len(col.DictBytes) {
			return string(col.DictBytes[code])
		}
		return ""
	}
	if row < len(col.Strings) {
		return col.Strings[row]
	}
	if row < len(col.Bytes) {
		return string(col.Bytes[row])
	}
	return ""
}

func projectedStringHashAt(col *collections.ProjectedColumnSlice, row int) uint64 {
	if col.Valid != nil && !col.Valid[row] {
		return xxh3.HashString("")
	}
	if col.Missing != nil && col.Missing[row] {
		return xxh3.HashString("")
	}
	if len(col.DictCodes) > 0 {
		code := int(col.DictCodes[row])
		if code >= 0 && code < len(col.DictBytes) {
			return xxh3.Hash(col.DictBytes[code])
		}
		if code >= 0 && code < len(col.Dict) {
			return xxh3.HashString(col.Dict[code])
		}
		return xxh3.HashString("")
	}
	if row < len(col.Bytes) {
		return xxh3.Hash(col.Bytes[row])
	}
	if row < len(col.Strings) {
		return xxh3.HashString(col.Strings[row])
	}
	return xxh3.HashString("")
}

func buildStringColFilterMask(col *collections.ProjectedColumnSlice, pred func(string) bool) ([]bool, bool) {
	if len(col.DictCodes) == 0 {
		return nil, true
	}
	n := len(col.Dict)
	if len(col.DictBytes) > n {
		n = len(col.DictBytes)
	}
	if n == 0 {
		// All rows in this part have missing/empty value.
		return []bool{}, pred("")
	}
	mask := make([]bool, n)
	anyMatch := false
	for i := 0; i < n; i++ {
		var v string
		if i < len(col.Dict) {
			v = col.Dict[i]
		} else {
			v = string(col.DictBytes[i])
		}
		if pred(v) {
			mask[i] = true
			anyMatch = true
		}
	}
	// If column has nulls/missing rows and empty string matches pred, batch cannot be skipped.
	if !anyMatch && (col.Valid != nil || col.Missing != nil) && pred("") {
		anyMatch = true
	}
	return mask, anyMatch
}

func matchStringColAt(col *collections.ProjectedColumnSlice, row int, dictMask []bool, pred func(string) bool) bool {
	if (col.Valid != nil && !col.Valid[row]) || (col.Missing != nil && col.Missing[row]) {
		return pred("")
	}
	if dictMask != nil && len(col.DictCodes) > 0 {
		code := int(col.DictCodes[row])
		if code >= 0 && code < len(dictMask) {
			return dictMask[code]
		}
		return pred("")
	}
	return pred(projectedStringAt(col, row))
}

func percentileInt64(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}
