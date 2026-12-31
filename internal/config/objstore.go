package config

import (
	"bytes"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"treedb.dev/objstore/backup"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	ObjStoreProviderS3     = backup.ProviderS3
	ObjStoreProviderR2     = backup.ProviderR2
	ObjStoreProviderMinIO  = backup.ProviderMinIO
	ObjStoreProviderGCS    = backup.ProviderGCS
	ObjStoreProviderCustom = backup.ProviderCustom

	DefaultObjStoreProvider            = backup.DefaultProvider
	DefaultObjStoreS3Region            = backup.DefaultS3Region
	DefaultObjStoreAutoRegion          = backup.DefaultAutoRegion
	DefaultObjStorePrefix              = "host185"
	DefaultObjStoreAccessKeyIDEnv      = backup.DefaultAccessKeyIDEnv
	DefaultObjStoreSecretAccessKeyEnv  = backup.DefaultSecretAccessKeyEnv
	DefaultObjStoreBackupInterval      = backup.DefaultBackupInterval
	DefaultObjStoreKeepRecentSnapshots = backup.DefaultKeepRecentSnapshots
	DefaultObjStoreMinObjectAge        = "24h"
)

// ObjStoreConfig configures optional S3-compatible object storage backups and
// telemetry in repos.toml ([objstore]) or repos.json ("objstore"). Generic
// backend/scheduler semantics delegate to treedb.dev/objstore/backup.Config;
// only treedb-repo-mcp target selection and default prefix policy live here.
// Only environment variable names are stored here; raw credentials are never
// written to config files or structs.
type ObjStoreConfig struct {
	Enabled             bool     `json:"enabled,omitempty"`
	Provider            string   `json:"provider,omitempty"`              // default "s3"; supported: "s3", "r2", "minio", "gcs", "custom"
	Bucket              string   `json:"bucket,omitempty"`                // required when enabled
	Region              string   `json:"region,omitempty"`                // default "us-west-2" for s3/minio/custom, "auto" for r2/gcs
	AccountID           string   `json:"account_id,omitempty"`            // used by r2 when endpoint_url is empty
	EndpointURL         string   `json:"endpoint_url,omitempty"`          // optional override (required for minio/custom)
	Prefix              string   `json:"prefix,omitempty"`                // default "host185"
	UsePathStyle        bool     `json:"use_path_style,omitempty"`        // force path-style S3 addressing
	AccessKeyIDEnv      string   `json:"access_key_id_env,omitempty"`     // default "TREEDB_S3_ACCESS_KEY_ID"
	SecretAccessKeyEnv  string   `json:"secret_access_key_env,omitempty"` // default "TREEDB_S3_SECRET_ACCESS_KEY"
	SessionTokenEnv     string   `json:"session_token_env,omitempty"`     // optional, default ""
	BackupInterval      string   `json:"backup_interval,omitempty"`       // default "1h" ("0s" disables periodic ticking)
	KeepRecentSnapshots int      `json:"keep_recent_snapshots,omitempty"` // default 3
	DisableGC           bool     `json:"disable_gc,omitempty"`            // disables remote GC when true
	MinObjectAge        string   `json:"min_object_age,omitempty"`        // default "24h" ("0s" disables grace window)
	StagingDir          string   `json:"staging_dir,omitempty"`           // optional dedicated snapshot staging directory
	StagingMaxBytes     int64    `json:"staging_max_bytes,omitempty"`     // optional per-snapshot staging byte budget (0 = unbounded)
	UploadConcurrency   int      `json:"upload_concurrency,omitempty"`    // optional upload worker count (0 = upstream default)
	IncludeTracesDB     *bool    `json:"include_traces_db,omitempty"`     // default false (opt-in after sizing traces-db)
	IncludeControlDB    *bool    `json:"include_control_db,omitempty"`    // default true
	IncludeRepos        *bool    `json:"include_repos,omitempty"`         // default true
	VerifyPriorObjects  bool     `json:"verify_prior_objects,omitempty"`  // default false
	MaxTargetsPerRun    int      `json:"max_targets_per_run,omitempty"`   // default 0 (all)
	ExcludeRepos        []string `json:"exclude_repos,omitempty"`         // exact case-insensitive match or path.Match glob patterns (must be valid glob syntax)
}

// BackupConfig projects generic object-storage settings onto upstream
// treedb.dev/objstore/backup.Config.
func (o *ObjStoreConfig) BackupConfig() backup.Config {
	if o == nil {
		return backup.Config{}
	}
	return backup.Config{
		Enabled:             o.Enabled,
		Provider:            o.Provider,
		Bucket:              o.Bucket,
		Region:              o.Region,
		AccountID:           o.AccountID,
		EndpointURL:         o.EndpointURL,
		Prefix:              o.Prefix,
		UsePathStyle:        o.UsePathStyle,
		AccessKeyIDEnv:      o.AccessKeyIDEnv,
		SecretAccessKeyEnv:  o.SecretAccessKeyEnv,
		SessionTokenEnv:     o.SessionTokenEnv,
		BackupInterval:      o.BackupInterval,
		KeepRecentSnapshots: o.KeepRecentSnapshots,
		DisableGC:           o.DisableGC,
		MinObjectAge:        o.MinObjectAge,
		VerifyPriorObjects:  o.VerifyPriorObjects,
		MaxTargetsPerRun:    o.MaxTargetsPerRun,
		StagingDir:          o.StagingDir,
		StagingMaxBytes:     o.StagingMaxBytes,
		UploadConcurrency:   o.UploadConcurrency,
	}
}

// EffectiveProvider returns the normalized provider name (default "s3").
func (o *ObjStoreConfig) EffectiveProvider() string {
	bc := o.BackupConfig()
	return bc.EffectiveProvider()
}

// EffectiveRegion returns the configured region or provider default
// ("auto" for r2/gcs, "us-west-2" otherwise).
func (o *ObjStoreConfig) EffectiveRegion() string {
	bc := o.BackupConfig()
	if r := bc.EffectiveRegion(); r != "" {
		return r
	}
	return DefaultObjStoreS3Region
}

// EffectiveEndpointURL returns EndpointURL when set, or derives the Cloudflare
// R2 endpoint from AccountID when provider is "r2".
func (o *ObjStoreConfig) EffectiveEndpointURL() string {
	bc := o.BackupConfig()
	return bc.EffectiveEndpointURL()
}

// EffectivePrefix returns the configured object key prefix or "host185".
func (o *ObjStoreConfig) EffectivePrefix() string {
	bc := o.BackupConfig()
	if p := bc.EffectivePrefix(); p != "" {
		return p
	}
	return DefaultObjStorePrefix
}

// EffectiveAccessKeyIDEnv returns the env var name holding the access key ID.
func (o *ObjStoreConfig) EffectiveAccessKeyIDEnv() string {
	bc := o.BackupConfig()
	return bc.EffectiveAccessKeyIDEnv()
}

// EffectiveSecretAccessKeyEnv returns the env var name holding the secret access key.
func (o *ObjStoreConfig) EffectiveSecretAccessKeyEnv() string {
	bc := o.BackupConfig()
	return bc.EffectiveSecretAccessKeyEnv()
}

// EffectiveSessionTokenEnv returns the optional env var name holding a session token.
func (o *ObjStoreConfig) EffectiveSessionTokenEnv() string {
	bc := o.BackupConfig()
	return bc.EffectiveSessionTokenEnv()
}

// EffectiveBackupInterval parses BackupInterval (default 1h when empty; "0s"/"0d" disables periodic ticking).
func (o *ObjStoreConfig) EffectiveBackupInterval() (time.Duration, error) {
	if o == nil || strings.TrimSpace(o.BackupInterval) == "" {
		return time.Hour, nil
	}
	return ParseExtendedDuration(o.BackupInterval)
}

// EffectiveKeepRecentSnapshots returns 0 when DisableGC is true, 3 when
// KeepRecentSnapshots <= 0, or KeepRecentSnapshots otherwise.
func (o *ObjStoreConfig) EffectiveKeepRecentSnapshots() int {
	bc := o.BackupConfig()
	return bc.EffectiveKeepRecentSnapshots()
}

// EffectiveMinObjectAge parses MinObjectAge (default 24h when empty; "0s"/"0d" disables grace window).
func (o *ObjStoreConfig) EffectiveMinObjectAge() (time.Duration, error) {
	if o == nil || strings.TrimSpace(o.MinObjectAge) == "" {
		return 24 * time.Hour, nil
	}
	return ParseExtendedDuration(o.MinObjectAge)
}

// EffectiveStagingDir returns the expanded dedicated snapshot staging directory (or "").
func (o *ObjStoreConfig) EffectiveStagingDir() string {
	bc := o.BackupConfig()
	dir := bc.EffectiveStagingDir()
	if dir == "" {
		return ""
	}
	return ExpandHomePath(dir)
}

// EffectiveStagingMaxBytes returns the per-snapshot staging byte budget (0 = unbounded).
func (o *ObjStoreConfig) EffectiveStagingMaxBytes() int64 {
	bc := o.BackupConfig()
	return bc.EffectiveStagingMaxBytes()
}

// EffectiveUploadConcurrency returns the configured upload worker count (default upstream concurrency).
func (o *ObjStoreConfig) EffectiveUploadConcurrency() int {
	bc := o.BackupConfig()
	return bc.EffectiveUploadConcurrency()
}

// EffectiveIncludeTracesDB reports whether traces-db is included in backups (default false).
func (o *ObjStoreConfig) EffectiveIncludeTracesDB() bool {
	if o == nil || o.IncludeTracesDB == nil {
		return false
	}
	return *o.IncludeTracesDB
}

// EffectiveIncludeControlDB reports whether control-db is included in backups (default true).
func (o *ObjStoreConfig) EffectiveIncludeControlDB() bool {
	if o == nil || o.IncludeControlDB == nil {
		return true
	}
	return *o.IncludeControlDB
}

// EffectiveIncludeRepos reports whether mounted repos are included in backups (default true).
func (o *ObjStoreConfig) EffectiveIncludeRepos() bool {
	if o == nil || o.IncludeRepos == nil {
		return true
	}
	return *o.IncludeRepos
}

// EffectiveVerifyPriorObjects reports whether prior uploaded objects should be verified before skipping upload.
func (o *ObjStoreConfig) EffectiveVerifyPriorObjects() bool {
	bc := o.BackupConfig()
	return bc.EffectiveVerifyPriorObjects()
}

// EffectiveMaxTargetsPerRun returns the per-run target cap (0 means all).
func (o *ObjStoreConfig) EffectiveMaxTargetsPerRun() int {
	bc := o.BackupConfig()
	return bc.EffectiveMaxTargetsPerRun()
}

// IsRepoExcluded reports whether name matches any pattern in ExcludeRepos
// (case-insensitive exact match or path.Match glob).
func (o *ObjStoreConfig) IsRepoExcluded(name string) bool {
	if o == nil || len(o.ExcludeRepos) == 0 {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return false
	}
	for _, raw := range o.ExcludeRepos {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if strings.EqualFold(target, pat) {
			return true
		}
		if matched, err := path.Match(pat, target); err == nil && matched {
			return true
		}
	}
	return false
}

// Validate checks ObjStoreConfig when Enabled is true. Nil or disabled configs
// return nil so partial/staged configurations can be loaded safely.
func (o *ObjStoreConfig) Validate() error {
	if o == nil || !o.Enabled {
		return nil
	}
	interval, err := o.EffectiveBackupInterval()
	if err != nil {
		return fmt.Errorf("objstore.backup_interval: %w", err)
	}
	minAge, err := o.EffectiveMinObjectAge()
	if err != nil {
		return fmt.Errorf("objstore.min_object_age: %w", err)
	}

	bc := o.BackupConfig()
	// Preserve treedb-repo-mcp's region fallback ("us-west-2") for minio/custom
	// and explicit "0s"/"0d" durations (which disable periodic ticking or GC grace).
	if bc.EffectiveRegion() == "" {
		bc.Region = o.EffectiveRegion()
	}
	if strings.TrimSpace(o.BackupInterval) != "" {
		if interval == 0 {
			bc.BackupInterval = ""
		} else {
			bc.BackupInterval = interval.String()
		}
	}
	if strings.TrimSpace(o.MinObjectAge) != "" {
		if minAge == 0 {
			bc.MinObjectAge = ""
		} else {
			bc.MinObjectAge = minAge.String()
		}
	}
	if err := bc.Validate(); err != nil {
		return err
	}

	for _, raw := range o.ExcludeRepos {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if err := validateExcludeRepoPattern(pat); err != nil {
			return fmt.Errorf("objstore.exclude_repos: invalid glob pattern %q: %w", raw, err)
		}
	}
	return nil
}

// validateExcludeRepoPattern validates path.Match glob syntax across the entire
// pattern (not just the prefix reached before a mismatch on a sample string).
func validateExcludeRepoPattern(pat string) error {
	for i := 0; i < len(pat); {
		switch pat[i] {
		case '\\':
			i++
			if i >= len(pat) {
				return path.ErrBadPattern
			}
			_, sz := utf8.DecodeRuneInString(pat[i:])
			i += sz
		case '[':
			i++
			if i < len(pat) && pat[i] == '^' {
				i++
			}
			if i >= len(pat) {
				return path.ErrBadPattern
			}
			nrange := 0
			closed := false
			for i < len(pat) {
				if pat[i] == ']' && nrange > 0 {
					i++
					closed = true
					break
				}
				lo, next, err := decodeGlobClassChar(pat, i)
				if err != nil {
					return err
				}
				i = next
				if i < len(pat) && pat[i] == '-' {
					i++
					if i >= len(pat) {
						return path.ErrBadPattern
					}
					hi, nextHi, err := decodeGlobClassChar(pat, i)
					if err != nil {
						return err
					}
					if lo > hi {
						return path.ErrBadPattern
					}
					i = nextHi
				}
				nrange++
			}
			if !closed || nrange == 0 {
				return path.ErrBadPattern
			}
		default:
			_, sz := utf8.DecodeRuneInString(pat[i:])
			i += sz
		}
	}
	if _, err := path.Match(pat, ""); err != nil {
		return err
	}
	return nil
}

func decodeGlobClassChar(pat string, i int) (rune, int, error) {
	if i >= len(pat) {
		return 0, i, path.ErrBadPattern
	}
	switch pat[i] {
	case '-', ']':
		return 0, i, path.ErrBadPattern
	case '\\':
		i++
		if i >= len(pat) {
			return 0, i, path.ErrBadPattern
		}
		r, sz := utf8.DecodeRuneInString(pat[i:])
		if r == utf8.RuneError && sz == 1 {
			return 0, i, path.ErrBadPattern
		}
		return r, i + sz, nil
	default:
		r, sz := utf8.DecodeRuneInString(pat[i:])
		if r == utf8.RuneError && sz == 1 {
			return 0, i, path.ErrBadPattern
		}
		return r, i + sz, nil
	}
}

// ResolveCredentials reads object storage credentials strictly from environment
// variables named by this config via upstream backup.Config.ResolveCredentials.
func (o *ObjStoreConfig) ResolveCredentials() (accessKeyID, secretAccessKey, sessionToken string, err error) {
	bc := o.BackupConfig()
	return bc.ResolveCredentials()
}

func decodeObjStoreConfigJSON(data []byte) (*ObjStoreConfig, error) {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var o ObjStoreConfig
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "enabled":
			o.Enabled, fErr = jsoncodec.Bool(val, dt)
		case "provider":
			o.Provider, fErr = jsoncodec.String(val, dt, &scratch)
		case "bucket":
			o.Bucket, fErr = jsoncodec.String(val, dt, &scratch)
		case "region":
			o.Region, fErr = jsoncodec.String(val, dt, &scratch)
		case "account_id":
			o.AccountID, fErr = jsoncodec.String(val, dt, &scratch)
		case "endpoint_url":
			o.EndpointURL, fErr = jsoncodec.String(val, dt, &scratch)
		case "prefix":
			o.Prefix, fErr = jsoncodec.String(val, dt, &scratch)
		case "use_path_style":
			o.UsePathStyle, fErr = jsoncodec.Bool(val, dt)
		case "access_key_id_env":
			o.AccessKeyIDEnv, fErr = jsoncodec.String(val, dt, &scratch)
		case "secret_access_key_env":
			o.SecretAccessKeyEnv, fErr = jsoncodec.String(val, dt, &scratch)
		case "session_token_env":
			o.SessionTokenEnv, fErr = jsoncodec.String(val, dt, &scratch)
		case "backup_interval":
			o.BackupInterval, fErr = jsoncodec.String(val, dt, &scratch)
		case "keep_recent_snapshots":
			o.KeepRecentSnapshots, fErr = jsoncodec.Int(val, dt)
		case "disable_gc":
			o.DisableGC, fErr = jsoncodec.Bool(val, dt)
		case "min_object_age":
			o.MinObjectAge, fErr = jsoncodec.String(val, dt, &scratch)
		case "staging_dir":
			o.StagingDir, fErr = jsoncodec.String(val, dt, &scratch)
		case "staging_max_bytes":
			o.StagingMaxBytes, fErr = jsoncodec.Int64(val, dt)
		case "upload_concurrency":
			o.UploadConcurrency, fErr = jsoncodec.Int(val, dt)
		case "include_traces_db":
			o.IncludeTracesDB, fErr = jsoncodec.BoolPtr(val, dt)
		case "include_control_db":
			o.IncludeControlDB, fErr = jsoncodec.BoolPtr(val, dt)
		case "include_repos":
			o.IncludeRepos, fErr = jsoncodec.BoolPtr(val, dt)
		case "verify_prior_objects":
			o.VerifyPriorObjects, fErr = jsoncodec.Bool(val, dt)
		case "max_targets_per_run":
			o.MaxTargetsPerRun, fErr = jsoncodec.Int(val, dt)
		case "exclude_repos":
			o.ExcludeRepos, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		default:
			fErr = fmt.Errorf("unknown objstore key %q", string(key))
		}
		return fErr
	})
	if err != nil {
		return nil, err
	}
	return &o, nil
}

func setObjStoreTOMLKey(o *ObjStoreConfig, key, valRaw string) error {
	switch key {
	case "enabled":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.enabled: %w", err)
		}
		o.Enabled = v
	case "provider":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.provider: %w", err)
		}
		o.Provider = v
	case "bucket":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.bucket: %w", err)
		}
		o.Bucket = v
	case "region":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.region: %w", err)
		}
		o.Region = v
	case "account_id":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.account_id: %w", err)
		}
		o.AccountID = v
	case "endpoint_url":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.endpoint_url: %w", err)
		}
		o.EndpointURL = v
	case "prefix":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.prefix: %w", err)
		}
		o.Prefix = v
	case "use_path_style":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.use_path_style: %w", err)
		}
		o.UsePathStyle = v
	case "access_key_id_env":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.access_key_id_env: %w", err)
		}
		o.AccessKeyIDEnv = v
	case "secret_access_key_env":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.secret_access_key_env: %w", err)
		}
		o.SecretAccessKeyEnv = v
	case "session_token_env":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.session_token_env: %w", err)
		}
		o.SessionTokenEnv = v
	case "backup_interval":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.backup_interval: %w", err)
		}
		o.BackupInterval = v
	case "keep_recent_snapshots":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.keep_recent_snapshots: %w", err)
		}
		o.KeepRecentSnapshots = int(v)
	case "disable_gc":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.disable_gc: %w", err)
		}
		o.DisableGC = v
	case "min_object_age":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.min_object_age: %w", err)
		}
		o.MinObjectAge = v
	case "staging_dir":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.staging_dir: %w", err)
		}
		o.StagingDir = v
	case "staging_max_bytes":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.staging_max_bytes: %w", err)
		}
		o.StagingMaxBytes = v
	case "upload_concurrency":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.upload_concurrency: %w", err)
		}
		o.UploadConcurrency = int(v)
	case "include_traces_db":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.include_traces_db: %w", err)
		}
		o.IncludeTracesDB = &v
	case "include_control_db":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.include_control_db: %w", err)
		}
		o.IncludeControlDB = &v
	case "include_repos":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.include_repos: %w", err)
		}
		o.IncludeRepos = &v
	case "verify_prior_objects":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.verify_prior_objects: %w", err)
		}
		o.VerifyPriorObjects = v
	case "max_targets_per_run":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.max_targets_per_run: %w", err)
		}
		o.MaxTargetsPerRun = int(v)
	case "exclude_repos":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.exclude_repos: %w", err)
		}
		o.ExcludeRepos = v
	default:
		return fmt.Errorf("unknown objstore key %q", key)
	}
	return nil
}

func writeObjStoreTOML(b *strings.Builder, o ObjStoreConfig) {
	if o.Enabled {
		fmt.Fprintf(b, "enabled = true\n")
	}
	if strings.TrimSpace(o.Provider) != "" {
		fmt.Fprintf(b, "provider = %s\n", strconv.Quote(o.Provider))
	}
	if strings.TrimSpace(o.Bucket) != "" {
		fmt.Fprintf(b, "bucket = %s\n", strconv.Quote(o.Bucket))
	}
	if strings.TrimSpace(o.Region) != "" {
		fmt.Fprintf(b, "region = %s\n", strconv.Quote(o.Region))
	}
	if strings.TrimSpace(o.AccountID) != "" {
		fmt.Fprintf(b, "account_id = %s\n", strconv.Quote(o.AccountID))
	}
	if strings.TrimSpace(o.EndpointURL) != "" {
		fmt.Fprintf(b, "endpoint_url = %s\n", strconv.Quote(o.EndpointURL))
	}
	if strings.TrimSpace(o.Prefix) != "" {
		fmt.Fprintf(b, "prefix = %s\n", strconv.Quote(o.Prefix))
	}
	if o.UsePathStyle {
		fmt.Fprintf(b, "use_path_style = true\n")
	}
	if strings.TrimSpace(o.AccessKeyIDEnv) != "" {
		fmt.Fprintf(b, "access_key_id_env = %s\n", strconv.Quote(o.AccessKeyIDEnv))
	}
	if strings.TrimSpace(o.SecretAccessKeyEnv) != "" {
		fmt.Fprintf(b, "secret_access_key_env = %s\n", strconv.Quote(o.SecretAccessKeyEnv))
	}
	if strings.TrimSpace(o.SessionTokenEnv) != "" {
		fmt.Fprintf(b, "session_token_env = %s\n", strconv.Quote(o.SessionTokenEnv))
	}
	if strings.TrimSpace(o.BackupInterval) != "" {
		fmt.Fprintf(b, "backup_interval = %s\n", strconv.Quote(o.BackupInterval))
	}
	if o.KeepRecentSnapshots != 0 {
		fmt.Fprintf(b, "keep_recent_snapshots = %d\n", o.KeepRecentSnapshots)
	}
	if o.DisableGC {
		fmt.Fprintf(b, "disable_gc = true\n")
	}
	if strings.TrimSpace(o.MinObjectAge) != "" {
		fmt.Fprintf(b, "min_object_age = %s\n", strconv.Quote(o.MinObjectAge))
	}
	if strings.TrimSpace(o.StagingDir) != "" {
		fmt.Fprintf(b, "staging_dir = %s\n", strconv.Quote(o.StagingDir))
	}
	if o.StagingMaxBytes != 0 {
		fmt.Fprintf(b, "staging_max_bytes = %d\n", o.StagingMaxBytes)
	}
	if o.UploadConcurrency != 0 {
		fmt.Fprintf(b, "upload_concurrency = %d\n", o.UploadConcurrency)
	}
	if o.IncludeTracesDB != nil {
		fmt.Fprintf(b, "include_traces_db = %t\n", *o.IncludeTracesDB)
	}
	if o.IncludeControlDB != nil {
		fmt.Fprintf(b, "include_control_db = %t\n", *o.IncludeControlDB)
	}
	if o.IncludeRepos != nil {
		fmt.Fprintf(b, "include_repos = %t\n", *o.IncludeRepos)
	}
	if o.VerifyPriorObjects {
		fmt.Fprintf(b, "verify_prior_objects = true\n")
	}
	if o.MaxTargetsPerRun != 0 {
		fmt.Fprintf(b, "max_targets_per_run = %d\n", o.MaxTargetsPerRun)
	}
	if len(o.ExcludeRepos) > 0 {
		fmt.Fprintf(b, "exclude_repos = %s\n", formatTOMLOrderedStringArray(o.ExcludeRepos))
	}
}
