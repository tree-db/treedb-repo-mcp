package traces

import (
	"cmp"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/zeebo/xxh3"
)

const (
	// totalsBlockVersion is the format of a stored block. A block with another
	// version counts as missing and is built again.
	totalsBlockVersion = 2

	hourNs = int64(time.Hour)

	// Durations are counted in buckets that grow by about 2%, so a percentile is
	// within latencyErrorPct of the exact value.
	latencyErrorPct  = 1
	histogramBuckets = 1100
	histogramGrowth  = (1 + latencyErrorPct/100.0) / (1 - latencyErrorPct/100.0)
)

var (
	errTotalsBlock     = errors.New("malformed totals")
	errTotalsVersion   = errors.New("totals of another version")
	logHistogramGrowth = math.Log(histogramGrowth)
)

func histogramBucket(durationMs int64) int {
	return min(int(math.Ceil(math.Log(float64(durationMs))/logHistogramGrowth)), histogramBuckets-1)
}

func histogramValue(bucket int) float64 {
	return 2 * math.Pow(histogramGrowth, float64(bucket)) / (histogramGrowth + 1)
}

// totalsKey is what a totals row can be filtered by. Every span has exactly one
// ACL set, so no span is counted in two rows.
type totalsKey struct {
	tenant, repo, client, model, agent string
	acl                                string // see aclSetKey
}

func compareTotalsKeys(a, b totalsKey) int {
	return cmp.Or(
		cmp.Compare(a.tenant, b.tenant), cmp.Compare(a.repo, b.repo), cmp.Compare(a.client, b.client),
		cmp.Compare(a.model, b.model), cmp.Compare(a.agent, b.agent), cmp.Compare(a.acl, b.acl),
	)
}

// aclSetKey joins the normalized, sorted, distinct groups. Each has its length in
// front, because a name can hold any byte. splitACLSet is the reverse.
func aclSetKey(groups []string) string {
	if len(groups) == 0 {
		return ""
	}
	set := make([]string, 0, len(groups))
	for _, g := range groups {
		if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
			set = append(set, g)
		}
	}
	slices.Sort(set)
	var key []byte
	for _, g := range slices.Compact(set) {
		key = append(binary.AppendUvarint(key, uint64(len(g))), g...)
	}
	return string(key)
}

func splitACLSet(key string) (groups []string, ok bool) {
	r := &totalsReader{b: []byte(key)}
	for len(r.b) > 0 {
		groups = append(groups, string(r.take(r.uint())))
	}
	return groups, !r.failed
}

// totalsSums are the values of a row that can be added up.
type totalsSums struct {
	spans, errorSpans, latencySamples                 int64
	estimated                                         int64 // spans whose cost is estimated
	input, output, reasoning, cacheRead, cacheCreated int64
	costUSD                                           float64
}

func (t *totalsSums) add(o *totalsSums) {
	t.spans += o.spans
	t.errorSpans += o.errorSpans
	t.latencySamples += o.latencySamples
	t.estimated += o.estimated
	t.input += o.input
	t.output += o.output
	t.reasoning += o.reasoning
	t.cacheRead += o.cacheRead
	t.cacheCreated += o.cacheCreated
	t.costUSD += o.costUSD
}

// counts and tokens list the integer fields in stored order.
func (t *totalsSums) counts() [4]*int64 {
	return [4]*int64{&t.spans, &t.errorSpans, &t.latencySamples, &t.estimated}
}

func (t *totalsSums) tokens() [5]*int64 {
	return [5]*int64{&t.input, &t.output, &t.reasoning, &t.cacheRead, &t.cacheCreated}
}

type totalsErrorKey struct {
	row       totalsKey
	errorType string
	group     uint64 // 0 for spans past the group limit of the hour
}

type totalsErrorCount struct {
	count, newestNs, oldestNs int64
}

type totalsBuildRow struct {
	totalsSums
	histogram map[int]int64
	traces    map[uint64]struct{}
}

// totalsBuilder collects the spans of one hour, or of a part of it.
type totalsBuilder struct {
	rows map[totalsKey]*totalsBuildRow
	errs map[totalsErrorKey]*totalsErrorCount
}

func newTotalsBuilder() *totalsBuilder {
	return &totalsBuilder{rows: make(map[totalsKey]*totalsBuildRow), errs: make(map[totalsErrorKey]*totalsErrorCount)}
}

func isErrorSpan(rec *SpanRecord) bool {
	return strings.EqualFold(rec.Status, "error") || rec.ErrorType != ""
}

func (b *totalsBuilder) add(rec *SpanRecord) {
	key := totalsKey{rec.TenantID, rec.Repo, rec.Client, rec.Model, rec.AgentID, aclSetKey(rec.ACLGroups)}
	row := b.rows[key]
	if row == nil {
		row = &totalsBuildRow{histogram: make(map[int]int64), traces: make(map[uint64]struct{})}
		b.rows[key] = row
	}
	sums := totalsSums{
		spans: 1, input: rec.InputTokens, output: rec.OutputTokens, reasoning: rec.ReasoningTokens,
		cacheRead: rec.CacheReadTokens, cacheCreated: rec.CacheCreateTokens, costUSD: rec.CostUSD,
	}
	if rec.CostSource == costEstimated {
		sums.estimated = 1
	}
	if rec.DurationMs > 0 {
		sums.latencySamples = 1
		row.histogram[histogramBucket(rec.DurationMs)]++
	}
	row.traces[xxh3.HashString(rec.TraceID)] = struct{}{}
	if isErrorSpan(rec) {
		sums.errorSpans = 1
		errorType, group, _ := errorGroupOf(rec.ErrorType, rec.ErrorMessage, rec.PayloadEncAlg, rec.ErrorGroup, false)
		b.addError(totalsErrorKey{key, errorType, group}, totalsErrorCount{1, rec.StartNs, rec.StartNs})
	}
	row.add(&sums)
}

func (b *totalsBuilder) addError(key totalsErrorKey, n totalsErrorCount) {
	cur := b.errs[key]
	if cur == nil {
		cur = &totalsErrorCount{newestNs: n.newestNs, oldestNs: n.oldestNs}
		b.errs[key] = cur
	}
	cur.count += n.count
	cur.newestNs = max(cur.newestNs, n.newestNs)
	cur.oldestNs = min(cur.oldestNs, n.oldestNs)
}

// limitGroups moves the spans of all but the maxDistinctErrorGroups newest
// groups to group 0.
func (b *totalsBuilder) limitGroups() {
	newest := make(map[uint64]int64)
	for key, n := range b.errs {
		newest[key.group] = max(newest[key.group], n.newestNs)
	}
	if len(newest) <= maxDistinctErrorGroups {
		return
	}
	groups := slices.SortedFunc(maps.Keys(newest), func(a, b uint64) int {
		return cmp.Or(cmp.Compare(newest[b], newest[a]), cmp.Compare(a, b))
	})
	for _, g := range groups[:maxDistinctErrorGroups] {
		delete(newest, g)
	}
	for key, n := range maps.Clone(b.errs) {
		if _, over := newest[key.group]; over {
			delete(b.errs, key)
			key.group = 0
			b.addError(key, *n)
		}
	}
}

// totalsStrings numbers the distinct strings of one list.
type totalsStrings struct {
	index map[string]uint64
	list  []string
}

func (d *totalsStrings) number(s string) uint64 {
	n, ok := d.index[s]
	if !ok {
		if d.index == nil {
			d.index = make(map[string]uint64)
		}
		n = uint64(len(d.list))
		d.index[s] = n
		d.list = append(d.list, s)
	}
	return n
}

// encode returns the stored form. The same spans always give the same bytes.
// docs/traces-storage.md describes the format.
func (b *totalsBuilder) encode() []byte {
	b.limitGroups()
	var lists [7]totalsStrings
	var body []byte
	keys := slices.SortedFunc(maps.Keys(b.rows), compareTotalsKeys)
	rowNumber := make(map[totalsKey]uint64, len(keys))
	for i, key := range keys {
		rowNumber[key] = uint64(i)
		row := b.rows[key]
		for j, s := range [6]string{key.tenant, key.repo, key.client, key.model, key.agent, key.acl} {
			body = binary.AppendUvarint(body, lists[j].number(s))
		}
		for _, v := range row.counts() {
			body = binary.AppendUvarint(body, uint64(*v))
		}
		for _, v := range row.tokens() {
			body = binary.AppendVarint(body, *v)
		}
		body = binary.LittleEndian.AppendUint64(body, math.Float64bits(row.costUSD))
		body = binary.AppendUvarint(body, uint64(len(row.histogram)))
		prev := 0
		for _, bucket := range slices.Sorted(maps.Keys(row.histogram)) {
			body = binary.AppendUvarint(body, uint64(bucket-prev))
			body = binary.AppendUvarint(body, uint64(row.histogram[bucket]))
			prev = bucket
		}
		body = binary.AppendUvarint(body, uint64(len(row.traces)))
		for _, hash := range slices.Sorted(maps.Keys(row.traces)) {
			body = binary.LittleEndian.AppendUint64(body, hash)
		}
	}
	body = binary.AppendUvarint(body, uint64(len(b.errs)))
	errKeys := slices.SortedFunc(maps.Keys(b.errs), func(x, y totalsErrorKey) int {
		return cmp.Or(cmp.Compare(rowNumber[x.row], rowNumber[y.row]), cmp.Compare(x.errorType, y.errorType), cmp.Compare(x.group, y.group))
	})
	for _, key := range errKeys {
		n := b.errs[key]
		body = binary.AppendUvarint(body, rowNumber[key.row])
		body = binary.AppendUvarint(body, lists[6].number(key.errorType))
		body = binary.LittleEndian.AppendUint64(body, key.group)
		body = binary.AppendUvarint(body, uint64(n.count))
		body = binary.AppendUvarint(body, uint64(n.newestNs%hourNs))
		body = binary.AppendUvarint(body, uint64(n.newestNs-n.oldestNs))
	}

	out := []byte{totalsBlockVersion}
	for i := range lists {
		out = binary.AppendUvarint(out, uint64(len(lists[i].list)))
		for _, s := range lists[i].list {
			out = binary.AppendUvarint(out, uint64(len(s)))
			out = append(out, s...)
		}
	}
	out = binary.AppendUvarint(out, uint64(len(keys)))
	return append(out, body...)
}

type totalsBucket struct {
	bucket int
	count  int64
}

type totalsRow struct {
	key       totalsKey
	aclGroups []string
	totalsSums
	histogram []totalsBucket
	traces    []byte // 8 bytes for each hash
}

type totalsError struct {
	row       *totalsRow
	errorType string
	group     uint64
	totalsErrorCount
}

// totalsBlock holds the decoded totals of the spans that start in
// [startNs, untilNs). startNs is a full hour, except in a live block.
type totalsBlock struct {
	startNs, untilNs int64
	rows             []totalsRow
	errs             []totalsError
}

// totalsReader reads a block. After a failed read it only returns zeros.
type totalsReader struct {
	b      []byte
	failed bool
}

func (r *totalsReader) fail() { r.b, r.failed = nil, true }

func (r *totalsReader) take(n int64) []byte {
	if n < 0 || n > int64(len(r.b)) {
		r.fail()
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *totalsReader) uint() int64 {
	v, n := binary.Uvarint(r.b)
	if n <= 0 || v > math.MaxInt64 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return int64(v)
}

func (r *totalsReader) int() int64 {
	v, n := binary.Varint(r.b)
	if n <= 0 {
		r.fail()
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *totalsReader) fixed64() uint64 {
	if b := r.take(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

// length reads the length of a list whose items take at least itemBytes each, so
// that a wrong length cannot make the caller allocate too much.
func (r *totalsReader) length(itemBytes int) int {
	n := r.uint()
	if n > int64(len(r.b)/itemBytes) {
		r.fail()
		return 0
	}
	return int(n)
}

func totalsItem[T any](r *totalsReader, list []T) (item T) {
	n := r.uint()
	if n >= int64(len(list)) {
		r.fail()
		return item
	}
	return list[n]
}

// decodeTotalsBlock reads the form that encode returns. The result shares raw.
func decodeTotalsBlock(raw []byte, startNs, untilNs int64) (*totalsBlock, error) {
	r := &totalsReader{b: raw}
	if v := r.take(1); r.failed || v[0] != totalsBlockVersion {
		return nil, errTotalsBlock
	}
	var lists [7][]string
	for i := range lists {
		lists[i] = make([]string, r.length(1))
		for j := range lists[i] {
			lists[i][j] = string(r.take(r.uint()))
		}
	}
	aclSets := make([][]string, len(lists[5]))
	for i, set := range lists[5] {
		var ok bool
		if aclSets[i], ok = splitACLSet(set); !ok {
			return nil, errTotalsBlock
		}
	}

	const minRowBytes = 6 + 4 + 5 + 8 + 1 + 1
	block := &totalsBlock{startNs: startNs, untilNs: untilNs, rows: make([]totalsRow, r.length(minRowBytes))}
	for i := range block.rows {
		row := &block.rows[i]
		for j, field := range [5]*string{&row.key.tenant, &row.key.repo, &row.key.client, &row.key.model, &row.key.agent} {
			*field = totalsItem(r, lists[j])
		}
		row.aclGroups = totalsItem(r, aclSets)
		for _, v := range row.counts() {
			*v = r.uint()
		}
		for _, v := range row.tokens() {
			*v = r.int()
		}
		row.costUSD = math.Float64frombits(r.fixed64())
		row.histogram = make([]totalsBucket, r.length(2))
		bucket := int64(0)
		for j := range row.histogram {
			if bucket += r.uint(); bucket < 0 || bucket >= histogramBuckets {
				return nil, errTotalsBlock
			}
			row.histogram[j] = totalsBucket{int(bucket), r.uint()}
		}
		row.traces = r.take(8 * int64(r.length(8)))
		if r.failed {
			return nil, errTotalsBlock
		}
	}
	const minErrorBytes = 1 + 1 + 8 + 1 + 1 + 1
	block.errs = make([]totalsError, r.length(minErrorBytes))
	for i := range block.errs {
		e := &block.errs[i]
		if n := r.uint(); n < int64(len(block.rows)) {
			e.row = &block.rows[n]
		} else {
			return nil, errTotalsBlock
		}
		e.errorType = totalsItem(r, lists[6])
		e.group = r.fixed64()
		e.count = r.uint()
		offset := r.uint()
		earlier := r.uint()
		if offset >= hourNs || earlier > offset {
			return nil, errTotalsBlock
		}
		e.newestNs = startNs - startNs%hourNs + offset
		e.oldestNs = e.newestNs - earlier
	}
	if r.failed || len(r.b) > 0 {
		return nil, errTotalsBlock
	}
	return block, nil
}

// matchesRow reports whether the filter and scope let the caller see a row. The
// time bounds are checked by the reader of the blocks.
func (f *spanScanFilter) matchesRow(row *totalsRow) bool {
	untimed := *f
	untimed.sinceNs, untimed.untilNs = 0, 0
	var rec SpanRecord
	row.describe(&rec)
	return untimed.matchesStructured(&rec)
}

// describe sets the fields that all spans of a row share.
func (row *totalsRow) describe(rec *SpanRecord) {
	rec.TenantID, rec.Repo, rec.Client = row.key.tenant, row.key.repo, row.key.client
	rec.Model, rec.AgentID, rec.ACLGroups = row.key.model, row.key.agent, row.aclGroups
}

// latencyHistogram counts durations by bucket.
type latencyHistogram []int64

func (h latencyHistogram) add(buckets []totalsBucket) {
	for _, b := range buckets {
		h[b.bucket] += b.count
	}
}

// percentile returns the value at rank ceil(p*samples).
func (h latencyHistogram) percentile(p float64, samples int64) float64 {
	rank := max(1, int64(math.Ceil(p*float64(samples))))
	for bucket, n := range h {
		if rank -= n; rank <= 0 && n > 0 {
			return histogramValue(bucket)
		}
	}
	return 0
}

// hashSet counts distinct trace hashes in one open-addressed table, which is
// several times faster than a map for a million of them.
type hashSet struct {
	table []uint64
	n     int
	zero  bool
}

func newHashSet(maxItems int) *hashSet {
	size := 16
	for size < 2*maxItems {
		size *= 2
	}
	return &hashSet{table: make([]uint64, size)}
}

func (s *hashSet) add(hashes []byte) {
	mask := uint64(len(s.table) - 1)
	for ; len(hashes) >= 8; hashes = hashes[8:] {
		h := binary.LittleEndian.Uint64(hashes)
		if h == 0 {
			s.zero = true
			continue
		}
		i := h & mask
		for s.table[i] != 0 && s.table[i] != h {
			i = (i + 1) & mask
		}
		if s.table[i] == 0 {
			s.table[i] = h
			s.n++
		}
	}
}

func (s *hashSet) len() int {
	if s.zero {
		return s.n + 1
	}
	return s.n
}
