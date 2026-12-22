package traces

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"treedb.dev/collections"
)

const (
	maxHourlySteps = 8 * 24
	maxDailySteps  = 366
	maxSeries      = 12
)

// ErrInvalidQuery is wrapped by errors about the parameters of a query.
var ErrInvalidQuery = errors.New("traces: invalid query")

// engineScoped reports whether the engine has to enforce the caller's tenant.
// Totals blocks have no engine row-level security, so they are not used then.
func (s *TraceStore) engineScoped(ctx context.Context, scope *compiledScope) bool {
	if !s.opts.EnableEngineRLS {
		return false
	}
	if p, ok := collections.PrincipalFromContext(ctx); ok {
		return !p.AllowBypass
	}
	return scope != nil && scope.tenantID != ""
}

// computeRollupsHourly answers from the hourly blocks. ok is false when the live
// limit was used up before anything could be counted.
func (s *TraceStore) computeRollupsHourly(ctx context.Context, f spanScanFilter, now time.Time) (res TraceRollups, ok bool, err error) {
	read, err := s.readTotals(ctx, f, true)
	if err != nil {
		return res, false, err
	}
	coveredTo := now.UnixNano()
	if f.untilNs > 0 {
		coveredTo = f.untilNs
	}
	if read.truncated && read.coveredFrom > coveredTo {
		return res, false, nil
	}

	var sums totalsSums
	histogram := make(latencyHistogram, histogramBuckets)
	var traces [][]byte
	errs := make(map[uint64]*errorGroupAcc)
	redact := f.scope != nil && f.scope.redactPayloads
	other := 0
	for _, b := range read.blocks {
		visible := make(map[*totalsRow]bool, len(b.rows))
		for i := range b.rows {
			row := &b.rows[i]
			if !f.matchesRow(row) {
				continue
			}
			visible[row] = true
			sums.add(&row.totalsSums)
			histogram.add(row.histogram)
			traces = append(traces, row.traces)
		}
		for i := range b.errs {
			e := &b.errs[i]
			if !visible[e.row] {
				continue
			}
			group := e.group
			if redact {
				_, group, _ = errorGroupOf(e.errorType, "", "", "", true)
			}
			if group == 0 {
				other += int(e.count)
				continue
			}
			acc := errs[group]
			if acc == nil {
				acc = &errorGroupAcc{newest: errorSpan{group: group}, types: make(map[string]int, 1)}
				errs[group] = acc
			}
			acc.newest.startNs = max(acc.newest.startNs, e.newestNs)
			acc.types[e.errorType] += int(e.count)
		}
	}

	res = TraceRollups{
		TotalSpans:        int(sums.spans),
		TotalTraces:       distinctTraces(traces),
		ErrorSpans:        int(sums.errorSpans),
		InputTokens:       sums.input,
		OutputTokens:      sums.output,
		ReasoningTokens:   sums.reasoning,
		CacheReadTokens:   sums.cacheRead,
		CacheCreateTokens: sums.cacheCreated,
		CostUSD:           sums.costUSD,
		CostEstimated:     sums.estimated > 0,
		P50LatencyMs:      histogram.percentile(0.50, sums.latencySamples),
		P95LatencyMs:      histogram.percentile(0.95, sums.latencySamples),
		LatencySamples:    int(sums.latencySamples),
		LatencyErrorPct:   latencyErrorPct,
		Truncated:         read.truncated,
		oldestNs:          read.coveredFrom,
		DocFetches:        read.docReads,
		ExecutionPath:     ExecutionPathHourlyTotals,
		MetricPaths: map[string]string{
			"totals_and_tokens": ExecutionPathHourlyTotals,
			"cost_usd":          ExecutionPathHourlyTotals,
			"latency_quantiles": ExecutionPathHourlyTotals,
			"top_errors":        ExecutionPathHourlyTotals,
		},
	}
	res.setCacheHitPct()

	// As in errorGrouper.groups, only the newest groups are kept apart.
	accs := make([]*errorGroupAcc, 0, len(errs))
	for _, acc := range errs {
		accs = append(accs, acc)
	}
	slices.SortFunc(accs, func(a, b *errorGroupAcc) int {
		return cmp.Or(cmp.Compare(b.newest.startNs, a.newest.startNs), cmp.Compare(a.newest.group, b.newest.group))
	})
	for _, acc := range accs[min(len(accs), maxDistinctErrorGroups):] {
		for _, n := range acc.types {
			other += n
		}
	}
	res.TopErrors, err = topErrorGroups(accs[:min(len(accs), maxDistinctErrorGroups)], other, func(acc *errorGroupAcc) (string, string, error) {
		traceID, message, reads, err := s.newestErrorSample(ctx, f, acc.newest)
		res.DocFetches += reads
		return traceID, message, err
	})
	return res, err == nil, err
}

// newestErrorSample finds the span of a group that starts at want.startNs, and
// returns its trace ID and clipped message. Both are empty when it is gone.
func (s *TraceStore) newestErrorSample(ctx context.Context, f spanScanFilter, want errorSpan) (traceID, message string, reads int, err error) {
	redact := f.scope != nil && f.scope.redactPayloads
	var newest errorSpan
	var tenantID string
	at := spanScanFilter{sinceNs: want.startNs, untilNs: want.startNs, maxScanSpans: DefaultMaxScanSpans}
	_, reads, _, err = s.scanFilteredSpansWithStats(ctx, at, func(rec *SpanRecord) {
		if !isErrorSpan(rec) || !f.matches(rec) {
			return
		}
		sp := errorSpan{startNs: rec.StartNs, traceID: rec.TraceID, spanID: rec.SpanID}
		var text errorTextKind
		_, sp.group, text = errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, redact)
		if sp.group != want.group || (newest.traceID != "" && compareErrorSpans(sp, newest) >= 0) {
			return
		}
		sp.encrypted = text == encryptedErrorText
		newest, tenantID, message = sp, rec.TenantID, ""
		if text != noErrorText {
			message = rec.ErrorMessage
		}
	})
	if err != nil || message == "" {
		return newest.traceID, "", reads, err
	}
	if newest.encrypted {
		if s.opts.PayloadCipher == nil {
			return newest.traceID, "", reads, nil
		}
		if message, err = decryptSpanField(ctx, s.opts.PayloadCipher, tenantID, newest.traceID, newest.spanID, "error_message", message); err != nil {
			return "", "", reads, err
		}
	}
	return newest.traceID, clipSampleMessage(message), reads, nil
}

func distinctTraces(hashes [][]byte) int {
	n := 0
	for _, h := range hashes {
		n += len(h) / 8
	}
	set := newHashSet(n)
	for _, h := range hashes {
		set.add(h)
	}
	return set.len()
}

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

// timeseriesCell collects one point.
type timeseriesCell struct {
	totalsSums
	histogram latencyHistogram
	traces    [][]byte
}

// ComputeTimeseries returns totals per hour or day, from the same blocks as
// ComputeRollups. Without blocks it covers only the newest spans.
func (s *TraceStore) ComputeTimeseries(ctx context.Context, q TimeseriesQuery) (Timeseries, error) {
	res := Timeseries{Step: q.Step, GroupBy: q.GroupBy, LatencyErrorPct: latencyErrorPct, Series: []TimeseriesSeries{}}
	if s == nil {
		return res, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	step, maxSteps := hourNs, int64(maxHourlySteps)
	switch q.Step {
	case "hour":
	case "day":
		step, maxSteps = 24*hourNs, maxDailySteps
	default:
		return res, fmt.Errorf("%w: step must be hour or day", ErrInvalidQuery)
	}
	keyOf := func(k *totalsKey) string { return "" }
	switch q.GroupBy {
	case "":
	case "client":
		keyOf = func(k *totalsKey) string { return k.client }
	case "model":
		keyOf = func(k *totalsKey) string { return k.model }
	case "repo":
		keyOf = func(k *totalsKey) string { return k.repo }
	case "agent":
		keyOf = func(k *totalsKey) string { return k.agent }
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

	read, err := s.readTotals(ctx, f, s.totals.inUse.Load() && !s.engineScoped(ctx, f.scope))
	if err != nil {
		return res, err
	}
	res.Complete = !read.truncated
	coveredFrom := min(read.coveredFrom, f.untilNs)
	res.CoveredFrom, res.CoveredTo = formatNs(coveredFrom), formatNs(f.untilNs)
	if read.coveredFrom > f.untilNs {
		return res, nil // nothing is covered
	}

	// The largest groups get a series of their own.
	type groupSize struct {
		cost  float64 // only set when it decides
		spans int64
	}
	sizes := make(map[string]groupSize)
	if q.GroupBy == "" {
		sizes[""] = groupSize{} // one series, even without spans
	}
	for _, b := range read.blocks {
		b.rows = slices.DeleteFunc(b.rows, func(row totalsRow) bool { return !f.matchesRow(&row) })
		for i := range b.rows {
			key := keyOf(&b.rows[i].key)
			size := sizes[key]
			size.spans += b.rows[i].spans
			if q.TopBy == "cost" {
				size.cost += b.rows[i].costUSD
			}
			sizes[key] = size
		}
	}
	keys := make([]string, 0, len(sizes))
	for key := range sizes {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(sizes[b].cost, sizes[a].cost), cmp.Compare(sizes[b].spans, sizes[a].spans), cmp.Compare(a, b))
	})
	seriesOf := make(map[string]int, len(keys))
	for i, key := range keys {
		seriesOf[key] = min(i, maxSeries)
	}
	firstStep := coveredFrom / step
	steps := int(f.untilNs/step - firstStep + 1)
	cells := make([][]timeseriesCell, min(len(keys), maxSeries+1))
	for i := range cells {
		cells[i] = make([]timeseriesCell, steps)
	}
	for _, b := range read.blocks {
		for i := range b.rows {
			row := &b.rows[i]
			cell := &cells[seriesOf[keyOf(&row.key)]][b.startNs/step-firstStep]
			if cell.histogram == nil {
				cell.histogram = make(latencyHistogram, histogramBuckets)
			}
			cell.add(&row.totalsSums)
			cell.histogram.add(row.histogram)
			cell.traces = append(cell.traces, row.traces)
		}
	}
	for i := range cells {
		series := TimeseriesSeries{Other: i == maxSeries, Points: make([]TimeseriesPoint, steps)}
		if !series.Other {
			series.Key = keys[i]
		}
		for j := range cells[i] {
			series.Points[j] = cells[i][j].point((firstStep + int64(j)) * step)
		}
		res.Series = append(res.Series, series)
	}
	return res, nil
}

func (c *timeseriesCell) point(startNs int64) TimeseriesPoint {
	return TimeseriesPoint{
		T: formatNs(startNs), Spans: c.spans, Traces: distinctTraces(c.traces), ErrorSpans: c.errorSpans,
		InputTokens: c.input, OutputTokens: c.output, ReasoningTokens: c.reasoning,
		CacheReadTokens: c.cacheRead, CacheCreateTokens: c.cacheCreated,
		CostUSD: c.costUSD, CostEstimated: c.estimated > 0, LatencySamples: c.latencySamples,
		P50LatencyMs: c.histogram.percentile(0.50, c.latencySamples),
		P95LatencyMs: c.histogram.percentile(0.95, c.latencySamples),
	}
}

func formatNs(ns int64) string { return time.Unix(0, ns).UTC().Format(time.RFC3339Nano) }

func (r *TraceRollups) setCacheHitPct() {
	if denom := r.InputTokens + r.CacheReadTokens + r.CacheCreateTokens; denom > 0 {
		r.CacheHitPct = math.Round(float64(r.CacheReadTokens)*100.0/float64(denom)*10) / 10
	}
}

// setCovered describes the period that the totals cover. When spans were left
// out, it starts at the oldest one that was counted.
func (r *TraceRollups) setCovered(f spanScanFilter, now time.Time) {
	from := f.sinceNs
	if r.Truncated {
		from = r.oldestNs
	}
	if from > 0 {
		r.CoveredFrom = formatNs(from)
	}
	r.CoveredTo = formatNs(cmp.Or(max(f.untilNs, 0), now.UnixNano()))
	r.Complete = !r.Truncated
}
