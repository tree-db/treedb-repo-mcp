package traces

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

// plainIssue is an issue counted in the simplest way from a list of spans.
type plainIssue struct {
	count, first, last int64
	types              map[string]int64
	trend              map[string]int64
	names              [3]map[string]int64
}

// countIssues counts the errors in spans. The times come from every error that the
// scope lets through, the numbers only from those that match the whole query.
func countIssues(spans []SpanRecord, q IssueQuery, step int64) map[string]*plainIssue {
	issues := make(map[string]*plainIssue)
	redact := q.Scope != nil && q.Scope.RedactPayloads
	f := q.filter(time.Now())
	each := func(visit func(group string, sp *SpanRecord, matches bool)) {
		for i := range spans {
			sp := &spans[i]
			if !strings.EqualFold(sp.Status, "error") && sp.ErrorType == "" || !f.scope.allows(sp) {
				continue
			}
			_, g, _ := errorGroupOf(sp.ErrorType, sp.ErrorMessage, sp.PayloadEncAlg, sp.ErrorGroup, redact)
			visit(fingerprint(g), sp, f.matches(sp))
		}
	}
	each(func(group string, sp *SpanRecord, matches bool) {
		if !matches {
			return
		}
		is := issues[group]
		if is == nil {
			is = &plainIssue{first: math.MaxInt64, types: map[string]int64{}, trend: map[string]int64{}, names: [3]map[string]int64{{}, {}, {}}}
			issues[group] = is
		}
		errorType := strings.TrimSpace(sp.ErrorType)
		if errorType == "" {
			errorType = "error"
		}
		is.count++
		is.types[errorType]++
		is.trend[formatNs(sp.StartNs/step*step)]++
		for i, name := range []string{sp.AgentID, sp.Repo, sp.Client} {
			is.names[i][name]++
		}
	})
	each(func(group string, sp *SpanRecord, _ bool) {
		if is := issues[group]; is != nil {
			is.first, is.last = min(is.first, sp.StartNs), max(is.last, sp.StartNs)
		}
	})
	return issues
}

func assertIssuesEqual(t testing.TB, label string, got IssueList, want map[string]*plainIssue) {
	t.Helper()
	if got.Total != len(want) || len(got.Issues) != len(want) || got.Other != 0 || !got.Complete {
		t.Fatalf("%s: total=%d listed=%d other=%d complete=%v, want %d issues", label, got.Total, len(got.Issues), got.Other, got.Complete, len(want))
	}
	for _, is := range got.Issues {
		w := want[is.Fingerprint]
		if w == nil {
			t.Fatalf("%s: unexpected issue %+v", label, is)
		}
		trend := map[string]int64{}
		for i, n := range is.Trend {
			if n != 0 {
				trend[got.Steps[i]] = n
			}
		}
		if is.Count != w.count || !reflect.DeepEqual(trend, w.trend) || len(is.ErrorTypes) != len(w.types) || w.types[is.ErrorType] != slices.Max(slices.Collect(maps.Values(w.types))) {
			t.Fatalf("%s: got %+v, want %+v", label, is, w)
		}
		if is.FirstSeen != formatNs(w.first) || is.LastSeen != formatNs(w.last) {
			t.Fatalf("%s: %s seen %s to %s, want %s to %s", label, is.Fingerprint, is.FirstSeen, is.LastSeen, formatNs(w.first), formatNs(w.last))
		}
		for i, names := range []IssueNames{is.Agents, is.Repos, is.Clients} {
			total := len(w.names[i])
			if w.names[i][""] > 0 {
				total--
			}
			if names.Total != total || len(names.Top) != min(issueListNames, len(w.names[i])) {
				t.Fatalf("%s: names %+v, want %v", label, names, w.names[i])
			}
			for _, n := range names.Top {
				if w.names[i][n.Name] != n.Count {
					t.Fatalf("%s: names %+v, want %v", label, names, w.names[i])
				}
			}
		}
		if is.SampleTraceID == "" {
			t.Fatalf("%s: no sample in %+v", label, is)
		}
	}
}

func storedSpans(t testing.TB, ts *TraceStore) (spans []SpanRecord) {
	t.Helper()
	if _, _, err := ts.scanFilteredSpans(context.Background(), spanScanFilter{maxScanSpans: 1 << 30}, func(rec *SpanRecord) {
		sp := *rec
		sp.ACLGroups = slices.Clone(rec.ACLGroups)
		spans = append(spans, sp)
	}); err != nil {
		t.Fatal(err)
	}
	return spans
}

func listIssues(t testing.TB, ts *TraceStore, q IssueQuery) IssueList {
	t.Helper()
	q.Limit = MaxIssueLimit
	got, err := ts.ListIssues(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The queries end now, so that the times of an issue do not depend on who asks.
func assertIssuesMatchFullCount(t *testing.T, label string, ts *TraceStore, now time.Time, seen []SpanRecord, historyKnown bool) {
	t.Helper()
	stored := storedSpans(t, ts)
	for name, rq := range totalsQueries(now) {
		if rq.UntilNs < now.UnixNano() && name != "inside one hour" && name != "partial hours" {
			continue
		}
		q := IssueQuery{RollupQuery: rq, Step: "day"}
		if name == "inside one hour" {
			q.Step = "hour"
		}
		got := listIssues(t, ts, q)
		step := map[string]int64{"hour": hourNs, "day": 24 * hourNs}[got.Step]
		spans := stored
		// The queries with a scope read every span, so nothing older is left to know.
		limited, historyKnown := q.Scope != nil, historyKnown || q.Scope != nil
		if !limited {
			spans = append(slices.Clone(stored), seen...) // the records remember deleted spans
		}
		if !historyKnown { // only the period is known
			spans = slices.DeleteFunc(slices.Clone(spans), func(sp SpanRecord) bool { return sp.StartNs < rq.SinceNs || sp.StartNs > rq.UntilNs })
		}
		want := countIssues(stored, q, step)
		times := countIssues(spans, q, step)
		if limited && rq.UntilNs < now.UnixNano() {
			t.Fatalf("%s: limited queries must end now", name)
		}
		for g, w := range want {
			w.first, w.last = times[g].first, times[g].last
		}
		assertIssuesEqual(t, label+", "+name, got, want)
		if got.FirstSeenComplete != historyKnown {
			t.Fatalf("%s, %s: first_seen_complete=%v", label, name, got.FirstSeenComplete)
		}
		for _, is := range got.Issues {
			w := want[is.Fingerprint]
			state := IssueOpen
			if historyKnown && w.first >= q.SinceNs {
				state = IssueNew
			}
			if is.State != state || is.FirstSeenPartial == historyKnown {
				t.Fatalf("%s, %s: state=%s partial=%v, want %s", label, name, is.State, is.FirstSeenPartial, state)
			}
			detail, err := ts.GetIssue(context.Background(), q, mustFingerprint(t, is.Fingerprint))
			if err != nil || detail.Issue.Count != is.Count || !reflect.DeepEqual(detail.Issue.Trend, is.Trend) || detail.Issue.FirstSeen != is.FirstSeen ||
				detail.Issue.LastSeen != is.LastSeen || detail.Issue.State != is.State || len(detail.Samples) == 0 || detail.Samples[0].TraceID != is.SampleTraceID {
				t.Fatalf("%s, %s: detail %+v, %v, want %+v", label, name, detail, err, is)
			}
		}
	}
}

func mustFingerprint(t testing.TB, s string) uint64 {
	t.Helper()
	g, ok := ParseFingerprint(s)
	if !ok {
		t.Fatalf("bad fingerprint %q", s)
	}
	return g
}

// Stores with and without a write-ahead log keep the same records.
func withAndWithoutLog(t *testing.T, opts TraceStoreOptions, test func(*testing.T, TraceStoreOptions)) {
	for name, off := range map[string]bool{"log": false, "no log": true} {
		opts.DisableColumnar = off
		t.Run(name, func(t *testing.T) { test(t, opts) })
	}
}

func TestIssues_MatchFullCount(t *testing.T) {
	withAndWithoutLog(t, totalsTestOptions, testIssuesMatchFullCount)
}

func testIssuesMatchFullCount(t *testing.T, opts TraceStoreOptions) {
	r := rand.New(rand.NewPCG(761, 1))
	now := time.Now()
	dir := t.TempDir()
	ts := openTotalsStore(t, dir, opts)
	spans := randomSpans(r, 0, 3000, now, 7*24*time.Hour)
	mustWrite(t, ts, spans...)
	assertIssuesMatchFullCount(t, "without blocks", ts, now, nil, false)
	buildAllTotals(t, ts)
	assertIssuesMatchFullCount(t, "with blocks", ts, now, nil, true)

	late := randomSpans(r, 3000, 60, now.Add(-24*time.Hour), 6*24*time.Hour)
	mustWrite(t, ts, late...)
	buildAllTotals(t, ts)
	assertIssuesMatchFullCount(t, "after late spans", ts, now, nil, true)

	seen := storedSpans(t, ts)
	if res, err := ts.Prune(context.Background(), now.Add(3*24*time.Hour)); err != nil || res.DeletedSpans == 0 || res.StrippedPayloads == 0 {
		t.Fatalf("Prune = %+v, %v", res, err)
	}
	buildAllTotals(t, ts)
	assertIssuesMatchFullCount(t, "after prune", ts, now, seen, true)

	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	ts = openTotalsStore(t, dir, opts)
	if listIssues(t, ts, IssueQuery{RollupQuery: totalsQueries(now)["repo"]}).FirstSeenComplete {
		t.Fatal("the history is complete before the builder has checked it")
	}
	buildAllTotals(t, ts)
	assertIssuesMatchFullCount(t, "after reopen", ts, now, seen, true)
	assertIssuesCoverBlocks(t, ts)
}

// forEachIssue visits every stored record.
func forEachIssue(t testing.TB, ts *TraceStore, fn func(id string, rec issueRecord, raw string)) {
	t.Helper()
	if err := doccodec.ForEachJSON(ts.issues.col.Load(), 64, func(id, doc []byte) error {
		var rec issueRecord
		err := json.Unmarshal(doc, &rec)
		if err == nil {
			fn(string(id), rec, string(doc))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// assertIssuesCoverBlocks checks that no block counts an error that its record
// does not know.
func assertIssuesCoverBlocks(t testing.TB, ts *TraceStore) (rows int) {
	t.Helper()
	recs := make(map[string]issueRecord)
	forEachIssue(t, ts, func(id string, rec issueRecord, _ string) { recs[id] = rec })
	forEachTotalsBlock(t, ts, func(m totalsMarkerDoc, data []byte) {
		b, err := decodeTotalsBlock(data, m.Hour*hourNs, m.Until)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range b.errs {
			rec, found := recs[fingerprint(e.group)]
			if e.group != 0 && (!found || rec.First > e.oldestNs || rec.Last < e.newestNs) {
				t.Fatalf("the record %+v (found=%v) does not cover %+v", rec, found, e.totalsErrorCount)
			}
			rows++
		}
	})
	return rows
}

func errorSpanAt(id string, at time.Time, message string) SpanRecord {
	return SpanRecord{TraceID: "trace-" + id, SpanID: "s", AgentID: "agent-1", Status: "error", ErrorType: "timeout", ErrorMessage: message, StartNs: at.UnixNano()}
}

func groupOfMessage(message string) uint64 {
	_, g, _ := errorGroupOf("timeout", message, "", "", false)
	return g
}

func TestIssues_States(t *testing.T) { withAndWithoutLog(t, TraceStoreOptions{}, testIssuesStates) }

func testIssuesStates(t *testing.T, opts TraceStoreOptions) {
	ctx := context.Background()
	now := time.Now()
	dir := t.TempDir()
	ts := openTotalsStore(t, dir, opts)
	n := 0
	see := func(message string, at time.Time) {
		t.Helper()
		n++
		mustWrite(t, ts, errorSpanAt(strconv.Itoa(n), at, message))
	}
	day := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour, AlignHour: true}}
	check := func(label string, want map[string]string) {
		t.Helper()
		check := func(label string) {
			t.Helper()
			got := listIssues(t, ts, day)
			states := map[string]int{IssueNew: 0, IssueOpen: 0, IssueResolved: 0, IssueReturned: 0}
			for message, state := range want {
				fp := fingerprint(groupOfMessage(message))
				i := slices.IndexFunc(got.Issues, func(is Issue) bool { return is.Fingerprint == fp })
				if i < 0 || got.Issues[i].State != state || (got.Issues[i].ResolvedAt != "") != (state == IssueResolved || state == IssueReturned) {
					t.Fatalf("%s: %q is not %s in %+v", label, message, state, got.Issues)
				}
				states[state]++
			}
			if !reflect.DeepEqual(got.Counts, states) || got.Total != len(want) {
				t.Fatalf("%s: counts=%v total=%d, want %v", label, got.Counts, got.Total, states)
			}
			for state, n := range map[string]int{IssueNew: states[IssueNew], IssueOpen: states[IssueOpen], IssueResolved: states[IssueResolved],
				IssueReturned: states[IssueReturned], issueUnresolved: len(want) - states[IssueResolved]} {
				q := day
				q.State = state
				if l := listIssues(t, ts, q); l.Total != n || len(l.Issues) != n || !reflect.DeepEqual(l.Counts, states) {
					t.Fatalf("%s: state=%s lists %d of %d, want %d", label, state, len(l.Issues), l.Total, n)
				}
			}
		}
		check(label + ", before the build")
		buildAllTotals(t, ts)
		check(label + ", after the build")
	}
	set := func(message string, resolved bool) {
		t.Helper()
		if err := ts.SetIssueResolved(ctx, day.RollupQuery, groupOfMessage(message), resolved); err != nil {
			t.Fatal(err)
		}
	}

	see("old", now.Add(-72*time.Hour))
	buildAllTotals(t, ts)
	see("old", now.Add(-5*time.Hour))
	see("fresh", now.Add(-4*time.Hour))
	see("fresh", now.Add(-3*time.Hour))
	check("first", map[string]string{"old": IssueOpen, "fresh": IssueNew})

	// An issue that the builder has not seen yet can be resolved, too.
	see("live", now.Add(-time.Second))
	set("live", true)
	set("old", true)
	check("resolved", map[string]string{"old": IssueResolved, "live": IssueResolved, "fresh": IssueNew})

	// Late, but from before the time it was resolved.
	see("old", now.Add(-2*time.Hour))
	see("old", now.Add(-90*time.Hour))
	check("late", map[string]string{"old": IssueResolved, "live": IssueResolved, "fresh": IssueNew})
	if d, err := ts.GetIssue(ctx, day, groupOfMessage("old")); err != nil || d.Issue.FirstSeen != formatNs(now.Add(-90*time.Hour).UnixNano()) || d.Issue.Count != 2 {
		t.Fatalf("detail = %+v, %v", d, err)
	}

	see("old", time.Now())
	check("returned", map[string]string{"old": IssueReturned, "live": IssueResolved, "fresh": IssueNew})
	set("old", true)
	check("resolved again", map[string]string{"old": IssueResolved, "live": IssueResolved, "fresh": IssueNew})
	set("old", false)
	set("live", false)
	set("fresh", false)
	check("reopened", map[string]string{"old": IssueOpen, "live": IssueNew, "fresh": IssueNew})

	set("fresh", true)
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	ts = openTotalsStore(t, dir, opts)
	buildAllTotals(t, ts)
	check("after reopen", map[string]string{"old": IssueOpen, "live": IssueNew, "fresh": IssueResolved})

	if err := ts.SetIssueResolved(ctx, day.RollupQuery, groupOfMessage("unknown"), true); !errors.Is(err, ErrIssueNotFound) {
		t.Fatalf("err = %v", err)
	}
	if _, err := ts.GetIssue(ctx, day, groupOfMessage("unknown")); !errors.Is(err, ErrIssueNotFound) {
		t.Fatalf("err = %v", err)
	}
	for _, bad := range []IssueQuery{{State: "gone"}, {Limit: -1}, {Limit: MaxIssueLimit + 1}, {Offset: -1}, {Step: "week"},
		{RollupQuery: RollupQuery{SinceNs: 1}}, {Step: "hour", RollupQuery: RollupQuery{Window: 30 * 24 * time.Hour}}} {
		if _, err := ts.ListIssues(ctx, bad); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("%+v: err = %v", bad, err)
		}
	}
	q := day
	q.Limit, q.Offset = 1, 1
	if l, err := ts.ListIssues(ctx, q); err != nil || l.Total != 3 || len(l.Issues) != 1 {
		t.Fatalf("page = %+v, %v", l, err)
	}
}

// A record goes when the last span of its group goes, and not before.
func TestIssues_Prune(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{RawPayloadTTL: 24 * time.Hour, MetadataTTL: 10 * 24 * time.Hour})
	day := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	mustWrite(t, ts,
		errorSpanAt("1", day(9), "gone"), errorSpanAt("2", day(8), "gone"),
		errorSpanAt("3", day(9), "resolved and gone"),
		errorSpanAt("4", day(9), "stays"), errorSpanAt("5", day(3), "stays"),
		errorSpanAt("6", day(9), "resolved and stays"), errorSpanAt("7", day(3), "resolved and stays"))
	buildAllTotals(t, ts)
	q := IssueQuery{RollupQuery: RollupQuery{SinceNs: day(12).UnixNano()}}
	for _, m := range []string{"resolved and gone", "resolved and stays"} {
		if err := ts.SetIssueResolved(ctx, q.RollupQuery, groupOfMessage(m), true); err != nil {
			t.Fatal(err)
		}
	}
	messages := func() (out []string) {
		names := map[string]string{}
		for _, m := range []string{"gone", "resolved and gone", "stays", "resolved and stays"} {
			names[fingerprint(groupOfMessage(m))] = m
		}
		forEachIssue(t, ts, func(id string, _ issueRecord, raw string) {
			if strings.Contains(raw, "gone") || strings.Contains(raw, "timeout") {
				t.Fatalf("a record holds error text: %s", raw)
			}
			out = append(out, names[id])
		})
		slices.Sort(out)
		return out
	}

	// Stripping the text changes no issue.
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got := messages(); len(got) != 4 {
		t.Fatalf("records = %q", got)
	}
	// Now all spans before day 5 are over their time.
	if res, err := ts.Prune(ctx, now.Add(5*24*time.Hour)); err != nil || res.DeletedSpans != 5 {
		t.Fatalf("Prune = %+v, %v", res, err)
	}
	if got := messages(); !slices.Equal(got, []string{"resolved and stays", "stays"}) {
		t.Fatalf("records = %q", got)
	}
	buildAllTotals(t, ts)
	if got := messages(); !slices.Equal(got, []string{"resolved and stays", "stays"}) {
		t.Fatalf("records after the build = %q", got)
	}
	// The oldest traces are gone, but the issue still knows its first time.
	list := listIssues(t, ts, q)
	if list.Total != 2 || list.Issues[0].Count != 1 || list.Issues[0].FirstSeen != formatNs(day(9).UnixNano()) || list.Issues[0].SampleTraceID == "" {
		t.Fatalf("list = %+v", list)
	}
	if err := ts.SetIssueResolved(ctx, q.RollupQuery, groupOfMessage("gone"), true); !errors.Is(err, ErrIssueNotFound) {
		t.Fatalf("resolve a deleted issue: %v", err)
	}

	// When the errors return, they are new.
	mustWrite(t, ts, errorSpanAt("8", now.Add(-time.Hour), "gone"), errorSpanAt("9", now.Add(-time.Hour), "resolved and gone"))
	buildAllTotals(t, ts)
	list = listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{SinceNs: day(1).UnixNano()}, State: IssueNew})
	if list.Total != 2 {
		t.Fatalf("list = %+v, want 2 new issues", list)
	}

	// Seen before the period only: the detail still answers.
	d, err := ts.GetIssue(ctx, IssueQuery{RollupQuery: RollupQuery{SinceNs: day(1).UnixNano()}}, groupOfMessage("stays"))
	if err != nil || d.Issue.Count != 0 || d.Issue.LastSeen != formatNs(day(3).UnixNano()) || len(d.Samples) != 0 || d.Issue.State != IssueOpen {
		t.Fatalf("detail = %+v, %v", d, err)
	}
}

// Prune may delete the spans of an hour while the builder holds their counts.
func TestIssues_BuildDuringPruneLeavesNoRecord(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	old := errorSpanAt("1", now.Add(-5*time.Hour), "gone")
	mustWrite(t, ts, old)
	ts.totals.afterRead = func(hour int64) {
		if hour != old.StartNs/hourNs {
			return
		}
		ts.totals.afterRead = nil
		if res, err := ts.Prune(ctx, now.Add(ts.opts.MetadataTTL-time.Hour)); err != nil || res.DeletedSpans != 1 {
			t.Errorf("Prune = %+v, %v", res, err)
		}
	}
	if err := ts.buildTotals(ctx, old.StartNs/hourNs, now); err != nil {
		t.Fatal(err)
	}
	buildAllTotals(t, ts)
	forEachIssue(t, ts, func(id string, rec issueRecord, _ string) { t.Fatalf("record %s %+v is left", id, rec) })
}

// The builder and Prune run at the same time. In the end every record has a span.
func TestIssues_BuildAndPruneTogether(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	var spans []SpanRecord
	for i := 0; i < 600; i++ {
		spans = append(spans, errorSpanAt(strconv.Itoa(i), now.Add(-time.Duration(i)*6*time.Minute), letterWord(i/3)))
	}
	mustWrite(t, ts, spans...)
	built := make(chan error, 1)
	go func() {
		var err error
		for err == nil && ctx.Err() == nil {
			err = ts.buildDueTotals(ctx, time.Now, false)
		}
		built <- err
	}()
	var cutoff int64
	for hours := 60; hours >= 10; hours -= 2 {
		cutoff = now.Add(-time.Duration(hours) * time.Hour).UnixNano()
		if _, err := ts.Prune(ctx, time.Unix(0, cutoff).Add(ts.opts.MetadataTTL)); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	if err := <-built; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	left := make(map[string]bool)
	for _, sp := range storedSpans(t, ts) {
		left[fingerprint(sp.errorGroup())] = true
	}
	records := 0
	forEachIssue(t, ts, func(id string, rec issueRecord, _ string) {
		records++
		if !left[id] {
			t.Fatalf("record %s was last seen %s and has no span", id, formatNs(rec.Last))
		}
	})
	if records == 0 || len(left) == 0 {
		t.Fatal("nothing is left to check")
	}
	buildAllTotals(t, ts)
	assertIssuesCoverBlocks(t, ts)
}

// Blocks of an older version have no records. To build them again adds these.
func TestIssues_OldBlocksAreBuiltAgain(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	sp := errorSpanAt("1", now.Add(-5*time.Hour), "old block")
	mustWrite(t, ts, sp)
	buildAllTotals(t, ts)
	hour := sp.StartNs / hourNs
	doc := []byte(fmt.Sprintf(`{"v":%d,"hour":%d,"until":%d}`, totalsBlockVersion-1, hour, (hour+1)*hourNs))
	if _, err := doccodec.UpdateBatchJSON(ts.totals.col.Load(), [][]byte{totalsMarkerKey(hour), totalsBlockKey(hour)}, [][]byte{doc, doc}); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.issues.col.Load().DeleteBatch([][]byte{[]byte(fingerprint(groupOfMessage("old block")))}); err != nil {
		t.Fatal(err)
	}
	q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}
	if l := listIssues(t, ts, q); l.Total != 1 || !l.Complete {
		t.Fatalf("list = %+v, want the issue from its span", l)
	}
	buildAllTotals(t, ts)
	if rows := assertIssuesCoverBlocks(t, ts); rows != 1 {
		t.Fatalf("rows = %d", rows)
	}
}

func TestIssues_DamagedRecord(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	reports := 0
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{NotifyError: func(error) { reports++ }})
	mustWrite(t, ts, errorSpanAt("1", now.Add(-5*time.Hour), "damaged"), errorSpanAt("2", now.Add(-5*time.Hour), "healthy"))
	buildAllTotals(t, ts)
	group := groupOfMessage("damaged")
	key := []byte(fingerprint(group))
	for _, doc := range []string{`{}`, `{"v":9,"first_seen":1,"last_seen":2,"resolved_at":0}`, `{"v":1,"first_seen":"x","last_seen":2}`, `{"v":1,"first_seen":3,"last_seen":2,"resolved_at":0}`} {
		if _, err := doccodec.UpdateBatchJSON(ts.issues.col.Load(), [][]byte{key}, [][]byte{[]byte(doc)}); err != nil {
			t.Fatal(err)
		}
		reports = 0
		mustWrite(t, ts, errorSpanAt(doc, now.Add(-4*time.Hour), "damaged"))
		buildAllTotals(t, ts)
		for range 20 { // in whatever order the groups come
			l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}})
			if l.Total != 2 || l.Issues[0].State != IssueOpen || !l.Issues[0].FirstSeenPartial || l.FirstSeenComplete || reports != 1 {
				t.Fatalf("%s: list = %+v, reports=%d", doc, l, reports)
			}
			if l.Issues[1].State != IssueNew || l.Issues[1].FirstSeenPartial {
				t.Fatalf("%s: the other error is %+v", doc, l.Issues[1])
			}
		}
		if err := ts.SetIssueResolved(ctx, RollupQuery{}, group, true); err == nil {
			t.Fatalf("%s: a damaged record was resolved", doc)
		}
	}
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, found, err := ts.readIssue(ctx, group); err != nil || found {
		t.Fatalf("after Prune: found=%v err=%v", found, err)
	}
}

func asJSON(t testing.TB, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestIssues_LimitedCallers(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	at := func(hours float64) time.Time { return now.Add(-time.Duration(hours * float64(time.Hour))) }
	for name, tc := range map[string]struct {
		opts  TraceStoreOptions
		scope SecurityContext
		mine  func(*SpanRecord)
	}{
		"tenant":     {scope: SecurityContext{TenantID: "tenant-mine"}, mine: func(sp *SpanRecord) { sp.TenantID = "tenant-mine" }},
		"groups":     {scope: SecurityContext{ACLGroups: []string{"Team-Mine"}}, mine: func(sp *SpanRecord) { sp.ACLGroups = []string{"team-mine", "x"} }},
		"repos":      {scope: SecurityContext{AllowedRepos: []string{"org/mine"}}, mine: func(sp *SpanRecord) { sp.Repo = "org/mine" }},
		"engine RLS": {opts: TraceStoreOptions{EnableEngineRLS: true}, scope: SecurityContext{TenantID: "tenant-mine"}, mine: func(sp *SpanRecord) { sp.TenantID = "tenant-mine" }},
	} {
		t.Run(name, func(t *testing.T) {
			ts := openTotalsStore(t, t.TempDir(), tc.opts)
			add := func(id string, at time.Time, message string, mine bool) SpanRecord {
				sp := errorSpanAt(id, at, message)
				sp.AgentID, sp.Client = "agent-hidden", "client-hidden"
				sp.TenantID, sp.Repo, sp.ACLGroups = "tenant-hidden", "org/hidden", []string{"team-hidden"}
				if mine {
					sp.AgentID, sp.Client, sp.Repo = "agent-mine", "client-mine", "org/mine"
					tc.mine(&sp)
				}
				mustWrite(t, ts, sp)
				return sp
			}
			hiddenSpans := []SpanRecord{
				add("hidden-first", at(90), "shared", false),
				add("hidden-middle", at(6), "shared", false),
				add("hidden-only", at(5), "not for everybody", false),
			}
			first := add("mine-first", at(8), "shared", true)
			second := add("mine-second", at(7), "shared", true)
			hiddenSpans = append(hiddenSpans, add("hidden-last", at(0.001), "shared", false))
			shared, hiddenGroup := groupOfMessage("shared"), groupOfMessage("not for everybody")

			q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour, AlignHour: true, Scope: &tc.scope}}
			engine := tc.opts.EnableEngineRLS
			assertLimited := func(label string) {
				t.Helper()
				list := listIssues(t, ts, q)
				detail, err := ts.GetIssue(ctx, q, shared)
				if err != nil || list.Total != 1 || list.CanResolve || detail.CanResolve {
					t.Fatalf("%s: list=%+v detail=%+v err=%v", label, list, detail, err)
				}
				for _, is := range []Issue{list.Issues[0], detail.Issue} {
					if is.Count != 2 || is.FirstSeen != formatNs(first.StartNs) || is.LastSeen != formatNs(second.StartNs) || is.Agents.Total != 1 || is.Clients.Total != 1 {
						t.Fatalf("%s: issue = %+v", label, is)
					}
				}
				if len(detail.Samples) != 2 {
					t.Fatalf("%s: samples = %+v", label, detail.Samples)
				}
				for _, body := range []string{asJSON(t, list), asJSON(t, detail)} {
					for _, secret := range []string{"hidden", fingerprint(hiddenGroup)} {
						if strings.Contains(body, secret) {
							t.Fatalf("%s: the answer has %q: %s", label, secret, body)
						}
					}
					for _, sp := range hiddenSpans {
						if strings.Contains(body, formatNs(sp.StartNs)) {
							t.Fatalf("%s: the answer has the time of %s: %s", label, sp.TraceID, body)
						}
					}
				}
				// An issue of others looks like one that does not exist.
				_, err = ts.GetIssue(ctx, q, hiddenGroup)
				_, noneErr := ts.GetIssue(ctx, q, groupOfMessage("no such error"))
				if !errors.Is(err, ErrIssueNotFound) || err.Error() != noneErr.Error() {
					t.Fatalf("%s: hidden issue: %v, no issue: %v", label, err, noneErr)
				}
				for _, g := range []uint64{shared, hiddenGroup, groupOfMessage("no such error")} {
					for _, resolved := range []bool{true, false} {
						if err := ts.SetIssueResolved(ctx, q.RollupQuery, g, resolved); !errors.Is(err, ErrIssueForbidden) {
							t.Fatalf("%s: SetIssueResolved = %v", label, err)
						}
					}
				}
			}
			assertLimited("before the build")
			buildAllTotals(t, ts)
			assertLimited("after the build")
			// Its own first error was in the period, whatever others have seen.
			state := IssueNew
			if engine {
				state = IssueOpen // blocks are not used, so older hours are not known
			}
			if l := listIssues(t, ts, q); l.Issues[0].State != state || l.FirstSeenComplete == engine {
				t.Fatalf("list = %+v, want %s", l, state)
			}

			// Resolved after its own errors, and seen again only by others.
			if err := ts.SetIssueResolved(ctx, RollupQuery{}, shared, true); err != nil {
				t.Fatal(err)
			}
			hiddenSpans = append(hiddenSpans, add("hidden-again", time.Now(), "shared", false))
			assertLimited("resolved")
			if l := listIssues(t, ts, q); l.Issues[0].State != IssueResolved {
				t.Fatalf("list = %+v, want resolved", l)
			}
			if l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}); l.Total != 2 || l.Issues[0].State != IssueReturned || !l.CanResolve {
				t.Fatalf("list of the owner = %+v", l)
			}

			// An own error from before the period makes it old.
			add("mine-old", at(80), "shared", true)
			if err := ts.SetIssueResolved(ctx, RollupQuery{}, shared, false); err != nil {
				t.Fatal(err)
			}
			buildAllTotals(t, ts)
			if l := listIssues(t, ts, q); l.Issues[0].State != IssueOpen || (!engine && l.Issues[0].FirstSeen != formatNs(at(80).UnixNano())) {
				t.Fatalf("list = %+v", l)
			}
		})
	}
}

// When an older hour has no block, a limited caller is told so.
func TestIssues_LimitedCallerWithMissingHour(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	mustWrite(t, ts, errorSpanAt("1", now.Add(-60*time.Hour), "x"), errorSpanAt("2", now.Add(-5*time.Hour), "x"))
	buildAllTotals(t, ts)
	q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour, Scope: &SecurityContext{RedactPayloads: true}}}
	if l := listIssues(t, ts, q); !l.FirstSeenComplete || l.Issues[0].State != IssueOpen {
		t.Fatalf("list = %+v", l)
	}
	hour := now.Add(-60*time.Hour).UnixNano() / hourNs
	if _, err := ts.totals.col.Load().DeleteBatch([][]byte{totalsMarkerKey(hour), totalsBlockKey(hour)}); err != nil {
		t.Fatal(err)
	}
	if l := listIssues(t, ts, q); l.FirstSeenComplete || !l.Issues[0].FirstSeenPartial || l.Issues[0].State != IssueOpen {
		t.Fatalf("list = %+v, want a partial history", l)
	}
}

func TestIssues_RedactedCaller(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Hour)
	answers := func(word string) string {
		ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
		for i, sp := range secretSpans(word) {
			sp.StartNs = now.Add(-3*time.Hour - time.Duration(i)*time.Second).UnixNano()
			mustWrite(t, ts, sp)
		}
		buildAllTotals(t, ts)
		all := IssueQuery{RollupQuery: RollupQuery{SinceNs: now.Add(-24 * time.Hour).UnixNano(), UntilNs: now.UnixNano()}}
		plain := listIssues(t, ts, all)
		if plain.GroupedBy != "message" || !strings.Contains(asJSON(t, plain), word) {
			t.Fatalf("the owner does not see the text: %+v", plain)
		}
		for _, is := range plain.Issues {
			if err := ts.SetIssueResolved(ctx, all.RollupQuery, mustFingerprint(t, is.Fingerprint), true); err != nil {
				t.Fatal(err)
			}
		}
		q := all
		q.Scope = &SecurityContext{RedactPayloads: true}
		list := listIssues(t, ts, q)
		if list.GroupedBy != "error_type" || list.CanResolve || list.Total == 0 {
			t.Fatalf("list = %+v", list)
		}
		out := asJSON(t, list)
		for _, is := range list.Issues {
			g := mustFingerprint(t, is.Fingerprint)
			if _, want, _ := errorGroupOf(is.ErrorType, "", "", "", true); g != want || is.SampleMessage != "" || is.State != IssueNew || is.ResolvedAt != "" {
				t.Fatalf("issue = %+v", is)
			}
			detail, err := ts.GetIssue(ctx, q, g)
			if err != nil {
				t.Fatal(err)
			}
			out += asJSON(t, detail)
			if err := ts.SetIssueResolved(ctx, q.RollupQuery, g, true); !errors.Is(err, ErrIssueForbidden) {
				t.Fatalf("SetIssueResolved = %v", err)
			}
		}
		// The group of a message must not even be confirmed.
		for _, is := range plain.Issues {
			if strings.Contains(out, is.Fingerprint) && is.SampleMessage != "" {
				t.Fatalf("the answer has the group of a message")
			}
			if _, err := ts.GetIssue(ctx, q, mustFingerprint(t, is.Fingerprint)); is.SampleMessage != "" && !errors.Is(err, ErrIssueNotFound) {
				t.Fatalf("group of a message: %v", err)
			}
		}
		if strings.Contains(out, word) {
			t.Fatalf("the answer has the text: %s", out)
		}
		return out
	}
	if a, b := answers("zebrafish"), answers("quokka"); a != b {
		t.Fatalf("the answers depend on the text:\n%s\n%s", a, b)
	}
}

func TestIssues_WithoutTotals(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	withAndWithoutLog(t, TraceStoreOptions{}, func(t *testing.T, opts TraceStoreOptions) {
		ts, err := OpenTraceStore(t.TempDir(), opts) // the builder is not started
		if err != nil {
			t.Fatal(err)
		}
		defer ts.Close()
		mustWrite(t, ts, errorSpanAt("1", now.Add(-5*time.Hour), "x"), errorSpanAt("2", now.Add(-3*time.Hour), "x"))
		q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}
		for _, scope := range []*SecurityContext{nil, {RedactPayloads: true}} {
			q.Scope = scope
			l := listIssues(t, ts, q)
			if l.Total != 1 || l.Issues[0].Count != 2 || l.Issues[0].State != IssueOpen || !l.Issues[0].FirstSeenPartial || l.FirstSeenComplete || l.CanResolve != (scope == nil) {
				t.Fatalf("list = %+v", l)
			}
		}
		if err := ts.SetIssueResolved(ctx, RollupQuery{}, groupOfMessage("x"), true); err != nil {
			t.Fatal(err)
		}
		if _, err := ts.Prune(ctx, now.Add(200*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	})
}

func TestIssues_FilterBySession(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	a, b := errorSpanAt("1", now.Add(-5*time.Hour), "x"), errorSpanAt("2", now.Add(-3*time.Hour), "x")
	a.SessionID, b.SessionID = "session-1", "session-2"
	mustWrite(t, ts, a, b)
	buildAllTotals(t, ts)
	l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour, SessionID: "session-1"}})
	if l.Total != 1 || l.Issues[0].Count != 1 || l.Issues[0].SampleTraceID != "trace-1" || l.Issues[0].LastSeen != formatNs(b.StartNs) {
		t.Fatalf("list = %+v", l)
	}
}

func TestIssues_GroupLimit(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	hour := now.UnixNano()/hourNs*hourNs - 5*hourNs
	var spans []SpanRecord
	for i := 0; i < maxDistinctErrorGroups+30; i++ {
		// The newest 1,000 are in one hour, and 30 more are an hour earlier.
		at := hour + int64(i)
		if i < 30 {
			at -= hourNs
		}
		spans = append(spans, errorSpanAt(strconv.Itoa(i), time.Unix(0, at), letterWord(i)))
	}
	mustWrite(t, ts, spans...)
	for _, label := range []string{"before the build", "after the build"} {
		l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}})
		if l.Total != maxDistinctErrorGroups || l.Other != 30 || len(l.Issues) != MaxIssueLimit {
			t.Fatalf("%s: total=%d other=%d listed=%d", label, l.Total, l.Other, len(l.Issues))
		}
		buildAllTotals(t, ts)
	}
}

func TestIssues_IncompletePeriod(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	hour := now.UnixNano() / hourNs * hourNs
	for h := int64(1); h <= 5; h++ {
		for i := int64(0); i < 10; i++ {
			mustWrite(t, ts, errorSpanAt(fmt.Sprintf("%d-%d", h, i), time.Unix(0, hour-h*hourNs+i), "x"))
		}
	}
	l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{SinceNs: hour - 8*hourNs, MaxScanSpans: 25}})
	if l.Complete || l.CoveredFrom != formatNs(hour-2*hourNs) || l.Issues[0].Count != 20 || l.Steps[0] != l.CoveredFrom || !l.Issues[0].FirstSeenPartial {
		t.Fatalf("list = %+v", l)
	}
	// The newest hour alone is over the limit.
	l = listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{SinceNs: hour - 8*hourNs, UntilNs: hour - hourNs + 100, MaxScanSpans: 5}})
	if l.Complete || l.Total != 0 || len(l.Steps) != 0 {
		t.Fatalf("list = %+v", l)
	}
}

// Queries, writes, builds, Prune and resolves at the same time end without a
// deadlock, also when the store is closed.
func TestIssues_Together(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	mustWrite(t, ts, errorSpanAt("0", now.Add(-5*time.Hour), "bad gateway"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	run := map[string]func(i int) error{
		"write": func(i int) error {
			_, err := ts.WriteSpans(ctx, randomSpans(rand.New(rand.NewPCG(uint64(i), 1)), i*10+10, 10, now, 30*time.Hour))
			return err
		},
		"build": func(int) error { return ts.buildDueTotals(ctx, time.Now, false) },
		"prune": func(int) error { _, err := ts.Prune(ctx, now); return err },
		"list": func(i int) error {
			_, err := ts.ListIssues(ctx, IssueQuery{RollupQuery: RollupQuery{Window: 48 * time.Hour, Scope: []*SecurityContext{nil, {TenantID: "tenant-a"}}[i%2]}})
			return err
		},
		"resolve": func(i int) error {
			return ts.SetIssueResolved(ctx, RollupQuery{}, groupOfMessage("bad gateway"), i%2 == 0)
		},
	}
	done := make(chan error, len(run))
	for name, fn := range run {
		go func() {
			var err error
			for i := 0; err == nil; i++ {
				err = fn(i)
			}
			if ctx.Err() == nil {
				err = fmt.Errorf("%s: %w", name, err)
			} else {
				err = nil
			}
			done <- err
		}()
	}
	for range run {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("deadlock")
		}
	}
	buildAllTotals(t, ts)
	assertIssuesCoverBlocks(t, ts)
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.ListIssues(context.Background(), IssueQuery{}); err == nil {
		t.Fatal("a closed store answered")
	}
	if err := ts.SetIssueResolved(context.Background(), RollupQuery{}, groupOfMessage("bad gateway"), true); err == nil {
		t.Fatal("a closed store was changed")
	}
}

func TestIssues_EnginePrincipalCannotResolve(t *testing.T) {
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{EnableEngineRLS: true})
	ctx := collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-b"})
	if err := ts.SetIssueResolved(ctx, RollupQuery{}, 1, true); !errors.Is(err, ErrIssueForbidden) {
		t.Fatalf("err = %v", err)
	}
}

const issuesKillDirEnv = "TREEDB_ISSUES_KILL_DIR"

// TestIssues_KillChild writes and builds until its parent kills it.
func TestIssues_KillChild(t *testing.T) {
	dir := os.Getenv(issuesKillDirEnv)
	if dir == "" {
		t.Skip("only runs as a child of TestIssues_SurviveKill")
	}
	ctx := context.Background()
	now := time.Now()
	ts := openTotalsStore(t, dir, TraceStoreOptions{AutoFlushBytes: 1 << 20})
	go func() {
		for {
			_ = ts.buildDueTotals(ctx, time.Now, false)
		}
	}()
	for i := 0; ; i++ {
		var spans []SpanRecord
		for j := 0; j < 8; j++ {
			spans = append(spans, errorSpanAt(fmt.Sprintf("%d-%d", i, j), now.Add(-time.Duration(rand.Int64N(int64(60*time.Hour)))), letterWord(rand.IntN(300))))
		}
		mustWrite(t, ts, spans...)
	}
}

// After a crash, every error in a block is in its record.
func TestIssues_SurviveKill(t *testing.T) {
	rounds := 3
	if n, err := strconv.Atoi(os.Getenv("TREEDB_TOTALS_KILL_ROUNDS")); err == nil {
		rounds = n
	}
	rows := 0
	for round := 0; round < rounds; round++ {
		dir := filepath.Join(t.TempDir(), "db")
		cmd := exec.Command(os.Args[0], "-test.run=^TestIssues_KillChild$")
		cmd.Env = append(os.Environ(), issuesKillDirEnv+"="+dir)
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
		ts := openTotalsStore(t, dir, TraceStoreOptions{})
		rows += assertIssuesCoverBlocks(t, ts)
		if err := ts.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if rows == 0 {
		t.Fatal("no round had a block with errors")
	}
	t.Logf("%d rounds, %d error rows have their record", rounds, rows)
}

// A store without a write-ahead log drops its blocks after a crash. Until they
// are built again, hours can be missing, which must not change an issue.
func TestIssues_RestartWithoutLog(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	opts := TraceStoreOptions{DisableColumnar: true}
	dir := t.TempDir()
	ts := openTotalsStore(t, dir, opts)
	first := map[string]time.Time{"resolved": now.Add(-70 * time.Hour), "old": now.Add(-60 * time.Hour), "fresh": now.Add(-4 * time.Hour)}
	for message, at := range first {
		mustWrite(t, ts, errorSpanAt(message, at, message), errorSpanAt(message+"-2", now.Add(-3*time.Hour), message))
	}
	buildAllTotals(t, ts)
	if err := ts.SetIssueResolved(ctx, RollupQuery{}, groupOfMessage("resolved"), true); err != nil {
		t.Fatal(err)
	}
	// As after a crash that lost the last write of a record.
	lost := issueRecord{V: issueRecordVersion, First: first["old"].UnixNano(), Last: first["old"].UnixNano()}
	if err := ts.putIssues(ctx, nil, map[uint64]issueRecord{groupOfMessage("old"): lost}); err != nil {
		t.Fatal(err)
	}
	records := func() map[string]issueRecord {
		out := make(map[string]issueRecord)
		forEachIssue(t, ts, func(id string, rec issueRecord, _ string) { out[id] = rec })
		return out
	}
	before := records()
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, cleanCloseFile)); err != nil { // as after a crash
		t.Fatal(err)
	}

	ts = openTotalsStore(t, dir, opts)
	forEachTotalsBlock(t, ts, func(m totalsMarkerDoc, _ []byte) { t.Fatalf("hour %d still has a block", m.Hour) })
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if after := records(); len(after) != 3 || !reflect.DeepEqual(before, after) {
		t.Fatalf("records = %+v, want %+v", after, before)
	}
	check := func(label string, q RollupQuery, complete, known bool, want map[string]string) {
		t.Helper()
		l := listIssues(t, ts, IssueQuery{RollupQuery: q})
		if l.Complete != complete || l.FirstSeenComplete != known || len(l.Issues) != len(want) {
			t.Fatalf("%s: list = %+v", label, l)
		}
		for message, state := range want {
			i := slices.IndexFunc(l.Issues, func(i Issue) bool { return i.Fingerprint == fingerprint(groupOfMessage(message)) })
			if i < 0 || l.Issues[i].State != state || l.Issues[i].FirstSeenPartial == known ||
				l.Issues[i].FirstSeen != formatNs(first[message].UnixNano()) || l.Issues[i].LastSeen != formatNs(now.Add(-3*time.Hour).UnixNano()) {
				t.Fatalf("%s: %q is not %s in %+v", label, message, state, l.Issues)
			}
		}
	}
	day := RollupQuery{Window: 24 * time.Hour}
	some := RollupQuery{Window: 4 * 24 * time.Hour, MaxScanSpans: 4}
	check("before the build", day, true, false, map[string]string{"resolved": IssueResolved, "old": IssueOpen, "fresh": IssueOpen})
	check("before the build, partial", some, false, false, map[string]string{"resolved": IssueResolved, "old": IssueOpen, "fresh": IssueOpen})
	buildAllTotals(t, ts)
	check("after the build", day, true, true, map[string]string{"resolved": IssueResolved, "old": IssueOpen, "fresh": IssueNew})
	assertIssuesCoverBlocks(t, ts)
}

// While blocks are missing, spans of other repos use up the limit of a query. The
// index of its filter still finds every match.
func TestIssues_FilterWhileBlocksAreMissing(t *testing.T) {
	now := time.Now()
	ts := openTotalsStore(t, t.TempDir(), TraceStoreOptions{})
	for i := 0; i < 40; i++ {
		sp := errorSpanAt(strconv.Itoa(i), now.Add(-time.Duration(i)*time.Hour), "x")
		sp.Repo = "org/busy"
		if i%10 == 9 {
			sp.Repo = "org/mine"
		}
		mustWrite(t, ts, sp)
	}
	q := RollupQuery{SinceNs: now.Add(-48 * time.Hour).UnixNano(), MaxScanSpans: 10}
	if l := listIssues(t, ts, IssueQuery{RollupQuery: q}); l.Complete {
		t.Fatalf("list = %+v", l)
	}
	q.Repo = "org/mine"
	for _, scope := range []*SecurityContext{nil, {AllowedRepos: []string{"org/mine", "org/busy"}}} {
		q.Scope = scope
		l := listIssues(t, ts, IssueQuery{RollupQuery: q})
		if !l.Complete || l.Total != 1 || l.Issues[0].Count != 4 || l.FirstSeenComplete || l.Issues[0].State != IssueOpen {
			t.Fatalf("list = %+v", l)
		}
	}
}

// Storage refuses buffered changes for good once maintenance has moved the stored
// collection, so changes to the derived collections must not stay buffered.
func TestIssues_ChangesDoNotStayBuffered(t *testing.T) {
	now := time.Now()
	opts := totalsTestOptions
	opts.DisableColumnar = true // the profile without a durable log
	ts := openTotalsStore(t, t.TempDir(), opts)
	mustWrite(t, ts, randomSpans(rand.New(rand.NewPCG(10, 10)), 0, 1500, now, 6*24*time.Hour)...)
	buildAllTotals(t, ts)
	rec := issueRecord{V: issueRecordVersion, First: now.UnixNano(), Last: now.UnixNano()}
	if err := ts.putIssues(context.Background(), map[uint64]issueRecord{groupOfMessage("new"): rec}, nil); err != nil {
		t.Fatal(err)
	}

	other := collections.NewCollectionManager(ts.backend)
	for _, name := range []string{ColTotals, ColIssues} {
		col, err := other.OpenCollection(name)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		if err := doccodec.ForEachJSON(col, 64, func(_, _ []byte) error { n++; return nil }); err != nil || n == 0 {
			t.Fatalf("%s holds %d documents, err %v", name, n, err)
		}
		if _, err := doccodec.InsertBatchJSON(col, [][]byte{[]byte("x:other")}, [][]byte{[]byte(`{"v":1}`)}); err != nil {
			t.Fatal(err)
		}
		if err := col.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	if err := ts.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable = %v, want no buffered changes", err)
	}
}
