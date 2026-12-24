package traces

import (
	"math"
	"math/bits"
)

const (
	// latencySketchMantissaBits = 6 yields 2^6 = 64 linear sub-buckets per
	// power-of-2 octave:
	//   - exact 1 ms resolution (0% error) for durations in [1, 127] ms
	//   - <= 1/128 = 0.78125% (< 1.0%) relative error for all durations >= 128 ms
	latencySketchMantissaBits = 6
	latencySketchSubBuckets   = 1 << latencySketchMantissaBits // 64

	// latencySketchMaxExp = 35 covers durations up to 2^36 - 1 ms (~795 days,
	// well above MetadataTTL) while keeping sizeof(latencySketch) <= 8 KiB.
	latencySketchMaxExp = 35

	// Buckets 0..63 store exact integers [0..63]; octaves e=6..35 occupy 30*64
	// buckets [64..1983] for a total of 1984 buckets (7,936 bytes of uint32).
	latencySketchBuckets = (latencySketchMaxExp - latencySketchMantissaBits + 2) * latencySketchSubBuckets // 1984

	// latencySketchMaxErrorPct is the conservative upper bound (%) reported on
	// TraceRollups.LatencyErrorPct and Timeseries.LatencyErrorPct (true worst-
	// case relative error is 1/128 = 0.78125%).
	latencySketchMaxErrorPct = 1.0
)

// latencySketch is a bounded O(1)-memory log-linear histogram for millisecond
// span durations. Its fixed footprint is <= 8 KiB per worker, Add is O(1) with
// zero math.Log calls or heap allocations, and Quantile guarantees <= 1%
// relative error (exact for [1, 127] ms) across [1 ms, 795 days].
type latencySketch struct {
	counts    [latencySketchBuckets]uint32
	total     int64
	minBucket uint16
	maxBucket uint16
}

// sketchBucket maps a positive durationMs into [1, latencySketchBuckets-1]
// using integer bit operations only (zero float64 / math.Log overhead).
func sketchBucket(durationMs int64) int {
	if durationMs <= 0 {
		return 0
	}
	if durationMs < 2*latencySketchSubBuckets {
		// Exact 1 ms resolution for [1, 127].
		return int(durationMs)
	}
	u := uint64(durationMs)
	e := bits.Len64(u) - 1 // e >= 7
	if e > latencySketchMaxExp {
		return latencySketchBuckets - 1
	}
	shift := uint(e - latencySketchMantissaBits)
	sub := int((u >> shift) & (latencySketchSubBuckets - 1))
	return (e-latencySketchMantissaBits+1)*latencySketchSubBuckets + sub
}

// sketchBucketValue returns the representative midpoint (ms) of bucket b,
// guaranteeing <= 1/128 (0.78125%) relative error for every integer duration
// that maps to b (and exact integer equality for b in [1, 127]).
func sketchBucketValue(b int) float64 {
	if b <= 0 {
		return 0
	}
	if b < 2*latencySketchSubBuckets {
		return float64(b)
	}
	if b >= latencySketchBuckets {
		b = latencySketchBuckets - 1
	}
	octave := b / latencySketchSubBuckets
	sub := b & (latencySketchSubBuckets - 1)
	shift := uint(octave - 1) // >= 1
	lo := uint64(latencySketchSubBuckets+sub) << shift
	halfWidth := uint64(1) << (shift - 1)
	return float64(lo) + float64(halfWidth) - 0.5
}

// Add records a single millisecond duration sample. Non-positive durations are ignored.
func (s *latencySketch) Add(durationMs int64) {
	if durationMs <= 0 {
		return
	}
	s.addBucket(sketchBucket(durationMs))
}

func (s *latencySketch) addBucket(b int) {
	if b <= 0 {
		return
	}
	if b >= latencySketchBuckets {
		b = latencySketchBuckets - 1
	}
	ub := uint16(b)
	if s.total == 0 {
		s.minBucket = ub
		s.maxBucket = ub
	} else {
		if ub < s.minBucket {
			s.minBucket = ub
		}
		if ub > s.maxBucket {
			s.maxBucket = ub
		}
	}
	if s.counts[b] < math.MaxUint32 {
		s.counts[b]++
	}
	s.total++
}

// Count returns the total number of positive duration samples recorded.
func (s *latencySketch) Count() int64 {
	if s == nil {
		return 0
	}
	return s.total
}

// Merge folds all samples from other into s in O(active bucket span).
func (s *latencySketch) Merge(other *latencySketch) {
	if s == nil || other == nil || other.total == 0 {
		return
	}
	lo, hi := int(other.minBucket), int(other.maxBucket)
	if s.total == 0 {
		s.minBucket = other.minBucket
		s.maxBucket = other.maxBucket
		copy(s.counts[lo:hi+1], other.counts[lo:hi+1])
		s.total = other.total
		return
	}
	if other.minBucket < s.minBucket {
		s.minBucket = other.minBucket
	}
	if other.maxBucket > s.maxBucket {
		s.maxBucket = other.maxBucket
	}
	for i := lo; i <= hi; i++ {
		if c := other.counts[i]; c != 0 {
			if sum := uint64(s.counts[i]) + uint64(c); sum > math.MaxUint32 {
				s.counts[i] = math.MaxUint32
			} else {
				s.counts[i] = uint32(sum)
			}
		}
	}
	s.total += other.total
}

// Quantile returns the estimated millisecond latency at rank ceil(p * Count()).
func (s *latencySketch) Quantile(p float64) float64 {
	if s == nil || s.total == 0 {
		return 0
	}
	if p <= 0 {
		return sketchBucketValue(int(s.minBucket))
	}
	if p >= 1 {
		return sketchBucketValue(int(s.maxBucket))
	}
	rank := max(int64(1), int64(math.Ceil(p*float64(s.total))))
	for i := int(s.minBucket); i <= int(s.maxBucket); i++ {
		c := int64(s.counts[i])
		if c == 0 {
			continue
		}
		rank -= c
		if rank <= 0 {
			return sketchBucketValue(i)
		}
	}
	return sketchBucketValue(int(s.maxBucket))
}

// Quantiles50And95 returns both P50 and P95 in a single pass over active buckets.
func (s *latencySketch) Quantiles50And95() (p50, p95 float64) {
	if s == nil || s.total == 0 {
		return 0, 0
	}
	target50 := max(int64(1), int64(math.Ceil(0.50*float64(s.total))))
	target95 := max(int64(1), int64(math.Ceil(0.95*float64(s.total))))
	var seen int64
	for i := int(s.minBucket); i <= int(s.maxBucket); i++ {
		c := int64(s.counts[i])
		if c == 0 {
			continue
		}
		seen += c
		if p50 == 0 && seen >= target50 {
			p50 = sketchBucketValue(i)
		}
		if seen >= target95 {
			p95 = sketchBucketValue(i)
			return p50, p95
		}
	}
	maxVal := sketchBucketValue(int(s.maxBucket))
	if p50 == 0 {
		p50 = maxVal
	}
	return p50, maxVal
}

const compactSketchInlineCap = 8

// compactLatencySketch stores up to 8 bucket indices inline (zero heap
// allocations for empty or sparse timeseries cells) and promotes to a dense
// *latencySketch on the 9th sample so hot cells run in O(1) time.
type compactLatencySketch struct {
	inline    [compactSketchInlineCap]uint16
	inlineLen uint8
	dense     *latencySketch
}

func (c *compactLatencySketch) Add(durationMs int64) {
	if durationMs <= 0 {
		return
	}
	b := uint16(sketchBucket(durationMs))
	if c.dense != nil {
		c.dense.addBucket(int(b))
		return
	}
	if int(c.inlineLen) < compactSketchInlineCap {
		c.inline[c.inlineLen] = b
		c.inlineLen++
		return
	}
	d := &latencySketch{}
	for i := 0; i < compactSketchInlineCap; i++ {
		d.addBucket(int(c.inline[i]))
	}
	d.addBucket(int(b))
	c.dense = d
	c.inlineLen = 0
}

func (c *compactLatencySketch) Count() int64 {
	if c.dense != nil {
		return c.dense.total
	}
	return int64(c.inlineLen)
}

func (c *compactLatencySketch) Merge(other *compactLatencySketch) {
	if other == nil {
		return
	}
	if other.dense != nil {
		if c.dense == nil {
			d := &latencySketch{}
			for i := 0; i < int(c.inlineLen); i++ {
				d.addBucket(int(c.inline[i]))
			}
			c.dense = d
			c.inlineLen = 0
		}
		c.dense.Merge(other.dense)
		return
	}
	if other.inlineLen == 0 {
		return
	}
	if c.dense != nil {
		for i := 0; i < int(other.inlineLen); i++ {
			c.dense.addBucket(int(other.inline[i]))
		}
		return
	}
	if int(c.inlineLen)+int(other.inlineLen) <= compactSketchInlineCap {
		copy(c.inline[c.inlineLen:], other.inline[:other.inlineLen])
		c.inlineLen += other.inlineLen
		return
	}
	d := &latencySketch{}
	for i := 0; i < int(c.inlineLen); i++ {
		d.addBucket(int(c.inline[i]))
	}
	for i := 0; i < int(other.inlineLen); i++ {
		d.addBucket(int(other.inline[i]))
	}
	c.dense = d
	c.inlineLen = 0
}

func (c *compactLatencySketch) Quantiles50And95() (p50, p95 float64) {
	if c.dense != nil {
		return c.dense.Quantiles50And95()
	}
	n := int(c.inlineLen)
	if n == 0 {
		return 0, 0
	}
	var sorted [compactSketchInlineCap]uint16
	copy(sorted[:n], c.inline[:n])
	// Insertion sort on <= 8 uint16 values (zero allocations).
	for i := 1; i < n; i++ {
		v := sorted[i]
		j := i - 1
		for j >= 0 && sorted[j] > v {
			sorted[j+1] = sorted[j]
			j--
		}
		sorted[j+1] = v
	}
	idx50 := int(math.Ceil(0.50*float64(n))) - 1
	if idx50 < 0 {
		idx50 = 0
	}
	idx95 := int(math.Ceil(0.95*float64(n))) - 1
	if idx95 < 0 {
		idx95 = 0
	}
	if idx95 >= n {
		idx95 = n - 1
	}
	return sketchBucketValue(int(sorted[idx50])), sketchBucketValue(int(sorted[idx95]))
}

const compactHashInlineCap = 4

// compactHashSet counts distinct uint64 trace hashes with zero heap allocations
// for cells holding <= 4 distinct hashes and a GC-free open-addressed uint64
// table for larger cardinalities.
type compactHashSet struct {
	inline    [compactHashInlineCap]uint64
	inlineLen uint8
	hasZero   bool
	n         int
	table     []uint64
}

func (s *compactHashSet) Add(h uint64) {
	if s.table == nil {
		n := int(s.inlineLen)
		for i := 0; i < n; i++ {
			if s.inline[i] == h {
				return
			}
		}
		if n < compactHashInlineCap {
			s.inline[n] = h
			s.inlineLen++
			return
		}
		s.initTable(16)
		for i := 0; i < n; i++ {
			s.insertTable(s.inline[i])
		}
		s.inlineLen = 0
	}
	s.insertTable(h)
}

func (s *compactHashSet) initTable(size int) {
	capPow2 := 16
	for capPow2 < size {
		capPow2 <<= 1
	}
	s.table = make([]uint64, capPow2)
	s.n = 0
	s.hasZero = false
}

func (s *compactHashSet) insertTable(h uint64) {
	if h == 0 {
		s.hasZero = true
		return
	}
	if (s.n+1)*2 > len(s.table) {
		s.grow(len(s.table) * 2)
	}
	mask := uint64(len(s.table) - 1)
	i := h & mask
	for {
		cur := s.table[i]
		if cur == h {
			return
		}
		if cur == 0 {
			s.table[i] = h
			s.n++
			return
		}
		i = (i + 1) & mask
	}
}

func (s *compactHashSet) grow(newSize int) {
	old := s.table
	s.table = make([]uint64, newSize)
	mask := uint64(newSize - 1)
	for _, h := range old {
		if h == 0 {
			continue
		}
		i := h & mask
		for s.table[i] != 0 {
			i = (i + 1) & mask
		}
		s.table[i] = h
	}
}

func (s *compactHashSet) Len() int {
	if s.table == nil {
		return int(s.inlineLen)
	}
	if s.hasZero {
		return s.n + 1
	}
	return s.n
}

func (s *compactHashSet) Merge(other *compactHashSet) {
	if other == nil {
		return
	}
	if other.table == nil {
		for i := 0; i < int(other.inlineLen); i++ {
			s.Add(other.inline[i])
		}
		return
	}
	if s.table == nil {
		need := 2 * (int(s.inlineLen) + other.n + 1)
		s.initTable(need)
		for i := 0; i < int(s.inlineLen); i++ {
			s.insertTable(s.inline[i])
		}
		s.inlineLen = 0
	} else if (s.n+other.n+1)*2 > len(s.table) {
		capPow2 := len(s.table)
		for capPow2 < (s.n+other.n+1)*2 {
			capPow2 <<= 1
		}
		s.grow(capPow2)
	}
	if other.hasZero {
		s.hasZero = true
	}
	mask := uint64(len(s.table) - 1)
	for _, h := range other.table {
		if h == 0 {
			continue
		}
		i := h & mask
		for {
			cur := s.table[i]
			if cur == h {
				break
			}
			if cur == 0 {
				s.table[i] = h
				s.n++
				break
			}
			i = (i + 1) & mask
		}
	}
}
