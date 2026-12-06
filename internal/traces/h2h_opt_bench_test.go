package traces

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// BenchmarkTracesH2H100kOptimizations measures the 4-axis impact of:
//  1. Bounded BM25 auto-flush (DefaultBM25AutoFlushBytes = 8 MiB) on 100k-span streaming ingest
//  2. CompactColumnParts (MergeInsertOnlyParts) on 7d/30d columnar rollups
//  3. Selectivity-aware adaptive rollup routing (0.1%/1% -> row_scan, 10%/50% -> typed_column_part)
func BenchmarkTracesH2H100kOptimizations(b *testing.B) {
	ctx := context.Background()
	const (
		totalSpans = 100_000
		batchSize  = 500
	)
	base := time.Now().UTC()
	payloadPad := strings.Repeat("telemetry span payload token analysis ", 40)

	makeBatch := func(startIdx, n int) []SpanRecord {
		out := make([]SpanRecord, n)
		for i := 0; i < n; i++ {
			idx := startIdx + i
			tenant := fmt.Sprintf("tenant-%02d", idx%10)
			if idx < 100 {
				tenant = "tenant-tiny" // 0.1% selectivity (100 / 100k)
			}
			age := time.Duration(idx%720) * time.Hour // spread evenly over 30d
			status := "ok"
			errType := ""
			errMsg := ""
			if idx%20 == 0 {
				status = "error"
				errType = "rate_limit_exceeded"
				errMsg = "upstream rate_limit_exceeded retry after 1s"
			}
			out[i] = SpanRecord{
				TraceID:      fmt.Sprintf("tr-%05d", idx/50),
				SpanID:       fmt.Sprintf("sp-%06d", idx),
				TenantID:     tenant,
				AgentID:      fmt.Sprintf("agent-%02d", idx%20),
				Repo:         fmt.Sprintf("org/repo-%d", idx%5),
				Client:       "claude-code",
				Model:        "claude-sonnet-4-6",
				OpName:       "chat",
				Status:       status,
				ErrorType:    errType,
				ErrorMessage: errMsg,
				StartNs:      base.Add(-age).UnixNano(),
				DurationMs:   int64(25 + (idx % 400)),
				InputTokens:  500,
				OutputTokens: 150,
				CostUSD:      0.004,
				InputText:    fmt.Sprintf("prompt #%d %s", idx, payloadPad),
				OutputText:   fmt.Sprintf("answer #%d ok", idx),
			}
		}
		return out
	}

	b.Run("bm25_100k_ingest_bounded_autoflush", func(b *testing.B) {
		dir := b.TempDir()
		ts, err := OpenTraceStore(dir, TraceStoreOptions{EnableBM25: true})
		if err != nil {
			b.Fatalf("OpenTraceStore: %v", err)
		}
		defer ts.Close()

		var peakHeapMiB float64
		start := time.Now()
		for off := 0; off < totalSpans; off += batchSize {
			batch := makeBatch(off, batchSize)
			if _, err := ts.WriteSpans(ctx, batch); err != nil {
				b.Fatalf("WriteSpans(%d): %v", off, err)
			}
			if (off/batchSize)%20 == 0 {
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if mib := float64(ms.HeapAlloc) / (1024 * 1024); mib > peakHeapMiB {
					peakHeapMiB = mib
				}
			}
		}
		if err := ts.SyncDurable(); err != nil {
			b.Fatalf("SyncDurable: %v", err)
		}
		dur := time.Since(start)
		b.ReportMetric(float64(totalSpans)/dur.Seconds(), "spans/s")
		b.ReportMetric(peakHeapMiB, "peak_heap_MiB")
		b.Logf("100k BM25 bounded ingest: %.1f spans/s (%.2fs), peak_heap=%.1f MiB", float64(totalSpans)/dur.Seconds(), dur.Seconds(), peakHeapMiB)
	})

	b.Run("rollups_100k_uncompacted_vs_compacted_and_selective", func(b *testing.B) {
		dir := b.TempDir()
		ts, err := OpenTraceStore(dir, TraceStoreOptions{EnableBM25: false})
		if err != nil {
			b.Fatalf("OpenTraceStore: %v", err)
		}
		defer ts.Close()
		for off := 0; off < totalSpans; off += batchSize {
			if _, err := ts.WriteSpans(ctx, makeBatch(off, batchSize)); err != nil {
				b.Fatalf("WriteSpans(%d): %v", off, err)
			}
		}
		if err := ts.SyncDurable(); err != nil {
			b.Fatalf("SyncDurable: %v", err)
		}

		measure := func(label string, q RollupQuery) {
			const runs = 5
			var best time.Duration
			var last TraceRollups
			for i := 0; i < runs; i++ {
				t0 := time.Now()
				r, err := ts.ComputeRollups(ctx, q)
				dt := time.Since(t0)
				if err != nil {
					b.Fatalf("%s: %v", label, err)
				}
				if i == 0 || dt < best {
					best = dt
				}
				last = r
			}
			b.Logf("%-42s best=%7.3f ms  spans=%6d  path=%s", label, float64(best.Microseconds())/1000.0, last.TotalSpans, last.ExecutionPath)
		}

		measure("uncompacted_30d_all", RollupQuery{Window: 30 * 24 * time.Hour, MaxScanSpans: 200_000})
		measure("uncompacted_7d_all", RollupQuery{Window: 7 * 24 * time.Hour, MaxScanSpans: 200_000})
		measure("uncompacted_30d_selective_0.1pct_auto", RollupQuery{Window: 30 * 24 * time.Hour, MaxScanSpans: 200_000, Scope: &SecurityContext{TenantID: "tenant-tiny"}})
		measure("uncompacted_30d_selective_0.1pct_forcecol", RollupQuery{Window: 30 * 24 * time.Hour, MaxScanSpans: 200_000, ForceColumnar: true, Scope: &SecurityContext{TenantID: "tenant-tiny"}})
		measure("uncompacted_30d_broad_10pct_auto", RollupQuery{Window: 30 * 24 * time.Hour, MaxScanSpans: 200_000, Scope: &SecurityContext{TenantID: "tenant-01"}})

		tCompact := time.Now()
		if _, err := ts.CompactColumnParts(ctx); err != nil {
			b.Fatalf("CompactColumnParts: %v", err)
		}
		b.Logf("CompactColumnParts(100k): %.2f ms", float64(time.Since(tCompact).Microseconds())/1000.0)

		measure("compacted_30d_all", RollupQuery{Window: 30 * 24 * time.Hour, MaxScanSpans: 200_000})
		measure("compacted_7d_all", RollupQuery{Window: 7 * 24 * time.Hour, MaxScanSpans: 200_000})
		measure("compacted_30d_broad_10pct_auto", RollupQuery{Window: 30 * 24 * time.Hour, MaxScanSpans: 200_000, Scope: &SecurityContext{TenantID: "tenant-01"}})
	})
}
