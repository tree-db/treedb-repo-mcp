package traces

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

var totalsTestOptions = TraceStoreOptions{RawPayloadTTL: 3 * 24 * time.Hour, MetadataTTL: 8 * 24 * time.Hour}

// openTotalsStore opens a store that answers from blocks. The test runs the
// builder itself, so that it decides when a block exists.
func openTotalsStore(t testing.TB, dir string, opts TraceStoreOptions) *TraceStore {
	t.Helper()
	ts, err := OpenTraceStore(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	ts.totals.inUse.Store(true)
	return ts
}

func buildAllTotals(t testing.TB, ts *TraceStore) {
	t.Helper()
	if err := ts.buildDueTotals(context.Background(), time.Now, false); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t testing.TB, ts *TraceStore, spans ...SpanRecord) {
	t.Helper()
	if _, err := ts.WriteSpans(context.Background(), append([]SpanRecord(nil), spans...)); err != nil {
		t.Fatal(err)
	}
}

func pick(r *rand.Rand, list ...string) string { return list[r.IntN(len(list))] }

// randomSpan starts at most maxAge before now.
func randomSpan(r *rand.Rand, i int, now time.Time, maxAge time.Duration) SpanRecord {
	sp := SpanRecord{
		TraceID:           fmt.Sprintf("trace-%d", i/7),
		SpanID:            fmt.Sprintf("span-%d", i),
		AgentID:           pick(r, "", "agent-1", "agent-2", "agent-3"),
		Client:            pick(r, "", "Codex", "codex", "pi"),
		Repo:              pick(r, "", "org/a", "Org/B", "org/c"),
		Model:             pick(r, "", "claude-sonnet-5", "model-x"),
		TenantID:          pick(r, "", "tenant-a", "tenant-b"),
		Status:            "ok",
		StartNs:           now.UnixNano() - r.Int64N(int64(maxAge)),
		InputTokens:       r.Int64N(5000),
		OutputTokens:      r.Int64N(900),
		ReasoningTokens:   r.Int64N(100),
		CacheReadTokens:   r.Int64N(9000),
		CacheCreateTokens: max(0, r.Int64N(600)-300), // without any, some costs are estimated
		InputText:         "some prompt",
	}
	if r.IntN(4) > 0 {
		sp.DurationMs = 1 + int64(math.Exp(r.Float64()*14))
	}
	if r.IntN(3) == 0 {
		sp.CostUSD = r.Float64()
	}
	if r.IntN(40) == 0 {
		sp.InputTokens = -r.Int64N(50) // OTLP can deliver this
	}
	for _, g := range []string{"team-a", " Team-B ", "team-c"} {
		if r.IntN(3) == 0 {
			sp.ACLGroups = append(sp.ACLGroups, g)
		}
	}
	if r.IntN(5) == 0 {
		sp.Status = pick(r, "error", "ERROR")
		sp.ErrorType = pick(r, "", "timeout", "rate_limit")
		sp.ErrorMessage = pick(r, "", "  ", "read "+strconv.Itoa(i)+" failed", "bad gateway", "zebrafish "+letterWord(r.IntN(9)))
	} else if r.IntN(50) == 0 {
		sp.ErrorType = " odd "
	}
	return sp
}

func randomSpans(r *rand.Rand, from, n int, now time.Time, maxAge time.Duration) []SpanRecord {
	spans := make([]SpanRecord, n)
	for i := range spans {
		spans[i] = randomSpan(r, from+i, now, maxAge)
	}
	return spans
}

// fullCount answers q from every stored span, without a limit.
func fullCount(t testing.TB, ts *TraceStore, q RollupQuery) TraceRollups {
	t.Helper()
	now := time.Now()
	f := q.filter(now)
	f.maxScanSpans = 1 << 30
	want, err := ts.computeRollupsRowScan(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	want.setCovered(f, now)
	return want
}

// assertSameTotals compares every field, except those that say how the answer
// was found. New fields are compared without a change here.
func assertSameTotals(t testing.TB, label string, got, want TraceRollups) {
	t.Helper()
	near := func(name string, g, w *float64, tolerance float64) {
		if math.Abs(*g-*w) > tolerance*math.Abs(*w) {
			t.Fatalf("%s: %s=%v, want %v", label, name, *g, *w)
		}
		*g = *w
	}
	near("P50LatencyMs", &got.P50LatencyMs, &want.P50LatencyMs, 0.01+1e-9)
	near("P95LatencyMs", &got.P95LatencyMs, &want.P95LatencyMs, 0.01+1e-9)
	near("CostUSD", &got.CostUSD, &want.CostUSD, 1e-9)
	for _, r := range []*TraceRollups{&got, &want} {
		r.ColumnarAggUsed, r.DocFetches, r.ExecutionPath, r.MetricPaths = false, 0, "", nil
		r.LatencyErrorPct, r.oldestNs = 0, 0
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s:\n got %+v\nwant %+v", label, got, want)
	}
}

func hourlyRollups(t testing.TB, ts *TraceStore, q RollupQuery) TraceRollups {
	t.Helper()
	got, err := ts.ComputeRollups(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecutionPath != ExecutionPathHourlyTotals {
		t.Fatalf("execution path = %q", got.ExecutionPath)
	}
	return got
}

func totalsQueries(now time.Time) map[string]RollupQuery {
	ago := func(d time.Duration) int64 { return now.Add(-d).UnixNano() }
	full := ago(9*24*time.Hour) / hourNs * hourNs
	all := func(q RollupQuery) RollupQuery {
		q.SinceNs, q.UntilNs = full, now.UnixNano()
		return q
	}
	scoped := func(s SecurityContext) RollupQuery { return all(RollupQuery{Scope: &s}) }
	return map[string]RollupQuery{
		"all":               all(RollupQuery{}),
		"open end":          {SinceNs: full, UntilNs: now.Add(time.Hour).UnixNano()},
		"partial hours":     {SinceNs: ago(50*time.Hour + 17*time.Minute), UntilNs: ago(3*time.Hour + 11*time.Minute)},
		"inside one hour":   {SinceNs: full + 80*hourNs + hourNs/4, UntilNs: full + 80*hourNs + hourNs/2},
		"current hour":      {SinceNs: now.UnixNano() / hourNs * hourNs, UntilNs: now.UnixNano()},
		"empty":             {SinceNs: ago(400 * time.Hour), UntilNs: ago(399 * time.Hour)},
		"repo":              all(RollupQuery{Repo: "org/a"}),
		"client":            all(RollupQuery{Client: "CODEX"}),
		"model":             all(RollupQuery{Model: "claude-sonnet-5"}),
		"agent":             all(RollupQuery{AgentID: "agent-2"}),
		"agent and repo":    all(RollupQuery{AgentID: "agent-2", Repo: "org/c"}),
		"unknown repo":      all(RollupQuery{Repo: "org/none"}),
		"tenant":            scoped(SecurityContext{TenantID: "tenant-a"}),
		"allowed repos":     scoped(SecurityContext{AllowedRepos: []string{" ORG/A", "org/b"}}),
		"one ACL group":     scoped(SecurityContext{ACLGroups: []string{"TEAM-B"}}),
		"two ACL groups":    scoped(SecurityContext{ACLGroups: []string{"team-a", "team-b"}}),
		"redacted":          scoped(SecurityContext{RedactPayloads: true}),
		"redacted and more": scoped(SecurityContext{RedactPayloads: true, TenantID: "tenant-b", ACLGroups: []string{"team-c"}}),
	}
}

func assertTotalsMatchFullCount(t *testing.T, label string, ts *TraceStore, now time.Time) {
	t.Helper()
	for name, q := range totalsQueries(now) {
		got := hourlyRollups(t, ts, q)
		if !got.Complete {
			t.Fatalf("%s, %s: not complete", label, name)
		}
		assertSameTotals(t, label+", "+name, got, fullCount(t, ts, q))
	}
}

func TestTotals_MatchFullCount(t *testing.T) {
	t.Run("log", func(t *testing.T) { testTotalsMatchFullCount(t, totalsTestOptions, true) })
	t.Run("no log", func(t *testing.T) {
		opts := totalsTestOptions
		opts.DisableColumnar = true
		testTotalsMatchFullCount(t, opts, false)
	})
}

func testTotalsMatchFullCount(t *testing.T, opts TraceStoreOptions, keepsBlocks bool) {
	ctx := context.Background()
	r := rand.New(rand.NewPCG(757, 1))
	now := time.Now()
	dir := t.TempDir()
	ts := openTotalsStore(t, dir, opts)

	spans := randomSpans(r, 0, 3000, now, 9*24*time.Hour)
	mustWrite(t, ts, spans...)
	assertTotalsMatchFullCount(t, "without blocks", ts, now)
	buildAllTotals(t, ts)
	assertTotalsMatchFullCount(t, "with blocks", ts, now)
	all := hourlyRollups(t, ts, totalsQueries(now)["all"])
	if all.TotalSpans != len(spans) || !all.CostEstimated || all.DocFetches > 600 {
		t.Fatalf("spans=%d estimated=%v reads=%d, want %d, true and only the newest and the oldest hours", all.TotalSpans, all.CostEstimated, all.DocFetches, len(spans))
	}

	// Late spans, before and after the rebuild.
	late := randomSpans(r, 3000, 40, now.Add(-24*time.Hour), 6*24*time.Hour)
	mustWrite(t, ts, late...)
	assertTotalsMatchFullCount(t, "after late spans", ts, now)
	if got := hourlyRollups(t, ts, totalsQueries(now)["all"]).TotalSpans; got != 3040 {
		t.Fatalf("spans=%d, want 3040", got)
	}
	buildAllTotals(t, ts)
	assertTotalsMatchFullCount(t, "after late spans and rebuild", ts, now)

	// A repeated span is skipped as a duplicate and changes nothing.
	if dupRes, err := ts.WriteSpans(ctx, []SpanRecord{late[0]}); err != nil || dupRes.Accepted != 0 || dupRes.Duplicates != 1 || dupRes.Rejected != 0 {
		t.Fatalf("repeated span WriteSpans = %+v, err=%v; want Accepted=0 Duplicates=1 Rejected=0 err=nil", dupRes, err)
	}
	assertTotalsMatchFullCount(t, "after a repeated span", ts, now)
	buildAllTotals(t, ts)
	assertTotalsMatchFullCount(t, "after a repeated span and rebuild", ts, now)

	// Prune strips spans older than 3 days and deletes those older than 8.
	res, err := ts.Prune(ctx, now)
	if err != nil || res.DeletedSpans == 0 || res.StrippedPayloads == 0 {
		t.Fatalf("Prune = %+v, %v", res, err)
	}
	assertTotalsMatchFullCount(t, "after prune", ts, now)
	buildAllTotals(t, ts)
	assertTotalsMatchFullCount(t, "after prune and rebuild", ts, now)

	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	if !keepsBlocks { // as after a crash
		if err := os.Remove(filepath.Join(dir, cleanCloseFile)); err != nil {
			t.Fatal(err)
		}
	}
	ts = openTotalsStore(t, dir, opts)
	assertTotalsMatchFullCount(t, "after reopen", ts, now)
	if !keepsBlocks {
		forEachTotalsBlock(t, ts, func(m totalsMarkerDoc, _ []byte) { t.Fatalf("hour %d still has a block", m.Hour) })
		buildAllTotals(t, ts)
		assertTotalsMatchFullCount(t, "after reopen and rebuild", ts, now)
	}
	if reads := hourlyRollups(t, ts, totalsQueries(now)["all"]).DocFetches; reads > 200 {
		t.Fatalf("read %d spans after reopen, want few", reads)
	}
	assertNoErrorText(t, ts, "zebrafish")
	assertBlocksEqualSpans(t, ts)
}

// forEachTotalsBlock visits the stored bytes of every block.
func forEachTotalsBlock(t testing.TB, ts *TraceStore, fn func(m totalsMarkerDoc, data []byte)) {
	t.Helper()
	err := doccodec.ForEachJSON(ts.totals.col.Load(), 64, func(id, doc []byte) error {
		if id[0] != 'h' {
			return nil
		}
		m, data, err := decodeTotalsDoc(doc)
		if err != nil {
			return err
		}
		raw, err := base64.StdEncoding.DecodeString(string(data))
		if err == nil {
			fn(m, raw)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertNoErrorText(t *testing.T, ts *TraceStore, word string) {
	t.Helper()
	forEachTotalsBlock(t, ts, func(_ totalsMarkerDoc, data []byte) {
		if bytes.Contains(data, []byte(word)) {
			t.Fatalf("a block holds error text")
		}
	})
}

// assertBlocksEqualSpans counts the spans of every stored block again.
func assertBlocksEqualSpans(t testing.TB, ts *TraceStore) (blocks int) {
	t.Helper()
	forEachTotalsBlock(t, ts, func(m totalsMarkerDoc, data []byte) {
		blocks++
		b, err := ts.countSpans(context.Background(), m.Hour*hourNs, m.Until)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b.encode(), data) {
			t.Fatalf("the block of hour %d differs from its spans", m.Hour)
		}
	})
	return blocks
}

func hasTotalsBlock(t testing.TB, ts *TraceStore, startNs int64) bool {
	t.Helper()
	_, found, err := ts.readTotalsMarker(context.Background(), startNs/hourNs)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestTotals_WriteDuringBuildDiscardsIt(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	old := randomSpan(rand.New(rand.NewPCG(1, 1)), 0, now.Add(-5*time.Hour), time.Minute)
	mustWrite(t, ts, old)
	hour := old.StartNs / hourNs
	ts.totals.afterRead = func(h int64) {
		if h == hour {
			ts.totals.afterRead = nil
			late := old
			late.SpanID = "late"
			mustWrite(t, ts, late)
		}
	}
	if err := ts.buildTotals(context.Background(), hour, now); err != nil {
		t.Fatal(err)
	}
	if hasTotalsBlock(t, ts, old.StartNs) {
		t.Fatal("the block was stored although a span arrived meanwhile")
	}
	buildAllTotals(t, ts)
	if !hasTotalsBlock(t, ts, old.StartNs) {
		t.Fatal("the hour was not built again")
	}
	q := RollupQuery{SinceNs: hour * hourNs, UntilNs: now.UnixNano()}
	if got := hourlyRollups(t, ts, q); got.TotalSpans != 2 {
		t.Fatalf("spans=%d, want 2", got.TotalSpans)
	}
}

// An unreadable marker or block must only cost time: writes and queries of its
// hour work, and the next build replaces it.
func TestTotals_UnreadableDocuments(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	hour := now.UnixNano()/hourNs - 5
	until := (hour + 1) * hourNs
	block := func(data string) string {
		return fmt.Sprintf(`{"v":%d,"hour":%d,"until":%d,"spans":1,"data":%q}`, totalsBlockVersion, hour, until, data)
	}
	for name, tc := range map[string]struct {
		key     []byte
		doc     string
		inQuery bool // a query sees the damage, too
	}{
		"marker type":     {totalsMarkerKey(hour), `{"v":"x","hour":0,"until":0}`, false},
		"marker hour":     {totalsMarkerKey(hour), fmt.Sprintf(`{"v":%d,"hour":%d,"until":%d}`, totalsBlockVersion, hour-1, until-hourNs), false},
		"marker empty":    {totalsMarkerKey(hour), `{}`, false},
		"block base64":    {totalsBlockKey(hour), block("!!!"), true},
		"block structure": {totalsBlockKey(hour), block(base64.StdEncoding.EncodeToString([]byte{totalsBlockVersion, 9, 9, 9})), true},
		"block hour":      {totalsBlockKey(hour), strings.Replace(block(base64.StdEncoding.EncodeToString(newTotalsBuilder().encode())), fmt.Sprint(hour), fmt.Sprint(hour-1), 1), true},
	} {
		t.Run(name, func(t *testing.T) {
			var reports []string
			ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{RawPayloadTTL: 3 * time.Hour, NotifyError: func(err error) { reports = append(reports, err.Error()) }})
			r := rand.New(rand.NewPCG(9, 9))
			mustWrite(t, ts, randomSpans(r, 0, 200, now, 10*time.Hour)...)
			buildAllTotals(t, ts)
			damage := func() {
				t.Helper()
				if _, err := doccodec.UpdateBatchJSON(ts.totals.col.Load(), [][]byte{tc.key}, [][]byte{[]byte(tc.doc)}); err != nil {
					t.Fatal(err)
				}
				reports = nil
			}
			q := RollupQuery{SinceNs: (hour - 8) * hourNs, UntilNs: now.UnixNano()}
			check := func(label string) {
				t.Helper()
				want := fullCount(t, ts, q)
				assertSameTotals(t, label, hourlyRollups(t, ts, q), want)
				series, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{RollupQuery: q, Step: "hour"})
				if err != nil {
					t.Fatal(err)
				}
				if got, _ := addPoints(series); got.TotalSpans != want.TotalSpans || got.InputTokens != want.InputTokens {
					t.Fatalf("%s: series has %d spans, want %d", label, got.TotalSpans, want.TotalSpans)
				}
			}
			checkRebuilt := func(label string) {
				t.Helper()
				if len(reports) != 1 || !strings.Contains(reports[0], fmt.Sprint(hour)) {
					t.Fatalf("%s: reports = %q, want one for hour %d", label, reports, hour)
				}
				blocks := 0
				forEachTotalsBlock(t, ts, func(m totalsMarkerDoc, _ []byte) {
					if m.Hour == hour {
						blocks++
					}
				})
				marker, _, err := ts.readTotalsMarker(ctx, hour)
				if err != nil || marker.Until != until || blocks != 1 {
					t.Fatalf("%s: marker = %+v, %v, blocks = %d", label, marker, err, blocks)
				}
				assertBlocksEqualSpans(t, ts)
				check(label)
				if len(reports) != 1 {
					t.Fatalf("%s: reports = %q", label, reports)
				}
			}

			// A query, then a build.
			damage()
			check("damaged")
			check("damaged, second query")
			if tc.inQuery != (len(reports) == 1) {
				t.Fatalf("reports after the queries = %q", reports)
			}
			buildAllTotals(t, ts)
			checkRebuilt("after the build")

			// A write, before anything else has seen the damage.
			damage()
			late := randomSpan(r, 5000, time.Unix(0, until), time.Hour)
			mustWrite(t, ts, late)
			if _, found, err := ts.readTotalsMarker(ctx, hour); err != nil || found {
				t.Fatalf("marker after the write: found=%v err=%v", found, err)
			}
			if raw, err := ts.totals.col.Load().Get(totalsBlockKey(hour)); err != nil || raw != nil {
				t.Fatalf("the write left the block: %v", err)
			}
			check("after the write")
			buildAllTotals(t, ts)
			check("after the write and the build")

			// Prune, which first strips the hour and then deletes it.
			damage()
			if _, err := ts.Prune(ctx, now); err != nil {
				t.Fatal(err)
			}
			check("after prune")
			buildAllTotals(t, ts)
			checkRebuilt("after prune and the build")
			damage()
			if res, err := ts.Prune(ctx, time.Unix(0, until).Add(ts.opts.MetadataTTL)); err != nil || res.DeletedSpans == 0 {
				t.Fatalf("Prune = %+v, %v", res, err)
			}
			if hasTotalsBlock(t, ts, hour*hourNs) {
				t.Fatal("the marker of the deleted hour is still there")
			}
			check("after the delete")
		})
	}
}

func TestTotals_ACLScopes(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	groups := [][]string{{"a"}, {"A ", "b"}, {"b", "a", "a"}, nil, {"c"}, {"a\x00c"}}
	for i, g := range groups {
		mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: strconv.Itoa(i), ACLGroups: g, StartNs: now.Add(-3 * time.Hour).UnixNano()})
	}
	buildAllTotals(t, ts)
	for _, tc := range []struct {
		groups []string
		want   int
	}{{[]string{"a", "b"}, 3}, {[]string{"a"}, 3}, {[]string{"b"}, 2}, {[]string{"c"}, 1}, {[]string{"d"}, 0}, {[]string{"a\x00c"}, 1}, {nil, 6}} {
		got := hourlyRollups(t, ts, RollupQuery{Window: 24 * time.Hour, AlignHour: true, Scope: &SecurityContext{ACLGroups: tc.groups}})
		if got.TotalSpans != tc.want || got.DocFetches != 0 {
			t.Fatalf("groups %v: spans=%d reads=%d, want %d and 0", tc.groups, got.TotalSpans, got.DocFetches, tc.want)
		}
	}
}

func TestTotals_RedactedCallerGetsGroupsByType(t *testing.T) {
	now := time.Now()
	rollups := func(word string) TraceRollups {
		ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
		for i, sp := range secretSpans(word) {
			sp.StartNs = now.Add(-3*time.Hour - time.Duration(i)*time.Second).UnixNano()
			mustWrite(t, ts, sp)
		}
		buildAllTotals(t, ts)
		return hourlyRollups(t, ts, RollupQuery{Window: 24 * time.Hour, Scope: &SecurityContext{RedactPayloads: true}})
	}
	got := rollups("zebrafish")
	assertGroupedByTypeOnly(t, got, rollups("quokka"))
	for _, g := range got.TopErrors {
		if g.SampleMessage != "" || g.SampleTraceID == "" {
			t.Fatalf("group = %+v, want a trace and no message", g)
		}
	}
}

func TestTotals_ErrorGroupsAfterStrip(t *testing.T) {
	now := time.Now()
	var decrypts atomic.Int64
	for name, tc := range map[string]struct {
		opts      TraceStoreOptions
		keepsHour bool
	}{
		"plain":     {TraceStoreOptions{}, keepErrorGroup},
		"encrypted": {TraceStoreOptions{PayloadCipher: rollupCipher{xorQueryTestCipher{key: 0x5a}, &decrypts, nil}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			tc.opts.RawPayloadTTL = 2 * time.Hour
			ts := openTotalsStore(t, t.TempDir(), tc.opts)
			quiet := SpanRecord{TraceID: "q", SpanID: "q", InputText: "prompt", StartNs: now.Add(-10 * time.Hour).UnixNano()}
			mustWrite(t, ts, quiet)
			var errStart int64
			for i, sp := range secretSpans("zebrafish") {
				sp.StartNs = now.Add(-5*time.Hour).UnixNano()/hourNs*hourNs + int64(i)
				errStart = sp.StartNs
				mustWrite(t, ts, sp)
			}
			buildAllTotals(t, ts)
			q := RollupQuery{SinceNs: now.Add(-20 * time.Hour).UnixNano(), UntilNs: now.UnixNano()}
			before := hourlyRollups(t, ts, q)
			if before.TopErrors[0].SampleMessage == "" {
				t.Fatalf("no sample before the strip: %+v", before.TopErrors)
			}

			if res, err := ts.Prune(ctx, now); err != nil || res.StrippedPayloads != 4 {
				t.Fatalf("Prune = %+v, %v", res, err)
			}
			if !hasTotalsBlock(t, ts, quiet.StartNs) || hasTotalsBlock(t, ts, errStart) != tc.keepsHour {
				t.Fatalf("quiet hour kept=%v, error hour kept=%v, want true and %v", hasTotalsBlock(t, ts, quiet.StartNs), hasTotalsBlock(t, ts, errStart), tc.keepsHour)
			}
			assertBlocksEqualSpans(t, ts)
			after := hourlyRollups(t, ts, q)
			assertSameTotals(t, "after the strip", after, fullCount(t, ts, q))
			col, err := ts.ComputeRollups(ctx, RollupQuery{SinceNs: q.SinceNs, UntilNs: q.UntilNs, ForceColumnar: true})
			if err != nil {
				t.Fatal(err)
			}
			assertSameTotals(t, "column scan after the strip", col, after)
			if tc.keepsHour {
				for i := range before.TopErrors {
					before.TopErrors[i].SampleMessage = ""
				}
				if !reflect.DeepEqual(after.TopErrors, before.TopErrors) {
					t.Fatalf("groups changed:\n got %+v\nwant %+v", after.TopErrors, before.TopErrors)
				}
			}
			buildAllTotals(t, ts)
			assertSameTotals(t, "after the rebuild", hourlyRollups(t, ts, q), after)

			// The stored group can confirm a guessed message, so a redacted
			// caller must not see it.
			rec, found, err := ts.GetSpanScoped(ctx, "tr-00001", "sp-00001", &SecurityContext{RedactPayloads: true})
			if err != nil || !found || rec.ErrorGroup != "" {
				t.Fatalf("redacted span: group=%q found=%v err=%v", rec.ErrorGroup, found, err)
			}
			rec, _, err = ts.GetSpanScoped(ctx, "tr-00001", "sp-00001", nil)
			if err != nil || (rec.ErrorGroup != "") != tc.keepsHour {
				t.Fatalf("group=%q err=%v", rec.ErrorGroup, err)
			}
		})
	}
}

func TestTotals_LiveLimit(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	hourStart := now.UnixNano() / hourNs * hourNs
	for h := int64(0); h < 6; h++ {
		for i := int64(0); i < 10; i++ {
			mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: fmt.Sprintf("%d-%d", h, i), StartNs: hourStart - (h+1)*hourNs + i, InputTokens: 1})
		}
	}
	q := RollupQuery{SinceNs: hourStart - 10*hourNs, UntilNs: now.UnixNano(), MaxScanSpans: 25}
	got := hourlyRollups(t, ts, q)
	if got.Complete || !got.Truncated || got.TotalSpans != 20 || got.CoveredFrom != formatNs(hourStart-2*hourNs) {
		t.Fatalf("got %+v, want the 2 newest hours", got)
	}
	covered := q
	covered.SinceNs = hourStart - 2*hourNs
	want := fullCount(t, ts, covered)
	want.Complete, want.Truncated = false, true
	assertSameTotals(t, "covered period", got, want)

	series, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{RollupQuery: q, Step: "hour"})
	if err != nil || series.Complete || series.CoveredFrom != got.CoveredFrom || series.Series[0].Points[0].T != got.CoveredFrom {
		t.Fatalf("series = %+v, %v", series, err)
	}

	// A block needs no reads, so older hours are covered again.
	for _, h := range []int64{1, 2, 3} {
		if err := ts.buildTotals(ctx, hourStart/hourNs-h, now); err != nil {
			t.Fatal(err)
		}
	}
	if got := hourlyRollups(t, ts, q); got.TotalSpans != 50 {
		t.Fatalf("spans=%d, want 50", got.TotalSpans)
	}

	// The newest hour alone is over the limit: the newest spans are counted.
	newest := q
	newest.UntilNs = hourStart - 3*hourNs - 1
	newest.MaxScanSpans = 4
	res, err := ts.ComputeRollups(ctx, newest)
	if err != nil || res.ExecutionPath != ExecutionPathRowScan || res.TotalSpans != 4 || res.Complete || !res.Truncated ||
		res.CoveredFrom != formatNs(hourStart-4*hourNs+6) || res.CoveredTo != formatNs(newest.UntilNs) {
		t.Fatalf("got %+v, %v, want the 4 newest spans", res, err)
	}
}

// While blocks are missing, a filter with an index still finds all its spans.
func TestTotals_FilterFindsSparseSpansWithoutBlocks(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	for h := 0; h < 6; h++ {
		at := now.Add(-time.Duration(h) * time.Hour).UnixNano()
		for i := range 10 {
			mustWrite(t, ts, SpanRecord{TraceID: "busy", SpanID: fmt.Sprintf("%d-%d", h, i), Repo: "busy", StartNs: at - int64(i)})
		}
		mustWrite(t, ts, SpanRecord{TraceID: "rare", SpanID: fmt.Sprint("r", h), Repo: "rare", StartNs: at - 100})
	}
	mustWrite(t, ts, SpanRecord{TraceID: "rare", SpanID: "ahead", Repo: "rare", StartNs: now.Add(3 * time.Hour).UnixNano()})
	q := RollupQuery{AlignHour: true, MaxScanSpans: 25} // the last 24 hours
	from := formatNs(now.Add(-24*time.Hour).UnixNano() / hourNs * hourNs)
	for repo, want := range map[string]struct {
		spans    int
		complete bool
	}{"rare": {6, true}, "busy": {20, false}} {
		q.Repo = repo
		got, err := ts.ComputeRollups(context.Background(), q)
		if err != nil || got.TotalSpans > want.spans || got.Complete != want.complete || (want.complete && got.TotalSpans != want.spans) {
			t.Fatalf("%s: %d spans, complete=%v, %v; want %+v", repo, got.TotalSpans, got.Complete, err, want)
		}
		if want.complete && got.CoveredFrom != from {
			t.Fatalf("%s: covered from %s, want %s", repo, got.CoveredFrom, from)
		}
	}
}

func TestTotals_FutureSpanIsOutsideTheWindow(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: "now", StartNs: now.UnixNano()}, SpanRecord{TraceID: "t", SpanID: "ahead", StartNs: now.Add(3 * time.Hour).UnixNano()})
	got := hourlyRollups(t, ts, RollupQuery{})
	series, err := ts.ComputeTimeseries(context.Background(), TimeseriesQuery{Step: "hour"})
	if err != nil {
		t.Fatal(err)
	}
	if sum, _ := addPoints(series); got.TotalSpans != 1 || sum.TotalSpans != 1 {
		t.Fatalf("rollups %d and series %d spans, want 1", got.TotalSpans, sum.TotalSpans)
	}
}

func TestTotals_PresetWindowStartsOnFullHour(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: "s", StartNs: now.Add(-24*time.Hour).UnixNano() / hourNs * hourNs})
	got := hourlyRollups(t, ts, RollupQuery{Window: 24 * time.Hour, AlignHour: true})
	from, err := time.Parse(time.RFC3339, got.CoveredFrom)
	if err != nil || (from.UnixNano()%hourNs == 0) != alignPresetWindows || (got.TotalSpans == 1) != alignPresetWindows {
		t.Fatalf("covered_from=%q spans=%d err=%v", got.CoveredFrom, got.TotalSpans, err)
	}
}

func TestTotals_FillContinuesAfterRestart(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	ts := openTotalsStore(t, dir, TraceStoreOptions{})
	mustWrite(t, ts, randomSpans(rand.New(rand.NewPCG(2, 2)), 0, 300, now, 48*time.Hour)...)
	before, _, err := ts.missingTotals(context.Background(), now)
	if err != nil || len(before) < 40 {
		t.Fatalf("missing %d hours, %v", len(before), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	built := 0
	ts.totals.afterRead = func(int64) {
		if built++; built == 12 {
			cancel()
		}
	}
	if err := ts.buildDueTotals(ctx, time.Now, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}

	ts = openTotalsStore(t, dir, TraceStoreOptions{})
	after, _, err := ts.missingTotals(context.Background(), now)
	if err != nil || len(after) >= len(before) || len(after) < len(before)-12 || after[len(after)-1] != before[len(before)-1] {
		t.Fatalf("missing %d of %d hours after the restart, %v", len(after), len(before), err)
	}
	buildAllTotals(t, ts)
	if left, _, err := ts.missingTotals(context.Background(), now); err != nil || len(left) != 0 {
		t.Fatalf("still missing %v, %v", left, err)
	}
	if assertBlocksEqualSpans(t, ts) < len(before) {
		t.Fatal("fewer blocks than hours")
	}
}

func TestTotals_BuilderFollowsWritesAndStopsOnClose(t *testing.T) {
	now := time.Now()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{NotifyError: func(err error) { t.Errorf("builder: %v", err) }})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	r := rand.New(rand.NewPCG(3, 3))
	mustWrite(t, ts, randomSpans(r, 0, 2000, now, 20*24*time.Hour)...)
	if got, err := ts.ComputeRollups(context.Background(), RollupQuery{Window: time.Hour}); err != nil || got.ExecutionPath == ExecutionPathHourlyTotals {
		t.Fatalf("path=%q err=%v, want the scan before StartTotals", got.ExecutionPath, err)
	}
	ts.StartTotals()
	ts.StartTotals()
	late := randomSpan(r, 5000, now.Add(-4*time.Hour), time.Second)
	waitForBlock := func() {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !hasTotalsBlock(t, ts, late.StartNs); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the block was not built")
			}
		}
	}
	waitForBlock()
	mustWrite(t, ts, late)
	waitForBlock()

	start := time.Now()
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Close took %s", d)
	}
	ts.StartTotals() // does nothing after Close
	if _, err := ts.ComputeRollups(context.Background(), RollupQuery{Window: time.Hour}); err == nil {
		t.Fatal("a closed store answered")
	}
}

// Every answer must hold all spans written before the query, and none that was
// written after it.
func TestTotals_QueriesDuringWritesAndBuilds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	var before, after atomic.Int64 // spans whose write was done, and started
	builds := make(chan error, 1)
	writes := make(chan error, 1)
	go func() {
		var err error
		for err == nil && ctx.Err() == nil {
			err = ts.buildDueTotals(ctx, time.Now, false)
		}
		builds <- err
	}()
	go func() {
		r := rand.New(rand.NewPCG(8, 8))
		var err error
		for i := 0; i < 150 && err == nil; i++ {
			after.Add(8)
			_, err = ts.WriteSpans(ctx, randomSpans(r, i*8, 8, now, 12*time.Hour))
			before.Add(8)
		}
		writes <- err
	}()
	q := RollupQuery{SinceNs: now.Add(-24 * time.Hour).UnixNano(), UntilNs: now.UnixNano()}
	for done := false; !done; {
		select {
		case err := <-writes:
			if err != nil {
				t.Fatal(err)
			}
			done = true
		default:
		}
		low := before.Load()
		got := int64(hourlyRollups(t, ts, q).TotalSpans)
		if high := after.Load(); got < low || got > high {
			t.Fatalf("spans=%d, want %d to %d", got, low, high)
		}
	}
	cancel()
	if err := <-builds; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	assertBlocksEqualSpans(t, ts)
}

func TestTotals_EngineRLS(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{EnableEngineRLS: true})
	for i, tenant := range []string{"tenant-a", "tenant-a", "tenant-b"} {
		mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: strconv.Itoa(i), TenantID: tenant, StartNs: now.Add(-3 * time.Hour).UnixNano()})
	}
	buildAllTotals(t, ts)
	q := RollupQuery{Window: 24 * time.Hour}
	if got := hourlyRollups(t, ts, q); got.TotalSpans != 3 {
		t.Fatalf("spans=%d, want 3", got.TotalSpans)
	}
	q.Scope = &SecurityContext{TenantID: "tenant-a"}
	got, err := ts.ComputeRollups(ctx, q)
	if err != nil || got.ExecutionPath == ExecutionPathHourlyTotals || got.TotalSpans != 2 {
		t.Fatalf("got %+v, %v, want 2 spans from a scan", got, err)
	}
	principal := collections.WithPrincipal(ctx, collections.Principal{TenantID: "tenant-b"})
	got, err = ts.ComputeRollups(principal, RollupQuery{Window: 24 * time.Hour})
	if err != nil || got.ExecutionPath == ExecutionPathHourlyTotals || got.TotalSpans != 1 {
		t.Fatalf("got %+v, %v, want 1 span from a scan", got, err)
	}
	series, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{RollupQuery: q, Step: "hour"})
	if err != nil {
		t.Fatal(err)
	}
	if spans, _ := addPoints(series); spans.TotalSpans != 2 {
		t.Fatalf("series has %d spans, want 2", spans.TotalSpans)
	}
}

// A store without a durable log can lose the removal of a block in a crash. An
// older version never removes one. Neither may leave wrong totals.
func TestTotals_StaleBlockWithoutDurableLog(t *testing.T) {
	opts := TraceStoreOptions{DisableColumnar: true}
	dir, start := t.TempDir(), time.Now().Add(-30*time.Hour).UnixNano()
	ts := openTotalsStore(t, dir, opts)
	mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: "counted", StartNs: start})
	buildAllTotals(t, ts)
	if !hasTotalsBlock(t, ts, start) {
		t.Fatal("no block was built")
	}
	ts.totals.col.Store(nil) // the next write removes no block
	mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: "missed", StartNs: start})
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}

	ts = openTotalsStore(t, dir, opts)
	for _, state := range []string{"after reopen", "after the rebuild"} {
		if got := hourlyRollups(t, ts, RollupQuery{SinceNs: start - hourNs}); got.TotalSpans != 2 || !got.Complete {
			t.Fatalf("%s: %d spans, complete=%v, want 2 and true", state, got.TotalSpans, got.Complete)
		}
		buildAllTotals(t, ts)
	}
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

func TestTimeseries_AddsUpToRollups(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	r := rand.New(rand.NewPCG(4, 4))
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	spans := randomSpans(r, 0, 1500, now, 6*24*time.Hour)
	for i := range spans {
		if i%3 == 0 {
			spans[i].AgentID = fmt.Sprintf("agent-%d", i%60)
		}
	}
	mustWrite(t, ts, spans...)
	buildAllTotals(t, ts)
	base := RollupQuery{SinceNs: now.Add(-7 * 24 * time.Hour).UnixNano(), UntilNs: now.UnixNano()}
	for _, scope := range []*SecurityContext{nil, {ACLGroups: []string{"team-a"}}} {
		for _, step := range []string{"hour", "day"} {
			for _, groupBy := range []string{"", "client", "model", "repo", "agent"} {
				q := base
				q.Scope = scope
				label := step + " by " + groupBy
				series, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{RollupQuery: q, Step: step, GroupBy: groupBy})
				if err != nil {
					t.Fatal(err)
				}
				want := fullCount(t, ts, q)
				got, _ := addPoints(series)
				got.TopErrors, got.TotalTraces = want.TopErrors, want.TotalTraces // not in points
				got.P50LatencyMs, got.P95LatencyMs = want.P50LatencyMs, want.P95LatencyMs
				got.CoveredFrom, got.CoveredTo, got.Complete = series.CoveredFrom, series.CoveredTo, series.Complete
				assertSameTotals(t, label, got, want)
				if groupBy == "agent" && (len(series.Series) != maxSeries+1 || !series.Series[maxSeries].Other || series.Series[maxSeries].Key != "") {
					t.Fatalf("%s: %d series", label, len(series.Series))
				}
			}
		}
	}

	// Each point has the traces and percentiles of its own step and group.
	series, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{RollupQuery: base, Step: "day", GroupBy: "model"})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range series.Series {
		if s.Key == "" {
			continue // an empty filter means every model
		}
		for _, p := range s.Points {
			at, _ := time.Parse(time.RFC3339, p.T)
			q := RollupQuery{Model: s.Key, SinceNs: max(at.UnixNano(), base.SinceNs), UntilNs: min(at.Add(24*time.Hour).UnixNano()-1, base.UntilNs)}
			want := fullCount(t, ts, q)
			if p.Traces != want.TotalTraces || p.Spans != int64(want.TotalSpans) || p.CostEstimated != want.CostEstimated ||
				math.Abs(p.P95LatencyMs-want.P95LatencyMs) > 0.0101*want.P95LatencyMs {
				t.Fatalf("%s %s: got %+v, want %+v", s.Key, p.T, p, want)
			}
		}
	}

	for _, bad := range []TimeseriesQuery{
		{Step: "week"},
		{Step: "hour", GroupBy: "session"},
		{Step: "hour", RollupQuery: RollupQuery{SessionID: "s"}},
		{Step: "hour", RollupQuery: RollupQuery{Window: 30 * 24 * time.Hour}},
		{Step: "day", RollupQuery: RollupQuery{SinceNs: 1}},
	} {
		if _, err := ts.ComputeTimeseries(ctx, bad); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("%+v: err = %v", bad, err)
		}
	}
	empty, err := ts.ComputeTimeseries(ctx, TimeseriesQuery{Step: "hour", RollupQuery: RollupQuery{SinceNs: base.SinceNs, UntilNs: base.SinceNs + 1}})
	if err != nil || len(empty.Series) != 1 || len(empty.Series[0].Points) != 1 || empty.Series[0].Points[0].Spans != 0 {
		t.Fatalf("empty window = %+v, %v", empty, err)
	}
}

func TestTimeseries_TopByCost(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	for g := range maxSeries + 3 {
		for i := range 3 {
			mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: fmt.Sprintf("%d-%d", g, i), Model: fmt.Sprintf("busy-%02d", g), StartNs: now.UnixNano() - int64(i), CostUSD: 0.01})
		}
	}
	mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: "one", Model: "expensive", StartNs: now.UnixNano(), CostUSD: 5})
	for topBy, wantFirst := range map[string]string{"": "busy-00", "spans": "busy-00", "cost": "expensive"} {
		res, err := ts.ComputeTimeseries(context.Background(), TimeseriesQuery{Step: "hour", GroupBy: "model", TopBy: topBy})
		if err != nil {
			t.Fatal(err)
		}
		if sum, _ := addPoints(res); len(res.Series) != maxSeries+1 || res.Series[0].Key != wantFirst || !res.Series[maxSeries].Other || math.Abs(sum.CostUSD-5.45) > 1e-9 {
			t.Fatalf("top_by=%q: first of %d series is %q, cost %v; want %q", topBy, len(res.Series), res.Series[0].Key, sum.CostUSD, wantFirst)
		}
	}
}

func TestTotalsBlock_LimitsErrorGroups(t *testing.T) {
	b := newTotalsBuilder()
	for i := 0; i < maxDistinctErrorGroups+5; i++ {
		b.add(&SpanRecord{Status: "error", ErrorMessage: letterWord(i), StartNs: int64(i)})
	}
	block, err := decodeTotalsBlock(b.encode(), 0, hourNs)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range block.errs {
		if e.group == 0 {
			if e.count != 5 || e.newestNs != 4 {
				t.Fatalf("other = %+v, want the 5 oldest", e.totalsErrorCount)
			}
			return
		}
	}
	t.Fatal("no group for the spans past the limit")
}

func TestLatencyHistogram_WithinOnePercent(t *testing.T) {
	for ms := int64(1); ms < int64(30*24*time.Hour/time.Millisecond); ms += 1 + ms/300 {
		got := histogramValue(histogramBucket(ms))
		if math.Abs(got-float64(ms)) > (0.01+1e-9)*float64(ms) {
			t.Fatalf("%d ms is reported as %v", ms, got)
		}
	}
}

func FuzzDecodeTotalsBlock(f *testing.F) {
	b := newTotalsBuilder()
	for _, sp := range randomSpans(rand.New(rand.NewPCG(5, 5)), 0, 30, time.Unix(0, 1000*hourNs-1), time.Hour) {
		b.add(&sp)
	}
	f.Add(b.encode())
	f.Add(newTotalsBuilder().encode())
	f.Fuzz(func(t *testing.T, raw []byte) {
		block, err := decodeTotalsBlock(raw, 999*hourNs, 1000*hourNs)
		if err != nil {
			return
		}
		histogram := make(latencyHistogram, histogramBuckets)
		for i := range block.rows {
			histogram.add(block.rows[i].histogram)
			distinctTraces([][]byte{block.rows[i].traces})
		}
	})
}

const totalsKillDirEnv = "TREEDB_TOTALS_KILL_DIR"

// TestTotals_KillChild writes, builds and prunes until its parent kills it.
func TestTotals_KillChild(t *testing.T) {
	dir := os.Getenv(totalsKillDirEnv)
	if dir == "" {
		t.Skip("only runs as a child of TestTotals_SurvivesKill")
	}
	ctx := context.Background()
	now := time.Now()
	opts := totalsTestOptions
	opts.AutoFlushBytes = 1 << 20
	ts := openTotalsStore(t, dir, opts)
	go func() {
		for {
			_ = ts.buildDueTotals(ctx, time.Now, false)
		}
	}()
	go func() {
		// Each step strips and deletes one more hour of the last 60.
		for hours := time.Duration(60); ; hours-- {
			_, _ = ts.Prune(ctx, now.Add(totalsTestOptions.MetadataTTL-hours*time.Hour))
			time.Sleep(50 * time.Millisecond)
		}
	}()
	r := rand.New(rand.NewPCG(uint64(os.Getpid()), 6))
	for i := 0; ; i += 8 {
		hour := now.Add(-time.Duration(r.IntN(60)) * time.Hour)
		if _, err := ts.WriteSpans(ctx, randomSpans(r, i, 8, hour, time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
}

// Set TREEDB_TOTALS_KILL_ROUNDS for more rounds.
func TestTotals_SurvivesKill(t *testing.T) {
	rounds := 3
	if n, err := strconv.Atoi(os.Getenv("TREEDB_TOTALS_KILL_ROUNDS")); err == nil {
		rounds = n
	}
	blocks := 0
	for round := 0; round < rounds; round++ {
		dir := filepath.Join(t.TempDir(), "db")
		cmd := exec.Command(os.Args[0], "-test.run=^TestTotals_KillChild$")
		cmd.Env = append(os.Environ(), totalsKillDirEnv+"="+dir)
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(500+rand.IntN(2000)) * time.Millisecond)
		_ = cmd.Process.Kill()
		if err := cmd.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("the child ended by itself: %v\n%s", err, out.String())
		}
		ts := openTotalsStore(t, dir, totalsTestOptions)
		blocks += assertBlocksEqualSpans(t, ts)
		if err := ts.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if blocks == 0 {
		t.Fatal("no round had a block")
	}
	t.Logf("%d rounds, %d blocks equal their spans", rounds, blocks)
}

// makeTotalsStuck leaves buffered writes in trace_totals whose base is no longer
// the stored one, as storage maintenance can. Storage then refuses every flush.
func makeTotalsStuck(t *testing.T, ts *TraceStore, now time.Time) {
	t.Helper()
	insert := func(col *collections.Collection, key string) error {
		_, err := doccodec.InsertBatchJSON(col, [][]byte{[]byte(key)}, [][]byte{[]byte(`{"v":1}`)})
		return err
	}
	if err := insert(ts.totals.col.Load(), "x:buffered"); err != nil {
		t.Fatal(err)
	}
	other, err := collections.NewCollectionManager(ts.backend).OpenCollection(ColTotals)
	if err != nil {
		t.Fatal(err)
	}
	if err := insert(other, "x:other"); err != nil {
		t.Fatal(err)
	}
	if err := other.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ts.manager.FlushAll(); !errors.Is(err, collections.ErrConcurrentMutation) || !strings.Contains(err.Error(), ColTotals) {
		t.Fatalf("FlushAll = %v, want a conflict in %s", err, ColTotals)
	}
}

func TestTotals_StuckCollectionDoesNotStopWrites(t *testing.T) {
	ctx := context.Background()
	opts := totalsTestOptions
	opts.DisableColumnar = true // the profile without a durable log
	var mu sync.Mutex
	var notes []string
	opts.NotifyError = func(err error) {
		mu.Lock()
		defer mu.Unlock()
		notes = append(notes, err.Error())
	}
	now := time.Now()
	r := rand.New(rand.NewPCG(8, 8))

	for _, tc := range []struct {
		name string
		heal func(t *testing.T, ts *TraceStore)
	}{
		{"write", func(t *testing.T, ts *TraceStore) {
			mustWrite(t, ts, randomSpan(r, 9000, now.Add(-3*time.Hour), time.Second))
		}},
		{"builder", func(t *testing.T, ts *TraceStore) { buildAllTotals(t, ts) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := openTotalsStore(t, t.TempDir(), opts)
			mustWrite(t, ts, randomSpans(r, 0, 1500, now, 6*24*time.Hour)...)
			buildAllTotals(t, ts)
			makeTotalsStuck(t, ts, now)

			tc.heal(t, ts)
			if err := ts.SyncDurable(); err != nil {
				t.Fatalf("SyncDurable after the repair: %v", err)
			}
			buildAllTotals(t, ts)
			if assertBlocksEqualSpans(t, ts) == 0 {
				t.Fatal("no block was built again")
			}
			assertTotalsMatchFullCount(t, "after the repair", ts, now)
			if _, err := ts.ListTraces(ctx, ListTracesQuery{Limit: 5}); err != nil {
				t.Fatal(err)
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) != 2 || !strings.Contains(notes[0], "built again") {
		t.Fatalf("reported errors = %q, want one for each repair", notes)
	}
}

func TestTotals_AutoFlushRepairsStuckTotalsWithoutOverlappingMarker(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	r := rand.New(rand.NewPCG(13, 13))

	t.Run("no log repairs on auto-flush and SyncDurable", func(t *testing.T) {
		var mu sync.Mutex
		var notes []string
		opts := totalsTestOptions
		opts.DisableColumnar = true
		opts.AutoFlushBytes = 1
		opts.NotifyError = func(err error) {
			mu.Lock()
			defer mu.Unlock()
			notes = append(notes, err.Error())
		}
		ts := openTotalsStore(t, t.TempDir(), opts)
		mustWrite(t, ts, randomSpans(r, 0, 200, now, 6*24*time.Hour)...)
		buildAllTotals(t, ts)

		// Pick an hour with no totals marker (older than MetadataTTL) so removeTotals
		// has no IDs to delete and skips flushTotals.
		sp := randomSpan(r, 9001, now.Add(-10*24*time.Hour), time.Second)
		if hasTotalsBlock(t, ts, sp.StartNs) {
			t.Fatalf("expected no marker for hour %d", sp.StartNs/hourNs)
		}

		makeTotalsStuck(t, ts, now)
		res, err := ts.WriteSpans(ctx, []SpanRecord{sp})
		if err != nil || res.Accepted != 1 {
			t.Fatalf("WriteSpans = %+v, %v; want accepted=1 and nil err", res, err)
		}
		if err := ts.SyncDurable(); err != nil {
			t.Fatalf("SyncDurable after auto-flush repair: %v", err)
		}
		buildAllTotals(t, ts)
		if assertBlocksEqualSpans(t, ts) == 0 {
			t.Fatal("no block was built again")
		}
		assertTotalsMatchFullCount(t, "after auto-flush repair", ts, now)

		// Direct SyncDurable on a stuck collection without any overlapping write also repairs.
		makeTotalsStuck(t, ts, now)
		if err := ts.SyncDurable(); err != nil {
			t.Fatalf("SyncDurable repair: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(notes) != 2 || !strings.Contains(notes[0], "built again") || !strings.Contains(notes[1], "built again") {
			t.Fatalf("reported errors = %q, want one for each repair", notes)
		}
	})

	t.Run("durable log preserves conflict error", func(t *testing.T) {
		var notes []string
		opts := totalsTestOptions
		opts.NotifyError = func(err error) { notes = append(notes, err.Error()) }
		ts := openTotalsStore(t, t.TempDir(), opts)
		mustWrite(t, ts, randomSpans(r, 0, 100, now, 6*24*time.Hour)...)
		buildAllTotals(t, ts)

		sp := randomSpan(r, 9002, now.Add(-10*24*time.Hour), time.Second)
		if hasTotalsBlock(t, ts, sp.StartNs) {
			t.Fatalf("expected no marker for hour %d", sp.StartNs/hourNs)
		}

		conflict := fmt.Errorf("flush %s: %w", ColTotals, collections.ErrConcurrentMutation)
		ts.opts.AutoFlushBytes = 1
		ts.syncDurableHook = func() error { return conflict }
		res, err := ts.WriteSpans(ctx, []SpanRecord{sp})
		if res.Accepted != 1 || !errors.Is(err, collections.ErrConcurrentMutation) || !strings.Contains(err.Error(), ColTotals) {
			t.Fatalf("WriteSpans = %+v, %v; want accepted=1 and %s conflict", res, err, ColTotals)
		}
		if err := ts.SyncDurable(); !errors.Is(err, collections.ErrConcurrentMutation) || !strings.Contains(err.Error(), ColTotals) {
			t.Fatalf("SyncDurable = %v, want %s conflict", err, ColTotals)
		}
		if len(notes) != 0 {
			t.Fatalf("reported errors = %q, want none on durable-log store", notes)
		}
	})
}

func TestTotals_BuildDueTotalsBoundsRefillRestarts(t *testing.T) {
	ctx := context.Background()
	fixedNow := time.Now().Truncate(time.Hour).Add(30 * time.Minute)
	current := settledTotals(fixedNow) / hourNs
	opts := totalsTestOptions
	opts.DisableColumnar = true
	ts := openTotalsStore(t, t.TempDir(), opts)

	const numHours = 8
	for h := 0; h < numHours; h++ {
		at := fixedNow.Add(-time.Duration(h+2) * time.Hour).UnixNano()
		mustWrite(t, ts, SpanRecord{TraceID: "t", SpanID: fmt.Sprintf("s-%d", h), StartNs: at})
	}
	// Finish current and current-1 so afterRead only fires on the missing older hours.
	for _, hour := range []int64{current, current - 1} {
		if err := ts.buildTotals(ctx, hour, fixedNow); err != nil {
			t.Fatalf("buildTotals(%d): %v", hour, err)
		}
	}
	missingBefore, _, err := ts.missingTotals(ctx, fixedNow)
	if err != nil || len(missingBefore) != numHours {
		t.Fatalf("missingBefore = %v (%d), err = %v; want %d", missingBefore, len(missingBefore), err, numHours)
	}

	var calls int
	ts.totals.afterRead = func(int64) {
		calls++
		ts.totals.refill.Store(true)
	}
	err = ts.buildDueTotals(ctx, func() time.Time { return fixedNow }, false)
	if !errors.Is(err, errTotalsRefillLimit) {
		t.Fatalf("buildDueTotals err = %v, want %v", err, errTotalsRefillLimit)
	}
	if wantCalls := maxTotalsRefillsPerPass + 1; calls != wantCalls {
		t.Fatalf("afterRead calls = %d, want %d", calls, wantCalls)
	}
	if !ts.totals.refill.Load() {
		t.Fatal("expected refill to stay pending when buildDueTotals yields")
	}

	ts.totals.afterRead = nil
	if err := ts.buildDueTotals(ctx, func() time.Time { return fixedNow }, false); err != nil {
		t.Fatalf("follow-up buildDueTotals err = %v", err)
	}
	if ts.totals.refill.Load() {
		t.Fatal("expected refill to be cleared after follow-up build")
	}
	if left, _, err := ts.missingTotals(ctx, fixedNow); err != nil || len(left) != 0 {
		t.Fatalf("missing after follow-up = %v, err = %v; want none", left, err)
	}
	// Expect numHours blocks plus the pre-built current and current-1 hours.
	if blocks := assertBlocksEqualSpans(t, ts); blocks != numHours+2 {
		t.Fatalf("built %d blocks, want %d", blocks, numHours+2)
	}
}

// A block that cannot be removed must not be used after its spans changed.
func TestTotals_BlockThatCannotBeRemovedIsNotUsed(t *testing.T) {
	now := time.Now()
	opts := totalsTestOptions
	opts.DisableColumnar = true
	ts := openTotalsStore(t, t.TempDir(), opts)
	r := rand.New(rand.NewPCG(9, 9))
	mustWrite(t, ts, randomSpans(r, 0, 1500, now, 6*24*time.Hour)...)
	buildAllTotals(t, ts)

	fail := errors.New("storage says no")
	ts.totals.failWrite = func() error { return fail }
	for i := range 20 {
		mustWrite(t, ts, randomSpan(r, 9000+i, now.Add(-time.Duration(3+i)*time.Hour), time.Second))
	}
	assertTotalsMatchFullCount(t, "while no block can be removed", ts, now)
	ts.totals.failWrite = nil
	buildAllTotals(t, ts)
	assertBlocksEqualSpans(t, ts)
	assertTotalsMatchFullCount(t, "after storage works again", ts, now)
}

// Without a durable log, blocks survive a clean close only.
func TestTotals_KeptAfterCleanClose(t *testing.T) {
	now := time.Now()
	opts := totalsTestOptions
	opts.DisableColumnar = true
	change := func(t *testing.T, dir string) {
		t.Helper()
		name := filepath.Join(dir, "db", "index.db")
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, time.Time{}, info.ModTime().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		before func(ts *TraceStore)
		after  func(t *testing.T, dir string)
		kept   bool
	}{
		{name: "clean close", kept: true},
		{name: "the file is missing, as after a crash", after: func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, cleanCloseFile)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "another version changed the database", after: change},
		{name: "a block could not be removed", before: func(ts *TraceStore) {
			ts.totals.failWrite = func() error { return errors.New("storage says no") }
			mustWrite(t, ts, randomSpan(rand.New(rand.NewPCG(12, 12)), 9000, now.Add(-30*time.Hour), time.Second))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ts := openTotalsStore(t, dir, opts)
			mustWrite(t, ts, randomSpans(rand.New(rand.NewPCG(11, 11)), 0, 1500, now, 6*24*time.Hour)...)
			buildAllTotals(t, ts)
			if tc.before != nil {
				tc.before(ts)
			}
			if err := ts.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.after != nil {
				tc.after(t, dir)
			}

			ts = openTotalsStore(t, dir, opts)
			if _, err := os.Stat(filepath.Join(dir, cleanCloseFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the file must not outlive the open: %v", err)
			}
			if blocks := assertBlocksEqualSpans(t, ts); (blocks > 0) != tc.kept {
				t.Fatalf("%d blocks after the restart, want kept=%v", blocks, tc.kept)
			}
			assertTotalsMatchFullCount(t, "after the restart", ts, now)
			buildAllTotals(t, ts)
			assertBlocksEqualSpans(t, ts)
		})
	}
}
