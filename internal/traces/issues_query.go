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

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

const (
	DefaultIssueLimit = 50
	MaxIssueLimit     = 100

	issueListNames  = 3  // agents, repos and clients listed for each issue
	issueNames      = 20 // the same for one issue
	issueSamples    = 5  // traces listed for one issue
	maxSampleReads  = 20
	maxListMessage  = 500 // bytes
	issueAutoHourly = 48 * time.Hour
)

// onIssueListDocFetches is a package-internal test hook that observes how many
// primary span documents ListIssues fetched for sample lookups. Always nil in
// production.
var onIssueListDocFetches atomic.Pointer[func(int)]

// States of an issue.
const (
	IssueNew      = "new"      // first seen in the period
	IssueOpen     = "open"     // neither of the others
	IssueResolved = "resolved" // not seen since it was resolved
	IssueReturned = "returned" // seen again after it was resolved

	issueUnresolved = "unresolved" // filter for every state but IssueResolved
)

// IssueQuery asks for the error groups of a period.
type IssueQuery struct {
	RollupQuery
	Step   string // "hour" or "day", in UTC. Empty picks one that suits the period.
	State  string // one of the states, "unresolved", or empty for all
	Limit  int    // default 50, at most 100
	Offset int
}

// IssueName is an agent, repo or client. The name is empty when none was recorded.
type IssueName struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// IssueNames lists the largest names. Total counts all that are not empty.
type IssueNames struct {
	Total int         `json:"total"`
	Top   []IssueName `json:"top"`
}

// Issue is one group of errors that ErrorGroup describes, over time.
type Issue struct {
	Fingerprint string   `json:"fingerprint"`
	ErrorType   string   `json:"error_type"` // empty when the period has no error of it
	ErrorTypes  []string `json:"error_types"`
	Count       int64    `json:"count"`
	FirstSeen   string   `json:"first_seen"`
	LastSeen    string   `json:"last_seen"`
	// FirstSeenPartial means that older errors were not looked at, or not all of
	// them. Such an issue is never called new.
	FirstSeenPartial bool       `json:"first_seen_partial,omitempty"`
	State            string     `json:"state"`
	ResolvedAt       string     `json:"resolved_at,omitempty"`
	Trend            []int64    `json:"trend"` // errors in each of the steps
	Agents           IssueNames `json:"agents"`
	Repos            IssueNames `json:"repos"`
	Clients          IssueNames `json:"clients"`
	SampleTraceID    string     `json:"sample_trace_id,omitempty"` // empty when the trace was deleted
	SampleMessage    string     `json:"sample_message,omitempty"`

	acc   *issueAcc
	times issueRecord
}

// IssuePeriod says what the numbers of an answer cover.
type IssuePeriod struct {
	Step              string   `json:"step"`
	Steps             []string `json:"steps"` // the start of each step
	CoveredFrom       string   `json:"covered_from"`
	CoveredTo         string   `json:"covered_to"`
	Complete          bool     `json:"complete"`
	FirstSeenComplete bool     `json:"first_seen_complete"` // no issue has FirstSeenPartial
	GroupedBy         string   `json:"grouped_by"`          // "message", or "error_type" for a redacted caller
	CanResolve        bool     `json:"can_resolve"`
	Other             int64    `json:"other"` // errors past the group limit, which are in no issue
}

// IssueList is a page of issues, largest first.
type IssueList struct {
	IssuePeriod
	Total  int            `json:"total"`  // issues that match the state filter
	Counts map[string]int `json:"counts"` // issues in each state, before that filter
	Limit  int            `json:"limit"`
	Offset int            `json:"offset"`
	Issues []Issue        `json:"issues"`
}

// IssueSample is a recent trace with an error.
type IssueSample struct {
	TraceID string `json:"trace_id"`
	Seen    string `json:"seen"`
	Message string `json:"message,omitempty"`
}

// IssueDetail is one issue.
type IssueDetail struct {
	IssuePeriod
	Issue   Issue         `json:"issue"`
	Samples []IssueSample `json:"samples"`
}

// countedStrings tracks string -> count with zero map allocation when a group
// has at most 1 distinct value (the common case for error types, agents, repos,
// clients, and high-cardinality transient groups).
type countedStrings struct {
	hasFirst   bool
	firstKey   string
	firstCount int64
	extra      map[string]int64
}

func (c *countedStrings) add(key string, n int64) {
	if n == 0 {
		return
	}
	if c.extra != nil {
		c.extra[key] += n
		return
	}
	if !c.hasFirst {
		c.hasFirst = true
		c.firstKey = key
		c.firstCount = n
		return
	}
	if c.firstKey == key {
		c.firstCount += n
		return
	}
	c.extra = map[string]int64{
		c.firstKey: c.firstCount,
		key:        n,
	}
	c.hasFirst = false
	c.firstKey = ""
	c.firstCount = 0
}

func (c *countedStrings) merge(other *countedStrings) {
	if other == nil {
		return
	}
	if other.extra != nil {
		for k, n := range other.extra {
			c.add(k, n)
		}
		return
	}
	if other.hasFirst {
		c.add(other.firstKey, other.firstCount)
	}
}

func (c *countedStrings) forEach(fn func(key string, count int64)) {
	if c.extra != nil {
		for k, n := range c.extra {
			fn(k, n)
		}
		return
	}
	if c.hasFirst {
		fn(c.firstKey, c.firstCount)
	}
}

func (c *countedStrings) countOf(key string) int64 {
	if c.extra != nil {
		return c.extra[key]
	}
	if c.hasFirst && c.firstKey == key {
		return c.firstCount
	}
	return 0
}

// sparseTrend records per-step error counts without eagerly allocating a dense
// numSteps slice (up to 367 int64s on 366d queries) before capIssueGroups runs.
// Dense []int64 trend slices are materialized only for the surviving groups.
type sparseTrend struct {
	hasFirst   bool
	firstStep  int32
	firstCount int64
	extra      map[int32]int64
}

func (t *sparseTrend) add(stepIdx int, n int64) {
	if n == 0 || stepIdx < 0 {
		return
	}
	s := int32(stepIdx)
	if t.extra != nil {
		t.extra[s] += n
		return
	}
	if !t.hasFirst {
		t.hasFirst = true
		t.firstStep = s
		t.firstCount = n
		return
	}
	if t.firstStep == s {
		t.firstCount += n
		return
	}
	t.extra = map[int32]int64{
		t.firstStep: t.firstCount,
		s:           n,
	}
	t.hasFirst = false
	t.firstStep = 0
	t.firstCount = 0
}

func (t *sparseTrend) merge(other *sparseTrend) {
	if other == nil {
		return
	}
	if other.extra != nil {
		for s, n := range other.extra {
			t.add(int(s), n)
		}
		return
	}
	if other.hasFirst {
		t.add(int(other.firstStep), other.firstCount)
	}
}

func (t *sparseTrend) materialize(numSteps int) []int64 {
	out := make([]int64, numSteps)
	if t.extra != nil {
		for s, n := range t.extra {
			if int(s) >= 0 && int(s) < numSteps {
				out[s] = n
			}
		}
		return out
	}
	if t.hasFirst && int(t.firstStep) >= 0 && int(t.firstStep) < numSteps {
		out[t.firstStep] = t.firstCount
	}
	return out
}

// issueAcc adds up the errors of one group using compact inline single-entry
// storage so high-cardinality groups avoid eager dense trend slices and maps.
type issueAcc struct {
	issueRecord  // the times of all errors that the caller may see
	count        int64
	types        countedStrings
	trend        sparseTrend
	names        [3]countedStrings // agents, repos, clients
	newestNs     int64             // newest matching error start_ns in count
	newestStarts []int64           // for GetIssue (only != 0), up to maxSampleReads newest distinct start_ns
}

func newIssueAcc() *issueAcc {
	return &issueAcc{}
}

func (a *issueAcc) addSampleStart(startNs int64) {
	if slices.Contains(a.newestStarts, startNs) {
		return
	}
	if len(a.newestStarts) < maxSampleReads {
		a.newestStarts = append(a.newestStarts, startNs)
		return
	}
	minIdx := 0
	for i := 1; i < len(a.newestStarts); i++ {
		if a.newestStarts[i] < a.newestStarts[minIdx] {
			minIdx = i
		}
	}
	if startNs > a.newestStarts[minIdx] {
		a.newestStarts[minIdx] = startNs
	}
}

func (a *issueAcc) recordSpan(startNs int64, errorType string, stepIdx int, agent, repo, client string, collectSamples bool) {
	a.widen(startNs, startNs)
	a.count++
	a.types.add(errorType, 1)
	a.trend.add(stepIdx, 1)
	a.names[0].add(agent, 1)
	a.names[1].add(repo, 1)
	a.names[2].add(client, 1)
	if startNs > a.newestNs {
		a.newestNs = startNs
	}
	if collectSamples {
		a.addSampleStart(startNs)
	}
}

func (a *issueAcc) merge(other *issueAcc, collectSamples bool) {
	if other == nil || other.count == 0 {
		return
	}
	a.widen(other.First, other.Last)
	a.count += other.count
	a.types.merge(&other.types)
	a.trend.merge(&other.trend)
	for j := range a.names {
		a.names[j].merge(&other.names[j])
	}
	if other.newestNs > a.newestNs {
		a.newestNs = other.newestNs
	}
	if collectSamples {
		for _, ts := range other.newestStarts {
			a.addSampleStart(ts)
		}
	}
}

func (q *IssueQuery) step(f spanScanFilter) (name string, step int64, err error) {
	name = q.Step
	if name == "" {
		name = "day"
		if f.untilNs-f.sinceNs <= int64(issueAutoHourly+time.Hour) {
			name = "hour"
		}
	}
	maxSteps := int64(maxHourlySteps)
	switch name {
	case "hour":
		step = hourNs
	case "day":
		step, maxSteps = 24*hourNs, maxDailySteps
	default:
		return name, 0, fmt.Errorf("%w: step must be hour or day", ErrInvalidQuery)
	}
	if f.sinceNs <= 0 || f.sinceNs > f.untilNs {
		return name, 0, fmt.Errorf("%w: since must be before until", ErrInvalidQuery)
	}
	if f.untilNs-f.sinceNs > maxSteps*step {
		return name, 0, fmt.Errorf("%w: at most %d days with step=%s", ErrInvalidQuery, maxSteps*step/(24*hourNs), name)
	}
	return name, step, nil
}

func buildIssueSteps(coveredFrom, untilNs, step int64) []string {
	if coveredFrom > untilNs {
		return []string{}
	}
	firstStep := coveredFrom / step
	lastStep := untilNs / step
	steps := make([]string, 0, int(lastStep-firstStep)+1)
	for i := firstStep; i <= lastStep; i++ {
		steps = append(steps, formatNs(i*step))
	}
	return steps
}

type issuePass1Result struct {
	accs        map[uint64]*issueAcc
	other       int64
	coveredFrom int64
	truncated   bool
	hasLegacy   bool
}

type legacyIssueSpan struct {
	span   errorSpan
	agent  string
	repo   string
	client string
}

type columnarIssueWorkerAcc struct {
	groups         map[uint64]*issueAcc
	legacyErrSpans []legacyIssueSpan
	errTypes       map[string]string
	interned       map[string]string
}

func newColumnarIssueWorkerAcc() *columnarIssueWorkerAcc {
	return &columnarIssueWorkerAcc{
		groups:   make(map[uint64]*issueAcc, 16),
		errTypes: make(map[string]string, 8),
		interned: make(map[string]string, 16),
	}
}

func (w *columnarIssueWorkerAcc) internErrorType(raw []byte) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return "error"
	}
	if et, ok := w.errTypes[string(b)]; ok {
		return et
	}
	et := string(b)
	w.errTypes[et] = et
	return et
}

func (w *columnarIssueWorkerAcc) internString(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if s, ok := w.interned[string(raw)]; ok {
		return s
	}
	s := string(raw)
	w.interned[s] = s
	return s
}

func (w *columnarIssueWorkerAcc) getOrCreate(group uint64) *issueAcc {
	acc := w.groups[group]
	if acc == nil {
		acc = newIssueAcc()
		w.groups[group] = acc
	}
	return acc
}

func (s *TraceStore) computeIssuesPass1ColumnarWithRetry(ctx context.Context, f spanScanFilter, only uint64, step int64, redact bool) (issuePass1Result, bool, error) {
	for attempt := 0; attempt < 6; attempt++ {
		res, fallback, err := s.computeIssuesPass1ColumnarOnce(ctx, f, only, step, redact)
		if err != nil && isRetriableReadSpanErr(err) && attempt < 5 {
			if sErr := sleepContext(ctx, writeSpanRetryBackoff(attempt)); sErr != nil {
				return res, false, sErr
			}
			continue
		}
		return res, fallback, err
	}
	return issuePass1Result{}, true, nil
}

func (s *TraceStore) computeIssuesPass1ColumnarOnce(ctx context.Context, f spanScanFilter, only uint64, step int64, redact bool) (issuePass1Result, bool, error) {
	res := issuePass1Result{coveredFrom: f.sinceNs}
	firstStep := f.sinceNs / step
	originNs := firstStep * step
	numSteps := int((f.untilNs-originNs)/step) + 1
	if numSteps < 1 {
		numSteps = 1
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return res, false, errors.New("traces: store is closed")
	}

	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	workers := columnarWorkers()
	collectSamples := only != 0

	// Run Pass 1 using strictly dictionary-encoded + int64 columns first so
	// ZeroCopyGranules borrows directly from the column block cache without
	// decoding raw non-dictionary trace_id/span_id byte columns across 50k+ rows.
	// Only if empty-error_group (pre-B4 legacy or encrypted) rows are encountered
	// do we project trace_id/span_id to read their documents.
	runPass1 := func(includeIDs bool) (issuePass1Result, bool, bool, error) {
		out := issuePass1Result{coveredFrom: f.sinceNs}
		colNames := make([]string, 0, 14)
		colNames = append(colNames,
			"start_ns",   // 0
			"status",     // 1
			"error_type", // 2
			"agent_id",   // 3
			"repo",       // 4
			"client",     // 5
		)
		const (
			idxStartNs   = 0
			idxStatus    = 1
			idxErrorType = 2
			idxAgentID   = 3
			idxRepo      = 4
			idxClient    = 5
		)

		// Redacted callers MUST ignore error_group completely.
		idxErrGroup := -1
		if !redact {
			idxErrGroup = ensureProjectedColumn(&colNames, "error_group")
		}
		idxTraceID, idxSpanID := -1, -1
		if includeIDs {
			idxTraceID = ensureProjectedColumn(&colNames, "trace_id")
			idxSpanID = ensureProjectedColumn(&colNames, "span_id")
		}

		plan := newColumnarFilterPlan(f, &colNames)
		if plan.emptyMatch {
			out.accs = map[uint64]*issueAcc{}
			return out, false, false, nil
		}

		var (
			accMu     sync.Mutex
			extraAccs []*columnarIssueWorkerAcc
		)
		workerAccs := make([]*columnarIssueWorkerAcc, workers)
		getWorkerAcc := func(workerID int) *columnarIssueWorkerAcc {
			if workerID >= 0 && workerID < workers {
				if acc := workerAccs[workerID]; acc != nil {
					return acc
				}
				acc := newColumnarIssueWorkerAcc()
				workerAccs[workerID] = acc
				return acc
			}
			accMu.Lock()
			defer accMu.Unlock()
			acc := newColumnarIssueWorkerAcc()
			extraAccs = append(extraAccs, acc)
			return acc
		}

		statusErrPred := func(b []byte) bool {
			return bytes.EqualFold(b, errorStatusBytes)
		}
		nonEmptyBytesPred := func(b []byte) bool {
			return len(b) > 0
		}

		var sawEmptyErrGroup atomic.Bool
		scanOpts := plan.scanOptions(workers, s.opts.EnableEngineRLS)
		if !plan.useAgentSessionsOr {
			scanOpts.ZeroCopyGranules = !includeIDs
			if only != 0 && !redact {
				scanOpts.PreFilterColumns = []string{"status", "error_type", "error_group"}
				scanOpts.PreFilterGranule = func(_ int, batch *collections.ProjectedColumnBatch) (bool, error) {
					if batch == nil || batch.Rows == 0 || len(batch.Columns) < 3 {
						return false, nil
					}
					cStatus, cErrType, cErrGrp := &batch.Columns[0], &batch.Columns[1], &batch.Columns[2]
					statusMask, anyErrStatus := buildStringColFilterMask(cStatus, statusErrPred)
					typeMask, anyErrType := buildStringColFilterMask(cErrType, nonEmptyBytesPred)
					if !anyErrStatus && !anyErrType {
						return false, nil
					}
					dictGroups := buildErrGroupDict(cErrGrp)
					vis := batch.Visible
					for r := 0; r < batch.Rows; r++ {
						if vis != nil && !vis[r] {
							continue
						}
						if (anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
							(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred)) {
							g := projectedErrGroupAt(cErrGrp, r, dictGroups)
							if g == only || g == 0 {
								return true, nil
							}
						}
					}
					return false, nil
				}
			} else {
				scanOpts.PreFilterColumns = []string{"status", "error_type"}
				scanOpts.PreFilterGranule = func(_ int, batch *collections.ProjectedColumnBatch) (bool, error) {
					if batch == nil || batch.Rows == 0 || len(batch.Columns) < 2 {
						return false, nil
					}
					cStatus, cErrType := &batch.Columns[0], &batch.Columns[1]
					statusMask, anyErrStatus := buildStringColFilterMask(cStatus, statusErrPred)
					typeMask, anyErrType := buildStringColFilterMask(cErrType, nonEmptyBytesPred)
					if !anyErrStatus && !anyErrType {
						return false, nil
					}
					vis := batch.Visible
					for r := 0; r < batch.Rows; r++ {
						if vis != nil && !vis[r] {
							continue
						}
						if (anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
							(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred)) {
							return true, nil
						}
					}
					return false, nil
				}
			}
		}

		scanStats, err := col.ScanProjectedColumnsParallel(rlsCtx, colNames, scanOpts, func(workerID int, batch *collections.ProjectedColumnBatch) error {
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

			statusMask, anyErrStatus := buildStringColFilterMask(&cols[idxStatus], statusErrPred)
			typeMask, anyErrType := buildStringColFilterMask(&cols[idxErrorType], nonEmptyBytesPred)
			if !anyErrStatus && !anyErrType {
				return nil
			}

			acc := getWorkerAcc(workerID)
			cStart := &cols[idxStartNs]
			cStatus := &cols[idxStatus]
			cErrType := &cols[idxErrorType]
			cAgent := &cols[idxAgentID]
			cRepo := &cols[idxRepo]
			cClient := &cols[idxClient]

			var (
				cErrGroup    *collections.ProjectedColumnSlice
				errGroupDict []uint64
				cTrace       *collections.ProjectedColumnSlice
				cSpan        *collections.ProjectedColumnSlice
			)
			if idxErrGroup >= 0 {
				cErrGroup = &cols[idxErrGroup]
				errGroupDict = buildErrGroupDict(cErrGroup)
			}
			if includeIDs {
				cTrace = &cols[idxTraceID]
				cSpan = &cols[idxSpanID]
			}

			for r := 0; r < rows; r++ {
				if vis != nil && !vis[r] {
					continue
				}
				isErr := (anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
					(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred))
				if !isErr {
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

				et := acc.internErrorType(projectedBytesAt(cErrType, r))
				var group uint64
				if redact {
					group = xxh3.HashString("type:" + et)
				} else {
					group = projectedErrGroupAt(cErrGroup, r, errGroupDict)
				}

				if group == 0 {
					if !includeIDs {
						sawEmptyErrGroup.Store(true)
						continue
					}
					acc.legacyErrSpans = append(acc.legacyErrSpans, legacyIssueSpan{
						span: errorSpan{
							startNs:   startNs,
							traceID:   strings.Clone(projectedStringAt(cTrace, r)),
							spanID:    strings.Clone(projectedStringAt(cSpan, r)),
							errorType: et,
						},
						agent:  acc.internString(projectedBytesAt(cAgent, r)),
						repo:   acc.internString(projectedBytesAt(cRepo, r)),
						client: acc.internString(projectedBytesAt(cClient, r)),
					})
					continue
				}
				if only != 0 && group != only {
					continue
				}

				agent := acc.internString(projectedBytesAt(cAgent, r))
				repo := acc.internString(projectedBytesAt(cRepo, r))
				client := acc.internString(projectedBytesAt(cClient, r))
				acc.getOrCreate(group).recordSpan(startNs, et, stepIdx, agent, repo, client, collectSamples)
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, collections.ErrColumnQueryPlanUnsupported) {
				return out, false, true, nil
			}
			return out, false, false, err
		}
		if hook := onColumnarScanStats.Load(); hook != nil {
			(*hook)(scanStats)
		}

		if sawEmptyErrGroup.Load() && !includeIDs {
			return out, true, false, nil
		}

		merged := make(map[uint64]*issueAcc, 16)
		var legacySpans []legacyIssueSpan
		mergeWorker := func(w *columnarIssueWorkerAcc) {
			if w == nil {
				return
			}
			for g, wa := range w.groups {
				dst := merged[g]
				if dst == nil {
					merged[g] = wa
				} else {
					dst.merge(wa, collectSamples)
				}
			}
			if len(w.legacyErrSpans) > 0 {
				legacySpans = append(legacySpans, w.legacyErrSpans...)
			}
		}
		for _, w := range workerAccs {
			mergeWorker(w)
		}
		for _, w := range extraAccs {
			mergeWorker(w)
		}

		if !redact && len(legacySpans) > 0 {
			out.hasLegacy = true
			reader, err := doccodec.NewReader(col)
			if err != nil {
				return out, false, false, err
			}
			defer reader.Close()
			docs := errorDocReader{ctx: rlsCtx, reader: reader}
			for _, ls := range legacySpans {
				doc, found, err := docs.read(ls.span)
				if err != nil {
					return out, false, false, err
				}
				if !found {
					continue
				}
				ls.span.errorType, ls.span.group, _ = errorGroupOf(ls.span.errorType, doc.message, doc.encAlg, doc.group, false)
				if only != 0 && ls.span.group != only {
					continue
				}
				stepIdx := int((ls.span.startNs - originNs) / step)
				if stepIdx < 0 || stepIdx >= numSteps {
					continue
				}
				dst := merged[ls.span.group]
				if dst == nil {
					dst = newIssueAcc()
					merged[ls.span.group] = dst
				}
				dst.recordSpan(ls.span.startNs, ls.span.errorType, stepIdx, ls.agent, ls.repo, ls.client, collectSamples)
			}
		}

		out.accs, out.other = capIssueGroups(merged, only)
		return out, false, false, nil
	}

	needLegacy := !redact && s.opts.PayloadCipher != nil
	out, sawEmpty, fallback, err := runPass1(needLegacy)
	if err != nil || fallback {
		return out, fallback, err
	}
	if sawEmpty && !needLegacy {
		out, _, fallback, err = runPass1(true)
		if err != nil || fallback {
			return out, fallback, err
		}
	}
	return out, false, nil
}

// capIssueGroups retains at most maxDistinctErrorGroups newest error groups and
// folds remaining counts into other.
func capIssueGroups(merged map[uint64]*issueAcc, only uint64) (map[uint64]*issueAcc, int64) {
	if only != 0 || len(merged) <= maxDistinctErrorGroups {
		return merged, 0
	}
	groups := make([]uint64, 0, len(merged))
	for g := range merged {
		groups = append(groups, g)
	}
	slices.SortFunc(groups, func(a, b uint64) int {
		return cmp.Or(cmp.Compare(merged[b].newestNs, merged[a].newestNs), cmp.Compare(a, b))
	})
	kept := make(map[uint64]*issueAcc, maxDistinctErrorGroups)
	for _, g := range groups[:maxDistinctErrorGroups] {
		kept[g] = merged[g]
	}
	var other int64
	for _, g := range groups[maxDistinctErrorGroups:] {
		other += merged[g].count
	}
	return kept, other
}

type issueSpanBounds struct {
	firstNs int64
	lastNs  int64
}

func (b *issueSpanBounds) widen(ns int64) {
	if ns <= 0 {
		return
	}
	if b.firstNs == 0 || ns < b.firstNs {
		b.firstNs = ns
	}
	if ns > b.lastNs {
		b.lastNs = ns
	}
}

func (s *TraceStore) widenIssuesPass2ColumnarWithRetry(
	ctx context.Context,
	f spanScanFilter,
	only uint64,
	accs map[uint64]*issueAcc,
	hasLegacy bool,
	nowNs int64,
	redact bool,
) (map[uint64]issueSpanBounds, bool, error) {
	for attempt := 0; attempt < 6; attempt++ {
		bounds, fallback, err := s.widenIssuesPass2ColumnarOnce(ctx, f, only, accs, hasLegacy, nowNs, redact)
		if err != nil && isRetriableReadSpanErr(err) && attempt < 5 {
			if sErr := sleepContext(ctx, writeSpanRetryBackoff(attempt)); sErr != nil {
				return nil, false, sErr
			}
			continue
		}
		return bounds, fallback, err
	}
	return nil, true, nil
}

func (s *TraceStore) widenIssuesPass2ColumnarOnce(
	ctx context.Context,
	f spanScanFilter,
	only uint64,
	accs map[uint64]*issueAcc,
	hasLegacy bool,
	nowNs int64,
	redact bool,
) (map[uint64]issueSpanBounds, bool, error) {
	candidates := make([]uint64, 0, max(len(accs), 1))
	if only != 0 {
		candidates = append(candidates, only)
	} else {
		for g := range accs {
			candidates = append(candidates, g)
		}
	}
	if len(candidates) == 0 {
		return nil, false, nil
	}

	hasQueryFilter := f.repo != "" || f.client != "" || f.model != "" || f.agentID != "" || f.sessionID != "" || len(f.agentSessions) > 0
	needAllTime := hasQueryFilter || f.untilNs < nowNs || (only != 0 && len(accs) == 0)
	if !needAllTime && f.sinceNs <= 1 {
		return nil, false, nil
	}

	candIndex := make(map[uint64]int, len(candidates))
	for i, g := range candidates {
		candIndex[g] = i
	}

	var candTypeIndex map[string]int
	if redact {
		candTypeIndex = make(map[string]int, len(candidates))
		for i, g := range candidates {
			if acc := accs[g]; acc != nil {
				acc.types.forEach(func(et string, _ int64) {
					candTypeIndex[et] = i
				})
			}
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return nil, false, errors.New("traces: store is closed")
	}

	// Pass 2 scans scoped history across all spans visible to f.scope.
	scoped := spanScanFilter{scope: f.scope}
	rlsCtx := s.rlsScopeContext(ctx, f.scope)
	workers := columnarWorkers()

	runPass2 := func(includeIDs bool) ([]issueSpanBounds, bool, bool, error) {
		colNames := make([]string, 0, 10)
		colNames = append(colNames,
			"start_ns",   // 0
			"status",     // 1
			"error_type", // 2
		)
		const (
			idxStartNs   = 0
			idxStatus    = 1
			idxErrorType = 2
		)
		idxErrGroup := -1
		if !redact {
			idxErrGroup = ensureProjectedColumn(&colNames, "error_group")
		}
		idxTraceID, idxSpanID := -1, -1
		if includeIDs {
			idxTraceID = ensureProjectedColumn(&colNames, "trace_id")
			idxSpanID = ensureProjectedColumn(&colNames, "span_id")
		}

		plan := newColumnarFilterPlan(scoped, &colNames)
		if plan.emptyMatch {
			return make([]issueSpanBounds, len(candidates)), false, false, nil
		}
		// Do NOT push error_group IN (...) into ZonePredicates: older pre-B4
		// parts whose error_group column is empty/missing would be zone-pruned
		// before the callback runs, preventing sawEmptyErrGroup from firing.
		// Instead rely on start_ns zone pruning + PreFilterGranule (which keeps
		// both candidate matches ci >= 0 and empty-error_group rows ci == -2).
		if !needAllTime {
			plan.zonePreds = append(plan.zonePreds, collections.ColumnZonePredicate{
				Column: "start_ns",
				Op:     collections.ColumnZoneOpLt,
				IntVal: f.sinceNs,
			})
		}

		type pass2Worker struct {
			bounds   []issueSpanBounds
			legacy   []errorSpan
			errTypes map[string]string
		}
		var (
			wMu         sync.Mutex
			extraStates []*pass2Worker
		)
		workerStates := make([]*pass2Worker, workers)
		getWorker := func(workerID int) *pass2Worker {
			if workerID >= 0 && workerID < workers {
				if w := workerStates[workerID]; w != nil {
					return w
				}
				w := &pass2Worker{
					bounds:   make([]issueSpanBounds, len(candidates)),
					errTypes: make(map[string]string, 8),
				}
				workerStates[workerID] = w
				return w
			}
			wMu.Lock()
			defer wMu.Unlock()
			w := &pass2Worker{
				bounds:   make([]issueSpanBounds, len(candidates)),
				errTypes: make(map[string]string, 8),
			}
			extraStates = append(extraStates, w)
			return w
		}

		statusErrPred := func(b []byte) bool {
			return bytes.EqualFold(b, errorStatusBytes)
		}
		nonEmptyBytesPred := func(b []byte) bool {
			return len(b) > 0
		}

		var sawEmptyErrGroup atomic.Bool
		scanOpts := plan.scanOptions(workers, s.opts.EnableEngineRLS)
		scanOpts.ZeroCopyGranules = !includeIDs
		if !redact {
			scanOpts.PreFilterColumns = []string{"status", "error_type", "error_group"}
			scanOpts.PreFilterGranule = func(_ int, batch *collections.ProjectedColumnBatch) (bool, error) {
				if batch == nil || batch.Rows == 0 || len(batch.Columns) < 3 {
					return false, nil
				}
				cStatus, cErrType, cErrGrp := &batch.Columns[0], &batch.Columns[1], &batch.Columns[2]
				statusMask, anyErrStatus := buildStringColFilterMask(cStatus, statusErrPred)
				typeMask, anyErrType := buildStringColFilterMask(cErrType, nonEmptyBytesPred)
				if !anyErrStatus && !anyErrType {
					return false, nil
				}
				dictCand := buildCandDictLookup(cErrGrp, candIndex)
				vis := batch.Visible
				for r := 0; r < batch.Rows; r++ {
					if vis != nil && !vis[r] {
						continue
					}
					if (anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
						(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred)) {
						ci := projectedCandAt(cErrGrp, r, dictCand, candIndex)
						if ci >= 0 || ci == -2 {
							return true, nil
						}
					}
				}
				return false, nil
			}
		} else {
			scanOpts.PreFilterColumns = []string{"status", "error_type"}
			scanOpts.PreFilterGranule = func(_ int, batch *collections.ProjectedColumnBatch) (bool, error) {
				if batch == nil || batch.Rows == 0 || len(batch.Columns) < 2 {
					return false, nil
				}
				cStatus, cErrType := &batch.Columns[0], &batch.Columns[1]
				statusMask, anyErrStatus := buildStringColFilterMask(cStatus, statusErrPred)
				typeMask, anyErrType := buildStringColFilterMask(cErrType, nonEmptyBytesPred)
				if !anyErrStatus && !anyErrType {
					return false, nil
				}
				vis := batch.Visible
				for r := 0; r < batch.Rows; r++ {
					if vis != nil && !vis[r] {
						continue
					}
					if (anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
						(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred)) {
						return true, nil
					}
				}
				return false, nil
			}
		}

		scanStats, err := col.ScanProjectedColumnsParallel(rlsCtx, colNames, scanOpts, func(workerID int, batch *collections.ProjectedColumnBatch) error {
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

			statusMask, anyErrStatus := buildStringColFilterMask(&cols[idxStatus], statusErrPred)
			typeMask, anyErrType := buildStringColFilterMask(&cols[idxErrorType], nonEmptyBytesPred)
			if !anyErrStatus && !anyErrType {
				return nil
			}

			w := getWorker(workerID)
			cStart := &cols[idxStartNs]
			cStatus := &cols[idxStatus]
			cErrType := &cols[idxErrorType]

			var (
				cErrGroup *collections.ProjectedColumnSlice
				dictCand  []int
			)
			if idxErrGroup >= 0 {
				cErrGroup = &cols[idxErrGroup]
				dictCand = buildCandDictLookup(cErrGroup, candIndex)
			}
			var cTrace, cSpan *collections.ProjectedColumnSlice
			if includeIDs {
				cTrace = &cols[idxTraceID]
				cSpan = &cols[idxSpanID]
			}

			for r := 0; r < rows; r++ {
				if vis != nil && !vis[r] {
					continue
				}
				isErr := (anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
					(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred))
				if !isErr {
					continue
				}
				startNs := projectedInt64At(cStart, r)
				if !needAllTime && startNs >= f.sinceNs {
					continue
				}
				if !plan.matchRow(cols, &masks, r) {
					continue
				}

				if redact {
					rawET := bytes.TrimSpace(projectedBytesAt(cErrType, r))
					et := "error"
					if len(rawET) > 0 {
						if interned, ok := w.errTypes[string(rawET)]; ok {
							et = interned
						} else {
							et = string(rawET)
							w.errTypes[et] = et
						}
					}
					if ci, ok := candTypeIndex[et]; ok {
						w.bounds[ci].widen(startNs)
					} else if len(candTypeIndex) == 0 {
						if ci, ok := candIndex[xxh3.HashString("type:"+et)]; ok {
							w.bounds[ci].widen(startNs)
						}
					}
					continue
				}

				ci := projectedCandAt(cErrGroup, r, dictCand, candIndex)
				if ci >= 0 {
					w.bounds[ci].widen(startNs)
					continue
				}
				if ci == -2 {
					if !includeIDs {
						sawEmptyErrGroup.Store(true)
						continue
					}
					rawET := bytes.TrimSpace(projectedBytesAt(cErrType, r))
					et := "error"
					if len(rawET) > 0 {
						if interned, ok := w.errTypes[string(rawET)]; ok {
							et = interned
						} else {
							et = string(rawET)
							w.errTypes[et] = et
						}
					}
					w.legacy = append(w.legacy, errorSpan{
						startNs:   startNs,
						traceID:   strings.Clone(projectedStringAt(cTrace, r)),
						spanID:    strings.Clone(projectedStringAt(cSpan, r)),
						errorType: et,
					})
				}
			}
			return nil
		})
		if err != nil {
			if errors.Is(err, collections.ErrColumnQueryPlanUnsupported) {
				return nil, false, true, nil
			}
			return nil, false, false, err
		}
		if hook := onColumnarScanStats.Load(); hook != nil {
			(*hook)(scanStats)
		}

		merged := make([]issueSpanBounds, len(candidates))
		var legacy []errorSpan
		mergePass2Worker := func(w *pass2Worker) {
			if w == nil {
				return
			}
			for i, b := range w.bounds {
				if b.firstNs > 0 {
					merged[i].widen(b.firstNs)
				}
				if b.lastNs > 0 {
					merged[i].widen(b.lastNs)
				}
			}
			if len(w.legacy) > 0 {
				legacy = append(legacy, w.legacy...)
			}
		}
		for _, w := range workerStates {
			mergePass2Worker(w)
		}
		for _, w := range extraStates {
			mergePass2Worker(w)
		}

		if len(legacy) > 0 {
			reader, err := doccodec.NewReader(col)
			if err != nil {
				return nil, false, false, err
			}
			defer reader.Close()
			docs := errorDocReader{ctx: rlsCtx, reader: reader}
			for _, sp := range legacy {
				doc, found, err := docs.read(sp)
				if err != nil {
					return nil, false, false, err
				}
				if !found {
					continue
				}
				_, g, _ := errorGroupOf(sp.errorType, doc.message, doc.encAlg, doc.group, false)
				if ci, ok := candIndex[g]; ok {
					merged[ci].widen(sp.startNs)
				}
			}
		}

		return merged, sawEmptyErrGroup.Load(), false, nil
	}

	needLegacyScan := !redact && (hasLegacy || s.opts.PayloadCipher != nil)
	merged, sawEmpty, fallback, err := runPass2(needLegacyScan)
	if err != nil || fallback {
		return nil, fallback, err
	}
	if sawEmpty && !needLegacyScan {
		merged, _, fallback, err = runPass2(true)
		if err != nil || fallback {
			return nil, fallback, err
		}
	}

	out := make(map[uint64]issueSpanBounds, len(candidates))
	for i, g := range candidates {
		if merged[i].firstNs > 0 || merged[i].lastNs > 0 {
			out[g] = merged[i]
		}
	}
	return out, false, nil
}

// buildCandDictLookup maps each dictionary code of error_group to:
//   - >= 0: index into candidates
//   - -1: non-empty error_group that is NOT in candidates
//   - -2: empty/unparseable error_group (legacy or encrypted span)
func buildCandDictLookup(col *collections.ProjectedColumnSlice, candIndex map[uint64]int) []int {
	if len(col.DictCodes) == 0 {
		return nil
	}
	n := len(col.DictBytes)
	if len(col.Dict) > n {
		n = len(col.Dict)
	}
	if n == 0 {
		return []int{}
	}
	out := make([]int, n)
	for i := 0; i < n; i++ {
		var g uint64
		if i < len(col.DictBytes) {
			g = parseHexUint64(col.DictBytes[i])
		} else if i < len(col.Dict) {
			g = parseHexUint64([]byte(col.Dict[i]))
		}
		if g == 0 {
			out[i] = -2
		} else if idx, ok := candIndex[g]; ok {
			out[i] = idx
		} else {
			out[i] = -1
		}
	}
	return out
}

func projectedCandAt(col *collections.ProjectedColumnSlice, row int, dictCand []int, candIndex map[uint64]int) int {
	if (col.Valid != nil && !col.Valid[row]) || (col.Missing != nil && col.Missing[row]) {
		return -2
	}
	if dictCand != nil && len(col.DictCodes) > 0 {
		code := int(col.DictCodes[row])
		if code >= 0 && code < len(dictCand) {
			return dictCand[code]
		}
		return -2
	}
	g := parseHexUint64(projectedBytesAt(col, row))
	if g == 0 {
		return -2
	}
	if idx, ok := candIndex[g]; ok {
		return idx
	}
	return -1
}

// computeIssuesRowScan is the row-scan fallback used when columnar sidecars are
// disabled, when Stage 0 ACLGroups scope requires array matching, when an
// explicit MaxScanSpans cap is requested, or if columnar planning declines.
func (s *TraceStore) computeIssuesRowScan(ctx context.Context, q *IssueQuery, f spanScanFilter, only uint64, step, nowNs int64, redact bool) (issuePass1Result, map[uint64]issueSpanBounds, error) {
	res := issuePass1Result{coveredFrom: f.sinceNs}
	scanF := f
	if q.MaxScanSpans <= 0 {
		scanF.maxScanSpans = 1 << 30
	}

	type rowErrRec struct {
		startNs   int64
		errorType string
		group     uint64
		agent     string
		repo      string
		client    string
	}
	var (
		rows     []rowErrRec
		coverage scanCoverage
		oldestNs int64
	)
	scanF.coverage = &coverage
	_, _, truncated, err := s.scanFilteredSpansWithStatsStoppable(ctx, scanF, func(rec *SpanRecord, _ bool) bool {
		if oldestNs == 0 || rec.StartNs < oldestNs {
			oldestNs = rec.StartNs
		}
		if !isErrorSpan(rec) {
			return true
		}
		et, g, _ := errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, redact)
		if only != 0 && g != only {
			return true
		}
		rows = append(rows, rowErrRec{
			startNs:   rec.StartNs,
			errorType: et,
			group:     g,
			agent:     rec.AgentID,
			repo:      rec.Repo,
			client:    rec.Client,
		})
		return true
	}, nil)
	if err != nil {
		return res, nil, err
	}

	res.truncated = truncated
	coveredFrom := f.sinceNs
	if truncated {
		if oldestNs > 0 {
			boundary := (oldestNs/hourNs + 1) * hourNs
			if boundary > coveredFrom {
				coveredFrom = boundary
			}
		} else if coverage.lastNs > 0 {
			if resume := coverage.resumeNs(f.untilNs); resume > 0 {
				boundary := (resume/hourNs + 1) * hourNs
				if boundary > coveredFrom {
					coveredFrom = boundary
				}
			}
		}
	}
	res.coveredFrom = coveredFrom
	if coveredFrom > f.untilNs {
		res.accs = map[uint64]*issueAcc{}
		return res, nil, nil
	}

	firstStep := coveredFrom / step
	originNs := firstStep * step
	numSteps := int((f.untilNs-originNs)/step) + 1
	if numSteps < 1 {
		numSteps = 1
	}

	// Select surviving top maxDistinctErrorGroups newest groups first using a
	// lightweight group -> newestNs map so dropped high-cardinality groups never
	// allocate issueAcc accumulators or maps.
	newestByGroup := make(map[uint64]int64, 16)
	for i := range rows {
		r := &rows[i]
		if r.startNs < coveredFrom || r.startNs > f.untilNs {
			continue
		}
		if r.startNs > newestByGroup[r.group] {
			newestByGroup[r.group] = r.startNs
		}
	}
	var merged map[uint64]*issueAcc
	if only != 0 || len(newestByGroup) <= maxDistinctErrorGroups {
		merged = make(map[uint64]*issueAcc, len(newestByGroup))
		for g := range newestByGroup {
			merged[g] = newIssueAcc()
		}
	} else {
		groups := make([]uint64, 0, len(newestByGroup))
		for g := range newestByGroup {
			groups = append(groups, g)
		}
		slices.SortFunc(groups, func(a, b uint64) int {
			return cmp.Or(cmp.Compare(newestByGroup[b], newestByGroup[a]), cmp.Compare(a, b))
		})
		merged = make(map[uint64]*issueAcc, maxDistinctErrorGroups)
		for _, g := range groups[:maxDistinctErrorGroups] {
			merged[g] = newIssueAcc()
		}
	}

	collectSamples := only != 0
	for i := range rows {
		r := &rows[i]
		if r.startNs < coveredFrom || r.startNs > f.untilNs {
			continue
		}
		stepIdx := int((r.startNs - originNs) / step)
		if stepIdx < 0 || stepIdx >= numSteps {
			continue
		}
		acc := merged[r.group]
		if acc == nil {
			res.other++
			continue
		}
		acc.recordSpan(r.startNs, r.errorType, stepIdx, r.agent, r.repo, r.client, collectSamples)
	}
	res.accs = merged

	if truncated {
		return res, nil, nil
	}

	bounds, err := s.widenIssuesPass2RowScan(ctx, f, only, res.accs, nowNs, redact)
	if err != nil {
		return res, nil, err
	}
	return res, bounds, nil
}

func (s *TraceStore) widenIssuesPass2RowScan(ctx context.Context, f spanScanFilter, only uint64, accs map[uint64]*issueAcc, nowNs int64, redact bool) (map[uint64]issueSpanBounds, error) {
	want := make(map[uint64]struct{}, max(len(accs), 1))
	if only != 0 {
		want[only] = struct{}{}
	} else {
		for g := range accs {
			want[g] = struct{}{}
		}
	}
	if len(want) == 0 {
		return nil, nil
	}

	hasQueryFilter := f.repo != "" || f.client != "" || f.model != "" || f.agentID != "" || f.sessionID != "" || len(f.agentSessions) > 0
	needAllTime := hasQueryFilter || f.untilNs < nowNs || (only != 0 && len(accs) == 0)
	if !needAllTime && f.sinceNs <= 1 {
		return nil, nil
	}

	scoped := spanScanFilter{
		scope:        f.scope,
		maxScanSpans: 1 << 30,
	}
	if !needAllTime {
		scoped.untilNs = f.sinceNs - 1
	}

	out := make(map[uint64]issueSpanBounds, len(want))
	_, _, err := s.scanFilteredSpans(ctx, scoped, func(rec *SpanRecord) {
		if !isErrorSpan(rec) {
			return
		}
		_, g, _ := errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, redact)
		if _, ok := want[g]; !ok {
			return
		}
		b := out[g]
		b.widen(rec.StartNs)
		out[g] = b
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// liveIssueGroupsSince reports which of the given error groups still have at
// least one live error span starting at or after sinceNs (system-wide, across
// all tenants). Used by pruneIssues to avoid deleting override records for
// groups that received new error spans after an older resolve/reopen.
func (s *TraceStore) liveIssueGroupsSince(ctx context.Context, groups []uint64, sinceNs int64) (map[uint64]bool, error) {
	live := make(map[uint64]bool, len(groups))
	if len(groups) == 0 {
		return live, nil
	}
	bypassCtx := s.rlsBypassContext(ctx)
	if s.columnarEnabled {
		candIndex := make(map[uint64]int, len(groups))
		for i, g := range groups {
			candIndex[g] = i
		}
		col := s.spansCollection()
		if col == nil {
			return live, nil
		}
		runLive := func(includeIDs bool) (bool, bool, error) {
			colNames := []string{"start_ns", "status", "error_type", "error_group"}
			if includeIDs {
				colNames = append(colNames, "trace_id", "span_id")
			}
			// Do NOT push error_group IN (...) into ZonePredicates so pre-B4
			// parts with empty/missing error_group are never zone-pruned before
			// sawEmpty can trigger the legacy doc-read pass.
			zonePreds := []collections.ColumnZonePredicate{{
				Column: "start_ns",
				Op:     collections.ColumnZoneOpGte,
				IntVal: sinceNs,
			}}

			var (
				foundMu  sync.Mutex
				legacy   []errorSpan
				sawEmpty atomic.Bool
			)
			foundFlags := make([]atomic.Bool, len(groups))
			statusErrPred := func(b []byte) bool { return bytes.EqualFold(b, errorStatusBytes) }
			nonEmptyBytesPred := func(b []byte) bool { return len(b) > 0 }

			scanOpts := collections.ColumnarBatchScanOptions{
				Workers:                       columnarWorkers(),
				ZonePredicates:                zonePreds,
				EnforceRLS:                    s.opts.EnableEngineRLS,
				SkipStringDictMaterialization: true,
				ZeroCopyGranules:              !includeIDs,
				PreFilterColumns:              []string{"status", "error_type", "error_group"},
				PreFilterGranule: func(_ int, batch *collections.ProjectedColumnBatch) (bool, error) {
					if batch == nil || batch.Rows == 0 || len(batch.Columns) < 3 {
						return false, nil
					}
					cStatus, cErrType, cErrGrp := &batch.Columns[0], &batch.Columns[1], &batch.Columns[2]
					statusMask, anyErrStatus := buildStringColFilterMask(cStatus, statusErrPred)
					typeMask, anyErrType := buildStringColFilterMask(cErrType, nonEmptyBytesPred)
					if !anyErrStatus && !anyErrType {
						return false, nil
					}
					dictCand := buildCandDictLookup(cErrGrp, candIndex)
					vis := batch.Visible
					for r := 0; r < batch.Rows; r++ {
						if vis != nil && !vis[r] {
							continue
						}
						if (anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
							(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred)) {
							ci := projectedCandAt(cErrGrp, r, dictCand, candIndex)
							if ci >= 0 || ci == -2 {
								return true, nil
							}
						}
					}
					return false, nil
				},
			}
			_, err := col.ScanProjectedColumnsParallel(bypassCtx, colNames, scanOpts, func(_ int, batch *collections.ProjectedColumnBatch) error {
				if batch == nil || batch.Rows == 0 {
					return nil
				}
				cols := batch.Columns
				vis := batch.Visible
				cStart, cStatus, cErrType, cErrGroup := &cols[0], &cols[1], &cols[2], &cols[3]
				statusMask, anyErrStatus := buildStringColFilterMask(cStatus, statusErrPred)
				typeMask, anyErrType := buildStringColFilterMask(cErrType, nonEmptyBytesPred)
				if !anyErrStatus && !anyErrType {
					return nil
				}
				dictCand := buildCandDictLookup(cErrGroup, candIndex)
				var localLegacy []errorSpan
				for r := 0; r < batch.Rows; r++ {
					if vis != nil && !vis[r] {
						continue
					}
					if !((anyErrStatus && matchStringColAt(cStatus, r, statusMask, statusErrPred)) ||
						(anyErrType && matchStringColAt(cErrType, r, typeMask, nonEmptyBytesPred))) {
						continue
					}
					startNs := projectedInt64At(cStart, r)
					if startNs < sinceNs {
						continue
					}
					ci := projectedCandAt(cErrGroup, r, dictCand, candIndex)
					if ci >= 0 {
						foundFlags[ci].Store(true)
					} else if ci == -2 {
						if !includeIDs {
							sawEmpty.Store(true)
						} else {
							et := strings.TrimSpace(projectedStringAt(cErrType, r))
							if et == "" {
								et = "error"
							}
							localLegacy = append(localLegacy, errorSpan{
								startNs:   startNs,
								traceID:   strings.Clone(projectedStringAt(&cols[4], r)),
								spanID:    strings.Clone(projectedStringAt(&cols[5], r)),
								errorType: et,
							})
						}
					}
				}
				if len(localLegacy) > 0 {
					foundMu.Lock()
					legacy = append(legacy, localLegacy...)
					foundMu.Unlock()
				}
				return nil
			})
			if err != nil {
				if errors.Is(err, collections.ErrColumnQueryPlanUnsupported) {
					return false, true, nil
				}
				return false, false, err
			}
			for i, g := range groups {
				if foundFlags[i].Load() {
					live[g] = true
				}
			}
			if len(legacy) > 0 {
				reader, err := doccodec.NewReader(col)
				if err != nil {
					return false, false, err
				}
				defer reader.Close()
				docs := errorDocReader{ctx: bypassCtx, reader: reader}
				for _, sp := range legacy {
					doc, found, err := docs.read(sp)
					if err != nil {
						return false, false, err
					}
					if !found {
						continue
					}
					_, g, _ := errorGroupOf(sp.errorType, doc.message, doc.encAlg, doc.group, false)
					if _, ok := candIndex[g]; ok {
						live[g] = true
					}
				}
			}
			return sawEmpty.Load(), false, nil
		}

		needLegacy := s.opts.PayloadCipher != nil
		sawEmpty, fallback, err := runLive(needLegacy)
		if err != nil {
			return nil, err
		}
		if !fallback && sawEmpty && !needLegacy {
			_, fallback, err = runLive(true)
			if err != nil {
				return nil, err
			}
		}
		if !fallback {
			return live, nil
		}
	}

	// Caller (Prune -> pruneIssues) already holds s.mu.RLock(); use the locked
	// scan helper to avoid recursive RLock deadlock when Close() waits on Lock().
	want := make(map[uint64]struct{}, len(groups))
	for _, g := range groups {
		want[g] = struct{}{}
	}
	f := spanScanFilter{sinceNs: sinceNs, maxScanSpans: 1 << 30}
	_, _, err := s.scanFilteredSpansLocked(bypassCtx, f, func(rec *SpanRecord) {
		if !isErrorSpan(rec) {
			return
		}
		_, g, _ := errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, false)
		if _, ok := want[g]; ok {
			live[g] = true
		}
	})
	return live, err
}

// computeIssues returns the issues of the period without samples, in no fixed
// order. With only set, it looks at that group alone.
func (s *TraceStore) computeIssues(ctx context.Context, q *IssueQuery, only uint64) (IssuePeriod, []Issue, spanScanFilter, error) {
	period := IssuePeriod{Steps: []string{}, GroupedBy: "message", CanResolve: s.canResolveIssues(ctx, q.Scope)}
	now := time.Now()
	nowNs := now.UnixNano()
	f := q.filter(now)
	if f.untilNs <= 0 || f.untilNs > nowNs {
		f.untilNs = nowNs
	}
	var step int64
	var err error
	if period.Step, step, err = q.step(f); err != nil {
		return period, nil, f, err
	}
	redact := q.Scope != nil && q.Scope.RedactPayloads
	if redact {
		period.GroupedBy = "error_type"
	}

	var (
		pass1       issuePass1Result
		pass2Bounds map[uint64]issueSpanBounds
		usedRowScan bool
	)

	columnarEligible := s.columnarEnabled && (f.scope == nil || len(f.scope.aclGroups) == 0)
	if columnarEligible && q.MaxScanSpans <= 0 {
		var fallback bool
		pass1, fallback, err = s.computeIssuesPass1ColumnarWithRetry(ctx, f, only, step, redact)
		if err != nil {
			return period, nil, f, err
		}
		if !fallback {
			pass2Bounds, fallback, err = s.widenIssuesPass2ColumnarWithRetry(ctx, f, only, pass1.accs, pass1.hasLegacy, nowNs, redact)
			if err != nil {
				return period, nil, f, err
			}
		}
		if fallback {
			usedRowScan = true
		}
	} else {
		usedRowScan = true
	}

	if usedRowScan {
		pass1, pass2Bounds, err = s.computeIssuesRowScan(ctx, q, f, only, step, nowNs, redact)
		if err != nil {
			return period, nil, f, err
		}
	}

	coveredFrom := min(pass1.coveredFrom, f.untilNs)
	period.CoveredFrom = formatNs(coveredFrom)
	period.CoveredTo = formatNs(f.untilNs)
	period.Complete = !pass1.truncated
	period.Other = pass1.other
	if pass1.coveredFrom > f.untilNs {
		period.FirstSeenComplete = false
		return period, nil, f, nil
	}
	period.Steps = buildIssueSteps(coveredFrom, f.untilNs, step)
	period.FirstSeenComplete = !pass1.truncated

	accs := pass1.accs
	if accs == nil {
		accs = make(map[uint64]*issueAcc)
	}
	for g, b := range pass2Bounds {
		acc := accs[g]
		if acc == nil && only != 0 && g == only {
			acc = newIssueAcc()
			accs[g] = acc
		}
		if acc != nil {
			acc.widen(b.firstNs, b.lastNs)
		}
	}

	var (
		recs    map[uint64]issueRecord
		damaged map[uint64]error
	)
	if !redact && len(accs) > 0 {
		groups := make([]uint64, 0, len(accs))
		for g := range accs {
			groups = append(groups, g)
		}
		if recs, damaged, err = s.readIssues(ctx, groups); err != nil {
			return period, nil, f, err
		}
		if s.opts.NotifyError != nil {
			for g, dErr := range damaged {
				s.opts.NotifyError(fmt.Errorf("traces: issue %s cannot be read: %w", fingerprint(g), dErr))
			}
		}
	}

	issues := make([]Issue, 0, len(accs))
	historyComplete := period.FirstSeenComplete
	for group, acc := range accs {
		rec := recs[group]
		acc.Resolved = rec.Resolved
		acc.Reopened = rec.Reopened
		isDamaged := damaged[group] != nil
		partial := !historyComplete || isDamaged
		issue := Issue{
			Fingerprint:      fingerprint(group),
			ErrorTypes:       []string{},
			Count:            acc.count,
			FirstSeen:        formatNs(acc.First),
			LastSeen:         formatNs(acc.Last),
			FirstSeenPartial: partial,
			State:            IssueOpen,
			Trend:            acc.trend.materialize(len(period.Steps)),
			acc:              acc,
			times:            acc.issueRecord,
		}
		switch {
		case isDamaged:
			issue.State = IssueOpen
		case acc.Resolved > 0:
			issue.ResolvedAt = formatNs(acc.Resolved)
			issue.State = IssueResolved
			if acc.Last > acc.Resolved {
				issue.State = IssueReturned
			}
		case !partial && acc.First >= f.sinceNs:
			issue.State = IssueNew
		}
		period.FirstSeenComplete = period.FirstSeenComplete && !partial
		acc.types.forEach(func(et string, _ int64) {
			issue.ErrorTypes = append(issue.ErrorTypes, et)
		})
		slices.SortFunc(issue.ErrorTypes, func(a, b string) int {
			return cmp.Or(cmp.Compare(acc.types.countOf(b), acc.types.countOf(a)), cmp.Compare(a, b))
		})
		issue.ErrorTypes = issue.ErrorTypes[:min(len(issue.ErrorTypes), maxErrorTypesPerGroup)]
		if len(issue.ErrorTypes) > 0 {
			issue.ErrorType = issue.ErrorTypes[0]
		}
		issues = append(issues, issue)
	}
	return period, issues, f, nil
}

// ListIssues returns the error groups of a period with their history.
func (s *TraceStore) ListIssues(ctx context.Context, q IssueQuery) (IssueList, error) {
	list := IssueList{Issues: []Issue{}, Counts: map[string]int{IssueNew: 0, IssueOpen: 0, IssueResolved: 0, IssueReturned: 0}}
	if s == nil {
		return list, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, known := list.Counts[q.State]; !known && q.State != "" && q.State != issueUnresolved {
		return list, fmt.Errorf("%w: state must be new, open, resolved, returned or unresolved", ErrInvalidQuery)
	}
	if list.Limit, list.Offset = q.Limit, q.Offset; list.Limit == 0 {
		list.Limit = DefaultIssueLimit
	}
	if list.Limit < 0 || list.Limit > MaxIssueLimit || list.Offset < 0 {
		return list, fmt.Errorf("%w: limit must be 1 to %d and offset 0 or more", ErrInvalidQuery, MaxIssueLimit)
	}
	period, issues, f, err := s.computeIssues(ctx, &q, 0)
	list.IssuePeriod = period
	if err != nil {
		return list, err
	}
	for i := range issues {
		list.Counts[issues[i].State]++
	}
	issues = slices.DeleteFunc(issues, func(i Issue) bool {
		return q.State != "" && i.State != q.State && (q.State != issueUnresolved || i.State == IssueResolved)
	})
	list.Total = len(issues)
	slices.SortFunc(issues, func(a, b Issue) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.ErrorType, b.ErrorType), cmp.Compare(a.Fingerprint, b.Fingerprint))
	})
	issues = issues[min(len(issues), list.Offset):]
	issues = issues[:min(len(issues), list.Limit)]
	list.Issues = append(list.Issues, issues...)
	totalReads := 0
	for i := range list.Issues {
		issue := &list.Issues[i]
		issue.setNames(issueListNames)
		if issue.acc == nil || issue.acc.newestNs == 0 {
			continue
		}
		group, _ := ParseFingerprint(issue.Fingerprint)
		traceID, msg, reads, err := s.readIssueSampleAt(ctx, f, group, issue.acc.newestNs)
		totalReads += reads
		if err != nil {
			return list, err
		}
		issue.SampleTraceID = traceID
		if len(msg) > maxListMessage {
			msg = truncateUTF8Bytes(msg, maxListMessage) + "…"
		}
		issue.SampleMessage = msg
	}
	if hook := onIssueListDocFetches.Load(); hook != nil {
		(*hook)(totalReads)
	}
	return list, nil
}

// GetIssue returns one issue with up to 5 recent distinct-trace samples.
// Returns ErrIssueNotFound when no matching error span exists in retained
// history visible to the caller.
func (s *TraceStore) GetIssue(ctx context.Context, q IssueQuery, group uint64) (IssueDetail, error) {
	out := IssueDetail{Samples: []IssueSample{}}
	if s == nil {
		return out, errors.New("traces: nil TraceStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if group == 0 {
		return out, ErrIssueNotFound
	}
	period, issues, f, err := s.computeIssues(ctx, &q, group)
	out.IssuePeriod = period
	if err != nil {
		return out, err
	}
	if len(issues) == 0 {
		return out, ErrIssueNotFound
	}
	out.Issue = issues[0]
	out.Issue.setNames(issueNames)

	starts := append([]int64(nil), out.Issue.acc.newestStarts...)
	slices.Sort(starts)
	starts = slices.Compact(starts)
	slices.Reverse(starts)
	for _, at := range starts[:min(len(starts), maxSampleReads)] {
		samples, err := s.readIssueSamplesAt(ctx, f, group, at)
		if err != nil {
			return out, err
		}
		for _, sample := range samples {
			if sample.TraceID == "" || slices.ContainsFunc(out.Samples, func(s IssueSample) bool { return s.TraceID == sample.TraceID }) {
				continue
			}
			out.Samples = append(out.Samples, sample)
			if len(out.Samples) == issueSamples {
				break
			}
		}
		if len(out.Samples) == issueSamples {
			break
		}
	}
	if len(out.Samples) > 0 {
		out.Issue.SampleTraceID, out.Issue.SampleMessage = out.Samples[0].TraceID, out.Samples[0].Message
	}
	return out, nil
}

// readIssueSampleAt fetches the newest matching error sample of group starting
// at startNs using a point range lookup on start_ns (typically 1 doc fetch).
func (s *TraceStore) readIssueSampleAt(ctx context.Context, f spanScanFilter, group uint64, startNs int64) (traceID, message string, reads int, err error) {
	redact := f.scope != nil && f.scope.redactPayloads
	var (
		newest   errorSpan
		tenantID string
	)
	// Do NOT attach f.scope to `at` so scanFilteredSpansWithStats uses the exact
	// start_ns point-range index instead of materializing a tenant_id posting
	// list; enforce engine RLS via rlsScopeContext and scope via f.matches(rec).
	scanCtx := s.rlsScopeContext(ctx, f.scope)
	at := spanScanFilter{sinceNs: startNs, untilNs: startNs, maxScanSpans: DefaultMaxScanSpans}
	_, reads, _, err = s.scanFilteredSpansWithStats(scanCtx, at, func(rec *SpanRecord) {
		if !isErrorSpan(rec) || !f.matches(rec) {
			return
		}
		sp := errorSpan{startNs: rec.StartNs, traceID: rec.TraceID, spanID: rec.SpanID}
		var text errorTextKind
		_, sp.group, text = errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, redact)
		if sp.group != group || (newest.traceID != "" && compareErrorSpans(sp, newest) >= 0) {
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
	return newest.traceID, strings.TrimSpace(clipSampleMessage(message)), reads, nil
}

// readIssueSamplesAt returns all matching distinct-trace error samples of group
// starting at startNs, ordered deterministically by compareErrorSpans.
func (s *TraceStore) readIssueSamplesAt(ctx context.Context, f spanScanFilter, group uint64, startNs int64) ([]IssueSample, error) {
	redact := f.scope != nil && f.scope.redactPayloads
	type candidate struct {
		sp       errorSpan
		tenantID string
		message  string
	}
	var cands []candidate
	scanCtx := s.rlsScopeContext(ctx, f.scope)
	at := spanScanFilter{sinceNs: startNs, untilNs: startNs, maxScanSpans: DefaultMaxScanSpans}
	_, _, _, err := s.scanFilteredSpansWithStats(scanCtx, at, func(rec *SpanRecord) {
		if !isErrorSpan(rec) || !f.matches(rec) {
			return
		}
		sp := errorSpan{startNs: rec.StartNs, traceID: rec.TraceID, spanID: rec.SpanID}
		var text errorTextKind
		_, sp.group, text = errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, redact)
		if sp.group != group {
			return
		}
		sp.encrypted = text == encryptedErrorText
		msg := ""
		if text != noErrorText {
			msg = rec.ErrorMessage
		}
		cands = append(cands, candidate{sp: sp, tenantID: rec.TenantID, message: msg})
	})
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		return compareErrorSpans(a.sp, b.sp)
	})
	out := make([]IssueSample, 0, min(len(cands), issueSamples))
	for _, c := range cands {
		if slices.ContainsFunc(out, func(s IssueSample) bool { return s.TraceID == c.sp.traceID }) {
			continue
		}
		msg := c.message
		if msg != "" && c.sp.encrypted {
			if s.opts.PayloadCipher == nil {
				msg = ""
			} else if msg, err = decryptSpanField(ctx, s.opts.PayloadCipher, c.tenantID, c.sp.traceID, c.sp.spanID, "error_message", msg); err != nil {
				return nil, err
			}
		}
		if msg != "" {
			msg = strings.TrimSpace(clipSampleMessage(msg))
		}
		out = append(out, IssueSample{TraceID: c.sp.traceID, Seen: formatNs(startNs), Message: msg})
		if len(out) == issueSamples {
			break
		}
	}
	return out, nil
}

func (i *Issue) setNames(limit int) {
	for j, out := range [3]*IssueNames{&i.Agents, &i.Repos, &i.Clients} {
		out.Top = []IssueName{}
		i.acc.names[j].forEach(func(name string, n int64) {
			out.Top = append(out.Top, IssueName{name, n})
			if name != "" {
				out.Total++
			}
		})
		slices.SortFunc(out.Top, func(a, b IssueName) int {
			return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name))
		})
		out.Top = out.Top[:min(len(out.Top), limit)]
	}
}
