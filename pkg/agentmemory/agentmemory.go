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
	"sync"
	"sync/atomic"
	"time"

	backenddb "github.com/snissn/gomap/TreeDB/db"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/coord"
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

	// Agent coordination (activity, messaging, and optional heartbeat leases).
	SendMessageInput    = coord.SendMessageInput
	MessageRecord       = coord.MessageRecord
	InboxOptions        = coord.InboxOptions
	InboxResponse       = coord.InboxResponse
	AckInput            = coord.AckInput
	AckResult           = coord.AckResult
	AcquireLeaseInput   = coord.AcquireLeaseInput
	HeartbeatLeaseInput = coord.HeartbeatLeaseInput
	ReleaseLeaseInput   = coord.ReleaseLeaseInput
	OverrideLeaseInput  = coord.OverrideLeaseInput
	LeaseFilter         = coord.LeaseFilter
	LeaseRecord         = coord.LeaseRecord
	LeaseResult         = coord.LeaseResult
	CoordTurnInput      = coord.TurnInput
	CoordTurnRecord     = coord.TurnRecord
	SessionSummary      = coord.SessionSummary
)

const (
	// DefaultAutoCompactInterval is the default background check interval for
	// idle debt-gated storage compaction when an Engine is opened writable.
	DefaultAutoCompactInterval = 5 * time.Minute
	// DefaultAutoCompactIdleMin is the default quiet window since the last
	// mutation before background auto-compaction runs.
	DefaultAutoCompactIdleMin = 30 * time.Second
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
	// Compat selects an optional MCP tool compatibility mode ("", "treedb", or "server-memory").
	Compat string
	// AutoCompactInterval configures the background check interval for idle
	// debt-gated storage compaction when writable. 0 uses DefaultAutoCompactInterval
	// (5m); a negative value disables background auto-compaction.
	AutoCompactInterval time.Duration
	// AutoCompactIdleMin configures the quiet window since the last mutation
	// before auto-compaction runs. 0 uses DefaultAutoCompactIdleMin (30s);
	// a negative value disables the idle wait (useful for deterministic tests).
	AutoCompactIdleMin time.Duration
}

// Engine is a self-contained embedded TreeDB Agentic Memory + Coordination instance.
type Engine struct {
	store *store.Store
	svc   *memory.Service
	coord *coord.Service
	mcp   *mcpserver.Server

	lastWriteUnixNano atomic.Int64
	activeWrites      atomic.Int64
	autoCompactRuns   atomic.Int64

	closeOnce         sync.Once
	autoCompactCancel context.CancelFunc
	autoCompactWG     sync.WaitGroup
}

// Open opens or creates an embedded TreeDB Agentic Memory engine at opts.DataDir.
func Open(opts Options) (*Engine, error) {
	compat, err := mcpserver.NormalizeMemoryCompat(opts.Compat)
	if err != nil {
		return nil, fmt.Errorf("agentmemory: %w", err)
	}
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
	if !opts.ReadOnly {
		_, hasPersisted, err := backenddb.LoadPersistedDurabilityProfile(cfg.DBDir())
		if err != nil {
			return nil, fmt.Errorf("agentmemory: load persisted durability profile: %w", err)
		}
		if !hasPersisted {
			cfg.DurabilityProfile = config.DurabilityProfileCommandWALDurable
		} else {
			cfg.DurabilityProfile = config.DurabilityProfileAuto
		}
	}
	st, err := store.OpenForMemory(cfg, opts.ReadOnly, compat == mcpserver.MemoryCompatServerMemory)
	if err != nil {
		return nil, fmt.Errorf("agentmemory: open store: %w", err)
	}
	svc := memory.NewService(st)
	coordSvc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, opts.ReadOnly)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("agentmemory: open coord: %w", err)
	}
	mcpSrv := mcpserver.NewMemoryOnlyWithCoord(st, svc, coordSvc)
	if err := mcpSrv.SetMemoryCompat(compat); err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("agentmemory: %w", err)
	}
	eng := &Engine{
		store: st,
		svc:   svc,
		coord: coordSvc,
		mcp:   mcpSrv,
	}
	svc.SetMutationTracker(eng.beginWrite)
	coordSvc.SetMutationTracker(eng.beginWrite)
	mcpSrv.SetOnMutation(eng.touchWrite)
	mcpSrv.SetMutationTracker(eng.beginWrite)

	effectiveInterval := opts.AutoCompactInterval
	if effectiveInterval == 0 {
		effectiveInterval = DefaultAutoCompactInterval
	}
	effectiveIdleMin := opts.AutoCompactIdleMin
	if effectiveIdleMin == 0 {
		effectiveIdleMin = DefaultAutoCompactIdleMin
	} else if effectiveIdleMin < 0 {
		effectiveIdleMin = 0
	}
	if !opts.ReadOnly && effectiveInterval > 0 {
		if effectiveIdleMin > 0 {
			eng.touchWrite()
		}
		bgCtx, bgCancel := context.WithCancel(context.Background())
		eng.autoCompactCancel = bgCancel
		eng.autoCompactWG.Add(1)
		go eng.runAutoCompactLoop(bgCtx, effectiveInterval, effectiveIdleMin)
	}
	return eng, nil
}

func (e *Engine) touchWrite() {
	if e == nil {
		return
	}
	e.lastWriteUnixNano.Store(time.Now().UnixNano())
}

func (e *Engine) beginWrite() func() {
	if e == nil {
		return func() {}
	}
	e.activeWrites.Add(1)
	e.touchWrite()
	return func() {
		e.touchWrite()
		e.activeWrites.Add(-1)
	}
}

func (e *Engine) runAutoCompactLoop(ctx context.Context, interval, idleMin time.Duration) {
	defer e.autoCompactWG.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			if idleMin > 0 {
				if e.activeWrites.Load() > 0 {
					continue
				}
				if last := e.lastWriteUnixNano.Load(); last > 0 && time.Since(time.Unix(0, last)) < idleMin {
					continue
				}
			}
			stats, err := e.svc.MaintainIfNeeded(ctx)
			if err == nil && stats.Compacted {
				e.autoCompactRuns.Add(1)
			}
		}
	}
}

// AutoCompactRuns returns the number of background debt-gated storage
// compactions completed by this Engine instance.
func (e *Engine) AutoCompactRuns() int64 {
	if e == nil {
		return 0
	}
	return e.autoCompactRuns.Load()
}

// Close stops background auto-compaction, flushes, and closes the underlying TreeDB store.
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	var closeErr error
	e.closeOnce.Do(func() {
		if e.autoCompactCancel != nil {
			e.autoCompactCancel()
			e.autoCompactWG.Wait()
		}
		if e.store != nil {
			closeErr = e.store.Close()
		}
	})
	return closeErr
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
	defer e.beginWrite()()
	return e.svc.Retain(ctx, in)
}

func (e *Engine) Recall(ctx context.Context, opts RecallOptions) (RecallResponse, error) {
	return e.svc.Recall(ctx, opts)
}

func (e *Engine) Invalidate(ctx context.Context, in InvalidateInput) (MemoryView, error) {
	defer e.beginWrite()()
	return e.svc.Invalidate(ctx, in)
}

func (e *Engine) UpdateVerification(ctx context.Context, id, status string) (MemoryView, error) {
	defer e.beginWrite()()
	return e.svc.UpdateVerification(ctx, id, status)
}

func (e *Engine) Link(ctx context.Context, in LinkInput) (EdgeView, error) {
	defer e.beginWrite()()
	return e.svc.Link(ctx, in)
}

func (e *Engine) QueryGraph(ctx context.Context, opts GraphQueryOptions) (GraphResponse, error) {
	return e.svc.QueryGraph(ctx, opts)
}

func (e *Engine) Handoff(ctx context.Context, in HandoffInput) (MemoryView, error) {
	defer e.beginWrite()()
	return e.svc.Handoff(ctx, in)
}

func (e *Engine) Pack(ctx context.Context, opts PackOptions) (PackResponse, error) {
	return e.svc.Pack(ctx, opts)
}

func (e *Engine) Consolidate(ctx context.Context, opts ConsolidateOptions) (ConsolidateResponse, error) {
	if !opts.DryRun {
		defer e.beginWrite()()
	}
	return e.svc.Consolidate(ctx, opts)
}

// Service returns the underlying memory.Service (for dashboard or advanced wiring).
func (e *Engine) MemoryService() *memory.Service { return e.svc }

// CoordService returns the underlying coordination service (activity, messaging, leases).
func (e *Engine) CoordService() *coord.Service { return e.coord }

func (e *Engine) SendMessage(ctx context.Context, in SendMessageInput) (MessageRecord, error) {
	defer e.beginWrite()()
	return e.coord.SendMessage(ctx, in)
}

func (e *Engine) Inbox(ctx context.Context, opts InboxOptions) (InboxResponse, error) {
	return e.coord.Inbox(ctx, opts)
}

func (e *Engine) AckMessages(ctx context.Context, in AckInput) (AckResult, error) {
	defer e.beginWrite()()
	return e.coord.AckMessages(ctx, in)
}

func (e *Engine) AcquireLease(ctx context.Context, in AcquireLeaseInput) (LeaseResult, error) {
	defer e.beginWrite()()
	return e.coord.AcquireLease(ctx, in)
}

func (e *Engine) HeartbeatLease(ctx context.Context, in HeartbeatLeaseInput) (LeaseResult, error) {
	defer e.beginWrite()()
	return e.coord.HeartbeatLease(ctx, in)
}

func (e *Engine) ReleaseLease(ctx context.Context, in ReleaseLeaseInput) (LeaseResult, error) {
	defer e.beginWrite()()
	return e.coord.ReleaseLease(ctx, in)
}

func (e *Engine) OverrideLease(ctx context.Context, in OverrideLeaseInput) (LeaseResult, error) {
	defer e.beginWrite()()
	return e.coord.OverrideLease(ctx, in)
}

func (e *Engine) InspectLease(ctx context.Context, resource string) (*LeaseRecord, error) {
	return e.coord.InspectLease(ctx, resource)
}

func (e *Engine) ListLeases(ctx context.Context, filter LeaseFilter) []LeaseRecord {
	return e.coord.ListLeases(ctx, filter)
}

func (e *Engine) RecordTurn(ctx context.Context, in CoordTurnInput) (CoordTurnRecord, error) {
	defer e.beginWrite()()
	return e.coord.RecordTurn(ctx, in)
}
