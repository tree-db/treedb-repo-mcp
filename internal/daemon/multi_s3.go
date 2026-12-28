package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/s3backup"
	"github.com/tree-db/treedb-repo-mcp/internal/s3mon"
)

// ErrS3BackupDisabled indicates [objstore] backups are disabled or not initialized.
var ErrS3BackupDisabled = errors.New("objstore backup is disabled")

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

func (m *MultiDaemon) initS3Backup(cfg *config.ObjStoreConfig) error {
	if m == nil || cfg == nil || !cfg.Enabled {
		return nil
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("multi-daemon: objstore config: %w", err)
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

	backend, meter, err := s3mon.NewProviderMeteredBackend(s3mon.ProviderOptions{
		Provider:        provider,
		Bucket:          bucket,
		Region:          region,
		EndpointURL:     cfg.EffectiveEndpointURL(),
		AccountID:       strings.TrimSpace(cfg.AccountID),
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		SessionToken:    sessionToken,
		UsePathStyle:    cfg.UsePathStyle,
		Prefix:          prefix,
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
	mgr.Start(bgCtx)

	m.logf("[s3backup] enabled provider=%s bucket=%s region=%s prefix=%s interval=%s keep_recent=%d",
		provider, bucket, region, prefix, interval, cfg.EffectiveKeepRecentSnapshots())
	return nil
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

	var targets []s3backup.Target
	if cfg.EffectiveIncludeControlDB() && m.control != nil && !cfg.IsRepoExcluded("control-db") {
		cs := m.control
		if dbDir := cs.DBDir(); dbDir != "" {
			targets = append(targets, s3backup.Target{
				Name:       "control-db",
				Prefix:     "control-db",
				LocalDir:   dbDir,
				Checkpoint: func(context.Context) error { return cs.Checkpoint() },
			})
		}
	}
	if cfg.EffectiveIncludeTracesDB() && m.traces != nil && !cfg.IsRepoExcluded("traces-db") {
		ts := m.traces
		if dbDir := ts.DBDir(); dbDir != "" {
			targets = append(targets, s3backup.Target{
				Name:       "traces-db",
				Prefix:     "traces-db",
				LocalDir:   dbDir,
				Checkpoint: ts.Checkpoint,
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
				Name:       mr.Name,
				Prefix:     "repos/" + sanitizeS3Prefix(mr.Name),
				LocalDir:   dbDir,
				Checkpoint: func(context.Context) error { return storeRef.Checkpoint() },
			})
		}
	}
	return targets
}

// sanitizeS3Prefix normalizes a target name into a safe relative S3 key prefix.
func sanitizeS3Prefix(raw string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	rawParts := strings.Split(norm, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		var b strings.Builder
		b.Grow(len(seg))
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
				b.WriteByte(c)
			} else {
				b.WriteByte('_')
			}
		}
		cleaned := b.String()
		if cleaned == "" || cleaned == "." || cleaned == ".." {
			continue
		}
		parts = append(parts, cleaned)
	}
	if len(parts) == 0 {
		return "repo"
	}
	return strings.Join(parts, "/")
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
// (when target is empty) or the named target. It returns 503 when disabled,
// 409 when another backup run is already active, and 200 on completion.
func (m *MultiDaemon) TriggerS3Backup(ctx context.Context, target string) (s3backup.RunSummary, int, error) {
	mgr := m.s3MgrRef()
	if mgr == nil {
		return s3backup.RunSummary{}, http.StatusServiceUnavailable, ErrS3BackupDisabled
	}
	summary, err := mgr.RunOnce(ctx, strings.TrimSpace(target))
	if err != nil {
		if errors.Is(err, s3backup.ErrRunInProgress) {
			return s3backup.RunSummary{}, http.StatusConflict, err
		}
		return summary, http.StatusInternalServerError, err
	}
	return summary, http.StatusOK, nil
}
