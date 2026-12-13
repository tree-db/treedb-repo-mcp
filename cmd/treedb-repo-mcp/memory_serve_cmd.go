package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/dashboard"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/mcpserver"
	"github.com/tree-db/treedb-repo-mcp/internal/mem0api"
	"github.com/tree-db/treedb-repo-mcp/pkg/agentmemory"
)

func runMemoryServe(args []string) error {
	fs := flag.NewFlagSet("memory-serve", flag.ExitOnError)
	home, _ := os.UserHomeDir()
	defaultDir := filepath.Join(home, ".local", "share", "treedb-memory")
	dataDir := fs.String("data-dir", envString("TREEDB_MEMORY_DATA_DIR", defaultDir), "Persistent TreeDB memory directory")
	repoDir := fs.String("repo", "", "Optional git repository path for automatic code-drift warnings")
	httpAddr := fs.String("http", envString("TREEDB_MEMORY_HTTP", ""), "Optional Streamable HTTP bind address (e.g. 127.0.0.1:7338); omit for stdio MCP")
	readOnly := fs.Bool("read-only", false, "Open memory store in read-only mode")
	compatFlag := fs.String("compat", envString("TREEDB_MEMORY_COMPAT", ""), "MCP tool compatibility mode: \"\" / \"treedb\" (default) or \"server-memory\" (@modelcontextprotocol/server-memory drop-in)")
	autoCompactIntervalFlag := fs.String("auto-compact-interval", envString("TREEDB_MEMORY_AUTO_COMPACT_INTERVAL", "5m"), "Background idle debt-gated storage compaction interval (e.g. \"5m\"; \"0\", \"off\", or negative disables)")
	embedPreset := fs.String("embed-preset", os.Getenv("TREEDB_MCP_EMBED_PRESET"), "Optional named embedding preset (e.g. auto, embeddinggemma-2, jina-code-v2, lexical)")
	embedProvider := fs.String("embed-provider", os.Getenv("TREEDB_MCP_EMBED_PROVIDER"), "Optional embedding provider (openai_compat, managed_llama, or hashing)")
	embedManaged := fs.Bool("embed-managed", envBool("TREEDB_MCP_EMBED_MANAGED", false), "Auto-provision and manage a local llama-server child process (Metal GPU on Apple Silicon)")
	embedIdleTTL := fs.String("embed-idle-ttl", envString("TREEDB_MCP_EMBED_IDLE_TTL", "5m"), "Idle auto-sleep timeout for managed local llama-server")
	embedDims := fs.Int("embed-dims", envInt("TREEDB_MCP_EMBED_DIMS", 0), "Embedding vector dimensions")
	embedURL := fs.String("embed-url", os.Getenv("TREEDB_MCP_EMBED_URL"), "Base URL for openai_compat embedding endpoint")
	embedModel := fs.String("embed-model", os.Getenv("TREEDB_MCP_EMBED_MODEL"), "Embedding model name")
	embedAPIEnv := fs.String("embed-api-key-env", os.Getenv("TREEDB_MCP_EMBED_API_KEY_ENV"), "Env var name holding API key")
	embedQueryPrefix := fs.String("embed-query-prefix", os.Getenv("TREEDB_MCP_EMBED_QUERY_PREFIX"), "Optional query instruction prefix")
	enableMem0API := fs.Bool("enable-mem0-api", envBool("TREEDB_MEMORY_ENABLE_MEM0_API", false), "Enable opt-in mem0 unified vector + graph HTTP gateway under /api/v1/mem0/")
	_ = fs.Parse(args)

	compatMode, err := mcpserver.NormalizeMemoryCompat(*compatFlag)
	if err != nil {
		return err
	}
	autoCompactInterval, err := parseAutoCompactInterval(*autoCompactIntervalFlag)
	if err != nil {
		return err
	}

	preset := strings.TrimSpace(*embedPreset)
	if preset == "" && *embedManaged && strings.TrimSpace(*embedProvider) == "" {
		preset = config.DefaultEmbedPreset
	}
	emb := config.EmbeddingConfig{
		Preset:      preset,
		Provider:    strings.TrimSpace(*embedProvider),
		Managed:     *embedManaged,
		IdleTTL:     strings.TrimSpace(*embedIdleTTL),
		Dimensions:  *embedDims,
		BaseURL:     strings.TrimSpace(*embedURL),
		Model:       strings.TrimSpace(*embedModel),
		APIKeyEnv:   strings.TrimSpace(*embedAPIEnv),
		Normalize:   true,
		QueryPrefix: *embedQueryPrefix,
	}
	eng, err := agentmemory.Open(agentmemory.Options{
		DataDir:             config.ExpandHomePath(*dataDir),
		RepoDir:             strings.TrimSpace(*repoDir),
		EmbedPreset:         preset,
		Embedding:           emb,
		ReadOnly:            *readOnly,
		Compat:              compatMode,
		AutoCompactInterval: autoCompactInterval,
	})
	if err != nil {
		return err
	}
	defer eng.Close()

	ctx, cancel := signalContext()
	defer cancel()

	addr := strings.TrimSpace(*httpAddr)
	if addr == "" {
		return eng.ServeStdio(ctx, os.Stdin, os.Stdout)
	}

	mux := http.NewServeMux()
	mux.Handle("/mcp", eng.MCPHandler())
	dash := dashboard.NewStandalone(eng.MemoryService(), eng.CoordService())
	mux.Handle("/dashboard", dash)
	mux.Handle("/dashboard/", dash)
	mux.Handle("/favicon.svg", dash)
	mux.Handle("/api/", dash)
	if *enableMem0API {
		mem0Handler, err := mem0api.NewHandler(eng.MemoryService().Store())
		if err != nil {
			return fmt.Errorf("init mem0 api: %w", err)
		}
		mux.Handle("/api/v1/mem0/", mem0Handler)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/dashboard", http.StatusTemporaryRedirect)
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = jsoncodec.NewEncoder(w).Encode(map[string]any{
			"ok":          true,
			"mode":        "memory-serve",
			"compat":      compatMode,
			"version":     mcpserver.ServerVersion,
			"has_vectors": eng.HasVectors(),
			"mem0_api":    *enableMem0API,
		})
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "[memory-serve] listening on http://%s/mcp (compat=%s, dashboard: /dashboard, health: /health, vectors=%v, mem0_api=%v)\n", addr, compatMode, eng.HasVectors(), *enableMem0API)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func parseAutoCompactInterval(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	switch strings.ToLower(trimmed) {
	case "0", "off", "false", "disabled", "none":
		return -1, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid --auto-compact-interval %q: %w", raw, err)
	}
	if d <= 0 {
		return -1, nil
	}
	return d, nil
}
