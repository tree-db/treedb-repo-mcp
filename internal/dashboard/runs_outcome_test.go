package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func linkText(links []*runLink) string {
	var out []string
	for _, l := range links {
		s := fmt.Sprintf("%s#%d %s", l.Repo, l.Number, l.State)
		if !l.Certain {
			s += " ? " + l.Reason
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

// The run is from day 10 to day 11.
func TestLinkRules(t *testing.T) {
	const day = int64(24 * 3600)
	pull := func(number int, state, branch string, created, ended int64) *search.PullRequest {
		pr := &search.PullRequest{Number: number, State: state, HeadRefName: branch, CreatedAt: created * day, UpdatedAt: ended * day}
		if state == "merged" {
			pr.MergedAt = ended * day
		}
		return pr
	}
	for _, c := range []struct {
		name  string
		pulls []*search.PullRequest
		claim runClaim
		want  string
	}{
		{"same branch", []*search.PullRequest{pull(1, "merged", "topic", 11, 12), pull(2, "open", "other", 11, 12)}, runClaim{branch: "topic"}, "r#1 merged"},
		{"open before the run", []*search.PullRequest{pull(1, "open", "topic", 2, 12)}, runClaim{branch: "topic"}, "r#1 open"},
		{"other case", []*search.PullRequest{pull(1, "open", "Topic", 11, 12)}, runClaim{branch: "topic"}, ""},
		{"opened 7 days later", []*search.PullRequest{pull(1, "open", "topic", 18, 19)}, runClaim{branch: "topic"}, "r#1 open"},
		{"opened 8 days later", []*search.PullRequest{pull(1, "open", "topic", 19, 19)}, runClaim{branch: "topic"}, ""},
		{"merged before the run", []*search.PullRequest{pull(1, "merged", "topic", 5, 9)}, runClaim{branch: "topic"}, ""},
		{"branch used again", []*search.PullRequest{pull(1, "merged", "topic", 5, 9), pull(2, "merged", "topic", 11, 12)}, runClaim{branch: "topic"}, "r#2 merged"},
		{"two fit", []*search.PullRequest{pull(1, "closed", "topic", 10, 12), pull(2, "open", "topic", 11, 12)}, runClaim{branch: "topic"},
			"r#1 closed ? several_pull_requests, r#2 open ? several_pull_requests"},
		{"closed, opened in the run", []*search.PullRequest{pull(1, "closed", "topic", 10, 12)}, runClaim{branch: "topic"}, "r#1 closed"},
		{"closed, maybe before the run", []*search.PullRequest{pull(1, "closed", "topic", 5, 12)}, runClaim{branch: "topic"}, "r#1 closed ? close_time_not_known"},
		{"closed before the run", []*search.PullRequest{pull(1, "closed", "topic", 5, 9)}, runClaim{branch: "topic"}, ""},
		{"task only", []*search.PullRequest{pull(1, "merged", "other", 11, 12)}, runClaim{number: 1}, "r#1 merged ? task_ref_only"},
		{"task before the run", []*search.PullRequest{pull(1, "merged", "other", 5, 9)}, runClaim{number: 1}, ""},
		{"task is an issue", nil, runClaim{number: 1}, ""},
	} {
		repo := &pullRepo{name: "r"}
		repo.index(search.PullRequestList{Items: c.pulls}, nil)
		c.claim.row, c.claim.start, c.claim.end = &runRow{}, 10*day, 11*day
		repo.link(&c.claim)
		if got := linkText(c.claim.row.Links); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}

	// A branch makes a link certain that a task reference named first.
	repo := &pullRepo{name: "r"}
	repo.index(search.PullRequestList{Items: []*search.PullRequest{pull(1, "merged", "topic", 10, 12)}}, nil)
	row := &runRow{}
	for _, c := range []runClaim{{number: 1}, {branch: "topic"}, {number: 1}} {
		c.row, c.start, c.end = row, 10*day, 11*day
		repo.link(&c)
	}
	if got := linkText(row.Links); got != "r#1 merged" {
		t.Errorf("one link for a pull request: %s", got)
	}

	// Not every pull request was read: another one can have the same branch.
	repo = &pullRepo{name: "r", since: 1 * day}
	repo.index(search.PullRequestList{CompleteSince: 11 * day, Items: []*search.PullRequest{pull(1, "merged", "topic", 10, 12)}}, nil)
	c := runClaim{row: &runRow{}, branch: "topic", start: 10 * day, end: 11 * day}
	repo.link(&c)
	if got := linkText(c.row.Links); got != "r#1 merged ? not_all_read" {
		t.Errorf("limit: %s", got)
	}
}

func TestRevertChain(t *testing.T) {
	ref := func(repo string, n int) []search.PullRequestRef {
		return []search.PullRequestRef{{Repo: repo, Number: n}}
	}
	merged := func(n int, at int64, reverts []search.PullRequestRef) *search.PullRequest {
		return &search.PullRequest{Number: n, State: "merged", MergedAt: at, Reverts: reverts}
	}
	open := &search.PullRequest{Number: 2, State: "open", Reverts: ref("", 1)}
	for _, c := range []struct {
		name  string
		pulls []*search.PullRequest
		want  string
	}{
		{"revert", []*search.PullRequest{merged(1, 1, nil), merged(2, 2, ref("", 1))}, "map[1:true]"},
		{"with the repo", []*search.PullRequest{merged(1, 1, nil), merged(2, 2, ref("a/b", 1))}, "map[1:true]"},
		{"other repo", []*search.PullRequest{merged(1, 1, nil), merged(2, 2, ref("a/c", 1))}, "map[]"},
		{"revert not merged", []*search.PullRequest{merged(1, 1, nil), open}, "map[]"},
		{"revert of the revert", []*search.PullRequest{merged(1, 1, nil), merged(2, 2, ref("", 1)), merged(3, 3, ref("", 2))}, "map[2:true]"},
		{"three", []*search.PullRequest{merged(1, 1, nil), merged(2, 2, ref("", 1)), merged(3, 3, ref("", 2)), merged(4, 4, ref("", 3))}, "map[1:true 3:true]"},
		{"cycle", []*search.PullRequest{merged(1, 1, ref("", 2)), merged(2, 2, ref("", 1)), merged(3, 3, ref("", 3))}, "map[1:true]"},
	} {
		repo := &pullRepo{name: "r"}
		repo.index(search.PullRequestList{Items: c.pulls}, func(name string) bool { return name == "a/b" })
		if got := fmt.Sprint(repo.reverted); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestMergedCost(t *testing.T) {
	usd := func(v float64) *float64 { return &v }
	link := func(repo string, n int, state string, certain bool) *runLink {
		return &runLink{Repo: repo, Number: n, State: state, Certain: certain}
	}
	var o runOutcome
	o.addMergedCost([]*runRow{
		{CostUSD: usd(1), Links: []*runLink{link("a", 1, "merged", true)}},
		{CostUSD: usd(2), CostEstimated: true, Links: []*runLink{link("A", 1, "merged", true), link("a", 2, "merged", true)}},
		{Links: []*runLink{link("a", 1, "merged", true)}},
		{CostUSD: usd(100), Links: []*runLink{link("a", 3, "merged", false), link("a", 4, "reverted", true), link("a", 5, "open", true)}},
		{CostUSD: usd(100)},
	})
	if o.MergedPRs != 2 || o.MergedRuns != 3 || o.MergedRunsWithoutCost != 1 || !o.CostEstimated || o.MergedCostUSD == nil || *o.MergedCostUSD != 3 {
		t.Errorf("%+v", o)
	}
	o = runOutcome{}
	o.addMergedCost([]*runRow{{Links: []*runLink{link("a", 1, "merged", true)}}})
	if o.MergedPRs != 1 || o.MergedCostUSD != nil {
		t.Errorf("an unknown cost is not zero: %+v", o)
	}
}

// newOutcomeTestHandler mounts example/one, example/hidden and example/unsynced.
func newOutcomeTestHandler(t *testing.T, changes ...func(*config.RegistryConfig)) (*Handler, *daemon.MultiDaemon) {
	t.Helper()
	tmp := t.TempDir()
	yes, no := true, false
	reg := config.RegistryConfig{
		DefaultRepo: "example/one", ControlDBDir: filepath.Join(tmp, "control-db"),
		Defaults: config.RepoSettings{DisableGitHub: &no, DisableWatch: &yes},
	}
	for _, name := range []string{"one", "hidden", "unsynced"} {
		dir := filepath.Join(tmp, name)
		initOverviewTestGitRepo(t, dir)
		reg.Repos = append(reg.Repos, config.RepoEntry{Name: "example/" + name, GitHubRepo: "example/" + name, Path: dir, DataDir: filepath.Join(tmp, "data", name), Pinned: true})
	}
	for _, change := range changes {
		change(&reg)
	}
	regPath := filepath.Join(tmp, "repos.toml")
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, sock, addr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}
	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, sock, addr, daemon.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	return New(md), md
}

func addPulls(t *testing.T, md *daemon.MultiDaemon, repo string, items ...ingest.GitHubItem) {
	t.Helper()
	mr, err := md.GetRepo(repo)
	if err != nil {
		t.Fatal(err)
	}
	for i := range items {
		items[i].Kind, items[i].Title = "pr", "Example"
		items[i].URL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, items[i].Number)
		if items[i].State == "merged" {
			at := items[i].UpdatedAt
			items[i].MergedAt = &at
		}
	}
	if _, _, err := ingest.IndexGitHubItems(context.Background(), mr.ActiveStore(), items); err != nil {
		t.Fatal(err)
	}
	if err := mr.ActiveStore().PutSyncState("github", store.SyncStateRecord{GitHubRepo: repo, SyncedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func outcomeStates(o *runOutcome) string {
	var out []string
	for _, s := range o.Sources {
		out = append(out, s.Name+"="+s.State)
	}
	return strings.Join(out, " ")
}

func outcomeSession(i int) string { return fmt.Sprintf("11111111-aaaa-bbbb-cccc-%012d", i) }

func TestRunOutcomes(t *testing.T) {
	ctx := context.Background()
	h, md := newOutcomeTestHandler(t)
	cs := md.ControlStore()
	now := time.Now()
	day := func(n int) time.Time { return now.Add(time.Duration(n) * 24 * time.Hour) }
	addPulls(t, md, "example/one",
		ingest.GitHubItem{Number: 1, State: "merged", HeadRefName: "topic/a", HeadSHA: "2222222222222222222222222222222222222222", CreatedAt: day(-2), UpdatedAt: day(-1)},
		ingest.GitHubItem{Number: 2, State: "merged", HeadRefName: "topic/b", CreatedAt: day(-2), UpdatedAt: day(-1)},
		ingest.GitHubItem{Number: 3, State: "merged", HeadRefName: "revert-b", Body: "Reverts example/one#2", CreatedAt: day(-1), UpdatedAt: now.Add(-time.Hour)},
		ingest.GitHubItem{Number: 4, State: "open", HeadRefName: "main", CreatedAt: day(-2), UpdatedAt: day(-1)},
		ingest.GitHubItem{Number: 5, State: "open", HeadRefName: "topic/c", CreatedAt: day(-2), UpdatedAt: day(-1)},
	)
	addPulls(t, md, "example/hidden", ingest.GitHubItem{Number: 77, State: "merged", HeadRefName: "topic/a", CreatedAt: day(-2), UpdatedAt: day(-1)})

	var spans []traces.SpanRecord
	run := func(i int, repo, branch, task string) {
		t.Helper()
		if _, err := cs.RecordTurn(ctx, telemetry.TurnInput{AgentID: fmt.Sprint("agent-", i), SessionID: outcomeSession(i), Repo: repo, Branch: branch, TaskRef: task, Summary: "Example"}); err != nil {
			t.Fatal(err)
		}
		spans = append(spans, traces.SpanRecord{TraceID: fmt.Sprint("t-", i), SpanID: fmt.Sprint("s-", i), SessionID: outcomeSession(i), Repo: repo, OpName: "chat", Status: "ok",
			InputTokens: 1, CostUSD: float64(i), CostSource: "reported", StartNs: day(-3).UnixNano()})
	}
	run(1, "example/one", "refs/heads/topic/a", "")
	run(2, "Example/One", "topic/a", "#5")
	run(3, "example/one", "topic/b", "")
	run(4, "example/one", "main", "")
	run(5, "example/one", "", "example/hidden#77")
	run(6, "example/hidden", "topic/a", "")
	run(7, "example/unsynced", "topic/a", "")
	run(8, "example/unknown", "topic/a", "")
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	if _, err := ts.WriteSpans(ctx, spans); err != nil {
		t.Fatal(err)
	}
	h.SetTraceStore(ts)
	if rs := md.AutoReviewStore(); rs != nil {
		out, err := rs.TryClaim("example/one", 1, "1111111111111111111111111111111111111111", autoreview.ClaimOptions{Mode: "shadow", Runner: "pi", Timeout: time.Hour, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rs.MarkResult(out.Record.ID, autoreview.ResultUpdate{Status: autoreview.StatusCompleted, FindingsCount: 2, Now: now}); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Fatal("no review store")
	}

	links := func(r runsResponse) map[int]string {
		out := make(map[int]string)
		for _, row := range r.Runs {
			for i := 1; i <= 8; i++ {
				if row.Key == "session:"+outcomeSession(i) {
					out[i] = linkText(row.Links)
				}
			}
		}
		return out
	}
	const query = "?window=30d"
	all, _ := getRuns(t, h, query)
	got := links(all)
	for i, want := range map[int]string{
		1: "example/one#1 merged",
		2: "example/one#1 merged, example/one#5 open ? task_ref_only",
		3: "example/one#2 reverted",
		4: "",
		5: "example/hidden#77 merged ? task_ref_only",
		6: "example/hidden#77 merged",
		7: "", 8: "",
	} {
		if got[i] != want {
			t.Errorf("run %d: got %q want %q", i, got[i], want)
		}
	}
	o := all.Outcome
	if o.MergedPRs != 2 || o.MergedRuns != 3 || o.MergedCostUSD == nil || *o.MergedCostUSD != 9 || o.Partial || o.ReposWithoutPRs != 2 {
		t.Errorf("outcome: %+v", o)
	}
	if outcomeStates(o) != "pull_requests=complete ratings=complete reviews=complete" {
		t.Errorf("%s", outcomeStates(o))
	}
	for _, row := range all.Runs {
		for _, l := range row.Links {
			if l.Number == 1 && (l.Findings == nil || *l.Findings != 2 || !l.FindingsOutdated || l.URL != "https://github.com/example/one/pull/1") {
				t.Errorf("review: %+v", l)
			}
			if l.Number != 1 && l.Findings != nil {
				t.Errorf("no review is not zero findings: %+v", l)
			}
		}
	}
	// The numbers follow the filters and do not depend on the page.
	if f, _ := getRuns(t, h, query+"&repo=example/hidden&limit=1&offset=5"); f.Outcome.MergedPRs != 1 || *f.Outcome.MergedCostUSD != 6 {
		t.Errorf("filtered: %+v", f.Outcome)
	}

	for name, limit := range map[string]*int{"turns": &maxRunTurns, "pull requests of a repo": &maxRunPullsRepo, "pull requests": &maxRunPulls} {
		old := *limit
		*limit = 1
		r, _ := getRuns(t, h, query)
		*limit = old
		if o := r.Outcome; !o.Partial || !strings.HasPrefix(outcomeStates(o), "pull_requests=partial") {
			t.Errorf("limit of %s: %+v", name, o)
		}
	}

	scoped := func(scope traces.SecurityContext) (runsResponse, string) {
		h.SetTraceScopeResolver(func(*http.Request) *traces.SecurityContext { return &scope })
		defer h.SetTraceScopeResolver(nil)
		return getRuns(t, h, query)
	}
	limited, raw := scoped(traces.SecurityContext{AllowedRepos: []string{"example/one"}})
	if got := links(limited); strings.Contains(raw, "hidden") || strings.Contains(raw, "/pull/77") || got[1] != "example/one#1 merged" || got[5] != "" {
		t.Errorf("a repo-limited caller: %v %s", got, raw)
	}
	if o := limited.Outcome; o.MergedPRs != 1 || o.ReposWithoutPRs != 0 {
		t.Errorf("repo-limited outcome: %+v", o)
	}
	for _, scope := range []traces.SecurityContext{{TenantID: "tenant-a"}, {ACLGroups: []string{"team"}}} {
		got, raw := scoped(scope)
		if strings.Contains(raw, "/pull/") || !strings.HasPrefix(outcomeStates(got.Outcome), "pull_requests=hidden") || got.Outcome.MergedPRs != 0 {
			t.Errorf("scope %+v sees pull requests: %s", scope, raw)
		}
	}
	if redacted, _ := scoped(traces.SecurityContext{RedactPayloads: true}); links(redacted)[1] != "example/one#1 merged" {
		t.Errorf("redacted: %v", links(redacted))
	}
}

func TestRateRun(t *testing.T) {
	ctx := context.Background()
	h, md := newOutcomeTestHandler(t)
	ts, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	now := time.Now()
	span := func(i int, repo, tenant string, groups ...string) traces.SpanRecord {
		return traces.SpanRecord{TraceID: fmt.Sprint("t-", i), SpanID: fmt.Sprint("s-", i), SessionID: outcomeSession(i), Repo: repo, TenantID: tenant, ACLGroups: groups, OpName: "chat", Status: "ok", InputTokens: 1, StartNs: now.Add(-time.Hour).UnixNano()}
	}
	if _, err := ts.WriteSpans(ctx, []traces.SpanRecord{
		span(1, "example/one", ""), span(2, "example/hidden", ""), span(3, "example/one", "tenant-a"), span(4, "example/one", "", "team"),
	}); err != nil {
		t.Fatal(err)
	}
	h.SetTraceStore(ts)
	since, until := fmt.Sprint(now.Add(-2*time.Hour).Unix()), now.Format(time.RFC3339Nano)
	post := func(i int, fields string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/runs/rating",
			strings.NewReader(fmt.Sprintf(`{"key":"session:%s","since":%q,"until":%q%s}`, outcomeSession(i), since, until, fields))))
		return rec.Code, rec.Body.String()
	}
	rating := func(i int) string {
		all, _ := getRuns(t, h, "?since="+since+"&until="+url.QueryEscape(time.Now().Add(time.Minute).Format(time.RFC3339Nano)))
		for _, row := range all.Runs {
			if row.Key == "session:"+outcomeSession(i) && row.Rating != nil {
				raw, _ := json.Marshal(row.Rating)
				return strings.Split(string(raw), `,"updated_at"`)[0]
			}
		}
		return ""
	}
	expect := func(i, code int, fields, want string) {
		t.Helper()
		if got, body := post(i, fields); got != code {
			t.Errorf("%s: code=%d want %d: %s", fields, got, code, body)
		}
		if got := rating(1); got != want {
			t.Errorf("after %s: %s want %s", fields, got, want)
		}
	}

	expect(1, 200, `,"rating":"good","labels":["fast"],"note":"First"`, `{"rating":"good","labels":["fast"],"note":"First"`)
	expect(1, 200, `,"rating":"bad","note":"Private words"`, `{"rating":"bad","note":"Private words"`)
	const stored = `{"rating":"bad","note":"Private words"`
	expect(1, 400, `,"rating":"maybe"`, stored)
	expect(1, 400, `,"note":"ghp_`+strings.Repeat("aB3dE6", 6)+`"`, stored)
	expect(1, 400, `,"note":`, stored)
	expect(9, 404, `,"rating":"good"`, stored)
	if all, _ := getRuns(t, h, "?since="+since); all.Outcome.Rated != 1 || all.Outcome.Good != 0 {
		t.Errorf("outcome: %+v", all.Outcome)
	}

	as := func(scope traces.SecurityContext, f func()) {
		h.SetTraceScopeResolver(func(*http.Request) *traces.SecurityContext { return &scope })
		defer h.SetTraceScopeResolver(nil)
		f()
	}
	for _, scope := range []traces.SecurityContext{{RedactPayloads: true}, {AllowedRepos: []string{"example/one"}}} {
		as(scope, func() {
			expect(1, 200, `,"rating":"good"`, `{"rating":"good","note_hidden":true`)
			expect(1, 403, `,"rating":"good","note":"New"`, `{"rating":"good","note_hidden":true`)
			expect(1, 403, `,"rating":"good","labels":["new"]`, `{"rating":"good","note_hidden":true`)
			if _, raw := getRuns(t, h, "?since="+since); strings.Contains(raw, "Private words") {
				t.Errorf("scope %+v reads the note", scope)
			}
			if _, body := post(1, `,"rating":"good"`); strings.Contains(body, "Private words") {
				t.Errorf("scope %+v reads the note in the answer: %s", scope, body)
			}
			expect(1, 200, ``, `{"note_hidden":true`) // removes only what it can see
		})
	}
	if got := rating(1); got != `{"note":"Private words"` {
		t.Errorf("a caller without access changed the note: %s", got)
	}

	for _, i := range []int{3, 4} {
		if code, body := post(i, `,"note":"Private words"`); code != 200 {
			t.Fatalf("%d %s", code, body)
		}
	}

	// Nobody can rate, or find out about, a run that is not in the own list.
	for _, c := range []struct {
		scope traces.SecurityContext
		own   int
	}{
		{traces.SecurityContext{AllowedRepos: []string{"example/one"}}, 1},
		{traces.SecurityContext{TenantID: "tenant-a"}, 3},
		{traces.SecurityContext{ACLGroups: []string{"team"}}, 4},
	} {
		as(c.scope, func() {
			if code, body := post(2, `,"rating":"good"`); code != 404 {
				t.Errorf("scope %+v rated another run: %d %s", c.scope, code, body)
			}
			if code, body := post(c.own, `,"rating":"good"`); code != 200 {
				t.Errorf("scope %+v: %d %s", c.scope, code, body)
			}
			if code, _ := post(c.own, `,"note":"New"`); code != 403 {
				t.Errorf("scope %+v changed the note: %d", c.scope, code)
			}
			if got, raw := getRuns(t, h, "?since="+since); strings.Contains(raw, "Private words") || got.Outcome.TextAllowed {
				t.Errorf("scope %+v reads the note: %s", c.scope, raw)
			}
		})
	}

	// The traces are gone, the rating stays.
	expect(1, 200, `,"rating":"good"`, `{"rating":"good"`)
	empty, err := traces.OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), traces.TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	h.SetTraceStore(empty)
	if rating(1) != "" {
		t.Error("the run should not be listed")
	}
	if _, err := md.ControlStore().Coord().TouchPresence(ctx, coord.TouchPresenceInput{AgentID: "agent", SessionID: outcomeSession(1), Repo: "example/one"}); err != nil {
		t.Fatal(err)
	}
	until = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
	if got := rating(1); got != `{"rating":"good"` {
		t.Errorf("kept: %q", got)
	}
	expect(1, 200, ``, "")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/runs/rating", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	NewStandalone(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/runs/rating", strings.NewReader(`{"key":"session:x"}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("standalone: %d", rec.Code)
	}
}
