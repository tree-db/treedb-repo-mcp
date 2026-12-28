package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	ObjStoreProviderS3     = "s3"
	ObjStoreProviderR2     = "r2"
	ObjStoreProviderMinIO  = "minio"
	ObjStoreProviderGCS    = "gcs"
	ObjStoreProviderCustom = "custom"

	DefaultObjStoreProvider            = ObjStoreProviderS3
	DefaultObjStoreS3Region            = "us-west-2"
	DefaultObjStoreAutoRegion          = "auto"
	DefaultObjStorePrefix              = "host185"
	DefaultObjStoreAccessKeyIDEnv      = "TREEDB_S3_ACCESS_KEY_ID"
	DefaultObjStoreSecretAccessKeyEnv  = "TREEDB_S3_SECRET_ACCESS_KEY"
	DefaultObjStoreBackupInterval      = "1h"
	DefaultObjStoreKeepRecentSnapshots = 3
	DefaultObjStoreMinObjectAge        = "24h"
)

// ObjStoreConfig configures optional S3-compatible object storage backups and
// telemetry in repos.toml ([objstore]) or repos.json ("objstore"). Only
// environment variable names are stored here; raw credentials are never written
// to config files or structs.
type ObjStoreConfig struct {
	Enabled             bool     `json:"enabled,omitempty"`
	Provider            string   `json:"provider,omitempty"`              // default "s3"; supported: "s3", "r2", "minio", "gcs", "custom"
	Bucket              string   `json:"bucket,omitempty"`                // required when enabled
	Region              string   `json:"region,omitempty"`                // default "us-west-2" for s3, "auto" for r2/gcs
	AccountID           string   `json:"account_id,omitempty"`            // used by r2 when endpoint_url is empty
	EndpointURL         string   `json:"endpoint_url,omitempty"`          // optional override (required for minio/custom)
	Prefix              string   `json:"prefix,omitempty"`                // default "host185"
	UsePathStyle        bool     `json:"use_path_style,omitempty"`        // force path-style S3 addressing
	AccessKeyIDEnv      string   `json:"access_key_id_env,omitempty"`     // default "TREEDB_S3_ACCESS_KEY_ID"
	SecretAccessKeyEnv  string   `json:"secret_access_key_env,omitempty"` // default "TREEDB_S3_SECRET_ACCESS_KEY"
	SessionTokenEnv     string   `json:"session_token_env,omitempty"`     // optional, default ""
	BackupInterval      string   `json:"backup_interval,omitempty"`       // default "1h"
	KeepRecentSnapshots int      `json:"keep_recent_snapshots,omitempty"` // default 3
	MinObjectAge        string   `json:"min_object_age,omitempty"`        // default "24h"
	IncludeTracesDB     *bool    `json:"include_traces_db,omitempty"`     // default false (opt-in after sizing traces-db)
	IncludeControlDB    *bool    `json:"include_control_db,omitempty"`    // default true
	IncludeRepos        *bool    `json:"include_repos,omitempty"`         // default true
	VerifyPriorObjects  bool     `json:"verify_prior_objects,omitempty"`  // default false
	MaxTargetsPerRun    int      `json:"max_targets_per_run,omitempty"`   // default 0 (all)
	ExcludeRepos        []string `json:"exclude_repos,omitempty"`         // exact case-insensitive match or path.Match glob patterns (must be valid glob syntax)
	StagingDir          string   `toml:"staging_dir" json:"staging_dir,omitempty"`
	StagingMaxBytes     int64    `toml:"staging_max_bytes" json:"staging_max_bytes,omitempty"`
}

// EffectiveProvider returns the normalized provider name (default "s3").
func (o *ObjStoreConfig) EffectiveProvider() string {
	if o == nil {
		return DefaultObjStoreProvider
	}
	p := strings.ToLower(strings.TrimSpace(o.Provider))
	if p == "" {
		return DefaultObjStoreProvider
	}
	return p
}

// EffectiveRegion returns the configured region or provider default
// ("us-west-2" for s3, "auto" for r2/gcs).
func (o *ObjStoreConfig) EffectiveRegion() string {
	if o != nil {
		if r := strings.TrimSpace(o.Region); r != "" {
			return r
		}
	}
	switch o.EffectiveProvider() {
	case ObjStoreProviderS3:
		return DefaultObjStoreS3Region
	case ObjStoreProviderR2, ObjStoreProviderGCS:
		return DefaultObjStoreAutoRegion
	default:
		return ""
	}
}

// EffectiveEndpointURL returns EndpointURL when set, or derives the Cloudflare
// R2 endpoint from AccountID when provider is "r2".
func (o *ObjStoreConfig) EffectiveEndpointURL() string {
	if o == nil {
		return ""
	}
	if ep := strings.TrimSpace(o.EndpointURL); ep != "" {
		return ep
	}
	if o.EffectiveProvider() == ObjStoreProviderR2 {
		if acct := strings.TrimSpace(o.AccountID); acct != "" {
			return fmt.Sprintf("https://%s.r2.cloudflarestorage.com", acct)
		}
	}
	return ""
}

// EffectivePrefix returns the configured object key prefix (default "host185").
func (o *ObjStoreConfig) EffectivePrefix() string {
	if o == nil {
		return DefaultObjStorePrefix
	}
	p := strings.TrimSpace(o.Prefix)
	if p == "" {
		return DefaultObjStorePrefix
	}
	return p
}

// EffectiveAccessKeyIDEnv returns the env var name holding the access key ID.
func (o *ObjStoreConfig) EffectiveAccessKeyIDEnv() string {
	if o == nil {
		return DefaultObjStoreAccessKeyIDEnv
	}
	if v := strings.TrimSpace(o.AccessKeyIDEnv); v != "" {
		return v
	}
	return DefaultObjStoreAccessKeyIDEnv
}

// EffectiveSecretAccessKeyEnv returns the env var name holding the secret access key.
func (o *ObjStoreConfig) EffectiveSecretAccessKeyEnv() string {
	if o == nil {
		return DefaultObjStoreSecretAccessKeyEnv
	}
	if v := strings.TrimSpace(o.SecretAccessKeyEnv); v != "" {
		return v
	}
	return DefaultObjStoreSecretAccessKeyEnv
}

// EffectiveSessionTokenEnv returns the optional env var name holding a session token.
func (o *ObjStoreConfig) EffectiveSessionTokenEnv() string {
	if o == nil {
		return ""
	}
	return strings.TrimSpace(o.SessionTokenEnv)
}

// EffectiveBackupInterval parses BackupInterval (default 1h).
func (o *ObjStoreConfig) EffectiveBackupInterval() (time.Duration, error) {
	if o == nil || strings.TrimSpace(o.BackupInterval) == "" {
		return time.Hour, nil
	}
	return ParseExtendedDuration(o.BackupInterval)
}

// EffectiveKeepRecentSnapshots returns KeepRecentSnapshots (default 3 when <= 0).
func (o *ObjStoreConfig) EffectiveKeepRecentSnapshots() int {
	if o == nil || o.KeepRecentSnapshots <= 0 {
		return DefaultObjStoreKeepRecentSnapshots
	}
	return o.KeepRecentSnapshots
}

// EffectiveMinObjectAge parses MinObjectAge (default 24h).
func (o *ObjStoreConfig) EffectiveMinObjectAge() (time.Duration, error) {
	if o == nil || strings.TrimSpace(o.MinObjectAge) == "" {
		return 24 * time.Hour, nil
	}
	return ParseExtendedDuration(o.MinObjectAge)
}

// EffectiveIncludeTracesDB reports whether traces-db should be backed up (default false).
func (o *ObjStoreConfig) EffectiveIncludeTracesDB() bool {
	return o != nil && o.IncludeTracesDB != nil && *o.IncludeTracesDB
}

// EffectiveIncludeControlDB reports whether control-db should be backed up (default true).
func (o *ObjStoreConfig) EffectiveIncludeControlDB() bool {
	return o == nil || o.IncludeControlDB == nil || *o.IncludeControlDB
}

// EffectiveIncludeRepos reports whether indexed repositories should be backed up (default true).
func (o *ObjStoreConfig) EffectiveIncludeRepos() bool {
	return o == nil || o.IncludeRepos == nil || *o.IncludeRepos
}

// EffectiveVerifyPriorObjects reports whether prior uploaded objects should be verified (default false).
func (o *ObjStoreConfig) EffectiveVerifyPriorObjects() bool {
	return o != nil && o.VerifyPriorObjects
}

// EffectiveMaxTargetsPerRun returns the per-run target cap (default 0 = all).
func (o *ObjStoreConfig) EffectiveMaxTargetsPerRun() int {
	if o == nil || o.MaxTargetsPerRun <= 0 {
		return 0
	}
	return o.MaxTargetsPerRun
}

// EffectiveStagingDir returns the cleaned configured staging root directory, or
// "" to use the OS temp directory.
func (o *ObjStoreConfig) EffectiveStagingDir() string {
	if o == nil {
		return ""
	}
	d := strings.TrimSpace(o.StagingDir)
	if d == "" {
		return ""
	}
	return filepath.Clean(d)
}

// EffectiveStagingMaxBytes returns the per-snapshot staging copy budget in
// bytes (0 = unbounded).
func (o *ObjStoreConfig) EffectiveStagingMaxBytes() int64 {
	if o == nil || o.StagingMaxBytes <= 0 {
		return 0
	}
	return o.StagingMaxBytes
}

// IsRepoExcluded reports whether name matches any pattern in ExcludeRepos via
// exact case-insensitive comparison or path.Match on lowercased strings.
// Validate requires every non-empty pattern to be valid path.Match syntax so
// malformed globs fail closed instead of silently returning false here.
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
// are valid so partial/staged configurations can be loaded without breaking
// existing deployments.
func (o *ObjStoreConfig) Validate() error {
	if o == nil || !o.Enabled {
		return nil
	}
	provider := o.EffectiveProvider()
	switch provider {
	case ObjStoreProviderS3, ObjStoreProviderR2, ObjStoreProviderMinIO, ObjStoreProviderGCS, ObjStoreProviderCustom:
	default:
		return fmt.Errorf("objstore.provider: unsupported provider %q (supported: \"s3\", \"r2\", \"minio\", \"gcs\", \"custom\")", o.Provider)
	}
	if strings.TrimSpace(o.Bucket) == "" {
		return fmt.Errorf("objstore.bucket: bucket is required when enabled")
	}
	endpoint := strings.TrimSpace(o.EndpointURL)
	accountID := strings.TrimSpace(o.AccountID)
	if provider == ObjStoreProviderR2 && accountID == "" && endpoint == "" {
		return fmt.Errorf("objstore: r2 provider requires account_id or endpoint_url")
	}
	if (provider == ObjStoreProviderMinIO || provider == ObjStoreProviderCustom) && endpoint == "" {
		return fmt.Errorf("objstore: %s provider requires endpoint_url", provider)
	}
	if endpoint != "" {
		if err := validateObjStoreEndpointURL(endpoint, "objstore.endpoint_url"); err != nil {
			return err
		}
	} else if provider == ObjStoreProviderR2 {
		if !isValidDNSLabel(accountID) {
			return fmt.Errorf("objstore.account_id: must be a valid DNS hostname label when endpoint_url is empty, got %q", o.AccountID)
		}
		if err := validateObjStoreEndpointURL(o.EffectiveEndpointURL(), "objstore.endpoint_url"); err != nil {
			return err
		}
	}
	if prefix := strings.TrimSpace(o.Prefix); prefix != "" {
		if strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "\\") || strings.Contains(prefix, "..") {
			return fmt.Errorf("objstore.prefix: must not contain '..', '\\', or a leading '/': %q", o.Prefix)
		}
	}
	if _, err := o.EffectiveBackupInterval(); err != nil {
		return fmt.Errorf("objstore.backup_interval: %w", err)
	}
	if _, err := o.EffectiveMinObjectAge(); err != nil {
		return fmt.Errorf("objstore.min_object_age: %w", err)
	}
	if o.KeepRecentSnapshots < 0 {
		return fmt.Errorf("objstore.keep_recent_snapshots: must be >= 0, got %d", o.KeepRecentSnapshots)
	}
	if o.MaxTargetsPerRun < 0 {
		return fmt.Errorf("objstore.max_targets_per_run: must be >= 0, got %d", o.MaxTargetsPerRun)
	}
	if strings.ContainsRune(o.StagingDir, 0) {
		return fmt.Errorf("objstore.staging_dir: must not contain NUL bytes")
	}
	if stagingDir := strings.TrimSpace(o.StagingDir); stagingDir != "" {
		cleaned := filepath.Clean(stagingDir)
		if !filepath.IsAbs(cleaned) {
			return fmt.Errorf("objstore.staging_dir: must be an absolute path, got %q", o.StagingDir)
		}
	}
	if o.StagingMaxBytes < 0 {
		return fmt.Errorf("objstore.staging_max_bytes: must be >= 0, got %d", o.StagingMaxBytes)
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

func validateObjStoreEndpointURL(raw, field string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: invalid http or https URL", field)
	}
	if u.User != nil {
		return fmt.Errorf("%s: must not embed credentials (use credential env vars instead)", field)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%s: must be an http or https URL with a host", field)
	}
	return nil
}

func isValidDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// validateExcludeRepoPattern checks the exact path.Match chunk/getEsc grammar
// directly because path.Match(pat, "") stops early and misses malformed
// brackets or escapes later in pat.
func validateExcludeRepoPattern(pat string) error {
	for len(pat) > 0 {
		switch pat[0] {
		case '\\':
			pat = pat[1:]
			if len(pat) == 0 {
				return path.ErrBadPattern
			}
			pat = pat[1:]
		case '[':
			var err error
			pat, err = skipValidCharClass(pat[1:])
			if err != nil {
				return err
			}
		default:
			pat = pat[1:]
		}
	}
	return nil
}

// skipValidCharClass mirrors Go stdlib path.Match's character-class parsing
// (including its restrictions on unescaped '-', ']', and range bounds).
func skipValidCharClass(chunk string) (string, error) {
	if len(chunk) > 0 && chunk[0] == '^' {
		chunk = chunk[1:]
	}
	nrange := 0
	for {
		if len(chunk) > 0 && chunk[0] == ']' && nrange > 0 {
			return chunk[1:], nil
		}
		lo, rest, err := pathMatchGetEsc(chunk)
		if err != nil {
			return "", err
		}
		chunk = rest
		if chunk[0] == '-' {
			hi, rest, err := pathMatchGetEsc(chunk[1:])
			if err != nil {
				return "", err
			}
			if hi < lo {
				return "", path.ErrBadPattern
			}
			chunk = rest
		}
		nrange++
	}
}

func pathMatchGetEsc(chunk string) (rune, string, error) {
	if len(chunk) == 0 || chunk[0] == '-' || chunk[0] == ']' {
		return 0, "", path.ErrBadPattern
	}
	if chunk[0] == '\\' {
		chunk = chunk[1:]
		if len(chunk) == 0 {
			return 0, "", path.ErrBadPattern
		}
	}
	r, n := utf8.DecodeRuneInString(chunk)
	if r == utf8.RuneError && n == 1 {
		return 0, "", path.ErrBadPattern
	}
	nchunk := chunk[n:]
	if len(nchunk) == 0 {
		return 0, "", path.ErrBadPattern
	}
	return r, nchunk, nil
}

// ResolveCredentials reads object-storage credentials strictly from environment
// variables named by this config. When Enabled is true, it fails closed if the
// required access key ID or secret access key environment variables are empty.
func (o *ObjStoreConfig) ResolveCredentials() (accessKeyID, secretAccessKey, sessionToken string, err error) {
	if o == nil || !o.Enabled {
		return "", "", "", nil
	}
	akEnv := o.EffectiveAccessKeyIDEnv()
	skEnv := o.EffectiveSecretAccessKeyEnv()
	stEnv := o.EffectiveSessionTokenEnv()

	accessKeyID = strings.TrimSpace(os.Getenv(akEnv))
	secretAccessKey = strings.TrimSpace(os.Getenv(skEnv))
	if stEnv != "" {
		sessionToken = strings.TrimSpace(os.Getenv(stEnv))
	}

	var missing []string
	if accessKeyID == "" {
		missing = append(missing, akEnv)
	}
	if secretAccessKey == "" {
		missing = append(missing, skEnv)
	}
	if len(missing) > 0 {
		return "", "", "", fmt.Errorf("objstore: missing required credential env var(s): %s", strings.Join(missing, ", "))
	}
	return accessKeyID, secretAccessKey, sessionToken, nil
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
		case "min_object_age":
			o.MinObjectAge, fErr = jsoncodec.String(val, dt, &scratch)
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
		case "staging_dir":
			o.StagingDir, fErr = jsoncodec.String(val, dt, &scratch)
		case "staging_max_bytes":
			o.StagingMaxBytes, fErr = jsoncodec.Int64(val, dt)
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
	case "min_object_age":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("objstore.min_object_age: %w", err)
		}
		o.MinObjectAge = v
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
	if strings.TrimSpace(o.MinObjectAge) != "" {
		fmt.Fprintf(b, "min_object_age = %s\n", strconv.Quote(o.MinObjectAge))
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
	if strings.TrimSpace(o.StagingDir) != "" {
		fmt.Fprintf(b, "staging_dir = %s\n", strconv.Quote(o.StagingDir))
	}
	if o.StagingMaxBytes != 0 {
		fmt.Fprintf(b, "staging_max_bytes = %d\n", o.StagingMaxBytes)
	}
}
