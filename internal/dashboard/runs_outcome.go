package dashboard

import (
	"cmp"
	"context"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// openAfterRun is how long after a run its pull request can be opened.
const openAfterRun = int64(7 * 24 * 3600)

// Limits of one request. Tests lower them.
var (
	maxRunTurns     = 5000 // registered turns, for all runs
	maxRunPullsRepo = 2000 // pull requests of one repo
	maxRunPulls     = 5000 // of all repos
)

// Why a link is not certain.
const (
	severalPulls   = "several_pull_requests"
	taskRefOnly    = "task_ref_only"
	closeTimeUnset = "close_time_not_known"
	notAllRead     = "not_all_read"
)

// runLink is a pull request that a run belongs to, or may belong to.
type runLink struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	URL     string `json:"url,omitempty"`
	State   string `json:"state"` // open | closed | merged | reverted
	Certain bool   `json:"certain"`
	Reason  string `json:"reason,omitempty"` // set when not certain; no number counts the link then

	// Of the newest completed auto review; left out when there is none.
	Findings         *int `json:"findings,omitempty"`
	FindingsOutdated bool `json:"findings_outdated,omitempty"` // it was for an older commit

	slug, headSHA string
}

// runRating is a stored rating as the caller may see it.
type runRating struct {
	Rating     string   `json:"rating,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	Note       string   `json:"note,omitempty"`
	TextHidden bool     `json:"note_hidden,omitempty"` // it has labels or a note that the caller may not see
	UpdatedAt  int64    `json:"updated_at"`
}

// runOutcome sums up all runs that match the filters, not only those of the page.
type runOutcome struct {
	Rated int `json:"rated"`
	Good  int `json:"good"`

	// Only certain links count.
	MergedPRs             int      `json:"merged_prs"`
	MergedRuns            int      `json:"merged_runs"`
	MergedRunsWithoutCost int      `json:"merged_runs_without_cost"`
	MergedCostUSD         *float64 `json:"merged_cost_usd,omitempty"` // left out when no cost is known
	CostEstimated         bool     `json:"cost_estimated,omitempty"`
	Partial               bool     `json:"partial,omitempty"` // the cost per pull request can be too low or too high

	ReposWithoutPRs int         `json:"repos_without_prs,omitempty"` // runs registered a branch in them, but they have no GitHub data here
	TextAllowed     bool        `json:"text_allowed"`                // the caller may see and change labels and notes
	Sources         []runSource `json:"sources"`                     // pull_requests, ratings, reviews
}

// scopeShowsRatingText: labels and notes are free text like titles, and like agents
// they have no tenant or access groups.
func scopeShowsRatingText(scope *traces.SecurityContext) bool {
	return scopeShowsTitles(scope) && !scopeHidesCoordination(scope)
}

func newRunRating(r coord.RunRating, scope *traces.SecurityContext) *runRating {
	out := &runRating{Rating: r.Rating, Labels: r.Labels, Note: r.Note, UpdatedAt: r.UpdatedAt}
	if !scopeShowsRatingText(scope) && (out.Note != "" || len(out.Labels) > 0) {
		out.Labels, out.Note, out.TextHidden = nil, "", true
	}
	return out
}

// addOutcomes puts links and ratings on the runs and sums them up.
func (h *Handler) addOutcomes(ctx context.Context, scope *traces.SecurityContext, rows []*runRow, src *runSources) *runOutcome {
	out := &runOutcome{TextAllowed: scopeShowsRatingText(scope)}
	ratings, ratingsState := h.readRatings(rows)
	for _, r := range rows {
		if rating, ok := ratings[r.Key]; ok {
			r.Rating = newRunRating(rating, scope)
			if rating.Rating != "" {
				out.Rated++
			}
			if rating.Rating == coord.RunRatingGood {
				out.Good++
			}
		}
	}
	state := h.linkRuns(ctx, scope, rows, out)
	out.Sources = []runSource{{Name: "pull_requests", State: state}, {Name: "ratings", State: ratingsState}}
	out.addMergedCost(rows)
	out.Partial = out.MergedRunsWithoutCost > 0 || state == "partial" || state == "failed"
	for _, s := range src.states {
		out.Partial = out.Partial || s.State == "partial" || s.State == "failed"
	}
	return out
}

// readRatings returns the ratings of the runs by key, and the state of the source.
func (h *Handler) readRatings(rows []*runRow) (map[string]coord.RunRating, string) {
	svc := h.coordService()
	if svc == nil {
		return nil, "missing"
	}
	keys := make(map[string]bool, len(rows))
	for _, r := range rows {
		keys[r.Key] = true
	}
	ratings, err := svc.RunRatings(func(key string) bool { return keys[key] })
	if err != nil {
		return nil, "failed"
	}
	return ratings, "complete"
}

func (o *runOutcome) addMergedCost(rows []*runRow) {
	merged := make(map[string]bool)
	cost, known := 0.0, false
	for _, r := range rows {
		counts := false
		for _, l := range r.Links {
			if l.Certain && l.State == "merged" {
				merged[l.key()] = true
				counts = true
			}
		}
		if !counts {
			continue
		}
		o.MergedRuns++
		if r.CostUSD == nil {
			o.MergedRunsWithoutCost++
			continue
		}
		cost, known = cost+*r.CostUSD, true
		o.CostEstimated = o.CostEstimated || r.CostEstimated
	}
	o.MergedPRs = len(merged)
	if known {
		o.MergedCostUSD = &cost
	}
}

func (l *runLink) key() string { return strings.ToLower(l.Repo) + "#" + strconv.Itoa(l.Number) }

// runClaim is what a run says about its pull request: the branch it registered, or a
// number in its task reference.
type runClaim struct {
	row        *runRow
	repo       string // the mounted repo
	branch     string
	number     int
	start, end int64 // the time of the run
}

// linkRuns links the runs to pull requests and returns how much of them was read.
func (h *Handler) linkRuns(ctx context.Context, scope *traces.SecurityContext, rows []*runRow, out *runOutcome) string {
	if h.md == nil || h.md.ControlStore() == nil {
		return "missing"
	}
	if scopeHidesCoordination(scope) {
		return "hidden"
	}
	var ids []string
	for _, r := range rows {
		sessionID, ok := strings.CutPrefix(r.Key, "session:")
		if !ok {
			continue
		}
		// Turns are found by the exact spelling.
		have := []string{sessionID}
		for _, id := range []string{r.SessionID, r.TraceSessionID, r.MCPSessionID} {
			if id = strings.TrimSpace(id); id != "" && !slices.Contains(have, id) {
				have = append(have, id)
			}
		}
		ids = append(ids, have...)
	}
	work, err := h.md.ControlStore().ListSessionWork(ctx, ids, maxRunTurns)
	if err != nil {
		return "failed"
	}
	state := "complete"
	if len(work.Unread) > 0 {
		state = "partial"
	}

	repos := newPullRepos(h.md, scope)
	var claims []*runClaim
	for _, r := range rows {
		sessionID, _ := strings.CutPrefix(r.Key, "session:")
		claims = append(claims, repos.claims(r, work.BySession[sessionID])...)
	}
	switch repos.read(ctx, claims) {
	case "failed":
		return "failed"
	case "partial":
		state = "partial"
	}
	out.ReposWithoutPRs = len(repos.missing)
	for _, c := range claims {
		repos.byName[c.repo].link(c)
	}
	for _, r := range rows {
		slices.SortFunc(r.Links, func(a, b *runLink) int {
			if a.Certain != b.Certain {
				if a.Certain {
					return -1
				}
				return 1
			}
			return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(b.Number, a.Number))
		})
	}
	return state
}

// pullRepos finds and reads the repos that runs name.
type pullRepos struct {
	md      *daemon.MultiDaemon
	scope   *traces.SecurityContext
	found   map[string]*pullRepo // by the name that a run used; nil when there is none
	byName  map[string]*pullRepo
	missing map[string]bool
}

type pullRepo struct {
	name     string
	slug     string // on GitHub
	engine   *search.Engine
	since    int64
	list     search.PullRequestList
	byBranch map[string][]*search.PullRequest
	byNumber map[int]*search.PullRequest
	reverted map[int]bool
}

func newPullRepos(md *daemon.MultiDaemon, scope *traces.SecurityContext) *pullRepos {
	return &pullRepos{md: md, scope: scope, found: make(map[string]*pullRepo), byName: make(map[string]*pullRepo), missing: make(map[string]bool)}
}

// find returns the mounted repo with this name, or nil when the caller may not see it
// or there is no GitHub data for it.
func (p *pullRepos) find(name string) *pullRepo {
	repo, ok := p.found[name]
	if ok {
		return repo
	}
	defer func() { p.found[name] = repo }()
	canonical := p.md.CanonicalRepoName(name)
	if canonical == "" || !scopeAllowsRepo(p.scope, canonical) {
		return nil
	}
	mr, err := p.md.GetRepo(canonical)
	if err != nil || !scopeAllowsRepo(p.scope, mr.Name) {
		return nil
	}
	if repo = p.byName[mr.Name]; repo != nil {
		return repo
	}
	cfg, engine := mr.ActiveConfig(), mr.ActiveEngine()
	if cfg.DisableGitHub || strings.TrimSpace(cfg.GitHubRepo) == "" || engine == nil {
		return nil
	}
	repo = &pullRepo{name: mr.Name, slug: strings.TrimSpace(cfg.GitHubRepo), engine: engine, since: math.MaxInt64}
	p.byName[mr.Name] = repo
	return repo
}

// isDefaultBranch: many runs are on such a branch, so it says nothing about one.
func isDefaultBranch(name string) bool {
	switch strings.ToLower(name) {
	case "main", "master", "trunk", "develop", "head":
		return true
	}
	return false
}

var taskPullRe = regexp.MustCompile(`(?i)(?:\bgithub\.com/([\w.-]+/[\w.-]+)/pull/|(?:([\w.-]+/[\w.-]+))?#(?:PR-)?)(\d+)\b`)

// claims returns what a run says about its pull requests, each branch and number once.
func (p *pullRepos) claims(r *runRow, work []telemetry.SessionWork) []*runClaim {
	var out []*runClaim
	add := func(repo *pullRepo, branch string, number int, w telemetry.SessionWork) {
		if repo == nil {
			return
		}
		// The period can start or end inside the run. A turn shows that the run was
		// there at that time too.
		start, end := w.FirstAt, max(w.LastAt, r.LastActivityAt)
		if r.FirstActivityAt > 0 {
			start = min(start, r.FirstActivityAt)
		}
		repo.since = min(repo.since, start)
		for _, c := range out {
			if c.repo == repo.name && c.branch == branch && c.number == number {
				c.start, c.end = min(c.start, start), max(c.end, end)
				return
			}
		}
		out = append(out, &runClaim{row: r, repo: repo.name, branch: branch, number: number, start: start, end: end})
	}
	for _, w := range work {
		if branch := strings.TrimPrefix(w.Branch, "refs/heads/"); branch != "" && !isDefaultBranch(branch) {
			repo := p.find(w.Repo)
			if repo == nil && scopeAllowsRepo(p.scope, w.Repo) {
				p.missing[strings.ToLower(w.Repo)] = true
			}
			add(repo, branch, 0, w)
		}
		for _, m := range taskPullRe.FindAllStringSubmatch(w.TaskRef, -1) {
			if number, err := strconv.Atoi(m[3]); err == nil {
				add(p.find(cmp.Or(m[1], m[2], w.Repo)), "", number, w)
			}
		}
	}
	return out
}

// read loads the pull requests of every claimed repo.
func (p *pullRepos) read(ctx context.Context, claims []*runClaim) string {
	state, left := "complete", maxRunPulls
	for _, c := range claims {
		repo := p.byName[c.repo]
		if repo.byNumber != nil {
			continue
		}
		list, err := repo.engine.PullRequestsSince(ctx, repo.since, min(left, maxRunPullsRepo))
		if err != nil {
			return "failed"
		}
		left -= len(list.Items)
		if !list.Synced {
			p.missing[strings.ToLower(repo.name)] = true
		}
		if list.CompleteSince > repo.since {
			state = "partial"
		}
		repo.index(list, func(name string) bool {
			return strings.EqualFold(name, repo.slug) || strings.EqualFold(p.md.CanonicalRepoName(name), repo.name)
		})
	}
	return state
}

func (repo *pullRepo) index(list search.PullRequestList, isRepo func(name string) bool) {
	repo.list = list
	repo.byBranch = make(map[string][]*search.PullRequest)
	repo.byNumber = make(map[int]*search.PullRequest, len(list.Items))
	repo.reverted = make(map[int]bool)
	var merged []*search.PullRequest
	for _, pr := range list.Items {
		repo.byNumber[pr.Number] = pr
		repo.byBranch[pr.HeadRefName] = append(repo.byBranch[pr.HeadRefName], pr)
		if pr.State == "merged" && len(pr.Reverts) > 0 {
			merged = append(merged, pr)
		}
	}
	// A revert that was itself reverted does not count. Only a later merge can revert,
	// so from the newest on each one is decided before it is used, and there is no cycle.
	slices.SortFunc(merged, func(a, b *search.PullRequest) int { return cmp.Compare(b.MergedAt, a.MergedAt) })
	for _, pr := range merged {
		if repo.reverted[pr.Number] {
			continue
		}
		for _, ref := range pr.Reverts {
			target := repo.byNumber[ref.Number]
			if target != nil && target.State == "merged" && target.MergedAt < pr.MergedAt && (ref.Repo == "" || isRepo(ref.Repo)) {
				repo.reverted[ref.Number] = true
			}
		}
	}
}

// link adds the pull requests that fit the claim to its run.
func (repo *pullRepo) link(c *runClaim) {
	var fits []*search.PullRequest
	if c.branch != "" {
		for _, pr := range repo.byBranch[c.branch] {
			if wasOpen(pr, c) {
				fits = append(fits, pr)
			}
		}
	} else if pr := repo.byNumber[c.number]; pr != nil && wasOpen(pr, c) {
		fits = append(fits, pr)
	}
	for _, pr := range fits {
		link := &runLink{Repo: repo.name, Number: pr.Number, URL: pr.URL, State: pr.State, slug: repo.slug, headSHA: pr.HeadSHA}
		if repo.reverted[pr.Number] {
			link.State = "reverted"
		}
		switch {
		case c.branch == "":
			link.Reason = taskRefOnly
		case len(fits) > 1:
			link.Reason = severalPulls
		case c.start < repo.list.CompleteSince && repo.list.CompleteSince > repo.since:
			link.Reason = notAllRead
		case pr.State == "closed" && c.start > pr.CreatedAt:
			link.Reason = closeTimeUnset
		default:
			link.Certain = true
		}
		c.row.addLink(link)
	}
}

// wasOpen reports whether the pull request was open between the start of the run and
// openAfterRun after its end, and the run started before it was merged or closed.
func wasOpen(pr *search.PullRequest, c *runClaim) bool {
	if pr.CreatedAt > c.end+openAfterRun {
		return false
	}
	switch pr.State {
	case "merged":
		return c.start < pr.MergedAt
	case "closed":
		return c.start < pr.UpdatedAt // it was closed then or earlier
	}
	return true
}

func (r *runRow) addLink(link *runLink) {
	for i, have := range r.Links {
		if have.key() == link.key() {
			if link.Certain {
				r.Links[i] = link
			}
			return
		}
	}
	r.Links = append(r.Links, link)
}

// addFindings puts the result of the newest review on the links of a page.
func (h *Handler) addFindings(page []*runRow, out *runOutcome) {
	bySlug := make(map[string][]*runLink)
	for _, r := range page {
		for _, l := range r.Links {
			bySlug[l.slug] = append(bySlug[l.slug], l)
		}
	}
	src := runSource{Name: "reviews", State: "complete"}
	if h.md == nil || h.md.AutoReviewStore() == nil {
		src.State = "missing"
	}
	for slug, links := range bySlug {
		if src.State != "complete" {
			break
		}
		var numbers []int
		for _, l := range links {
			numbers = append(numbers, l.Number)
		}
		results, err := h.md.AutoReviewStore().NewestResults(slug, numbers)
		if err != nil {
			src.State = "failed"
			break
		}
		for _, l := range links {
			if res, ok := results[l.Number]; ok {
				l.Findings = &res.Findings
				l.FindingsOutdated = !strings.EqualFold(res.HeadSHA, l.headSHA)
			}
		}
	}
	out.Sources = append(out.Sources, src)
}
