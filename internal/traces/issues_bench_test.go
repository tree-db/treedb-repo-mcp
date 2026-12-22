package traces

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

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

// BenchmarkIssues times the list and one issue with 50,000 spans, or as many as in
// TREEDB_ISSUES_BENCH_SPANS. With TREEDB_ISSUES_BENCH_DIR the store stays, and a
// second run with the same TREEDB_ISSUES_BENCH_UNTIL (RFC 3339) uses it again.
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
	ts := openTotalsStore(b, dir, TraceStoreOptions{})
	r := rand.New(rand.NewPCG(761, 2))
	zipf := rand.NewZipf(r, 1.2, 8, 2999)
	const batch = 2000
	start := time.Now()
	for i := 0; i < total; i += batch {
		mustWrite(b, ts, issueBenchSpans(r, zipf, i, batch, until)...)
	}
	wrote := time.Since(start)
	start = time.Now()
	if err := ts.buildDueTotals(ctx, func() time.Time { return until }, false); err != nil {
		b.Fatal(err)
	}
	records := 0
	forEachIssue(b, ts, func(string, issueRecord, string) { records++ })
	b.Logf("wrote %d spans in %s, built the blocks in %s, %d records", total, wrote.Round(time.Second), time.Since(start).Round(time.Millisecond), records)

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
				if list, err = ts.ListIssues(ctx, q); err != nil || !list.Complete || list.Total == 0 {
					b.Fatalf("total=%d complete=%v err=%v", list.Total, list.Complete, err)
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

// BenchmarkIssuesWiden times the records of one hour with 1,000 groups, and how
// long the write lock is held at a time.
func BenchmarkIssuesWiden(b *testing.B) {
	ctx := context.Background()
	ts := openTotalsStore(b, b.TempDir(), TraceStoreOptions{})
	for _, name := range []string{"new", "seen_again", "unchanged"} {
		b.Run(name, func(b *testing.B) {
			var held []time.Duration
			reportQuantiles(b, func() {
				seen := make(map[uint64]issueRecord)
				now := time.Now().UnixNano()
				if name == "unchanged" {
					now = 1
				}
				for i := 0; i < maxDistinctErrorGroups; i++ {
					group := groupOfMessage(letterWord(i))
					if name == "new" {
						group = rand.Uint64()
					}
					seen[group] = issueRecord{First: now, Last: now}
				}
				groups := make([]uint64, 0, len(seen))
				for g := range seen {
					groups = append(groups, g)
				}
				slices.Sort(groups)
				for chunk := range slices.Chunk(groups, issueWriteChunk) {
					if err := ts.lockWrite(ctx); err != nil {
						b.Fatal(err)
					}
					start := time.Now()
					damaged, err := ts.widenIssueChunk(ctx, chunk, seen)
					held = append(held, time.Since(start))
					ts.unlockWrite()
					if err != nil || len(damaged) > 0 {
						b.Fatal(errors.Join(err, fmt.Errorf("%d damaged", len(damaged))))
					}
				}
			})
			slices.Sort(held)
			ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
			b.ReportMetric(ms(held[len(held)*95/100]), "held_p95_ms")
			b.ReportMetric(ms(held[len(held)-1]), "held_max_ms")
		})
	}
}
