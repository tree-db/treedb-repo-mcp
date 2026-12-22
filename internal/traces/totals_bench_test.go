package traces

import (
	"context"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// reportQuantiles times fn b.N times and reports the median and p95.
func reportQuantiles(b *testing.B, fn func()) {
	times := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		fn()
		times = append(times, time.Since(start))
	}
	b.StopTimer()
	slices.Sort(times)
	for name, p := range map[string]float64{"p50_ms": 0.50, "p95_ms": 0.95} {
		at := times[int(math.Ceil(p*float64(len(times))))-1]
		b.ReportMetric(float64(at)/float64(time.Millisecond), name)
	}
}

// BenchmarkTotalsQuery fills missing blocks first and then times each window. It
// makes 50,000 spans, or uses the store in TREEDB_TOTALS_BENCH_DIR, whose newest
// span starts at TREEDB_TOTALS_BENCH_UNTIL (RFC 3339).
func BenchmarkTotalsQuery(b *testing.B) {
	ctx := context.Background()
	dir, until := os.Getenv("TREEDB_TOTALS_BENCH_DIR"), time.Now()
	if dir != "" {
		var err error
		if until, err = time.Parse(time.RFC3339Nano, os.Getenv("TREEDB_TOTALS_BENCH_UNTIL")); err != nil {
			b.Fatal(err)
		}
	} else {
		dir = b.TempDir()
	}
	ts := openTotalsStore(b, dir, TraceStoreOptions{})
	if os.Getenv("TREEDB_TOTALS_BENCH_DIR") == "" {
		r := rand.New(rand.NewPCG(757, 2))
		for i := 0; i < 50_000; i += 1000 {
			mustWrite(b, ts, randomSpans(r, i, 1000, until, 30*24*time.Hour)...)
		}
	}
	missing, _, err := ts.missingTotals(ctx, until)
	if err != nil {
		b.Fatal(err)
	}
	start := time.Now()
	if err := ts.buildDueTotals(ctx, func() time.Time { return until }, false); err != nil {
		b.Fatal(err)
	}
	b.Logf("built %d hours in %s", len(missing), time.Since(start).Round(time.Millisecond))

	days := func(n int) int64 { return until.Add(-time.Duration(n) * 24 * time.Hour).UnixNano() }
	for _, tc := range []struct {
		name string
		q    RollupQuery
	}{
		{"30d", RollupQuery{SinceNs: days(30) / hourNs * hourNs}},
		{"30d_exact_start", RollupQuery{SinceNs: days(30) + hourNs/3}},
		{"7d", RollupQuery{SinceNs: days(7) / hourNs * hourNs}},
		{"24h", RollupQuery{SinceNs: days(1) / hourNs * hourNs}},
	} {
		tc.q.UntilNs = until.UnixNano()
		b.Run("rollups/"+tc.name, func(b *testing.B) {
			var res TraceRollups
			reportQuantiles(b, func() { res = hourlyRollups(b, ts, tc.q) })
			if !res.Complete {
				b.Fatal("not complete")
			}
			b.ReportMetric(float64(res.TotalSpans), "spans")
			b.ReportMetric(float64(res.DocFetches), "doc_fetches")
		})
	}
	b.Run("timeseries/30d_by_model", func(b *testing.B) {
		q := TimeseriesQuery{RollupQuery: RollupQuery{SinceNs: days(30) / hourNs * hourNs, UntilNs: until.UnixNano()}, Step: "day", GroupBy: "model"}
		reportQuantiles(b, func() {
			if res, err := ts.ComputeTimeseries(ctx, q); err != nil || !res.Complete {
				b.Fatalf("complete=%v err=%v", res.Complete, err)
			}
		})
	})
}

// BenchmarkTotalsWrite times one batch with text indexing on. In the late
// batches, one span of each batch is up to 72 hours old.
func BenchmarkTotalsWrite(b *testing.B) {
	for _, tc := range []struct {
		name         string
		batch        int
		totals, late bool
	}{
		{"batch1/off", 1, false, false},
		{"batch1/on", 1, true, false},
		{"batch64/off", 64, false, false},
		{"batch64/on", 64, true, false},
		{"batch64_late/off", 64, false, true},
		{"batch64_late/on", 64, true, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ts, err := OpenTraceStore(b.TempDir(), TraceStoreOptions{EnableBM25: true})
			if err != nil {
				b.Fatal(err)
			}
			defer ts.Close()
			r := rand.New(rand.NewPCG(757, 3))
			prompt := strings.Repeat("read the file and fix the failing test ", 50)
			mustWrite(b, ts, randomSpans(r, 0, 5000, time.Now(), 72*time.Hour)...)
			if tc.totals {
				buildAllTotals(b, ts)
				ts.StartTotals()
			} else {
				ts.totals.col.Store(nil)
			}
			next := 5000
			reportQuantiles(b, func() {
				spans := randomSpans(r, next, tc.batch, time.Now(), time.Second)
				if tc.late {
					spans[0] = randomSpan(r, next, time.Now(), 72*time.Hour)
				}
				for i := range spans {
					spans[i].InputText = prompt
				}
				next += tc.batch
				mustWrite(b, ts, spans...)
			})
		})
	}
}
