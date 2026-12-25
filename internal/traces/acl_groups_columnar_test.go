package traces

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"treedb.dev/collections"
)

func TestACLGroups_ColumnarPushdownAllPathsParity(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	// Build > DefaultAdaptiveSelectiveSpanThreshold (512) matching spans so
	// ListTraces routes through typed_column_part_topk and ComputeRollups
	// exercises both short (<= 24h) and long (7d/30d) windows natively on
	// typed_column_part without falling back to row_scan.
	var spans []SpanRecord
	aclAssignments := [][]string{
		{"Team-Alpha", "Sec-Ops"},
		{"Team-Alpha"},
		{"Team-Beta", "Sec-Ops"},
		{"Team-Beta"},
		{"Team-Gamma"},
		nil, // omitted acl_groups -> natively encoded as []
	}
	for i := 0; i < 660; i++ {
		tid := fmt.Sprintf("tr-acl-%04d", i)
		// Spread spans across both recent (<= 24h) and historical (2d..14d) windows.
		var tsBase time.Time
		if i < 220 {
			tsBase = now.Add(-time.Duration(i+1) * 5 * time.Minute) // inside 24h
		} else {
			tsBase = now.Add(-26*time.Hour - time.Duration(i-220)*30*time.Minute) // 1d..10d
		}
		tenant := "tenant-a"
		if i%3 == 2 {
			tenant = "tenant-b"
		}
		repo := "org/repo-a"
		if i%2 == 1 {
			repo = "org/repo-b"
		}
		acls := aclAssignments[i%len(aclAssignments)]
		isErr := i%9 == 0
		status := "ok"
		errType := ""
		errMsg := ""
		if isErr {
			status = "error"
			errType = fmt.Sprintf("err_kind_%d", i%3)
			errMsg = fmt.Sprintf("acl failure kind=%d trace=%d", i%3, i)
		}
		spans = append(spans,
			SpanRecord{
				TraceID:      tid,
				SpanID:       tid + "-s0",
				SessionID:    fmt.Sprintf("sess-%02d", i%15),
				AgentID:      fmt.Sprintf("agent-%d", i%4),
				Client:       "agy",
				Repo:         repo,
				OpName:       "chat",
				Model:        "claude-sonnet-4-6",
				Status:       status,
				ErrorType:    errType,
				ErrorMessage: errMsg,
				StartNs:      tsBase.UnixNano(),
				DurationMs:   int64(30 + (i%10)*15),
				InputTokens:  int64(100 + i%50),
				OutputTokens: int64(40 + i%20),
				CostUSD:      0.01,
				TenantID:     tenant,
				ACLGroups:    append([]string(nil), acls...),
			},
			SpanRecord{
				TraceID:      tid,
				SpanID:       tid + "-s1",
				ParentSpanID: tid + "-s0",
				SessionID:    fmt.Sprintf("sess-%02d", i%15),
				AgentID:      fmt.Sprintf("agent-%d", i%4),
				Client:       "agy",
				Repo:         repo,
				OpName:       "execute_tool",
				ToolName:     "search_code",
				Model:        "claude-sonnet-4-6",
				Status:       "ok",
				StartNs:      tsBase.Add(time.Second).UnixNano(),
				DurationMs:   20,
				InputTokens:  50,
				OutputTokens: 10,
				CostUSD:      0.005,
				TenantID:     tenant,
				ACLGroups:    append([]string(nil), acls...),
			},
		)
	}

	since30d := now.Add(-30 * 24 * time.Hour).UnixNano()
	since24h := now.Add(-24 * time.Hour).UnixNano()
	untilNs := now.Add(time.Hour).UnixNano()

	for _, engineRLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("engineRLS=%v", engineRLS), func(t *testing.T) {
			colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col"), TraceStoreOptions{
				DisableColumnar: false,
				EnableEngineRLS: engineRLS,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore col: %v", err)
			}
			defer colStore.Close()

			rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row"), TraceStoreOptions{
				DisableColumnar: true,
				EnableEngineRLS: engineRLS,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore row: %v", err)
			}
			defer rowStore.Close()

			if _, err := colStore.WriteSpans(ctx, spans); err != nil {
				t.Fatalf("colStore.WriteSpans: %v", err)
			}
			if _, err := rowStore.WriteSpans(ctx, spans); err != nil {
				t.Fatalf("rowStore.WriteSpans: %v", err)
			}

			scopes := []struct {
				name  string
				scope *SecurityContext
			}{
				{
					name:  "acl_only_casefold",
					scope: &SecurityContext{ACLGroups: []string{"team-alpha"}},
				},
				{
					name:  "acl_multi_group",
					scope: &SecurityContext{ACLGroups: []string{"sec-ops", "team-gamma"}},
				},
				{
					name:  "tenant_and_acl",
					scope: &SecurityContext{TenantID: "tenant-a", ACLGroups: []string{"team-alpha"}},
				},
				{
					name:  "tenant_acl_redacted_zero_doc_fetch",
					scope: &SecurityContext{TenantID: "tenant-a", ACLGroups: []string{"team-alpha"}, RedactPayloads: true},
				},
				{
					name:  "acl_no_match",
					scope: &SecurityContext{ACLGroups: []string{"nonexistent-group"}},
				},
			}

			for _, sc := range scopes {
				t.Run(sc.name, func(t *testing.T) {
					// 1a. ComputeRollups (30d window).
					qRoll30 := RollupQuery{SinceNs: since30d, UntilNs: untilNs, Scope: sc.scope}
					wantR30, err := rowStore.ComputeRollups(ctx, qRoll30)
					if err != nil {
						t.Fatalf("rowStore.ComputeRollups(30d): %v", err)
					}
					gotR30, err := colStore.ComputeRollups(ctx, qRoll30)
					if err != nil {
						t.Fatalf("colStore.ComputeRollups(30d): %v", err)
					}
					if !gotR30.ColumnarAggUsed {
						t.Fatalf("ComputeRollups(30d) expected ColumnarAggUsed=true, got path=%q", gotR30.ExecutionPath)
					}
					if sc.scope.RedactPayloads && gotR30.DocFetches != 0 {
						t.Fatalf("ComputeRollups(30d, redacted) DocFetches=%d, want 0", gotR30.DocFetches)
					}
					assertRollupParity(t, sc.name+"_rollups_30d", gotR30, wantR30)

					// 1b. ComputeRollups short window (<= 24h) MUST route to columnar without ForceColumnar.
					qRoll24 := RollupQuery{SinceNs: since24h, UntilNs: untilNs, Scope: sc.scope}
					wantR24, err := rowStore.ComputeRollups(ctx, qRoll24)
					if err != nil {
						t.Fatalf("rowStore.ComputeRollups(24h): %v", err)
					}
					gotR24, err := colStore.ComputeRollups(ctx, qRoll24)
					if err != nil {
						t.Fatalf("colStore.ComputeRollups(24h): %v", err)
					}
					if !gotR24.ColumnarAggUsed {
						t.Fatalf("ComputeRollups(24h) with Scope.ACLGroups expected ColumnarAggUsed=true, got path=%q", gotR24.ExecutionPath)
					}
					assertRollupParity(t, sc.name+"_rollups_24h", gotR24, wantR24)

					// 2. ComputeTimeseries (30d daily + group_by repo).
					var tsScanStats collections.ColumnarBatchScanStats
					tsHook := func(st collections.ColumnarBatchScanStats) { tsScanStats = st }
					onColumnarScanStats.Store(&tsHook)
					qTS := TimeseriesQuery{
						RollupQuery: RollupQuery{SinceNs: since30d, UntilNs: untilNs, Scope: sc.scope},
						Step:        "day",
						GroupBy:     "repo",
					}
					gotTS, err := colStore.ComputeTimeseries(ctx, qTS)
					onColumnarScanStats.Store(nil)
					if err != nil {
						t.Fatalf("colStore.ComputeTimeseries: %v", err)
					}
					wantTS, err := rowStore.ComputeTimeseries(ctx, qTS)
					if err != nil {
						t.Fatalf("rowStore.ComputeTimeseries: %v", err)
					}
					if tsScanStats.PartsTotal == 0 {
						t.Fatalf("ComputeTimeseries expected native columnar scan (PartsTotal > 0), got %+v", tsScanStats)
					}
					if tsScanStats.DocFallbackParts != 0 {
						t.Fatalf("ComputeTimeseries expected 0 DocFallbackParts on evolved parts, got %d", tsScanStats.DocFallbackParts)
					}
					assertTimeseriesParity(t, sc.name+"_timeseries", gotTS, wantTS)

					// 3. ListIssues & GetIssue (Pass 1 in 24h window + Pass 2 history across 10d).
					qIss := IssueQuery{
						RollupQuery: RollupQuery{
							SinceNs: since24h,
							UntilNs: untilNs,
							Scope:   sc.scope,
						},
						Step: "hour",
					}
					wantIss, err := rowStore.ListIssues(ctx, qIss)
					if err != nil {
						t.Fatalf("rowStore.ListIssues: %v", err)
					}
					gotIss, err := colStore.ListIssues(ctx, qIss)
					if err != nil {
						t.Fatalf("colStore.ListIssues: %v", err)
					}
					if gotIss.Total != wantIss.Total || len(gotIss.Issues) != len(wantIss.Issues) {
						t.Fatalf("ListIssues total=%d/%d len=%d/%d", gotIss.Total, wantIss.Total, len(gotIss.Issues), len(wantIss.Issues))
					}
					for i := range wantIss.Issues {
						g, w := gotIss.Issues[i], wantIss.Issues[i]
						if g.Fingerprint != w.Fingerprint || g.Count != w.Count ||
							g.State != w.State || g.FirstSeen != w.FirstSeen || g.LastSeen != w.LastSeen ||
							g.SampleTraceID != w.SampleTraceID || g.SampleMessage != w.SampleMessage {
							t.Fatalf("ListIssues[%d] mismatch:\n got=%+v\nwant=%+v", i, g, w)
						}
					}
					if len(wantIss.Issues) > 0 {
						fp, ok := ParseFingerprint(wantIss.Issues[0].Fingerprint)
						if !ok {
							t.Fatalf("ParseFingerprint(%q) returned false", wantIss.Issues[0].Fingerprint)
						}
						wantDet, err := rowStore.GetIssue(ctx, qIss, fp)
						if err != nil {
							t.Fatalf("rowStore.GetIssue: %v", err)
						}
						gotDet, err := colStore.GetIssue(ctx, qIss, fp)
						if err != nil {
							t.Fatalf("colStore.GetIssue: %v", err)
						}
						if gotDet.Issue.Count != wantDet.Issue.Count ||
							gotDet.Issue.FirstSeen != wantDet.Issue.FirstSeen ||
							gotDet.Issue.LastSeen != wantDet.Issue.LastSeen ||
							gotDet.Issue.State != wantDet.Issue.State ||
							len(gotDet.Samples) != len(wantDet.Samples) {
							t.Fatalf("GetIssue mismatch:\n got=%+v\nwant=%+v", gotDet, wantDet)
						}
					}

					// 4. ListTraces (typed_column_part_topk parity).
					qLT := ListTracesQuery{
						SinceNs: since30d,
						UntilNs: untilNs,
						Limit:   25,
						Scope:   sc.scope,
					}
					wantLT, err := rowStore.ListTraces(ctx, qLT)
					if err != nil {
						t.Fatalf("rowStore.ListTraces: %v", err)
					}
					gotLT, err := colStore.ListTraces(ctx, qLT)
					if err != nil {
						t.Fatalf("colStore.ListTraces: %v", err)
					}
					if gotLT.ExecutionPath != ExecutionPathColumnarTopK {
						t.Fatalf("ListTraces ExecutionPath=%q, want %q", gotLT.ExecutionPath, ExecutionPathColumnarTopK)
					}
					if !reflect.DeepEqual(gotLT.Traces, wantLT.Traces) {
						t.Fatalf("ListTraces traces mismatch:\n got=%+v\nwant=%+v", gotLT.Traces, wantLT.Traces)
					}
					if gotLT.HasMore != wantLT.HasMore || gotLT.OlderUntil != wantLT.OlderUntil || gotLT.OlderAfter != wantLT.OlderAfter {
						t.Fatalf("ListTraces paging mismatch: got=(%v,%q,%q) want=(%v,%q,%q)",
							gotLT.HasMore, gotLT.OlderUntil, gotLT.OlderAfter,
							wantLT.HasMore, wantLT.OlderUntil, wantLT.OlderAfter)
					}
				})
			}

			// Verify ListTraces overrides suppress typed_column_part_topk even when Scope.ACLGroups is set.
			for _, ov := range []struct {
				name string
				q    ListTracesQuery
			}{
				{
					name: "hide_internal",
					q:    ListTracesQuery{Limit: 10, HideInternal: true, Scope: &SecurityContext{ACLGroups: []string{"team-alpha"}}},
				},
				{
					name: "tool_name",
					q:    ListTracesQuery{Limit: 10, ToolName: "search_code", Scope: &SecurityContext{ACLGroups: []string{"team-alpha"}}},
				},
				{
					name: "text_query",
					q:    ListTracesQuery{Limit: 10, Query: "acl failure", Scope: &SecurityContext{ACLGroups: []string{"team-alpha"}}},
				},
				{
					name: "explicit_max_scan",
					q:    ListTracesQuery{Limit: 10, MaxScanSpans: 50, Scope: &SecurityContext{ACLGroups: []string{"team-alpha"}}},
				},
				{
					name: "selective_equality_index",
					q:    ListTracesQuery{Limit: 10, SessionID: "sess-00", Scope: &SecurityContext{ACLGroups: []string{"team-alpha"}}},
				},
			} {
				t.Run("list_traces_override_"+ov.name, func(t *testing.T) {
					got, err := colStore.ListTraces(ctx, ov.q)
					if err != nil {
						t.Fatalf("colStore.ListTraces(%s): %v", ov.name, err)
					}
					if got.ExecutionPath == ExecutionPathColumnarTopK {
						t.Fatalf("override %s unexpectedly used %q", ov.name, got.ExecutionPath)
					}
					want, err := rowStore.ListTraces(ctx, ov.q)
					if err != nil {
						t.Fatalf("rowStore.ListTraces(%s): %v", ov.name, err)
					}
					if !reflect.DeepEqual(got.Traces, want.Traces) {
						t.Fatalf("override %s traces mismatch:\n got=%+v\nwant=%+v", ov.name, got.Traces, want.Traces)
					}
				})
			}
		})
	}
}

func TestACLGroups_MixedCaseBlankAndPrincipalIntersection(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	spans := []SpanRecord{
		{
			TraceID: "tr-eng-only", SpanID: "s1", TenantID: "tenant-a", Repo: "org/a",
			OpName: "chat", Model: "claude-sonnet-4-6", Status: "error", ErrorType: "timeout",
			ErrorMessage: "eng only err", StartNs: now.Add(-3 * time.Hour).UnixNano(),
			DurationMs: 100, InputTokens: 100, CostUSD: 0.01,
			ACLGroups: []string{"  Eng  ", "", "   "},
		},
		{
			TraceID: "tr-eng-sec", SpanID: "s2", TenantID: "tenant-a", Repo: "org/a",
			OpName: "chat", Model: "claude-sonnet-4-6", Status: "error", ErrorType: "rate_limit",
			ErrorMessage: "eng and sec err", StartNs: now.Add(-2 * time.Hour).UnixNano(),
			DurationMs: 200, InputTokens: 200, CostUSD: 0.02,
			ACLGroups: []string{"Team-Alpha", "ENG", "Sec"},
		},
		{
			TraceID: "tr-sec-only", SpanID: "s3", TenantID: "tenant-a", Repo: "org/a",
			OpName: "chat", Model: "claude-sonnet-4-6", Status: "ok",
			StartNs:    now.Add(-1 * time.Hour).UnixNano(),
			DurationMs: 150, InputTokens: 300, CostUSD: 0.03,
			ACLGroups: []string{"SEC"},
		},
		{
			TraceID: "tr-no-acl", SpanID: "s4", TenantID: "tenant-a", Repo: "org/a",
			OpName: "chat", Model: "claude-sonnet-4-6", Status: "ok",
			StartNs:    now.Add(-30 * time.Minute).UnixNano(),
			DurationMs: 80, InputTokens: 50, CostUSD: 0.005,
		},
		{
			TraceID: "tr-other-tenant", SpanID: "s5", TenantID: "tenant-b", Repo: "org/b",
			OpName: "chat", Model: "claude-sonnet-4-6", Status: "ok",
			StartNs:    now.Add(-15 * time.Minute).UnixNano(),
			DurationMs: 90, InputTokens: 70, CostUSD: 0.007,
			ACLGroups: []string{"ENG", "Sec", "Team-Alpha"},
		},
	}

	sinceNs := now.Add(-24 * time.Hour).UnixNano()
	untilNs := now.Add(time.Hour).UnixNano()

	for _, engineRLS := range []bool{false, true} {
		t.Run(fmt.Sprintf("engineRLS=%v", engineRLS), func(t *testing.T) {
			colStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "col"), TraceStoreOptions{
				DisableColumnar: false,
				EnableEngineRLS: engineRLS,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore col: %v", err)
			}
			defer colStore.Close()

			rowStore, err := OpenTraceStore(filepath.Join(t.TempDir(), "row"), TraceStoreOptions{
				DisableColumnar: true,
				EnableEngineRLS: engineRLS,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore row: %v", err)
			}
			defer rowStore.Close()

			if _, err := colStore.WriteSpans(ctx, spans); err != nil {
				t.Fatalf("colStore.WriteSpans: %v", err)
			}
			if _, err := rowStore.WriteSpans(ctx, spans); err != nil {
				t.Fatalf("rowStore.WriteSpans: %v", err)
			}

			// 1. Mixed-case ACLGroups stored ("Team-Alpha") queried lowercase ("team-alpha").
			qMixed := RollupQuery{
				SinceNs:       sinceNs,
				UntilNs:       untilNs,
				ForceColumnar: true,
				Scope:         &SecurityContext{TenantID: "tenant-a", ACLGroups: []string{"team-alpha"}},
			}
			gotMixed, err := colStore.ComputeRollups(ctx, qMixed)
			if err != nil {
				t.Fatalf("ComputeRollups(mixed-case): %v", err)
			}
			if !gotMixed.ColumnarAggUsed || gotMixed.TotalSpans != 1 || gotMixed.InputTokens != 200 {
				t.Fatalf("mixed-case got columnar=%v spans=%d tokens=%d, want true/1/200",
					gotMixed.ColumnarAggUsed, gotMixed.TotalSpans, gotMixed.InputTokens)
			}

			// 2. Blank-only Scope.ACLGroups: []string{" "} MUST stay unfiltered (100% row-scan parity).
			for _, tenant := range []string{"", "tenant-a"} {
				blankScope := &SecurityContext{TenantID: tenant, ACLGroups: []string{" ", "\t"}}
				qBlank := RollupQuery{
					SinceNs:       sinceNs,
					UntilNs:       untilNs,
					ForceColumnar: true,
					Scope:         blankScope,
				}
				wantBlank, err := rowStore.ComputeRollups(ctx, qBlank)
				if err != nil {
					t.Fatalf("rowStore.ComputeRollups(blank scope tenant=%q): %v", tenant, err)
				}
				gotBlank, err := colStore.ComputeRollups(ctx, qBlank)
				if err != nil {
					t.Fatalf("colStore.ComputeRollups(blank scope tenant=%q): %v", tenant, err)
				}
				if !gotBlank.ColumnarAggUsed {
					t.Fatalf("blank scope tenant=%q expected ColumnarAggUsed=true", tenant)
				}
				assertRollupParity(t, "blank_scope_"+tenant, gotBlank, wantBlank)
				wantCount := 5
				if tenant == "tenant-a" {
					wantCount = 4
				}
				if gotBlank.TotalSpans != wantCount {
					t.Fatalf("blank scope tenant=%q TotalSpans=%d, want %d", tenant, gotBlank.TotalSpans, wantCount)
				}
			}

			if !engineRLS {
				return
			}

			// 3. Blank-only Principal.ACLGroups: []string{" "} MUST fail closed (0 rows) on every read path!
			blankPrinCtx := collections.WithPrincipal(ctx, collections.Principal{
				TenantID:  "tenant-a",
				Roles:     []string{"admin"},
				ACLGroups: []string{" ", "\t"},
			})
			gotBlankRoll, err := colStore.ComputeRollups(blankPrinCtx, RollupQuery{
				SinceNs: sinceNs, UntilNs: untilNs, ForceColumnar: true,
			})
			if err != nil {
				t.Fatalf("ComputeRollups(blank principal ACLGroups): %v", err)
			}
			if gotBlankRoll.TotalSpans != 0 || gotBlankRoll.TotalTraces != 0 {
				t.Fatalf("blank Principal.ACLGroups leaked spans=%d traces=%d (want 0/0)",
					gotBlankRoll.TotalSpans, gotBlankRoll.TotalTraces)
			}
			gotBlankTS, err := colStore.ComputeTimeseries(blankPrinCtx, TimeseriesQuery{
				RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs},
				Step:        "hour",
			})
			if err != nil {
				t.Fatalf("ComputeTimeseries(blank principal ACLGroups): %v", err)
			}
			for _, ser := range gotBlankTS.Series {
				for _, pt := range ser.Points {
					if pt.Spans != 0 {
						t.Fatalf("blank Principal.ACLGroups timeseries leaked spans=%d", pt.Spans)
					}
				}
			}
			gotBlankIss, err := colStore.ListIssues(blankPrinCtx, IssueQuery{
				RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs},
				Step:        "hour",
			})
			if err != nil {
				t.Fatalf("ListIssues(blank principal ACLGroups): %v", err)
			}
			if gotBlankIss.Total != 0 || len(gotBlankIss.Issues) != 0 {
				t.Fatalf("blank Principal.ACLGroups issues leaked total=%d", gotBlankIss.Total)
			}
			gotBlankLT, err := colStore.ListTraces(blankPrinCtx, ListTracesQuery{
				SinceNs: sinceNs, UntilNs: untilNs, Limit: 20,
			})
			if err != nil {
				t.Fatalf("ListTraces(blank principal ACLGroups): %v", err)
			}
			if len(gotBlankLT.Traces) != 0 {
				t.Fatalf("blank Principal.ACLGroups ListTraces leaked %d traces", len(gotBlankLT.Traces))
			}
			if _, found, err := colStore.GetSpan(blankPrinCtx, "tr-eng-sec", "s2"); err != nil || found {
				t.Fatalf("blank Principal.ACLGroups GetSpan found=%v err=%v, want false/nil", found, err)
			}

			// 4. Principal.Roles ("admin") with empty Principal.ACLGroups MUST NEVER block reads.
			adminCtx := collections.WithPrincipal(ctx, collections.Principal{
				TenantID: "tenant-a",
				Roles:    []string{"admin"},
			})
			gotAdminRoll, err := colStore.ComputeRollups(adminCtx, RollupQuery{
				SinceNs: sinceNs, UntilNs: untilNs, ForceColumnar: true,
			})
			if err != nil {
				t.Fatalf("ComputeRollups(admin Roles): %v", err)
			}
			if gotAdminRoll.TotalSpans != 4 {
				t.Fatalf("Principal.Roles=[admin] got TotalSpans=%d, want 4 (Roles must never filter acl_groups)", gotAdminRoll.TotalSpans)
			}
			gotAdminLT, err := colStore.ListTraces(adminCtx, ListTracesQuery{SinceNs: sinceNs, UntilNs: untilNs, Limit: 20})
			if err != nil {
				t.Fatalf("ListTraces(admin Roles): %v", err)
			}
			if len(gotAdminLT.Traces) != 4 {
				t.Fatalf("Principal.Roles=[admin] ListTraces got %d traces, want 4", len(gotAdminLT.Traces))
			}

			// 5. Caller Principal{TenantID, Roles: ["admin"], ACLGroups: ["eng"]} + Scope{ACLGroups: ["sec"]}
			// MUST enforce strict intersection (only tr-eng-sec matches BOTH "eng" AND "sec") across all 4 paths!
			engPrinCtx := collections.WithPrincipal(ctx, collections.Principal{
				TenantID:  "tenant-a",
				Roles:     []string{"admin"},
				ACLGroups: []string{"eng"},
			})
			secScope := &SecurityContext{ACLGroups: []string{"sec"}}

			gotInterRoll, err := colStore.ComputeRollups(engPrinCtx, RollupQuery{
				SinceNs: sinceNs, UntilNs: untilNs, ForceColumnar: true, Scope: secScope,
			})
			if err != nil {
				t.Fatalf("ComputeRollups(intersection): %v", err)
			}
			if !gotInterRoll.ColumnarAggUsed || gotInterRoll.TotalSpans != 1 || gotInterRoll.InputTokens != 200 {
				t.Fatalf("intersection rollups got columnar=%v spans=%d tokens=%d, want true/1/200",
					gotInterRoll.ColumnarAggUsed, gotInterRoll.TotalSpans, gotInterRoll.InputTokens)
			}

			gotInterTS, err := colStore.ComputeTimeseries(engPrinCtx, TimeseriesQuery{
				RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs, Scope: secScope},
				Step:        "hour",
			})
			if err != nil {
				t.Fatalf("ComputeTimeseries(intersection): %v", err)
			}
			var tsSum int64
			for _, ser := range gotInterTS.Series {
				for _, pt := range ser.Points {
					tsSum += pt.Spans
				}
			}
			if tsSum != 1 {
				t.Fatalf("intersection timeseries spans=%d, want 1", tsSum)
			}

			gotInterIss, err := colStore.ListIssues(engPrinCtx, IssueQuery{
				RollupQuery: RollupQuery{SinceNs: sinceNs, UntilNs: untilNs, Scope: secScope},
				Step:        "hour",
			})
			if err != nil {
				t.Fatalf("ListIssues(intersection): %v", err)
			}
			if gotInterIss.Total != 1 || len(gotInterIss.Issues) != 1 || gotInterIss.Issues[0].ErrorType != "rate_limit" {
				t.Fatalf("intersection issues got %+v, want 1 rate_limit issue", gotInterIss.Issues)
			}

			gotInterLT, err := colStore.ListTraces(engPrinCtx, ListTracesQuery{
				SinceNs: sinceNs, UntilNs: untilNs, Limit: 20, Scope: secScope,
			})
			if err != nil {
				t.Fatalf("ListTraces(intersection): %v", err)
			}
			if len(gotInterLT.Traces) != 1 || gotInterLT.Traces[0].TraceID != "tr-eng-sec" {
				t.Fatalf("intersection ListTraces got %+v, want [tr-eng-sec]", gotInterLT.Traces)
			}
		})
	}
}

func TestWriteSpans_TrimACLGroupsNonMutatingAndNoRepoDerive(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().UnixNano()

	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-trim"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	// Register a session-repo lookup hook to verify blank-only ACLGroups still
	// suppresses RepoDerived (staying aligned with the pre-trim len(sp.ACLGroups) == 0 guard).
	ts.SetSessionRepoLookup(func(sessionIDs []string) map[string][]SessionRepoCandidate {
		out := make(map[string][]SessionRepoCandidate, len(sessionIDs))
		for _, sid := range sessionIDs {
			out[sid] = []SessionRepoCandidate{{Repo: "org/derived-should-not-apply"}}
		}
		return out
	})

	callerGroups1 := []string{"  Team-Alpha ", "", "  ", "Sec-Ops\t"}
	callerGroups1Copy := append([]string(nil), callerGroups1...)
	callerGroups2 := []string{"  ", "\t"}
	callerGroups2Copy := append([]string(nil), callerGroups2...)

	inSpans := []SpanRecord{
		{
			TraceID:   "tr-trim-1",
			SpanID:    "s1",
			SessionID: "sess-1",
			OpName:    "chat",
			StartNs:   now,
			ACLGroups: callerGroups1,
		},
		{
			TraceID:   "tr-trim-blank",
			SpanID:    "s2",
			SessionID: "sess-1",
			OpName:    "chat",
			StartNs:   now + int64(time.Second),
			ACLGroups: callerGroups2,
		},
	}

	if _, err := ts.WriteSpans(ctx, inSpans); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	// Caller backing slices MUST NOT be mutated in place.
	if !reflect.DeepEqual(callerGroups1, callerGroups1Copy) {
		t.Fatalf("WriteSpans mutated callerGroups1 in place: got %q, want %q", callerGroups1, callerGroups1Copy)
	}
	if !reflect.DeepEqual(callerGroups2, callerGroups2Copy) {
		t.Fatalf("WriteSpans mutated callerGroups2 in place: got %q, want %q", callerGroups2, callerGroups2Copy)
	}

	// Stored span 1 has trimmed, non-empty, case-preserved ACLGroups and no derived repo.
	got1, found1, err := ts.GetSpan(ctx, "tr-trim-1", "s1")
	if err != nil || !found1 {
		t.Fatalf("GetSpan(tr-trim-1): found=%v err=%v", found1, err)
	}
	wantGroups1 := []string{"Team-Alpha", "Sec-Ops"}
	if !reflect.DeepEqual(got1.ACLGroups, wantGroups1) {
		t.Fatalf("stored ACLGroups=%q, want %q", got1.ACLGroups, wantGroups1)
	}
	if got1.Repo != "" || got1.RepoDerived {
		t.Fatalf("span with ACLGroups unexpectedly derived repo=%q derived=%v", got1.Repo, got1.RepoDerived)
	}

	// Stored span 2 (blank-only ACLGroups) trimmed to nil/empty AND did NOT derive repo.
	got2, found2, err := ts.GetSpan(ctx, "tr-trim-blank", "s2")
	if err != nil || !found2 {
		t.Fatalf("GetSpan(tr-trim-blank): found=%v err=%v", found2, err)
	}
	if len(got2.ACLGroups) != 0 {
		t.Fatalf("stored blank-only ACLGroups=%q, want empty", got2.ACLGroups)
	}
	if got2.Repo != "" || got2.RepoDerived {
		t.Fatalf("span with blank-only ACLGroups unexpectedly derived repo=%q derived=%v", got2.Repo, got2.RepoDerived)
	}
}
