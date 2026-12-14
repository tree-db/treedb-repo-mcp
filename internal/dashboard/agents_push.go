package dashboard

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

func (h *Handler) collectActiveAgents(
	ctx context.Context,
	now time.Time,
	windowDur time.Duration,
	repoFilter, stateFilter, queryFilter string,
	limit int,
	telemetrySessions []telemetry.AgentSessionSummary,
	coordSessions []coord.SessionSummary,
) ([]coord.AgentSummary, coord.AgentListSummary) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		return []coord.AgentSummary{}, coord.AgentListSummary{}
	}
	var sinceUnix int64
	if windowDur > 0 {
		sinceUnix = now.Add(-windowDur).Unix()
	}
	var hints []coord.ExternalSessionHint
	for _, s := range telemetrySessions {
		hints = append(hints, coord.ExternalSessionHint{
			AgentID:      s.AgentID,
			SessionID:    s.SessionID,
			Host:         s.Host,
			Repo:         s.Repo,
			TaskRef:      s.TaskRef,
			Status:       s.Status,
			Summary:      s.Summary,
			LastSeenAt:   s.LastSeenAt,
			LastSeenISO:  s.LastSeenISO,
			TurnCount:    s.TurnCount,
			MCPCallCount: s.MCPCallCount,
		})
	}
	for _, s := range coordSessions {
		hints = append(hints, coord.ExternalSessionHint{
			AgentID:     s.AgentID,
			SessionID:   s.SessionID,
			Host:        s.Host,
			Repo:        s.Repo,
			Branch:      s.Branch,
			TaskRef:     s.TaskRef,
			Status:      s.Status,
			Summary:     s.Summary,
			LastSeenAt:  s.LastSeenAt,
			LastSeenISO: s.LastSeenISO,
			TurnCount:   s.TurnCount,
		})
	}
	return coordSvc.ListActiveAgents(ctx, coord.ActiveAgentsOptions{
		Repo:             repoFilter,
		State:            stateFilter,
		Query:            queryFilter,
		SinceUnix:        sinceUnix,
		Limit:            limit,
		ExternalSessions: hints,
	})
}

func (h *Handler) handleListAgents(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	q := r.URL.Query()
	repo := h.canonicalRepoFilter(q.Get("repo"))
	state := strings.TrimSpace(q.Get("state"))
	query := strings.TrimSpace(q.Get("q"))
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 300 {
			limit = n
		}
	}
	if q.Get("view") == "now" {
		h.writeCurrentAgents(w, r, now, repo, query, limit)
		return
	}
	_, winDur := parseWindowParam(q.Get("window"))
	if raw := strings.TrimSpace(q.Get("since_minutes")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			winDur = time.Duration(n) * time.Minute
		}
	}

	var teleSess []telemetry.AgentSessionSummary
	var coordSess []coord.SessionSummary
	if h.md != nil && h.md.ControlStore() != nil {
		teleSess = h.md.ControlStore().AgentSessionSummaries(now, winDur, repo)
	} else if coordSvc := h.coordService(); coordSvc != nil {
		sinceMin := int(winDur.Minutes())
		coordSess, _ = coordSvc.ListTurnsAndSessions(repo, "", "", sinceMin, 80)
	}

	agents, sum := h.collectActiveAgents(r.Context(), now, winDur, repo, state, query, limit, teleSess, coordSess)
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at": now.Format(time.RFC3339),
		"agents":       agents,
		"summary":      sum,
	})
}

func (h *Handler) handleAgentHeartbeat(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req coord.TouchPresenceInput
	if err := coord.DecodeTouchPresenceInput(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	rec, err := coordSvc.TouchPresence(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// handleMessageStream serves ultra-low-resource Server-Sent Events (SSE) push
// delivery on GET /api/messages/stream?agent_id=<id>&repo=...&deliver_unread=true.
// Idle connections block on a single Go channel with ~4 KiB RAM and 0% CPU.
func (h *Handler) handleMessageStream(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	q := r.URL.Query()
	agentID := strings.TrimSpace(q.Get("agent_id"))
	if agentID == "" {
		agentID = strings.TrimSpace(r.Header.Get("X-Agent-Id"))
	}
	sessionID := strings.TrimSpace(q.Get("session_id"))
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get("X-Session-Id"))
	}
	if agentID == "" && sessionID != "" {
		agentID = sessionID
	}
	if agentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "agent_id or session_id query param (or X-Agent-Id / X-Session-Id header) is required"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	repo := h.canonicalRepoFilter(q.Get("repo"))
	host := strings.TrimSpace(q.Get("host"))
	if host == "" {
		host = strings.TrimSpace(r.Header.Get("X-Agent-Host"))
	}
	transport := strings.TrimSpace(q.Get("transport"))
	if transport == "" {
		transport = "sse"
	}

	cursor := coordSvc.MessageCursor()
	sub, unsub, err := coordSvc.SubscribeMessages(agentID, transport, sessionID, host, repo)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	connPayload, _ := jsoncodec.Marshal(map[string]any{
		"agent_id":     agentID,
		"transport":    transport,
		"repo":         repo,
		"cursor":       cursor,
		"connected_at": time.Now().UTC().Format(time.RFC3339),
	})
	_, _ = fmt.Fprintf(w, "event: connected\ndata: %s\n\n", string(connPayload))
	flusher.Flush()

	writeMsg := func(msg coord.MessageRecord) bool {
		raw, mErr := jsoncodec.Marshal(msg)
		if mErr != nil {
			return true
		}
		if _, wErr := fmt.Fprintf(w, "event: message\nid: %s\ndata: %s\n\n", msg.ID, string(raw)); wErr != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(q.Get("after_id"))
	}
	if !strings.EqualFold(q.Get("deliver_unread"), "false") {
		unreadOnly := true
		if inbox, iErr := coordSvc.Inbox(r.Context(), coord.InboxOptions{
			AgentID:    agentID,
			SessionID:  sessionID,
			Repo:       repo,
			UnreadOnly: &unreadOnly,
			Limit:      50,
		}); iErr == nil && len(inbox.Messages) > 0 {
			var deliveredIDs []string
			for i := len(inbox.Messages) - 1; i >= 0; i-- {
				m := inbox.Messages[i]
				if lastEventID != "" && m.ID <= lastEventID {
					continue
				}
				if !writeMsg(m) {
					return
				}
				deliveredIDs = append(deliveredIDs, m.ID)
			}
			if len(deliveredIDs) > 0 {
				coordSvc.MarkDeliveredForSession(r.Context(), agentID, sessionID, deliveredIDs, transport)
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
			if repoLow != "" && msg.Repo != "" && strings.ToLower(h.canonicalRepoFilter(msg.Repo)) != repoLow {
				continue
			}
			if !writeMsg(msg) {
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

// handleMessageWait serves low-resource HTTP long-polling on
// GET /api/messages/wait?agent_id=<id>&timeout_sec=25.
func (h *Handler) handleMessageWait(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	q := r.URL.Query()
	agentID := strings.TrimSpace(q.Get("agent_id"))
	if agentID == "" {
		agentID = strings.TrimSpace(r.Header.Get("X-Agent-Id"))
	}
	if agentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "agent_id query param or X-Agent-Id header is required"})
		return
	}
	timeoutSec := 25
	if raw := strings.TrimSpace(q.Get("timeout_sec")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 60 {
			timeoutSec = n
		}
	}
	limit := 20
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 100 {
			limit = n
		}
	}
	sessionID := strings.TrimSpace(q.Get("session_id"))
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.Header.Get("X-Session-Id"))
	}
	res, err := coordSvc.WaitForMessages(r.Context(), coord.WaitMessagesOptions{
		AgentID:       agentID,
		Repo:          h.canonicalRepoFilter(q.Get("repo")),
		ThreadID:      q.Get("thread_id"),
		Priority:      q.Get("priority"),
		AfterID:       q.Get("after_id"),
		Timeout:       time.Duration(timeoutSec) * time.Second,
		Transport:     "longpoll",
		SessionID:     sessionID,
		Host:          strings.TrimSpace(r.Header.Get("X-Agent-Host")),
		MarkDelivered: true,
		Limit:         limit,
	})
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Project only current work. Do not expose historical work, prompts, resume
// commands or zero-valued counters for enrichment we deliberately skipped.
type currentAgent struct {
	AgentID     string `json:"agent_id"`
	Repo        string `json:"repo,omitempty"`
	Branch      string `json:"branch,omitempty"`
	TaskRef     string `json:"task_ref,omitempty"`
	Host        string `json:"host,omitempty"`
	Model       string `json:"model,omitempty"`
	Parent      string `json:"parent_agent_id,omitempty"`
	Status      string `json:"status"`
	Activity    string `json:"activity_state"`
	Lane        string `json:"lane,omitempty"`
	CurrentWork string `json:"current_work,omitempty"`
	Summary     string `json:"summary,omitempty"`
	LastSeen    int64  `json:"last_seen_at"`
	Connected   bool   `json:"push_connected"`
	Leases      int    `json:"active_lease_count"`
}

func (h *Handler) writeCurrentAgents(w http.ResponseWriter, r *http.Request, now time.Time, repo, query string, limit int) {
	svc := h.coordService()
	if svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Agent presence unavailable"})
		return
	}
	agents, summary := svc.CurrentAgents(r.Context(), repo, query, limit)
	rows := make([]currentAgent, 0, len(agents))
	for _, a := range agents {
		rows = append(rows, currentAgent{
			AgentID: a.AgentID, Repo: a.Repo, Branch: a.Branch, TaskRef: a.TaskRef,
			Host: a.Host, Model: a.Model, Parent: a.ParentAgentID,
			Status: a.Status, Activity: a.ActivityState, Lane: a.Lane,
			CurrentWork: a.CurrentWork, Summary: a.Summary, LastSeen: a.LastSeenAt,
			Connected: a.PushConnected, Leases: a.ActiveLeaseCount,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at": now.Format(time.RFC3339), "agents": rows,
		"active_before_search": summary.ActiveTotalCount, "limit": limit,
	})
}
