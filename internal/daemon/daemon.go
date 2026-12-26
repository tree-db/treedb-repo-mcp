package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/escompat"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// StatusReport summarizes the live state of a repository store and optional daemon.
type StatusReport struct {
	RepoDir             string                      `json:"repo_dir"`
	GitHubRepo          string                      `json:"github_repo,omitempty"`
	DataDir             string                      `json:"data_dir"`
	SocketPath          string                      `json:"socket_path,omitempty"`
	HTTPAddr            string                      `json:"http_addr,omitempty"`
	ReadOnly            bool                        `json:"read_only"`
	PackTag             string                      `json:"pack_tag,omitempty"`
	PackSource          string                      `json:"pack_source,omitempty"`
	SourceKind          string                      `json:"source_kind,omitempty"`
	IndexPDFs           bool                        `json:"index_pdfs,omitempty"`
	IndexRichDocs       bool                        `json:"index_rich_docs,omitempty"`
	DocOutlinesCount    int                         `json:"doc_outlines_count,omitempty"`
	CaptionAnchorsCount int                         `json:"caption_anchors_count,omitempty"`
	DocEdgesCount       int                         `json:"doc_edges_count,omitempty"`
	PDFOCRMode          string                      `json:"pdf_ocr_mode,omitempty"`
	CurrentHeadSHA      string                      `json:"current_head_sha,omitempty"`
	RepoSyncState       *store.SyncStateRecord      `json:"repo_sync_state,omitempty"`
	GitHubSyncState     *store.SyncStateRecord      `json:"github_sync_state,omitempty"`
	Embedding           EmbeddingStatus             `json:"embedding"`
	ManagedEmbedders    []localembed.InstanceStatus `json:"managed_embedders,omitempty"`
	DiskUsageBytes      int64                       `json:"disk_usage_bytes"`
	Collections         []store.IndexStorageSummary `json:"collections"`
	Daemon              *DaemonRuntimeStatus        `json:"daemon,omitempty"`
}

type corpusCounts struct {
	docOutlines    int
	captionAnchors int
	docEdges       int
}

func computeCorpusCounts(st *store.Store) corpusCounts {
	var out corpusCounts
	if st == nil {
		return out
	}
	if st.DocOutlines != nil {
		if n, err := st.DocOutlines.EstimatedDocumentCount(); err == nil && n > 0 {
			out.docOutlines = int(n)
		}
	}
	if st.DocEdges != nil {
		if n, err := st.DocEdges.EstimatedDocumentCount(); err == nil && n > 0 {
			out.docEdges = int(n)
		}
	}
	if rec, ok, err := st.GetSyncState("repo"); err == nil && ok && rec.CaptionAnchorsCount > 0 {
		out.captionAnchors = rec.CaptionAnchorsCount
	}
	return out
}

// EmbeddingStatus reports the active embedding configuration.
type EmbeddingStatus struct {
	Enabled    bool   `json:"enabled"`
	Provider   string `json:"provider,omitempty"`
	Model      string `json:"model,omitempty"`
	Dimensions int    `json:"dimensions,omitempty"`
}

// DaemonRuntimeStatus describes live watcher, poller, and maintenance telemetry.
type DaemonRuntimeStatus struct {
	UptimeSeconds      int64  `json:"uptime_seconds"`
	Watching           bool   `json:"watching"`
	WatchDegraded      bool   `json:"watch_degraded,omitempty"`
	WatchedDirs        int    `json:"watched_dirs,omitempty"`
	GitPolling         bool   `json:"git_polling,omitempty"`
	GitPullsApplied    int64  `json:"git_pulls_applied,omitempty"`
	GitHubPolling      bool   `json:"github_polling"`
	RepoChangesApplied int64  `json:"repo_changes_applied"`
	LastGitPoll        string `json:"last_git_poll,omitempty"`
	LastRepoSync       string `json:"last_repo_sync,omitempty"`
	LastGitHubSync     string `json:"last_github_sync,omitempty"`
	LastMaintain       string `json:"last_maintain,omitempty"`
	LastGitSkip        string `json:"last_git_skip,omitempty"`
	LastGitError       string `json:"last_git_error,omitempty"`
	LastRepoError      string `json:"last_repo_error,omitempty"`
	LastGitHubError    string `json:"last_github_error,omitempty"`
	InitialSyncing     bool   `json:"initial_syncing,omitempty"`
}

// SyncResult is returned by TriggerSync / MCP sync_now.
type SyncResult struct {
	GitPull  *ingest.GitPullResult                         `json:"git_pull,omitempty"`
	Repo     *ingest.RepoSyncStats                         `json:"repo,omitempty"`
	GitHub   *ingest.GitHubSyncStats                       `json:"github,omitempty"`
	Maintain *collections.TextIndexMaintenanceManagerStats `json:"maintain,omitempty"`
	Errors   []string                                      `json:"errors,omitempty"`
}

// BuildStatusReport builds a StatusReport from any Store (RW daemon or RO direct).
func BuildStatusReport(st *store.Store, rt *DaemonRuntimeStatus) StatusReport {
	if st == nil {
		return StatusReport{Daemon: rt}
	}
	cols, _ := st.StorageSummaries()
	return buildStatusReportWithStorage(st, rt, cols, st.DiskUsageBytes(), computeCorpusCounts(st))
}

func buildStatusReportWithStorage(st *store.Store, rt *DaemonRuntimeStatus, cols []store.IndexStorageSummary, diskBytes int64, corpus corpusCounts) StatusReport {
	if st == nil {
		return StatusReport{
			DiskUsageBytes: diskBytes,
			Collections:    cols,
			Daemon:         rt,
		}
	}
	cfg := st.Config()
	headSHA := ""
	if !cfg.IsCorpus() && strings.TrimSpace(cfg.RepoDir) != "" {
		headSHA = ingest.GitHeadSHA(cfg.RepoDir)
	}
	rep := StatusReport{
		RepoDir:             cfg.RepoDir,
		GitHubRepo:          cfg.GitHubRepo,
		DataDir:             cfg.DataDir,
		SocketPath:          cfg.SocketPath,
		HTTPAddr:            cfg.HTTPAddr,
		ReadOnly:            st.ReadOnly(),
		PackTag:             strings.TrimSpace(cfg.PackTag),
		PackSource:          strings.TrimSpace(cfg.PackSource),
		SourceKind:          cfg.ResolvedSourceKind(),
		IndexPDFs:           cfg.EffectiveIndexPDFs(),
		IndexRichDocs:       cfg.EffectiveIndexRichDocs(),
		DocOutlinesCount:    corpus.docOutlines,
		CaptionAnchorsCount: corpus.captionAnchors,
		DocEdgesCount:       corpus.docEdges,
		PDFOCRMode:          cfg.EffectivePDFOCR(),
		CurrentHeadSHA:      headSHA,
		Embedding: EmbeddingStatus{
			Enabled:    st.HasEmbedder(),
			Provider:   cfg.Embedding.Provider,
			Model:      cfg.Embedding.Model,
			Dimensions: cfg.Embedding.Dimensions,
		},
		ManagedEmbedders: localembed.DefaultManager().Status(),
		DiskUsageBytes:   diskBytes,
		Collections:      cols,
		Daemon:           rt,
	}
	if rec, ok, err := st.GetSyncState("repo"); err == nil && ok {
		rep.RepoSyncState = &rec
		if strings.TrimSpace(cfg.RepoDir) == "" && rep.CurrentHeadSHA == "" {
			rep.CurrentHeadSHA = strings.TrimSpace(rec.HeadSHA)
		}
	}
	if rec, ok, err := st.GetSyncState("github"); err == nil && ok {
		rep.GitHubSyncState = &rec
	}
	return rep
}

const (
	defaultReopenCooldown    = 5 * time.Second
	defaultMaxReopenCooldown = 5 * time.Minute
	defaultStorageCacheTTL   = 30 * time.Second
)

type daemonRuntime struct {
	store  *store.Store
	engine *search.Engine
	mem    *memory.Service
}

// Daemon owns the single read-write TreeDB Store for one repository, runs
// realtime filesystem watching + periodic Git/GitHub polling, and exposes MCP
// and health HTTP endpoints over a Unix socket and optional TCP addr.
// Routine TreeDB storage, text_v2, column-part, and index vacuum maintenance
// is handled automatically by TreeDB's built-in background maintainers.
type Daemon struct {
	cfg             config.Config
	storeMu         sync.RWMutex
	closed          bool
	runtime         *daemonRuntime
	ghClient        *ingest.GitHubClient
	logf            func(format string, args ...any)
	enablePprof     bool
	syncRepoFn      func(context.Context, *store.Store, ingest.RepoSyncOptions) (ingest.RepoSyncStats, error)
	syncRepoPathsFn func(context.Context, *store.Store, []string, ingest.RepoSyncOptions) (ingest.RepoSyncStats, error)
	syncGitHubFn    func(context.Context, *store.Store, *ingest.GitHubClient, bool, ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error)
	maintainFn      func(context.Context, *store.Store, bool, bool) (collections.TextIndexMaintenanceManagerStats, error)
	pollGitFn       func(context.Context, bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error)

	reopenCooldown    time.Duration
	reopenMaxCooldown time.Duration
	nowFn             func() time.Time
	openStoreFn       func(config.Config, bool) (*store.Store, error)
	reopenMu          sync.Mutex // leaf lock protecting lastReopenAttempt and reopenFailures
	lastReopenAttempt time.Time
	reopenFailures    int64
	storeNeedsReopen  atomic.Bool
	reopenWakeCh      chan struct{}

	warmupMu     sync.Mutex
	warmupCancel context.CancelFunc
	warmupWG     sync.WaitGroup
	warmupFn     func(context.Context, *store.Store) error

	gitPollMu   sync.Mutex
	syncMu      sync.Mutex
	maintainSem chan struct{}
	gitPollSem  chan struct{}
	ghPollSem   chan struct{}

	stateMu                  sync.Mutex
	startedAt                time.Time
	watching                 bool
	watchDegraded            bool
	watchedDirs              int
	gitPolling               bool
	gitPullsApplied          int64
	gitSyncPending           bool
	githubPolling            bool
	repoChangesApplied       int64
	storageGen               uint64
	initialSyncing           bool
	lastGitPoll              time.Time
	lastRepoSync             time.Time
	lastGitHubSync           time.Time
	lastMaintain             time.Time
	lastGitSkip              string
	lastGitError             string
	lastRepoError            string
	lastGitHubError          string
	ghRateLogUntil           time.Time
	gitPollIntervalFn        func() time.Duration
	ghPollIntervalFn         func() time.Duration
	postBackgroundWorkFn     func(context.Context)
	shouldWarmupVectorFn     func() bool
	vectorWarmupSem          chan struct{}
	disablePollStartupJitter bool

	// Next attempt at PDFs that could not be read completely, see doc_retry.go.
	docRetryMu       sync.Mutex
	docRetryAt       time.Time // zero = none
	docRetryWakeCh   chan struct{}
	docRetryMinDelay time.Duration
	gitPollWakeCh    chan struct{}
	gitPollSchedCh   chan struct{}
	ghPollWakeCh     chan struct{}

	storageMu          sync.Mutex
	storageCacheValid  bool
	storageCacheGen    uint64
	storageCacheAt     time.Time
	storageCacheTTL    time.Duration
	storageCacheDisk   int64
	storageCacheCorpus corpusCounts

	fleetHooks atomic.Pointer[daemonFleetHooks]
	aliases    atomic.Pointer[[]string]
}

type daemonFleetHooks struct {
	onGitPollWake     func()
	onGitPollSched    func()
	onGitHubPollSched func()
	onReopenWake      func()
	onDocRetryWake    func()
}

func (d *Daemon) setFleetHooks(hooks *daemonFleetHooks) {
	if d == nil {
		return
	}
	d.fleetHooks.Store(hooks)
}

// Options configures a Daemon instance.
type Options struct {
	GitHubClient    *ingest.GitHubClient
	Logf            func(format string, args ...any)
	DisableTracesDB bool
	// EnablePprof registers opt-in loopback-only /debug/pprof/ handlers on the
	// daemon HTTP mux. Non-loopback and reverse-proxied requests return 403.
	EnablePprof bool
	// EnablePprofExplicit makes EnablePprof take precedence over
	// RegistryConfig.EnablePprof even when false (e.g. --pprof=false).
	EnablePprofExplicit bool
	// MaintainSem optionally limits concurrent maintenance/compaction across
	// multiple Daemon instances in a MultiDaemon process. Lock order is always
	// maintainSem -> syncMu -> stateMu.
	MaintainSem chan struct{}
	// GitPollSem optionally overrides the process-wide git poll concurrency
	// semaphore (default: capacity 2).
	GitPollSem chan struct{}
	// GitHubPollSem optionally overrides the process-wide GitHub poll
	// concurrency semaphore (default: capacity 2).
	GitHubPollSem chan struct{}
	// GitPollIntervalFn optionally computes the effective git poll interval
	// dynamically before each poll wait (e.g. MultiDaemon tiered idle backoff
	// for unpinned repos). When nil or returning <= 0, Daemon uses
	// cfg.GitPollInterval.
	GitPollIntervalFn func() time.Duration
	// GitHubPollIntervalFn optionally computes the effective GitHub poll
	// interval dynamically before each poll wait (e.g. MultiDaemon tiered
	// cadence for unpinned/idle repos). When nil or returning <= 0, Daemon
	// uses cfg.GitHubPollInterval.
	GitHubPollIntervalFn func() time.Duration
	// DisablePollStartupJitter disables deterministic FNV-1a startup jitter
	// before the first periodic git/GitHub poll tick when true.
	DisablePollStartupJitter bool
}

func githubSyncAllowedForConfig(cfg config.Config) bool {
	if cfg.IsCorpus() || cfg.DisableGitHub || strings.TrimSpace(cfg.GitHubRepo) == "" {
		return false
	}
	return true
}

func (d *Daemon) githubSyncAllowed() bool {
	if d == nil {
		return false
	}
	return githubSyncAllowedForConfig(d.cfg)
}

// GitHubSyncAllowed reports whether GitHub polling and on-demand GitHub sync
// are enabled for this daemon.
func (d *Daemon) GitHubSyncAllowed() bool {
	return d.githubSyncAllowed()
}

// New creates a Daemon bound to an already-opened RW Store.
func New(st *store.Store, opts Options) (*Daemon, error) {
	if st == nil {
		return nil, errors.New("daemon: store is nil")
	}
	if st.ReadOnly() {
		return nil, errors.New("daemon: store must be opened read-write")
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	cfg := st.Config()
	if err := cfg.ValidateESCompat(); err != nil {
		return nil, err
	}
	ghClient := opts.GitHubClient
	if ghClient == nil && githubSyncAllowedForConfig(cfg) {
		c, err := ingest.NewGitHubClient("")
		if err != nil {
			logf("[daemon] github client disabled (no token/gh auth): %v", err)
		} else {
			c.Logf = logf
			ghClient = c
		}
	}
	eng := search.NewEngine(st)
	memSvc := memory.NewService(st)
	d := &Daemon{
		cfg: cfg,
		runtime: &daemonRuntime{
			store:  st,
			engine: eng,
			mem:    memSvc,
		},
		ghClient:                 ghClient,
		logf:                     logf,
		enablePprof:              opts.EnablePprof,
		syncRepoFn:               ingest.SyncRepo,
		maintainSem:              opts.MaintainSem,
		gitPollSem:               resolvePollSem(opts.GitPollSem, defaultProcessGitPollSem),
		ghPollSem:                resolvePollSem(opts.GitHubPollSem, defaultProcessGitHubPollSem),
		reopenCooldown:           defaultReopenCooldown,
		reopenMaxCooldown:        defaultMaxReopenCooldown,
		nowFn:                    time.Now,
		openStoreFn:              openDaemonStore,
		reopenWakeCh:             make(chan struct{}, 1),
		startedAt:                time.Now().UTC(),
		gitPollIntervalFn:        opts.GitPollIntervalFn,
		ghPollIntervalFn:         opts.GitHubPollIntervalFn,
		disablePollStartupJitter: opts.DisablePollStartupJitter,
		gitPollWakeCh:            make(chan struct{}, 1),
		gitPollSchedCh:           make(chan struct{}, 1),
		ghPollWakeCh:             make(chan struct{}, 1),
		docRetryWakeCh:           make(chan struct{}, 1),
		docRetryMinDelay:         docRetryMinDelay,
	}
	if len(cfg.Aliases) > 0 {
		cp := append([]string(nil), cfg.Aliases...)
		d.aliases.Store(&cp)
	}
	return d, nil
}

// MarkDirtyWrites invalidates cached storage telemetry after a store mutation.
func (d *Daemon) MarkDirtyWrites() {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	d.storageGen++
	d.stateMu.Unlock()
}

// SetPostBackgroundWorkFn registers an optional callback invoked after periodic
// background git or GitHub poll ticks finish while the daemon remains open and
// ctx is uncanceled. Foreground TriggerSync calls do not invoke this callback.
func (d *Daemon) SetPostBackgroundWorkFn(fn func(context.Context)) {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	d.postBackgroundWorkFn = fn
	d.stateMu.Unlock()
}

// SetShouldWarmupVectorFn registers an optional predicate checked before
// spawning background startup vector-index warmups. When fn returns false (for
// example on a cold query-idle repository in MultiDaemon mode), startVectorWarmup
// cancels any prior warmup and skips warming cold .tca / prepared search caches.
func (d *Daemon) SetShouldWarmupVectorFn(fn func() bool) {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	d.shouldWarmupVectorFn = fn
	d.stateMu.Unlock()
}

// SetVectorWarmupSem bounds concurrent background startup/backfill vector-index
// warmups across a MultiDaemon fleet while keeping initial sync slots unblocked.
func (d *Daemon) SetVectorWarmupSem(sem chan struct{}) {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	d.vectorWarmupSem = sem
	d.stateMu.Unlock()
}

func (d *Daemon) shouldWarmupVector() bool {
	if d == nil {
		return false
	}
	d.stateMu.Lock()
	fn := d.shouldWarmupVectorFn
	d.stateMu.Unlock()
	return fn == nil || fn()
}

func (d *Daemon) runPostBackgroundWork(ctx context.Context) {
	if d == nil || d.IsClosed() || (ctx != nil && ctx.Err() != nil) {
		return
	}
	d.stateMu.Lock()
	fn := d.postBackgroundWorkFn
	d.stateMu.Unlock()
	if fn == nil || d.IsClosed() || (ctx != nil && ctx.Err() != nil) {
		return
	}
	fn(ctx)
}

// acquireMaintainSlot acquires a token from d.maintainSem (if configured).
// Callers MUST NOT hold d.syncMu when calling acquireMaintainSlot to preserve
// the global lock order maintainSem -> syncMu -> stateMu.
func (d *Daemon) acquireMaintainSlot(ctx context.Context) (func(), bool) {
	if d == nil || d.maintainSem == nil {
		return func() {}, true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case d.maintainSem <- struct{}{}:
		return func() { <-d.maintainSem }, true
	case <-ctx.Done():
		return nil, false
	}
}

const maintainSyncRetryInterval = 25 * time.Millisecond

// acquireMaintainSlotAndSyncMu acquires the global maintainSem slot (if
// configured) and d.syncMu in the strict global lock order
// maintainSem -> syncMu -> stateMu, while never holding maintainSem while
// waiting on a busy d.syncMu.
//
// When tryOnly is true, a busy d.syncMu causes the semaphore slot to be
// released immediately and returns (nil, false) so periodic maintenance skips
// the tick without starving other repos. When tryOnly is false, the semaphore
// slot is released between short retry waits until both locks are acquired or
// ctx is canceled.
func (d *Daemon) acquireMaintainSlotAndSyncMu(ctx context.Context, tryOnly bool) (func(), bool) {
	if d == nil {
		return nil, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if ctx.Err() != nil {
			return nil, false
		}
		releaseSlot, ok := d.acquireMaintainSlot(ctx)
		if !ok {
			return nil, false
		}
		if d.syncMu.TryLock() {
			return func() {
				d.syncMu.Unlock()
				releaseSlot()
			}, true
		}
		releaseSlot()
		if tryOnly {
			return nil, false
		}
		if timer == nil {
			timer = time.NewTimer(maintainSyncRetryInterval)
		} else {
			timer.Reset(maintainSyncRetryInterval)
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-timer.C:
		}
	}
}

func (d *Daemon) runtimeSnapshot() *daemonRuntime {
	if d == nil {
		return nil
	}
	d.storeMu.RLock()
	rt := d.runtime
	d.storeMu.RUnlock()
	return rt
}

func (d *Daemon) Store() *store.Store {
	if rt := d.runtimeSnapshot(); rt != nil {
		return rt.store
	}
	return nil
}

func (d *Daemon) Engine() *search.Engine {
	if rt := d.runtimeSnapshot(); rt != nil {
		return rt.engine
	}
	return nil
}

func (d *Daemon) Memory() *memory.Service {
	if rt := d.runtimeSnapshot(); rt != nil {
		return rt.mem
	}
	return nil
}

func (d *Daemon) Config() config.Config {
	if d == nil {
		return config.Config{}
	}
	cfg := d.cfg
	if p := d.aliases.Load(); p != nil {
		cfg.Aliases = append([]string(nil), (*p)...)
	}
	return cfg
}

// SetAliases atomically updates the daemon's configured repository aliases and
// propagates them to the currently active store so aliases added after mount
// take effect for subsequent GitHub syncs and survive store reopens.
func (d *Daemon) SetAliases(aliases []string) {
	if d == nil {
		return
	}
	cp := append([]string(nil), aliases...)
	d.aliases.Store(&cp)
	if st := d.Store(); st != nil {
		st.SetAliases(cp)
	}
}

// Close closes the currently active TreeDB Store and prevents future reopens.
// Close is idempotent.
func (d *Daemon) Close() error {
	if d == nil {
		return nil
	}
	d.storeMu.Lock()
	d.closed = true
	var oldStore *store.Store
	if d.runtime != nil {
		oldStore = d.runtime.store
	}
	d.runtime = &daemonRuntime{}
	d.storeMu.Unlock()
	d.cancelAndWaitWarmup()
	if oldStore != nil {
		return oldStore.Close()
	}
	return nil
}

// IsClosed reports whether the daemon has been closed.
func (d *Daemon) IsClosed() bool {
	if d == nil {
		return true
	}
	d.storeMu.RLock()
	closed := d.closed
	d.storeMu.RUnlock()
	return closed
}

func (d *Daemon) now() time.Time {
	if d != nil && d.nowFn != nil {
		return d.nowFn().UTC()
	}
	return time.Now().UTC()
}

func openDaemonStore(cfg config.Config, readOnly bool) (*store.Store, error) {
	if readOnly {
		return store.Open(cfg, true)
	}
	return store.OpenForDaemon(cfg)
}

func (d *Daemon) openStore(cfg config.Config, readOnly bool) (*store.Store, error) {
	if d != nil && d.openStoreFn != nil {
		return d.openStoreFn(cfg, readOnly)
	}
	if !readOnly && d != nil {
		return store.OpenForDaemonWithOptions(cfg, store.DaemonOpenOptions{
			NotifyError: func(err error) {
				d.logf("[treedb] background error: %v", err)
			},
		})
	}
	return openDaemonStore(cfg, readOnly)
}

func (d *Daemon) invalidateStorageCache() {
	d.storageMu.Lock()
	d.storageCacheValid = false
	d.storageMu.Unlock()

	d.stateMu.Lock()
	d.storageGen++
	d.stateMu.Unlock()
}

func (d *Daemon) notifyStoreReopenPending() {
	if d == nil {
		return
	}
	if d.reopenWakeCh != nil {
		select {
		case d.reopenWakeCh <- struct{}{}:
		default:
		}
	}
	if hooks := d.fleetHooks.Load(); hooks != nil && hooks.onReopenWake != nil {
		hooks.onReopenWake()
	}
}

func (d *Daemon) reopenBackoffDelay(failures int64) time.Duration {
	base := d.reopenCooldown
	if base <= 0 {
		return 0
	}
	maxDelay := d.reopenMaxCooldown
	if maxDelay <= 0 {
		maxDelay = defaultMaxReopenCooldown
	}
	if maxDelay < base {
		return base
	}
	delay := base
	for i := int64(1); i < failures; i++ {
		if delay >= maxDelay || maxDelay-delay <= delay {
			return maxDelay
		}
		delay *= 2
	}
	return delay
}

func (d *Daemon) nextReopenLoopWait() time.Duration {
	if d.reopenCooldown <= 0 {
		return 50 * time.Millisecond
	}
	d.reopenMu.Lock()
	last := d.lastReopenAttempt
	fails := d.reopenFailures
	d.reopenMu.Unlock()
	cooldown := d.reopenBackoffDelay(fails)
	if cooldown <= 0 {
		return 50 * time.Millisecond
	}
	if !last.IsZero() {
		if elapsed := d.now().Sub(last); elapsed >= 0 {
			if elapsed >= cooldown {
				return 0
			}
			return cooldown - elapsed
		}
	}
	return cooldown
}

// recoverStoreLocked closes the active TreeDB store (releasing its exclusive
// LOCK) and reopens it read-write while holding d.syncMu, enforcing a bounded
// exponential backoff cooldown across repeated reopen failures.
func (d *Daemon) recoverStoreLocked(ctx context.Context) error {
	d.storeNeedsReopen.Store(true)
	if ctx != nil && ctx.Err() != nil {
		d.notifyStoreReopenPending()
		return ctx.Err()
	}
	now := d.now()
	d.reopenMu.Lock()
	last := d.lastReopenAttempt
	fails := d.reopenFailures
	d.reopenMu.Unlock()
	cooldown := d.reopenBackoffDelay(fails)
	if cooldown > 0 && !last.IsZero() {
		if elapsed := now.Sub(last); elapsed >= 0 && elapsed < cooldown {
			d.notifyStoreReopenPending()
			remaining := (cooldown - elapsed).Round(time.Millisecond)
			if fails > 0 {
				return fmt.Errorf("store reopen cooldown active (%s remaining, failure %d)", remaining, fails)
			}
			return fmt.Errorf("store reopen cooldown active (%s remaining)", remaining)
		}
	}
	d.reopenMu.Lock()
	d.lastReopenAttempt = now
	d.reopenMu.Unlock()

	d.storeMu.Lock()
	if d.closed {
		d.storeMu.Unlock()
		return errors.New("daemon is closed")
	}
	var oldStore *store.Store
	if d.runtime != nil {
		oldStore = d.runtime.store
	}
	d.runtime = &daemonRuntime{}
	d.storeMu.Unlock()

	d.cancelAndWaitWarmup()

	if oldStore != nil {
		d.logf("[daemon] closing store before reopen due to WAL recovery-required state")
		if closeErr := oldStore.Close(); closeErr != nil {
			d.logf("[daemon] close store during reopen warning: %v", closeErr)
		}
	}

	newStore, openErr := d.openStore(d.Config(), false)
	if openErr != nil {
		d.reopenMu.Lock()
		d.reopenFailures++
		fails := d.reopenFailures
		d.lastReopenAttempt = d.now()
		d.reopenMu.Unlock()
		nextCooldown := d.reopenBackoffDelay(fails)
		d.storeNeedsReopen.Store(true)
		d.notifyStoreReopenPending()
		d.invalidateStorageCache()
		if nextCooldown > 0 {
			return fmt.Errorf("reopen store (failure %d, next retry in %s): %w", fails, nextCooldown.Round(time.Millisecond), openErr)
		}
		return fmt.Errorf("reopen store: %w", openErr)
	}

	newRT := &daemonRuntime{
		store:  newStore,
		engine: search.NewEngine(newStore),
		mem:    memory.NewService(newStore),
	}
	d.storeMu.Lock()
	if d.closed {
		d.storeMu.Unlock()
		_ = newStore.Close()
		return errors.New("daemon is closed")
	}
	d.runtime = newRT
	if p := d.aliases.Load(); p != nil {
		newStore.SetAliases(*p)
	}
	d.storeMu.Unlock()

	d.reopenMu.Lock()
	d.reopenFailures = 0
	d.reopenMu.Unlock()
	d.storeNeedsReopen.Store(false)
	d.notifyStoreReopenPending()
	d.invalidateStorageCache()
	d.logf("[daemon] store reopened successfully")
	d.startVectorWarmup(ctx)
	return nil
}

func (d *Daemon) runVectorWarmup(ctx context.Context, st *store.Store) error {
	if d != nil && d.warmupFn != nil {
		return d.warmupFn(ctx, st)
	}
	if st == nil {
		return nil
	}
	return st.WarmupVectorIndex(ctx)
}

func (d *Daemon) cancelAndWaitWarmup() {
	if d == nil {
		return
	}
	d.warmupMu.Lock()
	if d.warmupCancel != nil {
		d.warmupCancel()
		d.warmupCancel = nil
	}
	d.warmupWG.Wait()
	d.warmupMu.Unlock()
}

func (d *Daemon) startVectorWarmup(parentCtx context.Context) <-chan struct{} {
	closedCh := make(chan struct{})
	close(closedCh)
	if d == nil {
		return closedCh
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if parentCtx.Err() != nil {
		return closedCh
	}

	d.warmupMu.Lock()
	defer d.warmupMu.Unlock()

	if d.warmupCancel != nil {
		d.warmupCancel()
		d.warmupCancel = nil
	}
	d.warmupWG.Wait()

	if parentCtx.Err() != nil || !d.shouldWarmupVector() {
		return closedCh
	}

	d.storeMu.RLock()
	closed := d.closed
	var st *store.Store
	if d.runtime != nil {
		st = d.runtime.store
	}
	d.storeMu.RUnlock()

	if closed || st == nil {
		return closedCh
	}
	if d.warmupFn == nil && !st.HasEmbedder() {
		return closedCh
	}

	d.stateMu.Lock()
	warmSem := d.vectorWarmupSem
	d.stateMu.Unlock()

	warmCtx, cancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	d.warmupCancel = cancel
	d.warmupWG.Add(1)
	go func(s *store.Store, c context.Context, stop context.CancelFunc, finished chan struct{}, sem chan struct{}) {
		defer func() {
			stop()
			close(finished)
			d.warmupWG.Done()
		}()
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-c.Done():
				return
			}
		}
		_ = d.runVectorWarmup(c, s)
		if c.Err() == nil {
			d.runPostBackgroundWork(c)
		}
	}(st, warmCtx, cancel, done, warmSem)
	return done
}

func (d *Daemon) ensureStoreOpenLocked(ctx context.Context) error {
	if !d.storeNeedsReopen.Load() && d.Store() != nil {
		return nil
	}
	d.storeMu.RLock()
	closed := d.closed
	d.storeMu.RUnlock()
	if closed {
		return errors.New("daemon is closed")
	}
	return d.recoverStoreLocked(ctx)
}

func (d *Daemon) runStoreWriteLocked(ctx context.Context, fn func(st *store.Store) error) error {
	if err := d.ensureStoreOpenLocked(ctx); err != nil {
		return err
	}
	st := d.Store()
	if st == nil {
		return errors.New("daemon store is unavailable")
	}
	err := fn(st)
	if err == nil || !store.IsReopenRequiredError(err) {
		return err
	}
	d.storeNeedsReopen.Store(true)
	if recErr := d.recoverStoreLocked(ctx); recErr != nil {
		return fmt.Errorf("%w (reopen failed: %v)", err, recErr)
	}
	st = d.Store()
	if st == nil {
		return fmt.Errorf("%w (reopened store is nil)", err)
	}
	retryErr := fn(st)
	if store.IsReopenRequiredError(retryErr) {
		d.storeNeedsReopen.Store(true)
		d.notifyStoreReopenPending()
	}
	return retryErr
}

func (d *Daemon) syncRepo(ctx context.Context, st *store.Store, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
	if d == nil {
		return ingest.SyncRepo(ctx, st, opts)
	}
	syncFn := d.syncRepoFn
	if syncFn == nil {
		syncFn = ingest.SyncRepo
	}
	stats, err := syncFn(ctx, st, opts)
	if err != nil && stats.NextRetryAt == 0 && d.cfg.EffectiveIndexPDFs() {
		// Files may have been stored before the sync failed.
		if at, readErr := ingest.NextPDFRetry(st, d.now()); readErr == nil {
			stats.NextRetryAt = at
		}
	}
	d.noteFullSync(stats, err)
	return stats, err
}

func (d *Daemon) syncRepoPaths(ctx context.Context, st *store.Store, paths []string, opts ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
	if d != nil && d.syncRepoPathsFn != nil {
		return d.syncRepoPathsFn(ctx, st, paths, opts)
	}
	stats, err := ingest.SyncRepoPaths(ctx, st, paths, opts)
	if d != nil && err == nil {
		d.notePartialSync(stats.NextRetryAt)
	}
	return stats, err
}

func (d *Daemon) syncGitHub(ctx context.Context, st *store.Store, client *ingest.GitHubClient, fromCacheOnly bool, opts ingest.GitHubSyncOptions) (ingest.GitHubSyncStats, error) {
	if d != nil && d.syncGitHubFn != nil {
		return d.syncGitHubFn(ctx, st, client, fromCacheOnly, opts)
	}
	return ingest.SyncGitHubWithOptions(ctx, st, client, fromCacheOnly, opts)
}

func (d *Daemon) maintainStore(ctx context.Context, st *store.Store, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
	if d != nil && d.maintainFn != nil {
		return d.maintainFn(ctx, st, force, compact)
	}
	return st.Maintain(ctx, force, compact)
}

func (d *Daemon) maintainLocked(ctx context.Context, force, compact bool) (collections.TextIndexMaintenanceManagerStats, error) {
	var stats collections.TextIndexMaintenanceManagerStats
	err := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
		var mErr error
		stats, mErr = d.maintainStore(ctx, st, force, compact)
		return mErr
	})
	return stats, err
}

// RunESBulkWrite executes fn while holding d.syncMu and preserving TreeDB
// command-WAL reopen recovery, then marks dirtyWrites and invalidates cached
// storage telemetry.
func (d *Daemon) RunESBulkWrite(ctx context.Context, fn func(st *store.Store) error) error {
	if d == nil {
		return errors.New("daemon is nil")
	}
	d.syncMu.Lock()
	defer d.syncMu.Unlock()

	err := d.runStoreWriteLocked(ctx, fn)
	if err == nil {
		d.storageMu.Lock()
		d.storageCacheValid = false
		d.storageMu.Unlock()

		d.stateMu.Lock()
		d.storageGen++
		d.stateMu.Unlock()
	}
	return err
}

// Status returns a snapshot of the daemon and underlying TreeDB store status.
func (d *Daemon) Status() StatusReport {
	d.stateMu.Lock()
	rt := &DaemonRuntimeStatus{
		UptimeSeconds:      int64(time.Since(d.startedAt).Seconds()),
		Watching:           d.watching,
		WatchDegraded:      d.watchDegraded,
		WatchedDirs:        d.watchedDirs,
		GitPolling:         d.gitPolling,
		GitPullsApplied:    d.gitPullsApplied,
		GitHubPolling:      d.githubPolling,
		RepoChangesApplied: d.repoChangesApplied,
		LastGitSkip:        d.lastGitSkip,
		LastGitError:       d.lastGitError,
		LastRepoError:      d.lastRepoError,
		LastGitHubError:    d.lastGitHubError,
		InitialSyncing:     d.initialSyncing,
	}
	if !d.lastGitPoll.IsZero() {
		rt.LastGitPoll = d.lastGitPoll.UTC().Format(time.RFC3339)
	}
	if !d.lastRepoSync.IsZero() {
		rt.LastRepoSync = d.lastRepoSync.UTC().Format(time.RFC3339)
	}
	if !d.lastGitHubSync.IsZero() {
		rt.LastGitHubSync = d.lastGitHubSync.UTC().Format(time.RFC3339)
	}
	if !d.lastMaintain.IsZero() {
		rt.LastMaintain = d.lastMaintain.UTC().Format(time.RFC3339)
	}
	d.stateMu.Unlock()
	st := d.Store()
	if st == nil {
		headSHA := ""
		if !d.cfg.IsCorpus() && strings.TrimSpace(d.cfg.RepoDir) != "" {
			headSHA = ingest.GitHeadSHA(d.cfg.RepoDir)
		}
		return StatusReport{
			RepoDir:        d.cfg.RepoDir,
			GitHubRepo:     d.cfg.GitHubRepo,
			DataDir:        d.cfg.DataDir,
			SocketPath:     d.cfg.SocketPath,
			HTTPAddr:       d.cfg.HTTPAddr,
			SourceKind:     d.cfg.ResolvedSourceKind(),
			IndexPDFs:      d.cfg.EffectiveIndexPDFs(),
			IndexRichDocs:  d.cfg.EffectiveIndexRichDocs(),
			PDFOCRMode:     d.cfg.EffectivePDFOCR(),
			CurrentHeadSHA: headSHA,
			Embedding: EmbeddingStatus{
				Enabled:    d.cfg.Embedding.Enabled(),
				Provider:   d.cfg.Embedding.Provider,
				Model:      d.cfg.Embedding.Model,
				Dimensions: d.cfg.Embedding.Dimensions,
			},
			ManagedEmbedders: localembed.DefaultManager().Status(),
			Daemon:           rt,
		}
	}
	cols, diskBytes, corpus := d.cachedStorageSnapshot()
	return buildStatusReportWithStorage(st, rt, cols, diskBytes, corpus)
}

func (d *Daemon) currentStorageGen() uint64 {
	d.stateMu.Lock()
	gen := d.storageGen
	d.stateMu.Unlock()
	return gen
}

func (d *Daemon) cachedStorageMetrics() (int64, corpusCounts) {
	st := d.Store()
	if st == nil {
		return 0, corpusCounts{}
	}
	d.storageMu.Lock()
	defer d.storageMu.Unlock()

	now := d.now()
	ttl := d.storageCacheTTL
	if ttl <= 0 {
		ttl = defaultStorageCacheTTL
	}
	genBefore := d.currentStorageGen()
	if d.storageCacheValid && d.storageCacheGen == genBefore && !d.storageCacheAt.IsZero() {
		if elapsed := now.Sub(d.storageCacheAt); elapsed >= 0 && elapsed < ttl {
			return d.storageCacheDisk, d.storageCacheCorpus
		}
	}
	diskBytes := st.DiskUsageBytes()
	corpus := computeCorpusCounts(st)
	genAfter := d.currentStorageGen()
	if genAfter == genBefore {
		d.storageCacheValid = true
		d.storageCacheGen = genAfter
		d.storageCacheAt = now
		d.storageCacheDisk = diskBytes
		d.storageCacheCorpus = corpus
	}
	return diskBytes, corpus
}

func (d *Daemon) cachedStorageSnapshot() ([]store.IndexStorageSummary, int64, corpusCounts) {
	st := d.Store()
	if st == nil {
		return nil, 0, corpusCounts{}
	}
	diskBytes, corpus := d.cachedStorageMetrics()
	cols, err := st.StorageSummaries()
	if err != nil {
		d.logf("[daemon] storage summaries error: %v", err)
	}
	return cols, diskBytes, corpus
}

// TriggerSync runs on-demand repo sync, GitHub sync, and/or TreeDB maintenance.
// When --git-poll is enabled and doRepo is true, it first fetches and safely
// fast-forwards a clean mirror checkout before indexing local repository files.
func (d *Daemon) TriggerSync(ctx context.Context, doRepo, doGitHub, doMaintain bool) (SyncResult, error) {
	return d.triggerSync(ctx, doRepo, doGitHub, doMaintain, true)
}

func (d *Daemon) triggerSync(ctx context.Context, doRepo, doGitHub, doMaintain, pollGit bool) (SyncResult, error) {
	var res SyncResult
	if doRepo && pollGit && !d.cfg.IsCorpus() && d.cfg.GitPollInterval > 0 {
		pullRes, repoStats, gitErr, repoErr := d.pollGitAndSync(ctx, true)
		res.GitPull = pullRes
		if gitErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("git poll: %v", gitErr))
		}
		if repoErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("repo sync: %v", repoErr))
		} else if repoStats != nil {
			res.Repo = repoStats
		}
		doRepo = false
	}

	if !doRepo && !doGitHub && !doMaintain {
		if len(res.Errors) > 0 {
			return res, errors.New(strings.Join(res.Errors, "; "))
		}
		return res, nil
	}

	if doRepo || doGitHub {
		d.syncMu.Lock()
		if doRepo {
			stats, err := d.syncRepoLocked(ctx)
			if err != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("repo sync: %v", err))
			} else {
				res.Repo = &stats
			}
		}
		if doGitHub && d.githubSyncAllowed() {
			if d.ghClient == nil {
				c, err := ingest.NewGitHubClient("")
				if err != nil {
					d.setGitHubSyncResult(err, false)
					res.Errors = append(res.Errors, fmt.Sprintf("github client: %v", err))
				} else {
					c.Logf = d.logf
					d.ghClient = c
				}
			}
			if d.ghClient != nil {
				var stats ingest.GitHubSyncStats
				err := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
					var sErr error
					stats, sErr = d.syncGitHub(ctx, st, d.ghClient, false, ingest.GitHubSyncOptions{})
					return sErr
				})
				if err != nil {
					d.setGitHubSyncResult(err, false)
					res.Errors = append(res.Errors, fmt.Sprintf("github sync: %v", err))
				} else {
					changed := stats.IssuesFetched > 0 || stats.PRsFetched > 0 || stats.CommentsFetched > 0
					d.setGitHubSyncResult(nil, changed)
					res.GitHub = &stats
				}
			}
		}
		d.syncMu.Unlock()
	}
	if doMaintain {
		release, ok := d.acquireMaintainSlotAndSyncMu(ctx, false)
		if !ok {
			res.Errors = append(res.Errors, fmt.Sprintf("maintain: %v", ctx.Err()))
		} else {
			mStats, err := d.maintainLocked(ctx, false, true)
			release()
			if err != nil {
				d.stateMu.Lock()
				d.storageGen++
				d.stateMu.Unlock()
				res.Errors = append(res.Errors, fmt.Sprintf("maintain: %v", err))
			} else {
				now := d.now()
				d.stateMu.Lock()
				d.lastMaintain = now
				d.storageGen++
				d.stateMu.Unlock()
				res.Maintain = &mStats
			}
		}
	}
	if len(res.Errors) > 0 {
		return res, errors.New(strings.Join(res.Errors, "; "))
	}
	return res, nil
}

// RunLexicalFirstSync runs a fast Stage 1 lexical + AST symbol + optional GitHub
// lexical sync (SkipEmbeddings=true) under d.syncMu so a newly mounted repo is
// searchable in seconds before background GPU embedding backfill runs.
func (d *Daemon) RunLexicalFirstSync(ctx context.Context) error {
	d.syncMu.Lock()

	d.stateMu.Lock()
	d.initialSyncing = true
	d.stateMu.Unlock()
	defer func() {
		d.stateMu.Lock()
		d.initialSyncing = false
		d.stateMu.Unlock()
	}()

	var firstErr error
	var stats ingest.RepoSyncStats
	err := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
		var sErr error
		stats, sErr = d.syncRepo(ctx, st, ingest.RepoSyncOptions{
			SkipEmbeddings: true,
			Logf:           d.logf,
		})
		return sErr
	})
	if err != nil {
		d.setRepoSyncResult(err, false)
		firstErr = fmt.Errorf("lexical repo sync: %w", err)
	} else {
		d.setRepoSyncResult(nil, stats.FilesIndexed > 0 || stats.FilesDeleted > 0 || stats.ChunksWritten > 0)
	}

	if d.githubSyncAllowed() {
		if d.ghClient == nil {
			c, cErr := ingest.NewGitHubClient("")
			if cErr != nil {
				d.setGitHubSyncResult(cErr, false)
			} else {
				c.Logf = d.logf
				d.ghClient = c
			}
		}
		if d.ghClient != nil {
			var gStats ingest.GitHubSyncStats
			gErr := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
				var sErr error
				gStats, sErr = d.syncGitHub(ctx, st, d.ghClient, false, ingest.GitHubSyncOptions{
					SkipEmbeddings: true,
				})
				return sErr
			})
			if gErr != nil {
				d.setGitHubSyncResult(gErr, false)
				if firstErr == nil {
					firstErr = fmt.Errorf("lexical github sync: %w", gErr)
				}
			} else {
				d.setGitHubSyncResult(nil, gStats.IssuesFetched > 0 || gStats.PRsFetched > 0 || gStats.CommentsFetched > 0)
			}
		}
	}
	d.syncMu.Unlock()

	// Seal newly written text-v2 micro_posting_blocks immediately so Block-Max WAND
	// lexical queries never hit bounded-candidate limits while waiting for GPU backfill.
	// Store.Maintain skips vector rebuilds while EmbeddingPending(scope) is true.
	if release, ok := d.acquireMaintainSlotAndSyncMu(ctx, false); ok {
		_, mErr := d.maintainLocked(ctx, false, false)
		release()
		if mErr != nil && ctx.Err() == nil {
			d.logf("[daemon] post-lexical-first maintain warning: %v", mErr)
		}
	}
	return firstErr
}

// RunEmbeddingBackfill runs Stage 2 GPU embedding backfill (SkipEmbeddings=false)
// for repo and optional GitHub scopes, followed by Maintain to build vector
// indexes and run ColumnAssetGC to reclaim Stage 1 placeholders.
func (d *Daemon) RunEmbeddingBackfill(ctx context.Context, progressFn func(done, total int)) error {
	d.syncMu.Lock()

	var stats ingest.RepoSyncStats
	err := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
		var sErr error
		stats, sErr = d.syncRepo(ctx, st, ingest.RepoSyncOptions{
			SkipEmbeddings: false,
			ProgressFn:     progressFn,
			Logf:           d.logf,
		})
		return sErr
	})
	if err != nil {
		d.syncMu.Unlock()
		d.setRepoSyncResult(err, false)
		return fmt.Errorf("repo embedding backfill: %w", err)
	}
	d.setRepoSyncResult(nil, stats.FilesIndexed > 0 || stats.FilesDeleted > 0 || stats.ChunksWritten > 0)

	if d.githubSyncAllowed() {
		if d.ghClient == nil {
			c, cErr := ingest.NewGitHubClient("")
			if cErr != nil {
				d.syncMu.Unlock()
				d.setGitHubSyncResult(cErr, false)
				return fmt.Errorf("github client for backfill: %w", cErr)
			}
			c.Logf = d.logf
			d.ghClient = c
		}
		var gStats ingest.GitHubSyncStats
		gErr := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
			var sErr error
			gStats, sErr = d.syncGitHub(ctx, st, d.ghClient, false, ingest.GitHubSyncOptions{
				SkipEmbeddings: false,
			})
			return sErr
		})
		if gErr != nil {
			d.syncMu.Unlock()
			d.setGitHubSyncResult(gErr, false)
			return fmt.Errorf("github embedding backfill: %w", gErr)
		}
		d.setGitHubSyncResult(nil, gStats.IssuesFetched > 0 || gStats.PRsFetched > 0 || gStats.CommentsFetched > 0)
	}
	d.syncMu.Unlock()

	release, ok := d.acquireMaintainSlotAndSyncMu(ctx, false)
	if !ok {
		return fmt.Errorf("post-backfill maintain: %w", ctx.Err())
	}
	_, mErr := d.maintainLocked(ctx, true, true)
	release()
	if mErr != nil {
		return fmt.Errorf("post-backfill maintain: %w", mErr)
	}
	now := d.now()
	d.stateMu.Lock()
	d.lastMaintain = now
	d.storageGen++
	d.stateMu.Unlock()
	d.startVectorWarmup(ctx)
	return nil
}

// syncRepoLocked runs a full incremental SyncRepo while holding d.syncMu.
func (d *Daemon) syncRepoLocked(ctx context.Context) (ingest.RepoSyncStats, error) {
	return d.syncRepoLockedOpts(ctx, func(*store.Store) ingest.RepoSyncOptions {
		return ingest.RepoSyncOptions{Logf: d.logf}
	})
}

func (d *Daemon) syncRepoLockedOpts(ctx context.Context, options func(*store.Store) ingest.RepoSyncOptions) (ingest.RepoSyncStats, error) {
	var stats ingest.RepoSyncStats
	err := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
		var sErr error
		stats, sErr = d.syncRepo(ctx, st, options(st))
		return sErr
	})
	if err != nil {
		d.setRepoSyncResult(err, false)
		return stats, err
	}
	changed := stats.FilesIndexed > 0 || stats.FilesDeleted > 0
	d.setRepoSyncResult(nil, changed)
	d.setGitSyncPending(false)
	return stats, nil
}

func (d *Daemon) setGitSyncPending(pending bool) {
	d.stateMu.Lock()
	d.gitSyncPending = pending
	d.stateMu.Unlock()
}

func (d *Daemon) isGitSyncPending() bool {
	d.stateMu.Lock()
	pending := d.gitSyncPending
	d.stateMu.Unlock()
	return pending
}

func (d *Daemon) repoIndexedHeadMismatch(currentHead string) bool {
	if currentHead == "" {
		return false
	}
	st := d.Store()
	if st == nil {
		return false
	}
	rec, ok, err := st.GetSyncState("repo")
	return err == nil && ok && rec.HeadSHA != "" && rec.HeadSHA != currentHead
}

func (d *Daemon) setRepoSyncResult(err error, changed bool) {
	d.stateMu.Lock()
	d.lastRepoSync = time.Now().UTC()
	if err != nil {
		d.lastRepoError = err.Error()
		d.storageGen++
		d.stateMu.Unlock()
		return
	}
	d.lastRepoError = ""
	if changed {
		d.repoChangesApplied++
		d.storageGen++
	}
	d.stateMu.Unlock()
}

func (d *Daemon) setGitHubSyncResult(err error, changed bool) {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	d.lastGitHubSync = time.Now().UTC()
	if err != nil {
		if errors.Is(err, ingest.ErrGitHubRateLimitReserve) {
			// Pausing for the shared GraphQL reserve is healthy backpressure,
			// not a broken repository.
			return
		}
		d.lastGitHubError = err.Error()
		d.storageGen++
		return
	}
	d.lastGitHubError = ""
	if changed {
		d.storageGen++
	}
}

func (d *Daemon) setGitPollResult(err error, res ingest.GitPullResult) (prevStatus, curStatus string) {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	if d.lastGitError != "" {
		prevStatus = "error: " + d.lastGitError
	} else if d.lastGitSkip != "" {
		prevStatus = "skip: " + d.lastGitSkip
	}
	d.lastGitPoll = time.Now().UTC()
	switch {
	case err != nil:
		d.lastGitError = err.Error()
		d.lastGitSkip = ""
		curStatus = "error: " + d.lastGitError
	case res.Skipped != "":
		d.lastGitError = ""
		if res.Reason != "" {
			d.lastGitSkip = fmt.Sprintf("%s: %s", res.Skipped, res.Reason)
		} else {
			d.lastGitSkip = res.Skipped
		}
		curStatus = "skip: " + d.lastGitSkip
	default:
		d.lastGitError = ""
		d.lastGitSkip = ""
		if res.Updated {
			d.gitPullsApplied++
		}
	}
	return prevStatus, curStatus
}

func (d *Daemon) recordGitPollStatus(err error, res ingest.GitPullResult) {
	prevStatus, curStatus := d.setGitPollResult(err, res)
	switch {
	case err != nil:
		if curStatus != prevStatus {
			d.logf("[daemon] git poll error: %v", err)
		}
	case res.Skipped != "":
		if curStatus != prevStatus {
			d.logf("[daemon] git poll skipped (%s): %s", res.Skipped, res.Reason)
		}
	case prevStatus != "":
		d.logf("[daemon] git poll active again")
	}
}

// pollGitAndSync serializes remote fetches via gitPollMu, runs network fetch
// outside syncMu, then acquires syncMu only when a fast-forward merge or
// incremental SyncRepo is needed. Lock ordering is always gitPollMu -> syncMu.
func (d *Daemon) pollGitAndSync(ctx context.Context, syncEvenIfUnchanged bool) (*ingest.GitPullResult, *ingest.RepoSyncStats, error, error) {
	d.gitPollMu.Lock()
	defer d.gitPollMu.Unlock()

	plan, fetchErr := ingest.FetchRepoForFastForward(ctx, d.cfg.RepoDir, d.cfg.GitRemote, d.cfg.GitBranch)
	if fetchErr != nil {
		if ctx.Err() == nil {
			d.recordGitPollStatus(fetchErr, ingest.GitPullResult{})
		}
		needsSync := syncEvenIfUnchanged || d.isGitSyncPending()
		needsReopen := d.storeNeedsReopen.Load()
		if !needsSync && !needsReopen {
			return nil, nil, fetchErr, nil
		}
		d.syncMu.Lock()
		if !needsSync && needsReopen {
			reopenErr := d.ensureStoreOpenLocked(ctx)
			d.syncMu.Unlock()
			return nil, nil, fetchErr, reopenErr
		}
		stats, repoErr := d.syncRepoLocked(ctx)
		d.syncMu.Unlock()
		if repoErr != nil {
			return nil, nil, fetchErr, repoErr
		}
		return nil, &stats, fetchErr, nil
	}

	if plan.Skipped != "" || !plan.NeedsMerge {
		pullRes := ingest.GitPullResult{
			Remote:       plan.Remote,
			Branch:       plan.Branch,
			RemoteBranch: plan.RemoteBranch,
			OldHeadSHA:   plan.OldHeadSHA,
			NewHeadSHA:   plan.OldHeadSHA,
			Skipped:      plan.Skipped,
			Reason:       plan.Reason,
		}
		if ctx.Err() == nil {
			d.recordGitPollStatus(nil, pullRes)
		}
		needSync := syncEvenIfUnchanged || d.isGitSyncPending() || d.repoIndexedHeadMismatch(plan.OldHeadSHA)
		needsReopen := d.storeNeedsReopen.Load()
		if !needSync && !needsReopen {
			return &pullRes, nil, nil, nil
		}
		d.syncMu.Lock()
		if !needSync && needsReopen {
			if recErr := d.ensureStoreOpenLocked(ctx); recErr != nil {
				d.syncMu.Unlock()
				return &pullRes, nil, nil, recErr
			}
			needSync = d.repoIndexedHeadMismatch(plan.OldHeadSHA)
		}
		if !needSync {
			d.syncMu.Unlock()
			return &pullRes, nil, nil, nil
		}
		stats, repoErr := d.syncRepoLocked(ctx)
		d.syncMu.Unlock()
		if repoErr != nil {
			return &pullRes, nil, nil, repoErr
		}
		return &pullRes, &stats, nil, nil
	}

	d.syncMu.Lock()
	defer d.syncMu.Unlock()

	pullRes, mergeErr := ingest.ApplyRepoFastForward(ctx, d.cfg.RepoDir, plan)
	if ctx.Err() == nil {
		d.recordGitPollStatus(mergeErr, pullRes)
	}

	var repoStats *ingest.RepoSyncStats
	var repoErr error
	needSync := pullRes.Updated || syncEvenIfUnchanged || d.isGitSyncPending() || d.repoIndexedHeadMismatch(pullRes.NewHeadSHA)
	if !needSync && d.storeNeedsReopen.Load() {
		if recErr := d.ensureStoreOpenLocked(ctx); recErr != nil {
			repoErr = recErr
		} else {
			needSync = d.repoIndexedHeadMismatch(pullRes.NewHeadSHA)
		}
	}
	if needSync {
		stats, err := d.syncRepoLocked(ctx)
		if err != nil {
			if pullRes.Updated {
				d.setGitSyncPending(true)
			}
			repoErr = err
		} else {
			repoStats = &stats
		}
	}
	if pullRes.Updated {
		oldShort, newShort := pullRes.OldHeadSHA, pullRes.NewHeadSHA
		if len(oldShort) > 10 {
			oldShort = oldShort[:10]
		}
		if len(newShort) > 10 {
			newShort = newShort[:10]
		}
		remoteBranch := pullRes.RemoteBranch
		if remoteBranch == "" {
			remoteBranch = pullRes.Branch
		}
		if repoStats != nil {
			d.logf("[daemon] git poll fast-forwarded %s/%s: %s -> %s (indexed=%d deleted=%d chunks=%d)",
				pullRes.Remote, remoteBranch, oldShort, newShort,
				repoStats.FilesIndexed, repoStats.FilesDeleted, repoStats.ChunksWritten)
		} else if repoErr != nil {
			d.logf("[daemon] git poll fast-forwarded %s/%s: %s -> %s (repo sync error: %v)",
				pullRes.Remote, remoteBranch, oldShort, newShort, repoErr)
		}
	}
	return &pullRes, repoStats, mergeErr, repoErr
}

func (d *Daemon) gitPollingEligible() bool {
	if d == nil {
		return false
	}
	return !d.cfg.IsCorpus() && d.cfg.GitPollInterval > 0
}

func (d *Daemon) githubPollingEligible() bool {
	if d == nil || !d.githubSyncAllowed() || d.cfg.GitHubPollInterval <= 0 {
		return false
	}
	d.syncMu.Lock()
	hasGHClient := d.ghClient != nil
	d.syncMu.Unlock()
	return hasGHClient
}

// StartBackgroundSync launches the filesystem watcher, optional remote git
// mirror poller, GitHub poller, and event-driven store-reopen recovery
// goroutines. Periodic DB maintenance is delegated to TreeDB's built-in
// background maintainers. Returns a wait function that blocks until all
// background loops exit after ctx is canceled.
func (d *Daemon) StartBackgroundSync(ctx context.Context) func() {
	return d.startBackgroundSyncWithOptions(ctx, false)
}

func (d *Daemon) startBackgroundSyncWithOptions(ctx context.Context, fleetManaged bool) func() {
	var wg sync.WaitGroup

	if !d.cfg.DisableWatch {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.runRepoWatcher(ctx)
		}()
	}

	if d.gitPollingEligible() {
		d.stateMu.Lock()
		d.gitPolling = true
		d.stateMu.Unlock()
		if !fleetManaged {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d.runGitPoller(ctx)
			}()
		}
	}

	if d.githubPollingEligible() {
		d.stateMu.Lock()
		d.githubPolling = true
		d.stateMu.Unlock()
		if !fleetManaged {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d.runGitHubPoller(ctx)
			}()
		}
	}

	if fleetManaged {
		d.initDocRetryFromStore()
	} else {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.runStoreReopenLoop(ctx)
		}()

		wg.Add(1)
		go func() {
			defer wg.Done()
			d.runDocRetryLoop(ctx)
		}()
	}

	warmupDone := d.startVectorWarmup(ctx)

	return func() {
		wg.Wait()
		<-warmupDone
	}
}

func (d *Daemon) runGitPoller(ctx context.Context) {
	// Drain any pre-start wake signal since the immediate startup poll below
	// will synchronize against the remote right away.
	if d.gitPollWakeCh != nil {
		select {
		case <-d.gitPollWakeCh:
		default:
		}
	}

	// Run an immediate poll on startup so clean mirrors catch up without waiting
	// a full interval (including when --skip-initial-sync is set), gated through
	// gitPollSem so mounted repos never fork unbounded git fetch subprocesses.
	if !d.runGitPollTickGated(ctx) {
		return
	}

	// Drain any pre-start schedule notification buffered by SetGitPollIntervalFn
	// during mount before reading the initial periodic interval.
	if d.gitPollSchedCh != nil {
		select {
		case <-d.gitPollSchedCh:
		default:
		}
	}

	firstPeriodic := true
	for {
		interval := d.effectiveGitPollInterval()
		if interval <= 0 {
			return
		}
		waitStart := d.now()
		jitter := d.startupJitterForInterval(interval, firstPeriodic)
		firstPeriodic = false

		for {
			targetWait := interval + jitter
			remaining := targetWait - d.now().Sub(waitStart)
			if remaining <= 0 {
				break
			}
			sleepFor := remaining
			if d.cfg.GitPollInterval > 0 && sleepFor > d.cfg.GitPollInterval {
				// Re-evaluate long adaptive waits (e.g. 30m idle) at the base
				// cadence (e.g. 60s) while preserving waitStart so passive
				// telemetry updates also shorten backoff promptly.
				sleepFor = d.cfg.GitPollInterval
			}
			timer := time.NewTimer(sleepFor)
			wokeImmediate := false
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				interval = d.effectiveGitPollInterval()
				if interval <= 0 {
					return
				}
				if jitter > 0 {
					jitter = d.startupJitterForInterval(interval, true)
				}
			case <-d.gitPollSchedCh:
				timer.Stop()
				interval = d.effectiveGitPollInterval()
				if interval <= 0 {
					return
				}
				if jitter > 0 {
					jitter = d.startupJitterForInterval(interval, true)
				}
			case <-d.gitPollWakeCh:
				timer.Stop()
				wokeImmediate = true
			}
			if wokeImmediate {
				break
			}
		}
		if ctx.Err() != nil {
			return
		}
		if !d.runGitPollTickGated(ctx) {
			return
		}
	}
}

// SetGitPollIntervalFn installs or replaces the dynamic git poll interval
// resolver and notifies the git poller loop so schedule changes take effect
// promptly.
func (d *Daemon) SetGitPollIntervalFn(fn func() time.Duration) {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	d.gitPollIntervalFn = fn
	d.stateMu.Unlock()
	d.notifyGitPollScheduleChanged()
}

// WakeGitPoller wakes an active git poller loop so an idle or newly pinned
// repository polls immediately and transitions to its updated cadence.
func (d *Daemon) WakeGitPoller() {
	if d == nil {
		return
	}
	if d.gitPollWakeCh != nil {
		select {
		case d.gitPollWakeCh <- struct{}{}:
		default:
		}
	}
	if hooks := d.fleetHooks.Load(); hooks != nil && hooks.onGitPollWake != nil {
		hooks.onGitPollWake()
	}
}

func (d *Daemon) notifyGitPollScheduleChanged() {
	if d == nil {
		return
	}
	if d.gitPollSchedCh != nil {
		select {
		case d.gitPollSchedCh <- struct{}{}:
		default:
		}
	}
	if hooks := d.fleetHooks.Load(); hooks != nil && hooks.onGitPollSched != nil {
		hooks.onGitPollSched()
	}
}

func (d *Daemon) effectiveGitPollInterval() time.Duration {
	if d == nil || d.cfg.GitPollInterval <= 0 {
		return 0
	}
	d.stateMu.Lock()
	fn := d.gitPollIntervalFn
	d.stateMu.Unlock()
	if fn != nil {
		if eff := fn(); eff > 0 {
			return eff
		}
	}
	return d.cfg.GitPollInterval
}

// SetGitHubPollIntervalFn installs or replaces the dynamic GitHub poll interval
// resolver and wakes the GitHub poller loop so changes take effect promptly.
func (d *Daemon) SetGitHubPollIntervalFn(fn func() time.Duration) {
	if d == nil {
		return
	}
	d.stateMu.Lock()
	d.ghPollIntervalFn = fn
	d.stateMu.Unlock()
	d.NotifyGitHubPollScheduleChanged()
}

// NotifyGitHubPollScheduleChanged wakes the GitHub poller loop so it can
// re-evaluate its effective poll interval immediately (e.g. on pin/unpin).
func (d *Daemon) NotifyGitHubPollScheduleChanged() {
	if d == nil {
		return
	}
	if d.ghPollWakeCh != nil {
		select {
		case d.ghPollWakeCh <- struct{}{}:
		default:
		}
	}
	if hooks := d.fleetHooks.Load(); hooks != nil && hooks.onGitHubPollSched != nil {
		hooks.onGitHubPollSched()
	}
}

func (d *Daemon) effectiveGitHubPollInterval() time.Duration {
	if d == nil || d.cfg.GitHubPollInterval <= 0 {
		return 0
	}
	d.stateMu.Lock()
	fn := d.ghPollIntervalFn
	d.stateMu.Unlock()
	if fn != nil {
		if eff := fn(); eff > 0 {
			return eff
		}
	}
	return d.cfg.GitHubPollInterval
}

func (d *Daemon) runGitHubPoller(ctx context.Context) {
	// Drain any pre-start schedule notification buffered by SetGitHubPollIntervalFn
	// during mount so startup jitter is preserved before the first periodic tick.
	if d.ghPollWakeCh != nil {
		select {
		case <-d.ghPollWakeCh:
		default:
		}
	}

	firstPeriodic := true
	for {
		interval := d.effectiveGitHubPollInterval()
		if interval <= 0 {
			return
		}
		waitStart := d.now()
		jitter := d.startupJitterForInterval(interval, firstPeriodic)
		firstPeriodic = false
		for {
			targetWait := interval + jitter
			remaining := targetWait - d.now().Sub(waitStart)
			if remaining <= 0 {
				break
			}
			sleepFor := remaining
			if d.cfg.GitHubPollInterval > 0 && sleepFor > d.cfg.GitHubPollInterval {
				// Re-evaluate long adaptive waits (e.g. 15m idle) at the base
				// cadence (e.g. 60s) while preserving waitStart so ordinary
				// query activity reactivates an idle repo promptly without
				// waiting the full idle timer.
				sleepFor = d.cfg.GitHubPollInterval
			}
			timer := time.NewTimer(sleepFor)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				interval = d.effectiveGitHubPollInterval()
				if interval <= 0 {
					return
				}
				if jitter > 0 {
					jitter = d.startupJitterForInterval(interval, true)
				}
			case <-d.ghPollWakeCh:
				timer.Stop()
				interval = d.effectiveGitHubPollInterval()
				if interval <= 0 {
					return
				}
				if jitter > 0 {
					jitter = d.startupJitterForInterval(interval, true)
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if !d.runGitHubPollTickGated(ctx) {
			return
		}
	}
}

func (d *Daemon) runGitHubPollTick(ctx context.Context) {
	d.syncMu.Lock()
	var stats ingest.GitHubSyncStats
	err := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
		var sErr error
		stats, sErr = d.syncGitHub(ctx, st, d.ghClient, false, ingest.GitHubSyncOptions{})
		return sErr
	})
	d.syncMu.Unlock()
	if err != nil {
		if errors.Is(err, ingest.ErrGitHubRateLimitReserve) {
			var rlErr *ingest.GitHubRateLimitError
			resetAt := d.now().Add(5 * time.Minute)
			if errors.As(err, &rlErr) && !rlErr.ResetAt.IsZero() {
				resetAt = rlErr.ResetAt
			}
			d.stateMu.Lock()
			shouldLog := d.ghRateLogUntil.IsZero() || !d.now().Before(d.ghRateLogUntil)
			if shouldLog {
				d.ghRateLogUntil = resetAt
			}
			d.stateMu.Unlock()
			if shouldLog && ctx.Err() == nil {
				d.logf("[daemon] github poll deferred (rate limit reserve): %v", err)
			}
			// Do not flip repo health to error while pausing for shared GraphQL reserve.
			return
		}
		if ctx.Err() == nil {
			d.logf("[daemon] github poll error: %v", err)
		}
		d.setGitHubSyncResult(err, false)
		return
	}
	changed := stats.IssuesFetched > 0 || stats.PRsFetched > 0 || stats.CommentsFetched > 0
	d.setGitHubSyncResult(nil, changed)
	if changed {
		d.logf("[daemon] github poll updated: issues=%d prs=%d comments=%d", stats.IssuesFetched, stats.PRsFetched, stats.CommentsFetched)
	}
}

func (d *Daemon) runStoreReopenLoop(ctx context.Context) {
	for {
		if !d.storeNeedsReopen.Load() {
			select {
			case <-ctx.Done():
				return
			case <-d.reopenWakeCh:
			}
		}
		if ctx.Err() != nil {
			return
		}
		wait := d.nextReopenLoopWait()
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-d.reopenWakeCh:
				timer.Stop()
				continue
			case <-timer.C:
			}
		} else {
			d.storeMu.RLock()
			closed := d.closed
			d.storeMu.RUnlock()
			if closed {
				return
			}
		}
		d.recoverPendingStoreReopen(ctx)
	}
}

func (d *Daemon) recoverPendingStoreReopen(ctx context.Context) {
	if d == nil || !d.storeNeedsReopen.Load() {
		return
	}
	d.syncMu.Lock()
	err := d.ensureStoreOpenLocked(ctx)
	d.syncMu.Unlock()
	if err != nil && ctx.Err() == nil {
		d.logf("[daemon] pending store reopen error: %v", err)
	}
}

func (d *Daemon) runRepoWatcher(ctx context.Context) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		d.logf("[daemon] fsnotify unavailable (%v); falling back to periodic repo polling", err)
		d.stateMu.Lock()
		d.watchDegraded = true
		d.stateMu.Unlock()
		d.runRepoFallbackPoll(ctx)
		return
	}
	defer watcher.Close()

	watchRoot := d.cfg.RepoDir
	if realRoot, err := filepath.EvalSymlinks(d.cfg.RepoDir); err == nil && realRoot != "" {
		watchRoot = realRoot
	}
	watched, degraded := addRecursiveWatches(watcher, watchRoot, d.logf)
	// Also watch .git, .git/info (exclude), and .git/refs/heads so branch switches,
	// commits, and local ignore-rule updates trigger full reconciliation.
	gitDir := filepath.Join(watchRoot, ".git")
	if info, err := os.Lstat(gitDir); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		if err := watcher.Add(gitDir); err == nil {
			watched++
		}
		gitInfoDir := filepath.Join(gitDir, "info")
		if ii, err := os.Lstat(gitInfoDir); err == nil && ii.Mode()&os.ModeSymlink == 0 && ii.IsDir() {
			if err := watcher.Add(gitInfoDir); err == nil {
				watched++
			}
		}
		refsHeads := filepath.Join(gitDir, "refs", "heads")
		if ri, err := os.Lstat(refsHeads); err == nil && ri.Mode()&os.ModeSymlink == 0 && ri.IsDir() {
			_ = filepath.WalkDir(refsHeads, func(path string, entry fs.DirEntry, walkErr error) error {
				if walkErr == nil && entry.Type()&fs.ModeSymlink == 0 && entry.IsDir() {
					if err := watcher.Add(path); err == nil {
						watched++
					}
				}
				return nil
			})
		}
	}

	d.stateMu.Lock()
	d.watching = true
	d.watchDegraded = degraded
	d.watchedDirs = watched
	d.stateMu.Unlock()
	d.logf("[daemon] watching %d directories under %s (degraded=%v)", watched, d.cfg.RepoDir, degraded)

	debounce := d.cfg.WatchDebounce
	if debounce <= 0 {
		debounce = 500 * time.Millisecond
	}

	var fallbackTicker *time.Ticker
	var fallbackCh <-chan time.Time
	if degraded {
		fallbackTicker = time.NewTicker(15 * time.Second)
		defer fallbackTicker.Stop()
		fallbackCh = fallbackTicker.C
	}

	pendingPaths := make(map[string]struct{})
	needFullSync := false
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()
	timerArmed := false
	retryAttempt := 0

	armTimerAfter := func(delay time.Duration) {
		if !timerArmed {
			timer.Reset(delay)
			timerArmed = true
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(delay)
		}
	}
	armTimer := func() {
		armTimerAfter(debounce)
	}
	nextRetryDelay := func() time.Duration {
		base := debounce
		if base < 100*time.Millisecond {
			base = 100 * time.Millisecond
		}
		shift := min(retryAttempt, 6)
		delay := base << shift
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		return delay
	}

	flush := func() {
		timerArmed = false
		if needFullSync {
			needFullSync = false
			clear(pendingPaths)
			d.syncMu.Lock()
			stats, err := d.syncRepoLocked(ctx)
			d.syncMu.Unlock()
			if err != nil {
				if ctx.Err() == nil {
					needFullSync = true
					delay := nextRetryDelay()
					retryAttempt++
					d.logf("[daemon] repo resync error: %v (retrying in %s)", err, delay)
					armTimerAfter(delay)
				}
				return
			}
			retryAttempt = 0
			changed := stats.FilesIndexed > 0 || stats.FilesDeleted > 0
			if changed {
				d.logf("[daemon] repo resync applied: indexed=%d deleted=%d chunks=%d", stats.FilesIndexed, stats.FilesDeleted, stats.ChunksWritten)
			}
			return
		}
		if len(pendingPaths) == 0 {
			return
		}
		paths := make([]string, 0, len(pendingPaths))
		for p := range pendingPaths {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		clear(pendingPaths)

		d.syncMu.Lock()
		var stats ingest.RepoSyncStats
		err := d.runStoreWriteLocked(ctx, func(st *store.Store) error {
			var sErr error
			stats, sErr = d.syncRepoPaths(ctx, st, paths, ingest.RepoSyncOptions{Logf: d.logf})
			return sErr
		})
		d.syncMu.Unlock()
		if err != nil {
			d.setRepoSyncResult(err, false)
			if ctx.Err() == nil {
				for _, p := range paths {
					pendingPaths[p] = struct{}{}
				}
				delay := nextRetryDelay()
				retryAttempt++
				d.logf("[daemon] incremental repo sync error: %v (requeued %d paths, retrying in %s)", err, len(paths), delay)
				armTimerAfter(delay)
			}
			return
		}
		retryAttempt = 0
		changed := stats.FilesIndexed > 0 || stats.FilesDeleted > 0
		d.setRepoSyncResult(nil, changed)
		if changed {
			d.logf("[daemon] live repo sync: paths=%d indexed=%d deleted=%d chunks=%d", len(paths), stats.FilesIndexed, stats.FilesDeleted, stats.ChunksWritten)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-fallbackCh:
			needFullSync = true
			flush()
		case <-timer.C:
			flush()
		case ev, ok := <-watcher.Events:
			if !ok {
				return
			}
			rel, err := filepath.Rel(watchRoot, ev.Name)
			if err != nil {
				continue
			}
			rel = filepath.ToSlash(rel)
			if rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			if rel == ".git/info" && ev.Op&fsnotify.Create != 0 {
				if info, statErr := os.Lstat(ev.Name); statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
					if err := watcher.Add(ev.Name); err == nil {
						d.stateMu.Lock()
						d.watchedDirs++
						d.stateMu.Unlock()
					}
					needFullSync = true
					armTimer()
				}
				continue
			}
			if rel == ".git/HEAD" || rel == ".git/index" || rel == ".git/info/exclude" || strings.HasPrefix(rel, ".git/refs/heads") {
				needFullSync = true
				armTimer()
				continue
			}
			if strings.HasPrefix(rel, ".git/") || rel == ".git" {
				continue
			}
			if shouldSkipWatchPath(rel) {
				continue
			}
			if isRepoIgnoreFile(rel) && ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
				needFullSync = true
				armTimer()
				continue
			}
			if ev.Op&fsnotify.Create != 0 {
				if info, statErr := os.Lstat(ev.Name); statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
					added, deg := addRecursiveWatches(watcher, ev.Name, d.logf)
					d.stateMu.Lock()
					d.watchedDirs += added
					if deg {
						d.watchDegraded = true
					}
					d.stateMu.Unlock()
					if deg && fallbackTicker == nil {
						fallbackTicker = time.NewTicker(15 * time.Second)
						defer fallbackTicker.Stop()
						fallbackCh = fallbackTicker.C
					}
					needFullSync = true
					armTimer()
					continue
				}
			}
			if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
				pendingPaths[rel] = struct{}{}
				armTimer()
			}
		case wErr, ok := <-watcher.Errors:
			if !ok {
				return
			}
			if ctx.Err() == nil {
				d.logf("[daemon] fsnotify error: %v (scheduling full resync)", wErr)
				needFullSync = true
				armTimer()
			}
		}
	}
}

func (d *Daemon) runRepoFallbackPoll(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.syncMu.Lock()
			_, _ = d.syncRepoLocked(ctx)
			d.syncMu.Unlock()
		}
	}
}

func shouldSkipWatchDirName(name string) bool {
	switch name {
	case ".git", "node_modules", ".venv", "venv", "__pycache__", ".pytest_cache",
		".mypy_cache", ".ruff_cache", ".next", ".turbo", ".lake":
		return true
	}
	return false
}

func shouldSkipWatchPath(rel string) bool {
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if shouldSkipWatchDirName(p) {
			return true
		}
	}
	return false
}

func isRepoIgnoreFile(rel string) bool {
	return rel == ".gitignore" || strings.HasSuffix(rel, "/.gitignore") || rel == ".git/info/exclude"
}

func addRecursiveWatches(w *fsnotify.Watcher, root string, logf func(string, ...any)) (int, bool) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return 0, false
	}
	info, err := os.Stat(realRoot)
	if err != nil || !info.IsDir() {
		return 0, false
	}
	root = realRoot
	added := 0
	degraded := false
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		if path != root && shouldSkipWatchDirName(d.Name()) {
			return filepath.SkipDir
		}
		if addErr := w.Add(path); addErr != nil {
			if !degraded {
				logf("[daemon] watch limit/error at %s (%v); enabling fallback polling", path, addErr)
			}
			degraded = true
			return nil
		}
		added++
		return nil
	})
	return added, degraded
}

// Serve starts the Unix socket listener (if cfg.SocketPath != "") and optional
// TCP HTTP listener (if cfg.HTTPAddr != "") using mcpHandler at /mcp.
// Blocks until ctx is canceled, then gracefully shuts down listeners.
func (d *Daemon) Serve(ctx context.Context, mcpHandler http.Handler) error {
	return d.ServeWithReady(ctx, mcpHandler, nil)
}

// ServeWithReady binds listeners first, invokes onReady (if non-nil) once every
// listener is accepting connections, then blocks until ctx is canceled.
func (d *Daemon) ServeWithReady(ctx context.Context, mcpHandler http.Handler, onReady func()) error {
	if pg, ok := mcpHandler.(interface {
		StartPRGatePoller(context.Context, coord.PRGateConfig) func()
	}); ok {
		prGateCtx, cancelPRGate := context.WithCancel(ctx)
		waitPRGate := pg.StartPRGatePoller(prGateCtx, coord.PRGateConfig{
			Logf: log.Printf,
		})
		defer func() {
			cancelPRGate()
			waitPRGate()
		}()
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = jsoncodec.NewEncoder(w).Encode(map[string]any{
			"ok":          true,
			"repo_dir":    d.cfg.RepoDir,
			"github_repo": d.cfg.GitHubRepo,
			"head_sha":    ingest.GitHeadSHA(d.cfg.RepoDir),
		})
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = jsoncodec.NewEncoder(w).Encode(d.Status())
	})
	mux.HandleFunc("/cli/query", d.handleCLIQuery)
	mux.HandleFunc("/cli/graph", d.handleCLIGraph)
	if d.enablePprof {
		registerLoopbackPprofHandlers(mux)
		d.logf("[daemon] loopback-only pprof enabled at /debug/pprof/ (non-loopback and proxied requests rejected with 403)")
	}
	if d.cfg.EnableESCompat {
		esHandler := escompat.NewHandler(escompat.Options{
			Config:        d.cfg,
			StoreFn:       d.Store,
			EngineFn:      d.Engine,
			WriteFn:       d.RunESBulkWrite,
			ServeRootStub: true,
		})
		mux.Handle("/", esHandler)
	}

	var servers []*http.Server
	var listeners []net.Listener
	errCh := make(chan error, 2)

	if d.cfg.SocketPath != "" {
		if err := prepareUnixSocket(d.cfg.SocketPath); err != nil {
			return err
		}
		ln, err := net.Listen("unix", d.cfg.SocketPath)
		if err != nil {
			return fmt.Errorf("listen unix %q: %w", d.cfg.SocketPath, err)
		}
		if chmodErr := os.Chmod(d.cfg.SocketPath, 0o600); chmodErr != nil {
			_ = ln.Close()
			_ = os.Remove(d.cfg.SocketPath)
			return fmt.Errorf("chmod unix socket %q: %w", d.cfg.SocketPath, chmodErr)
		}
		listeners = append(listeners, ln)
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		d.logf("[daemon] listening on unix://%s", d.cfg.SocketPath)
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("unix serve: %w", err)
			}
		}()
	}

	if d.cfg.HTTPAddr != "" {
		ln, err := net.Listen("tcp", d.cfg.HTTPAddr)
		if err != nil {
			for _, l := range listeners {
				_ = l.Close()
			}
			return fmt.Errorf("listen tcp %q: %w", d.cfg.HTTPAddr, err)
		}
		listeners = append(listeners, ln)
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		d.logf("[daemon] listening on http://%s/mcp (health: /health, status: /status)", ln.Addr().String())
		go func() {
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("http serve: %w", err)
			}
		}()
	}

	if len(servers) == 0 {
		return errors.New("daemon: neither socket_path nor http_addr is configured")
	}
	DetachAutoStartStartupLog()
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
	if d.cfg.SocketPath != "" {
		_ = os.Remove(d.cfg.SocketPath)
	}
	return serveErr
}

// StartInitialSync runs asynchronous startup synchronization (initial full sync
// + maintain if never indexed yet, or quick incremental catch-up), retrying any
// transient repository/maintenance failures with bounded exponential backoff,
// and returns a wait function that MUST be awaited before closing the store.
func (d *Daemon) StartInitialSync(ctx context.Context) func() {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = d.runInitialSync(ctx)
	}()
	return wg.Wait
}

func (d *Daemon) runInitialSync(ctx context.Context) <-chan struct{} {
	return d.runInitialSyncWithSlot(ctx, nil, nil)
}

func (d *Daemon) runInitialSyncWithSlot(
	ctx context.Context,
	acquireSlot func(context.Context) bool,
	releaseSlot func(),
) (warmupDone <-chan struct{}) {
	closedCh := make(chan struct{})
	close(closedCh)
	warmupDone = closedCh
	if d == nil || (ctx != nil && ctx.Err() != nil) {
		return warmupDone
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var hasRepo bool
	var needMaintain bool
	if st := d.Store(); st != nil {
		_, hasRepo, _ = st.GetSyncState("repo")
		needMaintain = !hasRepo || st.NeedsEmbeddingResync()
	} else {
		needMaintain = true
	}
	d.syncMu.Lock()
	hasGHClient := d.ghClient != nil
	d.syncMu.Unlock()
	needRepo := true
	needGitHub := d.githubSyncAllowed() && hasGHClient

	d.stateMu.Lock()
	d.initialSyncing = true
	d.stateMu.Unlock()
	defer func() {
		d.stateMu.Lock()
		d.initialSyncing = false
		d.stateMu.Unlock()
		warmupDone = d.startVectorWarmup(ctx)
	}()
	if !hasRepo {
		d.logf("[daemon] initial repository sync starting in background...")
	}

	baseDelay := d.cfg.WatchDebounce
	if baseDelay < 100*time.Millisecond {
		baseDelay = 100 * time.Millisecond
	}
	retryAttempt := 0
	for ctx.Err() == nil && (needRepo || needGitHub || needMaintain) {
		if acquireSlot != nil && !acquireSlot(ctx) {
			return warmupDone
		}
		// Only run maintenance on the same pass if repo/github aren't failing first.
		// Local startup indexing is intentionally decoupled from remote git polling
		// (runGitPoller handles asynchronous remote catch-up) so offline/slow remotes
		// never stall initial local searchability or trigger duplicate fetches.
		runMaintNow := needMaintain && !needRepo && !needGitHub
		res, err := d.triggerSync(ctx, needRepo, needGitHub, runMaintNow, false)
		if needRepo && res.Repo != nil {
			needRepo = false
		}
		if needGitHub && res.GitHub != nil {
			needGitHub = false
		} else if needGitHub && d.cfg.GitHubPollInterval > 0 {
			// Periodic GitHub poller handles subsequent GitHub retries when enabled.
			needGitHub = false
		}
		if runMaintNow && res.Maintain != nil {
			needMaintain = false
		}
		if err == nil {
			if needMaintain && !needRepo && !needGitHub {
				// Repo/GitHub just finished cleanly; run initial maintain immediately.
				continue
			}
			return warmupDone
		}
		if ctx.Err() != nil {
			return warmupDone
		}
		if !needRepo && !needGitHub && !needMaintain {
			d.logf("[daemon] startup sync finished with warnings: %v", err)
			return warmupDone
		}
		shift := min(retryAttempt, 6)
		delay := baseDelay << shift
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
		retryAttempt++
		d.logf("[daemon] startup sync error: %v (retrying in %s)", err, delay)
		if releaseSlot != nil {
			releaseSlot()
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return warmupDone
		case <-timer.C:
		}
	}
	return warmupDone
}

func prepareUnixSocket(sockPath string) error {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}
	info, err := os.Lstat(sockPath)
	if err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to remove non-socket path %q (mode %s)", sockPath, info.Mode())
		}
		// Probe if an active daemon is already listening on this socket.
		conn, dialErr := net.DialTimeout("unix", sockPath, 1*time.Second)
		if dialErr == nil {
			_ = conn.Close()
			return fmt.Errorf("daemon already listening on %s", sockPath)
		}
		if rmErr := os.Remove(sockPath); rmErr != nil {
			return fmt.Errorf("remove stale socket %s: %w", sockPath, rmErr)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat socket %q: %w", sockPath, err)
	}
	return nil
}
