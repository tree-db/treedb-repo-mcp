package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/extract"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const (
	ServerName = "treedb-repo-mcp"

	ProfileFull   = "full"
	ProfileCode   = "code"
	ProfileDocs   = "docs"
	ProfileReview = "review"

	maxIncludeImagePages = 3
	includeImageDPI      = 150
)

// NormalizeProfile validates and normalizes an MCP tool profile name.
// Accepts "", "full", "code" (or "code-only"), "docs" (or "doc"), and "review".
func NormalizeProfile(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ProfileFull:
		return ProfileFull, nil
	case ProfileCode, "code-only", "code_only":
		return ProfileCode, nil
	case ProfileDocs, "doc":
		return ProfileDocs, nil
	case ProfileReview:
		return ProfileReview, nil
	default:
		return "", fmt.Errorf("invalid MCP profile %q (want code, docs, review, or full)", raw)
	}
}

// ServerVersion is overridden at release build time via:
//
//	-ldflags "-X github.com/tree-db/treedb-repo-mcp/internal/mcpserver.ServerVersion=<tag>"
var ServerVersion = "0.17.0"

// SyncController is implemented by *daemon.Daemon to expose live sync and status to MCP.
type SyncController interface {
	Status() daemon.StatusReport
	TriggerSync(ctx context.Context, doRepo, doGitHub, doMaintain bool) (daemon.SyncResult, error)
}

// Server implements a JSON-RPC 2.0 Model Context Protocol (MCP) server over
// Streamable HTTP (/mcp) and newline-delimited stdio.
type Server struct {
	runtimeMu           sync.RWMutex
	store               *store.Store
	engine              *search.Engine
	mem                 *memory.Service
	coordMu             sync.Mutex
	coord               *coord.Service
	coordStore          *store.Store
	prGateMu            sync.Mutex
	prGate              *coord.PRGateWatcher
	traceStore          atomic.Pointer[traces.TraceStore]
	traceIdentDropped   atomic.Int64
	traceQueueDropped   atomic.Int64
	ctrl                SyncController
	multiMode           bool
	memoryOnly          bool
	memoryCompat        string
	compatMu            sync.Mutex
	codeOnly            bool
	profile             string
	targets             []RepoTarget
	byLower             map[string]int
	repoEntries         atomic.Pointer[[]repoCanonicalEntry]
	multiCtrl           MultiSyncController
	dynCtrl             DynamicMultiController
	sessionMu           sync.RWMutex
	sessionAgents       map[string]requestAgentMeta
	sessionBindSeq      uint64
	ghRefreshMu         sync.Mutex
	ghRefreshInflight   map[string]*ghRefreshCall
	ghRefreshLastOK     map[string]time.Time
	onMutation          atomic.Pointer[func()]
	mutationTracker     atomic.Pointer[func() func()]
	slowMCPThreshold    time.Duration
	slowMCPThresholdSet bool
	slowLogf            func(string, ...any)
}

const defaultSlowMCPThreshold = 1000 * time.Millisecond

var (
	slowMCPThresholdOnce sync.Once
	slowMCPThresholdEnv  time.Duration
)

func defaultSlowMCPThresholdFromEnv() time.Duration {
	slowMCPThresholdOnce.Do(func() {
		raw := strings.TrimSpace(os.Getenv("TREEDB_SLOW_MCP_MS"))
		if raw == "" {
			slowMCPThresholdEnv = defaultSlowMCPThreshold
			return
		}
		ms, err := strconv.Atoi(raw)
		if err != nil {
			slowMCPThresholdEnv = defaultSlowMCPThreshold
			return
		}
		if ms <= 0 {
			slowMCPThresholdEnv = 0
			return
		}
		slowMCPThresholdEnv = time.Duration(ms) * time.Millisecond
	})
	return slowMCPThresholdEnv
}

func (s *Server) effectiveSlowMCPThreshold() time.Duration {
	if s == nil {
		return 0
	}
	if s.slowMCPThresholdSet {
		return s.slowMCPThreshold
	}
	return defaultSlowMCPThresholdFromEnv()
}

func (s *Server) maybeLogSlowMCP(name string, args jsoncodec.RawMessage, res toolCallResult, elapsed time.Duration) {
	thresh := s.effectiveSlowMCPThreshold()
	if thresh <= 0 || elapsed < thresh {
		return
	}
	if name == "sync_now" {
		return
	}
	if name == "agent_message" {
		if act, err := jsonparser.GetString(args, "action"); err == nil && strings.EqualFold(strings.TrimSpace(act), "wait") {
			return
		}
	}
	repo := ""
	if v, err := jsonparser.GetString(args, "repo"); err == nil {
		repo = strings.TrimSpace(v)
	}
	if repo == "" {
		if v, err := jsonparser.GetString(args, "target_repo"); err == nil {
			repo = strings.TrimSpace(v)
		}
	}
	if repo == "" {
		if v, err := jsonparser.GetString(args, "github_repo"); err == nil {
			repo = strings.TrimSpace(v)
		}
	}
	if repo != "" {
		repo = s.canonicalRepoName(repo)
	}
	if repo == "" {
		repo = "-"
	}
	logf := s.slowLogf
	if logf == nil {
		logf = log.Printf
	}
	logf("[slow-mcp] tool=%s repo=%s elapsed_ms=%.1f err=%v",
		name, repo, float64(elapsed.Microseconds())/1000.0, res.IsError)
}

// SetOnMutation registers an optional callback invoked when a mutating MCP
// tool modifies the underlying store (e.g. memory_retain, memory_link,
// memory_invalidate, memory_consolidate, or server-memory compat writes).
func (s *Server) SetOnMutation(fn func()) {
	if s == nil {
		return
	}
	if fn == nil {
		s.onMutation.Store(nil)
		return
	}
	s.onMutation.Store(&fn)
}

// SetMutationTracker registers an optional begin/end tracker invoked around
// mutating MCP tool operations so background maintenance can observe both
// in-flight writes and post-write quiet windows.
func (s *Server) SetMutationTracker(begin func() func()) {
	if s == nil {
		return
	}
	if begin == nil {
		s.mutationTracker.Store(nil)
		return
	}
	s.mutationTracker.Store(&begin)
}

func (s *Server) notifyMutation() {
	if s == nil {
		return
	}
	if fn := s.onMutation.Load(); fn != nil && *fn != nil {
		(*fn)()
	}
}

func (s *Server) beginMutation() func() {
	if s == nil {
		return func() {}
	}
	if tracker := s.mutationTracker.Load(); tracker != nil && *tracker != nil {
		if done := (*tracker)(); done != nil {
			return done
		}
		return func() {}
	}
	s.notifyMutation()
	return s.notifyMutation
}

// SetCodeOnly toggles compact code-only tool exposure (6 core code tools in single-repo mode).
func (s *Server) SetCodeOnly(v bool) {
	if s != nil {
		s.codeOnly = v
		if v {
			s.profile = ProfileCode
		} else if s.profile == ProfileCode {
			s.profile = ProfileFull
		}
	}
}

// SetProfile configures the server's default MCP tool profile ("full", "code", or "docs").
func (s *Server) SetProfile(profile string) error {
	norm, err := NormalizeProfile(profile)
	if err != nil {
		return err
	}
	if s != nil {
		s.profile = norm
		s.codeOnly = norm == ProfileCode
	}
	return nil
}

func isCodeOnlyTool(name string, multiMode bool) bool {
	switch name {
	case "find_symbol", "code_graph", "search_code", "phrase_search", "get_file_context", "status":
		return true
	case "list_repos", "register_repo":
		return multiMode
	default:
		return false
	}
}

func isDocsProfileTool(name string, multiMode bool) bool {
	switch name {
	case "search", "phrase_search", "get_file_context", "doc_graph", "list_repos", "status":
		return true
	case "register_repo":
		return multiMode
	default:
		return false
	}
}

func isReviewProfileTool(name string, multiMode bool) bool {
	switch name {
	case "review_context", "find_symbol", "code_graph", "search_code", "phrase_search",
		"get_file_context", "batch_query", "memory_pack", "search_github", "get_github_thread":
		return true
	case "list_repos":
		return multiMode
	default:
		return false
	}
}

type reqMetaContextKey struct{}
type codeOnlyContextKey struct{}
type profileContextKey struct{}

func withCodeOnly(ctx context.Context, v bool) context.Context {
	if !v {
		return ctx
	}
	return withProfile(ctx, ProfileCode)
}

func withProfile(ctx context.Context, profile string) context.Context {
	norm, err := NormalizeProfile(profile)
	if err != nil || norm == ProfileFull {
		return ctx
	}
	return context.WithValue(ctx, profileContextKey{}, norm)
}

func (s *Server) activeProfile(ctx context.Context) string {
	if s != nil {
		if s.profile != "" && s.profile != ProfileFull {
			return s.profile
		}
		if s.codeOnly {
			return ProfileCode
		}
	}
	if ctx != nil {
		if p, ok := ctx.Value(profileContextKey{}).(string); ok && p != "" {
			return p
		}
		if v, ok := ctx.Value(codeOnlyContextKey{}).(bool); ok && v {
			return ProfileCode
		}
	}
	return ProfileFull
}

func (s *Server) isCodeOnly(ctx context.Context) bool {
	return s.activeProfile(ctx) == ProfileCode
}

type fileContextPathArg struct {
	Path         string `json:"path"`
	ChunkOrdinal *int   `json:"chunk_ordinal,omitempty"`
	StartLine    int    `json:"start_line,omitempty"`
	EndLine      int    `json:"end_line,omitempty"`
	Full         bool   `json:"full,omitempty"`
}

type requestAgentMeta struct {
	AgentID            string
	SessionID          string
	TransportSessionID string
	Host               string
	ClientName         string
	ClientVersion      string
	Harness            string
	UserAgent          string
	Model              string
	TraceID            string
	ParentSpanID       string
	BindSeq            uint64
}

// ToolDescriptions returns a map of MCP tool name -> concise description for
// dashboard call-inspector display without duplicating descriptions per event.
func ToolDescriptions() map[string]string {
	defs := toolDefinitions(true, false, ProfileFull, false)
	out := make(map[string]string, len(defs))
	for _, d := range defs {
		out[d.Name] = d.Description
	}
	return out
}

func newMCPSessionID() string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	return "mcp_" + hex.EncodeToString(rnd[:])
}

func agentMetaFromContext(ctx context.Context) requestAgentMeta {
	if v, ok := ctx.Value(reqMetaContextKey{}).(requestAgentMeta); ok {
		return v
	}
	return requestAgentMeta{}
}

// New creates an MCP Server backed by st. If ctrl is nil (e.g. --readonly stdio),
// status still works and sync_now reports that the server is read-only.
// When ctrl exposes Engine()/Memory() (e.g. daemon.Daemon), New reuses them
// so single-repo /mcp shares the daemon's CSR graph cache, memory service, and
// reopen lifecycle with /cli/* endpoints.
func New(st *store.Store, ctrl SyncController) *Server {
	var eng *search.Engine
	if ep, ok := ctrl.(interface{ Engine() *search.Engine }); ok {
		eng = ep.Engine()
	}
	if eng == nil {
		eng = search.NewEngine(st)
	}
	var memSvc *memory.Service
	if mp, ok := ctrl.(interface{ Memory() *memory.Service }); ok {
		memSvc = mp.Memory()
	}
	if memSvc == nil {
		memSvc = memory.NewService(st)
	}
	srv := &Server{
		store:  st,
		engine: eng,
		mem:    memSvc,
		ctrl:   ctrl,
	}
	srv.refreshRepoEntriesLocked()
	return srv
}

func (s *Server) activeStore() *store.Store {
	if s == nil {
		return nil
	}
	if sp, ok := s.ctrl.(interface{ Store() *store.Store }); ok {
		return sp.Store()
	}
	return s.store
}

func (s *Server) activeEngine() *search.Engine {
	if s == nil {
		return nil
	}
	if ep, ok := s.ctrl.(interface{ Engine() *search.Engine }); ok {
		return ep.Engine()
	}
	return s.engine
}

func (s *Server) activeMemory() *memory.Service {
	if s == nil {
		return nil
	}
	if mp, ok := s.ctrl.(interface{ Memory() *memory.Service }); ok {
		return mp.Memory()
	}
	return s.mem
}

func (s *Server) activeCoord() (*coord.Service, error) {
	if s == nil {
		return nil, errors.New("mcpserver: server is nil")
	}
	if s.dynCtrl != nil && s.dynCtrl.ControlStore() != nil {
		if c := s.dynCtrl.ControlStore().Coord(); c != nil {
			return c, nil
		}
	}
	s.coordMu.Lock()
	defer s.coordMu.Unlock()
	st := s.activeStore()
	if s.coord != nil && (st == nil || s.coordStore == st) {
		return s.coord, nil
	}
	if st == nil || st.Manager() == nil {
		return nil, errors.New("coordination store unavailable")
	}
	svc, err := coord.OpenOnManager(st.Manager(), st.SyncDurable, st.ReadOnly())
	if err != nil {
		return nil, err
	}
	svc.SetRepoCanonicalizer(s.canonicalRepoName)
	svc.SetRepoAliasesResolver(s.repoAliasesFor)
	s.coord = svc
	s.coordStore = st
	return s.coord, nil
}

// Engine returns the active search.Engine backing this single-repo MCP Server.
func (s *Server) Engine() *search.Engine {
	if s == nil {
		return nil
	}
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return s.activeEngine()
}

// Store returns the active store.Store backing this single-repo MCP Server.
func (s *Server) Store() *store.Store {
	if s == nil {
		return nil
	}
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return s.activeStore()
}

// SwapStore atomically replaces the single-repo server's active store, search
// engine, and memory service after draining all in-flight tool executions under
// runtimeMu, clears cached coord handles, and closes the previous store.
func (s *Server) SwapStore(newStore *store.Store) error {
	if s == nil {
		return errors.New("mcpserver: server is nil")
	}
	if newStore == nil {
		return errors.New("mcpserver: new store is nil")
	}
	if s.multiMode {
		return errors.New("mcpserver: SwapStore is only supported in single-repo mode")
	}

	newEngine := search.NewEngine(newStore)
	newMem := memory.NewService(newStore)

	s.runtimeMu.Lock()
	oldStore := s.store
	s.store = newStore
	s.engine = newEngine
	s.mem = newMem
	s.refreshRepoEntriesLocked()

	s.coordMu.Lock()
	oldCoord := s.coord
	s.coord = nil
	s.coordStore = nil
	s.coordMu.Unlock()
	s.runtimeMu.Unlock()

	if oldCoord != nil {
		oldCoord.Close()
	}
	if oldStore != nil && oldStore != newStore {
		return oldStore.Close()
	}
	return nil
}

type rpcRequest struct {
	JSONRPC string               `json:"jsonrpc"`
	ID      jsoncodec.RawMessage `json:"id,omitempty"`
	Method  string               `json:"method"`
	Params  jsoncodec.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string               `json:"jsonrpc"`
	ID      jsoncodec.RawMessage `json:"id,omitempty"`
	Result  any                  `json:"result,omitempty"`
	Error   *rpcError            `json:"error,omitempty"`
}

type toolAnnotations struct {
	ReadOnlyHint    *bool `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool `json:"openWorldHint,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

type toolDefinition struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *toolAnnotations `json:"annotations,omitempty"`
}

type toolCallParams struct {
	Name      string               `json:"name"`
	Arguments jsoncodec.RawMessage `json:"arguments,omitempty"`
}

type toolContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type pendingDeliveryCommitKey struct{}

type pendingDeliveryCommitter struct {
	mu      sync.Mutex
	handles []*coord.DeliveryBatchHandle
}

func (p *pendingDeliveryCommitter) Add(h *coord.DeliveryBatchHandle) {
	if p == nil || h == nil {
		return
	}
	p.mu.Lock()
	p.handles = append(p.handles, h)
	p.mu.Unlock()
}

func (p *pendingDeliveryCommitter) Commit() {
	if p == nil {
		return
	}
	p.mu.Lock()
	hs := p.handles
	p.handles = nil
	p.mu.Unlock()
	for _, h := range hs {
		h.Commit()
	}
}

func (p *pendingDeliveryCommitter) Rollback() {
	if p == nil {
		return
	}
	p.mu.Lock()
	hs := p.handles
	p.handles = nil
	p.mu.Unlock()
	for _, h := range hs {
		h.Rollback()
	}
}

func withPendingDeliveryCommitter(ctx context.Context) (context.Context, *pendingDeliveryCommitter) {
	if existing, ok := ctx.Value(pendingDeliveryCommitKey{}).(*pendingDeliveryCommitter); ok && existing != nil {
		return ctx, existing
	}
	p := &pendingDeliveryCommitter{}
	return context.WithValue(ctx, pendingDeliveryCommitKey{}, p), p
}

// HandleMessage processes one JSON-RPC 2.0 request. Returns (nil, nil) for
// notifications (requests with no "id" field) that require no response.
func (s *Server) HandleMessage(ctx context.Context, raw []byte) ([]byte, error) {
	var localCommitter *pendingDeliveryCommitter
	if existing, _ := ctx.Value(pendingDeliveryCommitKey{}).(*pendingDeliveryCommitter); existing == nil {
		ctx, localCommitter = withPendingDeliveryCommitter(ctx)
		defer localCommitter.Rollback()
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var req rpcRequest
	if err := decodeRPCRequest(trimmed, &req); err != nil {
		resp := rpcResponse{
			JSONRPC: "2.0",
			ID:      jsoncodec.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
		}
		return jsoncodec.Marshal(resp)
	}
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		id := req.ID
		if len(bytes.TrimSpace(id)) == 0 {
			id = jsoncodec.RawMessage("null")
		}
		resp := rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32600, Message: `invalid request: jsonrpc must be "2.0" and method is required`},
		}
		return jsoncodec.Marshal(resp)
	}

	var result any
	var rErr *rpcError

	switch req.Method {
	case "initialize":
		proto := "2025-03-26"
		var initParams initializeParams
		if len(req.Params) > 0 && decodeInitializeParams(req.Params, &initParams) == nil {
			switch initParams.ProtocolVersion {
			case "2025-06-18", "2025-03-26", "2024-11-05":
				proto = initParams.ProtocolVersion
			}
			if mcpSess := mcpSessionIDFromContext(ctx); mcpSess != "" {
				meta := agentMetaFromContext(ctx)
				if initParams.ClientInfo != nil {
					if v := strings.TrimSpace(initParams.ClientInfo.Name); v != "" {
						meta.ClientName = v
					}
					if v := strings.TrimSpace(initParams.ClientInfo.Version); v != "" {
						meta.ClientVersion = v
					}
					if v := strings.TrimSpace(initParams.ClientInfo.Model); v != "" && meta.Model == "" {
						meta.Model = v
					}
				}
				if initParams.Meta != nil && meta.Model == "" {
					if m, ok := initParams.Meta["model"].(string); ok && strings.TrimSpace(m) != "" {
						meta.Model = strings.TrimSpace(m)
					}
				}
				if meta.Harness == "" || isGenericHarness(meta.Harness) {
					if inferred := inferHarness(meta.ClientName, meta.UserAgent, meta.AgentID); inferred != "" {
						meta.Harness = inferred
					}
				}
				meta.TransportSessionID = mcpSess
				s.bindSessionAgent(mcpSess, meta)
			}
		}
		result = map[string]any{
			"protocolVersion": proto,
			"capabilities": map[string]any{
				"tools": map[string]any{
					"listChanged": false,
				},
			},
			"serverInfo": map[string]any{
				"name":    ServerName,
				"version": ServerVersion,
			},
			"instructions": s.serverInstructionsFor(ctx),
		}
	case "notifications/initialized", "notifications/cancelled":
		if isNotification {
			return nil, nil
		}
		result = map[string]any{}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		if s.isServerMemoryCompat() {
			result = map[string]any{"tools": serverMemoryCompatToolDefinitions()}
		} else {
			s.runtimeMu.RLock()
			hasEmb := s.hasAnyEmbedder()
			s.runtimeMu.RUnlock()
			result = map[string]any{"tools": toolDefinitions(hasEmb, s.memoryOnly, s.activeProfile(ctx), s.multiMode)}
		}
	case "tools/call":
		var params toolCallParams
		if err := decodeToolCallParams(req.Params, &params); err != nil {
			rErr = &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}
		} else {
			result = s.dispatchTool(ctx, params.Name, params.Arguments)
		}
	default:
		if isNotification {
			return nil, nil
		}
		rErr = &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}

	if isNotification {
		return nil, nil
	}
	resp := rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  result,
		Error:   rErr,
	}
	out, err := jsoncodec.Marshal(resp)
	if err != nil {
		return nil, err
	}
	if localCommitter != nil && ctx.Err() == nil {
		localCommitter.Commit()
	}
	return out, nil
}

func (s *Server) serverInstructions() string {
	return s.serverInstructionsFor(context.Background())
}

func (s *Server) serverInstructionsFor(ctx context.Context) string {
	if s.isServerMemoryCompat() {
		return "TreeDB Knowledge Graph MCP server (@modelcontextprotocol/server-memory compatible, backed by persistent TreeDB agent_memories and memory_edges). " +
			"Use create_entities, create_relations, add_observations, delete_entities, delete_observations, delete_relations, read_graph, search_nodes, and open_nodes to manage persistent entities, observations, and directed relations."
	}
	if s.memoryOnly {
		return "TreeDB standalone Agentic Memory & Coordination server (zero external services). " +
			"Call memory_pack at the start of a task to load the active branch handoff, top hybrid Knowledge Base memories, and 1-hop graph context inside a strict token budget. " +
			"Call memory_retain (with linked_paths, linked_symbols, entities, and relations) ONLY for evergreen Knowledge Base entries (architecture, invariants, design decisions, gotchas, runbooks, preferences) — NEVER store chronological sprint/PR completion reports or Handoff notes via memory_retain (use register_turn for Activity Log milestones and memory_handoff for transient branch state). " +
			"Scope active bug/incident working handoffs (memory_handoff -> memory_pack) to the current branch or namespace=\"incident:<id>\" when compacting context or handing off to a subagent (never leak transient fault state across unrelated incidents). " +
			"Use memory_link and memory_graph for entity relationships, memory_consolidate for duplicate cleanup, and memory_invalidate to retire outdated facts. " +
			"Coordinate across parallel agents with agent_activity, register_turn (call ONCE at task/run start with status=\"working\", lane=\"<concise ownership lane>\", and current_work=\"<concise 1-line status>\", optionally at major milestones, and ONCE when the autonomous run finishes or hands back to the user with status=\"done\"|\"idle\"|\"blocked\"|\"failed\", work_summary=\"<completed outcome>\", and next_steps=[\"<recommended follow-up>\", ...] — do NOT call on every micro-step or CI/timer poll; stay working while waiting on CI/builds/subagents), agent_message (send/inbox/ack/wait direct or broadcast '*'), optional cooperative heartbeat leases via agent_lease (acquire/heartbeat/release/override with monotonic fence_token and audited overrides), and compute_lease(action=\"acquire\", auto_pick=true, workload=\"go-test-race\"|\"go-build\"|\"bench\", wait_if_busy=true) before heavy builds, -race tests, or benchmarks so load spreads across host185/host111/host171/laptop (if queued, arm watch_messages.py --once --no-replay and call compute_lease(action=\"accept\", lease_id=...) within 60s of the offer message; otherwise active agents move to the back of the queue and inactive agents lose their spot)."
	}
	if s.activeProfile(ctx) == ProfileCode {
		return "TreeDB code-only MCP. Execute in <=3 parallel MCP waves (issue multiple batched MCP calls per turn; avoid shell grep/find/cat): " +
			"Wave 1 (parallel): search_code(path_prefix=..., path_glob=...) to list directory/glob files + phrase_search(phrases=[...], exclude_tests=true) + find_symbol(names=[...], defs_only=true, include_body=true). " +
			"Wave 2 (parallel): code_graph(symbols=[...], mode=\"call_tree\", include_tests=false) + find_symbol(paths=[...]) for AST outlines. " +
			"Wave 3: ONE batched get_file_context(paths=[{\"path\":...,\"start_line\":...,\"end_line\":...}]) for key spans, then answer immediately."
	}
	if s.activeProfile(ctx) == ProfileDocs {
		return "TreeDB docs MCP. Start with list_repos (or register_repo(path=..., source_kind=\"corpus\", index_pdfs=true) to mount a local PDF folder). " +
			"Use search(query=..., author=..., page_min=..., page_max=..., response_mode=\"passage\") or phrase_search for exact quotes. " +
			"Inspect PDFs via get_file_context(path=..., outline=true) for O(1) TOC + page map, then get_file_context(path=..., start_page=..., end_page=..., include_image=true) (<=3 pages for rendered PNG inspection), and trace citations via doc_graph(mode=\"summary\"|\"citations\"|\"cited_by\"|\"path\")."
	}
	if s.activeProfile(ctx) == ProfileReview {
		return "TreeDB code-review MCP. Start with review_context(base_ref, ref, view=\"outline\") at full SHAs. Check hunks and symbol flags, then fetch relevant callers, tests or memories. " +
			"Verify key callers with get_file_context(paths=[...], ref=..., max_bytes=16384) or memory_pack(changed_paths=[...], ref=...). Verify [STALE CODE] memories against ref before commenting; emit zero findings on clean PRs."
	}
	return "Use treedb-repo-mcp FIRST before local recursive grep/rg scans or GitHub API pagination whenever researching or navigating any registered or GitHub repository. " +
		"Start by calling list_repos; if a needed repository is not mounted, call register_repo(github_repo=\"owner/repo\", pinned=false, wait_lexical_sec=15) so lexical and AST symbol search are ready in seconds. " +
		"Follow the 3-Step token-efficient workflow (prefer batch_query to run heterogeneous read-only queries in parallel in one round-trip, or homogeneous batch fields phrases=[...], names=[...], queries=[...]): " +
		"(1 — Discover & Graph) call batch_query(repo=..., queries=[...]) or parallel find_symbol(name=...|names=[...], defs_only=true, include_body=true), phrase_search(phrase=...|phrases=[...], response_mode=\"locations\", top_k=20) / search_code(query=...|queries=[...], response_mode=\"locations\", top_k=12) for unique-file ranked discovery (or omit query with path_prefix/path_glob to list files), and code_graph(symbols=[...], mode=\"call_tree\", path_prefix=...) to trace both upstream callers and downstream 2-hop callees with resolved Receiver.Method targets in one call. " +
		"(2 — Batch File Outlines & Targeted Reads) call find_symbol(paths=[...]) to get complete AST symbol outlines across candidate files without reading whole files, then batch only key line spans into ONE get_file_context(paths=[{\"path\":...,\"start_line\":...,\"end_line\":...}, ...]) call. " +
		"(3 — Verify & Stop) conclude as soon as target files/symbols/chains are verified. Use search_github(exclude_bots=true) + get_github_thread for issues/PRs. Pass ref=\"HEAD\" (or a commit SHA) for commit-exact verification. " +
		"When NOT to use a remote MCP server: for uncommitted local working-tree edits, untracked files, or exact lines of a single local file you already have open for editing, read the local file directly (remote mirrors only index pushed git commits; a local stdio daemon with fsnotify tracks live dirty-tree edits). " +
		"For Agentic Knowledge Base vs. Activity Log: call memory_pack at task start, use memory_retain ONLY for evergreen Knowledge Base facts (architecture, invariants, decisions, gotchas, runbooks, preferences with linked_paths/linked_symbols — NEVER chronological PR/sprint completion logs or Handoff notes), use memory_handoff for transient branch/incident continuation state, and use register_turn for Activity Log task checkpoints and milestones. " +
		"For Multi-Agent Coordination & Presence: call register_turn(status=\"working\", lane=\"<concise ownership lane>\", current_work=\"<concise 1-line status>\", ...) ONCE when starting an autonomous task/run (and optionally at major milestones) so /dashboard shows you as Active Now with your ownership lane, and call register_turn(status=\"done\"|\"idle\"|\"blocked\"|\"failed\", work_summary=\"<concise completed outcomes>\", next_steps=[\"<recommended follow-up>\", ...], ...) ONCE when the autonomous run finishes or hands control back to the user. Do NOT call register_turn on every model wakeup, micro-step, or CI/timer poll (stay working while waiting on CI/builds/tests/subagents; harness hooks and normal MCP tool calls keep presence warm at zero extra tokens). Use agent_activity to inspect active/inactive peers, leases, and inbox, agent_message (send/inbox/ack/wait) for direct or '*' broadcast push messages, optional agent_lease (acquire/heartbeat/release/override) to claim PRs/issues/paths with TTL heartbeats, path-overlap checks, monotonic fence_token, and audited overrides, and compute_lease(action=\"acquire\", auto_pick=true, workload=\"go-test-race\"|\"go-build\"|\"bench\", wait_if_busy=true) before heavy Go builds, -race tests, or benchmarks (releasing on completion) so work balances across host185/host111/host171/laptop without swapping; if busy, pass wait_if_busy=true, arm watch_messages.py --once --no-replay, and call compute_lease(action=\"accept\", lease_id=...) within 60s of receiving the offer message (otherwise active agents move to the back of the queue and inactive agents lose their spot)."
}

func (s *Server) dispatchTool(ctx context.Context, name string, args jsoncodec.RawMessage) toolCallResult {
	if len(bytes.TrimSpace(args)) == 0 {
		args = jsoncodec.RawMessage("{}")
	}
	start := time.Now()
	if name == "agent_activity" && !s.isCodeOnly(ctx) {
		// Pre-bind session identity & dynamically rebind any live GET /mcp SSE
		// stream strictly outside runtimeMu and sessionMu so ListActiveAgents
		// sees push_connected=true on the very first agent_activity call.
		_, _, _, _, _ = s.resolveCallerAgent(ctx, args)
	}
	var res toolCallResult
	if name == "sync_now" || name == "list_github_open" || name == "batch_query" {
		// sync_now and list_github_open (with max_age_sec refresh) may call
		// TriggerSync -> Server.SwapStore (which acquires runtimeMu.Lock),
		// and batch_query manages runtimeMu.RLock per sub-query.
		res = s.dispatchToolInner(ctx, name, args)
	} else {
		s.runtimeMu.RLock()
		res = s.dispatchToolInner(ctx, name, args)
		s.runtimeMu.RUnlock()
	}
	elapsed := time.Since(start)
	s.maybeLogSlowMCP(name, args, res, elapsed)
	s.recordToolTelemetry(ctx, name, args, res, start, elapsed)
	s.attachPiggybackMessages(ctx, name, args, &res)
	return res
}

func (s *Server) recordToolTelemetry(ctx context.Context, name string, args jsoncodec.RawMessage, res toolCallResult, start time.Time, dur time.Duration) {
	reqMeta := agentMetaFromContext(ctx)
	var cs *telemetry.ControlStore
	if s.dynCtrl != nil {
		cs = s.dynCtrl.ControlStore()
	}
	ts := s.activeTraceStore()
	if cs == nil && (ts == nil || reqMeta.TraceID == "") {
		return
	}
	meta := reqMeta
	mcpSess := mcpSessionIDFromContext(ctx)
	var bound requestAgentMeta
	if mcpSess != "" {
		bound = s.lookupSessionAgent(mcpSess)
		if meta.AgentID == "" {
			meta.AgentID = bound.AgentID
		}
		if meta.SessionID == "" {
			meta.SessionID = bound.SessionID
		}
		if meta.TransportSessionID == "" {
			meta.TransportSessionID = bound.TransportSessionID
		}
		if meta.Host == "" {
			meta.Host = bound.Host
		}
		if meta.ClientName == "" {
			meta.ClientName = bound.ClientName
		}
		if meta.ClientVersion == "" {
			meta.ClientVersion = bound.ClientVersion
		}
		if meta.Harness == "" || (isGenericHarness(meta.Harness) && bound.Harness != "" && !isGenericHarness(bound.Harness)) {
			meta.Harness = bound.Harness
		}
		if meta.UserAgent == "" {
			meta.UserAgent = bound.UserAgent
		}
		if meta.Model == "" {
			meta.Model = bound.Model
		}
	}
	var peek telemetryArgPeek
	_ = decodeTelemetryArgPeek(args, &peek)
	agentID := meta.AgentID
	if agentID == "" {
		agentID = peek.AgentID
	}
	if agentID == "" {
		agentID = peek.FromAgentID
	}
	if agentID == "" {
		agentID = peek.SourceAgentID
	}
	if agentID == "" {
		agentID = peek.AddedBy
	}
	sessionID := s.resolveEffectiveSessionID(ctx, peek.SessionID)
	transportSess := meta.TransportSessionID
	if transportSess == "" {
		transportSess = mcpSess
	}
	host := meta.Host
	if host == "" {
		host = peek.Host
	}
	model := meta.Model
	if model == "" {
		model = strings.TrimSpace(peek.Model)
	}
	harness := resolveHarnessFromMeta(reqMeta, bound, agentID)
	repo := strings.TrimSpace(peek.Repo)
	if repo == "" {
		repo = strings.TrimSpace(peek.TargetRepo)
	}
	if repo == "" {
		repo = strings.TrimSpace(peek.GitHubRepo)
	}
	repo = s.canonicalRepoName(repo)
	var canonRepos []string
	if len(peek.Repos) > 0 {
		seen := make(map[string]struct{}, len(peek.Repos))
		canonRepos = make([]string, 0, len(peek.Repos))
		for _, r := range peek.Repos {
			cr := s.canonicalRepoName(r)
			if cr == "" {
				continue
			}
			low := strings.ToLower(cr)
			if _, dup := seen[low]; dup {
				continue
			}
			seen[low] = struct{}{}
			canonRepos = append(canonRepos, cr)
		}
	}
	queryPreview := strings.TrimSpace(peek.Query)
	if queryPreview == "" {
		queryPreview = strings.TrimSpace(peek.Phrase)
	}
	if queryPreview == "" {
		queryPreview = strings.TrimSpace(peek.Name)
	}

	hits := 0
	truncated := false
	fallbackNote := ""
	actualMode := peek.Mode
	errMsg := ""
	respText := ""
	respBytes := 0
	if len(res.Content) > 0 {
		respText = res.Content[0].Text
		respBytes = len(respText)
	}
	if res.IsError && respText != "" {
		errMsg = respText
	} else if !res.IsError && respText != "" {
		var outPeek telemetryOutPeek
		if decodeTelemetryOutPeek([]byte(respText), &outPeek) == nil {
			hits = outPeek.HitCount
			if outPeek.Mode != "" {
				actualMode = outPeek.Mode
			}
			truncated = outPeek.Truncated
			for _, n := range outPeek.Notes {
				if strings.Contains(n, "backfill") || strings.Contains(n, "fallback") || strings.Contains(n, "postfiltered") {
					fallbackNote = n
					break
				}
			}
		}
	}

	isSearchTool := false
	switch name {
	case "search", "search_code", "search_github", "list_github_open", "phrase_search", "find_symbol", "memory_recall", "query_facts":
		isSearchTool = true
	}

	reqBytes := len(args)
	if cs != nil {
		_ = cs.RecordEvent(telemetry.EventInput{
			Tool:               name,
			Repo:               repo,
			Repos:              canonRepos,
			AgentID:            agentID,
			SessionID:          sessionID,
			TransportSessionID: transportSess,
			Host:               host,
			ClientName:         meta.ClientName,
			ClientVersion:      meta.ClientVersion,
			Harness:            harness,
			UserAgent:          meta.UserAgent,
			Model:              model,
			Mode:               actualMode,
			QueryPreview:       queryPreview,
			ArgsSanitized:      telemetry.SanitizeJSONPayload(args, 768),
			ResponsePreview:    telemetry.SanitizeTextPreview(respText, 512),
			RequestBytes:       reqBytes,
			ResponseBytes:      respBytes,
			EstReqTokens:       telemetry.EstimateTokens(reqBytes),
			EstRespTokens:      telemetry.EstimateTokens(respBytes),
			LatencyMs:          dur.Milliseconds(),
			Hits:               hits,
			ZeroHits:           isSearchTool && !res.IsError && hits == 0,
			Truncated:          truncated,
			FallbackNote:       fallbackNote,
			IsError:            res.IsError,
			ErrorType:          telemetry.ClassifyErrorType(errMsg),
			ErrorMsg:           errMsg,
		})
	}
	if reqMeta.TraceID != "" && ts != nil {
		startNs := start.UTC().UnixNano()
		if startNs <= 0 {
			startNs = time.Now().UTC().UnixNano() - dur.Nanoseconds()
		}
		status := "ok"
		errType := ""
		if res.IsError {
			status = "error"
			errType = telemetry.ClassifyErrorType(errMsg)
		}
		var spanIDBytes [8]byte
		_, _ = rand.Read(spanIDBytes[:])
		spanID := hex.EncodeToString(spanIDBytes[:])
		// Enqueue non-blockingly onto traces-db's bounded background ingest
		// queue so slow traces-db maintenance, pruning, or checkpoints can
		// never stall live MCP tool calls. Preserve exact identifiers (never
		// truncate IDs that are matched verbatim by trace queries); drop the
		// span if total identifier bytes exceed the admission bound, and clone
		// all admitted strings off oversized backing allocations.
		const maxMCPSpanIdentBytes = 4096
		if len(sessionID)+len(agentID)+len(host)+len(repo)+len(model)+len(name) > maxMCPSpanIdentBytes {
			if n := s.traceIdentDropped.Add(1); n == 1 || n%100 == 0 {
				if s.slowLogf != nil {
					s.slowLogf("[traces] dropped MCP span due to oversized identifiers (total=%d tool=%q)", n, name)
				}
			}
			return
		}
		_, dropped, enqErr := ts.EnqueueAsync([]traces.SpanRecord{{
			TraceID:        strings.Clone(reqMeta.TraceID),
			SpanID:         spanID,
			ParentSpanID:   strings.Clone(reqMeta.ParentSpanID),
			SessionID:      strings.Clone(sessionID),
			AgentID:        strings.Clone(agentID),
			Client:         "treedb-mcp",
			Host:           strings.Clone(host),
			Repo:           strings.Clone(repo),
			OpName:         "execute_tool",
			Model:          strings.Clone(model),
			ToolName:       strings.Clone(name),
			Status:         status,
			ErrorType:      errType,
			StartNs:        startNs,
			DurationMs:     dur.Milliseconds(),
			ToolArgsJSON:   boundUTF8BytesClone(telemetry.SanitizeJSONPayload(args, 4096), 4096),
			ToolResultText: boundUTF8BytesClone(telemetry.SanitizeTextPreview(respText, 4096), 4096),
			ErrorMessage:   boundedSpanErrorPreview(errMsg, 4096),
		}})
		if dropped > 0 || enqErr != nil {
			total := s.traceQueueDropped.Add(int64(max(dropped, 1)))
			if total == 1 || total%100 == 0 {
				if s.slowLogf != nil {
					s.slowLogf("[traces] dropped MCP span(s) on enqueue (total=%d dropped=%d err=%v tool=%q)", total, dropped, enqErr, name)
				}
			}
		}
	}
}

func boundUTF8BytesClone(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return strings.Clone(s)
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.Clone(s[:cut])
}

func boundedSpanErrorPreview(raw string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	return boundUTF8BytesClone(telemetry.SanitizeTextPreview(raw, maxBytes), maxBytes)
}

func isValidNonZeroHexID(s string, wantLen int) bool {
	if len(s) != wantLen {
		return false
	}
	allZero := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return false
		}
		if c != '0' {
			allZero = false
		}
	}
	return !allZero
}

func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func parseTraceparentHeader(raw string) (traceID, parentSpanID string, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "", "", false
	}
	parts := strings.Split(s, "-")
	if len(parts) < 4 {
		return "", "", false
	}
	ver, tid, pid, flags := parts[0], parts[1], parts[2], parts[3]
	if len(ver) != 2 || !isLowerHex(ver) || ver == "ff" {
		return "", "", false
	}
	if ver == "00" && len(parts) != 4 {
		return "", "", false
	}
	if !isValidNonZeroHexID(tid, 32) || !isValidNonZeroHexID(pid, 16) {
		return "", "", false
	}
	if len(flags) != 2 || !isLowerHex(flags) {
		return "", "", false
	}
	return tid, pid, true
}

func parseIncomingTraceCorrelation(rawTraceID, rawTraceparent string) (traceID, parentSpanID string) {
	explicit := strings.ToLower(strings.TrimSpace(rawTraceID))
	tpTrace, tpParent, tpOK := parseTraceparentHeader(rawTraceparent)
	if isValidNonZeroHexID(explicit, 32) {
		traceID = explicit
		if tpOK && tpTrace == explicit {
			parentSpanID = tpParent
		}
		return traceID, parentSpanID
	}
	if tpOK {
		return tpTrace, tpParent
	}
	return "", ""
}

func (s *Server) dispatchToolInner(ctx context.Context, name string, args jsoncodec.RawMessage) toolCallResult {
	if s.isServerMemoryCompat() {
		return s.dispatchServerMemoryCompatTool(ctx, name, args)
	}
	if s.memoryOnly {
		if !isMemoryOnlyTool(name) {
			return errToolResult(fmt.Sprintf("tool %q is unavailable in memory-serve mode", name))
		}
	} else {
		switch s.activeProfile(ctx) {
		case ProfileCode:
			if !isCodeOnlyTool(name, s.multiMode) {
				return errToolResult(fmt.Sprintf("tool %q is unavailable in code-only mode", name))
			}
		case ProfileDocs:
			if !isDocsProfileTool(name, s.multiMode) {
				return errToolResult(fmt.Sprintf("tool %q is unavailable in docs profile", name))
			}
		case ProfileReview:
			if !isReviewProfileTool(name, s.multiMode) {
				return errToolResult(fmt.Sprintf("tool %q is unavailable in review profile", name))
			}
		}
	}
	switch name {
	case "list_repos":
		rep := s.buildMultiStatusReport()
		return jsonToolResult(map[string]any{
			"multi_repo":     rep.MultiRepo,
			"default_repo":   rep.DefaultRepo,
			"repo_count":     rep.RepoCount,
			"overall_health": rep.OverallHealth,
			"backfill_queue": rep.BackfillQueue,
			"repos":          rep.Summaries,
		})

	case "register_repo":
		if s.dynCtrl == nil {
			return errToolResult("register_repo is only available on a live multi-repo daemon")
		}
		var req daemon.RegisterRepoRequest
		if err := daemon.DecodeRegisterRepoRequest(args, &req); err != nil {
			return errToolResult("invalid arguments for register_repo: " + err.Error())
		}
		if strings.TrimSpace(req.PDFOCRCmd) != "" || strings.EqualFold(strings.TrimSpace(req.PDFOCR), "cmd") {
			return errToolResult("pdf_ocr_cmd / pdf_ocr=cmd must be configured locally via CLI flags or repos.toml, not via remote MCP register_repo")
		}
		if req.AddedBy == "" {
			req.AddedBy = agentMetaFromContext(ctx).AgentID
		}
		res, err := s.dynCtrl.RegisterRepo(ctx, req)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "remove_repo":
		if s.dynCtrl == nil {
			return errToolResult("remove_repo is only available on a live multi-repo daemon")
		}
		var params removeRepoParams
		if err := decodeRemoveRepoParams(args, &params); err != nil {
			return errToolResult("invalid arguments for remove_repo: " + err.Error())
		}
		if strings.TrimSpace(params.Repo) == "" {
			return errToolResult("repo is required")
		}
		if err := s.dynCtrl.RemoveRepo(ctx, params.Repo, params.Force, params.DeleteData); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{
			"removed":     params.Repo,
			"delete_data": params.DeleteData,
			"ok":          true,
		})

	case "register_turn":
		var input telemetry.TurnInput
		if err := telemetry.DecodeTurnInput(args, &input); err != nil {
			return errToolResult("invalid arguments for register_turn: " + err.Error())
		}
		defer s.beginMutation()()
		meta := agentMetaFromContext(ctx)
		if input.AgentID == "" {
			input.AgentID = meta.AgentID
		}
		input.SessionID = s.resolveEffectiveSessionID(ctx, input.SessionID)
		if input.Host == "" {
			input.Host = meta.Host
		}
		input.Repo = s.canonicalRepoNameLocked(input.Repo)
		if s.dynCtrl != nil && s.dynCtrl.ControlStore() != nil {
			rec, err := s.dynCtrl.ControlStore().RecordTurn(ctx, input)
			if err != nil {
				return errToolResult(err.Error())
			}
			var res toolCallResult
			if rec.Status == "working" && strings.TrimSpace(rec.Summary) != "" && strings.TrimSpace(rec.Repo) != "" {
				if overlaps := s.detectSemanticOverlaps(ctx, semanticOverlapRequest{
					Repo:           rec.Repo,
					AgentID:        rec.AgentID,
					SessionID:      rec.SessionID,
					ExcludeTaskRef: rec.TaskRef,
					QueryText:      buildSemanticOverlapQueryText(rec.Summary, rec.TaskRef, ""),
				}); len(overlaps) > 0 {
					res = jsonToolResultWithSemanticOverlaps(telemetryTurnWithOverlaps{
						TurnRecord:       rec,
						SemanticOverlaps: overlaps,
					}, overlaps)
				}
			}
			if len(res.Content) == 0 {
				res = jsonToolResult(rec)
			}
			if rec.Status == "working" && !strings.EqualFold(strings.TrimSpace(input.Status), "offline") {
				if coordSvc, cErr := s.activeCoord(); cErr == nil && coordSvc != nil {
					appendWatcherOfflineNudgeForClientIfNeeded(&res, coordSvc, s.resolveRequestHarness(ctx, rec.AgentID), rec.AgentID, rec.SessionID, "")
				}
			}
			return res
		}
		coordSvc, err := s.activeCoord()
		if err != nil {
			return errToolResult(err.Error())
		}
		rec, err := coordSvc.RecordTurn(ctx, coord.TurnInput{
			AgentID:      input.AgentID,
			SessionID:    input.SessionID,
			Host:         input.Host,
			Repo:         input.Repo,
			TaskRef:      input.TaskRef,
			Branch:       input.Branch,
			HeadSHA:      input.HeadSHA,
			Status:       input.Status,
			Summary:      input.Summary,
			Lane:         input.Lane,
			CurrentWork:  input.CurrentWork,
			WorkSummary:  input.WorkSummary,
			NextSteps:    input.NextSteps,
			NextStepsSet: input.NextStepsSet,
			ToolsUsed:    input.ToolsUsed,
			FilesTouched: input.FilesTouched,
			NextAction:   input.NextAction,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		var res toolCallResult
		if rec.Status == "working" && strings.TrimSpace(rec.Summary) != "" && strings.TrimSpace(rec.Repo) != "" {
			if overlaps := s.detectSemanticOverlaps(ctx, semanticOverlapRequest{
				Repo:           rec.Repo,
				AgentID:        rec.AgentID,
				SessionID:      rec.SessionID,
				ExcludeTaskRef: rec.TaskRef,
				QueryText:      buildSemanticOverlapQueryText(rec.Summary, rec.TaskRef, ""),
			}); len(overlaps) > 0 {
				res = jsonToolResultWithSemanticOverlaps(coordTurnWithOverlaps{
					TurnRecord:       rec,
					SemanticOverlaps: overlaps,
				}, overlaps)
			}
		}
		if len(res.Content) == 0 {
			res = jsonToolResult(rec)
		}
		if rec.Status == "working" && !strings.EqualFold(strings.TrimSpace(input.Status), "offline") {
			appendWatcherOfflineNudgeForClientIfNeeded(&res, coordSvc, s.resolveRequestHarness(ctx, rec.AgentID), rec.AgentID, rec.SessionID, "")
		}
		return res

	case "agent_activity":
		var params agentActivityParams
		if len(bytes.TrimSpace(args)) > 0 {
			if err := decodeAgentActivityParams(args, &params); err != nil {
				return errToolResult("invalid arguments for agent_activity: " + err.Error())
			}
		}
		meta := agentMetaFromContext(ctx)
		mcpSess := mcpSessionIDFromContext(ctx)
		callerAgent := strings.TrimSpace(params.AgentID)
		if callerAgent == "" {
			callerAgent = meta.AgentID
		}
		if callerAgent == "" && mcpSess != "" {
			callerAgent = strings.TrimSpace(s.lookupSessionAgent(mcpSess).AgentID)
		}
		callerSession := s.resolveEffectiveSessionID(ctx, params.SessionID)
		params.Repo = s.canonicalRepoNameLocked(params.Repo)
		includeSubagentChildren := strings.ToLower(strings.TrimSpace(params.IncludeSubagentChildren))
		if includeSubagentChildren == "" {
			includeSubagentChildren = "active_only"
		}
		switch includeSubagentChildren {
		case "active_only", "all", "none":
		default:
			return errToolResult(fmt.Sprintf("invalid include_subagent_children %q (want active_only, all, or none)", params.IncludeSubagentChildren))
		}
		limit := activityLimit(params.Limit)
		includeStale := true
		if params.IncludeStale != nil {
			includeStale = *params.IncludeStale
		}
		coordSvc, err := s.activeCoord()
		if err != nil {
			return errToolResult(err.Error())
		}
		host := strings.TrimSpace(params.Host)
		if host == "" {
			host = meta.Host
		}
		if host == "" && mcpSess != "" {
			host = strings.TrimSpace(s.lookupSessionAgent(mcpSess).Host)
		}
		if params.Heartbeat && callerAgent != "" {
			if _, pErr := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
				AgentID:         callerAgent,
				SessionID:       callerSession,
				Host:            host,
				Client:          params.Client,
				Repo:            params.Repo,
				Branch:          params.Branch,
				TaskRef:         params.TaskRef,
				Status:          params.Status,
				Summary:         params.Summary,
				ParentSessionID: params.ParentSessionID,
				ParentAgentID:   params.ParentAgentID,
				SubagentRole:    params.SubagentRole,
				LastTool:        "agent_activity",
			}); pErr != nil {
				return errToolResult(pErr.Error())
			}
		}
		leaseStatus := "open"
		if !includeStale {
			leaseStatus = "active"
		}
		leases := coordSvc.ListLeases(ctx, coord.LeaseFilter{
			Repo:   params.Repo,
			Status: leaseStatus,
			Limit:  100,
		})
		activeLeases := make([]coord.LeaseRecord, 0)
		staleLeases := make([]coord.LeaseRecord, 0)
		for _, l := range leases {
			if l.State == "active" {
				activeLeases = append(activeLeases, l)
			} else if l.State == "stale" {
				staleLeases = append(staleLeases, l)
			}
		}
		now := time.Now().UTC()
		var sinceUnix int64
		if params.SinceMinutes > 0 {
			sinceUnix = now.Add(-time.Duration(params.SinceMinutes) * time.Minute).Unix()
		}
		resp := map[string]any{
			"generated_at":  now.Format(time.RFC3339),
			"active_leases": activeLeases,
			"stale_leases":  staleLeases,
		}
		var extSessions []coord.ExternalSessionHint
		var trim func([]coord.AgentSummary) error
		if s.dynCtrl != nil && s.dynCtrl.ControlStore() != nil {
			cs := s.dynCtrl.ControlStore()
			_, _, sessions, _, _ := cs.DashboardSnapshot(now, 80, 0)
			filteredSessions := make([]telemetry.AgentSessionSummary, 0)
			repoLow := strings.ToLower(strings.TrimSpace(params.Repo))
			statusLow := strings.ToLower(strings.TrimSpace(params.Status))
			for _, ss := range sessions {
				if sinceUnix > 0 && ss.LastSeenAt < sinceUnix {
					continue
				}
				ss.Repo = s.canonicalRepoNameLocked(ss.Repo)
				if repoLow != "" && strings.ToLower(ss.Repo) != repoLow {
					continue
				}
				if statusLow != "" && strings.ToLower(ss.Status) != statusLow {
					continue
				}
				filteredSessions = append(filteredSessions, ss)
				extSessions = append(extSessions, coord.ExternalSessionHint{
					AgentID:      ss.AgentID,
					SessionID:    ss.SessionID,
					Host:         ss.Host,
					Repo:         ss.Repo,
					TaskRef:      ss.TaskRef,
					Status:       ss.Status,
					Summary:      ss.Summary,
					LastSeenAt:   ss.LastSeenAt,
					LastSeenISO:  ss.LastSeenISO,
					TurnCount:    ss.TurnCount,
					MCPCallCount: ss.MCPCallCount,
				})
			}
			turns, _ := cs.ListTurns(telemetry.TurnFilter{
				Repo:      params.Repo,
				Status:    params.Status,
				SinceUnix: sinceUnix,
				Limit:     limit,
			})
			if turns == nil {
				turns = []telemetry.TurnRecord{}
			}
			trim = func(agents []coord.AgentSummary) error {
				return trimAgentActivity(resp, agents, filteredSessions, turns, limit)
			}
		} else {
			sessions, turns := coordSvc.ListTurnsAndSessions(params.Repo, "", params.Status, params.SinceMinutes, limit)
			for _, ss := range sessions {
				extSessions = append(extSessions, coord.ExternalSessionHint{
					AgentID:     ss.AgentID,
					SessionID:   ss.SessionID,
					Host:        ss.Host,
					Repo:        ss.Repo,
					Branch:      ss.Branch,
					TaskRef:     ss.TaskRef,
					Status:      ss.Status,
					Summary:     ss.Summary,
					LastSeenAt:  ss.LastSeenAt,
					LastSeenISO: ss.LastSeenISO,
					TurnCount:   ss.TurnCount,
				})
			}
			trim = func(agents []coord.AgentSummary) error {
				return trimAgentActivity(resp, agents, sessions, turns, limit)
			}
		}
		activeAgents, agentSummary := coordSvc.ListActiveAgents(ctx, coord.ActiveAgentsOptions{
			Repo:                    params.Repo,
			State:                   params.State,
			SinceUnix:               sinceUnix,
			Unlimited:               true,
			ExternalSessions:        extSessions,
			IncludeSubagentChildren: includeSubagentChildren,
		})
		resp["agent_summary"] = agentSummary
		if callerAgent != "" {
			if inbox, err := coordSvc.Inbox(ctx, coord.InboxOptions{
				AgentID:   callerAgent,
				SessionID: callerSession,
				Repo:      params.Repo,
				Limit:     20,
			}); err == nil {
				resp["unread_count"] = inbox.UnreadCount
				resp["unread_messages"] = compactMessages(inbox.Messages)
			}
		} else {
			resp["recent_messages"] = compactMessages(coordSvc.ListMessages(ctx, coord.MessageListOptions{
				Repo:                 params.Repo,
				ExcludeSessionPinned: true,
				Limit:                15,
			}))
		}
		if err := trim(activeAgents); err != nil {
			return errToolResult("encode agent_activity: " + err.Error())
		}
		return jsonToolResult(resp)

	case "agent_message":
		var params agentMessageParams
		if err := decodeAgentMessageParams(args, &params); err != nil {
			return errToolResult("invalid arguments for agent_message: " + err.Error())
		}
		meta := agentMetaFromContext(ctx)
		params.Repo = s.canonicalRepoNameLocked(params.Repo)
		sid := s.resolveEffectiveSessionID(ctx, params.SessionID)
		coordSvc, err := s.activeCoord()
		if err != nil {
			return errToolResult(err.Error())
		}
		action := strings.ToLower(strings.TrimSpace(params.Action))
		if action == "" {
			if strings.TrimSpace(params.Body) != "" {
				action = "send"
			} else if strings.TrimSpace(params.MessageID) != "" || len(params.MessageIDs) > 0 {
				action = "ack"
			} else {
				action = "inbox"
			}
		}
		switch action {
		case "send":
			defer s.beginMutation()()
			from := strings.TrimSpace(params.FromAgentID)
			if from == "" {
				from = strings.TrimSpace(params.AgentID)
			}
			if from == "" {
				from = meta.AgentID
			}
			rec, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
				FromAgentID:   from,
				FromSessionID: sid,
				ToAgentID:     params.ToAgentID,
				Subject:       params.Subject,
				Body:          params.Body,
				Repo:          params.Repo,
				TaskRef:       params.TaskRef,
				ThreadID:      params.ThreadID,
				Priority:      params.Priority,
				TTLSec:        params.TTLSec,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(rec)
		case "inbox":
			aid := strings.TrimSpace(params.AgentID)
			if aid == "" {
				aid = strings.TrimSpace(params.ToAgentID)
			}
			if aid == "" {
				aid = meta.AgentID
			}
			res, err := coordSvc.Inbox(ctx, coord.InboxOptions{
				AgentID:        aid,
				SessionID:      sid,
				Repo:           params.Repo,
				TaskRef:        params.TaskRef,
				ThreadID:       params.ThreadID,
				Priority:       params.Priority,
				UnreadOnly:     params.UnreadOnly,
				IncludeExpired: params.IncludeExpired,
				Limit:          params.Limit,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			res.Messages = compactMessages(res.Messages)
			return jsonToolResult(res)
		case "ack":
			defer s.beginMutation()()
			aid := strings.TrimSpace(params.AgentID)
			if aid == "" {
				aid = meta.AgentID
			}
			res, err := coordSvc.AckMessages(ctx, coord.AckInput{
				AgentID:    aid,
				SessionID:  sid,
				MessageID:  params.MessageID,
				MessageIDs: params.MessageIDs,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		case "wait":
			aid := strings.TrimSpace(params.AgentID)
			if aid == "" {
				aid = strings.TrimSpace(params.ToAgentID)
			}
			if aid == "" {
				aid = meta.AgentID
			}
			timeoutSec := params.TimeoutSec
			if timeoutSec <= 0 {
				timeoutSec = 20
			}
			if timeoutSec > 30 {
				timeoutSec = 30
			}
			res, claimHandle, err := coordSvc.WaitForMessagesWithClaim(ctx, coord.WaitMessagesOptions{
				AgentID:       aid,
				Repo:          params.Repo,
				ThreadID:      params.ThreadID,
				Priority:      params.Priority,
				AfterID:       params.AfterID,
				Timeout:       time.Duration(timeoutSec) * time.Second,
				Transport:     "mcp-wait",
				SessionID:     sid,
				Host:          meta.Host,
				MarkDelivered: true,
				Limit:         params.Limit,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			transferred := false
			if claimHandle != nil {
				defer func() {
					if !transferred {
						claimHandle.Rollback()
					}
				}()
			}
			if ctx.Err() != nil {
				return errToolResult(ctx.Err().Error())
			}
			res.Messages = compactMessages(res.Messages)
			toolRes := jsonToolResult(res)
			if toolRes.IsError {
				return toolRes
			}
			if claimHandle != nil {
				if committer, ok := ctx.Value(pendingDeliveryCommitKey{}).(*pendingDeliveryCommitter); ok && committer != nil {
					committer.Add(claimHandle)
					transferred = true
				} else {
					claimHandle.Commit()
					transferred = true
				}
			}
			return toolRes
		default:
			return errToolResult(fmt.Sprintf("unknown agent_message action %q (want send, inbox, ack, or wait)", params.Action))
		}

	case "agent_lease":
		var params agentLeaseParams
		if err := decodeAgentLeaseParams(args, &params); err != nil {
			return errToolResult("invalid arguments for agent_lease: " + err.Error())
		}
		meta := agentMetaFromContext(ctx)
		params.Repo = s.canonicalRepoNameLocked(params.Repo)
		aid := strings.TrimSpace(params.AgentID)
		if aid == "" {
			aid = meta.AgentID
		}
		sid := s.resolveEffectiveSessionID(ctx, params.SessionID)
		host := strings.TrimSpace(params.Host)
		if host == "" {
			host = meta.Host
		}
		coordSvc, err := s.activeCoord()
		if err != nil {
			return errToolResult(err.Error())
		}
		action := strings.ToLower(strings.TrimSpace(params.Action))
		if action == "" {
			action = "list"
		}
		switch action {
		case "acquire":
			defer s.beginMutation()()
			res, err := coordSvc.AcquireLease(ctx, coord.AcquireLeaseInput{
				Resource:   params.Resource,
				Repo:       params.Repo,
				AgentID:    aid,
				SessionID:  sid,
				Host:       host,
				Branch:     params.Branch,
				TaskRef:    params.TaskRef,
				Summary:    params.Summary,
				OwnedPaths: params.OwnedPaths,
				TTLSec:     params.TTLSec,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			effRepo := strings.TrimSpace(params.Repo)
			effSummary := params.Summary
			effTaskRef := params.TaskRef
			effResource := params.Resource
			if res.Lease != nil {
				if effRepo == "" {
					effRepo = strings.TrimSpace(res.Lease.Repo)
				}
				effSummary = res.Lease.Summary
				effTaskRef = res.Lease.TaskRef
				if res.Lease.Resource != "" {
					effResource = res.Lease.Resource
				}
			}
			if res.OK && res.Acquired && strings.TrimSpace(effSummary) != "" && effRepo != "" {
				if overlaps := s.detectSemanticOverlaps(ctx, semanticOverlapRequest{
					Repo:            effRepo,
					AgentID:         aid,
					SessionID:       sid,
					ExcludeResource: effResource,
					ExcludeTaskRef:  effTaskRef,
					QueryText:       buildSemanticOverlapQueryText(effSummary, effTaskRef, effResource),
				}); len(overlaps) > 0 {
					return jsonToolResultWithSemanticOverlaps(leaseResultWithOverlaps{
						LeaseResult:      res,
						SemanticOverlaps: overlaps,
					}, overlaps)
				}
			}
			return jsonToolResult(res)
		case "heartbeat", "renew":
			defer s.beginMutation()()
			if aid == "" && strings.TrimSpace(params.LeaseID) != "" {
				if rec, iErr := coordSvc.InspectLeaseByID(ctx, params.LeaseID); iErr == nil && rec != nil {
					aid = rec.HolderAgentID
				}
			}
			res, err := coordSvc.HeartbeatLease(ctx, coord.HeartbeatLeaseInput{
				Resource:   params.Resource,
				AgentID:    aid,
				LeaseID:    params.LeaseID,
				SessionID:  sid,
				Branch:     params.Branch,
				TaskRef:    params.TaskRef,
				Summary:    params.Summary,
				OwnedPaths: params.OwnedPaths,
				TTLSec:     params.TTLSec,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		case "release":
			defer s.beginMutation()()
			if aid == "" && strings.TrimSpace(params.LeaseID) != "" {
				if rec, iErr := coordSvc.InspectLeaseByID(ctx, params.LeaseID); iErr == nil && rec != nil {
					aid = rec.HolderAgentID
				}
			}
			res, err := coordSvc.ReleaseLease(ctx, coord.ReleaseLeaseInput{
				Resource:  params.Resource,
				AgentID:   aid,
				SessionID: sid,
				LeaseID:   params.LeaseID,
				Reason:    params.Reason,
				HeadSHA:   params.HeadSHA,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		case "override":
			defer s.beginMutation()()
			res, err := coordSvc.OverrideLease(ctx, coord.OverrideLeaseInput{
				Resource:    params.Resource,
				Repo:        params.Repo,
				AgentID:     aid,
				SessionID:   sid,
				Host:        host,
				Branch:      params.Branch,
				TaskRef:     params.TaskRef,
				Summary:     params.Summary,
				OwnedPaths:  params.OwnedPaths,
				TTLSec:      params.TTLSec,
				Reason:      params.Reason,
				Force:       params.Force,
				ReleaseOnly: params.ReleaseOnly,

				ExpectedLeaseID:    params.ExpectedLeaseID,
				ExpectedFenceToken: params.ExpectedFenceToken,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		case "inspect":
			if strings.TrimSpace(params.Resource) == "" && strings.TrimSpace(params.LeaseID) != "" {
				rec, err := coordSvc.InspectLeaseByID(ctx, params.LeaseID)
				if err != nil {
					return errToolResult(err.Error())
				}
				resolvedResource := ""
				if rec != nil {
					resolvedResource = rec.Resource
				}
				return jsonToolResult(map[string]any{
					"resource": resolvedResource,
					"lease_id": params.LeaseID,
					"lease":    rec,
				})
			}
			rec, err := coordSvc.InspectLease(ctx, params.Resource)
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(map[string]any{"resource": params.Resource, "lease": rec})
		case "list":
			statusLower := strings.ToLower(strings.TrimSpace(params.Status))
			hideStale := (statusLower == "" || statusLower == "open") && !params.IncludeStale
			items, staleCount := coordSvc.ListLeasesWithStaleCount(ctx, coord.LeaseFilter{
				Repo:         params.Repo,
				AgentID:      strings.TrimSpace(params.AgentID),
				Status:       params.Status,
				Limit:        params.Limit,
				ExcludeStale: hideStale,
			})
			if items == nil {
				items = []coord.LeaseRecord{}
			}
			return jsonToolResult(map[string]any{
				"leases":      items,
				"count":       len(items),
				"stale_count": staleCount,
			})
		case "check_paths":
			conflicts := coordSvc.CheckLeasePaths(ctx, params.Repo, params.OwnedPaths, aid)
			return jsonToolResult(map[string]any{
				"ok":        len(conflicts) == 0,
				"repo":      params.Repo,
				"paths":     params.OwnedPaths,
				"conflicts": conflicts,
				"count":     len(conflicts),
			})
		default:
			return errToolResult(fmt.Sprintf("unknown agent_lease action %q (want acquire, heartbeat, renew, release, override, inspect, check_paths, or list)", params.Action))
		}

	case "compute_host":
		return s.handleComputeHostTool(ctx, args)

	case "compute_lease":
		return s.handleComputeLeaseTool(ctx, args)

	case "pr_gate":
		return s.handlePRGateTool(ctx, args)

	case "batch_query":
		return s.handleBatchQuery(ctx, args)

	case "search":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for search: " + err.Error())
		}
		var opts search.UnifiedOptions
		if err := search.DecodeUnifiedOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for search: " + err.Error())
		}
		targets, err := s.resolveSearchTargets(sel)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutResponse(ctx, targets, opts.TopK, strings.TrimSpace(opts.Ref) != "", func(c context.Context, t RepoTarget) (search.Response, error) {
			return t.Engine.SearchUnified(c, opts)
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		stripNonExplainStats(&res, opts.Explain, strings.TrimSpace(opts.Ref) != "", strings.EqualFold(strings.TrimSpace(opts.ResponseMode), search.ResponseModeLocations))
		return jsonToolResult(res)

	case "search_code":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for search_code: " + err.Error())
		}
		var opts search.CodeOptions
		if err := search.DecodeCodeOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for search_code: " + err.Error())
		}
		if s.activeProfile(ctx) == ProfileReview && !opts.HasSearchScope() {
			return errToolResult("search_code: supply a query or scope a file listing with path_prefix or path_glob")
		}
		if strings.TrimSpace(opts.ResponseMode) == "" && !opts.Explain {
			opts.ResponseMode = search.ResponseModeLocations
		}
		isLoc := strings.EqualFold(strings.TrimSpace(opts.ResponseMode), search.ResponseModeLocations)
		if isLoc && !opts.Explain {
			if opts.MaxChunksPerFile == 0 {
				opts.MaxChunksPerFile = 1
			}
			if opts.TopK == 0 {
				if strings.TrimSpace(opts.Query) == "" && len(opts.Queries) == 0 {
					opts.TopK = 50
				} else {
					opts.TopK = 12
				}
			}
		}
		if opts.MaxPassageRunes == 0 && !opts.Explain && strings.EqualFold(strings.TrimSpace(opts.ResponseMode), search.ResponseModePassage) {
			opts.MaxPassageRunes = 500
		}
		targets, err := s.resolveSearchTargets(sel)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutResponse(ctx, targets, opts.TopK, strings.TrimSpace(opts.Ref) != "", func(c context.Context, t RepoTarget) (search.Response, error) {
			return t.Engine.SearchCode(c, opts)
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		stripNonExplainStats(&res, opts.Explain, strings.TrimSpace(opts.Ref) != "", isLoc)
		return jsonToolResult(res)

	case "search_github":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for search_github: " + err.Error())
		}
		var opts search.GitHubOptions
		if err := search.DecodeGitHubOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for search_github: " + err.Error())
		}
		targets, err := s.resolveSearchTargets(sel)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutResponse(ctx, targets, opts.TopK, false, func(c context.Context, t RepoTarget) (search.Response, error) {
			return t.Engine.SearchGitHub(c, opts)
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		stripNonExplainStats(&res, opts.Explain, false, false)
		return jsonToolResult(res)

	case "list_github_open":
		return s.handleListGitHubOpen(ctx, args)

	case "phrase_search":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for phrase_search: " + err.Error())
		}
		var opts search.PhraseOptions
		if err := search.DecodePhraseOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for phrase_search: " + err.Error())
		}
		if strings.TrimSpace(opts.ResponseMode) == "" && !opts.Explain {
			opts.ResponseMode = search.ResponseModeLocations
		}
		isLoc := strings.EqualFold(strings.TrimSpace(opts.ResponseMode), search.ResponseModeLocations)
		if isLoc && !opts.Explain {
			if opts.MaxPerParent == 0 {
				opts.MaxPerParent = 1
			}
			if opts.TopK == 0 {
				opts.TopK = 20
			}
		}
		targets, err := s.resolveSearchTargets(sel)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutResponse(ctx, targets, opts.TopK, strings.TrimSpace(opts.Ref) != "", func(c context.Context, t RepoTarget) (search.Response, error) {
			return t.Engine.PhraseSearch(c, opts)
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		stripNonExplainStats(&res, opts.Explain, strings.TrimSpace(opts.Ref) != "", isLoc)
		return jsonToolResult(res)

	case "find_symbol":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for find_symbol: " + err.Error())
		}
		var opts search.SymbolOptions
		if err := search.DecodeSymbolOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for find_symbol: " + err.Error())
		}
		if opts.TopK == 0 && (strings.TrimSpace(opts.Name) != "" || strings.TrimSpace(opts.Query) != "" || len(opts.Names) > 0) {
			if len(opts.Names) > 0 {
				opts.TopK = min(max(len(opts.Names)*4, 10), 24)
			} else {
				opts.TopK = 8
			}
		}
		targets, err := s.resolveSearchTargets(sel)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutSymbols(ctx, targets, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
		if (res.Query != "" || len(opts.Names) > 0) && strings.TrimSpace(opts.Ref) == "" && len(targets) == 1 && targets[0].Engine != nil {
			targets[0].Engine.AttachSymbolCallerFiles(ctx, res.Hits, 3, 8)
		}
		compactSymbolsForMCP(&res, strings.TrimSpace(opts.Ref) != "")
		return jsonToolResult(res)

	case "code_graph":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for code_graph: " + err.Error())
		}
		var opts search.CodeGraphOptions
		if err := search.DecodeCodeGraphOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for code_graph: " + err.Error())
		}
		if opts.TopK == 0 {
			opts.TopK = 15
		}
		if strings.EqualFold(strings.TrimSpace(opts.Mode), "contracts") && (len(sel.Repos) > 0 || (s.multiMode && strings.TrimSpace(sel.Repo) == "")) {
			targets, err := s.resolveSearchTargets(sel)
			if err != nil {
				return errToolResult(err.Error())
			}
			if strings.TrimSpace(opts.Ref) != "" {
				if len(targets) != 1 {
					return errToolResult(fmt.Sprintf("code_graph mode=contracts does not support ref %q across multiple repositories; specify a single repo", strings.TrimSpace(opts.Ref)))
				}
				if targets[0].Engine == nil {
					return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
				}
				res, err := targets[0].Engine.CodeGraph(ctx, opts)
				if err != nil {
					return errToolResult(err.Error())
				}
				res.Repo = targets[0].Name
				compactCodeGraphForMCP(&res, true, s.multiMode)
				return jsonToolResult(res)
			}
			stores := make([]search.RepoContractStore, 0, len(targets))
			var unavailable []string
			for _, t := range targets {
				if t.Engine != nil && t.Engine.Store() != nil {
					stores = append(stores, search.RepoContractStore{Repo: t.Name, Store: t.Engine.Store()})
				} else {
					unavailable = append(unavailable, t.Name)
				}
			}
			if len(unavailable) > 0 {
				return errToolResult(fmt.Sprintf("repository search engine is temporarily unavailable (reopen pending) for: %s", strings.Join(unavailable, ", ")))
			}
			if len(stores) == 0 {
				return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
			}
			res, err := search.CodeGraphContracts(ctx, stores, opts)
			if err != nil {
				return errToolResult(err.Error())
			}
			if len(stores) == 1 {
				res.Repo = stores[0].Repo
			}
			compactCodeGraphForMCP(&res, strings.TrimSpace(opts.Ref) != "", s.multiMode)
			return jsonToolResult(res)
		}
		target, err := s.resolveOneTarget(sel.Repo)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Engine == nil {
			return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
		}
		res, err := target.Engine.CodeGraph(ctx, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
		res.Repo = target.Name
		compactCodeGraphForMCP(&res, strings.TrimSpace(opts.Ref) != "", s.multiMode)
		return jsonToolResult(res)

	case "review_context":
		return s.handleReviewContext(ctx, args)

	case "doc_graph":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for doc_graph: " + err.Error())
		}
		var opts search.DocGraphOptions
		if err := search.DecodeDocGraphOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for doc_graph: " + err.Error())
		}
		target, err := s.resolveOneTarget(sel.Repo)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Engine == nil {
			return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
		}
		res, err := target.Engine.DocGraph(ctx, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
		if s.multiMode {
			res.Repo = target.Name
		}
		return jsonToolResult(res)

	case "query_facts":
		var params queryFactsParams
		if len(bytes.TrimSpace(args)) > 0 {
			if err := decodeQueryFactsParams(args, &params); err != nil {
				return errToolResult("invalid arguments for query_facts: " + err.Error())
			}
		}
		targets, err := s.resolveSearchTargets(repoSelector{Repo: params.Repo, Repos: params.Repos})
		if err != nil {
			return errToolResult(err.Error())
		}
		fOpts := search.FactQueryOptions{
			Query:     params.Query,
			Namespace: params.Namespace,
			Source:    params.Source,
			SubjectID: params.SubjectID,
			Attr:      params.Attr,
			Value:     params.Value,
			MinNum:    params.MinNum,
			MaxNum:    params.MaxNum,
			TopK:      params.TopK,
		}
		if len(targets) == 1 {
			t := targets[0]
			if t.Engine == nil {
				return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
			}
			res, qErr := t.Engine.QueryFacts(ctx, fOpts)
			if qErr != nil {
				return errToolResult(qErr.Error())
			}
			if s.multiMode {
				res.Repo = t.Name
			}
			return jsonToolResult(res)
		}
		topK := fOpts.TopK
		if topK <= 0 {
			topK = 20
		} else if topK > 100 {
			topK = 100
		}
		merged := search.FactQueryResponse{
			Hits: []search.FactHit{},
		}
		start := time.Now()
		for _, t := range targets {
			if t.Engine == nil {
				continue
			}
			res, qErr := t.Engine.QueryFacts(ctx, fOpts)
			if qErr != nil {
				return errToolResult(qErr.Error())
			}
			if merged.Mode == "" {
				merged.Mode = res.Mode
			}
			if res.Truncated {
				merged.Truncated = true
			}
			for _, h := range res.Hits {
				h.Repo = t.Name
				merged.Hits = append(merged.Hits, h)
			}
		}
		if len(merged.Hits) > topK {
			merged.Hits = merged.Hits[:topK]
			merged.Truncated = true
		}
		merged.Total = len(merged.Hits)
		merged.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return jsonToolResult(merged)

	case "get_file_context":
		var params getFileContextParams
		if err := decodeGetFileContextParams(args, &params); err != nil {
			return errToolResult("invalid arguments for get_file_context: " + err.Error())
		}
		hasPath := strings.TrimSpace(params.Path) != ""
		hasPaths := len(params.Paths) > 0
		if hasPath && hasPaths {
			return errToolResult("path and paths are mutually exclusive")
		}
		if !hasPath && !hasPaths {
			return errToolResult(`path or paths is required (e.g. path="pkg/x.go", start_line=1, end_line=120 or paths=[{"path":"pkg/x.go","start_line":1,"end_line":120}])`)
		}
		if params.MaxBytes != nil {
			return s.readSourcePage(ctx, params)
		}
		if hasPaths {
			if params.IncludeImage || params.Outline || params.StartPage > 0 || params.EndPage > 0 {
				return errToolResult("outline, start_page, end_page, and include_image are only supported with single-path `path` (not batch `paths`)")
			}
			if len(params.Paths) > search.MaxFileContextBatch {
				return errToolResult(fmt.Sprintf("paths exceeds maximum batch size of %d (got %d)", search.MaxFileContextBatch, len(params.Paths)))
			}
			reqs := make([]search.FileContextRequest, len(params.Paths))
			for i, p := range params.Paths {
				if strings.TrimSpace(p.Path) == "" {
					return errToolResult(fmt.Sprintf("paths[%d].path is required", i))
				}
				sl, el := p.StartLine, p.EndLine
				if p.ChunkOrdinal == nil && !params.Full && !p.Full {
					if sl == 0 && el == 0 {
						sl, el = 1, 150
					} else if sl > 0 && (el == 0 || el-sl > 120) {
						el = sl + 120
					}
				}
				reqs[i] = search.FileContextRequest{
					Path:         p.Path,
					StartLine:    sl,
					EndLine:      el,
					ChunkOrdinal: p.ChunkOrdinal,
				}
			}
			target, err := s.resolveOneTarget(params.Repo)
			if err != nil {
				return errToolResult(err.Error())
			}
			if target.Engine == nil {
				return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
			}
			batchResp, err := target.Engine.GetFilesContextAtRef(ctx, reqs, params.Ref)
			if err != nil {
				return errToolResult(err.Error())
			}
			if target.Name != "" && (s.multiMode || batchResp.Repo == "") {
				batchResp.Repo = target.Name
			}
			if strings.TrimSpace(params.Ref) == "" {
				batchResp.Snapshot = nil
			}
			return jsonToolResult(batchResp)
		}
		target, err := s.resolveOneTarget(params.Repo)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Engine == nil {
			return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
		}
		if params.StartPage < 0 || params.EndPage < 0 {
			return errToolResult("start_page and end_page must be >= 0")
		}
		if params.StartPage > 0 && params.EndPage > 0 && params.EndPage < params.StartPage {
			return errToolResult(fmt.Sprintf("end_page (%d) must be >= start_page (%d)", params.EndPage, params.StartPage))
		}
		isDocReq := isPDFPath(params.Path) || params.Outline || params.StartPage > 0 || params.EndPage > 0 || params.IncludeImage || target.Engine.HasDocOutline(params.Path)
		if params.IncludeImage && (params.StartPage > 0 || params.EndPage > 0) {
			imgStart := params.StartPage
			if imgStart == 0 {
				imgStart = 1
			}
			imgEnd := params.EndPage
			if imgEnd == 0 {
				imgEnd = imgStart
			}
			if imgEnd-imgStart+1 > maxIncludeImagePages {
				return errToolResult(fmt.Sprintf("include_image supports at most %d pages per call (requested %d..%d); narrow start_page..end_page", maxIncludeImagePages, imgStart, imgEnd))
			}
		}
		ordinal := -1
		if params.ChunkOrdinal != nil {
			ordinal = *params.ChunkOrdinal
		}
		sl, el := params.StartLine, params.EndLine
		if !isDocReq && ordinal < 0 && !params.Full {
			if sl == 0 && el == 0 {
				sl, el = 1, 120
			} else if sl > 0 && (el == 0 || el-sl > 120) {
				el = sl + 120
			}
		}
		fcOpts := search.FileContextOptions{
			Path:         params.Path,
			Ref:          params.Ref,
			ChunkOrdinal: params.ChunkOrdinal,
			StartLine:    sl,
			EndLine:      el,
			StartPage:    params.StartPage,
			EndPage:      params.EndPage,
			Outline:      params.Outline,
			Full:         params.Full,
		}
		ctxResp, err := target.Engine.GetFileContextWithOptions(ctx, fcOpts)
		if err != nil {
			return errToolResult(err.Error())
		}
		if ctxResp.Status == "indexed" {
			if strings.TrimSpace(params.Ref) == "" {
				ctxResp.Snapshot = nil
			}
			for i := range ctxResp.Chunks {
				ctxResp.Chunks[i].Path = ""
			}
		}
		if !params.IncludeImage {
			return jsonToolResult(ctxResp)
		}
		var imgBlocks []toolContent
		if ctxResp.Status == "indexed" {
			if !isPDFPath(ctxResp.Path) {
				ctxResp.Notes = append(ctxResp.Notes, "include_image is only supported for PDF documents (path is not a PDF)")
			} else {
				renderPages := resolveIncludeImagePages(params.StartPage, params.EndPage, ctxResp.StartPage, ctxResp.EndPage, ctxResp.PageCount)
				if len(renderPages) > maxIncludeImagePages {
					return errToolResult(fmt.Sprintf("include_image supports at most %d pages per call; narrow start_page..end_page", maxIncludeImagePages))
				}
				if len(renderPages) == 0 {
					ctxResp.Notes = append(ctxResp.Notes, "include_image skipped: no PDF page range resolved for path")
				} else {
					var repoDir string
					if target.Store != nil {
						repoDir = target.Store.Config().RepoDir
					}
					localPDF, ok := resolveLocalPDFPath(repoDir, ctxResp.Path)
					if !ok {
						ctxResp.Notes = append(ctxResp.Notes, "include_image unavailable: local PDF file not present on disk (repo-less --pack mode or missing source); returning indexed text only")
					} else {
						var maxDocBytes int64
						if target.Store != nil {
							maxDocBytes = target.Store.Config().EffectiveMaxDocBytes()
						}
						indexedSHA := lookupIndexedFileSHA256(target.Store, ctxResp.Path)
						rawPDF, gotSHA, readErr := readBoundedPDFWithSHA256(localPDF, maxDocBytes)
						switch {
						case readErr != nil:
							ctxResp.Notes = append(ctxResp.Notes, "include_image unavailable: "+readErr.Error()+"; returning indexed text only")
						case indexedSHA == "" || !strings.EqualFold(gotSHA, indexedSHA):
							ctxResp.Notes = append(ctxResp.Notes, "include_image skipped: local PDF modified since last sync; re-sync to render updated pages")
						default:
							tmpDir, tmpErr := os.MkdirTemp("", "treedb-pdf-img-*")
							if tmpErr != nil {
								ctxResp.Notes = append(ctxResp.Notes, "include_image unavailable: "+tmpErr.Error())
							} else {
								defer os.RemoveAll(tmpDir)
								snapPath := filepath.Join(tmpDir, "snapshot.pdf")
								if wErr := os.WriteFile(snapPath, rawPDF, 0o600); wErr != nil {
									ctxResp.Notes = append(ctxResp.Notes, "include_image unavailable: "+wErr.Error()+"; returning indexed text only")
								} else {
									rendered, rErr := extract.RenderPagesPNG(ctx, "", snapPath, renderPages, includeImageDPI, tmpDir)
									if rErr != nil {
										ctxResp.Notes = append(ctxResp.Notes, "include_image unavailable: "+rErr.Error()+"; returning indexed text only")
									} else {
										for _, pn := range renderPages {
											pngPath, exists := rendered[pn]
											if !exists {
												continue
											}
											rawPNG, readErr := os.ReadFile(pngPath)
											if readErr != nil || len(rawPNG) == 0 {
												continue
											}
											imgBlocks = append(imgBlocks, toolContent{
												Type:     "image",
												MimeType: "image/png",
												Data:     base64.StdEncoding.EncodeToString(rawPNG),
											})
										}
										if len(imgBlocks) == 0 {
											ctxResp.Notes = append(ctxResp.Notes, "include_image unavailable: no PNG images generated; returning indexed text only")
										}
									}
								}
							}
						}
					}
				}
			}
		}
		res := jsonToolResult(ctxResp)
		if !res.IsError && len(imgBlocks) > 0 {
			res.Content = append(res.Content, imgBlocks...)
		}
		return res

	case "get_github_thread":
		var params getGitHubThreadParams
		if err := decodeGetGitHubThreadParams(args, &params); err != nil {
			return errToolResult("invalid arguments for get_github_thread: " + err.Error())
		}
		target, err := s.resolveOneTarget(params.Repo)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Engine == nil {
			return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
		}
		thread, err := target.Engine.GetGitHubThread(params.Number, params.ExcludeBots, params.Offset, params.Limit)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(thread)

	case "memory_retain":
		repoName, err := decodeRepoOnly(args)
		if err != nil {
			return errToolResult("invalid arguments for memory_retain: " + err.Error())
		}
		var input memory.RetainInput
		if err := memory.DecodeRetainInput(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_retain: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(repoName, input.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		if target.Name == "global" && strings.TrimSpace(input.Namespace) == "" {
			input.Namespace = "global"
		}
		defer s.beginMutation()()
		mv, err := target.Memory.Retain(ctx, input)
		if err != nil {
			return errToolResult(err.Error())
		}
		if s.multiMode || target.Name == "global" {
			mv.Repo = target.Name
		}
		return jsonToolResult(mv)

	case "memory_recall":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_recall: " + err.Error())
		}
		var opts memory.RecallOptions
		if err := memory.DecodeRecallOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for memory_recall: " + err.Error())
		}
		targets, err := s.resolveMemorySearchTargets(sel, opts.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutMemories(ctx, targets, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "memory_invalidate":
		repoName, err := decodeRepoOnly(args)
		if err != nil {
			return errToolResult("invalid arguments for memory_invalidate: " + err.Error())
		}
		var input memory.InvalidateInput
		if err := memory.DecodeInvalidateInput(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_invalidate: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(repoName, "")
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		defer s.beginMutation()()
		mv, err := target.Memory.Invalidate(ctx, input)
		if err != nil {
			return errToolResult(err.Error())
		}
		if s.multiMode || target.Name == "global" {
			mv.Repo = target.Name
		}
		return jsonToolResult(mv)

	case "memory_link":
		repoName, err := decodeRepoOnly(args)
		if err != nil {
			return errToolResult("invalid arguments for memory_link: " + err.Error())
		}
		var input memory.LinkInput
		if err := memory.DecodeLinkInput(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_link: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(repoName, input.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		if target.Name == "global" && strings.TrimSpace(input.Namespace) == "" {
			input.Namespace = "global"
		}
		defer s.beginMutation()()
		ev, err := target.Memory.Link(ctx, input)
		if err != nil {
			return errToolResult(err.Error())
		}
		if s.multiMode || target.Name == "global" {
			ev.Repo = target.Name
		}
		return jsonToolResult(ev)

	case "memory_graph":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_graph: " + err.Error())
		}
		var opts memory.GraphQueryOptions
		if err := memory.DecodeGraphQueryOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for memory_graph: " + err.Error())
		}
		targets, err := s.resolveMemorySearchTargets(sel, opts.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutGraph(ctx, targets, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "memory_handoff":
		repoName, err := decodeRepoOnly(args)
		if err != nil {
			return errToolResult("invalid arguments for memory_handoff: " + err.Error())
		}
		var input memory.HandoffInput
		if err := memory.DecodeHandoffInput(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_handoff: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(repoName, input.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		if target.Name == "global" && strings.TrimSpace(input.Namespace) == "" {
			input.Namespace = "global"
		}
		defer s.beginMutation()()
		mv, err := target.Memory.Handoff(ctx, input)
		if err != nil {
			return errToolResult(err.Error())
		}
		if s.multiMode || target.Name == "global" {
			mv.Repo = target.Name
		}
		return jsonToolResult(mv)

	case "memory_pack":
		var sel repoSelector
		if err := decodeRepoSelector(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_pack: " + err.Error())
		}
		var opts memory.PackOptions
		if err := memory.DecodePackOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for memory_pack: " + err.Error())
		}
		targets, err := s.resolveMemorySearchTargets(sel, opts.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutMemoryPack(ctx, targets, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "memory_consolidate":
		var sel memoryConsolidateSel
		if err := decodeMemoryConsolidateSel(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_consolidate: " + err.Error())
		}
		var opts memory.ConsolidateOptions
		if err := memory.DecodeConsolidateOptions(args, &opts); err != nil {
			return errToolResult("invalid arguments for memory_consolidate: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(sel.Repo, opts.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		includeTurns := true
		if sel.IncludeTurnPromotions != nil {
			includeTurns = *sel.IncludeTurnPromotions
		}
		if includeTurns && s.dynCtrl != nil && s.dynCtrl.ControlStore() != nil {
			filterRepo := target.Name
			if filterRepo == "global" {
				filterRepo = ""
			}
			if turns, tErr := s.dynCtrl.ControlStore().ListTurns(telemetry.TurnFilter{
				Repo:   filterRepo,
				Status: "done",
				Limit:  30,
			}); tErr == nil {
				for _, t := range turns {
					opts.RecentTurns = append(opts.RecentTurns, memory.TurnCandidate{
						TurnID:       t.ID,
						AgentID:      t.AgentID,
						Repo:         t.Repo,
						TaskRef:      t.TaskRef,
						Branch:       t.Branch,
						Summary:      t.Summary,
						FilesTouched: t.FilesTouched,
						CreatedAt:    t.CreatedAtISO,
					})
				}
			}
		}
		if !opts.DryRun {
			defer s.beginMutation()()
		}
		res, err := target.Memory.Consolidate(ctx, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)

	case "sync_now":
		targetRepo, doRepo, doGitHub, doMaintain, err := parseSyncNowParams(args)
		if err != nil {
			return errToolResult("invalid arguments for sync_now: " + err.Error())
		}
		if targetRepo == "" && s.multiMode && len(s.targets) > 1 {
			if s.multiCtrl == nil {
				return errToolResult("sync_now is unavailable in read-only mode")
			}
			res, syncErr := s.multiCtrl.TriggerSyncAll(ctx, doRepo, doGitHub, doMaintain)
			if syncErr != nil {
				raw, _ := jsoncodec.MarshalIndent(res, "", "  ")
				return toolCallResult{
					Content: []toolContent{{Type: "text", Text: fmt.Sprintf("sync completed with errors: %v\n%s", syncErr, string(raw))}},
					IsError: true,
				}
			}
			return jsonToolResult(res)
		}
		s.runtimeMu.RLock()
		target, err := s.resolveOneTarget(targetRepo)
		s.runtimeMu.RUnlock()
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Ctrl == nil {
			return errToolResult("sync_now is unavailable in read-only mode")
		}
		res, err := target.Ctrl.TriggerSync(ctx, doRepo, doGitHub, doMaintain)
		if err != nil {
			raw, _ := jsoncodec.MarshalIndent(res, "", "  ")
			return toolCallResult{
				Content: []toolContent{{Type: "text", Text: fmt.Sprintf("sync completed with errors: %v\n%s", err, string(raw))}},
				IsError: true,
			}
		}
		return jsonToolResult(res)

	case "search_traces":
		var params searchTracesParams
		if err := decodeSearchTracesParams(args, &params); err != nil {
			return errToolResult("invalid arguments for search_traces: " + err.Error())
		}
		ts := s.activeTraceStore()
		if ts == nil {
			return jsonToolResult(map[string]any{
				"enabled": false,
				"message": "trace store is disabled or unavailable",
				"traces":  []traces.TraceSummary{},
			})
		}
		limit := params.Limit
		if limit <= 0 {
			limit = 20
		}
		if limit > 100 {
			limit = 100
		}
		sinceNs, err := parseTraceSinceNs(params.Since)
		if err != nil {
			return errToolResult("invalid since for search_traces: " + err.Error())
		}
		untilNs, err := parseTraceSinceNs(params.Until)
		if err != nil {
			return errToolResult("invalid until for search_traces: " + err.Error())
		}
		// An agent looks for its traces by the name it registered with.
		var agentSessions []string
		if svc, err := s.activeCoord(); err == nil && svc != nil && params.AgentID != "" {
			if a, ok := svc.RegisteredAgent(params.AgentID); ok {
				agentSessions = a.Sessions()
			}
		}
		res, err := ts.ListTraces(ctx, traces.ListTracesQuery{
			AgentID:       params.AgentID,
			AgentSessions: agentSessions,
			SessionID:     params.SessionID,
			Repo:          params.Repo,
			Client:        params.Client,
			Model:         params.Model,
			ToolName:      params.ToolName,
			Status:        params.Status,
			Query:         params.Q,
			SinceNs:       sinceNs,
			UntilNs:       untilNs,
			Limit:         limit,

			AfterTraceID: strings.TrimSpace(params.After),
		})
		if err != nil {
			return errToolResult("search_traces failed: " + err.Error())
		}
		return jsonToolResult(res)

	case "get_trace":
		var params getTraceParams
		if err := decodeGetTraceParams(args, &params); err != nil {
			return errToolResult("invalid arguments for get_trace: " + err.Error())
		}
		traceID := strings.TrimSpace(params.TraceID)
		if traceID == "" {
			return errToolResult("trace_id is required for get_trace")
		}
		ts := s.activeTraceStore()
		if ts == nil {
			return jsonToolResult(map[string]any{
				"enabled":  false,
				"trace_id": traceID,
				"message":  "trace store is disabled or unavailable",
			})
		}
		opFilter := strings.TrimSpace(params.OpName)
		qFilter := strings.TrimSpace(params.Q)
		if opFilter != "" || qFilter != "" || params.Tail > 0 {
			spans, err := ts.ListByTraceID(ctx, traceID)
			if err != nil {
				return errToolResult("get_trace failed: " + err.Error())
			}
			if len(spans) == 0 {
				return jsonToolResult(map[string]any{
					"found":    false,
					"trace_id": traceID,
				})
			}
			maxRunes := params.MaxPayloadRunes
			if maxRunes <= 0 {
				maxRunes = 2000
			}
			if maxRunes > 32000 {
				maxRunes = 32000
			}
			includePayloads := params.IncludePayloads || qFilter != ""
			return jsonToolResult(buildCompactFilteredTraceResponse(traceID, spans, opFilter, qFilter, params.Tail, includePayloads, maxRunes))
		}
		var scope *traces.SecurityContext
		if !params.IncludePayloads {
			scope = &traces.SecurityContext{RedactPayloads: true}
		}
		tree, found, err := ts.GetTraceTree(ctx, traceID, scope)
		if err != nil {
			return errToolResult("get_trace failed: " + err.Error())
		}
		if !found || tree == nil {
			return jsonToolResult(map[string]any{
				"found":    false,
				"trace_id": traceID,
			})
		}
		if params.IncludePayloads {
			maxRunes := params.MaxPayloadRunes
			if maxRunes <= 0 {
				maxRunes = 2000
			}
			if maxRunes > 32000 {
				maxRunes = 32000
			}
			capTraceTreePayloads(tree, maxRunes)
		}
		return jsonToolResult(tree)

	case "status":
		repoName, err := decodeRepoOnly(args)
		if err != nil {
			return errToolResult("invalid arguments for status: " + err.Error())
		}
		if strings.TrimSpace(repoName) != "" {
			target, err := s.resolveOneTarget(repoName)
			if err != nil {
				return errToolResult(err.Error())
			}
			if target.Ctrl != nil {
				return jsonToolResult(target.Ctrl.Status())
			}
			return jsonToolResult(daemon.BuildStatusReport(target.Store, nil))
		}
		if s.multiMode {
			return jsonToolResult(s.buildMultiStatusReport())
		}
		if s.ctrl != nil {
			return jsonToolResult(s.ctrl.Status())
		}
		return jsonToolResult(daemon.BuildStatusReport(s.activeStore(), nil))

	default:
		return errToolResult("unknown tool: " + name)
	}
}

func stripNonExplainStats(resp *search.Response, explain bool, hasRef bool, isLocations bool) {
	if resp == nil || explain {
		return
	}
	if !hasRef {
		resp.Snapshot = nil
	}
	resp.HybridStats = nil
	resp.TextStats = nil
	for i := range resp.Hits {
		h := &resp.Hits[i]
		h.TextMatches = nil
		h.ChunkCount = 0
		h.Score = math.Round(h.Score*1e4) / 1e4
		if h.Source == "repo" {
			h.ID = ""
			h.ScoreKind = ""
			h.Title = ""
			h.Ext = ""
			h.Lang = ""
			h.ChunkOrdinal = nil
			h.UpdatedAt = ""
			if isLocations {
				h.Source = ""
				h.Score = 0
				if h.MatchLine > 0 {
					h.StartLine = 0
					h.EndLine = 0
				}
				if h.MatchEndLine == h.MatchLine {
					h.MatchEndLine = 0
				}
			}
		}
	}
}

func compactSymbolHits(hits []search.SymbolHit, outlineMode bool) {
	for i := range hits {
		h := &hits[i]
		if h.QualifiedName == h.Name {
			h.QualifiedName = ""
		}
		h.TopDir = ""
		if outlineMode {
			h.Rank = 0
			h.Score = 0
			h.MatchKind = ""
			h.Lang = ""
			if len(h.Sig) > 120 {
				runes := []rune(h.Sig)
				if len(runes) > 120 {
					h.Sig = string(runes[:120]) + "…"
				}
			}
		} else {
			h.Score = math.Round(h.Score*100) / 100
		}
		if i >= 4 {
			h.Body = ""
		} else if h.Body != "" {
			lines := strings.Split(h.Body, "\n")
			if len(lines) > 45 {
				h.Body = strings.Join(lines[:45], "\n") + "\n// ..."
			}
		}
	}
}

func compactSymbolsForMCP(resp *search.SymbolResponse, hasRef bool) {
	if resp == nil {
		return
	}
	if !hasRef {
		resp.Snapshot = nil
	}
	compactSymbolHits(resp.Hits, resp.Query == "")
}

func compactCodeGraphEdges(edges []search.CodeGraphEdgeHit, mode, symbol string, isCallers, isCallees bool) {
	for i := range edges {
		e := &edges[i]
		if e.CallerQualifiedName == e.CallerName {
			e.CallerQualifiedName = ""
		}
		if e.CalleeQualifiedName == e.CalleeName {
			e.CalleeQualifiedName = ""
		}
		e.Lang = ""
		if e.Kind == "calls" {
			e.Kind = ""
		}
		if e.Hop == 1 && (mode == "callers" || mode == "callees" || mode == "summary") {
			e.Hop = 0
		}
		if isCallers && e.CalleeName == symbol && e.CalleeQualifiedName == "" {
			e.CalleeName = ""
		}
		if isCallees && e.CallerName == symbol && e.CallerQualifiedName == "" {
			e.CallerName = ""
		}
		if len(e.Snippet) > 100 {
			runes := []rune(e.Snippet)
			if len(runes) > 100 {
				e.Snippet = string(runes[:100]) + "…"
			}
		}
	}
}

func compactCodeGraphForMCP(resp *search.CodeGraphResponse, hasRef bool, multiMode bool) {
	if resp == nil {
		return
	}
	if !hasRef {
		resp.Snapshot = nil
	}
	if !multiMode {
		resp.Repo = ""
	}
	if resp.Mode == "call_tree" {
		if len(resp.Callers) > 12 {
			resp.Callers = resp.Callers[:12]
		}
		if len(resp.CallTree) > 24 {
			resp.CallTree = resp.CallTree[:24]
		}
	}
	compactSymbolHits(resp.Definitions, false)
	compactCodeGraphEdges(resp.Callers, resp.Mode, resp.Symbol, true, false)
	compactCodeGraphEdges(resp.Callees, resp.Mode, resp.Symbol, false, true)
	compactCodeGraphEdges(resp.BlastRadius, resp.Mode, resp.Symbol, false, false)
}

func (s *Server) handleReviewContext(ctx context.Context, args jsoncodec.RawMessage) toolCallResult {
	var params reviewContextParams
	if err := decodeReviewContextParams(args, &params); err != nil {
		return errToolResult("invalid arguments for review_context: " + err.Error())
	}
	includeFleetImpact, err := decodeIncludeFleetImpact(args)
	if err != nil {
		return errToolResult("invalid arguments for review_context: " + err.Error())
	}
	if msg := params.pageError(); msg != "" {
		return errToolResult(msg)
	}
	target, err := s.resolveOneTarget(params.Repo)
	if err != nil {
		return errToolResult(err.Error())
	}
	if target.Engine == nil {
		return errToolResult("repository search engine is temporarily unavailable (reopen pending)")
	}
	isEvidence := params.View == "evidence"
	var evOpts *search.ReviewEvidenceOptions
	if isEvidence {
		evOpts = &search.ReviewEvidenceOptions{
			PageSize: maxEvidenceRelationsPerQuery,
			Offset:   params.Offset,
		}
	}
	res, err := target.Engine.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         params.BaseRef,
		Ref:             params.Ref,
		Depth:           params.Depth,
		MaxSymbols:      params.MaxSymbols,
		MaxCallers:      params.MaxCallers,
		IncludeTests:    params.IncludeTests,
		IncludeMemory:   params.IncludeMemory,
		MaxMemoryTokens: params.MaxMemoryTokens,
		IncludeEvidence: isEvidence,
		Evidence:        evOpts,
	})
	if err != nil {
		return errToolResult(err.Error())
	}
	if s.multiMode {
		res.Repo = target.Name
	}
	if isEvidence {
		return s.buildReviewEvidencePage(ctx, target, res, params)
	}
	if params.View == "hunks" {
		return s.buildReviewHunksPage(ctx, target, res, params)
	}

	// Compact duplicate qualified names on wire.
	for i := range res.ChangedSymbols {
		if res.ChangedSymbols[i].QualifiedName == res.ChangedSymbols[i].Name {
			res.ChangedSymbols[i].QualifiedName = ""
		}
	}
	if res.Impact != nil {
		for i := range res.Impact.UntouchedCallers {
			if res.Impact.UntouchedCallers[i].CallerQualifiedName == res.Impact.UntouchedCallers[i].CallerName {
				res.Impact.UntouchedCallers[i].CallerQualifiedName = ""
			}
		}
	}

	includeMemory := true
	if params.IncludeMemory != nil {
		includeMemory = *params.IncludeMemory
	}
	memSvc := target.Memory
	if memSvc == nil && !s.multiMode {
		memSvc = s.activeMemory()
	}
	if includeMemory && memSvc != nil && res.Snapshot != nil && res.Snapshot.VerifiedCommit != "" {
		res.Memories = enrichReviewContextMemories(ctx, memSvc, target.Name, s.multiMode, &res, params.MaxMemoryTokens)
	}
	if params.View != "" {
		return reviewPageResult(res, params)
	}
	if s.multiMode && includeFleetImpact {
		if fleetImpact := computeFleetImpact(ctx, s.allTargets(), target.Name, res.ChangedSymbols, res.Snapshot); fleetImpact != nil {
			return jsonToolResult(reviewContextWithFleetResponse{
				ReviewContextResponse: res,
				FleetImpact:           fleetImpact,
			})
		}
	}
	return jsonToolResult(res)
}

func enrichReviewContextMemories(
	ctx context.Context,
	memSvc *memory.Service,
	repoName string,
	multiMode bool,
	res *search.ReviewContextResponse,
	maxMemoryTokens int,
) []search.ReviewMemorySummary {
	if memSvc == nil || res == nil || res.Snapshot == nil {
		return nil
	}
	if maxMemoryTokens <= 0 {
		maxMemoryTokens = 1200
	}
	if maxMemoryTokens < 200 {
		maxMemoryTokens = 200
	}
	if maxMemoryTokens > 12000 {
		maxMemoryTokens = 12000
	}

	// Collect unique candidate paths: changed_files (including rename old_path) first,
	// then untouched_callers file paths in ranked order. Also collect changed symbols
	// and 1-hop untouched caller symbols for the Living Invariant Twin (#546).
	const maxProbePaths = 32
	const maxProbeSymbols = 64
	seenPaths := make(map[string]struct{}, maxProbePaths)
	probePaths := make([]string, 0, maxProbePaths)
	changedPaths := make([]string, 0, len(res.ChangedFiles))
	addPath := func(p string, isChanged bool) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if isChanged {
			changedPaths = append(changedPaths, p)
		}
		if len(probePaths) >= maxProbePaths {
			return
		}
		if _, dup := seenPaths[p]; dup {
			return
		}
		seenPaths[p] = struct{}{}
		probePaths = append(probePaths, p)
	}
	for _, cf := range res.ChangedFiles {
		addPath(cf.Path, true)
		if cf.OldPath != "" {
			addPath(cf.OldPath, true)
		}
	}

	changedSymbols := make([]string, 0, len(res.ChangedSymbols)*2)
	seenChangedSyms := make(map[string]struct{}, len(res.ChangedSymbols)*2)
	addChangedSym := func(sym string) {
		sym = strings.TrimSpace(sym)
		if sym == "" || len(changedSymbols) >= maxProbeSymbols {
			return
		}
		key := strings.ToLower(sym)
		if _, dup := seenChangedSyms[key]; dup {
			return
		}
		seenChangedSyms[key] = struct{}{}
		changedSymbols = append(changedSymbols, sym)
	}
	for _, cs := range res.ChangedSymbols {
		addChangedSym(cs.QualifiedName)
		addChangedSym(cs.Name)
	}

	var callerSymbols []string
	if res.Impact != nil {
		callerSymbols = make([]string, 0, len(res.Impact.UntouchedCallers)*2)
		seenCallerSyms := make(map[string]struct{}, len(res.Impact.UntouchedCallers)*2)
		addCallerSym := func(sym string) {
			sym = strings.TrimSpace(sym)
			if sym == "" || len(callerSymbols) >= maxProbeSymbols {
				return
			}
			key := strings.ToLower(sym)
			if _, dup := seenCallerSyms[key]; dup {
				return
			}
			seenCallerSyms[key] = struct{}{}
			callerSymbols = append(callerSymbols, sym)
		}
		for _, uc := range res.Impact.UntouchedCallers {
			addPath(uc.Path, false)
			if uc.Hop <= 1 {
				addCallerSym(uc.CallerQualifiedName)
				addCallerSym(uc.CallerName)
			}
		}
	}
	if len(probePaths) == 0 && len(changedSymbols) == 0 && len(callerSymbols) == 0 {
		return nil
	}

	headSHA := res.Snapshot.VerifiedCommit
	includeHandoff := false
	graphHops := 0
	excludeInj := true

	// 1. Intersect touched invariants by changed_paths, changed_symbols, and
	//    1-hop untouched caller symbols, preserving [STALE CODE] drift warnings.
	invMatches, invErr := memSvc.MatchTouchedInvariants(ctx, memory.TouchedInvariantOptions{
		ChangedPaths:            changedPaths,
		ChangedSymbols:          changedSymbols,
		CallerSymbols:           callerSymbols,
		Ref:                     headSHA,
		MaxTokens:               maxMemoryTokens,
		ExcludeInjectionFlagged: &excludeInj,
	})
	var candidates []memory.MemoryView
	if invErr == nil && len(invMatches) > 0 {
		candidates = make([]memory.MemoryView, 0, len(invMatches))
		for _, m := range invMatches {
			candidates = append(candidates, m.Memory)
		}
	}

	// 2. Also pack path-linked memories (gotchas, decisions, architecture, etc.).
	if len(probePaths) > 0 {
		packResp, err := memSvc.Pack(ctx, memory.PackOptions{
			ChangedPaths:            probePaths,
			Ref:                     headSHA,
			MaxTokens:               max(maxMemoryTokens*4, 4000),
			IncludeHandoff:          &includeHandoff,
			GraphHops:               &graphHops,
			ExcludeInjectionFlagged: &excludeInj,
		})
		if err == nil && len(packResp.Memories) > 0 {
			candidates = append(candidates, packResp.Memories...)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	seenMem := make(map[string]struct{}, len(candidates))
	out := make([]search.ReviewMemorySummary, 0, len(candidates))
	usedTokens := 0

	for _, mv := range candidates {
		if ctx.Err() != nil || usedTokens >= maxMemoryTokens {
			break
		}
		if _, dup := seenMem[mv.ID]; dup {
			continue
		}
		seenMem[mv.ID] = struct{}{}

		body := strings.TrimSpace(mv.Body)
		headerCost := memory.EstimateTokens(mv.Title) + 24
		remaining := maxMemoryTokens - usedTokens - headerCost
		if remaining <= 24 {
			return out
		}
		perMemCap := min(remaining, 320)
		if memory.EstimateTokens(body) > perMemCap {
			maxChars := perMemCap * 4
			if maxChars > 16 && len(body) > maxChars {
				body = truncateUTF8Bytes(body, maxChars-15) + "\n...[truncated]"
			}
		}
		cost := headerCost + memory.EstimateTokens(body)
		if usedTokens+cost > maxMemoryTokens && len(out) > 0 {
			return out
		}
		usedTokens += cost

		item := search.ReviewMemorySummary{
			ID:                 mv.ID,
			Kind:               mv.Kind,
			Tier:               mv.Tier,
			VerificationStatus: mv.VerificationStatus,
			Title:              mv.Title,
			Body:               body,
			LinkedPaths:        mv.LinkedPaths,
			StaleCodeWarning:   mv.StaleCodeWarning,
			StaleCodeReason:    mv.StaleCodeReason,
			ChangedPaths:       mv.ChangedPaths,
			CheckedCommitSHA:   mv.CheckedCommitSHA,
		}
		if multiMode {
			item.Repo = repoName
		}
		out = append(out, item)
		if usedTokens >= maxMemoryTokens {
			return out
		}
	}
	return out
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}

func jsonToolResult(v any) toolCallResult {
	var buf bytes.Buffer
	enc := jsoncodec.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return errToolResult("encode result: " + err.Error())
	}
	return toolCallResult{
		Content: []toolContent{{Type: "text", Text: strings.TrimSuffix(buf.String(), "\n")}},
	}
}

func errToolResult(msg string) toolCallResult {
	return toolCallResult{
		Content: []toolContent{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func isPDFPath(p string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimSpace(p)), ".pdf")
}

func resolveIncludeImagePages(reqStart, reqEnd, respStart, respEnd, pageCount int) []int {
	s, e := reqStart, reqEnd
	if s == 0 && e == 0 {
		s, e = respStart, respEnd
	}
	if s == 0 && e == 0 {
		if pageCount > 0 {
			s = 1
			e = min(2, pageCount)
		} else {
			return nil
		}
	}
	if s == 0 {
		s = 1
	}
	if e == 0 {
		e = s
	}
	if pageCount > 0 && e > pageCount {
		e = pageCount
	}
	if s > e || s <= 0 {
		return nil
	}
	out := make([]int, 0, e-s+1)
	for p := s; p <= e; p++ {
		out = append(out, p)
	}
	return out
}

func resolveLocalPDFPath(repoDir, relPath string) (string, bool) {
	if strings.TrimSpace(repoDir) == "" {
		return "", false
	}
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", false
	}
	norm := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(trimmed, `\`, "/")))
	if norm == "." || norm == ".." || strings.HasPrefix(norm, "../") || strings.HasPrefix(norm, "/") {
		return "", false
	}
	realRoot, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		return "", false
	}
	cand := filepath.Join(realRoot, filepath.FromSlash(norm))
	realCand, err := filepath.EvalSymlinks(cand)
	if err != nil {
		return "", false
	}
	if realCand != realRoot && !strings.HasPrefix(realCand, realRoot+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Stat(realCand)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return realCand, true
}

func lookupIndexedFileSHA256(st *store.Store, normPath string) string {
	if st == nil || st.RepoFilesMeta == nil || strings.TrimSpace(normPath) == "" {
		return ""
	}
	raw, err := doccodec.GetJSON(st.RepoFilesMeta, []byte(store.EncodeParentID(normPath)))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var sha string
	var scratch []byte
	_ = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "sha256" {
			sha, _ = jsoncodec.String(val, dt, &scratch)
		}
		return nil
	})
	return strings.TrimSpace(sha)
}

func readBoundedPDFWithSHA256(path string, maxBytes int64) ([]byte, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()
	var raw []byte
	if maxBytes > 0 {
		raw, err = io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, "", err
		}
		if int64(len(raw)) > maxBytes {
			return nil, "", fmt.Errorf("local PDF exceeds max_doc_bytes (%d)", maxBytes)
		}
	} else {
		raw, err = io.ReadAll(f)
		if err != nil {
			return nil, "", err
		}
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}

// ServeHTTP implements Streamable HTTP MCP transport on POST /mcp and
// low-resource Server-Sent Events push delivery on GET /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept, Last-Event-ID, Mcp-Session-Id, X-Agent-Id, X-Session-Id, X-Conversation-Id, X-Agent-Host, X-Client-Name, X-Client-Version, X-Harness, X-Model, X-TreeDB-Code-Only, X-TreeDB-Profile, X-TreeDB-Trace-ID, traceparent")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == http.MethodGet {
		s.serveMCPSSE(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed; use POST /mcp with JSON-RPC 2.0 or GET /mcp for SSE push", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body exceeds 4 MiB limit", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		resp := rpcResponse{JSONRPC: "2.0", ID: jsoncodec.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "empty request body"}}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = jsoncodec.NewEncoder(w).Encode(resp)
		return
	}
	reqCtx := r.Context()
	if rawProf := strings.TrimSpace(r.Header.Get("X-TreeDB-Profile")); rawProf != "" {
		normProf, pErr := NormalizeProfile(rawProf)
		if pErr != nil {
			http.Error(w, pErr.Error(), http.StatusBadRequest)
			return
		}
		if normProf != ProfileFull {
			reqCtx = withProfile(reqCtx, normProf)
		}
	} else if rawProf := strings.TrimSpace(r.URL.Query().Get("profile")); rawProf != "" {
		normProf, pErr := NormalizeProfile(rawProf)
		if pErr != nil {
			http.Error(w, pErr.Error(), http.StatusBadRequest)
			return
		}
		if normProf != ProfileFull {
			reqCtx = withProfile(reqCtx, normProf)
		}
	} else if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-TreeDB-Code-Only")), "1") ||
		strings.EqualFold(strings.TrimSpace(r.Header.Get("X-TreeDB-Code-Only")), "true") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("code_only")), "1") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("code_only")), "true") {
		reqCtx = withCodeOnly(reqCtx, true)
	}
	mcpSess := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	assignedSess := ""
	if decodeRPCMethodPeek(body) == "initialize" && mcpSess == "" {
		mcpSess = newMCPSessionID()
		assignedSess = mcpSess
	}
	if mcpSess != "" {
		reqCtx = context.WithValue(reqCtx, mcpSessionIDContextKey{}, mcpSess)
	}
	aid := strings.TrimSpace(r.Header.Get("X-Agent-Id"))
	sid := strings.TrimSpace(r.Header.Get("X-Session-Id"))
	if sid == "" {
		sid = strings.TrimSpace(r.Header.Get("X-Conversation-Id"))
	}
	if sid == "" {
		sid = mcpSess
	}
	hst := strings.TrimSpace(r.Header.Get("X-Agent-Host"))
	cname := strings.TrimSpace(r.Header.Get("X-Client-Name"))
	cver := strings.TrimSpace(r.Header.Get("X-Client-Version"))
	ua := strings.TrimSpace(r.Header.Get("User-Agent"))
	harness := strings.TrimSpace(r.Header.Get("X-Harness"))
	model := strings.TrimSpace(r.Header.Get("X-Model"))
	traceID, parentSpanID := parseIncomingTraceCorrelation(r.Header.Get("X-TreeDB-Trace-ID"), r.Header.Get("traceparent"))
	meta := requestAgentMeta{
		AgentID:            aid,
		SessionID:          sid,
		TransportSessionID: mcpSess,
		Host:               hst,
		ClientName:         cname,
		ClientVersion:      cver,
		Harness:            harness,
		UserAgent:          ua,
		Model:              model,
		TraceID:            traceID,
		ParentSpanID:       parentSpanID,
	}
	reqCtx = context.WithValue(reqCtx, reqMetaContextKey{}, meta)
	if mcpSess != "" {
		s.bindSessionAgent(mcpSess, meta)
	} else if sid != "" && aid != "" {
		s.rebindExistingSessionPushUnlocked(sid, aid, hst)
	}
	reqCtx, deliveryCommitter := withPendingDeliveryCommitter(reqCtx)
	defer deliveryCommitter.Rollback()
	resp, err := s.HandleMessage(reqCtx, body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if assignedSess != "" {
		w.Header().Set("Mcp-Session-Id", assignedSess)
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
	}
	if len(resp) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if reqCtx.Err() != nil {
		return
	}
	if _, wErr := w.Write(resp); wErr != nil {
		return
	}
	if _, wErr := w.Write([]byte("\n")); wErr != nil {
		return
	}
	if f, ok := w.(interface{ Flush() error }); ok {
		if fErr := f.Flush(); fErr != nil {
			return
		}
	} else if fErr := http.NewResponseController(w).Flush(); fErr != nil && !errors.Is(fErr, http.ErrNotSupported) {
		return
	}
	deliveryCommitter.Commit()
}

// ServeStdio serves newline-delimited MCP JSON-RPC directly from in to out.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		msgCtx, deliveryCommitter := withPendingDeliveryCommitter(ctx)
		resp, err := s.HandleMessage(msgCtx, line)
		if err != nil {
			deliveryCommitter.Rollback()
			return err
		}
		if len(resp) == 0 {
			deliveryCommitter.Rollback()
			continue
		}
		if msgCtx.Err() != nil {
			deliveryCommitter.Rollback()
			return msgCtx.Err()
		}
		if _, err := out.Write(append(resp, '\n')); err != nil {
			deliveryCommitter.Rollback()
			return err
		}
		deliveryCommitter.Commit()
	}
	return scanner.Err()
}

// RunStdioProxy forwards newline-delimited MCP JSON-RPC requests on in to a
// running daemon over sockPath (auto-starting it via autoStartArgs if needed).
func RunStdioProxy(ctx context.Context, sockPath string, autoStartArgs []string, in io.Reader, out io.Writer) error {
	return RunStdioProxyWithProfile(ctx, sockPath, autoStartArgs, in, out, ProfileFull)
}

func RunStdioProxyWithCodeOnly(ctx context.Context, sockPath string, autoStartArgs []string, in io.Reader, out io.Writer, codeOnly bool) error {
	profile := ProfileFull
	if codeOnly {
		profile = ProfileCode
	}
	return RunStdioProxyWithProfile(ctx, sockPath, autoStartArgs, in, out, profile)
}

func RunStdioProxyWithProfile(ctx context.Context, sockPath string, autoStartArgs []string, in io.Reader, out io.Writer, profile string) error {
	normProfile, err := NormalizeProfile(profile)
	if err != nil {
		return err
	}
	if err := ensureDaemonSocket(ctx, sockPath, autoStartArgs); err != nil {
		return err
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "unix", sockPath)
			},
		},
		Timeout: 120 * time.Second,
	}

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/mcp", bytes.NewReader(line))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if normProfile != ProfileFull {
			req.Header.Set("X-TreeDB-Profile", normProfile)
		}
		if normProfile == ProfileCode {
			req.Header.Set("X-TreeDB-Code-Only", "1")
		}
		writeProxyErr := func(msg string) error {
			id, idErr := decodeRPCIDPeek(line)
			if idErr == nil && len(bytes.TrimSpace(id)) == 0 {
				return nil // notification
			}
			if len(bytes.TrimSpace(id)) == 0 {
				id = jsoncodec.RawMessage("null")
			}
			b, _ := jsoncodec.Marshal(rpcResponse{
				JSONRPC: "2.0",
				ID:      id,
				Error:   &rpcError{Code: -32000, Message: msg},
			})
			_, wErr := out.Write(append(b, '\n'))
			return wErr
		}
		resp, err := client.Do(req)
		if err != nil {
			if wErr := writeProxyErr(fmt.Sprintf("daemon proxy error: %v", err)); wErr != nil {
				return wErr
			}
			continue
		}
		respBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			if wErr := writeProxyErr(fmt.Sprintf("read daemon response: %v", readErr)); wErr != nil {
				return wErr
			}
			continue
		}
		if resp.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(respBody)) == 0 {
			continue
		}
		if resp.StatusCode >= 400 {
			if wErr := writeProxyErr(fmt.Sprintf("daemon returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))); wErr != nil {
				return wErr
			}
			continue
		}
		trimmed := bytes.TrimSpace(respBody)
		if _, err := out.Write(append(trimmed, '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

const (
	daemonAutoStartTimeout          = 15 * time.Second
	daemonAutoStartPollInterval     = 150 * time.Millisecond
	daemonAutoStartLockPollInterval = 25 * time.Millisecond
	daemonNoAutoStartBusyWait       = 500 * time.Millisecond
	daemonAutoStartLogTailBytes     = 2048
)

func canonicalizeSocketPath(sockPath string) string {
	p := config.CanonicalPath(sockPath)
	if p == "" {
		p = filepath.Clean(sockPath)
	}
	// Resolve the longest existing ancestor and re-append missing trailing
	// components without creating directories (keeps --no-autostart read-only).
	var missing []string
	cur := p
	for {
		if realPath, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				realPath = filepath.Join(realPath, missing[i])
			}
			return filepath.Clean(realPath)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func daemonAutoStartBasePath(sockPath string) string {
	canon := canonicalizeSocketPath(sockPath)
	base := filepath.Base(canon)
	dir := filepath.Dir(canon)
	// For normal socket basenames (".<base>.autostart.lock" <= 255 bytes), use
	// the full basename directly without hashing so the OS filesystem handles
	// case-insensitivity (APFS), Unicode normalization, and bind mounts natively
	// while avoiding extension-stripping collisions.
	if len(base)+len(".autostart.lock")+1 <= 255 {
		return filepath.Join(dir, "."+base)
	}
	// Long basenames (>239 bytes) fall back to a lowercase SHA-256 hash to stay
	// within NAME_MAX=255.
	sum := sha256.Sum256([]byte(strings.ToLower(base)))
	return filepath.Join(dir, ".autostart-"+hex.EncodeToString(sum[:6]))
}

func daemonAutoStartLogPath(sockPath string) string {
	return daemonAutoStartBasePath(sockPath) + ".autostart.log"
}

func daemonAutoStartLockPath(sockPath string) string {
	return daemonAutoStartBasePath(sockPath) + ".autostart.lock"
}

func openDaemonAutoStartLog(logPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return nil, err
	}
	return openAutoStartLogFile(logPath)
}

// acquireDaemonAutoStartLock serializes auto-start attempts per socket path so
// concurrent MCP clients do not race opening the store or truncating the
// startup log before the owning daemon finishes initialization or its starter
// finishes reading the failure log tail. The lock file is intentionally never
// unlinked so mutual exclusion holds across concurrent waiters.
type daemonReadinessProbe int

const (
	daemonProbeBusy daemonReadinessProbe = iota
	daemonProbeNotReady
	daemonProbeReady
)

func probeDaemonReady(sockPath, lockPath string) (daemonReadinessProbe, error) {
	acquired, ok, err := withAutoStartReadLock(lockPath, func() bool {
		return canDialUnix(sockPath)
	})
	if err != nil {
		return daemonProbeBusy, err
	}
	if !acquired {
		return daemonProbeBusy, nil
	}
	if ok {
		return daemonProbeReady, nil
	}
	return daemonProbeNotReady, nil
}

func acquireDaemonAutoStartLock(ctx context.Context, lockPath, sockPath, logPath string, deadline time.Time) (*os.File, bool, error) {
	return acquireDaemonAutoStartLockWithProbe(ctx, lockPath, sockPath, logPath, deadline, probeDaemonReady)
}

func acquireDaemonAutoStartLockWithProbe(
	ctx context.Context,
	lockPath, sockPath, logPath string,
	deadline time.Time,
	probeFn func(sockPath, lockPath string) (daemonReadinessProbe, error),
) (*os.File, bool, error) {
	return acquireDaemonAutoStartLockWithHooks(ctx, lockPath, sockPath, logPath, deadline, probeFn, tryFlockExclusive)
}

func acquireDaemonAutoStartLockWithHooks(
	ctx context.Context,
	lockPath, sockPath, logPath string,
	deadline time.Time,
	probeFn func(sockPath, lockPath string) (daemonReadinessProbe, error),
	tryLockExFn func(f *os.File) (acquired bool, retryable bool, err error),
) (*os.File, bool, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, false, fmt.Errorf("create daemon auto-start lock dir for %s: %w", lockPath, err)
	}
	f, err := openAutoStartLockFile(lockPath, true)
	if err != nil {
		return nil, false, fmt.Errorf("open daemon auto-start lock %s: %w", lockPath, err)
	}

	ticker := time.NewTicker(daemonAutoStartLockPollInterval)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			_ = f.Close()
			prefix := "canceled waiting for auto-started daemon"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				prefix = "timed out waiting for auto-started daemon"
			}
			return nil, false, formatDaemonAutoStartPreLaunchErr(prefix, sockPath, logPath, ctx.Err())
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, false, formatDaemonAutoStartPreLaunchErr("timed out waiting for auto-started daemon", sockPath, logPath, nil)
		}

		// Always probe readiness under LOCK_SH before attempting LOCK_EX,
		// including on the initial attempt, so a booting daemon releasing
		// LOCK_EX right after a busy probe can never let a waiter transiently
		// take LOCK_EX and block --no-autostart clients.
		probe, probeErr := probeFn(sockPath, lockPath)
		if probeErr != nil {
			_ = f.Close()
			return nil, false, probeErr
		}
		if probe == daemonProbeReady {
			_ = f.Close()
			return nil, true, nil
		}
		if probe == daemonProbeNotReady {
			// Never accept canDialUnix while another OFD holds the startup lock:
			// MultiDaemon binds the Unix socket before TLS setup finishes, and a
			// dying child's parent reads the failure log tail before unlocking.
			acquired, retryable, flockErr := tryLockExFn(f)
			if acquired {
				return f, false, nil
			}
			if !retryable {
				_ = f.Close()
				// Fail closed rather than proceeding without startup serialization,
				// which would allow concurrent callers to truncate the shared log
				// or bypass the inherited readiness lock.
				return nil, false, fmt.Errorf("acquire daemon auto-start lock %s: %w", lockPath, flockErr)
			}
		}

		select {
		case <-ctx.Done():
			_ = f.Close()
			prefix := "canceled waiting for auto-started daemon"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				prefix = "timed out waiting for auto-started daemon"
			}
			return nil, false, formatDaemonAutoStartPreLaunchErr(prefix, sockPath, logPath, ctx.Err())
		case <-ticker.C:
		}
	}
}

func daemonReady(sockPath, lockPath string, requireUnlocked bool) (bool, error) {
	if !requireUnlocked {
		return canDialUnix(sockPath), nil
	}
	_, ok, err := withAutoStartReadLock(lockPath, func() bool {
		return canDialUnix(sockPath)
	})
	return ok, err
}

func releaseDaemonAutoStartLock(f *os.File) {
	if f == nil {
		return
	}
	unlockFlock(f)
	_ = f.Close()
}

func readLogTailFromFile(f *os.File, maxBytes int) string {
	if f == nil || maxBytes <= 0 {
		return ""
	}
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 || !info.Mode().IsRegular() {
		return ""
	}
	size := info.Size()
	readLen := int64(maxBytes)
	offset := int64(0)
	truncated := false
	if size > readLen {
		offset = size - readLen
		truncated = true
	} else {
		readLen = size
	}
	buf := make([]byte, readLen)
	n, err := f.ReadAt(buf, offset)
	if n <= 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return ""
	}
	buf = buf[:n]
	if truncated {
		if nl := bytes.IndexByte(buf, '\n'); nl >= 0 && nl < len(buf)-1 {
			buf = buf[nl+1:]
		}
	}
	return strings.TrimSpace(string(buf))
}

func daemonAutoStartCtxPrefix(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out waiting for auto-started daemon"
	}
	return "canceled waiting for auto-started daemon"
}

func formatDaemonAutoStartPreLaunchErr(prefix, sockPath, logPath string, cause error) error {
	if cause != nil {
		return fmt.Errorf("%s on %s (%w) (log: %s)", prefix, sockPath, cause, logPath)
	}
	return fmt.Errorf("%s on %s (log: %s)", prefix, sockPath, logPath)
}

func formatDaemonAutoStartErr(prefix, sockPath, logPath string, logFile *os.File, logOpenErr, cause error) error {
	tail := ""
	if logOpenErr == nil {
		tail = readLogTailFromFile(logFile, daemonAutoStartLogTailBytes)
	}
	var logNote string
	if logOpenErr != nil {
		logNote = fmt.Sprintf("log unavailable: %v", logOpenErr)
	} else {
		logNote = fmt.Sprintf("log: %s", logPath)
	}
	if cause != nil {
		if tail != "" {
			return fmt.Errorf("%s on %s (%w): %s (%s)", prefix, sockPath, cause, tail, logNote)
		}
		return fmt.Errorf("%s on %s (%w) (%s)", prefix, sockPath, cause, logNote)
	}
	if tail != "" {
		return fmt.Errorf("%s on %s: %s (%s)", prefix, sockPath, tail, logNote)
	}
	return fmt.Errorf("%s on %s (%s)", prefix, sockPath, logNote)
}

func waitNoAutoStartSocket(
	ctx context.Context,
	sockPath, lockPath string,
	waitTimeout time.Duration,
	probeFn func(sockPath, lockPath string) (daemonReadinessProbe, error),
) error {
	deadline := time.Now().Add(waitTimeout)
	var ticker *time.Ticker
	defer func() {
		if ticker != nil {
			ticker.Stop()
		}
	}()
	for {
		probe, err := probeFn(sockPath, lockPath)
		if err != nil {
			return err
		}
		switch probe {
		case daemonProbeReady:
			return nil
		case daemonProbeNotReady:
			return fmt.Errorf("daemon socket %q is not listening (start `treedb-repo-mcp daemon` first)", sockPath)
		}
		// daemonProbeBusy: briefly retry under LOCK_SH so a transient LOCK_EX
		// recheck on an already-ready daemon does not cause a false failure.
		if ctx.Err() != nil {
			return formatDaemonAutoStartPreLaunchErr(daemonAutoStartCtxPrefix(ctx.Err()), sockPath, daemonAutoStartLogPath(sockPath), ctx.Err())
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("daemon socket %q is not listening (start `treedb-repo-mcp daemon` first)", sockPath)
		}
		if ticker == nil {
			ticker = time.NewTicker(daemonAutoStartLockPollInterval)
		}
		select {
		case <-ctx.Done():
			return formatDaemonAutoStartPreLaunchErr(daemonAutoStartCtxPrefix(ctx.Err()), sockPath, daemonAutoStartLogPath(sockPath), ctx.Err())
		case <-ticker.C:
		}
	}
}

func ensureDaemonSocket(ctx context.Context, sockPath string, autoStartArgs []string) error {
	lockPath := daemonAutoStartLockPath(sockPath)
	if len(autoStartArgs) == 0 {
		return waitNoAutoStartSocket(ctx, sockPath, lockPath, daemonNoAutoStartBusyWait, probeDaemonReady)
	}
	ready, err := daemonReady(sockPath, lockPath, true)
	if err != nil {
		return err
	}
	if ready {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable for daemon auto-start: %w", err)
	}
	return ensureDaemonSocketWithTimeout(ctx, sockPath, exe, autoStartArgs, daemonAutoStartTimeout)
}

func ensureDaemonSocketWithTimeout(ctx context.Context, sockPath, exe string, autoStartArgs []string, timeout time.Duration) error {
	return ensureDaemonSocketWithHooks(ctx, sockPath, exe, autoStartArgs, timeout, canDialUnix)
}

func ensureDaemonSocketWithHooks(ctx context.Context, sockPath, exe string, autoStartArgs []string, timeout time.Duration, dialFn func(string) bool) error {
	deadline := time.Now().Add(timeout)
	logPath := daemonAutoStartLogPath(sockPath)
	lockPath := daemonAutoStartLockPath(sockPath)

	lockFile, alreadyReady, err := acquireDaemonAutoStartLock(ctx, lockPath, sockPath, logPath, deadline)
	if err != nil {
		return err
	}
	if alreadyReady {
		return nil
	}
	keepLockOnReturn := false
	if lockFile != nil {
		defer func() {
			if keepLockOnReturn {
				// Close parent's fd WITHOUT LOCK_UN so the still-booting child's
				// inherited OFD keeps the flock held until DetachAutoStartStartupLog
				// unlocks it or the child exits (or on success, after child unlocked).
				_ = lockFile.Close()
				return
			}
			releaseDaemonAutoStartLock(lockFile)
		}()
	}
	// Re-check socket readiness now that we exclusively hold the startup lock
	// (no other starter or booting daemon holds it).
	if dialFn(sockPath) {
		return nil
	}
	if ctx.Err() != nil {
		return formatDaemonAutoStartPreLaunchErr(daemonAutoStartCtxPrefix(ctx.Err()), sockPath, logPath, ctx.Err())
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return formatDaemonAutoStartPreLaunchErr("timed out waiting for auto-started daemon", sockPath, logPath, nil)
	}

	logFile, logOpenErr := openDaemonAutoStartLog(logPath)
	if logFile != nil {
		// Retain logFile open until startup resolves so formatDaemonAutoStartErr
		// reads via ReadAt from this exact inode instead of reopening logPath
		// (which could have been swapped with a FIFO or another file).
		defer func() {
			_ = logFile.Close()
		}()
	}
	// Recheck ctx and deadline after log setup before launching the child.
	if ctx.Err() != nil {
		return formatDaemonAutoStartPreLaunchErr(daemonAutoStartCtxPrefix(ctx.Err()), sockPath, logPath, ctx.Err())
	}
	remaining = time.Until(deadline)
	if remaining <= 0 {
		return formatDaemonAutoStartPreLaunchErr("timed out waiting for auto-started daemon", sockPath, logPath, nil)
	}

	cmd := exec.Command(exe, autoStartArgs...)
	cmd.Stdin = nil
	cmd.Env = append(os.Environ(), daemon.AutoStartStartupLogEnv+"=1")
	attachedLock := attachAutoStartLockFD(cmd, lockFile)
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		if logOpenErr != nil {
			return fmt.Errorf("auto-start daemon (log unavailable: %v): %w", logOpenErr, err)
		}
		return fmt.Errorf("auto-start daemon (log: %s): %w", logPath, err)
	}

	// Retain lockFile open until the polling loop resolves:
	// - On early exit: parent's OFD keeps LOCK_EX held while reading the log tail,
	//   then defer calls LOCK_UN + Close() so waiting callers cannot truncate it early.
	// - On timeout/cancel: defer closes parent's fd WITHOUT LOCK_UN so the running
	//   child keeps LOCK_EX until it calls DetachAutoStartStartupLog() or exits.
	// - On ready: daemonReady only returns true once the child has unlocked OFD
	//   (via DetachAutoStartStartupLog) AND the socket is dialable.
	// Reap asynchronously so early daemon exit aborts polling immediately.
	// Do not call cmd.Process.Release() once cmd.Wait() is running; with
	// Setsid set, a healthy daemon survives proxy exit and is reparented to PID 1.
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()

	pollTicker := time.NewTicker(daemonAutoStartPollInterval)
	defer pollTicker.Stop()
	deadlineTimer := time.NewTimer(remaining)
	defer deadlineTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			if ready, _ := daemonReady(sockPath, lockPath, attachedLock); ready {
				if attachedLock {
					keepLockOnReturn = true
				}
				return nil
			}
			err := formatDaemonAutoStartErr(daemonAutoStartCtxPrefix(ctx.Err()), sockPath, logPath, logFile, logOpenErr, ctx.Err())
			if attachedLock {
				keepLockOnReturn = true
			}
			return err
		case waitErr := <-exitCh:
			// The child has already exited, so check dialFn directly while
			// still holding LOCK_EX (withAutoStartReadLock would block on our own
			// exclusive lock). This succeeds if an independent listener came up.
			if dialFn(sockPath) {
				return nil
			}
			prefix := "auto-started daemon exited before listening"
			if waitErr == nil {
				prefix = "auto-started daemon exited with status 0 before listening"
			}
			return formatDaemonAutoStartErr(prefix, sockPath, logPath, logFile, logOpenErr, waitErr)
		case <-deadlineTimer.C:
			if ready, _ := daemonReady(sockPath, lockPath, attachedLock); ready {
				if attachedLock {
					keepLockOnReturn = true
				}
				return nil
			}
			err := formatDaemonAutoStartErr("timed out waiting for auto-started daemon", sockPath, logPath, logFile, logOpenErr, nil)
			if attachedLock {
				keepLockOnReturn = true
			}
			return err
		case <-pollTicker.C:
			ready, readyErr := daemonReady(sockPath, lockPath, attachedLock)
			if readyErr != nil {
				if attachedLock {
					keepLockOnReturn = true
				}
				return readyErr
			}
			if ready {
				if attachedLock {
					keepLockOnReturn = true
				}
				return nil
			}
		}
	}
}

func canDialUnix(sockPath string) bool {
	c, err := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func toolDefinitions(hasEmbedder, memoryOnly bool, profile string, multiMode bool) []toolDefinition {
	modeDesc := "Mode (default: lexical; hybrid/vector require configured embeddings)."
	searchDesc := "Unified search across repo code/docs and GitHub."
	if hasEmbedder {
		modeDesc = "Mode (default: hybrid; lexical/hybrid/vector available)."
		searchDesc = "Unified hybrid/lexical/vector search across repo code/docs and GitHub."
	}
	readOnlyAnn := &toolAnnotations{
		ReadOnlyHint:    boolPtr(true),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
	activityAnn := &toolAnnotations{
		ReadOnlyHint:    boolPtr(false),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
	localWriteAnn := &toolAnnotations{
		ReadOnlyHint:    boolPtr(false),
		DestructiveHint: boolPtr(false),
		OpenWorldHint:   boolPtr(false),
	}
	networkAdminAnn := &toolAnnotations{
		ReadOnlyHint:    boolPtr(false),
		DestructiveHint: boolPtr(false),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(true),
	}
	destructiveAdminAnn := &toolAnnotations{
		ReadOnlyHint:    boolPtr(false),
		DestructiveHint: boolPtr(true),
		IdempotentHint:  boolPtr(true),
		OpenWorldHint:   boolPtr(false),
	}
	all := []toolDefinition{
		{
			Name:        "list_repos",
			Description: "List mounted repos with SHA, lag, symbols, disk, and health.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "register_repo",
			Description: "Clone/mount a GitHub repo or local path/corpus into the live multi-repo daemon.",
			Annotations: networkAdminAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"github_repo":        map[string]any{"type": "string", "description": "GitHub slug owner/repo."},
					"path":               map[string]any{"type": "string", "description": "Local dir path."},
					"name":               map[string]any{"type": "string"},
					"aliases":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"include_extensions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"source_kind":        map[string]any{"type": "string", "enum": []string{"git_repo", "corpus"}},
					"index_pdfs":         map[string]any{"type": "boolean"},
					"index_rich_docs":    map[string]any{"type": "boolean"},
					"max_doc_bytes":      map[string]any{"type": "integer"},
					"pdf_ocr":            map[string]any{"type": "string", "enum": []string{"auto", "all", "off"}},
					"pinned":             map[string]any{"type": "boolean", "description": "Pin against idle eviction (default: false)."},
					"sync_github":        map[string]any{"type": "boolean", "description": "Index/poll GitHub issues/PRs (default: true when pinned=true, false when pinned=false)."},
					"disable_github":     map[string]any{"type": "boolean", "description": "Legacy inverse of sync_github."},
					"added_by":           map[string]any{"type": "string"},
					"wait_lexical_sec":   map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "remove_repo",
			Description: "Unmount a repo from the live multi-repo daemon and optionally delete its data.",
			Annotations: destructiveAdminAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":        map[string]any{"type": "string", "description": "Repo name."},
					"force":       map[string]any{"type": "boolean", "description": "Allow removing pinned repo."},
					"delete_data": map[string]any{"type": "boolean", "description": "Delete managed index and mirror."},
				},
				"required": []string{"repo"},
			},
		},
		{
			Name:        "register_turn",
			Description: "Record turn & presence for /dashboard. Pass lane+current_work when working; work_summary+next_steps when done/idle/blocked.",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_id":      map[string]any{"type": "string"},
					"session_id":    map[string]any{"type": "string"},
					"host":          map[string]any{"type": "string"},
					"repo":          map[string]any{"type": "string"},
					"task_ref":      map[string]any{"type": "string"},
					"branch":        map[string]any{"type": "string"},
					"head_sha":      map[string]any{"type": "string"},
					"status":        map[string]any{"type": "string", "enum": []string{"working", "blocked", "done", "failed", "idle"}},
					"lane":          map[string]any{"type": "string", "description": "Ownership lane (sticky)."},
					"current_work":  map[string]any{"type": "string", "description": "1-line active work."},
					"work_summary":  map[string]any{"type": "string", "description": "Completed outcomes."},
					"next_steps":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"summary":       map[string]any{"type": "string"},
					"tools_used":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"files_touched": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"next_action":   map[string]any{"type": "string"},
				},
				"required": []string{"agent_id", "session_id"},
			},
		},
		{
			Name:        "batch_query",
			Description: "Run 1..16 heterogeneous read-only queries in parallel with shared repo/repos/ref defaults and per-subquery timings.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":  map[string]any{"type": "string"},
					"repos": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":   map[string]any{"type": "string"},
					"queries": map[string]any{
						"type":     "array",
						"minItems": 1,
						"maxItems": maxBatchQueries,
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":        map[string]any{"type": "string"},
								"tool":      map[string]any{"type": "string"},
								"arguments": map[string]any{"type": "object"},
							},
							"required": []string{"tool"},
						},
					},
				},
				"required": []string{"queries"},
			},
		},
		{
			Name:        "search",
			Description: searchDesc,
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":              map[string]any{"type": "string"},
					"repos":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":               map[string]any{"type": "string"},
					"query":             map[string]any{"type": "string"},
					"queries":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch queries (<=6)."},
					"sources":           map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"repo", "issues", "prs", "comments"}}},
					"mode":              map[string]any{"type": "string", "enum": []string{"lexical", "hybrid", "vector"}, "description": modeDesc},
					"vector_mode":       map[string]any{"type": "string", "enum": []string{"quantized_rerank", "exact"}},
					"operator":          map[string]any{"type": "string", "enum": []string{"or", "and"}},
					"query_mode":        map[string]any{"type": "string", "enum": []string{"literal", "boolean"}},
					"fuzzy":             map[string]any{"type": "string", "enum": []string{"auto", "off", "variants"}},
					"exclude_bots":      map[string]any{"type": "boolean"},
					"author":            map[string]any{"type": "string"},
					"page_min":          map[string]any{"type": "integer"},
					"page_max":          map[string]any{"type": "integer"},
					"top_k":             map[string]any{"type": "integer"},
					"max_per_parent":    map[string]any{"type": "integer"},
					"response_mode":     map[string]any{"type": "string", "enum": []string{"locations", "compact", "passage", "chunk"}},
					"max_passage_runes": map[string]any{"type": "integer"},
					"dedupe_content":    map[string]any{"type": "boolean"},
					"explain":           map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "search_code",
			Description: "Search repo code/docs, or omit query to list matched files.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string"},
					"repos":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":                 map[string]any{"type": "string"},
					"query":               map[string]any{"type": "string"},
					"queries":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch queries (<=6)."},
					"mode":                map[string]any{"type": "string", "enum": []string{"lexical", "hybrid", "vector"}, "description": modeDesc},
					"vector_mode":         map[string]any{"type": "string", "enum": []string{"quantized_rerank", "exact"}},
					"operator":            map[string]any{"type": "string", "enum": []string{"or", "and"}},
					"query_mode":          map[string]any{"type": "string", "enum": []string{"literal", "boolean"}},
					"fuzzy":               map[string]any{"type": "string", "enum": []string{"auto", "off", "variants"}},
					"top_dir":             map[string]any{"type": "string"},
					"sub_dir":             map[string]any{"type": "string"},
					"ext":                 map[string]any{"type": "string"},
					"lang":                map[string]any{"type": "string"},
					"path":                map[string]any{"type": "string"},
					"path_prefix":         map[string]any{"type": "string"},
					"path_glob":           map[string]any{"type": "string"},
					"exclude_tests":       map[string]any{"type": "boolean"},
					"author":              map[string]any{"type": "string"},
					"page_min":            map[string]any{"type": "integer"},
					"page_max":            map[string]any{"type": "integer"},
					"top_k":               map[string]any{"type": "integer"},
					"max_chunks_per_file": map[string]any{"type": "integer"},
					"response_mode":       map[string]any{"type": "string", "enum": []string{"locations", "compact", "passage", "chunk"}},
					"max_passage_runes":   map[string]any{"type": "integer"},
					"dedupe_content":      map[string]any{"type": "boolean"},
					"explain":             map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "search_github",
			Description: "Search or filter GitHub issues/PRs/reviews/comments (omit query with filters to list).",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":              map[string]any{"type": "string"},
					"repos":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"query":             map[string]any{"type": "string"},
					"scope":             map[string]any{"type": "string", "enum": []string{"all", "issues", "prs", "comments"}},
					"mode":              map[string]any{"type": "string", "enum": []string{"lexical", "hybrid", "vector"}, "description": modeDesc},
					"vector_mode":       map[string]any{"type": "string", "enum": []string{"quantized_rerank", "exact"}},
					"operator":          map[string]any{"type": "string", "enum": []string{"or", "and"}},
					"query_mode":        map[string]any{"type": "string", "enum": []string{"literal", "boolean"}},
					"fuzzy":             map[string]any{"type": "string", "enum": []string{"auto", "off", "variants"}},
					"state":             map[string]any{"type": "string", "enum": []string{"open", "closed", "merged"}},
					"author":            map[string]any{"type": "string"},
					"exclude_bots":      map[string]any{"type": "boolean"},
					"label":             map[string]any{"type": "string"},
					"comment_kind":      map[string]any{"type": "string", "enum": []string{"issue_comment", "review", "review_comment"}},
					"number_min":        map[string]any{"type": "integer"},
					"number_max":        map[string]any{"type": "integer"},
					"updated_after":     map[string]any{"type": "string"},
					"updated_before":    map[string]any{"type": "string"},
					"top_k":             map[string]any{"type": "integer"},
					"max_per_thread":    map[string]any{"type": "integer"},
					"response_mode":     map[string]any{"type": "string", "enum": []string{"compact", "passage", "chunk"}},
					"max_passage_runes": map[string]any{"type": "integer"},
					"explain":           map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "list_github_open",
			Description: "List GitHub issues/PRs directly from TreeDB secondary indexes (optional single-flight refresh via max_age_sec).",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                 map[string]any{"type": "string"},
					"repos":                map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"scope":                map[string]any{"type": "string", "enum": []string{"all", "issues", "prs"}},
					"state":                map[string]any{"type": "string", "enum": []string{"open", "closed", "merged", "all"}},
					"label":                map[string]any{"type": "string"},
					"author":               map[string]any{"type": "string"},
					"exclude_bots":         map[string]any{"type": "boolean"},
					"number_min":           map[string]any{"type": "integer"},
					"number_max":           map[string]any{"type": "integer"},
					"updated_after":        map[string]any{"type": "string"},
					"updated_before":       map[string]any{"type": "string"},
					"limit":                map[string]any{"type": "integer"},
					"include_body_preview": map[string]any{"type": "boolean"},
					"max_age_sec":          map[string]any{"type": "integer", "description": "Single-flight GitHub refresh if cache older than N sec."},
				},
			},
		},
		{
			Name:        "phrase_search",
			Description: "Exact/proximity phrase search (single or batch phrases).",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":              map[string]any{"type": "string"},
					"repos":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":               map[string]any{"type": "string", "description": "Git ref/SHA."},
					"phrase":            map[string]any{"type": "string"},
					"phrases":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch phrases (<=6)."},
					"slop":              map[string]any{"type": "integer", "description": "Max token gap (0=exact)."},
					"collection":        map[string]any{"type": "string", "enum": []string{"repo", "gh_items", "gh_comments"}},
					"top_dir":           map[string]any{"type": "string"},
					"ext":               map[string]any{"type": "string"},
					"exclude_bots":      map[string]any{"type": "boolean"},
					"exclude_tests":     map[string]any{"type": "boolean"},
					"state":             map[string]any{"type": "string", "enum": []string{"open", "closed", "merged"}},
					"body_only":         map[string]any{"type": "boolean"},
					"exact_literal":     map[string]any{"type": "boolean"},
					"dedupe_content":    map[string]any{"type": "boolean"},
					"top_k":             map[string]any{"type": "integer", "description": "Max hits (default: 20)."},
					"max_per_parent":    map[string]any{"type": "integer"},
					"response_mode":     map[string]any{"type": "string", "enum": []string{"locations", "compact", "passage", "chunk"}, "description": "Default: locations."},
					"max_passage_runes": map[string]any{"type": "integer"},
					"explain":           map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "find_symbol",
			Description: "AST symbol lookup (name/names) or file outlines (path/paths).",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":         map[string]any{"type": "string"},
					"repos":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":          map[string]any{"type": "string", "description": "Git ref/SHA."},
					"name":         map[string]any{"type": "string", "description": "Symbol name."},
					"names":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch names (<=10)."},
					"query":        map[string]any{"type": "string", "description": "Name alias."},
					"path":         map[string]any{"type": "string", "description": "File filter/outline."},
					"paths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch outline paths (<=24)."},
					"path_prefix":  map[string]any{"type": "string"},
					"kind":         map[string]any{"type": "string", "description": "func|method|struct|interface|class|type|const|var."},
					"lang":         map[string]any{"type": "string"},
					"top_dir":      map[string]any{"type": "string"},
					"defs_only":    map[string]any{"type": "boolean"},
					"include_body": map[string]any{"type": "boolean", "description": "Source body (<=80 lines)."},
					"top_k":        map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "code_graph",
			Description: "AST call graph & HTTP contracts: summary, call_tree, callers, callees, blast_radius, call_path, contracts.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":          map[string]any{"type": "string"},
					"repos":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":           map[string]any{"type": "string", "description": "Git ref/SHA."},
					"symbol":        map[string]any{"type": "string"},
					"symbols":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch call_tree roots (<=8)."},
					"name":          map[string]any{"type": "string", "description": "Symbol alias."},
					"query":         map[string]any{"type": "string", "description": "Symbol alias."},
					"target":        map[string]any{"type": "string", "description": "call_path target."},
					"path":          map[string]any{"type": "string"},
					"path_prefix":   map[string]any{"type": "string"},
					"method":        map[string]any{"type": "string"},
					"mode":          map[string]any{"type": "string", "enum": []string{"summary", "call_tree", "callers", "callees", "blast_radius", "impact", "call_path", "contracts"}},
					"depth":         map[string]any{"type": "integer"},
					"include_body":  map[string]any{"type": "boolean"},
					"include_tests": map[string]any{"type": "boolean"},
					"summary_only":  map[string]any{"type": "boolean"},
					"top_k":         map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "review_context",
			Description: "PR hunks, symbol deltas, callers, tests, memories and evidence. For 16 KiB views use full SHAs, then offset=next_offset with page_token.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                 map[string]any{"type": "string"},
					"view":                 map[string]any{"type": "string", "enum": []string{"outline", "hunks", "symbols", "callers", "tests", "memories", "evidence"}},
					"offset":               map[string]any{"type": "integer", "minimum": 0},
					"page_token":           map[string]any{"type": "string"},
					"base_ref":             map[string]any{"type": "string"},
					"ref":                  map[string]any{"type": "string"},
					"depth":                map[string]any{"type": "integer"},
					"max_symbols":          map[string]any{"type": "integer"},
					"max_callers":          map[string]any{"type": "integer"},
					"include_tests":        map[string]any{"type": "boolean"},
					"include_memory":       map[string]any{"type": "boolean"},
					"include_fleet_impact": map[string]any{"type": "boolean"},
					"max_memory_tokens":    map[string]any{"type": "integer"},
				},
				"required": []string{"ref"},
			},
		},
		{
			Name:        "doc_graph",
			Description: "Document citation graph: summary, citations, cited_by, path, okf.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":        map[string]any{"type": "string"},
					"mode":        map[string]any{"type": "string", "enum": []string{"summary", "citations", "cited_by", "path", "okf"}},
					"path":        map[string]any{"type": "string"},
					"target":      map[string]any{"type": "string", "description": "arXiv/DOI/RFC ID or path."},
					"target_path": map[string]any{"type": "string", "description": "path mode destination."},
					"depth":       map[string]any{"type": "integer"},
					"top_k":       map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "query_facts",
			Description: "Query structured facts (CSV/TSV/JSONL/XLSX/SQL) by scalar filters, numeric range, or text.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":       map[string]any{"type": "string"},
					"repos":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"query":      map[string]any{"type": "string"},
					"namespace":  map[string]any{"type": "string"},
					"source":     map[string]any{"type": "string"},
					"subject_id": map[string]any{"type": "string"},
					"attr":       map[string]any{"type": "string"},
					"value":      map[string]any{"type": "string"},
					"min_num":    map[string]any{"type": "number"},
					"max_num":    map[string]any{"type": "number"},
					"top_k":      map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "get_file_context",
			Description: "Fetch file lines/chunks, PDF outline/pages (+<=3 PNGs), or batch <=16 paths.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo": map[string]any{"type": "string"},
					"ref":  map[string]any{"type": "string"},
					"path": map[string]any{"type": "string"},
					"paths": map[string]any{
						"type":     "array",
						"maxItems": search.MaxFileContextBatch,
						"items": map[string]any{
							"oneOf": []map[string]any{
								{"type": "string"},
								{
									"type": "object",
									"properties": map[string]any{
										"path":          map[string]any{"type": "string"},
										"start_line":    map[string]any{"type": "integer"},
										"end_line":      map[string]any{"type": "integer"},
										"chunk_ordinal": map[string]any{"type": "integer"},
									},
									"required": []string{"path"},
								},
							},
						},
					},
					"chunk_ordinal": map[string]any{"type": "integer"},
					"start_line":    map[string]any{"type": "integer"},
					"end_line":      map[string]any{"type": "integer"},
					"start_page":    map[string]any{"type": "integer"},
					"end_page":      map[string]any{"type": "integer"},
					"outline":       map[string]any{"type": "boolean"},
					"include_image": map[string]any{"type": "boolean"},
					"full":          map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "get_github_thread",
			Description: "Reconstruct a GitHub issue/PR body and chronological comments/reviews.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":         map[string]any{"type": "string"},
					"number":       map[string]any{"type": "integer"},
					"exclude_bots": map[string]any{"type": "boolean"},
					"offset":       map[string]any{"type": "integer"},
					"limit":        map[string]any{"type": "integer"},
				},
				"required": []string{"number"},
			},
		},
		{
			Name:        "memory_retain",
			Description: "Persist a bi-temporal agent memory (fact/decision/gotcha/preference/procedure) in TreeDB.",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string", "description": "Repo name or \"global\"."},
					"namespace":           map[string]any{"type": "string"},
					"kind":                map[string]any{"type": "string", "enum": []string{"architecture", "invariant", "decision", "gotcha", "runbook", "preference", "fact", "procedure"}},
					"invariant_class":     map[string]any{"type": "string", "enum": memory.ValidInvariantClasses(), "description": "Optional class for kind=\"invariant\" records in the Living Invariant Twin."},
					"tier":                map[string]any{"type": "string", "enum": []string{"handoff", "episodic", "semantic", "procedural"}},
					"title":               map[string]any{"type": "string"},
					"body":                map[string]any{"type": "string"},
					"tags":                map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"linked_paths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"linked_symbols":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"entities":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"relations":           map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"src": map[string]any{"type": "string"}, "relation": map[string]any{"type": "string"}, "dst": map[string]any{"type": "string"}, "confidence": map[string]any{"type": "number"}, "valid_from": map[string]any{"type": "string"}, "valid_until": map[string]any{"type": "string"}}, "required": []string{"src", "relation", "dst"}}},
					"linked_commit_sha":   map[string]any{"type": "string"},
					"supersedes_id":       map[string]any{"type": "string"},
					"ttl_seconds":         map[string]any{"type": "integer"},
					"valid_from":          map[string]any{"type": "string"},
					"valid_until":         map[string]any{"type": "string"},
					"verification_status": map[string]any{"type": "string", "enum": []string{"unverified", "test_verified", "pr_merged", "owner_confirmed"}},
					"confidence":          map[string]any{"type": "number"},
					"source_turn_id":      map[string]any{"type": "string"},
					"source_agent_id":     map[string]any{"type": "string"},
					"dedupe_mode":         map[string]any{"type": "string", "enum": []string{"warn", "auto_supersede", "off"}},
				},
				"required": []string{"body"},
			},
		},
		{
			Name:        "memory_recall",
			Description: "Search/filter retained agent memories with bi-temporal as_of and git code-drift checks.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                      map[string]any{"type": "string"},
					"repos":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"query":                     map[string]any{"type": "string"},
					"mode":                      map[string]any{"type": "string", "enum": []string{"hybrid", "lexical", "vector"}},
					"namespace":                 map[string]any{"type": "string"},
					"kind":                      map[string]any{"type": "string", "enum": []string{"fact", "decision", "gotcha", "preference", "procedure"}},
					"tier":                      map[string]any{"type": "string", "enum": []string{"handoff", "episodic", "semantic", "procedural"}},
					"verification_status":       map[string]any{"type": "string", "enum": []string{"unverified", "test_verified", "pr_merged", "owner_confirmed"}},
					"min_confidence":            map[string]any{"type": "number"},
					"as_of":                     map[string]any{"type": "string"},
					"tag":                       map[string]any{"type": "string"},
					"linked_path":               map[string]any{"type": "string"},
					"linked_paths":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":                       map[string]any{"type": "string"},
					"include_inactive":          map[string]any{"type": "boolean"},
					"include_expired":           map[string]any{"type": "boolean"},
					"exclude_injection_flagged": map[string]any{"type": "boolean"},
					"graph_hops":                map[string]any{"type": "integer", "enum": []int{0, 1, 2}},
					"top_k":                     map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "memory_link",
			Description: "Create/update a bi-temporal entity-relation edge (src --relation--> dst).",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":        map[string]any{"type": "string"},
					"namespace":   map[string]any{"type": "string"},
					"src":         map[string]any{"type": "string"},
					"relation":    map[string]any{"type": "string"},
					"dst":         map[string]any{"type": "string"},
					"memory_id":   map[string]any{"type": "string"},
					"confidence":  map[string]any{"type": "number"},
					"valid_from":  map[string]any{"type": "string"},
					"valid_until": map[string]any{"type": "string"},
				},
				"required": []string{"src", "relation", "dst"},
			},
		},
		{
			Name:        "memory_graph",
			Description: "Traverse 1-2 hops from an entity over memory_edges with bi-temporal filtering.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":             map[string]any{"type": "string"},
					"repos":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"entity":           map[string]any{"type": "string"},
					"relation":         map[string]any{"type": "string"},
					"namespace":        map[string]any{"type": "string"},
					"direction":        map[string]any{"type": "string", "enum": []string{"both", "out", "in"}},
					"hops":             map[string]any{"type": "integer", "enum": []int{1, 2}},
					"as_of":            map[string]any{"type": "string"},
					"include_inactive": map[string]any{"type": "boolean"},
					"include_memories": map[string]any{"type": "boolean"},
					"max_edges":        map[string]any{"type": "integer"},
				},
				"required": []string{"entity"},
			},
		},
		{
			Name:        "memory_handoff",
			Description: "Write or supersede the active session handoff ledger for a repo/branch.",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string"},
					"namespace":           map[string]any{"type": "string"},
					"branch":              map[string]any{"type": "string"},
					"task_ref":            map[string]any{"type": "string"},
					"summary":             map[string]any{"type": "string"},
					"completed":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"blockers":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"next_steps":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"linked_paths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"linked_symbols":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"entities":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"source_agent_id":     map[string]any{"type": "string"},
					"verification_status": map[string]any{"type": "string", "enum": []string{"unverified", "test_verified", "pr_merged", "owner_confirmed"}},
					"ttl_seconds":         map[string]any{"type": "integer"},
				},
				"required": []string{"summary"},
			},
		},
		{
			Name:        "memory_pack",
			Description: "Assemble a token-budgeted context block (handoff + top memories + drift + graph).",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                      map[string]any{"type": "string"},
					"repos":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"query":                     map[string]any{"type": "string"},
					"branch":                    map[string]any{"type": "string"},
					"namespace":                 map[string]any{"type": "string"},
					"changed_paths":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"max_tokens":                map[string]any{"type": "integer"},
					"include_handoff":           map[string]any{"type": "boolean"},
					"graph_hops":                map[string]any{"type": "integer", "enum": []int{0, 1, 2}},
					"exclude_injection_flagged": map[string]any{"type": "boolean"},
					"ref":                       map[string]any{"type": "string"},
					"as_of":                     map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "memory_consolidate",
			Description: "Dedupe active memories, decay stale unverified entries, and surface turn promotions.",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                    map[string]any{"type": "string"},
					"namespace":               map[string]any{"type": "string"},
					"dry_run":                 map[string]any{"type": "boolean"},
					"dedupe_threshold":        map[string]any{"type": "number"},
					"stale_unverified_days":   map[string]any{"type": "integer"},
					"include_turn_promotions": map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "memory_invalidate",
			Description: "Mark a memory inactive without deleting its audit history.",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":          map[string]any{"type": "string"},
					"id":            map[string]any{"type": "string"},
					"reason":        map[string]any{"type": "string"},
					"superseded_by": map[string]any{"type": "string"},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "agent_activity",
			Description: "Inspect active agents, sessions, turns, leases, and inbox (heartbeat=true records presence).",
			Annotations: activityAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_id":                  map[string]any{"type": "string"},
					"heartbeat":                 map[string]any{"type": "boolean"},
					"session_id":                map[string]any{"type": "string"},
					"host":                      map[string]any{"type": "string"},
					"client":                    map[string]any{"type": "string"},
					"repo":                      map[string]any{"type": "string"},
					"branch":                    map[string]any{"type": "string"},
					"task_ref":                  map[string]any{"type": "string"},
					"summary":                   map[string]any{"type": "string"},
					"status":                    map[string]any{"type": "string", "enum": []string{"online", "working", "blocked", "done", "failed", "idle", "offline"}},
					"state":                     map[string]any{"type": "string", "enum": []string{"all", "online", "active", "active_or_online", "push_ready", "idle", "stale"}},
					"since_minutes":             map[string]any{"type": "integer"},
					"include_stale":             map[string]any{"type": "boolean"},
					"include_subagent_children": map[string]any{"type": "string", "enum": []string{"active_only", "all", "none"}, "description": "Subagent links (default: active_only)."},
					"limit":                     map[string]any{"type": "integer", "description": "Max agents, sessions, and turns each (default 25, max 100)."},
				},
			},
		},
		{
			Name:        "agent_message",
			Description: "Send, read inbox, ack, or wait for durable agent messages (direct or \"*\" broadcast; secret-scanned).",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":          map[string]any{"type": "string", "enum": []string{"send", "inbox", "ack", "wait"}},
					"from_agent_id":   map[string]any{"type": "string"},
					"to_agent_id":     map[string]any{"type": "string", "description": "Recipient agent_id or \"*\" broadcast."},
					"agent_id":        map[string]any{"type": "string"},
					"session_id":      map[string]any{"type": "string"},
					"subject":         map[string]any{"type": "string"},
					"body":            map[string]any{"type": "string"},
					"repo":            map[string]any{"type": "string"},
					"task_ref":        map[string]any{"type": "string"},
					"thread_id":       map[string]any{"type": "string"},
					"priority":        map[string]any{"type": "string", "enum": []string{"normal", "high", "urgent"}},
					"ttl_sec":         map[string]any{"type": "integer"},
					"unread_only":     map[string]any{"type": "boolean"},
					"include_expired": map[string]any{"type": "boolean"},
					"limit":           map[string]any{"type": "integer"},
					"message_id":      map[string]any{"type": "string"},
					"message_ids":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"timeout_sec":     map[string]any{"type": "integer"},
					"after_id":        map[string]any{"type": "string"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "agent_lease",
			Description: "Cooperative heartbeat lease for PRs/issues/branches/paths with fence_token, path-overlap checks, and audited overrides.",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":               map[string]any{"type": "string", "enum": []string{"acquire", "heartbeat", "release", "override", "inspect", "list", "check_paths"}},
					"resource":             map[string]any{"type": "string", "description": "Key e.g. owner/repo#PR-1 (optional with lease_id)."},
					"repo":                 map[string]any{"type": "string"},
					"agent_id":             map[string]any{"type": "string"},
					"session_id":           map[string]any{"type": "string"},
					"host":                 map[string]any{"type": "string"},
					"lease_id":             map[string]any{"type": "string"},
					"branch":               map[string]any{"type": "string"},
					"task_ref":             map[string]any{"type": "string"},
					"summary":              map[string]any{"type": "string"},
					"owned_paths":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ttl_sec":              map[string]any{"type": "integer"},
					"reason":               map[string]any{"type": "string"},
					"head_sha":             map[string]any{"type": "string"},
					"force":                map[string]any{"type": "boolean"},
					"release_only":         map[string]any{"type": "boolean"},
					"expected_lease_id":    map[string]any{"type": "string", "description": "override: only this lease, else LEASE_CHANGED."},
					"expected_fence_token": map[string]any{"type": "integer"},
					"include_stale":        map[string]any{"type": "boolean", "description": "Include expired stale leases (default: false)."},
					"status":               map[string]any{"type": "string", "enum": []string{"open", "active", "stale", "released", "overridden", "all"}},
					"limit":                map[string]any{"type": "integer"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "compute_host",
			Description: "Manage TreeDB compute hosts (local, LAN, ephemeral cloud/EC2) and optional agent-pushed pressure hints.",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":           map[string]any{"type": "string", "enum": []string{"list", "register", "update", "drain", "undrain", "offline", "remove", "report_pressure"}},
					"host_id":          map[string]any{"type": "string"},
					"kind":             map[string]any{"type": "string", "enum": []string{"local", "lan", "cloud"}},
					"os":               map[string]any{"type": "string"},
					"arch":             map[string]any{"type": "string"},
					"ssh_target":       map[string]any{"type": "string"},
					"tags":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"provider":         map[string]any{"type": "string"},
					"instance_type":    map[string]any{"type": "string"},
					"instance_id":      map[string]any{"type": "string"},
					"region":           map[string]any{"type": "string"},
					"hourly_cost_usd":  map[string]any{"type": "number"},
					"ephemeral":        map[string]any{"type": "boolean"},
					"ttl_sec":          map[string]any{"type": "integer"},
					"cores":            map[string]any{"type": "integer"},
					"mem_total_gb":     map[string]any{"type": "number"},
					"max_slots":        map[string]any{"type": "integer"},
					"mem_reserve_gb":   map[string]any{"type": "number"},
					"interactive_bias": map[string]any{"type": "number"},
					"allow_exclusive":  map[string]any{"type": "boolean"},
					"exclusive_only":   map[string]any{"type": "boolean"},
					"status":           map[string]any{"type": "string", "enum": []string{"active", "draining", "offline"}},
					"notes":            map[string]any{"type": "string"},
					"mem_avail_gb":     map[string]any{"type": "number"},
					"swap_pressure":    map[string]any{"type": "string", "enum": []string{"normal", "warn", "critical"}},
					"load1":            map[string]any{"type": "number"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "compute_lease",
			Description: "Capacity-aware compute leasing: FIFO waitlist (wait_if_busy + 60s accept), 20m affirm (5m grace), staged exclusive (<=10-15m stages).",
			Annotations: localWriteAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":           map[string]any{"type": "string", "enum": []string{"list", "status", "recommend", "acquire", "accept", "decline", "cancel_wait", "heartbeat", "renew", "affirm", "release", "override"}},
					"lease_id":         map[string]any{"type": "string"},
					"host_id":          map[string]any{"type": "string"},
					"host_ids":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"exclude_hosts":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"auto_pick":        map[string]any{"type": "boolean"},
					"agent_id":         map[string]any{"type": "string"},
					"session_id":       map[string]any{"type": "string"},
					"repo":             map[string]any{"type": "string"},
					"task_ref":         map[string]any{"type": "string"},
					"workload":         map[string]any{"type": "string"},
					"slots":            map[string]any{"type": "integer"},
					"exclusive":        map[string]any{"type": "boolean"},
					"est_mem_gb":       map[string]any{"type": "number"},
					"allow_cloud":      map[string]any{"type": "boolean"},
					"prefer_tags":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"require_tags":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"require_any_tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"force":            map[string]any{"type": "boolean"},
					"ttl_sec":          map[string]any{"type": "integer"},
					"wait_if_busy":     map[string]any{"type": "boolean"},
					"wait_ttl_sec":     map[string]any{"type": "integer"},
					"waiter_id":        map[string]any{"type": "string"},
					"reason":           map[string]any{"type": "string"},
					"include_stale":    map[string]any{"type": "boolean", "description": "Include expired stale leases (default: false)."},
					"status":           map[string]any{"type": "string", "enum": []string{"open", "active", "pending_ack", "stale", "released", "all"}},
					"host_pressure":    map[string]any{"type": "object"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "pr_gate",
			Description: "Batched GraphQL PR-gate watcher with agent_message push on transitions.",
			Annotations: networkAdminAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":     map[string]any{"type": "string", "enum": []string{"watch", "status", "unwatch", "list"}},
					"repo":       map[string]any{"type": "string"},
					"pr":         map[string]any{"type": "integer"},
					"agent_id":   map[string]any{"type": "string"},
					"session_id": map[string]any{"type": "string"},
					"ttl_sec":    map[string]any{"type": "integer"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "sync_now",
			Description: "Trigger incremental repo sync, GitHub sync, and/or TreeDB maintenance.",
			Annotations: networkAdminAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target_repo": map[string]any{"type": "string"},
					"repo":        map[string]any{"type": "boolean"},
					"github":      map[string]any{"type": "boolean"},
					"maintain":    map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "search_traces",
			Description: "Search recent LLM/agent traces by agent, session, repo, client, model, tool, status, query, or since; returns compact summaries.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_id":   map[string]any{"type": "string"},
					"session_id": map[string]any{"type": "string"},
					"repo":       map[string]any{"type": "string"},
					"client":     map[string]any{"type": "string"},
					"model":      map[string]any{"type": "string"},
					"tool_name":  map[string]any{"type": "string"},
					"status":     map[string]any{"type": "string", "enum": []string{"ok", "error"}},
					"q":          map[string]any{"type": "string"},
					"since":      map[string]any{"type": "string", "description": "RFC3339 or relative duration (e.g. 1h, 24h, 7d)."},
					"until":      map[string]any{"type": "string", "description": "Like since. For older traces, pass older_until, or search.older_until with q."},
					"after":      map[string]any{"type": "string", "description": "older_after, with until."},
					"limit":      map[string]any{"type": "integer", "description": "Default 20, max 100."},
				},
			},
		},
		{
			Name:        "get_trace",
			Description: "Fetch span tree (or compact filtered spans via op_name/q/tail) for trace_id; payloads omitted by default.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"trace_id":          map[string]any{"type": "string"},
					"include_payloads":  map[string]any{"type": "boolean"},
					"max_payload_runes": map[string]any{"type": "integer"},
					"op_name":           map[string]any{"type": "string"},
					"q":                 map[string]any{"type": "string"},
					"tail":              map[string]any{"type": "integer"},
				},
				"required": []string{"trace_id"},
			},
		},
		{
			Name:        "status",
			Description: "Report HEAD/indexed SHA, sync health, disk, and index counts.",
			Annotations: readOnlyAnn,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo": map[string]any{"type": "string"},
				},
			},
		},
	}
	// Keep the small code and document profiles unchanged.
	if profile != ProfileCode && profile != ProfileDocs && !memoryOnly {
		for i := range all {
			if all[i].Name == "get_file_context" {
				props := all[i].InputSchema["properties"].(map[string]any)
				props["max_bytes"] = map[string]any{
					"type": "integer", "minimum": minSourcePageBytes, "maximum": maxSourcePageBytes,
					"description": "JSON cap for explicit line ranges at a full SHA. Resume at next.path_index and next.start_line.",
				}
				break
			}
		}
	}
	if memoryOnly {
		out := make([]toolDefinition, 0, 8)
		for _, td := range all {
			if isMemoryOnlyTool(td.Name) {
				out = append(out, td)
			}
		}
		return out
	}
	switch profile {
	case ProfileCode:
		out := make([]toolDefinition, 0, 8)
		for _, td := range all {
			if isCodeOnlyTool(td.Name, multiMode) {
				out = append(out, td)
			}
		}
		return out
	case ProfileDocs:
		out := make([]toolDefinition, 0, 6)
		for _, td := range all {
			if isDocsProfileTool(td.Name, multiMode) {
				out = append(out, td)
			}
		}
		return out
	case ProfileReview:
		out := make([]toolDefinition, 0, 11)
		for _, td := range all {
			if isReviewProfileTool(td.Name, multiMode) {
				out = append(out, compactReviewToolDef(td, multiMode))
			}
		}
		return out
	}
	return all
}

func compactReviewToolDef(td toolDefinition, multiMode bool) toolDefinition {
	switch td.Name {
	case "review_context":
		td.Description = "PR impact & evidence. Full SHAs for views. Resume via offset=next_offset and page_token."
	case "get_file_context":
		td.Description = "Read lines at ref. Batch <=16 paths."
	case "memory_pack":
		td.Description = "Budgeted memories, handoff, drift and graph."
	case "list_repos":
		td.Description = "Mounted repos, SHAs and health."
	case "search_code":
		td.Description = "Search code/docs. Supply a query or file filter (e.g. path_glob)."
	case "phrase_search":
		td.Description = "Phrase search. Default max_per_parent without explain: locations 1, passage 2."
	}

	if td.InputSchema == nil {
		return td
	}
	props, ok := td.InputSchema["properties"].(map[string]any)
	if !ok {
		return td
	}
	newProps := make(map[string]any, len(props))
	for k, v := range props {
		if !multiMode && (k == "repo" || k == "repos") {
			continue
		}
		if m, isMap := v.(map[string]any); isMap {
			cp := make(map[string]any, len(m))
			for mk, mv := range m {
				if mk == "description" {
					continue
				}
				cp[mk] = mv
			}
			newProps[k] = cp
		} else {
			newProps[k] = v
		}
	}
	newSchema := make(map[string]any, len(td.InputSchema))
	for k, v := range td.InputSchema {
		if k == "properties" {
			newSchema[k] = newProps
		} else {
			newSchema[k] = v
		}
	}
	td.InputSchema = newSchema
	return td
}

// SetTraceStore attaches an explicit TraceStore to the MCP server (used in tests
// or standalone servers without a DynamicMultiController).
func (s *Server) SetTraceStore(ts *traces.TraceStore) {
	if s == nil {
		return
	}
	s.traceStore.Store(ts)
}

func (s *Server) activeTraceStore() *traces.TraceStore {
	if s == nil {
		return nil
	}
	if ts := s.traceStore.Load(); ts != nil {
		return ts
	}
	if s.dynCtrl != nil {
		return s.dynCtrl.TraceStore()
	}
	return nil
}

func parseTraceSinceNs(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UnixNano(), nil
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UnixNano(), nil
	}
	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "D") {
		numStr := strings.TrimSpace(s[:len(s)-1])
		days, err := strconv.ParseFloat(numStr, 64)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Now().UTC().Add(-time.Duration(days * float64(24*time.Hour))).UnixNano(), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("want RFC3339 or positive duration like 1h/24h/7d, got %q", raw)
	}
	return time.Now().UTC().Add(-d).UnixNano(), nil
}

func capTraceTreePayloads(tree *traces.TraceTree, maxRunes int) {
	if tree == nil || maxRunes <= 0 {
		return
	}
	var walk func(nodes []*traces.SpanNode)
	walk = func(nodes []*traces.SpanNode) {
		for _, n := range nodes {
			if n == nil {
				continue
			}
			n.Span.InputText = clipRunes(n.Span.InputText, maxRunes)
			n.Span.OutputText = clipRunes(n.Span.OutputText, maxRunes)
			n.Span.ToolArgsJSON = clipRunes(n.Span.ToolArgsJSON, maxRunes)
			n.Span.ToolResultText = clipRunes(n.Span.ToolResultText, maxRunes)
			n.Span.ErrorMessage = clipRunes(n.Span.ErrorMessage, maxRunes)
			n.Span.AttributesJSON = clipRunes(n.Span.AttributesJSON, maxRunes)
			if len(n.Children) > 0 {
				walk(n.Children)
			}
		}
	}
	walk(tree.Roots)
}

type compactTraceSpan struct {
	SpanID         string `json:"span_id"`
	ParentSpanID   string `json:"parent_span_id,omitempty"`
	OpName         string `json:"op_name,omitempty"`
	Model          string `json:"model,omitempty"`
	ToolName       string `json:"tool_name,omitempty"`
	Status         string `json:"status,omitempty"`
	ErrorType      string `json:"error_type,omitempty"`
	StartNs        int64  `json:"start_ns"`
	DurationMs     int64  `json:"duration_ms,omitempty"`
	InputTokens    int64  `json:"input_tokens,omitempty"`
	OutputTokens   int64  `json:"output_tokens,omitempty"`
	Preview        string `json:"preview,omitempty"`
	InputText      string `json:"input_text,omitempty"`
	OutputText     string `json:"output_text,omitempty"`
	ToolArgsJSON   string `json:"tool_args_json,omitempty"`
	ToolResultText string `json:"tool_result_text,omitempty"`
	ErrorMessage   string `json:"error_message,omitempty"`
}

func compactSpanPreview(sp traces.SpanRecord) string {
	for _, candidate := range []string{sp.OutputText, sp.ErrorMessage, sp.InputText, sp.ToolResultText, sp.ToolArgsJSON} {
		s := strings.Join(strings.Fields(strings.TrimSpace(candidate)), " ")
		if s != "" {
			return clipRunes(s, 180)
		}
	}
	return ""
}

func spanMatchesCompactFilter(sp traces.SpanRecord, qLow string) bool {
	if qLow == "" {
		return true
	}
	for _, field := range []string{
		sp.SpanID, sp.OpName, sp.Model, sp.ToolName, sp.ErrorType, sp.ErrorMessage,
		sp.InputText, sp.OutputText, sp.ToolArgsJSON, sp.ToolResultText, sp.AttributesJSON,
	} {
		if field != "" && strings.Contains(strings.ToLower(field), qLow) {
			return true
		}
	}
	return false
}

func buildCompactFilteredTraceResponse(traceID string, spans []traces.SpanRecord, opFilter, qFilter string, tail int, includePayloads bool, maxRunes int) map[string]any {
	qLow := strings.ToLower(qFilter)
	var sessionID, agentID, client, host, repo string
	for _, sp := range spans {
		if sessionID == "" {
			sessionID = sp.SessionID
		}
		if agentID == "" {
			agentID = sp.AgentID
		}
		if client == "" {
			client = sp.Client
		}
		if host == "" {
			host = sp.Host
		}
		if repo == "" {
			repo = sp.Repo
		}
	}
	matched := make([]traces.SpanRecord, 0, len(spans))
	for _, sp := range spans {
		if opFilter != "" && !strings.EqualFold(sp.OpName, opFilter) {
			continue
		}
		if !spanMatchesCompactFilter(sp, qLow) {
			continue
		}
		matched = append(matched, sp)
	}
	selected := matched
	if tail > 0 && len(selected) > tail {
		selected = selected[len(selected)-tail:]
	}
	outSpans := make([]compactTraceSpan, 0, len(selected))
	for _, sp := range selected {
		cs := compactTraceSpan{
			SpanID:       sp.SpanID,
			ParentSpanID: sp.ParentSpanID,
			OpName:       sp.OpName,
			Model:        sp.Model,
			ToolName:     sp.ToolName,
			Status:       sp.Status,
			ErrorType:    sp.ErrorType,
			StartNs:      sp.StartNs,
			DurationMs:   sp.DurationMs,
			InputTokens:  sp.InputTokens,
			OutputTokens: sp.OutputTokens,
		}
		if includePayloads {
			cs.InputText = clipRunes(sp.InputText, maxRunes)
			cs.OutputText = clipRunes(sp.OutputText, maxRunes)
			cs.ToolArgsJSON = clipRunes(sp.ToolArgsJSON, maxRunes)
			cs.ToolResultText = clipRunes(sp.ToolResultText, maxRunes)
			cs.ErrorMessage = clipRunes(sp.ErrorMessage, maxRunes)
		} else {
			cs.Preview = compactSpanPreview(sp)
		}
		outSpans = append(outSpans, cs)
	}
	resp := map[string]any{
		"trace_id":       traceID,
		"total_spans":    len(spans),
		"matched_spans":  len(matched),
		"returned_spans": len(outSpans),
		"spans":          outSpans,
	}
	if sessionID != "" {
		resp["session_id"] = sessionID
	}
	if agentID != "" {
		resp["agent_id"] = agentID
	}
	if client != "" {
		resp["client"] = client
	}
	if host != "" {
		resp["host"] = host
	}
	if repo != "" {
		resp["repo"] = repo
	}
	return resp
}

func clipRunes(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		var b strings.Builder
		n := 0
		for _, r := range s {
			if n >= maxRunes {
				break
			}
			b.WriteRune(r)
			n++
		}
		return b.String()
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes-3 {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
