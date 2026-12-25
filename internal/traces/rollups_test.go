package traces

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	treedb "treedb.dev"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

func assertRollupParity(t *testing.T, label string, got, want TraceRollups) {
	t.Helper()
	if got.TotalSpans != want.TotalSpans {
		t.Fatalf("%s TotalSpans=%d, want %d", label, got.TotalSpans, want.TotalSpans)
	}
	if got.TotalTraces != want.TotalTraces {
		t.Fatalf("%s TotalTraces=%d, want %d", label, got.TotalTraces, want.TotalTraces)
	}
	if got.ErrorSpans != want.ErrorSpans {
		t.Fatalf("%s ErrorSpans=%d, want %d", label, got.ErrorSpans, want.ErrorSpans)
	}
	if got.InputTokens != want.InputTokens {
		t.Fatalf("%s InputTokens=%d, want %d", label, got.InputTokens, want.InputTokens)
	}
	if got.OutputTokens != want.OutputTokens {
		t.Fatalf("%s OutputTokens=%d, want %d", label, got.OutputTokens, want.OutputTokens)
	}
	if got.ReasoningTokens != want.ReasoningTokens {
		t.Fatalf("%s ReasoningTokens=%d, want %d", label, got.ReasoningTokens, want.ReasoningTokens)
	}
	if got.CacheReadTokens != want.CacheReadTokens {
		t.Fatalf("%s CacheReadTokens=%d, want %d", label, got.CacheReadTokens, want.CacheReadTokens)
	}
	if got.CacheCreateTokens != want.CacheCreateTokens {
		t.Fatalf("%s CacheCreateTokens=%d, want %d", label, got.CacheCreateTokens, want.CacheCreateTokens)
	}
	if got.CacheHitPct != want.CacheHitPct {
		t.Fatalf("%s CacheHitPct=%v, want %v", label, got.CacheHitPct, want.CacheHitPct)
	}
	if math.Abs(got.CostUSD-want.CostUSD) > 1e-9 {
		t.Fatalf("%s CostUSD=%.12f, want %.12f", label, got.CostUSD, want.CostUSD)
	}
	if got.CostEstimated != want.CostEstimated {
		t.Fatalf("%s CostEstimated=%v, want %v", label, got.CostEstimated, want.CostEstimated)
	}
	errPct := max(got.LatencyErrorPct, want.LatencyErrorPct)
	if errPct == 0 {
		if got.P50LatencyMs != want.P50LatencyMs {
			t.Fatalf("%s P50LatencyMs=%v, want %v", label, got.P50LatencyMs, want.P50LatencyMs)
		}
		if got.P95LatencyMs != want.P95LatencyMs {
			t.Fatalf("%s P95LatencyMs=%v, want %v", label, got.P95LatencyMs, want.P95LatencyMs)
		}
	} else {
		tol := errPct/100.0 + 1e-9
		if math.Abs(got.P50LatencyMs-want.P50LatencyMs) > tol*math.Abs(want.P50LatencyMs) {
			t.Fatalf("%s P50LatencyMs=%v, want %v (within %.2f%%)", label, got.P50LatencyMs, want.P50LatencyMs, errPct)
		}
		if math.Abs(got.P95LatencyMs-want.P95LatencyMs) > tol*math.Abs(want.P95LatencyMs) {
			t.Fatalf("%s P95LatencyMs=%v, want %v (within %.2f%%)", label, got.P95LatencyMs, want.P95LatencyMs, errPct)
		}
	}
	if got.LatencySamples != want.LatencySamples {
		t.Fatalf("%s LatencySamples=%d, want %d", label, got.LatencySamples, want.LatencySamples)
	}
	if got.Truncated != want.Truncated {
		t.Fatalf("%s Truncated=%v, want %v", label, got.Truncated, want.Truncated)
	}
	if len(got.TopErrors) != len(want.TopErrors) {
		t.Fatalf("%s TopErrors len=%d (%+v), want %d (%+v)", label, len(got.TopErrors), got.TopErrors, len(want.TopErrors), want.TopErrors)
	}
	for i := range want.TopErrors {
		g, w := got.TopErrors[i], want.TopErrors[i]
		if !reflect.DeepEqual(g, w) {
			t.Fatalf("%s TopErrors[%d]=%+v, want %+v", label, i, g, w)
		}
	}
}

func TestRollups_ColumnarParityWithRowScan(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-db"), TraceStoreOptions{
		DisableColumnar: true,
		RawPayloadTTL:   24 * time.Hour,
		MetadataTTL:     72 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore row: %v", err)
	}
	defer rowStore.Close()

	colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-db"), TraceStoreOptions{
		DisableColumnar: false,
		RawPayloadTTL:   24 * time.Hour,
		MetadataTTL:     72 * time.Hour,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore col: %v", err)
	}
	defer colStore.Close()
	if !colStore.ColumnarEnabled() {
		t.Fatalf("expected colStore.ColumnarEnabled() == true")
	}

	repos := []string{"snissn/repo-a", "snissn/repo-b", "snissn/repo-c"}
	clients := []string{"agy", "codex", "claude"}
	models := []string{"claude-sonnet-4-6", "gpt-5", "gemini-2.5-pro"}
	tenants := []string{"tenant-a", "tenant-b"}
	errTypes := []string{"timeout", "rate_limit", "context_length", ""}

	// Generate 240 spans across 3 batches (creating multiple typed_column_part parts),
	// including spans older than RawPayloadTTL/MetadataTTL for prune parity.
	for batchIdx := 0; batchIdx < 3; batchIdx++ {
		batch := make([]SpanRecord, 0, 80)
		for i := 0; i < 80; i++ {
			seq := batchIdx*80 + i
			age := time.Duration(seq) * 30 * time.Minute
			startNs := base.Add(-age).UnixNano()
			status := "ok"
			errType := ""
			errMsg := ""
			if seq%7 == 0 {
				status = "error"
				errType = errTypes[seq%len(errTypes)]
				errMsg = fmt.Sprintf("err detail seq=%d type=%s", seq, errType)
			}
			acl := []string{"team-alpha"}
			if seq%2 == 1 {
				acl = []string{"team-beta"}
			}
			batch = append(batch, SpanRecord{
				TraceID:           fmt.Sprintf("tr-%03d", seq/3),
				SpanID:            fmt.Sprintf("sp-%03d", seq),
				SessionID:         fmt.Sprintf("sess-%02d", seq%10),
				AgentID:           fmt.Sprintf("agent-%02d", seq%6),
				Client:            clients[seq%len(clients)],
				Repo:              repos[seq%len(repos)],
				Model:             models[seq%len(models)],
				Status:            status,
				ErrorType:         errType,
				ErrorMessage:      errMsg,
				StartNs:           startNs,
				DurationMs:        int64(15 + (seq*37)%1200),
				InputTokens:       int64(100 + (seq%50)*20),
				OutputTokens:      int64(25 + (seq%30)*10),
				ReasoningTokens:   int64((seq % 5) * 15),
				CacheReadTokens:   int64((seq % 10) * 40),
				CacheCreateTokens: int64((seq % 4) * 10),
				CostUSD:           float64(seq%17) * 0.00125,
				TenantID:          tenants[seq%len(tenants)],
				ACLGroups:         acl,
				InputText:         fmt.Sprintf("prompt text for seq=%d", seq),
				OutputText:        fmt.Sprintf("response text for seq=%d", seq),
			})
		}
		if _, err := rowStore.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("rowStore.WriteSpans batch %d: %v", batchIdx, err)
		}
		if _, err := colStore.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("colStore.WriteSpans batch %d: %v", batchIdx, err)
		}
	}

	cases := []struct {
		name              string
		q                 RollupQuery
		wantColumnar      bool
		wantZeroDocFetch  bool
		wantExecutionPath string
	}{
		{
			name: "unfiltered_full_window",
			q: RollupQuery{
				SinceNs: base.Add(-150 * time.Hour).UnixNano(),
				UntilNs: base.Add(time.Hour).UnixNano(),
			},
			wantColumnar: true,
		},
		{
			name: "narrow_6h_window",
			q: RollupQuery{
				SinceNs:       base.Add(-6 * time.Hour).UnixNano(),
				UntilNs:       base.Add(time.Minute).UnixNano(),
				ForceColumnar: true,
			},
			wantColumnar: true,
		},
		{
			name: "filter_repo_client_case_insensitive_model",
			q: RollupQuery{
				SinceNs: base.Add(-150 * time.Hour).UnixNano(),
				UntilNs: base.Add(time.Hour).UnixNano(),
				Repo:    "snissn/repo-a",
				Client:  "AGY",
				Model:   "claude-sonnet-4-6",
			},
			wantColumnar: true,
		},
		{
			name: "filter_agent_and_session",
			q: RollupQuery{
				SinceNs:   base.Add(-150 * time.Hour).UnixNano(),
				UntilNs:   base.Add(time.Hour).UnixNano(),
				AgentID:   "agent-02",
				SessionID: "sess-02",
			},
			wantColumnar: true,
		},
		{
			name: "scope_tenant_a",
			q: RollupQuery{
				SinceNs: base.Add(-150 * time.Hour).UnixNano(),
				UntilNs: base.Add(time.Hour).UnixNano(),
				Scope:   &SecurityContext{TenantID: "tenant-a"},
			},
			wantColumnar: true,
		},
		{
			name: "scope_tenant_a_allowed_repos_case_insensitive",
			q: RollupQuery{
				SinceNs: base.Add(-150 * time.Hour).UnixNano(),
				UntilNs: base.Add(time.Hour).UnixNano(),
				Scope: &SecurityContext{
					TenantID:     "tenant-a",
					AllowedRepos: []string{"SNISSN/REPO-A", "snissn/repo-c"},
				},
			},
			wantColumnar: true,
		},
		{
			name: "scope_redact_payloads_zero_doc_fetches",
			q: RollupQuery{
				SinceNs: base.Add(-150 * time.Hour).UnixNano(),
				UntilNs: base.Add(time.Hour).UnixNano(),
				Scope: &SecurityContext{
					TenantID:       "tenant-a",
					RedactPayloads: true,
				},
			},
			wantColumnar:      true,
			wantZeroDocFetch:  true,
			wantExecutionPath: ExecutionPathTypedColumnPart,
		},
		{
			name: "scope_acl_groups_uses_columnar_pushdown",
			q: RollupQuery{
				SinceNs: base.Add(-150 * time.Hour).UnixNano(),
				UntilNs: base.Add(time.Hour).UnixNano(),
				Scope: &SecurityContext{
					TenantID:  "tenant-a",
					ACLGroups: []string{"team-alpha"},
				},
			},
			wantColumnar: true,
		},
		{
			name: "explicit_small_max_scan_falls_back_for_truncation_parity",
			q: RollupQuery{
				SinceNs:      base.Add(-150 * time.Hour).UnixNano(),
				UntilNs:      base.Add(time.Hour).UnixNano(),
				MaxScanSpans: 15,
			},
			wantColumnar:      false,
			wantExecutionPath: ExecutionPathRowScan,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := rowStore.ComputeRollups(ctx, tc.q)
			if err != nil {
				t.Fatalf("rowStore.ComputeRollups: %v", err)
			}
			if want.ColumnarAggUsed {
				t.Fatalf("expected rowStore ColumnarAggUsed=false")
			}

			colQ := tc.q
			if tc.wantColumnar {
				// Parity suite uses a small fixture; force columnar explicitly so
				// adaptive selectivity routing does not short-circuit tiny fixtures to row_scan.
				colQ.ForceColumnar = true
			}
			got, err := colStore.ComputeRollups(ctx, colQ)
			if err != nil {
				t.Fatalf("colStore.ComputeRollups: %v", err)
			}
			if got.ColumnarAggUsed != tc.wantColumnar {
				t.Fatalf("ColumnarAggUsed=%v, want %v (path=%q)", got.ColumnarAggUsed, tc.wantColumnar, got.ExecutionPath)
			}
			if tc.wantColumnar {
				if got.MetricPaths["cost_estimated"] != ExecutionPathTypedColumnPart {
					t.Fatalf("expected cost_estimated via typed_column_part, got %q", got.MetricPaths["cost_estimated"])
				}
				if tc.wantZeroDocFetch && got.DocFetches != 0 {
					t.Fatalf("expected 0 doc fetches, got %d", got.DocFetches)
				}
				if got.DocFetches > len(got.TopErrors) {
					t.Fatalf("expected DocFetches (%d) <= len(TopErrors) (%d)", got.DocFetches, len(got.TopErrors))
				}
			}
			if tc.wantExecutionPath != "" && got.ExecutionPath != tc.wantExecutionPath {
				t.Fatalf("ExecutionPath=%q, want %q", got.ExecutionPath, tc.wantExecutionPath)
			}
			if len(got.MetricPaths) == 0 {
				t.Fatalf("expected non-empty MetricPaths")
			}
			assertRollupParity(t, tc.name, got, want)
		})
	}

	// Verify exact parity after two-tier Prune (updates + deletes -> mutation parts).
	if _, err := rowStore.Prune(ctx, base); err != nil {
		t.Fatalf("rowStore.Prune: %v", err)
	}
	if _, err := colStore.Prune(ctx, base); err != nil {
		t.Fatalf("colStore.Prune: %v", err)
	}
	postPruneQ := RollupQuery{
		SinceNs: base.Add(-150 * time.Hour).UnixNano(),
		UntilNs: base.Add(time.Hour).UnixNano(),
		Scope:   &SecurityContext{TenantID: "tenant-a"},
	}
	wantPost, err := rowStore.ComputeRollups(ctx, postPruneQ)
	if err != nil {
		t.Fatalf("rowStore.ComputeRollups post-prune: %v", err)
	}
	postPruneColQ := postPruneQ
	postPruneColQ.ForceColumnar = true
	gotPost, err := colStore.ComputeRollups(ctx, postPruneColQ)
	if err != nil {
		t.Fatalf("colStore.ComputeRollups post-prune: %v", err)
	}
	if !gotPost.ColumnarAggUsed {
		t.Fatalf("expected ColumnarAggUsed=true after Prune mutations, got path=%q", gotPost.ExecutionPath)
	}
	assertRollupParity(t, "post_prune_tenant_a", gotPost, wantPost)
}

func TestRollupsColumnar_CostEstimated(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	now := time.Now()
	spans := []SpanRecord{{TraceID: "old", SpanID: "s", Client: "claude-code", Model: "claude-opus-5-6", InputTokens: 1000, StartNs: now.Add(-time.Hour).UnixNano()}}
	for i := range 60 {
		spans = append(spans, SpanRecord{TraceID: "new", SpanID: fmt.Sprint(i), Client: "other", StartNs: now.Add(-time.Minute).UnixNano() + int64(i)})
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatal(err)
	}

	// The scan for the estimate stops at the newer spans of the other client.
	q := RollupQuery{Window: 24 * time.Hour, Client: "claude-code"}
	f := q.filter(now)
	f.maxScanSpans = 5
	res, fallback, err := ts.computeRollupsColumnar(ctx, f)
	if err != nil || fallback || res.TotalSpans != 1 || res.CostUSD == 0 || !res.CostEstimated {
		t.Fatalf("fallback=%v spans=%d cost=%v estimated=%v err=%v", fallback, res.TotalSpans, res.CostUSD, res.CostEstimated, err)
	}

	// Close waits for the write side of the lock. A rollup that takes the read side
	// twice would then wait for Close, and Close for the rollup.
	stop, done := make(chan struct{}), make(chan error, 1)
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				ts.mu.Lock()
				ts.mu.Unlock() //nolint:staticcheck // only waits like Close does
			}
		}
	}()
	go func() {
		for range 300 {
			if _, _, err := ts.computeRollupsColumnar(ctx, f); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a rollup and a waiting writer block each other")
	}
}

func TestRollups_AdaptiveSelectivityRouterAndColumnPartCompaction(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{EnableBM25: false})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	base := time.Now().UTC()
	// Insert 10 spans for selective tenant-small (<= 512) and 600 spans for broad tenant-large (> 512)
	// across multiple batches so multiple insert-only columnar parts are created.
	for b := 0; b < 6; b++ {
		batch := make([]SpanRecord, 0, 102)
		if b == 0 {
			for i := 0; i < 10; i++ {
				batch = append(batch, SpanRecord{
					TraceID:     fmt.Sprintf("tr-small-%d", i),
					SpanID:      fmt.Sprintf("sp-small-%d", i),
					TenantID:    "tenant-small",
					AgentID:     "agent-small",
					StartNs:     base.Add(-time.Duration(i+1) * 24 * time.Hour).UnixNano(),
					DurationMs:  20,
					InputTokens: 100,
				})
			}
		}
		for i := 0; i < 100; i++ {
			idx := b*100 + i
			batch = append(batch, SpanRecord{
				TraceID:     fmt.Sprintf("tr-large-%d", idx),
				SpanID:      fmt.Sprintf("sp-large-%d", idx),
				TenantID:    "tenant-large",
				AgentID:     "agent-large",
				StartNs:     base.Add(-time.Duration(idx%25+1) * 24 * time.Hour).UnixNano(),
				DurationMs:  35,
				InputTokens: 200,
			})
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			t.Fatalf("WriteSpans batch %d: %v", b, err)
		}
	}
	if err := ts.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable: %v", err)
	}

	// Selective indexed filter (agent-small: 10 spans <= 512) on a 30d window must route to row_scan automatically.
	smallAgentRes, err := ts.ComputeRollups(ctx, RollupQuery{
		Window:  30 * 24 * time.Hour,
		AgentID: "agent-small",
	})
	if err != nil {
		t.Fatalf("ComputeRollups(agent-small): %v", err)
	}
	if smallAgentRes.TotalSpans != 10 {
		t.Fatalf("agent-small TotalSpans=%d, want 10", smallAgentRes.TotalSpans)
	}
	if smallAgentRes.ColumnarAggUsed || smallAgentRes.ExecutionPath != ExecutionPathRowScan {
		t.Fatalf("agent-small expected adaptive row_scan, got columnar=%v path=%q", smallAgentRes.ColumnarAggUsed, smallAgentRes.ExecutionPath)
	}

	// Non-RLS store drops the tenant_id B+Tree index, so tenant-scoped rollups route to typed_column_part.
	smallRes, err := ts.ComputeRollups(ctx, RollupQuery{
		Window: 30 * 24 * time.Hour,
		Scope:  &SecurityContext{TenantID: "tenant-small"},
	})
	if err != nil {
		t.Fatalf("ComputeRollups(tenant-small): %v", err)
	}
	if smallRes.TotalSpans != 10 {
		t.Fatalf("tenant-small TotalSpans=%d, want 10", smallRes.TotalSpans)
	}
	if !smallRes.ColumnarAggUsed {
		t.Fatalf("non-RLS tenant-small expected typed_column_part, got path=%q", smallRes.ExecutionPath)
	}

	// Broad tenant (600 spans > 512) on a 30d window must route to typed_column_part automatically.
	largeRes, err := ts.ComputeRollups(ctx, RollupQuery{
		Window: 30 * 24 * time.Hour,
		Scope:  &SecurityContext{TenantID: "tenant-large"},
	})
	if err != nil {
		t.Fatalf("ComputeRollups(tenant-large): %v", err)
	}
	if largeRes.TotalSpans != 600 {
		t.Fatalf("tenant-large TotalSpans=%d, want 600", largeRes.TotalSpans)
	}
	if !largeRes.ColumnarAggUsed {
		t.Fatalf("tenant-large expected adaptive typed_column_part, got path=%q", largeRes.ExecutionPath)
	}

	// CompactColumnParts must merge insert-only parts cleanly and preserve exact rollup parity.
	if _, err := ts.CompactColumnParts(ctx); err != nil {
		t.Fatalf("CompactColumnParts: %v", err)
	}
	largePost, err := ts.ComputeRollups(ctx, RollupQuery{
		Window: 30 * 24 * time.Hour,
		Scope:  &SecurityContext{TenantID: "tenant-large"},
	})
	if err != nil {
		t.Fatalf("ComputeRollups(tenant-large post-compact): %v", err)
	}
	assertRollupParity(t, "tenant_large_post_compact", largePost, largeRes)
}

func TestTraceStore_ColumnarAndBM25Reopen(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-db")
	base := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	ts, err := OpenTraceStore(dir, TraceStoreOptions{
		EnableBM25: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	if !ts.ColumnarEnabled() || !ts.BM25Enabled() {
		_ = ts.Close()
		t.Fatalf("expected ColumnarEnabled=%v BM25Enabled=%v, want both true", ts.ColumnarEnabled(), ts.BM25Enabled())
	}

	spans := []SpanRecord{
		{
			TraceID:      "tr-bm25-1",
			SpanID:       "sp-1",
			Repo:         "snissn/gomap",
			Client:       "agy",
			Model:        "claude-sonnet-4-6",
			Status:       "ok",
			StartNs:      base.Add(-10 * time.Minute).UnixNano(),
			DurationMs:   150,
			InputTokens:  500,
			OutputTokens: 120,
			CostUSD:      0.01,
			TenantID:     "tenant-a",
			InputText:    "investigate quasar_flux_capacitor compaction stall in btree",
			OutputText:   "resolved compaction deadlock",
		},
		{
			TraceID:      "tr-bm25-2",
			SpanID:       "sp-2",
			Repo:         "snissn/gomap",
			Client:       "codex",
			Model:        "gpt-5",
			Status:       "error",
			ErrorType:    "timeout",
			ErrorMessage: "upstream deadline_exceeded_phoenix on shard 7",
			StartNs:      base.Add(-5 * time.Minute).UnixNano(),
			DurationMs:   420,
			InputTokens:  300,
			OutputTokens: 40,
			CostUSD:      0.005,
			TenantID:     "tenant-a",
			InputText:    "run full benchmark",
		},
		{
			TraceID:      "tr-bm25-3",
			SpanID:       "sp-3",
			Repo:         "snissn/other",
			Client:       "agy",
			Model:        "gpt-5",
			Status:       "ok",
			StartNs:      base.Add(-2 * time.Minute).UnixNano(),
			DurationMs:   90,
			InputTokens:  200,
			OutputTokens: 50,
			CostUSD:      0.003,
			TenantID:     "tenant-b",
			InputText:    "tenant-b private quasar_flux_capacitor secret",
		},
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		_ = ts.Close()
		t.Fatalf("WriteSpans: %v", err)
	}

	checkQueries := func(store *TraceStore, phase string) {
		// 1. Columnar rollups work and report ColumnarAggUsed=true (ForceColumnar on short 2h window).
		roll, err := store.ComputeRollups(ctx, RollupQuery{
			SinceNs:       base.Add(-1 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			Scope:         &SecurityContext{TenantID: "tenant-a"},
			ForceColumnar: true,
		})
		if err != nil {
			t.Fatalf("%s ComputeRollups: %v", phase, err)
		}
		if !roll.ColumnarAggUsed {
			t.Fatalf("%s expected ColumnarAggUsed=true", phase)
		}
		if roll.TotalSpans != 2 || roll.InputTokens != 800 || roll.ErrorSpans != 1 {
			t.Fatalf("%s unexpected rollups: %+v", phase, roll)
		}

		// 2. Prompt search matches tenant-a only under Scope. Without engine RLS the
		// index cannot leave out other tenants, so it is not used for this caller.
		promptRes, err := store.ListTraces(ctx, ListTracesQuery{
			Query: "quasar_flux_capacitor",
			Scope: &SecurityContext{TenantID: "tenant-a"},
		})
		if err != nil {
			t.Fatalf("%s ListTraces BM25 prompt: %v", phase, err)
		}
		if promptRes.BM25Used {
			t.Fatalf("%s expected BM25Used=false for a tenant's search without engine RLS", phase)
		}
		if len(promptRes.Traces) != 1 || promptRes.Traces[0].TraceID != "tr-bm25-1" {
			t.Fatalf("%s expected [tr-bm25-1], got %+v", phase, promptRes.Traces)
		}

		// 3. BM25 error_message search matches tr-bm25-2.
		errRes, err := store.ListTraces(ctx, ListTracesQuery{
			Query: "deadline_exceeded_phoenix",
		})
		if err != nil {
			t.Fatalf("%s ListTraces BM25 error: %v", phase, err)
		}
		if !errRes.BM25Used {
			t.Fatalf("%s expected BM25Used=true for error search", phase)
		}
		if len(errRes.Traces) != 1 || errRes.Traces[0].TraceID != "tr-bm25-2" {
			t.Fatalf("%s expected [tr-bm25-2], got %+v", phase, errRes.Traces)
		}

		// 4. RedactPayloads=true MUST bypass BM25 so redacted payloads cannot be probed!
		redactedRes, err := store.ListTraces(ctx, ListTracesQuery{
			Query: "quasar_flux_capacitor",
			Scope: &SecurityContext{TenantID: "tenant-a", RedactPayloads: true},
		})
		if err != nil {
			t.Fatalf("%s ListTraces redacted: %v", phase, err)
		}
		if redactedRes.BM25Used {
			t.Fatalf("%s expected BM25Used=false when RedactPayloads=true", phase)
		}
		if len(redactedRes.Traces) != 0 {
			t.Fatalf("%s expected 0 traces when probing redacted payload, got %+v", phase, redactedRes.Traces)
		}
	}

	checkQueries(ts, "before_reopen")
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := OpenTraceStore(dir, TraceStoreOptions{
		EnableBM25: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore reopen: %v", err)
	}
	defer reopened.Close()
	if !reopened.ColumnarEnabled() || !reopened.BM25Enabled() {
		t.Fatalf("after reopen expected ColumnarEnabled=%v BM25Enabled=%v, want both true", reopened.ColumnarEnabled(), reopened.BM25Enabled())
	}
	checkQueries(reopened, "after_reopen")

	// 5. PayloadCipher != nil + EnableBM25: true must NOT enable BM25 (never index ciphertext).
	encStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "enc-db"), TraceStoreOptions{
		EnableBM25:    true,
		PayloadCipher: xorQueryTestCipher{key: 0x5A},
	})
	if err != nil {
		t.Fatalf("OpenTraceStore encrypted: %v", err)
	}
	defer encStore.Close()
	if encStore.BM25Enabled() {
		t.Fatalf("expected BM25Enabled=false when PayloadCipher != nil")
	}
}

func TestTraceQuery_BM25PreservesMetadataAndNonIndexedMatches(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "bm25-meta-db"), TraceStoreOptions{
		EnableBM25: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	if !ts.BM25Enabled() {
		t.Fatalf("expected BM25Enabled=true")
	}

	_, err = ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID:      "tr-meta-unique-777",
			SpanID:       "sp-meta-1",
			SessionID:    "sess-alpha-99",
			Repo:         "snissn/gomap",
			Model:        "claude-sonnet-4-6",
			ToolName:     "custom_tool_zephyr",
			Status:       "ok",
			StartNs:      base.Add(-10 * time.Minute).UnixNano(),
			DurationMs:   120,
			InputText:    "ordinary user prompt text",
			OutputText:   "ordinary assistant response",
			ToolArgsJSON: `{"arg_key":"needle_in_tool_args_88"}`,
		},
		{
			TraceID:      "tr-bm25-prompt-888",
			SpanID:       "sp-bm25-2",
			Repo:         "snissn/gomap",
			Model:        "gpt-5",
			Status:       "error",
			ErrorType:    "timeout",
			ErrorMessage: "upstream deadline_exceeded_omega",
			StartNs:      base.Add(-5 * time.Minute).UnixNano(),
			DurationMs:   300,
			InputText:    "investigate quasar_prompt_needle_55 in leaf cache",
			OutputText:   "failed",
		},
	})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// Metadata query on trace_id must fall back cleanly and return the trace.
	traceRes, err := ts.ListTraces(ctx, ListTracesQuery{Query: "tr-meta-unique-777"})
	if err != nil {
		t.Fatalf("ListTraces trace_id: %v", err)
	}
	if traceRes.BM25Used {
		t.Fatalf("expected BM25Used=false for trace_id metadata query")
	}
	if len(traceRes.Traces) != 1 || traceRes.Traces[0].TraceID != "tr-meta-unique-777" {
		t.Fatalf("expected [tr-meta-unique-777], got %+v", traceRes.Traces)
	}

	// Metadata query on tool_name must fall back cleanly and return the trace.
	toolRes, err := ts.ListTraces(ctx, ListTracesQuery{Query: "custom_tool_zephyr"})
	if err != nil {
		t.Fatalf("ListTraces tool_name: %v", err)
	}
	if toolRes.BM25Used {
		t.Fatalf("expected BM25Used=false for tool_name metadata query")
	}
	if len(toolRes.Traces) != 1 || toolRes.Traces[0].TraceID != "tr-meta-unique-777" {
		t.Fatalf("expected [tr-meta-unique-777], got %+v", toolRes.Traces)
	}

	// Non-indexed payload field (tool_args_json) must also fall back and match.
	argsRes, err := ts.ListTraces(ctx, ListTracesQuery{Query: "needle_in_tool_args_88"})
	if err != nil {
		t.Fatalf("ListTraces tool_args_json: %v", err)
	}
	if argsRes.BM25Used {
		t.Fatalf("expected BM25Used=false for tool_args_json query")
	}
	if len(argsRes.Traces) != 1 || argsRes.Traces[0].TraceID != "tr-meta-unique-777" {
		t.Fatalf("expected [tr-meta-unique-777], got %+v", argsRes.Traces)
	}

	// Indexed prompt and error_message needles must still take the fast BM25 path.
	promptRes, err := ts.ListTraces(ctx, ListTracesQuery{Query: "quasar_prompt_needle_55"})
	if err != nil {
		t.Fatalf("ListTraces prompt needle: %v", err)
	}
	if !promptRes.BM25Used {
		t.Fatalf("expected BM25Used=true for prompt needle")
	}
	if len(promptRes.Traces) != 1 || promptRes.Traces[0].TraceID != "tr-bm25-prompt-888" {
		t.Fatalf("expected [tr-bm25-prompt-888], got %+v", promptRes.Traces)
	}

	errRes, err := ts.ListTraces(ctx, ListTracesQuery{Query: "deadline_exceeded_omega"})
	if err != nil {
		t.Fatalf("ListTraces error needle: %v", err)
	}
	if !errRes.BM25Used {
		t.Fatalf("expected BM25Used=true for error needle")
	}
	if len(errRes.Traces) != 1 || errRes.Traces[0].TraceID != "tr-bm25-prompt-888" {
		t.Fatalf("expected [tr-bm25-prompt-888], got %+v", errRes.Traces)
	}
}

func TestTraceQuery_BM25OutOfScopeHighScoreDoesNotHideInScopeMatch(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 5, 11, 0, 0, 0, time.UTC)

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "bm25-scope-db"), TraceStoreOptions{
		EnableBM25: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	if !ts.BM25Enabled() {
		t.Fatalf("expected BM25Enabled=true")
	}

	_, err = ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID:    "tr-tenant-b-high-1",
			SpanID:     "sp-b-1",
			TenantID:   "tenant-b",
			Repo:       "snissn/other",
			Status:     "ok",
			StartNs:    base.Add(-1 * time.Minute).UnixNano(),
			DurationMs: 50,
			InputText:  "hyperion_shared_needle hyperion_shared_needle hyperion_shared_needle hyperion_shared_needle",
		},
		{
			TraceID:    "tr-tenant-b-high-2",
			SpanID:     "sp-b-2",
			TenantID:   "tenant-b",
			Repo:       "snissn/other",
			Status:     "ok",
			StartNs:    base.Add(-2 * time.Minute).UnixNano(),
			DurationMs: 60,
			InputText:  "hyperion_shared_needle hyperion_shared_needle hyperion_shared_needle",
		},
		{
			TraceID:    "tr-tenant-a-low-1",
			SpanID:     "sp-a-1",
			TenantID:   "tenant-a",
			Repo:       "snissn/gomap",
			Status:     "ok",
			StartNs:    base.Add(-5 * time.Minute).UnixNano(),
			DurationMs: 100,
			InputText:  "background context with many extra words about storage engines and one mention of hyperion_shared_needle at the end",
		},
		{
			TraceID:    "tr-tenant-a-low-2",
			SpanID:     "sp-a-2",
			TenantID:   "tenant-a",
			Repo:       "snissn/gomap",
			Status:     "ok",
			StartNs:    base.Add(-6 * time.Minute).UnixNano(),
			DurationMs: 110,
			InputText:  "another long context document discussing checkpoints and snapshots with hyperion_shared_needle mentioned once",
		},
	})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// Tenant B's spans are newer and score higher. They must not use up Tenant A's
	// scan limit, and each match is found once.
	for maxScan, want := range map[int]int{1: 1, 2: 2, 3: 2, 0: 2} {
		res, err := ts.ListTraces(ctx, ListTracesQuery{
			Query:        "hyperion_shared_needle",
			Scope:        &SecurityContext{TenantID: "tenant-a"},
			MaxScanSpans: maxScan,
		})
		if err != nil {
			t.Fatalf("ListTraces MaxScanSpans=%d: %v", maxScan, err)
		}
		if len(res.Traces) != want || res.BM25Used || res.Truncated != (want < 2) {
			t.Fatalf("MaxScanSpans=%d: want %d tenant-a traces, got %+v", maxScan, want, res)
		}
		for i, id := range []string{"tr-tenant-a-low-1", "tr-tenant-a-low-2"}[:want] {
			if res.Traces[i].TraceID != id || res.Traces[i].SpanCount != 1 {
				t.Fatalf("MaxScanSpans=%d: trace %d: %+v", maxScan, i, res.Traces[i])
			}
		}
	}
}

func TestRollups_DefaultMaxScanSpansHonoredInColumnar(t *testing.T) {
	prevDefault := defaultMaxScanSpans
	defaultMaxScanSpans = 20
	t.Cleanup(func() { defaultMaxScanSpans = prevDefault })

	ctx := context.Background()
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-cap-db"), TraceStoreOptions{
		DisableColumnar: true,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore row: %v", err)
	}
	defer rowStore.Close()

	colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-cap-db"), TraceStoreOptions{
		DisableColumnar: false,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore col: %v", err)
	}
	defer colStore.Close()

	batch := make([]SpanRecord, 35)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID:     fmt.Sprintf("tr-cap-%03d", i/2),
			SpanID:      fmt.Sprintf("sp-cap-%03d", i),
			Repo:        "snissn/gomap",
			Client:      "agy",
			Model:       "claude-sonnet-4-6",
			Status:      "ok",
			StartNs:     base.Add(-time.Duration(i) * time.Minute).UnixNano(),
			DurationMs:  int64(50 + i*10),
			InputTokens: int64(100 + i),
			CostUSD:     0.001 * float64(i+1),
		}
	}
	if _, err := rowStore.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("rowStore.WriteSpans: %v", err)
	}
	if _, err := colStore.WriteSpans(ctx, batch); err != nil {
		t.Fatalf("colStore.WriteSpans: %v", err)
	}

	// Default MaxScanSpans=0 must NOT discard completed columnar results
	// against defaultMaxScanSpans (row-scan still caps at 20 with Truncated=true,
	// while columnar returns the exact full-window 35-span aggregate).
	defaultQ := RollupQuery{
		SinceNs:       base.Add(-2 * time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		ForceColumnar: true,
	}
	wantRowTrunc, err := rowStore.ComputeRollups(ctx, defaultQ)
	if err != nil {
		t.Fatalf("rowStore default ComputeRollups: %v", err)
	}
	gotColFull, err := colStore.ComputeRollups(ctx, defaultQ)
	if err != nil {
		t.Fatalf("colStore default ComputeRollups: %v", err)
	}
	if !wantRowTrunc.Truncated || wantRowTrunc.TotalSpans != 20 {
		t.Fatalf("expected rowStore Truncated=true TotalSpans=20, got truncated=%v total=%d", wantRowTrunc.Truncated, wantRowTrunc.TotalSpans)
	}
	if !gotColFull.ColumnarAggUsed || gotColFull.Truncated || gotColFull.TotalSpans != 35 {
		t.Fatalf("expected colStore uncapped columnar TotalSpans=35 Truncated=false, got columnar=%v truncated=%v total=%d path=%q", gotColFull.ColumnarAggUsed, gotColFull.Truncated, gotColFull.TotalSpans, gotColFull.ExecutionPath)
	}

	// Explicit small MaxScanSpans > 0 preserves newest-N truncation parity across both stores.
	capQ := RollupQuery{
		SinceNs:       base.Add(-2 * time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		MaxScanSpans:  15,
		ForceColumnar: true,
	}
	wantTrunc, err := rowStore.ComputeRollups(ctx, capQ)
	if err != nil {
		t.Fatalf("rowStore cap ComputeRollups: %v", err)
	}
	gotTrunc, err := colStore.ComputeRollups(ctx, capQ)
	if err != nil {
		t.Fatalf("colStore cap ComputeRollups: %v", err)
	}
	if !wantTrunc.Truncated || !gotTrunc.Truncated || gotTrunc.TotalSpans != 15 {
		t.Fatalf("expected explicit MaxScanSpans=15 truncated parity, got row=%v col=%v total=%d", wantTrunc.Truncated, gotTrunc.Truncated, gotTrunc.TotalSpans)
	}
	assertRollupParity(t, "explicit_small_max_scan_truncated", gotTrunc, wantTrunc)

	// Explicit MaxScanSpans above the window count must stay on the columnar path.
	fullQ := RollupQuery{
		SinceNs:       base.Add(-2 * time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		MaxScanSpans:  50,
		ForceColumnar: true,
	}
	wantFull, err := rowStore.ComputeRollups(ctx, fullQ)
	if err != nil {
		t.Fatalf("rowStore full ComputeRollups: %v", err)
	}
	gotFull, err := colStore.ComputeRollups(ctx, fullQ)
	if err != nil {
		t.Fatalf("colStore full ComputeRollups: %v", err)
	}
	if !gotFull.ColumnarAggUsed {
		t.Fatalf("expected ColumnarAggUsed=true when MaxScanSpans covers window, got path=%q", gotFull.ExecutionPath)
	}
	if gotFull.Truncated || gotFull.TotalSpans != 35 {
		t.Fatalf("expected Truncated=false TotalSpans=35, got truncated=%v total=%d", gotFull.Truncated, gotFull.TotalSpans)
	}
	assertRollupParity(t, "explicit_max_scan_full", gotFull, wantFull)
}

func TestRollups_AdaptiveWindowRouting(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "adaptive-routing-db"), TraceStoreOptions{
		DisableColumnar: false,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()
	if !ts.ColumnarEnabled() {
		t.Fatalf("expected ColumnarEnabled() == true")
	}

	spans := []SpanRecord{
		{
			TraceID:     "tr-1h",
			SpanID:      "sp-1h",
			Repo:        "snissn/gomap",
			Status:      "ok",
			StartNs:     now.Add(-30 * time.Minute).UnixNano(),
			DurationMs:  100,
			InputTokens: 200,
			CostUSD:     0.01,
		},
		{
			TraceID:     "tr-12h",
			SpanID:      "sp-12h",
			Repo:        "snissn/gomap",
			Status:      "ok",
			StartNs:     now.Add(-12 * time.Hour).UnixNano(),
			DurationMs:  200,
			InputTokens: 300,
			CostUSD:     0.02,
		},
		{
			TraceID:     "tr-5d",
			SpanID:      "sp-5d",
			Repo:        "snissn/gomap",
			Status:      "ok",
			StartNs:     now.Add(-5 * 24 * time.Hour).UnixNano(),
			DurationMs:  300,
			InputTokens: 400,
			CostUSD:     0.03,
		},
		{
			TraceID:     "tr-20d",
			SpanID:      "sp-20d",
			Repo:        "snissn/gomap",
			Status:      "ok",
			StartNs:     now.Add(-20 * 24 * time.Hour).UnixNano(),
			DurationMs:  400,
			InputTokens: 500,
			CostUSD:     0.04,
		},
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	cases := []struct {
		name         string
		q            RollupQuery
		wantColumnar bool
		wantPath     string
		wantSpans    int
	}{
		{
			name:         "window_1h_routes_to_row_scan",
			q:            RollupQuery{Window: time.Hour},
			wantColumnar: false,
			wantPath:     ExecutionPathRowScan,
			wantSpans:    1,
		},
		{
			name:         "window_24h_routes_to_row_scan",
			q:            RollupQuery{Window: 24 * time.Hour},
			wantColumnar: false,
			wantPath:     ExecutionPathRowScan,
			wantSpans:    2,
		},
		{
			name:         "default_window_routes_to_row_scan",
			q:            RollupQuery{},
			wantColumnar: false,
			wantPath:     ExecutionPathRowScan,
			wantSpans:    2,
		},
		{
			name: "explicit_24h_span_routes_to_row_scan",
			q: RollupQuery{
				SinceNs: now.Add(-24 * time.Hour).UnixNano(),
				UntilNs: now.UnixNano(),
			},
			wantColumnar: false,
			wantPath:     ExecutionPathRowScan,
			wantSpans:    2,
		},
		{
			name:         "window_7d_routes_to_columnar",
			q:            RollupQuery{Window: 7 * 24 * time.Hour},
			wantColumnar: true,
			wantPath:     ExecutionPathTypedColumnPart,
			wantSpans:    3,
		},
		{
			name:         "window_30d_routes_to_columnar",
			q:            RollupQuery{Window: 30 * 24 * time.Hour},
			wantColumnar: true,
			wantPath:     ExecutionPathTypedColumnPart,
			wantSpans:    4,
		},
		{
			name: "explicit_7d_span_routes_to_columnar",
			q: RollupQuery{
				SinceNs: now.Add(-7 * 24 * time.Hour).UnixNano(),
				UntilNs: now.UnixNano(),
			},
			wantColumnar: true,
			wantPath:     ExecutionPathTypedColumnPart,
			wantSpans:    3,
		},
		{
			name: "force_columnar_overrides_1h_window",
			q: RollupQuery{
				Window:        time.Hour,
				ForceColumnar: true,
			},
			wantColumnar: true,
			wantPath:     ExecutionPathTypedColumnPart,
			wantSpans:    1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ts.ComputeRollups(ctx, tc.q)
			if err != nil {
				t.Fatalf("ComputeRollups: %v", err)
			}
			if got.ColumnarAggUsed != tc.wantColumnar {
				t.Fatalf("ColumnarAggUsed=%v, want %v (path=%q)", got.ColumnarAggUsed, tc.wantColumnar, got.ExecutionPath)
			}
			if got.ExecutionPath != tc.wantPath {
				t.Fatalf("ExecutionPath=%q, want %q", got.ExecutionPath, tc.wantPath)
			}
			if got.TotalSpans != tc.wantSpans {
				t.Fatalf("TotalSpans=%d, want %d", got.TotalSpans, tc.wantSpans)
			}
		})
	}
}

var rollupQualityBase = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func rollupQualityQuery(forceColumnar bool, scope *SecurityContext) RollupQuery {
	return RollupQuery{
		SinceNs:       rollupQualityBase.Add(-48 * time.Hour).UnixNano(),
		UntilNs:       rollupQualityBase.Add(time.Hour).UnixNano(),
		Scope:         scope,
		ForceColumnar: forceColumnar,
	}
}

// openRollupStores writes the same spans to a row-only and a columnar store.
func openRollupStores(t *testing.T, opts TraceStoreOptions, spans []SpanRecord) (rowStore, colStore *TraceStore) {
	t.Helper()
	open := func(name string, disableColumnar bool) *TraceStore {
		o := opts
		o.DisableColumnar = disableColumnar
		ts, err := OpenTraceStore(filepath.Join(t.TempDir(), name), o)
		if err != nil {
			t.Fatalf("OpenTraceStore %s: %v", name, err)
		}
		t.Cleanup(func() { _ = ts.Close() })
		if _, err := ts.WriteSpans(context.Background(), append([]SpanRecord(nil), spans...)); err != nil {
			t.Fatalf("WriteSpans %s: %v", name, err)
		}
		return ts
	}
	return open("row-db", true), open("col-db", false)
}

// rollupBothPaths runs one query through both execution paths, checks that they
// agree and that the columnar path read at most one document per error span.
func rollupBothPaths(t *testing.T, opts TraceStoreOptions, spans []SpanRecord, scope *SecurityContext) TraceRollups {
	t.Helper()
	rowStore, colStore := openRollupStores(t, opts, spans)
	row, err := rowStore.ComputeRollups(context.Background(), rollupQualityQuery(false, scope))
	if err != nil {
		t.Fatalf("row scan: %v", err)
	}
	col, err := colStore.ComputeRollups(context.Background(), rollupQualityQuery(true, scope))
	if err != nil {
		t.Fatalf("columnar: %v", err)
	}
	if row.ColumnarAggUsed || !col.ColumnarAggUsed {
		t.Fatalf("unexpected paths: row=%q col=%q", row.ExecutionPath, col.ExecutionPath)
	}
	maxReads := col.ErrorSpans
	if opts.PayloadCipher != nil {
		maxReads += min(len(col.TopErrors), maxTopErrorGroups) // one more per returned encrypted group
	}
	if col.DocFetches > maxReads {
		t.Fatalf("columnar DocFetches=%d, want <= %d", col.DocFetches, maxReads)
	}
	assertRollupParity(t, "columnar vs row scan", col, row)
	return col
}

func rollupErrSpan(i int, errType, msg string) SpanRecord {
	return SpanRecord{
		TraceID:      fmt.Sprintf("tr-%05d", i),
		SpanID:       fmt.Sprintf("sp-%05d", i),
		Status:       "error",
		ErrorType:    errType,
		ErrorMessage: msg,
		StartNs:      rollupQualityBase.Add(-time.Duration(i) * time.Second).UnixNano(),
		DurationMs:   10,
	}
}

func TestRollups_LatencyIgnoresSpansWithoutDuration(t *testing.T) {
	logEvents := make([]SpanRecord, 0, 100)
	for i := 0; i < 90; i++ {
		sp := rollupErrSpan(i, "", "")
		sp.Status = "ok"
		sp.OpName = "log_event"
		sp.DurationMs = 0
		logEvents = append(logEvents, sp)
	}
	withCalls := logEvents
	for i := 90; i < 100; i++ {
		sp := rollupErrSpan(i, "", "")
		sp.Status = "ok"
		sp.OpName = "chat"
		sp.DurationMs = 100
		withCalls = append(withCalls, sp)
	}

	got := rollupBothPaths(t, TraceStoreOptions{}, withCalls, nil)
	if got.P50LatencyMs != 100 || got.P95LatencyMs != 100 || got.LatencySamples != 10 || got.TotalSpans != 100 {
		t.Fatalf("p50=%v p95=%v samples=%d spans=%d, want 100 100 10 100", got.P50LatencyMs, got.P95LatencyMs, got.LatencySamples, got.TotalSpans)
	}
	none := rollupBothPaths(t, TraceStoreOptions{}, logEvents, nil)
	if none.P50LatencyMs != 0 || none.LatencySamples != 0 || none.TotalSpans != 90 || none.DocFetches != 0 {
		t.Fatalf("log events only: %+v, want no samples and no document reads", none)
	}
}

func TestRollups_GroupErrorsByMessage(t *testing.T) {
	got := rollupBothPaths(t, TraceStoreOptions{}, []SpanRecord{
		rollupErrSpan(1, "timeout", "Shard 7  timed out after 30s"),
		rollupErrSpan(2, "deadline", "shard 12 timed out after 5s"),
		rollupErrSpan(3, "deadline", "shard 9 timed out\nafter 5s"),
		rollupErrSpan(4, "timeout", "connection refused"),
		rollupErrSpan(5, "timeout", ""),
		rollupErrSpan(6, "", "   "),
		rollupErrSpan(7, "timeout", ""),
	}, nil)
	if len(got.TopErrors) != 4 {
		t.Fatalf("got %d groups, want 4: %+v", len(got.TopErrors), got.TopErrors)
	}
	first := got.TopErrors[0]
	if first.Count != 3 || first.ErrorType != "deadline" || !reflect.DeepEqual(first.ErrorTypes, []string{"deadline", "timeout"}) {
		t.Fatalf("shard group = %+v, want count 3, type deadline, types [deadline timeout]", first)
	}
	if first.SampleTraceID != "tr-00001" || first.SampleMessage != "Shard 7  timed out after 30s" {
		t.Fatalf("shard group sample = %+v, want the newest span", first)
	}
	if g := got.TopErrors[1]; g.ErrorType != "timeout" || g.Count != 2 || g.SampleMessage != "" {
		t.Fatalf("spans without a message = %+v, want the timeout type group", g)
	}
	if g := got.TopErrors[2]; g.ErrorType != "error" || g.Count != 1 {
		t.Fatalf("span with no type or message = %+v, want type error", g)
	}
	if g := got.TopErrors[3]; g.SampleMessage != "connection refused" || g.Count != 1 {
		t.Fatalf("unrelated message = %+v, want its own group", g)
	}
	seen := map[string]bool{}
	for _, g := range got.TopErrors {
		if g.Fingerprint == "" || seen[g.Fingerprint] {
			t.Fatalf("empty or repeated fingerprint in %+v", got.TopErrors)
		}
		seen[g.Fingerprint] = true
	}
	if got.DocFetches > len(got.TopErrors) {
		t.Fatalf("DocFetches=%d, want <= len(TopErrors) (%d)", got.DocFetches, len(got.TopErrors))
	}
	if got.DocFetches != 2 {
		t.Fatalf("DocFetches=%d, want 2 (1 sample fetch per non-empty-message top group)", got.DocFetches)
	}
}

func TestRollups_ErrorSampleTieBreak(t *testing.T) {
	// Same start time and message: the lowest trace ID, then span ID, is the sample.
	spans := make([]SpanRecord, 0, 6)
	for i := 5; i >= 0; i-- {
		sp := rollupErrSpan(0, "timeout", fmt.Sprintf("failed (try %d)", i))
		sp.TraceID = fmt.Sprintf("tr-%d", i/2)
		sp.SpanID = fmt.Sprintf("sp-%d", i)
		spans = append(spans, sp)
	}
	got := rollupBothPaths(t, TraceStoreOptions{}, spans, nil)
	if len(got.TopErrors) != 1 || got.TopErrors[0].Count != 6 ||
		got.TopErrors[0].SampleTraceID != "tr-0" || got.TopErrors[0].SampleMessage != "failed (try 0)" {
		t.Fatalf("TopErrors=%+v, want one group sampled from tr-0/sp-0", got.TopErrors)
	}
}

// letterWord spells i with letters only, so normalization keeps each one distinct.
func letterWord(i int) string {
	return "w" + strings.NewReplacer("0", "g", "1", "h", "2", "i", "3", "j", "4", "k", "5", "l", "6", "m", "7", "n", "8", "o", "9", "p").Replace(fmt.Sprintf("%05d", i))
}

func TestRollups_LongSampleMessageIsClipped(t *testing.T) {
	// The two messages differ only after the clip point, so the group key must
	// come from the full text. "é" is 2 bytes and "界" is 3, so the byte limit
	// falls inside a character for some of these messages.
	blank := strings.Repeat(" ", 2*maxSampleMessageBytes)
	spans := []SpanRecord{
		rollupErrSpan(1, "a", blank+"first"),
		rollupErrSpan(2, "b", blank+"second"),
		rollupErrSpan(3, "c", strings.Repeat("é", maxSampleMessageBytes)),
		rollupErrSpan(4, "d", "x"+strings.Repeat("é", maxSampleMessageBytes)),
		rollupErrSpan(5, "e", strings.Repeat("界", maxSampleMessageBytes)),
		rollupErrSpan(6, "f", strings.Repeat("y", maxSampleMessageBytes)),
	}
	for name, opts := range map[string]TraceStoreOptions{
		"plain":     {},
		"encrypted": {PayloadCipher: xorQueryTestCipher{key: 0x5a}},
	} {
		t.Run(name, func(t *testing.T) {
			got := rollupBothPaths(t, opts, spans, nil)
			if len(got.TopErrors) != len(spans) {
				t.Fatalf("got %d groups, want %d", len(got.TopErrors), len(spans))
			}
			for i, g := range got.TopErrors {
				full, msg := spans[i].ErrorMessage, g.SampleMessage
				if len(full) <= maxSampleMessageBytes {
					if msg != full {
						t.Fatalf("group %s: a message at the limit was changed", g.ErrorType)
					}
					continue
				}
				kept, clipped := strings.CutSuffix(msg, "…")
				if !clipped || !utf8.ValidString(msg) || !strings.HasPrefix(full, kept) ||
					len(msg) > maxSampleMessageBytes || len(msg) < maxSampleMessageBytes-3 {
					t.Fatalf("group %s: bad clip, %d bytes ending %q", g.ErrorType, len(msg), msg[max(0, len(msg)-8):])
				}
			}
		})
	}
}

func TestRollups_CapsDistinctErrorGroups(t *testing.T) {
	// 1,000 newest distinct messages, then 30 older spans over 15 more messages,
	// then a repeat of an admitted one.
	spans := make([]SpanRecord, 0, 1031)
	for i := 0; i < 1000; i++ {
		spans = append(spans, rollupErrSpan(i, "timeout", "failed "+letterWord(i)))
	}
	for i := 1000; i < 1030; i++ {
		spans = append(spans, rollupErrSpan(i, "late", "failed "+letterWord(1000+i%15)))
	}
	spans = append(spans, rollupErrSpan(1030, "timeout", "failed "+letterWord(500)))

	got := rollupBothPaths(t, TraceStoreOptions{}, spans, nil)
	if len(got.TopErrors) != maxTopErrorGroups+1 {
		t.Fatalf("got %d groups, want %d plus other", len(got.TopErrors), maxTopErrorGroups)
	}
	if g := got.TopErrors[0]; g.Count != 2 || g.SampleTraceID != "tr-00500" {
		t.Fatalf("first group = %+v, want the repeated admitted message", g)
	}
	other := got.TopErrors[maxTopErrorGroups]
	if other.ErrorType != OtherErrorGroup || other.Fingerprint != OtherErrorGroup || other.Count != 30 ||
		other.SampleMessage != "" || other.SampleTraceID != "" {
		t.Fatalf("other = %+v, want 30 spans and no sample", other)
	}
}

// rollupCipher counts Decrypt calls and can fail them.
type rollupCipher struct {
	xorQueryTestCipher
	decrypts *atomic.Int64
	err      error
}

func (c rollupCipher) Decrypt(ctx context.Context, aad, ciphertext []byte) ([]byte, error) {
	c.decrypts.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	return c.xorQueryTestCipher.Decrypt(ctx, aad, ciphertext)
}

func secretSpans(word string) []SpanRecord {
	return []SpanRecord{
		rollupErrSpan(1, "timeout", word+" newest"),
		rollupErrSpan(2, "timeout", word+" older"),
		rollupErrSpan(3, "rate_limit", word+" newest"),
	}
}

// assertGroupedByTypeOnly checks for one group per type whose fingerprint does
// not depend on the message, so it cannot be used to guess the text.
func assertGroupedByTypeOnly(t *testing.T, got, otherText TraceRollups) {
	t.Helper()
	if len(got.TopErrors) != 2 || got.TopErrors[0].ErrorType != "timeout" || got.TopErrors[0].Count != 2 || got.TopErrors[1].ErrorType != "rate_limit" {
		t.Fatalf("TopErrors=%+v, want one group per type", got.TopErrors)
	}
	for i, g := range got.TopErrors {
		if g.Fingerprint == "" || g.Fingerprint != otherText.TopErrors[i].Fingerprint {
			t.Fatalf("fingerprint depends on the message: %+v vs %+v", g, otherText.TopErrors[i])
		}
	}
}

func TestRollups_RedactedScopeSeesNoErrorText(t *testing.T) {
	var decrypts atomic.Int64
	for name, opts := range map[string]TraceStoreOptions{
		"plain":     {},
		"encrypted": {PayloadCipher: rollupCipher{xorQueryTestCipher{key: 0x5a}, &decrypts, nil}},
	} {
		t.Run(name, func(t *testing.T) {
			scope := &SecurityContext{RedactPayloads: true}
			got := rollupBothPaths(t, opts, secretSpans("zebrafish"), scope)
			assertGroupedByTypeOnly(t, got, rollupBothPaths(t, opts, secretSpans("quokka"), scope))
			for _, g := range got.TopErrors {
				if g.SampleMessage != "" {
					t.Fatalf("sample exposed: %+v", g)
				}
			}
			if got.DocFetches != 0 || decrypts.Load() != 0 {
				t.Fatalf("DocFetches=%d decrypts=%d, want 0 and 0", got.DocFetches, decrypts.Load())
			}
		})
	}
}

func TestRollups_EncryptedErrorsGroupByType(t *testing.T) {
	var decrypts atomic.Int64
	opts := TraceStoreOptions{PayloadCipher: rollupCipher{xorQueryTestCipher{key: 0x5a}, &decrypts, nil}}
	got := rollupBothPaths(t, opts, secretSpans("zebrafish"), nil)
	if n := decrypts.Load(); n != 4 {
		t.Fatalf("decrypts=%d, want one per returned group on each path (4)", n)
	}
	assertGroupedByTypeOnly(t, got, rollupBothPaths(t, opts, secretSpans("quokka"), nil))
	for _, g := range got.TopErrors {
		if g.SampleMessage != "zebrafish newest" {
			t.Fatalf("group %+v, want the newest message decrypted", g)
		}
	}
}

func TestRollups_EncryptedSampleFailures(t *testing.T) {
	var decrypts atomic.Int64
	open := func(t *testing.T, dir string, cipher PayloadCipher) *TraceStore {
		ts, err := OpenTraceStore(dir, TraceStoreOptions{PayloadCipher: cipher})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ts.Close() })
		return ts
	}
	for _, tc := range []struct {
		name   string
		cipher PayloadCipher
		want   string
		err    bool
	}{
		{"revoked key", rollupCipher{xorQueryTestCipher{key: 0x5a}, &decrypts, crypto.ErrKeyRevoked}, CryptoShreddedPlaceholder, false},
		{"no cipher", nil, "", false},
		{"decrypt error", rollupCipher{xorQueryTestCipher{key: 0x5a}, &decrypts, errors.New("cipher down")}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "db")
			w := open(t, dir, xorQueryTestCipher{key: 0x5a})
			if _, err := w.WriteSpans(context.Background(), secretSpans("zebrafish")); err != nil {
				t.Fatal(err)
			}
			sp, found, err := w.GetSpan(context.Background(), "tr-00001", "sp-00001")
			if err != nil || !found || sp.PayloadEncAlg == "" {
				t.Fatalf("span not encrypted: %+v found=%v err=%v", sp, found, err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			ts := open(t, dir, tc.cipher)
			for _, forceColumnar := range []bool{false, true} {
				q := rollupQualityQuery(forceColumnar, nil)
				if !forceColumnar {
					q.SinceNs = rollupQualityBase.Add(-time.Hour).UnixNano() // short window: row scan
				}
				got, err := ts.ComputeRollups(context.Background(), q)
				if tc.err {
					if err == nil || strings.Contains(err.Error(), "zebrafish") {
						t.Fatalf("columnar=%v err=%v, want an error without message text", forceColumnar, err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if got.ColumnarAggUsed != forceColumnar || len(got.TopErrors) != 2 {
					t.Fatalf("columnar=%v got %+v, want 2 type groups", forceColumnar, got)
				}
				for _, g := range got.TopErrors {
					if g.SampleMessage != tc.want {
						t.Fatalf("columnar=%v sample=%q, want %q", forceColumnar, g.SampleMessage, tc.want)
					}
				}
			}
		})
	}
}

// Ciphertext cannot be clipped, so none may be kept while grouping.
func TestErrorGrouper_KeepsNoCiphertext(t *testing.T) {
	const types, size = 500, 256 << 10
	heap := func() uint64 {
		var ms runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&ms)
		return ms.HeapAlloc
	}
	before := heap()
	var g errorGrouper
	for i := 0; i < types; i++ {
		g.add(errorSpan{startNs: int64(i), traceID: "tr", spanID: fmt.Sprint(i), errorType: fmt.Sprintf("type-%d", i)},
			strings.Repeat(string(rune('a'+i%26)), size), "aead")
	}
	if after := heap(); after > before+(8<<20) {
		t.Fatalf("heap grew by %d MiB after %d ciphertexts of %d KiB", (after-before)>>20, types, size>>10)
	}
	if len(g.samples) != 0 || len(g.spans) != types {
		t.Fatalf("samples=%d spans=%d, want 0 and %d", len(g.samples), len(g.spans), types)
	}
}

func TestRollups_ManyEncryptedTypesReadOnlyReturnedSamples(t *testing.T) {
	const types = maxDistinctErrorGroups + 100
	spans := make([]SpanRecord, types)
	for i := range spans {
		spans[i] = rollupErrSpan(i, fmt.Sprintf("type-%04d", i), fmt.Sprintf("secret %d", i))
	}
	var decrypts atomic.Int64
	got := rollupBothPaths(t, TraceStoreOptions{PayloadCipher: rollupCipher{xorQueryTestCipher{key: 0x5a}, &decrypts, nil}}, spans, nil)
	if len(got.TopErrors) != maxTopErrorGroups+1 || got.TopErrors[maxTopErrorGroups].Count != 100 {
		t.Fatalf("TopErrors=%+v, want %d groups and 100 in other", got.TopErrors, maxTopErrorGroups)
	}
	for i, g := range got.TopErrors[:maxTopErrorGroups] {
		if g.SampleMessage != fmt.Sprintf("secret %d", i) {
			t.Fatalf("group %d = %+v, want its own decrypted sample", i, g)
		}
	}
	if got.DocFetches != types+maxTopErrorGroups || decrypts.Load() != 2*maxTopErrorGroups {
		t.Fatalf("columnar DocFetches=%d decrypts=%d, want %d and %d on two paths", got.DocFetches, decrypts.Load(), types+maxTopErrorGroups, 2*maxTopErrorGroups)
	}
}

// The document of an encrypted sample may go away or change after grouping. The
// group stays, without a sample, unless the scan holds a snapshot that has it.
func TestRollups_EncryptedSampleDocChanges(t *testing.T) {
	ctx := context.Background()
	opts := TraceStoreOptions{
		PayloadCipher: xorQueryTestCipher{key: 0x5a},
		RawPayloadTTL: time.Hour,
		MetadataTTL:   2 * time.Hour,
	}
	span := rollupErrSpan(1, "timeout", "zebrafish")
	span.AgentID = "agent-1"
	changes := map[string]func(*TraceStore) error{
		"deleted": func(ts *TraceStore) error {
			res, err := ts.Prune(ctx, rollupQualityBase.Add(3*time.Hour))
			if err == nil && res.DeletedSpans != 1 {
				err = fmt.Errorf("deleted %d spans, want 1", res.DeletedSpans)
			}
			return err
		},
		"stripped": func(ts *TraceStore) error {
			res, err := ts.Prune(ctx, rollupQualityBase.Add(90*time.Minute))
			if err == nil && res.StrippedPayloads != 1 {
				err = fmt.Errorf("stripped %d spans, want 1", res.StrippedPayloads)
			}
			return err
		},
		"deleted and written again": func(ts *TraceStore) error {
			if _, err := ts.Prune(ctx, rollupQualityBase.Add(3*time.Hour)); err != nil {
				return err
			}
			sp := span
			sp.ErrorMessage = "quokka"
			_, err := ts.WriteSpans(ctx, []SpanRecord{sp})
			return err
		},
	}
	paths := []struct {
		name            string
		disableColumnar bool
		agentID         string
		want            string
	}{
		{"columnar", false, "", ""},
		{"row scan by index", true, "agent-1", ""},
		{"row scan in a snapshot", true, "", "zebrafish"},
	}
	for name, change := range changes {
		for _, path := range paths {
			t.Run(name+"/"+path.name, func(t *testing.T) {
				o := opts
				o.DisableColumnar = path.disableColumnar
				ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "db"), o)
				if err != nil {
					t.Fatal(err)
				}
				defer ts.Close()
				if _, err := ts.WriteSpans(ctx, []SpanRecord{span}); err != nil {
					t.Fatal(err)
				}
				calls := 0
				beforeEncryptedSampleRead = func() {
					calls++
					if err := change(ts); err != nil {
						t.Errorf("change: %v", err)
					}
				}
				defer func() { beforeEncryptedSampleRead = nil }()
				q := rollupQualityQuery(!path.disableColumnar, nil)
				q.AgentID = path.agentID
				got, err := ts.ComputeRollups(ctx, q)
				if err != nil {
					t.Fatal(err)
				}
				if calls != 1 || got.ColumnarAggUsed == path.disableColumnar || got.DocFetches != 2 {
					t.Fatalf("calls=%d path=%q DocFetches=%d, want 1 call and 2 reads", calls, got.ExecutionPath, got.DocFetches)
				}
				if len(got.TopErrors) != 1 || got.TopErrors[0].Count != 1 || got.TopErrors[0].SampleMessage != path.want {
					t.Fatalf("TopErrors=%+v, want one timeout group with sample %q", got.TopErrors, path.want)
				}
			})
		}
	}
}

// Encrypted errors must not change the groups that plain errors of the same type get.
func TestRollups_EncryptedAndPlainErrorsStayApart(t *testing.T) {
	ctx := context.Background()
	plain := []SpanRecord{
		rollupErrSpan(11, "timeout", "plain failure"),
		rollupErrSpan(12, "timeout", ""),
	}
	want := rollupBothPaths(t, TraceStoreOptions{}, plain, nil).TopErrors

	for _, disableColumnar := range []bool{true, false} {
		dir := filepath.Join(t.TempDir(), "db")
		write := func(cipher PayloadCipher, spans []SpanRecord) *TraceStore {
			ts, err := OpenTraceStore(dir, TraceStoreOptions{DisableColumnar: disableColumnar, PayloadCipher: cipher})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ts.WriteSpans(ctx, spans); err != nil {
				t.Fatal(err)
			}
			return ts
		}
		if err := write(nil, plain).Close(); err != nil {
			t.Fatal(err)
		}
		// Same type, one with the very same text; both newer than the plain spans.
		ts := write(xorQueryTestCipher{key: 0x5a}, []SpanRecord{
			rollupErrSpan(1, "timeout", "plain failure"),
			rollupErrSpan(2, "timeout", "zebrafish"),
		})
		got, err := ts.ComputeRollups(ctx, rollupQualityQuery(!disableColumnar, nil))
		if err != nil {
			t.Fatal(err)
		}
		if got.ColumnarAggUsed == disableColumnar || len(got.TopErrors) != 3 {
			t.Fatalf("path=%q TopErrors=%+v, want 3 groups", got.ExecutionPath, got.TopErrors)
		}
		if enc := got.TopErrors[0]; enc.Count != 2 || enc.SampleTraceID != "tr-00001" {
			t.Fatalf("encrypted group = %+v, want its own 2 spans", enc)
		}
		if !reflect.DeepEqual(got.TopErrors[1:], want) {
			t.Fatalf("plain groups = %+v, want them unchanged: %+v", got.TopErrors[1:], want)
		}
		if err := ts.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRollups_ColumnarErrorReadsHonourCancellation(t *testing.T) {
	_, colStore := openRollupStores(t, TraceStoreOptions{}, []SpanRecord{
		rollupErrSpan(1, "timeout", "a"), rollupErrSpan(2, "timeout", "b"),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	beforeErrorDocReads = cancel
	defer func() { beforeErrorDocReads = nil }()
	if _, err := colStore.ComputeRollups(ctx, rollupQualityQuery(true, nil)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
}

// A span removed or stripped between the column scan and its document read must
// give the same answer as a row scan run after the change.
func TestRollups_ErrorDocChangesMidRead(t *testing.T) {
	spans := []SpanRecord{
		rollupErrSpan(1, "timeout", "first failure"),
		rollupErrSpan(2, "timeout", "second failure"),
		rollupErrSpan(3, "rate_limit", "third failure"),
	}
	cases := []struct {
		name string
		opts TraceStoreOptions
		now  time.Time
		want int
	}{
		{"stripped", TraceStoreOptions{RawPayloadTTL: time.Hour, MetadataTTL: 1000 * time.Hour}, rollupQualityBase.Add(2 * time.Hour), 3},
		{"deleted", TraceStoreOptions{RawPayloadTTL: time.Hour, MetadataTTL: 2 * time.Hour}, rollupQualityBase.Add(2*time.Hour - 1500*time.Millisecond), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rowStore, colStore := openRollupStores(t, tc.opts, spans)
			if _, err := rowStore.Prune(context.Background(), tc.now); err != nil {
				t.Fatal(err)
			}
			row, err := rowStore.ComputeRollups(context.Background(), rollupQualityQuery(false, nil))
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			beforeErrorDocReads = func() {
				if calls++; calls == 1 {
					if _, err := colStore.Prune(context.Background(), tc.now); err != nil {
						t.Errorf("Prune: %v", err)
					}
				}
			}
			defer func() { beforeErrorDocReads = nil }()
			col, err := colStore.ComputeRollups(context.Background(), rollupQualityQuery(true, nil))
			if err != nil {
				t.Fatal(err)
			}
			if calls == 0 || row.TotalSpans != tc.want {
				t.Fatalf("calls=%d row spans=%d, want the hook to run and %d spans", calls, row.TotalSpans, tc.want)
			}
			assertRollupParity(t, tc.name, col, row)
		})
	}
}

// Row scans through an equality index do not run newest first, so grouping must
// not depend on the order in which spans arrive, even beyond the group cap.
func TestErrorGrouper_ArrivalOrderDoesNotMatter(t *testing.T) {
	const n = 3 * maxDistinctErrorGroups
	group := func(order []int) []ErrorGroup {
		var g errorGrouper
		for _, i := range order {
			sp := rollupErrSpan(i, "timeout", "failed "+letterWord(i*7%(2*maxDistinctErrorGroups)))
			g.add(errorSpan{startNs: sp.StartNs, traceID: sp.TraceID, spanID: sp.SpanID, errorType: sp.ErrorType}, sp.ErrorMessage+fmt.Sprintf(" #%d", i), "")
		}
		if len(g.samples) > maxDistinctErrorGroups {
			t.Fatalf("kept %d samples, want at most %d", len(g.samples), maxDistinctErrorGroups)
		}
		out, err := g.groups(nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	newestFirst := make([]int, n)
	oldestFirst := make([]int, n)
	for i := range newestFirst {
		newestFirst[i] = i
		oldestFirst[i] = n - 1 - i
	}
	want := group(newestFirst)
	if len(want) != maxTopErrorGroups+1 || want[0].SampleMessage == "" {
		t.Fatalf("groups=%+v, want the top groups with samples, and other", want)
	}
	orders := [][]int{oldestFirst}
	for seed := int64(1); seed <= 3; seed++ {
		orders = append(orders, rand.New(rand.NewSource(seed)).Perm(n))
	}
	for i, order := range orders {
		if got := group(order); !reflect.DeepEqual(got, want) {
			t.Fatalf("order %d:\ngot  %+v\nwant %+v", i, got, want)
		}
	}
}

func TestNormalizeErrorMessage(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{" \t\n", ""},
		{"  Connection\t\nREFUSED  ", "connection refused"},
		{"span 3F2504E0-4F89-41D3-9A0C-0305E82C3301 gone", "span <uuid> gone"},
		{"commit deadbeef01 missing", "commit <hex> missing"},
		{"at 0x7ffe12", "at <hex>"},
		{"req_9f8e7d6c5b4a", "req_<hex>"},
		{"retry 3 of 12345678 in 1.5s", "retry <n> of <n> in <n>s"},
		{"shard7 abcdefab", "shard<n> <hex>"},
		{"decade facade", "decade facade"},
		{"ÉCHEC réseau 5", "échec réseau <n>"},
	}
	for _, tc := range cases {
		if got := normalizeErrorMessage(tc.in); got != tc.want {
			t.Errorf("normalizeErrorMessage(%q)=%q, want %q", tc.in, got, tc.want)
		}
	}
	for _, in := range []string{strings.Repeat("é", 500), strings.Repeat("x ", 500), strings.Repeat("7 ", 500)} {
		got := normalizeErrorMessage(in)
		if len(got) > maxNormalizedErrorBytes || len(got) < maxNormalizedErrorBytes-5 || strings.ToValidUTF8(got, "?") != got {
			t.Errorf("cap: got %d bytes %q", len(got), got)
		}
	}
}

func TestComputeRollups_ColumnarInAndEnforceRLS(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	t.Run("agent_sessions_columnar_in_and_disjunction_parity", func(t *testing.T) {
		rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-db"), TraceStoreOptions{DisableColumnar: true})
		if err != nil {
			t.Fatalf("OpenTraceStore row: %v", err)
		}
		defer rowStore.Close()
		colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-db"), TraceStoreOptions{DisableColumnar: false})
		if err != nil {
			t.Fatalf("OpenTraceStore col: %v", err)
		}
		defer colStore.Close()

		// Write 3 separate batches (3 typed_column_part parts) so zone pruning can
		// skip non-matching parts and disjunction soundness across parts is tested.
		batches := [][]SpanRecord{
			// Part 0: pure session-matched spans (no agent_id recorded, like Claude/Codex clients).
			{
				{TraceID: "tr-s1", SpanID: "sp-1", SessionID: "sess-a", AgentID: "", Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-10 * time.Hour).UnixNano(), DurationMs: 100, InputTokens: 500, CostUSD: 0.01},
				{TraceID: "tr-s2", SpanID: "sp-2", SessionID: "sess-b", AgentID: "other-agent", Repo: "tree-db/treedb", Status: "error", ErrorType: "timeout", ErrorMessage: "timed out", StartNs: base.Add(-9 * time.Hour).UnixNano(), DurationMs: 250, InputTokens: 300, CostUSD: 0.02},
			},
			// Part 1: unrelated sessions only (should be zone-pruned when querying sess-a/sess-b without direct agent matches).
			{
				{TraceID: "tr-u1", SpanID: "sp-3", SessionID: "sess-z1", AgentID: "someone-else", Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-8 * time.Hour).UnixNano(), DurationMs: 40, InputTokens: 100, CostUSD: 0.005},
				{TraceID: "tr-u2", SpanID: "sp-4", SessionID: "sess-z2", AgentID: "", Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-7 * time.Hour).UnixNano(), DurationMs: 60, InputTokens: 150, CostUSD: 0.005},
			},
			// Part 2: direct agent_id match on a different session (tests OR soundness with AgentSessions).
			{
				{TraceID: "tr-w1", SpanID: "sp-5", SessionID: "sess-w1", AgentID: "worker-alpha", Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-6 * time.Hour).UnixNano(), DurationMs: 180, InputTokens: 400, CostUSD: 0.03},
			},
		}
		for i, b := range batches {
			if _, err := rowStore.WriteSpans(ctx, b); err != nil {
				t.Fatalf("rowStore.WriteSpans(%d): %v", i, err)
			}
			if _, err := colStore.WriteSpans(ctx, b); err != nil {
				t.Fatalf("colStore.WriteSpans(%d): %v", i, err)
			}
		}

		// Case 1: standalone agentSessions (AgentID == "") -> ColumnZoneOpIn on session_id
		// with PartsPruned > 0 and zero out-of-snapshot probes.
		var inStats collections.ColumnarBatchScanStats
		inHook := func(st collections.ColumnarBatchScanStats) { inStats = st }
		onColumnarScanStats.Store(&inHook)
		t.Cleanup(func() { onColumnarScanStats.Store(nil) })

		qIn := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			AgentSessions: []string{"sess-a", "sess-b"},
			ForceColumnar: true,
		}
		wantIn, err := rowStore.ComputeRollups(ctx, qIn)
		if err != nil {
			t.Fatalf("rowStore qIn: %v", err)
		}
		gotIn, err := colStore.ComputeRollups(ctx, qIn)
		if err != nil {
			t.Fatalf("colStore qIn: %v", err)
		}
		onColumnarScanStats.Store(nil)
		if !gotIn.ColumnarAggUsed {
			t.Fatalf("expected ColumnarAggUsed=true for agentSessions IN query, got path=%q", gotIn.ExecutionPath)
		}
		if gotIn.TotalSpans != 2 {
			t.Fatalf("qIn TotalSpans=%d, want 2", gotIn.TotalSpans)
		}
		if inStats.PartsPruned == 0 {
			t.Fatalf("expected ColumnZoneOpIn on session_id to prune non-matching parts (PartsTotal=%d PartsPruned=%d PartsScanned=%d)", inStats.PartsTotal, inStats.PartsPruned, inStats.PartsScanned)
		}
		assertRollupParity(t, "agent_sessions_in", gotIn, wantIn)

		// Case 2: disjunction across parts (agent_id="worker-alpha" in Part 2 OR session_id IN {"sess-b"} in Part 0),
		// evaluated snapshot-safely via PreFilter + both projected columns.
		var orStats collections.ColumnarBatchScanStats
		orHook := func(st collections.ColumnarBatchScanStats) { orStats = st }
		onColumnarScanStats.Store(&orHook)

		qOr := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			AgentID:       "worker-alpha",
			AgentSessions: []string{"sess-b"},
			ForceColumnar: true,
		}
		wantOr, err := rowStore.ComputeRollups(ctx, qOr)
		if err != nil {
			t.Fatalf("rowStore qOr: %v", err)
		}
		gotOr, err := colStore.ComputeRollups(ctx, qOr)
		if err != nil {
			t.Fatalf("colStore qOr: %v", err)
		}
		onColumnarScanStats.Store(nil)
		if !gotOr.ColumnarAggUsed {
			t.Fatalf("expected ColumnarAggUsed=true for agent_id OR agentSessions query, got path=%q", gotOr.ExecutionPath)
		}
		if gotOr.TotalSpans != 2 {
			t.Fatalf("qOr TotalSpans=%d, want 2", gotOr.TotalSpans)
		}
		if orStats.PartsPruned == 0 {
			t.Fatalf("expected PreFilter disjunction to prune non-matching Part 1 (PartsTotal=%d PartsPruned=%d PartsScanned=%d)", orStats.PartsTotal, orStats.PartsPruned, orStats.PartsScanned)
		}
		assertRollupParity(t, "agent_sessions_or_disjunction", gotOr, wantOr)

		// Case 3: AgentID + AgentSessions + SessionID all set simultaneously.
		// 3a: SessionID matches a direct agent_id span whose session is NOT in AgentSessions.
		qAllDirect := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			AgentID:       "worker-alpha",
			AgentSessions: []string{"sess-b"},
			SessionID:     "sess-w1",
			ForceColumnar: true,
		}
		wantAllDirect, err := rowStore.ComputeRollups(ctx, qAllDirect)
		if err != nil {
			t.Fatalf("rowStore qAllDirect: %v", err)
		}
		gotAllDirect, err := colStore.ComputeRollups(ctx, qAllDirect)
		if err != nil {
			t.Fatalf("colStore qAllDirect: %v", err)
		}
		if !gotAllDirect.ColumnarAggUsed || gotAllDirect.TotalSpans != 1 {
			t.Fatalf("qAllDirect got columnar=%v spans=%d, want true / 1", gotAllDirect.ColumnarAggUsed, gotAllDirect.TotalSpans)
		}
		assertRollupParity(t, "agent_id_sessions_and_session_id_direct", gotAllDirect, wantAllDirect)

		// 3b: SessionID matches a span in AgentSessions whose agent_id != AgentID.
		qAllSess := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			AgentID:       "worker-alpha",
			AgentSessions: []string{"sess-b"},
			SessionID:     "sess-b",
			ForceColumnar: true,
		}
		wantAllSess, err := rowStore.ComputeRollups(ctx, qAllSess)
		if err != nil {
			t.Fatalf("rowStore qAllSess: %v", err)
		}
		gotAllSess, err := colStore.ComputeRollups(ctx, qAllSess)
		if err != nil {
			t.Fatalf("colStore qAllSess: %v", err)
		}
		if !gotAllSess.ColumnarAggUsed || gotAllSess.TotalSpans != 1 {
			t.Fatalf("qAllSess got columnar=%v spans=%d, want true / 1", gotAllSess.ColumnarAggUsed, gotAllSess.TotalSpans)
		}
		assertRollupParity(t, "agent_id_sessions_and_session_id_via_sessions", gotAllSess, wantAllSess)

		// 3c: Newly written direct agent_id span with explicit SessionID not in AgentSessions
		// (verifies zero stale probe / snapshot omission when direct agent appears later).
		qLate := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			AgentID:       "late-direct-agent",
			AgentSessions: []string{"sess-b"},
			SessionID:     "sess-late",
			ForceColumnar: true,
		}
		beforeLate, err := colStore.ComputeRollups(ctx, qLate)
		if err != nil || !beforeLate.ColumnarAggUsed || beforeLate.TotalSpans != 0 {
			t.Fatalf("beforeLate got columnar=%v spans=%d err=%v, want true/0/nil", beforeLate.ColumnarAggUsed, beforeLate.TotalSpans, err)
		}
		lateSpan := []SpanRecord{{
			TraceID: "tr-late", SpanID: "sp-late", SessionID: "sess-late", AgentID: "late-direct-agent",
			Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-1 * time.Hour).UnixNano(), DurationMs: 90, InputTokens: 250,
		}}
		if _, err := rowStore.WriteSpans(ctx, lateSpan); err != nil {
			t.Fatalf("rowStore.WriteSpans late: %v", err)
		}
		if _, err := colStore.WriteSpans(ctx, lateSpan); err != nil {
			t.Fatalf("colStore.WriteSpans late: %v", err)
		}
		wantLate, err := rowStore.ComputeRollups(ctx, qLate)
		if err != nil {
			t.Fatalf("rowStore qLate: %v", err)
		}
		gotLate, err := colStore.ComputeRollups(ctx, qLate)
		if err != nil {
			t.Fatalf("colStore qLate: %v", err)
		}
		if !gotLate.ColumnarAggUsed || gotLate.TotalSpans != 1 {
			t.Fatalf("afterLate got columnar=%v spans=%d, want true / 1", gotLate.ColumnarAggUsed, gotLate.TotalSpans)
		}
		assertRollupParity(t, "agent_id_sessions_and_session_id_after_write", gotLate, wantLate)
	})

	t.Run("engine_rls_tenant_scoped_columnar_zero_leaks", func(t *testing.T) {
		rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-rls-db"), TraceStoreOptions{
			DisableColumnar: true,
			EnableEngineRLS: true,
		})
		if err != nil {
			t.Fatalf("OpenTraceStore row RLS: %v", err)
		}
		defer rowStore.Close()
		colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-rls-db"), TraceStoreOptions{
			DisableColumnar: false,
			EnableEngineRLS: true,
		})
		if err != nil {
			t.Fatalf("OpenTraceStore col RLS: %v", err)
		}
		defer colStore.Close()

		// Separate tenant parts plus a mixed-tenant part to exercise both zone pruning and batch.Visible masking.
		batches := [][]SpanRecord{
			{
				{TraceID: "tr-ta-1", SpanID: "sp-1", TenantID: "tenant-alpha", Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-12 * time.Hour).UnixNano(), DurationMs: 120, InputTokens: 1000, CostUSD: 0.05},
				{TraceID: "tr-ta-2", SpanID: "sp-2", TenantID: "tenant-alpha", Repo: "tree-db/treedb", Status: "error", ErrorType: "rate_limit", ErrorMessage: "alpha secret error", StartNs: base.Add(-11 * time.Hour).UnixNano(), DurationMs: 220, InputTokens: 400, CostUSD: 0.02},
			},
			{
				{TraceID: "tr-tb-1", SpanID: "sp-3", TenantID: "tenant-beta", Repo: "tree-db/treedb", Status: "error", ErrorType: "timeout", ErrorMessage: "beta secret error", StartNs: base.Add(-10 * time.Hour).UnixNano(), DurationMs: 999, InputTokens: 9000, CostUSD: 0.99},
			},
			{
				{TraceID: "tr-ta-3", SpanID: "sp-4", TenantID: "tenant-alpha", Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-9 * time.Hour).UnixNano(), DurationMs: 80, InputTokens: 600, CostUSD: 0.03},
				{TraceID: "tr-tb-2", SpanID: "sp-5", TenantID: "tenant-beta", Repo: "tree-db/treedb", Status: "ok", StartNs: base.Add(-8 * time.Hour).UnixNano(), DurationMs: 777, InputTokens: 7000, CostUSD: 0.77},
			},
		}
		for i, b := range batches {
			if _, err := rowStore.WriteSpans(ctx, b); err != nil {
				t.Fatalf("rowStore.WriteSpans(%d): %v", i, err)
			}
			if _, err := colStore.WriteSpans(ctx, b); err != nil {
				t.Fatalf("colStore.WriteSpans(%d): %v", i, err)
			}
		}

		// 1. Tenant-scoped query via Scope.TenantID.
		var rlsStats collections.ColumnarBatchScanStats
		rlsHook := func(st collections.ColumnarBatchScanStats) { rlsStats = st }
		onColumnarScanStats.Store(&rlsHook)
		t.Cleanup(func() { onColumnarScanStats.Store(nil) })

		qTenant := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			Scope:         &SecurityContext{TenantID: "tenant-alpha"},
			ForceColumnar: true,
		}
		wantTenant, err := rowStore.ComputeRollups(ctx, qTenant)
		if err != nil {
			t.Fatalf("rowStore tenant RLS: %v", err)
		}
		gotTenant, err := colStore.ComputeRollups(ctx, qTenant)
		if err != nil {
			t.Fatalf("colStore tenant RLS: %v", err)
		}
		onColumnarScanStats.Store(nil)
		if !gotTenant.ColumnarAggUsed {
			t.Fatalf("expected ColumnarAggUsed=true with EnableEngineRLS tenant scope, got path=%q", gotTenant.ExecutionPath)
		}
		if rlsStats.PartsPruned == 0 {
			t.Fatalf("expected EngineRLS tenant zone pruning to prune tenant-beta part (PartsTotal=%d PartsPruned=%d PartsScanned=%d)", rlsStats.PartsTotal, rlsStats.PartsPruned, rlsStats.PartsScanned)
		}
		if gotTenant.TotalSpans != 3 || gotTenant.InputTokens != 2000 {
			t.Fatalf("unexpected tenant-alpha totals: %+v", gotTenant)
		}
		for _, eg := range gotTenant.TopErrors {
			if strings.Contains(eg.SampleMessage, "beta secret") || eg.ErrorType == "timeout" {
				t.Fatalf("cross-tenant leak in TopErrors: %+v", eg)
			}
		}
		assertRollupParity(t, "engine_rls_tenant_alpha", gotTenant, wantTenant)

		// 2. Context-attached Principal without Scope (verifies engine RLS enforcement independent of Scope).
		ctxAlpha := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-alpha"})
		qCtxPrincipal := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			ForceColumnar: true,
		}
		gotCtxPrincipal, err := colStore.ComputeRollups(ctxAlpha, qCtxPrincipal)
		if err != nil {
			t.Fatalf("colStore ctx principal RLS: %v", err)
		}
		if !gotCtxPrincipal.ColumnarAggUsed {
			t.Fatalf("expected ColumnarAggUsed=true with context Principal RLS, got path=%q", gotCtxPrincipal.ExecutionPath)
		}
		assertRollupParity(t, "engine_rls_ctx_principal", gotCtxPrincipal, wantTenant)

		// 3. Unscoped admin caller (Scope == nil, no ctx principal -> AllowBypass: true).
		qAdmin := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			ForceColumnar: true,
		}
		wantAdmin, err := rowStore.ComputeRollups(ctx, qAdmin)
		if err != nil {
			t.Fatalf("rowStore admin bypass: %v", err)
		}
		gotAdmin, err := colStore.ComputeRollups(ctx, qAdmin)
		if err != nil {
			t.Fatalf("colStore admin bypass: %v", err)
		}
		if !gotAdmin.ColumnarAggUsed {
			t.Fatalf("expected ColumnarAggUsed=true for admin bypass, got path=%q", gotAdmin.ExecutionPath)
		}
		if gotAdmin.TotalSpans != 5 {
			t.Fatalf("admin bypass TotalSpans=%d, want 5", gotAdmin.TotalSpans)
		}
		assertRollupParity(t, "engine_rls_admin_bypass", gotAdmin, wantAdmin)
	})

	t.Run("exceeds_default_max_scan_spans_returns_exact_uncapped_columnar", func(t *testing.T) {
		prevDefault := defaultMaxScanSpans
		defaultMaxScanSpans = 20
		t.Cleanup(func() { defaultMaxScanSpans = prevDefault })

		colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-uncapped-db"), TraceStoreOptions{DisableColumnar: false})
		if err != nil {
			t.Fatalf("OpenTraceStore col: %v", err)
		}
		defer colStore.Close()

		const total = 45
		spans := make([]SpanRecord, total)
		for i := range spans {
			spans[i] = SpanRecord{
				TraceID:     fmt.Sprintf("tr-u-%03d", i/3),
				SpanID:      fmt.Sprintf("sp-u-%03d", i),
				Repo:        "tree-db/treedb-repo-mcp",
				Status:      "ok",
				StartNs:     base.Add(-time.Duration(i) * time.Minute).UnixNano(),
				DurationMs:  int64(10 + i),
				InputTokens: 100,
			}
		}
		if _, err := colStore.WriteSpans(ctx, spans); err != nil {
			t.Fatalf("WriteSpans: %v", err)
		}

		// Default MaxScanSpans == 0 must NOT discard completed columnar aggregate.
		got, err := colStore.ComputeRollups(ctx, RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			ForceColumnar: true,
		})
		if err != nil {
			t.Fatalf("ComputeRollups default: %v", err)
		}
		if !got.ColumnarAggUsed {
			t.Fatalf("expected ColumnarAggUsed=true, got path=%q", got.ExecutionPath)
		}
		if got.Truncated || !got.Complete {
			t.Fatalf("expected Truncated=false Complete=true, got truncated=%v complete=%v", got.Truncated, got.Complete)
		}
		if got.TotalSpans != total || got.InputTokens != total*100 {
			t.Fatalf("expected exact TotalSpans=%d InputTokens=%d, got %d / %d", total, total*100, got.TotalSpans, got.InputTokens)
		}

		// Explicit caller override MaxScanSpans > 0 short-circuits early during
		// the columnar scan and falls back cleanly to newest-first row_scan.
		capQ := RollupQuery{
			SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			MaxScanSpans:  12,
			ForceColumnar: true,
		}
		capRes, capFallback, err := colStore.computeRollupsColumnarWithCap(ctx, capQ.filter(base), capQ.MaxScanSpans)
		if err != nil || !capFallback {
			t.Fatalf("expected early-stop fallback for explicit MaxScanSpans=12, got fallback=%v err=%v", capFallback, err)
		}
		if capRes.TotalSpans != 0 || capRes.LatencySamples != 0 {
			t.Fatalf("expected early-stop columnar cap to skip post-scan merge, got spans=%d latencySamples=%d", capRes.TotalSpans, capRes.LatencySamples)
		}
		gotCap, err := colStore.ComputeRollups(ctx, capQ)
		if err != nil {
			t.Fatalf("ComputeRollups explicit cap: %v", err)
		}
		if !gotCap.Truncated || gotCap.TotalSpans != 12 {
			t.Fatalf("expected explicit MaxScanSpans=12 to truncate at 12, got truncated=%v total=%d", gotCap.Truncated, gotCap.TotalSpans)
		}
	})
}

func TestComputeRollups_AllowedReposMixedCaseParity(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-case-db"), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore row: %v", err)
	}
	defer rowStore.Close()
	colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-case-db"), TraceStoreOptions{DisableColumnar: false})
	if err != nil {
		t.Fatalf("OpenTraceStore col: %v", err)
	}
	defer colStore.Close()

	// Write each mixed-case repo in its OWN batch/part so a buggy case-sensitive
	// ColumnZoneOpIn pushdown would falsely prune entire parts!
	batches := [][]SpanRecord{
		{
			{TraceID: "tr-mc-1", SpanID: "sp-1", Repo: "Tree-DB/TreeDB-Repo-MCP", Status: "ok", StartNs: base.Add(-5 * time.Hour).UnixNano(), DurationMs: 50, InputTokens: 200},
		},
		{
			{TraceID: "tr-mc-2", SpanID: "sp-2", Repo: "SNISSN/GoMap", Status: "error", ErrorType: "timeout", ErrorMessage: "mixed case err", StartNs: base.Add(-4 * time.Hour).UnixNano(), DurationMs: 150, InputTokens: 300},
		},
		{
			{TraceID: "tr-mc-3", SpanID: "sp-3", Repo: "  Tree-DB/TreeDB-Repo-MCP  ", Status: "ok", StartNs: base.Add(-3 * time.Hour).UnixNano(), DurationMs: 75, InputTokens: 400},
		},
		{
			{TraceID: "tr-mc-4", SpanID: "sp-4", Repo: "OtherOrg/Excluded-Repo", Status: "ok", StartNs: base.Add(-2 * time.Hour).UnixNano(), DurationMs: 999, InputTokens: 9000},
		},
	}
	for i, b := range batches {
		if _, err := rowStore.WriteSpans(ctx, b); err != nil {
			t.Fatalf("rowStore.WriteSpans(%d): %v", i, err)
		}
		if _, err := colStore.WriteSpans(ctx, b); err != nil {
			t.Fatalf("colStore.WriteSpans(%d): %v", i, err)
		}
	}

	q := RollupQuery{
		SinceNs: base.Add(-48 * time.Hour).UnixNano(),
		UntilNs: base.Add(time.Hour).UnixNano(),
		Scope: &SecurityContext{
			AllowedRepos: []string{"tree-db/treedb-repo-mcp", "snissn/gomap"},
		},
		ForceColumnar: true,
	}
	want, err := rowStore.ComputeRollups(ctx, q)
	if err != nil {
		t.Fatalf("rowStore ComputeRollups: %v", err)
	}
	got, err := colStore.ComputeRollups(ctx, q)
	if err != nil {
		t.Fatalf("colStore ComputeRollups: %v", err)
	}
	if !got.ColumnarAggUsed {
		t.Fatalf("expected ColumnarAggUsed=true for AllowedRepos mixed-case query, got path=%q", got.ExecutionPath)
	}
	if got.TotalSpans != 3 || got.InputTokens != 900 {
		t.Fatalf("expected 3 mixed-case matching spans (900 tokens), got spans=%d tokens=%d", got.TotalSpans, got.InputTokens)
	}
	assertRollupParity(t, "allowed_repos_mixed_case", got, want)

	// Verify buildStringColFilterMask over DictBytes performs zero per-entry string heap allocations
	// (only the single []bool mask slice allocation).
	dictCol := collections.ProjectedColumnSlice{
		DictCodes: []int64{0, 1, 2, 3},
		DictBytes: [][]byte{
			[]byte("Tree-DB/TreeDB-Repo-MCP"),
			[]byte("SNISSN/GoMap"),
			[]byte("  Tree-DB/TreeDB-Repo-MCP  "),
			[]byte("OtherOrg/Excluded-Repo"),
		},
	}
	allowedSet := map[string]struct{}{
		"tree-db/treedb-repo-mcp": {},
		"snissn/gomap":            {},
	}
	pred := func(b []byte) bool { return matchLowerTrimmedSet(b, allowedSet) }
	mask, anyMatch := buildStringColFilterMask(&dictCol, pred)
	if !anyMatch || len(mask) != 4 || !mask[0] || !mask[1] || !mask[2] || mask[3] {
		t.Fatalf("unexpected DictBytes mask=%v anyMatch=%v", mask, anyMatch)
	}
	allocs := testing.AllocsPerRun(100, func() {
		_, _ = buildStringColFilterMask(&dictCol, pred)
	})
	if allocs > 1 {
		t.Fatalf("buildStringColFilterMask allocated %.1f times per call (want <= 1 for mask slice, 0 per-entry string allocs)", allocs)
	}
}

func TestComputeRollups_StandaloneAgentSessionsSharedFilterBoundsAndCostSource(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-standalone-db"), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore row: %v", err)
	}
	defer rowStore.Close()
	colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-standalone-db"), TraceStoreOptions{DisableColumnar: false})
	if err != nil {
		t.Fatalf("OpenTraceStore col: %v", err)
	}
	defer colStore.Close()

	// Seed 5 target spans in standalone sessions ("sess-target-a", "sess-target-b")
	// with reported/exact costs, plus 10 NEWER spans in an unrelated session
	// ("sess-unrelated") carrying CostSource == "estimated".
	var spans []SpanRecord
	for i := 0; i < 5; i++ {
		sess := "sess-target-a"
		if i%2 == 1 {
			sess = "sess-target-b"
		}
		spans = append(spans, SpanRecord{
			TraceID:     fmt.Sprintf("tr-target-%02d", i),
			SpanID:      fmt.Sprintf("sp-target-%02d", i),
			SessionID:   sess,
			Repo:        "tree-db/treedb-repo-mcp",
			Status:      "ok",
			StartNs:     base.Add(-time.Duration(20+i) * time.Minute).UnixNano(),
			DurationMs:  int64(100 + i*10),
			InputTokens: 200,
			CostUSD:     0.01,
			CostSource:  costReported,
		})
	}
	for i := 0; i < 10; i++ {
		spans = append(spans, SpanRecord{
			TraceID:     fmt.Sprintf("tr-other-%02d", i),
			SpanID:      fmt.Sprintf("sp-other-%02d", i),
			SessionID:   "sess-unrelated",
			Repo:        "tree-db/treedb-repo-mcp",
			Status:      "ok",
			StartNs:     base.Add(-time.Duration(i+1) * time.Minute).UnixNano(),
			DurationMs:  50,
			InputTokens: 500,
			CostUSD:     0.05,
			CostSource:  costEstimated,
		})
	}
	if _, err := rowStore.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("rowStore.WriteSpans: %v", err)
	}
	if _, err := colStore.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("colStore.WriteSpans: %v", err)
	}

	// 1. Explicit MaxScanSpans=3 on row-scan fallback with standalone AgentSessions
	// must NOT exhaust the cap on the 10 newer unrelated spans; it must return the
	// 3 newest matching-session spans (Truncated=true, CostEstimated=false).
	capQ := RollupQuery{
		SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		AgentSessions: []string{"sess-target-a", "sess-target-b"},
		MaxScanSpans:  3,
		ForceColumnar: true,
	}
	wantCap, err := rowStore.ComputeRollups(ctx, capQ)
	if err != nil {
		t.Fatalf("rowStore capQ: %v", err)
	}
	gotCap, err := colStore.ComputeRollups(ctx, capQ)
	if err != nil {
		t.Fatalf("colStore capQ: %v", err)
	}
	if !gotCap.Truncated || gotCap.TotalSpans != 3 {
		t.Fatalf("standalone AgentSessions explicit MaxScanSpans=3: got truncated=%v total=%d, want true / 3", gotCap.Truncated, gotCap.TotalSpans)
	}
	if gotCap.CostEstimated {
		t.Fatalf("standalone AgentSessions explicit cap leaked unrelated CostEstimated=true")
	}
	assertRollupParity(t, "standalone_agent_sessions_explicit_cap", gotCap, wantCap)

	// 2. Uncapped columnar rollup with standalone AgentSessions must evaluate
	// anyCostEstimated over ONLY the selected sessions (CostEstimated=false),
	// ignoring the 10 newer estimated-cost spans in "sess-unrelated".
	fullQ := RollupQuery{
		SinceNs:       base.Add(-48 * time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		AgentSessions: []string{"sess-target-a", "sess-target-b"},
		ForceColumnar: true,
	}
	wantFull, err := rowStore.ComputeRollups(ctx, fullQ)
	if err != nil {
		t.Fatalf("rowStore fullQ: %v", err)
	}
	gotFull, err := colStore.ComputeRollups(ctx, fullQ)
	if err != nil {
		t.Fatalf("colStore fullQ: %v", err)
	}
	if !gotFull.ColumnarAggUsed || gotFull.Truncated || gotFull.TotalSpans != 5 {
		t.Fatalf("standalone AgentSessions full: got columnar=%v truncated=%v total=%d, want true/false/5", gotFull.ColumnarAggUsed, gotFull.Truncated, gotFull.TotalSpans)
	}
	if gotFull.CostEstimated || wantFull.CostEstimated {
		t.Fatalf("standalone AgentSessions leaked CostEstimated from unrelated session: col=%v row=%v, want false/false", gotFull.CostEstimated, wantFull.CostEstimated)
	}
	assertRollupParity(t, "standalone_agent_sessions_cost_estimated", gotFull, wantFull)
}

func TestWriteSpans_PopulatesErrorGroupAndPreservesRedaction(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	// 1. OTLP normalizeSpan & normalizeLogRecord populate ErrorGroup for unencrypted error spans.
	otlpErrSpan, ok := normalizeSpan(otlpResourceMeta{}, nil, otlpSpan{
		TraceID:       "abcdef0123456789abcdef0123456789",
		SpanID:        "1111222233334444",
		StartNs:       base.UnixNano(),
		StatusCode:    2,
		StatusMessage: "Shard 7 timed out after 30s",
		Attrs:         []otlpAttr{{Key: "error.type", Kind: otlpValString, StrVal: "timeout"}},
	})
	if !ok {
		t.Fatalf("normalizeSpan failed")
	}
	_, wantGrp, _ := errorGroupOf("timeout", "Shard 7 timed out after 30s", "", "", false)
	if otlpErrSpan.ErrorGroup != fingerprint(wantGrp) {
		t.Fatalf("normalizeSpan ErrorGroup=%q, want %q", otlpErrSpan.ErrorGroup, fingerprint(wantGrp))
	}
	otlpOKSpan, ok := normalizeSpan(otlpResourceMeta{}, nil, otlpSpan{
		TraceID:    "abcdef0123456789abcdef0123456789",
		SpanID:     "1111222233334445",
		StartNs:    base.UnixNano(),
		StatusCode: 1,
	})
	if !ok || otlpOKSpan.ErrorGroup != "" {
		t.Fatalf("normalizeSpan OK ErrorGroup=%q, want empty", otlpOKSpan.ErrorGroup)
	}
	otlpErrLog, ok := normalizeLogRecord(otlpResourceMeta{}, nil, otlpScope{}, otlpLogRecord{
		TraceID:        "abcdef0123456789abcdef0123456789",
		TimeNs:         base.UnixNano(),
		SeverityNumber: 17,
		Body:           "Shard 99 timed out after 12s",
	}, nil)
	if !ok || otlpErrLog.ErrorGroup != fingerprint(wantGrp) {
		t.Fatalf("normalizeLogRecord ErrorGroup=%q, want %q", otlpErrLog.ErrorGroup, fingerprint(wantGrp))
	}

	// 2. Plain WriteSpans populates ErrorGroup on error spans (and overwrites untrusted caller ErrorGroup).
	plainStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "plain-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore plain: %v", err)
	}
	defer plainStore.Close()

	if _, err := plainStore.WriteSpans(ctx, []SpanRecord{
		{
			TraceID: "tr-p1", SpanID: "sp-1", Status: "error", ErrorType: "timeout",
			ErrorMessage: "Shard 7 timed out after 30s", ErrorGroup: "deadbeefdeadbeef",
			StartNs: base.Add(-2 * time.Minute).UnixNano(), DurationMs: 120,
		},
		{
			TraceID: "tr-p2", SpanID: "sp-2", Status: "error", ErrorType: "timeout",
			ErrorMessage: "Shard 42 timed out after 5s",
			StartNs:      base.Add(-1 * time.Minute).UnixNano(), DurationMs: 150,
		},
		{
			TraceID: "tr-ok", SpanID: "sp-3", Status: "ok", ErrorGroup: "badbadbadbadbad0",
			StartNs: base.UnixNano(), DurationMs: 50,
		},
	}); err != nil {
		t.Fatalf("plainStore.WriteSpans: %v", err)
	}

	sp1, found, err := plainStore.GetSpan(ctx, "tr-p1", "sp-1")
	if err != nil || !found || sp1.ErrorGroup != fingerprint(wantGrp) {
		t.Fatalf("plain sp1 ErrorGroup=%q found=%v err=%v, want %q", sp1.ErrorGroup, found, err, fingerprint(wantGrp))
	}
	sp2, found, err := plainStore.GetSpan(ctx, "tr-p2", "sp-2")
	if err != nil || !found || sp2.ErrorGroup != sp1.ErrorGroup {
		t.Fatalf("plain sp2 ErrorGroup=%q, want %q", sp2.ErrorGroup, sp1.ErrorGroup)
	}
	spOK, found, err := plainStore.GetSpan(ctx, "tr-ok", "sp-3")
	if err != nil || !found || spOK.ErrorGroup != "" {
		t.Fatalf("plain ok span ErrorGroup=%q, want empty", spOK.ErrorGroup)
	}

	// Redacted caller on GetSpanScoped and ComputeRollups MUST ignore ErrorGroup and never leak it.
	sp1Redacted, found, err := plainStore.GetSpanScoped(ctx, "tr-p1", "sp-1", &SecurityContext{RedactPayloads: true})
	if err != nil || !found || sp1Redacted.ErrorGroup != "" || sp1Redacted.ErrorMessage != "" {
		t.Fatalf("redacted GetSpanScoped leaked ErrorGroup/ErrorMessage: %+v", sp1Redacted)
	}
	redactedRoll, err := plainStore.ComputeRollups(ctx, RollupQuery{
		SinceNs:       base.Add(-time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		ForceColumnar: true,
		Scope:         &SecurityContext{RedactPayloads: true},
	})
	if err != nil {
		t.Fatalf("redacted ComputeRollups: %v", err)
	}
	_, wantTypeGrp, _ := errorGroupOf("timeout", "", "", "", true)
	if !redactedRoll.ColumnarAggUsed || redactedRoll.DocFetches != 0 || len(redactedRoll.TopErrors) != 1 ||
		redactedRoll.TopErrors[0].Fingerprint != fingerprint(wantTypeGrp) ||
		redactedRoll.TopErrors[0].SampleMessage != "" || redactedRoll.TopErrors[0].Count != 2 {
		t.Fatalf("redacted rollup=%+v, want 0 doc fetches and type-only group %q", redactedRoll, fingerprint(wantTypeGrp))
	}

	// 3. Encrypted WriteSpans MUST NOT persist plaintext message fingerprints in ErrorGroup.
	encStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "enc-db"), TraceStoreOptions{
		PayloadCipher: xorQueryTestCipher{key: 0x5a},
	})
	if err != nil {
		t.Fatalf("OpenTraceStore enc: %v", err)
	}
	defer encStore.Close()
	if _, err := encStore.WriteSpans(ctx, []SpanRecord{
		{
			TraceID: "tr-e1", SpanID: "sp-1", Status: "error", ErrorType: "timeout",
			ErrorMessage: "secret zebrafish failure 1", ErrorGroup: fingerprint(wantGrp),
			StartNs: base.Add(-time.Minute).UnixNano(), DurationMs: 80,
		},
	}); err != nil {
		t.Fatalf("encStore.WriteSpans: %v", err)
	}
	spE1, found, err := encStore.GetSpan(ctx, "tr-e1", "sp-1")
	if err != nil || !found || spE1.ErrorGroup != "" {
		t.Fatalf("encrypted span leaked ErrorGroup=%q (found=%v err=%v), want empty", spE1.ErrorGroup, found, err)
	}

	// 4. Legacy pre-B4 span (ErrorGroup == "" on disk) falls back cleanly without dropping counts or panicking.
	rawLegacy, err := marshalSpanForStorage(&SpanRecord{
		TraceID: "tr-legacy", SpanID: "sp-legacy", Status: "error", ErrorType: "timeout",
		ErrorMessage: "Shard 99 timed out after 1s", ErrorGroup: "",
		StartNs: base.Add(-30 * time.Second).UnixNano(), StartNsDesc: startNsDesc(base.Add(-30 * time.Second).UnixNano()),
		DurationMs: 200,
	})
	if err != nil {
		t.Fatalf("marshal legacy span: %v", err)
	}
	if _, err := doccodec.InsertBatchJSON(plainStore.spansCollection(), [][]byte{SpanKey("tr-legacy", "sp-legacy")}, [][]byte{rawLegacy}); err != nil {
		t.Fatalf("insert legacy span: %v", err)
	}
	mixedRoll, err := plainStore.ComputeRollups(ctx, RollupQuery{
		SinceNs:       base.Add(-time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		ForceColumnar: true,
	})
	if err != nil {
		t.Fatalf("mixed legacy+post-B4 ComputeRollups: %v", err)
	}
	if mixedRoll.ErrorSpans != 3 || len(mixedRoll.TopErrors) != 1 || mixedRoll.TopErrors[0].Count != 3 ||
		mixedRoll.TopErrors[0].Fingerprint != fingerprint(wantGrp) ||
		mixedRoll.TopErrors[0].SampleTraceID != "tr-legacy" ||
		mixedRoll.TopErrors[0].SampleMessage != "Shard 99 timed out after 1s" {
		t.Fatalf("mixed legacy+post-B4 rollup=%+v, want 3 merged errors in %q sampled from tr-legacy", mixedRoll, fingerprint(wantGrp))
	}
}

func TestComputeRollups_ErrorGroupZeroBulkDocFetches(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-zero-bulk"), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore row: %v", err)
	}
	defer rowStore.Close()
	colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col-zero-bulk"), TraceStoreOptions{DisableColumnar: false})
	if err != nil {
		t.Fatalf("OpenTraceStore col: %v", err)
	}
	defer colStore.Close()

	// Seed 400 error spans across 4 distinct error groups + 100 ok spans, with
	// estimated costs only on repo-est and reported costs only on repo-rep.
	errTemplates := []struct {
		errType string
		fmtMsg  string
	}{
		{"timeout", "upstream shard %d timed out after 30s"},
		{"rate_limit", "tenant quota exceeded for request %d"},
		{"tool_failure", "command exited with status %d"},
		{"context_length", "prompt exceeded limit by %d tokens"},
	}
	spans := make([]SpanRecord, 0, 500)
	for i := 0; i < 500; i++ {
		repo := "org/repo-est"
		costSrc := costEstimated
		if i%2 == 1 {
			repo = "org/repo-rep"
			costSrc = costReported
		}
		sp := SpanRecord{
			TraceID:     fmt.Sprintf("tr-%04d", i/2),
			SpanID:      fmt.Sprintf("sp-%04d", i),
			Repo:        repo,
			Client:      "codex",
			Model:       "gpt-5",
			OpName:      "chat",
			Status:      "ok",
			StartNs:     base.Add(-time.Duration(i) * time.Minute).UnixNano(),
			DurationMs:  int64(25 + (i*31)%1800),
			InputTokens: 400,
			CostUSD:     0.01,
			CostSource:  costSrc,
		}
		if i < 400 {
			tmpl := errTemplates[i%len(errTemplates)]
			sp.Status = "error"
			sp.ErrorType = tmpl.errType
			sp.ErrorMessage = fmt.Sprintf(tmpl.fmtMsg, i)
		}
		spans = append(spans, sp)
	}
	if _, err := rowStore.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("rowStore.WriteSpans: %v", err)
	}
	if _, err := colStore.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("colStore.WriteSpans: %v", err)
	}

	// 1. Unredacted rollup over 400 error spans in 4 groups: DocFetches MUST be <= len(TopErrors) (4),
	// NOT 400, and cost_estimated MUST be served natively via typed_column_part (0 post-columnar scans).
	qAll := RollupQuery{
		SinceNs:       base.Add(-24 * time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		ForceColumnar: true,
	}
	wantAll, err := rowStore.ComputeRollups(ctx, qAll)
	if err != nil {
		t.Fatalf("rowStore qAll: %v", err)
	}
	gotAll, err := colStore.ComputeRollups(ctx, qAll)
	if err != nil {
		t.Fatalf("colStore qAll: %v", err)
	}
	if !gotAll.ColumnarAggUsed {
		t.Fatalf("expected ColumnarAggUsed=true, got path=%q", gotAll.ExecutionPath)
	}
	if gotAll.MetricPaths["cost_estimated"] != ExecutionPathTypedColumnPart {
		t.Fatalf("expected cost_estimated=%q, got %q", ExecutionPathTypedColumnPart, gotAll.MetricPaths["cost_estimated"])
	}
	if gotAll.ErrorSpans != 400 || len(gotAll.TopErrors) != 4 {
		t.Fatalf("expected 400 error spans in 4 groups, got errors=%d groups=%d", gotAll.ErrorSpans, len(gotAll.TopErrors))
	}
	if gotAll.DocFetches > len(gotAll.TopErrors) {
		t.Fatalf("expected DocFetches (%d) <= len(TopErrors) (%d)", gotAll.DocFetches, len(gotAll.TopErrors))
	}
	if !gotAll.CostEstimated {
		t.Fatalf("expected CostEstimated=true")
	}
	assertRollupParity(t, "zero_bulk_doc_fetches_all", gotAll, wantAll)

	// 2. Reported-only subset: CostEstimated MUST be false with 0 post-columnar scans.
	qRep := qAll
	qRep.Repo = "org/repo-rep"
	wantRep, err := rowStore.ComputeRollups(ctx, qRep)
	if err != nil {
		t.Fatalf("rowStore qRep: %v", err)
	}
	gotRep, err := colStore.ComputeRollups(ctx, qRep)
	if err != nil {
		t.Fatalf("colStore qRep: %v", err)
	}
	if gotRep.CostEstimated || wantRep.CostEstimated {
		t.Fatalf("expected CostEstimated=false for reported-only repo, got col=%v row=%v", gotRep.CostEstimated, wantRep.CostEstimated)
	}
	if gotRep.DocFetches > len(gotRep.TopErrors) {
		t.Fatalf("repo-rep DocFetches=%d, want <= %d", gotRep.DocFetches, len(gotRep.TopErrors))
	}
	assertRollupParity(t, "zero_bulk_doc_fetches_reported_only", gotRep, wantRep)

	// 3. Redacted caller: MUST perform 0 doc fetches.
	qRed := qAll
	qRed.Scope = &SecurityContext{RedactPayloads: true}
	gotRed, err := colStore.ComputeRollups(ctx, qRed)
	if err != nil {
		t.Fatalf("colStore qRed: %v", err)
	}
	if gotRed.DocFetches != 0 || gotRed.ExecutionPath != ExecutionPathTypedColumnPart {
		t.Fatalf("redacted expected 0 doc fetches & typed_column_part, got fetches=%d path=%q", gotRed.DocFetches, gotRed.ExecutionPath)
	}
}

func TestEnsureCollections_ReconcileColumnSidecarsOnlineUpgrade(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "upgrade-db")
	dbDir := filepath.Join(dir, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	preB4Cols := spanColumnarColumns()[:18] // exact pre-B4 18-column schema without error_group, cost_source, op_name

	// Step 1: Create a populated pre-B4 18-column spans collection directly using TreeDB.
	opts := TraceStoreOptions{}.withDefaults()
	tdbOpts := buildTraceStoreTreeDBOptions(treedb.ProfileCommandWALDurable, dbDir, opts)
	backend, closeFn, err := treedb.OpenBackendWithCachedLeafLog(tdbOpts)
	if err != nil {
		t.Fatalf("OpenBackendWithCachedLeafLog: %v", err)
	}
	mgr := collections.NewCollectionManager(backend)
	_, err = mgr.CreateCollection(&collections.CollectionMeta{
		Name: ColSpans,
		Options: collections.CollectionOptions{
			DocumentFormat:          collections.DocumentFormatTemplateV1,
			DataRootStoragePolicy:   collections.RootStorageDefault,
			IndexStateStoragePolicy: collections.RootStorageDefault,
			PrimaryLayout:           collections.PrimaryLayoutRow,
			ColumnSidecars: &collections.ProjectedColumnSidecarsConfig{
				Columns: preB4Cols,
			},
		},
		Indexes: []collections.IndexDefinition{
			{Name: "trace_id", Field: "trace_id", ValueType: collections.IndexValueString},
			{Name: "session_id", Field: "session_id", ValueType: collections.IndexValueString},
			{Name: "agent_id", Field: "agent_id", ValueType: collections.IndexValueString},
			{Name: "repo", Field: "repo", ValueType: collections.IndexValueString},
			{Name: "model", Field: "model", ValueType: collections.IndexValueString},
			{Name: "tool_name", Field: "tool_name", ValueType: collections.IndexValueString},
			{Name: "status", Field: "status", ValueType: collections.IndexValueString},
			{Name: "start_ns", Field: "start_ns", ValueType: collections.IndexValueInt64},
			{Name: "start_ns_desc", Field: "start_ns_desc", ValueType: collections.IndexValueInt64},
			{Name: "tenant_id", Field: "tenant_id", ValueType: collections.IndexValueString},
		},
	})
	if err != nil {
		_ = closeFn()
		t.Fatalf("CreateCollection pre-B4: %v", err)
	}
	preCol, err := mgr.OpenCollection(ColSpans)
	if err != nil {
		_ = closeFn()
		t.Fatalf("OpenCollection pre-B4: %v", err)
	}

	preSpans := []SpanRecord{
		// Pre-evolution span omitting error_group, cost_source, op_name, acl_groups entirely (omitempty!).
		{
			TraceID: "tr-pre-1", SpanID: "sp-1", Repo: "org/legacy", Client: "codex", Model: "gpt-5",
			Status: "ok", StartNs: base.Add(-4 * time.Hour).UnixNano(), StartNsDesc: startNsDesc(base.Add(-4 * time.Hour).UnixNano()),
			DurationMs: 110, InputTokens: 500, OutputTokens: 100, CostUSD: 0.02,
		},
		// Pre-evolution error span with ErrorGroup == "" on disk, CostSource == estimated, OpName == chat, and mixed-case ACLGroups.
		{
			TraceID: "tr-pre-2", SpanID: "sp-2", Repo: "org/legacy", Client: "codex", Model: "gpt-5",
			OpName: "chat", Status: "error", ErrorType: "timeout", ErrorMessage: "legacy shard 7 timeout",
			StartNs: base.Add(-3 * time.Hour).UnixNano(), StartNsDesc: startNsDesc(base.Add(-3 * time.Hour).UnixNano()),
			DurationMs: 320, InputTokens: 300, OutputTokens: 50, CostUSD: 0.015, CostSource: costEstimated,
			ACLGroups: []string{"Team-Legacy"},
		},
	}
	preIDs := make([][]byte, len(preSpans))
	preDocs := make([][]byte, len(preSpans))
	for i := range preSpans {
		preIDs[i] = SpanKey(preSpans[i].TraceID, preSpans[i].SpanID)
		raw, mErr := marshalSpanForStorage(&preSpans[i])
		if mErr != nil {
			_ = closeFn()
			t.Fatalf("marshal pre-B4 span %d: %v", i, mErr)
		}
		preDocs[i] = raw
	}
	if _, err := doccodec.InsertBatchJSON(preCol, preIDs, preDocs); err != nil {
		_ = closeFn()
		t.Fatalf("InsertBatchJSON pre-B4: %v", err)
	}
	if err := mgr.FlushAll(); err != nil {
		_ = closeFn()
		t.Fatalf("FlushAll pre-B4: %v", err)
	}
	if err := backend.Checkpoint(); err != nil {
		_ = closeFn()
		t.Fatalf("Checkpoint pre-B4: %v", err)
	}
	if err := mgr.Close(); err != nil {
		_ = closeFn()
		t.Fatalf("mgr.Close pre-B4: %v", err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("closeFn pre-B4: %v", err)
	}

	// Step 2: Reopen via OpenTraceStore -> ensureCollections MUST call ReconcileColumnSidecars
	// and evolve the populated 18-column collection online to 22 columns (including non-nullable acl_groups string_list).
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore online upgrade: %v", err)
	}
	defer ts.Close()
	if !ts.ColumnarEnabled() {
		t.Fatalf("expected ColumnarEnabled=true after online upgrade")
	}
	cs := ts.spansCollection().MetaView().Options.ColumnStore
	if cs == nil || len(cs.Columns) != len(spanColumnarColumns()) {
		var got int
		if cs != nil {
			got = len(cs.Columns)
		}
		t.Fatalf("reconciled column count=%d, want %d", got, len(spanColumnarColumns()))
	}

	// Write post-evolution spans alongside pre-evolution parts.
	postSpans := []SpanRecord{
		{
			TraceID: "tr-post-1", SpanID: "sp-3", Repo: "org/legacy", Client: "agy", Model: "claude-sonnet-4-6",
			OpName: "execute_tool", Status: "error", ErrorType: "timeout", ErrorMessage: "legacy shard 99 timeout",
			StartNs: base.Add(-2 * time.Hour).UnixNano(), DurationMs: 220, InputTokens: 400, OutputTokens: 80,
			CostUSD: 0.03, CostSource: costReported,
			ACLGroups: []string{"Team-Legacy", "Team-Post"},
		},
		{
			TraceID: "tr-post-2", SpanID: "sp-4", Repo: "org/new", Client: "agy", Model: "claude-sonnet-4-6",
			OpName: "chat", Status: "ok", StartNs: base.Add(-1 * time.Hour).UnixNano(),
			DurationMs: 90, InputTokens: 600, OutputTokens: 120, CostUSD: 0.04, CostSource: costReported,
			ACLGroups: []string{"Team-Post"},
		},
	}
	if _, err := ts.WriteSpans(ctx, postSpans); err != nil {
		t.Fatalf("WriteSpans post-B4: %v", err)
	}

	// Build an identical row-only oracle store for exact parity checks.
	rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row-oracle"), TraceStoreOptions{DisableColumnar: true})
	if err != nil {
		t.Fatalf("OpenTraceStore row oracle: %v", err)
	}
	defer rowStore.Close()
	allOracle := append(append([]SpanRecord(nil), preSpans...), postSpans...)
	if _, err := rowStore.WriteSpans(ctx, allOracle); err != nil {
		t.Fatalf("rowStore.WriteSpans: %v", err)
	}

	checkParity := func(phase string) {
		t.Helper()
		q := RollupQuery{
			SinceNs:       base.Add(-6 * time.Hour).UnixNano(),
			UntilNs:       base.Add(time.Hour).UnixNano(),
			ForceColumnar: true,
		}
		wantRoll, err := rowStore.ComputeRollups(ctx, q)
		if err != nil {
			t.Fatalf("%s rowStore.ComputeRollups: %v", phase, err)
		}
		gotRoll, err := ts.ComputeRollups(ctx, q)
		if err != nil {
			t.Fatalf("%s ts.ComputeRollups: %v", phase, err)
		}
		if !gotRoll.ColumnarAggUsed {
			t.Fatalf("%s expected ColumnarAggUsed=true, got path=%q", phase, gotRoll.ExecutionPath)
		}
		if !gotRoll.CostEstimated {
			t.Fatalf("%s expected CostEstimated=true from pre-B4 span", phase)
		}
		assertRollupParity(t, phase+"_rollups_all", gotRoll, wantRoll)

		// Reported-only post-B4 repo must have CostEstimated=false.
		qNew := q
		qNew.Repo = "org/new"
		gotNew, err := ts.ComputeRollups(ctx, qNew)
		if err != nil {
			t.Fatalf("%s ts.ComputeRollups(org/new): %v", phase, err)
		}
		if gotNew.CostEstimated || gotNew.TotalSpans != 1 {
			t.Fatalf("%s org/new got spans=%d estimated=%v, want 1/false", phase, gotNew.TotalSpans, gotNew.CostEstimated)
		}

		// Native columnar ComputeTimeseries parity.
		tsQ := TimeseriesQuery{RollupQuery: q, Step: "hour", GroupBy: "repo"}
		wantTS, err := rowStore.ComputeTimeseries(ctx, tsQ)
		if err != nil {
			t.Fatalf("%s rowStore.ComputeTimeseries: %v", phase, err)
		}
		gotTS, err := ts.ComputeTimeseries(ctx, tsQ)
		if err != nil {
			t.Fatalf("%s ts.ComputeTimeseries: %v", phase, err)
		}
		assertTimeseriesParity(t, phase+"_timeseries_by_repo", gotTS, wantTS)

		// Pre-evolution + post-evolution Scope.ACLGroups parity across all 4 paths:
		// ComputeRollups, ComputeTimeseries, ListIssues, and ListTraces.
		for _, aclCase := range []struct {
			name      string
			groups    []string
			wantSpans int
		}{
			{name: "mixed_pre_and_post", groups: []string{"team-legacy"}, wantSpans: 2},
			{name: "post_only", groups: []string{"team-post"}, wantSpans: 2},
			{name: "disjoint_miss", groups: []string{"team-none"}, wantSpans: 0},
		} {
			aclScope := &SecurityContext{ACLGroups: aclCase.groups}
			qACL := q
			qACL.Scope = aclScope

			wantR, err := rowStore.ComputeRollups(ctx, qACL)
			if err != nil {
				t.Fatalf("%s_%s rowStore.ComputeRollups: %v", phase, aclCase.name, err)
			}
			gotR, err := ts.ComputeRollups(ctx, qACL)
			if err != nil {
				t.Fatalf("%s_%s ts.ComputeRollups: %v", phase, aclCase.name, err)
			}
			if !gotR.ColumnarAggUsed {
				t.Fatalf("%s_%s expected ColumnarAggUsed=true, got path=%q", phase, aclCase.name, gotR.ExecutionPath)
			}
			if gotR.TotalSpans != aclCase.wantSpans {
				t.Fatalf("%s_%s rollups TotalSpans=%d, want %d", phase, aclCase.name, gotR.TotalSpans, aclCase.wantSpans)
			}
			assertRollupParity(t, phase+"_"+aclCase.name+"_rollups", gotR, wantR)

			tsACL := TimeseriesQuery{RollupQuery: qACL, Step: "hour", GroupBy: "repo"}
			wantT, err := rowStore.ComputeTimeseries(ctx, tsACL)
			if err != nil {
				t.Fatalf("%s_%s rowStore.ComputeTimeseries: %v", phase, aclCase.name, err)
			}
			gotT, err := ts.ComputeTimeseries(ctx, tsACL)
			if err != nil {
				t.Fatalf("%s_%s ts.ComputeTimeseries: %v", phase, aclCase.name, err)
			}
			assertTimeseriesParity(t, phase+"_"+aclCase.name+"_timeseries", gotT, wantT)

			issQ := IssueQuery{
				RollupQuery: RollupQuery{
					SinceNs: q.SinceNs,
					UntilNs: q.UntilNs,
					Scope:   aclScope,
				},
				Step: "hour",
			}
			wantIss, err := rowStore.ListIssues(ctx, issQ)
			if err != nil {
				t.Fatalf("%s_%s rowStore.ListIssues: %v", phase, aclCase.name, err)
			}
			gotIss, err := ts.ListIssues(ctx, issQ)
			if err != nil {
				t.Fatalf("%s_%s ts.ListIssues: %v", phase, aclCase.name, err)
			}
			if gotIss.Total != wantIss.Total || len(gotIss.Issues) != len(wantIss.Issues) {
				t.Fatalf("%s_%s ListIssues total=%d/%d len=%d/%d", phase, aclCase.name, gotIss.Total, wantIss.Total, len(gotIss.Issues), len(wantIss.Issues))
			}
			for i := range wantIss.Issues {
				if gotIss.Issues[i].Fingerprint != wantIss.Issues[i].Fingerprint ||
					gotIss.Issues[i].Count != wantIss.Issues[i].Count ||
					gotIss.Issues[i].FirstSeen != wantIss.Issues[i].FirstSeen ||
					gotIss.Issues[i].LastSeen != wantIss.Issues[i].LastSeen {
					t.Fatalf("%s_%s ListIssues[%d] mismatch:\n got=%+v\nwant=%+v", phase, aclCase.name, i, gotIss.Issues[i], wantIss.Issues[i])
				}
			}

			ltQ := ListTracesQuery{
				SinceNs: q.SinceNs,
				UntilNs: q.UntilNs,
				Limit:   20,
				Scope:   aclScope,
			}
			wantLT, err := rowStore.ListTraces(ctx, ltQ)
			if err != nil {
				t.Fatalf("%s_%s rowStore.ListTraces: %v", phase, aclCase.name, err)
			}
			gotLT, err := ts.ListTraces(ctx, ltQ)
			if err != nil {
				t.Fatalf("%s_%s ts.ListTraces: %v", phase, aclCase.name, err)
			}
			if gotLT.ExecutionPath != ExecutionPathColumnarTopK {
				t.Fatalf("%s_%s ListTraces ExecutionPath=%q, want %q", phase, aclCase.name, gotLT.ExecutionPath, ExecutionPathColumnarTopK)
			}
			if len(gotLT.Traces) != len(wantLT.Traces) {
				t.Fatalf("%s_%s ListTraces len=%d, want %d", phase, aclCase.name, len(gotLT.Traces), len(wantLT.Traces))
			}
			for i := range wantLT.Traces {
				if gotLT.Traces[i].TraceID != wantLT.Traces[i].TraceID || gotLT.Traces[i].SpanCount != wantLT.Traces[i].SpanCount {
					t.Fatalf("%s_%s ListTraces[%d] mismatch:\n got=%+v\nwant=%+v", phase, aclCase.name, i, gotLT.Traces[i], wantLT.Traces[i])
				}
			}
		}
	}

	// Step 3: Verify mixed pre-evolution + post-evolution parity BEFORE compaction.
	checkParity("before_compact")

	// Step 4: ColumnStoreCompact MUST succeed on evolved columns (including non-nullable acl_groups) and preserve exact parity.
	if _, err := ts.CompactColumnParts(ctx); err != nil {
		t.Fatalf("CompactColumnParts after online evolution: %v", err)
	}
	var totalDocFallback int64
	var totalScans int
	statsHook := func(st collections.ColumnarBatchScanStats) {
		totalScans++
		totalDocFallback += st.DocFallbackParts
	}
	onColumnarScanStats.Store(&statsHook)
	t.Cleanup(func() { onColumnarScanStats.Store(nil) })
	checkParity("after_compact")
	onColumnarScanStats.Store(nil)
	if totalScans == 0 || totalDocFallback != 0 {
		t.Fatalf("expected >=1 columnar scans with 0 DocFallbackParts after ColumnStoreCompact, got scans=%d fallback=%d", totalScans, totalDocFallback)
	}
}

func TestComputeRollups_FutureSpansExcludedWhenUntilUnset(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	for _, tc := range []struct {
		name            string
		disableColumnar bool
		query           RollupQuery
	}{
		{
			name:            "row_scan_short_window",
			disableColumnar: false,
			query:           RollupQuery{Window: time.Hour},
		},
		{
			name:            "row_scan_columnar_disabled",
			disableColumnar: true,
			query:           RollupQuery{Window: 7 * 24 * time.Hour},
		},
		{
			name:            "columnar_long_window",
			disableColumnar: false,
			query:           RollupQuery{Window: 7 * 24 * time.Hour},
		},
		{
			name:            "columnar_forced",
			disableColumnar: false,
			query:           RollupQuery{Window: time.Hour, ForceColumnar: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{
				DisableColumnar: tc.disableColumnar,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			if _, err := ts.WriteSpans(ctx, []SpanRecord{
				{
					TraceID: "tr-past", SpanID: "sp-past", OpName: "chat", Model: "gpt-5", Status: "ok",
					StartNs: now.Add(-10 * time.Minute).UnixNano(), DurationMs: 25, InputTokens: 100,
				},
				{
					TraceID: "tr-future", SpanID: "sp-future", OpName: "chat", Model: "gpt-5", Status: "ok",
					StartNs: now.Add(10 * time.Minute).UnixNano(), DurationMs: 50, InputTokens: 200,
				},
			}); err != nil {
				t.Fatalf("WriteSpans: %v", err)
			}

			// UntilNs == 0 defaults upper bound to now, excluding future-dated spans.
			gotDefault, err := ts.ComputeRollups(ctx, tc.query)
			if err != nil {
				t.Fatalf("ComputeRollups(default until): %v", err)
			}
			if gotDefault.TotalSpans != 1 || gotDefault.TotalTraces != 1 || gotDefault.InputTokens != 100 {
				t.Fatalf("default until got spans=%d traces=%d tokens=%d, want 1/1/100",
					gotDefault.TotalSpans, gotDefault.TotalTraces, gotDefault.InputTokens)
			}

			// Explicit positive UntilNs includes the future-dated span.
			qExplicit := tc.query
			qExplicit.UntilNs = now.Add(20 * time.Minute).UnixNano()
			gotExplicit, err := ts.ComputeRollups(ctx, qExplicit)
			if err != nil {
				t.Fatalf("ComputeRollups(explicit until): %v", err)
			}
			if gotExplicit.TotalSpans != 2 || gotExplicit.TotalTraces != 2 || gotExplicit.InputTokens != 300 {
				t.Fatalf("explicit until got spans=%d traces=%d tokens=%d, want 2/2/300",
					gotExplicit.TotalSpans, gotExplicit.TotalTraces, gotExplicit.InputTokens)
			}
		})
	}
}
