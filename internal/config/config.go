package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

	SourceKindGitRepo = "git_repo"
	SourceKindCorpus  = "corpus"

	DefaultOpenAICompatBatchSize               = 128
	DefaultEmbedFailoverCooldown time.Duration = 30 * time.Second
	DefaultMaxDocBytes           int64         = 128 << 20 // 128 MiB max per binary document (e.g. PDF)
	DefaultPDFMaxPages           int           = 2500
	DefaultPDFMaxExtractedBytes  int64         = 16 << 20 // 16 MiB cap on extracted text per PDF
	DefaultPDFChunkSizeRunes     int           = 1500
	DefaultPDFChunkOverlapRunes  int           = 220
	DefaultPDFOCRConcurrency     int           = 2
	DefaultPDFOCRMaxPages        int           = 200
	DefaultPDFOCRTimeout         time.Duration = 120 * time.Second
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
	BaseURLs         []string          `json:"base_urls,omitempty"`
	FailoverCooldown string            `json:"failover_cooldown,omitempty"`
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

// EffectiveBaseURLs returns the deduplicated, trimmed, priority-ordered list of
// embedding endpoint base URLs (BaseURL first if non-empty, followed by unique
// non-empty entries from BaseURLs).
func (e EmbeddingConfig) EffectiveBaseURLs() []string {
	out := make([]string, 0, 1+len(e.BaseURLs))
	seen := make(map[string]struct{}, 1+len(e.BaseURLs))
	add := func(raw string) {
		u := strings.TrimSpace(raw)
		if u == "" {
			return
		}
		if _, dup := seen[u]; dup {
			return
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	add(e.BaseURL)
	for _, u := range e.BaseURLs {
		add(u)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// EffectiveFailoverCooldown returns the configured failover cooldown duration,
// defaulting to DefaultEmbedFailoverCooldown when unset, invalid, or negative.
func (e EmbeddingConfig) EffectiveFailoverCooldown() time.Duration {
	raw := strings.TrimSpace(e.FailoverCooldown)
	if raw == "" {
		return DefaultEmbedFailoverCooldown
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return DefaultEmbedFailoverCooldown
	}
	return d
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
	if strings.TrimSpace(e.FailoverCooldown) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(e.FailoverCooldown))
		if err != nil {
			return fmt.Errorf("invalid embedding failover_cooldown %q: %w", e.FailoverCooldown, err)
		}
		if d < 0 {
			return fmt.Errorf("embedding failover_cooldown must be >= 0, got %q", e.FailoverCooldown)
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

// CanonicalModelSlug normalizes an embedding model identifier into a stable
// lowercase slug for vector-space compatibility checks.
func CanonicalModelSlug(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

func (e EmbeddingConfig) effectiveModel() string {
	if m := strings.TrimSpace(e.Model); m != "" {
		return m
	}
	return strings.TrimSpace(e.ExtraOptions["model"])
}

// CanonicalModelSlug returns the normalized model slug for e.
func (e EmbeddingConfig) CanonicalModelSlug() string {
	return CanonicalModelSlug(e.effectiveModel())
}

func (e EmbeddingConfig) effectiveNormalize() bool {
	if e.Normalize {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(e.Provider), "managed_llama") {
		// localembed treats every value except "false" (case-insensitive) as true.
		return !strings.EqualFold(strings.TrimSpace(e.ExtraOptions["normalize"]), "false")
	}
	b, err := strconv.ParseBool(strings.TrimSpace(e.ExtraOptions["normalize"]))
	return err == nil && b
}

func (e EmbeddingConfig) effectiveSendDimensions() bool {
	if e.SendDimensions {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(e.Provider), "managed_llama") {
		// localembed/provider.go enables send_dimensions only for "true" (case-insensitive).
		return strings.EqualFold(strings.TrimSpace(e.ExtraOptions["send_dimensions"]), "true")
	}
	b, err := strconv.ParseBool(strings.TrimSpace(e.ExtraOptions["send_dimensions"]))
	return err == nil && b
}

func (e EmbeddingConfig) effectivePooling() string {
	raw := strings.ToLower(strings.TrimSpace(e.ExtraOptions["pooling"]))
	isManaged := strings.EqualFold(strings.TrimSpace(e.Provider), "managed_llama")
	if raw == "" && strings.TrimSpace(e.Preset) != "" {
		if p, ok := LookupEmbedPreset(e.Preset); ok {
			if isManaged || CanonicalModelSlug(p.Model) == e.CanonicalModelSlug() {
				raw = strings.ToLower(strings.TrimSpace(p.Pooling))
			}
		}
	}
	if raw == "mean" {
		return ""
	}
	if isManaged {
		if raw == "last" {
			return "last"
		}
		return ""
	}
	return raw
}

// Fingerprint returns a deterministic identifier of all embedding parameters
// that affect generated vector values or query/corpus vector compatibility
// (empty when embeddings are disabled).
//
// For neural embedding models, the fingerprint is transport-independent
// ("v2|<canonical_model_slug>|<dims>|<hash>"): changing endpoints (base_url,
// base_urls, failover_cooldown) or API adapters (provider) for the same
// canonical model does not invalidate existing vector embeddings.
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
	slug := e.CanonicalModelSlug()
	var b strings.Builder
	writeField := func(k, v string) {
		fmt.Fprintf(&b, "%d:%s=%d:%s\n", len(k), k, len(v), v)
	}
	writeField("model", slug)
	writeField("dimensions", strconv.Itoa(e.Dimensions))
	writeField("normalize", strconv.FormatBool(e.effectiveNormalize()))
	writeField("send_dimensions", strconv.FormatBool(e.effectiveSendDimensions()))
	writeField("query_prefix", e.QueryPrefix)
	if pooling := e.effectivePooling(); pooling != "" {
		writeField("pooling", pooling)
	}
	isManagedLlama := strings.EqualFold(provider, "managed_llama")
	if isManagedLlama {
		// Match OptionsMap / localembed precedence (explicit ExtraOptions["artifact_file"],
		// then preset ArtifactFile, then Model): omit artifact_file only when it is an
		// exact case-sensitive built-in preset artifact matching the canonical model slug,
		// while canonicalizing explicit and implicit artifact_file identically.
		artifact := strings.TrimSpace(e.ExtraOptions["artifact_file"])
		if artifact == "" && strings.TrimSpace(e.Preset) != "" {
			if p, ok := LookupEmbedPreset(e.Preset); ok {
				artifact = strings.TrimSpace(p.ArtifactFile)
			}
		}
		if artifact == "" {
			artifact = e.effectiveModel()
		}
		if artifact != "" && !(CanonicalModelSlug(artifact) == slug && isBuiltinPresetArtifact(artifact)) {
			writeField("artifact_file", artifact)
		}
	}
	if len(e.ExtraOptions) > 0 {
		keys := make([]string, 0, len(e.ExtraOptions))
		for k := range e.ExtraOptions {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "api_key_env", "batch_size", "timeout", "timeout_ms", "max_retries", "encoding_format", "vector_mode", "max_context_tokens",
				"base_url", "base_urls", "failover_cooldown", "model", "normalize", "send_dimensions", "pooling":
				continue
			case "artifact_file":
				if isManagedLlama {
					continue
				}
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeField("opt:"+k, e.ExtraOptions[k])
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return fmt.Sprintf("v2|%s|%d|%s", slug, e.Dimensions, hex.EncodeToString(sum[:8]))
}

// LegacyV1Fingerprint computes the historical v1 fingerprint for e at a
// specific baseURL, preserving exact cryptographic verification of all
// vector-affecting parameters (normalize, send_dimensions, query_prefix, and
// semantic ExtraOptions such as pooling) when migrating legacy v1 corpora.
func (e EmbeddingConfig) LegacyV1Fingerprint(baseURL string) string {
	if !e.Enabled() {
		return ""
	}
	provider := strings.TrimSpace(e.Provider)
	if provider == "hashing" {
		return e.Fingerprint()
	}
	if provider == "managed_llama" {
		baseURL = ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "provider=%s\ndimensions=%d\nmodel=%s\nbase_url=%s\nnormalize=%t\nsend_dimensions=%t\nquery_prefix=%s\n",
		provider, e.Dimensions, strings.TrimSpace(e.Model), strings.TrimSpace(baseURL), e.Normalize, e.SendDimensions, e.QueryPrefix)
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

func isBuiltinPresetArtifact(artifact string) bool {
	for _, p := range builtinEmbedPresets {
		if strings.TrimSpace(p.ArtifactFile) == artifact {
			return true
		}
	}
	return false
}

func (e EmbeddingConfig) hasAmbiguousLegacyFingerprint() bool {
	if strings.Contains(e.QueryPrefix, "\nopt:") {
		return true
	}
	for k, v := range e.ExtraOptions {
		if strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "api_key_env", "batch_size", "timeout", "encoding_format", "vector_mode", "max_context_tokens":
			continue
		default:
			// Legacy v1 serialized query_prefix and opt:k=v with raw newlines,
			// so semantic ExtraOptions cannot be unambiguously distinguished from
			// a multiline query_prefix in a legacy digest.
			return true
		}
	}
	if strings.TrimSpace(e.ExtraOptions["pooling"]) != "" {
		return false
	}
	if e.effectivePooling() != "" {
		return true
	}
	slug := e.CanonicalModelSlug()
	for _, p := range builtinEmbedPresets {
		pooling := strings.ToLower(strings.TrimSpace(p.Pooling))
		if pooling == "" || pooling == "mean" {
			continue
		}
		if CanonicalModelSlug(p.Model) == slug || CanonicalModelSlug(p.ArtifactFile) == slug {
			return true
		}
	}
	return false
}

// MatchesFingerprint reports whether a stored embedding fingerprint is
// compatible with e. For v2 and hashing fingerprints it requires exact
// equality. For legacy v1 neural fingerprints on remote providers it verifies
// the exact legacy v1 SHA-256 digest (including normalize, send_dimensions,
// query_prefix, and semantic ExtraOptions) against e's configured endpoints and
// loopback tunnel equivalents (127.0.0.1 / localhost on the same port/path),
// failing closed whenever any vector-affecting parameter changed or for
// managed_llama where legacy v1 omitted preset-derived pooling/artifact metadata.
func (e EmbeddingConfig) MatchesFingerprint(stored string) bool {
	stored = strings.TrimSpace(stored)
	if !e.Enabled() {
		return stored == ""
	}
	if stored == "" {
		return false
	}
	if stored == e.Fingerprint() {
		return true
	}
	if !strings.HasPrefix(stored, "v1|") ||
		strings.EqualFold(strings.TrimSpace(e.Provider), "hashing") ||
		strings.EqualFold(strings.TrimSpace(e.Provider), "managed_llama") ||
		e.hasAmbiguousLegacyFingerprint() {
		return false
	}
	legacyCfg := e
	if parts := strings.Split(stored, "|"); len(parts) == 5 && CanonicalModelSlug(parts[2]) == e.CanonicalModelSlug() {
		legacyCfg.Model = parts[2]
	}
	seen := make(map[string]struct{}, 8)
	tryURL := func(raw string) bool {
		if _, dup := seen[raw]; dup {
			return false
		}
		seen[raw] = struct{}{}
		return stored == legacyCfg.LegacyV1Fingerprint(raw)
	}
	if tryURL("") {
		return true
	}
	for _, raw := range e.EffectiveBaseURLs() {
		if tryURL(raw) {
			return true
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		port := u.Port()
		if port == "" {
			continue
		}
		for _, loopHost := range []string{"127.0.0.1:" + port, "localhost:" + port} {
			cand := *u
			cand.Host = loopHost
			if tryURL(cand.String()) {
				return true
			}
		}
	}
	return false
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
	} else if urls := e.EffectiveBaseURLs(); len(urls) > 0 {
		opts["base_url"] = urls[0]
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

// OptionsMapForBaseURL returns a cloned OptionsMap with base_url overridden to baseURL.
func (e EmbeddingConfig) OptionsMapForBaseURL(baseURL string) map[string]string {
	opts := e.OptionsMap()
	if opts == nil {
		return nil
	}
	cloned := make(map[string]string, len(opts)+1)
	for k, v := range opts {
		cloned[k] = v
	}
	if u := strings.TrimSpace(baseURL); u != "" {
		cloned["base_url"] = u
	} else {
		delete(cloned, "base_url")
	}
	return cloned
}

// Config configures indexing, realtime sync, and MCP serving for one repository.
type Config struct {
	RepoDir                   string          `json:"repo_dir"`
	GitHubRepo                string          `json:"github_repo"` // owner/name; auto-detected from origin if empty
	Aliases                   []string        `json:"aliases,omitempty"`
	DataDir                   string          `json:"data_dir"`    // persistent TreeDB + gh-cache dir
	SocketPath                string          `json:"socket_path"` // per-repo daemon Unix socket
	HTTPAddr                  string          `json:"http_addr"`   // optional Streamable HTTP bind addr
	MaxFileBytes              int64           `json:"max_file_bytes"`
	ChunkSizeRunes            int             `json:"chunk_size_runes"`
	ChunkOverlapRunes         int             `json:"chunk_overlap_runes"`
	WatchDebounce             time.Duration   `json:"watch_debounce"`
	GitPollInterval           time.Duration   `json:"git_poll_interval,omitempty"`
	GitRemote                 string          `json:"git_remote,omitempty"`
	GitBranch                 string          `json:"git_branch,omitempty"`
	GitHubPollInterval        time.Duration   `json:"github_poll_interval"`
	MaintainInterval          time.Duration   `json:"maintain_interval"`
	DisableGitHub             bool            `json:"disable_github"`
	DisableWatch              bool            `json:"disable_watch"`
	IncludeExtensions         []string        `json:"include_extensions,omitempty"`
	ExcludeExtensions         []string        `json:"exclude_extensions,omitempty"`
	BotLogins                 []string        `json:"bot_logins,omitempty"`
	DurabilityProfile         string          `json:"durability_profile,omitempty"`
	PackTag                   string          `json:"pack_tag,omitempty"`
	PackSource                string          `json:"pack_source,omitempty"`
	SourceKind                string          `json:"source_kind,omitempty"`
	IndexPDFs                 bool            `json:"index_pdfs,omitempty"`
	IndexPDFsOverride         *bool           `json:"index_pdfs_override,omitempty"`
	IndexRichDocs             bool            `json:"index_rich_docs,omitempty"`
	IndexRichDocsOverride     *bool           `json:"index_rich_docs_override,omitempty"`
	MaxDocBytes               int64           `json:"max_doc_bytes,omitempty"`
	PDFExtractor              string          `json:"pdf_extractor,omitempty"`
	PDFOCR                    string          `json:"pdf_ocr,omitempty"`
	PDFOCRCmd                 string          `json:"pdf_ocr_cmd,omitempty"`
	PDFOCRConcurrency         int             `json:"pdf_ocr_concurrency,omitempty"`
	PDFOCRMaxPages            int             `json:"pdf_ocr_max_pages,omitempty"`
	PDFOCRTimeout             time.Duration   `json:"pdf_ocr_timeout,omitempty"`
	PDFMaxPages               int             `json:"pdf_max_pages,omitempty"`
	PDFMaxExtractedBytes      int64           `json:"pdf_max_extracted_bytes,omitempty"`
	PDFChunkSizeRunes         int             `json:"pdf_chunk_size_runes,omitempty"`
	PDFChunkOverlapRunes      int             `json:"pdf_chunk_overlap_runes,omitempty"`
	EnableESCompat            bool            `json:"enable_es_compat,omitempty"`
	EnableESWrite             bool            `json:"enable_es_write,omitempty"`
	LeafPageReadCacheEntries  int             `json:"leaf_page_read_cache_entries,omitempty"`
	GroupedFrameCacheEntries  int             `json:"grouped_frame_cache_entries,omitempty"`
	GroupedFrameCacheMaxBytes int64           `json:"grouped_frame_cache_max_bytes,omitempty"`
	Embedding                 EmbeddingConfig `json:"embedding,omitempty"`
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
		RepoDir:              absRepo,
		GitHubRepo:           ghRepo,
		DataDir:              dataDir,
		SocketPath:           sockPath,
		MaxFileBytes:         2 << 20, // 2 MiB max per prose/code file
		MaxDocBytes:          DefaultMaxDocBytes,
		ChunkSizeRunes:       3000,
		ChunkOverlapRunes:    300,
		PDFMaxPages:          DefaultPDFMaxPages,
		PDFMaxExtractedBytes: DefaultPDFMaxExtractedBytes,
		PDFChunkSizeRunes:    DefaultPDFChunkSizeRunes,
		PDFChunkOverlapRunes: DefaultPDFChunkOverlapRunes,
		PDFOCRConcurrency:    DefaultPDFOCRConcurrency,
		PDFOCRMaxPages:       DefaultPDFOCRMaxPages,
		PDFOCRTimeout:        DefaultPDFOCRTimeout,
		WatchDebounce:        1200 * time.Millisecond,
		GitPollInterval:      60 * time.Second,
		GitHubPollInterval:   60 * time.Second,
		MaintainInterval:     5 * time.Minute,
		BotLogins:            DefaultBotLogins(),
	}, nil
}

// DetectSourceKind inspects repoDir and returns SourceKindGitRepo when a ".git"
// directory or gitfile exists at the root, or SourceKindCorpus otherwise.
// Empty repoDir defaults to SourceKindGitRepo (e.g. read-only pack configs).
func DetectSourceKind(repoDir string) string {
	dir := strings.TrimSpace(repoDir)
	if dir == "" {
		return SourceKindGitRepo
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return SourceKindGitRepo
	}
	return SourceKindCorpus
}

// NormalizeSourceKind normalizes a user-supplied source_kind value into
// "" (auto), SourceKindGitRepo ("git_repo"), or SourceKindCorpus ("corpus").
func NormalizeSourceKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "", nil
	case SourceKindGitRepo, "git":
		return SourceKindGitRepo, nil
	case SourceKindCorpus:
		return SourceKindCorpus, nil
	default:
		return "", fmt.Errorf("unsupported source_kind %q (want %q, %q, or \"auto\")", raw, SourceKindGitRepo, SourceKindCorpus)
	}
}

// ResolvedSourceKind returns the effective source kind ("git_repo" or "corpus"),
// auto-detecting from RepoDir when SourceKind is empty or "auto".
func (c Config) ResolvedSourceKind() string {
	norm, err := NormalizeSourceKind(c.SourceKind)
	if err == nil && norm != "" {
		return norm
	}
	return DetectSourceKind(c.RepoDir)
}

// ValidateSourceKind rejects unknown source_kind values.
func (c Config) ValidateSourceKind() error {
	_, err := NormalizeSourceKind(c.SourceKind)
	return err
}

// IsCorpus reports whether this config resolves to a local non-git document corpus.
func (c Config) IsCorpus() bool {
	return c.ResolvedSourceKind() == SourceKindCorpus
}

// SetIndexPDFs explicitly forces PDF indexing on or off, overriding auto-resolution.
func (c *Config) SetIndexPDFs(v bool) {
	if c == nil {
		return
	}
	c.IndexPDFs = v
	b := v
	c.IndexPDFsOverride = &b
}

// EffectiveIndexPDFs reports whether PDF files should be indexed. Explicit overrides
// take precedence; otherwise PDFs default to false for git_repo and true for corpus.
func (c Config) EffectiveIndexPDFs() bool {
	if c.IndexPDFsOverride != nil {
		return *c.IndexPDFsOverride
	}
	if c.IndexPDFs {
		return true
	}
	return c.ResolvedSourceKind() == SourceKindCorpus
}

// SetIndexRichDocs explicitly forces non-PDF rich document (.docx, .xlsx, .pptx,
// .html/.htm, .epub) extraction on or off, overriding auto-resolution.
func (c *Config) SetIndexRichDocs(v bool) {
	if c == nil {
		return
	}
	c.IndexRichDocs = v
	b := v
	c.IndexRichDocsOverride = &b
}

// EffectiveIndexRichDocs reports whether non-PDF rich documents should be routed
// through the structured rich-document extractor. Explicit overrides take
// precedence; otherwise rich docs default to false for git_repo and true for corpus.
func (c Config) EffectiveIndexRichDocs() bool {
	if c.IndexRichDocsOverride != nil {
		return *c.IndexRichDocsOverride
	}
	if c.IndexRichDocs {
		return true
	}
	return c.ResolvedSourceKind() == SourceKindCorpus
}

// RichDocExtractConfigFingerprint returns a deterministic identifier of rich
// document extraction and chunking settings so changing page/byte caps or
// chunk sizing re-indexes only rich-doc files without touching code files.
func (c Config) RichDocExtractConfigFingerprint() string {
	return fmt.Sprintf("richdoc:v2:p%d:b%d:c%d:%d",
		c.EffectivePDFMaxPages(),
		c.EffectivePDFMaxExtractedBytes(),
		c.EffectivePDFChunkSizeRunes(),
		c.EffectivePDFChunkOverlapRunes(),
	)
}

// EffectiveMaxDocBytes returns the max file size in bytes allowed for PDF/document files.
func (c Config) EffectiveMaxDocBytes() int64 {
	if c.MaxDocBytes > 0 {
		return c.MaxDocBytes
	}
	return DefaultMaxDocBytes
}

// EffectivePDFMaxPages returns the maximum number of PDF pages extracted per document.
func (c Config) EffectivePDFMaxPages() int {
	if c.PDFMaxPages > 0 {
		return c.PDFMaxPages
	}
	return DefaultPDFMaxPages
}

// EffectivePDFMaxExtractedBytes returns the maximum extracted UTF-8 bytes per PDF.
func (c Config) EffectivePDFMaxExtractedBytes() int64 {
	if c.PDFMaxExtractedBytes > 0 {
		return c.PDFMaxExtractedBytes
	}
	return DefaultPDFMaxExtractedBytes
}

// EffectivePDFChunkSizeRunes returns the target chunk size in runes for PDF documents.
func (c Config) EffectivePDFChunkSizeRunes() int {
	if c.PDFChunkSizeRunes > 0 {
		return c.PDFChunkSizeRunes
	}
	return DefaultPDFChunkSizeRunes
}

// EffectivePDFChunkOverlapRunes returns the chunk overlap in runes for PDF documents.
func (c Config) EffectivePDFChunkOverlapRunes() int {
	size := c.EffectivePDFChunkSizeRunes()
	overlap := c.PDFChunkOverlapRunes
	if overlap <= 0 {
		overlap = DefaultPDFChunkOverlapRunes
	}
	if overlap >= size {
		overlap = size / 5
	}
	return overlap
}

// EffectivePDFExtractor returns the normalized PDF extractor mode ("auto", "pdftotext", "off", or backend name).
func (c Config) EffectivePDFExtractor() string {
	v := strings.ToLower(strings.TrimSpace(c.PDFExtractor))
	if v == "" {
		return "auto"
	}
	return v
}

// EffectivePDFOCR returns the normalized PDF OCR mode ("auto", "all", "off", or "cmd").
func (c Config) EffectivePDFOCR() string {
	v := strings.ToLower(strings.TrimSpace(c.PDFOCR))
	if v == "" {
		if strings.TrimSpace(c.PDFOCRCmd) != "" {
			return "cmd"
		}
		return "auto"
	}
	return v
}

// EffectivePDFOCRCmd returns the trimmed external CLI OCR harness command template.
func (c Config) EffectivePDFOCRCmd() string {
	return strings.TrimSpace(c.PDFOCRCmd)
}

// EffectivePDFOCRConcurrency returns the per-document OCR page concurrency cap.
func (c Config) EffectivePDFOCRConcurrency() int {
	if c.PDFOCRConcurrency > 0 {
		return c.PDFOCRConcurrency
	}
	return DefaultPDFOCRConcurrency
}

// EffectivePDFOCRMaxPages returns the maximum number of pages OCR'd per PDF document.
func (c Config) EffectivePDFOCRMaxPages() int {
	if c.PDFOCRMaxPages > 0 {
		return c.PDFOCRMaxPages
	}
	return DefaultPDFOCRMaxPages
}

// EffectivePDFOCRTimeout returns the time limit of one attempt to read a page with OCR.
func (c Config) EffectivePDFOCRTimeout() time.Duration {
	if c.PDFOCRTimeout > 0 {
		return c.PDFOCRTimeout
	}
	return DefaultPDFOCRTimeout
}

// ValidatePDFOCR checks that PDF OCR mode, harness command, concurrency,
// page cap, and timeout settings are valid and mutually consistent.
func (c Config) ValidatePDFOCR() error {
	rawMode := strings.ToLower(strings.TrimSpace(c.PDFOCR))
	switch rawMode {
	case "", "auto", "all", "off", "cmd":
	default:
		return fmt.Errorf("invalid pdf_ocr %q (want auto, all, off, or cmd)", c.PDFOCR)
	}
	hasCmd := strings.TrimSpace(c.PDFOCRCmd) != ""
	if rawMode == "cmd" && !hasCmd {
		return fmt.Errorf(`pdf_ocr="cmd" requires a non-empty pdf_ocr_cmd`)
	}
	if (rawMode == "off" || rawMode == "auto" || rawMode == "all") && hasCmd {
		return fmt.Errorf("pdf_ocr_cmd cannot be combined with pdf_ocr=%q (use pdf_ocr=\"cmd\" or omit pdf_ocr)", rawMode)
	}
	if c.PDFOCRConcurrency < 0 {
		return fmt.Errorf("pdf_ocr_concurrency must be >= 0, got %d", c.PDFOCRConcurrency)
	}
	if c.PDFOCRMaxPages < 0 {
		return fmt.Errorf("pdf_ocr_max_pages must be >= 0, got %d", c.PDFOCRMaxPages)
	}
	if c.PDFOCRTimeout < 0 {
		return fmt.Errorf("pdf_ocr_timeout must be >= 0, got %s", c.PDFOCRTimeout)
	}
	return nil
}

// PDFExtractConfigFingerprint returns a deterministic identifier of PDF
// extraction settings (extractor mode, OCR mode/cmd/caps, max pages, max
// extracted bytes) so changing extraction or OCR settings re-extracts PDFs
// without invalidating code files.
func (c Config) PDFExtractConfigFingerprint() string {
	cmdFP := ""
	if cmd := c.EffectivePDFOCRCmd(); cmd != "" {
		cmdFP = shortHash(cmd)
	}
	return fmt.Sprintf("v2|%s|%s|%d|%d|%s|%d|%d",
		c.EffectivePDFExtractor(),
		c.EffectivePDFOCR(),
		c.EffectivePDFMaxPages(),
		c.EffectivePDFMaxExtractedBytes(),
		cmdFP,
		c.EffectivePDFOCRConcurrency(),
		c.EffectivePDFOCRMaxPages(),
	)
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

// ValidateESCompat fails closed when EnableESWrite is enabled without EnableESCompat.
func (c Config) ValidateESCompat() error {
	if c.EnableESWrite && !c.EnableESCompat {
		return fmt.Errorf("enable_es_write requires enable_es_compat to be true")
	}
	return nil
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
// When PDF indexing is disabled, the fingerprint remains 100% identical to code-repo v2.
func (c Config) ChunkConfigFingerprint() string {
	size := c.ChunkSizeRunes
	if size <= 0 {
		size = 3000
	}
	overlap := c.ChunkOverlapRunes
	if overlap < 0 || overlap >= size {
		overlap = size / 10
	}
	base := fmt.Sprintf("v2|start|snap:%d:%d", size, overlap)
	if !c.EffectiveIndexPDFs() {
		return base
	}
	return fmt.Sprintf("%s|pdf:v3:%d:%d", base, c.EffectivePDFChunkSizeRunes(), c.EffectivePDFChunkOverlapRunes())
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
	".pyi":        "python",
	".pyw":        "python",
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
	".mts":        "typescript",
	".cts":        "typescript",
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
	".kts":        "kotlin",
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
	".rake":       "ruby",
	".gemspec":    "ruby",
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
	".sc":         "scala",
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
	if strings.HasPrefix(base, "~$") ||
		strings.HasSuffix(base, ".crdownload") ||
		strings.HasSuffix(base, ".download") ||
		strings.HasSuffix(base, ".tmp") {
		return "", "", false, "temp_or_lock"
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
	if ext == ".pdf" && c.EffectiveIndexPDFs() {
		return "pdf", "pdf", true, ""
	}
	if c.EffectiveIndexRichDocs() {
		switch ext {
		case ".docx":
			return "docx", "docx", true, ""
		case ".xlsx":
			return "xlsx", "xlsx", true, ""
		case ".pptx":
			return "pptx", "pptx", true, ""
		case ".epub":
			return "epub", "epub", true, ""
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
