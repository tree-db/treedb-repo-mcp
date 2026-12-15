package dashboard

import (
	"context"
	"encoding/csv"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

// ActivityLogEntry is one chronological item in the unified Activity Log
// (separating operational activity — task checkpoints, session handoffs, and
// lease lifecycle events — from the evergreen Knowledge Base).
type ActivityLogEntry struct {
	ID           string   `json:"id"`
	Type         string   `json:"type"` // checkpoint | handoff | lease
	Repo         string   `json:"repo,omitempty"`
	AgentID      string   `json:"agent_id,omitempty"`
	SessionID    string   `json:"session_id,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	TaskRef      string   `json:"task_ref,omitempty"`
	Status       string   `json:"status,omitempty"`
	Title        string   `json:"title,omitempty"`
	Summary      string   `json:"summary"`
	NextAction   string   `json:"next_action,omitempty"`
	FilesTouched []string `json:"files_touched,omitempty"`
	CreatedAt    int64    `json:"created_at"`
	CreatedAtISO string   `json:"created_at_iso"`
}

func (h *Handler) handleActivityLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	repoFilter := h.canonicalRepoFilter(q.Get("repo"))
	typeFilter := strings.ToLower(strings.TrimSpace(q.Get("type")))
	agentFilter := strings.TrimSpace(q.Get("agent"))
	statusFilter := strings.ToLower(strings.TrimSpace(q.Get("status")))
	textFilter := strings.TrimSpace(q.Get("q"))
	now := time.Now().UTC()
	sinceUnix := parseSinceMinutesParam(q.Get("since_minutes"), now)
	if sinceUnix == 0 && strings.TrimSpace(q.Get("window")) != "" {
		if _, dur := parseWindowParam(q.Get("window")); dur > 0 {
			sinceUnix = now.Add(-dur).Unix()
		}
	}
	limit := 120
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 300 {
			limit = n
		}
	}

	wantType := func(t string) bool {
		return typeFilter == "" || typeFilter == "all" || typeFilter == t
	}

	var (
		wg                sync.WaitGroup
		checkpointEntries []ActivityLogEntry
		handoffEntries    []ActivityLogEntry
		leaseEntries      []ActivityLogEntry
		embedEntries      []ActivityLogEntry
	)

	// 1. Task/run checkpoints (agent_turns via TreeDB secondary/range indexes).
	if wantType("checkpoint") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if h.md != nil && h.md.ControlStore() != nil {
				turns, err := h.md.ControlStore().ListTurns(telemetry.TurnFilter{
					Repo:      repoFilter,
					AgentID:   agentFilter,
					Status:    statusFilter,
					Query:     textFilter,
					SinceUnix: sinceUnix,
					Limit:     limit,
				})
				if err == nil {
					checkpointEntries = make([]ActivityLogEntry, 0, len(turns))
					for _, t := range turns {
						checkpointEntries = append(checkpointEntries, ActivityLogEntry{
							ID:           t.ID,
							Type:         "checkpoint",
							Repo:         t.Repo,
							AgentID:      t.AgentID,
							SessionID:    t.SessionID,
							Branch:       t.Branch,
							TaskRef:      t.TaskRef,
							Status:       t.Status,
							Summary:      t.Summary,
							NextAction:   t.NextAction,
							FilesTouched: t.FilesTouched,
							CreatedAt:    t.CreatedAt,
							CreatedAtISO: t.CreatedAtISO,
						})
					}
				}
			} else if coordSvc := h.coordService(); coordSvc != nil {
				sinceMin := 0
				if sinceUnix > 0 {
					sinceMin = int(now.Sub(time.Unix(sinceUnix, 0)).Minutes())
				}
				_, turns := coordSvc.ListTurnsAndSessions(repoFilter, agentFilter, statusFilter, sinceMin, limit)
				qLow := strings.ToLower(textFilter)
				checkpointEntries = make([]ActivityLogEntry, 0, len(turns))
				for _, t := range turns {
					if qLow != "" {
						hay := strings.ToLower(t.AgentID + " " + t.Repo + " " + t.TaskRef + " " + t.Branch + " " + t.Summary + " " + t.NextAction)
						if !strings.Contains(hay, qLow) {
							continue
						}
					}
					checkpointEntries = append(checkpointEntries, ActivityLogEntry{
						ID:           t.ID,
						Type:         "checkpoint",
						Repo:         t.Repo,
						AgentID:      t.AgentID,
						SessionID:    t.SessionID,
						Branch:       t.Branch,
						TaskRef:      t.TaskRef,
						Status:       t.Status,
						Summary:      t.Summary,
						NextAction:   t.NextAction,
						FilesTouched: t.FilesTouched,
						CreatedAt:    t.CreatedAt,
						CreatedAtISO: t.CreatedAtISO,
					})
				}
			}
		}()
	}

	// 2. Session handoffs (tier="handoff" — kept out of the evergreen Knowledge Base).
	if wantType("handoff") {
		wg.Add(1)
		go func() {
			defer wg.Done()
			handoffs := h.collectHandoffsForActivityLog(r.Context(), repoFilter, textFilter, sinceUnix, limit)
			agentLow := strings.ToLower(agentFilter)
			for _, mv := range handoffs {
				ts := parseISOUnix(mv.UpdatedAt)
				if ts == 0 {
					ts = parseISOUnix(mv.CreatedAt)
				}
				if sinceUnix > 0 && ts > 0 && ts < sinceUnix {
					continue
				}
				if agentLow != "" && !strings.Contains(strings.ToLower(mv.SourceAgentID), agentLow) {
					continue
				}
				st := "active"
				if !mv.Active {
					st = "superseded"
				}
				if statusFilter != "" && statusFilter != st {
					continue
				}
				var branch, taskRef string
				for _, tag := range mv.Tags {
					if strings.HasPrefix(tag, "branch:") {
						branch = strings.TrimPrefix(tag, "branch:")
					} else if strings.HasPrefix(tag, "task:") {
						taskRef = strings.TrimPrefix(tag, "task:")
					}
				}
				iso := mv.UpdatedAt
				if iso == "" {
					iso = mv.CreatedAt
				}
				handoffEntries = append(handoffEntries, ActivityLogEntry{
					ID:           mv.ID,
					Type:         "handoff",
					Repo:         mv.Repo,
					AgentID:      mv.SourceAgentID,
					Branch:       branch,
					TaskRef:      taskRef,
					Status:       st,
					Title:        mv.Title,
					Summary:      mv.Body,
					FilesTouched: mv.LinkedPaths,
					CreatedAt:    ts,
					CreatedAtISO: iso,
				})
			}
		}()
	}

	// 3. Cooperative lease lifecycle events (active/stale/released/overridden).
	if wantType("lease") {
		if coordSvc := h.coordService(); coordSvc != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				leases := coordSvc.ListLeases(r.Context(), coord.LeaseFilter{
					Repo:    repoFilter,
					AgentID: agentFilter,
					Status:  statusFilter,
					Limit:   limit,
				})
				qLow := strings.ToLower(textFilter)
				for _, l := range leases {
					ts := l.LastHeartbeatAt
					iso := l.LastHeartbeatISO
					if ts == 0 {
						ts = l.AcquiredAt
						iso = l.AcquiredAtISO
					}
					if sinceUnix > 0 && ts > 0 && ts < sinceUnix {
						continue
					}
					summary := l.Summary
					if summary == "" {
						summary = "Lease on " + l.Resource
					}
					if qLow != "" {
						hay := strings.ToLower(l.Resource + " " + l.Repo + " " + l.HolderAgentID + " " + l.Branch + " " + l.TaskRef + " " + summary)
						if !strings.Contains(hay, qLow) {
							continue
						}
					}
					leaseEntries = append(leaseEntries, ActivityLogEntry{
						ID:           l.LeaseID,
						Type:         "lease",
						Repo:         l.Repo,
						AgentID:      l.HolderAgentID,
						SessionID:    l.HolderSessionID,
						Branch:       l.Branch,
						TaskRef:      l.TaskRef,
						Status:       l.State,
						Title:        l.Resource,
						Summary:      summary,
						FilesTouched: l.OwnedPaths,
						CreatedAt:    ts,
						CreatedAtISO: iso,
					})
				}
			}()
		}
	}

	// 4. GPU embedding backfill lifecycle milestones (start / complete / error).
	if wantType("embed") && h.md != nil && h.md.ControlStore() != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cs := h.md.ControlStore()
			qLow := strings.ToLower(textFilter)
			agentLow := strings.ToLower(agentFilter)
			toolNames := []string{"embed_backfill_start", "embed_backfill_complete"}
			switch statusFilter {
			case "working":
				toolNames = []string{"embed_backfill_start"}
			case "done", "failed":
				toolNames = []string{"embed_backfill_complete"}
			}
			eventLimit := limit
			if statusFilter == "done" && eventLimit < 500 {
				eventLimit = 500
			}
			for _, toolName := range toolNames {
				evs, err := cs.ListEvents(telemetry.EventFilter{
					Tool:       toolName,
					Repo:       repoFilter,
					AgentID:    agentFilter,
					Query:      textFilter,
					ErrorsOnly: statusFilter == "failed",
					SinceUnix:  sinceUnix,
					Limit:      eventLimit,
				})
				if err != nil {
					continue
				}
				for _, ev := range evs {
					if agentLow != "" && !strings.Contains(strings.ToLower(ev.AgentID), agentLow) {
						continue
					}
					st := "done"
					if ev.Tool == "embed_backfill_start" {
						st = "working"
					} else if ev.IsError {
						st = "failed"
					}
					if statusFilter != "" && statusFilter != st {
						continue
					}
					summary := ev.QueryPreview
					if summary == "" {
						summary = ev.Tool
					}
					if qLow != "" {
						hay := strings.ToLower(ev.Tool + " " + ev.Repo + " " + ev.AgentID + " " + ev.Mode + " " + summary + " " + ev.ErrorMsg)
						if !strings.Contains(hay, qLow) {
							continue
						}
					}
					embedEntries = append(embedEntries, ActivityLogEntry{
						ID:           ev.ID,
						Type:         "embed",
						Repo:         ev.Repo,
						AgentID:      ev.AgentID,
						Status:       st,
						Title:        ev.Tool,
						Summary:      summary,
						CreatedAt:    ev.CreatedAt,
						CreatedAtISO: ev.CreatedAtISO,
					})
				}
			}
		}()
	}

	wg.Wait()
	counts := map[string]int{
		"checkpoint": len(checkpointEntries),
		"handoff":    len(handoffEntries),
		"lease":      len(leaseEntries),
		"embed":      len(embedEntries),
	}
	entries := make([]ActivityLogEntry, 0, len(checkpointEntries)+len(handoffEntries)+len(leaseEntries)+len(embedEntries))
	entries = append(entries, checkpointEntries...)
	entries = append(entries, handoffEntries...)
	entries = append(entries, leaseEntries...)
	entries = append(entries, embedEntries...)

	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].CreatedAt != entries[j].CreatedAt {
			return entries[i].CreatedAt > entries[j].CreatedAt
		}
		return entries[i].ID > entries[j].ID
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}

	if strings.EqualFold(strings.TrimSpace(q.Get("format")), "csv") {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="treedb_activity_log.csv"`)
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"created_at", "type", "repo", "agent_id", "status", "branch", "task_ref", "title", "summary", "next_action"})
		for _, e := range entries {
			_ = cw.Write([]string{e.CreatedAtISO, e.Type, e.Repo, e.AgentID, e.Status, e.Branch, e.TaskRef, e.Title, e.Summary, e.NextAction})
		}
		cw.Flush()
		return
	}

	counts["total"] = len(entries)
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": entries,
		"counts":  counts,
	})
}

func (h *Handler) collectHandoffsForActivityLog(
	ctx context.Context,
	repoFilter, textFilter string,
	sinceUnix int64,
	limit int,
) []memory.MemoryView {
	type target struct {
		name string
		svc  *memory.Service
	}
	var targets []target
	reqRepo := h.canonicalRepoFilter(repoFilter)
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

	trimmedQuery := strings.TrimSpace(textFilter)
	topK := limit
	if topK <= 0 {
		topK = 100
	}
	if trimmedQuery != "" && topK < 100 {
		topK = 100
	}
	opts := memory.RecallOptions{
		Tier:            "handoff",
		Mode:            "lexical",
		Query:           trimmedQuery,
		IncludeInactive: true,
		SkipDriftCheck:  true,
		SinceUnix:       sinceUnix,
		TopK:            topK,
	}

	results := make([][]memory.MemoryView, len(targets))
	if len(targets) <= 1 {
		for i, t := range targets {
			if rec, err := t.svc.Recall(ctx, opts); err == nil {
				results[i] = rec.Memories
			}
		}
	} else {
		var wg sync.WaitGroup
		wg.Add(len(targets))
		for i, t := range targets {
			i, t := i, t
			go func() {
				defer wg.Done()
				if rec, err := t.svc.Recall(ctx, opts); err == nil {
					results[i] = rec.Memories
				}
			}()
		}
		wg.Wait()
	}

	var all []memory.MemoryView
	for i, t := range targets {
		for _, mv := range results[i] {
			mv.Repo = t.name
			all = append(all, mv)
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		return all[i].UpdatedAt > all[j].UpdatedAt
	})
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	if all == nil {
		all = []memory.MemoryView{}
	}
	return all
}

func parseISOUnix(iso string) int64 {
	s := strings.TrimSpace(iso)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Unix()
	}
	return 0
}

func (h *Handler) handlePurgeMemories(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var req struct {
		Confirm string
		Repo    string
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "confirm":
			req.Confirm, fErr = jsoncodec.String(val, dt, &scratch)
		case "repo":
			req.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if !strings.EqualFold(strings.TrimSpace(req.Confirm), "purge") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": `confirm must be "purge"`})
		return
	}
	repoFilter := h.canonicalRepoFilter(req.Repo)
	type target struct {
		name string
		svc  *memory.Service
	}
	var targets []target
	if h.md == nil {
		if h.standaloneMem != nil && (repoFilter == "" || strings.EqualFold(repoFilter, "global")) {
			targets = append(targets, target{name: "global", svc: h.standaloneMem})
		}
	} else {
		if repoFilter == "" || strings.EqualFold(repoFilter, "global") {
			if gm := h.md.GlobalMemory(); gm != nil {
				targets = append(targets, target{name: "global", svc: gm})
			}
		}
		if !strings.EqualFold(repoFilter, "global") {
			for _, mr := range h.md.Repos() {
				if repoFilter != "" && !strings.EqualFold(mr.Name, repoFilter) {
					continue
				}
				if memSvc := mr.ActiveMemory(); memSvc != nil {
					targets = append(targets, target{name: mr.Name, svc: memSvc})
				}
			}
		}
	}
	byRepo := make(map[string]int)
	totalDeleted := 0
	for _, t := range targets {
		n, err := t.svc.PurgeAll(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": t.name + ": " + err.Error()})
			return
		}
		if n > 0 {
			byRepo[t.name] = n
			totalDeleted += n
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": totalDeleted,
		"by_repo": byRepo,
	})
}

func (h *Handler) handlePruneAgents(w http.ResponseWriter, r *http.Request) {
	coordSvc := h.coordService()
	if coordSvc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "coordination service unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req struct {
		OlderThanSec     int64
		RemoveDuplicates *bool
	}
	if body, err := jsoncodec.ReadAllAndTrim(r.Body, 0); err == nil && len(body) > 0 {
		_ = jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
			var fErr error
			switch string(key) {
			case "older_than_sec":
				req.OlderThanSec, fErr = jsoncodec.Int64(val, dt)
			case "remove_duplicates":
				req.RemoveDuplicates, fErr = jsoncodec.BoolPtr(val, dt)
			}
			return fErr
		})
	}
	removeDup := true
	if req.RemoveDuplicates != nil {
		removeDup = *req.RemoveDuplicates
	}
	pruned, err := coordSvc.PruneStalePresence(r.Context(), req.OlderThanSec, removeDup)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pruned": pruned,
	})
}
