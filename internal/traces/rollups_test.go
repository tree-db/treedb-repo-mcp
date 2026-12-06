package traces

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"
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
	if got.P50LatencyMs != want.P50LatencyMs {
		t.Fatalf("%s P50LatencyMs=%v, want %v", label, got.P50LatencyMs, want.P50LatencyMs)
	}
	if got.P95LatencyMs != want.P95LatencyMs {
		t.Fatalf("%s P95LatencyMs=%v, want %v", label, got.P95LatencyMs, want.P95LatencyMs)
	}
	if got.Truncated != want.Truncated {
		t.Fatalf("%s Truncated=%v, want %v", label, got.Truncated, want.Truncated)
	}
	if len(got.TopErrors) != len(want.TopErrors) {
		t.Fatalf("%s TopErrors len=%d (%+v), want %d (%+v)", label, len(got.TopErrors), got.TopErrors, len(want.TopErrors), want.TopErrors)
	}
	for i := range want.TopErrors {
		g, w := got.TopErrors[i], want.TopErrors[i]
		if g.ErrorType != w.ErrorType || g.Count != w.Count || g.SampleTraceID != w.SampleTraceID || g.SampleMessage != w.SampleMessage {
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
			name: "scope_acl_groups_falls_back_to_row_scan",
			q: RollupQuery{
				SinceNs: base.Add(-150 * time.Hour).UnixNano(),
				UntilNs: base.Add(time.Hour).UnixNano(),
				Scope: &SecurityContext{
					TenantID:  "tenant-a",
					ACLGroups: []string{"team-alpha"},
				},
			},
			wantColumnar:      false,
			wantExecutionPath: ExecutionPathRowScan,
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
			if tc.wantZeroDocFetch && got.DocFetches != 0 {
				t.Fatalf("expected DocFetches=0, got %d", got.DocFetches)
			}
			if tc.wantColumnar && got.DocFetches > len(got.TopErrors) {
				t.Fatalf("expected DocFetches (%d) <= len(TopErrors) (%d)", got.DocFetches, len(got.TopErrors))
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

	// Selective tenant (10 spans <= 512) on a 30d window must route to row_scan automatically.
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
	if smallRes.ColumnarAggUsed || smallRes.ExecutionPath != ExecutionPathRowScan {
		t.Fatalf("tenant-small expected adaptive row_scan, got columnar=%v path=%q", smallRes.ColumnarAggUsed, smallRes.ExecutionPath)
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

		// 2. BM25 prompt search matches tenant-a only under Scope.
		promptRes, err := store.ListTraces(ctx, ListTracesQuery{
			Query: "quasar_flux_capacitor",
			Scope: &SecurityContext{TenantID: "tenant-a"},
		})
		if err != nil {
			t.Fatalf("%s ListTraces BM25 prompt: %v", phase, err)
		}
		if !promptRes.BM25Used {
			t.Fatalf("%s expected BM25Used=true for prompt search", phase)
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

	// With MaxScanSpans=1, Tenant B's higher-scoring span saturates BM25 TopK=1.
	// Tenant A must still find its in-scope match via clean fallback.
	res1, err := ts.ListTraces(ctx, ListTracesQuery{
		Query:        "hyperion_shared_needle",
		Scope:        &SecurityContext{TenantID: "tenant-a"},
		MaxScanSpans: 1,
	})
	if err != nil {
		t.Fatalf("ListTraces MaxScanSpans=1: %v", err)
	}
	if res1.BM25Used {
		t.Fatalf("expected BM25Used=false when out-of-scope hit saturated TopK=1")
	}
	if len(res1.Traces) != 1 || res1.Traces[0].TraceID != "tr-tenant-a-low-1" {
		t.Fatalf("expected [tr-tenant-a-low-1], got %+v", res1.Traces)
	}

	// With MaxScanSpans=3, BM25 TopK=3 returns 2 Tenant B spans + 1 Tenant A span
	// (matched=1 < maxScanSpans=3). Fallback must run without duplicating or
	// dropping the second Tenant A span.
	res3, err := ts.ListTraces(ctx, ListTracesQuery{
		Query:        "hyperion_shared_needle",
		Scope:        &SecurityContext{TenantID: "tenant-a"},
		MaxScanSpans: 3,
	})
	if err != nil {
		t.Fatalf("ListTraces MaxScanSpans=3: %v", err)
	}
	if res3.BM25Used {
		t.Fatalf("expected BM25Used=false when TopK=3 saturated with out-of-scope spans")
	}
	if len(res3.Traces) != 2 {
		t.Fatalf("expected 2 tenant-a traces, got %d (%+v)", len(res3.Traces), res3.Traces)
	}
	if res3.Traces[0].TraceID != "tr-tenant-a-low-1" || res3.Traces[1].TraceID != "tr-tenant-a-low-2" {
		t.Fatalf("unexpected tenant-a traces: %+v", res3.Traces)
	}
	if res3.Traces[0].SpanCount != 1 || res3.Traces[1].SpanCount != 1 {
		t.Fatalf("unexpected SpanCount (possible duplicate visit): %+v", res3.Traces)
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

	// Default MaxScanSpans=0 must honor defaultMaxScanSpans identically across
	// row-scan and columnar stores (capped at 20 with Truncated=true).
	defaultQ := RollupQuery{
		SinceNs:       base.Add(-2 * time.Hour).UnixNano(),
		UntilNs:       base.Add(time.Hour).UnixNano(),
		ForceColumnar: true,
	}
	wantTrunc, err := rowStore.ComputeRollups(ctx, defaultQ)
	if err != nil {
		t.Fatalf("rowStore default ComputeRollups: %v", err)
	}
	gotTrunc, err := colStore.ComputeRollups(ctx, defaultQ)
	if err != nil {
		t.Fatalf("colStore default ComputeRollups: %v", err)
	}
	if !wantTrunc.Truncated || !gotTrunc.Truncated {
		t.Fatalf("expected Truncated=true for both stores, got row=%v col=%v", wantTrunc.Truncated, gotTrunc.Truncated)
	}
	if gotTrunc.TotalSpans != 20 {
		t.Fatalf("expected TotalSpans=20, got %d", gotTrunc.TotalSpans)
	}
	assertRollupParity(t, "default_max_scan_truncated", gotTrunc, wantTrunc)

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
