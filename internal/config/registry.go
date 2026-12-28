package config

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// TLSConfig configures optional Tier-1 transport security (TLS 1.3 / mTLS)
// for MultiDaemon's HTTP/MCP/OTLP listener.
type TLSConfig struct {
	CertFile          string `json:"cert_file,omitempty"`
	KeyFile           string `json:"key_file,omitempty"`
	ClientCAFile      string `json:"client_ca_file,omitempty"`
	RequireClientCert bool   `json:"require_client_cert,omitempty"`
	MinVersion        string `json:"min_version,omitempty"` // default "1.3"
}

// Configured reports whether any TLS setting is populated. When true, the
// listener MUST either initialize TLS cleanly or fail closed (never silently
// downgrade to plaintext HTTP).
func (t *TLSConfig) Configured() bool {
	if t == nil {
		return false
	}
	return strings.TrimSpace(t.CertFile) != "" ||
		strings.TrimSpace(t.KeyFile) != "" ||
		strings.TrimSpace(t.ClientCAFile) != "" ||
		t.RequireClientCert ||
		strings.TrimSpace(t.MinVersion) != ""
}

// EffectiveMinVersion parses MinVersion and defaults to TLS 1.3.
func (t *TLSConfig) EffectiveMinVersion() (uint16, error) {
	if t == nil {
		return tls.VersionTLS13, nil
	}
	switch strings.TrimSpace(t.MinVersion) {
	case "", "1.3":
		return tls.VersionTLS13, nil
	case "1.2":
		return tls.VersionTLS12, nil
	default:
		return 0, fmt.Errorf("tls: unsupported min_version %q (supported: \"1.3\", \"1.2\")", t.MinVersion)
	}
}

// BuildTLSConfig validates the TLSConfig and constructs a hardened *tls.Config.
// Fails closed on missing cert/key, invalid min_version, or missing client_ca_file
// when require_client_cert is true.
func (t *TLSConfig) BuildTLSConfig() (*tls.Config, error) {
	if t == nil || !t.Configured() {
		return nil, nil
	}
	minVer, err := t.EffectiveMinVersion()
	if err != nil {
		return nil, err
	}
	certPath := ExpandHomePath(t.CertFile)
	keyPath := ExpandHomePath(t.KeyFile)
	if certPath == "" || keyPath == "" {
		return nil, errors.New("tls: both cert_file and key_file are required when [tls] is configured")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("tls: load server cert/key: %w", err)
	}
	cfg := &tls.Config{
		MinVersion:   minVer,
		Certificates: []tls.Certificate{cert},
	}
	caPath := ExpandHomePath(t.ClientCAFile)
	if t.RequireClientCert && caPath == "" {
		return nil, errors.New("tls: client_ca_file is required when require_client_cert is true")
	}
	if caPath != "" {
		caPEM, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("tls: read client_ca_file %q: %w", caPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("tls: client_ca_file %q contains no valid PEM certificates", caPath)
		}
		cfg.ClientCAs = pool
		if t.RequireClientCert {
			cfg.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			cfg.ClientAuth = tls.VerifyClientCertIfGiven
		}
	}
	return cfg, nil
}

// RegistryConfig defines a multi-repository treedb-repo-mcp daemon configuration
// loaded from repos.toml (or repos.json).
type RegistryConfig struct {
	SocketPath               string            `json:"socket_path,omitempty"`
	HTTPAddr                 string            `json:"http_addr,omitempty"`
	DefaultRepo              string            `json:"default_repo,omitempty"`
	ManagedMirrorsDir        string            `json:"managed_mirrors_dir,omitempty"`
	ManagedDataDir           string            `json:"managed_data_dir,omitempty"`
	ControlDBDir             string            `json:"control_db_dir,omitempty"`
	TracesDBDir              string            `json:"traces_db_dir,omitempty"`
	DisableTracesDB          bool              `json:"disable_traces_db,omitempty"`
	OTLPHTTP                 bool              `json:"otlp_http,omitempty"`
	EnablePprof              bool              `json:"enable_pprof,omitempty"`
	AllowRepoAdmin           bool              `json:"allow_repo_admin,omitempty"`
	RepoIdleTTL              string            `json:"repo_idle_ttl,omitempty"`
	MaxManagedRepos          int               `json:"max_managed_repos,omitempty"`
	MaxConcurrentMaintenance int               `json:"max_concurrent_maintenance,omitempty"`
	LexicalFirstBackfill     *bool             `json:"lexical_first_backfill,omitempty"`
	TLS                      *TLSConfig        `json:"tls,omitempty"`
	ObjStore                 *ObjStoreConfig   `json:"objstore,omitempty"`
	GitHubAuth               *GitHubAuthConfig `json:"github_auth,omitempty"`
	AutoReview               *AutoReviewConfig `json:"auto_review,omitempty"`
	Alerts                   *AlertsConfig     `json:"alerts,omitempty"`
	Defaults                 RepoSettings      `json:"defaults,omitempty"`
	Repos                    []RepoEntry       `json:"repos"`
}

// EffectiveLexicalFirstBackfill returns whether new embedding-enabled repos
// should index lexically first and backfill embeddings asynchronously (default: true).
func (r RegistryConfig) EffectiveLexicalFirstBackfill() bool {
	if r.LexicalFirstBackfill == nil {
		return true
	}
	return *r.LexicalFirstBackfill
}

// EffectiveMaxManagedRepos returns the cap on unpinned auto-managed repos (default: 24).
func (r RegistryConfig) EffectiveMaxManagedRepos() int {
	if r.MaxManagedRepos <= 0 {
		return 24
	}
	return r.MaxManagedRepos
}

// EffectiveMaxConcurrentMaintenance returns the daemon-wide cap on concurrent
// per-repo maintenance/compaction runs (default: 1).
func (r RegistryConfig) EffectiveMaxConcurrentMaintenance() int {
	if r.MaxConcurrentMaintenance <= 0 {
		return 1
	}
	return r.MaxConcurrentMaintenance
}

// EffectiveRepoIdleTTL returns the parsed idle eviction TTL for unpinned auto-managed repos.
// Defaults to 14d when AllowRepoAdmin is enabled and RepoIdleTTL is omitted; 0 disables eviction.
func (r RegistryConfig) EffectiveRepoIdleTTL() (time.Duration, error) {
	raw := strings.TrimSpace(r.RepoIdleTTL)
	if raw == "" {
		if r.AllowRepoAdmin {
			return 14 * 24 * time.Hour, nil
		}
		return 0, nil
	}
	return ParseExtendedDuration(raw)
}

// ParseExtendedDuration parses Go durations plus day ("d") suffixes (e.g. "14d", "7d", "24h", "0s").
func ParseExtendedDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "D") {
		numStr := strings.TrimSpace(s[:len(s)-1])
		days, err := strconv.ParseFloat(numStr, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
		}
		if math.IsNaN(days) || math.IsInf(days, 0) {
			return 0, fmt.Errorf("invalid duration %q: must be finite", raw)
		}
		if days < 0 {
			return 0, fmt.Errorf("duration %q must be >= 0", raw)
		}
		ns := days * float64(24*time.Hour)
		// float64(math.MaxInt64) rounds up to 0x1p63, so reject ns >= 0x1p63
		// to prevent int64 wraparound to negative durations.
		if math.IsNaN(ns) || math.IsInf(ns, 0) || ns >= 0x1p63 {
			return 0, fmt.Errorf("duration %q overflows time.Duration", raw)
		}
		return time.Duration(ns), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("duration %q must be >= 0", raw)
	}
	return d, nil
}

// ValidateGitHubRepoSlug strictly validates a GitHub "owner/repo" identifier.
// Rejects path traversal, leading '-', URL schemes, whitespace, and shell metacharacters.
func ValidateGitHubRepoSlug(slug string) (string, error) {
	s := strings.TrimSpace(slug)
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid github_repo %q: expected \"owner/repo\"", slug)
	}
	owner, repo := parts[0], parts[1]
	if !isSafeGitHubSlugPart(owner) || !isSafeGitHubSlugPart(repo) {
		return "", fmt.Errorf("invalid github_repo %q: owner and repo must match [A-Za-z0-9._-]+ without leading '-' or '..'", slug)
	}
	return owner + "/" + repo, nil
}

func isSafeGitHubSlugPart(part string) bool {
	if part == "" || len(part) > 100 || strings.HasPrefix(part, "-") || part == "." || part == ".." || strings.Contains(part, "..") {
		return false
	}
	for i := 0; i < len(part); i++ {
		c := part[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// RepoSettings holds per-repo or default overrides for indexing/polling behavior.
type RepoSettings struct {
	DisableGitHub             *bool            `json:"disable_github,omitempty"`
	DisableWatch              *bool            `json:"disable_watch,omitempty"`
	GitPollInterval           string           `json:"git_poll_interval,omitempty"`
	GitRemote                 string           `json:"git_remote,omitempty"`
	GitBranch                 string           `json:"git_branch,omitempty"`
	GitHubPollInterval        string           `json:"github_poll_interval,omitempty"`
	WatchDebounce             string           `json:"watch_debounce,omitempty"`
	MaintainInterval          string           `json:"maintain_interval,omitempty"`
	MaxFileBytes              int64            `json:"max_file_bytes,omitempty"`
	ChunkSizeRunes            int              `json:"chunk_size_runes,omitempty"`
	ChunkOverlapRunes         int              `json:"chunk_overlap_runes,omitempty"`
	IncludeExtensions         []string         `json:"include_extensions,omitempty"`
	ExcludeExtensions         []string         `json:"exclude_extensions,omitempty"`
	BotLogins                 []string         `json:"bot_logins,omitempty"`
	DurabilityProfile         string           `json:"durability_profile,omitempty"`
	SourceKind                string           `json:"source_kind,omitempty"`
	IndexPDFs                 *bool            `json:"index_pdfs,omitempty"`
	IndexRichDocs             *bool            `json:"index_rich_docs,omitempty"`
	MaxDocBytes               int64            `json:"max_doc_bytes,omitempty"`
	PDFExtractor              string           `json:"pdf_extractor,omitempty"`
	PDFOCR                    string           `json:"pdf_ocr,omitempty"`
	PDFOCRCmd                 string           `json:"pdf_ocr_cmd,omitempty"`
	PDFOCRConcurrency         int              `json:"pdf_ocr_concurrency,omitempty"`
	PDFOCRMaxPages            int              `json:"pdf_ocr_max_pages,omitempty"`
	PDFOCRTimeout             string           `json:"pdf_ocr_timeout,omitempty"`
	PDFMaxPages               int              `json:"pdf_max_pages,omitempty"`
	PDFMaxExtractedBytes      int64            `json:"pdf_max_extracted_bytes,omitempty"`
	PDFChunkSizeRunes         int              `json:"pdf_chunk_size_runes,omitempty"`
	PDFChunkOverlapRunes      int              `json:"pdf_chunk_overlap_runes,omitempty"`
	LeafPageReadCacheEntries  int              `json:"leaf_page_read_cache_entries,omitempty"`
	GroupedFrameCacheEntries  int              `json:"grouped_frame_cache_entries,omitempty"`
	GroupedFrameCacheMaxBytes int64            `json:"grouped_frame_cache_max_bytes,omitempty"`
	Embedding                 *EmbeddingConfig `json:"embedding,omitempty"`
}

// RepoEntry registers one repository inside a RegistryConfig.
type RepoEntry struct {
	Name        string   `json:"name,omitempty"`
	Path        string   `json:"path"`
	GitHubRepo  string   `json:"github_repo,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
	DataDir     string   `json:"data_dir,omitempty"`
	Pinned      bool     `json:"pinned,omitempty"`
	AutoManaged bool     `json:"auto_managed,omitempty"`
	AddedAt     string   `json:"added_at,omitempty"`
	AddedBy     string   `json:"added_by,omitempty"`
	RepoSettings
}

// NamedRepoConfig pairs a canonical registry repo name with its resolved Config.
type NamedRepoConfig struct {
	Name                       string
	Aliases                    []string `json:"aliases,omitempty"`
	Config                     Config
	Pinned                     bool
	AutoManaged                bool
	GitPollIntervalExplicit    bool
	GitHubPollIntervalExplicit bool
	AddedAt                    time.Time
	AddedBy                    string
}

// DefaultRegistryPath returns the default ~/.config/treedb-mcp/repos.toml path.
func DefaultRegistryPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.TempDir()
	}
	return filepath.Join(home, ".config", "treedb-mcp", "repos.toml")
}

// DefaultMultiSocketPath returns the default Unix socket path for a multi-repo daemon.
// registryPath is expanded and resolved to an absolute cleaned path before hashing so
// relative, tilde, and absolute references to the same registry share one socket, while
// different registries with the same filename (e.g. ./repos.toml) get distinct sockets.
func DefaultMultiSocketPath(registryPath string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.TempDir()
	}
	canon := CanonicalPath(registryPath)
	h := shortHash(canon)
	return DefaultSocketPath(filepath.Join(home, ".cache", "treedb-repo-mcp"), "multi-"+h+".sock", h)
}

// ExpandHomePath expands a leading "~" or "~/" to the current user's home directory.
func ExpandHomePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// CanonicalPath expands "~", resolves p to a cleaned absolute path, and
// resolves symlinks on existing paths (or their parent directory) so equivalent
// references (e.g. /var vs /private/var on macOS, or relative vs absolute) map
// to the exact same canonical path.
func CanonicalPath(p string) string {
	p = ExpandHomePath(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = filepath.Clean(abs)
	} else {
		p = filepath.Clean(p)
	}
	if realPath, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(realPath)
	}
	dir := filepath.Dir(p)
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(filepath.Join(realDir, filepath.Base(p)))
	}
	return p
}

func expandHomePath(p string) string { return ExpandHomePath(p) }

// LoadRegistry reads and parses a RegistryConfig from a .toml or .json file.
func LoadRegistry(path string) (RegistryConfig, error) {
	path = expandHomePath(path)
	raw, err := os.ReadFile(path)
	if err != nil {
		return RegistryConfig{}, fmt.Errorf("read registry %q: %w", path, err)
	}
	var reg RegistryConfig
	if strings.EqualFold(filepath.Ext(path), ".json") || bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		if err := decodeRegistryConfigJSON(raw, &reg); err != nil {
			return RegistryConfig{}, fmt.Errorf("parse json registry %q: %w", path, err)
		}
		return reg, nil
	}
	reg, err = ParseRegistryTOML(string(raw))
	if err != nil {
		return RegistryConfig{}, fmt.Errorf("parse toml registry %q: %w", path, err)
	}
	return reg, nil
}

func decodeEmbeddingConfigJSON(data []byte) (*EmbeddingConfig, error) {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var e EmbeddingConfig
	var scratch []byte
	err := jsoncodec.DecodeObject(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "preset":
			e.Preset, fErr = jsoncodec.String(val, dt, &scratch)
		case "provider":
			e.Provider, fErr = jsoncodec.String(val, dt, &scratch)
		case "managed":
			e.Managed, fErr = jsoncodec.Bool(val, dt)
		case "idle_ttl":
			e.IdleTTL, fErr = jsoncodec.String(val, dt, &scratch)
		case "dimensions":
			e.Dimensions, fErr = jsoncodec.Int(val, dt)
		case "base_url":
			e.BaseURL, fErr = jsoncodec.String(val, dt, &scratch)
		case "base_urls":
			e.BaseURLs, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "failover_cooldown":
			e.FailoverCooldown, fErr = jsoncodec.String(val, dt, &scratch)
		case "model":
			e.Model, fErr = jsoncodec.String(val, dt, &scratch)
		case "api_key_env":
			e.APIKeyEnv, fErr = jsoncodec.String(val, dt, &scratch)
		case "batch_size":
			e.BatchSize, fErr = jsoncodec.Int(val, dt)
		case "normalize":
			e.Normalize, fErr = jsoncodec.Bool(val, dt)
		case "send_dimensions":
			e.SendDimensions, fErr = jsoncodec.Bool(val, dt)
		case "encoding_format":
			e.EncodingFormat, fErr = jsoncodec.String(val, dt, &scratch)
		case "vector_mode":
			e.VectorMode, fErr = jsoncodec.String(val, dt, &scratch)
		case "max_context_tokens":
			e.MaxContextTokens, fErr = jsoncodec.Int(val, dt)
		case "query_prefix":
			e.QueryPrefix, fErr = jsoncodec.String(val, dt, &scratch)
		case "extra_options":
			e.ExtraOptions, fErr = jsoncodec.StringMap(val, dt)
		}
		return fErr
	})
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func decodeRepoSettingsField(s *RepoSettings, key, val []byte, dt jsonparser.ValueType, scratch *[]byte) (bool, error) {
	var err error
	switch string(key) {
	case "disable_github":
		s.DisableGitHub, err = jsoncodec.BoolPtr(val, dt)
	case "disable_watch":
		s.DisableWatch, err = jsoncodec.BoolPtr(val, dt)
	case "git_poll_interval":
		s.GitPollInterval, err = jsoncodec.String(val, dt, scratch)
	case "git_remote":
		s.GitRemote, err = jsoncodec.String(val, dt, scratch)
	case "git_branch":
		s.GitBranch, err = jsoncodec.String(val, dt, scratch)
	case "github_poll_interval":
		s.GitHubPollInterval, err = jsoncodec.String(val, dt, scratch)
	case "watch_debounce":
		s.WatchDebounce, err = jsoncodec.String(val, dt, scratch)
	case "maintain_interval":
		s.MaintainInterval, err = jsoncodec.String(val, dt, scratch)
	case "max_file_bytes":
		s.MaxFileBytes, err = jsoncodec.Int64(val, dt)
	case "chunk_size_runes":
		s.ChunkSizeRunes, err = jsoncodec.Int(val, dt)
	case "chunk_overlap_runes":
		s.ChunkOverlapRunes, err = jsoncodec.Int(val, dt)
	case "include_extensions":
		s.IncludeExtensions, err = jsoncodec.StringSlice(val, dt, scratch)
	case "exclude_extensions":
		s.ExcludeExtensions, err = jsoncodec.StringSlice(val, dt, scratch)
	case "bot_logins":
		s.BotLogins, err = jsoncodec.StringSlice(val, dt, scratch)
	case "durability_profile":
		s.DurabilityProfile, err = jsoncodec.String(val, dt, scratch)
	case "source_kind":
		s.SourceKind, err = jsoncodec.String(val, dt, scratch)
	case "index_pdfs":
		s.IndexPDFs, err = jsoncodec.BoolPtr(val, dt)
	case "index_rich_docs":
		s.IndexRichDocs, err = jsoncodec.BoolPtr(val, dt)
	case "max_doc_bytes":
		s.MaxDocBytes, err = jsoncodec.Int64(val, dt)
	case "pdf_extractor":
		s.PDFExtractor, err = jsoncodec.String(val, dt, scratch)
	case "pdf_ocr":
		s.PDFOCR, err = jsoncodec.String(val, dt, scratch)
	case "pdf_ocr_cmd":
		s.PDFOCRCmd, err = jsoncodec.String(val, dt, scratch)
	case "pdf_ocr_concurrency":
		s.PDFOCRConcurrency, err = jsoncodec.Int(val, dt)
	case "pdf_ocr_max_pages":
		s.PDFOCRMaxPages, err = jsoncodec.Int(val, dt)
	case "pdf_ocr_timeout":
		s.PDFOCRTimeout, err = jsoncodec.String(val, dt, scratch)
	case "pdf_max_pages":
		s.PDFMaxPages, err = jsoncodec.Int(val, dt)
	case "pdf_max_extracted_bytes":
		s.PDFMaxExtractedBytes, err = jsoncodec.Int64(val, dt)
	case "pdf_chunk_size_runes":
		s.PDFChunkSizeRunes, err = jsoncodec.Int(val, dt)
	case "pdf_chunk_overlap_runes":
		s.PDFChunkOverlapRunes, err = jsoncodec.Int(val, dt)
	case "leaf_page_read_cache_entries":
		s.LeafPageReadCacheEntries, err = jsoncodec.Int(val, dt)
	case "grouped_frame_cache_entries":
		s.GroupedFrameCacheEntries, err = jsoncodec.Int(val, dt)
	case "grouped_frame_cache_max_bytes":
		s.GroupedFrameCacheMaxBytes, err = jsoncodec.Int64(val, dt)
	case "embedding":
		if dt == jsonparser.Null {
			s.Embedding = nil
		} else if dt == jsonparser.Object {
			s.Embedding, err = decodeEmbeddingConfigJSON(val)
		} else {
			err = fmt.Errorf("expected embedding object, got %s", dt)
		}
	default:
		return false, nil
	}
	return true, err
}

func decodeRepoSettingsJSON(data []byte, out *RepoSettings) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		_, err := decodeRepoSettingsField(out, key, val, dt, &scratch)
		return err
	})
}

func decodeRepoEntryJSON(data []byte, out *RepoEntry) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "name":
			out.Name, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "github_repo":
			out.GitHubRepo, err = jsoncodec.String(val, dt, &scratch)
		case "aliases":
			out.Aliases, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "data_dir":
			out.DataDir, err = jsoncodec.String(val, dt, &scratch)
		case "pinned":
			out.Pinned, err = jsoncodec.Bool(val, dt)
		case "auto_managed":
			out.AutoManaged, err = jsoncodec.Bool(val, dt)
		case "added_at":
			out.AddedAt, err = jsoncodec.String(val, dt, &scratch)
		case "added_by":
			out.AddedBy, err = jsoncodec.String(val, dt, &scratch)
		default:
			_, err = decodeRepoSettingsField(&out.RepoSettings, key, val, dt, &scratch)
		}
		return err
	})
}

func decodeRegistryConfigJSON(raw []byte, reg *RegistryConfig) error {
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "socket_path":
			reg.SocketPath, err = jsoncodec.String(val, dt, &scratch)
		case "http_addr":
			reg.HTTPAddr, err = jsoncodec.String(val, dt, &scratch)
		case "default_repo":
			reg.DefaultRepo, err = jsoncodec.String(val, dt, &scratch)
		case "managed_mirrors_dir":
			reg.ManagedMirrorsDir, err = jsoncodec.String(val, dt, &scratch)
		case "managed_data_dir":
			reg.ManagedDataDir, err = jsoncodec.String(val, dt, &scratch)
		case "control_db_dir":
			reg.ControlDBDir, err = jsoncodec.String(val, dt, &scratch)
		case "traces_db_dir":
			reg.TracesDBDir, err = jsoncodec.String(val, dt, &scratch)
		case "disable_traces_db":
			reg.DisableTracesDB, err = jsoncodec.Bool(val, dt)
		case "otlp_http":
			reg.OTLPHTTP, err = jsoncodec.Bool(val, dt)
		case "enable_pprof":
			reg.EnablePprof, err = jsoncodec.Bool(val, dt)
		case "allow_repo_admin":
			reg.AllowRepoAdmin, err = jsoncodec.Bool(val, dt)
		case "repo_idle_ttl":
			reg.RepoIdleTTL, err = jsoncodec.String(val, dt, &scratch)
		case "max_managed_repos":
			reg.MaxManagedRepos, err = jsoncodec.Int(val, dt)
		case "max_concurrent_maintenance":
			reg.MaxConcurrentMaintenance, err = jsoncodec.Int(val, dt)
		case "lexical_first_backfill":
			reg.LexicalFirstBackfill, err = jsoncodec.BoolPtr(val, dt)
		case "tls":
			if dt == jsonparser.Null {
				reg.TLS = nil
			} else if dt == jsonparser.Object {
				reg.TLS, err = decodeTLSConfigJSON(val)
			} else {
				err = fmt.Errorf("expected tls object, got %s", dt)
			}
		case "objstore":
			if dt == jsonparser.Null {
				reg.ObjStore = nil
			} else if dt == jsonparser.Object {
				reg.ObjStore, err = decodeObjStoreConfigJSON(val)
			} else {
				err = fmt.Errorf("expected objstore object, got %s", dt)
			}
		case "github_auth":
			if dt == jsonparser.Null {
				reg.GitHubAuth = nil
			} else if dt == jsonparser.Object {
				reg.GitHubAuth, err = decodeGitHubAuthConfigJSON(val)
			} else {
				err = fmt.Errorf("expected github_auth object, got %s", dt)
			}
		case "auto_review":
			if dt == jsonparser.Null {
				reg.AutoReview = nil
			} else if dt == jsonparser.Object {
				reg.AutoReview, err = decodeAutoReviewConfigJSON(val)
			} else {
				err = fmt.Errorf("expected auto_review object, got %s", dt)
			}
		case "alerts":
			if dt == jsonparser.Null {
				reg.Alerts = nil
			} else if dt == jsonparser.Object {
				reg.Alerts, err = decodeAlertsConfigJSON(val)
			} else {
				err = fmt.Errorf("expected alerts object, got %s", dt)
			}
		case "defaults":
			if dt == jsonparser.Object {
				err = decodeRepoSettingsJSON(val, &reg.Defaults)
			} else if dt != jsonparser.Null {
				err = fmt.Errorf("expected defaults object, got %s", dt)
			}
		case "repos", "sources":
			if dt == jsonparser.Null {
				// Preserve already-parsed entries if the other alias was present.
			} else if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					var entry RepoEntry
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected repo entry object, got %s", elemType)
					}
					if eErr := decodeRepoEntryJSON(elem, &entry); eErr != nil {
						return eErr
					}
					reg.Repos = append(reg.Repos, entry)
					return nil
				})
			} else {
				err = fmt.Errorf("expected %s array, got %s", string(key), dt)
			}
		}
		return err
	})
}

// SaveRegistry atomically writes reg to path (.json if extension is .json, otherwise TOML).
func SaveRegistry(path string, reg RegistryConfig) error {
	path = expandHomePath(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create registry dir: %w", err)
	}
	var data []byte
	var err error
	if strings.EqualFold(filepath.Ext(path), ".json") {
		data, err = jsoncodec.MarshalIndent(reg, "", "  ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
	} else {
		data = []byte(FormatRegistryTOML(reg))
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".repos-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp registry file: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename registry file: %w", err)
	}
	return nil
}

// ResolveSingleRepoEntry resolves one RepoEntry against reg.Defaults into a validated NamedRepoConfig.
func ResolveSingleRepoEntry(reg RegistryConfig, entry RepoEntry) (NamedRepoConfig, error) {
	return ResolveSingleRepoEntryAt(reg, entry, "")
}

// ResolveSingleRepoEntryAt resolves one RepoEntry against reg.Defaults and an
// optional registryPath so paths under <registry_dir>/mirrors/ inherit
// server-managed mirror defaults even when ManagedMirrorsDir is omitted.
func ResolveSingleRepoEntryAt(reg RegistryConfig, entry RepoEntry, registryPath string) (NamedRepoConfig, error) {
	repoPath := expandHomePath(entry.Path)
	if repoPath == "" {
		return NamedRepoConfig{}, errors.New("path is required")
	}
	cfg, err := DefaultConfig(repoPath)
	if err != nil {
		return NamedRepoConfig{}, fmt.Errorf("%s: %w", entry.Path, err)
	}
	detectedGH := strings.TrimSpace(cfg.GitHubRepo)
	if err := applyRepoSettings(&cfg, reg.Defaults); err != nil {
		return NamedRepoConfig{}, fmt.Errorf("defaults: %w", err)
	}
	if strings.TrimSpace(entry.GitHubRepo) != "" {
		cfg.GitHubRepo = strings.TrimSpace(entry.GitHubRepo)
	}
	if strings.TrimSpace(entry.DataDir) != "" {
		cfg.DataDir = expandHomePath(entry.DataDir)
	}
	if err := applyRepoSettings(&cfg, entry.RepoSettings); err != nil {
		return NamedRepoConfig{}, fmt.Errorf("%s: %w", entry.Path, err)
	}
	if entry.RepoSettings.DisableWatch == nil && reg.Defaults.DisableWatch == nil && isManagedMirrorRepoEntry(reg, entry, cfg.RepoDir, registryPath) {
		cfg.DisableWatch = true
	}
	cfg.SocketPath = ""
	cfg.HTTPAddr = ""

	if err := cfg.ValidateSourceKind(); err != nil {
		return NamedRepoConfig{}, fmt.Errorf("%s: %w", entry.Path, err)
	}
	cfg.IndexPDFs = cfg.EffectiveIndexPDFs()
	cfg.IndexRichDocs = cfg.EffectiveIndexRichDocs()
	if err := cfg.ValidateGitPoll(); err != nil {
		return NamedRepoConfig{}, fmt.Errorf("%s: %w", entry.Path, err)
	}
	explicitEntryQueryPrefix := ""
	if entry.RepoSettings.Embedding != nil && strings.TrimSpace(entry.RepoSettings.Embedding.QueryPrefix) != "" {
		explicitEntryQueryPrefix = entry.RepoSettings.Embedding.QueryPrefix
	}
	if strings.TrimSpace(cfg.Embedding.Preset) != "" {
		if err := ApplyEmbedPresetForSourceKind(&cfg.Embedding, cfg.Embedding.Preset, cfg.ResolvedSourceKind()); err != nil {
			return NamedRepoConfig{}, fmt.Errorf("%s: %w", entry.Path, err)
		}
		if explicitEntryQueryPrefix != "" {
			cfg.Embedding.QueryPrefix = explicitEntryQueryPrefix
		}
	}
	if err := cfg.Embedding.Validate(); err != nil {
		return NamedRepoConfig{}, fmt.Errorf("%s: %w", entry.Path, err)
	}
	if err := cfg.ValidateDurabilityProfile(); err != nil {
		return NamedRepoConfig{}, fmt.Errorf("%s: %w", entry.Path, err)
	}

	name := strings.TrimSpace(entry.Name)
	if name == "" {
		if strings.TrimSpace(cfg.GitHubRepo) != "" {
			name = strings.TrimSpace(cfg.GitHubRepo)
		} else {
			name = filepath.Base(cfg.RepoDir)
		}
	}
	cfg.DataDir = CanonicalPath(cfg.DataDir)
	var addedAt time.Time
	if raw := strings.TrimSpace(entry.AddedAt); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			addedAt = t.UTC()
		}
	}
	rawAliases := append([]string(nil), entry.Aliases...)
	if strings.TrimSpace(cfg.GitHubRepo) != "" {
		if valid, vErr := ValidateGitHubRepoSlug(cfg.GitHubRepo); vErr == nil {
			rawAliases = append(rawAliases, valid)
		}
	}
	if detectedGH != "" {
		if valid, vErr := ValidateGitHubRepoSlug(detectedGH); vErr == nil {
			rawAliases = append(rawAliases, valid)
		}
	}
	aliases := normalizeRepoAliases(rawAliases, name)

	// Preserve historical GitHub slugs for SyncGitHubWithOptions repo-rename
	// migration independently of primary-name routing deduplication: a repo may
	// keep its old registry name (e.g. name="old/foo") while updating
	// github_repo="new/foo" and aliases=["old/foo"].
	cfgRawAliases := append([]string(nil), entry.Aliases...)
	if name != "" {
		if valid, vErr := ValidateGitHubRepoSlug(name); vErr == nil {
			cfgRawAliases = append(cfgRawAliases, valid)
		}
	}
	if detectedGH != "" {
		if valid, vErr := ValidateGitHubRepoSlug(detectedGH); vErr == nil {
			cfgRawAliases = append(cfgRawAliases, valid)
		}
	}
	cfg.Aliases = normalizeRepoAliases(cfgRawAliases, cfg.GitHubRepo)
	return NamedRepoConfig{
		Name:                       name,
		Aliases:                    aliases,
		Config:                     cfg,
		Pinned:                     entry.Pinned,
		AutoManaged:                entry.AutoManaged,
		GitPollIntervalExplicit:    strings.TrimSpace(entry.RepoSettings.GitPollInterval) != "",
		GitHubPollIntervalExplicit: strings.TrimSpace(entry.RepoSettings.GitHubPollInterval) != "",
		AddedAt:                    addedAt,
		AddedBy:                    strings.TrimSpace(entry.AddedBy),
	}, nil
}

func isManagedMirrorRepoEntry(reg RegistryConfig, entry RepoEntry, repoDir, registryPath string) bool {
	if entry.AutoManaged {
		return true
	}
	if strings.TrimSpace(repoDir) == "" {
		return false
	}
	if mDir := strings.TrimSpace(reg.ManagedMirrorsDir); mDir != "" && isPathStrictlyInsideDir(repoDir, mDir) {
		return true
	}
	if regPath := strings.TrimSpace(expandHomePath(registryPath)); regPath != "" {
		if isPathStrictlyInsideDir(repoDir, filepath.Join(filepath.Dir(regPath), "mirrors")) {
			return true
		}
	} else if defReg := strings.TrimSpace(DefaultRegistryPath()); defReg != "" {
		if isPathStrictlyInsideDir(repoDir, filepath.Join(filepath.Dir(defReg), "mirrors")) {
			return true
		}
	}
	return false
}

func canonicalPathWithAncestors(p string) string {
	p = ExpandHomePath(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = filepath.Clean(abs)
	} else {
		p = filepath.Clean(p)
	}
	var tail []string
	cur := p
	for {
		if realCur, err := filepath.EvalSymlinks(cur); err == nil {
			res := filepath.Clean(realCur)
			for i := len(tail) - 1; i >= 0; i-- {
				res = filepath.Join(res, tail[i])
			}
			return filepath.Clean(res)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isPathStrictlyInsideDir(target, baseDir string) bool {
	if strings.TrimSpace(target) == "" || strings.TrimSpace(baseDir) == "" {
		return false
	}
	t := canonicalPathWithAncestors(target)
	b := canonicalPathWithAncestors(baseDir)
	if t == "" || b == "" || t == b {
		return false
	}
	rel, err := filepath.Rel(b, t)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func normalizeRepoAliases(raw []string, name string) []string {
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

// ResolveRepoConfigs resolves each RepoEntry in reg into a validated NamedRepoConfig.
func ResolveRepoConfigs(reg RegistryConfig, registryPath string) ([]NamedRepoConfig, string, string, error) {
	if len(reg.Repos) == 0 {
		return nil, "", "", errors.New("registry contains no [[repos]] entries")
	}
	if _, err := reg.EffectiveRepoIdleTTL(); err != nil {
		return nil, "", "", fmt.Errorf("repo_idle_ttl: %w", err)
	}
	if reg.AutoReview != nil {
		if err := reg.AutoReview.Validate(); err != nil {
			return nil, "", "", fmt.Errorf("auto_review: %w", err)
		}
	}
	if err := reg.Alerts.Validate(); err != nil {
		return nil, "", "", fmt.Errorf("alerts: %w", err)
	}
	sockPath := expandHomePath(reg.SocketPath)
	if sockPath == "" {
		sockPath = DefaultMultiSocketPath(registryPath)
	}
	httpAddr := strings.TrimSpace(reg.HTTPAddr)

	seenNames := make(map[string]string, len(reg.Repos))
	seenDataDirs := make(map[string]string, len(reg.Repos))
	out := make([]NamedRepoConfig, 0, len(reg.Repos))

	for i, entry := range reg.Repos {
		item, err := ResolveSingleRepoEntryAt(reg, entry, registryPath)
		if err != nil {
			return nil, "", "", fmt.Errorf("repos[%d]: %w", i, err)
		}
		lowerName := strings.ToLower(item.Name)
		if prev, dup := seenNames[lowerName]; dup {
			return nil, "", "", fmt.Errorf("duplicate repo name %q (conflicts with %q)", item.Name, prev)
		}
		seenNames[lowerName] = item.Name

		if prev, dup := seenDataDirs[item.Config.DataDir]; dup {
			return nil, "", "", fmt.Errorf("repo %q shares data_dir %q with %q", item.Name, item.Config.DataDir, prev)
		}
		seenDataDirs[item.Config.DataDir] = item.Name

		out = append(out, item)
	}
	return out, sockPath, httpAddr, nil
}

func applyRepoSettings(cfg *Config, s RepoSettings) error {
	if s.DisableGitHub != nil {
		cfg.DisableGitHub = *s.DisableGitHub
	}
	if s.DisableWatch != nil {
		cfg.DisableWatch = *s.DisableWatch
	}
	if strings.TrimSpace(s.GitPollInterval) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(s.GitPollInterval))
		if err != nil {
			return fmt.Errorf("invalid git_poll_interval %q: %w", s.GitPollInterval, err)
		}
		if d < 0 {
			return fmt.Errorf("git_poll_interval must be >= 0, got %s", d)
		}
		cfg.GitPollInterval = d
	}
	if strings.TrimSpace(s.GitRemote) != "" {
		cfg.GitRemote = strings.TrimSpace(s.GitRemote)
	}
	if strings.TrimSpace(s.GitBranch) != "" {
		cfg.GitBranch = strings.TrimSpace(s.GitBranch)
	}
	if strings.TrimSpace(s.GitHubPollInterval) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(s.GitHubPollInterval))
		if err != nil {
			return fmt.Errorf("invalid github_poll_interval %q: %w", s.GitHubPollInterval, err)
		}
		if d < 0 {
			return fmt.Errorf("github_poll_interval must be >= 0, got %s", d)
		}
		cfg.GitHubPollInterval = d
	}
	if strings.TrimSpace(s.WatchDebounce) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(s.WatchDebounce))
		if err != nil {
			return fmt.Errorf("invalid watch_debounce %q: %w", s.WatchDebounce, err)
		}
		if d < 0 {
			return fmt.Errorf("watch_debounce must be >= 0, got %s", d)
		}
		cfg.WatchDebounce = d
	}
	if strings.TrimSpace(s.MaintainInterval) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(s.MaintainInterval))
		if err != nil {
			return fmt.Errorf("invalid maintain_interval %q: %w", s.MaintainInterval, err)
		}
		if d < 0 {
			return fmt.Errorf("maintain_interval must be >= 0, got %s", d)
		}
		cfg.MaintainInterval = d
	}
	if s.MaxFileBytes < 0 {
		return fmt.Errorf("max_file_bytes must be >= 0, got %d", s.MaxFileBytes)
	}
	if s.MaxFileBytes > 0 {
		cfg.MaxFileBytes = s.MaxFileBytes
	}
	if s.ChunkSizeRunes < 0 {
		return fmt.Errorf("chunk_size_runes must be >= 0, got %d", s.ChunkSizeRunes)
	}
	if s.ChunkSizeRunes > 0 {
		cfg.ChunkSizeRunes = s.ChunkSizeRunes
	}
	if s.ChunkOverlapRunes < 0 {
		return fmt.Errorf("chunk_overlap_runes must be >= 0, got %d", s.ChunkOverlapRunes)
	}
	if s.ChunkOverlapRunes > 0 {
		cfg.ChunkOverlapRunes = s.ChunkOverlapRunes
	}
	if len(s.IncludeExtensions) > 0 {
		cfg.IncludeExtensions = append(cfg.IncludeExtensions, s.IncludeExtensions...)
	}
	if len(s.ExcludeExtensions) > 0 {
		cfg.ExcludeExtensions = append(cfg.ExcludeExtensions, s.ExcludeExtensions...)
	}
	if len(s.BotLogins) > 0 {
		cfg.BotLogins = append(cfg.BotLogins, s.BotLogins...)
	}
	if strings.TrimSpace(s.DurabilityProfile) != "" {
		cfg.DurabilityProfile = strings.TrimSpace(s.DurabilityProfile)
	}
	if strings.TrimSpace(s.SourceKind) != "" {
		normKind, err := NormalizeSourceKind(s.SourceKind)
		if err != nil {
			return err
		}
		cfg.SourceKind = normKind
	}
	if s.IndexPDFs != nil {
		cfg.SetIndexPDFs(*s.IndexPDFs)
	}
	if s.IndexRichDocs != nil {
		cfg.SetIndexRichDocs(*s.IndexRichDocs)
	}
	if s.MaxDocBytes < 0 {
		return fmt.Errorf("max_doc_bytes must be >= 0, got %d", s.MaxDocBytes)
	}
	if s.MaxDocBytes > 0 {
		cfg.MaxDocBytes = s.MaxDocBytes
	}
	if strings.TrimSpace(s.PDFExtractor) != "" {
		cfg.PDFExtractor = strings.TrimSpace(s.PDFExtractor)
	}
	if strings.TrimSpace(s.PDFOCR) != "" {
		normOCR := strings.ToLower(strings.TrimSpace(s.PDFOCR))
		cfg.PDFOCR = strings.TrimSpace(s.PDFOCR)
		// If a repo explicitly switches away from "cmd" without setting a new
		// pdf_ocr_cmd on the same entry, clear any inherited default pdf_ocr_cmd.
		if (normOCR == "off" || normOCR == "auto" || normOCR == "all") && strings.TrimSpace(s.PDFOCRCmd) == "" {
			cfg.PDFOCRCmd = ""
		}
	}
	if strings.TrimSpace(s.PDFOCRCmd) != "" {
		cfg.PDFOCRCmd = strings.TrimSpace(s.PDFOCRCmd)
		// If this entry specifies pdf_ocr_cmd without an explicit pdf_ocr mode,
		// infer "cmd" cleanly (overriding any inherited default like "auto").
		if strings.TrimSpace(s.PDFOCR) == "" {
			cfg.PDFOCR = "cmd"
		}
	}
	if s.PDFOCRConcurrency < 0 {
		return fmt.Errorf("pdf_ocr_concurrency must be >= 0, got %d", s.PDFOCRConcurrency)
	}
	if s.PDFOCRConcurrency > 0 {
		cfg.PDFOCRConcurrency = s.PDFOCRConcurrency
	}
	if s.PDFOCRMaxPages < 0 {
		return fmt.Errorf("pdf_ocr_max_pages must be >= 0, got %d", s.PDFOCRMaxPages)
	}
	if s.PDFOCRMaxPages > 0 {
		cfg.PDFOCRMaxPages = s.PDFOCRMaxPages
	}
	if strings.TrimSpace(s.PDFOCRTimeout) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(s.PDFOCRTimeout))
		if err != nil {
			return fmt.Errorf("parse pdf_ocr_timeout %q: %w", s.PDFOCRTimeout, err)
		}
		if d < 0 {
			return fmt.Errorf("pdf_ocr_timeout must be >= 0, got %s", d)
		}
		if d > 0 {
			cfg.PDFOCRTimeout = d
		}
	}
	if err := cfg.ValidatePDFOCR(); err != nil {
		return err
	}
	if s.PDFMaxPages < 0 {
		return fmt.Errorf("pdf_max_pages must be >= 0, got %d", s.PDFMaxPages)
	}
	if s.PDFMaxPages > 0 {
		cfg.PDFMaxPages = s.PDFMaxPages
	}
	if s.PDFMaxExtractedBytes < 0 {
		return fmt.Errorf("pdf_max_extracted_bytes must be >= 0, got %d", s.PDFMaxExtractedBytes)
	}
	if s.PDFMaxExtractedBytes > 0 {
		cfg.PDFMaxExtractedBytes = s.PDFMaxExtractedBytes
	}
	if s.PDFChunkSizeRunes < 0 {
		return fmt.Errorf("pdf_chunk_size_runes must be >= 0, got %d", s.PDFChunkSizeRunes)
	}
	if s.PDFChunkSizeRunes > 0 {
		cfg.PDFChunkSizeRunes = s.PDFChunkSizeRunes
	}
	if s.PDFChunkOverlapRunes < 0 {
		return fmt.Errorf("pdf_chunk_overlap_runes must be >= 0, got %d", s.PDFChunkOverlapRunes)
	}
	if s.PDFChunkOverlapRunes > 0 {
		cfg.PDFChunkOverlapRunes = s.PDFChunkOverlapRunes
	}
	if s.LeafPageReadCacheEntries != 0 {
		cfg.LeafPageReadCacheEntries = s.LeafPageReadCacheEntries
	}
	if s.GroupedFrameCacheEntries != 0 {
		cfg.GroupedFrameCacheEntries = s.GroupedFrameCacheEntries
	}
	if s.GroupedFrameCacheMaxBytes != 0 {
		cfg.GroupedFrameCacheMaxBytes = s.GroupedFrameCacheMaxBytes
	}
	if s.Embedding != nil {
		cfg.Embedding = cloneEmbeddingConfig(*s.Embedding)
	}
	return nil
}

func cloneEmbeddingConfig(e EmbeddingConfig) EmbeddingConfig {
	cp := e
	if len(e.BaseURLs) > 0 {
		cp.BaseURLs = append([]string(nil), e.BaseURLs...)
	}
	if len(e.ExtraOptions) > 0 {
		cp.ExtraOptions = make(map[string]string, len(e.ExtraOptions))
		for k, v := range e.ExtraOptions {
			cp.ExtraOptions[k] = v
		}
	}
	return cp
}

func mergeRepoSettings(existing, incoming RepoSettings) RepoSettings {
	merged := existing
	if incoming.DisableGitHub != nil {
		v := *incoming.DisableGitHub
		merged.DisableGitHub = &v
	}
	if incoming.DisableWatch != nil {
		v := *incoming.DisableWatch
		merged.DisableWatch = &v
	}
	if s := strings.TrimSpace(incoming.GitPollInterval); s != "" {
		merged.GitPollInterval = s
	}
	if s := strings.TrimSpace(incoming.GitRemote); s != "" {
		merged.GitRemote = s
	}
	if s := strings.TrimSpace(incoming.GitBranch); s != "" {
		merged.GitBranch = s
	}
	if s := strings.TrimSpace(incoming.GitHubPollInterval); s != "" {
		merged.GitHubPollInterval = s
	}
	if s := strings.TrimSpace(incoming.WatchDebounce); s != "" {
		merged.WatchDebounce = s
	}
	if s := strings.TrimSpace(incoming.MaintainInterval); s != "" {
		merged.MaintainInterval = s
	}
	if incoming.MaxFileBytes > 0 {
		merged.MaxFileBytes = incoming.MaxFileBytes
	}
	if incoming.ChunkSizeRunes > 0 {
		merged.ChunkSizeRunes = incoming.ChunkSizeRunes
	}
	if incoming.ChunkOverlapRunes > 0 {
		merged.ChunkOverlapRunes = incoming.ChunkOverlapRunes
	}
	if len(incoming.IncludeExtensions) > 0 {
		merged.IncludeExtensions = append([]string(nil), incoming.IncludeExtensions...)
	}
	if len(incoming.ExcludeExtensions) > 0 {
		merged.ExcludeExtensions = append([]string(nil), incoming.ExcludeExtensions...)
	}
	if len(incoming.BotLogins) > 0 {
		merged.BotLogins = append([]string(nil), incoming.BotLogins...)
	}
	if s := strings.TrimSpace(incoming.DurabilityProfile); s != "" {
		merged.DurabilityProfile = s
	}
	if s := strings.TrimSpace(incoming.SourceKind); s != "" {
		merged.SourceKind = s
	}
	if incoming.IndexPDFs != nil {
		v := *incoming.IndexPDFs
		merged.IndexPDFs = &v
	}
	if incoming.IndexRichDocs != nil {
		v := *incoming.IndexRichDocs
		merged.IndexRichDocs = &v
	}
	if incoming.MaxDocBytes > 0 {
		merged.MaxDocBytes = incoming.MaxDocBytes
	}
	if s := strings.TrimSpace(incoming.PDFExtractor); s != "" {
		merged.PDFExtractor = s
	}
	if s := strings.TrimSpace(incoming.PDFOCR); s != "" {
		merged.PDFOCR = s
	}
	if s := strings.TrimSpace(incoming.PDFOCRCmd); s != "" {
		merged.PDFOCRCmd = s
	}
	if incoming.PDFOCRConcurrency > 0 {
		merged.PDFOCRConcurrency = incoming.PDFOCRConcurrency
	}
	if incoming.PDFOCRMaxPages > 0 {
		merged.PDFOCRMaxPages = incoming.PDFOCRMaxPages
	}
	if s := strings.TrimSpace(incoming.PDFOCRTimeout); s != "" {
		merged.PDFOCRTimeout = s
	}
	if incoming.PDFMaxPages > 0 {
		merged.PDFMaxPages = incoming.PDFMaxPages
	}
	if incoming.PDFMaxExtractedBytes > 0 {
		merged.PDFMaxExtractedBytes = incoming.PDFMaxExtractedBytes
	}
	if incoming.PDFChunkSizeRunes > 0 {
		merged.PDFChunkSizeRunes = incoming.PDFChunkSizeRunes
	}
	if incoming.PDFChunkOverlapRunes > 0 {
		merged.PDFChunkOverlapRunes = incoming.PDFChunkOverlapRunes
	}
	if incoming.Embedding != nil {
		embCopy := cloneEmbeddingConfig(*incoming.Embedding)
		merged.Embedding = &embCopy
	}
	return merged
}

func mergeRepoEntry(existing, incoming RepoEntry, explicitName, explicitGH bool) RepoEntry {
	merged := existing
	merged.Path = incoming.Path
	if explicitName && strings.TrimSpace(incoming.Name) != "" {
		merged.Name = strings.TrimSpace(incoming.Name)
	} else if strings.TrimSpace(merged.Name) == "" {
		merged.Name = incoming.Name
	}
	if explicitGH && strings.TrimSpace(incoming.GitHubRepo) != "" {
		merged.GitHubRepo = strings.TrimSpace(incoming.GitHubRepo)
	} else if strings.TrimSpace(merged.GitHubRepo) == "" {
		merged.GitHubRepo = incoming.GitHubRepo
	}
	if len(incoming.Aliases) > 0 {
		merged.Aliases = append([]string(nil), incoming.Aliases...)
	}
	if s := strings.TrimSpace(incoming.DataDir); s != "" {
		merged.DataDir = s
	}
	if incoming.Pinned {
		merged.Pinned = true
	}
	if incoming.AutoManaged {
		merged.AutoManaged = true
	}
	if s := strings.TrimSpace(incoming.AddedAt); s != "" {
		merged.AddedAt = s
	}
	if s := strings.TrimSpace(incoming.AddedBy); s != "" {
		merged.AddedBy = s
	}
	merged.RepoSettings = mergeRepoSettings(existing.RepoSettings, incoming.RepoSettings)
	return merged
}

// AddRepoToRegistry loads (or creates) the registry file at registryPath,
// inserts or updates entry, and atomically saves it. When updating an existing
// entry, omitted/zero fields preserve their existing values.
func AddRepoToRegistry(registryPath string, entry RepoEntry) (RegistryConfig, RepoEntry, error) {
	absPath, err := filepath.Abs(expandHomePath(entry.Path))
	if err != nil {
		return RegistryConfig{}, RepoEntry{}, fmt.Errorf("resolve repo path: %w", err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return RegistryConfig{}, RepoEntry{}, fmt.Errorf("stat repo path %q: %w", absPath, err)
	}
	if !info.IsDir() {
		return RegistryConfig{}, RepoEntry{}, fmt.Errorf("repo path %q is not a directory", absPath)
	}
	entry.Path = absPath
	explicitGH := strings.TrimSpace(entry.GitHubRepo) != ""
	explicitName := strings.TrimSpace(entry.Name) != ""
	if !explicitGH {
		if gh, _ := DetectGitHubRepo(absPath); gh != "" {
			entry.GitHubRepo = gh
		}
	}
	if !explicitName {
		if entry.GitHubRepo != "" {
			entry.Name = entry.GitHubRepo
		} else {
			entry.Name = filepath.Base(absPath)
		}
	}
	if strings.TrimSpace(entry.DataDir) != "" {
		absData, err := filepath.Abs(expandHomePath(entry.DataDir))
		if err != nil {
			return RegistryConfig{}, RepoEntry{}, fmt.Errorf("resolve data dir: %w", err)
		}
		entry.DataDir = absData
	}

	var reg RegistryConfig
	if _, statErr := os.Stat(expandHomePath(registryPath)); statErr == nil {
		reg, err = LoadRegistry(registryPath)
		if err != nil {
			return RegistryConfig{}, RepoEntry{}, err
		}
	} else if !os.IsNotExist(statErr) {
		return RegistryConfig{}, RepoEntry{}, statErr
	}

	savedEntry := entry
	replaced := false
	for i := range reg.Repos {
		if strings.EqualFold(reg.Repos[i].Name, entry.Name) || filepath.Clean(expandHomePath(reg.Repos[i].Path)) == filepath.Clean(entry.Path) {
			savedEntry = mergeRepoEntry(reg.Repos[i], entry, explicitName, explicitGH)
			reg.Repos[i] = savedEntry
			replaced = true
			break
		}
	}
	if !replaced {
		reg.Repos = append(reg.Repos, savedEntry)
	}

	// Validate the resulting registry before persisting.
	if _, _, _, err := ResolveRepoConfigs(reg, registryPath); err != nil {
		return RegistryConfig{}, RepoEntry{}, err
	}
	if err := SaveRegistry(registryPath, reg); err != nil {
		return RegistryConfig{}, RepoEntry{}, err
	}
	return reg, savedEntry, nil
}

// RemoveRepoFromRegistry removes a repo entry matching name (case-insensitive)
// or path from registryPath and atomically saves the file.
func RemoveRepoFromRegistry(registryPath, nameOrPath string) (RegistryConfig, string, error) {
	target := strings.TrimSpace(nameOrPath)
	if target == "" {
		return RegistryConfig{}, "", errors.New("repo name or path is required")
	}
	reg, err := LoadRegistry(registryPath)
	if err != nil {
		return RegistryConfig{}, "", err
	}
	absTarget, _ := filepath.Abs(expandHomePath(target))
	removed := ""
	kept := make([]RepoEntry, 0, len(reg.Repos))
	for _, r := range reg.Repos {
		if removed == "" && (strings.EqualFold(r.Name, target) || (absTarget != "" && filepath.Clean(expandHomePath(r.Path)) == filepath.Clean(absTarget))) {
			removed = r.Name
			if removed == "" {
				removed = r.Path
			}
			continue
		}
		kept = append(kept, r)
	}
	if removed == "" {
		return RegistryConfig{}, "", fmt.Errorf("repo %q not found in %s", nameOrPath, registryPath)
	}
	reg.Repos = kept
	if err := SaveRegistry(registryPath, reg); err != nil {
		return RegistryConfig{}, "", err
	}
	return reg, removed, nil
}

// ParseRegistryTOML parses a strict TOML subset supporting RegistryConfig:
// top-level keys (socket_path, http_addr), [defaults], [defaults.embedding],
// [[repos]], and [repos.embedding]. Zero external dependencies.
func ParseRegistryTOML(src string) (RegistryConfig, error) {
	var reg RegistryConfig
	section := "root"
	curRepoIdx := -1

	lines := strings.Split(src, "\n")
	for lineIdx := 0; lineIdx < len(lines); lineIdx++ {
		lineNo := lineIdx + 1
		line := strings.TrimSpace(stripTOMLComment(lines[lineIdx]))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]") {
			hdr := strings.TrimSpace(line[2 : len(line)-2])
			switch hdr {
			case "repos", "sources":
				reg.Repos = append(reg.Repos, RepoEntry{})
				curRepoIdx = len(reg.Repos) - 1
				section = "repo"
			default:
				return RegistryConfig{}, fmt.Errorf("line %d: unsupported array table [[%s]]", lineNo, hdr)
			}
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			hdr := strings.TrimSpace(line[1 : len(line)-1])
			switch hdr {
			case "tls":
				section = "tls"
				if reg.TLS == nil {
					reg.TLS = &TLSConfig{}
				}
			case "objstore":
				section = "objstore"
				if reg.ObjStore == nil {
					reg.ObjStore = &ObjStoreConfig{}
				}
			case "github_auth":
				section = "github_auth"
				if reg.GitHubAuth == nil {
					reg.GitHubAuth = &GitHubAuthConfig{}
				}
			case "auto_review":
				section = "auto_review"
				if reg.AutoReview == nil {
					reg.AutoReview = &AutoReviewConfig{}
				}
			case "alerts":
				section = "alerts"
				if reg.Alerts == nil {
					reg.Alerts = &AlertsConfig{}
				}
			case "defaults":
				section = "defaults"
			case "defaults.embedding":
				section = "defaults.embedding"
				if reg.Defaults.Embedding == nil {
					reg.Defaults.Embedding = &EmbeddingConfig{Normalize: true}
				}
			case "repos.embedding", "sources.embedding":
				if curRepoIdx < 0 {
					return RegistryConfig{}, fmt.Errorf("line %d: [%s] must follow a [[repos]] or [[sources]] section", lineNo, hdr)
				}
				section = "repo.embedding"
				if reg.Repos[curRepoIdx].Embedding == nil {
					reg.Repos[curRepoIdx].Embedding = &EmbeddingConfig{Normalize: true}
				}
			default:
				return RegistryConfig{}, fmt.Errorf("line %d: unsupported table [%s]", lineNo, hdr)
			}
			continue
		}

		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return RegistryConfig{}, fmt.Errorf("line %d: expected key = value", lineNo)
		}
		key := strings.TrimSpace(line[:eq])
		valRaw := strings.TrimSpace(line[eq+1:])
		if strings.HasPrefix(valRaw, "[") && !strings.HasSuffix(valRaw, "]") {
			var b strings.Builder
			b.WriteString(valRaw)
			closed := false
			for lineIdx+1 < len(lines) {
				lineIdx++
				next := strings.TrimSpace(stripTOMLComment(lines[lineIdx]))
				if next == "" {
					continue
				}
				b.WriteByte(' ')
				b.WriteString(next)
				if strings.HasSuffix(next, "]") {
					closed = true
					break
				}
			}
			if !closed {
				return RegistryConfig{}, fmt.Errorf("line %d: unterminated array for key %q", lineNo, key)
			}
			valRaw = b.String()
		}

		switch section {
		case "root":
			if err := setRootTOMLKey(&reg, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "tls":
			if err := setTLSTOMLKey(reg.TLS, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "objstore":
			if err := setObjStoreTOMLKey(reg.ObjStore, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "github_auth":
			if err := setGitHubAuthTOMLKey(reg.GitHubAuth, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "auto_review":
			if err := setAutoReviewTOMLKey(reg.AutoReview, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "alerts":
			if err := setAlertsTOMLKey(reg.Alerts, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "defaults":
			if err := setSettingsTOMLKey(&reg.Defaults, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "defaults.embedding":
			if err := setEmbeddingTOMLKey(reg.Defaults.Embedding, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "repo":
			if curRepoIdx < 0 {
				return RegistryConfig{}, fmt.Errorf("line %d: key %q outside [[repos]]", lineNo, key)
			}
			if err := setRepoTOMLKey(&reg.Repos[curRepoIdx], key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		case "repo.embedding":
			if curRepoIdx < 0 {
				return RegistryConfig{}, fmt.Errorf("line %d: key %q outside [[repos]]", lineNo, key)
			}
			if err := setEmbeddingTOMLKey(reg.Repos[curRepoIdx].Embedding, key, valRaw); err != nil {
				return RegistryConfig{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
		}
	}
	return reg, nil
}

func setRootTOMLKey(reg *RegistryConfig, key, valRaw string) error {
	switch key {
	case "socket_path":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("socket_path: %w", err)
		}
		reg.SocketPath = v
	case "http_addr":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("http_addr: %w", err)
		}
		reg.HTTPAddr = v
	case "default_repo":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("default_repo: %w", err)
		}
		reg.DefaultRepo = v
	case "managed_mirrors_dir":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("managed_mirrors_dir: %w", err)
		}
		reg.ManagedMirrorsDir = v
	case "managed_data_dir":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("managed_data_dir: %w", err)
		}
		reg.ManagedDataDir = v
	case "control_db_dir":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("control_db_dir: %w", err)
		}
		reg.ControlDBDir = v
	case "traces_db_dir":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("traces_db_dir: %w", err)
		}
		reg.TracesDBDir = v
	case "disable_traces_db":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("disable_traces_db: %w", err)
		}
		reg.DisableTracesDB = v
	case "otlp_http":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("otlp_http: %w", err)
		}
		reg.OTLPHTTP = v
	case "enable_pprof":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("enable_pprof: %w", err)
		}
		reg.EnablePprof = v
	case "allow_repo_admin":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("allow_repo_admin: %w", err)
		}
		reg.AllowRepoAdmin = v
	case "repo_idle_ttl":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("repo_idle_ttl: %w", err)
		}
		reg.RepoIdleTTL = v
	case "max_managed_repos":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("max_managed_repos: %w", err)
		}
		reg.MaxManagedRepos = int(v)
	case "max_concurrent_maintenance":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("max_concurrent_maintenance: %w", err)
		}
		reg.MaxConcurrentMaintenance = int(v)
	case "lexical_first_backfill":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("lexical_first_backfill: %w", err)
		}
		reg.LexicalFirstBackfill = &v
	default:
		return fmt.Errorf("unknown top-level key %q", key)
	}
	return nil
}

func setRepoTOMLKey(r *RepoEntry, key, valRaw string) error {
	switch key {
	case "name":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("name: %w", err)
		}
		r.Name = v
	case "path":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("path: %w", err)
		}
		r.Path = v
	case "github_repo":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("github_repo: %w", err)
		}
		r.GitHubRepo = v
	case "aliases":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("aliases: %w", err)
		}
		r.Aliases = v
	case "data_dir":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("data_dir: %w", err)
		}
		r.DataDir = v
	case "pinned":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("pinned: %w", err)
		}
		r.Pinned = v
	case "auto_managed":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("auto_managed: %w", err)
		}
		r.AutoManaged = v
	case "added_at":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("added_at: %w", err)
		}
		r.AddedAt = v
	case "added_by":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("added_by: %w", err)
		}
		r.AddedBy = v
	default:
		return setSettingsTOMLKey(&r.RepoSettings, key, valRaw)
	}
	return nil
}

func setSettingsTOMLKey(s *RepoSettings, key, valRaw string) error {
	switch key {
	case "disable_github", "no_github":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.DisableGitHub = &v
	case "disable_watch", "no_watch":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.DisableWatch = &v
	case "git_poll_interval", "git_poll":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.GitPollInterval = v
	case "git_remote":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.GitRemote = v
	case "git_branch":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.GitBranch = v
	case "github_poll_interval", "gh_poll":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.GitHubPollInterval = v
	case "watch_debounce":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.WatchDebounce = v
	case "maintain_interval":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.MaintainInterval = v
	case "max_file_bytes":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.MaxFileBytes = v
	case "chunk_size_runes", "chunk_size":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.ChunkSizeRunes = int(v)
	case "chunk_overlap_runes", "chunk_overlap":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.ChunkOverlapRunes = int(v)
	case "include_extensions":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.IncludeExtensions = v
	case "exclude_extensions":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.ExcludeExtensions = v
	case "bot_logins":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.BotLogins = v
	case "durability_profile":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.DurabilityProfile = v
	case "source_kind":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.SourceKind = v
	case "index_pdfs":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.IndexPDFs = &v
	case "index_rich_docs":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.IndexRichDocs = &v
	case "max_doc_bytes":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.MaxDocBytes = v
	case "pdf_extractor":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFExtractor = v
	case "pdf_ocr":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFOCR = v
	case "pdf_ocr_cmd":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFOCRCmd = v
	case "pdf_ocr_concurrency":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFOCRConcurrency = int(v)
	case "pdf_ocr_max_pages":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFOCRMaxPages = int(v)
	case "pdf_ocr_timeout":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFOCRTimeout = v
	case "pdf_max_pages":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFMaxPages = int(v)
	case "pdf_max_extracted_bytes":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFMaxExtractedBytes = v
	case "pdf_chunk_size_runes", "pdf_chunk_size":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFChunkSizeRunes = int(v)
	case "pdf_chunk_overlap_runes", "pdf_chunk_overlap":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.PDFChunkOverlapRunes = int(v)
	case "leaf_page_read_cache_entries":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.LeafPageReadCacheEntries = int(v)
	case "grouped_frame_cache_entries":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.GroupedFrameCacheEntries = int(v)
	case "grouped_frame_cache_max_bytes":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		s.GroupedFrameCacheMaxBytes = v
	default:
		return fmt.Errorf("unknown key %q", key)
	}
	return nil
}

func setEmbeddingTOMLKey(e *EmbeddingConfig, key, valRaw string) error {
	switch key {
	case "preset":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("preset: %w", err)
		}
		e.Preset = v
	case "provider":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("provider: %w", err)
		}
		e.Provider = v
	case "managed":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("managed: %w", err)
		}
		e.Managed = v
	case "idle_ttl":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("idle_ttl: %w", err)
		}
		e.IdleTTL = v
	case "dimensions":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("dimensions: %w", err)
		}
		e.Dimensions = int(v)
	case "base_url":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("base_url: %w", err)
		}
		e.BaseURL = v
	case "base_urls":
		v, err := parseTOMLStringArray(valRaw)
		if err != nil {
			return fmt.Errorf("base_urls: %w", err)
		}
		e.BaseURLs = v
	case "failover_cooldown":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("failover_cooldown: %w", err)
		}
		e.FailoverCooldown = v
	case "model":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("model: %w", err)
		}
		e.Model = v
	case "api_key_env":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("api_key_env: %w", err)
		}
		e.APIKeyEnv = v
	case "batch_size":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("batch_size: %w", err)
		}
		e.BatchSize = int(v)
	case "normalize":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("normalize: %w", err)
		}
		e.Normalize = v
	case "send_dimensions":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("send_dimensions: %w", err)
		}
		e.SendDimensions = v
	case "encoding_format":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("encoding_format: %w", err)
		}
		e.EncodingFormat = v
	case "vector_mode":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("vector_mode: %w", err)
		}
		e.VectorMode = v
	case "max_context_tokens":
		v, err := parseTOMLInt64(valRaw)
		if err != nil {
			return fmt.Errorf("max_context_tokens: %w", err)
		}
		e.MaxContextTokens = int(v)
	case "query_prefix":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("query_prefix: %w", err)
		}
		e.QueryPrefix = v
	default:
		return fmt.Errorf("unknown embedding key %q", key)
	}
	return nil
}

func stripTOMLComment(line string) string {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return line[:i]
		}
	}
	return line
}

func parseTOMLString(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return strconv.Unquote(raw)
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		inner := raw[1 : len(raw)-1]
		if strings.ContainsRune(inner, '\'') {
			return "", fmt.Errorf("single-quoted TOML string must not contain internal quotes: %q", raw)
		}
		return inner, nil
	}
	return "", fmt.Errorf("expected quoted string, got %q", raw)
}

func parseTOMLBool(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("expected true or false, got %q", raw)
	}
}

func parseTOMLInt64(raw string) (int64, error) {
	clean := strings.ReplaceAll(strings.TrimSpace(raw), "_", "")
	return strconv.ParseInt(clean, 10, 64)
}

func parseTOMLStringArray(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return nil, fmt.Errorf("expected string array [...], got %q", raw)
	}
	inner := strings.TrimSpace(raw[1 : len(raw)-1])
	if inner == "" {
		return nil, nil
	}
	var out []string
	var cur strings.Builder
	inDouble := false
	inSingle := false
	escaped := false
	flush := func(allowEmpty bool) error {
		tok := strings.TrimSpace(cur.String())
		cur.Reset()
		if tok == "" {
			if allowEmpty {
				return nil
			}
			return errors.New("empty element in string array")
		}
		s, err := parseTOMLString(tok)
		if err != nil {
			return err
		}
		out = append(out, s)
		return nil
	}
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if inDouble {
			cur.WriteByte(c)
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(c)
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
			cur.WriteByte(c)
		case '\'':
			inSingle = true
			cur.WriteByte(c)
		case ',':
			if err := flush(false); err != nil {
				return nil, err
			}
		default:
			cur.WriteByte(c)
		}
	}
	if inDouble || inSingle {
		return nil, errors.New("unterminated string in array")
	}
	// Allow trailing comma (e.g. ["a", "b",]) while rejecting ["a", , "b"].
	if err := flush(true); err != nil {
		return nil, err
	}
	return out, nil
}

// FormatRegistryTOML renders reg as clean, deterministic TOML.
func FormatRegistryTOML(reg RegistryConfig) string {
	var b strings.Builder
	if strings.TrimSpace(reg.SocketPath) != "" {
		fmt.Fprintf(&b, "socket_path = %s\n", strconv.Quote(reg.SocketPath))
	}
	if strings.TrimSpace(reg.HTTPAddr) != "" {
		fmt.Fprintf(&b, "http_addr = %s\n", strconv.Quote(reg.HTTPAddr))
	}
	if strings.TrimSpace(reg.DefaultRepo) != "" {
		fmt.Fprintf(&b, "default_repo = %s\n", strconv.Quote(reg.DefaultRepo))
	}
	if strings.TrimSpace(reg.ManagedMirrorsDir) != "" {
		fmt.Fprintf(&b, "managed_mirrors_dir = %s\n", strconv.Quote(reg.ManagedMirrorsDir))
	}
	if strings.TrimSpace(reg.ManagedDataDir) != "" {
		fmt.Fprintf(&b, "managed_data_dir = %s\n", strconv.Quote(reg.ManagedDataDir))
	}
	if strings.TrimSpace(reg.ControlDBDir) != "" {
		fmt.Fprintf(&b, "control_db_dir = %s\n", strconv.Quote(reg.ControlDBDir))
	}
	if strings.TrimSpace(reg.TracesDBDir) != "" {
		fmt.Fprintf(&b, "traces_db_dir = %s\n", strconv.Quote(reg.TracesDBDir))
	}
	if reg.DisableTracesDB {
		fmt.Fprintf(&b, "disable_traces_db = true\n")
	}
	if reg.OTLPHTTP {
		fmt.Fprintf(&b, "otlp_http = true\n")
	}
	if reg.EnablePprof {
		fmt.Fprintf(&b, "enable_pprof = true\n")
	}
	if reg.AllowRepoAdmin {
		fmt.Fprintf(&b, "allow_repo_admin = true\n")
	}
	if strings.TrimSpace(reg.RepoIdleTTL) != "" {
		fmt.Fprintf(&b, "repo_idle_ttl = %s\n", strconv.Quote(reg.RepoIdleTTL))
	}
	if reg.MaxManagedRepos > 0 {
		fmt.Fprintf(&b, "max_managed_repos = %d\n", reg.MaxManagedRepos)
	}
	if reg.MaxConcurrentMaintenance > 0 {
		fmt.Fprintf(&b, "max_concurrent_maintenance = %d\n", reg.MaxConcurrentMaintenance)
	}
	if reg.LexicalFirstBackfill != nil {
		fmt.Fprintf(&b, "lexical_first_backfill = %t\n", *reg.LexicalFirstBackfill)
	}
	if reg.TLS != nil && reg.TLS.Configured() {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[tls]\n")
		writeTLSTOML(&b, *reg.TLS)
	}
	if reg.ObjStore != nil {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[objstore]\n")
		writeObjStoreTOML(&b, *reg.ObjStore)
	}
	if reg.GitHubAuth != nil {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[github_auth]\n")
		writeGitHubAuthTOML(&b, *reg.GitHubAuth)
	}
	if reg.AutoReview != nil {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[auto_review]\n")
		writeAutoReviewTOML(&b, *reg.AutoReview)
	}
	if reg.Alerts != nil {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[alerts]\n")
		writeAlertsTOML(&b, *reg.Alerts)
	}
	if hasAnySettings(reg.Defaults) {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[defaults]\n")
		writeSettingsTOML(&b, reg.Defaults)
		if reg.Defaults.Embedding != nil {
			b.WriteString("\n[defaults.embedding]\n")
			writeEmbeddingTOML(&b, *reg.Defaults.Embedding)
		}
	}
	for _, r := range reg.Repos {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("[[repos]]\n")
		if strings.TrimSpace(r.Name) != "" {
			fmt.Fprintf(&b, "name = %s\n", strconv.Quote(r.Name))
		}
		fmt.Fprintf(&b, "path = %s\n", strconv.Quote(r.Path))
		if strings.TrimSpace(r.GitHubRepo) != "" {
			fmt.Fprintf(&b, "github_repo = %s\n", strconv.Quote(r.GitHubRepo))
		}
		if len(r.Aliases) > 0 {
			fmt.Fprintf(&b, "aliases = %s\n", formatTOMLStringArray(r.Aliases))
		}
		if strings.TrimSpace(r.DataDir) != "" {
			fmt.Fprintf(&b, "data_dir = %s\n", strconv.Quote(r.DataDir))
		}
		if r.Pinned {
			fmt.Fprintf(&b, "pinned = true\n")
		}
		if r.AutoManaged {
			fmt.Fprintf(&b, "auto_managed = true\n")
		}
		if strings.TrimSpace(r.AddedAt) != "" {
			fmt.Fprintf(&b, "added_at = %s\n", strconv.Quote(r.AddedAt))
		}
		if strings.TrimSpace(r.AddedBy) != "" {
			fmt.Fprintf(&b, "added_by = %s\n", strconv.Quote(r.AddedBy))
		}
		writeSettingsTOML(&b, r.RepoSettings)
		if r.Embedding != nil {
			b.WriteString("\n[repos.embedding]\n")
			writeEmbeddingTOML(&b, *r.Embedding)
		}
	}
	return b.String()
}

func hasAnySettings(s RepoSettings) bool {
	return s.DisableGitHub != nil ||
		s.DisableWatch != nil ||
		strings.TrimSpace(s.GitPollInterval) != "" ||
		strings.TrimSpace(s.GitRemote) != "" ||
		strings.TrimSpace(s.GitBranch) != "" ||
		strings.TrimSpace(s.GitHubPollInterval) != "" ||
		strings.TrimSpace(s.WatchDebounce) != "" ||
		strings.TrimSpace(s.MaintainInterval) != "" ||
		s.MaxFileBytes > 0 ||
		s.ChunkSizeRunes > 0 ||
		s.ChunkOverlapRunes > 0 ||
		len(s.IncludeExtensions) > 0 ||
		len(s.ExcludeExtensions) > 0 ||
		len(s.BotLogins) > 0 ||
		strings.TrimSpace(s.DurabilityProfile) != "" ||
		strings.TrimSpace(s.SourceKind) != "" ||
		s.IndexPDFs != nil ||
		s.IndexRichDocs != nil ||
		s.MaxDocBytes > 0 ||
		strings.TrimSpace(s.PDFExtractor) != "" ||
		strings.TrimSpace(s.PDFOCR) != "" ||
		strings.TrimSpace(s.PDFOCRCmd) != "" ||
		s.PDFOCRConcurrency > 0 ||
		s.PDFOCRMaxPages > 0 ||
		strings.TrimSpace(s.PDFOCRTimeout) != "" ||
		s.PDFMaxPages > 0 ||
		s.PDFMaxExtractedBytes > 0 ||
		s.PDFChunkSizeRunes > 0 ||
		s.PDFChunkOverlapRunes > 0 ||
		s.LeafPageReadCacheEntries != 0 ||
		s.GroupedFrameCacheEntries != 0 ||
		s.GroupedFrameCacheMaxBytes != 0 ||
		s.Embedding != nil
}

func writeSettingsTOML(b *strings.Builder, s RepoSettings) {
	if s.DisableGitHub != nil {
		fmt.Fprintf(b, "disable_github = %t\n", *s.DisableGitHub)
	}
	if s.DisableWatch != nil {
		fmt.Fprintf(b, "disable_watch = %t\n", *s.DisableWatch)
	}
	if strings.TrimSpace(s.GitPollInterval) != "" {
		fmt.Fprintf(b, "git_poll_interval = %s\n", strconv.Quote(s.GitPollInterval))
	}
	if strings.TrimSpace(s.GitRemote) != "" {
		fmt.Fprintf(b, "git_remote = %s\n", strconv.Quote(s.GitRemote))
	}
	if strings.TrimSpace(s.GitBranch) != "" {
		fmt.Fprintf(b, "git_branch = %s\n", strconv.Quote(s.GitBranch))
	}
	if strings.TrimSpace(s.GitHubPollInterval) != "" {
		fmt.Fprintf(b, "github_poll_interval = %s\n", strconv.Quote(s.GitHubPollInterval))
	}
	if strings.TrimSpace(s.WatchDebounce) != "" {
		fmt.Fprintf(b, "watch_debounce = %s\n", strconv.Quote(s.WatchDebounce))
	}
	if strings.TrimSpace(s.MaintainInterval) != "" {
		fmt.Fprintf(b, "maintain_interval = %s\n", strconv.Quote(s.MaintainInterval))
	}
	if s.MaxFileBytes > 0 {
		fmt.Fprintf(b, "max_file_bytes = %d\n", s.MaxFileBytes)
	}
	if s.ChunkSizeRunes > 0 {
		fmt.Fprintf(b, "chunk_size_runes = %d\n", s.ChunkSizeRunes)
	}
	if s.ChunkOverlapRunes > 0 {
		fmt.Fprintf(b, "chunk_overlap_runes = %d\n", s.ChunkOverlapRunes)
	}
	if len(s.IncludeExtensions) > 0 {
		fmt.Fprintf(b, "include_extensions = %s\n", formatTOMLStringArray(s.IncludeExtensions))
	}
	if len(s.ExcludeExtensions) > 0 {
		fmt.Fprintf(b, "exclude_extensions = %s\n", formatTOMLStringArray(s.ExcludeExtensions))
	}
	if len(s.BotLogins) > 0 {
		fmt.Fprintf(b, "bot_logins = %s\n", formatTOMLStringArray(s.BotLogins))
	}
	if strings.TrimSpace(s.DurabilityProfile) != "" {
		fmt.Fprintf(b, "durability_profile = %s\n", strconv.Quote(s.DurabilityProfile))
	}
	if strings.TrimSpace(s.SourceKind) != "" {
		fmt.Fprintf(b, "source_kind = %s\n", strconv.Quote(s.SourceKind))
	}
	if s.IndexPDFs != nil {
		fmt.Fprintf(b, "index_pdfs = %t\n", *s.IndexPDFs)
	}
	if s.IndexRichDocs != nil {
		fmt.Fprintf(b, "index_rich_docs = %t\n", *s.IndexRichDocs)
	}
	if s.MaxDocBytes > 0 {
		fmt.Fprintf(b, "max_doc_bytes = %d\n", s.MaxDocBytes)
	}
	if strings.TrimSpace(s.PDFExtractor) != "" {
		fmt.Fprintf(b, "pdf_extractor = %s\n", strconv.Quote(s.PDFExtractor))
	}
	if strings.TrimSpace(s.PDFOCR) != "" {
		fmt.Fprintf(b, "pdf_ocr = %s\n", strconv.Quote(s.PDFOCR))
	}
	if strings.TrimSpace(s.PDFOCRCmd) != "" {
		fmt.Fprintf(b, "pdf_ocr_cmd = %s\n", strconv.Quote(s.PDFOCRCmd))
	}
	if s.PDFOCRConcurrency > 0 {
		fmt.Fprintf(b, "pdf_ocr_concurrency = %d\n", s.PDFOCRConcurrency)
	}
	if s.PDFOCRMaxPages > 0 {
		fmt.Fprintf(b, "pdf_ocr_max_pages = %d\n", s.PDFOCRMaxPages)
	}
	if strings.TrimSpace(s.PDFOCRTimeout) != "" {
		fmt.Fprintf(b, "pdf_ocr_timeout = %s\n", strconv.Quote(s.PDFOCRTimeout))
	}
	if s.PDFMaxPages > 0 {
		fmt.Fprintf(b, "pdf_max_pages = %d\n", s.PDFMaxPages)
	}
	if s.PDFMaxExtractedBytes > 0 {
		fmt.Fprintf(b, "pdf_max_extracted_bytes = %d\n", s.PDFMaxExtractedBytes)
	}
	if s.PDFChunkSizeRunes > 0 {
		fmt.Fprintf(b, "pdf_chunk_size_runes = %d\n", s.PDFChunkSizeRunes)
	}
	if s.PDFChunkOverlapRunes > 0 {
		fmt.Fprintf(b, "pdf_chunk_overlap_runes = %d\n", s.PDFChunkOverlapRunes)
	}
	if s.LeafPageReadCacheEntries != 0 {
		fmt.Fprintf(b, "leaf_page_read_cache_entries = %d\n", s.LeafPageReadCacheEntries)
	}
	if s.GroupedFrameCacheEntries != 0 {
		fmt.Fprintf(b, "grouped_frame_cache_entries = %d\n", s.GroupedFrameCacheEntries)
	}
	if s.GroupedFrameCacheMaxBytes != 0 {
		fmt.Fprintf(b, "grouped_frame_cache_max_bytes = %d\n", s.GroupedFrameCacheMaxBytes)
	}
}

func writeEmbeddingTOML(b *strings.Builder, e EmbeddingConfig) {
	if strings.TrimSpace(e.Preset) != "" {
		fmt.Fprintf(b, "preset = %s\n", strconv.Quote(strings.TrimSpace(e.Preset)))
	}
	if strings.TrimSpace(e.Provider) != "" {
		fmt.Fprintf(b, "provider = %s\n", strconv.Quote(strings.TrimSpace(e.Provider)))
	}
	if e.Managed {
		fmt.Fprintf(b, "managed = %t\n", e.Managed)
	}
	if strings.TrimSpace(e.IdleTTL) != "" {
		fmt.Fprintf(b, "idle_ttl = %s\n", strconv.Quote(strings.TrimSpace(e.IdleTTL)))
	}
	if e.Dimensions > 0 {
		fmt.Fprintf(b, "dimensions = %d\n", e.Dimensions)
	}
	if strings.TrimSpace(e.BaseURL) != "" {
		fmt.Fprintf(b, "base_url = %s\n", strconv.Quote(e.BaseURL))
	}
	if len(e.BaseURLs) > 0 {
		fmt.Fprintf(b, "base_urls = %s\n", formatTOMLOrderedStringArray(e.BaseURLs))
	}
	if strings.TrimSpace(e.FailoverCooldown) != "" {
		fmt.Fprintf(b, "failover_cooldown = %s\n", strconv.Quote(strings.TrimSpace(e.FailoverCooldown)))
	}
	if strings.TrimSpace(e.Model) != "" {
		fmt.Fprintf(b, "model = %s\n", strconv.Quote(e.Model))
	}
	if strings.TrimSpace(e.APIKeyEnv) != "" {
		fmt.Fprintf(b, "api_key_env = %s\n", strconv.Quote(e.APIKeyEnv))
	}
	if e.BatchSize > 0 {
		fmt.Fprintf(b, "batch_size = %d\n", e.BatchSize)
	}
	fmt.Fprintf(b, "normalize = %t\n", e.Normalize)
	if e.SendDimensions {
		fmt.Fprintf(b, "send_dimensions = %t\n", e.SendDimensions)
	}
	if strings.TrimSpace(e.EncodingFormat) != "" {
		fmt.Fprintf(b, "encoding_format = %s\n", strconv.Quote(e.EncodingFormat))
	}
	if strings.TrimSpace(e.VectorMode) != "" {
		fmt.Fprintf(b, "vector_mode = %s\n", strconv.Quote(e.VectorMode))
	}
	if e.MaxContextTokens > 0 {
		fmt.Fprintf(b, "max_context_tokens = %d\n", e.MaxContextTokens)
	}
	if strings.TrimSpace(e.QueryPrefix) != "" {
		fmt.Fprintf(b, "query_prefix = %s\n", strconv.Quote(e.QueryPrefix))
	}
}

func formatTOMLStringArray(items []string) string {
	sorted := append([]string(nil), items...)
	sort.Strings(sorted)
	return formatTOMLOrderedStringArray(sorted)
}

func formatTOMLOrderedStringArray(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func decodeTLSConfigJSON(data []byte) (*TLSConfig, error) {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var t TLSConfig
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "cert_file":
			t.CertFile, fErr = jsoncodec.String(val, dt, &scratch)
		case "key_file":
			t.KeyFile, fErr = jsoncodec.String(val, dt, &scratch)
		case "client_ca_file":
			t.ClientCAFile, fErr = jsoncodec.String(val, dt, &scratch)
		case "require_client_cert":
			t.RequireClientCert, fErr = jsoncodec.Bool(val, dt)
		case "min_version":
			t.MinVersion, fErr = jsoncodec.String(val, dt, &scratch)
		default:
			fErr = fmt.Errorf("unknown tls key %q", string(key))
		}
		return fErr
	})
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func setTLSTOMLKey(t *TLSConfig, key, valRaw string) error {
	switch key {
	case "cert_file":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("tls.cert_file: %w", err)
		}
		t.CertFile = v
	case "key_file":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("tls.key_file: %w", err)
		}
		t.KeyFile = v
	case "client_ca_file":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("tls.client_ca_file: %w", err)
		}
		t.ClientCAFile = v
	case "require_client_cert":
		v, err := parseTOMLBool(valRaw)
		if err != nil {
			return fmt.Errorf("tls.require_client_cert: %w", err)
		}
		t.RequireClientCert = v
	case "min_version":
		v, err := parseTOMLString(valRaw)
		if err != nil {
			return fmt.Errorf("tls.min_version: %w", err)
		}
		t.MinVersion = v
	default:
		return fmt.Errorf("unknown tls key %q", key)
	}
	return nil
}

func writeTLSTOML(b *strings.Builder, t TLSConfig) {
	if strings.TrimSpace(t.CertFile) != "" {
		fmt.Fprintf(b, "cert_file = %s\n", strconv.Quote(t.CertFile))
	}
	if strings.TrimSpace(t.KeyFile) != "" {
		fmt.Fprintf(b, "key_file = %s\n", strconv.Quote(t.KeyFile))
	}
	if strings.TrimSpace(t.ClientCAFile) != "" {
		fmt.Fprintf(b, "client_ca_file = %s\n", strconv.Quote(t.ClientCAFile))
	}
	if t.RequireClientCert {
		fmt.Fprintf(b, "require_client_cert = true\n")
	}
	if strings.TrimSpace(t.MinVersion) != "" {
		fmt.Fprintf(b, "min_version = %s\n", strconv.Quote(t.MinVersion))
	}
}
