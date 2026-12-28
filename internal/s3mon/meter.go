// Package s3mon provides a zero-allocation, lock-free atomic instrumentation
// wrapper around treedb.dev/objstore.Backend with capability-exact Go interface
// parity and estimated AWS S3 cost reporting.
package s3mon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"treedb.dev/objstore"
)

// Canonical operation names recorded in Snapshot.Ops.
const (
	OpPut              = "put"
	OpPutReader        = "put_reader"
	OpPutIfAbsent      = "put_if_absent"
	OpPutIfMatch       = "put_if_match"
	OpGet              = "get"
	OpGetWithETag      = "get_with_etag"
	OpGetRange         = "get_range"
	OpGetRangeVerified = "get_range_verified"
	OpStat             = "stat"
	OpList             = "list"
	OpDelete           = "delete"
)

// AWS S3 Standard (us-west-2) list pricing constants. DELETE is free.
const (
	S3StandardStorageUSDPerGiBMonth = 0.023
	S3StandardPutListUSDPer1000     = 0.005
	S3StandardGetHeadUSDPer1000     = 0.0004
	S3StandardEgressUSDPerGiB       = 0.09

	bytesPerGiB = 1024 * 1024 * 1024
)

type opID int

const (
	opPut opID = iota
	opPutReader
	opPutIfAbsent
	opPutIfMatch
	opGet
	opGetWithETag
	opGetRange
	opGetRangeVerified
	opStat
	opList
	opDelete
	opCount
)

var opNames = [opCount]string{
	opPut:              OpPut,
	opPutReader:        OpPutReader,
	opPutIfAbsent:      OpPutIfAbsent,
	opPutIfMatch:       OpPutIfMatch,
	opGet:              OpGet,
	opGetWithETag:      OpGetWithETag,
	opGetRange:         OpGetRange,
	opGetRangeVerified: OpGetRangeVerified,
	opStat:             OpStat,
	opList:             OpList,
	opDelete:           OpDelete,
}

// Meta describes non-secret identity metadata attached to a Meter.
type Meta struct {
	Provider string `json:"provider,omitempty"`
	Region   string `json:"region,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
}

// OpStats holds cumulative counters and latency histogram buckets for one
// object-store operation.
//
// Bucket boundaries:
//   - [0]: < 10ms
//   - [1]: < 50ms
//   - [2]: < 100ms
//   - [3]: < 250ms
//   - [4]: < 1s
//   - [5]: >= 1s
type OpStats struct {
	Calls          uint64    `json:"calls"`
	Errors         uint64    `json:"errors"`
	NotFound       uint64    `json:"not_found"`
	Throttled      uint64    `json:"throttled"`
	BytesIn        uint64    `json:"bytes_in"`
	BytesOut       uint64    `json:"bytes_out"`
	TotalLatencyMs uint64    `json:"total_latency_ms"`
	Buckets        [6]uint64 `json:"buckets"`
}

// CostEstimate breaks down estimated AWS S3 Standard (us-west-2) cost.
type CostEstimate struct {
	StorageMonthlyPerGB float64 `json:"storage_monthly_per_gb"`
	StorageMonthlyUSD   float64 `json:"storage_monthly_usd"`
	PutListRequestsUSD  float64 `json:"put_list_requests_usd"`
	GetHeadRequestsUSD  float64 `json:"get_head_requests_usd"`
	EgressUSD           float64 `json:"egress_usd"`
	TotalEstimatedUSD   float64 `json:"total_estimated_usd"`
}

// Snapshot is an immutable point-in-time view of a Meter's counters.
type Snapshot struct {
	Provider         string             `json:"provider,omitempty"`
	Region           string             `json:"region,omitempty"`
	Bucket           string             `json:"bucket,omitempty"`
	Prefix           string             `json:"prefix,omitempty"`
	UptimeSec        float64            `json:"uptime_sec"`
	Ops              map[string]OpStats `json:"ops"`
	TotalCalls       uint64             `json:"total_calls"`
	TotalErrors      uint64             `json:"total_errors"`
	TotalNotFound    uint64             `json:"total_not_found"`
	TotalThrottled   uint64             `json:"total_throttled"`
	TotalBytesUp     uint64             `json:"total_bytes_up"`
	TotalBytesDown   uint64             `json:"total_bytes_down"`
	EstimatedCostUSD float64            `json:"estimated_cost_usd"`
}

type opCounters struct {
	calls          atomic.Uint64
	errors         atomic.Uint64
	notFound       atomic.Uint64
	throttled      atomic.Uint64
	bytesIn        atomic.Uint64
	bytesOut       atomic.Uint64
	totalLatencyMs atomic.Uint64
	buckets        [6]atomic.Uint64
}

// Meter tracks lock-free atomic request, byte, error, throttle, and latency
// metrics for an objstore.Backend.
type Meter struct {
	meta      Meta
	startedAt time.Time
	ops       [opCount]opCounters
}

// NewMeter constructs a new Meter with the given non-secret metadata.
func NewMeter(meta Meta) *Meter {
	return &Meter{
		meta:      meta,
		startedAt: time.Now(),
	}
}

// Meta returns the immutable metadata attached to m.
func (m *Meter) Meta() Meta {
	if m == nil {
		return Meta{}
	}
	return m.meta
}

func latencyBucket(d time.Duration) int {
	switch {
	case d < 10*time.Millisecond:
		return 0
	case d < 50*time.Millisecond:
		return 1
	case d < 100*time.Millisecond:
		return 2
	case d < 250*time.Millisecond:
		return 3
	case d < time.Second:
		return 4
	default:
		return 5
	}
}

func (m *Meter) record(op opID, bytesIn, bytesOut uint64, dur time.Duration, err error) {
	if m == nil || op < 0 || op >= opCount {
		return
	}
	if dur < 0 {
		dur = 0
	}
	c := &m.ops[op]
	c.calls.Add(1)
	if bytesIn > 0 {
		c.bytesIn.Add(bytesIn)
	}
	if bytesOut > 0 {
		c.bytesOut.Add(bytesOut)
	}
	c.totalLatencyMs.Add(uint64(dur / time.Millisecond))
	c.buckets[latencyBucket(dur)].Add(1)

	if err != nil {
		if errors.Is(err, objstore.ErrNotFound) {
			c.notFound.Add(1)
		} else {
			c.errors.Add(1)
			if isThrottleError(err) {
				c.throttled.Add(1)
			}
		}
	}
}

// Snapshot returns a point-in-time Snapshot of m.
func (m *Meter) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{Ops: make(map[string]OpStats)}
	}
	uptime := time.Since(m.startedAt).Seconds()
	if uptime < 0 {
		uptime = 0
	}
	snap := Snapshot{
		Provider:  m.meta.Provider,
		Region:    m.meta.Region,
		Bucket:    m.meta.Bucket,
		Prefix:    m.meta.Prefix,
		UptimeSec: uptime,
		Ops:       make(map[string]OpStats, opCount),
	}
	for i := 0; i < int(opCount); i++ {
		c := &m.ops[i]
		st := OpStats{
			Calls:          c.calls.Load(),
			Errors:         c.errors.Load(),
			NotFound:       c.notFound.Load(),
			Throttled:      c.throttled.Load(),
			BytesIn:        c.bytesIn.Load(),
			BytesOut:       c.bytesOut.Load(),
			TotalLatencyMs: c.totalLatencyMs.Load(),
		}
		for b := range st.Buckets {
			st.Buckets[b] = c.buckets[b].Load()
		}
		snap.Ops[opNames[i]] = st
		snap.TotalCalls += st.Calls
		snap.TotalErrors += st.Errors
		snap.TotalNotFound += st.NotFound
		snap.TotalThrottled += st.Throttled
		snap.TotalBytesUp += st.BytesIn
		snap.TotalBytesDown += st.BytesOut
	}
	snap.EstimatedCostUSD = EstimateCostUSD(snap, 0).TotalEstimatedUSD
	return snap
}

func subU64(a, b uint64) uint64 {
	if a >= b {
		return a - b
	}
	return 0
}

// Delta returns the counter difference between the current snapshot and prev,
// saturating at zero if prev is ahead of the current counters.
func (m *Meter) Delta(prev Snapshot) Snapshot {
	cur := m.Snapshot()
	uptime := cur.UptimeSec - prev.UptimeSec
	if uptime < 0 {
		uptime = 0
	}
	delta := Snapshot{
		Provider:  cur.Provider,
		Region:    cur.Region,
		Bucket:    cur.Bucket,
		Prefix:    cur.Prefix,
		UptimeSec: uptime,
		Ops:       make(map[string]OpStats, opCount),
	}
	for _, name := range opNames {
		c := cur.Ops[name]
		p := prev.Ops[name]
		st := OpStats{
			Calls:          subU64(c.Calls, p.Calls),
			Errors:         subU64(c.Errors, p.Errors),
			NotFound:       subU64(c.NotFound, p.NotFound),
			Throttled:      subU64(c.Throttled, p.Throttled),
			BytesIn:        subU64(c.BytesIn, p.BytesIn),
			BytesOut:       subU64(c.BytesOut, p.BytesOut),
			TotalLatencyMs: subU64(c.TotalLatencyMs, p.TotalLatencyMs),
		}
		for b := range st.Buckets {
			st.Buckets[b] = subU64(c.Buckets[b], p.Buckets[b])
		}
		delta.Ops[name] = st
		delta.TotalCalls += st.Calls
		delta.TotalErrors += st.Errors
		delta.TotalNotFound += st.NotFound
		delta.TotalThrottled += st.Throttled
		delta.TotalBytesUp += st.BytesIn
		delta.TotalBytesDown += st.BytesOut
	}
	delta.EstimatedCostUSD = EstimateCostUSD(delta, 0).TotalEstimatedUSD
	return delta
}

// EstimateCostUSD computes estimated AWS S3 Standard (us-west-2) cost for the
// request/egress volume in snap and the given storedBytes.
func EstimateCostUSD(snap Snapshot, storedBytes int64) CostEstimate {
	var storageUSD float64
	if storedBytes > 0 {
		storageUSD = (float64(storedBytes) / bytesPerGiB) * S3StandardStorageUSDPerGiBMonth
	}

	var putListCalls uint64
	var getHeadCalls uint64
	for op, st := range snap.Ops {
		switch op {
		case OpPut, OpPutReader, OpPutIfAbsent, OpPutIfMatch, OpList:
			putListCalls += st.Calls
		case OpGet, OpGetWithETag, OpGetRange, OpGetRangeVerified, OpStat:
			getHeadCalls += st.Calls
		case OpDelete:
			// DELETE requests are free on S3.
		}
	}

	putListUSD := (float64(putListCalls) / 1000.0) * S3StandardPutListUSDPer1000
	getHeadUSD := (float64(getHeadCalls) / 1000.0) * S3StandardGetHeadUSDPer1000
	egressUSD := (float64(snap.TotalBytesDown) / bytesPerGiB) * S3StandardEgressUSDPerGiB

	return CostEstimate{
		StorageMonthlyPerGB: S3StandardStorageUSDPerGiBMonth,
		StorageMonthlyUSD:   storageUSD,
		PutListRequestsUSD:  putListUSD,
		GetHeadRequestsUSD:  getHeadUSD,
		EgressUSD:           egressUSD,
		TotalEstimatedUSD:   storageUSD + putListUSD + getHeadUSD + egressUSD,
	}
}

func isThrottleError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return containsStatusCode(lower, "429") ||
		containsStatusCode(lower, "503") ||
		strings.Contains(lower, "slowdown") ||
		strings.Contains(lower, "slow down") ||
		strings.Contains(lower, "throttl") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "service unavailable")
}

func containsStatusCode(s, code string) bool {
	start := 0
	for {
		idx := strings.Index(s[start:], code)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(code)
		leftOK := pos == 0 || !isASCIIDigit(s[pos-1])
		rightOK := end == len(s) || !isASCIIDigit(s[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// MeteredBackend wraps only the 4 base objstore.Backend methods (Put, Get,
// GetRange, Stat) plus Unwrap, Snapshot, and Delta. Call WrapBackend so the
// returned objstore.Backend statically matches the exact optional-interface
// subset implemented by inner.
type MeteredBackend struct {
	inner objstore.Backend
	meter *Meter
}

// Unwrap returns the wrapped inner objstore.Backend.
func (b *MeteredBackend) Unwrap() objstore.Backend {
	if b == nil {
		return nil
	}
	return b.inner
}

// Snapshot returns a point-in-time Snapshot of the meter counters.
func (b *MeteredBackend) Snapshot() Snapshot {
	if b == nil {
		return Snapshot{Ops: make(map[string]OpStats)}
	}
	return b.meter.Snapshot()
}

// Delta returns the counter difference since prev.
func (b *MeteredBackend) Delta(prev Snapshot) Snapshot {
	if b == nil {
		return Snapshot{Ops: make(map[string]OpStats)}
	}
	return b.meter.Delta(prev)
}

// Put delegates to inner.Put and records latency, bytes uploaded, and outcome.
func (b *MeteredBackend) Put(ctx context.Context, key string, data []byte, contentType string) error {
	start := time.Now()
	err := b.inner.Put(ctx, key, data, contentType)
	var bytesIn uint64
	if err == nil {
		bytesIn = uint64(len(data))
	}
	b.meter.record(opPut, bytesIn, 0, time.Since(start), err)
	return err
}

// Get delegates to inner.Get and records latency, bytes downloaded, and outcome.
func (b *MeteredBackend) Get(ctx context.Context, key string) ([]byte, error) {
	start := time.Now()
	data, err := b.inner.Get(ctx, key)
	b.meter.record(opGet, 0, uint64(len(data)), time.Since(start), err)
	return data, err
}

// GetRange delegates to inner.GetRange and records latency, bytes downloaded, and outcome.
func (b *MeteredBackend) GetRange(ctx context.Context, key string, offset, length int64) ([]byte, error) {
	start := time.Now()
	data, err := b.inner.GetRange(ctx, key, offset, length)
	b.meter.record(opGetRange, 0, uint64(len(data)), time.Since(start), err)
	return data, err
}

// Stat delegates to inner.Stat and records latency and outcome.
func (b *MeteredBackend) Stat(ctx context.Context, key string) (objstore.ObjectMeta, error) {
	start := time.Now()
	meta, err := b.inner.Stat(ctx, key)
	b.meter.record(opStat, 0, 0, time.Since(start), err)
	return meta, err
}

type capVerifiedRange struct {
	vr      objstore.VerifiedRangeBackend
	vrMeter *Meter
}

func (c capVerifiedRange) GetRangeVerified(ctx context.Context, key string, offset, length, expectedSize int64, expectedETag string) (objstore.RangeResponse, error) {
	start := time.Now()
	rr, err := c.vr.GetRangeVerified(ctx, key, offset, length, expectedSize, expectedETag)
	c.vrMeter.record(opGetRangeVerified, 0, uint64(len(rr.Data)), time.Since(start), err)
	return rr, err
}

type capGetWithETag struct {
	gwe      objstore.GetWithETagBackend
	gweMeter *Meter
}

func (c capGetWithETag) GetWithETag(ctx context.Context, key string) ([]byte, string, error) {
	start := time.Now()
	data, etag, err := c.gwe.GetWithETag(ctx, key)
	c.gweMeter.record(opGetWithETag, 0, uint64(len(data)), time.Since(start), err)
	return data, etag, err
}

type capList struct {
	lst      objstore.ListBackend
	lstMeter *Meter
}

func (c capList) List(ctx context.Context, prefix, cursor string, maxKeys int) (objstore.ListPage, error) {
	start := time.Now()
	page, err := c.lst.List(ctx, prefix, cursor, maxKeys)
	c.lstMeter.record(opList, 0, 0, time.Since(start), err)
	return page, err
}

type capDelete struct {
	del      objstore.DeleteBackend
	delMeter *Meter
}

func (c capDelete) Delete(ctx context.Context, key string) error {
	start := time.Now()
	err := c.del.Delete(ctx, key)
	c.delMeter.record(opDelete, 0, 0, time.Since(start), err)
	return err
}

type capConditional struct {
	cond      objstore.ConditionalBackend
	condMeter *Meter
}

func (c capConditional) PutIfAbsent(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	start := time.Now()
	etag, err := c.cond.PutIfAbsent(ctx, key, data, contentType)
	var bytesIn uint64
	if err == nil {
		bytesIn = uint64(len(data))
	}
	c.condMeter.record(opPutIfAbsent, bytesIn, 0, time.Since(start), err)
	return etag, err
}

func (c capConditional) PutIfMatch(ctx context.Context, key string, data []byte, contentType, expectedETag string) (string, error) {
	start := time.Now()
	etag, err := c.cond.PutIfMatch(ctx, key, data, contentType, expectedETag)
	var bytesIn uint64
	if err == nil {
		bytesIn = uint64(len(data))
	}
	c.condMeter.record(opPutIfMatch, bytesIn, 0, time.Since(start), err)
	return etag, err
}

type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	if n > 0 {
		cr.n.Add(int64(n))
	}
	return n, err
}

type capStreamingPut struct {
	sp      objstore.StreamingPutBackend
	spMeter *Meter
}

func (c capStreamingPut) PutReader(ctx context.Context, key string, r io.Reader, size int64, contentType string) (string, error) {
	start := time.Now()
	var (
		etag string
		err  error
		cr   *countingReader
	)
	if r != nil {
		cr = &countingReader{r: r}
		etag, err = c.sp.PutReader(ctx, key, cr, size, contentType)
	} else {
		etag, err = c.sp.PutReader(ctx, key, nil, size, contentType)
	}
	var bytesIn uint64
	if cr != nil {
		if n := cr.n.Load(); n > 0 {
			bytesIn = uint64(n)
		}
	}
	c.spMeter.record(opPutReader, bytesIn, 0, time.Since(start), err)
	return etag, err
}

type fullMeteredBackend struct {
	*MeteredBackend
	capVerifiedRange
	capGetWithETag
	capList
	capDelete
	capConditional
	capStreamingPut
}

var (
	_ objstore.Backend              = (*MeteredBackend)(nil)
	_ objstore.Backend              = (*fullMeteredBackend)(nil)
	_ objstore.VerifiedRangeBackend = (*fullMeteredBackend)(nil)
	_ objstore.GetWithETagBackend   = (*fullMeteredBackend)(nil)
	_ objstore.ListBackend          = (*fullMeteredBackend)(nil)
	_ objstore.DeleteBackend        = (*fullMeteredBackend)(nil)
	_ objstore.ConditionalBackend   = (*fullMeteredBackend)(nil)
	_ objstore.StreamingPutBackend  = (*fullMeteredBackend)(nil)
)

const (
	bitVerifiedRange = 1 << iota
	bitGetWithETag
	bitList
	bitDelete
	bitConditional
	bitStreamingPut
	bitAllCaps = bitVerifiedRange | bitGetWithETag | bitList | bitDelete | bitConditional | bitStreamingPut
)

// Static adapter structs for every non-empty, non-full subset (1..62) of the
// 6 optional objstore interfaces so type assertions match inner verbatim.
type (
	wrap01 struct {
		*MeteredBackend
		capVerifiedRange
	}
	wrap02 struct {
		*MeteredBackend
		capGetWithETag
	}
	wrap03 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
	}
	wrap04 struct {
		*MeteredBackend
		capList
	}
	wrap05 struct {
		*MeteredBackend
		capVerifiedRange
		capList
	}
	wrap06 struct {
		*MeteredBackend
		capGetWithETag
		capList
	}
	wrap07 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capList
	}
	wrap08 struct {
		*MeteredBackend
		capDelete
	}
	wrap09 struct {
		*MeteredBackend
		capVerifiedRange
		capDelete
	}
	wrap10 struct {
		*MeteredBackend
		capGetWithETag
		capDelete
	}
	wrap11 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capDelete
	}
	wrap12 struct {
		*MeteredBackend
		capList
		capDelete
	}
	wrap13 struct {
		*MeteredBackend
		capVerifiedRange
		capList
		capDelete
	}
	wrap14 struct {
		*MeteredBackend
		capGetWithETag
		capList
		capDelete
	}
	wrap15 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capList
		capDelete
	}
	wrap16 struct {
		*MeteredBackend
		capConditional
	}
	wrap17 struct {
		*MeteredBackend
		capVerifiedRange
		capConditional
	}
	wrap18 struct {
		*MeteredBackend
		capGetWithETag
		capConditional
	}
	wrap19 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capConditional
	}
	wrap20 struct {
		*MeteredBackend
		capList
		capConditional
	}
	wrap21 struct {
		*MeteredBackend
		capVerifiedRange
		capList
		capConditional
	}
	wrap22 struct {
		*MeteredBackend
		capGetWithETag
		capList
		capConditional
	}
	wrap23 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capList
		capConditional
	}
	wrap24 struct {
		*MeteredBackend
		capDelete
		capConditional
	}
	wrap25 struct {
		*MeteredBackend
		capVerifiedRange
		capDelete
		capConditional
	}
	wrap26 struct {
		*MeteredBackend
		capGetWithETag
		capDelete
		capConditional
	}
	wrap27 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capDelete
		capConditional
	}
	wrap28 struct {
		*MeteredBackend
		capList
		capDelete
		capConditional
	}
	wrap29 struct {
		*MeteredBackend
		capVerifiedRange
		capList
		capDelete
		capConditional
	}
	wrap30 struct {
		*MeteredBackend
		capGetWithETag
		capList
		capDelete
		capConditional
	}
	wrap31 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capList
		capDelete
		capConditional
	}
	wrap32 struct {
		*MeteredBackend
		capStreamingPut
	}
	wrap33 struct {
		*MeteredBackend
		capVerifiedRange
		capStreamingPut
	}
	wrap34 struct {
		*MeteredBackend
		capGetWithETag
		capStreamingPut
	}
	wrap35 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capStreamingPut
	}
	wrap36 struct {
		*MeteredBackend
		capList
		capStreamingPut
	}
	wrap37 struct {
		*MeteredBackend
		capVerifiedRange
		capList
		capStreamingPut
	}
	wrap38 struct {
		*MeteredBackend
		capGetWithETag
		capList
		capStreamingPut
	}
	wrap39 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capList
		capStreamingPut
	}
	wrap40 struct {
		*MeteredBackend
		capDelete
		capStreamingPut
	}
	wrap41 struct {
		*MeteredBackend
		capVerifiedRange
		capDelete
		capStreamingPut
	}
	wrap42 struct {
		*MeteredBackend
		capGetWithETag
		capDelete
		capStreamingPut
	}
	wrap43 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capDelete
		capStreamingPut
	}
	wrap44 struct {
		*MeteredBackend
		capList
		capDelete
		capStreamingPut
	}
	wrap45 struct {
		*MeteredBackend
		capVerifiedRange
		capList
		capDelete
		capStreamingPut
	}
	wrap46 struct {
		*MeteredBackend
		capGetWithETag
		capList
		capDelete
		capStreamingPut
	}
	wrap47 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capList
		capDelete
		capStreamingPut
	}
	wrap48 struct {
		*MeteredBackend
		capConditional
		capStreamingPut
	}
	wrap49 struct {
		*MeteredBackend
		capVerifiedRange
		capConditional
		capStreamingPut
	}
	wrap50 struct {
		*MeteredBackend
		capGetWithETag
		capConditional
		capStreamingPut
	}
	wrap51 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capConditional
		capStreamingPut
	}
	wrap52 struct {
		*MeteredBackend
		capList
		capConditional
		capStreamingPut
	}
	wrap53 struct {
		*MeteredBackend
		capVerifiedRange
		capList
		capConditional
		capStreamingPut
	}
	wrap54 struct {
		*MeteredBackend
		capGetWithETag
		capList
		capConditional
		capStreamingPut
	}
	wrap55 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capList
		capConditional
		capStreamingPut
	}
	wrap56 struct {
		*MeteredBackend
		capDelete
		capConditional
		capStreamingPut
	}
	wrap57 struct {
		*MeteredBackend
		capVerifiedRange
		capDelete
		capConditional
		capStreamingPut
	}
	wrap58 struct {
		*MeteredBackend
		capGetWithETag
		capDelete
		capConditional
		capStreamingPut
	}
	wrap59 struct {
		*MeteredBackend
		capVerifiedRange
		capGetWithETag
		capDelete
		capConditional
		capStreamingPut
	}
	wrap60 struct {
		*MeteredBackend
		capList
		capDelete
		capConditional
		capStreamingPut
	}
	wrap61 struct {
		*MeteredBackend
		capVerifiedRange
		capList
		capDelete
		capConditional
		capStreamingPut
	}
	wrap62 struct {
		*MeteredBackend
		capGetWithETag
		capList
		capDelete
		capConditional
		capStreamingPut
	}
)

// WrapBackend wraps inner with lock-free metering and returns an
// objstore.Backend whose static type implements the exact subset of optional
// interfaces (VerifiedRangeBackend, GetWithETagBackend, ListBackend,
// DeleteBackend, ConditionalBackend, StreamingPutBackend) implemented by inner.
func WrapBackend(inner objstore.Backend, meta Meta) (objstore.Backend, *MeteredBackend) {
	if inner == nil {
		return nil, nil
	}
	meter := NewMeter(meta)
	base := &MeteredBackend{
		inner: inner,
		meter: meter,
	}

	var (
		mask int
		vr   capVerifiedRange
		gwe  capGetWithETag
		lst  capList
		del  capDelete
		cond capConditional
		sp   capStreamingPut
	)
	if v, ok := inner.(objstore.VerifiedRangeBackend); ok {
		mask |= bitVerifiedRange
		vr = capVerifiedRange{vr: v, vrMeter: meter}
	}
	if v, ok := inner.(objstore.GetWithETagBackend); ok {
		mask |= bitGetWithETag
		gwe = capGetWithETag{gwe: v, gweMeter: meter}
	}
	if v, ok := inner.(objstore.ListBackend); ok {
		mask |= bitList
		lst = capList{lst: v, lstMeter: meter}
	}
	if v, ok := inner.(objstore.DeleteBackend); ok {
		mask |= bitDelete
		del = capDelete{del: v, delMeter: meter}
	}
	if v, ok := inner.(objstore.ConditionalBackend); ok {
		mask |= bitConditional
		cond = capConditional{cond: v, condMeter: meter}
	}
	if v, ok := inner.(objstore.StreamingPutBackend); ok {
		mask |= bitStreamingPut
		sp = capStreamingPut{sp: v, spMeter: meter}
	}

	switch mask {
	case 0:
		return base, base
	case bitAllCaps:
		return &fullMeteredBackend{base, vr, gwe, lst, del, cond, sp}, base
	case 1:
		return &wrap01{base, vr}, base
	case 2:
		return &wrap02{base, gwe}, base
	case 3:
		return &wrap03{base, vr, gwe}, base
	case 4:
		return &wrap04{base, lst}, base
	case 5:
		return &wrap05{base, vr, lst}, base
	case 6:
		return &wrap06{base, gwe, lst}, base
	case 7:
		return &wrap07{base, vr, gwe, lst}, base
	case 8:
		return &wrap08{base, del}, base
	case 9:
		return &wrap09{base, vr, del}, base
	case 10:
		return &wrap10{base, gwe, del}, base
	case 11:
		return &wrap11{base, vr, gwe, del}, base
	case 12:
		return &wrap12{base, lst, del}, base
	case 13:
		return &wrap13{base, vr, lst, del}, base
	case 14:
		return &wrap14{base, gwe, lst, del}, base
	case 15:
		return &wrap15{base, vr, gwe, lst, del}, base
	case 16:
		return &wrap16{base, cond}, base
	case 17:
		return &wrap17{base, vr, cond}, base
	case 18:
		return &wrap18{base, gwe, cond}, base
	case 19:
		return &wrap19{base, vr, gwe, cond}, base
	case 20:
		return &wrap20{base, lst, cond}, base
	case 21:
		return &wrap21{base, vr, lst, cond}, base
	case 22:
		return &wrap22{base, gwe, lst, cond}, base
	case 23:
		return &wrap23{base, vr, gwe, lst, cond}, base
	case 24:
		return &wrap24{base, del, cond}, base
	case 25:
		return &wrap25{base, vr, del, cond}, base
	case 26:
		return &wrap26{base, gwe, del, cond}, base
	case 27:
		return &wrap27{base, vr, gwe, del, cond}, base
	case 28:
		return &wrap28{base, lst, del, cond}, base
	case 29:
		return &wrap29{base, vr, lst, del, cond}, base
	case 30:
		return &wrap30{base, gwe, lst, del, cond}, base
	case 31:
		return &wrap31{base, vr, gwe, lst, del, cond}, base
	case 32:
		return &wrap32{base, sp}, base
	case 33:
		return &wrap33{base, vr, sp}, base
	case 34:
		return &wrap34{base, gwe, sp}, base
	case 35:
		return &wrap35{base, vr, gwe, sp}, base
	case 36:
		return &wrap36{base, lst, sp}, base
	case 37:
		return &wrap37{base, vr, lst, sp}, base
	case 38:
		return &wrap38{base, gwe, lst, sp}, base
	case 39:
		return &wrap39{base, vr, gwe, lst, sp}, base
	case 40:
		return &wrap40{base, del, sp}, base
	case 41:
		return &wrap41{base, vr, del, sp}, base
	case 42:
		return &wrap42{base, gwe, del, sp}, base
	case 43:
		return &wrap43{base, vr, gwe, del, sp}, base
	case 44:
		return &wrap44{base, lst, del, sp}, base
	case 45:
		return &wrap45{base, vr, lst, del, sp}, base
	case 46:
		return &wrap46{base, gwe, lst, del, sp}, base
	case 47:
		return &wrap47{base, vr, gwe, lst, del, sp}, base
	case 48:
		return &wrap48{base, cond, sp}, base
	case 49:
		return &wrap49{base, vr, cond, sp}, base
	case 50:
		return &wrap50{base, gwe, cond, sp}, base
	case 51:
		return &wrap51{base, vr, gwe, cond, sp}, base
	case 52:
		return &wrap52{base, lst, cond, sp}, base
	case 53:
		return &wrap53{base, vr, lst, cond, sp}, base
	case 54:
		return &wrap54{base, gwe, lst, cond, sp}, base
	case 55:
		return &wrap55{base, vr, gwe, lst, cond, sp}, base
	case 56:
		return &wrap56{base, del, cond, sp}, base
	case 57:
		return &wrap57{base, vr, del, cond, sp}, base
	case 58:
		return &wrap58{base, gwe, del, cond, sp}, base
	case 59:
		return &wrap59{base, vr, gwe, del, cond, sp}, base
	case 60:
		return &wrap60{base, lst, del, cond, sp}, base
	case 61:
		return &wrap61{base, vr, lst, del, cond, sp}, base
	case 62:
		return &wrap62{base, gwe, lst, del, cond, sp}, base
	default:
		return base, base
	}
}

// ProviderOptions configures NewProviderMeteredBackend across supported
// S3-compatible object storage providers.
type ProviderOptions struct {
	Provider        string
	Bucket          string
	Region          string
	EndpointURL     string
	AccountID       string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	UsePathStyle    bool
	Prefix          string
	HTTPClient      *http.Client
}

// NewProviderMeteredBackend constructs the requested S3-compatible objstore
// backend and wraps it with a capability-exact MeteredBackend.
func NewProviderMeteredBackend(opts ProviderOptions) (objstore.Backend, *MeteredBackend, error) {
	provider := strings.ToLower(strings.TrimSpace(opts.Provider))
	bucket := strings.TrimSpace(opts.Bucket)
	region := strings.TrimSpace(opts.Region)
	endpoint := strings.TrimSpace(opts.EndpointURL)
	accountID := strings.TrimSpace(opts.AccountID)
	accessKey := strings.TrimSpace(opts.AccessKeyID)
	secretKey := strings.TrimSpace(opts.SecretAccessKey)
	sessionToken := strings.TrimSpace(opts.SessionToken)
	prefix := strings.TrimSpace(opts.Prefix)

	var (
		inner objstore.Backend
		err   error
	)

	switch provider {
	case "s3":
		var popts []objstore.ProviderOption
		if endpoint != "" {
			popts = append(popts, objstore.WithEndpointURL(endpoint))
		}
		popts = append(popts, objstore.WithUsePathStyle(opts.UsePathStyle))
		if sessionToken != "" {
			popts = append(popts, objstore.WithSessionToken(sessionToken))
		}
		if opts.HTTPClient != nil {
			popts = append(popts, objstore.WithHTTPClient(opts.HTTPClient))
		}
		inner, err = objstore.NewS3Backend(region, bucket, accessKey, secretKey, popts...)

	case "r2":
		if region == "" {
			region = "auto"
		}
		if endpoint == "" {
			var popts []objstore.ProviderOption
			if opts.UsePathStyle {
				popts = append(popts, objstore.WithUsePathStyle(true))
			}
			if region != "" {
				popts = append(popts, objstore.WithRegion(region))
			}
			if sessionToken != "" {
				popts = append(popts, objstore.WithSessionToken(sessionToken))
			}
			if opts.HTTPClient != nil {
				popts = append(popts, objstore.WithHTTPClient(opts.HTTPClient))
			}
			inner, err = objstore.NewR2Backend(accountID, bucket, accessKey, secretKey, popts...)
		} else {
			inner, err = objstore.NewS3CompatBackend(objstore.S3CompatConfig{
				EndpointURL:     endpoint,
				Bucket:          bucket,
				Region:          region,
				AccessKeyID:     accessKey,
				SecretAccessKey: secretKey,
				SessionToken:    sessionToken,
				UsePathStyle:    opts.UsePathStyle,
				HTTPClient:      opts.HTTPClient,
			})
		}

	case "minio", "gcs", "custom":
		if provider == "gcs" {
			if endpoint == "" {
				endpoint = "https://storage.googleapis.com"
			}
			if region == "" {
				region = "auto"
			}
		}
		inner, err = objstore.NewS3CompatBackend(objstore.S3CompatConfig{
			EndpointURL:     endpoint,
			Bucket:          bucket,
			Region:          region,
			AccessKeyID:     accessKey,
			SecretAccessKey: secretKey,
			SessionToken:    sessionToken,
			UsePathStyle:    opts.UsePathStyle,
			HTTPClient:      opts.HTTPClient,
		})

	default:
		return nil, nil, fmt.Errorf("s3mon: unsupported objstore provider %q (want s3, r2, minio, gcs, or custom)", opts.Provider)
	}

	if err != nil {
		return nil, nil, err
	}
	meta := Meta{
		Provider: provider,
		Region:   region,
		Bucket:   bucket,
		Prefix:   prefix,
	}
	wrapped, mb := WrapBackend(inner, meta)
	return wrapped, mb, nil
}
