package dashboard

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const maxAutoReviewRunBodyBytes = 64 * 1024

var summarizeAutoReviews = func(st *autoreview.Store, filter autoreview.ListFilter) (autoreview.ReviewSummary, error) {
	return st.Summarize(filter)
}

func writeAutoReviewError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func (h *Handler) autoReviewSummary() map[string]any {
	if h == nil || h.md == nil {
		return map[string]any{
			"enabled":              false,
			"quota_paused":         false,
			"quota_cooldown_until": "",
			"counts":               autoreview.ReviewCounts{},
			"rollups":              autoreview.ReviewSummary{ByRunnerModel: []autoreview.RunnerModelRollup{}},
		}
	}
	cfg := h.md.AutoReviewConfig()
	mgr := h.md.AutoReviewManager()
	var quotaSnap autoreview.ManagerStatusSnapshot
	if mgr != nil {
		quotaSnap = mgr.StatusSnapshot()
	}
	summary := autoreview.ReviewSummary{
		ByRunnerModel: []autoreview.RunnerModelRollup{},
	}
	if st := h.md.AutoReviewStore(); st != nil {
		if s, err := st.Summarize(autoreview.ListFilter{}); err == nil {
			summary = s
			if summary.ByRunnerModel == nil {
				summary.ByRunnerModel = []autoreview.RunnerModelRollup{}
			}
		}
	}
	out := map[string]any{
		"enabled":              cfg.Enabled,
		"running_manager":      mgr != nil,
		"quota_paused":         quotaSnap.QuotaPaused,
		"quota_cooldown_until": quotaSnap.QuotaCooldownUntil,
		"mode":                 cfg.EffectiveMode(),
		"allowlist":            cfg.Allowlist,
		"denylist":             cfg.Denylist,
		"runner":               cfg.EffectiveRunner(),
		"runner_provider":      cfg.RunnerProvider,
		"runner_model":         cfg.RunnerModel,
		"runner_effort":        cfg.RunnerEffort,
		"max_followup_rounds":  cfg.MaxFollowupRounds,
		"skip_existing_before": cfg.SkipExistingBefore,
		"counts":               summary.Counts,
		"rollups":              summary,
	}
	if quotaSnap.LastQuotaError != "" {
		out["last_quota_error"] = quotaSnap.LastQuotaError
	}
	return out
}

func parseSinceParam(raw string, now time.Time) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if v > 0 {
			return v, true
		}
		return 0, false
	}
	lower := strings.ToLower(raw)
	var dur time.Duration
	if strings.HasSuffix(lower, "d") {
		numStr := strings.TrimSpace(lower[:len(lower)-1])
		if days, err := strconv.ParseFloat(numStr, 64); err == nil && days > 0 {
			dur = time.Duration(days * float64(24*time.Hour))
		}
	} else if d, err := time.ParseDuration(lower); err == nil && d > 0 {
		dur = d
	}
	if dur <= 0 {
		return 0, false
	}
	since := now.Add(-dur).Unix()
	if since < 0 {
		since = 0
	}
	return since, true
}

func (h *Handler) handleAutoReviews(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAutoReviewError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h == nil || h.md == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":              false,
			"quota_paused":         false,
			"quota_cooldown_until": "",
			"mode":                 config.DefaultAutoReviewMode,
			"allowlist":            []string{},
			"denylist":             []string{},
			"runner":               config.DefaultAutoReviewRunner,
			"runner_provider":      "",
			"runner_model":         "",
			"runner_effort":        "",
			"max_followup_rounds":  0,
			"skip_existing_before": "",
			"counts":               autoreview.ReviewCounts{},
			"rollups":              autoreview.ReviewSummary{ByRunnerModel: []autoreview.RunnerModelRollup{}},
			"rollups_available":    false,
			"items":                []autoreview.ReviewRecord{},
			"total":                0,
			"offset":               0,
			"limit":                50,
			"has_more":             false,
		})
		return
	}

	cfg := h.md.AutoReviewConfig()
	mgr := h.md.AutoReviewManager()
	var quotaSnap autoreview.ManagerStatusSnapshot
	if mgr != nil {
		quotaSnap = mgr.StatusSnapshot()
	}
	q := r.URL.Query()
	repoFilter := strings.TrimSpace(q.Get("repo"))
	statusFilter := strings.TrimSpace(q.Get("status"))
	shaFilter := strings.TrimSpace(q.Get("sha"))
	runnerFilter := strings.TrimSpace(q.Get("runner"))
	modelFilter := strings.TrimSpace(q.Get("model"))
	queryFilter := strings.TrimSpace(q.Get("q"))
	var prFilter int
	if rawPR := strings.TrimSpace(q.Get("pr")); rawPR != "" {
		v, err := strconv.Atoi(rawPR)
		if err != nil || v <= 0 {
			writeAutoReviewError(w, http.StatusBadRequest, "pr must be a positive integer")
			return
		}
		prFilter = v
	}
	var sinceUnix int64
	if rawSince := strings.TrimSpace(q.Get("since")); rawSince != "" {
		v, ok := parseSinceParam(rawSince, time.Now().UTC())
		if !ok {
			writeAutoReviewError(w, http.StatusBadRequest, "invalid since parameter (want unix seconds or duration like 24h, 7d, 30d)")
			return
		}
		sinceUnix = v
	}
	limit := 50
	if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
		if v, err := strconv.Atoi(rawLim); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 200 {
		limit = 200
	}
	offset := 0
	if rawOff := strings.TrimSpace(q.Get("offset")); rawOff != "" {
		if v, err := strconv.Atoi(rawOff); err == nil && v >= 0 {
			offset = v
		}
	}
	if offset > autoreview.MaxListPageOffset {
		writeAutoReviewError(w, http.StatusBadRequest, "offset exceeds maximum supported bound ("+strconv.Itoa(autoreview.MaxListPageOffset)+")")
		return
	}

	items := []autoreview.ReviewRecord{}
	total := 0
	rollupsAvailable := false
	rollupsError := ""
	summary := autoreview.ReviewSummary{
		ByRunnerModel: []autoreview.RunnerModelRollup{},
	}
	if st := h.md.AutoReviewStore(); st != nil {
		listFilter := autoreview.ListFilter{
			Repo:      repoFilter,
			PRNumber:  prFilter,
			HeadSHA:   shaFilter,
			Status:    statusFilter,
			Runner:    runnerFilter,
			Model:     modelFilter,
			Query:     queryFilter,
			SinceUnix: sinceUnix,
			Offset:    offset,
			Limit:     limit,
		}
		list, tot, err := st.ListPage(listFilter)
		if err != nil {
			status := http.StatusInternalServerError
			if strings.Contains(strings.ToLower(err.Error()), "invalid repo filter") || errors.Is(err, autoreview.ErrOffsetTooLarge) {
				status = http.StatusBadRequest
			}
			writeAutoReviewError(w, status, err.Error())
			return
		}
		total = tot
		if list != nil {
			items = list
		}
		summaryFilter := autoreview.ListFilter{
			Repo:      repoFilter,
			Runner:    runnerFilter,
			Model:     modelFilter,
			Query:     queryFilter,
			SinceUnix: sinceUnix,
		}
		s, err := summarizeAutoReviews(st, summaryFilter)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "invalid repo filter") {
				writeAutoReviewError(w, http.StatusBadRequest, err.Error())
				return
			}
			rollupsAvailable = false
			rollupsError = err.Error()
		} else {
			rollupsAvailable = true
			summary = s
			if summary.ByRunnerModel == nil {
				summary.ByRunnerModel = []autoreview.RunnerModelRollup{}
			}
		}
	}
	hasMore := offset+len(items) < total
	allowlist := cfg.Allowlist
	if allowlist == nil {
		allowlist = []string{}
	}
	denylist := cfg.Denylist
	if denylist == nil {
		denylist = []string{}
	}
	resp := map[string]any{
		"enabled":              cfg.Enabled,
		"running_manager":      mgr != nil,
		"quota_paused":         quotaSnap.QuotaPaused,
		"quota_cooldown_until": quotaSnap.QuotaCooldownUntil,
		"mode":                 cfg.EffectiveMode(),
		"allowlist":            allowlist,
		"denylist":             denylist,
		"runner":               cfg.EffectiveRunner(),
		"runner_provider":      cfg.RunnerProvider,
		"runner_model":         cfg.RunnerModel,
		"runner_effort":        cfg.RunnerEffort,
		"max_followup_rounds":  cfg.MaxFollowupRounds,
		"skip_existing_before": cfg.SkipExistingBefore,
		"counts":               summary.Counts,
		"rollups":              summary,
		"rollups_available":    rollupsAvailable,
		"items":                items,
		"total":                total,
		"offset":               offset,
		"limit":                limit,
		"has_more":             hasMore,
	}
	if !rollupsAvailable && rollupsError != "" {
		resp["rollups_error"] = rollupsError
	}
	if quotaSnap.LastQuotaError != "" {
		resp["last_quota_error"] = quotaSnap.LastQuotaError
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleAutoReviewsRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAutoReviewError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h == nil || h.md == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, "auto-review manager is unavailable")
		return
	}
	if !h.md.RegistryConfigSnapshot().AllowRepoAdmin {
		writeAutoReviewError(w, http.StatusForbidden, "auto-review manual run requires allow_repo_admin = true in repos.toml")
		return
	}
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if !strings.HasPrefix(ct, "application/json") {
		writeAutoReviewError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxAutoReviewRunBodyBytes+1))
	if err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "read request body: "+err.Error())
		return
	}
	if len(body) > maxAutoReviewRunBodyBytes {
		writeAutoReviewError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}

	var (
		repo    string
		prNum   int
		mode    string
		force   bool
		scratch []byte
	)
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "repo":
			repo, dErr = jsoncodec.String(val, dt, &scratch)
		case "pr":
			prNum, dErr = jsoncodec.Int(val, dt)
		case "mode":
			mode, dErr = jsoncodec.String(val, dt, &scratch)
		case "force":
			force, dErr = jsoncodec.Bool(val, dt)
		default:
			return errors.New("unknown field " + string(key))
		}
		return dErr
	}); err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}

	normRepo := autoreview.NormalizeRepoPattern(repo)
	if normRepo == "" || !strings.Contains(normRepo, "/") {
		writeAutoReviewError(w, http.StatusBadRequest, "repo must be a valid owner/repo slug")
		return
	}
	if prNum <= 0 {
		writeAutoReviewError(w, http.StatusBadRequest, "pr must be a positive integer")
		return
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "" && mode != config.AutoReviewModeShadow && mode != config.AutoReviewModeComment && mode != config.AutoReviewModeDryRun {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid mode (want shadow, comment, or dry_run)")
		return
	}

	rec, status, err := h.md.TriggerAutoReview(r.Context(), normRepo, prNum, mode, force)
	if err != nil {
		if errors.Is(err, daemon.ErrAutoReviewUnavailable) {
			writeAutoReviewError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if errors.Is(err, daemon.ErrAutoReviewPRNotFound) {
			writeAutoReviewError(w, http.StatusNotFound, err.Error())
			return
		}
		if status <= 0 {
			status = http.StatusBadGateway
		}
		writeAutoReviewError(w, status, err.Error())
		return
	}

	if status <= 0 {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{
		"id":       rec.ID,
		"status":   rec.Status,
		"repo":     rec.Repo,
		"pr":       rec.PRNumber,
		"head_sha": rec.HeadSHA,
		"mode":     rec.Mode,
	})
}
