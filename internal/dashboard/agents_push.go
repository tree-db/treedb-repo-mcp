package dashboard

import (
	"context"
	"errors"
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
	_, hasErrFlusher := w.(interface{ Flush() error })
	flusher, hasFlusher := w.(http.Flusher)
	if !hasFlusher && !hasErrFlusher {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	flushErr := func() error {
		if ef, ok := w.(interface{ Flush() error }); ok {
			return ef.Flush()
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			if errors.Is(err, http.ErrNotSupported) && flusher != nil {
				flusher.Flush()
				return nil
			}
			return err
		}
		return nil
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

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(q.Get("after_id"))
	}
	deliverUnread := !strings.EqualFold(q.Get("deliver_unread"), "false")
	initialCursorReplay := deliverUnread && lastEventID != ""
	cursor := coordSvc.MessageCursor()
	connectAfterID := ""
	if !deliverUnread {
		connectAfterID = cursor
	}
	if h.beforeSSESubscribeFn != nil {
		h.beforeSSESubscribeFn(cursor)
	}
	sub, unsub, err := coordSvc.SubscribeSessionWithOptions(coord.SubscribeSessionOptions{
		AgentID:            agentID,
		Transport:          transport,
		SessionID:          sessionID,
		Host:               host,
		Repo:               repo,
		DeferMarkDelivered: true,
	})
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
	if err := flushErr(); err != nil {
		return
	}

	writeMsg := func(msg coord.MessageRecord) bool {
		if r.Context().Err() != nil {
			return false
		}
		raw, mErr := jsoncodec.Marshal(msg)
		if mErr != nil {
			return true
		}
		if _, wErr := fmt.Fprintf(w, "event: message\nid: %s\ndata: %s\n\n", msg.ID, string(raw)); wErr != nil {
			return false
		}
		return flushErr() == nil
	}

	liveFloorID := ""
	waitForSignal := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		case <-coordSvc.BrokerClosedCh():
			return false
		case <-r.Context().Done():
			return false
		}
	}
	effectiveScanAfter := func() string {
		if !deliverUnread && connectAfterID > lastEventID {
			return connectAfterID
		}
		return lastEventID
	}
	passiveSSE := strings.EqualFold(transport, "mcp-sse")
	claimAndWrite := func(m coord.MessageRecord, rollbackGen uint64, allowAlreadyDelivered bool) (<-chan struct{}, bool, bool) {
		if passiveSSE {
			if !writeMsg(m) {
				return nil, false, false
			}
			if m.ID > lastEventID {
				lastEventID = m.ID
			}
			return nil, false, true
		}
		claimed, claimHandle, waitCh, stale, cErr := coordSvc.ClaimMessageForSessionAfterGenReplayForRepo(r.Context(), agentID, sessionID, m.ID, effectiveScanAfter(), repo, rollbackGen, allowAlreadyDelivered, transport)
		if cErr != nil {
			return nil, false, false
		}
		if stale {
			return nil, true, true
		}
		if waitCh != nil {
			return waitCh, false, true
		}
		if !claimed {
			return nil, false, true
		}
		if !writeMsg(m) {
			claimHandle.Rollback()
			return nil, false, false
		}
		claimHandle.Commit()
		if m.ID > lastEventID {
			lastEventID = m.ID
		}
		return nil, false, true
	}
	var lastTargetRollbackGen uint64
	drainInbox := func(minID string, allowAlreadyDelivered bool) (bool, bool) {
		const pageLimit = 50
		scanAfterID := effectiveScanAfter()
		for {
			unreadOnly := true
			rollbackGen := coordSvc.DeliveryRollbackGenForSession(agentID, sessionID)
			lastTargetRollbackGen = rollbackGen
			beforeID := lastEventID
			inbox, complete, iErr := coordSvc.InboxDetailed(r.Context(), coord.InboxOptions{
				AgentID:          agentID,
				SessionID:        sessionID,
				Repo:             repo,
				UnreadOnly:       &unreadOnly,
				UndeliveredOnly:  !passiveSSE && !allowAlreadyDelivered,
				IncludeEmptyRepo: true,
				OldestFirst:      true,
				SkipUnreadCount:  true,
				AfterID:          scanAfterID,
				Limit:            pageLimit,
			})
			if iErr != nil || !complete {
				return true, true
			}
			if len(inbox.Messages) == 0 {
				return true, false
			}
			var waitCh <-chan struct{}
			stale := false
			for i := 0; i < len(inbox.Messages); i++ {
				m := inbox.Messages[i]
				if (lastEventID != "" && m.ID <= lastEventID) || (minID != "" && m.ID < minID) {
					continue
				}
				replayThis := allowAlreadyDelivered && m.ID <= cursor
				wCh, isStale, ok := claimAndWrite(m, rollbackGen, replayThis)
				if !ok {
					return false, false
				}
				if isStale {
					stale = true
					break
				}
				if wCh != nil {
					waitCh = wCh
					break
				}
			}
			if stale {
				scanAfterID = effectiveScanAfter()
				continue
			}
			if waitCh != nil {
				if !waitForSignal(waitCh) {
					return false, false
				}
				scanAfterID = effectiveScanAfter()
				continue
			}
			pageLastID := inbox.Messages[len(inbox.Messages)-1].ID
			if len(inbox.Messages) == pageLimit {
				if lastEventID != "" && lastEventID > beforeID {
					scanAfterID = effectiveScanAfter()
					continue
				}
				if pageLastID > scanAfterID {
					scanAfterID = pageLastID
					continue
				}
			}
			return true, false
		}
	}
	const (
		minInboxRetryBackoff = 200 * time.Millisecond
		maxInboxRetryBackoff = 2 * time.Second
	)
	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	retryBackoff := minInboxRetryBackoff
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
		retryBackoff = minInboxRetryBackoff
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
		if retryBackoff < maxInboxRetryBackoff {
			retryBackoff *= 2
			if retryBackoff > maxInboxRetryBackoff {
				retryBackoff = maxInboxRetryBackoff
			}
		}
	}
	runDrain := func(minID string) bool {
		ok, needsRetry := drainInbox(minID, initialCursorReplay)
		if !ok {
			return false
		}
		if needsRetry {
			scheduleRetry()
		} else {
			initialCursorReplay = false
			stopRetry()
		}
		return true
	}
	rollbackCh := coordSvc.DeliveryRollbackSignal()
	if !runDrain("") {
		return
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
			if lastEventID != "" && msg.ID <= lastEventID {
				continue
			}
			if !deliverUnread && connectAfterID != "" && msg.ID <= connectAfterID {
				continue
			}
			if !deliverUnread && lastEventID == "" && connectAfterID == "" && (liveFloorID == "" || msg.ID < liveFloorID) {
				liveFloorID = msg.ID
			}
			minID := ""
			if !deliverUnread && lastEventID == "" && connectAfterID == "" {
				minID = liveFloorID
			}
			if !runDrain(minID) {
				return
			}
		case <-sub.BacklogWakeCh():
			sub.TakeBacklogPending()
			minID := ""
			if !deliverUnread && lastEventID == "" && connectAfterID == "" {
				minID = liveFloorID
			}
			if !runDrain(minID) {
				return
			}
		case <-rollbackCh:
			rollbackCh = coordSvc.DeliveryRollbackSignal()
			curTargetRollbackGen := coordSvc.DeliveryRollbackGenForSession(agentID, sessionID)
			if curTargetRollbackGen == lastTargetRollbackGen {
				continue
			}
			lastTargetRollbackGen = curTargetRollbackGen
			if deliverUnread || lastEventID != "" || connectAfterID != "" || liveFloorID != "" {
				minID := ""
				if !deliverUnread && lastEventID == "" && connectAfterID == "" {
					minID = liveFloorID
				}
				if !runDrain(minID) {
					return
				}
			}
		case <-retryCh:
			retryCh = nil
			minID := ""
			if !deliverUnread && lastEventID == "" && connectAfterID == "" {
				minID = liveFloorID
			}
			if !runDrain(minID) {
				return
			}
		case <-ticker.C:
			if _, wErr := fmt.Fprintf(w, ": keepalive %d\n\n", time.Now().UTC().Unix()); wErr != nil {
				return
			}
			if flushErr() != nil {
				return
			}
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
	res, claimHandle, err := coordSvc.WaitForMessagesWithClaim(r.Context(), coord.WaitMessagesOptions{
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
	if claimHandle != nil {
		defer claimHandle.Rollback()
	}
	if r.Context().Err() != nil {
		return
	}
	if !writeJSONChecked(w, http.StatusOK, res) {
		return
	}
	if claimHandle != nil {
		claimHandle.Commit()
	}
}

// Project current active agents with operational presence fields while omitting
// mailbox enrichment (unread_count / urgent_unread_count) skipped on the hot path.
type currentAgent struct {
	AgentID                 string               `json:"agent_id"`
	SessionID               string               `json:"session_id,omitempty"`
	Repo                    string               `json:"repo,omitempty"`
	Branch                  string               `json:"branch,omitempty"`
	TaskRef                 string               `json:"task_ref,omitempty"`
	Host                    string               `json:"host,omitempty"`
	Client                  string               `json:"client,omitempty"`
	Model                   string               `json:"model,omitempty"`
	Parent                  string               `json:"parent_agent_id,omitempty"`
	ParentSessionID         string               `json:"parent_session_id,omitempty"`
	SubagentRole            string               `json:"subagent_role,omitempty"`
	SubagentChildren        []coord.SubagentLink `json:"subagent_children,omitempty"`
	SubagentCount           int                  `json:"subagent_count,omitempty"`
	ActiveSubagentCount     int                  `json:"active_subagent_count,omitempty"`
	HistoricalSubagentCount int                  `json:"historical_subagent_count,omitempty"`
	Status                  string               `json:"status"`
	State                   string               `json:"state"`
	Activity                string               `json:"activity_state"`
	IsActive                bool                 `json:"is_active"`
	Lane                    string               `json:"lane,omitempty"`
	CurrentWork             string               `json:"current_work,omitempty"`
	WorkSummary             string               `json:"work_summary,omitempty"`
	NextSteps               []string             `json:"next_steps,omitempty"`
	HasFollowUps            bool                 `json:"has_follow_ups"`
	Summary                 string               `json:"summary,omitempty"`
	LastTool                string               `json:"last_tool,omitempty"`
	LastSeen                int64                `json:"last_seen_at"`
	Connected               bool                 `json:"push_connected"`
	WatchConnected          bool                 `json:"watch_connected"`
	PushTransports          []string             `json:"push_transports,omitempty"`
	DeliveryChannel         string               `json:"delivery_channel"`
	Leases                  int                  `json:"active_lease_count"`
	StaleLeaseCount         int                  `json:"stale_lease_count"`
	LeasedResources         []string             `json:"leased_resources,omitempty"`
	TokenTotal              int64                `json:"token_total,omitempty"`
	TokenInputTotal         int64                `json:"token_input_total,omitempty"`
	TokenUncachedInput      int64                `json:"token_uncached_input,omitempty"`
	TokenCacheRead          int64                `json:"token_cache_read,omitempty"`
	TokenCacheWrite         int64                `json:"token_cache_write,omitempty"`
	TokenOutputTotal        int64                `json:"token_output_total,omitempty"`
	TokenCacheHitPct        float64              `json:"token_cache_hit_pct,omitempty"`
	LLMCalls                int64                `json:"llm_calls,omitempty"`
	LLMCacheHitPct          float64              `json:"llm_cache_hit_pct,omitempty"`
	DisplayName             string               `json:"display_name,omitempty"`
	LatestPromptPreview     string               `json:"latest_prompt_preview,omitempty"`
	ActiveRepo              string               `json:"active_repo,omitempty"`
	ResumeCommand           string               `json:"resume_command,omitempty"`
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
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
			AgentID:                 a.AgentID,
			SessionID:               a.SessionID,
			Repo:                    a.Repo,
			Branch:                  a.Branch,
			TaskRef:                 a.TaskRef,
			Host:                    a.Host,
			Client:                  a.Client,
			Model:                   a.Model,
			Parent:                  a.ParentAgentID,
			ParentSessionID:         a.ParentSessionID,
			SubagentRole:            a.SubagentRole,
			SubagentChildren:        a.SubagentChildren,
			SubagentCount:           a.SubagentCount,
			ActiveSubagentCount:     a.ActiveSubagentCount,
			HistoricalSubagentCount: a.HistoricalSubagentCount,
			Status:                  a.Status,
			State:                   a.State,
			Activity:                a.ActivityState,
			IsActive:                a.IsActive,
			Lane:                    a.Lane,
			CurrentWork:             a.CurrentWork,
			WorkSummary:             a.WorkSummary,
			NextSteps:               a.NextSteps,
			HasFollowUps:            a.HasFollowUps,
			Summary:                 a.Summary,
			LastTool:                a.LastTool,
			LastSeen:                a.LastSeenAt,
			Connected:               a.PushConnected,
			WatchConnected:          a.WatchConnected,
			PushTransports:          a.PushTransports,
			DeliveryChannel:         a.DeliveryChannel,
			Leases:                  a.ActiveLeaseCount,
			StaleLeaseCount:         a.StaleLeaseCount,
			LeasedResources:         a.LeasedResources,
			TokenTotal:              a.TokenTotal,
			TokenInputTotal:         a.TokenInputTotal,
			TokenUncachedInput:      a.TokenUncachedInput,
			TokenCacheRead:          a.TokenCacheRead,
			TokenCacheWrite:         a.TokenCacheWrite,
			TokenOutputTotal:        a.TokenOutputTotal,
			TokenCacheHitPct:        a.TokenCacheHitPct,
			LLMCalls:                a.LLMCalls,
			LLMCacheHitPct:          a.LLMCacheHitPct,
			DisplayName:             a.DisplayName,
			LatestPromptPreview:     truncateRunes(a.LatestPromptPreview, 240),
			ActiveRepo:              a.ActiveRepo,
			ResumeCommand:           a.ResumeCommand,
		})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":         now.Format(time.RFC3339),
		"agents":               rows,
		"summary":              summary,
		"active_before_search": summary.ActiveTotalCount,
		"limit":                limit,
	})
}
