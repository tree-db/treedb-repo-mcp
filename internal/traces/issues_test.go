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
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeebo/xxh3"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
)

var issueTestOptions = TraceStoreOptions{RawPayloadTTL: 3 * 24 * time.Hour, MetadataTTL: 8 * 24 * time.Hour}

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

func issueTestQueries(now time.Time) map[string]RollupQuery {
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

func assertIssuesMatchFullCount(t *testing.T, label string, ts *TraceStore, now time.Time) {
	t.Helper()
	stored := storedSpans(t, ts)
	for name, rq := range issueTestQueries(now) {
		if rq.UntilNs < now.UnixNano() && name != "inside one hour" && name != "partial hours" {
			continue
		}
		q := IssueQuery{RollupQuery: rq, Step: "day"}
		if name == "inside one hour" {
			q.Step = "hour"
		}
		got := listIssues(t, ts, q)
		step := map[string]int64{"hour": hourNs, "day": 24 * hourNs}[got.Step]
		want := countIssues(stored, q, step)
		assertIssuesEqual(t, label+", "+name, got, want)
		if !got.FirstSeenComplete {
			t.Fatalf("%s, %s: first_seen_complete=false, want true", label, name)
		}
		for _, is := range got.Issues {
			w := want[is.Fingerprint]
			state := IssueOpen
			if w.first >= q.SinceNs {
				state = IssueNew
			}
			if is.State != state || is.FirstSeenPartial {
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

// Stores with and without a write-ahead log (columnar vs row-scan fallback)
// produce identical live issue results and preserve user overrides.
func withAndWithoutLog(t *testing.T, opts TraceStoreOptions, test func(*testing.T, TraceStoreOptions)) {
	for name, off := range map[string]bool{"log": false, "no log": true} {
		opts.DisableColumnar = off
		t.Run(name, func(t *testing.T) { test(t, opts) })
	}
}

func openIssuesStore(t testing.TB, dir string, opts TraceStoreOptions) *TraceStore {
	t.Helper()
	ts, err := OpenTraceStore(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	return ts
}

func countIssueOverrideRows(t testing.TB, ts *TraceStore) int {
	t.Helper()
	n := 0
	forEachIssue(t, ts, func(string, issueRecord, string) { n++ })
	return n
}

// TestIssues_WriteSpansZeroIssueWrites verifies that ingesting plain and
// encrypted error spans performs zero writes to trace_issues, while explicit
// resolve/reopen writes only the mutated override record.
func TestIssues_WriteSpansZeroIssueWrites(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	t.Run("plain", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
		var spans []SpanRecord
		for i := range 200 {
			spans = append(spans, errorSpanAt(fmt.Sprintf("p-%d", i), now.Add(-time.Duration(i)*time.Minute), fmt.Sprintf("error kind %d", i%30)))
		}
		mustWrite(t, ts, spans...)
		if n := countIssueOverrideRows(t, ts); n != 0 {
			t.Fatalf("WriteSpans wrote %d rows to trace_issues, want 0", n)
		}

		// Resolving writes exactly 1 override record.
		grp := groupOfMessage("error kind 0")
		if err := ts.SetIssueResolved(ctx, RollupQuery{Window: 24 * time.Hour}, grp, true); err != nil {
			t.Fatalf("SetIssueResolved(resolve): %v", err)
		}
		if n := countIssueOverrideRows(t, ts); n != 1 {
			t.Fatalf("after resolve: %d rows in trace_issues, want 1", n)
		}
		rec, found, err := ts.readIssue(ctx, grp)
		if err != nil || !found || rec.Resolved <= 0 || rec.Reopened != 0 {
			t.Fatalf("resolved record = %+v, found=%v, err=%v", rec, found, err)
		}

		// Reopening updates that 1 override record with reopened_at > 0 and resolved_at == 0.
		if err := ts.SetIssueResolved(ctx, RollupQuery{Window: 24 * time.Hour}, grp, false); err != nil {
			t.Fatalf("SetIssueResolved(reopen): %v", err)
		}
		if n := countIssueOverrideRows(t, ts); n != 1 {
			t.Fatalf("after reopen: %d rows in trace_issues, want 1", n)
		}
		rec, found, err = ts.readIssue(ctx, grp)
		if err != nil || !found || rec.Resolved != 0 || rec.Reopened <= 0 {
			t.Fatalf("reopened record = %+v, found=%v, err=%v", rec, found, err)
		}
	})

	t.Run("encrypted", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{PayloadCipher: &reversePayloadCipher{}})
		mustWrite(t, ts,
			errorSpanAt("e-1", now.Add(-2*time.Hour), "secret token alpha"),
			errorSpanAt("e-2", now.Add(-time.Hour), "secret token beta"),
		)
		if n := countIssueOverrideRows(t, ts); n != 0 {
			t.Fatalf("encrypted WriteSpans wrote %d rows to trace_issues, want 0", n)
		}
	})
}

// TestIssues_ColumnarParityFirstSeenAndRedaction verifies the full 2-pass
// native columnar contract: exact IssueNew vs IssueOpen across prior-window
// spans, IssueResolved/IssueReturned/reopen transitions,
// Scope.RedactPayloads (GroupedBy: "error_type"), encrypted spans ("enc:"+type),
// legacy pre-B4 spans with empty error_group, and DocFetches <= Limit.
func TestIssues_ColumnarParityFirstSeenAndRedaction(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	t.Run("first_seen_states_redaction_legacy_and_doc_fetches", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
		if !ts.ColumnarEnabled() {
			t.Fatal("expected columnar sidecars enabled")
		}

		// Prior-window error ("seen-before") + in-window-only error ("brand-new").
		mustWrite(t, ts,
			errorSpanAt("old-prior", now.Add(-72*time.Hour), "seen before msg"),
			errorSpanAt("old-win", now.Add(-2*time.Hour), "seen before msg"),
			errorSpanAt("new-win-1", now.Add(-3*time.Hour), "brand new secret msg"),
			errorSpanAt("new-win-2", now.Add(-time.Hour), "brand new secret msg"),
		)

		// Pre-B4 legacy spans with empty ErrorGroup on disk: one prior to window,
		// one inside window -> must merge cleanly and classify as IssueOpen!
		for _, spec := range []struct {
			id  string
			age time.Duration
		}{
			{"legacy-prior", 80 * time.Hour},
			{"legacy-win", 90 * time.Minute},
		} {
			sp := SpanRecord{
				TraceID: "tr-" + spec.id, SpanID: spec.id, AgentID: "agent-legacy",
				Status: "error", ErrorType: "rate_limit", ErrorMessage: "legacy shard 7 timeout",
				ErrorGroup: "", StartNs: now.Add(-spec.age).UnixNano(),
				StartNsDesc: startNsDesc(now.Add(-spec.age).UnixNano()),
			}
			raw, err := marshalSpanForStorage(&sp)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := doccodec.InsertBatchJSON(ts.spansCollection(), [][]byte{SpanKey(sp.TraceID, sp.SpanID)}, [][]byte{raw}); err != nil {
				t.Fatal(err)
			}
		}

		// Verify 0 trace_issues rows before any user action.
		if n := countIssueOverrideRows(t, ts); n != 0 {
			t.Fatalf("got %d trace_issues rows before user override, want 0", n)
		}

		q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}
		list := listIssues(t, ts, q)
		if !list.Complete || !list.FirstSeenComplete || list.GroupedBy != "message" || list.Total != 3 {
			t.Fatalf("list = %+v, want complete=true first_seen_complete=true grouped_by=message total=3", list)
		}

		byFP := make(map[string]Issue, len(list.Issues))
		for _, is := range list.Issues {
			byFP[is.Fingerprint] = is
		}
		_, legacyGrp, _ := errorGroupOf("rate_limit", "legacy shard 7 timeout", "", "", false)
		seenBeforeFP := fingerprint(groupOfMessage("seen before msg"))
		brandNewFP := fingerprint(groupOfMessage("brand new secret msg"))
		legacyFP := fingerprint(legacyGrp)

		if got := byFP[seenBeforeFP]; got.State != IssueOpen || got.FirstSeenPartial || got.Count != 1 {
			t.Fatalf("seen-before = %+v, want open/complete/count=1", got)
		}
		if got := byFP[brandNewFP]; got.State != IssueNew || got.FirstSeenPartial || got.Count != 2 {
			t.Fatalf("brand-new = %+v, want new/complete/count=2", got)
		}
		if got := byFP[legacyFP]; got.State != IssueOpen || got.FirstSeenPartial || got.Count != 1 || got.SampleTraceID != "tr-legacy-win" {
			t.Fatalf("legacy = %+v, want open/complete/count=1/sample=tr-legacy-win", got)
		}

		// Resolve -> IssueResolved; new span -> IssueReturned; Reopen -> IssueNew.
		brandNewGrp := groupOfMessage("brand new secret msg")
		if err := ts.SetIssueResolved(ctx, q.RollupQuery, brandNewGrp, true); err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if d, err := ts.GetIssue(ctx, q, brandNewGrp); err != nil || d.Issue.State != IssueResolved || d.Issue.ResolvedAt == "" {
			t.Fatalf("after resolve detail = %+v, err=%v", d, err)
		}
		mustWrite(t, ts, errorSpanAt("new-win-returned", time.Now(), "brand new secret msg"))
		if d, err := ts.GetIssue(ctx, q, brandNewGrp); err != nil || d.Issue.State != IssueReturned {
			t.Fatalf("after returned span detail = %+v, err=%v", d, err)
		}
		if err := ts.SetIssueResolved(ctx, q.RollupQuery, brandNewGrp, false); err != nil {
			t.Fatalf("reopen: %v", err)
		}
		if d, err := ts.GetIssue(ctx, q, brandNewGrp); err != nil || d.Issue.State != IssueNew || d.Issue.ResolvedAt != "" {
			t.Fatalf("after reopen detail = %+v, err=%v", d, err)
		}

		// Redacted scope: ignores error_group, groups strictly by error_type,
		// GroupedBy == "error_type", zero message/fingerprint leak, and bounded
		// sample trace lookups (<= len(rList.Issues)) with SampleMessage suppressed.
		var redactedFetches int
		hook := func(n int) { redactedFetches = n }
		onIssueListDocFetches.Store(&hook)
		defer onIssueListDocFetches.Store(nil)

		rq := q
		rq.Scope = &SecurityContext{RedactPayloads: true}
		rList := listIssues(t, ts, rq)
		if rList.GroupedBy != "error_type" || rList.CanResolve || !rList.Complete || !rList.FirstSeenComplete || rList.Total != 2 {
			t.Fatalf("redacted list = %+v", rList)
		}
		if redactedFetches > len(rList.Issues) {
			t.Fatalf("redacted ListIssues fetched %d docs for %d issues, want <= %d", redactedFetches, len(rList.Issues), len(rList.Issues))
		}
		rJSON := asJSON(t, rList)
		for _, forbidden := range []string{"secret", "brand new", "seen before", brandNewFP, seenBeforeFP, legacyFP} {
			if strings.Contains(rJSON, forbidden) {
				t.Fatalf("redacted response leaked %q: %s", forbidden, rJSON)
			}
		}

		// DocFetches <= Limit even with hundreds of error spans across many groups.
		var bulk []SpanRecord
		for i := range 300 {
			bulk = append(bulk, errorSpanAt(fmt.Sprintf("bulk-%d", i), now.Add(-time.Duration(i+1)*time.Second), fmt.Sprintf("bulk failure %s", letterWord(i%40))))
		}
		mustWrite(t, ts, bulk...)
		var fetches int
		fetchHook := func(n int) { fetches = n }
		onIssueListDocFetches.Store(&fetchHook)
		paged, err := ts.ListIssues(ctx, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}, Limit: 5})
		if err != nil {
			t.Fatalf("paged ListIssues: %v", err)
		}
		if len(paged.Issues) != 5 || fetches > 5 {
			t.Fatalf("paged len=%d docFetches=%d, want len=5 and docFetches<=5", len(paged.Issues), fetches)
		}
	})

	t.Run("encrypted_spans", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{PayloadCipher: &reversePayloadCipher{}})
		mustWrite(t, ts,
			errorSpanAt("enc-old", now.Add(-60*time.Hour), "secret prior alpha"),
			errorSpanAt("enc-win-1", now.Add(-2*time.Hour), "secret win alpha"),
			errorSpanAt("enc-win-2", now.Add(-time.Hour), "secret win beta"),
		)
		spNew := errorSpanAt("enc-new", now.Add(-30*time.Minute), "secret rate limit")
		spNew.ErrorType = "rate_limit"
		mustWrite(t, ts, spNew)

		q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}
		list := listIssues(t, ts, q)
		if !list.Complete || !list.FirstSeenComplete || list.Total != 2 {
			t.Fatalf("encrypted list = %+v", list)
		}
		encTimeoutFP := fingerprint(xxh3.HashString("enc:timeout"))
		encRateFP := fingerprint(xxh3.HashString("enc:rate_limit"))
		byFP := make(map[string]Issue, len(list.Issues))
		for _, is := range list.Issues {
			byFP[is.Fingerprint] = is
		}
		if got := byFP[encTimeoutFP]; got.Count != 2 || got.State != IssueOpen || got.SampleMessage != "secret win beta" {
			t.Fatalf("encrypted timeout = %+v, want count=2 open sample='secret win beta'", got)
		}
		if got := byFP[encRateFP]; got.Count != 1 || got.State != IssueNew || got.SampleMessage != "secret rate limit" {
			t.Fatalf("encrypted rate_limit = %+v, want count=1 new sample='secret rate limit'", got)
		}

		// Redacted scope must group encrypted spans by "type:" + error_type and leak no sample.
		rq := q
		rq.Scope = &SecurityContext{RedactPayloads: true}
		rList := listIssues(t, ts, rq)
		if rList.GroupedBy != "error_type" || rList.Total != 2 {
			t.Fatalf("redacted encrypted list = %+v", rList)
		}
		rJSON := asJSON(t, rList)
		for _, forbidden := range []string{"secret", encTimeoutFP, encRateFP} {
			if strings.Contains(rJSON, forbidden) {
				t.Fatalf("redacted encrypted response leaked %q: %s", forbidden, rJSON)
			}
		}
	})
}

func TestIssues_MatchFullCount(t *testing.T) {
	withAndWithoutLog(t, issueTestOptions, testIssuesMatchFullCount)
}

func testIssuesMatchFullCount(t *testing.T, opts TraceStoreOptions) {
	r := rand.New(rand.NewPCG(761, 1))
	now := time.Now()
	dir := t.TempDir()
	ts := openIssuesStore(t, dir, opts)
	spans := randomSpans(r, 0, 3000, now, 7*24*time.Hour)
	mustWrite(t, ts, spans...)
	if n := countIssueOverrideRows(t, ts); n != 0 {
		t.Fatalf("WriteSpans wrote %d rows to trace_issues, want 0", n)
	}
	assertIssuesMatchFullCount(t, "initial", ts, now)

	late := randomSpans(r, 3000, 60, now.Add(-24*time.Hour), 6*24*time.Hour)
	mustWrite(t, ts, late...)
	assertIssuesMatchFullCount(t, "after late spans", ts, now)

	if res, err := ts.Prune(context.Background(), now.Add(3*24*time.Hour)); err != nil || res.DeletedSpans == 0 || res.StrippedPayloads == 0 {
		t.Fatalf("Prune = %+v, %v", res, err)
	}
	assertIssuesMatchFullCount(t, "after prune", ts, now)

	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	ts = openIssuesStore(t, dir, opts)
	assertIssuesMatchFullCount(t, "after reopen", ts, now)
}

// forEachIssue visits every stored override record.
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
	ts := openIssuesStore(t, dir, opts)
	n := 0
	see := func(message string, at time.Time) {
		t.Helper()
		n++
		mustWrite(t, ts, errorSpanAt(strconv.Itoa(n), at, message))
	}
	day := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}
	check := func(label string, want map[string]string) {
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
	set := func(message string, resolved bool) {
		t.Helper()
		if err := ts.SetIssueResolved(ctx, day.RollupQuery, groupOfMessage(message), resolved); err != nil {
			t.Fatal(err)
		}
	}

	see("old", now.Add(-72*time.Hour))
	see("old", now.Add(-5*time.Hour))
	see("fresh", now.Add(-4*time.Hour))
	see("fresh", now.Add(-3*time.Hour))
	check("first", map[string]string{"old": IssueOpen, "fresh": IssueNew})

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
	ts = openIssuesStore(t, dir, opts)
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

// An override record goes when the last span of its group goes, and not before.
func TestIssues_Prune(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{RawPayloadTTL: 24 * time.Hour, MetadataTTL: 10 * 24 * time.Hour})
	day := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	mustWrite(t, ts,
		errorSpanAt("1", day(9), "gone"), errorSpanAt("2", day(8), "gone"),
		errorSpanAt("3", day(9), "resolved and gone"),
		errorSpanAt("4", day(9), "stays"), errorSpanAt("5", day(3), "stays"),
		errorSpanAt("6", day(9), "resolved and stays"), errorSpanAt("7", day(3), "resolved and stays"),
		errorSpanAt("10", day(9), "resolved then returned"))
	q := IssueQuery{RollupQuery: RollupQuery{SinceNs: day(12).UnixNano()}}
	for _, m := range []string{"resolved and gone", "resolved and stays", "resolved then returned"} {
		if err := ts.SetIssueResolved(ctx, q.RollupQuery, groupOfMessage(m), true); err != nil {
			t.Fatal(err)
		}
	}
	// A newer span arrives for "resolved then returned" AFTER its override was recorded
	// with rec.Last == day(9): Prune at cutoff=day(5) must NOT drop its override because
	// it still has a live span at day(2).
	mustWrite(t, ts, errorSpanAt("11", day(2), "resolved then returned"))

	messages := func() (out []string) {
		names := map[string]string{}
		for _, m := range []string{"gone", "resolved and gone", "stays", "resolved and stays", "resolved then returned"} {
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

	// Only explicit user overrides exist (never "gone" or "stays").
	if got := messages(); !slices.Equal(got, []string{"resolved and gone", "resolved and stays", "resolved then returned"}) {
		t.Fatalf("initial override records = %q", got)
	}

	// Stripping payload text changes no issue or override.
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got := messages(); !slices.Equal(got, []string{"resolved and gone", "resolved and stays", "resolved then returned"}) {
		t.Fatalf("records after Tier-1 strip = %q", got)
	}

	// Now all spans before day 5 are over MetadataTTL (6 spans at day 9/8 deleted).
	if res, err := ts.Prune(ctx, now.Add(5*24*time.Hour)); err != nil || res.DeletedSpans != 6 {
		t.Fatalf("Prune = %+v, %v", res, err)
	}
	if got := messages(); !slices.Equal(got, []string{"resolved and stays", "resolved then returned"}) {
		t.Fatalf("records after Tier-2 prune = %q", got)
	}

	// Retained spans stay visible with exact retained first_seen and sample trace.
	list := listIssues(t, ts, q)
	if list.Total != 3 {
		t.Fatalf("list = %+v, want 3 surviving issues", list)
	}
	if err := ts.SetIssueResolved(ctx, q.RollupQuery, groupOfMessage("gone"), true); !errors.Is(err, ErrIssueNotFound) {
		t.Fatalf("resolve a deleted issue: %v", err)
	}

	// When the pruned errors return, they are new.
	mustWrite(t, ts, errorSpanAt("8", now.Add(-time.Hour), "gone"), errorSpanAt("9", now.Add(-time.Hour), "resolved and gone"))
	list = listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{SinceNs: day(1).UnixNano()}, State: IssueNew})
	if list.Total != 2 {
		t.Fatalf("list = %+v, want 2 new issues", list)
	}

	// Seen before the period only: GetIssue still answers from retained history.
	d, err := ts.GetIssue(ctx, IssueQuery{RollupQuery: RollupQuery{SinceNs: day(1).UnixNano()}}, groupOfMessage("stays"))
	if err != nil || d.Issue.Count != 0 || d.Issue.LastSeen != formatNs(day(3).UnixNano()) || len(d.Samples) != 0 || d.Issue.State != IssueOpen {
		t.Fatalf("detail = %+v, %v", d, err)
	}
}

func TestIssues_DamagedRecord(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	reports := 0
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{NotifyError: func(error) { reports++ }})
	mustWrite(t, ts, errorSpanAt("1", now.Add(-5*time.Hour), "damaged"), errorSpanAt("2", now.Add(-5*time.Hour), "healthy"))
	group := groupOfMessage("damaged")
	if err := ts.SetIssueResolved(ctx, RollupQuery{Window: 24 * time.Hour}, group, true); err != nil {
		t.Fatal(err)
	}
	key := []byte(fingerprint(group))
	for _, doc := range []string{`{}`, `{"v":9,"first_seen":1,"last_seen":2,"resolved_at":0}`, `{"v":1,"first_seen":"x","last_seen":2}`, `{"v":1,"first_seen":3,"last_seen":2,"resolved_at":0}`} {
		if _, err := doccodec.UpdateBatchJSON(ts.issues.col.Load(), [][]byte{key}, [][]byte{[]byte(doc)}); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, ts, errorSpanAt(doc, now.Add(-4*time.Hour), "damaged"))
		for range 5 {
			reports = 0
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
			ts := openIssuesStore(t, t.TempDir(), tc.opts)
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

			q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour, Scope: &tc.scope}}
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
			assertLimited("initial")
			// Its own first error was in the period, whatever others have seen (including engine RLS!).
			if l := listIssues(t, ts, q); l.Issues[0].State != IssueNew || !l.FirstSeenComplete {
				t.Fatalf("list = %+v, want new + FirstSeenComplete", l)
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
			oldOwn := add("mine-old", at(80), "shared", true)
			if err := ts.SetIssueResolved(ctx, RollupQuery{}, shared, false); err != nil {
				t.Fatal(err)
			}
			if l := listIssues(t, ts, q); l.Issues[0].State != IssueOpen || l.Issues[0].FirstSeen != formatNs(oldOwn.StartNs) {
				t.Fatalf("list = %+v", l)
			}
		})
	}
}

func TestIssues_RedactedCaller(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Hour)
	answers := func(word string) string {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
		for i, sp := range secretSpans(word) {
			sp.StartNs = now.Add(-3*time.Hour - time.Duration(i)*time.Second).UnixNano()
			mustWrite(t, ts, sp)
		}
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
		ts, err := OpenTraceStore(t.TempDir(), opts) // no background builder started
		if err != nil {
			t.Fatal(err)
		}
		defer ts.Close()
		mustWrite(t, ts, errorSpanAt("1", now.Add(-5*time.Hour), "x"), errorSpanAt("2", now.Add(-3*time.Hour), "x"))
		q := IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}
		for _, scope := range []*SecurityContext{nil, {RedactPayloads: true}} {
			q.Scope = scope
			l := listIssues(t, ts, q)
			if l.Total != 1 || l.Issues[0].Count != 2 || l.Issues[0].State != IssueNew || l.Issues[0].FirstSeenPartial || !l.FirstSeenComplete || l.CanResolve != (scope == nil) {
				t.Fatalf("list = %+v", l)
			}
		}
		if err := ts.SetIssueResolved(ctx, RollupQuery{}, groupOfMessage("x"), true); err != nil {
			t.Fatal(err)
		}
		if _, err := ts.Prune(ctx, now.Add(200*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n := countIssueOverrideRows(t, ts); n != 0 {
			t.Fatalf("after full prune: %d override rows left, want 0", n)
		}
	})
}

func TestIssues_FilterBySession(t *testing.T) {
	now := time.Now()
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
	a, b := errorSpanAt("1", now.Add(-5*time.Hour), "x"), errorSpanAt("2", now.Add(-3*time.Hour), "x")
	a.SessionID, b.SessionID = "session-1", "session-2"
	mustWrite(t, ts, a, b)
	l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour, SessionID: "session-1"}})
	if l.Total != 1 || l.Issues[0].Count != 1 || l.Issues[0].SampleTraceID != "trace-1" || l.Issues[0].LastSeen != formatNs(b.StartNs) {
		t.Fatalf("list = %+v", l)
	}
}

func TestIssues_GroupLimit(t *testing.T) {
	now := time.Now()
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
	hour := now.UnixNano()/hourNs*hourNs - 5*hourNs
	var spans []SpanRecord
	for i := 0; i < maxDistinctErrorGroups+30; i++ {
		at := hour + int64(i)
		if i < 30 {
			at -= hourNs
		}
		spans = append(spans, errorSpanAt(strconv.Itoa(i), time.Unix(0, at), letterWord(i)))
	}
	mustWrite(t, ts, spans...)
	l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}})
	if l.Total != maxDistinctErrorGroups || l.Other != 30 || len(l.Issues) != MaxIssueLimit {
		t.Fatalf("total=%d other=%d listed=%d", l.Total, l.Other, len(l.Issues))
	}
}

func TestIssues_IncompletePeriod(t *testing.T) {
	now := time.Now()
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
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

// Queries, writes, Prune and resolves at the same time end without a deadlock,
// also when the store is closed.
func TestIssues_Together(t *testing.T) {
	now := time.Now()
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
	mustWrite(t, ts, errorSpanAt("0", now.Add(-5*time.Hour), "bad gateway"))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	run := map[string]func(i int) error{
		"write": func(i int) error {
			_, err := ts.WriteSpans(ctx, randomSpans(rand.New(rand.NewPCG(uint64(i), 1)), i*10+10, 10, now, 30*time.Hour))
			return err
		},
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
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{EnableEngineRLS: true})
	ctx := collections.WithPrincipal(context.Background(), collections.Principal{TenantID: "tenant-b"})
	if err := ts.SetIssueResolved(ctx, RollupQuery{}, 1, true); !errors.Is(err, ErrIssueForbidden) {
		t.Fatalf("err = %v", err)
	}
}

const issuesKillDirEnv = "TREEDB_ISSUES_KILL_DIR"

// TestIssues_KillChild writes error spans and resolves issues, recording each
// acknowledged resolved fingerprint into resolved.log until its parent kills it.
func TestIssues_KillChild(t *testing.T) {
	dir := os.Getenv(issuesKillDirEnv)
	if dir == "" {
		t.Skip("only runs as a child of TestIssues_SurviveKill")
	}
	ctx := context.Background()
	now := time.Now()
	ts := openIssuesStore(t, dir, TraceStoreOptions{AutoFlushBytes: 1 << 20})
	logPath := filepath.Join(dir, "resolved.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	for i := 0; ; i++ {
		msg := "kill err " + letterWord(i)
		sp := errorSpanAt(fmt.Sprintf("%d", i), now.Add(-time.Hour+time.Duration(i)*time.Millisecond), msg)
		mustWrite(t, ts, sp)
		grp := groupOfMessage(msg)
		if err := ts.SetIssueResolved(ctx, RollupQuery{Window: 24 * time.Hour}, grp, true); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintln(f, fingerprint(grp)); err != nil {
			t.Fatal(err)
		}
		_ = f.Sync()
	}
}

// TestIssues_SurviveKill verifies that user resolutions in trace_issues survive
// hard SIGKILL and reopen cleanly with zero background rebuilds.
func TestIssues_SurviveKill(t *testing.T) {
	rounds := 3
	if n, err := strconv.Atoi(os.Getenv("TREEDB_TOTALS_KILL_ROUNDS")); err == nil {
		rounds = n
	}
	totalResolved := 0
	for round := 0; round < rounds; round++ {
		dir := filepath.Join(t.TempDir(), "db")
		cmd := exec.Command(os.Args[0], "-test.run=^TestIssues_KillChild$")
		cmd.Env = append(os.Environ(), issuesKillDirEnv+"="+dir)
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(500+rand.IntN(1000)) * time.Millisecond)
		_ = cmd.Process.Kill()
		if err := cmd.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
			t.Fatalf("the child ended by itself: %v\n%s", err, out.String())
		}
		raw, err := os.ReadFile(filepath.Join(dir, "resolved.log"))
		if err != nil {
			t.Fatalf("round %d: missing resolved.log: %v", round, err)
		}
		var acked []string
		seenFP := make(map[string]struct{})
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line = strings.TrimSpace(line); line != "" {
				if _, dup := seenFP[line]; dup {
					t.Fatalf("round %d: duplicate normalized fingerprint %s in resolved.log (messages collapsed!)", round, line)
				}
				seenFP[line] = struct{}{}
				acked = append(acked, line)
			}
		}
		if len(acked) == 0 {
			t.Fatalf("round %d: child acknowledged 0 resolutions", round)
		}
		ts := openIssuesStore(t, dir, TraceStoreOptions{})
		for _, fp := range acked {
			grp := mustFingerprint(t, fp)
			rec, found, err := ts.readIssue(context.Background(), grp)
			if err != nil || !found || rec.Resolved <= 0 {
				t.Fatalf("round %d: resolved override %s lost after kill (found=%v rec=%+v err=%v)", round, fp, found, rec, err)
			}
			d, err := ts.GetIssue(context.Background(), IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}}, grp)
			if err != nil || d.Issue.State != IssueResolved {
				t.Fatalf("round %d: GetIssue(%s) after kill = %+v, err=%v, want resolved", round, fp, d, err)
			}
		}
		totalResolved += len(acked)
		if err := ts.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d rounds, %d acknowledged resolutions survived SIGKILL with zero rebuilds", rounds, totalResolved)
}

// A no_wal_fast store preserves user overrides across crash/reopen with zero
// rebuilds and immediately reports exact issue states.
func TestIssues_RestartWithoutLog(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	opts := TraceStoreOptions{DisableColumnar: true}
	dir := t.TempDir()
	ts := openIssuesStore(t, dir, opts)
	first := map[string]time.Time{"resolved": now.Add(-70 * time.Hour), "old": now.Add(-60 * time.Hour), "fresh": now.Add(-4 * time.Hour)}
	for message, at := range first {
		mustWrite(t, ts, errorSpanAt(message, at, message), errorSpanAt(message+"-2", now.Add(-3*time.Hour), message))
	}
	if err := ts.SetIssueResolved(ctx, RollupQuery{}, groupOfMessage("resolved"), true); err != nil {
		t.Fatal(err)
	}
	records := func() map[string]issueRecord {
		out := make(map[string]issueRecord)
		forEachIssue(t, ts, func(id string, rec issueRecord, _ string) { out[id] = rec })
		return out
	}
	before := records()
	if len(before) != 1 {
		t.Fatalf("expected exactly 1 override record before crash, got %d", len(before))
	}
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, summariesCleanCloseFile)) // simulate crash

	ts = openIssuesStore(t, dir, opts)
	if _, err := ts.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	if after := records(); len(after) != 1 || !reflect.DeepEqual(before, after) {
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
			if i < 0 || l.Issues[i].State != state || l.Issues[i].FirstSeenPartial == known {
				t.Fatalf("%s: %q is not %s in %+v", label, message, state, l.Issues)
			}
			if known && (l.Issues[i].FirstSeen != formatNs(first[message].UnixNano()) || l.Issues[i].LastSeen != formatNs(now.Add(-3*time.Hour).UnixNano())) {
				t.Fatalf("%s: %q times = %s..%s, want %s..%s", label, message, l.Issues[i].FirstSeen, l.Issues[i].LastSeen, formatNs(first[message].UnixNano()), formatNs(now.Add(-3*time.Hour).UnixNano()))
			}
		}
	}
	day := RollupQuery{Window: 24 * time.Hour}
	some := RollupQuery{Window: 4 * 24 * time.Hour, MaxScanSpans: 4}
	check("after crash reopen, full", day, true, true, map[string]string{"resolved": IssueResolved, "old": IssueOpen, "fresh": IssueNew})
	check("after crash reopen, partial", some, false, false, map[string]string{"resolved": IssueResolved, "old": IssueOpen, "fresh": IssueOpen})
}

// Explicit MaxScanSpans cap truncates unfiltered scans, while an indexed repo
// filter still finds every matching span cleanly.
func TestIssues_FilterWhileBlocksAreMissing(t *testing.T) {
	now := time.Now()
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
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
		if !l.Complete || l.Total != 1 || l.Issues[0].Count != 4 || !l.FirstSeenComplete || l.Issues[0].State != IssueNew {
			t.Fatalf("list = %+v", l)
		}
	}
}

// Storage refuses buffered changes for good once maintenance has moved the stored
// collection, so changes to trace_issues must not stay buffered.
func TestIssues_ChangesDoNotStayBuffered(t *testing.T) {
	now := time.Now()
	opts := issueTestOptions
	opts.DisableColumnar = true // the profile without a durable log
	ts := openIssuesStore(t, t.TempDir(), opts)
	mustWrite(t, ts, errorSpanAt("1", now.Add(-time.Hour), "buffered-check"))
	if err := ts.SetIssueResolved(context.Background(), RollupQuery{Window: 24 * time.Hour}, groupOfMessage("buffered-check"), true); err != nil {
		t.Fatal(err)
	}

	other := collections.NewCollectionManager(ts.backend)
	col, err := other.OpenCollection(ColIssues)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	if err := doccodec.ForEachJSON(col, 64, func(_, _ []byte) error { n++; return nil }); err != nil || n != 1 {
		t.Fatalf("%s holds %d documents, err %v, want 1", ColIssues, n, err)
	}
	if _, err := doccodec.InsertBatchJSON(col, [][]byte{[]byte("x:other")}, [][]byte{[]byte(`{"v":1}`)}); err != nil {
		t.Fatal(err)
	}
	if err := col.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := ts.SyncDurable(); err != nil {
		t.Fatalf("SyncDurable = %v, want no buffered changes", err)
	}
}

// Regression test for Finding #1: Prune holds s.mu.RLock() while calling
// pruneIssues -> liveIssueGroupsSince. Under DisableColumnar (row-scan
// fallback), a concurrent Close() waiting on s.mu.Lock() must NOT deadlock a
// recursive RLock acquisition.
func TestIssues_PruneCloseNoDeadlock(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{
		DisableColumnar: true,
		RawPayloadTTL:   24 * time.Hour,
		MetadataTTL:     10 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	day := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	mustWrite(t, ts,
		errorSpanAt("old-1", day(9), "deadlock-check"),
		errorSpanAt("keep-1", day(2), "unrelated-live"),
	)
	grp := groupOfMessage("deadlock-check")
	if err := ts.SetIssueResolved(ctx, RollupQuery{SinceNs: day(12).UnixNano()}, grp, true); err != nil {
		t.Fatal(err)
	}

	// Start Close() right after Tier-2 span deletion finishes and right before
	// pruneIssues -> liveIssueGroupsSince -> scanFilteredSpansLocked runs.
	closeStarted := make(chan struct{})
	closeDone := make(chan error, 1)
	var triggered atomic.Bool
	ts.pruneAfterChunkHook = func(phase string, _ int) {
		if phase == "delete" && triggered.CompareAndSwap(false, true) {
			go func() {
				close(closeStarted)
				closeDone <- ts.Close()
			}()
			<-closeStarted
			// Give Close() time to block on s.mu.Lock() before pruneIssues enters.
			time.Sleep(25 * time.Millisecond)
		}
	}

	pruneDone := make(chan error, 1)
	go func() {
		_, err := ts.Prune(ctx, now.Add(5*24*time.Hour))
		pruneDone <- err
	}()

	select {
	case err := <-pruneDone:
		if err != nil {
			t.Fatalf("Prune failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: Prune did not complete while Close waited on s.mu.Lock()")
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: Close did not complete after Prune")
	}
}

// Regression test for Finding #2: a pre-B4 empty-error_group span stored in an
// older flushed columnar part must NOT be zone-pruned by Pass 2 or
// liveIssueGroupsSince when newer parts have populated error_group values.
func TestIssues_PreB4OlderPartAndPostB4NewerPart(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	day := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }

	t.Run("pass2_first_seen_across_parts", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
		if !ts.ColumnarEnabled() {
			t.Fatal("expected columnar sidecars enabled")
		}
		// 1. Insert pre-B4 legacy span (ErrorGroup == "") at now-72h and flush
		// so it lands in its own older columnar part.
		oldNs := now.Add(-72 * time.Hour).UnixNano()
		legacy := SpanRecord{
			TraceID: "tr-preb4-old", SpanID: "sp-old", AgentID: "agent-1",
			Status: "error", ErrorType: "timeout", ErrorMessage: "cross-part legacy failure",
			ErrorGroup: "", StartNs: oldNs, StartNsDesc: startNsDesc(oldNs),
		}
		raw, err := marshalSpanForStorage(&legacy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doccodec.InsertBatchJSON(ts.spansCollection(), [][]byte{SpanKey(legacy.TraceID, legacy.SpanID)}, [][]byte{raw}); err != nil {
			t.Fatal(err)
		}
		if err := ts.SyncDurable(); err != nil {
			t.Fatal(err)
		}

		// 2. Write post-B4 span of the same error inside the 24h window and flush
		// into a separate newer part (Pass 1 sees ONLY populated ErrorGroup -> hasLegacy == false).
		mustWrite(t, ts, errorSpanAt("postb4-win", now.Add(-2*time.Hour), "cross-part legacy failure"))
		if err := ts.SyncDurable(); err != nil {
			t.Fatal(err)
		}

		list := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{Window: 24 * time.Hour}})
		if list.Total != 1 || !list.Complete || !list.FirstSeenComplete {
			t.Fatalf("list = %+v, want 1 complete issue", list)
		}
		got := list.Issues[0]
		if got.State != IssueOpen || got.FirstSeen != formatNs(oldNs) {
			t.Fatalf("issue = %+v, want state=open first_seen=%s (older pre-B4 part must not be zone-pruned)", got, formatNs(oldNs))
		}
	})

	t.Run("prune_liveIssueGroupsSince_preb4_part", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{RawPayloadTTL: 24 * time.Hour, MetadataTTL: 10 * 24 * time.Hour})
		if !ts.ColumnarEnabled() {
			t.Fatal("expected columnar sidecars enabled")
		}
		// Post-B4 span at day(9) -> resolve it so override has rec.Last == day(9).
		mustWrite(t, ts, errorSpanAt("old-resolved", day(9), "legacy live survivor"))
		if err := ts.SyncDurable(); err != nil {
			t.Fatal(err)
		}
		grp := groupOfMessage("legacy live survivor")
		if err := ts.SetIssueResolved(ctx, RollupQuery{SinceNs: day(12).UnixNano()}, grp, true); err != nil {
			t.Fatal(err)
		}

		// Insert a pre-B4 empty-error_group live span of the same group at day(2)
		// in its own flushed columnar part.
		liveNs := day(2).UnixNano()
		legacyLive := SpanRecord{
			TraceID: "tr-preb4-live", SpanID: "sp-live", AgentID: "agent-1",
			Status: "error", ErrorType: "timeout", ErrorMessage: "legacy live survivor",
			ErrorGroup: "", StartNs: liveNs, StartNsDesc: startNsDesc(liveNs),
		}
		raw, err := marshalSpanForStorage(&legacyLive)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doccodec.InsertBatchJSON(ts.spansCollection(), [][]byte{SpanKey(legacyLive.TraceID, legacyLive.SpanID)}, [][]byte{raw}); err != nil {
			t.Fatal(err)
		}
		if err := ts.SyncDurable(); err != nil {
			t.Fatal(err)
		}

		// Prune with cutoff=day(5): day(9) span is deleted, rec.Last < day(5),
		// but liveIssueGroupsSince MUST detect the day(2) empty-error_group span
		// and preserve the override record.
		if _, err := ts.Prune(ctx, now.Add(5*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if rec, found, err := ts.readIssue(ctx, grp); err != nil || !found || rec.Resolved <= 0 {
			t.Fatalf("override was falsely pruned despite live pre-B4 span: found=%v rec=%+v err=%v", found, rec, err)
		}
	})
}

// Regression test for Finding #3: concurrent error-span writes during
// pruneIssues (TOCTOU between liveIssueGroupsSince and deletePendingIssues) and
// carried pending candidates across Prune ticks must never delete an override
// whose group now has a live error span.
func TestIssues_PruneConcurrentWriteAndCarriedPending(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	day := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }

	t.Run("within_run_toctou_preserved", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{RawPayloadTTL: 24 * time.Hour, MetadataTTL: 10 * 24 * time.Hour})
		mustWrite(t, ts, errorSpanAt("old", day(9), "toctou-error"))
		grp := groupOfMessage("toctou-error")
		if err := ts.SetIssueResolved(ctx, RollupQuery{SinceNs: day(12).UnixNano()}, grp, true); err != nil {
			t.Fatal(err)
		}

		var injected atomic.Bool
		ts.issuePruneBeforeDeleteHook = func() {
			if injected.CompareAndSwap(false, true) {
				// Concurrent error-span write lands right between liveIssueGroupsSince
				// and deletePendingIssues -> lockWrite.
				mustWrite(t, ts, errorSpanAt("fresh-racer", day(1), "toctou-error"))
			}
		}

		if _, err := ts.Prune(ctx, now.Add(5*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if !injected.Load() {
			t.Fatal("expected issuePruneBeforeDeleteHook to fire")
		}
		if rec, found, err := ts.readIssue(ctx, grp); err != nil || !found || rec.Resolved <= 0 {
			t.Fatalf("override deleted by TOCTOU race: found=%v rec=%+v err=%v", found, rec, err)
		}
	})

	t.Run("carried_pending_reverified", func(t *testing.T) {
		ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{RawPayloadTTL: 24 * time.Hour, MetadataTTL: 10 * 24 * time.Hour})
		mustWrite(t, ts, errorSpanAt("old", day(9), "carried-error"))
		grp := groupOfMessage("carried-error")
		if err := ts.SetIssueResolved(ctx, RollupQuery{SinceNs: day(12).UnixNano()}, grp, true); err != nil {
			t.Fatal(err)
		}
		// Simulate a previous Prune tick carrying grp in issuePrunePending while
		// a new live span arrives before the next Prune tick.
		mustWrite(t, ts, errorSpanAt("new-live", day(1), "carried-error"))
		ts.issuePruneMu.Lock()
		ts.issuePrunePending = []uint64{grp}
		ts.issuePrunePendingEnd = []byte(fingerprint(grp))
		ts.issuePruneMu.Unlock()

		if _, err := ts.Prune(ctx, now.Add(5*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if rec, found, err := ts.readIssue(ctx, grp); err != nil || !found || rec.Resolved <= 0 {
			t.Fatalf("carried pending override deleted despite live span: found=%v rec=%+v err=%v", found, rec, err)
		}
	})
}

// Regression test for Finding #5: when explicit MaxScanSpans truncates with
// zero matching error spans, computeIssuesRowScan must advance CoveredFrom from
// scanCoverage instead of falsely reporting CoveredFrom == sinceNs.
func TestIssues_TruncatedZeroMatchesCoveredFrom(t *testing.T) {
	now := time.Now()
	ts := openIssuesStore(t, t.TempDir(), TraceStoreOptions{})
	hour := now.UnixNano() / hourNs * hourNs
	for h := int64(1); h <= 5; h++ {
		for i := int64(0); i < 20; i++ {
			sp := errorSpanAt(fmt.Sprintf("z-%d-%d", h, i), time.Unix(0, hour-h*hourNs+i), "busy")
			sp.Client = "codex"
			mustWrite(t, ts, sp)
		}
	}
	sinceNs := hour - 8*hourNs
	// Filter by an unindexed client that matches zero spans so the scan exhausts
	// its max(5*MaxScanSpans, 50) inspection budget (50 < 100 spans) with 0 matches.
	l := listIssues(t, ts, IssueQuery{RollupQuery: RollupQuery{
		SinceNs:      sinceNs,
		UntilNs:      hour,
		Client:       "no-such-client",
		MaxScanSpans: 5,
	}})
	if l.Complete || l.FirstSeenComplete || l.Total != 0 {
		t.Fatalf("list = %+v, want Complete=false FirstSeenComplete=false Total=0", l)
	}
	if l.CoveredFrom == formatNs(sinceNs) {
		t.Fatalf("CoveredFrom remained at full sinceNs (%s) despite MaxScanSpans truncation with 0 matches: %+v", formatNs(sinceNs), l)
	}
}
