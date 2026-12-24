package traces

import (
	"bytes"
	"container/heap"
	"context"
	"errors"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

// ExecutionPathColumnarTopK is reported on ListTracesResult when filtered trace
// discovery executes via native typed_column_part Top-K scanning followed by
// bounded trace_id metadata completion.
const ExecutionPathColumnarTopK = "typed_column_part_topk"

type topKTraceEntry struct {
	traceID string
	startNs int64
	index   int
}

// minStartNsHeap keeps the smallest (worst) top-K trace at index 0.
// Tie-break matches ListTraces order (StartNs DESC, TraceID ASC), so a larger
// TraceID is worse and evicted first.
type minStartNsHeap []*topKTraceEntry

func (h minStartNsHeap) Len() int { return len(h) }
func (h minStartNsHeap) Less(i, j int) bool {
	if h[i].startNs != h[j].startNs {
		return h[i].startNs < h[j].startNs
	}
	return h[i].traceID > h[j].traceID
}
func (h minStartNsHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *minStartNsHeap) Push(x any) {
	e := x.(*topKTraceEntry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *minStartNsHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.index = -1
	*h = old[:n-1]
	return e
}

type topKTraceTracker struct {
	mu                 sync.Mutex
	k                  int
	untilNs            int64
	afterTraceID       string
	byID               map[string]*topKTraceEntry
	excludedAtUntil    map[string]struct{}
	h                  minStartNsHeap
	bound              *collections.ColumnTopKBound
	boundTightened     bool
	excludedAfterBound bool
	hasMore            bool
}

func newTopKTraceTracker(k int, untilNs int64, afterTraceID string, bound *collections.ColumnTopKBound) *topKTraceTracker {
	t := &topKTraceTracker{
		k:            k,
		untilNs:      untilNs,
		afterTraceID: afterTraceID,
		byID:         make(map[string]*topKTraceEntry, min(k+1, 256)),
		h:            make(minStartNsHeap, 0, min(k+1, 256)),
		bound:        bound,
	}
	if afterTraceID != "" {
		t.excludedAtUntil = make(map[string]struct{}, 8)
	}
	return t
}

func (t *topKTraceTracker) updateBoundLocked() {
	if len(t.h) == t.k {
		t.bound.Update(t.h[0].startNs)
		t.boundTightened = true
	}
}

func (t *topKTraceTracker) mergeBatch(local map[string]int64) {
	if len(local) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for tid, ns := range local {
		if t.excludedAtUntil != nil {
			if _, skip := t.excludedAtUntil[tid]; skip {
				continue
			}
			if ns == t.untilNs && tid <= t.afterTraceID {
				t.excludedAtUntil[tid] = struct{}{}
				if prev, ok := t.byID[tid]; ok {
					delete(t.byID, tid)
					heap.Remove(&t.h, prev.index)
					if t.boundTightened {
						// A previously-admitted older span of an excluded trace
						// could have raised TopKBound too early; fail closed to
						// row scan so no candidate can ever be false-pruned.
						t.excludedAfterBound = true
					}
				}
				continue
			}
		}
		if e, ok := t.byID[tid]; ok {
			if ns > e.startNs {
				e.startNs = ns
				heap.Fix(&t.h, e.index)
				t.updateBoundLocked()
			}
			continue
		}
		if len(t.h) < t.k {
			e := &topKTraceEntry{traceID: tid, startNs: ns}
			t.byID[tid] = e
			heap.Push(&t.h, e)
			t.updateBoundLocked()
			continue
		}
		t.hasMore = true
		worst := t.h[0]
		if ns > worst.startNs || (ns == worst.startNs && tid < worst.traceID) {
			delete(t.byID, worst.traceID)
			worst.traceID = tid
			worst.startNs = ns
			t.byID[tid] = worst
			heap.Fix(&t.h, 0)
			t.updateBoundLocked()
		}
	}
}

func (t *topKTraceTracker) finalize() (entries []topKTraceEntry, hasMore bool, excludedAfterBound bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.excludedAfterBound {
		return nil, false, true
	}
	out := make([]topKTraceEntry, len(t.h))
	for i, e := range t.h {
		out[i] = *e
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].startNs != out[j].startNs {
			return out[i].startNs > out[j].startNs
		}
		return out[i].traceID < out[j].traceID
	})
	return out, t.hasMore, false
}

// shouldUseColumnarListTraces reports whether ListTraces should execute Phase 1
// candidate discovery via native typed_column_part Top-K scanning.
//
// Unfiltered newest-first and time-windowed queries run directly on the
// start_ns_desc B+Tree index with deterministic early-stop (~2.5-5 ms at 1M
// spans), while attribute-filtered queries (repo, agent, model, client, status,
// allowed_repos, tenant) benefit 2x-5x from columnar zone/dictionary pruning +
// TopKBound unless a selective equality index already fits within 512 spans.
func (s *TraceStore) shouldUseColumnarListTraces(ctx context.Context, q ListTracesQuery, f spanScanFilter, offset, limit int) bool {
	if s == nil || !s.columnarEnabled {
		return false
	}
	if f.queryLower != "" || q.MaxScanSpans > 0 || q.HideInternal {
		return false
	}
	if f.toolName != "" {
		return false
	}
	if f.scope != nil && len(f.scope.aclGroups) > 0 {
		return false
	}
	// Keep Top-K heap strictly bounded.
	if offset+limit+1 > DefaultMaxScanSpans {
		return false
	}
	hasAttrFilter := f.repo != "" ||
		f.agentID != "" ||
		len(f.agentSessions) > 0 ||
		f.client != "" ||
		f.model != "" ||
		f.status != "" ||
		(f.scope != nil && (f.scope.tenantID != "" || len(f.scope.allowedRepos) > 0))
	if !hasAttrFilter {
		return false
	}
	if s.isSelectiveEqualityFilter(ctx, f, DefaultAdaptiveSelectiveSpanThreshold) {
		return false
	}
	return true
}

func (s *TraceStore) listTracesColumnarTopK(ctx context.Context, q ListTracesQuery, f spanScanFilter, limit, offset int) (ListTracesResult, bool, error) {
	for attempt := 0; attempt < 6; attempt++ {
		res, fallback, err := s.listTracesColumnarTopKOnce(ctx, q, f, limit, offset)
		if err != nil && isRetriableReadSpanErr(err) && attempt < 5 {
			select {
			case <-ctx.Done():
				return ListTracesResult{Traces: []TraceSummary{}}, false, ctx.Err()
			case <-time.After(writeSpanRetryBackoff(attempt)):
			}
			continue
		}
		return res, fallback, err
	}
	return ListTracesResult{Traces: []TraceSummary{}}, true, nil
}

func (s *TraceStore) listTracesColumnarTopKOnce(ctx context.Context, q ListTracesQuery, f spanScanFilter, limit, offset int) (ListTracesResult, bool, error) {
	res := ListTracesResult{Traces: []TraceSummary{}, ExecutionPath: ExecutionPathColumnarTopK}
	if s == nil {
		return res, true, nil
	}
	if err := ctx.Err(); err != nil {
		return res, false, err
	}

	colNames := []string{"start_ns", "trace_id"}
	const (
		idxStartNs = 0
		idxTraceID = 1
	)
	plan := newColumnarFilterPlan(f, &colNames)
	if plan.emptyMatch {
		return res, false, nil
	}

	idxStatus := -1
	idxErrType := -1
	if f.status != "" {
		idxStatus = ensureProjectedColumn(&colNames, "status")
		idxErrType = ensureProjectedColumn(&colNames, "error_type")
	}

	want := offset + limit + 1
	topKBound := &collections.ColumnTopKBound{Column: "start_ns", Desc: true}
	tracker := newTopKTraceTracker(want, q.UntilNs, q.AfterTraceID, topKBound)

	workers := min(max(runtime.GOMAXPROCS(0), 1), 8)
	scanOpts := plan.scanOptions(workers, s.opts.EnableEngineRLS)
	scanOpts.OrderByZoneColumn = "start_ns"
	scanOpts.OrderByZoneDesc = true
	scanOpts.TopKBound = topKBound
	scanOpts.SeedTopKBound = true
	scanOpts.EnableTopKGranulePruning = true
	scanOpts.ZeroCopyGranules = true

	statusWantBytes := []byte(f.status)
	statusErrPred := func(b []byte) bool { return bytes.EqualFold(b, errorStatusBytes) }
	statusEqPred := func(b []byte) bool { return bytes.EqualFold(b, statusWantBytes) }
	nonEmptyPred := func(b []byte) bool { return len(b) > 0 }
	wantErrStatus := strings.EqualFold(f.status, "error")

	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return res, false, errors.New("traces: store is closed")
	}
	rlsCtx := s.rlsScopeContext(ctx, f.scope)

	_, err := col.ScanProjectedColumnsParallel(rlsCtx, colNames, scanOpts, func(_ int, batch *collections.ProjectedColumnBatch) error {
		if batch == nil || batch.Rows == 0 {
			return nil
		}
		cols := batch.Columns
		masks, keep := plan.prepareBatch(cols)
		if !keep {
			return nil
		}

		var statusMask, errTypeMask []bool
		var anyStatus, anyErrType bool
		if idxStatus >= 0 {
			if wantErrStatus {
				statusMask, anyStatus = buildStringColFilterMask(&cols[idxStatus], statusErrPred)
				errTypeMask, anyErrType = buildStringColFilterMask(&cols[idxErrType], nonEmptyPred)
				if !anyStatus && !anyErrType {
					return nil
				}
			} else {
				statusMask, anyStatus = buildStringColFilterMask(&cols[idxStatus], statusEqPred)
				if !anyStatus {
					return nil
				}
			}
		}

		cStart := &cols[idxStartNs]
		cTrace := &cols[idxTraceID]
		vis := batch.Visible
		rows := batch.Rows

		curBound, hasBound := topKBound.Current()
		var local map[string]int64

		for r := 0; r < rows; r++ {
			if vis != nil && !vis[r] {
				continue
			}
			st := projectedInt64At(cStart, r)
			if hasBound && st < curBound {
				continue
			}
			if f.sinceNs > 0 && st < f.sinceNs {
				continue
			}
			if f.untilNs > 0 && st > f.untilNs {
				continue
			}
			if !plan.matchRow(cols, &masks, r) {
				continue
			}
			if idxStatus >= 0 {
				if wantErrStatus {
					okS := anyStatus && matchStringColAt(&cols[idxStatus], r, statusMask, statusErrPred)
					okE := anyErrType && matchStringColAt(&cols[idxErrType], r, errTypeMask, nonEmptyPred)
					if !okS && !okE {
						continue
					}
				} else if !matchStringColAt(&cols[idxStatus], r, statusMask, statusEqPred) {
					continue
				}
			}

			tidBytes := projectedBytesAt(cTrace, r)
			if len(tidBytes) == 0 {
				continue
			}
			if local == nil {
				local = make(map[string]int64, 32)
			}
			if prev, ok := local[string(tidBytes)]; !ok || st > prev {
				local[string(tidBytes)] = st
			}
		}
		if len(local) > 0 {
			tracker.mergeBatch(local)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, collections.ErrColumnQueryPlanUnsupported) || errors.Is(err, collections.ErrRLSDenied) {
			return res, true, nil
		}
		return res, false, err
	}

	cands, hasMoreTracker, excludedAfterBound := tracker.finalize()
	if excludedAfterBound {
		return res, true, nil
	}
	if offset >= len(cands) {
		res.TotalTraces = len(cands)
		res.TotalPartial = hasMoreTracker
		return res, false, nil
	}
	end := min(offset+limit, len(cands))
	pageCands := cands[offset:end]
	hasMore := hasMoreTracker || end < len(cands)

	// Phase 2: Complete ONLY the selected page's traces via native trace_id
	// index under a single shared per-query scan budget. Any budget exhaustion,
	// incomplete truncation of a candidate's newest span, cross-snapshot
	// AfterTraceID collision, or empty page with hasMore fails closed to the
	// pinned row-scan path.
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return res, false, err
	}
	defer reader.Close()
	var view *collections.CollectionReadView
	if !s.engineScoped(ctx, f.scope) {
		if v, vErr := col.OpenCollectionReadViewContext(rlsCtx); vErr == nil {
			view = v
			defer view.Close()
		}
	}

	remaining := f.maxScanSpans
	if remaining <= 0 {
		remaining = DefaultMaxScanSpans
	}
	tracesOut := make([]TraceSummary, 0, len(pageCands))
	scanned := 0
	truncated := false
	for _, c := range pageCands {
		if remaining <= 0 {
			return res, true, nil
		}
		spans, readCount, compTrunc, lErr := s.listSpanMetadataByTraceIDLocked(ctx, col, reader, rlsCtx, view, c.traceID, remaining)
		if lErr != nil {
			return res, false, lErr
		}
		scanned += readCount
		remaining -= readCount
		if compTrunc {
			truncated = true
		}
		var acc *traceAcc
		for i := range spans {
			sp := &spans[i]
			if !f.matches(sp) {
				continue
			}
			if acc == nil {
				acc = &traceAcc{
					sum: TraceSummary{
						TraceID:       sp.TraceID,
						StartNs:       sp.StartNs,
						LatestStartNs: sp.StartNs,
						Status:        "ok",
					},
					endNs: sp.StartNs + sp.DurationMs*int64(time.Millisecond),
				}
			}
			mergeTraceSpan(acc, sp)
		}
		if compTrunc && (acc == nil || acc.sum.LatestStartNs < c.startNs) {
			return res, true, nil
		}
		if acc == nil {
			continue
		}
		if q.AfterTraceID != "" && acc.sum.LatestStartNs == q.UntilNs && acc.sum.TraceID <= q.AfterTraceID {
			return res, true, nil
		}
		for i := range spans {
			acc.showsWork = acc.showsWork || f.countsAsWork(&spans[i])
		}
		acc.checked = !compTrunc
		acc.sum.Internal = !acc.showsWork && acc.checked
		durMs := (acc.endNs - acc.sum.StartNs) / int64(time.Millisecond)
		if durMs < 0 {
			durMs = 0
		}
		acc.sum.DurationMs = durMs
		if len(acc.sum.Tools) > 1 {
			sort.Strings(acc.sum.Tools)
		}
		tracesOut = append(tracesOut, acc.sum)
	}
	if len(tracesOut) == 0 && hasMore {
		return res, true, nil
	}

	sort.Slice(tracesOut, func(i, j int) bool {
		if tracesOut[i].LatestStartNs != tracesOut[j].LatestStartNs {
			return tracesOut[i].LatestStartNs > tracesOut[j].LatestStartNs
		}
		return tracesOut[i].TraceID < tracesOut[j].TraceID
	})

	res.Traces = tracesOut
	res.TotalTraces = len(cands)
	res.TotalPartial = truncated || hasMore
	res.ScannedSpans = scanned
	res.Truncated = truncated
	res.HasMore = hasMore
	res.setOlder(&q, 0, "", 0)
	return res, false, nil
}

func clampListLimitOffset(q ListTracesQuery) (limit, offset int) {
	limit = q.Limit
	if limit <= 0 {
		limit = DefaultTraceLimit
	}
	if limit > MaxTraceLimit {
		limit = MaxTraceLimit
	}
	offset = min(max(q.Offset, 0), math.MaxInt32)
	return limit, offset
}
