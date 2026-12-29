package dashboard

import (
	"context"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
)

const (
	overviewCacheTTL        = 3 * time.Second
	overviewCacheMaxStale   = 30 * time.Second
	overviewRefreshTimeout  = 5 * time.Second
	maxOverviewCacheEntries = 16
	overviewStatusCacheAge  = 30 * time.Second
)

type overviewCacheKey struct {
	repo   string
	window string
}

type overviewCacheEntry struct {
	payload   []byte
	cachedAt  time.Time
	expiresAt time.Time
	gen       uint64
}

type overviewSWRStore struct {
	mu          sync.Mutex
	entries     map[overviewCacheKey]overviewCacheEntry
	refreshing  map[overviewCacheKey]bool
	nextGen     uint64
	wg          sync.WaitGroup
	nowFn       func() time.Time // optional test hook
	bgRefreshFn func()           // optional test hook invoked on background refresh
}

func (s *overviewSWRStore) now() time.Time {
	s.mu.Lock()
	fn := s.nowFn
	s.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now().UTC()
}

// get looks up key in the bounded SWR cache.
//   - Fresh hit (now < expiresAt): returns (payload, true, false, false, 0).
//   - Stale hit (expiresAt <= now < expiresAt+maxStale): returns (payload, false, true, shouldRefresh, startGen),
//     where shouldRefresh is true for at most one caller per key until clearRefreshing(key) runs.
//   - Cold miss or expired beyond maxStale: returns (nil, false, false, false, 0).
func (s *overviewSWRStore) get(key overviewCacheKey, now time.Time) (payload []byte, fresh bool, stale bool, shouldRefresh bool, startGen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		return nil, false, false, false, 0
	}
	e, ok := s.entries[key]
	if !ok {
		return nil, false, false, false, 0
	}
	if now.Before(e.expiresAt) {
		return e.payload, true, false, false, 0
	}
	if now.Before(e.expiresAt.Add(overviewCacheMaxStale)) {
		if s.refreshing == nil {
			s.refreshing = make(map[overviewCacheKey]bool, maxOverviewCacheEntries)
		}
		if !s.refreshing[key] {
			s.refreshing[key] = true
			shouldRefresh = true
			startGen = e.gen
		}
		return e.payload, false, true, shouldRefresh, startGen
	}
	return nil, false, false, false, 0
}

func (s *overviewSWRStore) clearRefreshing(key overviewCacheKey) {
	s.mu.Lock()
	delete(s.refreshing, key)
	s.mu.Unlock()
}

func (s *overviewSWRStore) putLocked(key overviewCacheKey, payload []byte, now time.Time) {
	if s.entries == nil {
		s.entries = make(map[overviewCacheKey]overviewCacheEntry, maxOverviewCacheEntries)
	}
	if _, exists := s.entries[key]; !exists && len(s.entries) >= maxOverviewCacheEntries {
		var oldestKey overviewCacheKey
		var oldestTime time.Time
		first := true
		for k, v := range s.entries {
			if first || v.cachedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.cachedAt
				first = false
			}
		}
		if !first {
			delete(s.entries, oldestKey)
		}
	}
	s.nextGen++
	s.entries[key] = overviewCacheEntry{
		payload:   payload,
		cachedAt:  now,
		expiresAt: now.Add(overviewCacheTTL),
		gen:       s.nextGen,
	}
}

func (s *overviewSWRStore) put(key overviewCacheKey, payload []byte, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(key, payload, now)
}

// putIfGen publishes payload only if no newer entry has been stored for key
// since expectedGen was observed (preventing an older background refresh from
// clobbering a newer fresh=1 publication).
func (s *overviewSWRStore) putIfGen(key overviewCacheKey, payload []byte, now time.Time, expectedGen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, exists := s.entries[key]; exists && cur.gen != expectedGen {
		return false
	}
	s.putLocked(key, payload, now)
	return true
}

func (s *overviewSWRStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (h *Handler) overviewCacheLen() int {
	return h.overviewCache.len()
}

type overviewRepoItem struct {
	Name       string   `json:"name"`
	GitHubRepo string   `json:"github_repo,omitempty"`
	Aliases    []string `json:"aliases,omitempty"`
	Health     string   `json:"health"`
	LagCommits int      `json:"lag_commits"`
}

func overviewAliasesForRepo(raw []string, name, githubRepo string, declaredOwners map[string]string) []string {
	if len(raw) == 0 {
		return nil
	}
	nameLow := strings.ToLower(strings.TrimSpace(name))
	ghLow := strings.ToLower(strings.TrimSpace(githubRepo))
	seen := make(map[string]struct{}, len(raw))
	var out []string
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		low := strings.ToLower(trimmed)
		if low == nameLow || (ghLow != "" && low == ghLow) {
			continue
		}
		if owner, taken := declaredOwners[low]; taken && owner != nameLow {
			continue
		}
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

type overviewAgentsSummary struct {
	ActiveTotalCount   int     `json:"active_total_count"`
	WorkingCount       int     `json:"working_count"`
	BlockedCount       int     `json:"blocked_count"`
	PushConnectedCount int     `json:"push_connected_count"`
	InactiveCount      int     `json:"inactive_count"`
	TokenInputTotal    int64   `json:"token_input_total"`
	TokenCacheRead     int64   `json:"token_cache_read"`
	TokenCacheHitPct   float64 `json:"token_cache_hit_pct"`
}

type overviewComputeSummary struct {
	HostsCount    int `json:"hosts_count"`
	TotalSlots    int `json:"total_slots"`
	UsedSlots     int `json:"used_slots"`
	ActiveLeases  int `json:"active_leases"`
	StaleLeases   int `json:"stale_leases"`
	WaitlistCount int `json:"waitlist_count"`
}

type overviewLeasesSummary struct {
	ActiveCount int `json:"active_count"`
	StaleCount  int `json:"stale_count"`
}

type overviewMessagesSummary struct {
	TotalCount   int `json:"total_count"`
	UnackedCount int `json:"unacked_count"`
	UrgentCount  int `json:"urgent_count"`
}

type overviewActivitySummary struct {
	TurnsWindow   int     `json:"turns_window"`
	SessionsCount int     `json:"sessions_count"`
	QueriesWindow int     `json:"queries_window"`
	ErrorRatePct  float64 `json:"error_rate_pct"`
	P95Ms         int64   `json:"p95_ms"`
}

type overviewResponse struct {
	GeneratedAt    string                     `json:"generated_at"`
	Mode           string                     `json:"mode"`
	ActiveRepo     string                     `json:"active_repo"`
	ActiveWindow   string                     `json:"active_window"`
	DefaultRepo    string                     `json:"default_repo"`
	AllowRepoAdmin bool                       `json:"allow_repo_admin"`
	OverallHealth  string                     `json:"overall_health"`
	RepoCount      int                        `json:"repo_count"`
	TotalDiskMiB   float64                    `json:"total_disk_mib"`
	ReposList      []overviewRepoItem         `json:"repos_list"`
	Agents         overviewAgentsSummary      `json:"agents"`
	Compute        overviewComputeSummary     `json:"compute"`
	Leases         overviewLeasesSummary      `json:"leases"`
	Messages       overviewMessagesSummary    `json:"messages"`
	Activity       overviewActivitySummary    `json:"activity"`
	StorageAlerts  []telemetry.StorageWarning `json:"storage_alerts"`
	AutoReview     map[string]any             `json:"auto_review"`
}

// overviewAutoReviewSummary returns the auto-review status summary for /api/overview.
func (h *Handler) overviewAutoReviewSummary() map[string]any {
	return h.autoReviewSummary()
}

func (h *Handler) handleOverview(w http.ResponseWriter, r *http.Request) {
	now := h.overviewCache.now()
	q := r.URL.Query()
	repoFilter := h.canonicalRepoFilter(q.Get("repo"))
	windowLabel, windowDur := parseWindowParam(q.Get("window"))
	fresh := strings.EqualFold(strings.TrimSpace(q.Get("fresh")), "1") ||
		strings.EqualFold(strings.TrimSpace(q.Get("fresh")), "true")

	cacheKey := overviewCacheKey{repo: repoFilter, window: windowLabel}
	if !fresh {
		cached, isFresh, isStale, shouldRefresh, startGen := h.overviewCache.get(cacheKey, now)
		if isFresh {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(cached)
			return
		}
		if isStale {
			if shouldRefresh {
				h.overviewCache.wg.Add(1)
				go func() {
					defer h.overviewCache.wg.Done()
					defer h.overviewCache.clearRefreshing(cacheKey)
					h.overviewCache.mu.Lock()
					hook := h.overviewCache.bgRefreshFn
					h.overviewCache.mu.Unlock()
					if hook != nil {
						hook()
					}
					bgCtx, cancel := context.WithTimeout(context.Background(), overviewRefreshTimeout)
					defer cancel()
					bgNow := h.overviewCache.now()
					resp := h.buildOverview(bgCtx, bgNow, repoFilter, windowLabel, windowDur)
					if bgCtx.Err() != nil {
						return
					}
					if encoded, err := jsoncodec.Marshal(resp); err == nil {
						h.overviewCache.putIfGen(cacheKey, encoded, bgNow, startGen)
					}
				}()
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(cached)
			return
		}
	}

	resp := h.buildOverview(r.Context(), now, repoFilter, windowLabel, windowDur)
	encoded, err := jsoncodec.Marshal(resp)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if r.Context().Err() == nil {
		h.overviewCache.put(cacheKey, encoded, now)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(encoded)
}

func (h *Handler) buildOverview(
	ctx context.Context,
	now time.Time,
	repoFilter, windowLabel string,
	windowDur time.Duration,
) overviewResponse {
	out := overviewResponse{
		GeneratedAt:   now.Format(time.RFC3339),
		Mode:          "memory-serve",
		ActiveRepo:    repoFilter,
		ActiveWindow:  windowLabel,
		OverallHealth: "green",
		ReposList:     []overviewRepoItem{},
		StorageAlerts: []telemetry.StorageWarning{},
		AutoReview:    h.overviewAutoReviewSummary(),
	}

	// Strictly read-only load of h.hygieneCache — NEVER spawns a disk hygiene scan.
	if entry := h.hygieneCache.Load(); entry != nil && entry.report != nil && len(entry.report.Warnings) > 0 {
		out.StorageAlerts = entry.report.Warnings
	}

	coordSvc := h.coordService()
	var wg sync.WaitGroup

	// Leg 1: Cached repo metadata (multi-repo mode only; zero MultiStatusWithQueries24h walk).
	var statusRep daemon.MultiStatusReport
	var allowRepoAdmin bool
	if h.md != nil {
		out.Mode = "multi-repo"
		wg.Add(1)
		go func() {
			defer wg.Done()
			reg := h.md.RegistryConfigSnapshot()
			allowRepoAdmin = reg.AllowRepoAdmin
			statusRep = h.md.MultiStatusCached(overviewStatusCacheAge)
		}()
	}

	// Leg 2: Fast active agents summary (PresenceOnly; zero mailbox scan).
	var agentSum coord.AgentListSummary
	if coordSvc != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, agentSum = coordSvc.CurrentAgents(ctx, repoFilter, "", 1)
		}()
	}

	// Leg 3: Compute pool snapshot + exact lease & message counts (no row truncation).
	var compSnap coord.ComputePoolSnapshot
	var compOK bool
	var lSum coord.LeaseCountSummary
	var mSum coord.MessageCountSummary
	if coordSvc != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if snap, err := coordSvc.ComputePoolSnapshot(ctx); err == nil {
				compSnap = snap
				compOK = true
			}
			lSum = coordSvc.CountLeaseSummary(ctx, repoFilter)
			var msgSince int64
			if windowDur > 0 {
				msgSince = now.Add(-windowDur).Unix()
			}
			mSum = coordSvc.CountMessagesSummary(ctx, repoFilter, msgSince)
		}()
	}

	// Leg 4: Activity counts (counts only via DashboardSnapshotFiltered(..., 1, 1) or standalone coord).
	var act overviewActivitySummary
	if h.md != nil && h.md.ControlStore() != nil {
		cs := h.md.ControlStore()
		wg.Add(1)
		go func() {
			defer wg.Done()
			ov, _, sess, _, _ := cs.DashboardSnapshotFiltered(now, windowDur, repoFilter, 1, 1)
			act = overviewActivitySummary{
				TurnsWindow:   ov.Turns24h,
				SessionsCount: len(sess),
				QueriesWindow: ov.Queries24h,
				ErrorRatePct:  ov.ErrorRatePct24h,
				P95Ms:         ov.P95LatencyMs24h,
			}
		}()
	} else if coordSvc != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sinceMin := int(windowDur.Minutes())
			csess, _ := coordSvc.ListTurnsAndSessions(repoFilter, "", "", sinceMin, 1)
			turnsWindow := 0
			for _, s := range csess {
				turnsWindow += s.TurnCount
			}
			act = overviewActivitySummary{
				TurnsWindow:   turnsWindow,
				SessionsCount: len(csess),
			}
		}()
	}

	wg.Wait()

	if h.md != nil {
		out.DefaultRepo = statusRep.DefaultRepo
		out.AllowRepoAdmin = allowRepoAdmin
		if statusRep.OverallHealth != "" {
			out.OverallHealth = statusRep.OverallHealth
		}
		out.RepoCount = statusRep.RepoCount
		declaredOwners := make(map[string]string, len(statusRep.Summaries)*2)
		for _, s := range statusRep.Summaries {
			owner := strings.ToLower(strings.TrimSpace(s.Name))
			if owner != "" {
				if prev, exists := declaredOwners[owner]; exists && prev != owner {
					declaredOwners[owner] = "*"
				} else {
					declaredOwners[owner] = owner
				}
			}
			if gh := strings.ToLower(strings.TrimSpace(s.GitHubRepo)); gh != "" {
				if prev, exists := declaredOwners[gh]; exists && prev != owner {
					declaredOwners[gh] = "*"
				} else {
					declaredOwners[gh] = owner
				}
			}
		}
		reposList := make([]overviewRepoItem, 0, len(statusRep.Summaries))
		var diskMiB float64
		for _, s := range statusRep.Summaries {
			diskMiB += s.DiskMiB
			reposList = append(reposList, overviewRepoItem{
				Name:       s.Name,
				GitHubRepo: s.GitHubRepo,
				Aliases:    overviewAliasesForRepo(h.md.RepoAliasesFor(s.Name), s.Name, s.GitHubRepo, declaredOwners),
				Health:     s.Health,
				LagCommits: s.LagCommits,
			})
		}
		out.TotalDiskMiB = math.Round(diskMiB*10) / 10
		out.ReposList = reposList
	}

	out.Agents = overviewAgentsSummary{
		ActiveTotalCount:   agentSum.ActiveTotalCount,
		WorkingCount:       agentSum.WorkingCount,
		BlockedCount:       agentSum.BlockedCount,
		PushConnectedCount: agentSum.PushConnectedCount,
		InactiveCount:      agentSum.InactiveCount,
		TokenInputTotal:    agentSum.TokenInputTotal,
		TokenCacheRead:     agentSum.TokenCacheRead,
		TokenCacheHitPct:   agentSum.TokenCacheHitPct,
	}

	if compOK {
		out.Compute = overviewComputeSummary{
			HostsCount:    len(compSnap.Hosts),
			TotalSlots:    compSnap.TotalSlots,
			UsedSlots:     compSnap.UsedSlots,
			ActiveLeases:  compSnap.ActiveLeases,
			StaleLeases:   compSnap.StaleLeases,
			WaitlistCount: compSnap.WaitlistCount,
		}
	}

	out.Leases = overviewLeasesSummary{
		ActiveCount: lSum.ActiveCount,
		StaleCount:  lSum.StaleCount,
	}

	out.Messages = overviewMessagesSummary{
		TotalCount:   mSum.TotalCount,
		UnackedCount: mSum.UnackedCount,
		UrgentCount:  mSum.UrgentCount,
	}

	out.Activity = act
	return out
}
