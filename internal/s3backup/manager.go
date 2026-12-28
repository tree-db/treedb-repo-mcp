// Package s3backup implements a bounded, non-blocking incremental S3 snapshot
// backup and garbage-collection scheduler on top of treedb.dev/objstore and
// internal/s3mon.
package s3backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/s3mon"
	"treedb.dev/objstore"
)

// Default scheduler settings exported for callers constructing Options.
// NewManager preserves explicit zero values so callers can disable periodic
// ticking (Interval <= 0), disable GC (KeepRecentSnapshots == 0), or disable
// object-age grace windows (MinObjectAge == 0).
const (
	DefaultInterval            = time.Hour
	DefaultKeepRecentSnapshots = 3
	DefaultMinObjectAge        = 24 * time.Hour
)

// ErrRunInProgress is returned by RunOnce when another backup cycle is already
// executing so HTTP handlers can respond with 409 Conflict without blocking.
var ErrRunInProgress = errors.New("s3backup: backup run already in progress")

// Target describes a single local TreeDB database directory to back up.
type Target struct {
	Name       string
	Prefix     string
	LocalDir   string // exact TreeDB physical DBDir (e.g. <data_dir>/treedb or <dir>/db), NOT parent dir
	Checkpoint func(ctx context.Context) error
}

// Options configures a Manager.
type Options struct {
	// Backend is the capability-exact objstore.Backend (typically returned by
	// s3mon.WrapBackend or s3mon.NewProviderMeteredBackend). Required.
	Backend objstore.Backend

	// Meter is optional. When non-nil, Status includes Meter.Snapshot() and
	// EstimatedCost computed against TotalStoredBytes.
	Meter *s3mon.MeteredBackend

	// BasePrefix is prepended to each Target.Prefix.
	BasePrefix string

	// Interval sets the periodic backup cadence. Values <= 0 disable the
	// background ticker (manual RunOnce calls remain enabled).
	Interval time.Duration

	// KeepRecentSnapshots controls remote GC retention. 0 disables GC.
	KeepRecentSnapshots int

	// MinObjectAge skips deleting GC candidates younger than MinObjectAge.
	MinObjectAge time.Duration

	// VerifyPriorObjects forces PublishIncrementalSnapshot to Stat reused
	// objects before skipping upload.
	VerifyPriorObjects bool

	// MaxTargetsPerRun caps the number of targets processed per RunOnce call.
	// 0 processes all matching targets.
	MaxTargetsPerRun int

	// TargetsFn is evaluated on each RunOnce so dynamically mounted targets
	// are discovered without recreating Manager.
	TargetsFn func() []Target

	// Logf optionally receives informational and error log messages.
	Logf func(format string, args ...any)
}

// TargetStatus holds the latest recorded backup and GC state for one target.
type TargetStatus struct {
	Name           string    `json:"name"`
	Prefix         string    `json:"prefix"`
	LocalDir       string    `json:"local_dir"`
	LastAttemptAt  time.Time `json:"last_attempt_at,omitempty"`
	LastSuccessAt  time.Time `json:"last_success_at,omitempty"`
	LastDurationMs int64     `json:"last_duration_ms"`
	LastSnapshotID string    `json:"last_snapshot_id,omitempty"`
	// LastTotalBytes is the logical size of the latest snapshot
	// (manifest.MetaBytes + sum(RemoteSegments[].Bytes) + sum(RemoteColumnAssets[].Bytes)),
	// not the deduplicated total across retained snapshots in the bucket.
	LastTotalBytes int64  `json:"last_total_bytes"`
	LastMetaBytes  int64  `json:"last_meta_bytes"`
	LastSegments   int    `json:"last_segments"`
	LastGCDeleted  int    `json:"last_gc_deleted"`
	LastGCError    string `json:"last_gc_error,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	RunsOK         uint64 `json:"runs_ok"`
	RunsFailed     uint64 `json:"runs_failed"`
}

// RunSummary summarizes a single RunOnce execution.
type RunSummary struct {
	StartedAt     time.Time      `json:"started_at"`
	CompletedAt   time.Time      `json:"completed_at"`
	DurationMs    int64          `json:"duration_ms"`
	TargetsRun    int            `json:"targets_run"`
	TargetsOK     int            `json:"targets_ok"`
	TargetsFailed int            `json:"targets_failed"`
	GCDeleted     int            `json:"gc_deleted"`
	GCErrors      int            `json:"gc_errors"`
	Results       []TargetStatus `json:"results"`
}

// Status is a lock-safe deep-copy snapshot of Manager state and telemetry.
type Status struct {
	Enabled             bool                `json:"enabled"`
	Running             bool                `json:"running"`
	BasePrefix          string              `json:"base_prefix,omitempty"`
	IntervalSec         float64             `json:"interval_sec"`
	KeepRecentSnapshots int                 `json:"keep_recent_snapshots"`
	LastRunAt           time.Time           `json:"last_run_at,omitempty"`
	NextRunAt           time.Time           `json:"next_run_at,omitempty"`
	Targets             []TargetStatus      `json:"targets"`
	S3                  *s3mon.Snapshot     `json:"s3,omitempty"`
	EstimatedCost       *s3mon.CostEstimate `json:"estimated_cost,omitempty"`
	// TotalStoredBytes is the sum of each target's LastTotalBytes (latest
	// snapshot logical bytes per target, not deduplicated bucket total).
	TotalStoredBytes int64 `json:"total_stored_bytes"`
}

type targetState struct {
	status         TargetStatus
	prevManifest   *objstore.SnapshotManifest
	fullPrefix     string
	localDir       string
	lastAttemptSeq uint64
}

// Manager runs periodic and on-demand incremental S3 snapshot backups and GC.
type Manager struct {
	opts       Options
	basePrefix string

	runMu sync.Mutex // non-blocking TryLock serializes RunOnce cycles

	lifeMu  sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	mu           sync.Mutex
	running      bool
	lastRunAt    time.Time
	nextRunAt    time.Time
	gcSkipLogged bool
	attemptSeq   uint64
	targets      map[string]*targetState
}

// NewManager validates opts and constructs a Manager without starting any
// background goroutine.
func NewManager(opts Options) (*Manager, error) {
	if opts.Backend == nil {
		return nil, errors.New("s3backup: backend is required")
	}
	basePrefix, err := validateAndNormalizePrefix(opts.BasePrefix)
	if err != nil {
		return nil, fmt.Errorf("s3backup: invalid base prefix: %w", err)
	}
	if opts.KeepRecentSnapshots < 0 {
		return nil, fmt.Errorf("s3backup: keep_recent_snapshots must be >= 0 (got %d)", opts.KeepRecentSnapshots)
	}
	if opts.MinObjectAge < 0 {
		return nil, fmt.Errorf("s3backup: min_object_age must be >= 0 (got %s)", opts.MinObjectAge)
	}
	if opts.MaxTargetsPerRun < 0 {
		return nil, fmt.Errorf("s3backup: max_targets_per_run must be >= 0 (got %d)", opts.MaxTargetsPerRun)
	}
	return &Manager{
		opts:       opts,
		basePrefix: basePrefix,
		targets:    make(map[string]*targetState),
	}, nil
}

// Start launches the single bounded background backup goroutine. Calling Start
// multiple times while active is a no-op. If Options.Interval <= 0, no ticker
// goroutine is started. The first periodic run waits one full Interval so
// startup and /health are never blocked.
func (m *Manager) Start(ctx context.Context) {
	if m == nil || m.opts.Interval <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	m.lifeMu.Lock()
	if m.started {
		m.lifeMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.started = true
	m.cancel = cancel

	m.mu.Lock()
	m.nextRunAt = time.Now().UTC().Add(m.opts.Interval)
	m.mu.Unlock()

	m.wg.Add(1)
	go m.runLoop(runCtx)
	m.lifeMu.Unlock()
}

// Stop cancels the background scheduler context and waits for any in-flight
// backup cycle to exit cleanly.
func (m *Manager) Stop() {
	if m == nil {
		return
	}
	m.lifeMu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.lifeMu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

func (m *Manager) runLoop(ctx context.Context) {
	defer m.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			m.logf("s3backup: scheduler loop recovered from panic: %v", r)
		}
		m.mu.Lock()
		m.nextRunAt = time.Time{}
		m.mu.Unlock()

		m.lifeMu.Lock()
		m.started = false
		m.cancel = nil
		m.lifeMu.Unlock()
	}()

	ticker := time.NewTicker(m.opts.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			if _, err := m.RunOnce(ctx, ""); err != nil && !errors.Is(err, ErrRunInProgress) && ctx.Err() == nil {
				m.logf("s3backup: periodic run error: %v", err)
			}
			if ctx.Err() != nil {
				return
			}
			m.mu.Lock()
			m.nextRunAt = time.Now().UTC().Add(m.opts.Interval)
			m.mu.Unlock()
		}
	}
}

// RunOnce executes one incremental backup (and optional GC) cycle across
// selected targets. Overlapping calls return ErrRunInProgress immediately.
func (m *Manager) RunOnce(ctx context.Context, onlyTarget string) (summary RunSummary, runErr error) {
	if m == nil {
		return RunSummary{}, errors.New("s3backup: manager is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RunSummary{}, err
	}
	if !m.runMu.TryLock() {
		return RunSummary{}, ErrRunInProgress
	}
	defer m.runMu.Unlock()

	startedAt := time.Now().UTC()
	m.mu.Lock()
	m.running = true
	m.mu.Unlock()

	summary.StartedAt = startedAt
	defer func() {
		completedAt := time.Now().UTC()
		summary.CompletedAt = completedAt
		summary.DurationMs = completedAt.Sub(startedAt).Milliseconds()
		m.mu.Lock()
		m.running = false
		m.lastRunAt = completedAt
		m.mu.Unlock()
	}()

	targets := m.selectTargets(onlyTarget)
	summary.Results = make([]TargetStatus, 0, len(targets))

	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			runErr = err
			break
		}
		st, backupOK, gcDeleted, gcFailed := m.runTarget(ctx, target)
		summary.TargetsRun++
		summary.Results = append(summary.Results, st)
		if backupOK {
			summary.TargetsOK++
		} else {
			summary.TargetsFailed++
		}
		summary.GCDeleted += gcDeleted
		if gcFailed {
			summary.GCErrors++
		}
	}
	return summary, runErr
}

func (m *Manager) selectTargets(onlyTarget string) []Target {
	if m.opts.TargetsFn == nil {
		return nil
	}
	all := m.opts.TargetsFn()
	if len(all) == 0 {
		return nil
	}
	filter := strings.TrimSpace(onlyTarget)
	selected := make([]Target, 0, len(all))
	for _, t := range all {
		if filter != "" && strings.TrimSpace(t.Name) != filter {
			continue
		}
		selected = append(selected, t)
	}
	if m.opts.MaxTargetsPerRun <= 0 || len(selected) <= m.opts.MaxTargetsPerRun {
		return selected
	}

	// Prioritize least-recently-attempted targets (using a monotonic attempt
	// sequence so rotation is deterministic even on coarse clocks and handles
	// dynamic target lists or mid-run cancellations without starvation).
	type candidate struct {
		target Target
		seq    uint64
	}
	ranked := make([]candidate, len(selected))
	m.mu.Lock()
	for i, t := range selected {
		var seq uint64
		if ts, ok := m.targets[strings.TrimSpace(t.Name)]; ok {
			seq = ts.lastAttemptSeq
		}
		ranked[i] = candidate{target: t, seq: seq}
	}
	m.mu.Unlock()

	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].seq < ranked[j].seq
	})
	capped := make([]Target, m.opts.MaxTargetsPerRun)
	for i := range capped {
		capped[i] = ranked[i].target
	}
	return capped
}

func (m *Manager) runTarget(ctx context.Context, target Target) (result TargetStatus, backupOK bool, gcDeleted int, gcFailed bool) {
	started := time.Now().UTC()
	name := strings.TrimSpace(target.Name)

	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprintf("panic: %v", r)
			m.logf("s3backup: target %q recovered from %s", name, msg)
			result.Name = name
			result.LocalDir = target.LocalDir
			result.LastAttemptAt = started
			result.LastDurationMs = time.Since(started).Milliseconds()
			result.LastError = msg
			result.RunsFailed++
			backupOK = false
			gcDeleted = 0
			gcFailed = false
			if name != "" {
				m.mu.Lock()
				ts := m.ensureTargetStateLocked(name)
				ts.status = result
				m.mu.Unlock()
			}
		}
	}()

	var prevManifest *objstore.SnapshotManifest
	var prevStatus TargetStatus
	if name != "" {
		m.mu.Lock()
		m.attemptSeq++
		ts := m.ensureTargetStateLocked(name)
		ts.lastAttemptSeq = m.attemptSeq
		prevStatus = ts.status
		prevManifest = ts.prevManifest
		m.mu.Unlock()
	}

	st := prevStatus
	st.Name = name
	st.LocalDir = target.LocalDir
	st.LastAttemptAt = started
	st.LastError = ""
	st.LastGCError = ""
	st.LastGCDeleted = 0

	fail := func(err error) (TargetStatus, bool, int, bool) {
		st.LastDurationMs = time.Since(started).Milliseconds()
		st.LastError = err.Error()
		st.RunsFailed++
		m.logf("s3backup: target %q backup failed: %v", name, err)
		if name != "" {
			m.mu.Lock()
			ts := m.ensureTargetStateLocked(name)
			ts.status = st
			m.mu.Unlock()
		}
		return st, false, 0, false
	}

	if name == "" {
		return fail(errors.New("s3backup: target name is empty"))
	}
	if strings.TrimSpace(target.LocalDir) == "" {
		return fail(errors.New("s3backup: target local_dir is empty"))
	}
	normPrefix, err := validateAndNormalizePrefix(target.Prefix)
	if err != nil {
		st.Prefix = target.Prefix
		return fail(fmt.Errorf("s3backup: invalid target prefix: %w", err))
	}
	fullPrefix := joinPrefix(m.basePrefix, normPrefix)
	st.Prefix = fullPrefix

	// Reset cached prevManifest if the target moved to a different prefix or DB directory.
	m.mu.Lock()
	ts := m.ensureTargetStateLocked(name)
	if ts.fullPrefix != fullPrefix || ts.localDir != target.LocalDir {
		prevManifest = nil
		ts.prevManifest = nil
		ts.fullPrefix = fullPrefix
		ts.localDir = target.LocalDir
	}
	m.mu.Unlock()

	// Checkpoint runs strictly BEFORE PublishIncrementalSnapshot so no store
	// write lock is ever held across S3 uploads.
	if target.Checkpoint != nil {
		if err := target.Checkpoint(ctx); err != nil {
			return fail(fmt.Errorf("checkpoint: %w", err))
		}
	}

	pubOpts := objstore.PublishOptions{
		VerifyPriorObjects: m.opts.VerifyPriorObjects,
	}
	manifest, err := objstore.PublishIncrementalSnapshot(ctx, nil, target.LocalDir, m.opts.Backend, fullPrefix, prevManifest, pubOpts)
	if err != nil {
		if errors.Is(err, objstore.ErrNotFound) {
			m.mu.Lock()
			if cur, ok := m.targets[name]; ok {
				cur.prevManifest = nil
			}
			m.mu.Unlock()
		}
		return fail(fmt.Errorf("publish snapshot: %w", err))
	}

	totalBytes := snapshotLogicalBytes(manifest)
	st.LastSuccessAt = time.Now().UTC()
	st.LastSnapshotID = manifest.SnapshotID
	st.LastTotalBytes = totalBytes
	st.LastMetaBytes = manifest.MetaBytes
	st.LastSegments = len(manifest.RemoteSegments)
	st.LastError = ""
	st.RunsOK++

	m.mu.Lock()
	ts = m.ensureTargetStateLocked(name)
	ts.prevManifest = manifest
	ts.fullPrefix = fullPrefix
	ts.localDir = target.LocalDir
	ts.status = st
	m.mu.Unlock()

	if m.opts.KeepRecentSnapshots > 0 {
		if supportsGC(m.opts.Backend) {
			gcStats, gcErr := objstore.GarbageCollectRemote(ctx, m.opts.Backend, fullPrefix, objstore.GCOptions{
				KeepRecentSnapshots: m.opts.KeepRecentSnapshots,
				MinObjectAge:        m.opts.MinObjectAge,
			})
			if gcErr != nil {
				gcFailed = true
				st.LastGCError = gcErr.Error()
				m.logf("s3backup: target %q GC error (backup succeeded): %v", name, gcErr)
			} else {
				gcDeleted = gcStats.ExpiredManifestsDeleted + gcStats.UnreferencedObjectsDeleted
				st.LastGCDeleted = gcDeleted
				st.LastGCError = ""
			}
		} else {
			m.logGCSkipOnce()
		}
	}

	st.LastDurationMs = time.Since(started).Milliseconds()
	m.mu.Lock()
	ts = m.ensureTargetStateLocked(name)
	ts.status = st
	m.mu.Unlock()

	return st, true, gcDeleted, gcFailed
}

// Status returns a lock-safe deep copy of the scheduler state and telemetry.
func (m *Manager) Status() Status {
	if m == nil {
		return Status{}
	}

	m.mu.Lock()
	intervalSec := 0.0
	if m.opts.Interval > 0 {
		intervalSec = m.opts.Interval.Seconds()
	}
	targets := make([]TargetStatus, 0, len(m.targets))
	var totalStored int64
	for _, ts := range m.targets {
		targets = append(targets, ts.status)
		totalStored += ts.status.LastTotalBytes
	}
	st := Status{
		Enabled:             m.opts.Backend != nil,
		Running:             m.running,
		BasePrefix:          m.basePrefix,
		IntervalSec:         intervalSec,
		KeepRecentSnapshots: m.opts.KeepRecentSnapshots,
		LastRunAt:           m.lastRunAt,
		NextRunAt:           m.nextRunAt,
		Targets:             targets,
		TotalStoredBytes:    totalStored,
	}
	m.mu.Unlock()

	sort.Slice(st.Targets, func(i, j int) bool {
		return st.Targets[i].Name < st.Targets[j].Name
	})

	if m.opts.Meter != nil {
		snap := m.opts.Meter.Snapshot()
		cost := s3mon.EstimateCostUSD(snap, st.TotalStoredBytes)
		st.S3 = &snap
		st.EstimatedCost = &cost
	}
	return st
}

func (m *Manager) ensureTargetStateLocked(name string) *targetState {
	ts, ok := m.targets[name]
	if !ok {
		ts = &targetState{}
		m.targets[name] = ts
	}
	return ts
}

func (m *Manager) logGCSkipOnce() {
	m.mu.Lock()
	shouldLog := !m.gcSkipLogged
	if shouldLog {
		m.gcSkipLogged = true
	}
	m.mu.Unlock()
	if shouldLog {
		m.logf("s3backup: skipping remote GC because backend does not implement ListBackend, DeleteBackend, ConditionalBackend, and GetWithETagBackend")
	}
}

func (m *Manager) logf(format string, args ...any) {
	if m.opts.Logf != nil {
		m.opts.Logf(format, args...)
	}
}

func snapshotLogicalBytes(manifest *objstore.SnapshotManifest) int64 {
	if manifest == nil {
		return 0
	}
	total := manifest.MetaBytes
	for _, seg := range manifest.RemoteSegments {
		total += seg.Bytes
	}
	for _, asset := range manifest.RemoteColumnAssets {
		total += asset.Bytes
	}
	return total
}

func supportsGC(b objstore.Backend) bool {
	if b == nil {
		return false
	}
	_, okList := b.(objstore.ListBackend)
	_, okDel := b.(objstore.DeleteBackend)
	_, okCond := b.(objstore.ConditionalBackend)
	_, okGetETag := b.(objstore.GetWithETagBackend)
	return okList && okDel && okCond && okGetETag
}

func validateAndNormalizePrefix(raw string) (string, error) {
	if strings.Contains(raw, "\\") {
		return "", fmt.Errorf("prefix %q must not contain backslash", raw)
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("prefix %q must not start with '/'", raw)
	}
	if trimmed == "" {
		return "", nil
	}
	rawParts := strings.Split(trimmed, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if seg == ".." {
			return "", fmt.Errorf("prefix %q must not contain '..'", raw)
		}
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	return strings.Join(parts, "/"), nil
}

func joinPrefix(base, rel string) string {
	switch {
	case base == "":
		return rel
	case rel == "":
		return base
	default:
		return base + "/" + rel
	}
}
