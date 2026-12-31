package daemon

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/githubauth"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/symbols"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/snapshot"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
	treedb "treedb.dev"
	"treedb.dev/objstore/backup"
)

// RepoSummary is a concise freshness and health snapshot for one mounted repository.
type RepoSummary struct {
	Name                 string   `json:"name"`
	RepoDir              string   `json:"repo_dir"`
	GitHubRepo           string   `json:"github_repo,omitempty"`
	Aliases              []string `json:"aliases,omitempty"`
	HeadSHA              string   `json:"head_sha,omitempty"`
	IndexedSHA           string   `json:"indexed_sha,omitempty"`
	LagCommits           int      `json:"lag_commits"`
	LagUnknown           bool     `json:"lag_unknown,omitempty"`
	WatcherState         string   `json:"watcher_state"` // "watching", "degraded", "disabled", "stopped"
	LastGitPoll          string   `json:"last_git_poll,omitempty"`
	LastRepoSync         string   `json:"last_repo_sync,omitempty"`
	LastGitHubPol        string   `json:"last_gh_poll,omitempty"`
	DiskMiB              float64  `json:"disk_mib"`
	FilesIndexed         int      `json:"files_indexed"`
	SymbolCount          int      `json:"symbol_count"`
	Health               string   `json:"health"` // "green", "syncing", "stale", "error"
	HealthReason         string   `json:"health_reason,omitempty"`
	Pinned               bool     `json:"pinned"`
	AutoManaged          bool     `json:"auto_managed,omitempty"`
	AddedAt              string   `json:"added_at,omitempty"`
	AddedBy              string   `json:"added_by,omitempty"`
	LastUsedAt           string   `json:"last_used_at,omitempty"`
	IdleDays             float64  `json:"idle_days,omitempty"`
	Queries24h           int      `json:"queries_24h,omitempty"`
	TotalQueries         int64    `json:"total_queries,omitempty"`
	EmbeddingState       string   `json:"embedding_state,omitempty"` // "disabled", "pending", "backfilling", "ready", "error"
	EmbeddingProgressPct float64  `json:"embedding_progress_pct,omitempty"`
	EmbeddingChunksDone  int      `json:"embedding_chunks_done,omitempty"`
	EmbeddingChunksTotal int      `json:"embedding_chunks_total,omitempty"`
	EmbeddingError       string   `json:"embedding_error,omitempty"`
	SourceKind           string   `json:"source_kind,omitempty"`
	IndexPDFs            bool     `json:"index_pdfs,omitempty"`
	IndexRichDocs        bool     `json:"index_rich_docs,omitempty"`
	DocOutlinesCount     int      `json:"doc_outlines_count,omitempty"`
	CaptionAnchorsCount  int      `json:"caption_anchors_count,omitempty"`
	DocEdgesCount        int      `json:"doc_edges_count,omitempty"`
	PDFOCRMode           string   `json:"pdf_ocr_mode,omitempty"`
}

// MultiStatusReport aggregates health, freshness, and full StatusReport snapshots
// across all repositories managed by a MultiDaemon.
type MultiStatusReport struct {
	MultiRepo     bool                            `json:"multi_repo"`
	SocketPath    string                          `json:"socket_path,omitempty"`
	HTTPAddr      string                          `json:"http_addr,omitempty"`
	DefaultRepo   string                          `json:"default_repo,omitempty"`
	RepoCount     int                             `json:"repo_count"`
	OverallHealth string                          `json:"overall_health"` // "green", "syncing", "stale", "error"
	BackfillQueue []string                        `json:"backfill_queue,omitempty"`
	GitHubQuota   *autoreview.GitHubQuotaSnapshot `json:"github_quota,omitempty"`
	ObjStore      *ObjStoreStatus                 `json:"objstore,omitempty"`
	Summaries     []RepoSummary                   `json:"summaries"`
	Repos         map[string]StatusReport         `json:"repos"`
}

// MultiSyncResult aggregates on-demand sync results across one or more mounted repos.
type MultiSyncResult struct {
	Repos  map[string]SyncResult `json:"repos"`
	Errors []string              `json:"errors,omitempty"`
}

// RegisterRepoRequest specifies parameters for dynamically mounting a repository.
type RegisterRepoRequest struct {
	GitHubRepo        string   `json:"github_repo,omitempty"`
	Path              string   `json:"path,omitempty"`
	Name              string   `json:"name,omitempty"`
	Aliases           []string `json:"aliases,omitempty"`
	IncludeExtensions []string `json:"include_extensions,omitempty"`
	SourceKind        string   `json:"source_kind,omitempty"`
	IndexPDFs         *bool    `json:"index_pdfs,omitempty"`
	IndexRichDocs     *bool    `json:"index_rich_docs,omitempty"`
	MaxDocBytes       int64    `json:"max_doc_bytes,omitempty"`
	PDFOCR            string   `json:"pdf_ocr,omitempty"`
	PDFOCRCmd         string   `json:"pdf_ocr_cmd,omitempty"`
	PDFOCRConcurrency int      `json:"pdf_ocr_concurrency,omitempty"`
	PDFOCRMaxPages    int      `json:"pdf_ocr_max_pages,omitempty"`
	PDFOCRTimeout     string   `json:"pdf_ocr_timeout,omitempty"`
	Pinned            bool     `json:"pinned,omitempty"`
	SyncGitHub        *bool    `json:"sync_github,omitempty"`
	DisableGitHub     *bool    `json:"disable_github,omitempty"`
	AddedBy           string   `json:"added_by,omitempty"`
	WaitLexicalSec    int      `json:"wait_lexical_sec,omitempty"`
	SkipSnapshotPull  bool     `json:"skip_snapshot_pull,omitempty"`
}

// RegisterRepoResult reports the outcome of a dynamic RegisterRepo call.
type RegisterRepoResult struct {
	Name                 string   `json:"name"`
	GitHubRepo           string   `json:"github_repo,omitempty"`
	Aliases              []string `json:"aliases,omitempty"`
	IncludeExtensions    []string `json:"include_extensions,omitempty"`
	SourceKind           string   `json:"source_kind,omitempty"`
	IndexPDFs            bool     `json:"index_pdfs,omitempty"`
	IndexRichDocs        bool     `json:"index_rich_docs,omitempty"`
	RepoDir              string   `json:"repo_dir"`
	DataDir              string   `json:"data_dir"`
	Pinned               bool     `json:"pinned"`
	SyncGitHub           bool     `json:"sync_github"`
	AutoManaged          bool     `json:"auto_managed"`
	AlreadyMounted       bool     `json:"already_mounted,omitempty"`
	HydratedFromSnapshot bool     `json:"hydrated_from_snapshot,omitempty"`
	LexicalReady         bool     `json:"lexical_ready"`
	EmbeddingState       string   `json:"embedding_state"`
	Message              string   `json:"message"`
}

// BackfillStatus tracks live two-stage backfill state for one MountedRepo.
type BackfillStatus struct {
	mu          sync.RWMutex
	State       string // "disabled", "pending", "backfilling", "ready", "error"
	Done        int
	Total       int
	ProgressPct float64
	LastError   string
}

func (e *BackfillStatus) Snapshot() (state string, done, total int, pct float64, lastErr string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.State, e.Done, e.Total, e.ProgressPct, e.LastError
}

func (e *BackfillStatus) SetState(state, lastErr string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.State = state
	e.LastError = lastErr
	if state == "ready" {
		e.ProgressPct = 100
	}
}

func (e *BackfillStatus) SetProgress(done, total int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.Done = done
	e.Total = total
	if total > 0 {
		pct := float64(done) * 100.0 / float64(total)
		if pct > 100 {
			pct = 100
		}
		e.ProgressPct = math.Round(pct*10) / 10
	}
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
		Name:                name,
		RepoDir:             rep.RepoDir,
		GitHubRepo:          rep.GitHubRepo,
		SourceKind:          rep.SourceKind,
		IndexPDFs:           rep.IndexPDFs,
		IndexRichDocs:       rep.IndexRichDocs,
		DocOutlinesCount:    rep.DocOutlinesCount,
		CaptionAnchorsCount: rep.CaptionAnchorsCount,
		DocEdgesCount:       rep.DocEdgesCount,
		PDFOCRMode:          rep.PDFOCRMode,
		HeadSHA:             rep.CurrentHeadSHA,
		DiskMiB:             math.Round((float64(rep.DiskUsageBytes)/(1024*1024))*100) / 100,
		WatcherState:        "stopped",
		Health:              "green",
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
	Name                       string
	Aliases                    []string
	Store                      *store.Store
	Daemon                     *Daemon
	Engine                     *search.Engine
	Memory                     *memory.Service
	Pinned                     bool
	AutoManaged                bool
	GitPollIntervalExplicit    bool
	GitHubPollIntervalExplicit bool
	AddedAt                    time.Time
	addedAtExplicit            bool
	AddedBy                    string
	EmbedStatus                BackfillStatus
	lastTouchedUnixNano        atomic.Int64
	purgedAtActivityNano       atomic.Int64

	mu         *sync.RWMutex
	lifeMu     sync.Mutex
	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	cancel     context.CancelFunc
	wait       func()
}

func (mr *MountedRepo) repoContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	childCtx, cancel := context.WithCancel(parent)
	if mr == nil {
		return childCtx, cancel
	}
	mr.lifeMu.Lock()
	lifeCtx := mr.lifeCtx
	mr.lifeMu.Unlock()
	if lifeCtx == nil {
		return childCtx, cancel
	}
	stop := context.AfterFunc(lifeCtx, cancel)
	return childCtx, func() {
		stop()
		cancel()
	}
}

func (mr *MountedRepo) cancelLifecycle() {
	if mr == nil {
		return
	}
	mr.lifeMu.Lock()
	lifeCancel := mr.lifeCancel
	bgCancel := mr.cancel
	mr.lifeMu.Unlock()
	if lifeCancel != nil {
		lifeCancel()
	}
	if bgCancel != nil {
		bgCancel()
	}
}

func (mr *MountedRepo) waitBackground() {
	if mr == nil {
		return
	}
	mr.lifeMu.Lock()
	wait := mr.wait
	mr.lifeMu.Unlock()
	if wait != nil {
		wait()
	}
}

// ActiveStore returns the live *store.Store for mr, delegating through
// mr.Daemon when available so store reopens are observed immediately.
func (mr *MountedRepo) ActiveStore() *store.Store {
	if mr == nil {
		return nil
	}
	if mr.Daemon != nil {
		return mr.Daemon.Store()
	}
	return mr.Store
}

// ActiveEngine returns the live *search.Engine for mr, delegating through
// mr.Daemon when available.
func (mr *MountedRepo) ActiveEngine() *search.Engine {
	if mr == nil {
		return nil
	}
	if mr.Daemon != nil {
		return mr.Daemon.Engine()
	}
	return mr.Engine
}

// ActiveMemory returns the live *memory.Service for mr, delegating through
// mr.Daemon when available.
func (mr *MountedRepo) ActiveMemory() *memory.Service {
	if mr == nil {
		return nil
	}
	if mr.Daemon != nil {
		return mr.Daemon.Memory()
	}
	if mr.Memory != nil {
		return mr.Memory
	}
	if mr.Store != nil {
		return memory.NewService(mr.Store)
	}
	return nil
}

// ActiveConfig returns the repository's Config via mr.Daemon or mr.Store.
func (mr *MountedRepo) ActiveConfig() config.Config {
	if mr == nil {
		return config.Config{}
	}
	if mr.Daemon != nil {
		return mr.Daemon.Config()
	}
	if mr.Store != nil {
		return mr.Store.Config()
	}
	return config.Config{}
}

// SnapshotAliases returns a race-free copy of mr.Aliases.
func (mr *MountedRepo) SnapshotAliases() []string {
	if mr == nil {
		return nil
	}
	if mr.mu != nil {
		mr.mu.RLock()
		defer mr.mu.RUnlock()
	}
	if len(mr.Aliases) == 0 {
		return nil
	}
	return append([]string(nil), mr.Aliases...)
}

// IsPinned returns mr.Pinned safely.
func (mr *MountedRepo) IsPinned() bool {
	if mr == nil {
		return false
	}
	if mr.mu != nil {
		mr.mu.RLock()
		defer mr.mu.RUnlock()
	}
	return mr.Pinned
}

func (mr *MountedRepo) closeRuntime() error {
	if mr == nil {
		return nil
	}
	if mr.Daemon != nil {
		return mr.Daemon.Close()
	}
	if mr.Store != nil {
		return mr.Store.Close()
	}
	return nil
}

// MultiDaemon coordinates multiple isolated per-repo Daemons behind a single
// Unix socket and optional Streamable HTTP endpoint, with optional dynamic repo
// registration, serialized GPU embedding backfill, idle eviction, and TreeDB telemetry.
type MultiDaemon struct {
	socketPath    string
	httpAddr      string
	boundHTTPAddr string
	opts          Options
	logf          func(format string, args ...any)

	mu           sync.RWMutex
	repos        []*MountedRepo
	byLower      map[string]*MountedRepo
	aliasToRepos map[string][]*MountedRepo

	regMu        sync.Mutex
	registryPath string
	regConfig    config.RegistryConfig

	control          *telemetry.ControlStore
	controlDir       string
	traces           *traces.TraceStore
	otlpHandler      *traces.OTLPHandler
	globalStore      *store.Store
	globalMem        *memory.Service
	dashboardHandler http.Handler
	httpBestEffort   bool

	bgMu        sync.Mutex
	bgCtx       context.Context
	fleetSched  *fleetScheduler
	maintainSem chan struct{}
	warmupSem   chan struct{}

	backfillMu           sync.Mutex
	backfillCh           chan string
	backfillQueued       map[string]bool
	backfillOrder        []string
	backfillActive       string
	backfillRequeueDelay time.Duration
	embedTelemetry       atomic.Pointer[embedTelemetryTracker]

	storageTrendMu             sync.Mutex
	lastStorageTrend           time.Time
	storageHygieneSemMu        sync.Mutex
	storageHygieneSem          chan struct{}                                       // lazy daemon-scoped limiter; permits held until task returns
	storageHygieneScanTimeout  time.Duration                                       // optional test override; defaults to storageTrendScanTimeout
	storageHygienePerDBTimeout time.Duration                                       // optional test override; defaults to storageTrendPerDBTimeout
	storageHygieneWorkers      int                                                 // optional test override; defaults to storageTrendDefaultWorkers
	storageHygieneTasksHook    func([]fleetHygieneScanTask) []fleetHygieneScanTask // optional test hook

	watchdogMu               sync.RWMutex
	watchdogScanSeq          atomic.Uint64
	lastWatchdogSeq          uint64
	planErrorStreaks         map[string]int
	sealedLeafGenStreaks     map[string]int
	lastWatchdogReportAt     string
	lastWatchdogWarningsByDB map[string][]telemetry.StorageWarning
	processLimitsFn          func() telemetry.ProcessResourceHealth // optional test hook; defaults to telemetry.CurrentProcessResourceLimits

	statusCache          atomic.Pointer[multiStatusCacheEntry]
	statusRefreshRunning atomic.Bool
	statusCacheGen       atomic.Uint64
	statusRefreshMu      sync.Mutex
	statusClosed         bool
	statusRefreshWg      sync.WaitGroup
	multiStatusFn        func() MultiStatusReport // optional test hook; defaults to m.MultiStatus

	autoReviewMu         sync.Mutex
	autoReviewStore      *autoreview.Store
	autoReviewMgr        *autoreview.Manager
	autoReviewCancel     context.CancelFunc
	autoReviewWg         sync.WaitGroup
	autoReviewAPIBase    string
	autoReviewHTTPClient *http.Client
	autoReviewRunner     autoreview.Runner
	autoReviewPoster     autoreview.Poster
	autoReviewETagCache  *autoreview.ETagCache
	autoReviewQuota      *autoreview.GitHubQuotaGovernor
	githubAppProvider    *githubauth.AppTokenProvider
	autoReviewGHCLITok   string
	autoReviewGHCLITokAt time.Time
	autoReviewHydrated   map[string]autoReviewHydratedEntry

	s3Mu  sync.RWMutex
	s3Mgr *backup.Manager

	initialSyncConcurrency int              // optional test override; defaults to defaultInitialSyncConcurrency
	nowFn                  func() time.Time // optional test hook; defaults to time.Now().UTC()
}

const (
	defaultInitialSyncConcurrency = 4
	// Tiered minimum GitHub poll intervals for unpinned repos without an
	// explicit per-repo github_poll_interval override. Pinned repos and
	// explicitly overridden repos keep their configured github_poll_interval.
	defaultUnpinnedGitHubPollMinInterval     = 5 * time.Minute
	defaultIdleUnpinnedGitHubPollMinInterval = 15 * time.Minute
	defaultGitHubPollIdleThreshold           = 1 * time.Hour

	// Idle mounted-repo TreeDB read/frame cache reclamation window and periodic
	// sweep cadence. Repos explicitly queried (or explicitly RegisterRepo-added)
	// within defaultMountedRepoReadCacheIdleTTL keep full warm caches; query-idle
	// repos release outer-leaf and grouped-frame read caches back to 0 B while
	// staying mounted and open.
	defaultMountedRepoReadCacheIdleTTL = 15 * time.Minute
	defaultIdleReadCacheSweepInterval  = 5 * time.Minute
	defaultTreeSitterPoolIdleTTL       = 2 * time.Minute
)

func (m *MultiDaemon) now() time.Time {
	if m != nil && m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now().UTC()
}

func (m *MultiDaemon) repoLastActivityAt(mr *MountedRepo, now time.Time) time.Time {
	if mr == nil {
		return time.Time{}
	}
	lastActivity := mr.AddedAt
	if ns := mr.lastTouchedUnixNano.Load(); ns > 0 {
		if touched := time.Unix(0, ns).UTC(); touched.After(lastActivity) {
			lastActivity = touched
		}
	}
	if m != nil && m.control != nil {
		if lastUsed := m.control.RepoLastUsedAt(mr.Name); lastUsed.After(lastActivity) {
			if m.nowFn == nil || !lastUsed.After(now.Add(5*time.Second)) {
				lastActivity = lastUsed
			}
		}
	}
	return lastActivity
}

// repoQueryLastActivityAt returns the latest explicit user/agent query or
// explicit dynamic-mount timestamp for mr. Unlike repoLastActivityAt, static
// repos.toml entries without an explicit AddedAt do not synthesize boot time as
// query activity, so never-queried or long-idle pinned repos can release cold
// startup/poll read caches immediately.
func (m *MultiDaemon) repoQueryLastActivityAt(mr *MountedRepo, now time.Time) time.Time {
	if mr == nil {
		return time.Time{}
	}
	var lastActivity time.Time
	if mr.addedAtExplicit {
		lastActivity = mr.AddedAt
	}
	if ns := mr.lastTouchedUnixNano.Load(); ns > 0 {
		if touched := time.Unix(0, ns).UTC(); touched.After(lastActivity) {
			lastActivity = touched
		}
	}
	if m != nil && m.control != nil {
		if lastUsed := m.control.RepoLastUsedAt(mr.Name); lastUsed.After(lastActivity) {
			if m.nowFn == nil || !lastUsed.After(now.Add(5*time.Second)) {
				lastActivity = lastUsed
			}
		}
	}
	return lastActivity
}

func (m *MultiDaemon) isMountedRepoQueryIdle(mr *MountedRepo, now time.Time) bool {
	if mr == nil {
		return false
	}
	lastActivity := m.repoQueryLastActivityAt(mr, now)
	if lastActivity.IsZero() {
		return true
	}
	return now.Sub(lastActivity) >= defaultMountedRepoReadCacheIdleTTL
}

func (m *MultiDaemon) purgeMountedRepoReadCachesIfIdle(mr *MountedRepo, now time.Time) bool {
	if m == nil || mr == nil || (mr.Daemon != nil && mr.Daemon.IsClosed()) || !m.isMountedRepoQueryIdle(mr, now) {
		return false
	}
	st := mr.ActiveStore()
	if st == nil {
		return false
	}
	var activityNano int64
	if lastAct := m.repoQueryLastActivityAt(mr, now); !lastAct.IsZero() {
		activityNano = lastAct.UnixNano()
	}
	needVectorTransitionPurge := activityNano > 0 && activityNano != mr.purgedAtActivityNano.Load()
	if !st.HasRetainedReadCaches() && !needVectorTransitionPurge {
		return false
	}
	if (mr.Daemon != nil && mr.Daemon.IsClosed()) || !m.isMountedRepoQueryIdle(mr, now) {
		return false
	}
	st.PurgeReadCaches()
	if activityNano > 0 {
		mr.purgedAtActivityNano.Store(activityNano)
	}
	return true
}

func (m *MultiDaemon) purgeFleetIdleReadCaches(ctx context.Context, now time.Time) int {
	if m == nil || (ctx != nil && ctx.Err() != nil) {
		return 0
	}
	symbols.ReleaseIdlePoolsIfUnusedFor(now, defaultTreeSitterPoolIdleTTL)
	purged := 0
	for _, mr := range m.Repos() {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if m.purgeMountedRepoReadCachesIfIdle(mr, now) {
			purged++
		}
	}
	return purged
}

// effectiveGitPollInterval computes the adaptive git poll cadence for mr:
//   - Pinned repos or repos with an explicit per-repo git_poll_interval keep
//     their configured git_poll_interval (e.g. 60s).
//   - Unpinned repos back off by idle age since last use:
//     < 1h: max(base, 2m); 1h..24h: max(base, 10m); >= 24h: max(base, 30m).
func (m *MultiDaemon) effectiveGitPollInterval(mr *MountedRepo) time.Duration {
	if mr == nil {
		return 0
	}
	base := mr.ActiveConfig().GitPollInterval
	if base <= 0 {
		return 0
	}
	now := m.now()
	lastActivity := m.repoLastActivityAt(mr, now)
	return computeAdaptiveGitPollInterval(base, mr.IsPinned(), mr.GitPollIntervalExplicit, lastActivity, now)
}

// effectiveGitHubPollInterval computes the adaptive GitHub poll cadence for mr:
//   - Pinned repos or repos with an explicit per-repo github_poll_interval keep
//     their configured github_poll_interval (e.g. 60s).
//   - Active unpinned repos (added or queried within defaultGitHubPollIdleThreshold)
//     poll at max(base, 5m).
//   - Idle unpinned repos (no activity for >= defaultGitHubPollIdleThreshold)
//     poll at max(base, 15m).
func (m *MultiDaemon) effectiveGitHubPollInterval(mr *MountedRepo) time.Duration {
	if mr == nil {
		return 0
	}
	base := mr.ActiveConfig().GitHubPollInterval
	if base <= 0 {
		return 0
	}
	if mr.GitHubPollIntervalExplicit || mr.IsPinned() {
		return base
	}
	now := m.now()
	lastActivity := m.repoLastActivityAt(mr, now)
	minInterval := defaultUnpinnedGitHubPollMinInterval
	if lastActivity.IsZero() || now.Sub(lastActivity) >= defaultGitHubPollIdleThreshold {
		minInterval = defaultIdleUnpinnedGitHubPollMinInterval
	}
	if base >= minInterval {
		return base
	}
	return minInterval
}

type autoReviewHydratedEntry struct {
	updatedAt time.Time
	cand      autoreview.PRCandidate
}

type multiStatusCacheEntry struct {
	report   MultiStatusReport
	cachedAt time.Time
	gen      uint64
}

// NewMulti opens an isolated RW Store and Daemon for every entry in configs.
// If any repository fails to open, previously opened stores are closed cleanly.
func NewMulti(configs []config.NamedRepoConfig, socketPath, httpAddr string, opts Options) (*MultiDaemon, error) {
	return NewMultiWithRegistry("", config.RegistryConfig{}, configs, socketPath, httpAddr, opts)
}

// OTLPConfig configures the opt-in OTLP/HTTP ingest receiver and traces-db TTLs
// on MultiDaemon.
type OTLPConfig struct {
	Enabled                 bool
	Explicit                bool // when true, Enabled takes precedence over RegistryConfig.OTLPHTTP even if false
	QueueSize               int
	TracesRawTTL            time.Duration
	TracesMetaTTL           time.Duration
	TracesEncryptionKeyRing treedb.EncryptionKeyRing // optional Tier-3 compress-then-encrypt frame cipher keyring
	TracesEngineRLS         bool                     // enable native TreeDB engine-level Row-Level Security on traces-db
}

// NewMultiWithRegistry creates a MultiDaemon wired to a registry file and optional
// TreeDB telemetry ControlStore for dynamic repo lifecycle and dashboard reporting.
func NewMultiWithRegistry(registryPath string, reg config.RegistryConfig, configs []config.NamedRepoConfig, socketPath, httpAddr string, opts Options) (*MultiDaemon, error) {
	return NewMultiWithRegistryOTLP(registryPath, reg, configs, socketPath, httpAddr, opts, OTLPConfig{Enabled: reg.OTLPHTTP})
}

// NewMultiWithRegistryOTLP creates a MultiDaemon with explicit OTLP/HTTP receiver
// and traces-db retention configuration.
func NewMultiWithRegistryOTLP(registryPath string, reg config.RegistryConfig, configs []config.NamedRepoConfig, socketPath, httpAddr string, opts Options, otlpCfg OTLPConfig) (*MultiDaemon, error) {
	if len(configs) == 0 {
		return nil, errors.New("multi-daemon: at least one repository is required")
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	md := &MultiDaemon{
		socketPath:     strings.TrimSpace(socketPath),
		httpAddr:       strings.TrimSpace(httpAddr),
		opts:           opts,
		logf:           logf,
		repos:          make([]*MountedRepo, 0, len(configs)),
		byLower:        make(map[string]*MountedRepo, len(configs)),
		aliasToRepos:   make(map[string][]*MountedRepo),
		registryPath:   strings.TrimSpace(registryPath),
		regConfig:      reg,
		maintainSem:    make(chan struct{}, reg.EffectiveMaxConcurrentMaintenance()),
		warmupSem:      make(chan struct{}, defaultInitialSyncConcurrency),
		backfillCh:     make(chan string, 128),
		backfillQueued: make(map[string]bool),
	}

	controlDir := strings.TrimSpace(config.ExpandHomePath(reg.ControlDBDir))
	if controlDir == "" && md.registryPath != "" {
		controlDir = filepath.Join(filepath.Dir(config.ExpandHomePath(md.registryPath)), "control-db")
	}
	if controlDir != "" {
		cs, err := telemetry.OpenControlStoreWithNotify(controlDir, func(err error) {
			md.logf("[control-db] treedb background error: %v", err)
		})
		if err != nil {
			return nil, fmt.Errorf("multi-daemon: open control store: %w", err)
		}
		cs.SetRepoCanonicalizer(md.CanonicalRepoName)
		cs.SetRepoAliasesResolver(md.RepoAliasesFor)
		md.control = cs
		md.controlDir = controlDir
		md.initAutoReviewStore()

		globalDir := filepath.Join(controlDir, "global-memory")
		globalCfg := config.Config{
			DataDir:       globalDir,
			DisableGitHub: true,
			DisableWatch:  true,
		}
		if reg.Defaults.Embedding != nil {
			globalCfg.Embedding = *reg.Defaults.Embedding
		}
		gs, err := store.OpenForDaemonWithOptions(globalCfg, store.DaemonOpenOptions{
			NotifyError: func(err error) {
				md.logf("[global-memory] treedb background error: %v", err)
			},
		})
		if err != nil {
			_ = md.Close()
			return nil, fmt.Errorf("multi-daemon: open global memory store: %w", err)
		}
		md.globalStore = gs
		md.globalMem = memory.NewService(gs)
	}

	if !opts.DisableTracesDB && !reg.DisableTracesDB {
		tracesDir := strings.TrimSpace(config.ExpandHomePath(reg.TracesDBDir))
		if tracesDir == "" {
			if controlDir != "" {
				tracesDir = filepath.Join(filepath.Dir(controlDir), "traces-db")
			} else if md.registryPath != "" {
				tracesDir = filepath.Join(filepath.Dir(config.ExpandHomePath(md.registryPath)), "traces-db")
			}
		}
		if tracesDir != "" {
			var lookupSessionRepos traces.SessionRepoBatchLookup
			if md.control != nil {
				lookupSessionRepos = func(sessionIDs []string) map[string][]traces.SessionRepoCandidate {
					svc := md.control.Coord()
					if svc == nil {
						return nil
					}
					bySession := svc.SessionAgents(sessionIDs)
					if len(bySession) == 0 {
						return nil
					}
					out := make(map[string][]traces.SessionRepoCandidate, len(bySession))
					for sessKey, agents := range bySession {
						var cands []traces.SessionRepoCandidate
						for i := range agents {
							if repo := strings.TrimSpace(agents[i].RegisteredRepo); repo != "" {
								cands = append(cands, traces.SessionRepoCandidate{
									AgentID: agents[i].AgentID,
									Repo:    repo,
								})
							}
						}
						if len(cands) > 0 {
							out[sessKey] = cands
						}
					}
					return out
				}
			}
			ts, err := traces.OpenTraceStore(tracesDir, traces.TraceStoreOptions{
				RawPayloadTTL:      otlpCfg.TracesRawTTL,
				MetadataTTL:        otlpCfg.TracesMetaTTL,
				EncryptionKeyRing:  otlpCfg.TracesEncryptionKeyRing,
				EnableEngineRLS:    otlpCfg.TracesEngineRLS,
				EnableBM25:         true,
				LookupSessionRepos: lookupSessionRepos,
				NotifyError: func(err error) {
					md.logf("[traces-db] treedb background error: %v", err)
				},
			})
			if err != nil {
				_ = md.Close()
				return nil, fmt.Errorf("multi-daemon: open traces store: %w", err)
			}
			md.traces = ts
		}
	}
	otlpEnabled := otlpCfg.Enabled
	if !otlpCfg.Explicit && reg.OTLPHTTP {
		otlpEnabled = true
	}
	if otlpEnabled {
		md.otlpHandler = traces.NewOTLPHandler(md.traces, traces.OTLPOptions{
			QueueSize: otlpCfg.QueueSize,
			Logf:      md.logf,
		})
	}

	for _, item := range configs {
		mr, err := md.openMountedRepo(item)
		if err != nil {
			_ = md.Close()
			return nil, err
		}
		lower := strings.ToLower(mr.Name)
		md.mu.Lock()
		if _, dup := md.byLower[lower]; dup {
			md.mu.Unlock()
			_ = mr.closeRuntime()
			_ = md.Close()
			return nil, fmt.Errorf("multi-daemon: duplicate repository name %q", mr.Name)
		}
		md.repos = append(md.repos, mr)
		md.byLower[lower] = mr
		md.registerAliasesLocked(mr)
		md.mu.Unlock()
	}
	if err := md.initS3Backup(md.regConfig.ObjStore); err != nil {
		_ = md.Close()
		return nil, err
	}
	return md, nil
}

func normalizeMountedAliases(raw []string, name string) []string {
	if len(raw) == 0 {
		return nil
	}
	nameLower := strings.ToLower(strings.TrimSpace(name))
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, a := range raw {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		lower := strings.ToLower(a)
		if lower == nameLower {
			continue
		}
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (m *MultiDaemon) registerAliasesLocked(mr *MountedRepo) {
	if mr == nil {
		return
	}
	if m.aliasToRepos == nil {
		m.aliasToRepos = make(map[string][]*MountedRepo)
	}
	for _, alias := range mr.Aliases {
		lower := strings.ToLower(strings.TrimSpace(alias))
		if lower == "" {
			continue
		}
		existing := m.aliasToRepos[lower]
		dup := false
		for _, r := range existing {
			if r == mr {
				dup = true
				break
			}
		}
		if !dup {
			m.aliasToRepos[lower] = append(existing, mr)
		}
	}
}

func (m *MultiDaemon) unregisterAliasesLocked(mr *MountedRepo) {
	if mr == nil || len(m.aliasToRepos) == 0 {
		return
	}
	for _, alias := range mr.Aliases {
		lower := strings.ToLower(strings.TrimSpace(alias))
		if lower == "" {
			continue
		}
		list := m.aliasToRepos[lower]
		if len(list) == 0 {
			continue
		}
		kept := list[:0]
		for _, r := range list {
			if r != mr {
				kept = append(kept, r)
			}
		}
		for i := len(kept); i < len(list); i++ {
			list[i] = nil
		}
		if len(kept) == 0 {
			delete(m.aliasToRepos, lower)
		} else {
			m.aliasToRepos[lower] = kept
		}
	}
}

func (m *MultiDaemon) openMountedRepo(item config.NamedRepoConfig) (*MountedRepo, error) {
	name := strings.TrimSpace(item.Name)
	if name == "" {
		return nil, errors.New("multi-daemon: empty repository name")
	}
	repoLogf := func(format string, args ...any) {
		m.logf("[%s] "+format, append([]any{name}, args...)...)
	}
	st, err := store.OpenForDaemonWithOptions(item.Config, store.DaemonOpenOptions{
		ColdCache: !item.Pinned,
		NotifyError: func(err error) {
			repoLogf("treedb background error: %v", err)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("open store for %q: %w", name, err)
	}
	d, err := New(st, Options{
		GitHubClient:             m.opts.GitHubClient,
		Logf:                     repoLogf,
		MaintainSem:              m.maintainSem,
		GitPollSem:               m.opts.GitPollSem,
		GitHubPollSem:            m.opts.GitHubPollSem,
		DisablePollStartupJitter: m.opts.DisablePollStartupJitter,
	})
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("init daemon for %q: %w", name, err)
	}
	addedAtExplicit := !item.AddedAt.IsZero()
	addedAt := item.AddedAt
	if !addedAtExplicit {
		addedAt = m.now()
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	mr := &MountedRepo{
		Name:                       name,
		Aliases:                    normalizeMountedAliases(item.Aliases, name),
		Store:                      st,
		Daemon:                     d,
		Engine:                     d.Engine(),
		Memory:                     d.Memory(),
		Pinned:                     item.Pinned,
		AutoManaged:                item.AutoManaged,
		GitPollIntervalExplicit:    item.GitPollIntervalExplicit,
		GitHubPollIntervalExplicit: item.GitHubPollIntervalExplicit,
		AddedAt:                    addedAt,
		addedAtExplicit:            addedAtExplicit,
		AddedBy:                    item.AddedBy,
		mu:                         &m.mu,
		lifeCtx:                    lifeCtx,
		lifeCancel:                 lifeCancel,
	}
	d.SetGitPollIntervalFn(func() time.Duration {
		return m.effectiveGitPollInterval(mr)
	})
	d.SetGitHubPollIntervalFn(func() time.Duration {
		return m.effectiveGitHubPollInterval(mr)
	})
	d.SetPostBackgroundWorkFn(func(bgCtx context.Context) {
		if bgCtx != nil && bgCtx.Err() != nil {
			return
		}
		m.purgeMountedRepoReadCachesIfIdle(mr, m.now())
	})
	d.SetShouldWarmupVectorFn(func() bool {
		return !m.isMountedRepoQueryIdle(mr, m.now())
	})
	d.SetVectorWarmupSem(m.warmupSem)
	if !st.HasEmbedder() {
		mr.EmbedStatus.SetState("disabled", "")
	} else if st.NeedsEmbeddingBackfill() {
		mr.EmbedStatus.SetState("pending", "")
	} else {
		mr.EmbedStatus.SetState("ready", "")
	}
	m.purgeMountedRepoReadCachesIfIdle(mr, m.now())
	return mr, nil
}

// SetDashboardHandler registers the HTTP handler serving /dashboard and /api/*.
func (m *MultiDaemon) SetDashboardHandler(h http.Handler) {
	m.dashboardHandler = h
}

// SetHTTPBestEffort allows ServeWithReady to log and continue on Unix-socket
// IPC if the TCP HTTP/dashboard bind address is already in use.
func (m *MultiDaemon) SetHTTPBestEffort(v bool) {
	m.httpBestEffort = v
}

// ControlStore returns the TreeDB telemetry store (may be nil in standalone tests).
func (m *MultiDaemon) ControlStore() *telemetry.ControlStore { return m.control }

// TraceStore returns the dedicated traces-db TraceStore (may be nil when disabled).
func (m *MultiDaemon) TraceStore() *traces.TraceStore { return m.traces }

// ControlDir returns the directory of the control store, or "" when there is none.
func (m *MultiDaemon) ControlDir() string { return m.controlDir }

// SetOTLPHandler attaches an opt-in OTLP/HTTP ingest handler to MultiDaemon.
func (m *MultiDaemon) SetOTLPHandler(h *traces.OTLPHandler) {
	m.otlpHandler = h
}

// OTLPHandler returns the configured OTLP/HTTP handler (nil when disabled).
func (m *MultiDaemon) OTLPHandler() *traces.OTLPHandler { return m.otlpHandler }

// GlobalMemory returns the cross-repo global memory service (may be nil when no control_db_dir is configured).
func (m *MultiDaemon) GlobalMemory() *memory.Service { return m.globalMem }

// GlobalStore returns the backing TreeDB Store for global cross-repo memories (may be nil).
func (m *MultiDaemon) GlobalStore() *store.Store { return m.globalStore }

// DefaultRepo returns the configured default repository name (empty if unset).
func (m *MultiDaemon) DefaultRepo() string {
	m.regMu.Lock()
	defer m.regMu.Unlock()
	return strings.TrimSpace(m.regConfig.DefaultRepo)
}

// AllowRepoAdmin reports whether dynamic register_repo / remove_repo is enabled.
func (m *MultiDaemon) AllowRepoAdmin() bool {
	m.regMu.Lock()
	defer m.regMu.Unlock()
	return m.regConfig.AllowRepoAdmin
}

// RegistryConfigSnapshot returns a shallow copy of the current RegistryConfig.
func (m *MultiDaemon) RegistryConfigSnapshot() config.RegistryConfig {
	m.regMu.Lock()
	defer m.regMu.Unlock()
	return m.regConfig
}

// Close stops dynamic repos and closes every mounted repository's TreeDB store + ControlStore.
func (m *MultiDaemon) Close() error {
	m.stopS3Backup()
	m.StopAutoReview()
	m.autoReviewMu.Lock()
	arStore := m.autoReviewStore
	m.autoReviewStore = nil
	m.autoReviewMu.Unlock()
	if arStore != nil {
		_ = arStore.Close()
	}
	m.mu.Lock()
	repos := append([]*MountedRepo(nil), m.repos...)
	m.repos = nil
	m.byLower = make(map[string]*MountedRepo)
	m.aliasToRepos = make(map[string][]*MountedRepo)
	m.mu.Unlock()

	m.statusRefreshMu.Lock()
	m.statusClosed = true
	m.statusRefreshMu.Unlock()
	m.invalidateStatusCache()
	m.statusRefreshWg.Wait()

	// Phase 1: signal every mounted repo and the shared fleet scheduler to
	// cancel simultaneously so sync, backfill, and watch workers begin draining
	// in parallel.
	m.bgMu.Lock()
	sched := m.fleetSched
	m.fleetSched = nil
	m.bgMu.Unlock()
	if sched != nil {
		sched.stop()
	}
	for _, r := range repos {
		if r != nil && r.cancel != nil {
			r.cancel()
		}
	}

	// Phase 2: wait for worker drain and close runtimes concurrently across all
	// repos while preserving deterministic registry-order error reporting.
	repoErrs := make([]error, len(repos))
	var (
		wg     sync.WaitGroup
		errsMu sync.Mutex
	)
	for i, r := range repos {
		if r == nil {
			continue
		}
		wg.Add(1)
		go func(idx int, mr *MountedRepo) {
			defer wg.Done()
			if mr.wait != nil {
				mr.wait()
			}
			if err := mr.closeRuntime(); err != nil {
				errsMu.Lock()
				repoErrs[idx] = fmt.Errorf("%s: %w", mr.Name, err)
				errsMu.Unlock()
			}
		}(i, r)
	}
	wg.Wait()
	if sched != nil {
		sched.wait()
	}

	var errs []error
	for _, err := range repoErrs {
		if err != nil {
			errs = append(errs, err)
		}
	}
	if m.globalStore != nil {
		if err := m.globalStore.Close(); err != nil {
			errs = append(errs, fmt.Errorf("global-memory: %w", err))
		}
	}
	if m.control != nil {
		if err := m.control.Close(); err != nil {
			errs = append(errs, fmt.Errorf("control-db: %w", err))
		}
	}
	if m.otlpHandler != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := m.otlpHandler.Shutdown(shutCtx); err != nil {
			errs = append(errs, fmt.Errorf("otlp-queue: %w", err))
		}
		cancel()
	}
	if m.traces != nil {
		if err := m.traces.Close(); err != nil {
			errs = append(errs, fmt.Errorf("traces-db: %w", err))
		}
	}
	return errors.Join(errs...)
}

// Repos returns a thread-safe snapshot of all mounted repositories in registry order.
func (m *MultiDaemon) Repos() []*MountedRepo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*MountedRepo, len(m.repos))
	copy(out, m.repos)
	return out
}

// GetRepo returns one mounted repository by case-insensitive name or unique suffix.
func (m *MultiDaemon) GetRepo(name string) (*MountedRepo, error) {
	return m.resolveRepoHTTP(name)
}

// resolveRepoForCanonicalLocked resolves lower to a unique mounted repository.
// Caller must hold m.mu.RLock() (or m.mu.Lock()). Returns nil when unmounted or ambiguous.
func (m *MultiDaemon) resolveRepoForCanonicalLocked(lower string) *MountedRepo {
	if lower == "" {
		return nil
	}
	// 1. Exact case-insensitive primary name.
	if mr, ok := m.byLower[lower]; ok && mr != nil {
		return mr
	}
	// 2. Exact case-insensitive alias.
	if matches := m.aliasToRepos[lower]; len(matches) == 1 {
		return matches[0]
	} else if len(matches) > 1 {
		return nil
	}
	// 3. Exact case-insensitive configured github_repo.
	var ghMatch *MountedRepo
	for _, mr := range m.repos {
		if mr == nil {
			continue
		}
		gh := strings.ToLower(strings.TrimSpace(mr.ActiveConfig().GitHubRepo))
		if gh != "" && gh == lower {
			if ghMatch != nil && ghMatch != mr {
				return nil
			}
			ghMatch = mr
		}
	}
	if ghMatch != nil {
		return ghMatch
	}
	// 4. Unambiguous "/<suffix>" match across primary names and aliases.
	//    Keep github_repo suffix matching in tier 5 so primary/alias routing
	//    and canonicalization never disagree (e.g. team/project vs workspace/a
	//    with github_repo="org/project").
	var suffixMatch *MountedRepo
	suffixAmbig := false
	var ghSuffixMatch *MountedRepo
	ghSuffixAmbig := false
	suffix := "/" + lower
	for _, mr := range m.repos {
		if mr == nil {
			continue
		}
		matched := strings.HasSuffix(strings.ToLower(mr.Name), suffix)
		if !matched {
			for _, alias := range mr.Aliases {
				if strings.HasSuffix(strings.ToLower(alias), suffix) {
					matched = true
					break
				}
			}
		}
		if matched {
			if suffixMatch != nil && suffixMatch != mr {
				suffixAmbig = true
			} else {
				suffixMatch = mr
			}
		}
		gh := strings.ToLower(strings.TrimSpace(mr.ActiveConfig().GitHubRepo))
		if gh != "" && strings.HasSuffix(gh, suffix) {
			if ghSuffixMatch != nil && ghSuffixMatch != mr {
				ghSuffixAmbig = true
			} else {
				ghSuffixMatch = mr
			}
		}
	}
	if suffixMatch != nil {
		if suffixAmbig {
			return nil
		}
		return suffixMatch
	}
	if ghSuffixMatch != nil && !ghSuffixAmbig {
		return ghSuffixMatch
	}
	return nil
}

// CanonicalRepoName maps a repository name or unambiguous alias to the mounted
// repository's canonical primary name. Empty returns ""; "global" returns "global";
// ambiguous or unmounted inputs are returned trimmed and unchanged.
func (m *MultiDaemon) CanonicalRepoName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "global") {
		return "global"
	}
	if m == nil {
		return trimmed
	}
	lower := strings.ToLower(trimmed)
	m.mu.RLock()
	mr := m.resolveRepoForCanonicalLocked(lower)
	var name string
	if mr != nil {
		name = strings.TrimSpace(mr.Name)
	}
	m.mu.RUnlock()
	if name != "" {
		return name
	}
	return trimmed
}

// RepoAliasesFor returns the deduplicated canonical primary name plus all
// configured aliases (and github_repo / unambiguous short suffix) for raw so
// TreeDB secondary-index queries unify canonical and legacy alias records.
func (m *MultiDaemon) RepoAliasesFor(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.EqualFold(trimmed, "global") {
		return []string{"global"}
	}
	if m == nil {
		return []string{trimmed}
	}
	lower := strings.ToLower(trimmed)
	m.mu.RLock()
	defer m.mu.RUnlock()
	mr := m.resolveRepoForCanonicalLocked(lower)
	if mr == nil {
		return []string{trimmed}
	}
	seen := make(map[string]struct{}, 4+len(mr.Aliases))
	out := make([]string, 0, 4+len(mr.Aliases))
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
		// Only include names/aliases that resolve uniquely back to mr under
		// CanonicalRepoName precedence so colliding or ambiguous aliases never
		// leak another mounted repository's records.
		if m.resolveRepoForCanonicalLocked(k) != mr {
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
		for rest := v; ; {
			idx := strings.IndexByte(rest, '/')
			if idx < 0 || idx+1 >= len(rest) {
				break
			}
			rest = rest[idx+1:]
			addIfUnique(rest)
		}
	}
	addWithSuffix(mr.Name)
	for _, a := range mr.Aliases {
		addWithSuffix(a)
	}
	if gh := strings.TrimSpace(mr.ActiveConfig().GitHubRepo); gh != "" {
		addWithSuffix(gh)
	}
	addIfUnique(trimmed)
	return out
}

func (m *MultiDaemon) startRepoBackground(mr *MountedRepo, repoCtx context.Context, sched *fleetScheduler) func() {
	if mr == nil || mr.Daemon == nil {
		return func() {}
	}
	if sched == nil {
		return mr.Daemon.StartBackgroundSync(repoCtx)
	}
	daemonWait := mr.Daemon.startBackgroundSyncWithOptions(repoCtx, true)
	unregisterSched := sched.register(mr, repoCtx)
	return func() {
		unregisterSched()
		daemonWait()
	}
}

// StartBackgroundSync starts fsnotify watchers, the shared fleet scheduler
// (consolidating git polling, GitHub polling, store reopen recovery, and
// incomplete PDF retry across all mounted repos), the serialized GPU backfill
// worker, and the idle reaper/TTL pruner.
// TreeDB's built-in background maintainers handle storage compaction, index
// vacuuming, text_v2 maintenance, and typed-column compaction automatically.
func (m *MultiDaemon) StartBackgroundSync(ctx context.Context) func() {
	sched := newFleetScheduler(ctx, m.opts.GitPollSem, m.opts.GitHubPollSem)
	m.bgMu.Lock()
	m.bgCtx = ctx
	m.fleetSched = sched
	m.bgMu.Unlock()

	repos := m.Repos()
	for _, r := range repos {
		repoCtx, cancel := r.repoContext(ctx)
		r.lifeMu.Lock()
		r.cancel = cancel
		r.wait = m.startRepoBackground(r, repoCtx, sched)
		r.lifeMu.Unlock()
	}

	if mgr := m.s3MgrRef(); mgr != nil {
		mgr.Start(ctx)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		m.runBackfillWorker(ctx)
	}()
	go func() {
		defer wg.Done()
		m.runIdleReaper(ctx)
	}()

	return func() {
		m.stopS3Backup()
		sched.stop()
		for _, r := range m.Repos() {
			r.cancelLifecycle()
			r.waitBackground()
		}
		sched.wait()
		wg.Wait()
	}
}

// orderReposForInitialSync returns a priority-ordered copy of repos so pinned
// and recently queried repositories synchronize first on startup while cold
// unpinned mirrors drain behind them.
func (m *MultiDaemon) orderReposForInitialSync(repos []*MountedRepo, now time.Time) []*MountedRepo {
	if len(repos) <= 1 {
		return append([]*MountedRepo(nil), repos...)
	}
	type rankedRepo struct {
		mr           *MountedRepo
		pinned       bool
		lastActivity time.Time
		lowerName    string
	}
	ranked := make([]rankedRepo, 0, len(repos))
	for _, mr := range repos {
		if mr == nil {
			continue
		}
		ranked = append(ranked, rankedRepo{
			mr:           mr,
			pinned:       mr.IsPinned(),
			lastActivity: m.repoQueryLastActivityAt(mr, now),
			lowerName:    strings.ToLower(mr.Name),
		})
	}
	slices.SortStableFunc(ranked, func(a, b rankedRepo) int {
		if a.pinned != b.pinned {
			if a.pinned {
				return -1
			}
			return 1
		}
		if !a.lastActivity.Equal(b.lastActivity) {
			if a.lastActivity.After(b.lastActivity) {
				return -1
			}
			return 1
		}
		if a.lowerName != b.lowerName {
			return strings.Compare(a.lowerName, b.lowerName)
		}
		return strings.Compare(a.mr.Name, b.mr.Name)
	})
	out := make([]*MountedRepo, len(ranked))
	for i := range ranked {
		out[i] = ranked[i].mr
	}
	return out
}

// StartInitialSync launches bounded asynchronous startup synchronization across
// all mounted repositories (pinned and recently queried repos first).
// Embedding-enabled repos that have not yet been embedded run fast Stage 1
// lexical-first sync first and enqueue Stage 2 onto the serialized GPU backfill
// worker; cold query-idle repos immediately release startup-paged read caches
// once their startup sync completes.
func (m *MultiDaemon) StartInitialSync(ctx context.Context) func() {
	if ctx == nil {
		ctx = context.Background()
	}
	now := m.now()
	repos := m.orderReposForInitialSync(m.Repos(), now)
	if len(repos) == 0 {
		return func() {}
	}
	lexicalFirst := m.RegistryConfigSnapshot().EffectiveLexicalFirstBackfill()
	limit := m.initialSyncConcurrency
	if limit <= 0 {
		limit = defaultInitialSyncConcurrency
	}
	if limit > len(repos) {
		limit = len(repos)
	}
	sem := make(chan struct{}, limit)

	for _, mr := range repos {
		if st := mr.ActiveStore(); lexicalFirst && st != nil && st.HasEmbedder() && st.NeedsEmbeddingBackfill() {
			mr.EmbedStatus.SetState("pending", "")
		}
	}

	type syncJob struct {
		mr     *MountedRepo
		ctx    context.Context
		cancel context.CancelFunc
	}
	jobs := make([]syncJob, 0, len(repos))
	for _, mr := range repos {
		repoCtx, cancel := mr.repoContext(ctx)
		jobs = append(jobs, syncJob{mr: mr, ctx: repoCtx, cancel: cancel})
	}

	var wg sync.WaitGroup
	initialWaveDispatched := make(chan struct{})
	// Dispatch in priority order from a single coordinator goroutine so worker
	// slots are granted strictly in pinned -> most-recently-queried -> name
	// order, while any canceled repoCtx (e.g. RemoveRepo) skips queued slots
	// without blocking behind busy workers. Retrying failed repos wait for
	// initialWaveDispatched so untried repositories always receive their first
	// startup attempt ahead of retries.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(initialWaveDispatched)
		for _, job := range jobs {
			if job.ctx.Err() != nil {
				job.cancel()
				continue
			}
			select {
			case sem <- struct{}{}:
			case <-job.ctx.Done():
				job.cancel()
				continue
			case <-ctx.Done():
				job.cancel()
				continue
			}
			if job.ctx.Err() != nil {
				<-sem
				job.cancel()
				continue
			}
			wg.Add(1)
			go func(j syncJob) {
				defer wg.Done()
				holdingSlot := true
				acquireSlot := func(waitCtx context.Context) bool {
					if holdingSlot {
						return true
					}
					select {
					case <-initialWaveDispatched:
					case <-waitCtx.Done():
						return false
					case <-j.ctx.Done():
						return false
					case <-ctx.Done():
						return false
					}
					select {
					case sem <- struct{}{}:
						if waitCtx.Err() != nil || j.ctx.Err() != nil {
							<-sem
							return false
						}
						holdingSlot = true
						return true
					case <-waitCtx.Done():
						return false
					case <-j.ctx.Done():
						return false
					case <-ctx.Done():
						return false
					}
				}
				releaseSlot := func() {
					if holdingSlot {
						holdingSlot = false
						<-sem
					}
				}
				defer releaseSlot()

				var warmupDone <-chan struct{}
				defer func() {
					if warmupDone != nil {
						select {
						case <-warmupDone:
							j.cancel()
						default:
							go func(ch <-chan struct{}, cancel context.CancelFunc) {
								<-ch
								cancel()
							}(warmupDone, j.cancel)
						}
					} else {
						j.cancel()
					}
				}()

				mr := j.mr
				if j.ctx.Err() != nil || mr.Daemon == nil || mr.Daemon.IsClosed() {
					return
				}
				st := mr.ActiveStore()
				if lexicalFirst && st != nil && st.HasEmbedder() && st.NeedsEmbeddingBackfill() {
					mr.EmbedStatus.SetState("pending", "")
					if err := mr.Daemon.RunLexicalFirstSync(j.ctx); err != nil && j.ctx.Err() == nil {
						m.logf("[%s] startup lexical-first sync warning: %v", mr.Name, err)
					}
					if j.ctx.Err() == nil {
						m.enqueueBackfill(mr.Name)
					}
				} else {
					warmupDone = mr.Daemon.runInitialSyncWithSlot(j.ctx, acquireSlot, releaseSlot)
				}
				if j.ctx.Err() == nil {
					m.purgeMountedRepoReadCachesIfIdle(mr, m.now())
				}
			}(job)
		}
	}()
	return wg.Wait
}

func (m *MultiDaemon) removeBackfillOrderLocked(name string) {
	filtered := m.backfillOrder[:0]
	for _, item := range m.backfillOrder {
		if !strings.EqualFold(item, name) {
			filtered = append(filtered, item)
		}
	}
	m.backfillOrder = filtered
}

func (m *MultiDaemon) enqueueBackfill(name string) {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return
	}
	m.backfillMu.Lock()
	if m.backfillQueued[lower] || strings.EqualFold(m.backfillActive, name) {
		m.backfillMu.Unlock()
		return
	}
	m.backfillQueued[lower] = true
	m.backfillOrder = append(m.backfillOrder, name)
	m.backfillMu.Unlock()

	select {
	case m.backfillCh <- name:
	default:
		m.backfillMu.Lock()
		delete(m.backfillQueued, lower)
		m.removeBackfillOrderLocked(name)
		m.backfillMu.Unlock()
		m.logf("[backfill] queue full; skipping enqueue for %s", name)
	}
}

func (m *MultiDaemon) requeueBackfillAfterDelay(ctx context.Context, name string) {
	delay := m.backfillRequeueDelay
	if delay <= 0 {
		delay = 50 * time.Millisecond
	}
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return
	case <-timer.C:
	}

	select {
	case <-ctx.Done():
		return
	case m.backfillCh <- name:
	default:
		lower := strings.ToLower(strings.TrimSpace(name))
		m.backfillMu.Lock()
		delete(m.backfillQueued, lower)
		m.removeBackfillOrderLocked(name)
		m.backfillMu.Unlock()
		m.logf("[backfill] queue full; deferring requeue for %s", name)
	}
}

// BackfillQueueSnapshot returns the currently active and queued repos awaiting GPU backfill.
func (m *MultiDaemon) BackfillQueueSnapshot() []string {
	m.backfillMu.Lock()
	defer m.backfillMu.Unlock()
	out := make([]string, 0, len(m.backfillOrder)+1)
	if m.backfillActive != "" {
		out = append(out, m.backfillActive)
	}
	for _, n := range m.backfillOrder {
		if !strings.EqualFold(n, m.backfillActive) {
			out = append(out, n)
		}
	}
	return out
}

func (m *MultiDaemon) runBackfillWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case name := <-m.backfillCh:
			lower := strings.ToLower(strings.TrimSpace(name))
			m.backfillMu.Lock()
			delete(m.backfillQueued, lower)
			m.removeBackfillOrderLocked(name)
			m.backfillActive = name
			m.backfillMu.Unlock()

			mr, err := m.resolveRepoHTTP(name)
			var st *store.Store
			if err == nil && mr != nil {
				st = mr.ActiveStore()
			}
			requeue := false
			if err == nil && mr != nil {
				if st == nil {
					if mr.Daemon != nil && !mr.Daemon.IsClosed() {
						requeue = true
					}
				} else if st.HasEmbedder() && mr.Daemon != nil {
					m.logf("[%s] starting background GPU embedding backfill", mr.Name)
					mr.EmbedStatus.SetState("backfilling", "")
					m.RecordEmbedBackfillStart(mr.Name, "code")
					bfCtx, bfCancel := mr.repoContext(ctx)
					var lastDone int
					err := mr.Daemon.RunEmbeddingBackfill(bfCtx, func(done, total int) {
						lastDone = done
						mr.EmbedStatus.SetProgress(done, total)
						m.RecordEmbedBackfillProgress(mr.Name, "code", done, total)
					})
					bfCanceled := bfCtx.Err() != nil
					bfCancel()
					if err != nil {
						if !bfCanceled {
							m.logf("[%s] background GPU embedding backfill error: %v", mr.Name, err)
							mr.EmbedStatus.SetState("error", err.Error())
						}
						m.RecordEmbedBackfillComplete(mr.Name, "code", lastDone, err)
					} else {
						m.logf("[%s] background GPU embedding backfill complete; hybrid/vector search active", mr.Name)
						mr.EmbedStatus.SetState("ready", "")
						m.RecordEmbedBackfillComplete(mr.Name, "code", lastDone, nil)
					}
				}
			}

			m.backfillMu.Lock()
			m.backfillActive = ""
			if requeue {
				requeueLower := strings.ToLower(strings.TrimSpace(mr.Name))
				if requeueLower != "" && !m.backfillQueued[requeueLower] {
					m.backfillQueued[requeueLower] = true
					m.backfillOrder = append(m.backfillOrder, mr.Name)
				}
			}
			m.backfillMu.Unlock()

			if requeue {
				m.requeueBackfillAfterDelay(ctx, mr.Name)
			}
		}
	}
}

func (m *MultiDaemon) maintainControlStore(ctx context.Context, now time.Time, doPrune bool) {
	if m == nil || m.control == nil || !doPrune {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	de, dt, err := m.control.Prune(now, 30*24*time.Hour, 90*24*time.Hour)
	if err != nil {
		m.logf("[telemetry] prune control-db failed: %v", err)
	} else if de > 0 || dt > 0 {
		m.logf("[telemetry] pruned %d old mcp_events and %d old agent_turns", de, dt)
	}
}

const (
	tracePruneBackgroundBudget     = 15 * time.Second
	tracePruneBackgroundChunkDelay = 100 * time.Millisecond
)

func (m *MultiDaemon) maintainTraceStore(ctx context.Context, now time.Time, doPrune bool) bool {
	if m == nil || m.traces == nil || !doPrune {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	pruneCtx, cancel := context.WithTimeout(
		traces.WithPruneBackgroundPacing(ctx, tracePruneBackgroundChunkDelay),
		tracePruneBackgroundBudget,
	)
	defer cancel()
	pr, err := m.traces.Prune(pruneCtx, now)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, traces.ErrPruneSync) && ctx.Err() == nil {
			m.logf("[traces] prune traces-db paused at %s budget (stripped=%d payloads, deleted=%d expired spans); resuming next tick",
				tracePruneBackgroundBudget, pr.StrippedPayloads, pr.DeletedSpans)
			return false
		}
		if ctx.Err() == nil {
			m.logf("[traces] prune traces-db failed: %v", err)
		}
		return false
	}
	if pr.Incomplete {
		m.logf("[traces] prune traces-db partially completed (stripped=%d payloads, deleted=%d expired spans); resuming next tick",
			pr.StrippedPayloads, pr.DeletedSpans)
		return false
	}
	if pr.StrippedPayloads > 0 || pr.DeletedSpans > 0 {
		m.logf("[traces] pruned traces-db: stripped=%d payloads, deleted=%d expired spans", pr.StrippedPayloads, pr.DeletedSpans)
	}
	return true
}

const (
	storageTrendMinInterval = time.Hour
	// Run fleet storage hygiene scans with bounded concurrency so 35-60+ DBs
	// complete reliably well within the fleet deadline while per-DB timeouts
	// prevent a single stalled database from starving the rest of the fleet.
	storageTrendDefaultWorkers = 4
	storageTrendScanTimeout    = 60 * time.Second
	storageTrendPerDBTimeout   = 6 * time.Second
	storageTrendMaxHistoryDays = 30
	storageTrendMaxSamples     = 720
)

type fleetHygieneScanTask struct {
	target     string
	databaseID string
	run        func(scanCtx, dbCtx context.Context) telemetry.DBStorageHygiene
}

func (m *MultiDaemon) storageHygieneSemaphore(workers int) chan struct{} {
	if workers <= 0 {
		workers = storageTrendDefaultWorkers
	}
	m.storageHygieneSemMu.Lock()
	defer m.storageHygieneSemMu.Unlock()
	if m.storageHygieneSem == nil {
		m.storageHygieneSem = make(chan struct{}, workers)
	}
	return m.storageHygieneSem
}

// StorageWatchdogSummary is a lightweight, non-blocking snapshot of the latest
// cached storage hygiene watchdog state merged with live process VMA/FD checks.
type StorageWatchdogSummary struct {
	LastScanAt       string                     `json:"last_scan_at,omitempty"`
	WarningCount     int                        `json:"warning_count"`
	CriticalCount    int                        `json:"critical_count"`
	Warnings         []telemetry.StorageWarning `json:"warnings"`
	StalePlanStreaks map[string]int             `json:"stale_plan_streaks,omitempty"`
}

func (m *MultiDaemon) currentProcessResourceLimits() telemetry.ProcessResourceHealth {
	if m == nil {
		return telemetry.CurrentProcessResourceLimits()
	}
	m.watchdogMu.RLock()
	fn := m.processLimitsFn
	m.watchdogMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return telemetry.CurrentProcessResourceLimits()
}

func sanitizeWatchdogWarningForHealth(w telemetry.StorageWarning) telemetry.StorageWarning {
	out := telemetry.StorageWarning{
		Target:     w.Target,
		Kind:       w.Kind,
		Severity:   w.Severity,
		Bytes:      w.Bytes,
		Count:      w.Count,
		Ratio:      w.Ratio,
		ObservedAt: w.ObservedAt,
	}
	switch w.Kind {
	case "vma_map_pressure":
		out.Message = fmt.Sprintf("process: VMA map pressure (%s, count=%d, ratio=%.2f)", w.Severity, w.Count, w.Ratio)
	case "open_fd_pressure":
		if w.Count > 0 {
			out.Message = fmt.Sprintf("process: open FD pressure (%s, count=%d, ratio=%.2f)", w.Severity, w.Count, w.Ratio)
		} else {
			out.Message = fmt.Sprintf("process: open FD limit exhausted (%s)", w.Severity)
		}
	case "sealed_leaf_generations":
		out.Message = fmt.Sprintf("%s: sealed leaf log generations (%d files)", w.Target, w.Count)
	case "leaf_vlog_scan_error":
		out.Message = fmt.Sprintf("%s: leaf_vlog directory unreadable", w.Target)
	case "stale_compaction_plan_streak":
		out.Message = fmt.Sprintf("%s: stale compaction plan streak (%d consecutive failures)", w.Target, w.Count)
	case "compact_plan_error":
		out.Message = fmt.Sprintf("%s: compaction plan failed", w.Target)
	case "compact_storage_debt":
		out.Message = fmt.Sprintf("%s: compaction storage debt (ratio=%.2fx)", w.Target, w.Ratio)
	case "orphaned_dir":
		out.Message = fmt.Sprintf("%s: orphaned storage directory detected", w.Target)
	case "column_asset_segments":
		out.Message = fmt.Sprintf("%s: column asset segment fragmentation (%d files)", w.Target, w.Count)
	case "column_asset_gc_reclaimable":
		out.Message = fmt.Sprintf("%s: reclaimable column asset segments (%d segments)", w.Target, w.Count)
	case "column_reachability_incomplete":
		out.Message = fmt.Sprintf("%s: column asset reachability incomplete (%d)", w.Target, w.Count)
	case "typed_storage_part_fragmentation":
		out.Message = fmt.Sprintf("%s: typed-storage part fragmentation (%d live parts)", w.Target, w.Count)
	case "column_asset_rewrite_reclaimable":
		out.Message = fmt.Sprintf("%s: typed-storage rewrite-reclaimable segments (%d segments)", w.Target, w.Count)
	default:
		out.Message = fmt.Sprintf("%s: %s (%s)", w.Target, w.Kind, w.Severity)
	}
	return out
}

func sanitizeStreakKeyForHealth(key string) string {
	if idx := strings.IndexByte(key, 0); idx >= 0 {
		key = key[:idx]
	}
	key = strings.TrimSpace(key)
	if key == "" || strings.HasPrefix(key, "/") || filepath.IsAbs(key) {
		return "database"
	}
	return key
}

// BeginWatchdogScan allocates a monotonic scan sequence number so overlapping
// fleet scans cannot overwrite newer watchdog observations.
func (m *MultiDaemon) BeginWatchdogScan() uint64 {
	if m == nil {
		return 0
	}
	return m.watchdogScanSeq.Add(1)
}

func isProcessResourceWarning(w telemetry.StorageWarning) bool {
	return w.Kind == "vma_map_pressure" || w.Kind == "open_fd_pressure"
}

func dbHasFreshWatchdogObservation(db telemetry.DBStorageHygiene) bool {
	if telemetry.StorageHygieneStreakKey(db) == "" {
		return false
	}
	if telemetry.HasCompactPlanError(db) ||
		db.HasCompactPlan ||
		db.HasLeafVlogCount ||
		!telemetry.HasDirScanError(db) {
		return true
	}
	for _, w := range db.Warnings {
		if w.Kind != "stale_compaction_plan_streak" && !isProcessResourceWarning(w) {
			return true
		}
	}
	return false
}

func hasColumnAssetGCError(db telemetry.DBStorageHygiene) bool {
	for _, errMsg := range db.Errors {
		if strings.HasPrefix(errMsg, "column_asset_gc:") {
			return true
		}
	}
	return false
}

const sealedLeafGenAlertConfirmScans = 2

func hasSealedLeafGenWarning(db telemetry.DBStorageHygiene) bool {
	for _, w := range db.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			return true
		}
	}
	return false
}

func suppressSealedLeafGenWarnings(rep *telemetry.StorageHygieneReport, suppressedKeys map[string]struct{}) {
	if rep == nil || len(suppressedKeys) == 0 {
		return
	}
	changed := false
	for i := range rep.Databases {
		db := &rep.Databases[i]
		key := telemetry.StorageHygieneStreakKey(*db)
		if _, suppress := suppressedKeys[key]; !suppress {
			continue
		}
		filtered := make([]telemetry.StorageWarning, 0, len(db.Warnings))
		for _, w := range db.Warnings {
			if w.Kind == "sealed_leaf_generations" {
				changed = true
				continue
			}
			filtered = append(filtered, w)
		}
		db.Warnings = filtered
	}
	if !changed {
		return
	}
	// Rebuild aggregate sealed_leaf_generations warnings from the filtered
	// per-DB entries so distinct databases sharing a display Target cannot
	// suppress one another's confirmed alerts.
	filtered := make([]telemetry.StorageWarning, 0, len(rep.Warnings))
	for _, w := range rep.Warnings {
		if w.Kind == "sealed_leaf_generations" {
			continue
		}
		filtered = append(filtered, w)
	}
	for _, db := range rep.Databases {
		for _, w := range db.Warnings {
			if w.Kind == "sealed_leaf_generations" {
				filtered = append(filtered, w)
			}
		}
	}
	rep.Warnings = filtered
}

func mergeDBWatchdogWarnings(prevWarnings []telemetry.StorageWarning, db telemetry.DBStorageHygiene) []telemetry.StorageWarning {
	fresh := make([]telemetry.StorageWarning, 0, len(db.Warnings))
	seenByKey := make(map[string]struct{}, len(db.Warnings))
	hasFreshSealedLeaf := false
	hasFreshCompactDebt := false
	hasFreshCompactPlanError := false
	hasFreshColumnSegments := false
	hasFreshColumnGCReclaimable := false
	hasFreshColumnReachability := false
	for _, w := range db.Warnings {
		if isProcessResourceWarning(w) {
			continue
		}
		fresh = append(fresh, w)
		seenByKey[w.Target+"\x00"+w.Kind+"\x00"+w.Path] = struct{}{}
		switch w.Kind {
		case "sealed_leaf_generations":
			hasFreshSealedLeaf = true
		case "compact_storage_debt":
			hasFreshCompactDebt = true
		case "compact_plan_error":
			hasFreshCompactPlanError = true
		case "column_asset_segments":
			hasFreshColumnSegments = true
		case "column_asset_gc_reclaimable":
			hasFreshColumnGCReclaimable = true
		case "column_reachability_incomplete":
			hasFreshColumnReachability = true
		}
	}

	preserveOrphans := telemetry.HasOrphanScanError(db) || telemetry.HasDirScanError(db)
	preserveSealedLeaf := !db.HasLeafVlogCount && !hasFreshSealedLeaf
	preserveCompactPlan := !db.HasCompactPlan
	preserveCompactPlanError := preserveCompactPlan && !telemetry.HasCompactPlanError(db) && !hasFreshCompactPlanError
	preserveColumnSegments := telemetry.HasDirScanError(db) && !hasFreshColumnSegments
	preserveColumnGC := !db.HasColumnAssetGC || telemetry.HasDirScanError(db) || hasColumnAssetGCError(db)
	if !preserveOrphans && !preserveSealedLeaf && !preserveCompactPlan && !preserveColumnSegments && !preserveColumnGC {
		return fresh
	}

	merged := make([]telemetry.StorageWarning, 0, len(fresh)+len(prevWarnings))
	for _, prevW := range prevWarnings {
		if isProcessResourceWarning(prevW) {
			continue
		}
		k := prevW.Target + "\x00" + prevW.Kind + "\x00" + prevW.Path
		switch prevW.Kind {
		case "orphaned_dir":
			if preserveOrphans {
				if _, dup := seenByKey[k]; !dup {
					seenByKey[k] = struct{}{}
					merged = append(merged, prevW)
				}
			}
		case "sealed_leaf_generations":
			if preserveSealedLeaf {
				merged = append(merged, prevW)
			}
		case "compact_storage_debt":
			if preserveCompactPlan && !hasFreshCompactDebt {
				merged = append(merged, prevW)
			}
		case "compact_plan_error":
			if preserveCompactPlanError {
				merged = append(merged, prevW)
			}
		case "typed_storage_part_fragmentation", "column_asset_rewrite_reclaimable":
			if preserveCompactPlan {
				if _, dup := seenByKey[k]; !dup {
					seenByKey[k] = struct{}{}
					merged = append(merged, prevW)
				}
			}
		case "column_asset_segments":
			if preserveColumnSegments {
				merged = append(merged, prevW)
			}
		case "column_asset_gc_reclaimable":
			if preserveColumnGC && !hasFreshColumnGCReclaimable {
				merged = append(merged, prevW)
			}
		case "column_reachability_incomplete":
			if preserveColumnGC && !hasFreshColumnReachability {
				merged = append(merged, prevW)
			}
		}
	}
	merged = append(merged, fresh...)
	return merged
}

func (m *MultiDaemon) applyWatchdogObservations(rep *telemetry.StorageHygieneReport, complete bool, seq uint64) {
	if m == nil || rep == nil {
		return
	}
	if !complete {
		hasFreshObservation := false
		for _, db := range rep.Databases {
			if dbHasFreshWatchdogObservation(db) {
				hasFreshObservation = true
				break
			}
		}
		if !hasFreshObservation {
			return
		}
	}

	procHealth := m.currentProcessResourceLimits()

	m.watchdogMu.Lock()
	if seq > 0 && seq < m.lastWatchdogSeq {
		// Stale overlapping scan: enrich caller's report from current state
		// without overwriting newer cached watchdog streaks or warnings.
		streaksCopy := make(map[string]int, len(m.planErrorStreaks))
		for k, v := range m.planErrorStreaks {
			if v > 0 {
				streaksCopy[k] = v
			}
		}
		m.watchdogMu.Unlock()
		telemetry.ApplyConsecutivePlanErrorWarnings(rep, streaksCopy, rep.GeneratedAt)
		telemetry.ApplyProcessResourceHealth(rep, procHealth, rep.GeneratedAt)
		return
	}
	if seq > m.lastWatchdogSeq {
		m.lastWatchdogSeq = seq
	}

	var nextStreaks map[string]int
	if complete {
		nextStreaks = telemetry.UpdateConsecutivePlanErrorStreaks(m.planErrorStreaks, rep.Databases)
	} else {
		nextStreaks = telemetry.UpdateConsecutivePlanErrorStreaksPartial(m.planErrorStreaks, rep.Databases)
	}
	m.planErrorStreaks = nextStreaks
	streaksCopy := make(map[string]int, len(nextStreaks))
	for k, v := range nextStreaks {
		streaksCopy[k] = v
	}
	telemetry.ApplyConsecutivePlanErrorWarnings(rep, streaksCopy, rep.GeneratedAt)

	// Debounce transient sealed_leaf_generations spikes (e.g. immediately after
	// a prune burst before background compaction drains leaf_vlog) so alerts
	// only surface when elevated across consecutive scans.
	nextLeafStreaks := make(map[string]int, len(m.sealedLeafGenStreaks)+len(rep.Databases))
	if !complete {
		for k, v := range m.sealedLeafGenStreaks {
			if v > 0 {
				nextLeafStreaks[k] = v
			}
		}
	}
	suppressedLeafKeys := make(map[string]struct{})
	for _, db := range rep.Databases {
		key := telemetry.StorageHygieneStreakKey(db)
		if key == "" {
			continue
		}
		if hasSealedLeafGenWarning(db) {
			n := m.sealedLeafGenStreaks[key] + 1
			nextLeafStreaks[key] = n
			if n < sealedLeafGenAlertConfirmScans {
				suppressedLeafKeys[key] = struct{}{}
			}
			continue
		}
		if db.HasLeafVlogCount {
			delete(nextLeafStreaks, key)
			continue
		}
		if prev := m.sealedLeafGenStreaks[key]; prev > 0 {
			nextLeafStreaks[key] = prev
			if prev < sealedLeafGenAlertConfirmScans {
				suppressedLeafKeys[key] = struct{}{}
			}
		}
	}
	m.sealedLeafGenStreaks = nextLeafStreaks
	suppressSealedLeafGenWarnings(rep, suppressedLeafKeys)

	if complete {
		nextByDB := make(map[string][]telemetry.StorageWarning, len(rep.Databases))
		for _, db := range rep.Databases {
			key := telemetry.StorageHygieneStreakKey(db)
			if key == "" {
				continue
			}
			dbWarnings := mergeDBWatchdogWarnings(m.lastWatchdogWarningsByDB[key], db)
			if len(dbWarnings) > 0 {
				nextByDB[key] = dbWarnings
			}
		}
		m.lastWatchdogWarningsByDB = nextByDB
	} else {
		if m.lastWatchdogWarningsByDB == nil {
			m.lastWatchdogWarningsByDB = make(map[string][]telemetry.StorageWarning)
		}
		for _, db := range rep.Databases {
			key := telemetry.StorageHygieneStreakKey(db)
			if key == "" {
				continue
			}
			if !dbHasFreshWatchdogObservation(db) {
				continue
			}
			nextWarnings := mergeDBWatchdogWarnings(m.lastWatchdogWarningsByDB[key], db)
			if len(nextWarnings) > 0 {
				m.lastWatchdogWarningsByDB[key] = nextWarnings
			} else {
				delete(m.lastWatchdogWarningsByDB, key)
			}
		}
	}
	m.lastWatchdogReportAt = rep.GeneratedAt
	m.watchdogMu.Unlock()

	telemetry.ApplyProcessResourceHealth(rep, procHealth, rep.GeneratedAt)

	for _, w := range rep.Warnings {
		if w.Severity == "critical" ||
			w.Kind == "vma_map_pressure" ||
			w.Kind == "open_fd_pressure" ||
			w.Kind == "sealed_leaf_generations" ||
			w.Kind == "leaf_vlog_scan_error" ||
			w.Kind == "stale_compaction_plan_streak" {
			m.logf("[storage-watchdog] severity=%s kind=%s target=%s %s", w.Severity, w.Kind, w.Target, w.Message)
		}
	}
}

// RecordWatchdogObservations aggregates per-database hygiene observations and
// updates watchdog plan-error streaks and cached /health warnings. When
// complete is false (partial fleet scan), unobserved targets retain their prior
// streaks and cached warnings instead of being treated as recovered or removed.
func (m *MultiDaemon) RecordWatchdogObservations(dbs []telemetry.DBStorageHygiene, complete bool) *telemetry.StorageHygieneReport {
	return m.RecordWatchdogObservationsWithSeq(dbs, complete, m.BeginWatchdogScan())
}

// RecordWatchdogObservationsWithSeq records per-database watchdog observations
// tagged with a scan sequence from BeginWatchdogScan, rejecting stale
// publications from older overlapping scans.
func (m *MultiDaemon) RecordWatchdogObservationsWithSeq(dbs []telemetry.DBStorageHygiene, complete bool, seq uint64) *telemetry.StorageHygieneReport {
	if !complete && len(dbs) == 0 {
		return nil
	}
	rep := telemetry.AggregateStorageHygiene(dbs...)
	m.applyWatchdogObservations(rep, complete, seq)
	return rep
}

// EnrichStorageHygieneReport attaches current process resource health and
// cached plan-error streak warnings to rep without mutating streak counters or
// duplicating DB warnings. Safe to call from dashboard reads and cache refreshes.
func (m *MultiDaemon) EnrichStorageHygieneReport(rep *telemetry.StorageHygieneReport) {
	if rep == nil {
		return
	}
	procHealth := m.currentProcessResourceLimits()
	if m != nil {
		m.watchdogMu.RLock()
		var streaksCopy map[string]int
		if len(m.planErrorStreaks) > 0 {
			streaksCopy = make(map[string]int, len(m.planErrorStreaks))
			for k, v := range m.planErrorStreaks {
				if v > 0 {
					streaksCopy[k] = v
				}
			}
		}
		m.watchdogMu.RUnlock()
		telemetry.ApplyConsecutivePlanErrorWarnings(rep, streaksCopy, rep.GeneratedAt)
	}
	telemetry.ApplyProcessResourceHealth(rep, procHealth, rep.GeneratedAt)
}

// CachedStorageWatchdogSummary returns a strictly non-blocking, sanitized
// summary of the last cached fleet storage hygiene scan combined with live
// process resource warnings derived from procHealth. Raw filesystem paths and
// raw OS error strings are omitted so unauthenticated /health probes never leak
// host layout details. It never scans disk or invokes CompactStoragePlan.
func (m *MultiDaemon) CachedStorageWatchdogSummary(procHealth telemetry.ProcessResourceHealth) StorageWatchdogSummary {
	out := StorageWatchdogSummary{
		Warnings: make([]telemetry.StorageWarning, 0),
	}
	if m != nil {
		m.watchdogMu.RLock()
		out.LastScanAt = m.lastWatchdogReportAt
		if len(m.lastWatchdogWarningsByDB) > 0 {
			keys := make([]string, 0, len(m.lastWatchdogWarningsByDB))
			for k := range m.lastWatchdogWarningsByDB {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				for _, w := range m.lastWatchdogWarningsByDB[k] {
					out.Warnings = append(out.Warnings, sanitizeWatchdogWarningForHealth(w))
				}
			}
		}
		if len(m.planErrorStreaks) > 0 {
			out.StalePlanStreaks = make(map[string]int, len(m.planErrorStreaks))
			for k, v := range m.planErrorStreaks {
				if v > 0 {
					sk := sanitizeStreakKeyForHealth(k)
					if v > out.StalePlanStreaks[sk] {
						out.StalePlanStreaks[sk] = v
					}
				}
			}
			if len(out.StalePlanStreaks) == 0 {
				out.StalePlanStreaks = nil
			}
		}
		m.watchdogMu.RUnlock()
	}
	if procWarnings := telemetry.EvaluateProcessResourceWarnings(procHealth, time.Now().UTC().Format(time.RFC3339)); len(procWarnings) > 0 {
		for _, w := range procWarnings {
			out.Warnings = append(out.Warnings, sanitizeWatchdogWarningForHealth(w))
		}
	}
	out.WarningCount = len(out.Warnings)
	for _, w := range out.Warnings {
		if w.Severity == "critical" {
			out.CriticalCount++
		}
	}
	return out
}

// CollectFleetStorageHygiene inspects all fleet databases, updates consecutive
// compaction plan error streaks, caches the watchdog summary for /health, and
// attaches process resource health telemetry.
func (m *MultiDaemon) CollectFleetStorageHygiene(ctx context.Context) (*telemetry.StorageHygieneReport, error) {
	return m.collectFleetStorageHygiene(ctx)
}

func (m *MultiDaemon) collectFleetStorageHygiene(ctx context.Context) (*telemetry.StorageHygieneReport, error) {
	if m == nil {
		return telemetry.AggregateStorageHygiene(), nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	scanTimeout := m.storageHygieneScanTimeout
	if scanTimeout <= 0 {
		scanTimeout = storageTrendScanTimeout
	}
	perDBTimeout := m.storageHygienePerDBTimeout
	if perDBTimeout <= 0 {
		perDBTimeout = storageTrendPerDBTimeout
	}
	workers := m.storageHygieneWorkers
	if workers <= 0 {
		workers = storageTrendDefaultWorkers
	}

	scanSeq := m.BeginWatchdogScan()
	scanCtx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	var tasks []fleetHygieneScanTask
	if m.control != nil {
		c := m.control
		tasks = append(tasks, fleetHygieneScanTask{
			target:     "control-db",
			databaseID: "aux:control-db",
			run: func(_, dbCtx context.Context) telemetry.DBStorageHygiene {
				db := c.InspectStorageHygiene(dbCtx)
				db.DatabaseID = "aux:control-db"
				return db
			},
		})
	}
	if m.traces != nil {
		t := m.traces
		tasks = append(tasks, fleetHygieneScanTask{
			target:     "traces-db",
			databaseID: "aux:traces-db",
			run: func(parentCtx, dbCtx context.Context) telemetry.DBStorageHygiene {
				// Run CompactStoragePlan under the per-DB budget, then scan sibling
				// orphan directories under the parent scanCtx so a slow plan does not
				// skip orphan accounting.
				db := telemetry.InspectStorageHygieneSnapshot(parentCtx, "traces-db", t.InspectStorageHygiene(dbCtx))
				db.DatabaseID = "aux:traces-db"
				return db
			},
		})
	}
	if m.globalStore != nil {
		g := m.globalStore
		tasks = append(tasks, fleetHygieneScanTask{
			target:     "global-memory",
			databaseID: "aux:global-memory",
			run: func(parentCtx, dbCtx context.Context) telemetry.DBStorageHygiene {
				db := telemetry.InspectStorageHygieneSnapshot(parentCtx, "global-memory", g.InspectStorageHygiene(dbCtx))
				db.DatabaseID = "aux:global-memory"
				return db
			},
		})
	}
	for _, mr := range m.Repos() {
		if mr == nil {
			continue
		}
		if st := mr.ActiveStore(); st != nil {
			s := st
			name := mr.Name
			tasks = append(tasks, fleetHygieneScanTask{
				target:     name,
				databaseID: "repo:" + name,
				run: func(parentCtx, dbCtx context.Context) telemetry.DBStorageHygiene {
					db := telemetry.InspectStorageHygieneSnapshot(parentCtx, name, s.InspectStorageHygiene(dbCtx))
					db.DatabaseID = "repo:" + name
					return db
				},
			})
			continue
		}
		cfg := mr.ActiveConfig()
		if strings.TrimSpace(cfg.DataDir) != "" {
			name := mr.Name
			dataDir := cfg.DataDir
			dbDir := cfg.DBDir()
			tasks = append(tasks, fleetHygieneScanTask{
				target:     name,
				databaseID: "repo:" + name,
				run: func(_, dbCtx context.Context) telemetry.DBStorageHygiene {
					db := telemetry.InspectDirStorageHygieneContext(dbCtx, name, dataDir, dbDir)
					db.DatabaseID = "repo:" + name
					return db
				},
			})
		}
	}
	if m.storageHygieneTasksHook != nil {
		tasks = m.storageHygieneTasksHook(tasks)
	}

	if scanCtx.Err() != nil {
		return nil, scanCtx.Err()
	}

	var resultsMu sync.Mutex
	dbs := make([]telemetry.DBStorageHygiene, len(tasks))
	completed := make([]bool, len(tasks))
	collectCompleted := func() []telemetry.DBStorageHygiene {
		resultsMu.Lock()
		defer resultsMu.Unlock()
		out := make([]telemetry.DBStorageHygiene, 0, len(tasks))
		for i, ok := range completed {
			if ok {
				out = append(out, dbs[i])
			}
		}
		return out
	}

	if len(tasks) > 0 {
		sem := m.storageHygieneSemaphore(workers)
		spawned := cap(sem)
		if spawned > len(tasks) {
			spawned = len(tasks)
		}
		dispatchCtx, cancelDispatch := context.WithCancel(scanCtx)
		defer cancelDispatch()

		var nextIdx atomic.Int64
		var remaining atomic.Int64
		remaining.Store(int64(spawned))
		done := make(chan struct{})
		for w := 0; w < spawned; w++ {
			go func() {
				defer func() {
					if remaining.Add(-1) == 0 {
						close(done)
					}
				}()
				for {
					if dispatchCtx.Err() != nil {
						return
					}
					select {
					case sem <- struct{}{}:
					case <-dispatchCtx.Done():
						return
					}
					if dispatchCtx.Err() != nil {
						<-sem
						return
					}
					idx := int(nextIdx.Add(1) - 1)
					if idx >= len(tasks) {
						<-sem
						cancelDispatch()
						return
					}
					if idx == len(tasks)-1 {
						// Stop workers from trying to reacquire a shared permit after
						// all tasks are claimed; already-claimed inspections keep
						// running under scanCtx.
						cancelDispatch()
					}
					dbCtx, dbCancel := context.WithTimeout(scanCtx, perDBTimeout)
					res := tasks[idx].run(scanCtx, dbCtx)
					dbCancel()
					resultsMu.Lock()
					dbs[idx] = res
					completed[idx] = true
					resultsMu.Unlock()
					<-sem
				}
			}()
		}
		select {
		case <-done:
		case <-scanCtx.Done():
		}
	}

	orderedDBs := collectCompleted()
	if scanCtx.Err() != nil {
		if len(orderedDBs) > 0 {
			m.RecordWatchdogObservationsWithSeq(orderedDBs, false, scanSeq)
		}
		return nil, scanCtx.Err()
	}
	for _, db := range orderedDBs {
		for _, errMsg := range db.Errors {
			if strings.HasPrefix(errMsg, "dir_scan:") || strings.HasPrefix(errMsg, "orphan_scan:") {
				if len(orderedDBs) > 0 {
					m.RecordWatchdogObservationsWithSeq(orderedDBs, false, scanSeq)
				}
				return nil, fmt.Errorf("incomplete storage scan for %s: %s", db.Target, errMsg)
			}
		}
	}
	rep := m.RecordWatchdogObservationsWithSeq(orderedDBs, true, scanSeq)
	return rep, nil
}

// sampleStorageTrendIfDue records at most one fleet storage hygiene trend sample
// per hour into ControlStore, initializing the last-sample timestamp from the
// latest persisted sample so restarts do not flood control.db.
func (m *MultiDaemon) sampleStorageTrendIfDue(ctx context.Context, now time.Time) (bool, error) {
	if m == nil || m.control == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	m.storageTrendMu.Lock()
	defer m.storageTrendMu.Unlock()

	if m.lastStorageTrend.IsZero() {
		if latest, err := m.control.ListStorageTrends(time.Time{}, 1); err == nil && len(latest) > 0 && latest[len(latest)-1].TimestampUnixMs > 0 {
			m.lastStorageTrend = time.UnixMilli(latest[len(latest)-1].TimestampUnixMs).UTC()
		}
	}
	if !m.lastStorageTrend.IsZero() && now.Sub(m.lastStorageTrend) < storageTrendMinInterval {
		return false, nil
	}

	rep, err := m.collectFleetStorageHygiene(ctx)
	if err != nil {
		return false, err
	}
	sample := telemetry.StorageTrendSample{
		ID:              fmt.Sprintf("trend_%020d", now.UnixMilli()),
		TimestampUnixMs: now.UnixMilli(),
		TotalDiskBytes:  rep.TotalBytes,
		UnlinkedFDs:     telemetry.CountUnlinkedProcFDs(),
		RepoCount:       len(m.Repos()),
	}
	for _, db := range rep.Databases {
		sample.TotalTCABytes += db.ColumnAssetsBytes
		sample.TotalTCACount += db.ColumnAssetSegmentFiles
		sample.UnknownColumnSegments += db.UnknownColumnSegments
	}
	if err := m.control.RecordStorageTrend(sample); err != nil {
		return false, err
	}
	m.lastStorageTrend = now
	return true, nil
}

// StorageHistory returns hourly fleet storage trend samples over the last days
// (default 30, capped at 30 days / 720 samples), ordered ascending by timestamp.
func (m *MultiDaemon) StorageHistory(days int) []telemetry.StorageTrendSample {
	if m == nil || m.control == nil {
		return nil
	}
	if days <= 0 {
		days = storageTrendMaxHistoryDays
	}
	if days > storageTrendMaxHistoryDays {
		days = storageTrendMaxHistoryDays
	}
	limit := days * 24
	if limit > storageTrendMaxSamples {
		limit = storageTrendMaxSamples
	}
	since := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	samples, err := m.control.ListStorageTrends(since, limit)
	if err != nil {
		return nil
	}
	return samples
}

const defaultFleetColumnHygienePassTimeout = 2 * time.Minute

func (d *Daemon) tryAcquireMaintainSlotAndSyncMu(ctx context.Context) (func(), bool) {
	if d == nil || (ctx != nil && ctx.Err() != nil) {
		return nil, false
	}
	releaseSlot := func() {}
	if d.maintainSem != nil {
		select {
		case d.maintainSem <- struct{}{}:
			releaseSlot = func() { <-d.maintainSem }
		default:
			return nil, false
		}
	}
	if !d.syncMu.TryLock() {
		releaseSlot()
		return nil, false
	}
	return func() {
		d.syncMu.Unlock()
		releaseSlot()
	}, true
}

func (m *MultiDaemon) maintainFleetColumnHygiene(ctx context.Context) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	passCtx, passCancel := context.WithTimeout(ctx, defaultFleetColumnHygienePassTimeout)
	defer passCancel()

	anyDidWork := false
	if m.globalMem != nil {
		if stats, acquired, err := m.globalMem.TryMaintainIfNeeded(passCtx); err != nil {
			if passCtx.Err() == nil {
				m.logf("[global-memory] maintain column hygiene warning: %v", err)
			}
		} else if acquired && stats.Compacted {
			anyDidWork = true
		}
	}
	for _, mr := range m.Repos() {
		if passCtx.Err() != nil {
			break
		}
		if mr == nil || mr.Daemon == nil {
			continue
		}
		st := mr.ActiveStore()
		if st == nil || st.ReadOnly() || !st.HasEmbedder() {
			continue
		}
		repoCtx, cancel := mr.repoContext(passCtx)
		release, ok := mr.Daemon.tryAcquireMaintainSlotAndSyncMu(repoCtx)
		if !ok {
			cancel()
			continue
		}
		var didWork bool
		err := mr.Daemon.runStoreWriteLocked(repoCtx, func(active *store.Store) error {
			var mErr error
			didWork, mErr = active.MaintainColumnHygieneIfNeeded(repoCtx)
			return mErr
		})
		release()
		cancel()
		if passCtx.Err() == nil && !mr.Daemon.IsClosed() {
			m.purgeMountedRepoReadCachesIfIdle(mr, m.now())
		}
		if didWork {
			anyDidWork = true
			mr.Daemon.invalidateStorageCache()
			m.logf("[%s] column hygiene compacted/reclaimed column_assets", mr.Name)
		}
		if err != nil {
			if passCtx.Err() == nil {
				m.logf("[%s] maintain column hygiene warning: %v", mr.Name, err)
			}
			continue
		}
	}
	if anyDidWork {
		m.invalidateStatusCache()
	}
}

func (m *MultiDaemon) notifyAndPruneLeasesOnce(ctx context.Context) {
	if m != nil && m.control != nil && m.control.Coord() != nil {
		m.control.Coord().NotifyExpiringLeases(ctx, 5*time.Minute)
		_, _ = m.control.Coord().PruneStaleLeases(ctx, 0)
	}
}

func (m *MultiDaemon) runLeaseMonitor(ctx context.Context) {
	// Check expiring/expired leases every 60s on a dedicated goroutine so
	// periodic storage maintenance, vector-cache cleanup, or idle repo eviction
	// never delays the 5-minute lease warning window.
	leaseTicker := time.NewTicker(60 * time.Second)
	defer leaseTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-leaseTicker.C:
			m.notifyAndPruneLeasesOnce(ctx)
		}
	}
}

func (m *MultiDaemon) runIdleReadCacheSweeper(ctx context.Context) {
	// Sweep idle mounted-repo read and prepared vector caches on an isolated
	// goroutine so waiting for an in-flight vector cache build/close never blocks
	// runLeaseMonitor's 60s lease-expiry notifications.
	sweepTicker := time.NewTicker(defaultIdleReadCacheSweepInterval)
	defer sweepTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweepTicker.C:
			m.purgeFleetIdleReadCaches(ctx, m.now())
		}
	}
}

func (m *MultiDaemon) runIdleReaper(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()
	lastControlPrune := time.Time{}
	lastTracePrune := time.Time{}

	runOnce := func() {
		now := time.Now().UTC()
		doControlPrune := lastControlPrune.IsZero() || now.Sub(lastControlPrune) >= 24*time.Hour
		m.maintainControlStore(ctx, now, doControlPrune)
		if doControlPrune {
			lastControlPrune = now
		}
		doTracePrune := lastTracePrune.IsZero() || now.Sub(lastTracePrune) >= 24*time.Hour
		if m.maintainTraceStore(ctx, now, doTracePrune) && doTracePrune {
			lastTracePrune = now
		}
		if ctx.Err() != nil {
			return
		}
		m.maintainFleetColumnHygiene(ctx)
		if ctx.Err() != nil {
			return
		}
		if _, err := m.sampleStorageTrendIfDue(ctx, now); err != nil && ctx.Err() == nil {
			m.logf("[telemetry] record storage trend failed: %v", err)
		}
		if ctx.Err() != nil {
			return
		}
		ttl, err := m.RegistryConfigSnapshot().EffectiveRepoIdleTTL()
		if err != nil || ttl <= 0 {
			return
		}
		usageMap := map[string]telemetry.RepoUsage{}
		if m.control != nil {
			usageMap = m.control.RepoUsageMap()
		}
		for _, mr := range m.Repos() {
			if ctx.Err() != nil {
				return
			}
			if mr.IsPinned() || !mr.AutoManaged {
				continue
			}
			lastActivity := mr.AddedAt
			if u, ok := usageMap[strings.ToLower(mr.Name)]; ok && u.LastUsedAt > 0 {
				t := time.Unix(u.LastUsedAt, 0).UTC()
				if t.After(lastActivity) {
					lastActivity = t
				}
			}
			if !lastActivity.IsZero() && now.Sub(lastActivity) > ttl {
				if ctx.Err() != nil {
					return
				}
				m.logf("[reaper] evicting idle auto-managed repo %s (idle %.1fd > ttl %s)", mr.Name, now.Sub(lastActivity).Hours()/24.0, ttl)
				if err := m.RemoveRepo(ctx, mr.Name, false, true); err != nil {
					m.logf("[reaper] evict %s failed: %v", mr.Name, err)
				}
			}
		}
	}

	var subWG sync.WaitGroup
	subWG.Add(2)
	go func() {
		defer subWG.Done()
		m.runLeaseMonitor(ctx)
	}()
	go func() {
		defer subWG.Done()
		m.runIdleReadCacheSweeper(ctx)
	}()
	defer subWG.Wait()

	// One delayed pass 5 minutes after boot so stale repos from before restart are cleaned up.
	bootTimer := time.NewTimer(5 * time.Minute)
	defer bootTimer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-bootTimer.C:
			runOnce()
		case <-ticker.C:
			runOnce()
		}
	}
}

func normalizeIncludeExtensionsStrict(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		ext := strings.ToLower(strings.TrimSpace(item))
		ext = strings.TrimPrefix(ext, ".")
		if ext == "" || strings.ContainsAny(ext, "/\\") {
			return nil, fmt.Errorf("invalid include_extensions entry %q", item)
		}
		if _, dup := seen[ext]; dup {
			continue
		}
		seen[ext] = struct{}{}
		out = append(out, ext)
	}
	sort.Strings(out)
	return out, nil
}

func normalizeIncludeExtensions(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		ext := strings.ToLower(strings.TrimSpace(item))
		ext = strings.TrimPrefix(ext, ".")
		if ext == "" {
			continue
		}
		if _, dup := seen[ext]; dup {
			continue
		}
		seen[ext] = struct{}{}
		out = append(out, ext)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func (m *MultiDaemon) findMountedByPath(localPath string) *MountedRepo {
	canon := config.CanonicalPath(localPath)
	if canon == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, mr := range m.repos {
		if config.CanonicalPath(mr.ActiveConfig().RepoDir) == canon {
			return mr
		}
	}
	return nil
}

func (m *MultiDaemon) findMountedByPrimaryAliases(aliases []string) *MountedRepo {
	if len(aliases) == 0 {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, alias := range aliases {
		lower := strings.ToLower(strings.TrimSpace(alias))
		if lower == "" {
			continue
		}
		if mr, ok := m.byLower[lower]; ok && mr != nil {
			return mr
		}
	}
	return nil
}

// AddRepoAliases merges aliases onto an existing mounted repository with
// trimmed, case-insensitive deduplication and persists them to repos.toml.
func (m *MultiDaemon) AddRepoAliases(name string, aliases []string) error {
	mr, err := m.resolveRepoHTTP(name)
	if err != nil {
		return err
	}
	cleaned := normalizeMountedAliases(aliases, mr.Name)
	if len(cleaned) == 0 {
		return nil
	}

	m.mu.Lock()
	merged := normalizeMountedAliases(append(append([]string(nil), mr.Aliases...), cleaned...), mr.Name)
	changed := len(merged) != len(mr.Aliases)
	if !changed {
		for i := range merged {
			if !strings.EqualFold(merged[i], mr.Aliases[i]) {
				changed = true
				break
			}
		}
	}
	if changed {
		mr.Aliases = merged
		m.registerAliasesLocked(mr)
		curCfg := mr.ActiveConfig()
		updatedCfgAliases := normalizeMountedAliases(
			append(append([]string(nil), curCfg.Aliases...), merged...),
			curCfg.GitHubRepo,
		)
		if mr.Daemon != nil {
			mr.Daemon.SetAliases(updatedCfgAliases)
		}
		if mr.Store != nil && (mr.Daemon == nil || mr.Store != mr.Daemon.Store()) {
			mr.Store.SetAliases(updatedCfgAliases)
		}
	}
	m.mu.Unlock()

	if !changed {
		return nil
	}
	m.invalidateStatusCache()

	cfg := mr.ActiveConfig()
	canonPath := config.CanonicalPath(cfg.RepoDir)

	m.regMu.Lock()
	defer m.regMu.Unlock()
	for i := range m.regConfig.Repos {
		if matchesRegistryEntry(m.regConfig.Repos[i], mr.Name, cfg.GitHubRepo, canonPath) {
			m.regConfig.Repos[i].Aliases = normalizeMountedAliases(
				append(append([]string(nil), m.regConfig.Repos[i].Aliases...), cleaned...),
				mr.Name,
			)
		}
	}
	if m.registryPath != "" {
		return config.SaveRegistry(m.registryPath, m.regConfig)
	}
	return nil
}

// RegisterRepo dynamically clones (if needed), mounts, persists to repos.toml, runs
// Stage 1 lexical-first indexing, and enqueues Stage 2 GPU embedding backfill.
func (m *MultiDaemon) RegisterRepo(ctx context.Context, req RegisterRepoRequest) (RegisterRepoResult, error) {
	if !m.AllowRepoAdmin() {
		return RegisterRepoResult{}, errors.New("dynamic repo management is disabled (set allow_repo_admin = true in repos.toml)")
	}

	ghSlug := strings.TrimSpace(req.GitHubRepo)
	localPath := strings.TrimSpace(config.ExpandHomePath(req.Path))
	if ghSlug == "" && localPath == "" {
		return RegisterRepoResult{}, errors.New("either github_repo (\"owner/repo\") or path is required")
	}
	if ghSlug != "" {
		valid, err := config.ValidateGitHubRepoSlug(ghSlug)
		if err != nil {
			return RegisterRepoResult{}, err
		}
		ghSlug = valid
	}
	reqExts, err := normalizeIncludeExtensionsStrict(req.IncludeExtensions)
	if err != nil {
		return RegisterRepoResult{}, err
	}
	normSourceKind, err := config.NormalizeSourceKind(req.SourceKind)
	if err != nil {
		return RegisterRepoResult{}, err
	}
	if req.SyncGitHub != nil && req.DisableGitHub != nil && *req.SyncGitHub == *req.DisableGitHub {
		return RegisterRepoResult{}, errors.New("conflicting sync_github and disable_github values")
	}
	if req.MaxDocBytes < 0 {
		return RegisterRepoResult{}, fmt.Errorf("max_doc_bytes must be >= 0, got %d", req.MaxDocBytes)
	}
	normPDFOCR := strings.ToLower(strings.TrimSpace(req.PDFOCR))
	normPDFOCRCmd := strings.TrimSpace(req.PDFOCRCmd)
	if normPDFOCRCmd != "" || normPDFOCR == "cmd" {
		return RegisterRepoResult{}, errors.New("pdf_ocr_cmd / pdf_ocr=cmd must be configured locally via CLI flags or repos.toml, not via dynamic register_repo")
	}
	normPDFOCRTimeout := strings.TrimSpace(req.PDFOCRTimeout)
	var parsedOCRTimeout time.Duration
	if normPDFOCRTimeout != "" {
		d, err := time.ParseDuration(normPDFOCRTimeout)
		if err != nil {
			return RegisterRepoResult{}, fmt.Errorf("invalid pdf_ocr_timeout %q: %w", req.PDFOCRTimeout, err)
		}
		parsedOCRTimeout = d
	}
	if err := (config.Config{
		PDFOCR:            req.PDFOCR,
		PDFOCRCmd:         normPDFOCRCmd,
		PDFOCRConcurrency: req.PDFOCRConcurrency,
		PDFOCRMaxPages:    req.PDFOCRMaxPages,
		PDFOCRTimeout:     parsedOCRTimeout,
	}).ValidatePDFOCR(); err != nil {
		return RegisterRepoResult{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		if ghSlug != "" {
			name = ghSlug
		} else {
			name = filepath.Base(localPath)
		}
	}

	regSnap := m.RegistryConfigSnapshot()

	// Match already-mounted repositories via name, github_repo, canonical local path,
	// or primary-name match on req.Aliases so aliases merge instead of mounting duplicates.
	var existing *MountedRepo
	if mr, err := m.resolveRepoHTTP(name); err == nil && mr != nil {
		existing = mr
	} else if ghSlug != "" && !strings.EqualFold(ghSlug, name) {
		if mr, err := m.resolveRepoHTTP(ghSlug); err == nil && mr != nil {
			existing = mr
		}
	}
	if existing == nil && localPath != "" {
		existing = m.findMountedByPath(localPath)
	}
	if existing == nil && len(req.Aliases) > 0 {
		existing = m.findMountedByPrimaryAliases(req.Aliases)
	}
	if existing != nil {
		existingCfg := existing.ActiveConfig()
		existingExts := normalizeIncludeExtensions(existingCfg.IncludeExtensions)
		if len(reqExts) > 0 {
			// ResolveSingleRepoEntry appends defaults.include_extensions before entry.include_extensions.
			combined := make([]string, 0, len(regSnap.Defaults.IncludeExtensions)+len(reqExts))
			combined = append(combined, regSnap.Defaults.IncludeExtensions...)
			combined = append(combined, reqExts...)
			effectiveReqExts := normalizeIncludeExtensions(combined)
			if !slices.Equal(effectiveReqExts, existingExts) {
				return RegisterRepoResult{}, fmt.Errorf(
					"repository %q is already mounted with include_extensions=%v, which conflicts with requested %v; remove_repo first to change include_extensions",
					existing.Name, existingExts, effectiveReqExts,
				)
			}
		}
		if normSourceKind != "" && normSourceKind != existingCfg.ResolvedSourceKind() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with source_kind=%q, which conflicts with requested %q; remove_repo first to change source_kind",
				existing.Name, existingCfg.ResolvedSourceKind(), normSourceKind,
			)
		}
		if req.IndexPDFs != nil && *req.IndexPDFs != existingCfg.EffectiveIndexPDFs() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with index_pdfs=%t, which conflicts with requested %t; remove_repo first to change index_pdfs",
				existing.Name, existingCfg.EffectiveIndexPDFs(), *req.IndexPDFs,
			)
		}
		if req.IndexRichDocs != nil && *req.IndexRichDocs != existingCfg.EffectiveIndexRichDocs() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with index_rich_docs=%t, which conflicts with requested %t; remove_repo first to change index_rich_docs",
				existing.Name, existingCfg.EffectiveIndexRichDocs(), *req.IndexRichDocs,
			)
		}
		if req.MaxDocBytes > 0 && req.MaxDocBytes != existingCfg.EffectiveMaxDocBytes() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with max_doc_bytes=%d, which conflicts with requested %d; remove_repo first to change max_doc_bytes",
				existing.Name, existingCfg.EffectiveMaxDocBytes(), req.MaxDocBytes,
			)
		}
		if normPDFOCR != "" && normPDFOCR != existingCfg.EffectivePDFOCR() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with pdf_ocr=%q, which conflicts with requested %q; remove_repo first to change pdf_ocr",
				existing.Name, existingCfg.EffectivePDFOCR(), normPDFOCR,
			)
		}
		if normPDFOCRCmd != "" && normPDFOCRCmd != existingCfg.EffectivePDFOCRCmd() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with pdf_ocr_cmd=%q, which conflicts with requested %q; remove_repo first to change pdf_ocr_cmd",
				existing.Name, existingCfg.EffectivePDFOCRCmd(), normPDFOCRCmd,
			)
		}
		if req.PDFOCRConcurrency > 0 && req.PDFOCRConcurrency != existingCfg.EffectivePDFOCRConcurrency() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with pdf_ocr_concurrency=%d, which conflicts with requested %d; remove_repo first to change pdf_ocr_concurrency",
				existing.Name, existingCfg.EffectivePDFOCRConcurrency(), req.PDFOCRConcurrency,
			)
		}
		if req.PDFOCRMaxPages > 0 && req.PDFOCRMaxPages != existingCfg.EffectivePDFOCRMaxPages() {
			return RegisterRepoResult{}, fmt.Errorf(
				"repository %q is already mounted with pdf_ocr_max_pages=%d, which conflicts with requested %d; remove_repo first to change pdf_ocr_max_pages",
				existing.Name, existingCfg.EffectivePDFOCRMaxPages(), req.PDFOCRMaxPages,
			)
		}
		if normPDFOCRTimeout != "" {
			if reqTimeout, tErr := time.ParseDuration(normPDFOCRTimeout); tErr == nil && reqTimeout > 0 && reqTimeout != existingCfg.EffectivePDFOCRTimeout() {
				return RegisterRepoResult{}, fmt.Errorf(
					"repository %q is already mounted with pdf_ocr_timeout=%s, which conflicts with requested %s; remove_repo first to change pdf_ocr_timeout",
					existing.Name, existingCfg.EffectivePDFOCRTimeout(), reqTimeout,
				)
			}
		}

		mergeAliases := make([]string, 0, len(req.Aliases)+2)
		mergeAliases = append(mergeAliases, req.Aliases...)
		if trimmedName := strings.TrimSpace(req.Name); trimmedName != "" && !strings.EqualFold(trimmedName, existing.Name) {
			mergeAliases = append(mergeAliases, trimmedName)
		}
		if ghSlug != "" && !strings.EqualFold(ghSlug, existing.Name) {
			mergeAliases = append(mergeAliases, ghSlug)
		}
		if len(mergeAliases) > 0 {
			if err := m.AddRepoAliases(existing.Name, mergeAliases); err != nil {
				return RegisterRepoResult{}, err
			}
		}
		m.TouchRepo(existing.Name, req.AddedBy, "register_repo")
		if req.Pinned && !existing.IsPinned() {
			_ = m.SetRepoPinned(existing.Name, true)
		}
		embState, _, _, _, _ := existing.EmbedStatus.Snapshot()
		return RegisterRepoResult{
			Name:              existing.Name,
			GitHubRepo:        existingCfg.GitHubRepo,
			Aliases:           existing.SnapshotAliases(),
			IncludeExtensions: existingExts,
			SourceKind:        existingCfg.ResolvedSourceKind(),
			IndexPDFs:         existingCfg.EffectiveIndexPDFs(),
			IndexRichDocs:     existingCfg.EffectiveIndexRichDocs(),
			RepoDir:           existingCfg.RepoDir,
			DataDir:           existingCfg.DataDir,
			Pinned:            existing.IsPinned() || req.Pinned,
			SyncGitHub:        githubSyncAllowedForConfig(existingCfg),
			AutoManaged:       existing.AutoManaged,
			AlreadyMounted:    true,
			LexicalReady:      true,
			EmbeddingState:    embState,
			Message:           fmt.Sprintf("repository %q is already mounted and ready", existing.Name),
		}, nil
	}

	// Enforce MaxManagedRepos cap on unpinned auto-managed repos.
	if !req.Pinned {
		unpinnedManaged := 0
		for _, r := range m.Repos() {
			if r.AutoManaged && !r.IsPinned() {
				unpinnedManaged++
			}
		}
		if capLimit := regSnap.EffectiveMaxManagedRepos(); unpinnedManaged >= capLimit {
			return RegisterRepoResult{}, fmt.Errorf("auto-managed repo cap reached (%d/%d unpinned repos); remove an unused repo or raise max_managed_repos", unpinnedManaged, capLimit)
		}
	}

	safeSlug := strings.ReplaceAll(strings.ToLower(name), "/", "__")
	safeSlug = strings.ReplaceAll(safeSlug, " ", "_")
	autoManaged := false

	if localPath == "" {
		mirrorsDir := m.effectiveManagedMirrorsDir(regSnap)
		if err := os.MkdirAll(mirrorsDir, 0o755); err != nil {
			return RegisterRepoResult{}, fmt.Errorf("create managed_mirrors_dir: %w", err)
		}
		dest := filepath.Join(mirrorsDir, safeSlug)
		if err := ensureGitHubMirrorClone(ctx, ghSlug, dest); err != nil {
			return RegisterRepoResult{}, err
		}
		localPath = dest
		autoManaged = true
	} else {
		info, err := os.Stat(localPath)
		if err != nil || !info.IsDir() {
			return RegisterRepoResult{}, fmt.Errorf("local path %q is not an accessible directory", localPath)
		}
	}

	dataBase := strings.TrimSpace(config.ExpandHomePath(regSnap.ManagedDataDir))
	if dataBase == "" {
		if m.registryPath != "" {
			dataBase = filepath.Join(filepath.Dir(config.ExpandHomePath(m.registryPath)), "data")
		} else {
			dataBase = filepath.Join(os.TempDir(), "treedb-mcp-data")
		}
	}
	if err := os.MkdirAll(dataBase, 0o755); err != nil {
		return RegisterRepoResult{}, fmt.Errorf("create managed_data_dir: %w", err)
	}
	dataDir := filepath.Join(dataBase, safeSlug+"-db")

	// Default unpinned dynamic repos to code-only (sync_github=false) unless
	// the caller explicitly opts in via sync_github=true or disable_github=false.
	// Pinned repos keep sync_github=true by default (inheriting repos.toml defaults).
	var entryDisableGitHub *bool
	switch {
	case req.SyncGitHub != nil:
		v := !*req.SyncGitHub
		entryDisableGitHub = &v
	case req.DisableGitHub != nil:
		v := *req.DisableGitHub
		entryDisableGitHub = &v
	case !req.Pinned:
		v := true
		entryDisableGitHub = &v
	}

	now := time.Now().UTC()
	entry := config.RepoEntry{
		Name:        name,
		Path:        localPath,
		GitHubRepo:  ghSlug,
		Aliases:     normalizeMountedAliases(req.Aliases, name),
		DataDir:     dataDir,
		Pinned:      req.Pinned,
		AutoManaged: autoManaged,
		AddedAt:     now.Format(time.RFC3339),
		AddedBy:     strings.TrimSpace(req.AddedBy),
		RepoSettings: config.RepoSettings{
			DisableGitHub:     entryDisableGitHub,
			IncludeExtensions: reqExts,
			SourceKind:        normSourceKind,
			IndexPDFs:         req.IndexPDFs,
			IndexRichDocs:     req.IndexRichDocs,
			MaxDocBytes:       req.MaxDocBytes,
			PDFOCR:            normPDFOCR,
			PDFOCRCmd:         strings.TrimSpace(req.PDFOCRCmd),
			PDFOCRConcurrency: req.PDFOCRConcurrency,
			PDFOCRMaxPages:    req.PDFOCRMaxPages,
			PDFOCRTimeout:     normPDFOCRTimeout,
		},
	}

	resolved, err := config.ResolveSingleRepoEntryAt(regSnap, entry, m.registryPath)
	if err != nil {
		return RegisterRepoResult{}, fmt.Errorf("resolve repo config: %w", err)
	}
	if err := resolved.Config.ValidatePDFOCR(); err != nil {
		return RegisterRepoResult{}, fmt.Errorf("resolve repo config: %w", err)
	}
	if err := m.validateStagingDirForDBDir(resolved.Config.DBDir()); err != nil {
		return RegisterRepoResult{}, err
	}

	hydratedFromSnapshot := false
	if ghSlug != "" && !req.SkipSnapshotPull {
		if _, statErr := os.Stat(resolved.Config.DBDir()); os.IsNotExist(statErr) {
			packAPIBase := strings.TrimSpace(os.Getenv("TREEDB_MCP_RELEASEPACK_API_BASE"))
			if packAPIBase == "" {
				packAPIBase = strings.TrimSpace(os.Getenv("TREEDB_MCP_SNAPSHOT_API_BASE"))
			}
			pullCtx, pullCancel := context.WithTimeout(ctx, 60*time.Second)
			embedCfg := resolved.Config.Embedding
			packRes, packErr := releasepack.FetchIntoDir(pullCtx, releasepack.FetchOptions{
				Repo:                     ghSlug,
				ExpectedEmbedFingerprint: embedCfg.Fingerprint(),
				ExpectedEmbedding:        &embedCfg,
				APIBaseURL:               packAPIBase,
			}, resolved.Config.DataDir)
			if packErr == nil {
				hydratedFromSnapshot = true
				m.logf("[%s] hydrated physical TreeDB release pack (sha=%s, %d bytes)", name, packRes.IndexedSHA, packRes.ArchiveBytes)
			} else if errors.Is(packErr, releasepack.ErrPackNotFound) {
				pullEmb := resolved.Config.Embedding
				pullRes, pullErr := snapshot.PullFromGitHubRelease(pullCtx, snapshot.PullOptions{
					GitHubRepo:        ghSlug,
					DestDataDir:       resolved.Config.DataDir,
					StoreConfig:       resolved.Config,
					ExpectedEmbedding: &pullEmb,
					APIBaseURL:        os.Getenv("TREEDB_MCP_SNAPSHOT_API_BASE"),
				})
				if pullErr == nil {
					hydratedFromSnapshot = true
					m.logf("[%s] hydrated portable TreeDB snapshot from release (sha=%s, %d bytes)", name, pullRes.Manifest.IndexedSHA, pullRes.ArchiveBytes)
				} else if !errors.Is(pullErr, snapshot.ErrSnapshotNotFound) {
					m.logf("[%s] snapshot auto-hydration skipped: %v", name, pullErr)
				}
			} else {
				m.logf("[%s] physical release-pack auto-hydration skipped (no legacy fallback): %v", name, packErr)
			}
			pullCancel()
		}
	}

	mr, err := m.openMountedRepo(resolved)
	if err != nil {
		return RegisterRepoResult{}, err
	}

	// Mount under m.mu (check for concurrent duplicate race by name or canonical path).
	lower := strings.ToLower(mr.Name)
	canonRepoDir := config.CanonicalPath(resolved.Config.RepoDir)
	m.mu.Lock()
	if _, dup := m.byLower[lower]; dup {
		m.mu.Unlock()
		_ = mr.closeRuntime()
		return RegisterRepoResult{}, fmt.Errorf("repository %q was mounted concurrently", mr.Name)
	}
	for _, r := range m.repos {
		if canonRepoDir != "" && config.CanonicalPath(r.ActiveConfig().RepoDir) == canonRepoDir {
			m.mu.Unlock()
			_ = mr.closeRuntime()
			return RegisterRepoResult{}, fmt.Errorf("repository %q (path %s) was mounted concurrently as %q", mr.Name, canonRepoDir, r.Name)
		}
	}
	m.repos = append(m.repos, mr)
	m.byLower[lower] = mr
	m.registerAliasesLocked(mr)
	m.mu.Unlock()
	m.invalidateStatusCache()

	// Persist to repos.toml atomically.
	if err := m.persistRegistryUpsert(entry); err != nil {
		m.logf("[%s] warning: failed to persist repos.toml: %v", mr.Name, err)
	}
	m.TouchRepo(mr.Name, req.AddedBy, "register_repo")

	// Start per-repo background loops using daemon lifetime context.
	m.bgMu.Lock()
	parentCtx := m.bgCtx
	sched := m.fleetSched
	m.bgMu.Unlock()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	repoCtx, cancel := mr.repoContext(parentCtx)
	mr.lifeMu.Lock()
	mr.cancel = cancel
	mr.wait = m.startRepoBackground(mr, repoCtx, sched)
	mr.lifeMu.Unlock()

	// Stage 1: fast lexical-first sync, waiting up to wait_lexical_sec (default 15s, max 60s).
	waitSec := req.WaitLexicalSec
	if waitSec <= 0 {
		waitSec = 15
	}
	if waitSec > 60 {
		waitSec = 60
	}
	lexicalDone := make(chan error, 1)
	lexicalFirst := regSnap.EffectiveLexicalFirstBackfill()
	go func() {
		var syncErr error
		st := mr.ActiveStore()
		cfg := mr.ActiveConfig()
		hasEmb := st != nil && st.HasEmbedder()
		needsBackfill := st != nil && st.NeedsEmbeddingBackfill()
		doGitHub := !cfg.DisableGitHub && !cfg.IsCorpus()
		if hydratedFromSnapshot && hasEmb && !needsBackfill {
			_, syncErr = mr.Daemon.TriggerSync(repoCtx, true, doGitHub, false)
			if syncErr == nil {
				mr.EmbedStatus.SetState("ready", "")
				mr.Daemon.startVectorWarmup(repoCtx)
			}
		} else if lexicalFirst && hasEmb {
			mr.EmbedStatus.SetState("pending", "")
			syncErr = mr.Daemon.RunLexicalFirstSync(repoCtx)
			m.enqueueBackfill(mr.Name)
		} else {
			_, syncErr = mr.Daemon.TriggerSync(repoCtx, true, doGitHub, false)
			if syncErr == nil && hasEmb {
				mr.EmbedStatus.SetState("ready", "")
				mr.Daemon.startVectorWarmup(repoCtx)
			}
		}
		lexicalDone <- syncErr
	}()

	lexicalReady := false
	select {
	case err := <-lexicalDone:
		if err != nil {
			m.logf("[%s] initial lexical sync warning: %v", mr.Name, err)
		} else {
			lexicalReady = true
		}
	case <-time.After(time.Duration(waitSec) * time.Second):
	case <-ctx.Done():
	}

	embState, _, _, _, _ := mr.EmbedStatus.Snapshot()
	msg := fmt.Sprintf("mounted %q; lexical + symbol search ready", mr.Name)
	if !lexicalReady {
		msg = fmt.Sprintf("mounted %q; lexical indexing finishing in background", mr.Name)
	}
	if embState == "pending" || embState == "backfilling" {
		msg += " (GPU embedding backfill queued)"
	}
	mrCfg := mr.ActiveConfig()
	return RegisterRepoResult{
		Name:                 mr.Name,
		GitHubRepo:           mrCfg.GitHubRepo,
		Aliases:              mr.SnapshotAliases(),
		IncludeExtensions:    normalizeIncludeExtensions(mrCfg.IncludeExtensions),
		SourceKind:           mrCfg.ResolvedSourceKind(),
		IndexPDFs:            mrCfg.EffectiveIndexPDFs(),
		IndexRichDocs:        mrCfg.EffectiveIndexRichDocs(),
		RepoDir:              mrCfg.RepoDir,
		DataDir:              mrCfg.DataDir,
		Pinned:               mr.IsPinned(),
		SyncGitHub:           githubSyncAllowedForConfig(mrCfg),
		AutoManaged:          mr.AutoManaged,
		HydratedFromSnapshot: hydratedFromSnapshot,
		LexicalReady:         lexicalReady,
		EmbeddingState:       embState,
		Message:              msg,
	}, nil
}

func (m *MultiDaemon) noteMountedRepoActivity(mr *MountedRepo, now time.Time, recordControl bool, agentID, tool string) {
	if m == nil || mr == nil {
		return
	}
	prevGit := m.effectiveGitPollInterval(mr)
	prevGH := m.effectiveGitHubPollInterval(mr)
	mr.lastTouchedUnixNano.Store(now.UnixNano())
	if recordControl && m.control != nil {
		m.control.TouchRepo(mr.Name, agentID, tool)
	}
	if mr.Daemon == nil {
		return
	}
	newGit := m.effectiveGitPollInterval(mr)
	if newGit > 0 && (prevGit == 0 || newGit < prevGit) {
		mr.Daemon.WakeGitPoller()
	}
	newGH := m.effectiveGitHubPollInterval(mr)
	if newGH > 0 && (prevGH == 0 || newGH < prevGH) {
		mr.Daemon.NotifyGitHubPollScheduleChanged()
	}
}

// NoteRepoActivity updates in-memory repository activity timestamps with zero
// TreeDB I/O and wakes pollers strictly when the effective poll cadence
// shortens (e.g. transitioning an idle unpinned repo from 30m/10m to 2m).
func (m *MultiDaemon) NoteRepoActivity(name string) {
	if m == nil {
		return
	}
	mr, err := m.resolveRepoHTTP(name)
	if err != nil || mr == nil {
		return
	}
	m.noteMountedRepoActivity(mr, m.now(), false, "", "")
}

// TouchRepo records repository activity in memory and ControlStore, waking git
// and GitHub pollers strictly when the effective poll cadence shortens.
func (m *MultiDaemon) TouchRepo(name, agentID, tool string) {
	if m == nil {
		return
	}
	now := m.now()
	mr, err := m.resolveRepoHTTP(name)
	if err == nil && mr != nil {
		m.noteMountedRepoActivity(mr, now, true, agentID, tool)
		return
	}
	if m.control != nil {
		m.control.TouchRepo(name, agentID, tool)
	}
}

// SetRepoPinned updates a repository's pinned status live and persists it to repos.toml.
func (m *MultiDaemon) SetRepoPinned(name string, pinned bool) error {
	mr, err := m.resolveRepoHTTP(name)
	if err != nil {
		return err
	}
	m.mu.Lock()
	changed := mr.Pinned != pinned
	mr.Pinned = pinned
	m.mu.Unlock()
	if changed && mr.Daemon != nil {
		if pinned {
			mr.Daemon.WakeGitPoller()
		} else {
			mr.Daemon.notifyGitPollScheduleChanged()
		}
		mr.Daemon.NotifyGitHubPollScheduleChanged()
	}
	m.invalidateStatusCache()

	cfg := mr.ActiveConfig()
	canonPath := config.CanonicalPath(cfg.RepoDir)

	m.regMu.Lock()
	defer m.regMu.Unlock()
	for i := range m.regConfig.Repos {
		if matchesRegistryEntry(m.regConfig.Repos[i], mr.Name, cfg.GitHubRepo, canonPath) {
			m.regConfig.Repos[i].Pinned = pinned
		}
	}
	if m.registryPath != "" {
		return config.SaveRegistry(m.registryPath, m.regConfig)
	}
	return nil
}

// RemoveRepo unmounts a repository, stops its background loops, closes its TreeDB
// store, persists repos.toml, and optionally deletes managed mirror/data directories.
func (m *MultiDaemon) RemoveRepo(_ context.Context, name string, force, deleteData bool) error {
	if !m.AllowRepoAdmin() {
		return errors.New("dynamic repo management is disabled (set allow_repo_admin = true in repos.toml)")
	}
	mr, err := m.resolveRepoHTTP(name)
	if err != nil {
		return err
	}
	if mr.IsPinned() && !force {
		return fmt.Errorf("repository %q is pinned; pass force=true or unpin it first", mr.Name)
	}

	// Remove from active routing maps first so new queries stop targeting it.
	m.mu.Lock()
	delete(m.byLower, strings.ToLower(mr.Name))
	m.unregisterAliasesLocked(mr)
	kept := make([]*MountedRepo, 0, len(m.repos))
	for _, r := range m.repos {
		if r != mr {
			kept = append(kept, r)
		}
	}
	m.repos = kept
	m.mu.Unlock()
	m.invalidateStatusCache()

	// Cancel the repo's lifecycle context immediately BEFORE waiting for
	// in-flight sync/backfill/maintenance goroutines to exit so removing a
	// runaway repo aborts network/sync work promptly.
	mr.cancelLifecycle()

	lower := strings.ToLower(strings.TrimSpace(mr.Name))
	m.backfillMu.Lock()
	delete(m.backfillQueued, lower)
	m.removeBackfillOrderLocked(mr.Name)
	m.backfillMu.Unlock()

	mr.waitBackground()
	cfg := mr.ActiveConfig()
	_ = mr.closeRuntime()

	if err := m.persistRegistryRemove(mr.Name, cfg.GitHubRepo, config.CanonicalPath(cfg.RepoDir)); err != nil {
		m.logf("[%s] warning: failed to update repos.toml on remove: %v", mr.Name, err)
	}

	if deleteData || mr.AutoManaged {
		regSnap := m.RegistryConfigSnapshot()
		dataBase := config.CanonicalPath(regSnap.ManagedDataDir)
		mirrorsBase := config.CanonicalPath(regSnap.ManagedMirrorsDir)
		if dataBase != "" && isStrictlyUnderDir(cfg.DataDir, dataBase) {
			if err := os.RemoveAll(cfg.DataDir); err != nil {
				m.logf("[%s] warning: remove managed data dir: %v", mr.Name, err)
			}
		}
		if mr.AutoManaged && mirrorsBase != "" && isStrictlyUnderDir(cfg.RepoDir, mirrorsBase) {
			if err := os.RemoveAll(cfg.RepoDir); err != nil {
				m.logf("[%s] warning: remove managed mirror dir: %v", mr.Name, err)
			}
		}
	}
	return nil
}

func (m *MultiDaemon) effectiveManagedMirrorsDir(regSnap config.RegistryConfig) string {
	mirrorsDir := strings.TrimSpace(config.ExpandHomePath(regSnap.ManagedMirrorsDir))
	if mirrorsDir != "" {
		return mirrorsDir
	}
	if m != nil && strings.TrimSpace(m.registryPath) != "" {
		return filepath.Join(filepath.Dir(config.ExpandHomePath(m.registryPath)), "mirrors")
	}
	return filepath.Join(os.TempDir(), "treedb-mcp-mirrors")
}

func isStrictlyUnderDir(target, baseDir string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(baseDir) == "" {
		return false
	}
	t := config.CanonicalPath(target)
	b := config.CanonicalPath(baseDir)
	if t == "" || b == "" || t == b {
		return false
	}
	rel, err := filepath.Rel(b, t)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func matchesRegistryEntry(r config.RepoEntry, targetName, targetGH, targetCanonPath string) bool {
	if rName := strings.TrimSpace(r.Name); rName != "" {
		if targetName != "" && strings.EqualFold(rName, targetName) {
			return true
		}
		if targetCanonPath != "" && strings.TrimSpace(r.Path) != "" && config.CanonicalPath(r.Path) == targetCanonPath {
			return true
		}
		return false
	}
	if targetCanonPath != "" && strings.TrimSpace(r.Path) != "" && config.CanonicalPath(r.Path) == targetCanonPath {
		return true
	}
	if rGH := strings.TrimSpace(r.GitHubRepo); rGH != "" {
		if (targetGH != "" && strings.EqualFold(rGH, targetGH)) || (targetName != "" && strings.EqualFold(rGH, targetName)) {
			return true
		}
	}
	return false
}

func (m *MultiDaemon) persistRegistryUpsert(entry config.RepoEntry) error {
	canonPath := config.CanonicalPath(entry.Path)
	m.regMu.Lock()
	defer m.regMu.Unlock()
	replaced := false
	for i := range m.regConfig.Repos {
		if matchesRegistryEntry(m.regConfig.Repos[i], entry.Name, entry.GitHubRepo, canonPath) {
			m.regConfig.Repos[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		m.regConfig.Repos = append(m.regConfig.Repos, entry)
	}
	if m.registryPath == "" {
		return nil
	}
	return config.SaveRegistry(m.registryPath, m.regConfig)
}

func (m *MultiDaemon) persistRegistryRemove(name, ghRepo, canonPath string) error {
	m.regMu.Lock()
	defer m.regMu.Unlock()
	kept := make([]config.RepoEntry, 0, len(m.regConfig.Repos))
	for _, r := range m.regConfig.Repos {
		if !matchesRegistryEntry(r, name, ghRepo, canonPath) {
			kept = append(kept, r)
		}
	}
	m.regConfig.Repos = kept
	if m.registryPath == "" {
		return nil
	}
	return config.SaveRegistry(m.registryPath, m.regConfig)
}

func ensureGitHubMirrorClone(ctx context.Context, slug, dest string) error {
	if _, err := os.Stat(filepath.Join(dest, ".git")); err == nil {
		// Mirror already exists; fetch latest safely.
		fetchCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(fetchCtx, "git", "-C", dest, "fetch", "--prune", "--depth=50", "origin")
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		_ = cmd.Run()
		return nil
	}
	_ = os.RemoveAll(dest)
	cloneCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	// Prefer `gh repo clone` when available so private repos (e.g. snissn/*) authenticate automatically.
	if ghBin, err := exec.LookPath("gh"); err == nil {
		cmd := exec.CommandContext(cloneCtx, ghBin, "repo", "clone", slug, dest, "--", "--depth=50", "--no-tags")
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		if out, err := cmd.CombinedOutput(); err == nil {
			return nil
		} else {
			_ = os.RemoveAll(dest)
			// Fall back to public HTTPS git clone in case gh isn't authenticated for public repos.
			gitCmd := exec.CommandContext(cloneCtx, "git", "clone", "--depth=50", "--no-tags", "https://github.com/"+slug+".git", dest)
			gitCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
			if gitOut, gitErr := gitCmd.CombinedOutput(); gitErr != nil {
				_ = os.RemoveAll(dest)
				return fmt.Errorf("clone %s failed (gh: %s; git: %s): %w", slug, strings.TrimSpace(string(out)), strings.TrimSpace(string(gitOut)), gitErr)
			}
			return nil
		}
	}

	gitCmd := exec.CommandContext(cloneCtx, "git", "clone", "--depth=50", "--no-tags", "https://github.com/"+slug+".git", dest)
	gitCmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := gitCmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dest)
		return fmt.Errorf("git clone %s failed (%s): %w", slug, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// invalidateStatusCache clears the cached MultiStatusReport and bumps the
// generation counter so any in-flight background refresh cannot repopulate a
// pre-mutation snapshot.
func (m *MultiDaemon) invalidateStatusCache() {
	if m == nil {
		return
	}
	m.statusCacheGen.Add(1)
	m.statusCache.Store(nil)
}

// StatusCacheGeneration returns the monotonic status-cache invalidation
// generation (incremented on repo register/remove and fleet column/storage
// compaction mutations), or 0 when m is nil.
func (m *MultiDaemon) StatusCacheGeneration() uint64 {
	if m == nil {
		return 0
	}
	return m.statusCacheGen.Load()
}

func (m *MultiDaemon) computeMultiStatus() MultiStatusReport {
	if m.multiStatusFn != nil {
		return m.multiStatusFn()
	}
	return m.MultiStatus()
}

func (m *MultiDaemon) refreshStatusCacheSync() MultiStatusReport {
	gen := m.statusCacheGen.Load()
	rep := m.computeMultiStatus()
	if m.statusCacheGen.Load() == gen {
		m.statusCache.Store(&multiStatusCacheEntry{
			report:   rep,
			cachedAt: time.Now(),
			gen:      gen,
		})
	}
	return rep
}

// MultiStatusCached returns a cached MultiStatusReport when its age is within
// maxAge. If the cache is empty or maxAge <= 0, it populates synchronously.
// If the cached entry has expired, it returns the stale snapshot immediately
// and triggers at most one background refresh goroutine (stale-while-revalidate).
func (m *MultiDaemon) MultiStatusCached(maxAge time.Duration) MultiStatusReport {
	if maxAge <= 0 {
		return m.refreshStatusCacheSync()
	}
	entry := m.statusCache.Load()
	if entry != nil && entry.gen == m.statusCacheGen.Load() {
		if time.Since(entry.cachedAt) <= maxAge {
			return entry.report
		}
		if m.statusRefreshRunning.CompareAndSwap(false, true) {
			// Re-check statusCache after winning the CAS: an in-flight SWR
			// refresh may have stored a fresh entry and cleared
			// statusRefreshRunning between our initial Load() and CAS().
			if latest := m.statusCache.Load(); latest != nil && latest.gen == m.statusCacheGen.Load() && time.Since(latest.cachedAt) <= maxAge {
				m.statusRefreshRunning.Store(false)
				return latest.report
			}
			m.statusRefreshMu.Lock()
			if m.statusClosed {
				m.statusRefreshRunning.Store(false)
				m.statusRefreshMu.Unlock()
				return entry.report
			}
			m.statusRefreshWg.Add(1)
			m.statusRefreshMu.Unlock()
			go func() {
				defer m.statusRefreshWg.Done()
				defer m.statusRefreshRunning.Store(false)
				gen := m.statusCacheGen.Load()
				rep := m.computeMultiStatus()
				if m.statusCacheGen.Load() == gen {
					m.statusCache.Store(&multiStatusCacheEntry{
						report:   rep,
						cachedAt: time.Now(),
						gen:      gen,
					})
				}
			}()
		}
		return entry.report
	}
	return m.refreshStatusCacheSync()
}

// MultiStatus builds the unified MultiStatusReport across all mounted repositories.
func (m *MultiDaemon) MultiStatus() MultiStatusReport {
	var q24Map map[string]int
	if m.control != nil {
		q24Map = m.control.RepoQueries24h(time.Now().UTC())
	}
	return m.MultiStatusWithQueries24h(q24Map)
}

// MultiStatusWithQueries24h builds the unified MultiStatusReport reusing a
// precomputed 24h per-repo query map (avoiding duplicate mcp_events scans when
// called alongside ControlStore.DashboardSnapshotFiltered).
func (m *MultiDaemon) MultiStatusWithQueries24h(q24Map map[string]int) MultiStatusReport {
	repos := m.Repos()
	summaries := make([]RepoSummary, len(repos))
	reposMap := make(map[string]StatusReport, len(repos))

	usageMap := map[string]telemetry.RepoUsage{}
	if m.control != nil {
		usageMap = m.control.RepoUsageMap()
		if q24Map == nil {
			q24Map = m.control.RepoQueries24h(time.Now().UTC())
		}
	}
	if q24Map == nil {
		q24Map = map[string]int{}
	}
	now := time.Now().UTC()

	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, r := range repos {
		wg.Add(1)
		go func(idx int, mr *MountedRepo) {
			defer wg.Done()
			rep := mr.Daemon.Status()
			sum := ComputeRepoSummary(mr.Name, rep)
			sum.Aliases = mr.SnapshotAliases()
			sum.Pinned = mr.IsPinned()
			sum.AutoManaged = mr.AutoManaged
			if !mr.AddedAt.IsZero() {
				sum.AddedAt = mr.AddedAt.UTC().Format(time.RFC3339)
			}
			sum.AddedBy = mr.AddedBy
			state, done, total, pct, lastErr := mr.EmbedStatus.Snapshot()
			sum.EmbeddingState = state
			sum.EmbeddingChunksDone = done
			sum.EmbeddingChunksTotal = total
			sum.EmbeddingProgressPct = pct
			sum.EmbeddingError = lastErr

			lower := strings.ToLower(mr.Name)
			lastAct := mr.AddedAt
			if u, ok := usageMap[lower]; ok {
				sum.TotalQueries = u.TotalQueries
				if u.LastUsedAt > 0 {
					t := time.Unix(u.LastUsedAt, 0).UTC()
					sum.LastUsedAt = t.Format(time.RFC3339)
					if t.After(lastAct) {
						lastAct = t
					}
				}
			}
			if !lastAct.IsZero() {
				sum.IdleDays = math.Round((now.Sub(lastAct).Hours()/24.0)*10) / 10
			}
			sum.Queries24h = q24Map[lower]

			mu.Lock()
			summaries[idx] = sum
			reposMap[mr.Name] = rep
			mu.Unlock()
		}(i, r)
	}
	wg.Wait()
	var ghQuota *autoreview.GitHubQuotaSnapshot
	if snap, ok := m.autoReviewQuotaGovernor().Snapshot(); ok {
		ghQuota = &snap
	}
	var objStoreStatus *ObjStoreStatus
	if mgr := m.s3MgrRef(); mgr != nil {
		st := mgr.Status()
		objStoreStatus = &ObjStoreStatus{
			Status: st,
			S3:     st.Meter,
		}
	}
	return MultiStatusReport{
		MultiRepo:     true,
		GitHubQuota:   ghQuota,
		ObjStore:      objStoreStatus,
		SocketPath:    m.socketPath,
		HTTPAddr:      m.httpAddr,
		DefaultRepo:   m.DefaultRepo(),
		RepoCount:     len(repos),
		OverallHealth: combineOverallHealth(summaries),
		BackfillQueue: m.BackfillQueueSnapshot(),
		Summaries:     summaries,
		Repos:         reposMap,
	}
}

// TriggerSyncAll runs TriggerSync across all mounted repositories concurrently.
func (m *MultiDaemon) TriggerSyncAll(ctx context.Context, doRepo, doGitHub, doMaintain bool) (MultiSyncResult, error) {
	repos := m.Repos()
	out := MultiSyncResult{
		Repos: make(map[string]SyncResult, len(repos)),
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, r := range repos {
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

// BoundHTTPAddr returns the actual TCP address bound by the HTTP/HTTPS listener
// once ServeWithReady has started (useful when http_addr uses port 0).
func (m *MultiDaemon) BoundHTTPAddr() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.boundHTTPAddr
}

// Serve binds the shared Unix socket and optional HTTP listener and blocks until ctx is canceled.
func (m *MultiDaemon) Serve(ctx context.Context, mcpHandler http.Handler) error {
	return m.ServeWithReady(ctx, mcpHandler, nil)
}

func githubGraphQLEndpoint(apiBase string) string {
	base := strings.TrimRight(strings.TrimSpace(apiBase), "/")
	if base == "" {
		return coord.DefaultPRGateGraphQLEndpoint
	}
	if strings.HasSuffix(base, "/api/v3") {
		return strings.TrimSuffix(base, "/api/v3") + "/api/graphql"
	}
	return base + "/graphql"
}

func (m *MultiDaemon) prGateConfig() coord.PRGateConfig {
	pgCfg := coord.PRGateConfig{
		Endpoint:      githubGraphQLEndpoint(m.effectiveGitHubAPIBase()),
		QuotaObserver: m.autoReviewQuotaGovernor(),
		Logf:          m.logf,
	}
	if appProv, isAppMode, appErr := m.resolveGitHubAppProvider(); isAppMode {
		if appErr != nil {
			m.logf("[github_auth] error: initialize GitHub App token provider failed (%v); pr_gate polling disabled", appErr)
			pgCfg.TokenFn = func(context.Context) (string, error) {
				return "", appErr
			}
		} else {
			pgCfg.TokenFn = appProv.Token
		}
	}
	return pgCfg
}

// ServeWithReady binds listeners first, calls onReady once listening, then blocks until ctx is canceled.
func (m *MultiDaemon) ServeWithReady(ctx context.Context, mcpHandler http.Handler, onReady func()) error {
	if pg, ok := mcpHandler.(interface {
		StartPRGatePoller(context.Context, coord.PRGateConfig) func()
	}); ok {
		prGateCtx, cancelPRGate := context.WithCancel(ctx)
		waitPRGate := pg.StartPRGatePoller(prGateCtx, m.prGateConfig())
		defer func() {
			cancelPRGate()
			waitPRGate()
		}()
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		fresh := strings.EqualFold(strings.TrimSpace(q.Get("fresh")), "1") ||
			strings.EqualFold(strings.TrimSpace(q.Get("fresh")), "true") ||
			strings.EqualFold(strings.TrimSpace(q.Get("refresh")), "1") ||
			strings.EqualFold(strings.TrimSpace(q.Get("refresh")), "true")
		var st MultiStatusReport
		if fresh {
			st = m.MultiStatus()
		} else {
			st = m.MultiStatusCached(5 * time.Second)
		}
		procHealth := m.currentProcessResourceLimits()
		watchdog := m.CachedStorageWatchdogSummary(procHealth)
		w.Header().Set("Content-Type", "application/json")
		_ = jsoncodec.NewEncoder(w).Encode(map[string]any{
			"ok":                        st.OverallHealth != "error",
			"multi_repo":                true,
			"repo_count":                st.RepoCount,
			"overall_health":            st.OverallHealth,
			"summaries":                 st.Summaries,
			"process_health":            procHealth,
			"storage_watchdog":          watchdog,
			"storage_watchdog_warnings": watchdog.Warnings,
		})
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if qRepo := strings.TrimSpace(r.URL.Query().Get("repo")); qRepo != "" {
			mr, err := m.resolveRepoHTTP(qRepo)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				_ = jsoncodec.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			_ = jsoncodec.NewEncoder(w).Encode(mr.Daemon.Status())
			return
		}
		_ = jsoncodec.NewEncoder(w).Encode(m.MultiStatus())
	})
	mux.HandleFunc("/webhooks/github", m.handleGitHubWebhook)
	enablePprof := m.regConfig.EnablePprof
	if m.opts.EnablePprofExplicit {
		enablePprof = m.opts.EnablePprof
	} else if m.opts.EnablePprof {
		enablePprof = true
	}
	if enablePprof {
		registerLoopbackPprofHandlers(mux)
		m.logf("[multi-daemon] loopback-only pprof enabled at /debug/pprof/ (non-loopback and proxied requests rejected with 403)")
	}
	if m.otlpHandler != nil {
		mux.Handle("/v1/traces", m.otlpHandler)
		mux.Handle("/v1/logs", m.otlpHandler)
		mux.Handle("/v1/metrics", m.otlpHandler)
	}
	if m.dashboardHandler != nil {
		mux.Handle("/dashboard", m.dashboardHandler)
		mux.Handle("/dashboard/", m.dashboardHandler)
		mux.Handle("/favicon.svg", m.dashboardHandler)
		mux.Handle("/api/", m.dashboardHandler)
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				http.Redirect(w, r, "/dashboard", http.StatusFound)
				return
			}
			http.NotFound(w, r)
		})
	}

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
		m.logf("[multi-daemon] listening on unix://%s (%d repos)", m.socketPath, len(m.Repos()))
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("unix serve: %w", err)
			}
		}()
	}

	if m.httpAddr != "" {
		var tlsCfg *tls.Config
		if m.regConfig.TLS != nil && m.regConfig.TLS.Configured() {
			var tlsErr error
			tlsCfg, tlsErr = m.regConfig.TLS.BuildTLSConfig()
			if tlsErr != nil {
				for _, l := range listeners {
					_ = l.Close()
				}
				return fmt.Errorf("multi-daemon: configure tls: %w", tlsErr)
			}
		}
		ln, err := net.Listen("tcp", m.httpAddr)
		if err != nil {
			if m.httpBestEffort && len(listeners) > 0 {
				m.logf("[multi-daemon] warning: HTTP/dashboard listener failed on %q (%v); continuing on unix://%s", m.httpAddr, err, m.socketPath)
			} else {
				for _, l := range listeners {
					_ = l.Close()
				}
				return fmt.Errorf("listen tcp %q: %w", m.httpAddr, err)
			}
		} else {
			m.mu.Lock()
			m.boundHTTPAddr = ln.Addr().String()
			m.mu.Unlock()
			scheme := "http"
			serveLn := ln
			srv := &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}
			if tlsCfg != nil {
				scheme = "https"
				srv.TLSConfig = tlsCfg
				serveLn = tls.NewListener(ln, tlsCfg)
			}
			listeners = append(listeners, serveLn)
			servers = append(servers, srv)
			m.logf("[multi-daemon] listening on %s://%s/mcp (%d repos; dashboard: /dashboard, health: /health, status: /status)", scheme, ln.Addr().String(), len(m.Repos()))
			go func() {
				if err := srv.Serve(serveLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
					errCh <- fmt.Errorf("%s serve: %w", scheme, err)
				}
			}()
		}
	}

	if len(servers) == 0 {
		return errors.New("multi-daemon: neither socket_path nor http_addr is configured")
	}
	DetachAutoStartStartupLog()
	_ = m.StartAutoReview(ctx)
	if onReady != nil {
		onReady()
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
	}

	m.StopAutoReview()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shutCtx)
	}
	if m.otlpHandler != nil {
		_ = m.otlpHandler.Shutdown(shutCtx)
	}
	if m.socketPath != "" {
		_ = os.Remove(m.socketPath)
	}
	return serveErr
}

func (m *MultiDaemon) resolveRepoHTTP(qRepo string) (*MountedRepo, error) {
	lower := strings.ToLower(strings.TrimSpace(qRepo))
	if lower == "" {
		return nil, fmt.Errorf("unknown repo %q", qRepo)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	// 1. Exact case-insensitive primary name.
	if mr, ok := m.byLower[lower]; ok {
		return mr, nil
	}
	// 2. Exact case-insensitive alias.
	if matches := m.aliasToRepos[lower]; len(matches) == 1 {
		return matches[0], nil
	} else if len(matches) > 1 {
		return nil, fmt.Errorf("ambiguous repo %q", qRepo)
	}
	// 3. Unambiguous "/<suffix>" match across primary names and aliases.
	var suffixMatches []*MountedRepo
	seen := make(map[*MountedRepo]struct{})
	suffix := "/" + lower
	for _, mr := range m.repos {
		matched := strings.HasSuffix(strings.ToLower(mr.Name), suffix)
		if !matched {
			for _, alias := range mr.Aliases {
				if strings.HasSuffix(strings.ToLower(alias), suffix) {
					matched = true
					break
				}
			}
		}
		if matched {
			if _, dup := seen[mr]; !dup {
				seen[mr] = struct{}{}
				suffixMatches = append(suffixMatches, mr)
			}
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
	if err := decodeMultiStatusReport(buf.Bytes(), &out); err != nil {
		return MultiStatusReport{}, fmt.Errorf("decode multi-status: %w", err)
	}
	if !out.MultiRepo {
		return MultiStatusReport{}, errors.New("socket responded with single-repo status, not multi-repo daemon")
	}
	return out, nil
}
