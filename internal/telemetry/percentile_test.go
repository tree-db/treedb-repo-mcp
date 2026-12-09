package telemetry

import (
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestPercentileInt64(t *testing.T) {
	if got := percentileInt64(nil, 0.50); got != 0 {
		t.Fatalf("empty slice p50 = %d, want 0", got)
	}
	if got := percentileInt64([]int64{}, 0.95); got != 0 {
		t.Fatalf("empty slice p95 = %d, want 0", got)
	}

	cases := []struct {
		name    string
		samples []int64
		wantP50 int64
		wantP95 int64
	}{
		{
			name:    "n=1",
			samples: []int64{42},
			wantP50: 42,
			wantP95: 42,
		},
		{
			name:    "n=2 issue #403 reproducer",
			samples: []int64{250, 19},
			wantP50: 19,
			wantP95: 250,
		},
		{
			name:    "n=3",
			samples: []int64{30, 10, 20},
			wantP50: 20,
			wantP95: 30,
		},
		{
			name:    "n=6",
			samples: []int64{6, 2, 4, 1, 5, 3},
			wantP50: 3,
			wantP95: 6,
		},
		{
			name: "n=20",
			samples: []int64{
				20, 19, 18, 17, 16, 15, 14, 13, 12, 11,
				10, 9, 8, 7, 6, 5, 4, 3, 2, 1,
			},
			wantP50: 10,
			wantP95: 19,
		},
		{
			name: "n=100",
			samples: func() []int64 {
				s := make([]int64, 100)
				for i := range s {
					s[i] = int64(100 - i)
				}
				return s
			}(),
			wantP50: 50,
			wantP95: 95,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sorted := append([]int64(nil), tc.samples...)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
			gotP50 := percentileInt64(sorted, 0.50)
			gotP95 := percentileInt64(sorted, 0.95)
			if gotP50 != tc.wantP50 || gotP95 != tc.wantP95 {
				t.Fatalf("got (p50=%d, p95=%d), want (p50=%d, p95=%d)", gotP50, gotP95, tc.wantP50, tc.wantP95)
			}
			if gotP50 > gotP95 {
				t.Fatalf("monotonicity violated: p50=%d > p95=%d", gotP50, gotP95)
			}
		})
	}

	// Verify p50 <= p95 for every size n in 1..100.
	for n := 1; n <= 100; n++ {
		sorted := make([]int64, n)
		for i := 0; i < n; i++ {
			sorted[i] = int64((i + 1) * 7)
		}
		p50 := percentileInt64(sorted, 0.50)
		p95 := percentileInt64(sorted, 0.95)
		if p50 > p95 {
			t.Fatalf("n=%d: p50=%d > p95=%d", n, p50, p95)
		}
	}
}

func TestBreakdownPercentilesMonotonicAndIssue403(t *testing.T) {
	// Exact #403 reproducer: 2 calls with latencies [250, 19] -> p50=19, p95=250.
	ovEvents := []eventOverviewDoc{
		{Tool: "search_code", ClientName: "codex-cli", Model: "gpt-5", LatencyMs: 250},
		{Tool: "search_code", ClientName: "codex-cli", Model: "gpt-5", LatencyMs: 19},
	}
	fullEvents := []EventRecord{
		{Tool: "search_code", ClientName: "codex-cli", Model: "gpt-5", LatencyMs: 250},
		{Tool: "search_code", ClientName: "codex-cli", Model: "gpt-5", LatencyMs: 19},
	}

	if got := computeToolBreakdownOverview(ovEvents); len(got) != 1 || got[0].P50Ms != 19 || got[0].P95Ms != 250 {
		t.Fatalf("computeToolBreakdownOverview = %+v, want p50=19 p95=250", got)
	}
	if got := computeToolBreakdown(fullEvents); len(got) != 1 || got[0].P50Ms != 19 || got[0].P95Ms != 250 {
		t.Fatalf("computeToolBreakdown = %+v, want p50=19 p95=250", got)
	}
	if got := computeClientBreakdownOverview(ovEvents); len(got) != 1 || got[0].P50Ms != 19 || got[0].P95Ms != 250 {
		t.Fatalf("computeClientBreakdownOverview = %+v, want p50=19 p95=250", got)
	}
	if got := computeClientBreakdown(fullEvents); len(got) != 1 || got[0].P50Ms != 19 || got[0].P95Ms != 250 {
		t.Fatalf("computeClientBreakdown = %+v, want p50=19 p95=250", got)
	}
	if got := computeModelBreakdownOverview(ovEvents); len(got) != 1 || got[0].P50Ms != 19 || got[0].P95Ms != 250 {
		t.Fatalf("computeModelBreakdownOverview = %+v, want p50=19 p95=250", got)
	}
	if got := computeModelBreakdown(fullEvents); len(got) != 1 || got[0].P50Ms != 19 || got[0].P95Ms != 250 {
		t.Fatalf("computeModelBreakdown = %+v, want p50=19 p95=250", got)
	}

	// Verify p50 <= p95 across sample sizes n = 1, 2, 3, 6, 20, 100 in tool breakdowns.
	for _, n := range []int{1, 2, 3, 6, 20, 100} {
		ov := make([]eventOverviewDoc, n)
		full := make([]EventRecord, n)
		for i := 0; i < n; i++ {
			lat := int64((n - i) * 10)
			ov[i] = eventOverviewDoc{Tool: "find_symbol", LatencyMs: lat}
			full[i] = EventRecord{Tool: "find_symbol", LatencyMs: lat}
		}
		tbOv := computeToolBreakdownOverview(ov)
		tbFull := computeToolBreakdown(full)
		if len(tbOv) != 1 || tbOv[0].P50Ms > tbOv[0].P95Ms {
			t.Fatalf("n=%d overview tool breakdown invalid: %+v", n, tbOv)
		}
		if len(tbFull) != 1 || tbFull[0].P50Ms > tbFull[0].P95Ms {
			t.Fatalf("n=%d full tool breakdown invalid: %+v", n, tbFull)
		}
		if tbOv[0].P50Ms != tbFull[0].P50Ms || tbOv[0].P95Ms != tbFull[0].P95Ms {
			t.Fatalf("n=%d mismatch between overview (%+v) and full (%+v)", n, tbOv[0], tbFull[0])
		}
	}
}

func TestDashboardSnapshotOverviewPercentilesIssue403(t *testing.T) {
	cs, err := OpenControlStore(filepath.Join(t.TempDir(), "control"))
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()

	for _, lat := range []int64{250, 19} {
		if err := cs.RecordEvent(EventInput{
			Tool:       "search_code",
			Repo:       "snissn/treedb-repo-mcp",
			AgentID:    "test-agent",
			ClientName: "codex-cli",
			Model:      "gpt-5",
			LatencyMs:  lat,
		}); err != nil {
			t.Fatalf("RecordEvent(%d): %v", lat, err)
		}
	}

	ov, _, _, _, _ := cs.DashboardSnapshotFiltered(time.Now().UTC(), 24*time.Hour, "", 20, 20)
	if ov.P50LatencyMs24h != 19 || ov.P95LatencyMs24h != 250 {
		t.Fatalf("overview latencies = (p50=%d, p95=%d), want (19, 250)", ov.P50LatencyMs24h, ov.P95LatencyMs24h)
	}
	if len(ov.ToolBreakdown) != 1 || ov.ToolBreakdown[0].P50Ms != 19 || ov.ToolBreakdown[0].P95Ms != 250 {
		t.Fatalf("overview ToolBreakdown = %+v, want p50=19 p95=250", ov.ToolBreakdown)
	}
	if len(ov.ClientBreakdown) != 1 || ov.ClientBreakdown[0].P50Ms != 19 || ov.ClientBreakdown[0].P95Ms != 250 {
		t.Fatalf("overview ClientBreakdown = %+v, want p50=19 p95=250", ov.ClientBreakdown)
	}
	if len(ov.ModelBreakdown) != 1 || ov.ModelBreakdown[0].P50Ms != 19 || ov.ModelBreakdown[0].P95Ms != 250 {
		t.Fatalf("overview ModelBreakdown = %+v, want p50=19 p95=250", ov.ModelBreakdown)
	}
}
