package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"syscall"
	"time"

	treedb "treedb.dev"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/facts"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/localembed"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

type commonFlags struct {
	configPath          string
	repoDir             string
	sourceKind          string
	indexPDFs           optionalBoolFlag
	indexRichDocs       optionalBoolFlag
	maxDocBytes         int64
	pdfExtractor        string
	pdfOCR              string
	pdfOCRCmd           string
	pdfOCRConcurrency   int
	pdfOCRMaxPages      int
	pdfOCRTimeout       time.Duration
	pdfMaxPages         int
	pdfChunkSize        int
	pdfChunkOverlap     int
	githubRepo          string
	dataDir             string
	socketPath          string
	httpAddr            string
	noGitHub            bool
	noWatch             bool
	gitPoll             time.Duration
	gitRemote           string
	gitBranch           string
	ghPoll              time.Duration
	watchDebounce       time.Duration
	maintainInt         time.Duration
	maxFileBytes        int64
	chunkSize           int
	chunkOverlap        int
	includeExt          string
	excludeExt          string
	botLogins           string
	durabilityProfile   string
	embedPreset         string
	embedProvider       string
	embedManaged        bool
	embedIdleTTL        string
	embedDims           int
	embedURL            string
	embedModel          string
	embedAPIEnv         string
	embedBatch          int
	embedNorm           bool
	embedSendDims       bool
	embedEncodingFormat string
	embedVectorMode     string
	embedMaxTokens      int
	embedQueryPrefix    string
	enableESCompat      bool
	enableESWrite       bool
	otlpHTTP            bool
	otlpQueueSize       int
	tracesRawTTL        string
	tracesMetaTTL       string
}

type tracesSecurityFlags struct {
	encryptAtRest   bool
	encryptKeyFile  string
	encryptKeyEnv   string
	tracesEngineRLS bool
}

func bindTracesSecurityFlags(fs *flag.FlagSet, f *tracesSecurityFlags) {
	fs.BoolVar(&f.encryptAtRest, "encrypt-at-rest", envBool("TREEDB_ENCRYPT_AT_REST", false), "Enable Tier-3 TreeDB compress-then-encrypt AEAD frame cipher on traces-db (requires --encrypt-key-file or --encrypt-key-env; env: TREEDB_ENCRYPT_AT_REST=1)")
	fs.StringVar(&f.encryptKeyFile, "encrypt-key-file", envString("TREEDB_ENCRYPT_KEY_FILE", ""), "Path to 0600 file containing 32-byte AES-256 key (raw, hex, or base64) for --encrypt-at-rest (env: TREEDB_ENCRYPT_KEY_FILE)")
	fs.StringVar(&f.encryptKeyEnv, "encrypt-key-env", envString("TREEDB_ENCRYPT_KEY_ENV", ""), "Environment variable name containing 32-byte AES-256 key (hex or base64) for --encrypt-at-rest (env: TREEDB_ENCRYPT_KEY_ENV)")
	fs.BoolVar(&f.tracesEngineRLS, "traces-engine-rls", envBool("TREEDB_TRACES_ENGINE_RLS", false), "Enable native TreeDB engine-level Row-Level Security (tenant_id) on traces-db (env: TREEDB_TRACES_ENGINE_RLS=1)")
}

func bindCommonFlags(fs *flag.FlagSet, f *commonFlags) {
	fs.StringVar(&f.configPath, "config", "", "Path to multi-repo registry config (repos.toml or repos.json)")
	fs.StringVar(&f.repoDir, "repo", ".", "Path to local git repository checkout or document corpus directory")
	fs.StringVar(&f.repoDir, "dir", ".", "Alias for --repo (local git repository or document corpus directory)")
	fs.StringVar(&f.sourceKind, "source-kind", "", "Source kind (auto, git_repo, or corpus)")
	fs.Var(&f.indexPDFs, "index-pdfs", "Enable or disable PDF indexing (default: false for git_repo, true for corpus)")
	fs.Var(&f.indexRichDocs, "index-rich-docs", "Enable or disable pure-Go rich document indexing (.docx, .xlsx, .pptx, .html/.htm, .epub; default: false for git_repo, true for corpus)")
	fs.Int64Var(&f.maxDocBytes, "max-doc-bytes", config.DefaultMaxDocBytes, "Maximum single PDF/document file size in bytes")
	fs.StringVar(&f.pdfExtractor, "pdf-extractor", "", "PDF extractor backend (auto, liteparse, pdftotext, or off)")
	fs.StringVar(&f.pdfOCR, "pdf-ocr", "", "PDF OCR mode (auto, all, off, or cmd)")
	fs.StringVar(&f.pdfOCRCmd, "pdf-ocr-cmd", "", "External CLI OCR harness command template (use {image} placeholder or omit to pass PNG as final arg)")
	fs.IntVar(&f.pdfOCRConcurrency, "pdf-ocr-concurrency", config.DefaultPDFOCRConcurrency, "Maximum concurrent OCR page requests per PDF")
	fs.IntVar(&f.pdfOCRMaxPages, "pdf-ocr-max-pages", config.DefaultPDFOCRMaxPages, "Maximum pages OCR'd per PDF document")
	fs.DurationVar(&f.pdfOCRTimeout, "pdf-ocr-timeout", config.DefaultPDFOCRTimeout, "Time limit of one attempt to read a page with OCR (the built-in model tries such a page once more)")
	fs.IntVar(&f.pdfMaxPages, "pdf-max-pages", config.DefaultPDFMaxPages, "Maximum PDF pages extracted per document")
	fs.IntVar(&f.pdfChunkSize, "pdf-chunk-size", config.DefaultPDFChunkSizeRunes, "Target PDF chunk size in runes")
	fs.IntVar(&f.pdfChunkOverlap, "pdf-chunk-overlap", config.DefaultPDFChunkOverlapRunes, "PDF chunk overlap in runes")
	fs.StringVar(&f.githubRepo, "github-repo", "", "GitHub owner/repo (auto-detected from git remote origin if empty)")
	fs.StringVar(&f.dataDir, "data-dir", "", "Persistent TreeDB & cache directory (default: ~/.local/share/treedb-repo-mcp/<slug>-<hash>)")
	fs.StringVar(&f.socketPath, "socket", "", "Unix domain socket path for daemon/proxy IPC")
	fs.StringVar(&f.httpAddr, "http", "", "Optional Streamable HTTP bind address (e.g. 127.0.0.1:7337 or 0.0.0.0:7337)")
	fs.BoolVar(&f.noGitHub, "no-github", false, "Disable GitHub issues/PRs/comments indexing and polling")
	fs.BoolVar(&f.noWatch, "no-watch", false, "Disable filesystem watcher in daemon mode")
	fs.DurationVar(&f.gitPoll, "git-poll", 60*time.Second, "Periodic git fetch + fast-forward interval in daemon mode for clean checkouts (0 to disable)")
	fs.StringVar(&f.gitRemote, "git-remote", "", "Optional git remote name to fetch when --git-poll is enabled (defaults to branch upstream remote or origin)")
	fs.StringVar(&f.gitBranch, "git-branch", "", "Optional git branch to track when --git-poll is enabled (defaults to current branch's upstream)")
	fs.DurationVar(&f.ghPoll, "gh-poll", 60*time.Second, "GitHub incremental poll interval in daemon mode (0 to disable)")
	fs.DurationVar(&f.watchDebounce, "watch-debounce", 1200*time.Millisecond, "Filesystem watch debounce interval")
	fs.DurationVar(&f.maintainInt, "maintain-interval", 5*time.Minute, "Deprecated no-op for live daemon DB maintenance (retained for config/flag backwards compatibility; TreeDB self-maintains storage, text_v2, column parts, and index vacuum automatically)")
	fs.Int64Var(&f.maxFileBytes, "max-file-bytes", 2*1024*1024, "Maximum single repo file size in bytes")
	fs.IntVar(&f.chunkSize, "chunk-size", 3000, "Target chunk size in runes")
	fs.IntVar(&f.chunkOverlap, "chunk-overlap", 300, "Chunk overlap in runes")
	fs.StringVar(&f.includeExt, "include-ext", "", "Comma-separated extra extensions to include (e.g. json,csv)")
	fs.StringVar(&f.excludeExt, "exclude-ext", "", "Comma-separated extra extensions to exclude")
	fs.StringVar(&f.botLogins, "bot-login", "", "Comma-separated extra GitHub logins to treat as bots")
	fs.StringVar(&f.durabilityProfile, "durability-profile", envString("TREEDB_MCP_DURABILITY_PROFILE", config.DurabilityProfileAuto), "TreeDB durability profile (auto, command_wal_durable, or no_wal_fast)")
	fs.StringVar(&f.embedPreset, "embed-preset", os.Getenv("TREEDB_MCP_EMBED_PRESET"), "Named embedding preset (e.g. auto, default, embeddinggemma-2, embeddinggemma-2-256, jina-code-v2, jina-code-v2-onnx, qwen3-embedding-0.6b, bge-m3, lexical)")
	fs.StringVar(&f.embedProvider, "embed-provider", os.Getenv("TREEDB_MCP_EMBED_PROVIDER"), "Optional TreeDB embedding provider (openai_compat, managed_llama, or hashing)")
	fs.BoolVar(&f.embedManaged, "embed-managed", envBool("TREEDB_MCP_EMBED_MANAGED", false), "Auto-provision and manage a local llama-server child process (Metal GPU on Apple Silicon, CPU elsewhere) with idle auto-sleep")
	fs.StringVar(&f.embedIdleTTL, "embed-idle-ttl", envString("TREEDB_MCP_EMBED_IDLE_TTL", "5m"), "Idle auto-sleep timeout for managed local llama-server (0 disables auto-sleep)")
	fs.IntVar(&f.embedDims, "embed-dims", envInt("TREEDB_MCP_EMBED_DIMS", 0), "Embedding vector dimensions (required when --embed-provider is set)")
	fs.StringVar(&f.embedURL, "embed-url", os.Getenv("TREEDB_MCP_EMBED_URL"), "Base URL for openai_compat embedding endpoint")
	fs.StringVar(&f.embedModel, "embed-model", os.Getenv("TREEDB_MCP_EMBED_MODEL"), "Embedding model name for openai_compat")
	fs.StringVar(&f.embedAPIEnv, "embed-api-key-env", os.Getenv("TREEDB_MCP_EMBED_API_KEY_ENV"), "Env var name holding API key for openai_compat")
	fs.IntVar(&f.embedBatch, "embed-batch-size", envInt("TREEDB_MCP_EMBED_BATCH_SIZE", config.DefaultOpenAICompatBatchSize), "Batch size for openai_compat embedding calls")
	fs.BoolVar(&f.embedNorm, "embed-normalize", true, "L2-normalize returned embeddings")
	fs.BoolVar(&f.embedSendDims, "embed-send-dims", false, "Send dimensions field in openai_compat request body")
	fs.StringVar(&f.embedEncodingFormat, "embed-encoding-format", os.Getenv("TREEDB_MCP_EMBED_ENCODING_FORMAT"), "HTTP wire encoding format for openai_compat embeddings (float or base64)")
	fs.StringVar(&f.embedVectorMode, "embed-vector-mode", envString("TREEDB_MCP_EMBED_VECTOR_MODE", config.VectorModeQuantizedRerank), "Default vector query mode (quantized_rerank or exact)")
	fs.IntVar(&f.embedMaxTokens, "embed-max-tokens", envInt("TREEDB_MCP_EMBED_MAX_TOKENS", 0), "Maximum context window tokens for the embedding model (0 disables chunk-size validation)")
	fs.StringVar(&f.embedQueryPrefix, "embed-query-prefix", os.Getenv("TREEDB_MCP_EMBED_QUERY_PREFIX"), "Optional asymmetric instruction prefix prepended only to search queries before embedding")
	fs.BoolVar(&f.enableESCompat, "enable-es-compat", false, "Enable opt-in Elasticsearch-compatible /_search and /_bulk HTTP subset")
	fs.BoolVar(&f.enableESWrite, "enable-es-write", false, "Allow opt-in ES-compatible /_bulk writes to user-managed es_* indices (requires --enable-es-compat)")
	fs.BoolVar(&f.otlpHTTP, "otlp-http", envBool("TREEDB_OTLP_HTTP", false), "Enable opt-in OTLP/HTTP receiver (/v1/traces, /v1/logs, /v1/metrics) in multi-repo daemon mode (env: TREEDB_OTLP_HTTP=1)")
	fs.IntVar(&f.otlpQueueSize, "otlp-queue-size", 4096, "Bounded OTLP/HTTP async ingest queue capacity in spans")
	fs.StringVar(&f.tracesRawTTL, "traces-raw-ttl", "14d", "Tier-1 retention TTL for heavy trace payload fields (e.g. 14d, 336h)")
	fs.StringVar(&f.tracesMetaTTL, "traces-meta-ttl", "90d", "Tier-2 retention TTL for trace span metadata records (e.g. 90d, 2160h)")
}

func resolveEncryptionKeyRing(enabled bool, keyFile, keyEnv string) (treedb.EncryptionKeyRing, error) {
	keyFile = strings.TrimSpace(keyFile)
	keyEnv = strings.TrimSpace(keyEnv)
	if !enabled {
		if keyFile != "" || keyEnv != "" {
			return nil, errors.New("--encrypt-key-file / --encrypt-key-env require --encrypt-at-rest")
		}
		return nil, nil
	}
	if keyFile == "" && keyEnv == "" {
		return nil, errors.New("--encrypt-at-rest requires --encrypt-key-file or --encrypt-key-env")
	}
	if keyFile != "" && keyEnv != "" {
		return nil, errors.New("specify only one of --encrypt-key-file or --encrypt-key-env")
	}
	var (
		key []byte
		err error
	)
	if keyFile != "" {
		key, err = crypto.LoadRawKeyFromFile(keyFile)
	} else {
		key, err = crypto.LoadRawKeyFromEnv(keyEnv)
	}
	if err != nil {
		return nil, fmt.Errorf("load Tier-3 encryption key: %w", err)
	}
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	ring, err := treedb.NewSingleKeyRing(1, key)
	if err != nil {
		return nil, fmt.Errorf("initialize Tier-3 encryption keyring: %w", err)
	}
	return ring, nil
}

func parseDurationWithDays(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "D") {
		numStr := strings.TrimSpace(s[:len(s)-1])
		days, err := strconv.ParseFloat(numStr, 64)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("invalid day duration %q", raw)
		}
		return time.Duration(days * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

func envString(key, def string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	return v
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envBool(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (f commonFlags) toConfig() (config.Config, error) {
	cfg, err := config.DefaultConfig(f.repoDir)
	if err != nil {
		return config.Config{}, err
	}
	if f.githubRepo != "" {
		cfg.GitHubRepo = f.githubRepo
	}
	if f.dataDir != "" {
		cfg.DataDir = f.dataDir
		if f.socketPath == "" {
			cfg.SocketPath = config.DefaultSocketPath(f.dataDir, "daemon.sock", "")
		}
	}
	if f.socketPath != "" {
		cfg.SocketPath = f.socketPath
	}
	if f.httpAddr != "" {
		cfg.HTTPAddr = f.httpAddr
	}
	cfg.DisableGitHub = f.noGitHub
	cfg.DisableWatch = f.noWatch
	cfg.GitPollInterval = f.gitPoll
	cfg.GitRemote = strings.TrimSpace(f.gitRemote)
	cfg.GitBranch = strings.TrimSpace(f.gitBranch)
	if err := cfg.ValidateGitPoll(); err != nil {
		return config.Config{}, err
	}
	cfg.GitHubPollInterval = f.ghPoll
	cfg.WatchDebounce = f.watchDebounce
	cfg.MaintainInterval = f.maintainInt
	if f.maxFileBytes > 0 {
		cfg.MaxFileBytes = f.maxFileBytes
	}
	if strings.TrimSpace(f.sourceKind) != "" {
		normKind, err := config.NormalizeSourceKind(f.sourceKind)
		if err != nil {
			return config.Config{}, err
		}
		cfg.SourceKind = normKind
	}
	if f.indexPDFs.set {
		cfg.SetIndexPDFs(f.indexPDFs.val)
	}
	cfg.IndexPDFs = cfg.EffectiveIndexPDFs()
	if f.indexRichDocs.set {
		cfg.SetIndexRichDocs(f.indexRichDocs.val)
	}
	cfg.IndexRichDocs = cfg.EffectiveIndexRichDocs()
	if f.maxDocBytes > 0 {
		cfg.MaxDocBytes = f.maxDocBytes
	}
	if strings.TrimSpace(f.pdfExtractor) != "" {
		cfg.PDFExtractor = strings.TrimSpace(f.pdfExtractor)
	}
	if strings.TrimSpace(f.pdfOCR) != "" {
		cfg.PDFOCR = strings.TrimSpace(f.pdfOCR)
	}
	if strings.TrimSpace(f.pdfOCRCmd) != "" {
		cfg.PDFOCRCmd = strings.TrimSpace(f.pdfOCRCmd)
	}
	if f.pdfOCRConcurrency != 0 {
		cfg.PDFOCRConcurrency = f.pdfOCRConcurrency
	}
	if f.pdfOCRMaxPages != 0 {
		cfg.PDFOCRMaxPages = f.pdfOCRMaxPages
	}
	if f.pdfOCRTimeout != 0 {
		cfg.PDFOCRTimeout = f.pdfOCRTimeout
	}
	if f.pdfMaxPages > 0 {
		cfg.PDFMaxPages = f.pdfMaxPages
	}
	if f.pdfChunkSize > 0 {
		cfg.PDFChunkSizeRunes = f.pdfChunkSize
	}
	if f.pdfChunkOverlap > 0 {
		cfg.PDFChunkOverlapRunes = f.pdfChunkOverlap
	}
	if f.chunkSize > 0 {
		cfg.ChunkSizeRunes = f.chunkSize
	}
	if f.chunkOverlap >= 0 {
		cfg.ChunkOverlapRunes = f.chunkOverlap
	}
	if exts := splitCSV(f.includeExt); len(exts) > 0 {
		cfg.IncludeExtensions = append(cfg.IncludeExtensions, exts...)
	}
	if exts := splitCSV(f.excludeExt); len(exts) > 0 {
		cfg.ExcludeExtensions = append(cfg.ExcludeExtensions, exts...)
	}
	if bots := splitCSV(f.botLogins); len(bots) > 0 {
		cfg.BotLogins = append(cfg.BotLogins, bots...)
	}
	cfg.DurabilityProfile = strings.TrimSpace(f.durabilityProfile)
	if embCfg, err := f.buildEmbeddingConfigForSourceKind(cfg.ResolvedSourceKind()); err != nil {
		return config.Config{}, err
	} else {
		cfg.Embedding = embCfg
	}
	cfg.EnableESCompat = f.enableESCompat
	cfg.EnableESWrite = f.enableESWrite
	if err := cfg.ValidateESCompat(); err != nil {
		return config.Config{}, err
	}
	if err := cfg.ValidateDurabilityProfile(); err != nil {
		return config.Config{}, err
	}
	if err := cfg.ValidatePDFOCR(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

func (f commonFlags) daemonAutoStartArgs(cfg config.Config) []string {
	args := []string{
		"daemon",
		"--repo", cfg.RepoDir,
		"--data-dir", cfg.DataDir,
		"--socket", cfg.SocketPath,
		"--git-poll", cfg.GitPollInterval.String(),
		"--gh-poll", cfg.GitHubPollInterval.String(),
		"--watch-debounce", cfg.WatchDebounce.String(),
		"--maintain-interval", cfg.MaintainInterval.String(),
		"--max-file-bytes", strconv.FormatInt(cfg.MaxFileBytes, 10),
		"--chunk-size", strconv.Itoa(cfg.ChunkSizeRunes),
		"--chunk-overlap", strconv.Itoa(cfg.ChunkOverlapRunes),
	}
	if cfg.GitHubRepo != "" {
		args = append(args, "--github-repo", cfg.GitHubRepo)
	}
	if cfg.SourceKind != "" {
		args = append(args, "--source-kind", cfg.SourceKind)
	}
	if cfg.IndexPDFsOverride != nil {
		args = append(args, "--index-pdfs="+strconv.FormatBool(*cfg.IndexPDFsOverride))
	}
	if cfg.IndexRichDocsOverride != nil {
		args = append(args, "--index-rich-docs="+strconv.FormatBool(*cfg.IndexRichDocsOverride))
	}
	if cfg.EffectiveIndexPDFs() ||
		cfg.EffectiveIndexRichDocs() ||
		cfg.EffectiveMaxDocBytes() != config.DefaultMaxDocBytes ||
		cfg.EffectivePDFMaxPages() != config.DefaultPDFMaxPages ||
		cfg.EffectivePDFChunkSizeRunes() != config.DefaultPDFChunkSizeRunes ||
		cfg.EffectivePDFChunkOverlapRunes() != config.DefaultPDFChunkOverlapRunes ||
		cfg.PDFExtractor != "" || cfg.PDFOCR != "" || cfg.PDFOCRCmd != "" ||
		cfg.EffectivePDFOCRConcurrency() != config.DefaultPDFOCRConcurrency ||
		cfg.EffectivePDFOCRMaxPages() != config.DefaultPDFOCRMaxPages ||
		cfg.EffectivePDFOCRTimeout() != config.DefaultPDFOCRTimeout {
		args = append(args,
			"--max-doc-bytes", strconv.FormatInt(cfg.EffectiveMaxDocBytes(), 10),
			"--pdf-max-pages", strconv.Itoa(cfg.EffectivePDFMaxPages()),
			"--pdf-chunk-size", strconv.Itoa(cfg.EffectivePDFChunkSizeRunes()),
			"--pdf-chunk-overlap", strconv.Itoa(cfg.EffectivePDFChunkOverlapRunes()),
			"--pdf-ocr-concurrency", strconv.Itoa(cfg.EffectivePDFOCRConcurrency()),
			"--pdf-ocr-max-pages", strconv.Itoa(cfg.EffectivePDFOCRMaxPages()),
			"--pdf-ocr-timeout", cfg.EffectivePDFOCRTimeout().String(),
		)
		if cfg.PDFExtractor != "" {
			args = append(args, "--pdf-extractor", cfg.PDFExtractor)
		}
		if cfg.PDFOCR != "" {
			args = append(args, "--pdf-ocr", cfg.PDFOCR)
		}
		if cfg.PDFOCRCmd != "" {
			args = append(args, "--pdf-ocr-cmd", cfg.PDFOCRCmd)
		}
	}
	if cfg.HTTPAddr != "" {
		args = append(args, "--http", cfg.HTTPAddr)
	}
	if cfg.EnableESCompat {
		args = append(args, "--enable-es-compat")
	}
	if cfg.EnableESWrite {
		args = append(args, "--enable-es-write")
	}
	if cfg.GitPollInterval > 0 {
		if cfg.GitRemote != "" {
			args = append(args, "--git-remote", cfg.GitRemote)
		}
		if cfg.GitBranch != "" {
			args = append(args, "--git-branch", cfg.GitBranch)
		}
	}
	if cfg.DisableGitHub {
		args = append(args, "--no-github")
	}
	if cfg.DisableWatch {
		args = append(args, "--no-watch")
	}
	if f.includeExt != "" {
		args = append(args, "--include-ext", f.includeExt)
	}
	if f.excludeExt != "" {
		args = append(args, "--exclude-ext", f.excludeExt)
	}
	if f.botLogins != "" {
		args = append(args, "--bot-login", f.botLogins)
	}
	args = append(args, "--durability-profile", cfg.EffectiveDurabilityProfile())
	if cfg.Embedding.Enabled() {
		args = append(args,
			"--embed-provider", cfg.Embedding.Provider,
			"--embed-dims", strconv.Itoa(cfg.Embedding.Dimensions),
			"--embed-batch-size", strconv.Itoa(cfg.Embedding.BatchSize),
			"--embed-normalize="+strconv.FormatBool(cfg.Embedding.Normalize),
			"--embed-send-dims="+strconv.FormatBool(cfg.Embedding.SendDimensions),
		)
		if cfg.Embedding.BaseURL != "" {
			args = append(args, "--embed-url", cfg.Embedding.BaseURL)
		}
		if cfg.Embedding.Model != "" {
			args = append(args, "--embed-model", cfg.Embedding.Model)
		}
		if cfg.Embedding.APIKeyEnv != "" {
			args = append(args, "--embed-api-key-env", cfg.Embedding.APIKeyEnv)
		}
		if cfg.Embedding.EncodingFormat != "" {
			args = append(args, "--embed-encoding-format", cfg.Embedding.EncodingFormat)
		}
		if cfg.Embedding.VectorMode != "" {
			args = append(args, "--embed-vector-mode", cfg.Embedding.VectorMode)
		}
		if cfg.Embedding.MaxContextTokens > 0 {
			args = append(args, "--embed-max-tokens", strconv.Itoa(cfg.Embedding.MaxContextTokens))
		}
		if cfg.Embedding.QueryPrefix != "" {
			args = append(args, "--embed-query-prefix", cfg.Embedding.QueryPrefix)
		}
	}
	return args
}

func usage() {
	fmt.Fprintf(os.Stderr, `treedb-repo-mcp %s — TreeDB-backed repository + GitHub search MCP server

Usage:
  treedb-repo-mcp <command> [flags]

Commands:
  setup    Auto-wire MCP config & agent directives for Antigravity, Codex, Claude Code, and Cursor
  sync     One-shot incremental repo + GitHub sync and TreeDB text-v2 maintenance (supports --config for multi-repo)
  daemon   Run persistent sync daemon (fsnotify + git fast-forward poller + GitHub poller + Unix socket / Streamable HTTP MCP; supports --config)
  mcp      Run stdio MCP server (proxies to daemon by default, or use --readonly for direct RO mode; supports --config)
  memory-serve  Run standalone zero-repo Agentic Memory MCP server (stdio or --http)
  agent    Active agent fleet & low-resource push CLI: agent watch|list|send|heartbeat
  trace-tail  Incrementally tail AGY transcript.jsonl files into OTLP /v1/traces and agent presence heartbeats
  embed-warmup  Pre-download and verify managed local llama-server (Metal GPU on Apple Silicon)
  embed-presets List built-in embedding model presets
  repo     Manage multi-repo registry: repo add <path>, repo remove <name>, repo list
  repos    Inspect multi-repo freshness/health status: repos status [--config ...] [--json]
  query    Run a quick CLI search against the indexed TreeDB store
  graph    Traverse the AST call graph (summary, callers, callees, blast_radius, call_path)
  status   Print store and TreeDB text-v2 storage status as JSON (supports --config)
  db       TreeDB JSONL export/import & in-place format migration: db export-jsonl|import-jsonl|migrate-format
  key      Envelope encryption keystore lifecycle: key status|rotate-kek|shred-tenant
  pack     Build a portable, zstd-compressed physical TreeDB release pack (treedb-index-<shortsha>.tar.zst)
  verify-pack  Verify a physical TreeDB release pack (checksums, manifest parity, safe extract, RO smoke query)
  fetch    Fetch, verify, and cache a physical TreeDB release pack from GitHub Releases (<owner>/<repo>[@<tag>])
  resolve  Resolve pinned lockfile dependencies (Go, npm/pnpm/yarn, Cargo, uv/poetry/pip) to GitHub release packs
  hub      Validate and build the zero-hosting federated pack catalog: hub validate|build
  cache    Inspect or prune the local physical release-pack cache: cache ls|prune
  version  Print server version
`, mcpserver.ServerVersion)
}

func main() {
	daemon.AdoptAutoStartLockFD()
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	defer localembed.DefaultManager().Shutdown()
	if len(args) == 0 {
		usage()
		return 2
	}
	cmd := args[0]
	args = args[1:]

	var err error
	switch cmd {
	case "setup":
		err = runSetup(args)
	case "doctor":
		err = runDoctor(args)
	case "bug-report":
		err = runBugReport(args)
	case "feedback":
		err = runFeedback(args)
	case "service":
		err = runServiceCommand(args)
	case "sync":
		err = runSync(args)
	case "daemon":
		err = runDaemon(args)
	case "mcp":
		err = runMCP(args)
	case "repo":
		err = runRepoCommand(args)
	case "repos":
		err = runReposCommand(args)
	case "dashboard":
		err = runDashboardCommand(args)
	case "query":
		err = runQuery(args)
	case "graph":
		err = runGraph(args)
	case "status":
		err = runStatus(args)
	case "embed-presets":
		err = runEmbedPresets(args)
	case "embed-warmup":
		err = runEmbedWarmup(args)
	case "snapshot":
		err = runSnapshot(args)
	case "pull":
		err = runPull(args)
	case "pack":
		err = runPack(args)
	case "verify-pack":
		err = runVerifyPack(args)
	case "fetch":
		err = runFetch(args)
	case "resolve":
		err = runResolve(args)
	case "hub":
		err = runHub(args)
	case "cache":
		err = runCache(args)
	case "memory-serve":
		err = runMemoryServe(args)
	case "agent":
		err = runAgentCommand(args)
	case "trace-tail":
		err = runTraceTail(args)
	case "db":
		err = runDBCommand(args)
	case "key":
		err = runKeyCommand(args)
	case "version", "--version", "-v":
		fmt.Printf("%s %s\n", mcpserver.ServerName, mcpserver.ServerVersion)
		return 0
	case "-h", "--help", "help":
		usage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

func isFreshColdSyncStore(st *store.Store) bool {
	if st == nil {
		return false
	}
	if _, hasPrevRepo, err := st.GetSyncState("repo"); err != nil || hasPrevRepo {
		return false
	}
	summaries, err := st.StorageSummaries()
	if err != nil {
		return false
	}
	for _, sum := range summaries {
		if sum.LiveDocuments != 0 || sum.DeletedDocuments != 0 || sum.StalePostings != 0 {
			return false
		}
	}
	return true
}

type syncMaintainAction string

const (
	syncMaintainSkip        syncMaintainAction = "skip"
	syncMaintainCompactOnly syncMaintainAction = "compact"
	syncMaintainFull        syncMaintainAction = "full"
)

func detectCgroupMemoryLimitBytes() int64 {
	parseLimit := func(path string) int64 {
		raw, err := os.ReadFile(path)
		if err != nil {
			return 0
		}
		s := strings.TrimSpace(string(raw))
		if s == "" || s == "max" {
			return 0
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v <= 0 {
			return 0
		}
		return v
	}
	const cgroupRoot = "/sys/fs/cgroup"
	var minLimit int64
	updateMin := func(v int64) {
		if v > 0 && (minLimit == 0 || v < minLimit) {
			minLimit = v
		}
	}
	// Walk the process's cgroup v2 path and all visible ancestors up to
	// /sys/fs/cgroup, taking the smallest positive memory.max.
	if raw, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "0::") {
				rel := strings.TrimPrefix(strings.TrimSpace(line), "0::")
				dir := filepath.Clean(filepath.Join(cgroupRoot, rel))
				for {
					updateMin(parseLimit(filepath.Join(dir, "memory.max")))
					if dir == cgroupRoot || dir == "/" || dir == "." {
						break
					}
					parent := filepath.Dir(dir)
					if parent == dir || !strings.HasPrefix(parent, cgroupRoot) {
						break
					}
					dir = parent
				}
			}
		}
	}
	updateMin(parseLimit(filepath.Join(cgroupRoot, "memory.max")))
	return minLimit
}

func applyAutoMemoryLimit(syncMode bool) func() {
	if os.Getenv("GOGC") != "" || os.Getenv("GOMEMLIMIT") != "" {
		return func() {}
	}
	cgroupLimit := detectCgroupMemoryLimitBytes()
	if syncMode {
		limit := int64(1024 << 20)
		if cgroupLimit > 0 {
			if scaled := (cgroupLimit * 72) / 100; scaled > 128<<20 && scaled < limit {
				limit = scaled
			}
		}
		prevGC := debug.SetGCPercent(50)
		prevLimit := debug.SetMemoryLimit(limit)
		return func() {
			debug.SetGCPercent(prevGC)
			debug.SetMemoryLimit(prevLimit)
		}
	}
	if cgroupLimit > 0 {
		limit := (cgroupLimit * 78) / 100
		if limit >= 128<<20 {
			prevLimit := debug.SetMemoryLimit(limit)
			return func() {
				debug.SetMemoryLimit(prevLimit)
			}
		}
	}
	return func() {}
}

func resolveSyncMaintainPlan(mode string, freshBefore bool, filesDeleted int, st *store.Store) (action syncMaintainAction, resolvedMode string) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "skip":
		return syncMaintainSkip, "skip"
	case "full":
		return syncMaintainFull, "full"
	case "compact":
		return syncMaintainCompactOnly, "compact"
	default:
		needsCompact, err := st.NeedsStorageCompaction()
		freshCleanSync := freshBefore && filesDeleted == 0 && err == nil && !needsCompact
		if freshCleanSync {
			if st != nil && st.NeedsLeafCompaction() {
				return syncMaintainCompactOnly, "auto:compact"
			}
			return syncMaintainSkip, "auto:skip"
		}
		return syncMaintainFull, "auto:full"
	}
}

func runSync(args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	fromCacheOnly := fs.Bool("gh-from-cache", false, "Index GitHub items from local JSONL cache without calling GitHub API")
	skipRepo := fs.Bool("no-repo", false, "Skip local repository file indexing")
	factsPath := fs.String("facts", "", "Path to structured facts file (.csv, .tsv, .jsonl, .ndjson, .xlsx, .sql) to ingest into TreeDB")
	factsNamespace := fs.String("facts-namespace", facts.DefaultNamespace, "Namespace for --facts ingestion")
	factsKey := fs.String("facts-key", "", "Column/field name to use as subject_id for --facts ingestion (default: row_1, row_2, ...)")
	factsTable := fs.String("facts-table", "", "Worksheet name (.xlsx) or table name (.sql) for --facts ingestion")
	noMaintain := fs.Bool("no-maintain", false, "Skip TreeDB text-v2 posting-block sealing and storage compaction")
	asJSON := fs.Bool("json", false, "Print full multi-repo status JSON instead of a compact summary")
	cpuProfile := fs.String("cpuprofile", envString("TREEDB_MCP_CPUPROFILE", ""), "Write CPU pprof profile of sync to file")
	memProfile := fs.String("memprofile", envString("TREEDB_MCP_MEMPROFILE", ""), "Write heap pprof profile of sync to file")
	_ = fs.Parse(args)

	if path := strings.TrimSpace(*cpuProfile); path != "" {
		f, err := os.Create(path)
		if err != nil {
			return fmt.Errorf("create cpuprofile %q: %w", path, err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("start cpuprofile %q: %w", path, err)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}
	if path := strings.TrimSpace(*memProfile); path != "" {
		defer func() {
			runtime.GC()
			f, err := os.Create(path)
			if err != nil {
				log.Printf("[sync] write memprofile %q failed: %v", path, err)
				return
			}
			if err := pprof.WriteHeapProfile(f); err != nil {
				log.Printf("[sync] write memprofile %q failed: %v", path, err)
			}
			_ = f.Close()
		}()
	}

	if cf.enableESWrite && !cf.enableESCompat {
		return fmt.Errorf("--enable-es-write requires --enable-es-compat")
	}
	if strings.TrimSpace(cf.configPath) != "" {
		defer applyAutoMemoryLimit(true)()
		ctx, cancel := signalContext()
		defer cancel()
		return runMultiSyncWithFormat(ctx, cf.configPath, *fromCacheOnly, *skipRepo, *noMaintain, *asJSON)
	}

	cfg, err := cf.toConfig()
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	defer applyAutoMemoryLimit(true)()

	st, err := store.OpenForSync(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	logf := func(format string, a ...any) {
		log.Printf(format, a...)
	}

	freshBefore := isFreshColdSyncStore(st)
	filesDeleted := 0
	var incomplete error // reported at the end: everything else is still synced

	if !*skipRepo {
		start := time.Now()
		rStats, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{Logf: logf})
		if err != nil {
			return fmt.Errorf("sync repo: %w", err)
		}
		filesDeleted = rStats.FilesDeleted
		incomplete = rStats.IncompleteError()
		logf("[sync] repo complete in %s: seen=%d indexed=%d unchanged=%d deleted=%d skipped=%d chunks=%d head=%s",
			time.Since(start).Round(time.Millisecond), rStats.TotalSeen, rStats.FilesIndexed, rStats.FilesUnchanged,
			rStats.FilesDeleted, rStats.FilesSkipped, rStats.ChunksWritten, rStats.HeadSHA)
	}

	if !cfg.IsCorpus() && !cfg.DisableGitHub && cfg.GitHubRepo != "" {
		var client *ingest.GitHubClient
		if !*fromCacheOnly {
			client, err = ingest.NewGitHubClient("")
			if err != nil {
				return fmt.Errorf("github client: %w (pass --no-github to skip GitHub indexing)", err)
			}
			client.Logf = logf
		}
		start := time.Now()
		gStats, err := ingest.SyncGitHub(ctx, st, client, *fromCacheOnly)
		if err != nil {
			return fmt.Errorf("sync github: %w", err)
		}
		logf("[sync] github (%s) complete in %s: issues=%d prs=%d comments=%d gql_reqs=%d cost=%d rate_remaining=%d",
			cfg.GitHubRepo, time.Since(start).Round(time.Millisecond),
			gStats.IssuesFetched, gStats.PRsFetched, gStats.CommentsFetched,
			gStats.GraphQLRequests, gStats.GraphQLCostTotal, gStats.RateRemaining)
	}

	if strings.TrimSpace(*factsPath) != "" {
		start := time.Now()
		fStats, err := facts.SyncFacts(ctx, st, facts.SyncOptions{
			Path:      *factsPath,
			Namespace: *factsNamespace,
			KeyColumn: *factsKey,
			Table:     *factsTable,
			Logf:      logf,
		})
		if err != nil {
			return fmt.Errorf("sync facts: %w", err)
		}
		logf("[sync] facts complete in %s: source=%s namespace=%s skipped=%v rows=%d changed=%d unchanged=%d deleted=%d facts_written=%d facts_deleted=%d",
			time.Since(start).Round(time.Millisecond), fStats.Source, fStats.Namespace, fStats.Skipped,
			fStats.RowsRead, fStats.RowsChanged, fStats.RowsUnchanged, fStats.RowsDeleted,
			fStats.FactsWritten, fStats.FactsDeleted)
	}

	if !*noMaintain {
		action, resolvedMode := resolveSyncMaintainPlan(
			os.Getenv("TREEDB_MCP_SYNC_MAINTAIN_MODE"),
			freshBefore,
			filesDeleted,
			st,
		)
		switch action {
		case syncMaintainCompactOnly:
			start := time.Now()
			if err := st.CompactStorage(ctx); err != nil {
				return fmt.Errorf("treedb compact storage: %w", err)
			}
			logf("[sync] treedb storage compaction complete in %s: mode=%s",
				time.Since(start).Round(time.Millisecond), resolvedMode)
		case syncMaintainFull:
			start := time.Now()
			mStats, err := st.Maintain(ctx, true, true)
			if err != nil {
				return fmt.Errorf("treedb maintain: %w", err)
			}
			logf("[sync] treedb maintenance complete in %s: mode=%s collections=%d rewritten=%d compacted=%v",
				time.Since(start).Round(time.Millisecond), resolvedMode, mStats.CollectionsScanned, mStats.IndexesRewritten, mStats.StorageCompacted)
		default:
			logf("[sync] treedb maintenance skipped (mode=%s)", resolvedMode)
		}
	}

	rep := daemon.BuildStatusReport(st, nil)
	if err := st.Close(); err != nil {
		return fmt.Errorf("close store: %w", err)
	}
	b, _ := jsoncodec.MarshalIndent(rep, "", "  ")
	fmt.Println(string(b))
	return incomplete
}

func resolveCLIProfile(profileFlag string, codeOnly bool) (string, error) {
	raw := strings.TrimSpace(profileFlag)
	norm, err := mcpserver.NormalizeProfile(raw)
	if err != nil {
		return "", err
	}
	if codeOnly {
		if raw != "" && norm != mcpserver.ProfileCode && norm != mcpserver.ProfileFull {
			return "", fmt.Errorf("--code-only cannot be combined with --profile=%s", raw)
		}
		return mcpserver.ProfileCode, nil
	}
	return norm, nil
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	var secFlags tracesSecurityFlags
	bindTracesSecurityFlags(fs, &secFlags)
	skipInitialSync := fs.Bool("skip-initial-sync", false, "Do not run initial incremental sync before opening MCP listeners")
	httpBestEffort := fs.Bool("http-best-effort", false, "Keep running on Unix socket if --http bind fails (used by stdio auto-start)")
	disableTracesDB := fs.Bool("disable-traces-db", false, "Disable the dedicated traces-db TraceStore in multi-repo daemon mode")
	enablePprof := fs.Bool("pprof", envBool("TREEDB_MCP_PPROF", false), "Enable opt-in loopback-only /debug/pprof/ endpoint (non-loopback and proxied requests rejected with 403; env: TREEDB_MCP_PPROF=1)")
	codeOnly := fs.Bool("code-only", false, "Alias for --profile=code (expose only core code navigation MCP tools)")
	profileFlag := fs.String("profile", "", "MCP tool profile: full (default), code, docs, or review")
	_ = fs.Parse(args)

	profile, err := resolveCLIProfile(*profileFlag, *codeOnly)
	if err != nil {
		return err
	}

	defer applyAutoMemoryLimit(false)()

	if cf.enableESWrite && !cf.enableESCompat {
		return fmt.Errorf("--enable-es-write requires --enable-es-compat")
	}
	if strings.TrimSpace(cf.configPath) != "" {
		rawTTL, err := parseDurationWithDays(cf.tracesRawTTL)
		if err != nil {
			return fmt.Errorf("invalid --traces-raw-ttl: %w", err)
		}
		metaTTL, err := parseDurationWithDays(cf.tracesMetaTTL)
		if err != nil {
			return fmt.Errorf("invalid --traces-meta-ttl: %w", err)
		}
		encKeyRing, err := resolveEncryptionKeyRing(secFlags.encryptAtRest, secFlags.encryptKeyFile, secFlags.encryptKeyEnv)
		if err != nil {
			return err
		}
		explicit := collectExplicitFlags(fs)
		otlpExplicit := explicit["otlp-http"] || strings.TrimSpace(os.Getenv("TREEDB_OTLP_HTTP")) != ""
		pprofExplicit := explicit["pprof"] || strings.TrimSpace(os.Getenv("TREEDB_MCP_PPROF")) != ""
		otlpCfg := daemon.OTLPConfig{
			Enabled:                 cf.otlpHTTP,
			Explicit:                otlpExplicit,
			QueueSize:               cf.otlpQueueSize,
			TracesRawTTL:            rawTTL,
			TracesMetaTTL:           metaTTL,
			TracesEncryptionKeyRing: encKeyRing,
			TracesEngineRLS:         secFlags.tracesEngineRLS,
		}
		ctx, cancel := signalContext()
		defer cancel()
		return runMultiDaemon(ctx, cf.configPath, cf.socketPath, cf.httpAddr, *skipInitialSync, *httpBestEffort, *disableTracesDB, *enablePprof, pprofExplicit, profile, otlpCfg)
	}
	if secFlags.encryptAtRest || strings.TrimSpace(secFlags.encryptKeyFile) != "" || strings.TrimSpace(secFlags.encryptKeyEnv) != "" || secFlags.tracesEngineRLS {
		return errors.New("--encrypt-at-rest and --traces-engine-rls require multi-repo daemon mode (--config)")
	}

	cfg, err := cf.toConfig()
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	st, err := store.OpenForDaemonWithOptions(cfg, store.DaemonOpenOptions{
		NotifyError: func(err error) {
			log.Printf("[daemon] treedb background error: %v", err)
		},
	})
	if err != nil {
		return err
	}

	d, err := daemon.New(st, daemon.Options{Logf: log.Printf, EnablePprof: *enablePprof})
	if err != nil {
		_ = st.Close()
		return err
	}
	return serveAndCloseDaemon(d.Close, func() error {
		waitBG := d.StartBackgroundSync(ctx)
		var waitInit func()
		srv := mcpserver.New(st, d)
		if err := srv.SetProfile(profile); err != nil {
			return err
		}
		waitSweeper := srv.StartComputeWaitlistSweeper(ctx, coord.ComputeWaitlistSweeperConfig{
			Logf: log.Printf,
		})
		serveErr := d.ServeWithReady(ctx, srv, func() {
			if !*skipInitialSync {
				waitInit = d.StartInitialSync(ctx)
			}
		})
		cancel()
		if waitInit != nil {
			waitInit()
		}
		waitSweeper()
		waitBG()
		return serveErr
	})
}

func serveAndCloseDaemon(closeDaemon func() error, serve func() error) (err error) {
	defer func() {
		if closeErr := closeDaemon(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close daemon: %w", closeErr))
		}
	}()
	return serve()
}

func runMCP(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runMCPWithIO(ctx, args, os.Stdin, os.Stdout, os.Stderr, nil)
}

func runMCPWithIO(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, onListen func(addr string)) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	var pf packFlags
	bindPackFlags(fs, &pf)
	readOnly := fs.Bool("readonly", false, "Open TreeDB directly in read-only mode without connecting to or starting a daemon")
	noAutoStart := fs.Bool("no-autostart", false, "Do not auto-start the daemon if the Unix socket is not listening")
	codeOnly := fs.Bool("code-only", false, "Alias for --profile=code (expose only core code navigation MCP tools)")
	profileFlag := fs.String("profile", "", "MCP tool profile: full (default), code, docs, or review")
	refreshInterval := fs.Duration("refresh-interval", 0, "Optional background release-pack manifest refresh interval in --pack mode (0 disables polling)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	profile, err := resolveCLIProfile(*profileFlag, *codeOnly)
	if err != nil {
		return err
	}

	if strings.TrimSpace(pf.pack) != "" {
		explicit := collectExplicitFlags(fs)
		return runPackMCPWithIO(ctx, pf, cf, explicit, *refreshInterval, profile, stdin, stdout, stderr, onListen)
	}

	if cf.enableESWrite && !cf.enableESCompat {
		return fmt.Errorf("--enable-es-write requires --enable-es-compat")
	}
	if strings.TrimSpace(cf.configPath) != "" {
		return runMultiMCP(ctx, cf.configPath, cf.socketPath, cf.httpAddr, *readOnly, *noAutoStart, profile)
	}

	cfg, err := cf.toConfig()
	if err != nil {
		return err
	}

	if *readOnly {
		st, err := store.Open(cfg, true)
		if err != nil {
			return err
		}
		defer st.Close()
		srv := mcpserver.New(st, nil)
		if err := srv.SetProfile(profile); err != nil {
			return err
		}
		return srv.ServeStdio(ctx, stdin, stdout)
	}

	var autoArgs []string
	if !*noAutoStart {
		autoArgs = cf.daemonAutoStartArgs(cfg)
	}
	return mcpserver.RunStdioProxyWithProfile(ctx, cfg.SocketPath, autoArgs, stdin, stdout, profile)
}

func printPrettyJSON(raw []byte) error {
	return printPrettyJSONTo(os.Stdout, raw)
}

func printPrettyJSONTo(w io.Writer, raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var buf bytes.Buffer
	if err := jsoncodec.Indent(&buf, trimmed, "", "  "); err != nil {
		fmt.Fprintln(w, string(trimmed))
		return nil
	}
	fmt.Fprintln(w, buf.String())
	return nil
}

func runQuery(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runQueryWithWriters(ctx, args, os.Stdout, os.Stderr)
}

func runQueryWithWriters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	var pf packFlags
	bindPackFlags(fs, &pf)
	direct := fs.Bool("direct", false, "Bypass running daemon Unix socket and open TreeDB directly in read-only mode")
	target := fs.String("target", "all", "Search target: all, code, github, phrase, symbol")
	ref := fs.String("ref", "", "Optional git commit SHA, branch, or HEAD for commit-exact fail-closed overlay search")
	mode := fs.String("mode", "lexical", "Search mode: lexical, hybrid, vector")
	vectorMode := fs.String("vector-mode", "", "Vector query mode override: quantized_rerank or exact")
	operator := fs.String("operator", "", "Lexical operator: or, and (default: auto; and for compound identifiers, or otherwise)")
	queryMode := fs.String("query-mode", "literal", "Query parser mode: literal, boolean")
	fuzzy := fs.String("fuzzy", "", "Lexical fuzzy mode: auto (default), off, variants")
	topK := fs.Int("top-k", 10, "Maximum hits to return")
	topDir := fs.String("top-dir", "", "Filter code/symbols by top_dir")
	ext := fs.String("ext", "", "Filter code by extension")
	lang := fs.String("lang", "", "Filter code/symbols by language (go, c, cpp, rust, python, typescript, javascript, java)")
	kind := fs.String("kind", "", "Filter symbols by kind (func, method, struct, interface, class, trait, enum, type, const, var, macro)")
	defsOnly := fs.Bool("defs-only", false, "For --target symbol: return only symbol definitions (is_def=true)")
	scope := fs.String("scope", "all", "GitHub scope: all, issues, prs, comments")
	state := fs.String("state", "", "GitHub state: open, closed, merged")
	excludeBots := fs.Bool("exclude-bots", false, "Exclude bot-authored GitHub items and comments")
	slop := fs.Int("slop", 0, "Phrase slop")
	collection := fs.String("collection", "repo", "Phrase collection: repo, gh_items, gh_comments")
	responseMode := fs.String("response-mode", "", "Response format: compact (default), passage, chunk")
	maxPassageRunes := fs.Int("max-passage-runes", 0, "Maximum UTF-8 runes for --response-mode=passage (default: 900)")
	explain := fs.Bool("explain", false, "Include TreeDB execution telemetry")
	if err := fs.Parse(args); err != nil {
		return err
	}

	q := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if q == "" {
		return errors.New("query text is required")
	}

	var cfg config.Config
	var err error
	var releasePackPin func()
	var resolvedPack resolvedPackSource
	defer func() {
		if releasePackPin != nil {
			releasePackPin()
		}
	}()
	isPackMode := strings.TrimSpace(pf.pack) != ""
	if isPackMode {
		explicit := collectExplicitFlags(fs)
		if err := validatePackFlagExclusion(explicit); err != nil {
			return err
		}
		embedCfg, err := buildExplicitPackEmbeddingConfig(cf, explicit)
		if err != nil {
			return err
		}
		resolved, err := resolvePackSource(ctx, pf, embedCfg)
		if err != nil {
			return err
		}
		resolvedPack = resolved
		releasePackPin = resolved.ReleasePin
		cfg = buildReadOnlyPackConfigFromResolved(resolved, embedCfg)
	} else {
		if cf.enableESWrite && !cf.enableESCompat {
			return fmt.Errorf("--enable-es-write requires --enable-es-compat")
		}
		if strings.TrimSpace(cf.configPath) != "" {
			return errors.New("query does not accept --config; use `treedb-repo-mcp mcp --config ...` or pass `--repo <path>`")
		}
		cfg, err = cf.toConfig()
		if err != nil {
			return err
		}
	}

	if !isPackMode && !*direct && cfg.SocketPath != "" {
		raw, proxyErr := daemon.QueryOverUnix(ctx, cfg.SocketPath, daemon.CLIQueryRequest{
			Target:          *target,
			Query:           q,
			Ref:             *ref,
			Mode:            *mode,
			VectorMode:      *vectorMode,
			Operator:        *operator,
			QueryMode:       *queryMode,
			Fuzzy:           *fuzzy,
			TopK:            *topK,
			TopDir:          *topDir,
			Ext:             *ext,
			Lang:            *lang,
			Kind:            *kind,
			DefsOnly:        *defsOnly,
			Scope:           *scope,
			State:           *state,
			ExcludeBots:     *excludeBots,
			Slop:            *slop,
			Collection:      *collection,
			ResponseMode:    *responseMode,
			MaxPassageRunes: *maxPassageRunes,
			Explain:         *explain,
		})
		if proxyErr == nil {
			return printPrettyJSONTo(stdout, raw)
		}
		if !errors.Is(proxyErr, daemon.ErrDaemonUnavailable) {
			return proxyErr
		}
	}
	var st *store.Store
	if isPackMode && (len(resolvedPack.RemoteSegments) > 0 || len(resolvedPack.RemoteColumnAssets) > 0) {
		st, err = store.OpenReadOnlyWithRemoteAssets(cfg, resolvedPack.RemoteSegments, resolvedPack.RemoteColumnAssets)
		if err != nil {
			resolvedPack.CloseRangeReaders()
			return err
		}
	} else {
		st, err = store.Open(cfg, true)
		if err != nil {
			return err
		}
	}
	defer st.Close()

	eng := search.NewEngine(st)
	var res search.Response
	switch strings.ToLower(*target) {
	case "all", "unified":
		res, err = eng.SearchUnified(ctx, search.UnifiedOptions{
			Query:           q,
			Ref:             *ref,
			Mode:            *mode,
			VectorMode:      *vectorMode,
			Operator:        *operator,
			QueryMode:       *queryMode,
			Fuzzy:           *fuzzy,
			ExcludeBots:     *excludeBots,
			TopK:            *topK,
			ResponseMode:    *responseMode,
			MaxPassageRunes: *maxPassageRunes,
			Explain:         *explain,
		})
	case "code":
		res, err = eng.SearchCode(ctx, search.CodeOptions{
			Query:           q,
			Ref:             *ref,
			Mode:            *mode,
			VectorMode:      *vectorMode,
			Operator:        *operator,
			QueryMode:       *queryMode,
			Fuzzy:           *fuzzy,
			TopDir:          *topDir,
			Ext:             *ext,
			Lang:            *lang,
			TopK:            *topK,
			ResponseMode:    *responseMode,
			MaxPassageRunes: *maxPassageRunes,
			Explain:         *explain,
		})
	case "github", "gh":
		if strings.TrimSpace(*ref) != "" {
			return errors.New("--ref is not supported for --target github")
		}
		res, err = eng.SearchGitHub(ctx, search.GitHubOptions{
			Query:           q,
			Scope:           *scope,
			Mode:            *mode,
			VectorMode:      *vectorMode,
			Operator:        *operator,
			QueryMode:       *queryMode,
			Fuzzy:           *fuzzy,
			State:           *state,
			ExcludeBots:     *excludeBots,
			TopK:            *topK,
			ResponseMode:    *responseMode,
			MaxPassageRunes: *maxPassageRunes,
			Explain:         *explain,
		})
	case "phrase":
		if strings.TrimSpace(*responseMode) != "" {
			return errors.New("--response-mode is only supported for --target all, code, or github (not phrase)")
		}
		res, err = eng.PhraseSearch(ctx, search.PhraseOptions{
			Phrase:      q,
			Ref:         *ref,
			Slop:        *slop,
			Collection:  *collection,
			TopDir:      *topDir,
			Ext:         *ext,
			ExcludeBots: *excludeBots,
			State:       *state,
			TopK:        *topK,
			Explain:     *explain,
		})
	case "symbol", "symbols":
		if strings.TrimSpace(*responseMode) != "" {
			return errors.New("--response-mode is only supported for --target all, code, or github (not symbol)")
		}
		symRes, symErr := eng.SearchSymbols(ctx, search.SymbolOptions{
			Name:     q,
			Ref:      *ref,
			Kind:     *kind,
			Lang:     *lang,
			TopDir:   *topDir,
			DefsOnly: *defsOnly,
			TopK:     *topK,
		})
		if symErr != nil {
			return symErr
		}
		b, _ := jsoncodec.MarshalIndent(symRes, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return nil
	default:
		return fmt.Errorf("unsupported --target %q (want all, code, github, phrase, symbol)", *target)
	}
	if err != nil {
		return err
	}
	b, _ := jsoncodec.MarshalIndent(res, "", "  ")
	fmt.Fprintln(stdout, string(b))
	return nil
}

func runGraph(args []string) error {
	fs := flag.NewFlagSet("graph", flag.ExitOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	direct := fs.Bool("direct", false, "Bypass running daemon Unix socket and open TreeDB directly in read-only mode")
	symbol := fs.String("symbol", "", "Target symbol name or qualified name (or pass as first positional arg)")
	target := fs.String("target", "", "Destination symbol for --mode call_path")
	pathFilter := fs.String("path", "", "Optional relative file path filter")
	ref := fs.String("ref", "", "Optional git commit SHA, branch, or HEAD for commit-exact fail-closed traversal")
	mode := fs.String("mode", "summary", "Traversal mode: summary, callers, callees, blast_radius, impact, or call_path")
	depth := fs.Int("depth", 0, "Max hop depth (blast_radius: 1..3; call_path: 1..6)")
	includeBody := fs.Bool("include-body", false, "Attach target symbol source body")
	noTests := fs.Bool("no-tests", false, "Exclude test-file callers")
	topK := fs.Int("top-k", 25, "Maximum callers/callees/impact nodes")
	_ = fs.Parse(args)

	sym := strings.TrimSpace(*symbol)
	if sym == "" && fs.NArg() > 0 {
		sym = strings.TrimSpace(fs.Arg(0))
	}
	if sym == "" {
		return errors.New("symbol is required (pass --symbol <name> or positional arg)")
	}
	if cf.enableESWrite && !cf.enableESCompat {
		return fmt.Errorf("--enable-es-write requires --enable-es-compat")
	}
	if strings.TrimSpace(cf.configPath) != "" {
		return errors.New("graph does not accept --config; pass --repo <path>")
	}
	cfg, err := cf.toConfig()
	if err != nil {
		return err
	}
	incTests := !*noTests
	opts := search.CodeGraphOptions{
		Symbol:       sym,
		Target:       *target,
		Path:         *pathFilter,
		Ref:          *ref,
		Mode:         *mode,
		Depth:        *depth,
		IncludeBody:  *includeBody,
		IncludeTests: &incTests,
		TopK:         *topK,
	}
	ctx := context.Background()
	if !*direct && cfg.SocketPath != "" {
		raw, proxyErr := daemon.GraphOverUnix(ctx, cfg.SocketPath, opts)
		if proxyErr == nil {
			return printPrettyJSON(raw)
		}
		if !errors.Is(proxyErr, daemon.ErrDaemonUnavailable) {
			return proxyErr
		}
	}
	st, err := store.Open(cfg, true)
	if err != nil {
		return err
	}
	defer st.Close()

	eng := search.NewEngine(st)
	res, err := eng.CodeGraph(ctx, opts)
	if err != nil {
		return err
	}
	b, _ := jsoncodec.MarshalIndent(res, "", "  ")
	fmt.Println(string(b))
	return nil
}

func runStatus(args []string) error {
	ctx, cancel := signalContext()
	defer cancel()
	return runStatusWithWriters(ctx, args, os.Stdout, os.Stderr)
}

func runStatusWithWriters(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	var pf packFlags
	bindPackFlags(fs, &pf)
	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(pf.pack) != "" {
		explicit := collectExplicitFlags(fs)
		if err := validatePackFlagExclusion(explicit); err != nil {
			return err
		}
		embedCfg, err := buildExplicitPackEmbeddingConfig(cf, explicit)
		if err != nil {
			return err
		}
		resolved, err := resolvePackSource(ctx, pf, embedCfg)
		if err != nil {
			return err
		}
		defer resolved.Release()
		st, err := openResolvedPackStore(resolved, embedCfg)
		if err != nil {
			resolved.CloseRangeReaders()
			return err
		}
		defer st.Close()
		rep := daemon.BuildStatusReport(st, nil)
		b, _ := jsoncodec.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return nil
	}

	if cf.enableESWrite && !cf.enableESCompat {
		return fmt.Errorf("--enable-es-write requires --enable-es-compat")
	}
	if strings.TrimSpace(cf.configPath) != "" {
		reg, err := config.LoadRegistry(cf.configPath)
		if err != nil {
			return err
		}
		resolved, sockPath, httpAddr, err := config.ResolveRepoConfigs(reg, cf.configPath)
		if err != nil {
			return err
		}
		if strings.TrimSpace(cf.socketPath) != "" {
			sockPath = config.ExpandHomePath(cf.socketPath)
		}
		var rep daemon.MultiStatusReport
		if sockPath != "" {
			if liveRep, err := daemon.FetchMultiStatusOverUnix(ctx, sockPath); err == nil {
				rep = liveRep
			} else {
				rep = buildOfflineMultiStatus(resolved, sockPath, httpAddr)
			}
		} else {
			rep = buildOfflineMultiStatus(resolved, sockPath, httpAddr)
		}
		b, _ := jsoncodec.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(stdout, string(b))
		return nil
	}

	cfg, err := cf.toConfig()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg, true)
	if err != nil {
		return err
	}
	defer st.Close()

	rep := daemon.BuildStatusReport(st, nil)
	b, _ := jsoncodec.MarshalIndent(rep, "", "  ")
	fmt.Fprintln(stdout, string(b))
	return nil
}
