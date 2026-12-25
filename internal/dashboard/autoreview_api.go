package dashboard

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const maxAutoReviewRunBodyBytes = 64 * 1024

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
			"items":                []autoreview.ReviewRecord{},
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
	limit := 50
	if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
		if v, err := strconv.Atoi(rawLim); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 200 {
		limit = 200
	}

	items := []autoreview.ReviewRecord{}
	summary := autoreview.ReviewSummary{
		ByRunnerModel: []autoreview.RunnerModelRollup{},
	}
	if st := h.md.AutoReviewStore(); st != nil {
		if list, err := st.List(autoreview.ListFilter{
			Repo:   repoFilter,
			Status: statusFilter,
			Limit:  limit,
		}); err == nil && list != nil {
			items = list
		}
		if s, err := st.Summarize(autoreview.ListFilter{Repo: repoFilter}); err == nil {
			summary = s
			if summary.ByRunnerModel == nil {
				summary.ByRunnerModel = []autoreview.RunnerModelRollup{}
			}
		}
	}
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
		"items":                items,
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
