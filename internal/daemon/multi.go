package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

// RepoSummary is a concise freshness and health snapshot for one mounted repository.
type RepoSummary struct {
	Name          string  `json:"name"`
	RepoDir       string  `json:"repo_dir"`
	GitHubRepo    string  `json:"github_repo,omitempty"`
	HeadSHA       string  `json:"head_sha,omitempty"`
	IndexedSHA    string  `json:"indexed_sha,omitempty"`
	LagCommits    int     `json:"lag_commits"`
	LagUnknown    bool    `json:"lag_unknown,omitempty"`
	WatcherState  string  `json:"watcher_state"` // "watching", "degraded", "disabled", "stopped"
	LastGitPoll   string  `json:"last_git_poll,omitempty"`
	LastRepoSync  string  `json:"last_repo_sync,omitempty"`
	LastGitHubPol string  `json:"last_gh_poll,omitempty"`
	DiskMiB       float64 `json:"disk_mib"`
	FilesIndexed  int     `json:"files_indexed"`
	SymbolCount   int     `json:"symbol_count"`
	Health        string  `json:"health"` // "green", "syncing", "stale", "error"
	HealthReason  string  `json:"health_reason,omitempty"`
}

// MultiStatusReport aggregates health, freshness, and full StatusReport snapshots
// across all repositories managed by a MultiDaemon.
type MultiStatusReport struct {
	MultiRepo     bool                    `json:"multi_repo"`
	SocketPath    string                  `json:"socket_path,omitempty"`
	HTTPAddr      string                  `json:"http_addr,omitempty"`
	RepoCount     int                     `json:"repo_count"`
	OverallHealth string                  `json:"overall_health"` // "green", "syncing", "stale", "error"
	Summaries     []RepoSummary           `json:"summaries"`
	Repos         map[string]StatusReport `json:"repos"`
}

// MultiSyncResult aggregates on-demand sync results across one or more mounted repos.
type MultiSyncResult struct {
	Repos  map[string]SyncResult `json:"repos"`
	Errors []string              `json:"errors,omitempty"`
}

// ComputeRepoSummary derives a compact RepoSummary from a full StatusReport.
func ComputeRepoSummary(name string, rep StatusReport) RepoSummary {
	if strings.TrimSpace(name) == "" {
		if strings.TrimSpace(rep.GitHubRepo) != "" {
			name = rep.GitHubRepo
		} else {
			name = rep.RepoDir
		}
	}
	s := RepoSummary{
		Name:         name,
		RepoDir:      rep.RepoDir,
		GitHubRepo:   rep.GitHubRepo,
		HeadSHA:      rep.CurrentHeadSHA,
		DiskMiB:      math.Round((float64(rep.DiskUsageBytes)/(1024*1024))*100) / 100,
		WatcherState: "stopped",
		Health:       "green",
	}
	if rep.RepoSyncState != nil {
		s.IndexedSHA = rep.RepoSyncState.HeadSHA
		s.FilesIndexed = rep.RepoSyncState.FilesIndexed
		s.SymbolCount = rep.RepoSyncState.SymbolsIndexed
		if !rep.RepoSyncState.SyncedAt.IsZero() {
			s.LastRepoSync = rep.RepoSyncState.SyncedAt.UTC().Format(time.RFC3339)
		}
	}
	if rep.GitHubSyncState != nil && !rep.GitHubSyncState.SyncedAt.IsZero() {
		s.LastGitHubPol = rep.GitHubSyncState.SyncedAt.UTC().Format(time.RFC3339)
	}
	if rep.Daemon != nil {
		if rep.Daemon.LastGitPoll != "" {
			s.LastGitPoll = rep.Daemon.LastGitPoll
		}
		if rep.Daemon.LastRepoSync != "" {
			s.LastRepoSync = rep.Daemon.LastRepoSync
		}
		if rep.Daemon.LastGitHubSync != "" {
			s.LastGitHubPol = rep.Daemon.LastGitHubSync
		}
		switch {
		case rep.Daemon.WatchDegraded:
			s.WatcherState = "degraded"
		case rep.Daemon.Watching:
			s.WatcherState = "watching"
		default:
			s.WatcherState = "disabled"
		}
	}

	if s.HeadSHA != "" && s.IndexedSHA != "" && s.HeadSHA != s.IndexedSHA {
		lag, ok := gitCommitLag(rep.RepoDir, s.IndexedSHA, s.HeadSHA)
		if ok {
			s.LagCommits = lag
		} else {
			s.LagUnknown = true
		}
	}

	switch {
	case rep.Daemon != nil && rep.Daemon.LastRepoError != "":
		s.Health = "error"
		s.HealthReason = "repo sync: " + rep.Daemon.LastRepoError
	case rep.Daemon != nil && rep.Daemon.LastGitError != "":
		s.Health = "error"
		s.HealthReason = "git poll: " + rep.Daemon.LastGitError
	case rep.Daemon != nil && rep.Daemon.LastGitHubError != "":
		s.Health = "error"
		s.HealthReason = "github sync: " + rep.Daemon.LastGitHubError
	case rep.Daemon != nil && rep.Daemon.InitialSyncing:
		s.Health = "syncing"
		s.HealthReason = "initial sync in progress"
	case rep.RepoSyncState == nil || (s.HeadSHA != "" && s.IndexedSHA == ""):
		s.Health = "stale"
		s.HealthReason = "repository has not been indexed yet"
	case s.HeadSHA != "" && s.IndexedSHA != "" && s.HeadSHA != s.IndexedSHA:
		s.Health = "stale"
		if s.LagUnknown || s.LagCommits == 0 {
			s.HealthReason = fmt.Sprintf("indexed %s differs from HEAD %s", shortSHA(s.IndexedSHA), shortSHA(s.HeadSHA))
		} else {
			s.HealthReason = fmt.Sprintf("indexed %s is %d commit(s) behind HEAD %s", shortSHA(s.IndexedSHA), s.LagCommits, shortSHA(s.HeadSHA))
		}
	}
	return s
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func gitCommitLag(repoDir, indexedSHA, headSHA string) (int, bool) {
	if repoDir == "" || indexedSHA == "" || headSHA == "" {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-list", "--count", indexedSHA+".."+headSHA)
	out, err := cmd.Output()
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func combineOverallHealth(summaries []RepoSummary) string {
	order := map[string]int{
		"green":   0,
		"syncing": 1,
		"stale":   2,
		"error":   3,
	}
	worst := "green"
	for _, s := range summaries {
		if order[s.Health] > order[worst] {
			worst = s.Health
		}
	}
	return worst
}

// MountedRepo represents one isolated repository managed by a MultiDaemon.
type MountedRepo struct {
	Name   string
	Store  *store.Store
	Daemon *Daemon
	Engine *search.Engine
}

// MultiDaemon coordinates multiple isolated per-repo Daemons behind a single
// Unix socket and optional Streamable HTTP endpoint.
type MultiDaemon struct {
	socketPath string
	httpAddr   string
	logf       func(format string, args ...any)
	repos      []*MountedRepo
	byLower    map[string]*MountedRepo
}

// NewMulti opens an isolated RW Store and Daemon for every entry in configs.
// If any repository fails to open, previously opened stores are closed cleanly.
func NewMulti(configs []config.NamedRepoConfig, socketPath, httpAddr string, opts Options) (*MultiDaemon, error) {
	if len(configs) == 0 {
		return nil, errors.New("multi-daemon: at least one repository is required")
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	md := &MultiDaemon{
		socketPath: strings.TrimSpace(socketPath),
		httpAddr:   strings.TrimSpace(httpAddr),
		logf:       logf,
		repos:      make([]*MountedRepo, 0, len(configs)),
		byLower:    make(map[string]*MountedRepo, len(configs)),
	}
	for _, item := range configs {
		name := strings.TrimSpace(item.Name)
		if name == "" {
			_ = md.Close()
			return nil, errors.New("multi-daemon: empty repository name")
		}
		lower := strings.ToLower(name)
		if _, dup := md.byLower[lower]; dup {
			_ = md.Close()
			return nil, fmt.Errorf("multi-daemon: duplicate repository name %q", name)
		}
		st, err := store.Open(item.Config, false)
		if err != nil {
			_ = md.Close()
			return nil, fmt.Errorf("open store for %q: %w", name, err)
		}
		repoLogf := func(format string, args ...any) {
			logf("[%s] "+format, append([]any{name}, args...)...)
		}
		d, err := New(st, Options{GitHubClient: opts.GitHubClient, Logf: repoLogf})
		if err != nil {
			_ = st.Close()
			_ = md.Close()
			return nil, fmt.Errorf("init daemon for %q: %w", name, err)
		}
		mr := &MountedRepo{
			Name:   name,
			Store:  st,
			Daemon: d,
			Engine: d.Engine(),
		}
		md.repos = append(md.repos, mr)
		md.byLower[lower] = mr
	}
	return md, nil
}

// Close closes every mounted repository's TreeDB store.
func (m *MultiDaemon) Close() error {
	var errs []error
	for _, r := range m.repos {
		if r != nil && r.Store != nil {
			if err := r.Store.Close(); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", r.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// Repos returns all mounted repositories in registry order.
func (m *MultiDaemon) Repos() []*MountedRepo {
	out := make([]*MountedRepo, len(m.repos))
	copy(out, m.repos)
	return out
}

// StartBackgroundSync starts fsnotify watchers, git pollers, GitHub pollers,
// and maintenance loops for every mounted repository.
func (m *MultiDaemon) StartBackgroundSync(ctx context.Context) func() {
	waits := make([]func(), 0, len(m.repos))
	for _, r := range m.repos {
		waits = append(waits, r.Daemon.StartBackgroundSync(ctx))
	}
	return func() {
		for _, w := range waits {
			if w != nil {
				w()
			}
		}
	}
}

// StartInitialSync launches asynchronous startup synchronization for every mounted repository.
func (m *MultiDaemon) StartInitialSync(ctx context.Context) func() {
	waits := make([]func(), 0, len(m.repos))
	for _, r := range m.repos {
		waits = append(waits, r.Daemon.StartInitialSync(ctx))
	}
	return func() {
		for _, w := range waits {
			if w != nil {
				w()
			}
		}
	}
}

// MultiStatus builds the unified MultiStatusReport across all mounted repositories.
func (m *MultiDaemon) MultiStatus() MultiStatusReport {
	summaries := make([]RepoSummary, len(m.repos))
	reposMap := make(map[string]StatusReport, len(m.repos))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, r := range m.repos {
		wg.Add(1)
		go func(idx int, mr *MountedRepo) {
			defer wg.Done()
			rep := mr.Daemon.Status()
			sum := ComputeRepoSummary(mr.Name, rep)
			mu.Lock()
			summaries[idx] = sum
			reposMap[mr.Name] = rep
			mu.Unlock()
		}(i, r)
	}
	wg.Wait()
	return MultiStatusReport{
		MultiRepo:     true,
		SocketPath:    m.socketPath,
		HTTPAddr:      m.httpAddr,
		RepoCount:     len(m.repos),
		OverallHealth: combineOverallHealth(summaries),
		Summaries:     summaries,
		Repos:         reposMap,
	}
}

// TriggerSyncAll runs TriggerSync across all mounted repositories concurrently.
func (m *MultiDaemon) TriggerSyncAll(ctx context.Context, doRepo, doGitHub, doMaintain bool) (MultiSyncResult, error) {
	out := MultiSyncResult{
		Repos: make(map[string]SyncResult, len(m.repos)),
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, r := range m.repos {
		wg.Add(1)
		go func(mr *MountedRepo) {
			defer wg.Done()
			res, err := mr.Daemon.TriggerSync(ctx, doRepo, doGitHub, doMaintain)
			mu.Lock()
			out.Repos[mr.Name] = res
			if err != nil {
				out.Errors = append(out.Errors, fmt.Sprintf("%s: %v", mr.Name, err))
			}
			mu.Unlock()
		}(r)
	}
	wg.Wait()
	if len(out.Errors) > 0 {
		return out, errors.New(strings.Join(out.Errors, "; "))
	}
	return out, nil
}

// Serve binds the shared Unix socket and optional HTTP listener and blocks until ctx is canceled.
func (m *MultiDaemon) Serve(ctx context.Context, mcpHandler http.Handler) error {
	return m.ServeWithReady(ctx, mcpHandler, nil)
}

// ServeWithReady binds listeners first, calls onReady once listening, then blocks until ctx is canceled.
func (m *MultiDaemon) ServeWithReady(ctx context.Context, mcpHandler http.Handler, onReady func()) error {
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		st := m.MultiStatus()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":             st.OverallHealth != "error",
			"multi_repo":     true,
			"repo_count":     st.RepoCount,
			"overall_health": st.OverallHealth,
			"summaries":      st.Summaries,
		})
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if qRepo := strings.TrimSpace(r.URL.Query().Get("repo")); qRepo != "" {
			mr, err := m.resolveRepoHTTP(qRepo)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(mr.Daemon.Status())
			return
		}
		_ = json.NewEncoder(w).Encode(m.MultiStatus())
	})

	var servers []*http.Server
	var listeners []net.Listener
	errCh := make(chan error, 2)

	if m.socketPath != "" {
		if err := prepareUnixSocket(m.socketPath); err != nil {
			return err
		}
		ln, err := net.Listen("unix", m.socketPath)
		if err != nil {
			return fmt.Errorf("listen unix %q: %w", m.socketPath, err)
		}
		if chmodErr := os.Chmod(m.socketPath, 0o600); chmodErr != nil {
			_ = ln.Close()
			_ = os.Remove(m.socketPath)
			return fmt.Errorf("chmod unix socket %q: %w", m.socketPath, chmodErr)
		}
		listeners = append(listeners, ln)
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		m.logf("[multi-daemon] listening on unix://%s (%d repos)", m.socketPath, len(m.repos))
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("unix serve: %w", err)
			}
		}()
	}

	if m.httpAddr != "" {
		ln, err := net.Listen("tcp", m.httpAddr)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return fmt.Errorf("listen tcp %q: %w", m.httpAddr, err)
		}
		listeners = append(listeners, ln)
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		m.logf("[multi-daemon] listening on http://%s/mcp (%d repos; health: /health, status: /status)", ln.Addr().String(), len(m.repos))
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("http serve: %w", err)
			}
		}()
	}

	if len(servers) == 0 {
		return errors.New("multi-daemon: neither socket_path nor http_addr is configured")
	}
	if onReady != nil {
		onReady()
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shutCtx)
	}
	if m.socketPath != "" {
		_ = os.Remove(m.socketPath)
	}
	return serveErr
}

func (m *MultiDaemon) resolveRepoHTTP(qRepo string) (*MountedRepo, error) {
	lower := strings.ToLower(strings.TrimSpace(qRepo))
	if mr, ok := m.byLower[lower]; ok {
		return mr, nil
	}
	var suffixMatches []*MountedRepo
	for _, mr := range m.repos {
		if strings.HasSuffix(strings.ToLower(mr.Name), "/"+lower) {
			suffixMatches = append(suffixMatches, mr)
		}
	}
	if len(suffixMatches) == 1 {
		return suffixMatches[0], nil
	}
	if len(suffixMatches) > 1 {
		return nil, fmt.Errorf("ambiguous repo %q", qRepo)
	}
	return nil, fmt.Errorf("unknown repo %q", qRepo)
}

// FetchMultiStatusOverUnix queries GET /status from a live multi-repo daemon
// listening on sockPath.
func FetchMultiStatusOverUnix(ctx context.Context, sockPath string) (MultiStatusReport, error) {
	tr := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dialCtx, "unix", sockPath)
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/status", nil)
	if err != nil {
		return MultiStatusReport{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return MultiStatusReport{}, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		return MultiStatusReport{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return MultiStatusReport{}, fmt.Errorf("daemon /status HTTP %d: %s", resp.StatusCode, strings.TrimSpace(buf.String()))
	}
	var out MultiStatusReport
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		return MultiStatusReport{}, fmt.Errorf("decode multi-status: %w", err)
	}
	if !out.MultiRepo {
		return MultiStatusReport{}, errors.New("socket responded with single-repo status, not multi-repo daemon")
	}
	return out, nil
}
