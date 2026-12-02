package dashboard

import (
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/snissn/treedb-repo-mcp/internal/coord"
	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/telemetry"
)

//go:embed dashboard.html
var dashboardHTML []byte

// Handler serves the embedded Owner Activity Dashboard (/dashboard) and JSON
// control/telemetry/coordination APIs (/api/dashboard, /api/turns, /api/repos*,
// /api/memories*, /api/leases*, /api/messages*, /api/activity).
type Handler struct {
	md              *daemon.MultiDaemon
	standaloneMem   *memory.Service
	standaloneCoord *coord.Service
}

// New creates a dashboard HTTP handler backed by a multi-repo daemon.
func New(md *daemon.MultiDaemon) *Handler {
	return &Handler{md: md}
}

// NewStandalone creates a dashboard HTTP handler backed by a standalone
// memory-serve instance (memory + coordination without mounted repos).
func NewStandalone(memSvc *memory.Service, coordSvc *coord.Service) *Handler {
	return &Handler{
		standaloneMem:   memSvc,
		standaloneCoord: coordSvc,
	}
}

func (h *Handler) coordService() *coord.Service {
	if h.standaloneCoord != nil {
		return h.standaloneCoord
	}
	if h.md != nil {
		if cs := h.md.ControlStore(); cs != nil {
			return cs.Coord()
		}
	}
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/dashboard", "/dashboard/":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(dashboardHTML)

	case "/api/dashboard":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleDashboardJSON(w, r)

	case "/api/turns":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleTurns(w, r)

	case "/api/events":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleEvents(w, r)

	case "/api/repos":
		switch r.Method {
		case http.MethodPost:
			h.handleRegisterRepo(w, r)
		case http.MethodDelete:
			h.handleRemoveRepo(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case "/api/repos/pin":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handlePinRepo(w, r)

	case "/api/repos/sync":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleSyncRepo(w, r)

	case "/api/memories":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListMemories(w, r)

	case "/api/memories/verify":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleVerifyMemory(w, r)

	case "/api/memories/invalidate":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleInvalidateMemory(w, r)

	case "/api/memories/consolidate":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleConsolidateMemories(w, r)

	case "/api/leases":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleListLeases(w, r)

	case "/api/leases/override":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleOverrideLease(w, r)

	case "/api/leases/release":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleReleaseLease(w, r)

	case "/api/messages":
		switch r.Method {
		case http.MethodGet:
			h.handleListMessages(w, r)
		case http.MethodPost:
			h.handleSendMessage(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}

	case "/api/messages/ack":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleAckMessage(w, r)

	case "/api/activity":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.handleActivity(w, r)

	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type leaseSummary struct {
	ActiveCount int `json:"active_count"`
	StaleCount  int `json:"stale_count"`
	OpenCount   int `json:"open_count"`
	TotalCount  int `json:"total_count"`
}

type messageSummary struct {
	TotalCount     int `json:"total_count"`
	BroadcastCount int `json:"broadcast_count"`
	UrgentCount    int `json:"urgent_count"`
	UnackedCount   int `json:"unacked_count"`
}

func summarizeLeases(all []coord.LeaseRecord) leaseSummary {
	var s leaseSummary
	s.TotalCount = len(all)
	for _, l := range all {
		switch l.State {
		case "active":
			s.ActiveCount++
			s.OpenCount++
		case "stale":
			s.StaleCount++
			s.OpenCount++
		}
	}
	return s
}

func summarizeMessages(msgs []coord.MessageRecord) messageSummary {
	var s messageSummary
	s.TotalCount = len(msgs)
	for _, m := range msgs {
		if m.Broadcast {
			s.BroadcastCount++
		}
		if m.Priority == "urgent" {
			s.UrgentCount++
		}
		if m.AckCount == 0 {
			s.UnackedCount++
		}
	}
	return s
}

func (h *Handler) handleDashboardJSON(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	mode := "multi-repo"
	overallHealth := "green"
	defaultRepo := ""
	allowRepoAdmin := false
	repoIdleTTL := ""
	repoIdleDays := 14.0
	repoCount := 0
	var totalDiskMiB float64
	var backfillQueue []string
	var repoSummaries any = []any{}

	var overview telemetry.DashboardOverview
	var sessions any = []any{}
	var recentTurns any = []any{}
	var recentEvents any = []any{}

	if h.md != nil {
		st := h.md.MultiStatus()
		reg := h.md.RegistryConfigSnapshot()
		ttl, _ := reg.EffectiveRepoIdleTTL()
		defaultRepo = st.DefaultRepo
		allowRepoAdmin = reg.AllowRepoAdmin
		repoIdleTTL = reg.RepoIdleTTL
		repoIdleDays = ttl.Hours() / 24.0
		overallHealth = st.OverallHealth
		repoCount = st.RepoCount
		backfillQueue = st.BackfillQueue
		repoSummaries = st.Summaries
		for _, s := range st.Summaries {
			totalDiskMiB += s.DiskMiB
		}
		if cs := h.md.ControlStore(); cs != nil {
			ov, _, sess, turns, evs := cs.DashboardSnapshot(now, 80, 80)
			overview = ov
			sessions = sess
			recentTurns = turns
			recentEvents = evs
		}
	} else {
		mode = "memory-serve"
		if coordSvc := h.coordService(); coordSvc != nil {
			csess, cturns := coordSvc.ListTurnsAndSessions("", "", "", 24*60, 80)
			sessions = csess
			recentTurns = cturns
			overview.Turns24h = len(cturns)
			active15m := map[string]struct{}{}
			active24h := map[string]struct{}{}
			cutoff15m := now.Add(-15 * time.Minute).Unix()
			for _, ss := range csess {
				active24h[ss.AgentID] = struct{}{}
				if ss.LastSeenAt >= cutoff15m {
					active15m[ss.AgentID] = struct{}{}
				}
			}
			overview.ActiveAgents15m = len(active15m)
			overview.ActiveAgents24h = len(active24h)
		}
	}

	_, memSummary := h.collectMemories(r.Context(), "", "", "", false, "", false, 100)

	var leases []coord.LeaseRecord
	var lSum leaseSummary
	var recentMessages []coord.MessageRecord
	var mSum messageSummary
	if coordSvc := h.coordService(); coordSvc != nil {
		allLeases := coordSvc.ListLeases(r.Context(), coord.LeaseFilter{Status: "all", Limit: 200})
		lSum = summarizeLeases(allLeases)
		leases = coordSvc.ListLeases(r.Context(), coord.LeaseFilter{Status: "open", Limit: 100})
		recentMessages = coordSvc.ListMessages(r.Context(), coord.MessageListOptions{Limit: 100})
		mSum = summarizeMessages(recentMessages)
	}
	if leases == nil {
		leases = []coord.LeaseRecord{}
	}
	if recentMessages == nil {
		recentMessages = []coord.MessageRecord{}
	}
	if backfillQueue == nil {
		backfillQueue = []string{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":     now.Format(time.RFC3339),
		"mode":             mode,
		"default_repo":     defaultRepo,
		"allow_repo_admin": allowRepoAdmin,
		"repo_idle_ttl":    repoIdleTTL,
		"repo_idle_days":   repoIdleDays,
		"overall_health":   overallHealth,
		"repo_count":       repoCount,
		"total_disk_mib":   totalDiskMiB,
		"backfill_queue":   backfillQueue,
		"overview":         overview,
		"memory_summary":   memSummary,
		"lease_summary":    lSum,
		"leases":           leases,
		"messages_summary": mSum,
		"recent_messages":  recentMessages,
		"repos":            repoSummaries,
		"sessions":         sessions,
		"recent_turns":     recentTurns,
		"recent_events":    recentEvents,
	})
}

func (h *Handler) handleTurns(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	if h.md != nil {
		cs := h.md.ControlStore()
		if cs == nil {
			writeJSON(w, http.StatusOK, map[string]any{"turns": []any{}})
			return
		}
		turns, err := cs.ListTurns(telemetry.TurnFilter{
			Repo:    r.URL.Query().Get("repo"),
			AgentID: r.URL.Query().Get("agent_id"),
			Status:  r.URL.Query().Get("status"),
			Query:   r.URL.Query().Get("q"),
			Limit:   limit,
		})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"turns": turns})
		return
	}
	if coordSvc := h.coordService(); coordSvc != nil {
		_, turns := coordSvc.ListTurnsAndSessions(
			r.URL.Query().Get("repo"),
			r.URL.Query().Get("agent_id"),
			r.URL.Query().Get("status"),
			0,
			limit,
		)
		writeJSON(w, http.StatusOK, map[string]any{"turns": turns})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"turns": []any{}})
}

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []any{}})
		return
	}
	cs := h.md.ControlStore()
	if cs == nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []any{}})
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	var minLat int64
	if raw := strings.TrimSpace(r.URL.Query().Get("min_latency_ms")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			minLat = n
		}
	}
	events, err := cs.ListEvents(telemetry.EventFilter{
		Tool:         r.URL.Query().Get("tool"),
		Repo:         r.URL.Query().Get("repo"),
		ErrorsOnly:   strings.EqualFold(r.URL.Query().Get("errors_only"), "true"),
		ZeroHitsOnly: strings.EqualFold(r.URL.Query().Get("zero_hits"), "true"),
		MinLatencyMs: minLat,
		Limit:        limit,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (h *Handler) handleRegisterRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req daemon.RegisterRepoRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if req.AddedBy == "" {
		req.AddedBy = "dashboard"
	}
	res, err := h.md.RegisterRepo(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleRemoveRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repo query param is required"})
		return
	}
	force := strings.EqualFold(r.URL.Query().Get("force"), "true")
	deleteData := strings.EqualFold(r.URL.Query().Get("delete_data"), "true")
	if err := h.md.RemoveRepo(r.Context(), repo, force, deleteData); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": repo})
}

func (h *Handler) handlePinRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Repo   string `json:"repo"`
		Pinned bool   `json:"pinned"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := h.md.SetRepoPinned(req.Repo, req.Pinned); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repo": req.Repo, "pinned": req.Pinned})
}

func (h *Handler) handleSyncRepo(w http.ResponseWriter, r *http.Request) {
	if h.md == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository management is unavailable in standalone memory-serve mode"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Repo string `json:"repo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	mr, err := h.md.GetRepo(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	res, err := mr.Daemon.TriggerSync(r.Context(), true, !mr.ActiveConfig().DisableGitHub, false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repo": mr.Name, "result": res})
}

type memorySummary struct {
	Total                 int `json:"total"`
	GlobalCount           int `json:"global_count"`
	StaleCount            int `json:"stale_count"`
	UnverifiedCount       int `json:"unverified_count"`
	VerifiedCount         int `json:"verified_count"`
	InjectionFlaggedCount int `json:"injection_flagged_count"`
}

func (h *Handler) resolveMemoryService(repo string) (*memory.Service, string, error) {
	if h.md == nil {
		if h.standaloneMem != nil {
			return h.standaloneMem, "global", nil
		}
		return nil, "", http.ErrMissingFile
	}
	req := strings.TrimSpace(repo)
	if strings.EqualFold(req, "global") {
		if gm := h.md.GlobalMemory(); gm != nil {
			return gm, "global", nil
		}
		return nil, "", http.ErrMissingFile
	}
	mr, err := h.md.GetRepo(req)
	if err != nil {
		return nil, "", err
	}
	memSvc := mr.ActiveMemory()
	if memSvc == nil {
		return nil, "", http.ErrMissingFile
	}
	return memSvc, mr.Name, nil
}

func (h *Handler) collectMemories(
	ctx context.Context,
	repoFilter, tierFilter, verFilter string,
	staleOnly bool,
	query string,
	includeInactive bool,
	limit int,
) ([]memory.MemoryView, memorySummary) {
	type target struct {
		name string
		svc  *memory.Service
	}
	var targets []target
	reqRepo := strings.TrimSpace(repoFilter)
	if h.md == nil {
		if h.standaloneMem != nil && (reqRepo == "" || strings.EqualFold(reqRepo, "global")) {
			targets = append(targets, target{name: "global", svc: h.standaloneMem})
		}
	} else {
		if reqRepo == "" || strings.EqualFold(reqRepo, "global") {
			if gm := h.md.GlobalMemory(); gm != nil {
				targets = append(targets, target{name: "global", svc: gm})
			}
		}
		if !strings.EqualFold(reqRepo, "global") {
			for _, mr := range h.md.Repos() {
				if reqRepo != "" && !strings.EqualFold(mr.Name, reqRepo) {
					continue
				}
				if memSvc := mr.ActiveMemory(); memSvc != nil {
					targets = append(targets, target{name: mr.Name, svc: memSvc})
				}
			}
		}
	}

	var all []memory.MemoryView
	var sum memorySummary
	for _, t := range targets {
		rec, err := t.svc.Recall(ctx, memory.RecallOptions{
			Query:              strings.TrimSpace(query),
			Mode:               "lexical",
			Tier:               strings.TrimSpace(tierFilter),
			VerificationStatus: strings.TrimSpace(verFilter),
			IncludeInactive:    includeInactive,
			TopK:               100,
		})
		if err != nil {
			continue
		}
		for _, mv := range rec.Memories {
			mv.Repo = t.name
			sum.Total++
			if t.name == "global" {
				sum.GlobalCount++
			}
			if mv.StaleCodeWarning {
				sum.StaleCount++
			}
			if mv.VerificationStatus == "unverified" || mv.VerificationStatus == "" {
				sum.UnverifiedCount++
			} else {
				sum.VerifiedCount++
			}
			if mv.InjectionWarning {
				sum.InjectionFlaggedCount++
			}
			if staleOnly && !mv.StaleCodeWarning {
				continue
			}
			all = append(all, mv)
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].StaleCodeWarning != all[j].StaleCodeWarning {
			return all[i].StaleCodeWarning
		}
		return all[i].UpdatedAt > all[j].UpdatedAt
	})
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	if all == nil {
		all = []memory.MemoryView{}
	}
	return all, sum
}

func (h *Handler) handleListMemories(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	mems, sum := h.collectMemories(
		r.Context(),
		q.Get("repo"),
		q.Get("tier"),
		q.Get("verification"),
		strings.EqualFold(q.Get("stale_only"), "true"),
		q.Get("q"),
		strings.EqualFold(q.Get("include_inactive"), "true"),
		limit,
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"memories": mems,
		"summary":  sum,
	})
}

func (h *Handler) handleVerifyMemory(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Repo               string `json:"repo"`
		ID                 string `json:"id"`
		VerificationStatus string `json:"verification_status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.VerificationStatus) == "" {
		req.VerificationStatus = "owner_confirmed"
	}
	svc, name, err := h.resolveMemoryService(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	mv, err := svc.UpdateVerification(r.Context(), req.ID, req.VerificationStatus)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	mv.Repo = name
	writeJSON(w, http.StatusOK, mv)
}

func (h *Handler) handleInvalidateMemory(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Repo   string `json:"repo"`
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		req.Reason = "invalidated_via_dashboard"
	}
	svc, name, err := h.resolveMemoryService(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	mv, err := svc.Invalidate(r.Context(), memory.InvalidateInput{ID: req.ID, Reason: req.Reason})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	mv.Repo = name
	writeJSON(w, http.StatusOK, mv)
}

func (h *Handler) handleConsolidateMemories(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		Repo   string `json:"repo"`
		DryRun bool   `json:"dry_run"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.Repo) == "" {
		req.Repo = "global"
	}
	svc, name, err := h.resolveMemoryService(req.Repo)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	opts := memory.ConsolidateOptions{DryRun: req.DryRun}
	if h.md != nil {
		if cs := h.md.ControlStore(); cs != nil {
			filterRepo := name
			if filterRepo == "global" {
				filterRepo = ""
			}
			if turns, tErr := cs.ListTurns(telemetry.TurnFilter{Repo: filterRepo, Status: "done", Limit: 30}); tErr == nil {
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
	}
	res, err := svc.Consolidate(r.Context(), opts)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Coordination APIs: Leases, Messages, and Unified Activity ---

func (h *Handler) handleListLeases(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"leases":  []any{},
			"summary": leaseSummary{},
		})
		return
	}
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	if status == "" {
		status = "open"
	}
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	all := coordSvc.ListLeases(r.Context(), coord.LeaseFilter{
		Repo:    q.Get("repo"),
		AgentID: q.Get("agent_id"),
		Status:  "all",
		Limit:   500,
	})
	sum := summarizeLeases(all)
	items := coordSvc.ListLeases(r.Context(), coord.LeaseFilter{
		Repo:    q.Get("repo"),
		AgentID: q.Get("agent_id"),
		Status:  status,
		Limit:   limit,
	})
	if items == nil {
		items = []coord.LeaseRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"leases":  items,
		"summary": sum,
	})
}

func (h *Handler) handleOverrideLease(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req coord.OverrideLeaseInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.AgentID) == "" {
		req.AgentID = "owner"
	}
	res, err := coordSvc.OverrideLease(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  res.Guidance,
			"result": res,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleReleaseLease(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req coord.ReleaseLeaseInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	res, err := coordSvc.ReleaseLease(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if !res.OK {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  res.Guidance,
			"result": res,
		})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleListMessages(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"messages": []any{},
			"summary":  messageSummary{},
		})
		return
	}
	q := r.URL.Query()
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	includeExpired := strings.EqualFold(q.Get("include_expired"), "true")
	agentID := strings.TrimSpace(q.Get("agent_id"))
	if agentID != "" && strings.EqualFold(q.Get("inbox"), "true") {
		var unreadOnly *bool
		if raw := strings.TrimSpace(q.Get("unread_only")); raw != "" {
			v := strings.EqualFold(raw, "true")
			unreadOnly = &v
		}
		inbox, err := coordSvc.Inbox(r.Context(), coord.InboxOptions{
			AgentID:        agentID,
			Repo:           q.Get("repo"),
			TaskRef:        q.Get("task_ref"),
			Priority:       q.Get("priority"),
			UnreadOnly:     unreadOnly,
			IncludeExpired: includeExpired,
			Limit:          limit,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		msgs := inbox.Messages
		if msgs == nil {
			msgs = []coord.MessageRecord{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"agent_id":     inbox.AgentID,
			"unread_count": inbox.UnreadCount,
			"messages":     msgs,
			"summary":      summarizeMessages(msgs),
		})
		return
	}

	msgs := coordSvc.ListMessages(r.Context(), coord.MessageListOptions{
		AgentID:        agentID,
		Repo:           q.Get("repo"),
		TaskRef:        q.Get("task_ref"),
		Priority:       q.Get("priority"),
		IncludeExpired: includeExpired,
		Limit:          limit,
	})
	if msgs == nil {
		msgs = []coord.MessageRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"summary":  summarizeMessages(msgs),
	})
}

func (h *Handler) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req coord.SendMessageInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.FromAgentID) == "" {
		req.FromAgentID = "owner"
	}
	rec, err := coordSvc.SendMessage(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (h *Handler) handleAckMessage(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req coord.AckInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.AgentID) == "" {
		req.AgentID = "owner"
	}
	res, err := coordSvc.AckMessages(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleActivity(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	now := time.Now().UTC()
	q := r.URL.Query()
	repo := strings.TrimSpace(q.Get("repo"))
	status := strings.TrimSpace(q.Get("status"))
	agentID := strings.TrimSpace(q.Get("agent_id"))
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	sinceMin := 0
	if raw := strings.TrimSpace(q.Get("since_minutes")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			sinceMin = n
		}
	}

	activeLeases := make([]coord.LeaseRecord, 0)
	staleLeases := make([]coord.LeaseRecord, 0)
	var recentMessages []coord.MessageRecord
	if coordSvc != nil {
		leaseStatus := "open"
		if strings.EqualFold(q.Get("include_stale"), "false") {
			leaseStatus = "active"
		}
		for _, l := range coordSvc.ListLeases(r.Context(), coord.LeaseFilter{Repo: repo, Status: leaseStatus, Limit: 100}) {
			if l.State == "active" {
				activeLeases = append(activeLeases, l)
			} else if l.State == "stale" {
				staleLeases = append(staleLeases, l)
			}
		}
		recentMessages = coordSvc.ListMessages(r.Context(), coord.MessageListOptions{
			AgentID: agentID,
			Repo:    repo,
			Limit:   30,
		})
	}
	if recentMessages == nil {
		recentMessages = []coord.MessageRecord{}
	}

	resp := map[string]any{
		"generated_at":    now.Format(time.RFC3339),
		"active_leases":   activeLeases,
		"stale_leases":    staleLeases,
		"recent_messages": recentMessages,
	}

	if h.md != nil && h.md.ControlStore() != nil {
		cs := h.md.ControlStore()
		_, _, sessions, _, _ := cs.DashboardSnapshot(now, 80, 0)
		filteredSessions := make([]telemetry.AgentSessionSummary, 0)
		repoLow := strings.ToLower(repo)
		statusLow := strings.ToLower(status)
		var cutoff int64
		if sinceMin > 0 {
			cutoff = now.Add(-time.Duration(sinceMin) * time.Minute).Unix()
		}
		for _, ss := range sessions {
			if cutoff > 0 && ss.LastSeenAt < cutoff {
				continue
			}
			if repoLow != "" && strings.ToLower(ss.Repo) != repoLow {
				continue
			}
			if statusLow != "" && strings.ToLower(ss.Status) != statusLow {
				continue
			}
			filteredSessions = append(filteredSessions, ss)
		}
		turns, _ := cs.ListTurns(telemetry.TurnFilter{
			Repo:   repo,
			Status: status,
			Limit:  limit,
		})
		if turns == nil {
			turns = []telemetry.TurnRecord{}
		}
		resp["sessions"] = filteredSessions
		resp["recent_turns"] = turns
	} else if coordSvc != nil {
		sessions, turns := coordSvc.ListTurnsAndSessions(repo, agentID, status, sinceMin, limit)
		resp["sessions"] = sessions
		resp["recent_turns"] = turns
	} else {
		resp["sessions"] = []any{}
		resp["recent_turns"] = []any{}
	}

	writeJSON(w, http.StatusOK, resp)
}
