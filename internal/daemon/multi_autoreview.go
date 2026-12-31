package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/githubauth"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/skills"
)

const (
	maxAutoReviewGitHubRespBytes = 4 * 1024 * 1024
	autoReviewInitialPollDelay   = 5 * time.Second
)

// ErrAutoReviewUnavailable indicates the auto-review manager is not running.
var ErrAutoReviewUnavailable = errors.New("auto-review manager is unavailable")

// ErrAutoReviewPRNotFound indicates the requested GitHub pull request was not found.
var ErrAutoReviewPRNotFound = errors.New("pull request not found")

// DeriveAutoReviewMCPBaseURL normalizes the daemon's actual bound HTTP listener
// address into a loopback MCP endpoint URL with optional profile query param.
// Fails closed when boundHTTPAddr is empty (HTTP listener disabled or failed).
func DeriveAutoReviewMCPBaseURL(boundHTTPAddr string, tlsEnabled bool, profile string) (string, error) {
	addr := strings.TrimSpace(boundHTTPAddr)
	if addr == "" {
		return "", errors.New("auto_review requires an active HTTP listener (http_addr is disabled or failed to bind)")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("auto_review invalid bound HTTP address %q: %w", addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("auto_review bound HTTP address %q missing port", addr)
	}
	h := strings.TrimSpace(host)
	if h == "" || h == "0.0.0.0" || h == "::" || h == "*" {
		h = "127.0.0.1"
	}
	scheme := "http"
	if tlsEnabled {
		scheme = "https"
	}
	base := fmt.Sprintf("%s://%s/mcp", scheme, net.JoinHostPort(h, port))
	p := strings.ToLower(strings.TrimSpace(profile))
	if p == "" {
		p = config.DefaultAutoReviewMCPProfile
	}
	if p != "full" {
		base += "?profile=" + url.QueryEscape(p)
	}
	return base, nil
}

func (m *MultiDaemon) initAutoReviewStore() {
	if m == nil || m.control == nil {
		return
	}
	st, err := autoreview.OpenOnManager(m.control.CollectionManager(), m.control.SyncDurable, m.control.WriteMutex())
	if err != nil {
		m.logf("[auto-review] warning: open control.db auto-review store failed: %v", err)
		return
	}
	m.autoReviewMu.Lock()
	m.autoReviewStore = st
	m.autoReviewMu.Unlock()
}

// AutoReviewConfig returns a copy of the configured [auto_review] block.
func (m *MultiDaemon) AutoReviewConfig() config.AutoReviewConfig {
	if m == nil {
		return config.AutoReviewConfig{}
	}
	m.regMu.Lock()
	defer m.regMu.Unlock()
	if m.regConfig.AutoReview == nil {
		return config.AutoReviewConfig{}
	}
	return *m.regConfig.AutoReview
}

// AutoReviewStore returns the persistent auto-review store (may be nil if ControlStore is nil).
func (m *MultiDaemon) AutoReviewStore() *autoreview.Store {
	if m == nil {
		return nil
	}
	m.autoReviewMu.Lock()
	defer m.autoReviewMu.Unlock()
	return m.autoReviewStore
}

// AutoReviewManager returns the running auto-review Manager (nil when disabled or not started).
func (m *MultiDaemon) AutoReviewManager() *autoreview.Manager {
	if m == nil {
		return nil
	}
	m.autoReviewMu.Lock()
	defer m.autoReviewMu.Unlock()
	return m.autoReviewMgr
}

// AutoReviewQueueSnapshot returns the live auto-review queue snapshot, or an
// empty non-nil snapshot populated with configured caps when the manager is not running.
func (m *MultiDaemon) AutoReviewQueueSnapshot() autoreview.QueueSnapshotResult {
	if m == nil {
		cfg := config.AutoReviewConfig{}
		maxConc := cfg.EffectiveMaxConcurrency()
		if maxConc <= 0 {
			maxConc = config.DefaultAutoReviewMaxConcurrency
		}
		queueCap := max(64, maxConc*16)
		return autoreview.QueueSnapshotResult{
			MaxConcurrency:    maxConc,
			LowMaxConcurrency: cfg.EffectiveLowPriorityMaxConcurrency(),
			QueueCap:          queueCap,
			LowPendingCap:     queueCap,
			Running:           []autoreview.RunningEntrySnapshot{},
			Queued:            []autoreview.QueueEntrySnapshot{},
		}
	}
	if mgr := m.AutoReviewManager(); mgr != nil {
		return mgr.QueueSnapshot()
	}
	cfg := m.AutoReviewConfig()
	maxConc := cfg.EffectiveMaxConcurrency()
	if maxConc <= 0 {
		maxConc = config.DefaultAutoReviewMaxConcurrency
	}
	queueCap := max(64, maxConc*16)
	return autoreview.QueueSnapshotResult{
		MaxConcurrency:    maxConc,
		LowMaxConcurrency: cfg.EffectiveLowPriorityMaxConcurrency(),
		QueueCap:          queueCap,
		LowPendingCap:     queueCap,
		Running:           []autoreview.RunningEntrySnapshot{},
		Queued:            []autoreview.QueueEntrySnapshot{},
	}
}

// MoveAutoReviewToTop pins a queued auto-review item to the top of the queue.
func (m *MultiDaemon) MoveAutoReviewToTop(recID string) (autoreview.QueueEntrySnapshot, error) {
	mgr := m.AutoReviewManager()
	if mgr == nil {
		return autoreview.QueueEntrySnapshot{}, ErrAutoReviewUnavailable
	}
	return mgr.MoveToTop(recID)
}

// SetAutoReviewQueuePriority overrides the priority tier of a queued auto-review item.
func (m *MultiDaemon) SetAutoReviewQueuePriority(recID string, p autoreview.ReviewPriority) (autoreview.QueueEntrySnapshot, error) {
	mgr := m.AutoReviewManager()
	if mgr == nil {
		return autoreview.QueueEntrySnapshot{}, ErrAutoReviewUnavailable
	}
	return mgr.SetQueuePriority(recID, p)
}

// CancelAutoReviewQueued removes a pending auto-review item from the queue.
func (m *MultiDaemon) CancelAutoReviewQueued(recID string) error {
	mgr := m.AutoReviewManager()
	if mgr == nil {
		return ErrAutoReviewUnavailable
	}
	return mgr.CancelQueued(recID)
}

// SetAutoReviewQueuePaused durably pauses or resumes dispatch of queued auto-reviews.
func (m *MultiDaemon) SetAutoReviewQueuePaused(paused bool) error {
	mgr := m.AutoReviewManager()
	if mgr == nil {
		return ErrAutoReviewUnavailable
	}
	return mgr.SetQueuePaused(paused)
}

// SetAutoReviewTestHooks injects test doubles for GitHub API base, HTTP client,
// Runner, and Poster before Serve/StartAutoReview is called.
func (m *MultiDaemon) SetAutoReviewTestHooks(apiBase string, httpClient *http.Client, runner autoreview.Runner, poster autoreview.Poster) {
	if m == nil {
		return
	}
	m.autoReviewMu.Lock()
	defer m.autoReviewMu.Unlock()
	m.autoReviewAPIBase = strings.TrimSpace(apiBase)
	m.autoReviewHTTPClient = httpClient
	m.autoReviewRunner = runner
	m.autoReviewPoster = poster
}

// StartAutoReview starts the auto-review Manager and periodic PR discovery loop
// when [auto_review].enabled = true. Fails closed (logs warning, does not start)
// if HTTP is disabled or config/store is invalid.
func (m *MultiDaemon) StartAutoReview(ctx context.Context) error {
	if m == nil {
		return nil
	}
	cfg := m.AutoReviewConfig()
	if !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		m.logf("[auto-review] warning: invalid [auto_review] config (%v); auto-review disabled", err)
		return err
	}
	m.autoReviewMu.Lock()
	if m.autoReviewMgr != nil {
		m.autoReviewMu.Unlock()
		return nil
	}
	st := m.autoReviewStore
	apiBase := m.autoReviewAPIBase
	httpClient := m.autoReviewHTTPClient
	runner := m.autoReviewRunner
	poster := m.autoReviewPoster
	m.autoReviewMu.Unlock()

	if st == nil {
		err := errors.New("auto_review store is unavailable (control_dir not configured)")
		m.logf("[auto-review] warning: %v; auto-review disabled", err)
		return err
	}

	tlsEnabled := m.regConfig.TLS.Configured()
	if tlsEnabled && m.regConfig.TLS.RequireClientCert {
		err := errors.New("auto_review cannot connect to loopback MCP when tls.require_client_cert = true")
		m.logf("[auto-review] warning: %v; auto-review disabled", err)
		return err
	}
	mcpURL, err := DeriveAutoReviewMCPBaseURL(m.BoundHTTPAddr(), tlsEnabled, cfg.EffectiveMCPProfile())
	if err != nil {
		m.logf("[auto-review] warning: %v; auto-review disabled", err)
		return err
	}

	if _, err := st.EnsureSkipBefore(time.Now().UTC()); err != nil {
		m.logf("[auto-review] warning: initialize skip_existing_before failed: %v", err)
	}

	apiBase = m.effectiveGitHubAPIBase()
	var token string
	var tokenResolver func() string
	var tokenProvider func(context.Context) (string, error)
	var tokenInvalidator func(string)
	var trustedAuthorsProvider func(context.Context) ([]string, error)
	appProv, isAppMode, appErr := m.resolveGitHubAppProvider()
	if isAppMode {
		if appErr != nil {
			m.logf("[github_auth] error: initialize GitHub App token provider failed (%v); auto-review disabled", appErr)
			return appErr
		}
		tokenProvider = appProv.Token
		tokenInvalidator = appProv.InvalidateToken
		trustedAuthorsProvider = func(ctx context.Context) ([]string, error) {
			login, err := appProv.BotLogin(ctx)
			if err != nil {
				return nil, err
			}
			return []string{login}, nil
		}
	} else {
		token = m.resolveStaticGitHubToken()
		tokenProvider = m.resolveStaticGitHubTokenWithErr
		tokenInvalidator = m.invalidateStaticGitHubToken
	}

	guardWriter := autoreview.GuardMemoryWriterFunc(func(wctx context.Context, cand autoreview.GuardMemoryCandidate) error {
		mr := m.resolveAutoReviewMountedRepo(cand.Repo)
		if mr == nil || mr.Memory == nil {
			return nil
		}
		writer := autoreview.NewGuardMemoryWriter(mr.Memory)
		if writer == nil {
			return nil
		}
		return writer.WriteGuardMemory(wctx, cand)
	})

	invariantMatcher := func(mctx context.Context, req autoreview.ReviewRequest) ([]autoreview.TouchedInvariant, error) {
		norm := autoreview.NormalizeRepoPattern(req.Repo)
		if norm == "" {
			return nil, nil
		}
		mr := m.resolveAutoReviewMountedRepo(norm)
		if mr == nil || mr.Memory == nil {
			return nil, nil
		}
		changedPaths := make([]string, 0, len(req.DiffHunks))
		for p := range req.DiffHunks {
			p = strings.TrimSpace(p)
			if p != "" {
				changedPaths = append(changedPaths, p)
			}
		}
		sort.Strings(changedPaths)
		var changedSyms, callerSyms []string
		if mr.Engine != nil && strings.TrimSpace(req.BaseSHA) != "" && strings.TrimSpace(req.HeadSHA) != "" {
			falseVal := false
			if rc, rcErr := mr.Engine.ReviewContext(mctx, search.ReviewContextOptions{
				BaseRef:       req.BaseSHA,
				Ref:           req.HeadSHA,
				IncludeTests:  &falseVal,
				IncludeMemory: &falseVal,
			}); rcErr == nil {
				for _, cf := range rc.ChangedFiles {
					if cf.Path != "" {
						changedPaths = append(changedPaths, cf.Path)
					}
					if cf.OldPath != "" {
						changedPaths = append(changedPaths, cf.OldPath)
					}
				}
				for _, sym := range rc.ChangedSymbols {
					if sym.QualifiedName != "" {
						changedSyms = append(changedSyms, sym.QualifiedName)
					}
					if sym.Name != "" && sym.Name != sym.QualifiedName {
						changedSyms = append(changedSyms, sym.Name)
					}
				}
				if rc.Impact != nil {
					for _, hit := range rc.Impact.UntouchedCallers {
						if hit.Hop != 1 {
							continue
						}
						if hit.CallerQualifiedName != "" {
							callerSyms = append(callerSyms, hit.CallerQualifiedName)
						}
						if hit.CallerName != "" && hit.CallerName != hit.CallerQualifiedName {
							callerSyms = append(callerSyms, hit.CallerName)
						}
					}
				}
			}
		}
		if len(changedPaths) == 0 && len(changedSyms) == 0 && len(callerSyms) == 0 {
			return nil, nil
		}
		matches, err := mr.Memory.MatchTouchedInvariants(mctx, memory.TouchedInvariantOptions{
			Namespace:      "repo:" + strings.ToLower(norm),
			ChangedPaths:   changedPaths,
			ChangedSymbols: changedSyms,
			CallerSymbols:  callerSyms,
			Ref:            strings.TrimSpace(req.HeadSHA),
		})
		if err != nil {
			return nil, err
		}
		return autoreview.TouchedInvariantsFromMatches(matches), nil
	}

	mgr, err := autoreview.NewManager(autoreview.ManagerConfig{
		Store:                  st,
		Config:                 cfg,
		MCPBaseURL:             mcpURL,
		GitHubToken:            token,
		GitHubTokenResolver:    tokenResolver,
		GitHubTokenProvider:    tokenProvider,
		GitHubTokenInvalidator: tokenInvalidator,
		TrustedAuthorsProvider: trustedAuthorsProvider,
		GitHubAPIBase:          apiBase,
		GitHubHTTPClient:       httpClient,
		SkillPrompt:            skills.CodeReviewSkillMD,
		RepoDirResolver:        m.resolveAutoReviewRepoDir,
		IsManagedMirror:        m.isManagedAutoReviewMirror,
		GuardMemoryWriter:      guardWriter,
		InvariantMatcher:       invariantMatcher,
		TraceStore:             m.TraceStore(),
		Runner:                 runner,
		Poster:                 poster,
		QuotaGovernor:          m.autoReviewQuotaGovernor(),
		Logf:                   m.logf,
	})
	if err != nil {
		m.logf("[auto-review] warning: create manager failed (%v); auto-review disabled", err)
		return err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	arCtx, cancel := context.WithCancel(ctx)
	mgr.Start(arCtx)

	m.autoReviewMu.Lock()
	m.autoReviewMgr = mgr
	m.autoReviewCancel = cancel
	m.autoReviewWg.Add(1)
	m.autoReviewMu.Unlock()

	pollInterval, err := cfg.EffectivePollInterval()
	if err != nil || pollInterval <= 0 {
		pollInterval = config.DefaultAutoReviewPollInterval
	}

	m.logf("[auto-review] started mode=%s runner=%s model=%s mcp=%s allowlist=%v poll=%s org_discovery=%t",
		cfg.EffectiveMode(), cfg.EffectiveRunner(), cfg.RunnerModel, mcpURL, cfg.Allowlist, pollInterval, cfg.EffectiveOrgDiscovery())

	go func() {
		defer m.autoReviewWg.Done()
		initTimer := time.NewTimer(autoReviewInitialPollDelay)
		defer initTimer.Stop()
		select {
		case <-arCtx.Done():
			return
		case <-initTimer.C:
			m.PollAutoReviewOnce(arCtx)
		}
		gov := m.autoReviewQuotaGovernor()
		for {
			nextInterval := gov.EffectivePollInterval(pollInterval)
			timer := time.NewTimer(nextInterval)
			select {
			case <-arCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
				m.PollAutoReviewOnce(arCtx)
			}
		}
	}()
	return nil
}

// StopAutoReview cancels the discovery loop and drains the auto-review worker pool.
func (m *MultiDaemon) StopAutoReview() {
	if m == nil {
		return
	}
	m.autoReviewMu.Lock()
	cancel := m.autoReviewCancel
	mgr := m.autoReviewMgr
	m.autoReviewCancel = nil
	m.autoReviewMgr = nil
	m.autoReviewMu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.autoReviewWg.Wait()
	if mgr != nil {
		mgr.Close()
	}
}

func (m *MultiDaemon) resolveAutoReviewMountedRepo(rawRepo string) *MountedRepo {
	norm := autoreview.NormalizeRepoPattern(rawRepo)
	if norm == "" {
		return nil
	}
	if mr, err := m.resolveRepoHTTP(norm); err == nil && mr != nil && mr.Memory != nil {
		return mr
	}
	for _, mr := range m.Repos() {
		if mr == nil || mr.Store == nil || mr.Memory == nil {
			continue
		}
		mrCfg := mr.Store.Config()
		if autoreview.NormalizeRepoPattern(mrCfg.GitHubRepo) == norm || autoreview.NormalizeRepoPattern(mr.Name) == norm {
			return mr
		}
	}
	return nil
}

func (m *MultiDaemon) resolveAutoReviewRepoDir(ctx context.Context, rawRepo string) (string, error) {
	norm := autoreview.NormalizeRepoPattern(rawRepo)
	if norm == "" || !strings.Contains(norm, "/") {
		return "", fmt.Errorf("auto-review: invalid repo slug %q", rawRepo)
	}
	if mr, err := m.resolveRepoHTTP(norm); err == nil && mr != nil && mr.Store != nil {
		if dir := strings.TrimSpace(mr.Store.Config().RepoDir); dir != "" {
			return dir, nil
		}
	}
	// Check mounted repos by GitHubRepo config in case local alias differs.
	for _, mr := range m.Repos() {
		if mr == nil || mr.Store == nil {
			continue
		}
		mrCfg := mr.Store.Config()
		if autoreview.NormalizeRepoPattern(mrCfg.GitHubRepo) == norm || autoreview.NormalizeRepoPattern(mr.Name) == norm {
			if dir := strings.TrimSpace(mrCfg.RepoDir); dir != "" {
				return dir, nil
			}
		}
	}
	// Auto-mount unmounted allowlisted repos when allow_repo_admin is enabled.
	syncGH := false
	res, err := m.RegisterRepo(ctx, RegisterRepoRequest{
		GitHubRepo:     norm,
		Pinned:         false,
		SyncGitHub:     &syncGH,
		WaitLexicalSec: 30,
		AddedBy:        "auto-review",
	})
	if err != nil {
		return "", fmt.Errorf("auto-review: auto-mount %s: %w", norm, err)
	}
	if mr, err := m.resolveRepoHTTP(res.Name); err == nil && mr != nil && mr.Store != nil && strings.TrimSpace(mr.Store.Config().RepoDir) != "" {
		return mr.Store.Config().RepoDir, nil
	}
	if mr, err := m.resolveRepoHTTP(norm); err == nil && mr != nil && mr.Store != nil && strings.TrimSpace(mr.Store.Config().RepoDir) != "" {
		return mr.Store.Config().RepoDir, nil
	}
	return "", fmt.Errorf("auto-review: mounted repo %q has empty repo_dir", norm)
}

func (m *MultiDaemon) isManagedAutoReviewMirror(rawRepo, repoDir string) bool {
	if m == nil {
		return false
	}
	norm := autoreview.NormalizeRepoPattern(rawRepo)
	if norm == "" {
		return false
	}
	regSnap := m.RegistryConfigSnapshot()
	mirrorsBase := config.CanonicalPath(m.effectiveManagedMirrorsDir(regSnap))
	if mirrorsBase == "" || !isStrictlyUnderDir(repoDir, mirrorsBase) {
		return false
	}
	canonTarget := config.CanonicalPath(repoDir)
	for _, mr := range m.Repos() {
		if mr == nil || !mr.AutoManaged || mr.Store == nil {
			continue
		}
		mrCfg := mr.Store.Config()
		if config.CanonicalPath(mrCfg.RepoDir) != canonTarget {
			continue
		}
		if autoreview.NormalizeRepoPattern(mrCfg.GitHubRepo) == norm || autoreview.NormalizeRepoPattern(mr.Name) == norm {
			return true
		}
		for _, alias := range mr.SnapshotAliases() {
			if autoreview.NormalizeRepoPattern(alias) == norm {
				return true
			}
		}
	}
	return false
}

// PollAutoReviewOnce runs one discovery pass over mounted allowlisted repos and
// (when org_discovery is enabled) GitHub org PR search + REST SHA hydration.
func (m *MultiDaemon) PollAutoReviewOnce(ctx context.Context) int {
	if m == nil {
		return 0
	}
	mgr := m.AutoReviewManager()
	if mgr == nil {
		return 0
	}
	cfg := m.AutoReviewConfig()
	skipBefore, err := m.effectiveAutoReviewSkipBefore(cfg)
	if err != nil {
		m.logf("[auto-review] warning: activation watermark lookup failed (%v); skipping discovery pass", err)
		return 0
	}
	submitted := 0

	// 1. Mounted allowlisted repos: consume open PRs already indexed in gh_items.
	for _, mr := range m.Repos() {
		if ctx.Err() != nil {
			return submitted
		}
		if mr == nil || mr.Store == nil || mr.Store.Config().DisableGitHub {
			continue
		}
		slug := autoreview.NormalizeRepoPattern(mr.Store.Config().GitHubRepo)
		if slug == "" {
			slug = autoreview.NormalizeRepoPattern(mr.Name)
		}
		if !autoreview.MatchAllowlist(slug, cfg.Allowlist, cfg.Denylist) {
			continue
		}
		eng := mr.Engine
		if eng == nil {
			eng = search.NewEngine(mr.Store)
		}
		const mountedPageLimit = 200
		const mountedMaxPages = 10
		baseUpdatedAfter := ""
		if !skipBefore.IsZero() {
			baseUpdatedAfter = skipBefore.UTC().Format(time.RFC3339)
		}
		openOpts := search.GitHubOpenOptions{
			Scope:        "prs",
			State:        "open",
			UpdatedAfter: baseUpdatedAfter,
			Limit:        mountedPageLimit,
		}
		seenMountedPR := make(map[int]struct{})
		inTiedSecond := false
		var tiedTimestamp time.Time
		for page := 0; page < mountedMaxPages; page++ {
			if ctx.Err() != nil {
				return submitted
			}
			resp, err := eng.ListGitHubOpen(ctx, openOpts)
			if err != nil {
				break
			}
			newItems := 0
			var newestUpdated, oldestUpdated time.Time
			minNumber := 0
			for _, item := range resp.Items {
				if _, dup := seenMountedPR[item.Number]; dup {
					continue
				}
				seenMountedPR[item.Number] = struct{}{}
				newItems++
				itemUpdated := parseRFC3339Loose(item.UpdatedAt)
				if !itemUpdated.IsZero() {
					if newestUpdated.IsZero() || itemUpdated.After(newestUpdated) {
						newestUpdated = itemUpdated
					}
					if oldestUpdated.IsZero() || itemUpdated.Before(oldestUpdated) {
						oldestUpdated = itemUpdated
					}
				}
				if item.Number > 0 && (minNumber == 0 || item.Number < minNumber) {
					minNumber = item.Number
				}
				if item.Number <= 0 || strings.TrimSpace(item.HeadSHA) == "" {
					continue
				}
				cand := autoreview.PRCandidate{
					Repo:      slug,
					PRNumber:  item.Number,
					BaseSHA:   strings.TrimSpace(item.BaseSHA),
					BaseRef:   strings.TrimSpace(item.BaseRefName),
					HeadSHA:   strings.TrimSpace(item.HeadSHA),
					PRTitle:   item.Title,
					PRAuthor:  item.Author,
					PRURL:     item.URL,
					IsDraft:   item.IsDraft,
					IsBot:     item.IsBot,
					CreatedAt: parseRFC3339Loose(item.CreatedAt),
					UpdatedAt: itemUpdated,
				}
				if !candidatePassesFilters(cand, cfg, skipBefore) {
					continue
				}
				if m.autoReviewShouldSkipPoll(cand, cfg) {
					continue
				}
				if res, _ := mgr.TrySubmitWithSource(cand, m.resolveBackgroundDisplayMode(cand, cfg), "poll"); res == autoreview.SubmitQueued {
					submitted++
				}
			}
			if inTiedSecond {
				if len(resp.Items) == mountedPageLimit && newItems > 0 && minNumber > 1 {
					openOpts.NumberMax = minNumber - 1
					continue
				}
				// Finished exhausting tiedTimestamp; clear NumberMax before scanning older timestamps.
				inTiedSecond = false
				openOpts.UpdatedAfter = baseUpdatedAfter
				openOpts.UpdatedBefore = tiedTimestamp.UTC().Add(-time.Second).Format(time.RFC3339)
				openOpts.NumberMax = 0
				if !skipBefore.IsZero() && tiedTimestamp.UTC().Add(-time.Second).Before(skipBefore.UTC()) {
					break
				}
				continue
			}
			if len(resp.Items) < mountedPageLimit || newItems == 0 || oldestUpdated.IsZero() {
				break
			}
			if oldestUpdated.Before(newestUpdated) {
				openOpts.UpdatedBefore = oldestUpdated.UTC().Format(time.RFC3339)
				openOpts.NumberMax = 0
			} else if minNumber > 1 {
				// Exhaust the tied second with UpdatedAfter==UpdatedBefore==T and NumberMax,
				// then clear NumberMax before traversing timestamps < T.
				inTiedSecond = true
				tiedTimestamp = oldestUpdated
				tiedISO := tiedTimestamp.UTC().Format(time.RFC3339)
				openOpts.UpdatedAfter = tiedISO
				openOpts.UpdatedBefore = tiedISO
				openOpts.NumberMax = minNumber - 1
			} else {
				openOpts.UpdatedBefore = oldestUpdated.UTC().Add(-time.Second).Format(time.RFC3339)
				openOpts.NumberMax = 0
			}
		}
	}

	// 2. Wildcard org discovery via GitHub Search + REST PR SHA hydration.
	if cfg.EffectiveOrgDiscovery() {
		if allowed, reason := m.autoReviewQuotaGovernor().AllowBackgroundPoll(); !allowed {
			m.logf("[auto-review] pausing org discovery: %s", reason)
			return submitted
		}
		orgs := autoreview.ExtractAllowlistOrgs(cfg.Allowlist)
		for _, org := range orgs {
			if ctx.Err() != nil {
				return submitted
			}
			cands, err := m.discoverOrgOpenPRs(ctx, org, cfg, skipBefore)
			if err != nil {
				m.logf("[auto-review] org discovery (%s) warning: %v", org, err)
				continue
			}
			for _, cand := range cands {
				if m.autoReviewShouldSkipPoll(cand, cfg) {
					continue
				}
				if res, _ := mgr.TrySubmitWithSource(cand, m.resolveBackgroundDisplayMode(cand, cfg), "poll"); res == autoreview.SubmitQueued {
					submitted++
				}
			}
		}
	}
	return submitted
}

// TriggerAutoReview hydrates a single GitHub PR via REST and enqueues it
// asynchronously for review, returning the queued summary, HTTP status code, and error.
// When force is true, terminal non-stale-reclaimed StatusFailed (including
// exhausted/future-backoff) and StatusSkipped records may be re-claimed without
// stealing active non-stale StatusRunning records, bypassing stale-reclaimed
// reconciliation, or overwriting completed/shadow/dry_run/skipped_already_posted.
func (m *MultiDaemon) TriggerAutoReview(ctx context.Context, rawRepo string, prNumber int, modeOverride string, force bool) (autoreview.ReviewRecord, int, error) {
	if m == nil {
		return autoreview.ReviewRecord{}, http.StatusServiceUnavailable, ErrAutoReviewUnavailable
	}
	mgr := m.AutoReviewManager()
	if mgr == nil {
		return autoreview.ReviewRecord{}, http.StatusServiceUnavailable, ErrAutoReviewUnavailable
	}
	normRepo := autoreview.NormalizeRepoPattern(rawRepo)
	if normRepo == "" || !strings.Contains(normRepo, "/") || prNumber <= 0 {
		return autoreview.ReviewRecord{}, http.StatusBadRequest, errors.New("repo (owner/repo) and pr (> 0) are required")
	}
	cfg := m.AutoReviewConfig()
	if (len(cfg.Allowlist) > 0 || len(cfg.Denylist) > 0) && !autoreview.MatchAllowlist(normRepo, cfg.Allowlist, cfg.Denylist) {
		return autoreview.ReviewRecord{}, http.StatusForbidden, fmt.Errorf("repo %q is not permitted by auto_review allowlist/denylist", normRepo)
	}
	cand, prState, statusCode, err := m.hydrateGitHubPRWithState(ctx, normRepo, prNumber)
	if err != nil {
		if statusCode == http.StatusNotFound {
			return autoreview.ReviewRecord{}, http.StatusNotFound, fmt.Errorf("%w: %s#%d", ErrAutoReviewPRNotFound, normRepo, prNumber)
		}
		return autoreview.ReviewRecord{}, http.StatusBadGateway, err
	}
	explicitMode := strings.ToLower(strings.TrimSpace(modeOverride))
	mode := explicitMode
	if mode == "" {
		mode = cfg.EffectiveMode()
	}
	recID := autoreview.ReviewRecordID(normRepo, prNumber, cand.HeadSHA)
	if st := m.AutoReviewStore(); st != nil && recID != "" {
		if existing, ok, gErr := st.Get(recID); gErr == nil && ok {
			canForceExisting := force && ((existing.Status == autoreview.StatusFailed && !existing.StaleReclaimed) || existing.Status == autoreview.StatusSkipped)
			isReopenablePaused := autoreview.IsReopenablePausedFailedRecord(existing)
			if !canForceExisting {
				if isReopenablePaused && (!strings.EqualFold(strings.TrimSpace(prState), "open") || cand.IsDraft) {
					return existing, http.StatusOK, nil
				}
				if m.autoReviewShouldSkipPoll(cand, cfg) {
					return existing, http.StatusOK, nil
				}
			}
			if explicitMode == "" && strings.TrimSpace(existing.Mode) != "" &&
				(canForceExisting || autoreview.IsRetryableFailedRecord(existing, time.Now().UTC()) || (isReopenablePaused && !cand.IsDraft)) {
				mode = autoreview.MoreRestrictiveReviewMode(mode, existing.Mode)
			}
		}
	}
	cand.Mode = explicitMode
	cand.Force = true
	cand.ForceRetryFailed = force
	statusLabel := "queued"
	subRes, retainedMode := mgr.TrySubmitWithSource(cand, mode, "manual")
	switch subRes {
	case autoreview.SubmitQueued:
		statusLabel = "queued"
		if retainedMode != "" {
			mode = retainedMode
		}
	case autoreview.SubmitDuplicate:
		statusLabel = "already_queued"
		if retainedMode != "" {
			mode = retainedMode
		}
	case autoreview.SubmitQueueFull:
		return autoreview.ReviewRecord{}, http.StatusTooManyRequests, errors.New("auto-review queue is full; retry later")
	case autoreview.SubmitStoreError:
		return autoreview.ReviewRecord{}, http.StatusServiceUnavailable, errors.New("queue storage error")
	case autoreview.SubmitSyncIndeterminate:
		return autoreview.ReviewRecord{
			ID:       recID,
			Repo:     normRepo,
			PRNumber: prNumber,
			HeadSHA:  cand.HeadSHA,
			BaseSHA:  cand.BaseSHA,
			PRTitle:  cand.PRTitle,
			PRAuthor: cand.PRAuthor,
			PRURL:    cand.PRURL,
			Mode:     mode,
			Status:   string(autoreview.SubmitSyncIndeterminate),
		}, http.StatusServiceUnavailable, fmt.Errorf("queue durability sync failed for %s; submission status is indeterminate — check review history for this head SHA before retrying or wait for storage recovery: %w", recID, autoreview.ErrQueueSyncIndeterminate)
	case autoreview.SubmitClosed:
		return autoreview.ReviewRecord{}, http.StatusServiceUnavailable, ErrAutoReviewUnavailable
	default:
		return autoreview.ReviewRecord{}, http.StatusBadRequest, errors.New("invalid pull request candidate (missing valid base/head SHA)")
	}
	return autoreview.ReviewRecord{
		ID:       recID,
		Repo:     normRepo,
		PRNumber: prNumber,
		HeadSHA:  cand.HeadSHA,
		BaseSHA:  cand.BaseSHA,
		PRTitle:  cand.PRTitle,
		PRAuthor: cand.PRAuthor,
		PRURL:    cand.PRURL,
		Mode:     mode,
		Status:   statusLabel,
	}, http.StatusAccepted, nil
}

func (m *MultiDaemon) effectiveAutoReviewSkipBefore(cfg config.AutoReviewConfig) (time.Time, error) {
	if t, ok, err := cfg.EffectiveSkipExistingBefore(); err != nil {
		return time.Time{}, err
	} else if ok {
		return t, nil
	}
	st := m.AutoReviewStore()
	if st == nil {
		return time.Time{}, errors.New("auto-review store unavailable")
	}
	return st.EnsureSkipBefore(time.Now().UTC())
}

func candidatePassesFilters(cand autoreview.PRCandidate, cfg config.AutoReviewConfig, skipBefore time.Time) bool {
	if cfg.EffectiveSkipDrafts() && cand.IsDraft {
		return false
	}
	if cfg.EffectiveSkipBots() && cand.IsBot {
		return false
	}
	if !skipBefore.IsZero() {
		refTime := cand.UpdatedAt
		if refTime.IsZero() {
			refTime = cand.CreatedAt
		}
		if !refTime.IsZero() && refTime.Before(skipBefore) {
			return false
		}
	}
	return true
}

func (m *MultiDaemon) effectiveGitHubAPIBase() string {
	m.autoReviewMu.Lock()
	apiBase := strings.TrimSpace(m.autoReviewAPIBase)
	m.autoReviewMu.Unlock()
	if apiBase == "" {
		reg := m.RegistryConfigSnapshot()
		if reg.GitHubAuth != nil && strings.TrimSpace(reg.GitHubAuth.APIBase) != "" {
			apiBase = strings.TrimSpace(reg.GitHubAuth.APIBase)
		}
	}
	if apiBase == "" {
		apiBase = autoreview.DefaultGitHubAPIBase
	}
	return strings.TrimRight(apiBase, "/")
}

func (m *MultiDaemon) autoReviewAPIClient() (string, *http.Client, string) {
	m.autoReviewMu.Lock()
	client := m.autoReviewHTTPClient
	m.autoReviewMu.Unlock()
	apiBase := m.effectiveGitHubAPIBase()
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	reg := m.RegistryConfigSnapshot()
	if reg.GitHubAuth != nil && reg.GitHubAuth.EffectiveMode() == config.GitHubAuthModeGitHubApp {
		return apiBase, client, ""
	}
	return apiBase, client, m.resolveStaticGitHubToken()
}

func (m *MultiDaemon) resolveStaticGitHubToken() string {
	tok, _ := m.resolveStaticGitHubTokenWithErr(context.Background())
	return tok
}

func (m *MultiDaemon) resolveStaticGitHubTokenWithErr(ctx context.Context) (string, error) {
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v, nil
		}
	}
	if m == nil {
		return resolveAutoReviewGitHubTokenErr(ctx)
	}
	now := time.Now()
	m.autoReviewMu.Lock()
	if !m.autoReviewGHCLITokAt.IsZero() && now.Sub(m.autoReviewGHCLITokAt) < 30*time.Second {
		tok := m.autoReviewGHCLITok
		m.autoReviewMu.Unlock()
		return tok, nil
	}
	m.autoReviewMu.Unlock()

	tok, err := resolveAutoReviewGitHubTokenErr(ctx)
	if err != nil {
		return "", err
	}
	m.autoReviewMu.Lock()
	m.autoReviewGHCLITok = tok
	m.autoReviewGHCLITokAt = time.Now()
	m.autoReviewMu.Unlock()
	return tok, nil
}

func (m *MultiDaemon) invalidateStaticGitHubToken(rejected string) {
	if m == nil {
		return
	}
	rejected = strings.TrimSpace(rejected)
	m.autoReviewMu.Lock()
	if rejected == "" || m.autoReviewGHCLITok == rejected {
		m.autoReviewGHCLITok = ""
		m.autoReviewGHCLITokAt = time.Time{}
	}
	m.autoReviewMu.Unlock()
}

func (m *MultiDaemon) resolveGitHubAppProvider() (*githubauth.AppTokenProvider, bool, error) {
	if m == nil {
		return nil, false, nil
	}
	reg := m.RegistryConfigSnapshot()
	if reg.GitHubAuth == nil || reg.GitHubAuth.EffectiveMode() != config.GitHubAuthModeGitHubApp {
		return nil, false, nil
	}
	m.autoReviewMu.Lock()
	existing := m.githubAppProvider
	httpClient := m.autoReviewHTTPClient
	m.autoReviewMu.Unlock()
	if existing != nil {
		return existing, true, nil
	}
	prov, err := githubauth.NewAppTokenProvider(githubauth.AppTokenConfig{
		AppID:          reg.GitHubAuth.AppID,
		InstallationID: reg.GitHubAuth.InstallationID,
		PrivateKeyFile: reg.GitHubAuth.PrivateKeyFile,
		PrivateKeyEnv:  reg.GitHubAuth.PrivateKeyEnv,
		APIBase:        m.effectiveGitHubAPIBase(),
		HTTPClient:     httpClient,
	})
	if err != nil {
		return nil, true, err
	}
	m.autoReviewMu.Lock()
	if m.githubAppProvider == nil {
		m.githubAppProvider = prov
	}
	prov = m.githubAppProvider
	m.autoReviewMu.Unlock()
	return prov, true, nil
}

// GitHubQuotaGovernor returns the daemon's process-wide adaptive GitHub quota
// governor so background pollers (such as pr_gate) share rate-limit backoff.
func (m *MultiDaemon) GitHubQuotaGovernor() *autoreview.GitHubQuotaGovernor {
	return m.autoReviewQuotaGovernor()
}

func (m *MultiDaemon) autoReviewQuotaGovernor() *autoreview.GitHubQuotaGovernor {
	if m == nil {
		return nil
	}
	m.autoReviewMu.Lock()
	defer m.autoReviewMu.Unlock()
	if m.autoReviewQuota == nil {
		m.autoReviewQuota = autoreview.NewGitHubQuotaGovernor()
	}
	return m.autoReviewQuota
}

func (m *MultiDaemon) autoReviewETags() *autoreview.ETagCache {
	m.autoReviewMu.Lock()
	defer m.autoReviewMu.Unlock()
	if m.autoReviewETagCache == nil {
		m.autoReviewETagCache = autoreview.NewETagCache(0, 0)
	}
	return m.autoReviewETagCache
}

func (m *MultiDaemon) doGitHubGET(ctx context.Context, rawURL string) ([]byte, int, error) {
	gov := m.autoReviewQuotaGovernor()
	m.autoReviewMu.Lock()
	baseClient := m.autoReviewHTTPClient
	m.autoReviewMu.Unlock()
	apiBase := m.effectiveGitHubAPIBase()
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 20 * time.Second}
	}
	appProv, isAppMode, appErr := m.resolveGitHubAppProvider()
	if isAppMode && appErr != nil {
		return nil, http.StatusUnauthorized, appErr
	}
	originU, originErr := url.Parse(apiBase)
	etagCache := m.autoReviewETags()

	var (
		retriedAuthRefresh bool
		prevRejectedToken  string
	)
	for {
		if until, limited := gov.BackoffUntil(); limited {
			return nil, http.StatusTooManyRequests, fmt.Errorf("github REST rate limit backoff active until %s", until.UTC().Format(time.RFC3339))
		}
		var token string
		if isAppMode {
			appTok, err := appProv.Token(ctx)
			if err != nil {
				if _, limited := autoreview.ObserveTokenExchangeRateLimit(gov, err); limited {
					return nil, http.StatusTooManyRequests, err
				}
				return nil, http.StatusUnauthorized, err
			}
			token = strings.TrimSpace(appTok)
			if retriedAuthRefresh && (token == "" || token == prevRejectedToken) {
				return nil, http.StatusUnauthorized, fmt.Errorf("github GET %s returned HTTP 401 (refreshed GitHub App token unavailable or unchanged)", rawURL)
			}
		} else {
			staticTok, err := m.resolveStaticGitHubTokenWithErr(ctx)
			if err != nil {
				return nil, 0, err
			}
			token = strings.TrimSpace(staticTok)
			if retriedAuthRefresh && (token == "" || token == prevRejectedToken) {
				return nil, http.StatusUnauthorized, fmt.Errorf("github GET %s returned HTTP 401 (refreshed GitHub token unavailable or unchanged)", rawURL)
			}
		}
		copied := *baseClient
		origCheck := baseClient.CheckRedirect
		copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if token != "" && (req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https")) {
				return errors.New("auto-review: refusing non-HTTPS redirect with GitHub token")
			}
			if originErr != nil || req.URL == nil ||
				!strings.EqualFold(req.URL.Scheme, originU.Scheme) ||
				!strings.EqualFold(req.URL.Host, originU.Host) {
				return errors.New("auto-review: refusing cross-origin GitHub redirect")
			}
			if origCheck != nil {
				return origCheck(req, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "treedb-repo-mcp-autoreview")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		var cachedBody []byte
		var hasCachedETag bool
		if etag, prevBody, ok := etagCache.Get(token, rawURL); ok {
			req.Header.Set("If-None-Match", etag)
			cachedBody = prevBody
			hasCachedETag = true
		}
		resp, err := copied.Do(req)
		if err != nil {
			return nil, 0, err
		}
		if resp.StatusCode == http.StatusUnauthorized && token != "" && !retriedAuthRefresh {
			if isAppMode && appProv != nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				appProv.InvalidateToken(token)
				prevRejectedToken = token
				retriedAuthRefresh = true
				continue
			}
			if !isAppMode {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				m.invalidateStaticGitHubToken(token)
				prevRejectedToken = token
				retriedAuthRefresh = true
				continue
			}
		}
		if resp.StatusCode == http.StatusNotModified && hasCachedETag {
			gov.Observe(resp.StatusCode, resp.Header, "")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return cachedBody, http.StatusOK, nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxAutoReviewGitHubRespBytes))
		_ = resp.Body.Close()
		if err != nil {
			return nil, resp.StatusCode, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			gov.Observe(resp.StatusCode, resp.Header, string(body))
			return body, resp.StatusCode, fmt.Errorf("github GET %s returned HTTP %d", rawURL, resp.StatusCode)
		}
		gov.Observe(resp.StatusCode, resp.Header, "")
		if resp.StatusCode == http.StatusOK {
			if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
				etagCache.Put(token, rawURL, etag, body)
			}
		}
		return body, resp.StatusCode, nil
	}
}

func (m *MultiDaemon) discoverOrgOpenPRs(ctx context.Context, org string, cfg config.AutoReviewConfig, skipBefore time.Time) ([]autoreview.PRCandidate, error) {
	apiBase, _, _ := m.autoReviewAPIClient()
	q := url.QueryEscape(fmt.Sprintf("is:pr is:open org:%s", org))
	const (
		perPage  = 100
		maxPages = 5
	)
	type searchHit struct {
		repo      string
		prNumber  int
		updatedAt time.Time
		createdAt time.Time
	}
	var hits []searchHit
	seenHit := make(map[string]struct{}, 64)
	gov := m.autoReviewQuotaGovernor()
	for page := 1; page <= maxPages; page++ {
		if ctx.Err() != nil {
			break
		}
		if allowed, reason := gov.AllowBackgroundPoll(); !allowed {
			m.logf("[auto-review] stopping org discovery (%s) page %d: %s", org, page, reason)
			break
		}
		searchURL := fmt.Sprintf("%s/search/issues?q=%s&sort=updated&order=desc&per_page=%d&page=%d", apiBase, q, perPage, page)
		body, _, err := m.doGitHubGET(ctx, searchURL)
		if err != nil {
			if page == 1 {
				return nil, err
			}
			m.logf("[auto-review] org discovery (%s) page %d warning: %v", org, page, err)
			break
		}
		pageCount := 0
		hitOldBoundary := false
		_, _ = jsonparser.ArrayEach(body, func(val []byte, dt jsonparser.ValueType, _ int, _ error) {
			if dt != jsonparser.Object {
				return
			}
			pageCount++
			num, err := jsonparser.GetInt(val, "number")
			if err != nil || num <= 0 {
				return
			}
			updStr, _ := jsonparser.GetString(val, "updated_at")
			creStr, _ := jsonparser.GetString(val, "created_at")
			upd := parseRFC3339Loose(updStr)
			cre := parseRFC3339Loose(creStr)
			if !skipBefore.IsZero() {
				ref := upd
				if ref.IsZero() {
					ref = cre
				}
				if !ref.IsZero() && ref.Before(skipBefore) {
					hitOldBoundary = true
					return
				}
			}
			repoURL, err := jsonparser.GetString(val, "repository_url")
			if err != nil || repoURL == "" {
				return
			}
			slug := repoSlugFromAPIURL(repoURL)
			if !autoreview.MatchAllowlist(slug, cfg.Allowlist, cfg.Denylist) {
				return
			}
			key := fmt.Sprintf("%s#%d", slug, num)
			if _, dup := seenHit[key]; dup {
				return
			}
			seenHit[key] = struct{}{}
			hits = append(hits, searchHit{
				repo:      slug,
				prNumber:  int(num),
				updatedAt: upd,
				createdAt: cre,
			})
		}, "items")
		if pageCount < perPage || hitOldBoundary {
			break
		}
	}

	out := make([]autoreview.PRCandidate, 0, len(hits))
	for _, h := range hits {
		if ctx.Err() != nil {
			break
		}
		hKey := fmt.Sprintf("%s#%d", h.repo, h.prNumber)
		var (
			cand      autoreview.PRCandidate
			fromCache bool
		)
		if !h.updatedAt.IsZero() {
			m.autoReviewMu.Lock()
			entry, seen := m.autoReviewHydrated[hKey]
			m.autoReviewMu.Unlock()
			if seen && !h.updatedAt.After(entry.updatedAt) {
				cand = entry.cand
				fromCache = true
			}
		}
		if !fromCache {
			if allowed, reason := gov.AllowBackgroundPoll(); !allowed {
				m.logf("[auto-review] stopping org discovery (%s) hydration: %s", org, reason)
				break
			}
			var err error
			cand, _, err = m.hydrateGitHubPR(ctx, h.repo, h.prNumber)
			if err != nil {
				m.logf("[auto-review] hydrate %s#%d warning: %v", h.repo, h.prNumber, err)
				continue
			}
			if !h.updatedAt.IsZero() {
				m.autoReviewMu.Lock()
				if m.autoReviewHydrated == nil {
					m.autoReviewHydrated = make(map[string]autoReviewHydratedEntry, 64)
				}
				if len(m.autoReviewHydrated) >= 2048 {
					clear(m.autoReviewHydrated)
				}
				m.autoReviewHydrated[hKey] = autoReviewHydratedEntry{
					updatedAt: h.updatedAt,
					cand:      cand,
				}
				m.autoReviewMu.Unlock()
			}
		}
		if !candidatePassesFilters(cand, cfg, skipBefore) {
			continue
		}
		out = append(out, cand)
	}
	return out, nil
}

func (m *MultiDaemon) resolveBackgroundDisplayMode(cand autoreview.PRCandidate, cfg config.AutoReviewConfig) string {
	mode := cfg.EffectiveMode()
	if st := m.AutoReviewStore(); st != nil {
		recID := autoreview.ReviewRecordID(cand.Repo, cand.PRNumber, cand.HeadSHA)
		if existing, ok, err := st.Get(recID); err == nil && ok &&
			(autoreview.IsRetryableFailedRecord(existing, time.Now().UTC()) ||
				(!cand.IsDraft && autoreview.IsReopenablePausedFailedRecord(existing))) &&
			strings.TrimSpace(existing.Mode) != "" {
			return autoreview.MoreRestrictiveReviewMode(mode, existing.Mode)
		}
	}
	return mode
}

func (m *MultiDaemon) autoReviewShouldSkipPoll(cand autoreview.PRCandidate, cfg config.AutoReviewConfig) bool {
	st := m.AutoReviewStore()
	if st == nil {
		return false
	}
	recID := autoreview.ReviewRecordID(cand.Repo, cand.PRNumber, cand.HeadSHA)
	if recID == "" {
		return false
	}
	rec, ok, err := st.Get(recID)
	if err != nil || !ok {
		return false
	}
	switch rec.Status {
	case autoreview.StatusRunning:
		// Allow stale running claims through so Manager.RunOnce can reclaim
		// them and reconcile any already-posted GitHub review marker.
		timeout, tErr := cfg.EffectiveTimeout()
		if tErr != nil || timeout <= 0 {
			timeout = config.DefaultAutoReviewTimeout
		}
		staleAfter := 2 * timeout
		if staleAfter < 2*time.Minute {
			staleAfter = 2 * time.Minute
		}
		refUnix := rec.UpdatedAt
		if refUnix <= 0 {
			refUnix = rec.CreatedAt
		}
		if refUnix <= 0 || time.Since(time.Unix(refUnix, 0).UTC()) > staleAfter {
			return false
		}
		return true
	case autoreview.StatusFailed:
		// Allow stale-reclaimed failed records through to worker reconciliation,
		// allow due bounded infrastructure retries through to TryClaim, and allow
		// non-draft PRs to resume previously draft-paused failed retries.
		if rec.StaleReclaimed ||
			autoreview.IsRetryableFailedRecord(rec, time.Now().UTC()) ||
			(!cand.IsDraft && autoreview.IsReopenablePausedFailedRecord(rec)) {
			return false
		}
		return true
	default:
		return true
	}
}

// AutoReviewPRHeadStatus holds read-only GitHub PR HEAD metadata returned by
// CheckAutoReviewPRHead.
type AutoReviewPRHeadStatus struct {
	Repo    string
	PR      int
	PRState string // "open" | "closed" | "merged"
	HeadSHA string
	PRURL   string
	PRTitle string
}

// IsValidGitHubRepoSlug verifies a normalized "owner/repo" slug contains two
// safe GitHub path segments with no dot-segments, wildcards, or control chars.
func IsValidGitHubRepoSlug(normRepo string) bool {
	owner, name, ok := strings.Cut(normRepo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return false
	}
	validSeg := func(seg string) bool {
		if seg == "" || seg == "." || seg == ".." || len(seg) > 100 {
			return false
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
		return true
	}
	return validSeg(owner) && validSeg(name)
}

const autoReviewCheckHeadTimeout = 15 * time.Second

// CheckAutoReviewPRHead fetches the current GitHub HEAD SHA and state for a PR
// without enqueueing or writing any state. Reuses doGitHubGET so GitHub App
// auth, ETag caching, quota backoff, and HTTPS/same-origin redirect guards apply.
func (m *MultiDaemon) CheckAutoReviewPRHead(ctx context.Context, rawRepo string, prNumber int) (AutoReviewPRHeadStatus, int, error) {
	if m == nil {
		return AutoReviewPRHeadStatus{}, http.StatusServiceUnavailable, ErrAutoReviewUnavailable
	}
	normRepo := autoreview.NormalizeRepoPattern(rawRepo)
	if !IsValidGitHubRepoSlug(normRepo) || prNumber <= 0 {
		return AutoReviewPRHeadStatus{}, http.StatusBadRequest, errors.New("repo (owner/repo) and pr (> 0) are required")
	}
	if m.AutoReviewManager() == nil {
		return AutoReviewPRHeadStatus{}, http.StatusServiceUnavailable, ErrAutoReviewUnavailable
	}
	cfg := m.AutoReviewConfig()
	if (len(cfg.Allowlist) > 0 || len(cfg.Denylist) > 0) && !autoreview.MatchAllowlist(normRepo, cfg.Allowlist, cfg.Denylist) {
		return AutoReviewPRHeadStatus{}, http.StatusForbidden, fmt.Errorf("repo %q is not permitted by auto_review allowlist/denylist", normRepo)
	}
	owner, name, _ := strings.Cut(normRepo, "/")
	callCtx, cancel := context.WithTimeout(ctx, autoReviewCheckHeadTimeout)
	defer cancel()
	apiBase, _, _ := m.autoReviewAPIClient()
	prURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", apiBase, url.PathEscape(owner), url.PathEscape(name), prNumber)
	body, status, err := m.doGitHubGET(callCtx, prURL)
	if err != nil {
		if status == http.StatusNotFound {
			return AutoReviewPRHeadStatus{}, http.StatusNotFound, fmt.Errorf("%w: %s#%d", ErrAutoReviewPRNotFound, normRepo, prNumber)
		}
		if status >= 200 && status < 300 {
			return AutoReviewPRHeadStatus{}, http.StatusBadGateway, err
		}
		if status <= 0 || status >= 500 || status == http.StatusServiceUnavailable {
			return AutoReviewPRHeadStatus{}, http.StatusServiceUnavailable, err
		}
		return AutoReviewPRHeadStatus{}, status, err
	}
	out := AutoReviewPRHeadStatus{
		Repo: normRepo,
		PR:   prNumber,
	}
	var (
		rawState string
		merged   bool
		scratch  []byte
	)
	_ = jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "state":
			rawState, _ = jsoncodec.String(val, dt, &scratch)
		case "merged":
			merged, _ = jsoncodec.Bool(val, dt)
		case "title":
			out.PRTitle, _ = jsoncodec.String(val, dt, &scratch)
		case "html_url":
			out.PRURL, _ = jsoncodec.String(val, dt, &scratch)
		case "head":
			if dt == jsonparser.Object {
				if sha, err := jsonparser.GetString(val, "sha"); err == nil {
					out.HeadSHA = strings.TrimSpace(sha)
				}
			}
		}
		return nil
	})
	if merged {
		out.PRState = "merged"
	} else {
		switch strings.ToLower(strings.TrimSpace(rawState)) {
		case "closed":
			out.PRState = "closed"
		case "open":
			out.PRState = "open"
		default:
			out.PRState = strings.ToLower(strings.TrimSpace(rawState))
		}
	}
	if out.HeadSHA == "" {
		return AutoReviewPRHeadStatus{}, http.StatusBadGateway, fmt.Errorf("github PR %s#%d missing head.sha", normRepo, prNumber)
	}
	return out, http.StatusOK, nil
}

func (m *MultiDaemon) hydrateGitHubPR(ctx context.Context, normRepo string, prNumber int) (autoreview.PRCandidate, int, error) {
	cand, _, status, err := m.hydrateGitHubPRWithState(ctx, normRepo, prNumber)
	return cand, status, err
}

func (m *MultiDaemon) hydrateGitHubPRWithState(ctx context.Context, normRepo string, prNumber int) (autoreview.PRCandidate, string, int, error) {
	owner, name, ok := strings.Cut(normRepo, "/")
	if !ok || owner == "" || name == "" {
		return autoreview.PRCandidate{}, "", http.StatusBadRequest, fmt.Errorf("invalid repo %q", normRepo)
	}
	apiBase, _, _ := m.autoReviewAPIClient()
	prURL := fmt.Sprintf("%s/repos/%s/%s/pulls/%d", apiBase, url.PathEscape(owner), url.PathEscape(name), prNumber)
	body, status, err := m.doGitHubGET(ctx, prURL)
	if err != nil {
		return autoreview.PRCandidate{}, "", status, err
	}
	var (
		cand    autoreview.PRCandidate
		prState string
	)
	cand.Repo = normRepo
	cand.PRNumber = prNumber
	var scratch []byte
	_ = jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "state":
			prState, _ = jsoncodec.String(val, dt, &scratch)
		case "title":
			cand.PRTitle, _ = jsoncodec.String(val, dt, &scratch)
		case "body":
			cand.PRBody, _ = jsoncodec.String(val, dt, &scratch)
		case "html_url":
			cand.PRURL, _ = jsoncodec.String(val, dt, &scratch)
		case "draft":
			cand.IsDraft, _ = jsoncodec.Bool(val, dt)
		case "created_at":
			s, _ := jsoncodec.String(val, dt, &scratch)
			cand.CreatedAt = parseRFC3339Loose(s)
		case "updated_at":
			s, _ := jsoncodec.String(val, dt, &scratch)
			cand.UpdatedAt = parseRFC3339Loose(s)
		case "head":
			if dt == jsonparser.Object {
				if sha, err := jsonparser.GetString(val, "sha"); err == nil {
					cand.HeadSHA = strings.TrimSpace(sha)
				}
			}
		case "base":
			if dt == jsonparser.Object {
				if sha, err := jsonparser.GetString(val, "sha"); err == nil {
					cand.BaseSHA = strings.TrimSpace(sha)
				}
				if ref, err := jsonparser.GetString(val, "ref"); err == nil {
					cand.BaseRef = strings.TrimSpace(ref)
				}
			}
		case "user":
			if dt == jsonparser.Object {
				if login, err := jsonparser.GetString(val, "login"); err == nil {
					cand.PRAuthor = strings.TrimSpace(login)
				}
				if utype, err := jsonparser.GetString(val, "type"); err == nil && strings.EqualFold(utype, "Bot") {
					cand.IsBot = true
				}
			}
		}
		return nil
	})
	if strings.HasSuffix(strings.ToLower(cand.PRAuthor), "[bot]") {
		cand.IsBot = true
	}
	if cand.HeadSHA == "" {
		return autoreview.PRCandidate{}, "", http.StatusBadGateway, fmt.Errorf("github PR %s#%d missing head.sha", normRepo, prNumber)
	}
	return cand, strings.ToLower(strings.TrimSpace(prState)), http.StatusOK, nil
}

func repoSlugFromAPIURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	return autoreview.NormalizeRepoPattern(parts[len(parts)-2] + "/" + parts[len(parts)-1])
}

func parseRFC3339Loose(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	if unix, err := strconv.ParseInt(s, 10, 64); err == nil && unix > 0 {
		return time.Unix(unix, 0).UTC()
	}
	return time.Time{}
}

func resolveAutoReviewGitHubToken() string {
	tok, _ := resolveAutoReviewGitHubTokenErr(context.Background())
	return tok
}

func resolveAutoReviewGitHubTokenErr(ctx context.Context) (string, error) {
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v, nil
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "gh", "auth", "token").Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		stderr := strings.ToLower(strings.TrimSpace(string(exitErr.Stderr)))
		if strings.Contains(stderr, "not logged in") ||
			strings.Contains(stderr, "no oauth token") ||
			strings.Contains(stderr, "no token found") ||
			strings.Contains(stderr, "not authenticated") ||
			strings.Contains(stderr, "gh auth login") {
			return "", nil
		}
	}
	statusCode := http.StatusServiceUnavailable
	if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
		statusCode = http.StatusRequestTimeout
	}
	return "", &githubauth.TokenExchangeError{
		Endpoint:   "gh auth token",
		StatusCode: statusCode,
		Body:       err.Error(),
	}
}
