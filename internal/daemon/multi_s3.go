package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	treedb "treedb.dev"
	backenddb "treedb.dev/engine/db"
	"treedb.dev/objstore"
	"treedb.dev/objstore/backup"
	"treedb.dev/objstore/meter"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

// ErrS3BackupDisabled is returned by TriggerS3Backup when [objstore] backup is
// not configured or enabled.
var ErrS3BackupDisabled = errors.New("objstore backup is disabled")

// S3ConfigSummary exposes non-secret [objstore] configuration metadata for
// dashboard/status endpoints.
type S3ConfigSummary struct {
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	Provider   string `json:"provider,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	Region     string `json:"region,omitempty"`
	Prefix     string `json:"prefix,omitempty"`
}

// ObjStoreStatus wraps upstream backup.Status while preserving the legacy "s3"
// telemetry JSON field alongside upstream's "meter" field on GET /status.
type ObjStoreStatus struct {
	backup.Status
	S3 *meter.Snapshot `json:"s3,omitempty"`
}

// S3ConfigSummary returns non-secret configuration metadata for [objstore].
func (m *MultiDaemon) S3ConfigSummary() S3ConfigSummary {
	if m == nil {
		return S3ConfigSummary{}
	}
	m.regMu.Lock()
	cfg := m.regConfig.ObjStore
	m.regMu.Unlock()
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

func validateObjStoreEndpointScheme(raw string) error {
	ep := strings.TrimSpace(raw)
	if ep == "" {
		return nil
	}
	u, err := url.Parse(ep)
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore endpoint_url: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "http") {
		return nil
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("multi-daemon: objstore endpoint_url must use https:// for non-loopback host %q", u.Hostname())
}

func newS3HTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	tr.TLSHandshakeTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.ExpectContinueTimeout = 2 * time.Second
	tr.IdleConnTimeout = 90 * time.Second
	return &http.Client{
		Transport: tr,
		Timeout:   5 * time.Minute,
	}
}

// allBackupDBDirs collects every physical TreeDB directory owned by MultiDaemon
// so staging_dir can be validated against overlap at startup.
func (m *MultiDaemon) allBackupDBDirs() []string {
	var dirs []string
	if cs := m.ControlStore(); cs != nil {
		if d := cs.DBDir(); d != "" {
			dirs = append(dirs, d)
		}
	}
	if ts := m.TraceStore(); ts != nil {
		if d := ts.DBDir(); d != "" {
			dirs = append(dirs, d)
		}
	}
	if gs := m.GlobalStore(); gs != nil {
		if d := gs.DBDir(); d != "" {
			dirs = append(dirs, d)
		}
	}
	for _, r := range m.Repos() {
		if r == nil {
			continue
		}
		if st := r.ActiveStore(); st != nil {
			if d := st.DBDir(); d != "" {
				dirs = append(dirs, d)
				continue
			}
		}
		if d := r.ActiveConfig().DBDir(); d != "" {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// validateStagingDirForDBDir rejects mounting a database whose directory would
// overlap a configured objstore staging_dir.
func (m *MultiDaemon) validateStagingDirForDBDir(dbDir string) error {
	if m == nil || strings.TrimSpace(dbDir) == "" {
		return nil
	}
	m.regMu.Lock()
	cfg := m.regConfig.ObjStore
	m.regMu.Unlock()
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	stagingDir := cfg.EffectiveStagingDir()
	if stagingDir == "" {
		return nil
	}
	if err := objstore.ValidateStagingRootAgainstDirs(stagingDir, []string{dbDir}); err != nil {
		return fmt.Errorf("multi-daemon: repository db_dir %q overlaps objstore staging_dir %q: %w", dbDir, stagingDir, err)
	}
	return nil
}

func objStoreProviderOptions(cfg *config.ObjStoreConfig, accessKeyID, secretAccessKey, sessionToken string, httpClient *http.Client) meter.ProviderOptions {
	provider := cfg.EffectiveProvider()
	endpointURL := cfg.EffectiveEndpointURL()
	// Preserve legacy virtual-hosted addressing for R2 endpoints when
	// use_path_style is false (upstream NewR2Backend defaults to path-style
	// unless UseVirtualHost is explicitly requested).
	useVirtualHost := provider == config.ObjStoreProviderR2 && endpointURL != "" && !cfg.UsePathStyle
	return meter.ProviderOptions{
		Provider:        provider,
		Bucket:          strings.TrimSpace(cfg.Bucket),
		Region:          cfg.EffectiveRegion(),
		EndpointURL:     endpointURL,
		AccountID:       strings.TrimSpace(cfg.AccountID),
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		SessionToken:    sessionToken,
		UsePathStyle:    cfg.UsePathStyle,
		UseVirtualHost:  useVirtualHost,
		Prefix:          cfg.EffectivePrefix(),
		HTTPClient:      httpClient,
	}
}

func (m *MultiDaemon) initS3Backup(cfg *config.ObjStoreConfig) error {
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("multi-daemon: invalid [objstore] config: %w", err)
	}
	if err := validateObjStoreEndpointScheme(cfg.EffectiveEndpointURL()); err != nil {
		return err
	}
	stagingDir := cfg.EffectiveStagingDir()
	if stagingDir != "" {
		if err := objstore.ValidateStagingRootAgainstDirs(stagingDir, m.allBackupDBDirs()); err != nil {
			return fmt.Errorf("multi-daemon: invalid objstore staging_dir %q: %w", stagingDir, err)
		}
	}
	ak, sk, st, err := cfg.ResolveCredentials()
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore credentials: %w", err)
	}
	interval, err := cfg.EffectiveBackupInterval()
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore backup_interval: %w", err)
	}
	minAge, err := cfg.EffectiveMinObjectAge()
	if err != nil {
		return fmt.Errorf("multi-daemon: objstore min_object_age: %w", err)
	}

	provider := cfg.EffectiveProvider()
	region := cfg.EffectiveRegion()
	prefix := cfg.EffectivePrefix()
	bucket := strings.TrimSpace(cfg.Bucket)

	backend, mb, err := meter.NewProviderMeteredBackend(objStoreProviderOptions(cfg, ak, sk, st, newS3HTTPClient()))
	if err != nil {
		return fmt.Errorf("multi-daemon: init objstore backend: %w", err)
	}

	mgr, err := backup.NewManager(backup.Options{
		Backend:             backend,
		Meter:               mb,
		BasePrefix:          prefix,
		Interval:            interval,
		KeepRecentSnapshots: cfg.EffectiveKeepRecentSnapshots(),
		DisableGC:           cfg.DisableGC,
		MinObjectAge:        minAge,
		VerifyPriorObjects:  cfg.EffectiveVerifyPriorObjects(),
		MaxTargetsPerRun:    cfg.EffectiveMaxTargetsPerRun(),
		UploadConcurrency:   cfg.EffectiveUploadConcurrency(),
		StagingRoot:         stagingDir,
		StagingMaxBytes:     cfg.EffectiveStagingMaxBytes(),
		TargetsFn:           m.s3Targets,
		Logf:                m.logf,
	})
	if err != nil {
		return fmt.Errorf("multi-daemon: backup manager: %w", err)
	}

	m.s3Mu.Lock()
	m.s3Mgr = mgr
	m.s3Mu.Unlock()

	m.logf("[s3backup] enabled provider=%s bucket=%s region=%s prefix=%s interval=%s keep_recent=%d",
		provider, bucket, region, prefix, interval, cfg.EffectiveKeepRecentSnapshots())
	return nil
}

func (m *MultiDaemon) s3MgrRef() *backup.Manager {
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
	m.s3Mu.RLock()
	mgr := m.s3Mgr
	m.s3Mu.RUnlock()
	if mgr != nil {
		mgr.Stop()
	}
}

// stageLiveDBAdapter bridges MultiDaemon's collection-wrapped TreeDB stores
// (ControlStore, TraceStore, Store) to upstream objstore.StageLiveDB and
// objstore.ContextCheckpointDB so staging flushes collection buffers before
// checkpointing and verifies open-time directory identity fail-closed.
type stageLiveDBAdapter struct {
	dir        string
	dirInfo    func() os.FileInfo
	checkpoint func(ctx context.Context) error
}

var (
	_ objstore.StageLiveDB         = stageLiveDBAdapter{}
	_ objstore.ContextCheckpointDB = stageLiveDBAdapter{}
)

func (a stageLiveDBAdapter) Dir() string { return a.dir }

func (a stageLiveDBAdapter) DirInfo() os.FileInfo {
	if a.dirInfo == nil {
		return nil
	}
	return a.dirInfo()
}

func (a stageLiveDBAdapter) Checkpoint() error {
	return a.checkpoint(context.Background())
}

func (a stageLiveDBAdapter) CheckpointContext(ctx context.Context) error {
	return a.checkpoint(ctx)
}

// verifyEncryptedStagedSnapshot verifies a private rebound snapshot directory
// for an encrypted live TreeDB store (such as traces-db with EncryptionKeyRing)
// using backenddb.PrepareSnapshot with VerifyOnly + EncryptionKeyRing, ensuring
// no temporary LOCK file is left behind in stageDir.
func verifyEncryptedStagedSnapshot(ctx context.Context, stageDir string, keyRing treedb.EncryptionKeyRing) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stageRoot, err := os.OpenRoot(stageDir)
	if err != nil {
		return fmt.Errorf("open staged snapshot root: %w", err)
	}
	defer func() { _ = stageRoot.Close() }()

	lockFile, err := stageRoot.OpenFile("LOCK", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary verification lock: %w", err)
	}
	_ = lockFile.Close()

	_, verifyErr := backenddb.PrepareSnapshot(ctx, stageDir, backenddb.SnapshotPolicy{
		VerifyOnly:        true,
		ReadOnlySource:    true,
		EncryptionKeyRing: keyRing,
	})
	rmErr := stageRoot.Remove("LOCK")
	if verifyErr != nil {
		return verifyErr
	}
	if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("remove temporary verification lock: %w", rmErr)
	}
	return nil
}

// s3Targets builds the live backup target inventory dynamically on every run.
func (m *MultiDaemon) s3Targets() []backup.Target {
	if m == nil {
		return nil
	}
	m.regMu.Lock()
	cfg := m.regConfig.ObjStore
	m.regMu.Unlock()
	if cfg == nil || !cfg.Enabled {
		return nil
	}

	var targets []backup.Target
	if cfg.EffectiveIncludeControlDB() && !cfg.IsRepoExcluded("control-db") {
		if cs := m.ControlStore(); cs != nil {
			if dbDir := cs.DBDir(); dbDir != "" {
				targets = append(targets, backup.Target{
					Name:     "control-db",
					Prefix:   "control-db",
					LocalDir: dbDir,
					LiveDB: stageLiveDBAdapter{
						dir:        dbDir,
						dirInfo:    cs.DirInfo,
						checkpoint: func(context.Context) error { return cs.Checkpoint() },
					},
				})
			}
		}
	}
	if cfg.EffectiveIncludeTracesDB() && !cfg.IsRepoExcluded("traces-db") {
		if ts := m.TraceStore(); ts != nil {
			if dbDir := ts.DBDir(); dbDir != "" {
				target := backup.Target{
					Name:     "traces-db",
					Prefix:   "traces-db",
					LocalDir: dbDir,
					LiveDB: stageLiveDBAdapter{
						dir:        dbDir,
						dirInfo:    ts.DirInfo,
						checkpoint: ts.Checkpoint,
					},
				}
				if kr := ts.Options().EncryptionKeyRing; kr != nil {
					target.VerifySnapshot = func(ctx context.Context, stagedDir string) error {
						return verifyEncryptedStagedSnapshot(ctx, stagedDir, kr)
					}
				}
				targets = append(targets, target)
			}
		}
	}
	if cfg.EffectiveIncludeRepos() {
		for _, r := range m.Repos() {
			if r == nil {
				continue
			}
			if cfg.IsRepoExcluded(r.Name) {
				continue
			}
			st := r.ActiveStore()
			if st == nil {
				continue
			}
			dbDir := st.DBDir()
			if dbDir == "" {
				continue
			}
			storeRef := st
			targets = append(targets, backup.Target{
				Name:     "repo:" + r.Name,
				Prefix:   "repos/" + sanitizeS3Prefix(r.Name),
				LocalDir: dbDir,
				LiveDB: stageLiveDBAdapter{
					dir:        dbDir,
					dirInfo:    storeRef.DirInfo,
					checkpoint: func(context.Context) error { return storeRef.Checkpoint() },
				},
			})
		}
	}
	return targets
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

// S3Status returns the current object storage backup scheduler and metering
// snapshot. When objstore backup is disabled, Enabled is false.
func (m *MultiDaemon) S3Status() backup.Status {
	mgr := m.s3MgrRef()
	if mgr == nil {
		return backup.Status{
			Enabled: false,
			Targets: []backup.TargetStatus{},
		}
	}
	return mgr.Status()
}

// TriggerS3Backup executes a manual incremental backup cycle across all targets
// (or a single named target) and returns the summary alongside an HTTP status
// code suitable for API handlers (200, 404, 409, 500, or 503).
func (m *MultiDaemon) TriggerS3Backup(ctx context.Context, target string) (backup.RunSummary, int, error) {
	mgr := m.s3MgrRef()
	if mgr == nil {
		return backup.RunSummary{}, http.StatusServiceUnavailable, ErrS3BackupDisabled
	}
	sum, err := mgr.RunOnce(ctx, target)
	if err != nil {
		switch {
		case errors.Is(err, backup.ErrRunInProgress):
			return backup.RunSummary{}, http.StatusConflict, err
		case errors.Is(err, backup.ErrManagerStopped):
			return backup.RunSummary{}, http.StatusServiceUnavailable, err
		case errors.Is(err, backup.ErrTargetNotFound):
			return backup.RunSummary{}, http.StatusNotFound, err
		default:
			return sum, http.StatusInternalServerError, err
		}
	}
	return sum, http.StatusOK, nil
}
