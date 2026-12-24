package traces

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func listBenchSpanCount() int {
	if raw := strings.TrimSpace(os.Getenv("TREEDB_LIST_BENCH_SPANS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1000 {
			return n
		}
	}
	return 250_000
}

// generateRealisticMultiSpanStore builds a realistic 30-day multi-span trace
// store with interleaved agent traces:
//   - ~55% internal plumbing traces (1-2 spans each)
//   - ~38% standard agent turns (6-18 spans each: root + chats + tool calls)
//   - ~7% long multi-turn sessions (40-60 spans each, interleaved across minutes)
//
// Dimensions include both common (~20-25%) and sparse (~2%) repos, agents, and
// models so both high- and low-selectivity ListTraces queries are honestly tested.
func generateRealisticMultiSpanStore(tb testing.TB, dir string, totalSpans int, base time.Time) (*TraceStore, int) {
	tb.Helper()
	ctx := context.Background()
	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		DisableColumnar: false,
		EnableBM25:      false,
	})
	if err != nil {
		tb.Fatalf("OpenTraceStore: %v", err)
	}

	rng := rand.New(rand.NewSource(9412026))
	commonRepos := []string{
		"tree-db/treedb",
		"tree-db/treedb-repo-mcp",
		"tree-db/treedb-bench",
		"tree-db/treedb-site",
		"tree-db/treedb-cluster",
	}
	const sparseRepo = "tree-db/sparse-audit-repo"
	commonAgents := []string{
		"agent-00", "agent-01", "agent-02", "agent-03",
		"agent-04", "agent-05", "agent-06", "agent-07",
	}
	const sparseAgent = "agent-sparse-99"
	commonModels := []string{
		"claude-sonnet-4-6",
		"gpt-5",
		"gemini-2.5-pro",
		"claude-opus-4-6",
	}
	const sparseModel = "o3-pro-sparse"
	clients := []string{"claude", "codex", "agy"}
	tools := []string{"search_code", "read_file", "edit_file", "run_command", "find_symbol"}
	errTypes := []string{"timeout", "rate_limit", "tool_failure", "context_length"}

	promptPad := strings.Repeat("Investigate TreeDB B+Tree page split, value-log pointer reachability, and columnar zone-map pruning. ", 5)
	outputPad := strings.Repeat("Completed span projection verification and bounded metadata decode check. ", 4)

	const windowSpan = 30 * 24 * time.Hour

	type traceSpec struct {
		traceID    string
		sessionID  string
		agentID    string
		client     string
		repo       string
		model      string
		isInternal bool
		total      int
		emitted    int
		baseTime   time.Time
		stepDur    time.Duration
	}

	var active []*traceSpec
	batch := make([]SpanRecord, 0, 2000)
	flushBatch := func() {
		if len(batch) == 0 {
			return
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			_ = ts.Close()
			tb.Fatalf("WriteSpans: %v", err)
		}
		batch = batch[:0]
	}

	traceSeq := 0
	emittedSpans := 0
	nextTrace := func(curTime time.Time) *traceSpec {
		traceSeq++
		r := rng.Intn(100)
		var isInternal bool
		var spanCnt int
		var stepDur time.Duration
		switch {
		case r < 55:
			isInternal = true
			spanCnt = 1 + rng.Intn(2)
			stepDur = 50 * time.Millisecond
		case r < 93:
			isInternal = false
			spanCnt = 6 + rng.Intn(13)
			stepDur = 2 * time.Second
		default:
			isInternal = false
			spanCnt = 40 + rng.Intn(21)
			stepDur = 8 * time.Second
		}
		repo := commonRepos[rng.Intn(len(commonRepos))]
		if traceSeq%50 == 0 {
			repo = sparseRepo
		}
		agent := commonAgents[rng.Intn(len(commonAgents))]
		if traceSeq%50 == 1 {
			agent = sparseAgent
		}
		model := commonModels[rng.Intn(len(commonModels))]
		if traceSeq%50 == 2 {
			model = sparseModel
		}
		return &traceSpec{
			traceID:    fmt.Sprintf("tr-%07d", traceSeq),
			sessionID:  fmt.Sprintf("sess-%05d", traceSeq/4),
			agentID:    agent,
			client:     clients[traceSeq%len(clients)],
			repo:       repo,
			model:      model,
			isInternal: isInternal,
			total:      spanCnt,
			baseTime:   curTime,
			stepDur:    stepDur,
		}
	}

	const targetActive = 12
	for emittedSpans < totalSpans {
		frac := float64(emittedSpans) / float64(max(totalSpans-1, 1))
		curTime := base.Add(-windowSpan + time.Duration(frac*float64(windowSpan)))
		for len(active) < targetActive && emittedSpans+len(active) < totalSpans {
			active = append(active, nextTrace(curTime))
		}
		idx := rng.Intn(len(active))
		tr := active[idx]
		spIdx := tr.emitted
		tr.emitted++
		emittedSpans++

		startTime := curTime.Add(time.Duration(spIdx) * tr.stepDur)
		if startTime.After(base) {
			startTime = base.Add(-time.Duration(rng.Intn(1000)) * time.Microsecond)
		}
		parentID := ""
		if spIdx > 0 {
			parentID = fmt.Sprintf("%s-sp-000", tr.traceID)
		}
		rec := SpanRecord{
			TraceID:      tr.traceID,
			SpanID:       fmt.Sprintf("%s-sp-%03d", tr.traceID, spIdx),
			ParentSpanID: parentID,
			SessionID:    tr.sessionID,
			AgentID:      tr.agentID,
			Client:       tr.client,
			Host:         "bench-host",
			Repo:         tr.repo,
			Status:       "ok",
			StartNs:      startTime.UnixNano(),
			DurationMs:   int64(5 + rng.Intn(1200)),
		}
		if tr.isInternal {
			rec.OpName = "fs.read_file"
			rec.DurationMs = int64(1 + rng.Intn(15))
		} else {
			if spIdx == 0 {
				rec.OpName = "agent.turn"
				rec.Provider = "anthropic"
				rec.Model = tr.model
				rec.InputText = promptPad
			} else if spIdx%3 == 1 {
				rec.OpName = "chat"
				rec.Provider = "anthropic"
				rec.Model = tr.model
				rec.InputTokens = int64(500 + rng.Intn(4000))
				rec.OutputTokens = int64(100 + rng.Intn(1200))
				rec.CacheReadTokens = int64(200 + rng.Intn(2000))
				rec.CostUSD = 0.001 + float64(rng.Intn(20))*0.0005
				rec.InputText = promptPad
				rec.OutputText = outputPad
			} else {
				rec.OpName = "execute_tool"
				rec.ToolName = tools[spIdx%len(tools)]
				rec.ToolArgsJSON = `{"path":"internal/traces/query.go","limit":50}`
			}
			if rng.Intn(20) == 0 {
				rec.Status = "error"
				rec.ErrorType = errTypes[rng.Intn(len(errTypes))]
				rec.ErrorMessage = fmt.Sprintf("error %s on %s", rec.ErrorType, rec.SpanID)
			}
		}

		batch = append(batch, rec)
		if len(batch) >= 2000 {
			flushBatch()
		}
		if tr.emitted >= tr.total {
			active[idx] = active[len(active)-1]
			active = active[:len(active)-1]
		}
	}
	flushBatch()

	if err := ts.SyncDurable(); err != nil {
		_ = ts.Close()
		tb.Fatalf("SyncDurable: %v", err)
	}
	if _, err := ts.CompactColumnParts(ctx); err != nil {
		_ = ts.Close()
		tb.Fatalf("CompactColumnParts: %v", err)
	}
	return ts, traceSeq
}

func percentileDuration(samples []time.Duration, pct float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]time.Duration(nil), samples...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(math.Ceil(pct/100.0*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// BenchmarkListTraces_NativeScale benchmarks production native ListTraces
// across pages 1..5 on realistic 250k-1M multi-span stores (unfiltered,
// hide_internal, cursor & offset pagination, common/sparse repo/agent/model
// filters, and 7d/30d windows), reporting p50/p95 ms/page, B/op, and allocs/op.
//
// Run on leased compute:
//
//	TREEDB_LIST_BENCH_SPANS=250000 GOWORK=off go test -v -run=^$ -bench=BenchmarkListTraces_NativeScale -benchmem -benchtime=5x -timeout=20m ./internal/traces
func BenchmarkListTraces_NativeScale(b *testing.B) {
	ctx := context.Background()
	totalSpans := listBenchSpanCount()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	dir := b.TempDir()
	tPopulate := time.Now()
	ts, traceCount := generateRealisticMultiSpanStore(b, dir, totalSpans, base)
	b.Cleanup(func() { _ = ts.Close() })
	b.Logf("Corpus ready: spans=%d traces=%d avg_spans_per_trace=%.2f populate=%s",
		totalSpans, traceCount, float64(totalSpans)/float64(max(traceCount, 1)), time.Since(tPopulate).Round(time.Millisecond))

	type workload struct {
		name      string
		baseQuery ListTracesQuery
		useOffset bool
	}
	workloads := []workload{
		{name: "unfiltered_cursor", baseQuery: ListTracesQuery{Limit: 50}},
		{name: "unfiltered_offset", baseQuery: ListTracesQuery{Limit: 50}, useOffset: true},
		{name: "hide_internal_cursor", baseQuery: ListTracesQuery{Limit: 50, HideInternal: true}},
		{name: "hide_internal_offset", baseQuery: ListTracesQuery{Limit: 50, HideInternal: true}, useOffset: true},
		{name: "repo_common_cursor", baseQuery: ListTracesQuery{Limit: 50, Repo: "tree-db/treedb"}},
		{name: "repo_sparse_cursor", baseQuery: ListTracesQuery{Limit: 50, Repo: "tree-db/sparse-audit-repo"}},
		{name: "agent_sparse_cursor", baseQuery: ListTracesQuery{Limit: 50, AgentID: "agent-sparse-99"}},
		{name: "model_common_cursor", baseQuery: ListTracesQuery{Limit: 50, Model: "claude-sonnet-4-6"}},
		{name: "window_7d_cursor", baseQuery: ListTracesQuery{Limit: 50, SinceNs: base.Add(-7 * 24 * time.Hour).UnixNano()}},
		{name: "window_30d_cursor", baseQuery: ListTracesQuery{Limit: 50, SinceNs: base.Add(-30 * 24 * time.Hour).UnixNano()}},
	}

	const pages = 5
	for _, wl := range workloads {
		b.Run(wl.name, func(b *testing.B) {
			b.ReportAllocs()
			pageLatencies := make([]time.Duration, 0, b.N*pages)
			var totalScanned int64
			var lastPath string

			b.ResetTimer()
			for iter := 0; iter < b.N; iter++ {
				q := wl.baseQuery
				for p := 0; p < pages; p++ {
					if wl.useOffset {
						q.Offset = p * q.Limit
					}
					t0 := time.Now()
					res, err := ts.ListTraces(ctx, q)
					lat := time.Since(t0)
					if err != nil {
						b.Fatalf("page %d: %v", p+1, err)
					}
					if len(res.Traces) == 0 {
						b.Fatalf("page %d returned 0 traces", p+1)
					}
					pageLatencies = append(pageLatencies, lat)
					totalScanned += int64(res.ScannedSpans)
					if res.ExecutionPath != "" {
						lastPath = res.ExecutionPath
					}
					if !wl.useOffset {
						if res.OlderUntil == "" {
							break
						}
						u, err := time.Parse(time.RFC3339Nano, res.OlderUntil)
						if err != nil {
							b.Fatalf("parse older_until %q: %v", res.OlderUntil, err)
						}
						q.UntilNs = u.UnixNano()
						q.AfterTraceID = res.OlderAfter
					}
				}
			}
			b.StopTimer()
			p50 := percentileDuration(pageLatencies, 50)
			p95 := percentileDuration(pageLatencies, 95)
			b.ReportMetric(float64(p50.Microseconds())/1000.0, "p50_ms/page")
			b.ReportMetric(float64(p95.Microseconds())/1000.0, "p95_ms/page")
			if len(pageLatencies) > 0 {
				b.ReportMetric(float64(totalScanned)/float64(len(pageLatencies)), "scanned/page")
			}
			if lastPath == "" {
				lastPath = "start_ns_desc"
			}
			b.Logf("%s path=%s p50=%.2fms p95=%.2fms avg_scanned=%.0f",
				wl.name, lastPath, float64(p50.Microseconds())/1000.0, float64(p95.Microseconds())/1000.0,
				float64(totalScanned)/float64(max(len(pageLatencies), 1)))
		})
	}
}
