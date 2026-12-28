package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/s3backup"
	"github.com/tree-db/treedb-repo-mcp/internal/s3mon"
)

// ErrS3BackupDisabled indicates [objstore] backups are disabled or not initialized.
var ErrS3BackupDisabled = errors.New("objstore backup is disabled")

// ErrStagingBudgetExceeded indicates snapshot staging exceeded objstore.staging_max_bytes.
var ErrStagingBudgetExceeded = errors.New("snapshot staging exceeded max bytes budget")

const (
	maxLiveSnapshotStageAttempts = 5
	snapshotStageDirPrefix       = "treedb-s3-snap-"
	snapshotStageLockFileName    = "LOCK"
)

// S3ConfigSummary exposes non-secret [objstore] configuration metadata for HTTP status APIs.
// Raw credentials and secret environment variable values are never included.
type S3ConfigSummary struct {
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	Provider   string `json:"provider,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	Region     string `json:"region,omitempty"`
	Prefix     string `json:"prefix,omitempty"`
}

func validateObjStoreEndpointScheme(rawEndpoint string) error {
	endpoint := strings.TrimSpace(rawEndpoint)
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("objstore.endpoint_url: invalid URL %q: %w", rawEndpoint, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := strings.TrimSpace(u.Hostname())
		if strings.EqualFold(host, "localhost") {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf("objstore.endpoint_url: non-loopback http:// endpoint %q is not allowed; use https://", rawEndpoint)
	default:
		return fmt.Errorf("objstore.endpoint_url: unsupported scheme %q (want https://)", u.Scheme)
	}
}

func newS3HTTPClient() *http.Client {
	var transport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		transport = base.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 60 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{
		Timeout:   10 * time.Minute,
		Transport: transport,
	}
}

func (m *MultiDaemon) initS3Backup(cfg *config.ObjStoreConfig) error {
	if m == nil || cfg == nil || !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("multi-daemon: objstore config: %w", err)
	}
	endpointURL := cfg.EffectiveEndpointURL()
	if err := validateObjStoreEndpointScheme(endpointURL); err != nil {
		return fmt.Errorf("multi-daemon: %w", err)
	}
	accessKeyID, secretAccessKey, sessionToken, err := cfg.ResolveCredentials()
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore credentials: %w", err)
	}
	interval, err := cfg.EffectiveBackupInterval()
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore backup_interval: %w", err)
	}
	minObjectAge, err := cfg.EffectiveMinObjectAge()
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore min_object_age: %w", err)
	}

	provider := cfg.EffectiveProvider()
	bucket := strings.TrimSpace(cfg.Bucket)
	region := cfg.EffectiveRegion()
	prefix := cfg.EffectivePrefix()
	stagingDir := cfg.EffectiveStagingDir()
	if stagingDir != "" {
		if err := validateStagingRootAgainstDirs(stagingDir, m.allKnownDBDirs()); err != nil {
			return fmt.Errorf("multi-daemon: objstore staging_dir %q: %w", stagingDir, err)
		}
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			return fmt.Errorf("multi-daemon: objstore staging_dir %q: %w", stagingDir, err)
		}
		sweepStaleSnapshotStageDirs(stagingDir, m.logf)
	}

	backend, meter, err := s3mon.NewProviderMeteredBackend(s3mon.ProviderOptions{
		Provider:        provider,
		Bucket:          bucket,
		Region:          region,
		EndpointURL:     endpointURL,
		AccountID:       strings.TrimSpace(cfg.AccountID),
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		SessionToken:    sessionToken,
		UsePathStyle:    cfg.UsePathStyle,
		Prefix:          prefix,
		HTTPClient:      newS3HTTPClient(),
	})
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore backend: %w", err)
	}

	mgr, err := s3backup.NewManager(s3backup.Options{
		Backend:             backend,
		Meter:               meter,
		BasePrefix:          prefix,
		Interval:            interval,
		KeepRecentSnapshots: cfg.EffectiveKeepRecentSnapshots(),
		MinObjectAge:        minObjectAge,
		VerifyPriorObjects:  cfg.EffectiveVerifyPriorObjects(),
		MaxTargetsPerRun:    cfg.EffectiveMaxTargetsPerRun(),
		TargetsFn:           m.s3Targets,
		Logf:                m.logf,
	})
	if err != nil {
		return fmt.Errorf("multi-daemon: s3backup manager: %w", err)
	}

	m.s3Mu.Lock()
	prev := m.s3Mgr
	m.s3Mgr = mgr
	m.s3Mu.Unlock()
	if prev != nil {
		prev.Stop()
	}

	m.bgMu.Lock()
	bgCtx := m.bgCtx
	m.bgMu.Unlock()
	if bgCtx != nil && bgCtx.Err() == nil {
		m.s3Mu.RLock()
		if m.s3Mgr == mgr {
			mgr.Start(bgCtx)
		}
		m.s3Mu.RUnlock()
	}

	m.logf("[s3backup] enabled provider=%s bucket=%s region=%s prefix=%s interval=%s keep_recent=%d",
		provider, bucket, region, prefix, interval, cfg.EffectiveKeepRecentSnapshots())
	return nil
}

func (m *MultiDaemon) startS3Backup(ctx context.Context) {
	if m == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	m.s3Mu.RLock()
	mgr := m.s3Mgr
	if mgr != nil {
		mgr.Start(ctx)
	}
	m.s3Mu.RUnlock()
}

// allKnownDBDirs returns all local TreeDB physical directories currently wired
// to this MultiDaemon (including repos excluded from backup) so staging_dir
// validation rejects nesting inside any active database directory.
func (m *MultiDaemon) allKnownDBDirs() []string {
	if m == nil {
		return nil
	}
	var dirs []string
	if m.control != nil {
		if d := m.control.DBDir(); d != "" {
			dirs = append(dirs, d)
		}
	}
	if m.traces != nil {
		if d := m.traces.DBDir(); d != "" {
			dirs = append(dirs, d)
		}
	}
	for _, mr := range m.Repos() {
		if mr == nil {
			continue
		}
		if st := mr.ActiveStore(); st != nil {
			if d := st.DBDir(); d != "" {
				dirs = append(dirs, d)
			}
		}
	}
	return dirs
}

func validateStagingRootAgainstDirs(stagingRoot string, dbDirs []string) error {
	resolvedStage, err := resolvePathWithMissingTail(stagingRoot)
	if err != nil {
		return fmt.Errorf("resolve snapshot staging root %q: %w", stagingRoot, err)
	}
	for _, dbDir := range dbDirs {
		if strings.TrimSpace(dbDir) == "" {
			continue
		}
		resolvedDB, err := resolvePathWithMissingTail(dbDir)
		if err != nil {
			return fmt.Errorf("resolve database directory %q: %w", dbDir, err)
		}
		inside, relErr := isSameOrWithinDir(resolvedDB, resolvedStage)
		if relErr != nil {
			return fmt.Errorf("validate snapshot staging root %q against %q: %w", stagingRoot, dbDir, relErr)
		}
		if inside {
			return fmt.Errorf("snapshot staging_dir %q must not be equal to or inside source database directory %q", stagingRoot, resolvedDB)
		}
	}
	return nil
}

// sweepStaleSnapshotStageDirs performs a best-effort removal of orphaned
// treedb-s3-snap-* directories left inside an explicit dedicated staging root
// by a prior crashed daemon. It skips sweeping when locking is unsupported,
// when stagingDir is empty or matches os.TempDir() (or on Stat error), when
// the staging-root lock is busy, when <dir>/LOCK is missing or held by an
// active owner, or when <dir>/LOCK does not contain exact stageOwnerMarker.
func sweepStaleSnapshotStageDirs(stagingDir string, logf func(string, ...any)) {
	if !stageDirLockSupported {
		return
	}
	stagingDir = strings.TrimSpace(stagingDir)
	if stagingDir == "" {
		return
	}
	if isSameAsOSTempDir(stagingDir) {
		if logf != nil {
			logf("[s3backup] skipping staging_dir sweep because %q matches or cannot be distinguished from OS temp dir", stagingDir)
		}
		return
	}
	releaseRoot, rootAcquired, rootErr := acquireStagingRootLock(stagingDir, true)
	if rootErr != nil {
		if logf != nil {
			logf("[s3backup] staging_dir sweep root lock failed (%s): %v", stagingDir, rootErr)
		}
		return
	}
	if !rootAcquired {
		return
	}
	defer releaseRoot()

	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		if logf != nil {
			logf("[s3backup] staging_dir sweep read failed (%s): %v", stagingDir, err)
		}
		return
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, snapshotStageDirPrefix) {
			continue
		}
		// Only remove real direct subdirectories; skip regular files and symlinks.
		if !entry.Type().IsDir() {
			continue
		}
		p := filepath.Join(stagingDir, name)
		preInfo, err := entry.Info()
		if err != nil {
			continue
		}
		release, locked, lockErr := tryLockExistingStageDirForSweep(p)
		if lockErr != nil {
			if logf != nil {
				logf("[s3backup] staging_dir sweep lock skipped for %s: %v", p, lockErr)
			}
			continue
		}
		if !locked {
			// Missing LOCK, actively owned by another capture, or unmarked LOCK.
			continue
		}
		curInfo, statErr := os.Lstat(p)
		if statErr != nil || !curInfo.IsDir() || !os.SameFile(preInfo, curInfo) {
			release()
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			release()
			if logf != nil {
				logf("[s3backup] staging_dir sweep failed for %s: %v", p, err)
			}
			continue
		}
		// Release/close the LOCK fd only after RemoveAll finishes so no
		// concurrent sweeper can grab the directory mid-removal.
		release()
		removed++
	}
	if removed > 0 && logf != nil {
		logf("[s3backup] removed %d stale snapshot staging dir(s) from %s", removed, stagingDir)
	}
}

func isSameAsOSTempDir(dir string) bool {
	tmp := strings.TrimSpace(os.TempDir())
	if tmp == "" || strings.TrimSpace(dir) == "" {
		return true
	}
	dirInfo, errDir := os.Stat(dir)
	tmpInfo, errTmp := os.Stat(tmp)
	if errDir != nil || errTmp != nil {
		return true
	}
	return os.SameFile(dirInfo, tmpInfo)
}

func resolvePathWithMissingTail(p string) (string, error) {
	abs, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	var tail []string
	cur := abs
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			out := filepath.Clean(resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isSameOrWithinDir(baseDir, targetDir string) (bool, error) {
	rel, err := filepath.Rel(filepath.Clean(baseDir), filepath.Clean(targetDir))
	if err != nil {
		return false, err
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), nil
}

func (m *MultiDaemon) s3MgrRef() *s3backup.Manager {
	if m == nil {
		return nil
	}
	m.s3Mu.RLock()
	mgr := m.s3Mgr
	m.s3Mu.RUnlock()
	return mgr
}

func (m *MultiDaemon) stopS3Backup() {
	if m == nil {
		return
	}
	m.s3Mu.Lock()
	mgr := m.s3Mgr
	m.s3Mgr = nil
	m.s3Mu.Unlock()
	if mgr != nil {
		mgr.Stop()
	}
}

func (m *MultiDaemon) s3Targets() []s3backup.Target {
	if m == nil {
		return nil
	}
	cfg := m.RegistryConfigSnapshot().ObjStore
	if cfg == nil {
		return nil
	}

	stagingDir := cfg.EffectiveStagingDir()
	stagingMaxBytes := cfg.EffectiveStagingMaxBytes()

	var targets []s3backup.Target
	if cfg.EffectiveIncludeControlDB() && m.control != nil && !cfg.IsRepoExcluded("control-db") {
		cs := m.control
		if dbDir := cs.DBDir(); dbDir != "" {
			targets = append(targets, s3backup.Target{
				Name:     "control-db",
				Prefix:   "control-db",
				LocalDir: dbDir,
				StageDir: func(ctx context.Context) (string, func(), error) {
					return stageSnapshotDirWithOptions(ctx, dbDir, stagingDir, stagingMaxBytes, func(context.Context) error { return cs.Checkpoint() })
				},
			})
		}
	}
	if cfg.EffectiveIncludeTracesDB() && m.traces != nil && !cfg.IsRepoExcluded("traces-db") {
		ts := m.traces
		if dbDir := ts.DBDir(); dbDir != "" {
			targets = append(targets, s3backup.Target{
				Name:     "traces-db",
				Prefix:   "traces-db",
				LocalDir: dbDir,
				StageDir: func(ctx context.Context) (string, func(), error) {
					return stageSnapshotDirWithOptions(ctx, dbDir, stagingDir, stagingMaxBytes, ts.Checkpoint)
				},
			})
		}
	}
	if cfg.EffectiveIncludeRepos() {
		for _, mr := range m.Repos() {
			if mr == nil || cfg.IsRepoExcluded(mr.Name) {
				continue
			}
			st := mr.ActiveStore()
			if st == nil || st.ReadOnly() {
				continue
			}
			dbDir := st.DBDir()
			if dbDir == "" {
				continue
			}
			storeRef := st
			targets = append(targets, s3backup.Target{
				Name:     "repo:" + mr.Name,
				Prefix:   "repos/" + sanitizeS3Prefix(mr.Name),
				LocalDir: dbDir,
				StageDir: func(ctx context.Context) (string, func(), error) {
					return stageSnapshotDirWithOptions(ctx, dbDir, stagingDir, stagingMaxBytes, func(context.Context) error { return storeRef.Checkpoint() })
				},
			})
		}
	}
	return targets
}

// stageSnapshotDir checkpoints the store and materializes an isolated physical
// snapshot directory in the OS temp directory with no staging byte cap.
func stageSnapshotDir(ctx context.Context, dbDir string, checkpointFn func(context.Context) error) (string, func(), error) {
	return stageSnapshotDirWithOptions(ctx, dbDir, "", 0, checkpointFn)
}

// stageSnapshotDirWithOptions checkpoints the store and materializes an
// isolated physical snapshot directory (copying mutable metadata files and
// live-appendable .log segments bounded to their initial size, and hardlinking
// write-once .tca assets with copy fallback on EXDEV/EMLINK) so S3 uploads
// never read a mutating live DB directory. When stagingDir is non-empty, temp
// subdirectories are created inside it instead of OS temp. When maxBytes > 0,
// copied metadata and .log bytes (plus any .tca copy fallback) are bounded to
// maxBytes and the staging dir is cleaned up on overflow. Any PrepareSnapshot
// lock is released before returning so no store lock is ever held across S3
// network I/O.
func stageSnapshotDirWithOptions(ctx context.Context, dbDir, stagingDir string, maxBytes int64, checkpointFn func(context.Context) error) (string, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if maxBytes < 0 {
		return "", nil, fmt.Errorf("staging_max_bytes must be >= 0, got %d", maxBytes)
	}
	if checkpointFn != nil {
		if err := checkpointFn(ctx); err != nil {
			return "", nil, fmt.Errorf("checkpoint: %w", err)
		}
	}
	resolvedDir, err := filepath.EvalSymlinks(filepath.Clean(dbDir))
	if err != nil {
		return "", nil, fmt.Errorf("resolve snapshot source %q: %w", dbDir, err)
	}

	stagingRoot := strings.TrimSpace(stagingDir)
	if stagingRoot != "" {
		stagingRoot = filepath.Clean(stagingRoot)
		// Reject staging roots equal to or beneath the source DB directory
		// BEFORE creating any directory inside dbDir.
		if err := validateStagingRootAgainstDirs(stagingRoot, []string{resolvedDir}); err != nil {
			return "", nil, err
		}
		if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
			return "", nil, fmt.Errorf("create snapshot staging root %q: %w", stagingRoot, err)
		}
		resolvedStageRoot, err := filepath.EvalSymlinks(stagingRoot)
		if err != nil {
			return "", nil, fmt.Errorf("resolve snapshot staging root %q: %w", stagingRoot, err)
		}
		if inside, relErr := isSameOrWithinDir(resolvedDir, resolvedStageRoot); relErr != nil {
			return "", nil, fmt.Errorf("validate snapshot staging root %q: %w", stagingRoot, relErr)
		} else if inside {
			return "", nil, fmt.Errorf("snapshot staging_dir %q must not be equal to or inside source database directory %q", stagingRoot, resolvedDir)
		}
		stagingRoot = resolvedStageRoot
	}
	// Hold shared staging-root lock around MkdirTemp + per-stage LOCK creation
	// so sweepers (which take exclusive root lock) never observe an unowned dir.
	releaseRoot, _, rootErr := acquireStagingRootLock(stagingRoot, false)
	if rootErr != nil {
		return "", nil, fmt.Errorf("lock snapshot staging root %q: %w", stagingRoot, rootErr)
	}
	stageDir, err := os.MkdirTemp(stagingRoot, snapshotStageDirPrefix+"*")
	if err != nil {
		releaseRoot()
		return "", nil, fmt.Errorf("create snapshot stage dir: %w", err)
	}
	unlockStage, lockErr := acquireStageDirLock(stageDir)
	releaseRoot()
	if lockErr != nil {
		_ = os.RemoveAll(stageDir)
		return "", nil, fmt.Errorf("lock snapshot stage dir %q: %w", stageDir, lockErr)
	}
	var cleanupOnce sync.Once
	cleanup := func() {
		cleanupOnce.Do(func() {
			_ = os.RemoveAll(stageDir)
			unlockStage()
		})
	}

	// Fast/verified path when the source LOCK can be acquired shared (closed or
	// externally read-only stores).
	_, prepErr := backenddb.PrepareSnapshot(ctx, resolvedDir, backenddb.SnapshotPolicy{
		VerifyOnly:     true,
		ReadOnlySource: true,
		Stage: func(stageCtx context.Context, _ backenddb.SnapshotPreparation) error {
			return populateSnapshotStageOnceWithHookAndBudget(stageCtx, resolvedDir, stageDir, maxBytes, nil)
		},
	})
	if prepErr == nil {
		return stageDir, cleanup, nil
	}
	if !strings.Contains(prepErr.Error(), "lock already held") {
		cleanup()
		return "", nil, prepErr
	}

	// Live RW stores opened by this process hold LOCK_EX via flock, so retry
	// metadata-verified staging until all metadata files (including index.db)
	// and immutable inventories match before and after staging.
	var lastErr error
	for attempt := 0; attempt < maxLiveSnapshotStageAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			cleanup()
			return "", nil, err
		}
		if attempt > 0 {
			if err := clearDirContents(stageDir); err != nil {
				cleanup()
				return "", nil, err
			}
		}
		if err := populateSnapshotStageOnceWithHookAndBudget(ctx, resolvedDir, stageDir, maxBytes, nil); err == nil {
			return stageDir, cleanup, nil
		} else {
			if errors.Is(err, ErrStagingBudgetExceeded) {
				cleanup()
				return "", nil, err
			}
			lastErr = err
		}
	}
	cleanup()
	return "", nil, fmt.Errorf("stage live snapshot after %d attempts: %w", maxLiveSnapshotStageAttempts, lastErr)
}

type metaDigest struct {
	size   int64
	sha256 string
}

type stagingByteBudget struct {
	max  int64
	used int64
}

func (b *stagingByteBudget) checkRemaining(n int64, rel string) error {
	if b == nil || b.max <= 0 {
		return nil
	}
	if n > b.max-b.used {
		return fmt.Errorf("%w: limit %d bytes exceeded while copying %q", ErrStagingBudgetExceeded, b.max, rel)
	}
	return nil
}

func (b *stagingByteBudget) add(n int64, rel string) error {
	if b == nil || b.max <= 0 {
		return nil
	}
	if err := b.checkRemaining(n, rel); err != nil {
		return err
	}
	b.used += n
	return nil
}

func populateSnapshotStageOnce(ctx context.Context, srcDir, dstDir string) error {
	return populateSnapshotStageOnceWithHookAndBudget(ctx, srcDir, dstDir, 0, nil)
}

func populateSnapshotStageOnceWithHook(ctx context.Context, srcDir, dstDir string, beforeCopyMeta func()) error {
	return populateSnapshotStageOnceWithHookAndBudget(ctx, srcDir, dstDir, 0, beforeCopyMeta)
}

func populateSnapshotStageOnceWithHookAndBudget(ctx context.Context, srcDir, dstDir string, maxBytes int64, beforeCopyMeta func()) error {
	metaFiles, immutableFiles, err := walkSnapshotFiles(ctx, srcDir)
	if err != nil {
		return err
	}
	if len(metaFiles) == 0 {
		return errors.New("snapshot source has no metadata files")
	}

	var budget *stagingByteBudget
	if maxBytes > 0 {
		var estimated int64
		for _, rel := range metaFiles {
			info, err := os.Stat(filepath.Join(srcDir, filepath.FromSlash(rel)))
			if err != nil {
				return fmt.Errorf("stat metadata %q: %w", rel, err)
			}
			sz := info.Size()
			if sz > maxBytes-estimated {
				return fmt.Errorf("%w: estimated >= %d bytes exceeds limit %d bytes (at %q)", ErrStagingBudgetExceeded, estimated+sz, maxBytes, rel)
			}
			estimated += sz
		}
		for _, rel := range immutableFiles {
			if strings.HasSuffix(rel, ".tca") {
				// Write-once .tca assets are hardlinked when possible (0 copied bytes).
				continue
			}
			info, err := os.Stat(filepath.Join(srcDir, filepath.FromSlash(rel)))
			if err != nil {
				return fmt.Errorf("stat immutable %q: %w", rel, err)
			}
			sz := info.Size()
			if sz > maxBytes-estimated {
				return fmt.Errorf("%w: estimated >= %d bytes exceeds limit %d bytes (at %q)", ErrStagingBudgetExceeded, estimated+sz, maxBytes, rel)
			}
			estimated += sz
		}
		budget = &stagingByteBudget{max: maxBytes}
	}

	if beforeCopyMeta != nil {
		beforeCopyMeta()
	}
	// Copy index.db first so any concurrent root publication after this copy is
	// guaranteed to be detected by the post-link metadata re-hash below.
	sort.Slice(metaFiles, func(i, j int) bool {
		if metaFiles[i] == "index.db" {
			return true
		}
		if metaFiles[j] == "index.db" {
			return false
		}
		return metaFiles[i] < metaFiles[j]
	})

	preMeta := make(map[string]metaDigest, len(metaFiles))
	buf := make([]byte, 256<<10)
	for _, rel := range metaFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, err := copyFileWithDigest(ctx, rel, filepath.Join(srcDir, filepath.FromSlash(rel)), filepath.Join(dstDir, filepath.FromSlash(rel)), buf, budget)
		if err != nil {
			return fmt.Errorf("copy metadata %q: %w", rel, err)
		}
		preMeta[rel] = d
	}

	preImm := make(map[string]os.FileInfo, len(immutableFiles))
	for _, rel := range immutableFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		src := filepath.Join(srcDir, filepath.FromSlash(rel))
		dst := filepath.Join(dstDir, filepath.FromSlash(rel))
		info, err := stageImmutableFile(ctx, rel, src, dst, buf, budget)
		if err != nil {
			return fmt.Errorf("stage immutable %q: %w", rel, err)
		}
		preImm[rel] = info
	}

	// Re-walk BOTH metadata and immutable files and verify:
	// 1. Metadata file set and SHA-256 digests are unchanged (no root publish or rewrite).
	// 2. Immutable file set, size, mtime, and inode are unchanged (no new/deleted/replaced/grown segment).
	postMetaFiles, postImmFiles, err := walkSnapshotFiles(ctx, srcDir)
	if err != nil {
		return err
	}
	if len(postMetaFiles) != len(preMeta) {
		return errors.New("metadata file list changed during snapshot staging")
	}
	for _, rel := range postMetaFiles {
		want, ok := preMeta[rel]
		if !ok {
			return fmt.Errorf("metadata file %q appeared during snapshot staging", rel)
		}
		got, err := digestFile(ctx, filepath.Join(srcDir, filepath.FromSlash(rel)), buf)
		if err != nil {
			return fmt.Errorf("re-hash metadata %q: %w", rel, err)
		}
		if got != want {
			return fmt.Errorf("metadata file %q changed during snapshot staging", rel)
		}
	}
	if len(postImmFiles) != len(preImm) {
		return errors.New("immutable file list changed during snapshot staging")
	}
	for _, rel := range postImmFiles {
		want, ok := preImm[rel]
		if !ok {
			return fmt.Errorf("immutable file %q appeared during snapshot staging", rel)
		}
		got, err := os.Stat(filepath.Join(srcDir, filepath.FromSlash(rel)))
		if err != nil {
			return fmt.Errorf("re-stat immutable %q: %w", rel, err)
		}
		if got.Size() != want.Size() || !got.ModTime().Equal(want.ModTime()) || !os.SameFile(got, want) {
			return fmt.Errorf("immutable file %q changed during snapshot staging", rel)
		}
	}
	return nil
}

func walkSnapshotFiles(ctx context.Context, root string) (metaFiles, immutableFiles []string, err error) {
	err = filepath.WalkDir(root, func(absPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if absPath == root {
			return nil
		}
		rel, err := filepath.Rel(root, absPath)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if entry.IsDir() {
			if relSlash == "wal" || strings.HasPrefix(relSlash, "wal/") {
				return filepath.SkipDir
			}
			return nil
		}
		base := path.Base(relSlash)
		if base == "LOCK" || base == "INIT.LOCK" || strings.HasSuffix(base, ".tmp") || strings.HasSuffix(base, ".lock") {
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if isSnapshotImmutableRelPath(relSlash) {
			immutableFiles = append(immutableFiles, relSlash)
		} else {
			metaFiles = append(metaFiles, relSlash)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	sort.Strings(metaFiles)
	sort.Strings(immutableFiles)
	return metaFiles, immutableFiles, nil
}

func isSnapshotImmutableRelPath(relSlash string) bool {
	if strings.HasSuffix(relSlash, ".log") && (strings.HasPrefix(relSlash, "leaf_vlog/") || strings.HasPrefix(relSlash, "value_vlog/")) {
		return true
	}
	if strings.HasSuffix(relSlash, ".tca") && strings.HasPrefix(relSlash, "column_assets/") {
		return true
	}
	return false
}

func copyFileWithDigest(ctx context.Context, rel, src, dst string, buf []byte, budget *stagingByteBudget) (metaDigest, error) {
	in, err := os.Open(src)
	if err != nil {
		return metaDigest{}, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return metaDigest{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return metaDigest{}, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return metaDigest{}, err
	}
	h := sha256.New()
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			_ = os.Remove(dst)
			return metaDigest{}, err
		}
		n, rErr := in.Read(buf)
		if n > 0 {
			if err := budget.add(int64(n), rel); err != nil {
				_ = out.Close()
				_ = os.Remove(dst)
				return metaDigest{}, err
			}
			if _, wErr := out.Write(buf[:n]); wErr != nil {
				_ = out.Close()
				_ = os.Remove(dst)
				return metaDigest{}, wErr
			}
			_, _ = h.Write(buf[:n])
			size += int64(n)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			_ = out.Close()
			_ = os.Remove(dst)
			return metaDigest{}, rErr
		}
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return metaDigest{}, err
	}
	_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	return metaDigest{size: size, sha256: hex.EncodeToString(h.Sum(nil))}, nil
}

func digestFile(ctx context.Context, src string, buf []byte) (metaDigest, error) {
	in, err := os.Open(src)
	if err != nil {
		return metaDigest{}, err
	}
	defer in.Close()
	h := sha256.New()
	var size int64
	for {
		if err := ctx.Err(); err != nil {
			return metaDigest{}, err
		}
		n, rErr := in.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			size += int64(n)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return metaDigest{}, rErr
		}
	}
	return metaDigest{size: size, sha256: hex.EncodeToString(h.Sum(nil))}, nil
}

func stageImmutableFile(ctx context.Context, rel, src, dst string, buf []byte, budget *stagingByteBudget) (os.FileInfo, error) {
	preInfo, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return nil, err
	}
	// Only write-once .tca column assets may be hardlinked. Live .log segments
	// may still be appended to by active writers after os.Link, so always copy
	// them bounded to their initial size so subsequent appends cannot alter
	// the staged snapshot bytes.
	if strings.HasSuffix(rel, ".tca") {
		if linkErr := os.Link(src, dst); linkErr == nil {
			postInfo, err := os.Stat(src)
			if err != nil {
				_ = os.Remove(dst)
				return nil, err
			}
			if postInfo.Size() != preInfo.Size() || !postInfo.ModTime().Equal(preInfo.ModTime()) || !os.SameFile(postInfo, preInfo) {
				_ = os.Remove(dst)
				return nil, fmt.Errorf("immutable asset changed during staging (%d -> %d)", preInfo.Size(), postInfo.Size())
			}
			return preInfo, nil
		} else if !errors.Is(linkErr, syscall.EXDEV) && !errors.Is(linkErr, syscall.EMLINK) {
			return nil, linkErr
		}
	}
	if err := copyFileBounded(ctx, rel, src, dst, preInfo, buf, budget); err != nil {
		_ = os.Remove(dst)
		return nil, err
	}
	postInfo, err := os.Stat(src)
	if err != nil {
		_ = os.Remove(dst)
		return nil, err
	}
	if postInfo.Size() != preInfo.Size() || !postInfo.ModTime().Equal(preInfo.ModTime()) || !os.SameFile(postInfo, preInfo) {
		_ = os.Remove(dst)
		return nil, fmt.Errorf("immutable segment changed during copy staging (%d -> %d)", preInfo.Size(), postInfo.Size())
	}
	return preInfo, nil
}

func copyFileBounded(ctx context.Context, rel, src, dst string, preInfo os.FileInfo, buf []byte, budget *stagingByteBudget) error {
	expected := preInfo.Size()
	if err := budget.checkRemaining(expected, rel); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	lr := io.LimitReader(in, expected)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return err
		}
		n, rErr := lr.Read(buf)
		if n > 0 {
			if err := budget.add(int64(n), rel); err != nil {
				_ = out.Close()
				return err
			}
			if _, wErr := out.Write(buf[:n]); wErr != nil {
				_ = out.Close()
				return wErr
			}
			written += int64(n)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			_ = out.Close()
			return rErr
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	if written != expected {
		return fmt.Errorf("bounded copy size mismatch: got %d, want %d", written, expected)
	}
	_ = os.Chtimes(dst, preInfo.ModTime(), preInfo.ModTime())
	return nil
}

func clearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		// Preserve the stage owner LOCK file across live snapshot retries.
		if entry.Name() == snapshotStageLockFileName {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// sanitizeS3Prefix maps a target name deterministically to a collision-resistant,
// flat single-segment S3 key prefix (<slug>__<sha256[:12]>). Keeping repository
// prefixes single-segment prevents distinct repo names from colliding on
// sanitized characters (e.g. "team/a+b" vs "team/a_b") or nesting inside another
// repository's snapshots/ namespace (e.g. "repo" vs "repo/snapshots/child").
func sanitizeS3Prefix(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	hashSuffix := hex.EncodeToString(sum[:6])

	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	var b strings.Builder
	b.Grow(len(norm))
	prevSep := false
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		switch {
		case c == '/':
			if b.Len() > 0 && !prevSep {
				b.WriteString("__")
				prevSep = true
			}
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-':
			b.WriteByte(c)
			prevSep = false
		case c == '.':
			// Collapse consecutive dots so segments never resemble traversal.
			if b.Len() == 0 || norm[i-1] != '.' {
				b.WriteByte('.')
			}
			prevSep = false
		default:
			b.WriteByte('_')
			prevSep = false
		}
	}
	slug := strings.Trim(b.String(), "._")
	if slug == "" {
		slug = "repo"
	}
	return slug + "__" + hashSuffix
}

// S3ConfigSummary returns non-secret [objstore] metadata for dashboard APIs.
func (m *MultiDaemon) S3ConfigSummary() S3ConfigSummary {
	if m == nil {
		return S3ConfigSummary{}
	}
	cfg := m.RegistryConfigSnapshot().ObjStore
	if cfg == nil {
		return S3ConfigSummary{}
	}
	return S3ConfigSummary{
		Configured: true,
		Enabled:    cfg.Enabled,
		Provider:   cfg.EffectiveProvider(),
		Bucket:     strings.TrimSpace(cfg.Bucket),
		Region:     cfg.EffectiveRegion(),
		Prefix:     cfg.EffectivePrefix(),
	}
}

// S3Status returns a lock-safe snapshot of the S3 backup scheduler and meter.
func (m *MultiDaemon) S3Status() s3backup.Status {
	mgr := m.s3MgrRef()
	if mgr == nil {
		return s3backup.Status{
			Enabled: false,
			Targets: []s3backup.TargetStatus{},
		}
	}
	return mgr.Status()
}

// TriggerS3Backup executes a manual incremental backup cycle across all targets
// (when target is empty) or the named target. It returns 503 when disabled or
// stopped, 404 when a non-empty target matches nothing, 409 when another backup
// run is already active, and 200 on completion.
func (m *MultiDaemon) TriggerS3Backup(ctx context.Context, target string) (s3backup.RunSummary, int, error) {
	mgr := m.s3MgrRef()
	if mgr == nil {
		return s3backup.RunSummary{}, http.StatusServiceUnavailable, ErrS3BackupDisabled
	}
	summary, err := mgr.RunOnce(ctx, strings.TrimSpace(target))
	if err != nil {
		switch {
		case errors.Is(err, s3backup.ErrRunInProgress):
			return s3backup.RunSummary{}, http.StatusConflict, err
		case errors.Is(err, s3backup.ErrManagerStopped):
			return s3backup.RunSummary{}, http.StatusServiceUnavailable, err
		case errors.Is(err, s3backup.ErrTargetNotFound):
			return s3backup.RunSummary{}, http.StatusNotFound, err
		default:
			return summary, http.StatusInternalServerError, err
		}
	}
	return summary, http.StatusOK, nil
}
