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
	store      *store.Store
	engine     *search.Engine
	mem        *memory.Service
	coordMu    sync.Mutex
	coord      *coord.Service
	coordStore *store.Store
	ctrl       SyncController
	multiMode  bool
	memoryOnly bool
	targets    []RepoTarget
	byLower    map[string]int
	multiCtrl     MultiSyncController
	dynCtrl       DynamicMultiController
	sessionMu     sync.RWMutex
	sessionAgents map[string]requestAgentMeta
}

type reqMetaContextKey struct{}

type fileContextPathArg struct {
	Path         string `json:"path"`
	ChunkOrdinal *int   `json:"chunk_ordinal,omitempty"`
	StartLine    int    `json:"start_line,omitempty"`
	EndLine      int    `json:"end_line,omitempty"`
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
	defs := toolDefinitions(true, false)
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
			"instructions": s.serverInstructions(),
		}
	case "notifications/initialized", "notifications/cancelled":
		if isNotification {
			return nil, nil
		}
		result = map[string]any{}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": toolDefinitions(s.hasAnyEmbedder(), s.memoryOnly)}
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
	if s.memoryOnly {
		return "TreeDB standalone Agentic Memory & Coordination server (zero external services). " +
			"Call memory_pack at the start of a task to load the active branch handoff, top hybrid Knowledge Base memories, and 1-hop graph context inside a strict token budget. " +
			"Call memory_retain (with linked_paths, linked_symbols, entities, and relations) ONLY for evergreen Knowledge Base entries (architecture, invariants, design decisions, gotchas, runbooks, preferences) — NEVER store chronological sprint/PR completion reports or Handoff notes via memory_retain (use register_turn for Activity Log milestones and memory_handoff for transient branch state). " +
			"Scope active bug/incident working handoffs (memory_handoff -> memory_pack) to the current branch or namespace=\"incident:<id>\" when compacting context or handing off to a subagent (never leak transient fault state across unrelated incidents). " +
			"Use memory_link and memory_graph for entity relationships, memory_consolidate for duplicate cleanup, and memory_invalidate to retire outdated facts. " +
			"Coordinate across parallel agents with agent_activity, register_turn (call ONCE at task/run start with status=\"working\", optionally at major milestones, and ONCE when the autonomous run finishes or hands back to the user with status=\"done\"|\"idle\"|\"blocked\"|\"failed\" — do NOT call on every micro-step or CI/timer poll; stay working while waiting on CI/builds/subagents), agent_message (send/inbox/ack/wait direct or broadcast '*'), and optional cooperative heartbeat leases via agent_lease (acquire/heartbeat/release/override with monotonic fence_token and audited overrides)."
	}
	return "Use treedb-repo-mcp FIRST before local recursive grep/rg scans or GitHub API pagination whenever researching or navigating any registered or GitHub repository. " +
		"Start by calling list_repos; if a needed repository is not mounted, call register_repo(github_repo=\"owner/repo\", pinned=false, wait_lexical_sec=15) so lexical and AST symbol search are ready in seconds. " +
		"Prefer find_symbol(defs_only=true, include_body=true) for symbol definitions, code_graph(symbol=..., mode=\"summary\"|\"callers\"|\"callees\"|\"blast_radius\"|\"call_path\") for AST call-graph / impact / call-chain traversal, search_code(response_mode=\"passage\") for token-efficient code/doc excerpts, phrase_search for exact strings/errors, get_file_context for targeted line windows, and search_github(exclude_bots=true) + get_github_thread for issues and PRs. Pass ref=\"HEAD\" (or a commit SHA) for commit-exact verification. " +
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
	if s.memoryOnly && !isMemoryOnlyTool(name) {
		return errToolResult(fmt.Sprintf("tool %q is unavailable in memory-serve mode", name))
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
		targets, err := s.resolveSearchTargets(sel)
		if err != nil {
			return errToolResult(err.Error())
		}
		res, err := s.runFanOutSymbols(ctx, targets, opts)
		if err != nil {
			return errToolResult(err.Error())
		}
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
				reqs[i] = search.FileContextRequest{
					Path:         p.Path,
					StartLine:    p.StartLine,
					EndLine:      p.EndLine,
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
		ctxResp, err := target.Engine.GetFileContextAtRef(ctx, params.Path, params.Ref, ordinal, params.StartLine, params.EndLine)
		if err != nil {
			return errToolResult(err.Error())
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

func jsonToolResult(v any) toolCallResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errToolResult("encode result: " + err.Error())
	}
	return toolCallResult{
		Content: []toolContent{{Type: "text", Text: string(b)}},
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
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept, Last-Event-ID, Mcp-Session-Id, X-Agent-Id, X-Session-Id, X-Conversation-Id, X-Agent-Host, X-Client-Name, X-Client-Version, X-Harness, X-Model")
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

func toolDefinitions(hasEmbedder, memoryOnly bool) []toolDefinition {
	modeDesc := "Search modality (default: lexical; hybrid/vector require configured embeddings)."
	searchDesc := "Unified search across repository code/docs, GitHub issues, pull requests, and issue/PR comments/reviews. Supports full-text BM25F (default) and optional semantic vector / Hybrid RRF when an embedding provider is configured."
	if hasEmbedder {
		modeDesc = "Search modality (default: hybrid; lexical/hybrid/vector available)."
		searchDesc = "Unified search across repository code/docs, GitHub issues, pull requests, and issue/PR comments/reviews. Supports weighted Hybrid RRF (default), full-text BM25F (lexical), and semantic vector search."
	}
	all := []toolDefinition{
		{
			Name:        "list_repos",
			Description: "List all repositories mounted in this server along with their HEAD vs indexed commit SHA, commit lag, watcher state, disk usage, symbol count, pinned/auto-managed status, embedding backfill state, and health (green, syncing, stale, error).",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "register_repo",
			Description: "Dynamically clone (shallow mirror) and mount a GitHub repository (owner/repo) or local path into the running multi-repo daemon with zero restart. Indexes lexically + AST symbols immediately (~5-30s) and queues background GPU embedding backfill automatically; unpinned repos auto-evict after repo_idle_ttl (default 14d).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"github_repo":        map[string]any{"type": "string", "description": "GitHub repository slug in \"owner/repo\" format (e.g. \"snissn/gomap\" or any accessible GitHub repo)."},
					"path":               map[string]any{"type": "string", "description": "Optional existing local directory path on the server (omit to auto-clone github_repo into managed_mirrors_dir)."},
					"name":               map[string]any{"type": "string", "description": "Optional canonical repo name (defaults to github_repo or directory basename)."},
					"aliases":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional alternative repo names or slugs (merged onto existing repo if already mounted)."},
					"include_extensions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional extra file extensions to include when indexing (e.g. [\"json\", \"csv\"]). Fails closed on conflict if already mounted."},
					"pinned":             map[string]any{"type": "boolean", "description": "If true, exempt this repo from automatic idle eviction (default: false for agent-added repos)."},
					"disable_github":     map[string]any{"type": "boolean", "description": "Optional override to skip indexing GitHub issues/PRs/comments for this repo."},
					"added_by":           map[string]any{"type": "string", "description": "Optional agent identifier recording who registered this repo."},
					"wait_lexical_sec":   map[string]any{"type": "integer", "description": "Seconds to wait for Stage 1 lexical+symbol indexing before returning (default: 15, max: 60)."},
				},
			},
		},
		{
			Name:        "remove_repo",
			Description: "Unmount a repository from the live multi-repo daemon, stop its watchers/pollers, and optionally delete its managed mirror and TreeDB data directory. Refuses to remove pinned repos unless force=true.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":        map[string]any{"type": "string", "description": "Repository name to remove."},
					"force":       map[string]any{"type": "boolean", "description": "Allow removing a pinned repository (default: false)."},
					"delete_data": map[string]any{"type": "boolean", "description": "Delete managed TreeDB data dir and managed mirror checkout (default: false for non-managed, always true for auto_managed)."},
				},
				"required": []string{"repo"},
			},
		},
		{
			Name:        "register_turn",
			Description: "Record a task/run status checkpoint into TreeDB telemetry and update live Active/Inactive presence on /dashboard. Call ONCE with status=\"working\" when starting an autonomous task/run (and optionally at major milestones), and ONCE with status=\"done\", \"idle\", \"blocked\", or \"failed\" when finishing the run or handing control back to the user. Do NOT call on every model wakeup, tool step, or CI/timer poll — stay working while waiting on CI, builds, tests, or subagents (zero-token harness hooks and regular MCP calls keep presence warm). Built-in secret scanning rejects credentials.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_id":      map[string]any{"type": "string", "description": "Stable agent identity (e.g. \"codex-185\", \"agy-laptop\", \"pi-gomap\")."},
					"session_id":    map[string]any{"type": "string", "description": "Conversation or session identifier."},
					"host":          map[string]any{"type": "string", "description": "Optional host machine name (e.g. \"host185\", \"laptop\")."},
					"repo":          map[string]any{"type": "string", "description": "Repository being worked on (e.g. \"snissn/gomap\")."},
					"task_ref":      map[string]any{"type": "string", "description": "Optional issue, PR, or packet reference (e.g. \"PR#82\", \"issue#412\")."},
					"branch":        map[string]any{"type": "string", "description": "Optional active git branch."},
					"head_sha":      map[string]any{"type": "string", "description": "Optional current git HEAD SHA."},
					"status":        map[string]any{"type": "string", "enum": []string{"working", "blocked", "done", "failed", "idle"}, "description": "Current turn status (default: working)."},
					"summary":       map[string]any{"type": "string", "description": "Concise 1-2 sentence summary of what this turn accomplished or investigated (no secrets/tokens)."},
					"tools_used":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of key tools used this turn."},
					"files_touched": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository-relative files edited or audited."},
					"next_action":   map[string]any{"type": "string", "description": "Optional concise next step."},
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
					"repo":              map[string]any{"type": "string", "description": "Optional repository name when running in multi-repo mode (e.g. \"snissn/gomap\"). Omit to search all mounted repos."},
					"repos":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository names for cross-repo fan-out search."},
					"ref":               map[string]any{"type": "string", "description": "Optional git commit SHA, branch, or HEAD for commit-exact fail-closed overlay search (pins the repo source only; GitHub issues/PRs/comments are unversioned)."},
					"query":             map[string]any{"type": "string", "description": "Search query text."},
					"sources":           map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"repo", "issues", "prs", "comments"}}, "description": "Subset of sources to search (default: all four)."},
					"mode":              map[string]any{"type": "string", "enum": []string{"lexical", "hybrid", "vector"}, "description": modeDesc},
					"vector_mode":       map[string]any{"type": "string", "enum": []string{"quantized_rerank", "exact"}, "description": "Vector search candidate mode (default: quantized_rerank; exact uses full FP32 graph traversal)."},
					"operator":          map[string]any{"type": "string", "enum": []string{"or", "and"}, "description": "Multi-term lexical operator (default: or)."},
					"query_mode":        map[string]any{"type": "string", "enum": []string{"literal", "boolean"}, "description": "Lexical query parser mode (default: literal; boolean supports AND/OR/NOT/phrases)."},
					"fuzzy":             map[string]any{"type": "string", "enum": []string{"auto", "off", "variants"}, "description": "Bounded B-tree lexicon fuzzy expansion mode (default: auto expands OOV terms; variants also expands spelling variants; off disables)."},
					"exclude_bots":      map[string]any{"type": "boolean", "description": "Exclude bot-authored GitHub issues, PRs, and comments (uses TreeDB index_state_postfilter)."},
					"top_k":             map[string]any{"type": "integer", "description": "Maximum results to return (default: 10, max: 100)."},
					"max_per_parent":    map[string]any{"type": "integer", "description": "Maximum chunks per file or comments per thread (default: 2)."},
					"response_mode":     map[string]any{"type": "string", "enum": []string{"compact", "passage", "chunk"}, "description": "Hit payload format: compact (default 240-rune snippet), passage (focused line-snapped passage, omitting verbose fields for token savings), or chunk (full indexed chunk body)."},
					"max_passage_runes": map[string]any{"type": "integer", "description": "Maximum UTF-8 runes for response_mode=passage (default: 900, range 120..4000)."},
					"dedupe_content":    map[string]any{"type": "boolean", "description": "Collapse verbatim duplicate/mirrored repo hits (default: true), preferring canonical paths over archive/sources/ copies and recording collapsed paths in duplicate_paths. Set false to return all raw copies."},
					"explain":           map[string]any{"type": "boolean", "description": "Include TreeDB execution statistics and explain telemetry."},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "search_code",
			Description: "Search repository prose and source code chunks with scalar metadata filters (top_dir, sub_dir, ext, lang, path, path_prefix) and per-file chunk collapsing.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string", "description": "Optional repository name in multi-repo mode (e.g. \"snissn/gomap\")."},
					"repos":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository names for cross-repo search."},
					"ref":                 map[string]any{"type": "string", "description": "Optional git commit SHA, branch, or HEAD for commit-exact fail-closed overlay search."},
					"query":               map[string]any{"type": "string", "description": "Search query text."},
					"mode":                map[string]any{"type": "string", "enum": []string{"lexical", "hybrid", "vector"}, "description": modeDesc},
					"vector_mode":         map[string]any{"type": "string", "enum": []string{"quantized_rerank", "exact"}, "description": "Vector search candidate mode (default: quantized_rerank; exact uses full FP32 graph traversal)."},
					"operator":            map[string]any{"type": "string", "enum": []string{"or", "and"}},
					"query_mode":          map[string]any{"type": "string", "enum": []string{"literal", "boolean"}},
					"fuzzy":               map[string]any{"type": "string", "enum": []string{"auto", "off", "variants"}, "description": "Bounded B-tree lexicon fuzzy expansion (default: auto)."},
					"top_dir":             map[string]any{"type": "string", "description": "Top-level directory filter (e.g. \"docs\", \"src\", \".\" for repo root)."},
					"sub_dir":             map[string]any{"type": "string", "description": "Two-level directory prefix filter (e.g. \"qm-foundations/research-atlas-2026-09\")."},
					"ext":                 map[string]any{"type": "string", "description": "File extension filter (e.g. \"md\", \"go\", \"py\", \"lean\", \"tex\")."},
					"lang":                map[string]any{"type": "string", "description": "Detected language filter (e.g. \"markdown\", \"python\", \"lean\", \"go\", \"latex\")."},
					"path":                map[string]any{"type": "string", "description": "Exact relative file path filter."},
					"path_prefix":         map[string]any{"type": "string", "description": "Relative file path prefix filter."},
					"top_k":               map[string]any{"type": "integer", "description": "Maximum results (default: 10, max: 100)."},
					"max_chunks_per_file": map[string]any{"type": "integer", "description": "Maximum chunks returned per file (default: 2)."},
					"response_mode":       map[string]any{"type": "string", "enum": []string{"compact", "passage", "chunk"}, "description": "Hit payload format: compact (default), passage (focused line-snapped passage with passage_start_line/passage_end_line), or chunk (full chunk body)."},
					"max_passage_runes":   map[string]any{"type": "integer", "description": "Maximum UTF-8 runes for response_mode=passage (default: 900, range 120..4000)."},
					"dedupe_content":      map[string]any{"type": "boolean", "description": "Collapse verbatim duplicate/mirrored repo hits (default: true), preferring canonical paths over archive/sources/ copies and recording collapsed paths in duplicate_paths. Set false to return all raw copies."},
					"explain":             map[string]any{"type": "boolean", "description": "Include TreeDB execution telemetry."},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "search_github",
			Description: "Search GitHub issues, pull requests, reviews, and review/issue comments with filters for scope, state, author, exclude_bots, label, comment_kind, issue/PR number range, and updated_at time window.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":              map[string]any{"type": "string", "description": "Optional repository name in multi-repo mode."},
					"repos":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository names for cross-repo GitHub search."},
					"query":             map[string]any{"type": "string", "description": "Search query text."},
					"scope":             map[string]any{"type": "string", "enum": []string{"all", "issues", "prs", "comments"}, "description": "Which GitHub entities to search (default: all)."},
					"mode":              map[string]any{"type": "string", "enum": []string{"lexical", "hybrid", "vector"}, "description": modeDesc},
					"vector_mode":       map[string]any{"type": "string", "enum": []string{"quantized_rerank", "exact"}, "description": "Vector search candidate mode (default: quantized_rerank; exact uses full FP32 graph traversal)."},
					"operator":          map[string]any{"type": "string", "enum": []string{"or", "and"}},
					"query_mode":        map[string]any{"type": "string", "enum": []string{"literal", "boolean"}},
					"fuzzy":             map[string]any{"type": "string", "enum": []string{"auto", "off", "variants"}, "description": "Bounded B-tree lexicon fuzzy expansion (default: auto)."},
					"state":             map[string]any{"type": "string", "enum": []string{"open", "closed", "merged"}, "description": "Filter issues/PRs by state."},
					"author":            map[string]any{"type": "string", "description": "Filter by GitHub login (case-insensitive)."},
					"exclude_bots":      map[string]any{"type": "boolean", "description": "Exclude bot-authored items and comments (handles >4096 matching docs via index_state_postfilter)."},
					"label":             map[string]any{"type": "string", "description": "Filter issues/PRs containing this label (case-insensitive)."},
					"comment_kind":      map[string]any{"type": "string", "enum": []string{"issue_comment", "review", "review_comment"}, "description": "Filter comments by kind."},
					"number_min":        map[string]any{"type": "integer", "description": "Minimum issue/PR number (inclusive)."},
					"number_max":        map[string]any{"type": "integer", "description": "Maximum issue/PR number (inclusive)."},
					"updated_after":     map[string]any{"type": "string", "description": "Filter items updated at or after RFC3339 or YYYY-MM-DD."},
					"updated_before":    map[string]any{"type": "string", "description": "Filter items updated at or before RFC3339 or YYYY-MM-DD."},
					"top_k":             map[string]any{"type": "integer", "description": "Maximum results (default: 10, max: 100)."},
					"max_per_thread":    map[string]any{"type": "integer", "description": "Maximum comment hits returned per issue/PR thread (default: 2)."},
					"response_mode":     map[string]any{"type": "string", "enum": []string{"compact", "passage", "chunk"}, "description": "Hit payload format: compact (default), passage (focused passage omitting verbose fields), or chunk (full chunk body)."},
					"max_passage_runes": map[string]any{"type": "integer", "description": "Maximum UTF-8 runes for response_mode=passage (default: 900, range 120..4000)."},
					"explain":           map[string]any{"type": "boolean", "description": "Include TreeDB execution telemetry."},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "phrase_search",
			Description: "Exact phrase or proximity (slop) search over TreeDB text-v2 positional postings, supporting broad scalar postfilters and parent chunk collapse.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":           map[string]any{"type": "string", "description": "Optional repository name in multi-repo mode."},
					"repos":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository names for cross-repo phrase search."},
					"ref":            map[string]any{"type": "string", "description": "Optional git commit SHA, branch, or HEAD for commit-exact fail-closed phrase search (collection=repo)."},
					"phrase":         map[string]any{"type": "string", "description": "Phrase terms to match in order within slop."},
					"slop":           map[string]any{"type": "integer", "description": "Maximum intervening tokens allowed (0 = exact phrase)."},
					"collection":     map[string]any{"type": "string", "enum": []string{"repo", "gh_items", "gh_comments"}, "description": "Target collection (default: repo)."},
					"top_dir":        map[string]any{"type": "string", "description": "Optional top_dir filter (for repo collection)."},
					"ext":            map[string]any{"type": "string", "description": "Optional extension filter (for repo collection)."},
					"exclude_bots":   map[string]any{"type": "boolean", "description": "Optional bot filter (for gh_items/gh_comments)."},
					"state":          map[string]any{"type": "string", "enum": []string{"open", "closed", "merged"}, "description": "Optional state filter (for gh_items)."},
					"body_only":      map[string]any{"type": "boolean", "description": "Require the phrase match to appear in chunk body text (exclude path/heading/title-only matches)."},
					"exact_literal":  map[string]any{"type": "boolean", "description": "Require a case-insensitive single-line exact substring match (preserving punctuation/whitespace) on top of native positional candidate retrieval."},
					"dedupe_content": map[string]any{"type": "boolean", "description": "Collapse repo hits with identical chunk bodies (e.g. canonical/mirrored pages) and record collapsed paths in duplicate_paths."},
					"top_k":          map[string]any{"type": "integer", "description": "Maximum results (default: 10, max: 100)."},
					"max_per_parent": map[string]any{"type": "integer", "description": "Maximum chunks/comments per parent (default: 2)."},
					"explain":        map[string]any{"type": "boolean", "description": "Include TreeDB execution telemetry."},
				},
				"required": []string{"phrase"},
			},
		},
		{
			Name:        "find_symbol",
			Description: "Look up AST-extracted symbol definitions and declarations (functions, methods, structs, classes, interfaces, traits, types, enums, constants, variables, macros) across Go, C, C++, Rust, Python, TypeScript, JavaScript, and Java. Ranks true definitions above header prototypes and implementation files above headers/tests.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":         map[string]any{"type": "string", "description": "Optional repository name in multi-repo mode."},
					"repos":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository names for cross-repo symbol lookup."},
					"ref":          map[string]any{"type": "string", "description": "Optional git commit SHA, branch, or HEAD for commit-exact fail-closed symbol lookup."},
					"name":         map[string]any{"type": "string", "description": "Symbol name or qualified name (e.g. shrink_folio_list, Store.FlushAll, Engine::flush)."},
					"kind":         map[string]any{"type": "string", "description": "Optional symbol kind filter (func, method, struct, interface, class, trait, enum, type, const, var, macro)."},
					"lang":         map[string]any{"type": "string", "description": "Optional language filter (go, c, cpp, rust, python, typescript, javascript, java)."},
					"top_dir":      map[string]any{"type": "string", "description": "Optional top-level directory filter (e.g. mm, internal, src)."},
					"defs_only":    map[string]any{"type": "boolean", "description": "Return only symbol definitions (is_def=true), excluding forward declarations and header prototypes."},
					"include_body": map[string]any{"type": "boolean", "description": "Attach the source code body (capped at 80 lines) for each matched symbol so callers can inspect or edit in one round-trip."},
					"top_k":        map[string]any{"type": "integer", "description": "Maximum results (default: 10, max: 100)."},
				},
				"required": []string{"name"},
			},
		},
		{
			Name:        "code_graph",
			Description: "Traverse the AST call graph for a symbol: callers (who calls X), callees (what X calls), multi-hop blast_radius/impact (what breaks & which tests to run if X changes), shortest call_path (A -> B), or one-shot summary (definition + callers + callees + 2-hop impact). Supports fail-closed commit-pinned ref overlays.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":          map[string]any{"type": "string", "description": "Optional repository name in multi-repo mode."},
					"ref":           map[string]any{"type": "string", "description": "Optional git commit SHA, branch, or HEAD for commit-exact fail-closed call-graph traversal."},
					"symbol":        map[string]any{"type": "string", "description": "Target symbol name or qualified name (e.g. SearchSymbols, Store.Close)."},
					"target":        map[string]any{"type": "string", "description": "Destination symbol name for mode=call_path (shortest call chain symbol -> target)."},
					"path":          map[string]any{"type": "string", "description": "Optional relative file path filter to disambiguate duplicate symbol names."},
					"mode":          map[string]any{"type": "string", "enum": []string{"summary", "callers", "callees", "blast_radius", "impact", "call_path"}, "description": "Traversal mode: summary (default one-shot), callers, callees, blast_radius/impact, or call_path."},
					"depth":         map[string]any{"type": "integer", "description": "Max hop depth (blast_radius: 1..3 default 2; call_path: 1..6 default 5)."},
					"include_body":  map[string]any{"type": "boolean", "description": "Attach target symbol source body (capped at 80 lines) for single-hop context."},
					"include_tests": map[string]any{"type": "boolean", "description": "Include test-file callers (default: true; set false to focus on production call sites)."},
					"top_k":         map[string]any{"type": "integer", "description": "Maximum callers/callees/impact nodes returned (default: 25, max: 100)."},
				},
				"required": []string{"symbol"},
			},
		},
		{
			Name:        "get_file_context",
			Description: "Fetch indexed chunk(s) and surrounding context for a repository file path (or batch up to 16 paths under one consistent snapshot/ref) by chunk_ordinal (±1 neighbor) or line range [start_line, end_line]. Reports snapshot metadata plus explicit status and skip_reason (e.g. excluded_extension, too_large, empty_or_binary, not_found, not_indexed_yet) when no chunks are stored.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo": map[string]any{"type": "string", "description": "Repository name (required when multiple repos are mounted)."},
					"ref":  map[string]any{"type": "string", "description": "Optional git commit SHA, branch, or HEAD to read exact file context at that commit."},
					"path": map[string]any{"type": "string", "description": "Repository-relative file path (mutually exclusive with paths)."},
					"paths": map[string]any{
						"type":     "array",
						"maxItems": search.MaxFileContextBatch,
						"items": map[string]any{
							"oneOf": []map[string]any{
								{
									"type":        "string",
									"description": "Repository-relative file path shorthand.",
								},
								{
									"type": "object",
									"properties": map[string]any{
										"path":          map[string]any{"type": "string", "description": "Repository-relative file path."},
										"start_line":    map[string]any{"type": "integer", "description": "Return chunks overlapping start_line..end_line."},
										"end_line":      map[string]any{"type": "integer", "description": "End line (inclusive)."},
										"chunk_ordinal": map[string]any{"type": "integer", "description": "Target chunk ordinal (returns ordinal-1..ordinal+1)."},
									},
									"required": []string{"path"},
								},
							},
						},
						"description": "Batch of up to 16 file context requests (each either a file path string or an object with path and optional line/chunk filters) fetched under one consistent snapshot/ref (mutually exclusive with path).",
					},
					"chunk_ordinal": map[string]any{"type": "integer", "description": "Target chunk ordinal (returns ordinal-1..ordinal+1). Omit to fetch all or line-filtered chunks."},
					"start_line":    map[string]any{"type": "integer", "description": "Return chunks overlapping start_line..end_line."},
					"end_line":      map[string]any{"type": "integer", "description": "End line (inclusive)."},
				},
			},
		},
		{
			Name:        "get_github_thread",
			Description: "Reconstruct a GitHub issue or pull request body along with its chronological comments, reviews, and inline review comments (with optional bot filtering and pagination).",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":         map[string]any{"type": "string", "description": "Repository name (required when multiple repos are mounted)."},
					"number":       map[string]any{"type": "integer", "description": "GitHub issue or pull request number."},
					"exclude_bots": map[string]any{"type": "boolean", "description": "Omit bot-authored comments/reviews."},
					"offset":       map[string]any{"type": "integer", "description": "Pagination offset into chronological comments (default: 0)."},
					"limit":        map[string]any{"type": "integer", "description": "Maximum comments to return (default: 30)."},
				},
				"required": []string{"number"},
			},
		},
		{
			Name:        "memory_retain",
			Description: "Persist an evergreen Knowledge Base entry (architecture, invariant, decision, gotcha, runbook, preference, fact, or procedure) inside TreeDB's agent_memories collection with optional hybrid vector indexing, built-in secret scanning, prompt-injection detection, near-duplicate protection, and immutable versioning via supersedes_id. ONLY store timeless knowledge here — do NOT store chronological sprint/PR completion summaries or Handoff logs via memory_retain (use register_turn for Activity Log milestones and memory_handoff for transient branch state). Use repo=\"global\" (or namespace=\"global\") for cross-repo/user knowledge.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string", "description": "Repository name or \"global\" for cross-repo/user memories (required when multiple repos are mounted unless namespace=\"global\")."},
					"namespace":           map[string]any{"type": "string", "description": "Memory namespace (default: repo:<name>, or \"global\" when repo=\"global\")."},
					"kind":                map[string]any{"type": "string", "enum": []string{"architecture", "invariant", "decision", "gotcha", "runbook", "preference", "fact", "procedure"}, "description": "Knowledge Base category (default: fact)."},
					"tier":                map[string]any{"type": "string", "enum": []string{"handoff", "episodic", "semantic", "procedural"}, "description": "Memory lifecycle tier (default: procedural for kind=procedure, else semantic)."},
					"title":               map[string]any{"type": "string", "description": "Short summary title."},
					"body":                map[string]any{"type": "string", "description": "Memory content (max 64 KiB; secrets/tokens are automatically rejected)."},
					"tags":                map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional tags for filtering and ranking."},
					"linked_paths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Repository-relative file paths this memory refers to (auto-linked into memory_edges and enables git code-drift warnings)."},
					"linked_symbols":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "AST symbol names this memory refers to (auto-linked into memory_edges)."},
					"entities":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional named entities mentioned by this memory (auto-linked into memory_edges)."},
					"relations":           map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"src": map[string]any{"type": "string"}, "relation": map[string]any{"type": "string"}, "dst": map[string]any{"type": "string"}, "confidence": map[string]any{"type": "number"}, "valid_from": map[string]any{"type": "string"}, "valid_until": map[string]any{"type": "string"}}, "required": []string{"src", "relation", "dst"}}, "description": "Optional explicit directed entity-relation triples attached to this memory."},
					"linked_commit_sha":   map[string]any{"type": "string", "description": "Git commit SHA at which linked code was observed (auto-detected from HEAD if omitted)."},
					"supersedes_id":       map[string]any{"type": "string", "description": "Optional prior memory ID to supersede with version+1 (marks prior version inactive)."},
					"ttl_seconds":         map[string]any{"type": "integer", "description": "Optional expiration TTL in seconds (0 = durable)."},
					"valid_from":          map[string]any{"type": "string", "description": "Optional RFC3339 or YYYY-MM-DD start of bi-temporal validity window (defaults to now)."},
					"valid_until":         map[string]any{"type": "string", "description": "Optional RFC3339 or YYYY-MM-DD end of bi-temporal validity window (empty = open-ended)."},
					"verification_status": map[string]any{"type": "string", "enum": []string{"unverified", "test_verified", "pr_merged", "owner_confirmed"}, "description": "Evidence/verification level for soft ranking (default: unverified)."},
					"confidence":          map[string]any{"type": "number", "description": "Optional confidence score in (0, 1] (default: 0.7)."},
					"source_turn_id":      map[string]any{"type": "string", "description": "Optional telemetry turn ID that produced this memory."},
					"source_agent_id":     map[string]any{"type": "string", "description": "Optional agent ID that wrote this memory."},
					"dedupe_mode":         map[string]any{"type": "string", "enum": []string{"warn", "auto_supersede", "off"}, "description": "Write-time near-duplicate handling within the same namespace+kind (default: warn)."},
				},
				"required": []string{"body"},
			},
		},
		{
			Name:        "memory_recall",
			Description: "Search or filter retained agent memories with hybrid BM25F+vector retrieval (when configured), bi-temporal as_of point-in-time filtering, soft verification/recency ranking, prompt-injection framing, and automatic git code-drift warnings. Use repo=\"global\" for cross-repo memories or omit repo/repos to search all mounted repos + global.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                      map[string]any{"type": "string", "description": "Optional repository name or \"global\" in multi-repo mode."},
					"repos":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository names (may include \"global\") for cross-repo recall."},
					"query":                     map[string]any{"type": "string", "description": "Optional search query (omit to list by filters)."},
					"mode":                      map[string]any{"type": "string", "enum": []string{"hybrid", "lexical", "vector"}, "description": "Retrieval mode (default: hybrid when memory vectors are enabled, else lexical)."},
					"namespace":                 map[string]any{"type": "string", "description": "Optional namespace filter."},
					"kind":                      map[string]any{"type": "string", "enum": []string{"fact", "decision", "gotcha", "preference", "procedure"}, "description": "Optional kind filter."},
					"tier":                      map[string]any{"type": "string", "enum": []string{"handoff", "episodic", "semantic", "procedural"}, "description": "Optional lifecycle tier filter."},
					"verification_status":       map[string]any{"type": "string", "enum": []string{"unverified", "test_verified", "pr_merged", "owner_confirmed"}, "description": "Optional exact verification status filter."},
					"min_confidence":            map[string]any{"type": "number", "description": "Optional minimum confidence score filter in (0, 1]."},
					"as_of":                     map[string]any{"type": "string", "description": "Optional RFC3339 or YYYY-MM-DD point-in-time filter against valid_from..valid_until (also enables historical versions valid at that instant)."},
					"tag":                       map[string]any{"type": "string", "description": "Optional tag filter."},
					"linked_path":               map[string]any{"type": "string", "description": "Optional linked repository-relative path filter."},
					"ref":                       map[string]any{"type": "string", "description": "Optional git ref/SHA against which to check code drift (defaults to repo HEAD; fails closed if invalid)."},
					"include_inactive":          map[string]any{"type": "boolean", "description": "Include superseded or invalidated memory versions (default: false)."},
					"include_expired":           map[string]any{"type": "boolean", "description": "Include TTL-expired memories (default: false)."},
					"exclude_injection_flagged": map[string]any{"type": "boolean", "description": "Exclude memories flagged with prompt-injection signals (default: false)."},
					"graph_hops":                map[string]any{"type": "integer", "enum": []int{0, 1, 2}, "description": "Optional 1–2 hop native entity-relation graph expansion over memory_edges (default: 0)."},
					"top_k":                     map[string]any{"type": "integer", "description": "Maximum memories to return (default: 10, max: 100)."},
				},
			},
		},
		{
			Name:        "memory_link",
			Description: "Create or update a bi-temporal directed entity-relation edge (src --relation--> dst) in TreeDB's native memory_edges collection with built-in secret scanning. Supports repo=\"global\".",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":        map[string]any{"type": "string", "description": "Repository name or \"global\" (required when multiple repos are mounted unless namespace=\"global\")."},
					"namespace":   map[string]any{"type": "string", "description": "Memory namespace (default: repo:<name>, or \"global\" when repo=\"global\")."},
					"src":         map[string]any{"type": "string", "description": "Source entity identifier (e.g. \"host185\", \"path:internal/store/store.go\", \"symbol:Store.Maintain\")."},
					"relation":    map[string]any{"type": "string", "description": "Directed relation verb (e.g. \"depends_on\", \"hosted_on\", \"fixes\", \"tunnels_to\")."},
					"dst":         map[string]any{"type": "string", "description": "Destination entity identifier."},
					"memory_id":   map[string]any{"type": "string", "description": "Optional provenance memory ID."},
					"confidence":  map[string]any{"type": "number", "description": "Optional edge confidence in (0, 1] (default: 0.8)."},
					"valid_from":  map[string]any{"type": "string", "description": "Optional RFC3339 or YYYY-MM-DD validity start."},
					"valid_until": map[string]any{"type": "string", "description": "Optional RFC3339 or YYYY-MM-DD validity end."},
				},
				"required": []string{"src", "relation", "dst"},
			},
		},
		{
			Name:        "memory_graph",
			Description: "Traverse 1–2 hops from an entity over TreeDB's native embedded memory_edges graph with bi-temporal as_of filtering and optional linked memory materialization (<2ms). Omit repo/repos to fan out across all mounted repos + global.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":             map[string]any{"type": "string", "description": "Optional repository name or \"global\"."},
					"repos":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repository names (may include \"global\")."},
					"entity":           map[string]any{"type": "string", "description": "Seed entity identifier (e.g. \"host185\", \"internal/store/store.go\", \"Store.Maintain\")."},
					"relation":         map[string]any{"type": "string", "description": "Optional relation verb filter."},
					"namespace":        map[string]any{"type": "string", "description": "Optional namespace filter."},
					"direction":        map[string]any{"type": "string", "enum": []string{"both", "out", "in"}, "description": "Traversal direction (default: both)."},
					"hops":             map[string]any{"type": "integer", "enum": []int{1, 2}, "description": "Number of BFS hops (1 or 2; default: 1)."},
					"as_of":            map[string]any{"type": "string", "description": "Optional RFC3339 or YYYY-MM-DD point-in-time validity filter."},
					"include_inactive": map[string]any{"type": "boolean", "description": "Include deactivated/superseded edges (default: false)."},
					"include_memories": map[string]any{"type": "boolean", "description": "Materialize agent memories referenced by discovered edges (default: false)."},
					"max_edges":        map[string]any{"type": "integer", "description": "Maximum edges to return (default: 50, max: 200)."},
				},
				"required": []string{"entity"},
			},
		},
		{
			Name:        "memory_handoff",
			Description: "Write or supersede the single active session handoff ledger for a repository/branch (summary, completed, blockers, next_steps, linked_paths) so the next agent session starts with crisp continuity.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                map[string]any{"type": "string", "description": "Repository name or \"global\"."},
					"namespace":           map[string]any{"type": "string", "description": "Optional memory namespace."},
					"branch":              map[string]any{"type": "string", "description": "Git branch name (auto-detected or defaults to \"main\")."},
					"task_ref":            map[string]any{"type": "string", "description": "Optional issue, PR, or sprint reference."},
					"summary":             map[string]any{"type": "string", "description": "Concise summary of current state (required)."},
					"completed":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Completed items in this session."},
					"blockers":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Open blockers or caveats."},
					"next_steps":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Concrete next actions for the following session."},
					"linked_paths":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Key files touched or relevant (enables code-drift checks)."},
					"linked_symbols":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Key AST symbols."},
					"entities":            map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Named entities to link into memory_edges."},
					"source_agent_id":     map[string]any{"type": "string", "description": "Agent ID writing this handoff."},
					"verification_status": map[string]any{"type": "string", "enum": []string{"unverified", "test_verified", "pr_merged", "owner_confirmed"}},
					"ttl_seconds":         map[string]any{"type": "integer", "description": "TTL in seconds (default: 14 days; pass -1 for durable)."},
				},
				"required": []string{"summary"},
			},
		},
		{
			Name:        "memory_pack",
			Description: "Assemble a strictly token-budgeted progressive context block (packed_markdown) combining the active branch handoff, top hybrid/lexical memories, git code-drift warnings, and 1–2 hop graph triples for cold-start agent turns.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                      map[string]any{"type": "string", "description": "Optional repository name or \"global\"."},
					"repos":                     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional list of repos (may include \"global\")."},
					"query":                     map[string]any{"type": "string", "description": "Optional task/topic query to rank relevant memories."},
					"branch":                    map[string]any{"type": "string", "description": "Optional git branch to prioritize its active handoff."},
					"namespace":                 map[string]any{"type": "string", "description": "Optional namespace filter."},
					"max_tokens":                map[string]any{"type": "integer", "description": "Strict token budget (default: 1500, range 200..12000)."},
					"include_handoff":           map[string]any{"type": "boolean", "description": "Include active session handoff first (default: true)."},
					"graph_hops":                map[string]any{"type": "integer", "enum": []int{0, 1, 2}, "description": "Graph neighbor expansion hops (default: 1)."},
					"exclude_injection_flagged": map[string]any{"type": "boolean", "description": "Exclude prompt-injection-flagged memories (default: true)."},
					"ref":                       map[string]any{"type": "string", "description": "Optional git ref/SHA for drift checks."},
					"as_of":                     map[string]any{"type": "string", "description": "Optional point-in-time validity timestamp."},
				},
			},
		},
		{
			Name:        "memory_consolidate",
			Description: "Deterministic, idempotent memory hygiene: archives active near-duplicates (preserving highest-verification winner), decays stale unverified memories without deleting audit history, and surfaces unpromoted completed agent turns for agent confirmation.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":                    map[string]any{"type": "string", "description": "Repository name or \"global\"."},
					"namespace":               map[string]any{"type": "string", "description": "Optional namespace filter."},
					"dry_run":                 map[string]any{"type": "boolean", "description": "Preview consolidation actions without mutating TreeDB (default: false)."},
					"dedupe_threshold":        map[string]any{"type": "number", "description": "Jaccard token similarity threshold for near-duplicate archival (default: 0.80)."},
					"stale_unverified_days":   map[string]any{"type": "integer", "description": "Soft-archive unaccessed unverified non-procedural memories older than N days (default: 30; -1 disables)."},
					"include_turn_promotions": map[string]any{"type": "boolean", "description": "Surface unpromoted completed agent_turns as promotion candidates (default: true)."},
				},
			},
		},
		{
			Name:        "memory_invalidate",
			Description: "Mark a retained agent memory inactive with an optional reason or superseded_by ID without deleting its audit history. Supports repo=\"global\".",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo":          map[string]any{"type": "string", "description": "Repository name or \"global\" (required when multiple repos are mounted)."},
					"id":            map[string]any{"type": "string", "description": "Memory ID to invalidate."},
					"reason":        map[string]any{"type": "string", "description": "Optional invalidation reason."},
					"superseded_by": map[string]any{"type": "string", "description": "Optional replacement memory ID."},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "agent_activity",
			Description: "Discover active agents (with live SSE/piggyback push reachability, unread counts, and lease counts), sessions, recent turns, active/stale leases, and (when agent_id is supplied) unread inbox messages in one call. Pass heartbeat=true with agent_id to announce your own live presence at the same time.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"agent_id":      map[string]any{"type": "string", "description": "Optional calling agent ID (returns unread_count/unread_messages and records presence when heartbeat=true)."},
					"heartbeat":     map[string]any{"type": "boolean", "description": "When true with agent_id, explicitly records/updates this agent's durable presence record."},
					"session_id":    map[string]any{"type": "string", "description": "Optional session identifier (used with heartbeat=true)."},
					"host":          map[string]any{"type": "string", "description": "Optional host machine name (used with heartbeat=true)."},
					"client":        map[string]any{"type": "string", "description": "Optional client label such as claude-code, codex, antigravity, pi (used with heartbeat=true)."},
					"repo":          map[string]any{"type": "string", "description": "Optional repository filter (e.g. \"snissn/gomap\")."},
					"branch":        map[string]any{"type": "string", "description": "Optional active git branch (used with heartbeat=true)."},
					"task_ref":      map[string]any{"type": "string", "description": "Optional PR or issue reference (used with heartbeat=true)."},
					"summary":       map[string]any{"type": "string", "description": "Optional concise status note (used with heartbeat=true)."},
					"status":        map[string]any{"type": "string", "enum": []string{"online", "working", "blocked", "done", "failed", "idle", "offline"}, "description": "Optional session/turn status filter (or presence status when heartbeat=true)."},
					"state":         map[string]any{"type": "string", "enum": []string{"all", "online", "active", "active_or_online", "push_ready", "idle", "stale"}, "description": "Optional active_agents liveness/push filter."},
					"since_minutes": map[string]any{"type": "integer", "description": "Optional lookback window in minutes for active agents, sessions, and turns."},
					"include_stale": map[string]any{"type": "boolean", "description": "Include expired/stale leases alongside active leases (default: true)."},
					"limit":         map[string]any{"type": "integer", "description": "Maximum recent turns to return (default: 25, max: 200)."},
				},
			},
		},
		{
			Name:        "agent_message",
			Description: "Send, read, acknowledge, or wait for durable agent-to-agent and user-to-agent messages (direct to an agent_id or broadcast to \"*\"). Messages push immediately to SSE/wait subscribers and automatically piggyback onto the recipient's next MCP tool response when idle. Secret-scanned before persistence.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":          map[string]any{"type": "string", "enum": []string{"send", "inbox", "ack", "wait"}, "description": "Operation: send a message, read inbox, ack message ID(s), or wait (low-resource blocking wait up to 30s for new messages)."},
					"from_agent_id":   map[string]any{"type": "string", "description": "Sender agent ID (required for action=\"send\")."},
					"to_agent_id":     map[string]any{"type": "string", "description": "Recipient agent ID or \"*\" / \"all\" for fleet broadcast (required for action=\"send\")."},
					"agent_id":        map[string]any{"type": "string", "description": "Calling agent ID (required for action=\"inbox\", \"ack\", and \"wait\")."},
					"subject":         map[string]any{"type": "string", "description": "Optional concise subject line."},
					"body":            map[string]any{"type": "string", "description": "Message content (required for action=\"send\"; secret-scanned)."},
					"repo":            map[string]any{"type": "string", "description": "Optional repository scope or filter."},
					"task_ref":        map[string]any{"type": "string", "description": "Optional PR, issue, or task reference (e.g. \"PR#3848\")."},
					"thread_id":       map[string]any{"type": "string", "description": "Optional conversation thread identifier."},
					"priority":        map[string]any{"type": "string", "enum": []string{"normal", "high", "urgent"}, "description": "Message priority (default: normal)."},
					"ttl_sec":         map[string]any{"type": "integer", "description": "Message TTL in seconds (default: 7 days, max: 30 days)."},
					"unread_only":     map[string]any{"type": "boolean", "description": "For action=\"inbox\": return only unacknowledged messages (default: true)."},
					"include_expired": map[string]any{"type": "boolean", "description": "For action=\"inbox\": include expired messages (default: false)."},
					"limit":           map[string]any{"type": "integer", "description": "Maximum messages to return (default: 20, max: 100)."},
					"message_id":      map[string]any{"type": "string", "description": "Single message ID to acknowledge (action=\"ack\")."},
					"message_ids":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Multiple message IDs to acknowledge (action=\"ack\")."},
					"timeout_sec":     map[string]any{"type": "integer", "description": "For action=\"wait\": max seconds to block waiting for push delivery (default: 20, max: 30)."},
					"after_id":        map[string]any{"type": "string", "description": "For action=\"wait\": only return messages newer than this message ID."},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "agent_lease",
			Description: "Optional cooperative heartbeat lease service for claiming PRs, issues, branches, or path scopes (e.g. resource=\"snissn/gomap#PR-3848\"). Includes monotonic fence_token, path-overlap collision checks, automatic stale expiry if heartbeats stop, and audited override/retire with automatic notification to the previous holder.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":       map[string]any{"type": "string", "enum": []string{"acquire", "heartbeat", "release", "override", "inspect", "list"}, "description": "Lease operation."},
					"resource":     map[string]any{"type": "string", "description": "Canonical lease key (e.g. \"snissn/gomap#PR-3848\", \"issue:412\", \"branch:feat/foo\")."},
					"repo":         map[string]any{"type": "string", "description": "Optional repository name (enables owned_paths overlap detection and filtering)."},
					"agent_id":     map[string]any{"type": "string", "description": "Stable agent identity claiming, renewing, releasing, or overriding the lease."},
					"session_id":   map[string]any{"type": "string", "description": "Optional session identifier."},
					"host":         map[string]any{"type": "string", "description": "Optional host machine name."},
					"lease_id":     map[string]any{"type": "string", "description": "Optional lease_id returned by acquire (recommended on heartbeat/release so superseded leases fail fast)."},
					"branch":       map[string]any{"type": "string", "description": "Optional active git branch."},
					"task_ref":     map[string]any{"type": "string", "description": "Optional PR or issue reference."},
					"summary":      map[string]any{"type": "string", "description": "Concise description of work being performed under this lease."},
					"owned_paths":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional repo-relative files/directories this agent intends to edit (detects overlapping active leases in the same repo)."},
					"ttl_sec":      map[string]any{"type": "integer", "description": "Lease heartbeat TTL in seconds (default: 300, range: 15..86400). Must heartbeat before expiry or lease becomes stale."},
					"reason":       map[string]any{"type": "string", "description": "Required audited reason for action=\"override\"; optional release note for action=\"release\"."},
					"head_sha":     map[string]any{"type": "string", "description": "Optional final commit SHA recorded on action=\"release\"."},
					"force":        map[string]any{"type": "boolean", "description": "Required (true) for action=\"override\" when overriding an actively heartbeating (non-stale) lease."},
					"release_only": map[string]any{"type": "boolean", "description": "For action=\"override\": revoke/retire the lease without acquiring it for agent_id."},
					"status":       map[string]any{"type": "string", "enum": []string{"open", "active", "stale", "released", "overridden", "all"}, "description": "For action=\"list\": status filter (default: open = active + stale)."},
					"limit":        map[string]any{"type": "integer", "description": "For action=\"list\": maximum leases to return (default: 100)."},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "sync_now",
			Description: "Trigger an immediate incremental repository sync (including safe remote fast-forward when git polling is enabled), GitHub updatedAt sync, and/or TreeDB text-v2 maintenance/compaction on the live daemon.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target_repo": map[string]any{"type": "string", "description": "Optional repository name in multi-repo mode; omit to sync all mounted repositories."},
					"repo":        map[string]any{"type": "boolean", "description": "Run incremental local repository sync (default: true)."},
					"github":      map[string]any{"type": "boolean", "description": "Run incremental GitHub issues/PRs/comments sync (default: true)."},
					"maintain":    map[string]any{"type": "boolean", "description": "Force TreeDB text-v2 posting-block sealing and storage compaction (default: false)."},
				},
			},
		},
		{
			Name:        "status",
			Description: "Report repository HEAD vs indexed HEAD, GitHub sync watermarks, daemon watcher/poller health, embedding config, disk usage, and O(1) TreeDB text-v2 index status counters. In multi-repo mode, returns unified status across all mounted repos unless repo is specified.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo": map[string]any{"type": "string", "description": "Optional repository name to inspect a single repository's detailed status."},
				},
			},
		},
	}
	if !memoryOnly {
		return all
	}
	out := make([]toolDefinition, 0, 8)
	for _, td := range all {
		if isMemoryOnlyTool(td.Name) {
			out = append(out, td)
		}
	}
	return out
}
