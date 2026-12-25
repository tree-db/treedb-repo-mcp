package traces

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

// reportQuantiles times fn b.N times and reports the median and p95.
func reportQuantiles(b *testing.B, fn func()) {
	times := make([]time.Duration, 0, b.N)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		fn()
		times = append(times, time.Since(start))
	}
	b.StopTimer()
	slices.Sort(times)
	for name, p := range map[string]float64{"p50_ms": 0.50, "p95_ms": 0.95} {
		at := times[int(math.Ceil(p*float64(len(times))))-1]
		b.ReportMetric(float64(at)/float64(time.Millisecond), name)
	}
}

// issueBenchSpans makes traces of 10 spans over 30 days, from 240 agents in 15 repos
// with 6 clients, 8 models, 4 tenants and 8 access groups. One span in 20 is an
// error, in one of 3,000 groups, and few groups have most of the errors.
func issueBenchSpans(r *rand.Rand, zipf *rand.Zipf, from, n int, until time.Time) []SpanRecord {
	spans := make([]SpanRecord, n)
	var trace SpanRecord
	for i := range spans {
		if i%10 == 0 {
			agent := r.IntN(240)
			trace = SpanRecord{
				TraceID: fmt.Sprintf("trace-%d", (from+i)/10), AgentID: fmt.Sprintf("agent-%d", agent),
				Repo: fmt.Sprintf("org/repo-%d", (agent+r.IntN(2))%15), Client: fmt.Sprintf("client-%d", agent%6),
				Model: fmt.Sprintf("model-%d", r.IntN(8)), TenantID: fmt.Sprintf("tenant-%d", agent%4),
				ACLGroups: []string{fmt.Sprintf("team-%d", agent%8)}, StartNs: until.UnixNano() - r.Int64N(30*24*hourNs),
			}
		}
		sp := trace
		sp.SpanID, sp.Status = fmt.Sprintf("span-%d", from+i), "ok"
		sp.StartNs = min(until.UnixNano(), sp.StartNs+int64(i%10)*int64(time.Second))
		sp.DurationMs, sp.InputTokens, sp.OutputTokens, sp.CostUSD = 1+r.Int64N(60_000), r.Int64N(5000), r.Int64N(900), r.Float64()
		if r.IntN(20) == 0 {
			sp.Status, sp.ErrorType = "error", pick(r, "timeout", "rate_limit", "invalid_argument")
			sp.ErrorMessage = "failed: " + letterWord(int(zipf.Uint64()))
		}
		spans[i] = sp
	}
	return spans
}

// BenchmarkIssues times live 2-pass columnar ListIssues and GetIssue over
// 50,000 spans (or TREEDB_ISSUES_BENCH_SPANS) with zero background totals builds
// and zero trace_issues writes on ingest.
func BenchmarkIssues(b *testing.B) {
	ctx := context.Background()
	total := 50_000
	if n, err := strconv.Atoi(os.Getenv("TREEDB_ISSUES_BENCH_SPANS")); err == nil {
		total = n
	}
	dir, until := os.Getenv("TREEDB_ISSUES_BENCH_DIR"), time.Now()
	if dir == "" {
		dir = filepath.Join(b.TempDir(), "db")
	} else {
		var err error
		if until, err = time.Parse(time.RFC3339, os.Getenv("TREEDB_ISSUES_BENCH_UNTIL")); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := os.Stat(dir); err == nil {
		total = 0 // it has its spans
	}
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ts.Close() })
	r := rand.New(rand.NewPCG(761, 2))
	zipf := rand.NewZipf(r, 1.2, 8, 2999)
	const batch = 2000
	start := time.Now()
	for i := 0; i < total; i += batch {
		mustWrite(b, ts, issueBenchSpans(r, zipf, i, batch, until)...)
	}
	wrote := time.Since(start)
	records := 0
	forEachIssue(b, ts, func(string, issueRecord, string) { records++ })
	if records != 0 {
		b.Fatalf("expected 0 trace_issues records after ingest, got %d", records)
	}
	b.Logf("wrote %d spans in %s, %d override records (zero ingest mirroring)", total, wrote.Round(time.Millisecond), records)

	since := func(days int) int64 {
		return until.Add(-time.Duration(days)*24*time.Hour).UnixNano() / hourNs * hourNs
	}
	for _, tc := range []struct {
		name  string
		days  int
		scope *SecurityContext
	}{
		{"24h", 1, nil}, {"7d", 7, nil}, {"30d", 30, nil},
		{"24h_tenant", 1, &SecurityContext{TenantID: "tenant-1"}},
		{"30d_tenant", 30, &SecurityContext{TenantID: "tenant-1"}},
		{"24h_redacted", 1, &SecurityContext{RedactPayloads: true}},
	} {
		q := IssueQuery{RollupQuery: RollupQuery{SinceNs: since(tc.days), UntilNs: until.UnixNano(), Scope: tc.scope}}
		var list IssueList
		b.Run("list/"+tc.name, func(b *testing.B) {
			reportQuantiles(b, func() {
				var err error
				if list, err = ts.ListIssues(ctx, q); err != nil || !list.Complete || !list.FirstSeenComplete || list.Total == 0 {
					b.Fatalf("total=%d complete=%v first_seen_complete=%v err=%v", list.Total, list.Complete, list.FirstSeenComplete, err)
				}
			})
			b.ReportMetric(float64(list.Total), "issues")
		})
		b.Run("detail/"+tc.name, func(b *testing.B) {
			group := mustFingerprint(b, list.Issues[0].Fingerprint)
			reportQuantiles(b, func() {
				if _, err := ts.GetIssue(ctx, q, group); err != nil {
					b.Fatal(err)
				}
			})
		})
	}
}

// BenchmarkIssuesWiden measures user-override persistence latency on
// trace_issues (resolve/reopen), replacing the retired hourly mirror writer
// that previously ran under writeSem for every 1,000 error groups.
func BenchmarkIssuesWiden(b *testing.B) {
	ctx := context.Background()
	ts, err := OpenTraceStore(b.TempDir(), TraceStoreOptions{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ts.Close() })
	now := time.Now()
	sp := errorSpanAt("override-bench", now.Add(-time.Hour), "override bench error")
	mustWrite(b, ts, sp)
	group := groupOfMessage("override bench error")
	rq := RollupQuery{Window: 24 * time.Hour}

	b.Run("override_resolve_reopen", func(b *testing.B) {
		var held []time.Duration
		resolved := true
		reportQuantiles(b, func() {
			start := time.Now()
			if err := ts.SetIssueResolved(ctx, rq, group, resolved); err != nil {
				b.Fatal(err)
			}
			held = append(held, time.Since(start))
			resolved = !resolved
		})
		slices.Sort(held)
		ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
		b.ReportMetric(ms(held[len(held)*95/100]), "held_p95_ms")
		b.ReportMetric(ms(held[len(held)-1]), "held_max_ms")
	})
}
