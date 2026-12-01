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

	"github.com/snissn/treedb-repo-mcp/internal/daemon"
	"github.com/snissn/treedb-repo-mcp/internal/memory"
	"github.com/snissn/treedb-repo-mcp/internal/telemetry"
)

//go:embed dashboard.html
var dashboardHTML []byte

// Handler serves the embedded Owner Activity Dashboard (/dashboard) and JSON
// control/telemetry APIs (/api/dashboard, /api/turns, /api/repos*).
type Handler struct {
	md *daemon.MultiDaemon
}

// New creates a dashboard HTTP handler backed by md.
func New(md *daemon.MultiDaemon) *Handler {
	return &Handler{md: md}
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

func (h *Handler) handleDashboardJSON(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	st := h.md.MultiStatus()
	reg := h.md.RegistryConfigSnapshot()
	ttl, _ := reg.EffectiveRepoIdleTTL()

	var totalDiskMiB float64
	for _, s := range st.Summaries {
		totalDiskMiB += s.DiskMiB
	}

	var overview telemetry.DashboardOverview
	var sessions []telemetry.AgentSessionSummary
	var recentTurns []telemetry.TurnRecord
	var recentEvents []telemetry.EventRecord
	if cs := h.md.ControlStore(); cs != nil {
		overview, _, sessions, recentTurns, recentEvents = cs.DashboardSnapshot(now, 80, 80)
	}

	_, memSummary := h.collectMemories(r.Context(), "", "", "", false, "", false, 100)

	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":     now.Format(time.RFC3339),
		"default_repo":     st.DefaultRepo,
		"allow_repo_admin": reg.AllowRepoAdmin,
		"repo_idle_ttl":    reg.RepoIdleTTL,
		"repo_idle_days":   ttl.Hours() / 24.0,
		"overall_health":   st.OverallHealth,
		"repo_count":       st.RepoCount,
		"total_disk_mib":   totalDiskMiB,
		"backfill_queue":   st.BackfillQueue,
		"overview":         overview,
		"memory_summary":   memSummary,
		"repos":            st.Summaries,
		"sessions":         sessions,
		"recent_turns":     recentTurns,
		"recent_events":    recentEvents,
	})
}

func (h *Handler) handleTurns(w http.ResponseWriter, r *http.Request) {
	cs := h.md.ControlStore()
	if cs == nil {
		writeJSON(w, http.StatusOK, map[string]any{"turns": []any{}})
		return
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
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
}

func (h *Handler) handleEvents(w http.ResponseWriter, r *http.Request) {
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
	res, err := svc.Consolidate(r.Context(), opts)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
