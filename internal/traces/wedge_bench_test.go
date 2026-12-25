package traces

import (
	"context"
	"crypto/rand"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	defaultWedgeBenchSpans = 50000
	wedgeBenchBatchSize    = 500

	histogramBuckets = 1100
	histogramGrowth  = (1 + 1/100.0) / (1 - 1/100.0)
)

var logHistogramGrowth = math.Log(histogramGrowth)

func histogramBucket(durationMs int64) int {
	return min(int(math.Ceil(math.Log(float64(durationMs))/logHistogramGrowth)), histogramBuckets-1)
}

func histogramValue(bucket int) float64 {
	return 2 * math.Pow(histogramGrowth, float64(bucket)) / (histogramGrowth + 1)
}

func wedgeBenchSpanCount() int {
	if raw := strings.TrimSpace(os.Getenv("TREEDB_TRACES_BENCH_SPANS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1000 {
			return n
		}
	}
	return defaultWedgeBenchSpans
}

func currentMaxRSSBytes() uint64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return uint64(ru.Maxrss)
	}
	return uint64(ru.Maxrss) * 1024
}

func walExcludedDurableBytes(ctx context.Context, ts *TraceStore) (walExcl int64, usage store.DBDirStorageUsage) {
	dbDir := filepath.Join(ts.Dir(), "db")
	u, _ := store.ScanDBDirStorageUsageContext(ctx, dbDir)
	return u.IndexDBBytes + u.LeafLogBytes + u.ValueLogBytes + u.ColumnAssetsBytes, u
}

// generateWedgeSpanBatch builds deterministic synthetic LLM/agent spans spread
// uniformly across a 30-day window ending at base, with ~2.5 KiB realistic
// prompt/response/tool payloads and rare searchable needle tokens.
func generateWedgeSpanBatch(base time.Time, startSeq, count, totalSpans int) []SpanRecord {
	repos := []string{"snissn/gomap", "snissn/treedb-repo-mcp", "snissn/treedb-site"}
	clients := []string{"agy", "codex", "claude"}
	models := []string{"claude-sonnet-4-6", "gpt-5", "gemini-2.5-pro"}
	tenants := []string{"tenant-alpha", "tenant-beta"}
	errTypes := []string{"timeout", "rate_limit", "context_length", "tool_failure"}
	ops := []string{"agent.turn", "llm.chat", "tool.call"}
	tools := []string{"", "", "search_code", "read_file", "run_command"}

	// ~1 KiB base filler segments so each span carries ~2.5 KiB total payload.
	promptPad := strings.Repeat("Analyze B+Tree leaf page split invariants, value-log pointer durability, and columnar zone-map pruning across shards. ", 10)
	outputPad := strings.Repeat("Verified checkpoint ordering, bounded leaf read cache eviction, and zero-allocation projection over typed_column_part batches. ", 9)

	const windowSpan = 30 * 24 * time.Hour
	out := make([]SpanRecord, count)
	for i := 0; i < count; i++ {
		seq := startSeq + i
		// Spread timestamps chronologically oldest -> newest across 30 days.
		frac := float64(seq) / float64(max(totalSpans-1, 1))
		ts := base.Add(-windowSpan + time.Duration(frac*float64(windowSpan)))

		status := "ok"
		errType := ""
		errMsg := ""
		if seq%20 == 0 {
			status = "error"
			errType = errTypes[(seq/20)%len(errTypes)]
			if seq%2000 == 0 {
				errMsg = fmt.Sprintf("upstream deadline_exceeded_shard_99 retry_budget_exhausted seq=%d", seq)
			} else {
				errMsg = fmt.Sprintf("request failed (%s) on worker pool seq=%d", errType, seq)
			}
		}

		inputText := fmt.Sprintf("turn=%d repo=%s model=%s %s", seq, repos[seq%len(repos)], models[seq%len(models)], promptPad)
		if seq%2000 == 42 {
			inputText = fmt.Sprintf("investigate quasar_compaction_stall_42 on leaf_vlog segment seq=%d %s", seq, promptPad)
		}
		outputText := fmt.Sprintf("completed turn=%d status=%s %s", seq, status, outputPad)

		out[i] = SpanRecord{
			TraceID:           fmt.Sprintf("tr-%07d", seq/3),
			SpanID:            fmt.Sprintf("sp-%07d", seq),
			SessionID:         fmt.Sprintf("sess-%04d", seq%250),
			AgentID:           fmt.Sprintf("agent-%02d", seq%16),
			Client:            clients[seq%len(clients)],
			Host:              "bench-host",
			Repo:              repos[seq%len(repos)],
			OpName:            ops[seq%len(ops)],
			Provider:          "anthropic",
			Model:             models[seq%len(models)],
			ToolName:          tools[seq%len(tools)],
			Status:            status,
			ErrorType:         errType,
			ErrorMessage:      errMsg,
			StartNs:           ts.UnixNano(),
			DurationMs:        int64(20 + (seq*73)%2400),
			InputTokens:       int64(800 + (seq%40)*50),
			OutputTokens:      int64(150 + (seq%25)*20),
			ReasoningTokens:   int64((seq % 6) * 40),
			CacheReadTokens:   int64(400 + (seq%30)*40),
			CacheCreateTokens: int64((seq % 5) * 30),
			CostUSD:           0.002 + float64(seq%20)*0.00075,
			TenantID:          tenants[seq%len(tenants)],
			InputText:         inputText,
			OutputText:        outputText,
			ToolArgsJSON:      `{"path":"TreeDB/collections/column_projected_scan.go","limit":50}`,
		}
	}
	return out
}

func populateWedgeStore(tb testing.TB, dir string, opts TraceStoreOptions, totalSpans int, base time.Time) (*TraceStore, time.Duration) {
	tb.Helper()
	ctx := context.Background()
	ts, err := OpenTraceStore(dir, opts)
	if err != nil {
		tb.Fatalf("OpenTraceStore(%s): %v", dir, err)
	}
	start := time.Now()
	for off := 0; off < totalSpans; off += wedgeBenchBatchSize {
		n := min(wedgeBenchBatchSize, totalSpans-off)
		batch := generateWedgeSpanBatch(base, off, n, totalSpans)
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			_ = ts.Close()
			tb.Fatalf("WriteSpans(off=%d): %v", off, err)
		}
	}
	if err := ts.SyncDurable(); err != nil {
		_ = ts.Close()
		tb.Fatalf("SyncDurable: %v", err)
	}
	return ts, time.Since(start)
}

func reportMemMetrics(b *testing.B) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.ReportMetric(float64(ms.HeapInuse)/(1024*1024), "heap_inuse_MiB")
	b.ReportMetric(float64(ms.HeapAlloc)/(1024*1024), "heap_alloc_MiB")
	b.ReportMetric(float64(currentMaxRSSBytes())/(1024*1024), "rss_MiB")
}

// BenchmarkTracesWedge measures all 4 performance dimensions (speed, memory,
// WAL-excluded disk, allocations) comparing the row-scan baseline against
// typed_column_part columnar rollups and opt-in text_v2 BM25 search on an
// identical synthetic 30-day LLM/agent trace corpus.
//
// Run:
//
//	GOWORK=off go test -bench=BenchmarkTracesWedge -benchmem -count=3 -timeout=20m ./internal/traces/...
//
// Override corpus size with TREEDB_TRACES_BENCH_SPANS=100000.
func BenchmarkTracesWedge(b *testing.B) {
	ctx := context.Background()
	totalSpans := wedgeBenchSpanCount()
	base := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

	// 1. Ingest throughput, WAL-excluded durable disk footprint, and Prune+Compact reclaim.
	ingestModes := []struct {
		name string
		opts TraceStoreOptions
	}{
		{name: "row_only", opts: TraceStoreOptions{DisableColumnar: true, EnableBM25: false}},
		{name: "columnar_only", opts: TraceStoreOptions{DisableColumnar: false, EnableBM25: false}},
		{name: "columnar_bm25", opts: TraceStoreOptions{DisableColumnar: false, EnableBM25: true}},
	}
	for _, mode := range ingestModes {
		b.Run("Ingest/"+mode.name, func(b *testing.B) {
			b.ReportAllocs()
			var lastSpansPerSec float64
			var lastWalExclPerSpan float64
			var lastWalExclMiB float64
			var lastReclaimedMiB float64
			var lastUsage store.DBDirStorageUsage

			for i := 0; i < b.N; i++ {
				dir := filepath.Join(b.TempDir(), fmt.Sprintf("ingest-%s-%d", mode.name, i))
				b.StartTimer()
				ts, dur := populateWedgeStore(b, dir, mode.opts, totalSpans, base)
				b.StopTimer()

				lastSpansPerSec = float64(totalSpans) / dur.Seconds()
				walExcl, usage := walExcludedDurableBytes(ctx, ts)
				lastUsage = usage
				lastWalExclPerSpan = float64(walExcl) / float64(totalSpans)
				lastWalExclMiB = float64(walExcl) / (1024 * 1024)

				// Measure Tier-1 Prune + CompactIfNeeded reclaim on the last iteration.
				if i == b.N-1 {
					if _, err := ts.Prune(ctx, base); err != nil {
						_ = ts.Close()
						b.Fatalf("Prune: %v", err)
					}
					if _, err := ts.CompactIfNeeded(ctx); err != nil {
						_ = ts.Close()
						b.Fatalf("CompactIfNeeded: %v", err)
					}
					afterWalExcl, _ := walExcludedDurableBytes(ctx, ts)
					if walExcl > afterWalExcl {
						lastReclaimedMiB = float64(walExcl-afterWalExcl) / (1024 * 1024)
					}
				}
				_ = ts.Close()
			}

			b.ReportMetric(lastSpansPerSec, "spans/sec")
			b.ReportMetric(lastWalExclPerSpan, "wal_excl_B/span")
			b.ReportMetric(lastWalExclMiB, "wal_excl_MiB")
			b.ReportMetric(lastReclaimedMiB, "reclaimed_MiB")
			reportMemMetrics(b)
			b.Logf("mode=%s spans=%d spans/s=%.0f wal_excl=%.2fMiB (%.1fB/span: idx=%.2fMiB leaf=%.2fMiB vlog=%.2fMiB col=%.2fMiB total_with_wal=%.2fMiB) post_prune_reclaimed=%.2fMiB",
				mode.name, totalSpans, lastSpansPerSec, lastWalExclMiB, lastWalExclPerSpan,
				float64(lastUsage.IndexDBBytes)/(1024*1024),
				float64(lastUsage.LeafLogBytes)/(1024*1024),
				float64(lastUsage.ValueLogBytes)/(1024*1024),
				float64(lastUsage.ColumnAssetsBytes)/(1024*1024),
				float64(lastUsage.TotalBytes)/(1024*1024),
				lastReclaimedMiB)
		})
	}

	// Build shared populated stores once for Rollups & Search sub-benchmarks,
	// running CompactIfNeeded on both so steady-state compacted layout is measured
	// apples-to-apples (matching daemon hourly maintenance).
	rowDir := filepath.Join(b.TempDir(), "shared-row-db")
	rowStore, _ := populateWedgeStore(b, rowDir, TraceStoreOptions{DisableColumnar: true, EnableBM25: false}, totalSpans, base)
	defer rowStore.Close()
	_, _ = rowStore.CompactIfNeeded(ctx)

	colDir := filepath.Join(b.TempDir(), "shared-col-bm25-db")
	colStore, _ := populateWedgeStore(b, colDir, TraceStoreOptions{DisableColumnar: false, EnableBM25: true}, totalSpans, base)
	defer colStore.Close()
	_, _ = colStore.CompactIfNeeded(ctx)

	// 2. Rollups: row_scan vs typed_column_part across 1h, 24h, 7d, 30d windows.
	windows := []struct {
		name string
		dur  time.Duration
	}{
		{name: "1h", dur: time.Hour},
		{name: "24h", dur: 24 * time.Hour},
		{name: "7d", dur: 7 * 24 * time.Hour},
		{name: "30d", dur: 30 * 24 * time.Hour},
	}

	for _, win := range windows {
		sinceNs := base.Add(-win.dur).UnixNano()
		untilNs := base.Add(time.Minute).UnixNano()

		// Parity verification before timing.
		rowCheck, err := rowStore.ComputeRollups(ctx, RollupQuery{
			SinceNs:      sinceNs,
			UntilNs:      untilNs,
			MaxScanSpans: totalSpans + 100,
		})
		if err != nil {
			b.Fatalf("rowStore parity %s: %v", win.name, err)
		}
		colCheck, err := colStore.ComputeRollups(ctx, RollupQuery{
			SinceNs:       sinceNs,
			UntilNs:       untilNs,
			MaxScanSpans:  totalSpans + 100,
			ForceColumnar: true,
		})
		if err != nil {
			b.Fatalf("colStore parity %s: %v", win.name, err)
		}
		if !colCheck.ColumnarAggUsed {
			b.Fatalf("expected ColumnarAggUsed=true for %s", win.name)
		}
		if rowCheck.TotalSpans != colCheck.TotalSpans ||
			rowCheck.TotalTraces != colCheck.TotalTraces ||
			rowCheck.ErrorSpans != colCheck.ErrorSpans ||
			rowCheck.InputTokens != colCheck.InputTokens ||
			rowCheck.OutputTokens != colCheck.OutputTokens ||
			math.Abs(rowCheck.CostUSD-colCheck.CostUSD) > 1e-6 ||
			math.Abs(rowCheck.P50LatencyMs-colCheck.P50LatencyMs) > 0.0101*math.Max(rowCheck.P50LatencyMs, 1) ||
			math.Abs(rowCheck.P95LatencyMs-colCheck.P95LatencyMs) > 0.0101*math.Max(rowCheck.P95LatencyMs, 1) {
			b.Fatalf("parity mismatch on %s: row=%+v col=%+v", win.name, rowCheck, colCheck)
		}

		b.Run("Rollups/row_scan_"+win.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var last TraceRollups
			for i := 0; i < b.N; i++ {
				var err error
				last, err = rowStore.ComputeRollups(ctx, RollupQuery{
					SinceNs:      sinceNs,
					UntilNs:      untilNs,
					MaxScanSpans: totalSpans + 100,
				})
				if err != nil {
					b.Fatalf("ComputeRollups row_scan %s: %v", win.name, err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(last.DocFetches), "doc_fetches")
			b.ReportMetric(0, "columnar_agg")
			reportMemMetrics(b)
		})

		b.Run("Rollups/typed_column_part_"+win.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var last TraceRollups
			for i := 0; i < b.N; i++ {
				var err error
				last, err = colStore.ComputeRollups(ctx, RollupQuery{
					SinceNs:       sinceNs,
					UntilNs:       untilNs,
					MaxScanSpans:  totalSpans + 100,
					ForceColumnar: true,
				})
				if err != nil {
					b.Fatalf("ComputeRollups columnar %s: %v", win.name, err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(last.DocFetches), "doc_fetches")
			b.ReportMetric(1, "columnar_agg")
			reportMemMetrics(b)
			b.Logf("window=%s spans=%d path=%s doc_fetches=%d metric_paths=%v", win.name, last.TotalSpans, last.ExecutionPath, last.DocFetches, last.MetricPaths)
		})
	}

	// 3. Full-text prompt & error search: linear scan vs text_v2 BM25.
	searchCases := []struct {
		name  string
		query string
	}{
		{name: "prompt_needle", query: "quasar_compaction_stall_42"},
		{name: "error_needle", query: "deadline_exceeded_shard_99"},
	}
	for _, sc := range searchCases {
		b.Run("Search/linear_scan_"+sc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var last ListTracesResult
			for i := 0; i < b.N; i++ {
				var err error
				last, err = rowStore.ListTraces(ctx, ListTracesQuery{
					Query:        sc.query,
					Limit:        50,
					MaxScanSpans: totalSpans + 100,
				})
				if err != nil {
					b.Fatalf("ListTraces linear %s: %v", sc.name, err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(last.TotalTraces), "matches")
			b.ReportMetric(0, "bm25_used")
			reportMemMetrics(b)
		})

		b.Run("Search/bm25_text_v2_"+sc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var last ListTracesResult
			for i := 0; i < b.N; i++ {
				var err error
				last, err = colStore.ListTraces(ctx, ListTracesQuery{
					Query:        sc.query,
					Limit:        50,
					MaxScanSpans: totalSpans + 100,
				})
				if err != nil {
					b.Fatalf("ListTraces bm25 %s: %v", sc.name, err)
				}
			}
			b.StopTimer()
			if !last.BM25Used || last.TotalTraces == 0 {
				b.Fatalf("expected BM25Used=true and TotalTraces>0 for %s, got bm25=%v traces=%d", sc.name, last.BM25Used, last.TotalTraces)
			}
			b.ReportMetric(float64(last.TotalTraces), "matches")
			b.ReportMetric(1, "bm25_used")
			reportMemMetrics(b)
		})
	}
}

// BenchmarkTracesEncryptionOverhead compares plaintext vs. Tier-2 EnvelopeCipher
// (ZSTD compress-then-encrypt + AES-256-GCM) across all 4 performance axes
// (speed, allocations, memory, WAL-excluded disk bytes/span) on 10,000 synthetic
// LLM/agent spans (~2.5 KiB payloads each).
//
// Run:
//
//	GOWORK=off go test -bench=BenchmarkTracesEncryptionOverhead -benchmem -count=3 -timeout=15m ./internal/traces/...
func BenchmarkTracesEncryptionOverhead(b *testing.B) {
	ctx := context.Background()
	const totalSpans = 10000
	base := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

	newBenchCipher := func(tb testing.TB, dir string) *crypto.EnvelopeCipher {
		tb.Helper()
		kek := make([]byte, crypto.KeySize)
		if _, err := rand.Read(kek); err != nil {
			tb.Fatalf("rand.Read: %v", err)
		}
		prov, err := crypto.NewStaticKeyProvider(map[string][]byte{"kek-bench": kek})
		if err != nil {
			tb.Fatalf("NewStaticKeyProvider: %v", err)
		}
		ks, err := crypto.OpenKeyStore(filepath.Join(dir, "keystore.json"), prov, "kek-bench")
		if err != nil {
			tb.Fatalf("OpenKeyStore: %v", err)
		}
		c, err := crypto.NewEnvelopeCipher(ks, crypto.EnvelopeCipherOptions{})
		if err != nil {
			tb.Fatalf("NewEnvelopeCipher: %v", err)
		}
		return c
	}

	// 1. Ingest throughput + WAL-excluded durable disk bytes/span + heap/allocs.
	for _, encrypted := range []bool{false, true} {
		modeName := "plaintext"
		if encrypted {
			modeName = "envelope_zstd_aes256gcm"
		}
		b.Run("Ingest/"+modeName, func(b *testing.B) {
			b.ReportAllocs()
			var lastSpansPerSec float64
			var lastWalExclPerSpan float64
			var lastWalExclMiB float64
			var lastUsage store.DBDirStorageUsage

			for i := 0; i < b.N; i++ {
				iterDir := filepath.Join(b.TempDir(), fmt.Sprintf("enc-ingest-%s-%d", modeName, i))
				opts := TraceStoreOptions{DisableColumnar: false, EnableBM25: false}
				if encrypted {
					opts.PayloadCipher = newBenchCipher(b, iterDir)
				}
				b.StartTimer()
				ts, dur := populateWedgeStore(b, filepath.Join(iterDir, "traces-db"), opts, totalSpans, base)
				b.StopTimer()

				lastSpansPerSec = float64(totalSpans) / dur.Seconds()
				walExcl, usage := walExcludedDurableBytes(ctx, ts)
				lastUsage = usage
				lastWalExclPerSpan = float64(walExcl) / float64(totalSpans)
				lastWalExclMiB = float64(walExcl) / (1024 * 1024)
				_ = ts.Close()
			}

			b.ReportMetric(lastSpansPerSec, "spans/sec")
			b.ReportMetric(lastWalExclPerSpan, "wal_excl_B/span")
			b.ReportMetric(lastWalExclMiB, "wal_excl_MiB")
			reportMemMetrics(b)
			b.Logf("mode=%s spans=%d spans/s=%.0f wal_excl=%.2fMiB (%.1fB/span: idx=%.2fMiB leaf=%.2fMiB vlog=%.2fMiB col=%.2fMiB)",
				modeName, totalSpans, lastSpansPerSec, lastWalExclMiB, lastWalExclPerSpan,
				float64(lastUsage.IndexDBBytes)/(1024*1024),
				float64(lastUsage.LeafLogBytes)/(1024*1024),
				float64(lastUsage.ValueLogBytes)/(1024*1024),
				float64(lastUsage.ColumnAssetsBytes)/(1024*1024))
		})
	}

	// Build shared compacted stores once for GetTraceTree & ComputeRollups.
	plainDir := filepath.Join(b.TempDir(), "shared-plain")
	plainStore, _ := populateWedgeStore(b, filepath.Join(plainDir, "traces-db"), TraceStoreOptions{DisableColumnar: false}, totalSpans, base)
	defer plainStore.Close()
	_, _ = plainStore.CompactIfNeeded(ctx)

	encDir := filepath.Join(b.TempDir(), "shared-enc")
	encCipher := newBenchCipher(b, encDir)
	encStore, _ := populateWedgeStore(b, filepath.Join(encDir, "traces-db"), TraceStoreOptions{DisableColumnar: false, PayloadCipher: encCipher}, totalSpans, base)
	defer encStore.Close()
	_, _ = encStore.CompactIfNeeded(ctx)

	targetTraceID := fmt.Sprintf("tr-%07d", (totalSpans/2)/3)
	since30d := base.Add(-30 * 24 * time.Hour).UnixNano()
	until30d := base.Add(time.Minute).UnixNano()

	stores := []struct {
		name string
		ts   *TraceStore
	}{
		{name: "plaintext", ts: plainStore},
		{name: "envelope_zstd_aes256gcm", ts: encStore},
	}

	// 2. GetTraceTree (full payload decrypt on read).
	for _, st := range stores {
		b.Run("GetTraceTree/"+st.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				tree, found, err := st.ts.GetTraceTree(ctx, targetTraceID, nil)
				if err != nil || !found || tree.SpanCount == 0 {
					b.Fatalf("GetTraceTree(%s): found=%v err=%v", st.name, found, err)
				}
			}
			b.StopTimer()
			reportMemMetrics(b)
		})
	}

	// 3. ComputeRollups (30d columnar OLAP rollup with RedactPayloads=true -> 0 Decrypt calls).
	for _, st := range stores {
		b.Run("ComputeRollups_30d/"+st.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			var last TraceRollups
			for i := 0; i < b.N; i++ {
				var err error
				last, err = st.ts.ComputeRollups(ctx, RollupQuery{
					SinceNs:       since30d,
					UntilNs:       until30d,
					MaxScanSpans:  totalSpans + 100,
					ForceColumnar: true,
					Scope:         &SecurityContext{RedactPayloads: true},
				})
				if err != nil {
					b.Fatalf("ComputeRollups(%s): %v", st.name, err)
				}
			}
			b.StopTimer()
			if last.TotalSpans != totalSpans {
				b.Fatalf("ComputeRollups(%s) spans=%d want=%d", st.name, last.TotalSpans, totalSpans)
			}
			b.ReportMetric(float64(last.DocFetches), "doc_fetches")
			reportMemMetrics(b)
		})
	}
}

type columnarBenchCorpus struct {
	label      string
	totalSpans int
}

func parseColumnarBenchSizes() []columnarBenchCorpus {
	defaultSizes := []columnarBenchCorpus{
		{label: "50k", totalSpans: 50_000},
		{label: "250k", totalSpans: 250_000},
		{label: "1M", totalSpans: 1_000_000},
	}
	raw := strings.TrimSpace(os.Getenv("TREEDB_TRACES_COL_BENCH_SIZES"))
	if raw == "" {
		if testing.Short() {
			return defaultSizes[:1]
		}
		return defaultSizes
	}
	var out []columnarBenchCorpus
	for _, tok := range strings.Split(raw, ",") {
		tok = strings.TrimSpace(strings.ToLower(tok))
		switch tok {
		case "50k", "50000":
			out = append(out, columnarBenchCorpus{label: "50k", totalSpans: 50_000})
		case "250k", "250000":
			out = append(out, columnarBenchCorpus{label: "250k", totalSpans: 250_000})
		case "1m", "1000000":
			out = append(out, columnarBenchCorpus{label: "1M", totalSpans: 1_000_000})
		default:
			if n, err := strconv.Atoi(tok); err == nil && n >= 1000 {
				out = append(out, columnarBenchCorpus{label: fmt.Sprintf("%dk", n/1000), totalSpans: n})
			}
		}
	}
	if len(out) == 0 {
		return defaultSizes
	}
	return out
}

// generateColumnarBenchBatch produces realistic chronological 30-day spans with
// time-localized agent sessions (so ColumnZoneOpIn on session_id exercises real
// part pruning) and multi-tenant data for Engine RLS evaluation.
func generateColumnarBenchBatch(base time.Time, startSeq, count, totalSpans int) []SpanRecord {
	repos := []string{"snissn/gomap", "tree-db/treedb-repo-mcp", "tree-db/treedb-site"}
	clients := []string{"agy", "codex", "claude"}
	models := []string{"claude-sonnet-4-6", "gpt-5", "gemini-2.5-pro"}
	tenants := []string{"tenant-alpha", "tenant-beta"}
	errTypes := []string{"timeout", "rate_limit", "context_length", "tool_failure"}
	ops := []string{"agent.turn", "llm.chat", "tool.call"}

	const windowSpan = 30 * 24 * time.Hour
	out := make([]SpanRecord, count)
	for i := 0; i < count; i++ {
		seq := startSeq + i
		frac := float64(seq) / float64(max(totalSpans-1, 1))
		ts := base.Add(-windowSpan + time.Duration(frac*float64(windowSpan)))

		// Group sessions into chronological epochs (~4000 spans per epoch, 8 sessions/epoch)
		// matching realistic agent sessions that live for hours rather than 30 days.
		epoch := seq / 4000
		sessionID := fmt.Sprintf("sess-%05d", epoch*8+(seq%8))

		// Partition tenants cleanly across 16k-span blocks with occasional overlap so
		// Engine RLS exercises both part-level zone pruning and batch.Visible masking.
		tenant := tenants[(seq/16384)%len(tenants)]
		if seq%997 == 0 {
			tenant = tenants[1-((seq/16384)%len(tenants))]
		}

		status := "ok"
		errType := ""
		errMsg := ""
		if seq%20 == 0 {
			status = "error"
			errType = errTypes[(seq/20)%len(errTypes)]
			errMsg = fmt.Sprintf("request failed (%s) on worker shard %d", errType, seq%17)
		}

		out[i] = SpanRecord{
			TraceID:           fmt.Sprintf("tr-%07d", seq/3),
			SpanID:            fmt.Sprintf("sp-%07d", seq),
			SessionID:         sessionID,
			AgentID:           fmt.Sprintf("agent-%02d", seq%16),
			Client:            clients[seq%len(clients)],
			Host:              "bench-host",
			Repo:              repos[seq%len(repos)],
			OpName:            ops[seq%len(ops)],
			Provider:          "anthropic",
			Model:             models[seq%len(models)],
			Status:            status,
			ErrorType:         errType,
			ErrorMessage:      errMsg,
			StartNs:           ts.UnixNano(),
			DurationMs:        int64(20 + (seq*73)%2400),
			InputTokens:       int64(800 + (seq%40)*50),
			OutputTokens:      int64(150 + (seq%25)*20),
			ReasoningTokens:   int64((seq % 6) * 40),
			CacheReadTokens:   int64(400 + (seq%30)*40),
			CacheCreateTokens: int64((seq % 5) * 30),
			CostUSD:           0.002 + float64(seq%20)*0.00075,
			CostSource:        costEstimated,
			TenantID:          tenant,
			InputText:         fmt.Sprintf("turn=%d repo=%s model=%s", seq, repos[seq%len(repos)], models[seq%len(models)]),
			OutputText:        fmt.Sprintf("ok turn=%d", seq),
		}
	}
	return out
}

func openOrBuildColumnarBenchStore(b *testing.B, totalSpans int, base time.Time) (*TraceStore, func()) {
	b.Helper()
	ctx := context.Background()
	opts := TraceStoreOptions{
		DisableColumnar: false,
		EnableBM25:      false,
		EnableEngineRLS: true,
		AutoFlushBytes:  64 << 20,
	}

	cacheRoot := strings.TrimSpace(os.Getenv("TREEDB_TRACES_BENCH_CACHE_DIR"))
	var dir string
	if cacheRoot != "" {
		dir = filepath.Join(cacheRoot, fmt.Sprintf("col-bench-%d", totalSpans))
		readyMarker := filepath.Join(dir, ".ready")
		if _, err := os.Stat(readyMarker); err == nil {
			ts, err := OpenTraceStore(dir, opts)
			if err != nil {
				b.Fatalf("OpenTraceStore cached(%s): %v", dir, err)
			}
			return ts, func() { _ = ts.Close() }
		}
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	} else {
		dir = filepath.Join(b.TempDir(), fmt.Sprintf("col-bench-%d", totalSpans))
	}

	ts, err := OpenTraceStore(dir, opts)
	if err != nil {
		b.Fatalf("OpenTraceStore(%s): %v", dir, err)
	}
	const batchSize = 2000
	for off := 0; off < totalSpans; off += batchSize {
		n := min(batchSize, totalSpans-off)
		batch := generateColumnarBenchBatch(base, off, n, totalSpans)
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			_ = ts.Close()
			b.Fatalf("WriteSpans(off=%d): %v", off, err)
		}
	}
	if err := ts.SyncDurable(); err != nil {
		_ = ts.Close()
		b.Fatalf("SyncDurable: %v", err)
	}
	if _, err := ts.CompactColumnParts(ctx); err != nil {
		_ = ts.Close()
		b.Fatalf("CompactColumnParts: %v", err)
	}
	if err := ts.SyncDurable(); err != nil {
		_ = ts.Close()
		b.Fatalf("SyncDurable post-compact: %v", err)
	}
	if cacheRoot != "" {
		_ = os.WriteFile(filepath.Join(dir, ".ready"), []byte("ok\n"), 0o644)
	}
	return ts, func() { _ = ts.Close() }
}

func reportBenchLatencyAndStats(b *testing.B, durs []time.Duration, stats collections.ColumnarBatchScanStats, docFetches, spansMatched int) {
	b.Helper()
	if len(durs) > 0 {
		sorted := make([]int64, len(durs))
		for i, d := range durs {
			sorted[i] = d.Nanoseconds()
		}
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		b.ReportMetric(float64(percentileInt64(sorted, 0.50))/1e6, "p50_ms")
		b.ReportMetric(float64(percentileInt64(sorted, 0.95))/1e6, "p95_ms")
	}
	b.ReportMetric(float64(stats.PartsTotal), "parts_total")
	b.ReportMetric(float64(stats.PartsPruned), "parts_pruned")
	b.ReportMetric(float64(stats.PartsScanned), "parts_scanned")
	b.ReportMetric(float64(docFetches), "doc_fetches")
	b.ReportMetric(float64(spansMatched), "spans")
	reportMemMetrics(b)
}

// protoColumnarRollup executes a pure ScanProjectedColumnsParallel rollup over
// [sinceNs, untilNs] comparing exact sort.Slice(durations) vs O(1)-memory
// log-histogram latency sketching (1%-error buckets).
func protoColumnarRollup(ctx context.Context, ts *TraceStore, sinceNs, untilNs int64, useSketch bool) (spans int, p50, p95 float64, stats collections.ColumnarBatchScanStats, err error) {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	col := ts.spansCollection()
	rlsCtx := ts.rlsScopeContext(ctx, nil)

	colNames := []string{
		"start_ns",
		"trace_id",
		"duration_ms",
		"input_tokens",
		"output_tokens",
		"reasoning_tokens",
		"cache_read_tokens",
		"cache_create_tokens",
		"cost_usd",
	}
	zonePreds := []collections.ColumnZonePredicate{
		{Column: "start_ns", Op: collections.ColumnZoneOpGte, IntVal: sinceNs},
		{Column: "start_ns", Op: collections.ColumnZoneOpLte, IntVal: untilNs},
	}
	workers := min(max(runtime.GOMAXPROCS(0), 1), 8)

	type workerAcc struct {
		spans     int
		inTok     int64
		outTok    int64
		reasTok   int64
		cacheR    int64
		cacheC    int64
		costUSD   float64
		durations []int64
		hist      [histogramBuckets]int64
		histCount int64
	}
	var mu sync.Mutex
	accs := make([]*workerAcc, workers)
	getAcc := func(id int) *workerAcc {
		if id >= 0 && id < len(accs) {
			if a := accs[id]; a != nil {
				return a
			}
			a := &workerAcc{}
			if !useSketch {
				a.durations = make([]int64, 0, 1024)
			}
			accs[id] = a
			return a
		}
		mu.Lock()
		defer mu.Unlock()
		a := &workerAcc{}
		accs = append(accs, a)
		return a
	}

	stats, err = col.ScanProjectedColumnsParallel(rlsCtx, colNames, collections.ColumnarBatchScanOptions{
		Workers:                       workers,
		ZonePredicates:                zonePreds,
		EnforceRLS:                    ts.opts.EnableEngineRLS,
		SkipStringDictMaterialization: true,
		PopulateDictHashes:            true,
	}, func(workerID int, batch *collections.ProjectedColumnBatch) error {
		if batch == nil || batch.Rows == 0 {
			return nil
		}
		acc := getAcc(workerID)
		rows := batch.Rows
		cols := batch.Columns
		vis := batch.Visible
		starts := cols[0].Int64s
		durs := cols[2].Int64s
		inToks := cols[3].Int64s
		outToks := cols[4].Int64s
		reasToks := cols[5].Int64s
		cacheRs := cols[6].Int64s
		cacheCs := cols[7].Int64s
		costs := cols[8].Float64s

		for r := 0; r < rows; r++ {
			if vis != nil && !vis[r] {
				continue
			}
			st := starts[r]
			if st < sinceNs || st > untilNs {
				continue
			}
			acc.spans++
			acc.inTok += inToks[r]
			acc.outTok += outToks[r]
			acc.reasTok += reasToks[r]
			acc.cacheR += cacheRs[r]
			acc.cacheC += cacheCs[r]
			acc.costUSD += costs[r]
			if d := durs[r]; d > 0 {
				if useSketch {
					acc.hist[histogramBucket(d)]++
					acc.histCount++
				} else {
					acc.durations = append(acc.durations, d)
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, 0, stats, err
	}

	if useSketch {
		var merged [histogramBuckets]int64
		var totalSamples int64
		for _, a := range accs {
			if a == nil {
				continue
			}
			spans += a.spans
			totalSamples += a.histCount
			for i := range merged {
				merged[i] += a.hist[i]
			}
		}
		if totalSamples > 0 {
			p50Target := int64(math.Ceil(0.50 * float64(totalSamples)))
			p95Target := int64(math.Ceil(0.95 * float64(totalSamples)))
			var seen int64
			for i, c := range merged {
				if c == 0 {
					continue
				}
				seen += c
				if p50 == 0 && seen >= p50Target {
					p50 = histogramValue(i)
				}
				if p95 == 0 && seen >= p95Target {
					p95 = histogramValue(i)
					break
				}
			}
		}
		return spans, p50, p95, stats, nil
	}

	totalDur := 0
	for _, a := range accs {
		if a == nil {
			continue
		}
		spans += a.spans
		totalDur += len(a.durations)
	}
	durations := make([]int64, 0, totalDur)
	for _, a := range accs {
		if a != nil {
			durations = append(durations, a.durations...)
		}
	}
	if len(durations) > 0 {
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		p50 = float64(percentileInt64(durations, 0.50))
		p95 = float64(percentileInt64(durations, 0.95))
	}
	return spans, p50, p95, stats, nil
}

var benchTimeseriesSink []TimeseriesPoint

// protoColumnarTimeseries benchmarks a native columnar hourly/daily timeseries
// aggregator (start_ns / stepNs) using O(1)-memory log-histogram buckets per
// time cell and materializing the completed []TimeseriesPoint slice (including
// per-bucket RFC 3339 timestamps, token/cost totals, and p50/p95 quantiles) —
// the exact end-to-end architecture proposed for B4 (#938).
func protoColumnarTimeseries(ctx context.Context, ts *TraceStore, sinceNs, untilNs, stepNs int64) (points []TimeseriesPoint, spans int, stats collections.ColumnarBatchScanStats, err error) {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	col := ts.spansCollection()
	rlsCtx := ts.rlsScopeContext(ctx, nil)

	firstStep := sinceNs / stepNs
	numSteps := int(untilNs/stepNs-firstStep) + 1
	if numSteps < 1 {
		numSteps = 1
	}

	colNames := []string{
		"start_ns",
		"status",
		"error_type",
		"duration_ms",
		"input_tokens",
		"output_tokens",
		"reasoning_tokens",
		"cache_read_tokens",
		"cache_create_tokens",
		"cost_usd",
	}
	zonePreds := []collections.ColumnZonePredicate{
		{Column: "start_ns", Op: collections.ColumnZoneOpGte, IntVal: sinceNs},
		{Column: "start_ns", Op: collections.ColumnZoneOpLte, IntVal: untilNs},
	}
	workers := min(max(runtime.GOMAXPROCS(0), 1), 8)

	type bucketCell struct {
		spans          int64
		errors         int64
		inTok          int64
		outTok         int64
		reasTok        int64
		cacheR         int64
		cacheC         int64
		costUSD        float64
		latencySamples int64
		hist           [histogramBuckets]int64
	}
	var mu sync.Mutex
	workerCells := make([][]bucketCell, workers)
	getCells := func(id int) []bucketCell {
		if id >= 0 && id < len(workerCells) {
			if c := workerCells[id]; c != nil {
				return c
			}
			c := make([]bucketCell, numSteps)
			workerCells[id] = c
			return c
		}
		mu.Lock()
		defer mu.Unlock()
		c := make([]bucketCell, numSteps)
		workerCells = append(workerCells, c)
		return c
	}

	statusErrPred := func(b []byte) bool { return len(b) == 5 && strings.EqualFold(string(b), "error") }
	nonEmptyPred := func(b []byte) bool { return len(b) > 0 }

	stats, err = col.ScanProjectedColumnsParallel(rlsCtx, colNames, collections.ColumnarBatchScanOptions{
		Workers:                       workers,
		ZonePredicates:                zonePreds,
		EnforceRLS:                    ts.opts.EnableEngineRLS,
		SkipStringDictMaterialization: true,
	}, func(workerID int, batch *collections.ProjectedColumnBatch) error {
		if batch == nil || batch.Rows == 0 {
			return nil
		}
		cells := getCells(workerID)
		rows := batch.Rows
		cols := batch.Columns
		vis := batch.Visible
		starts := cols[0].Int64s
		cStatus := &cols[1]
		cErrType := &cols[2]
		durs := cols[3].Int64s
		inToks := cols[4].Int64s
		outToks := cols[5].Int64s
		reasToks := cols[6].Int64s
		cacheRs := cols[7].Int64s
		cacheCs := cols[8].Int64s
		costs := cols[9].Float64s

		statusErrMask, _ := buildStringColFilterMask(cStatus, statusErrPred)
		errTypeMask, _ := buildStringColFilterMask(cErrType, nonEmptyPred)

		for r := 0; r < rows; r++ {
			if vis != nil && !vis[r] {
				continue
			}
			st := starts[r]
			if st < sinceNs || st > untilNs {
				continue
			}
			idx := int(st/stepNs - firstStep)
			if idx < 0 || idx >= numSteps {
				continue
			}
			cell := &cells[idx]
			cell.spans++
			cell.inTok += inToks[r]
			cell.outTok += outToks[r]
			cell.reasTok += reasToks[r]
			cell.cacheR += cacheRs[r]
			cell.cacheC += cacheCs[r]
			cell.costUSD += costs[r]
			if matchStringColAt(cStatus, r, statusErrMask, statusErrPred) || matchStringColAt(cErrType, r, errTypeMask, nonEmptyPred) {
				cell.errors++
			}
			if d := durs[r]; d > 0 {
				cell.hist[histogramBucket(d)]++
				cell.latencySamples++
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, stats, err
	}

	merged := make([]bucketCell, numSteps)
	for _, wc := range workerCells {
		if wc == nil {
			continue
		}
		for i := range wc {
			if wc[i].spans == 0 {
				continue
			}
			merged[i].spans += wc[i].spans
			merged[i].errors += wc[i].errors
			merged[i].inTok += wc[i].inTok
			merged[i].outTok += wc[i].outTok
			merged[i].reasTok += wc[i].reasTok
			merged[i].cacheR += wc[i].cacheR
			merged[i].cacheC += wc[i].cacheC
			merged[i].costUSD += wc[i].costUSD
			merged[i].latencySamples += wc[i].latencySamples
			for bIdx, c := range wc[i].hist {
				if c != 0 {
					merged[i].hist[bIdx] += c
				}
			}
		}
	}

	points = make([]TimeseriesPoint, numSteps)
	for i := range merged {
		cell := &merged[i]
		spans += int(cell.spans)
		var p50, p95 float64
		if cell.latencySamples > 0 {
			p50Target := int64(math.Ceil(0.50 * float64(cell.latencySamples)))
			p95Target := int64(math.Ceil(0.95 * float64(cell.latencySamples)))
			var seen int64
			for bIdx, c := range cell.hist {
				if c == 0 {
					continue
				}
				seen += c
				if p50 == 0 && seen >= p50Target {
					p50 = histogramValue(bIdx)
				}
				if p95 == 0 && seen >= p95Target {
					p95 = histogramValue(bIdx)
					break
				}
			}
		}
		points[i] = TimeseriesPoint{
			T:                 time.Unix(0, (firstStep+int64(i))*stepNs).UTC().Format(time.RFC3339),
			Spans:             cell.spans,
			ErrorSpans:        cell.errors,
			InputTokens:       cell.inTok,
			OutputTokens:      cell.outTok,
			ReasoningTokens:   cell.reasTok,
			CacheReadTokens:   cell.cacheR,
			CacheCreateTokens: cell.cacheC,
			CostUSD:           cell.costUSD,
			LatencySamples:    cell.latencySamples,
			P50LatencyMs:      p50,
			P95LatencyMs:      p95,
		}
	}
	return points, spans, stats, nil
}

// BenchmarkTraceRollupsColumnar benchmarks native typed_column_part rollups
// (with ColumnZoneOpIn, EnforceRLS, zero-alloc DictBytes, and uncapped columnar
// aggregation) across 50k, 250k, and 1M spans (24h, 7d, 30d; unfiltered, repo,
// agentSessions IN, and Engine RLS tenant filters) PLUS native columnar hourly
// and daily timeseries bucketing and O(1)-memory latency sketching vs sort.Slice.
//
// Run on leased compute (host111/host171):
//
//	GOWORK=off go test -run=^$ -bench=BenchmarkTraceRollupsColumnar -benchmem -count=5 -timeout=20m ./internal/traces
//
// Optional env vars:
//   - TREEDB_TRACES_COL_BENCH_SIZES=50k,250k,1M
//   - TREEDB_TRACES_BENCH_CACHE_DIR=/tmp/b3_cache (reuses populated stores across -count=5)
func BenchmarkTraceRollupsColumnar(b *testing.B) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	corpora := parseColumnarBenchSizes()

	windows := []struct {
		name string
		dur  time.Duration
	}{
		{name: "24h", dur: 24 * time.Hour},
		{name: "7d", dur: 7 * 24 * time.Hour},
		{name: "30d", dur: 30 * 24 * time.Hour},
	}

	for _, corpus := range corpora {
		b.Run(corpus.label, func(b *testing.B) {
			ts, cleanup := openOrBuildColumnarBenchStore(b, corpus.totalSpans, base)
			defer cleanup()

			// Pick 4 sessions from the newest epoch so ColumnZoneOpIn exercises real part pruning.
			lastEpoch := max((corpus.totalSpans-1)/4000, 0)
			targetSessions := []string{
				fmt.Sprintf("sess-%05d", lastEpoch*8+0),
				fmt.Sprintf("sess-%05d", lastEpoch*8+1),
				fmt.Sprintf("sess-%05d", lastEpoch*8+2),
				fmt.Sprintf("sess-%05d", lastEpoch*8+3),
			}

			filters := []struct {
				name  string
				build func(sinceNs, untilNs int64) RollupQuery
			}{
				{
					name: "unfiltered_redacted",
					build: func(sinceNs, untilNs int64) RollupQuery {
						return RollupQuery{
							SinceNs:       sinceNs,
							UntilNs:       untilNs,
							ForceColumnar: true,
							Scope:         &SecurityContext{RedactPayloads: true},
						}
					},
				},
				{
					name: "unfiltered_with_errdocs",
					build: func(sinceNs, untilNs int64) RollupQuery {
						return RollupQuery{
							SinceNs:       sinceNs,
							UntilNs:       untilNs,
							ForceColumnar: true,
						}
					},
				},
				{
					name: "repo",
					build: func(sinceNs, untilNs int64) RollupQuery {
						return RollupQuery{
							SinceNs:       sinceNs,
							UntilNs:       untilNs,
							Repo:          "snissn/gomap",
							ForceColumnar: true,
							Scope:         &SecurityContext{RedactPayloads: true},
						}
					},
				},
				{
					name: "agent_sessions_in",
					build: func(sinceNs, untilNs int64) RollupQuery {
						return RollupQuery{
							SinceNs:       sinceNs,
							UntilNs:       untilNs,
							AgentSessions: targetSessions,
							ForceColumnar: true,
							Scope:         &SecurityContext{RedactPayloads: true},
						}
					},
				},
				{
					name: "engine_rls_tenant",
					build: func(sinceNs, untilNs int64) RollupQuery {
						return RollupQuery{
							SinceNs:       sinceNs,
							UntilNs:       untilNs,
							ForceColumnar: true,
							Scope:         &SecurityContext{TenantID: "tenant-alpha", RedactPayloads: true},
						}
					},
				},
			}

			for _, win := range windows {
				sinceNs := base.Add(-win.dur).UnixNano()
				untilNs := base.Add(time.Minute).UnixNano()

				for _, flt := range filters {
					// Run unfiltered_with_errdocs only on 30d to keep suite crisp while exposing error_doc_fetch cost.
					if flt.name == "unfiltered_with_errdocs" && win.name != "30d" {
						continue
					}
					subName := fmt.Sprintf("Rollup/%s/%s", win.name, flt.name)
					b.Run(subName, func(b *testing.B) {
						q := flt.build(sinceNs, untilNs)
						var lastStats collections.ColumnarBatchScanStats
						hook := func(st collections.ColumnarBatchScanStats) { lastStats = st }
						onColumnarScanStats.Store(&hook)
						defer onColumnarScanStats.Store(nil)

						// Warm-up + correctness/pushdown verification.
						warm, err := ts.ComputeRollups(ctx, q)
						if err != nil {
							b.Fatalf("warm ComputeRollups(%s): %v", subName, err)
						}
						if !warm.ColumnarAggUsed {
							b.Fatalf("%s expected ColumnarAggUsed=true, got path=%q", subName, warm.ExecutionPath)
						}
						if warm.Truncated {
							b.Fatalf("%s expected Truncated=false, got truncated=true (spans=%d)", subName, warm.TotalSpans)
						}

						durs := make([]time.Duration, 0, b.N)
						var last TraceRollups
						b.ReportAllocs()
						b.ResetTimer()
						for i := 0; i < b.N; i++ {
							t0 := time.Now()
							last, err = ts.ComputeRollups(ctx, q)
							durs = append(durs, time.Since(t0))
							if err != nil {
								b.Fatalf("ComputeRollups(%s): %v", subName, err)
							}
						}
						b.StopTimer()
						reportBenchLatencyAndStats(b, durs, lastStats, last.DocFetches, last.TotalSpans)
					})
				}
			}

			since30d := base.Add(-30 * 24 * time.Hour).UnixNano()
			until30d := base.Add(time.Minute).UnixNano()

			// Prototype: pure columnar rollup sort.Slice vs O(1)-memory latency sketch.
			for _, useSketch := range []bool{false, true} {
				name := "Prototype/30d/sort_slice"
				if useSketch {
					name = "Prototype/30d/log_hist_sketch"
				}
				b.Run(name, func(b *testing.B) {
					durs := make([]time.Duration, 0, b.N)
					var lastStats collections.ColumnarBatchScanStats
					var lastSpans int
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						t0 := time.Now()
						spans, _, _, stats, err := protoColumnarRollup(ctx, ts, since30d, until30d, useSketch)
						durs = append(durs, time.Since(t0))
						if err != nil {
							b.Fatalf("%s: %v", name, err)
						}
						lastSpans = spans
						lastStats = stats
					}
					b.StopTimer()
					reportBenchLatencyAndStats(b, durs, lastStats, 0, lastSpans)
				})
			}

			// Prototype: native columnar hourly (720 buckets) and daily (30 buckets) timeseries
			// with full TimeseriesPoint materialization and per-bucket p50/p95 quantile extraction.
			for _, tsCase := range []struct {
				name   string
				stepNs int64
			}{
				{name: "Prototype/30d/timeseries_hourly", stepNs: hourNs},
				{name: "Prototype/30d/timeseries_daily", stepNs: 24 * hourNs},
			} {
				b.Run(tsCase.name, func(b *testing.B) {
					durs := make([]time.Duration, 0, b.N)
					var lastStats collections.ColumnarBatchScanStats
					var lastSpans int
					var lastPoints []TimeseriesPoint
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						t0 := time.Now()
						points, spans, stats, err := protoColumnarTimeseries(ctx, ts, since30d, until30d, tsCase.stepNs)
						durs = append(durs, time.Since(t0))
						if err != nil {
							b.Fatalf("%s: %v", tsCase.name, err)
						}
						lastPoints = points
						lastSpans = spans
						lastStats = stats
					}
					b.StopTimer()
					benchTimeseriesSink = lastPoints
					if len(lastPoints) == 0 {
						b.Fatalf("%s returned 0 points", tsCase.name)
					}
					populated := 0
					for _, pt := range lastPoints {
						if pt.Spans > 0 {
							populated++
							if pt.T == "" || pt.LatencySamples == 0 || pt.P50LatencyMs <= 0 || pt.P95LatencyMs < pt.P50LatencyMs {
								b.Fatalf("%s invalid materialized point: %+v", tsCase.name, pt)
							}
						}
					}
					if populated == 0 {
						b.Fatalf("%s returned no populated points", tsCase.name)
					}
					reportBenchLatencyAndStats(b, durs, lastStats, 0, lastSpans)
				})
			}
		})
	}
}

// BenchmarkTraceTimeseriesColumnar benchmarks the production native columnar
// TraceStore.ComputeTimeseries API across 50k, 250k, and 1M spans for 7d hourly
// and 30d daily windows (unfiltered, grouped by model, agentSessions IN, and
// Engine RLS tenant).
//
// Run on leased compute (host111/host171):
//
//	GOWORK=off go test -run=^$ -bench=BenchmarkTraceTimeseriesColumnar -benchmem -count=5 -timeout=20m ./internal/traces
func BenchmarkTraceTimeseriesColumnar(b *testing.B) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	corpora := parseColumnarBenchSizes()

	for _, corpus := range corpora {
		b.Run(corpus.label, func(b *testing.B) {
			ts, cleanup := openOrBuildColumnarBenchStore(b, corpus.totalSpans, base)
			defer cleanup()

			lastEpoch := max((corpus.totalSpans-1)/4000, 0)
			targetSessions := []string{
				fmt.Sprintf("sess-%05d", lastEpoch*8+0),
				fmt.Sprintf("sess-%05d", lastEpoch*8+1),
				fmt.Sprintf("sess-%05d", lastEpoch*8+2),
				fmt.Sprintf("sess-%05d", lastEpoch*8+3),
			}

			since7d := base.Add(-7 * 24 * time.Hour).UnixNano()
			since30d := base.Add(-30 * 24 * time.Hour).UnixNano()
			untilNs := base.Add(time.Minute).UnixNano()

			cases := []struct {
				name string
				q    TimeseriesQuery
			}{
				{
					name: "7d/hour/unfiltered",
					q: TimeseriesQuery{
						RollupQuery: RollupQuery{SinceNs: since7d, UntilNs: untilNs},
						Step:        "hour",
					},
				},
				{
					name: "7d/hour/group_by_model",
					q: TimeseriesQuery{
						RollupQuery: RollupQuery{SinceNs: since7d, UntilNs: untilNs},
						Step:        "hour",
						GroupBy:     "model",
					},
				},
				{
					name: "30d/day/unfiltered",
					q: TimeseriesQuery{
						RollupQuery: RollupQuery{SinceNs: since30d, UntilNs: untilNs},
						Step:        "day",
					},
				},
				{
					name: "30d/day/group_by_model",
					q: TimeseriesQuery{
						RollupQuery: RollupQuery{SinceNs: since30d, UntilNs: untilNs},
						Step:        "day",
						GroupBy:     "model",
					},
				},
				{
					name: "30d/day/agent_sessions_in",
					q: TimeseriesQuery{
						RollupQuery: RollupQuery{SinceNs: since30d, UntilNs: untilNs, AgentSessions: targetSessions},
						Step:        "day",
					},
				},
				{
					name: "30d/day/engine_rls_tenant",
					q: TimeseriesQuery{
						RollupQuery: RollupQuery{SinceNs: since30d, UntilNs: untilNs, Scope: &SecurityContext{TenantID: "tenant-alpha"}},
						Step:        "day",
					},
				},
			}

			for _, tc := range cases {
				b.Run(tc.name, func(b *testing.B) {
					var lastStats collections.ColumnarBatchScanStats
					hook := func(st collections.ColumnarBatchScanStats) { lastStats = st }
					onColumnarScanStats.Store(&hook)
					defer onColumnarScanStats.Store(nil)

					warm, err := ts.ComputeTimeseries(ctx, tc.q)
					if err != nil {
						b.Fatalf("warm ComputeTimeseries(%s): %v", tc.name, err)
					}
					if !warm.Complete || len(warm.Series) == 0 {
						b.Fatalf("warm ComputeTimeseries(%s) incomplete/empty: %+v", tc.name, warm)
					}

					durs := make([]time.Duration, 0, b.N)
					var last Timeseries
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						t0 := time.Now()
						last, err = ts.ComputeTimeseries(ctx, tc.q)
						durs = append(durs, time.Since(t0))
						if err != nil {
							b.Fatalf("ComputeTimeseries(%s): %v", tc.name, err)
						}
					}
					b.StopTimer()
					var totalSpans int64
					for _, s := range last.Series {
						for _, pt := range s.Points {
							totalSpans += pt.Spans
						}
					}
					reportBenchLatencyAndStats(b, durs, lastStats, 0, int(totalSpans))
				})
			}
		})
	}
}

func aclBenchSpanCount() int {
	if raw := strings.TrimSpace(os.Getenv("TREEDB_TRACES_BENCH_SPANS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1000 {
			return n
		}
	}
	return 250000
}

func generateACLBenchBatch(base time.Time, startSeq, count, totalSpans int) []SpanRecord {
	repos := []string{"snissn/gomap", "snissn/treedb-repo-mcp", "snissn/treedb-site", "snissn/treedb-bench"}
	clients := []string{"agy", "codex", "claude"}
	models := []string{"claude-sonnet-4-6", "gpt-5", "gemini-2.5-pro"}
	tenants := []string{"tenant-alpha", "tenant-beta"}
	errTypes := []string{"timeout", "rate_limit", "context_length", "tool_failure"}
	ops := []string{"chat", "execute_tool", "agent.turn"}

	// Realistic multi-group ACL distribution:
	//   - team-rare-sec appears on ~2% of spans (1 in 50)
	//   - team-eng-core appears on ~10% of spans (1 in 10)
	//   - remaining spans hold 1-2 department/team groups or no ACL groups
	baseGroups := []string{
		"Team-Platform", "Team-Infra", "Team-Data", "Team-Product",
		"Team-ML", "Team-Growth", "Team-Billing", "Team-Support",
	}

	const windowSpan = 30 * 24 * time.Hour
	out := make([]SpanRecord, count)
	for i := 0; i < count; i++ {
		seq := startSeq + i
		frac := float64(seq) / float64(max(totalSpans-1, 1))
		ts := base.Add(-windowSpan + time.Duration(frac*float64(windowSpan)))

		var acls []string
		switch {
		case seq%50 == 0:
			acls = []string{"Team-Rare-Sec", baseGroups[seq%len(baseGroups)]}
		case seq%10 == 0:
			acls = []string{"Team-Eng-Core", baseGroups[(seq/10)%len(baseGroups)]}
		case seq%7 != 0:
			acls = []string{baseGroups[seq%len(baseGroups)]}
		}

		status := "ok"
		errType := ""
		errMsg := ""
		if seq%20 == 0 {
			status = "error"
			errType = errTypes[(seq/20)%len(errTypes)]
			errMsg = fmt.Sprintf("acl bench error kind=%s shard=%d", errType, seq%12)
		}

		out[i] = SpanRecord{
			TraceID:           fmt.Sprintf("tr-%07d", seq/3),
			SpanID:            fmt.Sprintf("sp-%07d", seq),
			SessionID:         fmt.Sprintf("sess-%05d", seq%500),
			AgentID:           fmt.Sprintf("agent-%02d", seq%16),
			Client:            clients[seq%len(clients)],
			Host:              "bench-host",
			Repo:              repos[seq%len(repos)],
			OpName:            ops[seq%len(ops)],
			Provider:          "anthropic",
			Model:             models[seq%len(models)],
			Status:            status,
			ErrorType:         errType,
			ErrorMessage:      errMsg,
			StartNs:           ts.UnixNano(),
			DurationMs:        int64(20 + (seq*73)%2400),
			InputTokens:       int64(800 + (seq%40)*50),
			OutputTokens:      int64(150 + (seq%25)*20),
			ReasoningTokens:   int64((seq % 6) * 40),
			CacheReadTokens:   int64(400 + (seq%30)*40),
			CacheCreateTokens: int64((seq % 5) * 30),
			CostUSD:           0.002 + float64(seq%20)*0.00075,
			TenantID:          tenants[seq%len(tenants)],
			ACLGroups:         acls,
		}
	}
	return out
}

func openOrBuildACLBenchStore(b *testing.B, label string, disableColumnar bool, totalSpans int, base time.Time) (*TraceStore, func()) {
	b.Helper()
	ctx := context.Background()
	opts := TraceStoreOptions{
		DisableColumnar: disableColumnar,
		EnableBM25:      false,
		EnableEngineRLS: true,
	}

	cacheRoot := strings.TrimSpace(os.Getenv("TREEDB_TRACES_BENCH_CACHE_DIR"))
	var dir string
	if cacheRoot != "" {
		dir = filepath.Join(cacheRoot, fmt.Sprintf("acl-bench-%s-%d", label, totalSpans))
		readyMarker := filepath.Join(dir, ".ready")
		if _, err := os.Stat(readyMarker); err == nil {
			ts, err := OpenTraceStore(dir, opts)
			if err != nil {
				b.Fatalf("OpenTraceStore cached(%s): %v", dir, err)
			}
			return ts, func() { _ = ts.Close() }
		}
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	} else {
		dir = filepath.Join(b.TempDir(), fmt.Sprintf("acl-bench-%s-%d", label, totalSpans))
	}

	ts, err := OpenTraceStore(dir, opts)
	if err != nil {
		b.Fatalf("OpenTraceStore(%s): %v", dir, err)
	}
	const batchSize = 2000
	for off := 0; off < totalSpans; off += batchSize {
		n := min(batchSize, totalSpans-off)
		batch := generateACLBenchBatch(base, off, n, totalSpans)
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			_ = ts.Close()
			b.Fatalf("WriteSpans(off=%d): %v", off, err)
		}
	}
	if err := ts.SyncDurable(); err != nil {
		_ = ts.Close()
		b.Fatalf("SyncDurable: %v", err)
	}
	if !disableColumnar {
		if _, err := ts.CompactColumnParts(ctx); err != nil {
			_ = ts.Close()
			b.Fatalf("CompactColumnParts: %v", err)
		}
		if err := ts.SyncDurable(); err != nil {
			_ = ts.Close()
			b.Fatalf("SyncDurable post-compact: %v", err)
		}
	}
	if cacheRoot != "" {
		_ = os.WriteFile(filepath.Join(dir, ".ready"), []byte("ok\n"), 0o644)
	}
	return ts, func() { _ = ts.Close() }
}

// BenchmarkTraceACLGroupsColumnarVsRowScan compares native dictionary-encoded
// acl_groups string_list columnar pushdown against DisableColumnar=true
// row-scan across ComputeRollups, ComputeTimeseries, ListIssues, and ListTraces
// on 250k spans (override via TREEDB_TRACES_BENCH_SPANS).
//
// Run on leased compute (host111/host171):
//
//	GOWORK=off go test -run=^$ -bench=BenchmarkTraceACLGroups -benchmem -count=5 -timeout=20m ./internal/traces
func BenchmarkTraceACLGroupsColumnarVsRowScan(b *testing.B) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	totalSpans := aclBenchSpanCount()
	since30d := base.Add(-30 * 24 * time.Hour).UnixNano()
	since24h := base.Add(-24 * time.Hour).UnixNano()
	untilNs := base.Add(time.Hour).UnixNano()

	modes := []struct {
		name            string
		disableColumnar bool
	}{
		{name: "row_scan", disableColumnar: true},
		{name: "columnar", disableColumnar: false},
	}

	aclScope := &SecurityContext{ACLGroups: []string{"team-rare-sec"}}
	aclRedactedScope := &SecurityContext{ACLGroups: []string{"team-rare-sec"}, RedactPayloads: true}

	for _, mode := range modes {
		b.Run(mode.name, func(b *testing.B) {
			ts, cleanup := openOrBuildACLBenchStore(b, mode.name, mode.disableColumnar, totalSpans, base)
			defer cleanup()

			b.Run("ComputeRollups/30d", func(b *testing.B) {
				q := RollupQuery{SinceNs: since30d, UntilNs: untilNs, Scope: aclRedactedScope}
				var lastStats collections.ColumnarBatchScanStats
				hook := func(st collections.ColumnarBatchScanStats) { lastStats = st }
				onColumnarScanStats.Store(&hook)
				defer onColumnarScanStats.Store(nil)

				warm, err := ts.ComputeRollups(ctx, q)
				if err != nil {
					b.Fatalf("warm ComputeRollups: %v", err)
				}
				if !mode.disableColumnar && !warm.ColumnarAggUsed {
					b.Fatalf("expected ColumnarAggUsed=true, got path=%q", warm.ExecutionPath)
				}

				durs := make([]time.Duration, 0, b.N)
				var last TraceRollups
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					t0 := time.Now()
					last, err = ts.ComputeRollups(ctx, q)
					durs = append(durs, time.Since(t0))
					if err != nil {
						b.Fatalf("ComputeRollups: %v", err)
					}
				}
				b.StopTimer()
				reportBenchLatencyAndStats(b, durs, lastStats, last.DocFetches, last.TotalSpans)
			})

			b.Run("ComputeRollups/24h", func(b *testing.B) {
				q := RollupQuery{SinceNs: since24h, UntilNs: untilNs, Scope: aclRedactedScope}
				var lastStats collections.ColumnarBatchScanStats
				hook := func(st collections.ColumnarBatchScanStats) { lastStats = st }
				onColumnarScanStats.Store(&hook)
				defer onColumnarScanStats.Store(nil)

				warm, err := ts.ComputeRollups(ctx, q)
				if err != nil {
					b.Fatalf("warm ComputeRollups(24h): %v", err)
				}
				if !mode.disableColumnar && !warm.ColumnarAggUsed {
					b.Fatalf("expected ColumnarAggUsed=true on 24h ACLGroups, got path=%q", warm.ExecutionPath)
				}

				durs := make([]time.Duration, 0, b.N)
				var last TraceRollups
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					t0 := time.Now()
					last, err = ts.ComputeRollups(ctx, q)
					durs = append(durs, time.Since(t0))
					if err != nil {
						b.Fatalf("ComputeRollups(24h): %v", err)
					}
				}
				b.StopTimer()
				reportBenchLatencyAndStats(b, durs, lastStats, last.DocFetches, last.TotalSpans)
			})

			b.Run("ComputeTimeseries/30d_day", func(b *testing.B) {
				q := TimeseriesQuery{
					RollupQuery: RollupQuery{SinceNs: since30d, UntilNs: untilNs, Scope: aclScope},
					Step:        "day",
				}
				var lastStats collections.ColumnarBatchScanStats
				hook := func(st collections.ColumnarBatchScanStats) { lastStats = st }
				onColumnarScanStats.Store(&hook)
				defer onColumnarScanStats.Store(nil)

				if _, err := ts.ComputeTimeseries(ctx, q); err != nil {
					b.Fatalf("warm ComputeTimeseries: %v", err)
				}

				durs := make([]time.Duration, 0, b.N)
				var last Timeseries
				var err error
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					t0 := time.Now()
					last, err = ts.ComputeTimeseries(ctx, q)
					durs = append(durs, time.Since(t0))
					if err != nil {
						b.Fatalf("ComputeTimeseries: %v", err)
					}
				}
				b.StopTimer()
				var spans int64
				for _, ser := range last.Series {
					for _, pt := range ser.Points {
						spans += pt.Spans
					}
				}
				reportBenchLatencyAndStats(b, durs, lastStats, 0, int(spans))
			})

			b.Run("ListIssues/30d", func(b *testing.B) {
				q := IssueQuery{
					RollupQuery: RollupQuery{
						SinceNs: since30d,
						UntilNs: untilNs,
						Scope:   aclScope,
					},
					Step:  "day",
					Limit: 20,
				}
				var lastStats collections.ColumnarBatchScanStats
				if _, err := ts.ListIssues(ctx, q); err != nil {
					b.Fatalf("warm ListIssues: %v", err)
				}

				durs := make([]time.Duration, 0, b.N)
				var last IssueList
				var err error
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					t0 := time.Now()
					last, err = ts.ListIssues(ctx, q)
					durs = append(durs, time.Since(t0))
					if err != nil {
						b.Fatalf("ListIssues: %v", err)
					}
				}
				b.StopTimer()
				reportBenchLatencyAndStats(b, durs, lastStats, 0, last.Total)
			})

			b.Run("ListTraces/limit50", func(b *testing.B) {
				q := ListTracesQuery{
					SinceNs: since30d,
					UntilNs: untilNs,
					Limit:   50,
					Scope:   aclScope,
				}
				warm, err := ts.ListTraces(ctx, q)
				if err != nil {
					b.Fatalf("warm ListTraces: %v", err)
				}
				if !mode.disableColumnar && warm.ExecutionPath != ExecutionPathColumnarTopK {
					b.Fatalf("expected ExecutionPath=%q, got %q", ExecutionPathColumnarTopK, warm.ExecutionPath)
				}

				durs := make([]time.Duration, 0, b.N)
				var last ListTracesResult
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					t0 := time.Now()
					last, err = ts.ListTraces(ctx, q)
					durs = append(durs, time.Since(t0))
					if err != nil {
						b.Fatalf("ListTraces: %v", err)
					}
				}
				b.StopTimer()
				var emptyStats collections.ColumnarBatchScanStats
				reportBenchLatencyAndStats(b, durs, emptyStats, last.ScannedSpans, len(last.Traces))
			})
		})
	}
}
