package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

type mcpSessionIDContextKey struct{}

func mcpSessionIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(mcpSessionIDContextKey{}).(string); ok {
		return v
	}
	return ""
}

// rebindSessionPushUnlocked dynamically rebinds any live GET /mcp SSE push
// stream registered under mcpSessionID (and optionally sessionID) strictly
// OUTSIDE both s.sessionMu and s.runtimeMu, passing the monotonic bindSeq
// captured under s.sessionMu.Lock() so out-of-order concurrent rebinds cannot
// overwrite a newer session binding.
func (s *Server) rebindSessionPushUnlocked(mcpSessionID, agentID, sessionID, host string, bindSeq uint64) {
	if s == nil || mcpSessionID == "" || agentID == "" {
		return
	}
	s.runtimeMu.RLock()
	coordSvc, err := s.activeCoord()
	s.runtimeMu.RUnlock()
	if err != nil || coordSvc == nil {
		return
	}
	coordSvc.RebindSessionPushVersioned(context.Background(), mcpSessionID, agentID, sessionID, host, "", bindSeq)
	if sessionID != "" && !strings.EqualFold(sessionID, mcpSessionID) && coordSvc.HasSessionPush(sessionID) {
		coordSvc.RebindSessionPushVersioned(context.Background(), sessionID, agentID, sessionID, host, "", bindSeq)
	}
}

// rebindExistingSessionPushUnlocked rebinds a live session-only push stream
// (e.g., X-Session-Id without Mcp-Session-Id) strictly outside s.sessionMu and
// s.runtimeMu, returning immediately with zero work when no live session stream
// exists.
func (s *Server) rebindExistingSessionPushUnlocked(sessionID, agentID, host string) {
	if s == nil || sessionID == "" || agentID == "" {
		return
	}
	s.runtimeMu.RLock()
	coordSvc, err := s.activeCoord()
	s.runtimeMu.RUnlock()
	if err != nil || coordSvc == nil || !coordSvc.HasSessionPush(sessionID) {
		return
	}
	coordSvc.RebindSessionPush(context.Background(), sessionID, agentID, sessionID, host, "")
}

func (s *Server) bindSessionAgent(mcpSessionID string, meta requestAgentMeta) {
	mcpSessionID = strings.TrimSpace(mcpSessionID)
	if s == nil || mcpSessionID == "" {
		return
	}
	if strings.TrimSpace(meta.AgentID) == "" &&
		strings.TrimSpace(meta.ClientName) == "" &&
		strings.TrimSpace(meta.Harness) == "" &&
		strings.TrimSpace(meta.Model) == "" &&
		strings.TrimSpace(meta.UserAgent) == "" {
		return
	}
	s.sessionMu.Lock()
	if s.sessionAgents == nil {
		s.sessionAgents = make(map[string]requestAgentMeta)
	}
	// Cap map size to avoid unbounded growth in long-lived servers.
	if len(s.sessionAgents) > 2048 {
		for k := range s.sessionAgents {
			if k == mcpSessionID {
				continue
			}
			delete(s.sessionAgents, k)
			if len(s.sessionAgents) <= 1024 {
				break
			}
		}
	}
	prev := s.sessionAgents[mcpSessionID]
	oldAgentID := prev.AgentID
	oldSessionID := prev.SessionID
	if meta.AgentID != "" {
		prev.AgentID = meta.AgentID
	}
	if meta.SessionID != "" && (prev.SessionID == "" || prev.SessionID == mcpSessionID || meta.SessionID != mcpSessionID) {
		prev.SessionID = meta.SessionID
	}
	if meta.TransportSessionID != "" {
		prev.TransportSessionID = meta.TransportSessionID
	} else if prev.TransportSessionID == "" {
		prev.TransportSessionID = mcpSessionID
	}
	if meta.Host != "" {
		prev.Host = meta.Host
	}
	if meta.ClientName != "" {
		prev.ClientName = meta.ClientName
	}
	if meta.ClientVersion != "" {
		prev.ClientVersion = meta.ClientVersion
	}
	if meta.Harness != "" && (prev.Harness == "" || isGenericHarness(prev.Harness) || !isGenericHarness(meta.Harness)) {
		prev.Harness = meta.Harness
	}
	if meta.UserAgent != "" {
		prev.UserAgent = meta.UserAgent
	}
	if meta.Model != "" {
		prev.Model = meta.Model
	}
	rebindAgent := strings.TrimSpace(prev.AgentID)
	rebindSession := strings.TrimSpace(prev.SessionID)
	rebindHost := strings.TrimSpace(prev.Host)
	shouldRebind := rebindAgent != "" && (oldAgentID == "" || !strings.EqualFold(oldAgentID, rebindAgent) || (rebindSession != "" && !strings.EqualFold(oldSessionID, rebindSession)))
	if shouldRebind {
		s.sessionBindSeq++
		prev.BindSeq = s.sessionBindSeq
	}
	s.sessionAgents[mcpSessionID] = prev
	rebindSeq := prev.BindSeq
	// CRITICAL lock order: release s.sessionMu BEFORE acquiring runtimeMu/coordMu
	// or executing TreeDB inbox catch-up inside RebindSessionPush.
	s.sessionMu.Unlock()

	if shouldRebind {
		s.rebindSessionPushUnlocked(mcpSessionID, rebindAgent, rebindSession, rebindHost, rebindSeq)
	}
}

func isGenericHarness(h string) bool {
	switch strings.ToLower(strings.TrimSpace(h)) {
	case "", "go-http", "node", "python", "curl":
		return true
	default:
		return false
	}
}

func inferHarness(clientName, userAgent, agentID string) string {
	hay := strings.ToLower(strings.TrimSpace(clientName + " " + userAgent + " " + agentID))
	if hay == "" {
		return ""
	}
	switch {
	case strings.Contains(hay, "antigravity") || strings.Contains(hay, "agy-"):
		return "antigravity"
	case strings.Contains(hay, "codex"):
		return "codex"
	case strings.Contains(hay, "claude"):
		return "claude-code"
	case strings.Contains(hay, "cursor"):
		return "cursor"
	case strings.EqualFold(strings.TrimSpace(clientName), "pi") || strings.Contains(hay, "pi-treedb") || strings.Contains(hay, "pi-coding-agent") || strings.HasPrefix(strings.ToLower(strings.TrimSpace(agentID)), "pi-"):
		return "pi"
	case strings.Contains(hay, "windsurf"):
		return "windsurf"
	case strings.Contains(hay, "vscode") || strings.Contains(hay, "copilot"):
		return "vscode"
	case strings.Contains(hay, "curl"):
		return "curl"
	case strings.Contains(hay, "python"):
		return "python"
	case strings.Contains(hay, "go-http-client"):
		return "go-http"
	case strings.Contains(hay, "node") || strings.Contains(hay, "undici"):
		return "node"
	default:
		if strings.TrimSpace(clientName) != "" {
			return strings.ToLower(strings.TrimSpace(clientName))
		}
		return ""
	}
}

func (s *Server) lookupSessionAgent(mcpSessionID string) requestAgentMeta {
	mcpSessionID = strings.TrimSpace(mcpSessionID)
	if s == nil || mcpSessionID == "" {
		return requestAgentMeta{}
	}
	s.sessionMu.RLock()
	defer s.sessionMu.RUnlock()
	return s.sessionAgents[mcpSessionID]
}

// resolveHarnessFromMeta resolves the active client harness from per-request
// metadata, bound MCP session metadata, and caller agentID with precedence:
// explicit non-generic request Harness -> explicit non-generic bound session
// Harness -> non-generic inferred harness (ClientName/UserAgent/agentID) ->
// explicit/bound generic fallback.
func resolveHarnessFromMeta(reqMeta, bound requestAgentMeta, agentID string) string {
	reqH := strings.TrimSpace(reqMeta.Harness)
	if reqH != "" && !isGenericHarness(reqH) {
		return strings.ToLower(reqH)
	}
	boundH := strings.TrimSpace(bound.Harness)
	if boundH != "" && !isGenericHarness(boundH) {
		return strings.ToLower(boundH)
	}
	clientName := strings.TrimSpace(reqMeta.ClientName)
	if clientName == "" {
		clientName = strings.TrimSpace(bound.ClientName)
	}
	userAgent := strings.TrimSpace(reqMeta.UserAgent)
	if userAgent == "" {
		userAgent = strings.TrimSpace(bound.UserAgent)
	}
	inferred := inferHarness(clientName, userAgent, agentID)
	if inferred != "" && !isGenericHarness(inferred) {
		return inferred
	}
	if reqH != "" {
		return strings.ToLower(reqH)
	}
	if boundH != "" {
		return strings.ToLower(boundH)
	}
	return inferred
}

// resolveRequestHarness resolves the active client harness for the request with
// precedence: explicit request context Harness -> bound MCP session Harness ->
// inferred harness from ClientName/UserAgent/agentID.
func (s *Server) resolveRequestHarness(ctx context.Context, agentID string) string {
	meta := agentMetaFromContext(ctx)
	var bound requestAgentMeta
	if mcpSess := mcpSessionIDFromContext(ctx); mcpSess != "" && s != nil {
		bound = s.lookupSessionAgent(mcpSess)
	}
	return resolveHarnessFromMeta(meta, bound, agentID)
}

// resolveEffectiveSessionID picks the most specific session identifier for the
// request: explicit tool arg -> explicit X-Session-Id/X-Conversation-Id header
// -> canonical session previously bound to this MCP transport session -> MCP
// transport session fallback.
func (s *Server) resolveEffectiveSessionID(ctx context.Context, explicit string) string {
	sid, _ := s.resolveEffectiveSessionIDSource(ctx, explicit)
	return sid
}

func (s *Server) resolveEffectiveSessionIDSource(ctx context.Context, explicit string) (string, bool) {
	if sid := strings.TrimSpace(explicit); sid != "" {
		return sid, false
	}
	meta := agentMetaFromContext(ctx)
	mcpSess := mcpSessionIDFromContext(ctx)
	metaSID := strings.TrimSpace(meta.SessionID)
	if metaSID != "" && metaSID != mcpSess {
		return metaSID, false
	}
	if mcpSess != "" {
		if bound := strings.TrimSpace(s.lookupSessionAgent(mcpSess).SessionID); bound != "" {
			return bound, bound == mcpSess
		}
	}
	if metaSID != "" {
		return metaSID, metaSID == mcpSess
	}
	return mcpSess, mcpSess != ""
}

type toolAgentPeek struct {
	AgentID       string `json:"agent_id"`
	FromAgentID   string `json:"from_agent_id"`
	SourceAgentID string `json:"source_agent_id"`
	AddedBy       string `json:"added_by"`
	SessionID     string `json:"session_id"`
	Host          string `json:"host"`
	Repo          string `json:"repo"`
	TargetRepo    string `json:"target_repo"`
	Action        string `json:"action"`
}

// resolveOrBindSessionAgent atomically reads and updates the bound agent/session
// metadata for mcpSessionID under a single s.sessionMu.Lock(), ensuring an
// implicit request (hasExplicitSession == false) never overwrites a newer
// explicit canonical session bound concurrently by another request. Any dynamic
// SSE push rebind runs strictly AFTER releasing s.sessionMu and OUTSIDE s.runtimeMu.
func (s *Server) resolveOrBindSessionAgent(mcpSessionID string, explicit requestAgentMeta, hasExplicitSession bool) requestAgentMeta {
	mcpSessionID = strings.TrimSpace(mcpSessionID)
	if s == nil || mcpSessionID == "" {
		return explicit
	}
	s.sessionMu.Lock()
	if s.sessionAgents == nil {
		s.sessionAgents = make(map[string]requestAgentMeta)
	}
	prev := s.sessionAgents[mcpSessionID]
	oldAgentID := prev.AgentID
	oldSessionID := prev.SessionID

	resolved := prev
	if explicit.AgentID != "" {
		resolved.AgentID = explicit.AgentID
	}
	if explicit.Host != "" {
		resolved.Host = explicit.Host
	}
	if hasExplicitSession && explicit.SessionID != "" {
		resolved.SessionID = explicit.SessionID
	} else if resolved.SessionID == "" {
		if explicit.SessionID != "" {
			resolved.SessionID = explicit.SessionID
		} else {
			resolved.SessionID = mcpSessionID
		}
	}
	if resolved.TransportSessionID == "" {
		resolved.TransportSessionID = mcpSessionID
	}

	var rebindAgent, rebindSession, rebindHost string
	var rebindSeq uint64
	shouldRebind := false
	if resolved.AgentID != "" {
		if len(s.sessionAgents) > 2048 {
			for k := range s.sessionAgents {
				if k == mcpSessionID {
					continue
				}
				delete(s.sessionAgents, k)
				if len(s.sessionAgents) <= 1024 {
					break
				}
			}
		}
		next := prev
		if explicit.AgentID != "" {
			next.AgentID = explicit.AgentID
		}
		if explicit.Host != "" {
			next.Host = explicit.Host
		}
		if hasExplicitSession && explicit.SessionID != "" {
			next.SessionID = explicit.SessionID
		} else if next.SessionID == "" {
			next.SessionID = resolved.SessionID
		}
		if next.TransportSessionID == "" {
			next.TransportSessionID = mcpSessionID
		}
		rebindAgent = strings.TrimSpace(next.AgentID)
		rebindSession = strings.TrimSpace(next.SessionID)
		rebindHost = strings.TrimSpace(next.Host)
		shouldRebind = rebindAgent != "" && (oldAgentID == "" || !strings.EqualFold(oldAgentID, rebindAgent) || (rebindSession != "" && !strings.EqualFold(oldSessionID, rebindSession)))
		if shouldRebind {
			s.sessionBindSeq++
			next.BindSeq = s.sessionBindSeq
		}
		s.sessionAgents[mcpSessionID] = next
		rebindSeq = next.BindSeq
		resolved.BindSeq = next.BindSeq
	}
	// CRITICAL lock order: release s.sessionMu BEFORE rebinding push streams.
	s.sessionMu.Unlock()

	if shouldRebind {
		s.rebindSessionPushUnlocked(mcpSessionID, rebindAgent, rebindSession, rebindHost, rebindSeq)
	}
	return resolved
}

func (s *Server) resolveCallerAgent(ctx context.Context, args jsoncodec.RawMessage) (agentID, sessionID, host, repo, action string) {
	meta := agentMetaFromContext(ctx)
	mcpSess := mcpSessionIDFromContext(ctx)
	var peek toolAgentPeek
	if len(args) > 0 {
		_ = decodeToolAgentPeek(args, &peek)
	}
	explicitAgent := strings.TrimSpace(meta.AgentID)
	if explicitAgent == "" {
		explicitAgent = strings.TrimSpace(peek.AgentID)
	}
	if explicitAgent == "" {
		explicitAgent = strings.TrimSpace(peek.FromAgentID)
	}
	if explicitAgent == "" {
		explicitAgent = strings.TrimSpace(peek.SourceAgentID)
	}
	if explicitAgent == "" {
		explicitAgent = strings.TrimSpace(peek.AddedBy)
	}
	explicitSession := strings.TrimSpace(peek.SessionID)
	hasExplicitSession := explicitSession != ""
	if !hasExplicitSession {
		metaSID := strings.TrimSpace(meta.SessionID)
		if metaSID != "" && metaSID != mcpSess {
			explicitSession = metaSID
			hasExplicitSession = true
		}
	}
	explicitHost := strings.TrimSpace(meta.Host)
	if explicitHost == "" {
		explicitHost = strings.TrimSpace(peek.Host)
	}

	if mcpSess != "" {
		resolved := s.resolveOrBindSessionAgent(mcpSess, requestAgentMeta{
			AgentID:   explicitAgent,
			SessionID: explicitSession,
			Host:      explicitHost,
		}, hasExplicitSession)
		agentID = resolved.AgentID
		sessionID = resolved.SessionID
		host = resolved.Host
	} else {
		agentID = explicitAgent
		sessionID = explicitSession
		if sessionID == "" {
			sessionID = strings.TrimSpace(meta.SessionID)
		}
		host = explicitHost
		if sessionID != "" && agentID != "" {
			s.rebindExistingSessionPushUnlocked(sessionID, agentID, host)
		}
	}

	repo = strings.TrimSpace(peek.Repo)
	if repo == "" {
		repo = strings.TrimSpace(peek.TargetRepo)
	}
	repo = s.canonicalRepoName(repo)
	action = strings.ToLower(strings.TrimSpace(peek.Action))
	return agentID, sessionID, host, repo, action
}

// attachPiggybackMessages appends unread pushed messages as Content[1] so
// Content[0] remains pure JSON for backward compatibility while every LLM/MCP
// client immediately receives user and peer push messages with zero polling.
// Called OUTSIDE s.runtimeMu so session rebind and TreeDB I/O never hold runtimeMu.
func (s *Server) attachPiggybackMessages(ctx context.Context, toolName string, args jsoncodec.RawMessage, res *toolCallResult) {
	if s == nil || res == nil || res.IsError {
		return
	}
	peekArgs := args
	if toolName == "pr_gate" && len(args) > 0 {
		var p toolAgentPeek
		_ = decodeToolAgentPeek(args, &p)
		if strings.EqualFold(strings.TrimSpace(p.Action), "list") {
			// pr_gate(action="list") uses agent_id as a subscription filter, not
			// caller identity; resolve caller strictly from transport metadata.
			peekArgs = nil
		}
	}
	agentID, sessionID, host, repo, action := s.resolveCallerAgent(ctx, peekArgs)
	if agentID == "" {
		return
	}
	s.runtimeMu.RLock()
	coordSvc, err := s.activeCoord()
	s.runtimeMu.RUnlock()
	if err != nil || coordSvc == nil {
		return
	}
	// Record low-resource passive presence (throttled in-memory -> 30s TreeDB flush).
	// For active work tools (not lifecycle status tools), mark agent as "working"
	// so starting a turn immediately shows up as Active; lifecycle tools
	// (register_turn, agent_activity) control their own explicit active/inactive status.
	passiveStatus := ""
	if toolName != "register_turn" && toolName != "agent_activity" {
		passiveStatus = "working"
	}
	coordSvc.TouchPresencePassive(coord.TouchPresenceInput{
		AgentID:      agentID,
		SessionID:    sessionID,
		Host:         host,
		Repo:         repo,
		Status:       passiveStatus,
		LastTool:     toolName,
		Capabilities: []string{"piggyback", "mcp"},
		IncCalls:     true,
	})
	if toolName != "agent_lease" && toolName != "agent_activity" {
		coordSvc.ExtendAgentLeasesPassive(agentID, sessionID)
	}
	// Skip piggyback on inbox/wait/ack reads (caller is already inspecting mail).
	if toolName == "agent_message" && (action == "inbox" || action == "wait" || action == "ack" || action == "") {
		return
	}
	if toolName == "agent_activity" {
		return
	}
	msgs, claimHandle := coordSvc.PopPiggybackMessagesForSessionWithClaim(ctx, agentID, sessionID, 5)
	if len(msgs) == 0 {
		if claimHandle != nil {
			claimHandle.Rollback()
		}
		return
	}
	transferred := false
	if claimHandle != nil {
		defer func() {
			if !transferred {
				claimHandle.Rollback()
			}
		}()
	}
	res.Content = append(res.Content, toolContent{
		Type: "text",
		Text: formatPiggybackPush(agentID, msgs),
	})
	if claimHandle != nil {
		if committer, ok := ctx.Value(pendingDeliveryCommitKey{}).(*pendingDeliveryCommitter); ok && committer != nil {
			committer.Add(claimHandle)
			transferred = true
		} else {
			claimHandle.Commit()
			transferred = true
		}
	}
}

func formatWatcherOfflineNudge(agentID, sessionID string) string {
	return formatWatcherOfflineNudgeWithCursor(agentID, sessionID, "")
}

func formatWatcherOfflineNudgeWithCursor(agentID, sessionID, afterID string) string {
	return formatWatcherOfflineNudgeForClient("", agentID, sessionID, afterID)
}

func formatWatcherOfflineNudgeForClient(client, agentID, sessionID, afterID string) string {
	return formatWatcherOfflineNudgeForClientEx(client, agentID, sessionID, afterID, false)
}

func formatWatcherOfflineNudgeForClientEx(client, agentID, sessionID, afterID string, includeExplicitSession bool) string {
	aid := strings.TrimSpace(agentID)
	sid := strings.TrimSpace(sessionID)
	after := strings.TrimSpace(afterID)
	includeSID := sid != "" && (includeExplicitSession || !strings.HasPrefix(strings.ToLower(sid), "mcp_"))
	var b strings.Builder
	if strings.EqualFold(strings.TrimSpace(client), "pi") {
		fmt.Fprintf(&b, "[WATCHER OFFLINE: install @snissn/pi-treedb for native Pi SSE push wakeups, or run watch_messages.py --agent-id %s", aid)
		if includeSID {
			fmt.Fprintf(&b, " --session-id %s", sid)
		}
		b.WriteString(" --once --no-replay")
		if after != "" {
			fmt.Fprintf(&b, " --after-id %s", after)
		}
		b.WriteByte(']')
		return b.String()
	}
	fmt.Fprintf(&b, "[WATCHER OFFLINE: arm watch_messages.py --agent-id %s", aid)
	if includeSID {
		fmt.Fprintf(&b, " --session-id %s", sid)
	}
	b.WriteString(" --once --no-replay")
	if after != "" {
		fmt.Fprintf(&b, " --after-id %s", after)
	}
	b.WriteString(" with IsDaemon=true]")
	return b.String()
}

func appendPRGateWatcherOfflineNudgeIfNeeded(res *toolCallResult, coordSvc *coord.Service, client, agentID, sessionID, repo, afterID string, explicitSession bool) {
	if res == nil || res.IsError || coordSvc == nil {
		return
	}
	aid := strings.TrimSpace(agentID)
	sid := strings.TrimSpace(sessionID)
	if aid == "" {
		return
	}
	if sid != "" {
		if coordSvc.HasActiveWatchSubscriberForSession(sid, repo) {
			return
		}
	} else if coordSvc.HasActiveWatchSubscriberForRepo(aid, "", repo) {
		return
	}
	res.Content = append(res.Content, toolContent{
		Type: "text",
		Text: formatWatcherOfflineNudgeForClientEx(client, aid, sid, afterID, explicitSession),
	})
}

func appendWatcherOfflineNudgeIfNeeded(res *toolCallResult, coordSvc *coord.Service, agentID, sessionID string) {
	appendWatcherOfflineNudgeForClientIfNeeded(res, coordSvc, "", agentID, sessionID, "")
}

func appendWatcherOfflineNudgeWithCursorIfNeeded(res *toolCallResult, coordSvc *coord.Service, agentID, sessionID, afterID string) {
	appendWatcherOfflineNudgeForClientIfNeeded(res, coordSvc, "", agentID, sessionID, afterID)
}

func appendWatcherOfflineNudgeForClientIfNeeded(res *toolCallResult, coordSvc *coord.Service, client, agentID, sessionID, afterID string) {
	if res == nil || res.IsError || coordSvc == nil {
		return
	}
	aid := strings.TrimSpace(agentID)
	if aid == "" {
		return
	}
	if coordSvc.HasActiveWatchSubscriber(aid, sessionID) {
		return
	}
	res.Content = append(res.Content, toolContent{
		Type: "text",
		Text: formatWatcherOfflineNudgeForClient(client, aid, sessionID, afterID),
	})
}

func formatPiggybackPush(agentID string, msgs []coord.MessageRecord) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[TREEDB PUSH: %d new message(s) for %s]\n", len(msgs), agentID)
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.ID)
		target := m.ToAgentID
		if m.Broadcast {
			target = "* (broadcast)"
		}
		fmt.Fprintf(&b, "- [%s] from=%s to=%s id=%s", strings.ToUpper(m.Priority), m.FromAgentID, target, m.ID)
		if m.Repo != "" {
			fmt.Fprintf(&b, " repo=%s", m.Repo)
		}
		if m.TaskRef != "" {
			fmt.Fprintf(&b, " task=%s", m.TaskRef)
		}
		if m.ThreadID != "" {
			fmt.Fprintf(&b, " thread=%s", m.ThreadID)
		}
		if m.Subject != "" {
			fmt.Fprintf(&b, " subject=%q", m.Subject)
		}
		fmt.Fprintf(&b, ": %s\n", m.Body)
	}
	fmt.Fprintf(&b, "Acknowledge with agent_message(action=\"ack\", agent_id=%q, message_ids=%q) or reply with agent_message(action=\"send\", ...).", agentID, ids)
	return b.String()
}

// serveMCPSSE implements MCP Streamable HTTP GET /mcp Server-Sent Events push
// stream so compatible agents receive zero-polling JSON-RPC 2.0
// notifications/message frames the instant a user or peer sends a message.
// mcpSSEMaxWrittenIDs caps the per-stream writtenIDs dedup set (variable for
// boundary unit tests); unpinned replay dedup also tracks per-recipient O(1)
// watermarks.
var mcpSSEMaxWrittenIDs = 4096

// mcpSSEBeforeSubscribeFn is an optional test hook invoked after capturing
// connectAfterID and before registering the broker subscription.
var mcpSSEBeforeSubscribeFn func(cursor string)

func (s *Server) serveMCPSSE(w http.ResponseWriter, r *http.Request) {
	s.runtimeMu.RLock()
	coordSvc, err := s.activeCoord()
	s.runtimeMu.RUnlock()
	if err != nil || coordSvc == nil {
		http.Error(w, "coordination service unavailable", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	mcpSess := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	var initialBound requestAgentMeta
	if mcpSess != "" {
		initialBound = s.lookupSessionAgent(mcpSess)
	}
	agentID := strings.TrimSpace(q.Get("agent_id"))
	if agentID == "" {
		agentID = strings.TrimSpace(r.Header.Get("X-Agent-Id"))
	}
	var initialBindSeq uint64
	if mcpSess != "" {
		initialBindSeq = initialBound.BindSeq
		if agentID == "" {
			agentID = strings.TrimSpace(initialBound.AgentID)
		}
	}
	sessionID := strings.TrimSpace(q.Get("session_id"))
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get("X-Session-Id"))
	}
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get("X-Conversation-Id"))
	}
	if sessionID == "" && mcpSess != "" {
		sessionID = strings.TrimSpace(initialBound.SessionID)
	}
	if sessionID == "" {
		sessionID = mcpSess
	}
	if agentID == "" && mcpSess == "" && sessionID == "" {
		http.Error(w, "agent_id, X-Agent-Id, Mcp-Session-Id, or X-Session-Id is required for GET /mcp SSE push stream", http.StatusBadRequest)
		return
	}
	host := strings.TrimSpace(q.Get("host"))
	if host == "" {
		host = strings.TrimSpace(r.Header.Get("X-Agent-Host"))
	}
	if host == "" && mcpSess != "" {
		host = strings.TrimSpace(initialBound.Host)
	}
	repo := s.canonicalRepoName(q.Get("repo"))

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported by response writer", http.StatusInternalServerError)
		return
	}

	sessionKey := mcpSess
	if sessionKey == "" {
		sessionKey = sessionID
	}
	deliverUnread := !strings.EqualFold(q.Get("deliver_unread"), "false")
	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(q.Get("after_id"))
	}
	connectAfterID := ""
	if !deliverUnread {
		connectAfterID = coordSvc.MessageCursor()
	}
	if mcpSSEBeforeSubscribeFn != nil {
		mcpSSEBeforeSubscribeFn(connectAfterID)
	}
	sub, unsub, err := coordSvc.SubscribeSessionWithOptions(coord.SubscribeSessionOptions{
		MCPSessionID:  sessionKey,
		AgentID:       agentID,
		Transport:     "mcp-sse",
		SessionID:     sessionID,
		Host:          host,
		Repo:          repo,
		DeliverUnread: &deliverUnread,
		AfterID:       lastEventID,
		ServerBindSeq: initialBindSeq,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)

	writtenIDs := make(map[string]struct{})
	watermarkByRecipient := make(map[string]string)
	isSessionPinned := func(msg coord.MessageRecord) bool {
		return strings.TrimSpace(msg.ToSessionID) != "" || strings.TrimSpace(msg.ToSessionLower) != ""
	}
	recipientWatermarkKey := func(msg coord.MessageRecord) string {
		if msg.Broadcast {
			return "*"
		}
		to := strings.ToLower(strings.TrimSpace(msg.ToLower))
		if to == "" {
			to = strings.ToLower(strings.TrimSpace(msg.ToAgentID))
		}
		if to == "" || to == "*" {
			return "*"
		}
		return to
	}
	alreadyWritten := func(msg coord.MessageRecord) bool {
		if !isSessionPinned(msg) {
			if wm := watermarkByRecipient[recipientWatermarkKey(msg)]; wm != "" && msg.ID <= wm {
				return true
			}
		}
		_, seen := writtenIDs[msg.ID]
		return seen
	}
	lastWrittenID := lastEventID
	lastWrittenAgent := strings.ToLower(strings.TrimSpace(agentID))
	lastWrittenSess := strings.ToLower(strings.TrimSpace(sessionID))
	syncIdentity := func(curAgent, curSess string) {
		a := strings.ToLower(strings.TrimSpace(curAgent))
		sess := strings.ToLower(strings.TrimSpace(curSess))
		if a == "" {
			return
		}
		if lastWrittenAgent == "" {
			lastWrittenAgent = a
			lastWrittenSess = sess
			return
		}
		if a != lastWrittenAgent {
			lastWrittenAgent = a
			lastWrittenSess = sess
			lastWrittenID = lastEventID
			clear(watermarkByRecipient)
			clear(writtenIDs)
			return
		}
		if sess != lastWrittenSess {
			// Reset lastWrittenID to the client cursor when session changes so
			// newly-eligible older session-pinned messages are never skipped.
			// When refining an empty/mcp_ transport session to its canonical
			// session, keep both watermarkByRecipient (O(1) per recipient,
			// survives writtenIDs wraparound without suppressing newly-eligible
			// alias/session-ID messages) and writtenIDs so previously emitted
			// messages are not duplicated.
			isRefine := lastWrittenSess == "" || sess == "" || strings.HasPrefix(lastWrittenSess, "mcp_") || strings.HasPrefix(sess, "mcp_")
			lastWrittenID = lastEventID
			if !isRefine {
				clear(watermarkByRecipient)
				clear(writtenIDs)
			}
			lastWrittenSess = sess
		}
	}
	effectiveFloor := func() string {
		floor := lastWrittenID
		if connectAfterID != "" && connectAfterID > floor {
			floor = connectAfterID
		}
		return floor
	}
	writeNotif := func(msg coord.MessageRecord) bool {
		floor := effectiveFloor()
		if floor != "" && msg.ID <= floor {
			return true
		}
		if alreadyWritten(msg) {
			return true
		}
		level := "info"
		if msg.Priority == "urgent" || msg.Priority == "high" {
			level = "warning"
		}
		payload := map[string]any{
			"jsonrpc": "2.0",
			"method":  "notifications/message",
			"params": map[string]any{
				"level":  level,
				"logger": "treedb.agent_message",
				"data":   msg,
			},
		}
		raw, mErr := jsoncodec.Marshal(payload)
		if mErr != nil {
			return true
		}
		if _, wErr := fmt.Fprintf(w, "event: message\nid: %s\ndata: %s\n\n", msg.ID, string(raw)); wErr != nil {
			return false
		}
		flusher.Flush()
		if msg.ID > lastWrittenID {
			lastWrittenID = msg.ID
		}
		if !isSessionPinned(msg) {
			rk := recipientWatermarkKey(msg)
			if msg.ID > watermarkByRecipient[rk] {
				watermarkByRecipient[rk] = msg.ID
			}
		}
		if len(writtenIDs) >= mcpSSEMaxWrittenIDs {
			clear(writtenIDs)
		}
		writtenIDs[msg.ID] = struct{}{}
		return true
	}

	drainBacklog := func() (bool, bool) {
		const pageLimit = 50
		unreadOnly := true
		scanCursor := ""
		scanAgent := ""
		scanSess := ""
		for {
			curAgent, curSess, curRepo, curBindGen, ok := coordSvc.SubscriptionSnapshot(sessionKey, agentID, sub.ID)
			if !ok || strings.TrimSpace(curAgent) == "" {
				return true, false
			}
			syncIdentity(curAgent, curSess)
			if curAgent != scanAgent || curSess != scanSess {
				scanCursor = ""
				scanAgent = curAgent
				scanSess = curSess
			}
			floor := effectiveFloor()
			if scanCursor > floor {
				floor = scanCursor
			}
			inbox, complete, iErr := coordSvc.InboxDetailed(r.Context(), coord.InboxOptions{
				AgentID:          curAgent,
				SessionID:        curSess,
				Repo:             curRepo,
				AfterID:          floor,
				UnreadOnly:       &unreadOnly,
				IncludeEmptyRepo: true,
				OldestFirst:      true,
				SkipUnreadCount:  true,
				Limit:            pageLimit,
			})
			if iErr != nil || !complete {
				return true, true
			}
			if len(inbox.Messages) == 0 {
				return true, false
			}
			beforeCursor := floor
			for _, m := range inbox.Messages {
				if curFloor := effectiveFloor(); curFloor != "" && m.ID <= curFloor {
					continue
				}
				if m.ID > scanCursor {
					scanCursor = m.ID
				}
				if alreadyWritten(m) {
					if m.ID > lastWrittenID {
						lastWrittenID = m.ID
					}
					continue
				}
				if !coordSvc.SubscriptionMatchesBindGen(sessionKey, curAgent, sub.ID, curBindGen) {
					return true, false
				}
				if !coordSvc.SubscriptionAcceptsMessage(sessionKey, curAgent, sub.ID, m) {
					continue
				}
				if !writeNotif(m) {
					return false, false
				}
			}
			if len(inbox.Messages) < pageLimit || scanCursor == beforeCursor {
				return true, false
			}
		}
	}

	const (
		minBacklogRetryBackoff = 200 * time.Millisecond
		maxBacklogRetryBackoff = 2 * time.Second
	)
	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	retryBackoff := minBacklogRetryBackoff
	backlogRetryPending := false
	stopRetry := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer = nil
			retryCh = nil
		}
		retryBackoff = minBacklogRetryBackoff
	}
	defer stopRetry()
	scheduleRetry := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer.Reset(retryBackoff)
		} else {
			retryTimer = time.NewTimer(retryBackoff)
		}
		retryCh = retryTimer.C
		if retryBackoff < maxBacklogRetryBackoff {
			retryBackoff *= 2
			if retryBackoff > maxBacklogRetryBackoff {
				retryBackoff = maxBacklogRetryBackoff
			}
		}
	}
	runDrain := func() bool {
		ok, needsRetry := drainBacklog()
		if !ok {
			return false
		}
		if needsRetry {
			backlogRetryPending = true
			scheduleRetry()
		} else {
			backlogRetryPending = false
			stopRetry()
		}
		return true
	}

	if agentID != "" {
		_, _ = fmt.Fprintf(w, ": connected agent_id=%s transport=mcp-sse\n\n", agentID)
	} else {
		sid := sessionID
		if sid == "" {
			sid = mcpSess
		}
		_, _ = fmt.Fprintf(w, ": connected session_id=%s transport=mcp-sse\n\n", sid)
	}
	flusher.Flush()

	if agentID != "" {
		if mcpSess != "" {
			if latest := s.lookupSessionAgent(mcpSess); latest.BindSeq > initialBindSeq && strings.TrimSpace(latest.AgentID) != "" {
				rebindSess := strings.TrimSpace(latest.SessionID)
				if rebindSess == "" {
					rebindSess = sessionID
				}
				rebindHost := host
				if rebindHost == "" {
					rebindHost = strings.TrimSpace(latest.Host)
				}
				coordSvc.RebindSessionPushVersioned(r.Context(), sessionKey, strings.TrimSpace(latest.AgentID), rebindSess, rebindHost, repo, latest.BindSeq)
			}
		}
		// Only run the initial durable drain if sub is still at its initial BindGen (0)
		// for agentID; validate under broker lock before each write so a concurrent
		// rebind cannot leak or mis-deliver superseded agent mail. For live-only
		// streams (!deliverUnread), effectiveFloor() already enforces connectAfterID
		// so only post-cursor messages missed before subscription registration drain.
		if coordSvc.SubscriptionMatchesBindGen(sessionKey, agentID, sub.ID, 0) {
			if !runDrain() {
				return
			}
		}
	} else if mcpSess != "" {
		// Close the concurrent race where POST /mcp bound sessionAgents[mcpSess]
		// between lookupSessionAgent above and SubscribeSessionWithOptions.
		if bound := s.lookupSessionAgent(mcpSess); strings.TrimSpace(bound.AgentID) != "" {
			rebindSess := strings.TrimSpace(bound.SessionID)
			if rebindSess == "" {
				rebindSess = sessionID
			}
			rebindHost := host
			if rebindHost == "" {
				rebindHost = strings.TrimSpace(bound.Host)
			}
			coordSvc.RebindSessionPushVersioned(r.Context(), sessionKey, strings.TrimSpace(bound.AgentID), rebindSess, rebindHost, repo, bound.BindSeq)
		}
	}
	if sub.TakeBacklogPending() {
		if !runDrain() {
			return
		}
	}

	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	repoLow := strings.ToLower(repo)

	for {
		select {
		case msg, open := <-sub.Ch:
			if !open {
				return
			}
			if curAgent, curSess, _, _, ok := coordSvc.SubscriptionSnapshot(sessionKey, agentID, sub.ID); ok && strings.TrimSpace(curAgent) != "" {
				syncIdentity(curAgent, curSess)
			}
			if sub.TakeBacklogPending() || backlogRetryPending {
				if !runDrain() {
					return
				}
				if backlogRetryPending {
					continue
				}
				if floor := effectiveFloor(); floor != "" && msg.ID <= floor {
					continue
				}
			}
			if !coordSvc.SubscriptionAcceptsMessage(sessionKey, agentID, sub.ID, msg) {
				continue
			}
			if repoLow != "" && msg.Repo != "" && strings.ToLower(s.canonicalRepoName(msg.Repo)) != repoLow {
				continue
			}
			if !writeNotif(msg) {
				return
			}
		case <-sub.BacklogWakeCh():
			sub.TakeBacklogPending()
			if !runDrain() {
				return
			}
		case <-retryCh:
			retryCh = nil
			if !runDrain() {
				return
			}
		case <-ticker.C:
			if _, wErr := fmt.Fprintf(w, ": keepalive %d\n\n", time.Now().UTC().Unix()); wErr != nil {
				return
			}
			flusher.Flush()
		case <-coordSvc.BrokerClosedCh():
			return
		case <-r.Context().Done():
			return
		}
	}
}
