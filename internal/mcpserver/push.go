package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/coord"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

type mcpSessionIDContextKey struct{}

func mcpSessionIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(mcpSessionIDContextKey{}).(string); ok {
		return v
	}
	return ""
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
	defer s.sessionMu.Unlock()
	if s.sessionAgents == nil {
		s.sessionAgents = make(map[string]requestAgentMeta)
	}
	// Cap map size to avoid unbounded growth in long-lived servers.
	if len(s.sessionAgents) > 2048 {
		for k := range s.sessionAgents {
			delete(s.sessionAgents, k)
			if len(s.sessionAgents) <= 1024 {
				break
			}
		}
	}
	prev := s.sessionAgents[mcpSessionID]
	if meta.AgentID != "" {
		prev.AgentID = meta.AgentID
	}
	if meta.SessionID != "" {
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
	s.sessionAgents[mcpSessionID] = prev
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
	case strings.Contains(hay, "pi-treedb") || strings.HasPrefix(strings.ToLower(strings.TrimSpace(agentID)), "pi-"):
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

func (s *Server) resolveCallerAgent(ctx context.Context, args jsoncodec.RawMessage) (agentID, sessionID, host, repo, action string) {
	meta := agentMetaFromContext(ctx)
	mcpSess := mcpSessionIDFromContext(ctx)
	if meta.AgentID == "" && mcpSess != "" {
		bound := s.lookupSessionAgent(mcpSess)
		if bound.AgentID != "" {
			meta.AgentID = bound.AgentID
		}
		if meta.SessionID == "" {
			meta.SessionID = bound.SessionID
		}
		if meta.Host == "" {
			meta.Host = bound.Host
		}
	}
	var peek toolAgentPeek
	if len(args) > 0 {
		_ = decodeToolAgentPeek(args, &peek)
	}
	agentID = strings.TrimSpace(meta.AgentID)
	if agentID == "" {
		agentID = strings.TrimSpace(peek.AgentID)
	}
	if agentID == "" {
		agentID = strings.TrimSpace(peek.FromAgentID)
	}
	if agentID == "" {
		agentID = strings.TrimSpace(peek.SourceAgentID)
	}
	if agentID == "" {
		agentID = strings.TrimSpace(peek.AddedBy)
	}
	sessionID = strings.TrimSpace(meta.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(peek.SessionID)
	}
	if sessionID == "" {
		sessionID = mcpSess
	}
	host = strings.TrimSpace(meta.Host)
	if host == "" {
		host = strings.TrimSpace(peek.Host)
	}
	repo = strings.TrimSpace(peek.Repo)
	if repo == "" {
		repo = strings.TrimSpace(peek.TargetRepo)
	}
	action = strings.ToLower(strings.TrimSpace(peek.Action))
	if mcpSess != "" && agentID != "" {
		s.bindSessionAgent(mcpSess, requestAgentMeta{
			AgentID:   agentID,
			SessionID: sessionID,
			Host:      host,
		})
	}
	return agentID, sessionID, host, repo, action
}

// attachPiggybackMessages appends unread pushed messages as Content[1] so
// Content[0] remains pure JSON for backward compatibility while every LLM/MCP
// client immediately receives user and peer push messages with zero polling.
func (s *Server) attachPiggybackMessages(ctx context.Context, toolName string, args jsoncodec.RawMessage, res *toolCallResult) {
	if s == nil || res == nil || res.IsError {
		return
	}
	agentID, sessionID, host, repo, action := s.resolveCallerAgent(ctx, args)
	if agentID == "" {
		return
	}
	coordSvc, err := s.activeCoord()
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
	// Skip piggyback on inbox/wait/ack reads (caller is already inspecting mail).
	if toolName == "agent_message" && (action == "inbox" || action == "wait" || action == "ack" || action == "") {
		return
	}
	if toolName == "agent_activity" {
		return
	}
	msgs := coordSvc.PopPiggybackMessages(ctx, agentID, 5)
	if len(msgs) == 0 {
		return
	}
	res.Content = append(res.Content, toolContent{
		Type: "text",
		Text: formatPiggybackPush(agentID, msgs),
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
	agentID := strings.TrimSpace(q.Get("agent_id"))
	if agentID == "" {
		agentID = strings.TrimSpace(r.Header.Get("X-Agent-Id"))
	}
	if agentID == "" && mcpSess != "" {
		agentID = s.lookupSessionAgent(mcpSess).AgentID
	}
	if agentID == "" {
		http.Error(w, "agent_id query param or X-Agent-Id header is required for GET /mcp SSE push stream", http.StatusBadRequest)
		return
	}
	sessionID := strings.TrimSpace(r.Header.Get("X-Session-Id"))
	if sessionID == "" {
		sessionID = mcpSess
	}
	host := strings.TrimSpace(q.Get("host"))
	if host == "" {
		host = strings.TrimSpace(r.Header.Get("X-Agent-Host"))
	}
	repo := strings.TrimSpace(q.Get("repo"))

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported by response writer", http.StatusInternalServerError)
		return
	}

	sub, unsub, err := coordSvc.SubscribeMessages(agentID, "mcp-sse", sessionID, host, repo)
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

	writeNotif := func(msg coord.MessageRecord) bool {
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
		return true
	}

	_, _ = fmt.Fprintf(w, ": connected agent_id=%s transport=mcp-sse\n\n", agentID)
	flusher.Flush()

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(q.Get("after_id"))
	}
	if !strings.EqualFold(q.Get("deliver_unread"), "false") {
		unreadOnly := true
		if inbox, iErr := coordSvc.Inbox(r.Context(), coord.InboxOptions{
			AgentID:    agentID,
			Repo:       repo,
			UnreadOnly: &unreadOnly,
			Limit:      50,
		}); iErr == nil && len(inbox.Messages) > 0 {
			// Deliver oldest-first on catch-up replay.
			var deliveredIDs []string
			for i := len(inbox.Messages) - 1; i >= 0; i-- {
				m := inbox.Messages[i]
				if lastEventID != "" && m.ID <= lastEventID {
					continue
				}
				if !writeNotif(m) {
					return
				}
				deliveredIDs = append(deliveredIDs, m.ID)
			}
			if len(deliveredIDs) > 0 {
				coordSvc.MarkDelivered(r.Context(), agentID, deliveredIDs, "mcp-sse")
			}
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
			if repoLow != "" && msg.Repo != "" && strings.ToLower(msg.Repo) != repoLow {
				continue
			}
			if !writeNotif(msg) {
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
