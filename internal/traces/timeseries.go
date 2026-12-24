package traces

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zeebo/xxh3"
	"treedb.dev/collections"
)

// TimeseriesQuery asks for totals per step. Its SessionID must be empty.
type TimeseriesQuery struct {
	RollupQuery
	Step    string // "hour" or "day", in UTC
	GroupBy string // "", "client", "model", "repo" or "agent"
	TopBy   string // which groups get a series of their own: "" or "spans", or "cost"
}

// TimeseriesPoint holds the totals of the spans that start in one step.
type TimeseriesPoint struct {
	T                 string  `json:"t"` // RFC 3339 start of the step
	Spans             int64   `json:"spans"`
	Traces            int     `json:"traces"` // distinct traces; a trace can be in several steps and series, so do not add these up
	ErrorSpans        int64   `json:"error_spans"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	ReasoningTokens   int64   `json:"reasoning_tokens"`
	CacheReadTokens   int64   `json:"cache_read_tokens"`
	CacheCreateTokens int64   `json:"cache_create_tokens"`
	CostUSD           float64 `json:"cost_usd"`
	CostEstimated     bool    `json:"cost_estimated,omitempty"` // any part is estimated
	LatencySamples    int64   `json:"latency_samples"`
	P50LatencyMs      float64 `json:"p50_latency_ms"`
	P95LatencyMs      float64 `json:"p95_latency_ms"`
}

// TimeseriesSeries is one line of a chart.
type TimeseriesSeries struct {
	Key    string            `json:"key"`
	Other  bool              `json:"other"` // all groups past the largest maxSeries, together
	Points []TimeseriesPoint `json:"points"`
}

// Timeseries has a point for every covered step, also for steps without spans.
type Timeseries struct {
	Step            string             `json:"step"`
	GroupBy         string             `json:"group_by"`
	CoveredFrom     string             `json:"covered_from"`
	CoveredTo       string             `json:"covered_to"`
	Complete        bool               `json:"complete"`
	LatencyErrorPct float64            `json:"latency_error_pct"`
	Series          []TimeseriesSeries `json:"series"`
}

// tsBucketCell collects one (series, time-step) point natively without
// preallocating full 8 KiB sketches or heap hash maps for empty/sparse cells.
type tsBucketCell struct {
	spans             int64
	errorSpans        int64
	inputTokens       int64
	outputTokens      int64
	reasoningTokens   int64
	cacheReadTokens   int64
	cacheCreateTokens int64
	costUSD           float64
	costEstimated     bool
	traces            compactHashSet
	sketch            compactLatencySketch
}

func (c *tsBucketCell) merge(other *tsBucketCell) {
	if other == nil || other.spans == 0 {
		return
	}
	c.spans += other.spans
	c.errorSpans += other.errorSpans
	c.inputTokens += other.inputTokens
	c.outputTokens += other.outputTokens
	c.reasoningTokens += other.reasoningTokens
	c.cacheReadTokens += other.cacheReadTokens
	c.cacheCreateTokens += other.cacheCreateTokens
	c.costUSD += other.costUSD
	c.costEstimated = c.costEstimated || other.costEstimated
	c.traces.Merge(&other.traces)
	c.sketch.Merge(&other.sketch)
}

func (c *tsBucketCell) point(startNs int64) TimeseriesPoint {
	p50, p95 := c.sketch.Quantiles50And95()
	return TimeseriesPoint{
		T:                 formatNs(startNs),
		Spans:             c.spans,
		Traces:            c.traces.Len(),
		ErrorSpans:        c.errorSpans,
		InputTokens:       c.inputTokens,
		OutputTokens:      c.outputTokens,
		ReasoningTokens:   c.reasoningTokens,
		CacheReadTokens:   c.cacheReadTokens,
		CacheCreateTokens: c.cacheCreateTokens,
		CostUSD:           c.costUSD,
		CostEstimated:     c.costEstimated,
		LatencySamples:    c.sketch.Count(),
		P50LatencyMs:      p50,
		P95LatencyMs:      p95,
	}
}

// ComputeTimeseries returns totals per UTC hour or day over the requested
// window, executed natively on TreeDB typed_column_part columnar sidecars via
// ScanProjectedColumnsParallel (without requiring StartTotals). It falls back
// to row scanning only when columnar sidecars are disabled or when Stage 0
// array-valued ACLGroups scoping is requested.
func (s *TraceStore) ComputeTimeseries(ctx context.Context, q TimeseriesQuery) (Timeseries, error) {
	res := Timeseries{
		Step:            q.Step,
		GroupBy:         q.GroupBy,
		LatencyErrorPct: latencySketchMaxErrorPct,
		Series:          []TimeseriesSeries{},
	}
	if s == nil {
		return res, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	step, maxSteps := hourNs, int64(maxHourlySteps)
	switch q.Step {
	case "hour":
	case "day":
		step, maxSteps = 24*hourNs, maxDailySteps
	default:
		return res, fmt.Errorf("%w: step must be hour or day", ErrInvalidQuery)
	}
	switch q.GroupBy {
	case "", "client", "model", "repo", "agent":
	default:
		return res, fmt.Errorf("%w: group_by must be client, model, repo or agent", ErrInvalidQuery)
	}
	if q.TopBy != "" && q.TopBy != "spans" && q.TopBy != "cost" {
		return res, fmt.Errorf("%w: top_by must be spans or cost", ErrInvalidQuery)
	}
	if strings.TrimSpace(q.SessionID) != "" {
		return res, fmt.Errorf("%w: session_id is not supported", ErrInvalidQuery)
	}

	now := time.Now()
	f := q.filter(now)
	if q.AlignHour {
		f.alignSince(q.RollupQuery)
	}
	if f.untilNs <= 0 {
		f.untilNs = now.UnixNano()
	}
	if f.sinceNs <= 0 || f.sinceNs > f.untilNs {
		return res, fmt.Errorf("%w: since must be before until", ErrInvalidQuery)
	}
	if f.untilNs-f.sinceNs > maxSteps*step {
		return res, fmt.Errorf("%w: at most %d days with step=%s", ErrInvalidQuery, maxSteps*step/(24*hourNs), q.Step)
	}

	// Preserve explicit caller-capped legacy hourly-totals truncation behavior
	// while totals_test.go remains active until B6 retires trace_totals.
	if q.MaxScanSpans > 0 && !q.ForceColumnar && s.totals.inUse.Load() && !s.engineScoped(ctx, f.scope) && len(f.agentSessions) == 0 {
		return s.computeTimeseriesViaTotals(ctx, q, f, step)
	}

	columnarEligible := s.columnarEnabled && (f.scope == nil || len(f.scope.aclGroups) == 0)
	if columnarEligible {
		colRes, fallback, err := s.computeTimeseriesColumnarWithRetry(ctx, q, f, step, q.MaxScanSpans)
		if err != nil {
			return res, err
		}
		if !fallback {
			return colRes, nil
		}
	}

	return s.computeTimeseriesRowScan(ctx, q, f, step)
}

func (s *TraceStore) computeTimeseriesColumnarWithRetry(ctx context.Context, q TimeseriesQuery, f spanScanFilter, step int64, explicitMaxScan int) (Timeseries, bool, error) {
	for attempt := 0; attempt < 6; attempt++ {
		res, fallback, err := s.computeTimeseriesColumnarOnce(ctx, q, f, step, explicitMaxScan)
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
	return Timeseries{Step: q.Step, GroupBy: q.GroupBy, LatencyErrorPct: latencySketchMaxErrorPct, Series: []TimeseriesSeries{}}, true, nil
}

type columnarTimeseriesWorkerAcc struct {
	totalSpans int
	single     []tsBucketCell
	grouped    map[string][]tsBucketCell
}

func (a *columnarTimeseriesWorkerAcc) getOrCreateGroup(key string, numSteps int) []tsBucketCell {
	if cells, ok := a.grouped[key]; ok {
		return cells
	}
	cells := make([]tsBucketCell, numSteps)
	a.grouped[strings.Clone(key)] = cells
	return cells
}

func (s *TraceStore) computeTimeseriesColumnarOnce(ctx context.Context, q TimeseriesQuery, f spanScanFilter, step int64, explicitMaxScan int) (Timeseries, bool, error) {
	firstStep := f.sinceNs / step
	originNs := firstStep * step
	numSteps := int((f.untilNs-originNs)/step) + 1
	if numSteps < 1 {
		numSteps = 1
	}

	res := Timeseries{
		Step:            q.Step,
		GroupBy:         q.GroupBy,
		CoveredFrom:     formatNs(f.sinceNs),
		CoveredTo:       formatNs(f.untilNs),
		Complete:        true,
		LatencyErrorPct: latencySketchMaxErrorPct,
		Series:          []TimeseriesSeries{},
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return res, false, errors.New("traces: store is closed")
	}

	colNames := make([]string, 0, 18)
	colNames = append(colNames,
		"start_ns",            // 0
		"trace_id",            // 1
		"status",              // 2
		"error_type",          // 3
		"duration_ms",         // 4
		"input_tokens",        // 5
		"output_tokens",       // 6
		"reasoning_tokens",    // 7
		"cache_read_tokens",   // 8
		"cache_create_tokens", // 9
		"cost_usd",            // 10
		"cost_source",         // 11
	)
	const (
		idxStartNs     = 0
		idxTraceID     = 1
		idxStatus      = 2
		idxErrorType   = 3
		idxDurationMs  = 4
		idxInputTok    = 5
		idxOutputTok   = 6
		idxReasonTok   = 7
		idxCacheRead   = 8
		idxCacheCreate = 9
		idxCostUSD     = 10
		idxCostSource  = 11
	)

	idxGroup := -1
	switch q.GroupBy {
	case "client":
		idxGroup = ensureProjectedColumn(&colNames, "client")
	case "model":
		idxGroup = ensureProjectedColumn(&colNames, "model")
	case "repo":
		idxGroup = ensureProjectedColumn(&colNames, "repo")
	case "agent":
		idxGroup = ensureProjectedColumn(&colNames, "agent_id")
	}

	plan := newColumnarFilterPlan(f, &colNames)
	if plan.emptyMatch {
		if q.GroupBy == "" {
			res.Series = []TimeseriesSeries{materializeEmptyTimeseriesSeries("", firstStep, step, numSteps)}
		}
		return res, false, nil
	}

	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	workers := columnarWorkers()
	grouped := idxGroup >= 0

	var (
		accMu     sync.Mutex
		extraAccs []*columnarTimeseriesWorkerAcc
	)
	workerAccs := make([]*columnarTimeseriesWorkerAcc, workers)
	getWorkerAcc := func(workerID int) *columnarTimeseriesWorkerAcc {
		if workerID >= 0 && workerID < workers {
			if acc := workerAccs[workerID]; acc != nil {
				return acc
			}
			acc := newColumnarTimeseriesWorkerAcc(grouped, numSteps)
			workerAccs[workerID] = acc
			return acc
		}
		accMu.Lock()
		defer accMu.Unlock()
		acc := newColumnarTimeseriesWorkerAcc(grouped, numSteps)
		extraAccs = append(extraAccs, acc)
		return acc
	}

	statusErrPred := func(b []byte) bool {
		return bytes.EqualFold(b, errorStatusBytes)
	}
	nonEmptyBytesPred := func(b []byte) bool {
		return len(b) > 0
	}
	costEstPred := func(b []byte) bool {
		return bytes.Equal(b, estimatedCostBytes)
	}

	scanOpts := plan.scanOptions(workers, s.opts.EnableEngineRLS)
	var matchedTotal atomic.Int64
	scanStats, err := col.ScanProjectedColumnsParallel(rlsCtx, colNames, scanOpts, func(workerID int, batch *collections.ProjectedColumnBatch) error {
		if explicitMaxScan > 0 && matchedTotal.Load() > int64(explicitMaxScan) {
			return errColumnarCapExceeded
		}
		if batch == nil || batch.Rows == 0 {
			return nil
		}
		rows := batch.Rows
		cols := batch.Columns
		vis := batch.Visible

		masks, keep := plan.prepareBatch(cols)
		if !keep {
			return nil
		}

		statusErrMask, anyErrStatus := buildStringColFilterMask(&cols[idxStatus], statusErrPred)
		errTypeNonEmptyMask, anyErrType := buildStringColFilterMask(&cols[idxErrorType], nonEmptyBytesPred)
		costEstMask, anyCostEst := buildStringColFilterMask(&cols[idxCostSource], costEstPred)
		batchMayHaveErrors := anyErrStatus || anyErrType

		acc := getWorkerAcc(workerID)
		cStart := &cols[idxStartNs]
		cTrace := &cols[idxTraceID]
		cStatus := &cols[idxStatus]
		cErrType := &cols[idxErrorType]
		cDur := &cols[idxDurationMs]
		cInTok := &cols[idxInputTok]
		cOutTok := &cols[idxOutputTok]
		cReasTok := &cols[idxReasonTok]
		cCacheR := &cols[idxCacheRead]
		cCacheC := &cols[idxCacheCreate]
		cCost := &cols[idxCostUSD]
		cCostSource := &cols[idxCostSource]

		var (
			cGroup       *collections.ProjectedColumnSlice
			dictCells    [][]tsBucketCell
			emptyGrpCell []tsBucketCell
		)
		if grouped {
			cGroup = &cols[idxGroup]
			if len(cGroup.DictCodes) > 0 {
				n := max(len(cGroup.DictBytes), len(cGroup.Dict))
				if n > 0 {
					dictCells = make([][]tsBucketCell, n)
				}
			}
		}

		batchMatched := 0
		for r := 0; r < rows; r++ {
			if vis != nil && !vis[r] {
				continue
			}
			startNs := projectedInt64At(cStart, r)
			if startNs < f.sinceNs || startNs > f.untilNs {
				continue
			}
			if !plan.matchRow(cols, &masks, r) {
				continue
			}
			stepIdx := int((startNs - originNs) / step)
			if stepIdx < 0 || stepIdx >= numSteps {
				continue
			}

			acc.totalSpans++
			if explicitMaxScan > 0 {
				batchMatched++
				if acc.totalSpans > explicitMaxScan || batchMatched >= 64 {
					if matchedTotal.Add(int64(batchMatched)) > int64(explicitMaxScan) {
						return errColumnarCapExceeded
					}
					batchMatched = 0
				}
			}

			var cells []tsBucketCell
			if !grouped {
				cells = acc.single
			} else if dictCells != nil &&
				(cGroup.Valid == nil || cGroup.Valid[r]) &&
				(cGroup.Missing == nil || !cGroup.Missing[r]) {
				code := int(cGroup.DictCodes[r])
				if code >= 0 && code < len(dictCells) {
					cells = dictCells[code]
					if cells == nil {
						var key string
						if code < len(cGroup.DictBytes) {
							key = string(cGroup.DictBytes[code])
						} else if code < len(cGroup.Dict) {
							key = cGroup.Dict[code]
						}
						cells = acc.getOrCreateGroup(key, numSteps)
						dictCells[code] = cells
					}
				} else {
					if emptyGrpCell == nil {
						emptyGrpCell = acc.getOrCreateGroup("", numSteps)
					}
					cells = emptyGrpCell
				}
			} else {
				cells = acc.getOrCreateGroup(projectedStringAt(cGroup, r), numSteps)
			}

			cell := &cells[stepIdx]
			cell.spans++
			cell.traces.Add(projectedStringHashAt(cTrace, r))
			cell.inputTokens += projectedInt64At(cInTok, r)
			cell.outputTokens += projectedInt64At(cOutTok, r)
			cell.reasoningTokens += projectedInt64At(cReasTok, r)
			cell.cacheReadTokens += projectedInt64At(cCacheR, r)
			cell.cacheCreateTokens += projectedInt64At(cCacheC, r)
			cell.costUSD += projectedFloat64At(cCost, r)
			if !cell.costEstimated && anyCostEst && matchStringColAt(cCostSource, r, costEstMask, costEstPred) {
				cell.costEstimated = true
			}
			if batchMayHaveErrors {
				if (anyErrStatus && matchStringColAt(cStatus, r, statusErrMask, statusErrPred)) ||
					(anyErrType && matchStringColAt(cErrType, r, errTypeNonEmptyMask, nonEmptyBytesPred)) {
					cell.errorSpans++
				}
			}
			if dur := projectedInt64At(cDur, r); dur > 0 {
				cell.sketch.Add(dur)
			}
		}
		if explicitMaxScan > 0 && batchMatched > 0 {
			if matchedTotal.Add(int64(batchMatched)) > int64(explicitMaxScan) {
				return errColumnarCapExceeded
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errColumnarCapExceeded) || errors.Is(err, collections.ErrColumnQueryPlanUnsupported) {
			return res, true, nil
		}
		return res, false, err
	}
	if hook := onColumnarScanStats.Load(); hook != nil {
		(*hook)(scanStats)
	}

	allAccs := workerAccs
	if len(extraAccs) > 0 {
		allAccs = append(allAccs, extraAccs...)
	}
	if explicitMaxScan > 0 {
		totalMatched := 0
		for _, acc := range allAccs {
			if acc != nil {
				totalMatched += acc.totalSpans
			}
		}
		if totalMatched > explicitMaxScan {
			return res, true, nil
		}
	}

	if !grouped {
		merged := make([]tsBucketCell, numSteps)
		for _, acc := range allAccs {
			if acc == nil || acc.single == nil {
				continue
			}
			for i := range acc.single {
				if acc.single[i].spans > 0 {
					merged[i].merge(&acc.single[i])
				}
			}
		}
		res.Series = []TimeseriesSeries{materializeTimeseriesSeries("", false, merged, firstStep, step)}
		return res, false, nil
	}

	res.Series = mergeGroupedTimeseriesWorkers(allAccs, q.TopBy, firstStep, step, numSteps)
	return res, false, nil
}

func newColumnarTimeseriesWorkerAcc(grouped bool, numSteps int) *columnarTimeseriesWorkerAcc {
	if grouped {
		return &columnarTimeseriesWorkerAcc{
			grouped: make(map[string][]tsBucketCell, 8),
		}
	}
	return &columnarTimeseriesWorkerAcc{
		single: make([]tsBucketCell, numSteps),
	}
}

type tsGroupSize struct {
	cost  float64 // only populated when topBy == "cost"
	spans int64
}

func mergeGroupedTimeseriesWorkers(workerAccs []*columnarTimeseriesWorkerAcc, topBy string, firstStep, step int64, numSteps int) []TimeseriesSeries {
	sizes := make(map[string]tsGroupSize, 16)
	for _, acc := range workerAccs {
		if acc == nil {
			continue
		}
		for key, cells := range acc.grouped {
			sz := sizes[key]
			for i := range cells {
				sz.spans += cells[i].spans
				if topBy == "cost" {
					sz.cost += cells[i].costUSD
				}
			}
			sizes[key] = sz
		}
	}
	if len(sizes) == 0 {
		return []TimeseriesSeries{}
	}

	keys := make([]string, 0, len(sizes))
	for key := range sizes {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(
			cmp.Compare(sizes[b].cost, sizes[a].cost),
			cmp.Compare(sizes[b].spans, sizes[a].spans),
			cmp.Compare(a, b),
		)
	})

	numSeries := min(len(keys), maxSeries+1)
	seriesOf := make(map[string]int, len(keys))
	for i, key := range keys {
		seriesOf[key] = min(i, maxSeries)
	}

	merged := make([][]tsBucketCell, numSeries)
	for i := range merged {
		merged[i] = make([]tsBucketCell, numSteps)
	}
	for _, acc := range workerAccs {
		if acc == nil {
			continue
		}
		for key, cells := range acc.grouped {
			dst := merged[seriesOf[key]]
			for i := range cells {
				if cells[i].spans > 0 {
					dst[i].merge(&cells[i])
				}
			}
		}
	}

	out := make([]TimeseriesSeries, 0, numSeries)
	for i := range merged {
		other := i == maxSeries
		key := ""
		if !other {
			key = keys[i]
		}
		out = append(out, materializeTimeseriesSeries(key, other, merged[i], firstStep, step))
	}
	return out
}

func materializeTimeseriesSeries(key string, other bool, cells []tsBucketCell, firstStep, step int64) TimeseriesSeries {
	pts := make([]TimeseriesPoint, len(cells))
	for i := range cells {
		pts[i] = cells[i].point((firstStep + int64(i)) * step)
	}
	return TimeseriesSeries{
		Key:    key,
		Other:  other,
		Points: pts,
	}
}

func materializeEmptyTimeseriesSeries(key string, firstStep, step int64, numSteps int) TimeseriesSeries {
	pts := make([]TimeseriesPoint, numSteps)
	for i := 0; i < numSteps; i++ {
		pts[i] = TimeseriesPoint{T: formatNs((firstStep + int64(i)) * step)}
	}
	return TimeseriesSeries{
		Key:    key,
		Points: pts,
	}
}

func (s *TraceStore) computeTimeseriesRowScan(ctx context.Context, q TimeseriesQuery, f spanScanFilter, step int64) (Timeseries, error) {
	res := Timeseries{
		Step:            q.Step,
		GroupBy:         q.GroupBy,
		LatencyErrorPct: latencySketchMaxErrorPct,
		Series:          []TimeseriesSeries{},
	}

	keyOf := func(*SpanRecord) string { return "" }
	switch q.GroupBy {
	case "client":
		keyOf = func(rec *SpanRecord) string { return rec.Client }
	case "model":
		keyOf = func(rec *SpanRecord) string { return rec.Model }
	case "repo":
		keyOf = func(rec *SpanRecord) string { return rec.Repo }
	case "agent":
		keyOf = func(rec *SpanRecord) string { return rec.AgentID }
	}

	// For uncapped queries (q.MaxScanSpans == 0), allow row-scan fallback
	// (e.g. DisableColumnar or ACLGroups scope) to scan the full window rather
	// than silently truncating at DefaultMaxScanSpans unless the caller asked
	// for an explicit cap.
	if q.MaxScanSpans <= 0 {
		f.maxScanSpans = 1 << 30
	}

	firstStep := f.sinceNs / step
	originNs := firstStep * step
	numSteps := int((f.untilNs-originNs)/step) + 1
	if numSteps < 1 {
		numSteps = 1
	}

	acc := newColumnarTimeseriesWorkerAcc(q.GroupBy != "", numSteps)
	var (
		coverage scanCoverage
		oldestNs int64
	)
	f.coverage = &coverage
	_, _, truncated, err := s.scanFilteredSpansWithStatsStoppable(ctx, f, func(rec *SpanRecord, _ bool) bool {
		if rec.StartNs < f.sinceNs || rec.StartNs > f.untilNs {
			return true
		}
		stepIdx := int((rec.StartNs - originNs) / step)
		if stepIdx < 0 || stepIdx >= numSteps {
			return true
		}
		if oldestNs == 0 || rec.StartNs < oldestNs {
			oldestNs = rec.StartNs
		}
		var cells []tsBucketCell
		if q.GroupBy == "" {
			cells = acc.single
		} else {
			cells = acc.getOrCreateGroup(keyOf(rec), numSteps)
		}
		cell := &cells[stepIdx]
		cell.spans++
		cell.traces.Add(xxh3.HashString(rec.TraceID))
		cell.inputTokens += rec.InputTokens
		cell.outputTokens += rec.OutputTokens
		cell.reasoningTokens += rec.ReasoningTokens
		cell.cacheReadTokens += rec.CacheReadTokens
		cell.cacheCreateTokens += rec.CacheCreateTokens
		cell.costUSD += rec.CostUSD
		cell.costEstimated = cell.costEstimated || rec.CostSource == costEstimated
		if isErrorSpan(rec) {
			cell.errorSpans++
		}
		if rec.DurationMs > 0 {
			cell.sketch.Add(rec.DurationMs)
		}
		return true
	}, nil)
	if err != nil {
		return res, err
	}

	coveredFrom := f.sinceNs
	if truncated {
		if oldestNs > coveredFrom {
			coveredFrom = oldestNs
		} else if oldestNs == 0 && coverage.lastNs > 0 {
			if resume := coverage.resumeNs(f.untilNs); resume > coveredFrom {
				coveredFrom = resume
			}
		}
		coveredFrom = min(coveredFrom, f.untilNs)
	}
	res.Complete = !truncated
	res.CoveredFrom = formatNs(coveredFrom)
	res.CoveredTo = formatNs(f.untilNs)

	// If truncated shifted coveredFrom forward, trim leading steps before coveredFrom.
	trimStart := int(coveredFrom/step - firstStep)
	if trimStart < 0 {
		trimStart = 0
	}
	if trimStart >= numSteps {
		return res, nil
	}
	adjFirstStep := firstStep + int64(trimStart)
	adjSteps := numSteps - trimStart

	if q.GroupBy == "" {
		res.Series = []TimeseriesSeries{materializeTimeseriesSeries("", false, acc.single[trimStart:], adjFirstStep, step)}
		return res, nil
	}
	if trimStart > 0 {
		for k, cells := range acc.grouped {
			acc.grouped[k] = cells[trimStart:]
		}
	}
	res.Series = mergeGroupedTimeseriesWorkers([]*columnarTimeseriesWorkerAcc{acc}, q.TopBy, adjFirstStep, step, adjSteps)
	return res, nil
}
