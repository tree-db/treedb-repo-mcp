package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/coord"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/search"
	"github.com/snissn/treedb-repo-mcp/internal/store"
	"github.com/snissn/treedb-repo-mcp/internal/telemetry"
)

const (
	ServerName = "treedb-repo-mcp"
)

// ServerVersion is overridden at release build time via:
//
//	-ldflags "-X github.com/snissn/treedb-repo-mcp/internal/mcpserver.ServerVersion=<tag>"
var ServerVersion = "0.9.0"

// SyncController is implemented by *daemon.Daemon to expose live sync and status to MCP.
type SyncController interface {
	Status() daemon.StatusReport
	TriggerSync(ctx context.Context, doRepo, doGitHub, doMaintain bool) (daemon.SyncResult, error)
}

// Server implements a JSON-RPC 2.0 Model Context Protocol (MCP) server over
// Streamable HTTP (/mcp) and newline-delimited stdio.
type Server struct {
	store         *store.Store
	engine        *search.Engine
	mem           *memory.Service
	coordMu       sync.Mutex
	coord         *coord.Service
	coordStore    *store.Store
	ctrl          SyncController
	multiMode     bool
	memoryOnly    bool
	codeOnly      bool
	targets       []RepoTarget
	byLower       map[string]int
	multiCtrl     MultiSyncController
	dynCtrl       DynamicMultiController
	sessionMu     sync.RWMutex
	sessionAgents map[string]requestAgentMeta
}

// SetCodeOnly toggles compact code-only tool exposure (6 core code tools in single-repo mode).
func (s *Server) SetCodeOnly(v bool) {
	if s != nil {
		s.codeOnly = v
	}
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

type reqMetaContextKey struct{}
type codeOnlyContextKey struct{}

func withCodeOnly(ctx context.Context, v bool) context.Context {
	if !v {
		return ctx
	}
	return context.WithValue(ctx, codeOnlyContextKey{}, true)
}

func (s *Server) isCodeOnly(ctx context.Context) bool {
	if s != nil && s.codeOnly {
		return true
	}
	if ctx != nil {
		if v, ok := ctx.Value(codeOnlyContextKey{}).(bool); ok && v {
			return true
		}
	}
	return false
}

type fileContextPathArg struct {
	Path         string `json:"path"`
	ChunkOrdinal *int   `json:"chunk_ordinal,omitempty"`
	StartLine    int    `json:"start_line,omitempty"`
	EndLine      int    `json:"end_line,omitempty"`
	Full         bool   `json:"full,omitempty"`
}

func (a *fileContextPathArg) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("paths item must be a string or object, got null")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*a = fileContextPathArg{Path: s}
		return nil
	}
	if trimmed[0] == '{' {
		type fileContextPathArgAlias fileContextPathArg
		var obj fileContextPathArgAlias
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return err
		}
		*a = fileContextPathArg(obj)
		return nil
	}
	return errors.New("paths item must be a string or object")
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
}

// ToolDescriptions returns a map of MCP tool name -> concise description for
// dashboard call-inspector display without duplicating descriptions per event.
func ToolDescriptions() map[string]string {
	defs := toolDefinitions(true, false, false, false)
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
	return &Server{
		store:  st,
		engine: eng,
		mem:    memSvc,
		ctrl:   ctrl,
	}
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
	s.coord = svc
	s.coordStore = st
	return s.coord, nil
}

// Engine returns the active search.Engine backing this single-repo MCP Server.
func (s *Server) Engine() *search.Engine {
	return s.activeEngine()
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// HandleMessage processes one JSON-RPC 2.0 request. Returns (nil, nil) for
// notifications (requests with no "id" field) that require no response.
func (s *Server) HandleMessage(ctx context.Context, raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var req rpcRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		resp := rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
		}
		return json.Marshal(resp)
	}
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		id := req.ID
		if len(bytes.TrimSpace(id)) == 0 {
			id = json.RawMessage("null")
		}
		resp := rpcResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &rpcError{Code: -32600, Message: `invalid request: jsonrpc must be "2.0" and method is required`},
		}
		return json.Marshal(resp)
	}

	var result any
	var rErr *rpcError

	switch req.Method {
	case "initialize":
		proto := "2025-03-26"
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
			ClientInfo      *struct {
				Name    string `json:"name"`
				Version string `json:"version"`
				Model   string `json:"model,omitempty"`
			} `json:"clientInfo,omitempty"`
			Meta map[string]any `json:"_meta,omitempty"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &initParams) == nil {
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
		result = map[string]any{"tools": toolDefinitions(s.hasAnyEmbedder(), s.memoryOnly, s.isCodeOnly(ctx), s.multiMode)}
	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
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
	return json.Marshal(resp)
}

func (s *Server) serverInstructions() string {
	return s.serverInstructionsFor(context.Background())
}

func (s *Server) serverInstructionsFor(ctx context.Context) string {
	if s.memoryOnly {
		return "TreeDB standalone Agentic Memory & Coordination server (zero external services). " +
			"Call memory_pack at the start of a task to load the active branch handoff, top hybrid Knowledge Base memories, and 1-hop graph context inside a strict token budget. " +
			"Call memory_retain (with linked_paths, linked_symbols, entities, and relations) ONLY for evergreen Knowledge Base entries (architecture, invariants, design decisions, gotchas, runbooks, preferences) — NEVER store chronological sprint/PR completion reports or Handoff notes via memory_retain (use register_turn for Activity Log milestones and memory_handoff for transient branch state). " +
			"Scope active bug/incident working handoffs (memory_handoff -> memory_pack) to the current branch or namespace=\"incident:<id>\" when compacting context or handing off to a subagent (never leak transient fault state across unrelated incidents). " +
			"Use memory_link and memory_graph for entity relationships, memory_consolidate for duplicate cleanup, and memory_invalidate to retire outdated facts. " +
			"Coordinate across parallel agents with agent_activity, register_turn (call ONCE at task/run start with status=\"working\", optionally at major milestones, and ONCE when the autonomous run finishes or hands back to the user with status=\"done\"|\"idle\"|\"blocked\"|\"failed\" — do NOT call on every micro-step or CI/timer poll; stay working while waiting on CI/builds/subagents), agent_message (send/inbox/ack/wait direct or broadcast '*'), and optional cooperative heartbeat leases via agent_lease (acquire/heartbeat/release/override with monotonic fence_token and audited overrides)."
	}
	if s.isCodeOnly(ctx) {
		return "TreeDB code-only MCP. Execute in <=3 parallel MCP waves (issue multiple batched MCP calls per turn; avoid shell grep/find/cat): " +
			"Wave 1 (parallel): search_code(path_prefix=..., path_glob=...) to list directory/glob files + phrase_search(phrases=[...], exclude_tests=true) + find_symbol(names=[...], defs_only=true, include_body=true). " +
			"Wave 2 (parallel): code_graph(symbols=[...], mode=\"call_tree\", include_tests=false) + find_symbol(paths=[...]) for AST outlines. " +
			"Wave 3: ONE batched get_file_context(paths=[{\"path\":...,\"start_line\":...,\"end_line\":...}]) for key spans, then answer immediately."
	}
	return "Use treedb-repo-mcp FIRST before local recursive grep/rg scans or GitHub API pagination whenever researching or navigating any registered or GitHub repository. " +
		"Start by calling list_repos; if a needed repository is not mounted, call register_repo(github_repo=\"owner/repo\", pinned=false, wait_lexical_sec=15) so lexical and AST symbol search are ready in seconds. " +
		"Follow the 3-Step token-efficient workflow: " +
		"(1 — Discover & Graph) call find_symbol(name=...|names=[...], defs_only=true, include_body=true), phrase_search(phrase=...|phrases=[...], response_mode=\"locations\", top_k=20) / search_code(query=..., response_mode=\"locations\", top_k=12) for unique-file ranked discovery (or omit query with path_prefix/path_glob to list files), and code_graph(symbols=[...], mode=\"call_tree\", path_prefix=...) to trace both upstream callers and downstream 2-hop callees with resolved Receiver.Method targets in one call. " +
		"(2 — Batch File Outlines & Targeted Reads) call find_symbol(paths=[...]) to get complete AST symbol outlines across candidate files without reading whole files, then batch only key line spans into ONE get_file_context(paths=[{\"path\":...,\"start_line\":...,\"end_line\":...}, ...]) call. " +
		"(3 — Verify & Stop) conclude as soon as target files/symbols/chains are verified. Use search_github(exclude_bots=true) + get_github_thread for issues/PRs. Pass ref=\"HEAD\" (or a commit SHA) for commit-exact verification. " +
		"When NOT to use a remote MCP server: for uncommitted local working-tree edits, untracked files, or exact lines of a single local file you already have open for editing, read the local file directly (remote mirrors only index pushed git commits; a local stdio daemon with fsnotify tracks live dirty-tree edits). " +
		"For Agentic Knowledge Base vs. Activity Log: call memory_pack at task start, use memory_retain ONLY for evergreen Knowledge Base facts (architecture, invariants, decisions, gotchas, runbooks, preferences with linked_paths/linked_symbols — NEVER chronological PR/sprint completion logs or Handoff notes), use memory_handoff for transient branch/incident continuation state, and use register_turn for Activity Log task checkpoints and milestones. " +
		"For Multi-Agent Coordination & Presence: call register_turn(status=\"working\", ...) ONCE when starting an autonomous task/run (and optionally at major milestones) so /dashboard shows you as Active Now, and call register_turn(status=\"done\"|\"idle\"|\"blocked\"|\"failed\", ...) ONCE when the autonomous run finishes or hands control back to the user. Do NOT call register_turn on every model wakeup, micro-step, or CI/timer poll (stay working while waiting on CI/builds/tests/subagents; harness hooks and normal MCP tool calls keep presence warm at zero extra tokens). Use agent_activity to inspect active/inactive peers, leases, and inbox, agent_message (send/inbox/ack/wait) for direct or '*' broadcast push messages, and optional agent_lease (acquire/heartbeat/release/override) to claim PRs/issues/paths with TTL heartbeats, path-overlap checks, monotonic fence_token, and audited overrides."
}

func (s *Server) dispatchTool(ctx context.Context, name string, args json.RawMessage) toolCallResult {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	start := time.Now()
	res := s.dispatchToolInner(ctx, name, args)
	s.recordToolTelemetry(ctx, name, args, res, time.Since(start))
	s.attachPiggybackMessages(ctx, name, args, &res)
	return res
}

func (s *Server) recordToolTelemetry(ctx context.Context, name string, args json.RawMessage, res toolCallResult, dur time.Duration) {
	if s.dynCtrl == nil {
		return
	}
	cs := s.dynCtrl.ControlStore()
	if cs == nil {
		return
	}
	meta := agentMetaFromContext(ctx)
	mcpSess := mcpSessionIDFromContext(ctx)
	if mcpSess != "" {
		bound := s.lookupSessionAgent(mcpSess)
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
	var peek struct {
		Repo          string   `json:"repo"`
		Repos         []string `json:"repos"`
		TargetRepo    string   `json:"target_repo"`
		GitHubRepo    string   `json:"github_repo"`
		Mode          string   `json:"mode"`
		Query         string   `json:"query"`
		Phrase        string   `json:"phrase"`
		Name          string   `json:"name"`
		AgentID       string   `json:"agent_id"`
		FromAgentID   string   `json:"from_agent_id"`
		SourceAgentID string   `json:"source_agent_id"`
		SessionID     string   `json:"session_id"`
		Host          string   `json:"host"`
		AddedBy       string   `json:"added_by"`
		Model         string   `json:"model"`
	}
	_ = json.Unmarshal(args, &peek)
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
	sessionID := meta.SessionID
	if sessionID == "" {
		sessionID = peek.SessionID
	}
	if sessionID == "" {
		sessionID = mcpSess
	}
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
	harness := meta.Harness
	if harness == "" {
		harness = inferHarness(meta.ClientName, meta.UserAgent, agentID)
	}
	repo := strings.TrimSpace(peek.Repo)
	if repo == "" {
		repo = strings.TrimSpace(peek.TargetRepo)
	}
	if repo == "" {
		repo = strings.TrimSpace(peek.GitHubRepo)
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
		var outPeek struct {
			Mode     string            `json:"mode"`
			Hits     []json.RawMessage `json:"hits"`
			Symbols  []json.RawMessage `json:"symbols"`
			Memories []json.RawMessage `json:"memories"`
			Notes    []string          `json:"notes"`
			Stats    *struct {
				Truncated bool `json:"truncated"`
			} `json:"stats"`
		}
		if json.Unmarshal([]byte(respText), &outPeek) == nil {
			hits = len(outPeek.Hits) + len(outPeek.Symbols) + len(outPeek.Memories)
			if outPeek.Mode != "" {
				actualMode = outPeek.Mode
			}
			if outPeek.Stats != nil {
				truncated = outPeek.Stats.Truncated
			}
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
	case "search", "search_code", "search_github", "phrase_search", "find_symbol", "memory_recall":
		isSearchTool = true
	}

	reqBytes := len(args)
	_ = cs.RecordEvent(telemetry.EventInput{
		Tool:               name,
		Repo:               repo,
		Repos:              peek.Repos,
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

func (s *Server) dispatchToolInner(ctx context.Context, name string, args json.RawMessage) toolCallResult {
	if s.memoryOnly {
		if !isMemoryOnlyTool(name) {
			return errToolResult(fmt.Sprintf("tool %q is unavailable in memory-serve mode", name))
		}
	} else if s.isCodeOnly(ctx) && !isCodeOnlyTool(name, s.multiMode) {
		return errToolResult(fmt.Sprintf("tool %q is unavailable in code-only mode", name))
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
		if err := json.Unmarshal(args, &req); err != nil {
			return errToolResult("invalid arguments for register_repo: " + err.Error())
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
		var params struct {
			Repo       string `json:"repo"`
			Force      bool   `json:"force,omitempty"`
			DeleteData bool   `json:"delete_data,omitempty"`
		}
		if err := json.Unmarshal(args, &params); err != nil {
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
		if err := json.Unmarshal(args, &input); err != nil {
			return errToolResult("invalid arguments for register_turn: " + err.Error())
		}
		meta := agentMetaFromContext(ctx)
		if input.AgentID == "" {
			input.AgentID = meta.AgentID
		}
		if input.SessionID == "" {
			input.SessionID = meta.SessionID
		}
		if input.Host == "" {
			input.Host = meta.Host
		}
		if s.dynCtrl != nil && s.dynCtrl.ControlStore() != nil {
			rec, err := s.dynCtrl.ControlStore().RecordTurn(ctx, input)
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(rec)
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
			ToolsUsed:    input.ToolsUsed,
			FilesTouched: input.FilesTouched,
			NextAction:   input.NextAction,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(rec)

	case "agent_activity":
		var params struct {
			AgentID         string `json:"agent_id"`
			SessionID       string `json:"session_id"`
			Host            string `json:"host"`
			Client          string `json:"client"`
			Repo            string `json:"repo"`
			Branch          string `json:"branch"`
			TaskRef         string `json:"task_ref"`
			Status          string `json:"status"`
			State           string `json:"state"`
			Summary         string `json:"summary"`
			ParentSessionID string `json:"parent_session_id"`
			ParentAgentID   string `json:"parent_agent_id"`
			SubagentRole    string `json:"subagent_role"`
			Heartbeat       bool   `json:"heartbeat"`
			SinceMinutes    int    `json:"since_minutes"`
			IncludeStale    *bool  `json:"include_stale"`
			Limit           int    `json:"limit"`
		}
		if len(bytes.TrimSpace(args)) > 0 {
			if err := json.Unmarshal(args, &params); err != nil {
				return errToolResult("invalid arguments for agent_activity: " + err.Error())
			}
		}
		meta := agentMetaFromContext(ctx)
		callerAgent := strings.TrimSpace(params.AgentID)
		if callerAgent == "" {
			callerAgent = meta.AgentID
		}
		limit := params.Limit
		if limit <= 0 {
			limit = 25
		}
		includeStale := true
		if params.IncludeStale != nil {
			includeStale = *params.IncludeStale
		}
		coordSvc, err := s.activeCoord()
		if err != nil {
			return errToolResult(err.Error())
		}
		if params.Heartbeat && callerAgent != "" {
			sid := strings.TrimSpace(params.SessionID)
			if sid == "" {
				sid = meta.SessionID
			}
			host := strings.TrimSpace(params.Host)
			if host == "" {
				host = meta.Host
			}
			if _, pErr := coordSvc.TouchPresence(ctx, coord.TouchPresenceInput{
				AgentID:         callerAgent,
				SessionID:       sid,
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
			resp["sessions"] = filteredSessions
			resp["recent_turns"] = turns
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
			resp["sessions"] = sessions
			resp["recent_turns"] = turns
		}
		activeAgents, agentSummary := coordSvc.ListActiveAgents(ctx, coord.ActiveAgentsOptions{
			Repo:             params.Repo,
			State:            params.State,
			SinceUnix:        sinceUnix,
			Limit:            100,
			ExternalSessions: extSessions,
		})
		resp["active_agents"] = activeAgents
		resp["agent_summary"] = agentSummary
		if callerAgent != "" {
			if inbox, err := coordSvc.Inbox(ctx, coord.InboxOptions{
				AgentID: callerAgent,
				Repo:    params.Repo,
				Limit:   20,
			}); err == nil {
				resp["unread_count"] = inbox.UnreadCount
				resp["unread_messages"] = inbox.Messages
			}
		} else {
			resp["recent_messages"] = coordSvc.ListMessages(ctx, coord.MessageListOptions{
				Repo:  params.Repo,
				Limit: 15,
			})
		}
		return jsonToolResult(resp)

	case "agent_message":
		var params struct {
			Action         string   `json:"action"`
			FromAgentID    string   `json:"from_agent_id"`
			ToAgentID      string   `json:"to_agent_id"`
			AgentID        string   `json:"agent_id"`
			Subject        string   `json:"subject"`
			Body           string   `json:"body"`
			Repo           string   `json:"repo"`
			TaskRef        string   `json:"task_ref"`
			ThreadID       string   `json:"thread_id"`
			Priority       string   `json:"priority"`
			TTLSec         int64    `json:"ttl_sec"`
			UnreadOnly     *bool    `json:"unread_only"`
			IncludeExpired bool     `json:"include_expired"`
			Limit          int      `json:"limit"`
			MessageID      string   `json:"message_id"`
			MessageIDs     []string `json:"message_ids"`
			TimeoutSec     int      `json:"timeout_sec"`
			AfterID        string   `json:"after_id"`
		}
		if err := json.Unmarshal(args, &params); err != nil {
			return errToolResult("invalid arguments for agent_message: " + err.Error())
		}
		meta := agentMetaFromContext(ctx)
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
			from := strings.TrimSpace(params.FromAgentID)
			if from == "" {
				from = strings.TrimSpace(params.AgentID)
			}
			if from == "" {
				from = meta.AgentID
			}
			rec, err := coordSvc.SendMessage(ctx, coord.SendMessageInput{
				FromAgentID: from,
				ToAgentID:   params.ToAgentID,
				Subject:     params.Subject,
				Body:        params.Body,
				Repo:        params.Repo,
				TaskRef:     params.TaskRef,
				ThreadID:    params.ThreadID,
				Priority:    params.Priority,
				TTLSec:      params.TTLSec,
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
			return jsonToolResult(res)
		case "ack":
			aid := strings.TrimSpace(params.AgentID)
			if aid == "" {
				aid = meta.AgentID
			}
			res, err := coordSvc.AckMessages(ctx, coord.AckInput{
				AgentID:    aid,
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
			res, err := coordSvc.WaitForMessages(ctx, coord.WaitMessagesOptions{
				AgentID:       aid,
				Repo:          params.Repo,
				ThreadID:      params.ThreadID,
				Priority:      params.Priority,
				AfterID:       params.AfterID,
				Timeout:       time.Duration(timeoutSec) * time.Second,
				Transport:     "mcp-wait",
				SessionID:     meta.SessionID,
				Host:          meta.Host,
				MarkDelivered: true,
				Limit:         params.Limit,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		default:
			return errToolResult(fmt.Sprintf("unknown agent_message action %q (want send, inbox, ack, or wait)", params.Action))
		}

	case "agent_lease":
		var params struct {
			Action      string   `json:"action"`
			Resource    string   `json:"resource"`
			Repo        string   `json:"repo"`
			AgentID     string   `json:"agent_id"`
			SessionID   string   `json:"session_id"`
			Host        string   `json:"host"`
			LeaseID     string   `json:"lease_id"`
			Branch      string   `json:"branch"`
			TaskRef     string   `json:"task_ref"`
			Summary     string   `json:"summary"`
			OwnedPaths  []string `json:"owned_paths"`
			TTLSec      int64    `json:"ttl_sec"`
			Reason      string   `json:"reason"`
			HeadSHA     string   `json:"head_sha"`
			Force       bool     `json:"force"`
			ReleaseOnly bool     `json:"release_only"`
			Status      string   `json:"status"`
			Limit       int      `json:"limit"`
		}
		if err := json.Unmarshal(args, &params); err != nil {
			return errToolResult("invalid arguments for agent_lease: " + err.Error())
		}
		meta := agentMetaFromContext(ctx)
		aid := strings.TrimSpace(params.AgentID)
		if aid == "" {
			aid = meta.AgentID
		}
		sid := strings.TrimSpace(params.SessionID)
		if sid == "" {
			sid = meta.SessionID
		}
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
			return jsonToolResult(res)
		case "heartbeat":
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
			res, err := coordSvc.ReleaseLease(ctx, coord.ReleaseLeaseInput{
				Resource: params.Resource,
				AgentID:  aid,
				LeaseID:  params.LeaseID,
				Reason:   params.Reason,
				HeadSHA:  params.HeadSHA,
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		case "override":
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
			})
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(res)
		case "inspect":
			rec, err := coordSvc.InspectLease(ctx, params.Resource)
			if err != nil {
				return errToolResult(err.Error())
			}
			return jsonToolResult(map[string]any{"resource": params.Resource, "lease": rec})
		case "list":
			items := coordSvc.ListLeases(ctx, coord.LeaseFilter{
				Repo:    params.Repo,
				AgentID: strings.TrimSpace(params.AgentID),
				Status:  params.Status,
				Limit:   params.Limit,
			})
			return jsonToolResult(map[string]any{"leases": items, "count": len(items)})
		default:
			return errToolResult(fmt.Sprintf("unknown agent_lease action %q (want acquire, heartbeat, release, override, inspect, or list)", params.Action))
		}

	case "search":
		var sel repoSelector
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for search: " + err.Error())
		}
		var opts search.UnifiedOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for search_code: " + err.Error())
		}
		var opts search.CodeOptions
		if err := json.Unmarshal(args, &opts); err != nil {
			return errToolResult("invalid arguments for search_code: " + err.Error())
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
				if strings.TrimSpace(opts.Query) == "" {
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
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for search_github: " + err.Error())
		}
		var opts search.GitHubOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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

	case "phrase_search":
		var sel repoSelector
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for phrase_search: " + err.Error())
		}
		var opts search.PhraseOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for find_symbol: " + err.Error())
		}
		var opts search.SymbolOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for code_graph: " + err.Error())
		}
		var opts search.CodeGraphOptions
		if err := json.Unmarshal(args, &opts); err != nil {
			return errToolResult("invalid arguments for code_graph: " + err.Error())
		}
		if opts.TopK == 0 {
			opts.TopK = 15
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

	case "get_file_context":
		var params struct {
			Repo         string               `json:"repo,omitempty"`
			Ref          string               `json:"ref,omitempty"`
			Path         string               `json:"path,omitempty"`
			Paths        []fileContextPathArg `json:"paths,omitempty"`
			ChunkOrdinal *int                 `json:"chunk_ordinal,omitempty"`
			StartLine    int                  `json:"start_line,omitempty"`
			EndLine      int                  `json:"end_line,omitempty"`
			Full         bool                 `json:"full,omitempty"`
		}
		if err := json.Unmarshal(args, &params); err != nil {
			return errToolResult("invalid arguments for get_file_context: " + err.Error())
		}
		hasPath := strings.TrimSpace(params.Path) != ""
		hasPaths := len(params.Paths) > 0
		if hasPath && hasPaths {
			return errToolResult("path and paths are mutually exclusive")
		}
		if !hasPath && !hasPaths {
			return errToolResult("path or paths is required")
		}
		if hasPaths {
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
		ordinal := -1
		if params.ChunkOrdinal != nil {
			ordinal = *params.ChunkOrdinal
		}
		sl, el := params.StartLine, params.EndLine
		if ordinal < 0 && !params.Full {
			if sl == 0 && el == 0 {
				sl, el = 1, 120
			} else if sl > 0 && (el == 0 || el-sl > 120) {
				el = sl + 120
			}
		}
		ctxResp, err := target.Engine.GetFileContextAtRef(ctx, params.Path, params.Ref, ordinal, sl, el)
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
		return jsonToolResult(ctxResp)

	case "get_github_thread":
		var params struct {
			Repo        string `json:"repo,omitempty"`
			Number      int    `json:"number"`
			ExcludeBots bool   `json:"exclude_bots,omitempty"`
			Offset      int    `json:"offset,omitempty"`
			Limit       int    `json:"limit,omitempty"`
		}
		if err := json.Unmarshal(args, &params); err != nil {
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
		var sel struct {
			Repo string `json:"repo,omitempty"`
		}
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_retain: " + err.Error())
		}
		var input memory.RetainInput
		if err := json.Unmarshal(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_retain: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(sel.Repo, input.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		if target.Name == "global" && strings.TrimSpace(input.Namespace) == "" {
			input.Namespace = "global"
		}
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
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_recall: " + err.Error())
		}
		var opts memory.RecallOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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
		var sel struct {
			Repo string `json:"repo,omitempty"`
		}
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_invalidate: " + err.Error())
		}
		var input memory.InvalidateInput
		if err := json.Unmarshal(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_invalidate: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(sel.Repo, "")
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		mv, err := target.Memory.Invalidate(ctx, input)
		if err != nil {
			return errToolResult(err.Error())
		}
		if s.multiMode || target.Name == "global" {
			mv.Repo = target.Name
		}
		return jsonToolResult(mv)

	case "memory_link":
		var sel struct {
			Repo string `json:"repo,omitempty"`
		}
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_link: " + err.Error())
		}
		var input memory.LinkInput
		if err := json.Unmarshal(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_link: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(sel.Repo, input.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		if target.Name == "global" && strings.TrimSpace(input.Namespace) == "" {
			input.Namespace = "global"
		}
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
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_graph: " + err.Error())
		}
		var opts memory.GraphQueryOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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
		var sel struct {
			Repo string `json:"repo,omitempty"`
		}
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_handoff: " + err.Error())
		}
		var input memory.HandoffInput
		if err := json.Unmarshal(args, &input); err != nil {
			return errToolResult("invalid arguments for memory_handoff: " + err.Error())
		}
		target, err := s.resolveMemoryTarget(sel.Repo, input.Namespace)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Memory == nil {
			return errToolResult("repository memory service is temporarily unavailable (reopen pending)")
		}
		if target.Name == "global" && strings.TrimSpace(input.Namespace) == "" {
			input.Namespace = "global"
		}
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
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_pack: " + err.Error())
		}
		var opts memory.PackOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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
		var sel struct {
			Repo                  string `json:"repo,omitempty"`
			IncludeTurnPromotions *bool  `json:"include_turn_promotions,omitempty"`
		}
		if err := json.Unmarshal(args, &sel); err != nil {
			return errToolResult("invalid arguments for memory_consolidate: " + err.Error())
		}
		var opts memory.ConsolidateOptions
		if err := json.Unmarshal(args, &opts); err != nil {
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
				raw, _ := json.MarshalIndent(res, "", "  ")
				return toolCallResult{
					Content: []toolContent{{Type: "text", Text: fmt.Sprintf("sync completed with errors: %v\n%s", syncErr, string(raw))}},
					IsError: true,
				}
			}
			return jsonToolResult(res)
		}
		target, err := s.resolveOneTarget(targetRepo)
		if err != nil {
			return errToolResult(err.Error())
		}
		if target.Ctrl == nil {
			return errToolResult("sync_now is unavailable in read-only mode")
		}
		res, err := target.Ctrl.TriggerSync(ctx, doRepo, doGitHub, doMaintain)
		if err != nil {
			raw, _ := json.MarshalIndent(res, "", "  ")
			return toolCallResult{
				Content: []toolContent{{Type: "text", Text: fmt.Sprintf("sync completed with errors: %v\n%s", err, string(raw))}},
				IsError: true,
			}
		}
		return jsonToolResult(res)

	case "status":
		var params struct {
			Repo string `json:"repo,omitempty"`
		}
		if err := json.Unmarshal(args, &params); err != nil {
			return errToolResult("invalid arguments for status: " + err.Error())
		}
		if strings.TrimSpace(params.Repo) != "" {
			target, err := s.resolveOneTarget(params.Repo)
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

func jsonToolResult(v any) toolCallResult {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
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

// ServeHTTP implements Streamable HTTP MCP transport on POST /mcp and
// low-resource Server-Sent Events push delivery on GET /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept, Last-Event-ID, Mcp-Session-Id, X-Agent-Id, X-Session-Id, X-Conversation-Id, X-Agent-Host, X-Client-Name, X-Client-Version, X-Harness, X-Model, X-TreeDB-Code-Only")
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
		resp := rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "empty request body"}}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(resp)
		return
	}
	reqCtx := r.Context()
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-TreeDB-Code-Only")), "1") ||
		strings.EqualFold(strings.TrimSpace(r.Header.Get("X-TreeDB-Code-Only")), "true") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("code_only")), "1") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("code_only")), "true") {
		reqCtx = withCodeOnly(reqCtx, true)
	}
	mcpSess := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	var methodPeek struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(body, &methodPeek)
	assignedSess := ""
	if methodPeek.Method == "initialize" && mcpSess == "" {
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
	}
	reqCtx = context.WithValue(reqCtx, reqMetaContextKey{}, meta)
	if mcpSess != "" {
		s.bindSessionAgent(mcpSess, meta)
	}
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
	_, _ = w.Write(resp)
	_, _ = w.Write([]byte("\n"))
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
		resp, err := s.HandleMessage(ctx, line)
		if err != nil {
			return err
		}
		if len(resp) == 0 {
			continue
		}
		if _, err := out.Write(append(resp, '\n')); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// RunStdioProxy forwards newline-delimited MCP JSON-RPC requests on in to a
// running daemon over sockPath (auto-starting it via autoStartArgs if needed).
func RunStdioProxy(ctx context.Context, sockPath string, autoStartArgs []string, in io.Reader, out io.Writer) error {
	return RunStdioProxyWithCodeOnly(ctx, sockPath, autoStartArgs, in, out, false)
}

func RunStdioProxyWithCodeOnly(ctx context.Context, sockPath string, autoStartArgs []string, in io.Reader, out io.Writer, codeOnly bool) error {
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
		if codeOnly {
			req.Header.Set("X-TreeDB-Code-Only", "1")
		}
		writeProxyErr := func(msg string) error {
			var peek struct {
				ID json.RawMessage `json:"id"`
			}
			if json.Unmarshal(line, &peek) == nil && len(bytes.TrimSpace(peek.ID)) == 0 {
				return nil // notification
			}
			id := peek.ID
			if len(bytes.TrimSpace(id)) == 0 {
				id = json.RawMessage("null")
			}
			b, _ := json.Marshal(rpcResponse{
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

func ensureDaemonSocket(ctx context.Context, sockPath string, autoStartArgs []string) error {
	if canDialUnix(sockPath) {
		return nil
	}
	if len(autoStartArgs) == 0 {
		return fmt.Errorf("daemon socket %q is not listening (start `treedb-repo-mcp daemon` first)", sockPath)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable for daemon auto-start: %w", err)
	}
	cmd := exec.Command(exe, autoStartArgs...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("auto-start daemon: %w", err)
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if canDialUnix(sockPath) {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for auto-started daemon on %s", sockPath)
}

func canDialUnix(sockPath string) bool {
	c, err := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func toolDefinitions(hasEmbedder, memoryOnly, codeOnly, multiMode bool) []toolDefinition {
	modeDesc := "Search mode (default: lexical; hybrid/vector require configured embeddings)."
	searchDesc := "Unified search across repo code/docs and GitHub issues/PRs/comments."
	if hasEmbedder {
		modeDesc = "Search mode (default: hybrid; lexical/hybrid/vector available)."
		searchDesc = "Unified hybrid/lexical/vector search across repo code/docs and GitHub issues/PRs/comments."
	}
	all := []toolDefinition{
		{
			Name:        "list_repos",
			Description: "List mounted repos with HEAD/indexed SHA, lag, symbols, disk usage, and health.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "register_repo",
			Description: "Clone and mount a GitHub repo (owner/repo) or local path into the live multi-repo daemon.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"github_repo":        map[string]any{"type": "string", "description": "GitHub slug \"owner/repo\"."},
					"path":               map[string]any{"type": "string", "description": "Existing local dir path."},
					"name":               map[string]any{"type": "string", "description": "Canonical repo name."},
					"aliases":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Alternate repo names."},
					"include_extensions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Extra extensions to index."},
					"pinned":             map[string]any{"type": "boolean", "description": "Exempt from idle eviction (default: false)."},
					"disable_github":     map[string]any{"type": "boolean", "description": "Skip GitHub indexing."},
					"added_by":           map[string]any{"type": "string", "description": "Agent ID registering this repo."},
					"wait_lexical_sec":   map[string]any{"type": "integer", "description": "Wait seconds for lexical+symbol sync (default: 15, max: 60)."},
				},
			},
		},
		{
			Name:        "remove_repo",
			Description: "Unmount a repo from the live multi-repo daemon and optionally delete its data.",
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
			Description: "Record an agent turn to the telemetry store for /dashboard.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_id":      map[string]any{"type": "string", "description": "Agent ID."},
					"session_id":    map[string]any{"type": "string", "description": "Session ID."},
					"host":          map[string]any{"type": "string", "description": "Host name."},
					"repo":          map[string]any{"type": "string", "description": "Repo slug."},
					"task_ref":      map[string]any{"type": "string", "description": "Issue/PR/task ref."},
					"branch":        map[string]any{"type": "string", "description": "Git branch."},
					"head_sha":      map[string]any{"type": "string", "description": "Git HEAD SHA."},
					"status":        map[string]any{"type": "string", "enum": []string{"working", "blocked", "done", "failed", "idle"}, "description": "Turn status (default: working)."},
					"summary":       map[string]any{"type": "string", "description": "1-2 sentence turn summary."},
					"tools_used":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Key tools used."},
					"files_touched": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Repo-relative files touched."},
					"next_action":   map[string]any{"type": "string", "description": "Concise next step."},
				},
				"required": []string{"agent_id", "session_id", "summary"},
			},
		},
		{
			Name:        "search",
			Description: searchDesc,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":              map[string]any{"type": "string", "description": "Repo name (multi-repo)."},
					"repos":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Repos for fan-out."},
					"ref":               map[string]any{"type": "string", "description": "Git ref/SHA/HEAD for commit-exact search."},
					"query":             map[string]any{"type": "string", "description": "Query text."},
					"sources":           map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"repo", "issues", "prs", "comments"}}, "description": "Sources (default: all)."},
					"mode":              map[string]any{"type": "string", "enum": []string{"lexical", "hybrid", "vector"}, "description": modeDesc},
					"vector_mode":       map[string]any{"type": "string", "enum": []string{"quantized_rerank", "exact"}},
					"operator":          map[string]any{"type": "string", "enum": []string{"or", "and"}},
					"query_mode":        map[string]any{"type": "string", "enum": []string{"literal", "boolean"}},
					"fuzzy":             map[string]any{"type": "string", "enum": []string{"auto", "off", "variants"}},
					"exclude_bots":      map[string]any{"type": "boolean", "description": "Exclude GitHub bots."},
					"top_k":             map[string]any{"type": "integer", "description": "Max hits (default: 10)."},
					"max_per_parent":    map[string]any{"type": "integer", "description": "Max hits/file or thread."},
					"response_mode":     map[string]any{"type": "string", "enum": []string{"locations", "compact", "passage", "chunk"}, "description": "Payload format."},
					"max_passage_runes": map[string]any{"type": "integer", "description": "Max runes for passage mode."},
					"dedupe_content":    map[string]any{"type": "boolean", "description": "Collapse duplicate repo hits (default: true)."},
					"explain":           map[string]any{"type": "boolean", "description": "Include telemetry."},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "search_code",
			Description: "Search repo code/docs or list files by path_prefix/path_glob (omit query to list matching files).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string"},
					"repos":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":                 map[string]any{"type": "string", "description": "Git ref/SHA/HEAD."},
					"query":               map[string]any{"type": "string", "description": "Query text (omit with path_prefix/path_glob to list files)."},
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
					"path_glob":           map[string]any{"type": "string", "description": "Path/filename glob or comma/pipe-separated patterns (e.g. \"*argkmin*,*dispatcher*\"); omit query to list files."},
					"exclude_tests":       map[string]any{"type": "boolean", "description": "Exclude test files."},
					"top_k":               map[string]any{"type": "integer", "description": "Max hits (default: 12 in locations, 50 in file-list mode)."},
					"max_chunks_per_file": map[string]any{"type": "integer"},
					"response_mode":       map[string]any{"type": "string", "enum": []string{"locations", "compact", "passage", "chunk"}, "description": "Default: locations."},
					"max_passage_runes":   map[string]any{"type": "integer"},
					"dedupe_content":      map[string]any{"type": "boolean"},
					"explain":             map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "search_github",
			Description: "Search GitHub issues, PRs, reviews, and comments with metadata filters.",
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
				"required": []string{"query"},
			},
		},
		{
			Name:        "phrase_search",
			Description: "Exact/proximity phrase search (or batch phrases). Defaults to compact unique-file locations.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":              map[string]any{"type": "string"},
					"repos":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":               map[string]any{"type": "string", "description": "Git ref/SHA/HEAD."},
					"phrase":            map[string]any{"type": "string", "description": "Phrase to match."},
					"phrases":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch phrases (up to 6); boosts multi-match files."},
					"slop":              map[string]any{"type": "integer", "description": "Max intervening tokens (0=exact)."},
					"collection":        map[string]any{"type": "string", "enum": []string{"repo", "gh_items", "gh_comments"}},
					"top_dir":           map[string]any{"type": "string"},
					"ext":               map[string]any{"type": "string"},
					"exclude_bots":      map[string]any{"type": "boolean"},
					"exclude_tests":     map[string]any{"type": "boolean", "description": "Exclude test files."},
					"state":             map[string]any{"type": "string", "enum": []string{"open", "closed", "merged"}},
					"body_only":         map[string]any{"type": "boolean"},
					"exact_literal":     map[string]any{"type": "boolean"},
					"dedupe_content":    map[string]any{"type": "boolean"},
					"top_k":             map[string]any{"type": "integer", "description": "Max hits (default: 20 in locations)."},
					"max_per_parent":    map[string]any{"type": "integer"},
					"response_mode":     map[string]any{"type": "string", "enum": []string{"locations", "compact", "passage", "chunk"}, "description": "Default: locations."},
					"max_passage_runes": map[string]any{"type": "integer"},
					"explain":           map[string]any{"type": "boolean"},
				},
			},
		},
		{
			Name:        "find_symbol",
			Description: "AST symbol lookup (single name, batch names, or file outline via path/paths) with optional body and caller_files.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":         map[string]any{"type": "string"},
					"repos":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ref":          map[string]any{"type": "string", "description": "Git ref/SHA/HEAD."},
					"name":         map[string]any{"type": "string", "description": "Symbol or qualified name."},
					"names":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch symbol names (up to 10)."},
					"query":        map[string]any{"type": "string", "description": "Alias for name."},
					"path":         map[string]any{"type": "string", "description": "File filter or single-file AST outline."},
					"paths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch file paths (up to 24) for AST outlines."},
					"path_prefix":  map[string]any{"type": "string"},
					"kind":         map[string]any{"type": "string", "description": "func|method|struct|interface|class|trait|enum|type|const|var|macro."},
					"lang":         map[string]any{"type": "string"},
					"top_dir":      map[string]any{"type": "string"},
					"defs_only":    map[string]any{"type": "boolean", "description": "Definitions only."},
					"include_body": map[string]any{"type": "boolean", "description": "Attach source body (<=80 lines)."},
					"top_k":        map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "code_graph",
			Description: "AST call graph: summary, call_tree (2-hop callers+callees), callers, callees, blast_radius/impact, call_path.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":          map[string]any{"type": "string"},
					"ref":           map[string]any{"type": "string", "description": "Git ref/SHA/HEAD."},
					"symbol":        map[string]any{"type": "string", "description": "Target symbol."},
					"symbols":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Batch root symbols (up to 8) for call_tree."},
					"name":          map[string]any{"type": "string", "description": "Alias for symbol."},
					"query":         map[string]any{"type": "string", "description": "Alias for symbol."},
					"target":        map[string]any{"type": "string", "description": "Destination symbol for call_path."},
					"path":          map[string]any{"type": "string"},
					"path_prefix":   map[string]any{"type": "string"},
					"mode":          map[string]any{"type": "string", "enum": []string{"summary", "call_tree", "callers", "callees", "blast_radius", "impact", "call_path"}},
					"depth":         map[string]any{"type": "integer"},
					"include_body":  map[string]any{"type": "boolean"},
					"include_tests": map[string]any{"type": "boolean"},
					"top_k":         map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "get_file_context",
			Description: "Fetch indexed file lines/chunks for a path (default 1..120 unless full=true) or batch up to 16 paths.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo": map[string]any{"type": "string"},
					"ref":  map[string]any{"type": "string", "description": "Git ref/SHA/HEAD."},
					"path": map[string]any{"type": "string", "description": "Relative path (exclusive with paths)."},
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
						"description": "Batch up to 16 path strings or {path,start_line,end_line}.",
					},
					"chunk_ordinal": map[string]any{"type": "integer"},
					"start_line":    map[string]any{"type": "integer"},
					"end_line":      map[string]any{"type": "integer"},
					"full":          map[string]any{"type": "boolean", "description": "Bypass 1..120 line default."},
				},
			},
		},
		{
			Name:        "get_github_thread",
			Description: "Reconstruct a GitHub issue/PR body and chronological comments/reviews.",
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
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string", "description": "Repo name or \"global\"."},
					"namespace":           map[string]any{"type": "string"},
					"kind":                map[string]any{"type": "string", "enum": []string{"architecture", "invariant", "decision", "gotcha", "runbook", "preference", "fact", "procedure"}},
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
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                      map[string]any{"type": "string"},
					"repos":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"query":                     map[string]any{"type": "string"},
					"branch":                    map[string]any{"type": "string"},
					"namespace":                 map[string]any{"type": "string"},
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
			Description: "Inspect active agents, sessions, recent turns, active/stale leases, and unread inbox. Pass heartbeat=true with agent_id to record live presence.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_id":      map[string]any{"type": "string"},
					"heartbeat":     map[string]any{"type": "boolean"},
					"session_id":    map[string]any{"type": "string"},
					"host":          map[string]any{"type": "string"},
					"client":        map[string]any{"type": "string"},
					"repo":          map[string]any{"type": "string"},
					"branch":        map[string]any{"type": "string"},
					"task_ref":      map[string]any{"type": "string"},
					"summary":       map[string]any{"type": "string"},
					"status":        map[string]any{"type": "string", "enum": []string{"online", "working", "blocked", "done", "failed", "idle", "offline"}},
					"state":         map[string]any{"type": "string", "enum": []string{"all", "online", "active", "active_or_online", "push_ready", "idle", "stale"}},
					"since_minutes": map[string]any{"type": "integer"},
					"include_stale": map[string]any{"type": "boolean"},
					"limit":         map[string]any{"type": "integer"},
				},
			},
		},
		{
			Name:        "agent_message",
			Description: "Send, read inbox, ack, or wait for durable agent/user messages (direct agent_id or \"*\" broadcast; SSE/piggyback push; secret-scanned).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":          map[string]any{"type": "string", "enum": []string{"send", "inbox", "ack", "wait"}},
					"from_agent_id":   map[string]any{"type": "string"},
					"to_agent_id":     map[string]any{"type": "string", "description": "Recipient agent_id or \"*\" broadcast."},
					"agent_id":        map[string]any{"type": "string"},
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
			Description: "Cooperative heartbeat lease for claiming PRs, issues, branches, or paths with monotonic fence_token, path-overlap checks, and audited overrides.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":       map[string]any{"type": "string", "enum": []string{"acquire", "heartbeat", "release", "override", "inspect", "list"}},
					"resource":     map[string]any{"type": "string", "description": "Canonical key e.g. \"snissn/gomap#PR-3848\"."},
					"repo":         map[string]any{"type": "string"},
					"agent_id":     map[string]any{"type": "string"},
					"session_id":   map[string]any{"type": "string"},
					"host":         map[string]any{"type": "string"},
					"lease_id":     map[string]any{"type": "string"},
					"branch":       map[string]any{"type": "string"},
					"task_ref":     map[string]any{"type": "string"},
					"summary":      map[string]any{"type": "string"},
					"owned_paths":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"ttl_sec":      map[string]any{"type": "integer"},
					"reason":       map[string]any{"type": "string"},
					"head_sha":     map[string]any{"type": "string"},
					"force":        map[string]any{"type": "boolean"},
					"release_only": map[string]any{"type": "boolean"},
					"status":       map[string]any{"type": "string", "enum": []string{"open", "active", "stale", "released", "overridden", "all"}},
					"limit":        map[string]any{"type": "integer"},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "sync_now",
			Description: "Trigger incremental repo sync, GitHub sync, and/or TreeDB maintenance.",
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
			Name:        "status",
			Description: "Report repo HEAD vs indexed SHA, sync health, disk usage, and index counters.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo": map[string]any{"type": "string"},
				},
			},
		},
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
	if codeOnly {
		out := make([]toolDefinition, 0, 8)
		for _, td := range all {
			if isCodeOnlyTool(td.Name, multiMode) {
				out = append(out, td)
			}
		}
		return out
	}
	return all
}
