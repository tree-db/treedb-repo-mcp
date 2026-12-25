package traces

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"treedb.dev/collections"
)

func TestListTraces_ColumnarTopKParityAndPagination(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Write > DefaultAdaptiveSelectiveSpanThreshold (512) spans for filtered
	// dimensions so ListTraces routes through typed_column_part_topk and verify
	// byte-for-byte parity against listTracesWithEarlyStop across filters,
	// scopes, offsets, and multi-page cursor pagination with timestamp ties.
	var spans []SpanRecord
	for i := 0; i < 650; i++ {
		tid := fmt.Sprintf("tr-%04d", i)
		// Group 3 traces per identical timestamp to stress AfterTraceID tie-breaking.
		tsBase := now.Add(-time.Duration(i/3) * time.Minute).UnixNano()
		repo := "Org/Repo-Alpha"
		if i%3 == 1 {
			repo = "org/repo-beta"
		}
		agent := "agent-main"
		if i%4 == 0 {
			agent = "agent-alt"
		}
		model := "claude-sonnet-4-6"
		if i%5 == 0 {
			model = "gpt-5"
		}
		client := "claude"
		if i%2 == 1 {
			client = "codex"
		}
		tenant := "tenant-a"
		if i%3 == 2 {
			tenant = "tenant-b"
		}
		// 2 spans per trace so multi-span aggregation and tie spans across pages are exercised.
		spans = append(spans,
			SpanRecord{
				TraceID:      tid,
				SpanID:       tid + "-s0",
				SessionID:    fmt.Sprintf("sess-%03d", i%20),
				AgentID:      agent,
				Client:       client,
				Host:         "host-a",
				Repo:         repo,
				OpName:       "agent.turn",
				Provider:     "anthropic",
				Model:        model,
				Status:       "ok",
				StartNs:      tsBase - int64(time.Second),
				DurationMs:   40,
				InputTokens:  100 + int64(i%10),
				OutputTokens: 20,
				CostUSD:      0.01,
				TenantID:     tenant,
			},
			SpanRecord{
				TraceID:      tid,
				SpanID:       tid + "-s1",
				ParentSpanID: tid + "-s0",
				SessionID:    fmt.Sprintf("sess-%03d", i%20),
				AgentID:      agent,
				Client:       client,
				Host:         "host-a",
				Repo:         repo,
				OpName:       "execute_tool",
				ToolName:     "search_code",
				Model:        model,
				Status: func() string {
					if i%7 == 0 {
						return "error"
					}
					return "ok"
				}(),
				ErrorType: func() string {
					if i%7 == 0 {
						return "timeout"
					}
					return ""
				}(),
				StartNs:    tsBase,
				DurationMs: 25,
				TenantID:   tenant,
			},
		)
	}

	for _, engineRLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("engineRLS=%v", engineRLS), func(t *testing.T) {
			ts := findTestStore(t, spans, TraceStoreOptions{EnableEngineRLS: engineRLS})

			cases := []struct {
				name           string
				q              ListTracesQuery
				expectColumnar bool
			}{
				{
					name:           "repo_filter",
					q:              ListTracesQuery{Repo: "Org/Repo-Alpha", Limit: 15},
					expectColumnar: true,
				},
				{
					name:           "agent_filter",
					q:              ListTracesQuery{AgentID: "agent-main", Limit: 15},
					expectColumnar: true,
				},
				{
					name:           "model_filter",
					q:              ListTracesQuery{Model: "claude-sonnet-4-6", Limit: 15},
					expectColumnar: true,
				},
				{
					name:           "client_casefold",
					q:              ListTracesQuery{Client: "CODEX", Limit: 15},
					expectColumnar: true,
				},
				{
					name:           "status_error_casefold",
					q:              ListTracesQuery{Status: "ERROR", Limit: 15},
					expectColumnar: true,
				},
				{
					name:           "allowed_repos_casefold",
					q:              ListTracesQuery{Scope: &SecurityContext{AllowedRepos: []string{"org/repo-alpha"}}, Limit: 15},
					expectColumnar: true,
				},
				{
					name:           "tenant_scope",
					q:              ListTracesQuery{Scope: &SecurityContext{TenantID: "tenant-a"}, Limit: 15},
					expectColumnar: true,
				},
				{
					name:           "offset_page3_unfiltered",
					q:              ListTracesQuery{Limit: 15, Offset: 30},
					expectColumnar: false,
				},
				{
					name:           "offset_page3_filtered",
					q:              ListTracesQuery{Repo: "Org/Repo-Alpha", Limit: 15, Offset: 30},
					expectColumnar: true,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					got, err := ts.ListTraces(ctx, tc.q)
					if err != nil {
						t.Fatalf("ListTraces: %v", err)
					}
					if tc.expectColumnar && got.ExecutionPath != ExecutionPathColumnarTopK {
						t.Fatalf("ExecutionPath = %q, want %q", got.ExecutionPath, ExecutionPathColumnarTopK)
					}
					want, err := ts.listTracesWithEarlyStop(ctx, tc.q, false)
					if err != nil {
						t.Fatalf("listTracesWithEarlyStop: %v", err)
					}
					if !reflect.DeepEqual(got.Traces, want.Traces) {
						t.Fatalf("Traces mismatch:\n got=%+v\nwant=%+v", got.Traces, want.Traces)
					}
					if got.HasMore != want.HasMore || got.OlderUntil != want.OlderUntil || got.OlderAfter != want.OlderAfter {
						t.Fatalf("paging metadata mismatch: got (hasMore=%v until=%q after=%q), want (hasMore=%v until=%q after=%q)",
							got.HasMore, got.OlderUntil, got.OlderAfter, want.HasMore, want.OlderUntil, want.OlderAfter)
					}
				})
			}

			// Multi-page cursor walk with ties at UntilNs on a columnar-routed filter.
			q := ListTracesQuery{Repo: "Org/Repo-Alpha", Limit: 25}
			seen := make(map[string]bool)
			for page := 0; page < 40; page++ {
				res, err := ts.ListTraces(ctx, q)
				if err != nil {
					t.Fatalf("cursor page %d: %v", page, err)
				}
				for _, tr := range res.Traces {
					if seen[tr.TraceID] {
						t.Fatalf("page %d returned duplicate trace %s", page, tr.TraceID)
					}
					seen[tr.TraceID] = true
				}
				if res.OlderUntil == "" {
					break
				}
				u, err := time.Parse(time.RFC3339Nano, res.OlderUntil)
				if err != nil {
					t.Fatalf("parse older_until: %v", err)
				}
				q.UntilNs = u.UnixNano()
				q.AfterTraceID = res.OlderAfter
			}
			// Every trace with i%3 != 1 has Repo == "Org/Repo-Alpha": 650 - 217 = 433 traces.
			wantCount := 0
			for i := 0; i < 650; i++ {
				if i%3 != 1 {
					wantCount++
				}
			}
			if len(seen) != wantCount {
				t.Fatalf("cursor walk saw %d unique traces, want %d", len(seen), wantCount)
			}
		})
	}
}

func TestListTraces_ColumnarTopK_Phase2BudgetAndAfterTraceIDSafety(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Build 3 traces with 10 spans each so a shared Phase-2 budget of 15 spans
	// is exhausted mid-page and must fail closed to row scan.
	var spans []SpanRecord
	for ti := 0; ti < 3; ti++ {
		tid := fmt.Sprintf("tr-bud-%d", ti)
		for si := 0; si < 10; si++ {
			spans = append(spans, SpanRecord{
				TraceID:    tid,
				SpanID:     fmt.Sprintf("%s-s%02d", tid, si),
				Repo:       "org/budget",
				OpName:     "chat",
				Model:      "gpt-5",
				Status:     "ok",
				StartNs:    now.Add(-time.Duration(ti*100+si) * time.Second).UnixNano(),
				DurationMs: 10,
			})
		}
	}
	ts := findTestStore(t, spans)

	q := ListTracesQuery{Repo: "org/budget", Limit: 3}
	f := spanScanFilter{repo: "org/budget", maxScanSpans: 15}
	_, fallback, err := ts.listTracesColumnarTopK(ctx, q, f, 3, 0)
	if err != nil {
		t.Fatalf("listTracesColumnarTopK(budget=15): %v", err)
	}
	if !fallback {
		t.Fatal("expected listTracesColumnarTopK to fail closed (fallback=true) when shared Phase-2 budget is exhausted")
	}

	// Verify tracker handles AfterTraceID when untilNs == 0 (StartNs == 0 parity)
	// and fails closed when an older span of an excluded trace tightened TopKBound.
	boundZero := &collections.ColumnTopKBound{Column: "start_ns", Desc: true}
	trZero := newTopKTraceTracker(2, 0, "a", boundZero)
	trZero.mergeBatch(map[string]int64{"a": 0, "b": 0})
	entries, _, excluded := trZero.finalize()
	if excluded {
		t.Fatal("unexpected excludedAfterBound for StartNs==0 tie")
	}
	if len(entries) != 1 || entries[0].traceID != "b" {
		t.Fatalf("StartNs==0 tie entries = %+v, want only trace b", entries)
	}

	boundTight := &collections.ColumnTopKBound{Column: "start_ns", Desc: true}
	trTight := newTopKTraceTracker(2, 1000, "a", boundTight)
	// Older granule arrives first: admits ("a", 900) and ("b", 950), tightening TopKBound.
	trTight.mergeBatch(map[string]int64{"a": 900, "b": 950})
	// Newer granule reveals ("a", 1000) should have been excluded by AfterTraceID="a".
	trTight.mergeBatch(map[string]int64{"a": 1000})
	_, _, excludedAfterBound := trTight.finalize()
	if !excludedAfterBound {
		t.Fatal("expected excludedAfterBound=true when excluded trace previously tightened TopKBound")
	}
}

func TestListTraces_EarlyStopSkipsListedBeforeOnFinalPage(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)
	spans := []SpanRecord{
		{TraceID: "a", SpanID: "a-new", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: 1000, DurationMs: 10},
		{TraceID: "a", SpanID: "a-old", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: 900, DurationMs: 10},
		{TraceID: "b", SpanID: "b-new", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: 1000, DurationMs: 10},
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	for _, hideInternal := range []bool{false, true} {
		t.Run(fmt.Sprintf("hideInternal=%v", hideInternal), func(t *testing.T) {
			p1, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 1, HideInternal: hideInternal})
			if err != nil {
				t.Fatalf("page 1: %v", err)
			}
			if got := traceIDs(p1.Traces); !reflect.DeepEqual(got, []string{"a"}) || !p1.HasMore || p1.OlderUntil == "" || p1.OlderAfter != "a" {
				t.Fatalf("page 1 = %+v, want [a] hasMore=true olderAfter=a", p1)
			}

			p2, err := ts.ListTraces(ctx, ListTracesQuery{
				Limit:        1,
				UntilNs:      1000,
				AfterTraceID: "a",
				HideInternal: hideInternal,
			})
			if err != nil {
				t.Fatalf("page 2: %v", err)
			}
			if got := traceIDs(p2.Traces); !reflect.DeepEqual(got, []string{"b"}) || p2.HasMore || p2.OlderUntil != "" || p2.OlderAfter != "" {
				t.Fatalf("page 2 = %+v, want [b] hasMore=false olderUntil=\"\" olderAfter=\"\"", p2)
			}

			p2Off, err := ts.ListTraces(ctx, ListTracesQuery{
				Limit:        1,
				Offset:       1,
				HideInternal: hideInternal,
			})
			if err != nil {
				t.Fatalf("page 2 offset: %v", err)
			}
			if got := traceIDs(p2Off.Traces); !reflect.DeepEqual(got, []string{"b"}) || p2Off.HasMore || p2Off.OlderUntil != "" {
				t.Fatalf("page 2 offset = %+v, want [b] hasMore=false olderUntil=\"\"", p2Off)
			}
		})
	}
}

func TestListTraces_UnorderedEqualityIndexAfterTraceIDNoDuplicate(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)

	// Selective SessionID equality scan (< 512 spans) delivers spans in doc-ID
	// order (orderedByStartDesc == false), so "a-s0" (StartNs=900) arrives before
	// "a-s1" (StartNs=1000). Page 2 with UntilNs=1000, AfterTraceID="a" must NOT
	// skip "a-s1" early and leave "a" stuck at 900 as a duplicate.
	spans := []SpanRecord{
		{TraceID: "a", SpanID: "a-s0", SessionID: "sess-unordered", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: 900, DurationMs: 10},
		{TraceID: "a", SpanID: "a-s1", SessionID: "sess-unordered", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: 1000, DurationMs: 10},
		{TraceID: "b", SpanID: "b-s0", SessionID: "sess-unordered", OpName: "chat", Model: "gpt-5", Status: "ok", StartNs: 1000, DurationMs: 10},
	}
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	p2, err := ts.ListTraces(ctx, ListTracesQuery{
		SessionID:    "sess-unordered",
		Limit:        1,
		UntilNs:      1000,
		AfterTraceID: "a",
	})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if got := traceIDs(p2.Traces); !reflect.DeepEqual(got, []string{"b"}) || p2.HasMore || p2.OlderUntil != "" || p2.OlderAfter != "" {
		t.Fatalf("unordered equality page 2 = %+v, want only [b] with hasMore=false olderUntil=\"\" olderAfter=\"\"", p2)
	}
}

func TestListTraces_OffsetSkipsPreOffsetTraceShowsWorkBudget(t *testing.T) {
	ctx := context.Background()
	ts := openTestTraceStore(t)

	var spans []SpanRecord
	// 3 newer traces skipped by Offset=3: each matches Status="ok" via 1 plumbing
	// span and also has 6 error spans that would burn traceShowsWork budget if checked.
	for i := 0; i < 3; i++ {
		tid := fmt.Sprintf("pre-%d", i)
		base := int64(400 - i*50)
		spans = append(spans, SpanRecord{
			TraceID: tid, SpanID: tid + "-ok", OpName: "fs.read_file", Status: "ok", StartNs: base, DurationMs: 1,
		})
		for j := 0; j < 6; j++ {
			spans = append(spans, SpanRecord{
				TraceID: tid, SpanID: fmt.Sprintf("%s-err-%d", tid, j), OpName: "fs.read_file", Status: "error", StartNs: base - int64(j+1), DurationMs: 1,
			})
		}
	}
	// Target trace at Offset=3 is purely internal (only plumbing "ok" span).
	// If pre-offset traces burn the 3-span traceShowsWork budget, target stays
	// unchecked (Internal=false, ScannedSpans=7) instead of verified internal
	// (Internal=true, ScannedSpans=5).
	spans = append(spans,
		SpanRecord{TraceID: "target", SpanID: "target-ok", OpName: "fs.read_file", Status: "ok", StartNs: 100, DurationMs: 1},
	)
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	res, err := ts.ListTraces(ctx, ListTracesQuery{
		Status:       "ok",
		Offset:       3,
		Limit:        1,
		MaxScanSpans: 7,
	})
	if err != nil {
		t.Fatalf("ListTraces: %v", err)
	}
	if len(res.Traces) != 1 || res.Traces[0].TraceID != "target" {
		t.Fatalf("got traces %+v, want [target]", res.Traces)
	}
	if !res.Traces[0].Internal {
		t.Fatalf("expected target trace Internal=true (verified via traceShowsWork after skipping pre-offset rows), got %+v", res.Traces[0])
	}
	if res.ScannedSpans != 5 {
		t.Fatalf("ScannedSpans = %d, want 5 (4 initial + 1 target check, 0 pre-offset checks)", res.ScannedSpans)
	}
}
