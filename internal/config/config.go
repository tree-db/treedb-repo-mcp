package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	EncodingFormatFloat  = "float"
	EncodingFormatBase64 = "base64"

	VectorModeQuantizedRerank = "quantized_rerank"
	VectorModeExact           = "exact"

	DurabilityProfileAuto              = "auto"
	DurabilityProfileCommandWALDurable = "command_wal_durable"
	DurabilityProfileNoWALFast         = "no_wal_fast"

	DefaultOpenAICompatBatchSize = 128
)

// EmbeddingConfig selects an optional semantic embedding backend registered in
// TreeDB/collections/embedding (for example "openai_compat" or "hashing").
// When Provider is empty, treedb-repo-mcp runs full-text BM25F + phrase/proximity
// search with zero external model dependencies.
type EmbeddingConfig struct {
	Preset           string            `json:"preset,omitempty"`
	Provider         string            `json:"provider,omitempty"`
	Managed          bool              `json:"managed,omitempty"`
	IdleTTL          string            `json:"idle_ttl,omitempty"`
	Dimensions       int               `json:"dimensions,omitempty"`
	BaseURL          string            `json:"base_url,omitempty"`
	Model            string            `json:"model,omitempty"`
	APIKeyEnv        string            `json:"api_key_env,omitempty"`
	BatchSize        int               `json:"batch_size,omitempty"`
	Normalize        bool              `json:"normalize,omitempty"`
	SendDimensions   bool              `json:"send_dimensions,omitempty"`
	EncodingFormat   string            `json:"encoding_format,omitempty"`
	VectorMode       string            `json:"vector_mode,omitempty"`
	MaxContextTokens int               `json:"max_context_tokens,omitempty"`
	QueryPrefix      string            `json:"query_prefix,omitempty"`
	ExtraOptions     map[string]string `json:"extra_options,omitempty"`
}

// Enabled reports whether semantic vector indexing and hybrid RRF search are configured.
func (e EmbeddingConfig) Enabled() bool {
	return strings.TrimSpace(e.Provider) != "" && e.Dimensions > 0
}

// EffectiveEncodingFormat returns the normalized HTTP wire encoding format ("float" or "base64").
func (e EmbeddingConfig) EffectiveEncodingFormat() string {
	if strings.EqualFold(strings.TrimSpace(e.EncodingFormat), EncodingFormatBase64) {
		return EncodingFormatBase64
	}
	return EncodingFormatFloat
}

// EffectiveVectorMode returns the normalized default vector query mode ("quantized_rerank" or "exact").
func (e EmbeddingConfig) EffectiveVectorMode() string {
	if strings.EqualFold(strings.TrimSpace(e.VectorMode), VectorModeExact) {
		return VectorModeExact
	}
	return VectorModeQuantizedRerank
}

// Validate rejects partially or invalidly configured embedding settings.
func (e EmbeddingConfig) Validate() error {
	if strings.TrimSpace(e.Provider) != "" && e.Dimensions <= 0 {
		return fmt.Errorf("embedding provider %q requires positive --embed-dims", e.Provider)
	}
	if e.MaxContextTokens < 0 {
		return fmt.Errorf("embedding max_context_tokens must be >= 0, got %d", e.MaxContextTokens)
	}
	if strings.TrimSpace(e.IdleTTL) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(e.IdleTTL))
		if err != nil {
			return fmt.Errorf("invalid embedding idle_ttl %q: %w", e.IdleTTL, err)
		}
		if d < 0 {
			return fmt.Errorf("embedding idle_ttl must be >= 0, got %q", e.IdleTTL)
		}
	}
	switch strings.ToLower(strings.TrimSpace(e.EncodingFormat)) {
	case "", EncodingFormatFloat, EncodingFormatBase64:
	default:
		return fmt.Errorf("unsupported embedding encoding_format %q (want %q or %q)", e.EncodingFormat, EncodingFormatFloat, EncodingFormatBase64)
	}
	switch strings.ToLower(strings.TrimSpace(e.VectorMode)) {
	case "", VectorModeQuantizedRerank, VectorModeExact:
	default:
		return fmt.Errorf("unsupported embedding vector_mode %q (want %q or %q)", e.VectorMode, VectorModeQuantizedRerank, VectorModeExact)
	}
	return nil
}

// Fingerprint returns a deterministic identifier of all embedding parameters
// that affect generated vector values or query/corpus vector compatibility
// (empty when embeddings are disabled).
func (e EmbeddingConfig) Fingerprint() string {
	if !e.Enabled() {
		return ""
	}
	provider := strings.TrimSpace(e.Provider)
	if provider == "hashing" {
		if e.QueryPrefix != "" {
			return fmt.Sprintf("v1|hashing|%d|%s", e.Dimensions, shortHash(e.QueryPrefix))
		}
		return fmt.Sprintf("v1|hashing|%d", e.Dimensions)
	}
	var b strings.Builder
	baseURLForHash := strings.TrimSpace(e.BaseURL)
	if provider == "managed_llama" {
		// Managed local llama-server binds an ephemeral loopback port per wake;
		// keep Fingerprint stable across daemon restarts and idle auto-sleep.
		baseURLForHash = ""
	}
	fmt.Fprintf(&b, "provider=%s\ndimensions=%d\nmodel=%s\nbase_url=%s\nnormalize=%t\nsend_dimensions=%t\nquery_prefix=%s\n",
		provider, e.Dimensions, strings.TrimSpace(e.Model), baseURLForHash, e.Normalize, e.SendDimensions, e.QueryPrefix)
	if len(e.ExtraOptions) > 0 {
		keys := make([]string, 0, len(e.ExtraOptions))
		for k := range e.ExtraOptions {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "api_key_env", "batch_size", "timeout", "encoding_format", "vector_mode", "max_context_tokens":
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "opt:%s=%s\n", k, e.ExtraOptions[k])
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return fmt.Sprintf("v1|%s|%s|%d|%s", provider, strings.TrimSpace(e.Model), e.Dimensions, hex.EncodeToString(sum[:8]))
}

// OptionsMap returns the option map passed to TreeDB embedding.Config.
func (e EmbeddingConfig) OptionsMap() map[string]string {
	provider := strings.TrimSpace(e.Provider)
	if provider == "hashing" {
		return nil
	}
	opts := make(map[string]string, len(e.ExtraOptions)+9)
	for k, v := range e.ExtraOptions {
		opts[k] = v
	}
	if e.BaseURL != "" {
		opts["base_url"] = e.BaseURL
	}
	if e.Model != "" {
		opts["model"] = e.Model
	}
	if e.APIKeyEnv != "" {
		opts["api_key_env"] = e.APIKeyEnv
	}
	if e.BatchSize > 0 {
		opts["batch_size"] = fmt.Sprintf("%d", e.BatchSize)
	} else if provider == "openai_compat" && strings.TrimSpace(opts["batch_size"]) == "" {
		opts["batch_size"] = fmt.Sprintf("%d", DefaultOpenAICompatBatchSize)
	}
	if e.Normalize {
		opts["normalize"] = "true"
	}
	if e.SendDimensions {
		opts["send_dimensions"] = "true"
	}
	if provider == "managed_llama" {
		if strings.TrimSpace(e.Preset) != "" {
			opts["preset"] = strings.TrimSpace(e.Preset)
			if p, ok := LookupEmbedPreset(e.Preset); ok {
				if p.HuggingFaceRepo != "" && strings.TrimSpace(opts["hf_repo"]) == "" {
					opts["hf_repo"] = p.HuggingFaceRepo
				}
				if p.ArtifactFile != "" && strings.TrimSpace(opts["artifact_file"]) == "" {
					opts["artifact_file"] = p.ArtifactFile
				}
				if p.Pooling != "" && strings.TrimSpace(opts["pooling"]) == "" {
					opts["pooling"] = p.Pooling
				}
			}
		}
		if strings.TrimSpace(e.IdleTTL) != "" {
			opts["idle_ttl"] = strings.TrimSpace(e.IdleTTL)
		}
		if e.MaxContextTokens > 0 {
			opts["max_context_tokens"] = fmt.Sprintf("%d", e.MaxContextTokens)
		}
	}
	switch strings.ToLower(strings.TrimSpace(e.EncodingFormat)) {
	case EncodingFormatBase64:
		opts["encoding_format"] = EncodingFormatBase64
	case EncodingFormatFloat:
		delete(opts, "encoding_format")
	}
	if e.MaxContextTokens > 0 {
		opts["max_context_tokens"] = fmt.Sprintf("%d", e.MaxContextTokens)
	}
	return opts
}

// Config configures indexing, realtime sync, and MCP serving for one repository.
type Config struct {
	RepoDir            string          `json:"repo_dir"`
	GitHubRepo         string          `json:"github_repo"` // owner/name; auto-detected from origin if empty
	DataDir            string          `json:"data_dir"`    // persistent TreeDB + gh-cache dir
	SocketPath         string          `json:"socket_path"` // per-repo daemon Unix socket
	HTTPAddr           string          `json:"http_addr"`   // optional Streamable HTTP bind addr
	MaxFileBytes       int64           `json:"max_file_bytes"`
	ChunkSizeRunes     int             `json:"chunk_size_runes"`
	ChunkOverlapRunes  int             `json:"chunk_overlap_runes"`
	WatchDebounce      time.Duration   `json:"watch_debounce"`
	GitPollInterval    time.Duration   `json:"git_poll_interval,omitempty"`
	GitRemote          string          `json:"git_remote,omitempty"`
	GitBranch          string          `json:"git_branch,omitempty"`
	GitHubPollInterval time.Duration   `json:"github_poll_interval"`
	MaintainInterval   time.Duration   `json:"maintain_interval"`
	DisableGitHub      bool            `json:"disable_github"`
	DisableWatch       bool            `json:"disable_watch"`
	IncludeExtensions  []string        `json:"include_extensions,omitempty"`
	ExcludeExtensions  []string        `json:"exclude_extensions,omitempty"`
	BotLogins          []string        `json:"bot_logins,omitempty"`
	DurabilityProfile  string          `json:"durability_profile,omitempty"`
	PackTag            string          `json:"pack_tag,omitempty"`
	PackSource         string          `json:"pack_source,omitempty"`
	Embedding          EmbeddingConfig `json:"embedding,omitempty"`
}

// DefaultPackCacheDir returns the default local cache directory for fetched
// physical TreeDB release packs (~/.cache/treedb-repo-mcp/packs).
func DefaultPackCacheDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.TempDir()
	}
	return filepath.Join(home, ".cache", "treedb-repo-mcp", "packs")
}

// ReadOnlyPackConfig returns a repo-less, read-only Config for serving a local
// or fetched physical TreeDB release pack with zero local git directory,
// watcher/GitHub sync disabled, and zero Embedding config (ignoring ambient
// TREEDB_MCP_EMBED_* environment variables unless explicitly overridden).
func ReadOnlyPackConfig(packDataDir, githubRepo, packTag string) Config {
	dataDir := strings.TrimSpace(packDataDir)
	if dataDir != "" {
		dataDir = filepath.Clean(dataDir)
	}
	return Config{
		RepoDir:           "",
		GitHubRepo:        strings.TrimSpace(githubRepo),
		DataDir:           dataDir,
		MaxFileBytes:      2 << 20,
		ChunkSizeRunes:    3000,
		ChunkOverlapRunes: 300,
		DisableGitHub:     true,
		DisableWatch:      true,
		BotLogins:         DefaultBotLogins(),
		PackTag:           strings.TrimSpace(packTag),
	}
}

// DefaultConfig returns sensible defaults for any GitHub repository: prose &
// source code included; binaries and numeric/structured data (.json, .csv, .npz,
// .pdf, .log, etc.) excluded by default.
func DefaultConfig(repoDir string) (Config, error) {
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return Config{}, fmt.Errorf("resolve repo dir: %w", err)
	}
	ghRepo, _ := DetectGitHubRepo(absRepo)

	slug := sanitizeSlug(ghRepo)
	if slug == "" {
		slug = sanitizeSlug(filepath.Base(absRepo))
	}
	hash := shortHash(absRepo)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.TempDir()
	}
	dataDir := filepath.Join(home, ".local", "share", "treedb-repo-mcp", slug+"-"+hash)
	sockPath := DefaultSocketPath(filepath.Join(home, ".cache", "treedb-repo-mcp"), slug+"-"+hash+".sock", hash)

	return Config{
		RepoDir:            absRepo,
		GitHubRepo:         ghRepo,
		DataDir:            dataDir,
		SocketPath:         sockPath,
		MaxFileBytes:       2 << 20, // 2 MiB max per prose/code file
		ChunkSizeRunes:     3000,
		ChunkOverlapRunes:  300,
		WatchDebounce:      1200 * time.Millisecond,
		GitPollInterval:    60 * time.Second,
		GitHubPollInterval: 60 * time.Second,
		MaintainInterval:   5 * time.Minute,
		BotLogins:          DefaultBotLogins(),
	}, nil
}

// ValidateGitPoll checks that optional remote git polling settings are safe.
func (c Config) ValidateGitPoll() error {
	if c.GitPollInterval < 0 {
		return fmt.Errorf("git_poll_interval must be >= 0, got %s", c.GitPollInterval)
	}
	if err := validateGitRefArg("git_remote", c.GitRemote); err != nil {
		return err
	}
	if err := validateGitRefArg("git_branch", c.GitBranch); err != nil {
		return err
	}
	return nil
}

// EffectiveDurabilityProfile returns the normalized TreeDB durability profile
// selector ("auto", "command_wal_durable", or "no_wal_fast").
func (c Config) EffectiveDurabilityProfile() string {
	switch strings.ToLower(strings.TrimSpace(c.DurabilityProfile)) {
	case "", DurabilityProfileAuto:
		return DurabilityProfileAuto
	case DurabilityProfileCommandWALDurable:
		return DurabilityProfileCommandWALDurable
	case DurabilityProfileNoWALFast:
		return DurabilityProfileNoWALFast
	default:
		return strings.ToLower(strings.TrimSpace(c.DurabilityProfile))
	}
}

// ValidateDurabilityProfile rejects unknown or conflicting durability profiles.
func (c Config) ValidateDurabilityProfile() error {
	p := c.EffectiveDurabilityProfile()
	switch p {
	case DurabilityProfileAuto, DurabilityProfileCommandWALDurable:
		return nil
	case DurabilityProfileNoWALFast:
		if c.Embedding.Enabled() {
			return fmt.Errorf("durability_profile %q is incompatible with embeddings (TreeDB column_store requires %q)", p, DurabilityProfileCommandWALDurable)
		}
		return nil
	default:
		return fmt.Errorf("unsupported durability_profile %q (want %q, %q, or %q)", c.DurabilityProfile, DurabilityProfileAuto, DurabilityProfileCommandWALDurable, DurabilityProfileNoWALFast)
	}
}

func validateGitRefArg(field, value string) error {
	v := strings.TrimSpace(value)
	if v == "" {
		return nil
	}
	if strings.HasPrefix(v, "-") {
		return fmt.Errorf("%s %q must not start with '-'", field, value)
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("%s %q must not contain whitespace or control characters", field, value)
		}
		if r == ':' {
			return fmt.Errorf("%s %q must not contain ':'", field, value)
		}
	}
	return nil
}

// DBDir returns the TreeDB storage directory under DataDir.
func (c Config) DBDir() string {
	return filepath.Join(c.DataDir, "treedb")
}

// GitHubCacheDir returns the resumable GitHub raw JSONL cache directory.
func (c Config) GitHubCacheDir() string {
	return filepath.Join(c.DataDir, "gh-cache")
}

// DefaultBotLogins returns common automated review and CI bot usernames.
func DefaultBotLogins() []string {
	return []string{
		"coderabbitai",
		"chatgpt-codex-connector",
		"copilot-pull-request-reviewer",
		"copilot",
		"github-actions",
		"dependabot",
		"renovate",
		"mergify",
		"codecov",
		"sonarcloud",
		"netlify",
		"vercel",
		"linear",
		"changeset-bot",
	}
}

// IsBotLogin reports whether login represents a bot account.
// BotConfigFingerprint returns a deterministic identifier of the configured
// custom bot login overrides so changes invalidate persisted is_bot metadata.
func (c Config) BotConfigFingerprint() string {
	if len(c.BotLogins) == 0 {
		return "v1:default"
	}
	seen := make(map[string]struct{}, len(c.BotLogins))
	norm := make([]string, 0, len(c.BotLogins))
	for _, b := range c.BotLogins {
		l := strings.ToLower(strings.TrimSpace(b))
		if l == "" {
			continue
		}
		if _, dup := seen[l]; dup {
			continue
		}
		seen[l] = struct{}{}
		norm = append(norm, l)
	}
	if len(norm) == 0 {
		return "v1:default"
	}
	sort.Strings(norm)
	sum := sha256.Sum256([]byte(strings.Join(norm, "\n")))
	return "v1:" + hex.EncodeToString(sum[:8])
}

// ChunkConfigFingerprint returns a deterministic identifier of chunking strategy and sizing.
func (c Config) ChunkConfigFingerprint() string {
	size := c.ChunkSizeRunes
	if size <= 0 {
		size = 3000
	}
	overlap := c.ChunkOverlapRunes
	if overlap < 0 || overlap >= size {
		overlap = size / 10
	}
	return fmt.Sprintf("v2|start|snap:%d:%d", size, overlap)
}

func (c Config) IsBotLogin(login string) bool {
	l := strings.ToLower(strings.TrimSpace(login))
	if l == "" {
		return false
	}
	if strings.HasSuffix(l, "[bot]") || strings.HasSuffix(l, "-bot") {
		return true
	}
	l = strings.TrimSuffix(l, "[bot]")
	for _, b := range c.BotLogins {
		if l == strings.ToLower(b) {
			return true
		}
	}
	return false
}

var defaultIncludedExts = map[string]string{
	".md":         "markdown",
	".mdx":        "markdown",
	".txt":        "text",
	".rst":        "rst",
	".tex":        "latex",
	".bib":        "bibtex",
	".py":         "python",
	".pyx":        "python",
	".pxd":        "python",
	".pxi":        "python",
	".lean":       "lean",
	".v":          "coq",
	".go":         "go",
	".mod":        "gomod",
	".work":       "gowork",
	".rs":         "rust",
	".ts":         "typescript",
	".tsx":        "typescript",
	".js":         "javascript",
	".jsx":        "javascript",
	".mjs":        "javascript",
	".cjs":        "javascript",
	".svelte":     "svelte",
	".vue":        "vue",
	".astro":      "astro",
	".c":          "c",
	".h":          "c",
	".cc":         "cpp",
	".cpp":        "cpp",
	".cxx":        "cpp",
	".hpp":        "cpp",
	".java":       "java",
	".kt":         "kotlin",
	".groovy":     "groovy",
	".gradle":     "groovy",
	".cs":         "csharp",
	".fs":         "fsharp",
	".dart":       "dart",
	".clj":        "clojure",
	".erl":        "erlang",
	".hrl":        "erlang",
	".f90":        "fortran",
	".rb":         "ruby",
	".php":        "php",
	".sh":         "shell",
	".bash":       "shell",
	".zsh":        "shell",
	".yml":        "yaml",
	".yaml":       "yaml",
	".toml":       "toml",
	".ini":        "ini",
	".cfg":        "ini",
	".cue":        "cue",
	".bzl":        "starlark",
	".bazel":      "starlark",
	".cmake":      "cmake",
	".sql":        "sql",
	".graphql":    "graphql",
	".gql":        "graphql",
	".proto":      "protobuf",
	".nix":        "nix",
	".zig":        "zig",
	".hs":         "haskell",
	".ml":         "ocaml",
	".jl":         "julia",
	".r":          "r",
	".swift":      "swift",
	".scala":      "scala",
	".ex":         "elixir",
	".exs":        "elixir",
	".lua":        "lua",
	".css":        "css",
	".scss":       "css",
	".less":       "css",
	".html":       "html",
	".htm":        "html",
	".xml":        "xml",
	".glade":      "xml",
	".ui":         "xml",
	".sol":        "solidity",
	".dockerfile": "dockerfile",
}

var defaultIncludedBaseNames = map[string]string{
	"makefile":   "makefile",
	"dockerfile": "dockerfile",
	"build":      "starlark",
	"workspace":  "starlark",
	"readme":     "text",
	"license":    "text",
	"todo":       "text",
	"agents":     "markdown",
	"claude":     "markdown",
	"cmakelists": "cmake",
}

var defaultExcludedExts = map[string]struct{}{
	".json": {}, ".jsonl": {}, ".ndjson": {}, ".csv": {}, ".tsv": {},
	".log": {}, ".aux": {}, ".toc": {}, ".out": {}, ".fdb_latexmk": {}, ".fls": {}, ".synctex": {}, ".glob": {},
	".npz": {}, ".npy": {}, ".f64le": {}, ".f32le": {}, ".h5": {}, ".hdf5": {}, ".parquet": {}, ".arrow": {},
	".pdf": {}, ".png": {}, ".jpg": {}, ".jpeg": {}, ".gif": {}, ".webp": {}, ".svg": {}, ".ico": {}, ".bmp": {},
	".mp4": {}, ".mov": {}, ".avi": {}, ".wav": {}, ".mp3": {}, ".flac": {},
	".zip": {}, ".tar": {}, ".gz": {}, ".bz2": {}, ".xz": {}, ".zst": {}, ".7z": {}, ".rar": {},
	".wasm": {}, ".so": {}, ".dylib": {}, ".dll": {}, ".a": {}, ".o": {}, ".exe": {}, ".bin": {},
	".pyc": {}, ".pyo": {}, ".class": {}, ".jar": {}, ".lock": {}, ".sum": {}, ".bak": {}, ".patch": {},
}

// ClassifyRepoFile decides whether a repo-relative file path should be indexed,
// returning (extWithoutDot, lang, include, skipReason).
func (c Config) ClassifyRepoFile(relPath string) (string, string, bool, string) {
	norm := filepath.ToSlash(relPath)
	base := strings.ToLower(filepath.Base(norm))
	if strings.HasPrefix(base, "._") || base == ".ds_store" {
		return "", "", false, "os_metadata"
	}
	if strings.Contains(base, ".bak-") || strings.HasSuffix(base, ".part") {
		return "", "", false, "backup_or_part"
	}

	ext := strings.ToLower(filepath.Ext(base))
	for _, ex := range c.ExcludeExtensions {
		if normalizeExt(ex) == ext {
			return strings.TrimPrefix(ext, "."), "", false, "excluded_ext"
		}
	}
	for _, inc := range c.IncludeExtensions {
		if normalizeExt(inc) == ext {
			e := strings.TrimPrefix(ext, ".")
			lang := defaultIncludedExts[ext]
			if lang == "" {
				lang = e
			}
			return e, lang, true, ""
		}
	}
	if _, excluded := defaultExcludedExts[ext]; excluded {
		return strings.TrimPrefix(ext, "."), "", false, "excluded_default"
	}
	if lang, ok := defaultIncludedExts[ext]; ok {
		return strings.TrimPrefix(ext, "."), lang, true, ""
	}
	switch ext {
	case ".tp", ".in", ".tmpl", ".src":
		innerExt := strings.ToLower(filepath.Ext(strings.TrimSuffix(base, ext)))
		if innerExt != "" {
			if _, ex := defaultExcludedExts[innerExt]; !ex {
				excluded := false
				for _, uex := range c.ExcludeExtensions {
					if normalizeExt(uex) == innerExt {
						excluded = true
						break
					}
				}
				if !excluded {
					if innerLang, ok := defaultIncludedExts[innerExt]; ok {
						return strings.TrimPrefix(innerExt, "."), innerLang, true, ""
					}
				}
			}
		}
	}
	if ext == "" {
		if lang, ok := defaultIncludedBaseNames[base]; ok {
			return "none", lang, true, ""
		}
	}
	return strings.TrimPrefix(ext, "."), "", false, "unsupported_ext"
}

// LooksBinary checks whether raw bytes contain NUL bytes in the leading 4 KiB.
func LooksBinary(raw []byte) bool {
	sample := raw
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	return bytes.IndexByte(sample, 0) >= 0
}

func normalizeExt(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s != "" && !strings.HasPrefix(s, ".") {
		s = "." + s
	}
	return s
}

var ghRemotePatterns = []*regexp.Regexp{
	regexp.MustCompile(`^https?://(?:[^/@\s]+@)?github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`),
	regexp.MustCompile(`^git@github\.com:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`),
	regexp.MustCompile(`^ssh://git@(?:ssh\.)?github\.com(?::\d+)?/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`),
}

// DetectGitHubRepo parses "owner/repo" from `git remote get-url origin`.
func DetectGitHubRepo(repoDir string) (string, error) {
	cmd := exec.Command("git", "-C", repoDir, "remote", "get-url", "origin")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return ParseGitHubRemoteURL(strings.TrimSpace(string(out)))
}

// ParseGitHubRemoteURL extracts "owner/repo" from SSH or HTTPS GitHub URLs.
func ParseGitHubRemoteURL(remote string) (string, error) {
	u := strings.TrimSpace(remote)
	for _, rx := range ghRemotePatterns {
		if m := rx.FindStringSubmatch(u); len(m) == 2 {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("cannot parse GitHub owner/repo from remote %q", remote)
}

// DefaultSocketPath returns a socket path kept within OS Unix sun_path limits (~95 bytes).
func DefaultSocketPath(dir, name, hash string) string {
	candidate := filepath.Join(dir, name)
	if len(candidate) <= 92 {
		return candidate
	}
	if hash == "" {
		hash = shortHash(candidate)
	}
	return filepath.Join(os.TempDir(), "treedb-mcp-"+hash+".sock")
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == '/' || r == '.' {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

// MaxIndexTokenBytes caps any contiguous alphanumeric run before indexing into
// TreeDB text-v2 so embedded base64 blobs or minified literals cannot emit
// multi-kilobyte inverted-index B-tree keys.
const MaxIndexTokenBytes = 128

// SanitizeIndexText bounds contiguous alphanumeric runs to MaxIndexTokenBytes
// while preserving normal prose, identifiers, file paths, UUIDs, and SHA-256 hashes.
func SanitizeIndexText(s string) string {
	run := 0
	needsSanitize := false
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b >= 0x80 {
			run++
			if run > MaxIndexTokenBytes {
				needsSanitize = true
				break
			}
		} else {
			run = 0
		}
	}
	if !needsSanitize {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	tokBytes := 0
	elided := false
	for _, r := range s {
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			rl := utf8.RuneLen(r)
			if rl < 1 {
				rl = 1
			}
			if !elided && tokBytes+rl <= MaxIndexTokenBytes {
				out.WriteRune(r)
				tokBytes += rl
			} else if !elided {
				out.WriteString(" ... ")
				elided = true
			}
		} else {
			out.WriteRune(r)
			tokBytes = 0
			elided = false
		}
	}
	return out.String()
}
