package traces

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"sort"
	"testing"
	"time"
	"unsafe"

	"treedb.dev/collections"
)

func assertTimeseriesParity(t *testing.T, label string, got, want Timeseries) {
	t.Helper()
	if got.Step != want.Step || got.GroupBy != want.GroupBy || got.Complete != want.Complete {
		t.Fatalf("%s header mismatch: got=(step=%q group=%q complete=%v) want=(step=%q group=%q complete=%v)",
			label, got.Step, got.GroupBy, got.Complete, want.Step, want.GroupBy, want.Complete)
	}
	if got.LatencyErrorPct <= 0 || got.LatencyErrorPct > 1.0 {
		t.Fatalf("%s LatencyErrorPct=%v, want in (0, 1.0]", label, got.LatencyErrorPct)
	}
	if len(got.Series) != len(want.Series) {
		t.Fatalf("%s series len=%d, want %d", label, len(got.Series), len(want.Series))
	}
	for i := range want.Series {
		gs, ws := got.Series[i], want.Series[i]
		if gs.Key != ws.Key || gs.Other != ws.Other {
			t.Fatalf("%s series[%d] key/other=(%q,%v), want (%q,%v)", label, i, gs.Key, gs.Other, ws.Key, ws.Other)
		}
		if len(gs.Points) != len(ws.Points) {
			t.Fatalf("%s series[%d] points len=%d, want %d", label, i, len(gs.Points), len(ws.Points))
		}
		for j := range ws.Points {
			gp, wp := gs.Points[j], ws.Points[j]
			if gp.T != wp.T ||
				gp.Spans != wp.Spans ||
				gp.Traces != wp.Traces ||
				gp.ErrorSpans != wp.ErrorSpans ||
				gp.InputTokens != wp.InputTokens ||
				gp.OutputTokens != wp.OutputTokens ||
				gp.ReasoningTokens != wp.ReasoningTokens ||
				gp.CacheReadTokens != wp.CacheReadTokens ||
				gp.CacheCreateTokens != wp.CacheCreateTokens ||
				gp.CostEstimated != wp.CostEstimated ||
				gp.LatencySamples != wp.LatencySamples ||
				math.Abs(gp.CostUSD-wp.CostUSD) > 1e-9 {
				t.Fatalf("%s series[%d].Points[%d] mismatch:\n got=%+v\nwant=%+v", label, i, j, gp, wp)
			}
			if math.Abs(gp.P50LatencyMs-wp.P50LatencyMs) > 0.0101*math.Max(wp.P50LatencyMs, 1) {
				t.Fatalf("%s series[%d].Points[%d] P50=%v, want %v", label, i, j, gp.P50LatencyMs, wp.P50LatencyMs)
			}
			if math.Abs(gp.P95LatencyMs-wp.P95LatencyMs) > 0.0101*math.Max(wp.P95LatencyMs, 1) {
				t.Fatalf("%s series[%d].Points[%d] P95=%v, want %v", label, i, j, gp.P95LatencyMs, wp.P95LatencyMs)
			}
		}
	}
}

func TestLatencySketch_AccuracyAndMerge(t *testing.T) {
	// 1. Strict O(1) memory bound: <= 8 KiB per worker.
	if sz := unsafe.Sizeof(latencySketch{}); sz > 8*1024 {
		t.Fatalf("sizeof(latencySketch) = %d bytes, want <= 8192 bytes", sz)
	}

	// 2. Single-value relative error <= 1% across [1 ms, 30 days], and exact for [1, 127] ms.
	for ms := int64(1); ms <= 127; ms++ {
		if got := sketchBucketValue(sketchBucket(ms)); got != float64(ms) {
			t.Fatalf("exact small duration %d ms mapped to %v, want %d", ms, got, ms)
		}
	}
	max30dMs := int64(30 * 24 * time.Hour / time.Millisecond)
	for ms := int64(1); ms <= max30dMs; ms += 1 + ms/200 {
		got := sketchBucketValue(sketchBucket(ms))
		relErr := math.Abs(got-float64(ms)) / float64(ms)
		if relErr > 0.01+1e-12 {
			t.Fatalf("duration %d ms -> %v (relErr=%.4f%% > 1%%)", ms, got, relErr*100)
		}
	}

	// 3. Multi-worker Merge accuracy <= 1% on P50, P95, P99 across diverse distributions.
	rng := rand.New(rand.NewPCG(938, 1))
	distributions := map[string][]int64{
		"uniform_1_to_10000": func() []int64 {
			out := make([]int64, 20000)
			for i := range out {
				out[i] = 1 + rng.Int64N(10000)
			}
			return out
		}(),
		"lognormal_wide": func() []int64 {
			out := make([]int64, 20000)
			for i := range out {
				out[i] = 1 + int64(math.Exp(rng.Float64()*14))
			}
			return out
		}(),
		"bimodal_fast_and_slow": func() []int64 {
			out := make([]int64, 10000)
			for i := range out {
				if i%10 == 0 {
					out[i] = 5000 + rng.Int64N(50000)
				} else {
					out[i] = 5 + rng.Int64N(250)
				}
			}
			return out
		}(),
	}

	for name, vals := range distributions {
		t.Run(name, func(t *testing.T) {
			const workers = 4
			var sketches [workers]latencySketch
			var compacts [workers]compactLatencySketch
			for i, v := range vals {
				sketches[i%workers].Add(v)
				compacts[i%workers].Add(v)
			}
			// Ignore non-positive values.
			sketches[0].Add(0)
			sketches[0].Add(-50)
			compacts[0].Add(0)
			compacts[0].Add(-50)

			var merged latencySketch
			var mergedCompact compactLatencySketch
			for w := 0; w < workers; w++ {
				merged.Merge(&sketches[w])
				mergedCompact.Merge(&compacts[w])
			}
			if merged.Count() != int64(len(vals)) || mergedCompact.Count() != int64(len(vals)) {
				t.Fatalf("count mismatch: sketch=%d compact=%d want=%d", merged.Count(), mergedCompact.Count(), len(vals))
			}

			sorted := append([]int64(nil), vals...)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

			for _, p := range []float64{0.50, 0.95, 0.99} {
				exact := float64(percentileInt64(sorted, p))
				got := merged.Quantile(p)
				relErr := math.Abs(got-exact) / exact
				if relErr > 0.01+1e-12 {
					t.Fatalf("p%.0f got=%v exact=%v relErr=%.4f%% > 1%%", p*100, got, exact, relErr*100)
				}
			}
			p50, p95 := merged.Quantiles50And95()
			cp50, cp95 := mergedCompact.Quantiles50And95()
			if p50 != merged.Quantile(0.50) || p95 != merged.Quantile(0.95) || cp50 != p50 || cp95 != p95 {
				t.Fatalf("Quantiles50And95 mismatch: sketch=(%v,%v) compact=(%v,%v) single=(%v,%v)",
					p50, p95, cp50, cp95, merged.Quantile(0.50), merged.Quantile(0.95))
			}
		})
	}

	// 4. compactLatencySketch inline-only (<= 8 samples) & compactHashSet inline + table + hash 0.
	var smallA, smallB compactLatencySketch
	smallA.Add(10)
	smallA.Add(20)
	smallB.Add(30)
	smallB.Add(40)
	smallA.Merge(&smallB)
	if smallA.dense != nil || smallA.Count() != 4 {
		t.Fatalf("expected inline compactLatencySketch with 4 samples, got dense=%v count=%d", smallA.dense != nil, smallA.Count())
	}
	if p50, p95 := smallA.Quantiles50And95(); p50 != 20 || p95 != 40 {
		t.Fatalf("inline quantiles=(%v,%v), want (20,40)", p50, p95)
	}

	var hsA, hsB compactHashSet
	hsA.Add(0)
	hsA.Add(1)
	hsA.Add(1)
	if hsA.Len() != 2 || hsA.table != nil {
		t.Fatalf("inline hash set len=%d table=%v, want 2 nil", hsA.Len(), hsA.table != nil)
	}
	for i := uint64(0); i < 50; i++ {
		hsB.Add(i)
	}
	hsA.Merge(&hsB)
	if hsA.Len() != 50 {
		t.Fatalf("merged hash set len=%d, want 50", hsA.Len())
	}
}

func TestComputeTimeseries_NativeColumnarParity(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	// Open both row-scan and native columnar stores.
	rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-ts"), TraceStoreOptions{
		DisableColumnar: true,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore row: %v", err)
	}
	defer rowStore.Close()

	colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-ts"), TraceStoreOptions{
		DisableColumnar: false,
		EnableEngineRLS: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore col: %v", err)
	}
	defer colStore.Close()

	// Write 4 separate batches across 6 days so multiple columnar parts exist
	// for zone pruning (start_ns, tenant_id, session_id IN, PreFilter).
	repos := []string{"Tree-DB/TreeDB", "snissn/gomap", "org/alpha"}
	clients := []string{"codex", "Codex", "agy", "claude"}
	models := []string{"gpt-5", "claude-sonnet-4-6", "gemini-2.5-pro"}
	tenants := []string{"tenant-a", "tenant-b"}

	for batchIdx := 0; batchIdx < 4; batchIdx++ {
		batch := make([]SpanRecord, 0, 60)
		for i := 0; i < 60; i++ {
			seq := batchIdx*60 + i
			// Spread chronologically oldest -> newest across 6 days.
			age := time.Duration(6*24-seq/2) * time.Hour
			startNs := base.Add(-age + time.Duration(seq%60)*time.Minute).UnixNano()
			tenant := tenants[batchIdx%2]
			if seq%19 == 0 {
				tenant = tenants[1-(batchIdx%2)]
			}
			sessionID := fmt.Sprintf("sess-b%d-%02d", batchIdx, i%4)
			agentID := fmt.Sprintf("agent-%02d", seq%18) // > maxSeries (12) to exercise Other series
			if seq%5 == 0 {
				agentID = "" // session-only span without direct agent_id
			}
			status := "ok"
			errType := ""
			errMsg := ""
			if seq%9 == 0 {
				status = "error"
				errType = "timeout"
				errMsg = fmt.Sprintf("failure %d", seq)
			}
			costSrc := costReported
			if seq%11 == 0 {
				costSrc = costEstimated
			}
			batch = append(batch, SpanRecord{
				TraceID:           fmt.Sprintf("tr-%04d", seq/3),
				SpanID:            fmt.Sprintf("sp-%04d", seq),
				SessionID:         sessionID,
				AgentID:           agentID,
				Client:            clients[seq%len(clients)],
				Repo:              repos[seq%len(repos)],
				Model:             models[seq%len(models)],
				OpName:            "chat",
				Status:            status,
				ErrorType:         errType,
				ErrorMessage:      errMsg,
				StartNs:           startNs,
				DurationMs:        int64(20 + (seq*53)%2500),
				InputTokens:       int64(200 + (seq%10)*50),
				OutputTokens:      int64(50 + (seq%7)*10),
				ReasoningTokens:   int64((seq % 4) * 20),
				CacheReadTokens:   int64((seq % 8) * 30),
				CacheCreateTokens: int64((seq % 3) * 15),
				CostUSD:           0.005*float64(1+seq%15) + float64(seq%len(clients))*0.00025,
				CostSource:        costSrc,
				TenantID:          tenant,
			})
		}
		if _, err := rowStore.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("rowStore.WriteSpans(%d): %v", batchIdx, err)
		}
		if _, err := colStore.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("colStore.WriteSpans(%d): %v", batchIdx, err)
		}
	}

	sinceNs := base.Add(-7 * 24 * time.Hour).UnixNano()
	untilNs := base.Add(time.Hour).UnixNano()

	// 1. Full matrix of step x group_by x top_by.
	for _, step := range []string{"hour", "day"} {
		for _, groupBy := range []string{"", "client", "model", "repo", "agent"} {
			for _, topBy := range []string{"", "spans", "cost"} {
				if groupBy == "" && topBy != "" {
					continue
				}
				label := fmt.Sprintf("%s_by_%s_top_%s", step, groupBy, topBy)
				q := TimeseriesQuery{
					RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs},
					Step:        step,
					GroupBy:     groupBy,
					TopBy:       topBy,
				}
				want, err := rowStore.ComputeTimeseries(ctx, q)
				if err != nil {
					t.Fatalf("%s rowStore: %v", label, err)
				}
				got, err := colStore.ComputeTimeseries(ctx, q)
				if err != nil {
					t.Fatalf("%s colStore: %v", label, err)
				}
				assertTimeseriesParity(t, label, got, want)
				if groupBy == "agent" && (len(got.Series) != maxSeries+1 || !got.Series[maxSeries].Other) {
					t.Fatalf("%s expected %d series with trailing Other, got %d", label, maxSeries+1, len(got.Series))
				}
			}
		}
	}

	// 2. Standalone AgentSessions (ColumnZoneOpIn -> PartsPruned > 0) and AgentID || AgentSessions disjunction.
	var lastStats collections.ColumnarBatchScanStats
	hook := func(st collections.ColumnarBatchScanStats) { lastStats = st }
	onColumnarScanStats.Store(&hook)
	t.Cleanup(func() { onColumnarScanStats.Store(nil) })

	qSessIn := TimeseriesQuery{
		RollupQuery: RollupQuery{
			SinceNs:       sinceNs,
			UntilNs:       untilNs,
			AgentSessions: []string{"sess-b0-00", "sess-b0-01"},
		},
		Step: "day",
	}
	wantSessIn, err := rowStore.ComputeTimeseries(ctx, qSessIn)
	if err != nil {
		t.Fatalf("rowStore agentSessions IN: %v", err)
	}
	gotSessIn, err := colStore.ComputeTimeseries(ctx, qSessIn)
	if err != nil {
		t.Fatalf("colStore agentSessions IN: %v", err)
	}
	if lastStats.PartsPruned == 0 {
		t.Fatalf("expected PartsPruned > 0 for standalone AgentSessions IN (stats=%+v)", lastStats)
	}
	assertTimeseriesParity(t, "agent_sessions_in", gotSessIn, wantSessIn)

	qDisj := TimeseriesQuery{
		RollupQuery: RollupQuery{
			SinceNs:       sinceNs,
			UntilNs:       untilNs,
			AgentID:       "agent-01",
			AgentSessions: []string{"sess-b0-00"},
		},
		Step:    "day",
		GroupBy: "repo",
	}
	wantDisj, err := rowStore.ComputeTimeseries(ctx, qDisj)
	if err != nil {
		t.Fatalf("rowStore agent disjunction: %v", err)
	}
	gotDisj, err := colStore.ComputeTimeseries(ctx, qDisj)
	if err != nil {
		t.Fatalf("colStore agent disjunction: %v", err)
	}
	assertTimeseriesParity(t, "agent_id_or_sessions", gotDisj, wantDisj)

	// 3. Engine RLS: Scope.TenantID, context Principal, mixed-case AllowedRepos, RedactPayloads.
	qTenant := TimeseriesQuery{
		RollupQuery: RollupQuery{
			SinceNs: sinceNs,
			UntilNs: untilNs,
			Scope: &SecurityContext{
				TenantID:       "tenant-a",
				AllowedRepos:   []string{"tree-db/treedb"},
				RedactPayloads: true,
			},
		},
		Step:    "day",
		GroupBy: "model",
	}
	wantTenant, err := rowStore.ComputeTimeseries(ctx, qTenant)
	if err != nil {
		t.Fatalf("rowStore tenant+allowedRepos: %v", err)
	}
	gotTenant, err := colStore.ComputeTimeseries(ctx, qTenant)
	if err != nil {
		t.Fatalf("colStore tenant+allowedRepos: %v", err)
	}
	assertTimeseriesParity(t, "engine_rls_tenant_and_mixed_case_allowed_repos", gotTenant, wantTenant)

	ctxTenantB := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-b"})
	qPrincipal := TimeseriesQuery{
		RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs},
		Step:        "day",
	}
	wantPrincipal, err := rowStore.ComputeTimeseries(ctxTenantB, qPrincipal)
	if err != nil {
		t.Fatalf("rowStore ctx principal: %v", err)
	}
	gotPrincipal, err := colStore.ComputeTimeseries(ctxTenantB, qPrincipal)
	if err != nil {
		t.Fatalf("colStore ctx principal: %v", err)
	}
	assertTimeseriesParity(t, "engine_rls_ctx_principal", gotPrincipal, wantPrincipal)
	sumAll, _ := addPoints(mustComputeTimeseries(t, colStore, ctx, qPrincipal))
	sumB, _ := addPoints(gotPrincipal)
	if sumB.TotalSpans == 0 || sumB.TotalSpans >= sumAll.TotalSpans {
		t.Fatalf("expected strict tenant-b subset, got b=%d all=%d", sumB.TotalSpans, sumAll.TotalSpans)
	}

	// 4. Empty buckets / empty window behavior (single zero-filled series for GroupBy=="", empty Series for GroupBy!="").
	emptySince := base.Add(-20 * 24 * time.Hour).UnixNano()
	emptyUntil := base.Add(-18 * 24 * time.Hour).UnixNano()
	emptyUngrouped, err := colStore.ComputeTimeseries(ctx, TimeseriesQuery{
		RollupQuery: RollupQuery{SinceNs: emptySince, UntilNs: emptyUntil},
		Step:        "day",
	})
	if err != nil || !emptyUngrouped.Complete || len(emptyUngrouped.Series) != 1 || len(emptyUngrouped.Series[0].Points) != 3 {
		t.Fatalf("empty ungrouped timeseries=%+v err=%v, want 1 series with 3 zero points", emptyUngrouped, err)
	}
	for _, pt := range emptyUngrouped.Series[0].Points {
		if pt.Spans != 0 || pt.Traces != 0 || pt.P50LatencyMs != 0 {
			t.Fatalf("expected zero point in empty window, got %+v", pt)
		}
	}
	emptyGrouped, err := colStore.ComputeTimeseries(ctx, TimeseriesQuery{
		RollupQuery: RollupQuery{SinceNs: emptySince, UntilNs: emptyUntil},
		Step:        "day",
		GroupBy:     "model",
	})
	if err != nil || len(emptyGrouped.Series) != 0 {
		t.Fatalf("empty grouped timeseries=%+v err=%v, want 0 series", emptyGrouped, err)
	}

	// 5. Validation contract rejections (preserved verbatim for /api/traces/timeseries).
	for _, bad := range []TimeseriesQuery{
		{Step: ""},
		{Step: "week"},
		{Step: "hour", RollupQuery: RollupQuery{Window: 30 * 24 * time.Hour}},
		{Step: "day", RollupQuery: RollupQuery{SessionID: "s"}},
		{Step: "day", GroupBy: "tool"},
		{Step: "day", TopBy: "tokens"},
		{Step: "day", RollupQuery: RollupQuery{SinceNs: base.UnixNano(), UntilNs: base.Add(-time.Hour).UnixNano()}},
	} {
		if _, err := colStore.ComputeTimeseries(ctx, bad); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("ComputeTimeseries(%+v) err=%v, want ErrInvalidQuery", bad, err)
		}
	}

	// 6. Explicit MaxScanSpans > 0 parity (columnar early-stop fallback + coverage when truncated with 0 matches).
	t.Run("explicit_max_scan_spans_parity_and_coverage", func(t *testing.T) {
		// 6a: Explicit cap below window count triggers columnar early-stop -> newest-first row_scan fallback.
		for _, groupBy := range []string{"", "model"} {
			qCap := TimeseriesQuery{
				RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs, MaxScanSpans: 25},
				Step:        "hour",
				GroupBy:     groupBy,
			}
			wantCap, err := rowStore.ComputeTimeseries(ctx, qCap)
			if err != nil {
				t.Fatalf("rowStore qCap(%q): %v", groupBy, err)
			}
			gotCap, err := colStore.ComputeTimeseries(ctx, qCap)
			if err != nil {
				t.Fatalf("colStore qCap(%q): %v", groupBy, err)
			}
			if wantCap.Complete || gotCap.Complete {
				t.Fatalf("qCap(%q) expected Complete=false, got row=%v col=%v", groupBy, wantCap.Complete, gotCap.Complete)
			}
			if gotCap.CoveredFrom != wantCap.CoveredFrom || gotCap.CoveredTo != wantCap.CoveredTo {
				t.Fatalf("qCap(%q) covered mismatch: got=(%s..%s) want=(%s..%s)",
					groupBy, gotCap.CoveredFrom, gotCap.CoveredTo, wantCap.CoveredFrom, wantCap.CoveredTo)
			}
			sumGot, _ := addPoints(gotCap)
			if sumGot.TotalSpans != 25 {
				t.Fatalf("qCap(%q) TotalSpans=%d, want 25", groupBy, sumGot.TotalSpans)
			}
			assertTimeseriesParity(t, "explicit_max_scan_"+groupBy, gotCap, wantCap)
		}

		// 6b: Explicit cap above window count stays on native columnar and returns Complete=true.
		qAbove := TimeseriesQuery{
			RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs, MaxScanSpans: 500},
			Step:        "day",
			GroupBy:     "repo",
		}
		wantAbove, err := rowStore.ComputeTimeseries(ctx, qAbove)
		if err != nil {
			t.Fatalf("rowStore qAbove: %v", err)
		}
		gotAbove, err := colStore.ComputeTimeseries(ctx, qAbove)
		if err != nil {
			t.Fatalf("colStore qAbove: %v", err)
		}
		if !gotAbove.Complete {
			t.Fatalf("qAbove expected Complete=true, got false")
		}
		assertTimeseriesParity(t, "explicit_max_scan_above_window", gotAbove, wantAbove)

		// 6c: Row-scan budget exhaustion with 0 matches (truncated && oldestNs == 0)
		// must advance CoveredFrom via f.coverage rather than returning stale f.sinceNs.
		qNoMatch := TimeseriesQuery{
			RollupQuery: RollupQuery{
				SinceNs:      sinceNs,
				UntilNs:      untilNs,
				Client:       "nonexistent-client",
				MaxScanSpans: 10, // inspection cap = max(5*10, 50) = 50 < 240 spans
			},
			Step: "hour",
		}
		gotTruncZero, err := rowStore.ComputeTimeseries(ctx, qNoMatch)
		if err != nil {
			t.Fatalf("rowStore qNoMatch: %v", err)
		}
		if gotTruncZero.Complete {
			t.Fatalf("expected truncated=true (Complete=false) when 5*MaxScanSpans budget exhausted with 0 matches")
		}
		if gotTruncZero.CoveredFrom == formatNs(sinceNs) {
			t.Fatalf("expected CoveredFrom to advance via f.coverage beyond sinceNs (%s), got %s",
				formatNs(sinceNs), gotTruncZero.CoveredFrom)
		}
		covFromTime, err := time.Parse(time.RFC3339Nano, gotTruncZero.CoveredFrom)
		if err != nil {
			t.Fatalf("parse CoveredFrom %q: %v", gotTruncZero.CoveredFrom, err)
		}
		if !covFromTime.After(time.Unix(0, sinceNs)) || covFromTime.After(time.Unix(0, untilNs)) {
			t.Fatalf("CoveredFrom=%s outside (since=%s, until=%s]",
				gotTruncZero.CoveredFrom, formatNs(sinceNs), formatNs(untilNs))
		}
		if sumZero, _ := addPoints(gotTruncZero); sumZero.TotalSpans != 0 {
			t.Fatalf("expected 0 matched spans, got %d", sumZero.TotalSpans)
		}
	})
}

func mustComputeTimeseries(t *testing.T, ts *TraceStore, ctx context.Context, q TimeseriesQuery) Timeseries {
	t.Helper()
	got, err := ts.ComputeTimeseries(ctx, q)
	if err != nil {
		t.Fatalf("ComputeTimeseries: %v", err)
	}
	return got
}

func addPoints(series Timeseries) (sum TraceRollups, maxTraces int) {
	for _, s := range series.Series {
		for _, p := range s.Points {
			sum.TotalSpans += int(p.Spans)
			sum.ErrorSpans += int(p.ErrorSpans)
			sum.InputTokens += p.InputTokens
			sum.OutputTokens += p.OutputTokens
			sum.ReasoningTokens += p.ReasoningTokens
			sum.CacheReadTokens += p.CacheReadTokens
			sum.CacheCreateTokens += p.CacheCreateTokens
			sum.CostUSD += p.CostUSD
			sum.CostEstimated = sum.CostEstimated || p.CostEstimated
			sum.LatencySamples += int(p.LatencySamples)
			maxTraces = max(maxTraces, p.Traces)
		}
	}
	sum.setCacheHitPct()
	return sum, maxTraces
}
