package traces

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"
)

// issueBenchSpans makes spans of 200 agents over 30 days. One in five is an error,
// in one of 3,000 groups, and few groups have most of the errors.
func issueBenchSpans(r *rand.Rand, zipf *rand.Zipf, from, n int, until time.Time) []SpanRecord {
	spans := randomSpans(r, from, n, until, 30*24*time.Hour)
	for i := range spans {
		spans[i].AgentID = fmt.Sprintf("agent-%d", r.IntN(200))
		if spans[i].ErrorMessage != "" {
			spans[i].ErrorMessage = "failed: " + letterWord(int(zipf.Uint64()))
		}
	}
	return spans
}

// BenchmarkIssues times the list and one issue with 50,000 spans, or as many as in
// TREEDB_ISSUES_BENCH_SPANS.
func BenchmarkIssues(b *testing.B) {
	ctx := context.Background()
	total := 50_000
	if n, err := strconv.Atoi(os.Getenv("TREEDB_ISSUES_BENCH_SPANS")); err == nil {
		total = n
	}
	until := time.Now()
	ts := openTotalsStore(b, b.TempDir(), TraceStoreOptions{})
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
		{"24h_tenant", 1, &SecurityContext{TenantID: "tenant-a"}},
		{"30d_tenant", 30, &SecurityContext{TenantID: "tenant-a"}},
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
