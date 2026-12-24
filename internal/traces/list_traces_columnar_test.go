package traces

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"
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
