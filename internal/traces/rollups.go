package traces

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"github.com/zeebo/xxh3"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// Execution path labels reported on TraceRollups.
const (
	ExecutionPathRowScan                 = "row_scan"
	ExecutionPathTypedColumnPart         = "typed_column_part"
	ExecutionPathTypedColumnPartHybrid   = "typed_column_part+error_doc_fetch"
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

// beforeErrorDocReads is a package-internal test hook that runs between the
// column scan and the error document reads. It is always nil in production.
var beforeErrorDocReads func()

// beforeEncryptedSampleRead is a package-internal test hook that runs before the
// document of an encrypted group is read again. It is always nil in production.
var beforeEncryptedSampleRead func()

// onColumnarScanStats is a package-internal test/benchmark hook that observes
// ScanProjectedColumnsParallel stats (PartsTotal/PartsPruned/PartsScanned).
// It is always nil in production.
var onColumnarScanStats atomic.Pointer[func(collections.ColumnarBatchScanStats)]

var (
	errorStatusBytes   = []byte("error")
	estimatedCostBytes = []byte(costEstimated)
)

const (
	// OtherErrorGroup is the error_type and fingerprint of the group that counts
	// error spans beyond the maxDistinctErrorGroups distinct groups of a request.
	OtherErrorGroup = "other"

	maxDistinctErrorGroups  = 1000
	maxErrorTypesPerGroup   = 10
	maxNormalizedErrorBytes = 200
	maxSampleMessageBytes   = 4 << 10
)

// errErrorDocMissing reports that an error span was deleted between the column
// scan and the read of its document.
var errErrorDocMissing = errors.New("traces: error span deleted during rollup")

// errColumnarCapExceeded stops ScanProjectedColumnsParallel as soon as an
// explicit caller MaxScanSpans > 0 is exceeded, avoiding unnecessary duration
// and trace-hash accumulation before falling back to newest-first row_scan.
var errColumnarCapExceeded = errors.New("traces: explicit columnar scan cap exceeded")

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
//     active (including native string_list pushdown for Scope.ACLGroups).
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
	f := q.filter(now)
	if f.untilNs <= 0 {
		f.untilNs = now.UnixNano()
	}
	res, err := s.computeRollupsScan(ctx, q, f, now.UnixNano())
	if err != nil {
		return res, err
	}
	res.setCovered(f, now)
	return res, nil
}

func (r *TraceRollups) setCacheHitPct() {
	if denom := r.InputTokens + r.CacheReadTokens + r.CacheCreateTokens; denom > 0 {
		r.CacheHitPct = math.Round(float64(r.CacheReadTokens)*100.0/float64(denom)*10) / 10
	}
}

// setCovered describes the period that the rollup covers. When spans were left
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

// computeRollupsScan answers from the spans, at most f.maxScanSpans of them.
func (s *TraceStore) computeRollupsScan(ctx context.Context, q RollupQuery, f spanScanFilter, nowNs int64) (TraceRollups, error) {
	res := TraceRollups{TopErrors: []ErrorGroup{}}
	sinceNs := f.sinceNs

	// Columnar fast path: eligible whenever typed_column_part sidecars are
	// active. Never uses unsafe unfiltered metadata-direct shortcuts when
	// Scope != nil: every row is checked against Scope predicates on projected
	// columns (including dictionary-encoded acl_groups string_list pushdown).
	columnarEligible := s.columnarEnabled
	useColumnarFirst := shouldUseColumnarRollups(q, sinceNs, nowNs)
	if columnarEligible && useColumnarFirst && !q.ForceColumnar && s.isSelectiveEqualityFilter(ctx, f, DefaultAdaptiveSelectiveSpanThreshold) {
		useColumnarFirst = false
	}
	if columnarEligible && useColumnarFirst {
		colRes, fallback, err := s.computeRollupsColumnarWithCap(ctx, f, q.MaxScanSpans)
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
	if columnarEligible && !useColumnarFirst && rowRes.Truncated && rowRes.TotalSpans < f.maxScanSpans {
		colRes, fallback, colErr := s.computeRollupsColumnarWithCap(ctx, f, q.MaxScanSpans)
		if colErr != nil {
			return res, colErr
		}
		if !fallback {
			return colRes, nil
		}
	}
	return rowRes, nil
}

func hasNonEmptyScopeValue(vals []string) bool {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

func shouldUseColumnarRollups(q RollupQuery, sinceNs, nowNs int64) bool {
	if q.ForceColumnar {
		return true
	}
	// Client, Scope.AllowedRepos, Scope.ACLGroups, and standalone AgentSessions
	// (AgentID == "") have no single-value B+Tree equality index, so row_scan's
	// 5*maxScanSpans timestamp inspection budget could miss selective matches in
	// busy short windows; retain columnar dictionary/zone-IN scanning for those filters.
	if strings.TrimSpace(q.Client) != "" ||
		(q.Scope != nil && (len(q.Scope.AllowedRepos) > 0 || hasNonEmptyScopeValue(q.Scope.ACLGroups))) ||
		(strings.TrimSpace(q.AgentID) == "" && len(q.AgentSessions) > 0) {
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
	if f.agentID != "" && len(f.agentSessions) == 0 {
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
	if s.opts.EnableEngineRLS && f.scope != nil && f.scope.tenantID != "" {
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
	probeCtx := rlsCtx
	if s.opts.EnableEngineRLS {
		if p, ok := collections.PrincipalFromContext(rlsCtx); ok && !p.AllowBypass && len(p.ACLGroups) > 0 {
			if !hasNonEmptyScopeValue(p.ACLGroups) {
				// Blank-only Principal.ACLGroups fails closed to 0 rows; let columnar
				// prune all parts in O(1) with 0 doc fetches rather than row-scanning.
				return false
			}
			// Measure indexed posting cardinality (actual row_scan cost) without
			// evaluating unindexed ACLGroups per document inside the probe, which
			// would otherwise scan all tenant postings when an ACL group is rare.
			p.ACLGroups = nil
			probeCtx = collections.WithPrincipal(rlsCtx, p)
		}
	}
	for i := 0; i < n; i++ {
		if ctx.Err() != nil {
			return false
		}
		if s.opts.EnableEngineRLS {
			qRes, err := col.QueryRowsWithIndexes(probeCtx, collections.IndexedRowQueryRequest{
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

// errorSpan is what a rollup keeps for each matching error span.
type errorSpan struct {
	startNs     int64
	traceID     string
	spanID      string
	errorType   string
	storedGroup string // SpanRecord.ErrorGroup

	group     uint64 // see errorGroupOf
	encrypted bool   // the message is encrypted, so groups has to read it again

	// cipherHash identifies the ciphertext of an encrypted message, to notice a
	// change before it is read again. It must not leave this package.
	cipherHash uint64
}

// compareErrorSpans is the fixed order in which both execution paths group
// errors: newest first, then trace ID, then span ID.
func compareErrorSpans(a, b errorSpan) int {
	return cmp.Or(
		cmp.Compare(b.startNs, a.startNs),
		cmp.Compare(a.traceID, b.traceID),
		cmp.Compare(a.spanID, b.spanID),
	)
}

type errorTextKind int

const (
	noErrorText errorTextKind = iota
	plainErrorText
	encryptedErrorText
)

// errorGroupOf returns the trimmed error type of an error span, the group it
// counts in, and the kind of message it has. The group is the hash of one of:
//   - "msg:" + normalized message, for a plain message
//   - "enc:" + error type, for an encrypted message
//   - "type:" + error type, for an empty message or a redacted scope
//
// stored is the group that Prune kept when it cleared a plain message. It stands
// for that message, so a redacted scope ignores it.
func errorGroupOf(errorType, message, encAlg, stored string, redact bool) (string, uint64, errorTextKind) {
	if errorType = strings.TrimSpace(errorType); errorType == "" {
		errorType = "error"
	}
	if !redact {
		if message != "" && encAlg != "" {
			return errorType, xxh3.HashString("enc:" + errorType), encryptedErrorText
		}
		if norm := normalizeErrorMessage(message); norm != "" {
			return errorType, xxh3.HashString("msg:" + norm), plainErrorText
		}
		if group, err := strconv.ParseUint(stored, 16, 64); err == nil && group != 0 {
			return errorType, group, noErrorText
		}
	}
	return errorType, xxh3.HashString("type:" + errorType), noErrorText
}

func (rec *SpanRecord) errorGroup() uint64 {
	_, group, _ := errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, false)
	return group
}

func fingerprint(group uint64) string { return fmt.Sprintf("%016x", group) }

// errorSample is the newest plain message seen for a group, already clipped.
type errorSample struct {
	span errorSpan
	text string
}

// errorGrouper turns error spans, added in any order, into top error groups.
// Both execution paths use it so that they return the same groups.
type errorGrouper struct {
	redact    bool // Scope.RedactPayloads: use no message at all
	spans     []errorSpan
	samples   map[uint64]errorSample // at most maxDistinctErrorGroups newest groups
	oldestKey uint64                 // group of the oldest sample, or 0 when unknown
}

// add records one error span. Ciphertext is not kept: part of one cannot be
// decrypted, and whole ones are large. groups reads it again for the groups it
// returns.
func (g *errorGrouper) add(sp errorSpan, message, encAlg string) {
	var text errorTextKind
	sp.errorType, sp.group, text = errorGroupOf(sp.errorType, message, encAlg, sp.storedGroup, g.redact)
	if text == encryptedErrorText {
		sp.encrypted, sp.cipherHash = true, xxh3.HashString(message)
	}
	g.spans = append(g.spans, sp)
	if text == plainErrorText {
		g.keepSample(errorSample{span: sp, text: clipSampleMessage(message)})
	}
}

// keepSample keeps the newest sample of the maxDistinctErrorGroups newest keys.
// A dropped key can only be admitted by groups() after a newer span brings a
// newer sample, so an admitted key always has its right sample.
func (g *errorGrouper) keepSample(s errorSample) {
	key := s.span.group
	if cur, ok := g.samples[key]; ok {
		if compareErrorSpans(s.span, cur.span) < 0 {
			g.samples[key] = s
			if key == g.oldestKey {
				g.oldestKey = 0
			}
		}
		return
	}
	if len(g.samples) >= maxDistinctErrorGroups {
		if g.oldestKey == 0 {
			for k, v := range g.samples {
				if g.oldestKey == 0 || compareErrorSpans(v.span, g.samples[g.oldestKey].span) > 0 {
					g.oldestKey = k
				}
			}
		}
		if compareErrorSpans(s.span, g.samples[g.oldestKey].span) > 0 {
			return
		}
		delete(g.samples, g.oldestKey)
		g.oldestKey = 0
	}
	if g.samples == nil {
		g.samples = make(map[uint64]errorSample)
	}
	g.samples[key] = s
}

// groups returns the maxTopErrorGroups largest groups. The first
// maxDistinctErrorGroups distinct keys in the fixed order get a group; spans of
// any later key are counted in one trailing OtherErrorGroup. encryptedSample is
// called for the newest span of each returned encrypted group.
func (g *errorGrouper) groups(encryptedSample func(errorSpan) (string, error)) ([]ErrorGroup, error) {
	slices.SortFunc(g.spans, compareErrorSpans)
	byGroup := make(map[uint64]*errorGroupAcc)
	accs := make([]*errorGroupAcc, 0, 16)
	other := 0
	for i := range g.spans {
		sp := &g.spans[i]
		acc := byGroup[sp.group]
		if acc == nil {
			if len(byGroup) >= maxDistinctErrorGroups {
				other++
				continue
			}
			acc = &errorGroupAcc{newest: *sp, types: make(map[string]int, 1)}
			byGroup[sp.group] = acc
			accs = append(accs, acc)
		}
		acc.types[sp.errorType]++
	}
	return topErrorGroups(accs, other, func(acc *errorGroupAcc) (traceID, message string, err error) {
		if acc.newest.encrypted {
			message, err = encryptedSample(acc.newest)
		} else {
			message = g.samples[acc.newest.group].text
		}
		return acc.newest.traceID, message, err
	})
}

// errorGroupAcc counts the spans of one error group.
type errorGroupAcc struct {
	newest errorSpan
	types  map[string]int // spans by error type
}

// topErrorGroups returns the maxTopErrorGroups largest groups, with the trace ID
// and message that sample returns for each, and a last group for other spans.
func topErrorGroups(accs []*errorGroupAcc, other int, sample func(*errorGroupAcc) (traceID, message string, err error)) ([]ErrorGroup, error) {
	type ranked struct {
		acc *errorGroupAcc
		out ErrorGroup
	}
	groups := make([]ranked, 0, len(accs))
	for _, acc := range accs {
		out := ErrorGroup{Fingerprint: fingerprint(acc.newest.group)}
		types := make([]string, 0, len(acc.types))
		for et, n := range acc.types {
			types = append(types, et)
			out.Count += n
		}
		slices.SortFunc(types, func(a, b string) int {
			return cmp.Or(cmp.Compare(acc.types[b], acc.types[a]), cmp.Compare(a, b))
		})
		out.ErrorType = types[0]
		out.ErrorTypes = types[:min(len(types), maxErrorTypesPerGroup)]
		groups = append(groups, ranked{acc, out})
	}
	slices.SortFunc(groups, func(a, b ranked) int {
		return cmp.Or(
			cmp.Compare(b.out.Count, a.out.Count),
			cmp.Compare(a.out.ErrorType, b.out.ErrorType),
			cmp.Compare(a.out.Fingerprint, b.out.Fingerprint),
		)
	})

	out := make([]ErrorGroup, 0, min(len(groups), maxTopErrorGroups)+1)
	for _, g := range groups[:min(len(groups), maxTopErrorGroups)] {
		var err error
		if g.out.SampleTraceID, g.out.SampleMessage, err = sample(g.acc); err != nil {
			return nil, err
		}
		out = append(out, g.out)
	}
	if other > 0 {
		out = append(out, ErrorGroup{ErrorType: OtherErrorGroup, Fingerprint: OtherErrorGroup, Count: other})
	}
	return out, nil
}

// clipSampleMessage limits msg to maxSampleMessageBytes, cutting between UTF-8
// characters and ending in "…" when it is longer. A clipped result is a copy, so
// it does not keep msg in memory.
func clipSampleMessage(msg string) string {
	const ellipsis = "…"
	if len(msg) <= maxSampleMessageBytes {
		return msg
	}
	cut := maxSampleMessageBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + ellipsis
}

// normalizeErrorMessage reduces a message to a grouping key of at most
// maxNormalizedErrorBytes: lower case, single spaces, and placeholders for
// UUIDs, hex runs of 8 or more, and numbers.
func normalizeErrorMessage(msg string) string {
	out := make([]byte, 0, maxNormalizedErrorBytes)
	space := false
	for i := 0; i < len(msg); {
		r, runeSize := utf8.DecodeRuneInString(msg[i:])
		if unicode.IsSpace(r) {
			space = len(out) > 0
			i += runeSize
			continue
		}
		piece, size := "", 0
		if isASCIIAlnum(msg[i]) && (i == 0 || !isASCIIAlnum(msg[i-1])) {
			piece, size = idPlaceholder(msg[i:])
		}
		if piece == "" {
			if n := numberLen(msg[i:]); n > 0 {
				piece, size = "<n>", n
			} else {
				piece, size = string(unicode.ToLower(r)), runeSize
			}
		}
		if space {
			piece = " " + piece
			space = false
		}
		if len(out)+len(piece) > maxNormalizedErrorBytes {
			break
		}
		out = append(out, piece...)
		i += size
	}
	return string(out)
}

// idPlaceholder matches a UUID or hex ID at the start of s and returns its
// placeholder and length, or "" when there is none.
func idPlaceholder(s string) (string, int) {
	end := 0
	for end < len(s) && isASCIIAlnum(s[end]) {
		end++
	}
	if end == 8 && len(s) >= 36 && (len(s) == 36 || !isASCIIAlnum(s[36])) {
		isUUID := true
		for i := 0; i < 36 && isUUID; i++ {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				isUUID = s[i] == '-'
			} else {
				isUUID = isHexDigit(s[i])
			}
		}
		if isUUID {
			return "<uuid>", 36
		}
	}
	digits, prefixed := s[:end], false
	if end > 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		digits, prefixed = s[2:end], true
	}
	hasLetter := false
	for i := 0; i < len(digits); i++ {
		if !isHexDigit(digits[i]) {
			return "", 0
		}
		hasLetter = hasLetter || digits[i] > '9'
	}
	if prefixed || (hasLetter && len(digits) >= 8) {
		return "<hex>", end
	}
	return "", 0
}

// numberLen returns the length of the number (such as 42, 1.5 or 10.0.0.1) at
// the start of s, or 0.
func numberLen(s string) int {
	n := 0
	for n < len(s) && (isDigit(s[n]) || (s[n] == '.' && n > 0 && isDigit(s[n-1]) && n+1 < len(s) && isDigit(s[n+1]))) {
		n++
	}
	return n
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func isASCIIAlnum(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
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
	costEstimated     bool
	traceHashes       compactHashSet
	sketch            latencySketch
	errGroups         map[uint64]*errorGroupAcc
	legacyErrSpans    []errorSpan
	errTypes          map[string]string // interned canonical error types
}

func (acc *columnarRollupWorkerAcc) internErrorType(raw []byte) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 {
		return "error"
	}
	if et, ok := acc.errTypes[string(b)]; ok {
		return et
	}
	et := string(b)
	acc.errTypes[et] = et
	return et
}

func (acc *columnarRollupWorkerAcc) addGroupedError(group uint64, startNs int64, et string, cTrace, cSpan *collections.ProjectedColumnSlice, r int) {
	eg := acc.errGroups[group]
	if eg == nil {
		eg = &errorGroupAcc{
			newest: errorSpan{
				startNs:   startNs,
				traceID:   strings.Clone(projectedStringAt(cTrace, r)),
				spanID:    strings.Clone(projectedStringAt(cSpan, r)),
				errorType: et,
				group:     group,
			},
			types: map[string]int{et: 1},
		}
		acc.errGroups[group] = eg
		return
	}
	eg.types[et]++
	if startNs > eg.newest.startNs {
		eg.newest.startNs = startNs
		eg.newest.traceID = strings.Clone(projectedStringAt(cTrace, r))
		eg.newest.spanID = strings.Clone(projectedStringAt(cSpan, r))
		eg.newest.errorType = et
		return
	}
	if startNs == eg.newest.startNs {
		tb := projectedBytesAt(cTrace, r)
		tc := compareBytesString(tb, eg.newest.traceID)
		if tc < 0 || (tc == 0 && compareBytesString(projectedBytesAt(cSpan, r), eg.newest.spanID) < 0) {
			eg.newest.traceID = string(tb)
			eg.newest.spanID = strings.Clone(projectedStringAt(cSpan, r))
			eg.newest.errorType = et
		}
	}
}

func compareBytesString(b []byte, s string) int {
	n := min(len(b), len(s))
	for i := 0; i < n; i++ {
		if b[i] != s[i] {
			if b[i] < s[i] {
				return -1
			}
			return 1
		}
	}
	return cmp.Compare(len(b), len(s))
}

func ensureProjectedColumn(colNames *[]string, name string) int {
	for i, existing := range *colNames {
		if existing == name {
			return i
		}
	}
	idx := len(*colNames)
	*colNames = append(*colNames, name)
	return idx
}

type columnarFilterPlan struct {
	f                  spanScanFilter
	agentSessions      []string
	agentSessionSet    map[string]struct{}
	useSessionInOnly   bool
	useAgentSessionsOr bool
	emptyMatch         bool

	idxRepo      int
	idxClient    int
	idxModel     int
	idxAgentID   int
	idxSessionID int
	idxTenantID  int

	clientBytes      []byte
	repoPred         func([]byte) bool
	clientPred       func([]byte) bool
	modelPred        func([]byte) bool
	agentPred        func([]byte) bool
	sessionPred      func([]byte) bool
	agentSessionPred func([]byte) bool
	tenantPred       func([]byte) bool

	zonePreds []collections.ColumnZonePredicate
}

func newColumnarFilterPlan(f spanScanFilter, colNames *[]string) columnarFilterPlan {
	p := columnarFilterPlan{
		f:            f,
		idxRepo:      -1,
		idxClient:    -1,
		idxModel:     -1,
		idxAgentID:   -1,
		idxSessionID: -1,
		idxTenantID:  -1,
	}
	if f.sinceNs > 0 && f.untilNs > 0 && f.sinceNs > f.untilNs {
		p.emptyMatch = true
		return p
	}
	if len(f.agentSessions) > 0 {
		p.agentSessionSet = make(map[string]struct{}, len(f.agentSessions))
		p.agentSessions = make([]string, 0, len(f.agentSessions))
		for _, sid := range f.agentSessions {
			if sid == "" {
				continue
			}
			if _, dup := p.agentSessionSet[sid]; !dup {
				p.agentSessionSet[sid] = struct{}{}
				p.agentSessions = append(p.agentSessions, sid)
			}
		}
		if f.agentID == "" && len(p.agentSessions) == 0 {
			p.emptyMatch = true
			return p
		}
	}

	p.useSessionInOnly = f.agentID == "" && len(p.agentSessions) > 0
	p.useAgentSessionsOr = f.agentID != "" && len(p.agentSessions) > 0

	if f.repo != "" || (f.scope != nil && len(f.scope.allowedRepos) > 0) {
		p.idxRepo = ensureProjectedColumn(colNames, "repo")
	}
	if f.client != "" {
		p.idxClient = ensureProjectedColumn(colNames, "client")
		p.clientBytes = []byte(f.client)
	}
	if f.model != "" {
		p.idxModel = ensureProjectedColumn(colNames, "model")
	}
	if f.agentID != "" {
		p.idxAgentID = ensureProjectedColumn(colNames, "agent_id")
	}
	if f.sessionID != "" || p.useSessionInOnly || p.useAgentSessionsOr {
		p.idxSessionID = ensureProjectedColumn(colNames, "session_id")
	}
	if f.scope != nil && f.scope.tenantID != "" {
		p.idxTenantID = ensureProjectedColumn(colNames, "tenant_id")
	}

	// Zone-map predicates on non-nullable start_ns and dictionary string columns
	// prune entire out-of-window / non-matching typed_column_part parts before
	// decoding any column payloads.
	//
	// CRITICAL soundness rule: Do NOT push lowercased f.scope.allowedRepos into
	// ColumnZoneOpIn — TreeDB's ColumnZoneOpIn is case-sensitive ASCII and would
	// falsely prune parts containing mixed-case repo values. allowedRepos is
	// evaluated via zero-alloc case-folded DictBytes dictionary masks instead.
	if f.sinceNs > 0 {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column: "start_ns",
			Op:     collections.ColumnZoneOpGte,
			IntVal: f.sinceNs,
		})
	}
	if f.untilNs > 0 {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column: "start_ns",
			Op:     collections.ColumnZoneOpLte,
			IntVal: f.untilNs,
		})
	}
	if f.repo != "" {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column:   "repo",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.repo,
		})
	}
	if f.model != "" {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column:   "model",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.model,
		})
	}
	if f.agentID != "" && !p.useAgentSessionsOr {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column:   "agent_id",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.agentID,
		})
	}
	if f.sessionID != "" {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column:   "session_id",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.sessionID,
		})
	}
	if p.useSessionInOnly && f.sessionID == "" {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column:   "session_id",
			Op:       collections.ColumnZoneOpIn,
			IsString: true,
			StrSet:   p.agentSessions,
		})
	}
	if f.scope != nil && f.scope.tenantID != "" {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column:   "tenant_id",
			Op:       collections.ColumnZoneOpEq,
			IsString: true,
			StrVal:   f.scope.tenantID,
		})
	}
	if f.scope != nil && len(f.scope.aclGroupList) > 0 {
		p.zonePreds = append(p.zonePreds, collections.ColumnZonePredicate{
			Column:          "acl_groups",
			Op:              collections.ColumnZoneOpContainsAny,
			IsString:        true,
			StrSet:          f.scope.aclGroupList,
			CaseInsensitive: true,
		})
	}

	p.repoPred = func(b []byte) bool {
		if f.repo != "" && string(b) != f.repo {
			return false
		}
		if f.scope != nil && len(f.scope.allowedRepos) > 0 {
			return matchLowerTrimmedSet(b, f.scope.allowedRepos)
		}
		return true
	}
	p.clientPred = func(b []byte) bool {
		return bytes.EqualFold(b, p.clientBytes)
	}
	p.modelPred = func(b []byte) bool {
		return string(b) == f.model
	}
	p.agentPred = func(b []byte) bool {
		return string(b) == f.agentID
	}
	p.sessionPred = func(b []byte) bool {
		return string(b) == f.sessionID
	}
	p.agentSessionPred = func(b []byte) bool {
		if len(b) == 0 {
			return false
		}
		_, ok := p.agentSessionSet[string(b)]
		return ok
	}
	p.tenantPred = func(b []byte) bool {
		return string(b) == f.scope.tenantID
	}
	return p
}

func (p *columnarFilterPlan) scanOptions(workers int, enforceRLS bool) collections.ColumnarBatchScanOptions {
	scanOpts := collections.ColumnarBatchScanOptions{
		Workers:                         workers,
		ZonePredicates:                  p.zonePreds,
		EnforceRLS:                      enforceRLS,
		EnforceStringListZonePredicates: true,
		SkipStringDictMaterialization:   true,
		PopulateDictHashes:              true,
	}
	if p.useAgentSessionsOr {
		scanOpts.PreFilterColumns = []string{"agent_id", "session_id"}
		scanOpts.PreFilter = func(_ int, batch *collections.ProjectedColumnBatch, _ []bool) (bool, error) {
			if batch == nil || batch.Rows == 0 || len(batch.Columns) < 2 {
				return false, nil
			}
			if p.f.sessionID != "" {
				sessMask, anySess := buildStringColFilterMask(&batch.Columns[1], p.sessionPred)
				if sessMask != nil && !anySess {
					return false, nil
				}
			}
			agentMask, anyAgent := buildStringColFilterMask(&batch.Columns[0], p.agentPred)
			agentSessMask, anyAgentSess := buildStringColFilterMask(&batch.Columns[1], p.agentSessionPred)
			if agentMask != nil && !anyAgent && agentSessMask != nil && !anyAgentSess {
				return false, nil
			}
			return true, nil
		}
	}
	return scanOpts
}

type columnarBatchFilterMasks struct {
	repoMask         []bool
	clientMask       []bool
	modelMask        []bool
	agentMask        []bool
	sessionMask      []bool
	agentSessionMask []bool
	tenantMask       []bool
}

func (p *columnarFilterPlan) prepareBatch(cols []collections.ProjectedColumnSlice) (columnarBatchFilterMasks, bool) {
	var m columnarBatchFilterMasks
	var anyAgentMatch, anyAgentSessionMatch bool
	if p.idxRepo >= 0 {
		var anyMatch bool
		m.repoMask, anyMatch = buildStringColFilterMask(&cols[p.idxRepo], p.repoPred)
		if m.repoMask != nil && !anyMatch {
			return m, false
		}
	}
	if p.idxClient >= 0 {
		var anyMatch bool
		m.clientMask, anyMatch = buildStringColFilterMask(&cols[p.idxClient], p.clientPred)
		if m.clientMask != nil && !anyMatch {
			return m, false
		}
	}
	if p.idxModel >= 0 {
		var anyMatch bool
		m.modelMask, anyMatch = buildStringColFilterMask(&cols[p.idxModel], p.modelPred)
		if m.modelMask != nil && !anyMatch {
			return m, false
		}
	}
	if p.idxAgentID >= 0 {
		m.agentMask, anyAgentMatch = buildStringColFilterMask(&cols[p.idxAgentID], p.agentPred)
		if !p.useAgentSessionsOr && m.agentMask != nil && !anyAgentMatch {
			return m, false
		}
	}
	if p.idxSessionID >= 0 {
		if p.f.sessionID != "" {
			var anyMatch bool
			m.sessionMask, anyMatch = buildStringColFilterMask(&cols[p.idxSessionID], p.sessionPred)
			if m.sessionMask != nil && !anyMatch {
				return m, false
			}
		}
		if p.useSessionInOnly || p.useAgentSessionsOr {
			m.agentSessionMask, anyAgentSessionMatch = buildStringColFilterMask(&cols[p.idxSessionID], p.agentSessionPred)
		}
	}
	if p.useSessionInOnly {
		if m.agentSessionMask != nil && !anyAgentSessionMatch {
			return m, false
		}
	} else if p.useAgentSessionsOr {
		if m.agentMask != nil && !anyAgentMatch && m.agentSessionMask != nil && !anyAgentSessionMatch {
			return m, false
		}
	}
	if p.idxTenantID >= 0 {
		var anyMatch bool
		m.tenantMask, anyMatch = buildStringColFilterMask(&cols[p.idxTenantID], p.tenantPred)
		if m.tenantMask != nil && !anyMatch {
			return m, false
		}
	}
	return m, true
}

func (p *columnarFilterPlan) matchRow(cols []collections.ProjectedColumnSlice, m *columnarBatchFilterMasks, r int) bool {
	if p.idxTenantID >= 0 && !matchStringColAt(&cols[p.idxTenantID], r, m.tenantMask, p.tenantPred) {
		return false
	}
	if p.idxRepo >= 0 && !matchStringColAt(&cols[p.idxRepo], r, m.repoMask, p.repoPred) {
		return false
	}
	if p.idxClient >= 0 && !matchStringColAt(&cols[p.idxClient], r, m.clientMask, p.clientPred) {
		return false
	}
	if p.idxModel >= 0 && !matchStringColAt(&cols[p.idxModel], r, m.modelMask, p.modelPred) {
		return false
	}
	if p.f.sessionID != "" && !matchStringColAt(&cols[p.idxSessionID], r, m.sessionMask, p.sessionPred) {
		return false
	}
	if p.useSessionInOnly {
		if !matchStringColAt(&cols[p.idxSessionID], r, m.agentSessionMask, p.agentSessionPred) {
			return false
		}
	} else if p.useAgentSessionsOr {
		if !matchStringColAt(&cols[p.idxAgentID], r, m.agentMask, p.agentPred) &&
			!matchStringColAt(&cols[p.idxSessionID], r, m.agentSessionMask, p.agentSessionPred) {
			return false
		}
	} else if p.idxAgentID >= 0 && !matchStringColAt(&cols[p.idxAgentID], r, m.agentMask, p.agentPred) {
		return false
	}
	return true
}

func parseHexUint64(b []byte) uint64 {
	if len(b) == 0 || len(b) > 16 {
		return 0
	}
	var v uint64
	for _, c := range b {
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			return 0
		}
		v = (v << 4) | d
	}
	return v
}

func buildErrGroupDict(col *collections.ProjectedColumnSlice) []uint64 {
	if len(col.DictCodes) == 0 {
		return nil
	}
	n := len(col.DictBytes)
	if len(col.Dict) > n {
		n = len(col.Dict)
	}
	if n == 0 {
		return []uint64{}
	}
	out := make([]uint64, n)
	for i := 0; i < n; i++ {
		if i < len(col.DictBytes) {
			out[i] = parseHexUint64(col.DictBytes[i])
		} else if i < len(col.Dict) {
			if g, err := strconv.ParseUint(col.Dict[i], 16, 64); err == nil {
				out[i] = g
			}
		}
	}
	return out
}

func projectedErrGroupAt(col *collections.ProjectedColumnSlice, row int, dictGroups []uint64) uint64 {
	if (col.Valid != nil && !col.Valid[row]) || (col.Missing != nil && col.Missing[row]) {
		return 0
	}
	if dictGroups != nil && len(col.DictCodes) > 0 {
		code := int(col.DictCodes[row])
		if code >= 0 && code < len(dictGroups) {
			return dictGroups[code]
		}
		return 0
	}
	return parseHexUint64(projectedBytesAt(col, row))
}

func columnarWorkers() int {
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		return 1
	}
	if workers > 8 {
		return 8
	}
	return workers
}

func (s *TraceStore) computeRollupsColumnar(ctx context.Context, f spanScanFilter) (TraceRollups, bool, error) {
	return s.computeRollupsColumnarWithCap(ctx, f, 0)
}

func (s *TraceStore) computeRollupsColumnarWithCap(ctx context.Context, f spanScanFilter, explicitMaxScan int) (TraceRollups, bool, error) {
	rescanned := false
	for attempt := 0; attempt < 6; attempt++ {
		res, fallback, err := s.computeRollupsColumnarOnce(ctx, f, explicitMaxScan)
		if errors.Is(err, errErrorDocMissing) {
			// The totals include a span that no longer exists. A row scan would
			// not count it, so scan again, then leave it to the row scan.
			if rescanned {
				return res, true, nil
			}
			rescanned = true
			continue
		}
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
	return TraceRollups{TopErrors: []ErrorGroup{}}, true, nil
}

func (s *TraceStore) computeRollupsColumnarOnce(ctx context.Context, f spanScanFilter, explicitMaxScan int) (TraceRollups, bool, error) {
	res := TraceRollups{TopErrors: []ErrorGroup{}}

	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return res, false, errors.New("traces: store is closed")
	}

	redact := f.scope != nil && f.scope.redactPayloads
	rlsCtx := s.rlsScopeContext(ctx, f.scope)

	// Always-projected metric columns (indices 0..12).
	colNames := make([]string, 0, 20)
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
		"cost_source",         // 12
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
		idxCostSource  = 12
	)

	// Only project error_group for unredacted callers; redacted scopes MUST
	// ignore error_group completely and group strictly by "type:" + error_type.
	idxErrGroup := -1
	if !redact {
		idxErrGroup = ensureProjectedColumn(&colNames, "error_group")
	}

	plan := newColumnarFilterPlan(f, &colNames)
	if plan.emptyMatch {
		res.ColumnarAggUsed = true
		res.DocFetches = 0
		res.ExecutionPath = ExecutionPathTypedColumnPart
		res.MetricPaths = columnarMetricPaths(0)
		return res, false, nil
	}

	workers := columnarWorkers()
	var (
		accMu     sync.Mutex
		extraAccs []*columnarRollupWorkerAcc
	)
	workerAccs := make([]*columnarRollupWorkerAcc, workers)
	newWorkerAcc := func() *columnarRollupWorkerAcc {
		return &columnarRollupWorkerAcc{
			errGroups: make(map[uint64]*errorGroupAcc, 16),
			errTypes:  make(map[string]string, 8),
		}
	}
	getWorkerAcc := func(workerID int) *columnarRollupWorkerAcc {
		if workerID >= 0 && workerID < workers {
			if acc := workerAccs[workerID]; acc != nil {
				return acc
			}
			acc := newWorkerAcc()
			workerAccs[workerID] = acc
			return acc
		}
		accMu.Lock()
		defer accMu.Unlock()
		acc := newWorkerAcc()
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

		// Precompute status == "error", error_type != "", and cost_source == "estimated" masks.
		statusErrMask, anyErrStatus := buildStringColFilterMask(&cols[idxStatus], statusErrPred)
		errTypeNonEmptyMask, anyErrType := buildStringColFilterMask(&cols[idxErrorType], nonEmptyBytesPred)
		costEstMask, anyCostEst := buildStringColFilterMask(&cols[idxCostSource], costEstPred)
		batchMayHaveErrors := anyErrStatus || anyErrType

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
		cCostSource := &cols[idxCostSource]
		var cErrGroup *collections.ProjectedColumnSlice
		if idxErrGroup >= 0 {
			cErrGroup = &cols[idxErrGroup]
		}

		var (
			errDictReady bool
			errGroupDict []uint64
		)

		batchMatched := 0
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
			if !plan.matchRow(cols, &masks, r) {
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

			acc.traceHashes.Add(projectedStringHashAt(cTrace, r))
			acc.inputTokens += projectedInt64At(cInTok, r)
			acc.outputTokens += projectedInt64At(cOutTok, r)
			acc.reasoningTokens += projectedInt64At(cReasTok, r)
			acc.cacheReadTokens += projectedInt64At(cCacheR, r)
			acc.cacheCreateTokens += projectedInt64At(cCacheC, r)
			acc.costUSD += projectedFloat64At(cCost, r)
			if !acc.costEstimated && anyCostEst && matchStringColAt(cCostSource, r, costEstMask, costEstPred) {
				acc.costEstimated = true
			}

			if dur := projectedInt64At(cDur, r); dur > 0 {
				acc.sketch.Add(dur)
			}

			if batchMayHaveErrors {
				isErrStatus := anyErrStatus && matchStringColAt(cStatus, r, statusErrMask, statusErrPred)
				hasErrType := anyErrType && matchStringColAt(cErrType, r, errTypeNonEmptyMask, nonEmptyBytesPred)
				if isErrStatus || hasErrType {
					acc.errorSpans++
					et := acc.internErrorType(projectedBytesAt(cErrType, r))
					if redact {
						group := xxh3.HashString("type:" + et)
						acc.addGroupedError(group, startNs, et, cTrace, cSpan, r)
					} else {
						if !errDictReady {
							errDictReady = true
							errGroupDict = buildErrGroupDict(cErrGroup)
						}
						if group := projectedErrGroupAt(cErrGroup, r, errGroupDict); group != 0 {
							acc.addGroupedError(group, startNs, et, cTrace, cSpan, r)
						} else {
							// Pre-B4 unbackfilled legacy span or encrypted span (ErrorGroup == "").
							acc.legacyErrSpans = append(acc.legacyErrSpans, errorSpan{
								startNs:   startNs,
								traceID:   strings.Clone(projectedStringAt(cTrace, r)),
								spanID:    strings.Clone(projectedStringAt(cSpan, r)),
								errorType: et,
							})
						}
					}
				}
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

	// Merge worker-local accumulators.
	allAccs := workerAccs
	if len(extraAccs) > 0 {
		allAccs = append(allAccs, extraAccs...)
	}
	var (
		mergedTraces   compactHashSet
		mergedSketch   latencySketch
		byGroup        map[uint64]*errorGroupAcc
		legacyErrSpans []errorSpan
	)
	for _, acc := range allAccs {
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
		res.CostEstimated = res.CostEstimated || acc.costEstimated
	}

	// Preserve explicit caller-requested MaxScanSpans > 0 truncation parity
	// with newest-first row_scan; never discard completed columnar aggregates
	// against DefaultMaxScanSpans when the caller left MaxScanSpans == 0.
	if explicitMaxScan > 0 && res.TotalSpans > explicitMaxScan {
		return res, true, nil
	}

	for _, acc := range allAccs {
		if acc == nil {
			continue
		}
		mergedTraces.Merge(&acc.traceHashes)
		mergedSketch.Merge(&acc.sketch)
		if len(acc.errGroups) > 0 {
			if byGroup == nil {
				byGroup = make(map[uint64]*errorGroupAcc, len(acc.errGroups))
			}
			for g, weg := range acc.errGroups {
				dst := byGroup[g]
				if dst == nil {
					byGroup[g] = weg
					continue
				}
				if compareErrorSpans(weg.newest, dst.newest) < 0 {
					dst.newest = weg.newest
				}
				for et, n := range weg.types {
					dst.types[et] += n
				}
			}
		}
		if len(acc.legacyErrSpans) > 0 {
			legacyErrSpans = append(legacyErrSpans, acc.legacyErrSpans...)
		}
	}

	res.TotalTraces = mergedTraces.Len()
	res.setCacheHitPct()

	res.LatencySamples = int(mergedSketch.Count())
	if res.LatencySamples > 0 {
		res.P50LatencyMs, res.P95LatencyMs = mergedSketch.Quantiles50And95()
		res.LatencyErrorPct = latencySketchMaxErrorPct
	}

	docFetches := 0
	if len(byGroup) > 0 || len(legacyErrSpans) > 0 {
		var (
			reader           *doccodec.Reader
			docs             errorDocReader
			beforeReadsFired bool
			legacySamples    map[uint64]errorSample
		)
		defer func() {
			if reader != nil {
				_ = reader.Close()
			}
		}()
		ensureReader := func() error {
			if reader != nil {
				return nil
			}
			var rErr error
			reader, rErr = doccodec.NewReader(col)
			if rErr != nil {
				return rErr
			}
			docs = errorDocReader{ctx: rlsCtx, reader: reader}
			return nil
		}

		if !redact && len(legacyErrSpans) > 0 {
			if err := ensureReader(); err != nil {
				return res, false, err
			}
			beforeReadsFired = true
			if beforeErrorDocReads != nil {
				beforeErrorDocReads()
			}
			slices.SortFunc(legacyErrSpans, compareErrorSpans)
			if byGroup == nil {
				byGroup = make(map[uint64]*errorGroupAcc, min(len(legacyErrSpans), maxDistinctErrorGroups))
			}
			legacySamples = make(map[uint64]errorSample, min(len(legacyErrSpans), maxDistinctErrorGroups))
			for _, sp := range legacyErrSpans {
				doc, found, err := docs.read(sp)
				if err != nil {
					return res, false, err
				}
				if !found {
					return res, false, errErrorDocMissing
				}
				var text errorTextKind
				sp.errorType, sp.group, text = errorGroupOf(sp.errorType, doc.message, doc.encAlg, doc.group, false)
				if text == encryptedErrorText {
					sp.encrypted = true
					sp.cipherHash = xxh3.HashString(doc.message)
				}
				dst := byGroup[sp.group]
				if dst == nil {
					dst = &errorGroupAcc{newest: sp, types: make(map[string]int, 1)}
					byGroup[sp.group] = dst
				} else if compareErrorSpans(sp, dst.newest) < 0 {
					dst.newest = sp
				}
				dst.types[sp.errorType]++
				if text == plainErrorText {
					if cur, ok := legacySamples[sp.group]; !ok || compareErrorSpans(sp, cur.span) < 0 {
						legacySamples[sp.group] = errorSample{span: sp, text: clipSampleMessage(doc.message)}
					}
				}
			}
		}

		accs := make([]*errorGroupAcc, 0, len(byGroup))
		for _, acc := range byGroup {
			accs = append(accs, acc)
		}
		slices.SortFunc(accs, func(a, b *errorGroupAcc) int {
			return compareErrorSpans(a.newest, b.newest)
		})
		other := 0
		if len(accs) > maxDistinctErrorGroups {
			for _, acc := range accs[maxDistinctErrorGroups:] {
				for _, n := range acc.types {
					other += n
				}
			}
			accs = accs[:maxDistinctErrorGroups]
		}

		res.TopErrors, err = topErrorGroups(accs, other, func(acc *errorGroupAcc) (string, string, error) {
			if redact {
				return acc.newest.traceID, "", nil
			}
			if acc.newest.encrypted {
				if err := ensureReader(); err != nil {
					return "", "", err
				}
				msg, err := docs.encryptedSample(s.opts.PayloadCipher, acc.newest)
				return acc.newest.traceID, msg, err
			}
			if sample, ok := legacySamples[acc.newest.group]; ok &&
				sample.span.startNs == acc.newest.startNs &&
				sample.span.traceID == acc.newest.traceID &&
				sample.span.spanID == acc.newest.spanID {
				return acc.newest.traceID, sample.text, nil
			}
			if acc.newest.group == xxh3.HashString("type:"+acc.newest.errorType) {
				return acc.newest.traceID, "", nil
			}
			if err := ensureReader(); err != nil {
				return "", "", err
			}
			if !beforeReadsFired {
				beforeReadsFired = true
				if beforeErrorDocReads != nil {
					beforeErrorDocReads()
				}
			}
			doc, found, err := docs.read(acc.newest)
			if err != nil {
				return "", "", err
			}
			if !found {
				return "", "", errErrorDocMissing
			}
			if doc.encAlg != "" {
				if s.opts.PayloadCipher == nil {
					return acc.newest.traceID, "", nil
				}
				dec, err := decryptSpanField(rlsCtx, s.opts.PayloadCipher, doc.tenantID, acc.newest.traceID, acc.newest.spanID, "error_message", doc.message)
				if err != nil {
					return "", "", err
				}
				return acc.newest.traceID, clipSampleMessage(dec), nil
			}
			if doc.message == "" {
				if sample, ok := legacySamples[acc.newest.group]; ok {
					return acc.newest.traceID, sample.text, nil
				}
				return acc.newest.traceID, "", nil
			}
			return acc.newest.traceID, clipSampleMessage(doc.message), nil
		})
		if err != nil {
			return res, false, err
		}
		docFetches = docs.reads
	}

	res.MetricPaths = columnarMetricPaths(docFetches)
	res.ColumnarAggUsed = true
	res.DocFetches = docFetches
	if docFetches == 0 {
		res.ExecutionPath = ExecutionPathTypedColumnPart
	} else {
		res.ExecutionPath = ExecutionPathTypedColumnPartHybrid
	}
	return res, false, nil
}

// errorDocReader reads the documents of error spans and counts the reads.
type errorDocReader struct {
	ctx    context.Context // carries the RLS principal
	reader *doccodec.Reader
	view   *collections.CollectionReadView // snapshot of the scan, or nil to read the latest state
	reads  int

	key, rawBuf, scratch []byte
}

// errorDoc holds the fields of a span document that decide its error group.
type errorDoc struct {
	message, encAlg, tenantID, group string
}

// read returns the stored error message of sp. found is false when the document
// no longer exists.
func (r *errorDocReader) read(sp errorSpan) (out errorDoc, found bool, err error) {
	if err := r.ctx.Err(); err != nil {
		return errorDoc{}, false, err
	}
	r.key = appendSpanKey(r.key[:0], sp.traceID, sp.spanID)
	r.reads++
	var doc []byte
	if r.view != nil {
		r.rawBuf, _, found, err = r.view.GetIntoWithFormat(r.key, r.rawBuf[:0])
		if err == nil && found {
			doc, err = r.reader.JSON(r.rawBuf)
		}
	} else {
		doc, r.rawBuf, found, err = r.reader.GetIntoJSONContext(r.ctx, r.key, r.rawBuf)
	}
	if err != nil || !found || len(doc) == 0 {
		return errorDoc{}, false, err
	}
	out, err = decodeErrorDoc(doc, &r.scratch)
	return out, err == nil, err
}

// encryptedSample reads the document of sp again and decrypts its message. It
// returns "" without a cipher, or when the document is gone or its message has
// changed since it was grouped.
func (r *errorDocReader) encryptedSample(cipher PayloadCipher, sp errorSpan) (string, error) {
	if cipher == nil {
		return "", nil
	}
	if beforeEncryptedSampleRead != nil {
		beforeEncryptedSampleRead()
	}
	doc, found, err := r.read(sp)
	if err != nil || !found || doc.encAlg == "" || xxh3.HashString(doc.message) != sp.cipherHash {
		return "", err
	}
	dec, err := decryptSpanField(r.ctx, cipher, doc.tenantID, sp.traceID, sp.spanID, "error_message", doc.message)
	if err != nil {
		return "", err
	}
	return clipSampleMessage(dec), nil
}

// withErrorDocReader calls fn with a reader of the latest state.
func (s *TraceStore) withErrorDocReader(ctx context.Context, scope *compiledScope, fn func(errorDocReader) (int, error)) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	col := s.spansCollection()
	if s.closed || col == nil {
		return 0, errors.New("traces: store is closed")
	}
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	return fn(errorDocReader{ctx: s.rlsScopeContext(ctx, scope), reader: reader})
}

func columnarMetricPaths(docFetches int) map[string]string {
	topErrorsPath := ExecutionPathTypedColumnPart
	if docFetches > 0 {
		topErrorsPath = ExecutionPathTypedColumnPartHybrid
	}
	return map[string]string{
		"totals_and_tokens": ExecutionPathTypedColumnPart,
		"cost_usd":          ExecutionPathTypedColumnPart,
		"cost_estimated":    ExecutionPathTypedColumnPart,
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
	grouper := errorGrouper{redact: f.scope != nil && f.scope.redactPayloads}

	grouped := false
	groupErrors := func(docs errorDocReader) (int, error) {
		grouped = true
		var err error
		res.TopErrors, err = grouper.groups(func(sp errorSpan) (string, error) {
			return docs.encryptedSample(s.opts.PayloadCipher, sp)
		})
		return docs.reads, err
	}

	_, docFetches, truncated, err := s.scanFilteredSpansWithStatsStoppable(ctx, f, func(rec *SpanRecord, _ bool) bool {
		res.TotalSpans++
		traceIDs[rec.TraceID] = struct{}{}
		res.InputTokens += rec.InputTokens
		res.OutputTokens += rec.OutputTokens
		res.ReasoningTokens += rec.ReasoningTokens
		res.CacheReadTokens += rec.CacheReadTokens
		res.CacheCreateTokens += rec.CacheCreateTokens
		res.CostUSD += rec.CostUSD
		res.CostEstimated = res.CostEstimated || rec.CostSource == costEstimated
		if res.oldestNs == 0 || rec.StartNs < res.oldestNs {
			res.oldestNs = rec.StartNs
		}
		if rec.DurationMs > 0 {
			durations = append(durations, rec.DurationMs)
		}
		if isErrorSpan(rec) {
			res.ErrorSpans++
			grouper.add(errorSpan{
				startNs:   rec.StartNs,
				traceID:   rec.TraceID,
				spanID:    rec.SpanID,
				errorType: rec.ErrorType,

				storedGroup: rec.ErrorGroup,
			}, rec.ErrorMessage, rec.PayloadEncAlg)
		}
		return true
	}, func(_ *collections.Collection, reader *doccodec.Reader, rlsCtx context.Context, view *collections.CollectionReadView, _ int) (int, bool, error) {
		reads, err := groupErrors(errorDocReader{ctx: rlsCtx, reader: reader, view: view})
		return reads, false, err
	})
	if err != nil {
		return res, err
	}
	if !grouped {
		// Scans through an equality index hold no snapshot and skip the hook above.
		reads, err := s.withErrorDocReader(ctx, f.scope, groupErrors)
		if err != nil {
			return res, err
		}
		docFetches += reads
	}

	res.TotalTraces = len(traceIDs)
	res.Truncated = truncated
	res.DocFetches = docFetches

	res.setCacheHitPct()

	res.LatencySamples = len(durations)
	if len(durations) > 0 {
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		res.P50LatencyMs = float64(percentileInt64(durations, 0.50))
		res.P95LatencyMs = float64(percentileInt64(durations, 0.95))
	}

	return res, nil
}

func decodeErrorDoc(raw []byte, scratch *[]byte) (errorDoc, error) {
	var doc errorDoc
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "error_message":
			doc.message, err = jsoncodec.String(val, dt, scratch)
		case "payload_enc_alg":
			doc.encAlg, err = jsoncodec.String(val, dt, scratch)
		case "tenant_id":
			doc.tenantID, err = jsoncodec.String(val, dt, scratch)
		case "error_group":
			doc.group, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
	return doc, err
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

func projectedBytesAt(col *collections.ProjectedColumnSlice, row int) []byte {
	if col.Valid != nil && !col.Valid[row] {
		return nil
	}
	if col.Missing != nil && col.Missing[row] {
		return nil
	}
	if len(col.DictCodes) > 0 {
		code := int(col.DictCodes[row])
		if code >= 0 && code < len(col.DictBytes) {
			return col.DictBytes[code]
		}
		if code >= 0 && code < len(col.Dict) {
			return []byte(col.Dict[code])
		}
		return nil
	}
	if row < len(col.Bytes) {
		return col.Bytes[row]
	}
	if row < len(col.Strings) {
		return []byte(col.Strings[row])
	}
	return nil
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
		if code >= 0 && code < len(col.DictHashes) {
			return col.DictHashes[code]
		}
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

func matchLowerTrimmedSet(b []byte, set map[string]struct{}) bool {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		_, ok := set[""]
		return ok
	}
	hasUpper := false
	allASCII := true
	for _, c := range b {
		if c >= 0x80 {
			allASCII = false
			break
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	if allASCII {
		if !hasUpper {
			_, ok := set[string(b)]
			return ok
		}
		var stackBuf [256]byte
		var dst []byte
		if len(b) <= len(stackBuf) {
			dst = stackBuf[:len(b)]
		} else {
			dst = make([]byte, len(b))
		}
		for i, c := range b {
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			dst[i] = c
		}
		_, ok := set[string(dst)]
		return ok
	}
	_, ok := set[strings.ToLower(string(b))]
	return ok
}

func buildStringColFilterMask(col *collections.ProjectedColumnSlice, pred func([]byte) bool) ([]bool, bool) {
	if len(col.DictCodes) == 0 {
		return nil, true
	}
	n := len(col.DictBytes)
	if len(col.Dict) > n {
		n = len(col.Dict)
	}
	if n == 0 {
		// All rows in this part have missing/empty value.
		return []bool{}, pred(nil)
	}
	mask := make([]bool, n)
	anyMatch := false
	if len(col.DictBytes) >= n {
		for i := 0; i < n; i++ {
			if pred(col.DictBytes[i]) {
				mask[i] = true
				anyMatch = true
			}
		}
	} else {
		var scratch []byte
		for i := 0; i < n; i++ {
			var b []byte
			if i < len(col.DictBytes) {
				b = col.DictBytes[i]
			} else if i < len(col.Dict) {
				scratch = append(scratch[:0], col.Dict[i]...)
				b = scratch
			}
			if pred(b) {
				mask[i] = true
				anyMatch = true
			}
		}
	}
	// If column has nulls/missing rows and empty string matches pred, batch cannot be skipped.
	if !anyMatch && (col.Valid != nil || col.Missing != nil) && pred(nil) {
		anyMatch = true
	}
	return mask, anyMatch
}

func matchStringColAt(col *collections.ProjectedColumnSlice, row int, dictMask []bool, pred func([]byte) bool) bool {
	if (col.Valid != nil && !col.Valid[row]) || (col.Missing != nil && col.Missing[row]) {
		return pred(nil)
	}
	if dictMask != nil && len(col.DictCodes) > 0 {
		code := int(col.DictCodes[row])
		if code >= 0 && code < len(dictMask) {
			return dictMask[code]
		}
		return pred(nil)
	}
	return pred(projectedBytesAt(col, row))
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
