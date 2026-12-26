package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// MultiSyncController is implemented by *daemon.MultiDaemon to expose unified
// multi-repo status and all-repo sync operations.
type MultiSyncController interface {
	MultiStatus() daemon.MultiStatusReport
	TriggerSyncAll(ctx context.Context, doRepo, doGitHub, doMaintain bool) (daemon.MultiSyncResult, error)
}

// DynamicMultiController extends MultiSyncController with live dynamic repository
// registration, removal, default_repo resolution, and TreeDB telemetry access.
type DynamicMultiController interface {
	MultiSyncController
	Repos() []*daemon.MountedRepo
	DefaultRepo() string
	AllowRepoAdmin() bool
	CanonicalRepoName(raw string) string
	RepoAliasesFor(raw string) []string
	RegisterRepo(ctx context.Context, req daemon.RegisterRepoRequest) (daemon.RegisterRepoResult, error)
	RemoveRepo(ctx context.Context, name string, force, deleteData bool) error
	ControlStore() *telemetry.ControlStore
	GlobalMemory() *memory.Service
	TraceStore() *traces.TraceStore
}

// RepoTarget binds a named repository's Store, Search Engine, Memory Service, and optional SyncController.
type RepoTarget struct {
	Name    string
	Aliases []string
	Store   *store.Store
	Engine  *search.Engine
	Memory  *memory.Service
	Ctrl    SyncController
}

// NewMulti creates an MCP Server that routes queries across multiple mounted repositories.
func NewMulti(targets []RepoTarget, multiCtrl MultiSyncController) (*Server, error) {
	if len(targets) == 0 {
		return nil, errors.New("mcpserver: at least one repository target is required")
	}
	norm := make([]RepoTarget, 0, len(targets))
	byLower := make(map[string]int, len(targets))
	for _, t := range targets {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			return nil, errors.New("mcpserver: target name is required")
		}
		if t.Store == nil {
			return nil, fmt.Errorf("mcpserver: store is nil for target %q", name)
		}
		lower := strings.ToLower(name)
		if _, dup := byLower[lower]; dup {
			return nil, fmt.Errorf("mcpserver: duplicate target %q", name)
		}
		eng := t.Engine
		if eng == nil {
			eng = search.NewEngine(t.Store)
		}
		memSvc := t.Memory
		if memSvc == nil {
			memSvc = memory.NewService(t.Store)
		}
		byLower[lower] = len(norm)
		var aliases []string
		if len(t.Aliases) > 0 {
			aliases = append([]string(nil), t.Aliases...)
		}
		norm = append(norm, RepoTarget{
			Name:    name,
			Aliases: aliases,
			Store:   t.Store,
			Engine:  eng,
			Memory:  memSvc,
			Ctrl:    t.Ctrl,
		})
	}
	srv := &Server{
		store:     norm[0].Store,
		engine:    norm[0].Engine,
		mem:       norm[0].Memory,
		ctrl:      norm[0].Ctrl,
		multiMode: true,
		targets:   norm,
		byLower:   byLower,
		multiCtrl: multiCtrl,
	}
	if dyn, ok := multiCtrl.(DynamicMultiController); ok {
		srv.dynCtrl = dyn
	}
	srv.refreshRepoEntriesLocked()
	return srv, nil
}

// NewMultiFromDaemon is a convenience constructor wiring a *daemon.MultiDaemon into an MCP Server.
func NewMultiFromDaemon(md *daemon.MultiDaemon) (*Server, error) {
	if md == nil {
		return nil, errors.New("mcpserver: multi-daemon is nil")
	}
	mounted := md.Repos()
	targets := make([]RepoTarget, 0, len(mounted))
	for _, mr := range mounted {
		targets = append(targets, RepoTarget{
			Name:    mr.Name,
			Aliases: mr.SnapshotAliases(),
			Store:   mr.ActiveStore(),
			Engine:  mr.ActiveEngine(),
			Memory:  mr.ActiveMemory(),
			Ctrl:    mr.Daemon,
		})
	}
	return NewMulti(targets, md)
}

type repoSelector struct {
	Repo  string   `json:"repo,omitempty"`
	Repos []string `json:"repos,omitempty"`
}

func (s *Server) allTargets() []RepoTarget {
	if s.dynCtrl != nil {
		mounted := s.dynCtrl.Repos()
		out := make([]RepoTarget, 0, len(mounted))
		for _, mr := range mounted {
			out = append(out, RepoTarget{
				Name:    mr.Name,
				Aliases: mr.SnapshotAliases(),
				Store:   mr.ActiveStore(),
				Engine:  mr.ActiveEngine(),
				Memory:  mr.ActiveMemory(),
				Ctrl:    mr.Daemon,
			})
		}
		return out
	}
	if len(s.targets) > 0 {
		out := make([]RepoTarget, len(s.targets))
		for i, t := range s.targets {
			if t.Ctrl != nil {
				if rp, ok := t.Ctrl.(interface{ Store() *store.Store }); ok {
					t.Store = rp.Store()
				}
				if rp, ok := t.Ctrl.(interface{ Engine() *search.Engine }); ok {
					t.Engine = rp.Engine()
				}
				if rp, ok := t.Ctrl.(interface{ Memory() *memory.Service }); ok {
					t.Memory = rp.Memory()
				}
			}
			out[i] = t
		}
		return out
	}
	st := s.activeStore()
	eng := s.activeEngine()
	memSvc := s.activeMemory()
	name := ""
	if st != nil {
		cfg := st.Config()
		if strings.TrimSpace(cfg.GitHubRepo) != "" {
			name = strings.TrimSpace(cfg.GitHubRepo)
		} else {
			name = cfg.RepoDir
		}
	} else if s.ctrl != nil {
		rep := s.ctrl.Status()
		if strings.TrimSpace(rep.GitHubRepo) != "" {
			name = strings.TrimSpace(rep.GitHubRepo)
		} else {
			name = rep.RepoDir
		}
	}
	return []RepoTarget{{
		Name:   name,
		Store:  st,
		Engine: eng,
		Memory: memSvc,
		Ctrl:   s.ctrl,
	}}
}

func (s *Server) hasAnyEmbedder() bool {
	for _, t := range s.allTargets() {
		if t.Store != nil && t.Store.HasEmbedder() {
			return true
		}
	}
	return false
}

func (s *Server) availableRepoNames() []string {
	targets := s.allTargets()
	names := make([]string, 0, len(targets))
	for _, t := range targets {
		names = append(names, t.Name)
	}
	return names
}

type repoCanonicalEntry struct {
	Name       string
	Aliases    []string
	GitHubRepo string
}

func snapshotRepoCanonicalEntries(targets []RepoTarget) []repoCanonicalEntry {
	if len(targets) == 0 {
		return nil
	}
	entries := make([]repoCanonicalEntry, 0, len(targets))
	for _, t := range targets {
		name := strings.TrimSpace(t.Name)
		gh := ""
		if t.Store != nil {
			gh = strings.TrimSpace(t.Store.Config().GitHubRepo)
		}
		if name == "" && gh == "" {
			continue
		}
		var aliases []string
		if len(t.Aliases) > 0 {
			aliases = append([]string(nil), t.Aliases...)
		}
		entries = append(entries, repoCanonicalEntry{
			Name:       name,
			Aliases:    aliases,
			GitHubRepo: gh,
		})
	}
	return entries
}

func canonicalRepoFromEntries(entries []repoCanonicalEntry, raw string) (string, *repoCanonicalEntry) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.EqualFold(trimmed, "global") {
		return "global", nil
	}
	if len(entries) == 0 {
		return trimmed, nil
	}
	lower := strings.ToLower(trimmed)
	suffix := "/" + lower
	var aliasMatch *repoCanonicalEntry
	aliasAmbig := false
	var ghMatch *repoCanonicalEntry
	ghAmbig := false
	var suffixMatch *repoCanonicalEntry
	suffixAmbig := false
	var ghSuffixMatch *repoCanonicalEntry
	ghSuffixAmbig := false
	for i := range entries {
		e := &entries[i]
		nameLow := strings.ToLower(e.Name)
		if nameLow != "" && nameLow == lower {
			return e.Name, e
		}
		aliasExact := false
		suffixHit := nameLow != "" && strings.HasSuffix(nameLow, suffix)
		for _, a := range e.Aliases {
			al := strings.ToLower(strings.TrimSpace(a))
			if al == "" {
				continue
			}
			if al == lower {
				aliasExact = true
			}
			if !suffixHit && strings.HasSuffix(al, suffix) {
				suffixHit = true
			}
		}
		if aliasExact {
			if aliasMatch != nil && aliasMatch != e {
				aliasAmbig = true
			} else {
				aliasMatch = e
			}
		}
		if suffixHit {
			if suffixMatch != nil && suffixMatch != e {
				suffixAmbig = true
			} else {
				suffixMatch = e
			}
		}
		ghLow := strings.ToLower(e.GitHubRepo)
		if ghLow != "" {
			if ghLow == lower {
				if ghMatch != nil && ghMatch != e {
					ghAmbig = true
				} else {
					ghMatch = e
				}
			}
			if strings.HasSuffix(ghLow, suffix) {
				if ghSuffixMatch != nil && ghSuffixMatch != e {
					ghSuffixAmbig = true
				} else {
					ghSuffixMatch = e
				}
			}
		}
	}
	if aliasMatch != nil {
		if aliasAmbig {
			return trimmed, nil
		}
		return aliasMatch.Name, aliasMatch
	}
	if ghMatch != nil {
		if ghAmbig {
			return trimmed, nil
		}
		if ghMatch.Name != "" {
			return ghMatch.Name, ghMatch
		}
		return ghMatch.GitHubRepo, ghMatch
	}
	if suffixMatch != nil {
		if suffixAmbig {
			return trimmed, nil
		}
		if suffixMatch.Name != "" {
			return suffixMatch.Name, suffixMatch
		}
		return suffixMatch.GitHubRepo, suffixMatch
	}
	if ghSuffixMatch != nil && !ghSuffixAmbig {
		if ghSuffixMatch.Name != "" {
			return ghSuffixMatch.Name, ghSuffixMatch
		}
		return ghSuffixMatch.GitHubRepo, ghSuffixMatch
	}
	return trimmed, nil
}

func repoAliasesFromEntries(entries []repoCanonicalEntry, raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.EqualFold(trimmed, "global") {
		return []string{"global"}
	}
	_, matched := canonicalRepoFromEntries(entries, trimmed)
	if matched == nil {
		return []string{trimmed}
	}
	seen := make(map[string]struct{}, 4+len(matched.Aliases))
	out := make([]string, 0, 4+len(matched.Aliases))
	addIfUnique := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		k := strings.ToLower(v)
		// Never allow a mounted repo (e.g. "team/global") to absorb the
		// reserved cross-repo "global" namespace into its alias set.
		if k == "global" {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		// Only include names/aliases that resolve uniquely back to matched under
		// canonicalRepoFromEntries precedence so colliding or ambiguous aliases
		// never leak another repository's records.
		if _, resolved := canonicalRepoFromEntries(entries, v); resolved != matched {
			return
		}
		seen[k] = struct{}{}
		out = append(out, v)
	}
	addWithSuffix := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		addIfUnique(v)
		if idx := strings.LastIndex(v, "/"); idx >= 0 && idx+1 < len(v) {
			addIfUnique(v[idx+1:])
		}
	}
	addWithSuffix(matched.Name)
	for _, a := range matched.Aliases {
		addWithSuffix(a)
	}
	addWithSuffix(matched.GitHubRepo)
	addIfUnique(trimmed)
	return out
}

// refreshRepoEntriesLocked atomically publishes the server's static/single-repo
// canonical entry snapshot so canonicalRepoName and repoAliasesFor stay live
// across SwapStore without acquiring s.runtimeMu. Caller must hold s.runtimeMu
// (or be in a constructor before publication).
func (s *Server) refreshRepoEntriesLocked() {
	if s == nil || s.dynCtrl != nil {
		return
	}
	entries := snapshotRepoCanonicalEntries(s.allTargets())
	s.repoEntries.Store(&entries)
}

func (s *Server) loadStaticRepoEntries() []repoCanonicalEntry {
	if s == nil {
		return nil
	}
	if ptr := s.repoEntries.Load(); ptr != nil {
		return *ptr
	}
	return nil
}

// canonicalRepoNameLocked resolves raw to its canonical mounted repo name without
// substituting default_repo on empty input. Caller must hold s.runtimeMu.RLock().
func (s *Server) canonicalRepoNameLocked(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "global") {
		return "global"
	}
	if s == nil {
		return trimmed
	}
	if s.dynCtrl != nil {
		return s.dynCtrl.CanonicalRepoName(trimmed)
	}
	entries := s.loadStaticRepoEntries()
	if len(entries) == 0 {
		entries = snapshotRepoCanonicalEntries(s.allTargets())
	}
	canon, _ := canonicalRepoFromEntries(entries, trimmed)
	return canon
}

// canonicalRepoName resolves raw to its canonical mounted repo name safely from
// any context (with or without s.runtimeMu held, including coord callbacks,
// recordToolTelemetry, and serveMCPSSE). Empty input always returns "".
func (s *Server) canonicalRepoName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "global") {
		return "global"
	}
	if s == nil {
		return trimmed
	}
	if s.dynCtrl != nil {
		return s.dynCtrl.CanonicalRepoName(trimmed)
	}
	entries := s.loadStaticRepoEntries()
	canon, _ := canonicalRepoFromEntries(entries, trimmed)
	return canon
}

// repoAliasesFor returns the deduplicated canonical + unambiguous alias keys for
// raw safely from any context (with or without s.runtimeMu held).
func (s *Server) repoAliasesFor(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.EqualFold(trimmed, "global") {
		return []string{"global"}
	}
	if s == nil {
		return []string{trimmed}
	}
	if s.dynCtrl != nil {
		return s.dynCtrl.RepoAliasesFor(trimmed)
	}
	entries := s.loadStaticRepoEntries()
	return repoAliasesFromEntries(entries, trimmed)
}

type repoActivityNoter interface {
	NoteRepoActivity(name string)
}

func (s *Server) noteRepoActivity(name string) {
	if s == nil || s.dynCtrl == nil {
		return
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || strings.EqualFold(trimmed, "global") {
		return
	}
	if noter, ok := s.dynCtrl.(repoActivityNoter); ok {
		noter.NoteRepoActivity(trimmed)
	}
}

func (s *Server) resolveOneTarget(requested string) (RepoTarget, error) {
	t, err := s.resolveOneTargetRaw(requested)
	if err != nil {
		return RepoTarget{}, err
	}
	s.noteRepoActivity(t.Name)
	return t, nil
}

func (s *Server) resolveOneTargetRaw(requested string) (RepoTarget, error) {
	targets := s.allTargets()
	req := strings.TrimSpace(requested)
	if req == "" {
		if len(targets) == 1 {
			return targets[0], nil
		}
		if s.dynCtrl != nil {
			if def := strings.TrimSpace(s.dynCtrl.DefaultRepo()); def != "" {
				req = def
			}
		}
		if req == "" {
			return RepoTarget{}, fmt.Errorf("repo is required in multi-repo mode; available repos: %s", strings.Join(s.availableRepoNames(), ", "))
		}
	}
	lower := strings.ToLower(req)
	if s.dynCtrl == nil && s.byLower != nil {
		if idx, ok := s.byLower[lower]; ok && idx < len(targets) {
			return targets[idx], nil
		}
	}
	// Resolution precedence:
	// 1. Exact case-insensitive primary name.
	// 2. Exact case-insensitive alias.
	// 3. Exact case-insensitive GitHubRepo.
	// 4. Unambiguous "/<req>" suffix across primary names and aliases.
	var aliasMatches []RepoTarget
	var ghMatches []RepoTarget
	var suffixMatches []RepoTarget
	suffix := "/" + lower
	for _, t := range targets {
		tl := strings.ToLower(t.Name)
		if tl == lower {
			return t, nil
		}
		aliasExact := false
		suffixMatched := strings.HasSuffix(tl, suffix)
		for _, alias := range t.Aliases {
			al := strings.ToLower(strings.TrimSpace(alias))
			if al == "" {
				continue
			}
			if al == lower {
				aliasExact = true
			}
			if !suffixMatched && strings.HasSuffix(al, suffix) {
				suffixMatched = true
			}
		}
		if aliasExact {
			aliasMatches = append(aliasMatches, t)
		}
		if t.Store != nil && strings.EqualFold(strings.TrimSpace(t.Store.Config().GitHubRepo), req) {
			ghMatches = append(ghMatches, t)
		}
		if suffixMatched {
			suffixMatches = append(suffixMatches, t)
		}
	}
	if len(aliasMatches) == 1 {
		return aliasMatches[0], nil
	}
	if len(aliasMatches) > 1 {
		names := make([]string, len(aliasMatches))
		for i, m := range aliasMatches {
			names[i] = m.Name
		}
		return RepoTarget{}, fmt.Errorf("ambiguous repo %q matches %s; specify full name", requested, strings.Join(names, ", "))
	}
	if len(ghMatches) == 1 {
		return ghMatches[0], nil
	}
	if len(ghMatches) > 1 {
		names := make([]string, len(ghMatches))
		for i, m := range ghMatches {
			names[i] = m.Name
		}
		return RepoTarget{}, fmt.Errorf("ambiguous github_repo %q matches %s; specify full repo name", requested, strings.Join(names, ", "))
	}
	if len(suffixMatches) == 1 {
		return suffixMatches[0], nil
	}
	if len(suffixMatches) > 1 {
		names := make([]string, len(suffixMatches))
		for i, m := range suffixMatches {
			names[i] = m.Name
		}
		return RepoTarget{}, fmt.Errorf("ambiguous repo %q matches %s; specify full name", requested, strings.Join(names, ", "))
	}
	return RepoTarget{}, fmt.Errorf("unknown repo %q; available repos: %s", requested, strings.Join(s.availableRepoNames(), ", "))
}

func (s *Server) resolveSearchTargets(sel repoSelector) ([]RepoTarget, error) {
	if strings.TrimSpace(sel.Repo) != "" && len(sel.Repos) > 0 {
		return nil, errors.New("specify either repo or repos, not both")
	}
	if strings.TrimSpace(sel.Repo) != "" {
		t, err := s.resolveOneTarget(sel.Repo)
		if err != nil {
			return nil, err
		}
		return []RepoTarget{t}, nil
	}
	if len(sel.Repos) > 0 {
		seen := make(map[string]struct{}, len(sel.Repos))
		out := make([]RepoTarget, 0, len(sel.Repos))
		for _, r := range sel.Repos {
			t, err := s.resolveOneTargetRaw(r)
			if err != nil {
				return nil, err
			}
			key := strings.ToLower(t.Name)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			s.noteRepoActivity(t.Name)
			out = append(out, t)
		}
		if len(out) == 0 {
			return nil, errors.New("repos list resolved to no targets")
		}
		return out, nil
	}
	return s.allTargets(), nil
}

func (s *Server) globalMemoryTarget() (RepoTarget, bool) {
	if s.dynCtrl != nil {
		if gm := s.dynCtrl.GlobalMemory(); gm != nil {
			return RepoTarget{
				Name:   "global",
				Memory: gm,
			}, true
		}
	}
	return RepoTarget{}, false
}

func (s *Server) resolveMemoryTarget(requestedRepo, namespace string) (RepoTarget, error) {
	t, err := s.resolveMemoryTargetRaw(requestedRepo, namespace)
	if err != nil {
		return RepoTarget{}, err
	}
	s.noteRepoActivity(t.Name)
	return t, nil
}

func (s *Server) resolveMemoryTargetRaw(requestedRepo, namespace string) (RepoTarget, error) {
	req := strings.TrimSpace(requestedRepo)
	ns := strings.TrimSpace(namespace)
	if strings.EqualFold(req, "global") {
		if gt, ok := s.globalMemoryTarget(); ok {
			return gt, nil
		}
		return RepoTarget{}, errors.New("global memory store is not configured (requires multi-repo mode with control_db_dir)")
	}
	if req == "" && strings.EqualFold(ns, "global") {
		if gt, ok := s.globalMemoryTarget(); ok {
			return gt, nil
		}
	}
	return s.resolveOneTargetRaw(req)
}

func (s *Server) resolveMemorySearchTargets(sel repoSelector, namespace string) ([]RepoTarget, error) {
	if strings.TrimSpace(sel.Repo) != "" && len(sel.Repos) > 0 {
		return nil, errors.New("specify either repo or repos, not both")
	}
	if strings.TrimSpace(sel.Repo) != "" {
		t, err := s.resolveMemoryTarget(sel.Repo, namespace)
		if err != nil {
			return nil, err
		}
		return []RepoTarget{t}, nil
	}
	if len(sel.Repos) > 0 {
		seen := make(map[string]struct{}, len(sel.Repos))
		out := make([]RepoTarget, 0, len(sel.Repos))
		for _, r := range sel.Repos {
			t, err := s.resolveMemoryTargetRaw(r, "")
			if err != nil {
				return nil, err
			}
			key := strings.ToLower(t.Name)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			s.noteRepoActivity(t.Name)
			out = append(out, t)
		}
		if len(out) == 0 {
			return nil, errors.New("repos list resolved to no targets")
		}
		return out, nil
	}
	if strings.EqualFold(strings.TrimSpace(namespace), "global") {
		if gt, ok := s.globalMemoryTarget(); ok {
			return []RepoTarget{gt}, nil
		}
	}
	targets := s.allTargets()
	if gt, ok := s.globalMemoryTarget(); ok {
		targets = append(append([]RepoTarget(nil), targets...), gt)
	}
	return targets, nil
}

func (s *Server) runFanOutResponse(
	ctx context.Context,
	targets []RepoTarget,
	topK int,
	failOnAnyErr bool,
	fn func(ctx context.Context, t RepoTarget) (search.Response, error),
) (search.Response, error) {
	if len(targets) == 1 {
		if targets[0].Engine == nil {
			return search.Response{}, errors.New("repository search engine is temporarily unavailable (reopen pending)")
		}
		res, err := fn(ctx, targets[0])
		if err != nil {
			return search.Response{}, err
		}
		if s.multiMode {
			for i := range res.Hits {
				if res.Hits[i].Repo == "" {
					res.Hits[i].Repo = targets[0].Name
				}
			}
		}
		return res, nil
	}

	start := time.Now()
	type partResult struct {
		name string
		res  search.Response
		err  error
	}
	parts := make([]partResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt RepoTarget) {
			defer wg.Done()
			if tgt.Engine == nil {
				parts[idx] = partResult{name: tgt.Name, err: errors.New("repository search engine is temporarily unavailable (reopen pending)")}
				return
			}
			r, err := fn(ctx, tgt)
			parts[idx] = partResult{name: tgt.Name, res: r, err: err}
		}(i, t)
	}
	wg.Wait()

	if topK <= 0 {
		topK = 10
	}
	if topK > 100 {
		topK = 100
	}

	merged := search.Response{
		Snapshots: make([]search.SnapshotInfo, 0, len(targets)),
	}
	var allHits []search.Hit
	var errs []string
	anyChildTruncated := false
	anyBudgetExhausted := false
	totalCandidatesEvaluated := 0
	totalOmittedByParentCap := 0
	totalOmittedByPostFilter := 0
	for _, p := range parts {
		if p.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p.name, p.err))
			continue
		}
		if merged.Query == "" {
			merged.Query = p.res.Query
		}
		if merged.Mode == "" {
			merged.Mode = p.res.Mode
		} else if p.res.Mode != "" && p.res.Mode != merged.Mode {
			merged.Mode = "mixed"
		}
		if p.res.Stats != nil {
			totalCandidatesEvaluated += p.res.Stats.CandidatesEvaluated
			totalOmittedByParentCap += p.res.Stats.OmittedByParentCap
			totalOmittedByPostFilter += p.res.Stats.OmittedByPostFilter
			if p.res.Stats.Truncated {
				anyChildTruncated = true
			}
			if p.res.Stats.CandidateBudgetExhausted {
				anyBudgetExhausted = true
			}
		}
		if p.res.Snapshot != nil {
			snap := *p.res.Snapshot
			if snap.Repo == "" {
				snap.Repo = p.name
			}
			merged.Snapshots = append(merged.Snapshots, snap)
		}
		for _, h := range p.res.Hits {
			h.Repo = p.name
			allHits = append(allHits, h)
		}
		for _, note := range p.res.Notes {
			merged.Notes = append(merged.Notes, fmt.Sprintf("[%s] %s", p.name, note))
		}
	}
	if len(errs) == len(targets) || (failOnAnyErr && len(errs) > 0) {
		return search.Response{}, errors.New(strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		merged.Notes = append(merged.Notes, "partial repo errors: "+strings.Join(errs, "; "))
	}

	sort.SliceStable(allHits, func(i, j int) bool {
		if merged.Mode == "phrase" && allHits[i].ExactLiteralMatch() != allHits[j].ExactLiteralMatch() {
			return allHits[i].ExactLiteralMatch()
		}
		if allHits[i].Score != allHits[j].Score {
			return allHits[i].Score > allHits[j].Score
		}
		if merged.Mode == "indexed_list" && allHits[i].Number != allHits[j].Number {
			return allHits[i].Number > allHits[j].Number
		}
		if allHits[i].Repo != allHits[j].Repo {
			return allHits[i].Repo < allHits[j].Repo
		}
		if allHits[i].Path != allHits[j].Path {
			return allHits[i].Path < allHits[j].Path
		}
		return allHits[i].ID < allHits[j].ID
	})
	truncated := len(allHits) > topK || anyChildTruncated
	if len(allHits) > topK {
		type repoPathKey struct {
			repo string
			path string
		}
		var droppedByFile map[repoPathKey]map[string]struct{}
		if merged.Mode == "phrase" {
			retainedByFile := make(map[repoPathKey]map[string]struct{}, topK)
			for _, h := range allHits[:topK] {
				if h.Source == "repo" && h.Path != "" {
					k := repoPathKey{repo: h.Repo, path: h.Path}
					if retainedByFile[k] == nil {
						retainedByFile[k] = make(map[string]struct{})
					}
					retainedByFile[k][h.ChunkIdentity()] = struct{}{}
				}
			}
			for _, h := range allHits[topK:] {
				if h.Source == "repo" && h.Path != "" {
					k := repoPathKey{repo: h.Repo, path: h.Path}
					ck := h.ChunkIdentity()
					if _, kept := retainedByFile[k][ck]; kept {
						continue
					}
					if droppedByFile == nil {
						droppedByFile = make(map[repoPathKey]map[string]struct{})
					}
					if droppedByFile[k] == nil {
						droppedByFile[k] = make(map[string]struct{})
					}
					droppedByFile[k][ck] = struct{}{}
				}
			}
		}
		allHits = allHits[:topK]
		if len(droppedByFile) > 0 {
			for i := range allHits {
				if allHits[i].Source == "repo" && allHits[i].Path != "" {
					if extra := len(droppedByFile[repoPathKey{repo: allHits[i].Repo, path: allHits[i].Path}]); extra > 0 {
						allHits[i].MoreChunksInFile += extra
					}
				}
			}
		}
	}
	for i := range allHits {
		allHits[i].Rank = i + 1
	}
	merged.Hits = allHits
	merged.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	merged.Stats = &search.ResultStats{
		ReturnedHits:             len(allHits),
		UniqueParents:            search.CountUniqueParents(allHits),
		CandidatesEvaluated:      totalCandidatesEvaluated,
		OmittedByParentCap:       totalOmittedByParentCap,
		OmittedByPostFilter:      totalOmittedByPostFilter,
		Truncated:                truncated,
		CandidateBudgetExhausted: anyBudgetExhausted,
	}
	return merged, nil
}

func (s *Server) runFanOutSymbols(
	ctx context.Context,
	targets []RepoTarget,
	opts search.SymbolOptions,
) (search.SymbolResponse, error) {
	if len(targets) == 1 {
		if targets[0].Engine == nil {
			return search.SymbolResponse{}, errors.New("repository search engine is temporarily unavailable (reopen pending)")
		}
		res, err := targets[0].Engine.SearchSymbols(ctx, opts)
		if err != nil {
			return search.SymbolResponse{}, err
		}
		if s.multiMode {
			for i := range res.Hits {
				if res.Hits[i].Repo == "" {
					res.Hits[i].Repo = targets[0].Name
				}
			}
		}
		return res, nil
	}

	start := time.Now()
	type partResult struct {
		name string
		res  search.SymbolResponse
		err  error
	}
	parts := make([]partResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt RepoTarget) {
			defer wg.Done()
			if tgt.Engine == nil {
				parts[idx] = partResult{name: tgt.Name, err: errors.New("repository search engine is temporarily unavailable (reopen pending)")}
				return
			}
			r, err := tgt.Engine.SearchSymbols(ctx, opts)
			parts[idx] = partResult{name: tgt.Name, res: r, err: err}
		}(i, t)
	}
	wg.Wait()

	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}
	if topK > 100 {
		topK = 100
	}

	merged := search.SymbolResponse{
		Query:     opts.Name,
		Snapshots: make([]search.SnapshotInfo, 0, len(targets)),
	}
	var allHits []search.SymbolHit
	var errs []string
	for _, p := range parts {
		if p.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p.name, p.err))
			continue
		}
		if merged.Query == "" && p.res.Query != "" {
			merged.Query = p.res.Query
		}
		if p.res.Snapshot != nil {
			snap := *p.res.Snapshot
			if snap.Repo == "" {
				snap.Repo = p.name
			}
			merged.Snapshots = append(merged.Snapshots, snap)
		}
		for _, h := range p.res.Hits {
			h.Repo = p.name
			allHits = append(allHits, h)
		}
		for _, note := range p.res.Notes {
			merged.Notes = append(merged.Notes, fmt.Sprintf("[%s] %s", p.name, note))
		}
	}
	if len(errs) == len(targets) || (strings.TrimSpace(opts.Ref) != "" && len(errs) > 0) {
		return search.SymbolResponse{}, errors.New(strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		merged.Notes = append(merged.Notes, "partial repo errors: "+strings.Join(errs, "; "))
	}
	sort.SliceStable(allHits, func(i, j int) bool {
		if allHits[i].Score != allHits[j].Score {
			return allHits[i].Score > allHits[j].Score
		}
		if allHits[i].Repo != allHits[j].Repo {
			return allHits[i].Repo < allHits[j].Repo
		}
		if allHits[i].Path != allHits[j].Path {
			return allHits[i].Path < allHits[j].Path
		}
		return allHits[i].StartLine < allHits[j].StartLine
	})
	if len(allHits) > topK {
		allHits = allHits[:topK]
	}
	for i := range allHits {
		allHits[i].Rank = i + 1
	}
	merged.Hits = allHits
	merged.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return merged, nil
}

func (s *Server) runFanOutMemories(
	ctx context.Context,
	targets []RepoTarget,
	opts memory.RecallOptions,
) (memory.RecallResponse, error) {
	if len(targets) == 1 {
		if targets[0].Memory == nil {
			return memory.RecallResponse{}, errors.New("repository memory service is temporarily unavailable (reopen pending)")
		}
		res, err := targets[0].Memory.Recall(ctx, opts)
		if err != nil {
			return memory.RecallResponse{}, err
		}
		if s.multiMode || targets[0].Name == "global" {
			for i := range res.Memories {
				if res.Memories[i].Repo == "" {
					res.Memories[i].Repo = targets[0].Name
				}
			}
			for i := range res.RelatedEdges {
				if res.RelatedEdges[i].Repo == "" {
					res.RelatedEdges[i].Repo = targets[0].Name
				}
			}
			for i := range res.RelatedMemories {
				if res.RelatedMemories[i].Repo == "" {
					res.RelatedMemories[i].Repo = targets[0].Name
				}
			}
		}
		return res, nil
	}

	start := time.Now()
	type partResult struct {
		name string
		res  memory.RecallResponse
		err  error
	}
	parts := make([]partResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt RepoTarget) {
			defer wg.Done()
			if tgt.Memory == nil {
				parts[idx] = partResult{name: tgt.Name, err: errors.New("repository memory service is temporarily unavailable (reopen pending)")}
				return
			}
			r, err := tgt.Memory.Recall(ctx, opts)
			parts[idx] = partResult{name: tgt.Name, res: r, err: err}
		}(i, t)
	}
	wg.Wait()

	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}
	if topK > 100 {
		topK = 100
	}

	merged := memory.RecallResponse{
		Query:    strings.TrimSpace(opts.Query),
		AsOf:     strings.TrimSpace(opts.AsOf),
		Memories: []memory.MemoryView{},
	}
	all := make([]memory.MemoryView, 0)
	var allEdges []memory.EdgeView
	var allRelated []memory.MemoryView
	seenEdge := make(map[string]struct{})
	seenRel := make(map[string]struct{})
	var errs []string
	var untrustedNotice string
	for _, p := range parts {
		if p.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p.name, p.err))
			continue
		}
		if merged.Mode == "" {
			merged.Mode = p.res.Mode
		} else if p.res.Mode != "" && p.res.Mode != merged.Mode {
			merged.Mode = "mixed"
		}
		if merged.AsOf == "" && p.res.AsOf != "" {
			merged.AsOf = p.res.AsOf
		}
		if untrustedNotice == "" && p.res.UntrustedDataNotice != "" {
			untrustedNotice = p.res.UntrustedDataNotice
		}
		for _, mv := range p.res.Memories {
			mv.Repo = p.name
			all = append(all, mv)
		}
		for _, ev := range p.res.RelatedEdges {
			ev.Repo = p.name
			key := p.name + "\x00" + ev.ID
			if _, dup := seenEdge[key]; !dup {
				seenEdge[key] = struct{}{}
				allEdges = append(allEdges, ev)
			}
		}
		for _, rm := range p.res.RelatedMemories {
			rm.Repo = p.name
			key := p.name + "\x00" + rm.ID
			if _, dup := seenRel[key]; !dup {
				seenRel[key] = struct{}{}
				allRelated = append(allRelated, rm)
			}
		}
		for _, note := range p.res.Notes {
			merged.Notes = append(merged.Notes, fmt.Sprintf("[%s] %s", p.name, note))
		}
	}
	if len(errs) == len(targets) || (strings.TrimSpace(opts.Ref) != "" && len(errs) > 0) {
		return memory.RecallResponse{}, errors.New(strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		merged.Notes = append(merged.Notes, "partial repo errors: "+strings.Join(errs, "; "))
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Score != all[j].Score {
			return all[i].Score > all[j].Score
		}
		if all[i].UpdatedAt != all[j].UpdatedAt {
			return all[i].UpdatedAt > all[j].UpdatedAt
		}
		if all[i].Repo != all[j].Repo {
			return all[i].Repo < all[j].Repo
		}
		return all[i].ID < all[j].ID
	})
	if len(all) > topK {
		all = all[:topK]
	}
	merged.Memories = all
	if len(allEdges) > 0 {
		sort.SliceStable(allEdges, func(i, j int) bool {
			if allEdges[i].Hop != allEdges[j].Hop {
				return allEdges[i].Hop < allEdges[j].Hop
			}
			if allEdges[i].Confidence != allEdges[j].Confidence {
				return allEdges[i].Confidence > allEdges[j].Confidence
			}
			return allEdges[i].ID < allEdges[j].ID
		})
		if len(allEdges) > 50 {
			allEdges = allEdges[:50]
		}
		merged.RelatedEdges = allEdges
	}
	if len(allRelated) > 0 {
		if len(allRelated) > 10 {
			allRelated = allRelated[:10]
		}
		merged.RelatedMemories = allRelated
	}
	if (len(all) > 0 || len(merged.RelatedMemories) > 0) && untrustedNotice != "" {
		merged.UntrustedDataNotice = untrustedNotice
	}
	merged.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return merged, nil
}

func (s *Server) runFanOutGraph(
	ctx context.Context,
	targets []RepoTarget,
	opts memory.GraphQueryOptions,
) (memory.GraphResponse, error) {
	if len(targets) == 1 {
		if targets[0].Memory == nil {
			return memory.GraphResponse{}, errors.New("repository memory service is temporarily unavailable (reopen pending)")
		}
		res, err := targets[0].Memory.QueryGraph(ctx, opts)
		if err != nil {
			return memory.GraphResponse{}, err
		}
		if s.multiMode || targets[0].Name == "global" {
			for i := range res.Edges {
				if res.Edges[i].Repo == "" {
					res.Edges[i].Repo = targets[0].Name
				}
			}
			for i := range res.Memories {
				if res.Memories[i].Repo == "" {
					res.Memories[i].Repo = targets[0].Name
				}
			}
		}
		return res, nil
	}

	start := time.Now()
	type partResult struct {
		name string
		res  memory.GraphResponse
		err  error
	}
	parts := make([]partResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt RepoTarget) {
			defer wg.Done()
			if tgt.Memory == nil {
				parts[idx] = partResult{name: tgt.Name, err: errors.New("repository memory service is temporarily unavailable (reopen pending)")}
				return
			}
			r, err := tgt.Memory.QueryGraph(ctx, opts)
			parts[idx] = partResult{name: tgt.Name, res: r, err: err}
		}(i, t)
	}
	wg.Wait()

	merged := memory.GraphResponse{
		Entity: strings.TrimSpace(opts.Entity),
		Hops:   opts.Hops,
		AsOf:   strings.TrimSpace(opts.AsOf),
		Nodes:  []string{},
		Edges:  []memory.EdgeView{},
	}
	if merged.Hops <= 0 {
		merged.Hops = 1
	}
	nodeSet := make(map[string]struct{})
	var allEdges []memory.EdgeView
	var allMems []memory.MemoryView
	var errs []string
	var untrustedNotice string
	for _, p := range parts {
		if p.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p.name, p.err))
			continue
		}
		if untrustedNotice == "" && p.res.UntrustedDataNotice != "" {
			untrustedNotice = p.res.UntrustedDataNotice
		}
		for _, n := range p.res.Nodes {
			nodeSet[n] = struct{}{}
		}
		for _, ev := range p.res.Edges {
			ev.Repo = p.name
			allEdges = append(allEdges, ev)
		}
		for _, mv := range p.res.Memories {
			mv.Repo = p.name
			allMems = append(allMems, mv)
		}
	}
	if len(errs) == len(targets) {
		return memory.GraphResponse{}, errors.New(strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		merged.Notes = append(merged.Notes, "partial repo errors: "+strings.Join(errs, "; "))
	}
	for n := range nodeSet {
		merged.Nodes = append(merged.Nodes, n)
	}
	sort.Strings(merged.Nodes)
	sort.SliceStable(allEdges, func(i, j int) bool {
		if allEdges[i].Hop != allEdges[j].Hop {
			return allEdges[i].Hop < allEdges[j].Hop
		}
		if allEdges[i].Confidence != allEdges[j].Confidence {
			return allEdges[i].Confidence > allEdges[j].Confidence
		}
		return allEdges[i].ID < allEdges[j].ID
	})
	maxEdges := opts.MaxEdges
	if maxEdges <= 0 {
		maxEdges = 50
	}
	if maxEdges > 200 {
		maxEdges = 200
	}
	if len(allEdges) > maxEdges {
		allEdges = allEdges[:maxEdges]
	}
	merged.Edges = allEdges
	if len(allMems) > 0 {
		if len(allMems) > 20 {
			allMems = allMems[:20]
		}
		merged.Memories = allMems
		if untrustedNotice != "" {
			merged.UntrustedDataNotice = untrustedNotice
		}
	}
	merged.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return merged, nil
}

func (s *Server) runFanOutMemoryPack(
	ctx context.Context,
	targets []RepoTarget,
	opts memory.PackOptions,
) (memory.PackResponse, error) {
	if len(targets) == 1 {
		if targets[0].Memory == nil {
			return memory.PackResponse{}, errors.New("repository memory service is temporarily unavailable (reopen pending)")
		}
		res, err := targets[0].Memory.Pack(ctx, opts)
		if err != nil {
			return memory.PackResponse{}, err
		}
		if s.multiMode || targets[0].Name == "global" {
			if res.Handoff != nil && res.Handoff.Repo == "" {
				res.Handoff.Repo = targets[0].Name
			}
			for i := range res.Memories {
				if res.Memories[i].Repo == "" {
					res.Memories[i].Repo = targets[0].Name
				}
			}
			for i := range res.RelatedEdges {
				if res.RelatedEdges[i].Repo == "" {
					res.RelatedEdges[i].Repo = targets[0].Name
				}
			}
		}
		return res, nil
	}

	start := time.Now()
	type partResult struct {
		name string
		res  memory.PackResponse
		err  error
	}
	parts := make([]partResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt RepoTarget) {
			defer wg.Done()
			if tgt.Memory == nil {
				parts[idx] = partResult{name: tgt.Name, err: errors.New("repository memory service is temporarily unavailable (reopen pending)")}
				return
			}
			r, err := tgt.Memory.Pack(ctx, opts)
			parts[idx] = partResult{name: tgt.Name, res: r, err: err}
		}(i, t)
	}
	wg.Wait()

	var bestHandoff *memory.MemoryView
	var allMems []memory.MemoryView
	var allEdges []memory.EdgeView
	var notes []string
	var errs []string
	for _, p := range parts {
		if p.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p.name, p.err))
			continue
		}
		if p.res.Handoff != nil {
			h := *p.res.Handoff
			h.Repo = p.name
			if bestHandoff == nil || h.UpdatedAt > bestHandoff.UpdatedAt {
				hc := h
				bestHandoff = &hc
			}
		}
		for _, mv := range p.res.Memories {
			mv.Repo = p.name
			allMems = append(allMems, mv)
		}
		for _, ev := range p.res.RelatedEdges {
			ev.Repo = p.name
			allEdges = append(allEdges, ev)
		}
		for _, n := range p.res.Notes {
			notes = append(notes, fmt.Sprintf("[%s] %s", p.name, n))
		}
	}
	if len(errs) == len(targets) {
		return memory.PackResponse{}, errors.New(strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		notes = append(notes, "partial repo errors: "+strings.Join(errs, "; "))
	}
	sort.SliceStable(allMems, func(i, j int) bool {
		if allMems[i].Score != allMems[j].Score {
			return allMems[i].Score > allMems[j].Score
		}
		return allMems[i].UpdatedAt > allMems[j].UpdatedAt
	})
	sort.SliceStable(allEdges, func(i, j int) bool {
		if allEdges[i].Hop != allEdges[j].Hop {
			return allEdges[i].Hop < allEdges[j].Hop
		}
		return allEdges[i].Confidence > allEdges[j].Confidence
	})
	merged := memory.BuildPackResponse(opts.Query, opts.Branch, opts.MaxTokens, bestHandoff, allMems, allEdges, notes)
	merged.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return merged, nil
}

func (s *Server) buildMultiStatusReport() daemon.MultiStatusReport {
	if s.multiCtrl != nil {
		return s.multiCtrl.MultiStatus()
	}
	targets := s.allTargets()
	summaries := make([]daemon.RepoSummary, len(targets))
	reposMap := make(map[string]daemon.StatusReport, len(targets))
	for i, t := range targets {
		var rep daemon.StatusReport
		if t.Ctrl != nil {
			rep = t.Ctrl.Status()
		} else {
			rep = daemon.BuildStatusReport(t.Store, nil)
		}
		sum := daemon.ComputeRepoSummary(t.Name, rep)
		if len(t.Aliases) > 0 {
			sum.Aliases = append([]string(nil), t.Aliases...)
		}
		summaries[i] = sum
		reposMap[t.Name] = rep
	}
	overall := "green"
	order := map[string]int{"green": 0, "syncing": 1, "stale": 2, "error": 3}
	for _, sm := range summaries {
		if order[sm.Health] > order[overall] {
			overall = sm.Health
		}
	}
	return daemon.MultiStatusReport{
		MultiRepo:     s.multiMode,
		RepoCount:     len(targets),
		OverallHealth: overall,
		Summaries:     summaries,
		Repos:         reposMap,
	}
}

func parseSyncNowParams(args jsoncodec.RawMessage) (targetRepo string, doRepo, doGitHub, doMaintain bool, err error) {
	doRepo = true
	doGitHub = true
	var repoVal []byte
	var repoType jsonparser.ValueType
	var hasRepo bool
	var targetRaw, repositoryRaw string
	var ghPtr *bool
	var scratch []byte

	if err := jsoncodec.DecodeObjectStrict(args, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "target_repo":
			targetRaw, fErr = jsoncodec.String(val, dt, &scratch)
		case "repository":
			repositoryRaw, fErr = jsoncodec.String(val, dt, &scratch)
		case "repo":
			hasRepo = true
			repoVal = val
			repoType = dt
		case "github":
			ghPtr, fErr = jsoncodec.BoolPtr(val, dt)
		case "maintain":
			doMaintain, fErr = jsoncodec.Bool(val, dt)
		}
		return fErr
	}); err != nil {
		return "", false, false, false, err
	}
	if ghPtr != nil {
		doGitHub = *ghPtr
	}
	targetRepo = strings.TrimSpace(targetRaw)
	if targetRepo == "" {
		targetRepo = strings.TrimSpace(repositoryRaw)
	}
	if hasRepo && repoType != jsonparser.Null {
		switch repoType {
		case jsonparser.Boolean:
			b, bErr := jsoncodec.Bool(repoVal, repoType)
			if bErr != nil {
				return "", false, false, false, fmt.Errorf("repo must be boolean or repository name string")
			}
			doRepo = b
			// When the caller explicitly requests repo=true without specifying
			// github, default github=false so repo-only syncs never fail on
			// GitHub GraphQL rate-limit reserves.
			if ghPtr == nil && doRepo {
				doGitHub = false
			}
		case jsonparser.String:
			str, sErr := jsoncodec.String(repoVal, repoType, &scratch)
			if sErr != nil {
				return "", false, false, false, fmt.Errorf("repo must be boolean or repository name string")
			}
			if targetRepo == "" {
				targetRepo = strings.TrimSpace(str)
			}
		default:
			return "", false, false, false, fmt.Errorf("repo must be boolean or repository name string")
		}
	}
	return targetRepo, doRepo, doGitHub, doMaintain, nil
}
