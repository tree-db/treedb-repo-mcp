package traces

import (
	"context"
	"crypto/rand"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	defaultWedgeBenchSpans = 50000
	wedgeBenchBatchSize    = 500
)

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
			rowCheck.P50LatencyMs != colCheck.P50LatencyMs ||
			rowCheck.P95LatencyMs != colCheck.P95LatencyMs {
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
