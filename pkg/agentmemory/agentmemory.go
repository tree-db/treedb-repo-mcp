// Package agentmemory exposes an embedded, single-binary, zero-container
// TreeDB Agentic Memory engine (hybrid BM25F + vector recall, bi-temporal
// as_of validity, native 1-2 hop entity-relation graph, session handoffs,
// token-budgeted context packing, deterministic consolidation, and an
// embeddable MCP HTTP/stdio handler).
package agentmemory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/mcpserver"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

// Re-exported types for zero-friction embedded usage.
type (
	EmbeddingConfig     = config.EmbeddingConfig
	MemoryView          = memory.MemoryView
	RetainInput         = memory.RetainInput
	RecallOptions       = memory.RecallOptions
	RecallResponse      = memory.RecallResponse
	InvalidateInput     = memory.InvalidateInput
	RelationInput       = memory.RelationInput
	EdgeView            = memory.EdgeView
	LinkInput           = memory.LinkInput
	GraphQueryOptions   = memory.GraphQueryOptions
	GraphResponse       = memory.GraphResponse
	HandoffInput        = memory.HandoffInput
	PackOptions         = memory.PackOptions
	PackResponse        = memory.PackResponse
	TurnCandidate       = memory.TurnCandidate
	ConsolidateOptions  = memory.ConsolidateOptions
	ConsolidateAction   = memory.ConsolidateAction
	PromotionCandidate  = memory.PromotionCandidate
	ConsolidateResponse = memory.ConsolidateResponse
)

// Options configures an embedded TreeDB Agentic Memory Engine.
type Options struct {
	// DataDir is the persistent directory holding the TreeDB database (required).
	DataDir string
	// RepoDir is an optional git repository path enabling automatic git code-drift warnings.
	RepoDir string
	// EmbedPreset optionally selects a named preset (e.g. "embeddinggemma-2", "jina-code-v2", "lexical").
	EmbedPreset string
	// Embedding configures an explicit embedding provider (overrides preset defaults when set).
	Embedding EmbeddingConfig
	// ReadOnly opens the underlying TreeDB database in read-only mode.
	ReadOnly bool
}

// Engine is a self-contained embedded TreeDB Agentic Memory instance.
type Engine struct {
	store *store.Store
	svc   *memory.Service
	mcp   *mcpserver.Server
}

// Open opens or creates an embedded TreeDB Agentic Memory engine at opts.DataDir.
func Open(opts Options) (*Engine, error) {
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		return nil, errors.New("agentmemory: DataDir is required")
	}
	emb := opts.Embedding
	if strings.TrimSpace(opts.EmbedPreset) != "" {
		if err := config.ApplyEmbedPreset(&emb, opts.EmbedPreset); err != nil {
			return nil, fmt.Errorf("agentmemory: %w", err)
		}
	}
	cfg := config.Config{
		DataDir:       dataDir,
		RepoDir:       strings.TrimSpace(opts.RepoDir),
		DisableGitHub: true,
		DisableWatch:  true,
		Embedding:     emb,
	}
	st, err := store.Open(cfg, opts.ReadOnly)
	if err != nil {
		return nil, fmt.Errorf("agentmemory: open store: %w", err)
	}
	svc := memory.NewService(st)
	return &Engine{
		store: st,
		svc:   svc,
		mcp:   mcpserver.NewMemoryOnly(st, svc),
	}, nil
}

// Close flushes and closes the underlying TreeDB store.
func (e *Engine) Close() error {
	if e == nil || e.store == nil {
		return nil
	}
	return e.store.Close()
}

// HasVectors reports whether hybrid/vector memory search is active on this engine.
func (e *Engine) HasVectors() bool {
	return e != nil && e.store != nil && e.store.HasMemoryVectors()
}

// MCPHandler returns a Streamable HTTP MCP http.Handler serving the 8 Agentic Memory tools.
func (e *Engine) MCPHandler() http.Handler {
	return e.mcp
}

// ServeStdio serves newline-delimited MCP JSON-RPC for the 8 Agentic Memory tools.
func (e *Engine) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	return e.mcp.ServeStdio(ctx, in, out)
}

func (e *Engine) Retain(ctx context.Context, in RetainInput) (MemoryView, error) {
	return e.svc.Retain(ctx, in)
}

func (e *Engine) Recall(ctx context.Context, opts RecallOptions) (RecallResponse, error) {
	return e.svc.Recall(ctx, opts)
}

func (e *Engine) Invalidate(ctx context.Context, in InvalidateInput) (MemoryView, error) {
	return e.svc.Invalidate(ctx, in)
}

func (e *Engine) UpdateVerification(ctx context.Context, id, status string) (MemoryView, error) {
	return e.svc.UpdateVerification(ctx, id, status)
}

func (e *Engine) Link(ctx context.Context, in LinkInput) (EdgeView, error) {
	return e.svc.Link(ctx, in)
}

func (e *Engine) QueryGraph(ctx context.Context, opts GraphQueryOptions) (GraphResponse, error) {
	return e.svc.QueryGraph(ctx, opts)
}

func (e *Engine) Handoff(ctx context.Context, in HandoffInput) (MemoryView, error) {
	return e.svc.Handoff(ctx, in)
}

func (e *Engine) Pack(ctx context.Context, opts PackOptions) (PackResponse, error) {
	return e.svc.Pack(ctx, opts)
}

func (e *Engine) Consolidate(ctx context.Context, opts ConsolidateOptions) (ConsolidateResponse, error) {
	return e.svc.Consolidate(ctx, opts)
}
