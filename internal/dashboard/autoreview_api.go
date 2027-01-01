package dashboard

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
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

var listAutoReviewsPage = func(st *autoreview.Store, filter autoreview.ListFilter) ([]autoreview.ReviewRecord, int, error) {
	return st.ListPage(filter)
}

var summarizeAutoReviews = func(st *autoreview.Store, filter autoreview.ListFilter) (autoreview.ReviewSummary, error) {
	return st.Summarize(filter)
}

func parseAutoReviewBoolQuery(q url.Values, key string) (bool, bool) {
	if !q.Has(key) {
		return false, true
	}
	vals := q[key]
	if len(vals) != 1 {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(vals[0])) {
	case "false", "0":
		return false, true
	case "true", "1":
		return true, true
	default:
		return false, false
	}
}

func isInvalidAutoReviewFilterErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, autoreview.ErrInvalidFilter) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "invalid repo filter") || strings.Contains(lower, "invalid model filter")
}

func writeAutoReviewError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

type autoReviewConfigSummary struct {
	Timeout               string `json:"timeout"`
	PollInterval          string `json:"poll_interval"`
	MinSeverity           string `json:"min_severity"`
	MaxConcurrency        int    `json:"max_concurrency"`
	StaticAnalysisEnabled bool   `json:"static_analysis_enabled"`
	StaticAnalysisSandbox string `json:"static_analysis_sandbox"`
	OrgDiscovery          bool   `json:"org_discovery"`
	GitHubAuthMode        string `json:"github_auth_mode"`
	WebhookConfigured     bool   `json:"webhook_configured"`
	WebhookReady          bool   `json:"webhook_ready"`
	WebhookSecretEnv      string `json:"webhook_secret_env,omitempty"`
	MCPProfile            string `json:"mcp_profile"`
}

func buildAutoReviewConfigSummary(reg *config.RegistryConfig) autoReviewConfigSummary {
	var (
		cfg    *config.AutoReviewConfig
		ghAuth *config.GitHubAuthConfig
	)
	if reg != nil {
		cfg = reg.AutoReview
		ghAuth = reg.GitHubAuth
	}
	timeoutStr := config.DefaultAutoReviewTimeout.String()
	if cfg != nil {
		if raw := strings.TrimSpace(cfg.Timeout); raw != "" {
			if _, err := cfg.EffectiveTimeout(); err == nil {
				timeoutStr = raw
			}
		}
	}
	pollStr := config.DefaultAutoReviewPollInterval.String()
	if cfg != nil {
		if raw := strings.TrimSpace(cfg.PollInterval); raw != "" {
			if _, err := cfg.EffectivePollInterval(); err == nil {
				pollStr = raw
			}
		}
	}
	var (
		staticEnabled     bool
		sandbox           string
		webhookSecretEnv  string
		webhookConfigured bool
		webhookReady      bool
	)
	if cfg != nil {
		staticEnabled = cfg.StaticAnalysisEnabled
		sandbox = strings.ToLower(strings.TrimSpace(cfg.StaticAnalysisSandbox))
		webhookSecretEnv = strings.TrimSpace(cfg.WebhookSecretEnv)
		webhookConfigured = webhookSecretEnv != ""
		webhookReady = cfg.Enabled && webhookConfigured && strings.TrimSpace(os.Getenv(webhookSecretEnv)) != ""
	}
	return autoReviewConfigSummary{
		Timeout:               timeoutStr,
		PollInterval:          pollStr,
		MinSeverity:           cfg.EffectiveMinSeverity(),
		MaxConcurrency:        cfg.EffectiveMaxConcurrency(),
		StaticAnalysisEnabled: staticEnabled,
		StaticAnalysisSandbox: sandbox,
		OrgDiscovery:          cfg.EffectiveOrgDiscovery(),
		GitHubAuthMode:        ghAuth.EffectiveMode(),
		WebhookConfigured:     webhookConfigured,
		WebhookReady:          webhookReady,
		WebhookSecretEnv:      webhookSecretEnv,
		MCPProfile:            cfg.EffectiveMCPProfile(),
	}
}

func buildAutoReviewPreflightPayload(reg *config.RegistryConfig) ([]autoreview.RunnerReadiness, []string, autoReviewConfigSummary) {
	pf := autoreview.InspectAutoReviewPreflight(reg, autoreview.PreflightEnv{})
	runners := pf.Runners
	if runners == nil {
		runners = []autoreview.RunnerReadiness{}
	}
	warnings := make([]string, 0, len(pf.ConfigWarnings)+3)
	if pf.HTTPError != "" {
		warnings = append(warnings, pf.HTTPError)
	}
	if pf.HTTPWarning != "" {
		warnings = append(warnings, pf.HTTPWarning)
	}
	if pf.Enabled && !pf.ActiveRunner.Ready {
		if pf.ActiveRunner.Hint != "" {
			warnings = append(warnings, "Active runner "+pf.ActiveRunner.Runner+" is not ready: "+pf.ActiveRunner.Hint)
		} else {
			warnings = append(warnings, "Active runner "+pf.ActiveRunner.Runner+" is not ready")
		}
	}
	warnings = append(warnings, pf.ConfigWarnings...)
	return runners, warnings, buildAutoReviewConfigSummary(reg)
}

func isSecretCLIArgFlag(flag string) bool {
	f := strings.ToLower(strings.TrimSpace(flag))
	switch f {
	case "--api-key", "--apikey", "--token", "--access-token", "--auth-token", "--bearer-token",
		"--oauth-token", "--auth", "--authorization", "--header", "-h", "--http-header",
		"--secret", "--password", "--pass", "--private-key", "--client-secret", "--key":
		return true
	}
	return strings.Contains(f, "api-key") || strings.Contains(f, "api_key") ||
		strings.Contains(f, "token") || strings.Contains(f, "secret") ||
		strings.Contains(f, "password") || strings.Contains(f, "authorization")
}

func isSecretConfigKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	for _, needle := range []string{"token", "secret", "password", "authorization", "api_key", "apikey", "http_header", "bearer", "credential"} {
		if strings.Contains(k, needle) {
			return true
		}
	}
	return false
}

func redactSecretArgValue(val string) string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return val
	}
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"authorization:", "proxy-authorization:", "x-api-key:", "bearer ", "basic "} {
		if idx := strings.Index(lower, prefix); idx >= 0 {
			return val[:idx+len(prefix)] + "[redacted]"
		}
	}
	for _, tokPrefix := range []string{"sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_"} {
		if strings.Contains(trimmed, tokPrefix) {
			return "[redacted]"
		}
	}
	return val
}

func redactConfigKVArg(kv string) string {
	k, v, ok := strings.Cut(kv, "=")
	if !ok {
		return redactSecretArgValue(kv)
	}
	if isSecretConfigKey(k) {
		return k + "=[redacted]"
	}
	redactedV := redactSecretArgValue(v)
	if redactedV != v {
		return k + "=" + redactedV
	}
	return kv
}

// redactAutoReviewCLIArgs returns a non-nil copy of args with inline
// secret-bearing flag values, headers, and token strings replaced by
// "[redacted]" before exposing runner args in dashboard JSON responses.
func redactAutoReviewCLIArgs(args []string) []string {
	if len(args) == 0 {
		return []string{}
	}
	out := make([]string, len(args))
	redactNext := false
	redactNextConfig := false
	afterDashDash := false
	for i, raw := range args {
		if afterDashDash {
			out[i] = redactSecretArgValue(raw)
			continue
		}
		if redactNext {
			out[i] = "[redacted]"
			redactNext = false
			continue
		}
		if redactNextConfig {
			out[i] = redactConfigKVArg(raw)
			redactNextConfig = false
			continue
		}
		if raw == "--" {
			out[i] = raw
			afterDashDash = true
			continue
		}
		if raw == "-c" || raw == "--config" {
			out[i] = raw
			redactNextConfig = true
			continue
		}
		if strings.HasPrefix(raw, "--config=") {
			out[i] = "--config=" + redactConfigKVArg(strings.TrimPrefix(raw, "--config="))
			continue
		}
		if strings.HasPrefix(raw, "-c=") {
			out[i] = "-c=" + redactConfigKVArg(strings.TrimPrefix(raw, "-c="))
			continue
		}
		if k, _, hasEq := strings.Cut(raw, "="); hasEq && isSecretCLIArgFlag(k) {
			out[i] = k + "=[redacted]"
			continue
		}
		if raw == "-H" || isSecretCLIArgFlag(raw) {
			out[i] = raw
			redactNext = true
			continue
		}
		out[i] = redactSecretArgValue(raw)
	}
	return out
}

func (h *Handler) autoReviewSummary() map[string]any {
	if h == nil || h.md == nil {
		return map[string]any{
			"enabled":                      false,
			"paused":                       false,
			"quota_paused":                 false,
			"quota_cooldown_until":         "",
			"queue_paused":                 false,
			"high_priority_repos":          []string{},
			"low_priority_repos":           []string{},
			"low_priority_max_concurrency": (&config.AutoReviewConfig{}).EffectiveLowPriorityMaxConcurrency(),
			"queued_high":                  0,
			"queued_normal":                0,
			"queued_low":                   0,
			"queued_pinned":                0,
			"deferred_count":               0,
			"queued_total":                 0,
			"queue_cap":                    0,
			"low_pending_cap":              0,
			"parked_count":                 0,
			"indeterminate_count":          0,
			"running_low":                  0,
			"counts":                       autoreview.ReviewCounts{},
			"rollups":                      autoreview.ReviewSummary{ByRunnerModel: []autoreview.RunnerModelRollup{}},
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
	highPriorityRepos := cfg.HighPriorityRepos
	if highPriorityRepos == nil {
		highPriorityRepos = []string{}
	}
	lowPriorityRepos := cfg.LowPriorityRepos
	if lowPriorityRepos == nil {
		lowPriorityRepos = []string{}
	}
	lowMaxConc := cfg.EffectiveLowPriorityMaxConcurrency()
	if mgr != nil && quotaSnap.LowMaxConcurrency > 0 {
		lowMaxConc = quotaSnap.LowMaxConcurrency
	}
	queuedTotal := quotaSnap.QueuedHigh + quotaSnap.QueuedNormal + quotaSnap.QueuedLow
	out := map[string]any{
		"enabled":                      cfg.Enabled,
		"running_manager":              mgr != nil,
		"paused":                       quotaSnap.Paused,
		"quota_paused":                 quotaSnap.QuotaPaused,
		"quota_cooldown_until":         quotaSnap.QuotaCooldownUntil,
		"queue_paused":                 quotaSnap.Paused,
		"mode":                         cfg.EffectiveMode(),
		"allowlist":                    cfg.Allowlist,
		"denylist":                     cfg.Denylist,
		"high_priority_repos":          highPriorityRepos,
		"low_priority_repos":           lowPriorityRepos,
		"low_priority_max_concurrency": lowMaxConc,
		"queued_high":                  quotaSnap.QueuedHigh,
		"queued_normal":                quotaSnap.QueuedNormal,
		"queued_low":                   quotaSnap.QueuedLow,
		"queued_pinned":                quotaSnap.QueuedPinned,
		"deferred_count":               quotaSnap.DeferredCount,
		"queued_total":                 queuedTotal,
		"queue_cap":                    quotaSnap.QueueCap,
		"low_pending_cap":              quotaSnap.LowPendingCap,
		"parked_count":                 quotaSnap.ParkedCount,
		"indeterminate_count":          quotaSnap.IndeterminateCount,
		"running_low":                  quotaSnap.RunningLow,
		"runner":                       cfg.EffectiveRunner(),
		"runner_bin":                   cfg.RunnerBin,
		"runner_prefix_args":           redactAutoReviewCLIArgs(cfg.RunnerPrefixArgs),
		"runner_args":                  redactAutoReviewCLIArgs(cfg.RunnerArgs),
		"runner_provider":              cfg.RunnerProvider,
		"runner_model":                 cfg.RunnerModel,
		"runner_effort":                cfg.RunnerEffort,
		"webhook_secret_env":           cfg.WebhookSecretEnv,
		"max_followup_rounds":          cfg.MaxFollowupRounds,
		"skip_existing_before":         cfg.SkipExistingBefore,
		"counts":                       summary.Counts,
		"rollups":                      summary,
	}
	if quotaSnap.LastQuotaError != "" {
		out["last_quota_error"] = quotaSnap.LastQuotaError
	}
	return out
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseAutoReviewQueuePRQuery(raw string) (string, int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", 0, false
	}
	if idx := strings.LastIndexByte(raw, '#'); idx >= 0 {
		repoPart := strings.TrimSpace(raw[:idx])
		numPart := strings.TrimSpace(raw[idx+1:])
		if !isASCIIDigits(numPart) {
			return "", 0, false
		}
		prNum, err := strconv.Atoi(numPart)
		if err != nil || prNum <= 0 {
			return "", 0, false
		}
		if repoPart == "" {
			return "", prNum, true
		}
		normRepo := autoreview.NormalizeRepoPattern(repoPart)
		if normRepo == "" || !strings.Contains(normRepo, "/") {
			return "", 0, false
		}
		return normRepo, prNum, true
	}
	if !isASCIIDigits(raw) {
		return "", 0, false
	}
	prNum, err := strconv.Atoi(raw)
	if err != nil || prNum <= 0 {
		return "", 0, false
	}
	return "", prNum, true
}

func resolveAutoReviewQueueMatchFilter(repoFilter string, prFilter int, queryFilter string) (matchRepo string, matchPR int, include bool, empty bool) {
	normRepoFilter := autoreview.NormalizeRepoPattern(repoFilter)
	qRepo, qPR, qHasPR := parseAutoReviewQueuePRQuery(queryFilter)
	if prFilter <= 0 && !qHasPR {
		return "", 0, false, false
	}
	if prFilter > 0 {
		matchPR = prFilter
		matchRepo = normRepoFilter
		if qHasPR {
			if qPR != prFilter {
				return "", 0, true, true
			}
			if qRepo != "" {
				if matchRepo != "" && !strings.EqualFold(matchRepo, qRepo) {
					return "", 0, true, true
				}
				matchRepo = qRepo
			}
		}
		return matchRepo, matchPR, true, false
	}
	matchPR = qPR
	if normRepoFilter != "" && qRepo != "" && !strings.EqualFold(normRepoFilter, qRepo) {
		return "", 0, true, true
	}
	if qRepo != "" {
		matchRepo = qRepo
	} else {
		matchRepo = normRepoFilter
	}
	return matchRepo, matchPR, true, false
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

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	if len(q["model"]) > 1 {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid model filter: duplicate model parameter")
		return
	}
	repoFilter := strings.TrimSpace(q.Get("repo"))
	statusFilter := strings.TrimSpace(q.Get("status"))
	shaFilter := strings.TrimSpace(q.Get("sha"))
	runnerFilter := strings.TrimSpace(q.Get("runner"))
	modelFilter := strings.TrimSpace(q.Get("model"))
	queryFilter := strings.TrimSpace(q.Get("q"))

	rollupsOnly, ok := parseAutoReviewBoolQuery(q, "rollups_only")
	if !ok {
		writeAutoReviewError(w, http.StatusBadRequest, "rollups_only must be a boolean (true, false, 1, or 0)")
		return
	}
	emptyModel, ok := parseAutoReviewBoolQuery(q, "empty_model")
	if !ok {
		writeAutoReviewError(w, http.StatusBadRequest, "empty_model must be a boolean (true, false, 1, or 0)")
		return
	}
	if q.Has("model") && modelFilter == "" {
		if q.Has("empty_model") && !emptyModel {
			writeAutoReviewError(w, http.StatusBadRequest, "invalid model filter: blank model conflicts with empty_model=false")
			return
		}
		emptyModel = true
	}
	if modelFilter != "" && emptyModel {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid model filter: cannot combine model with empty_model")
		return
	}
	if repoFilter != "" && autoreview.NormalizeRepoPattern(repoFilter) == "" {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid repo filter")
		return
	}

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

	matchQueueRepo, matchQueuePR, includeQueueMatches, emptyQueueMatches := resolveAutoReviewQueueMatchFilter(repoFilter, prFilter, queryFilter)

	if h == nil || h.md == nil {
		nilLimit := 50
		if rollupsOnly {
			nilLimit = 0
		}
		resp := map[string]any{
			"enabled":                      false,
			"paused":                       false,
			"quota_paused":                 false,
			"quota_cooldown_until":         "",
			"queue_paused":                 false,
			"mode":                         config.DefaultAutoReviewMode,
			"allowlist":                    []string{},
			"denylist":                     []string{},
			"high_priority_repos":          []string{},
			"low_priority_repos":           []string{},
			"low_priority_max_concurrency": (&config.AutoReviewConfig{}).EffectiveLowPriorityMaxConcurrency(),
			"queued_high":                  0,
			"queued_normal":                0,
			"queued_low":                   0,
			"queued_pinned":                0,
			"deferred_count":               0,
			"queued_total":                 0,
			"queue_cap":                    0,
			"low_pending_cap":              0,
			"parked_count":                 0,
			"indeterminate_count":          0,
			"running_low":                  0,
			"runner":                       config.DefaultAutoReviewRunner,
			"runner_provider":              "",
			"runner_model":                 "",
			"runner_effort":                "",
			"max_followup_rounds":          0,
			"skip_existing_before":         "",
			"counts":                       autoreview.ReviewCounts{},
			"rollups":                      autoreview.ReviewSummary{ByRunnerModel: []autoreview.RunnerModelRollup{}},
			"rollups_available":            false,
			"items":                        []autoreview.ReviewRecord{},
			"total":                        0,
			"offset":                       0,
			"limit":                        nilLimit,
			"has_more":                     false,
		}
		if includeQueueMatches {
			resp["queue_matches"] = []autoreview.QueueEntrySnapshot{}
		}
		if !rollupsOnly {
			runners, warnings, cfgSummary := buildAutoReviewPreflightPayload(nil)
			resp["runner_readiness"] = runners
			resp["preflight_warnings"] = warnings
			resp["config_summary"] = cfgSummary
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	cfg := h.md.AutoReviewConfig()
	mgr := h.md.AutoReviewManager()
	var quotaSnap autoreview.ManagerStatusSnapshot
	if mgr != nil {
		quotaSnap = mgr.StatusSnapshot()
	}

	limit := 50
	offset := 0
	if rollupsOnly {
		limit = 0
		offset = 0
	} else {
		if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
			if v, err := strconv.Atoi(rawLim); err == nil && v > 0 {
				limit = v
			}
		}
		if limit > 200 {
			limit = 200
		}
		if rawOff := strings.TrimSpace(q.Get("offset")); rawOff != "" {
			if v, err := strconv.Atoi(rawOff); err == nil && v >= 0 {
				offset = v
			}
		}
	}

	items := []autoreview.ReviewRecord{}
	total := 0
	rollupsAvailable := false
	rollupsError := ""
	summary := autoreview.ReviewSummary{
		ByRunnerModel: []autoreview.RunnerModelRollup{},
	}
	if st := h.md.AutoReviewStore(); st != nil {
		if !rollupsOnly {
			listFilter := autoreview.ListFilter{
				Repo:       repoFilter,
				PRNumber:   prFilter,
				HeadSHA:    shaFilter,
				Status:     statusFilter,
				Runner:     runnerFilter,
				Model:      modelFilter,
				EmptyModel: emptyModel,
				Query:      queryFilter,
				SinceUnix:  sinceUnix,
				Offset:     offset,
				Limit:      limit,
			}
			list, tot, err := listAutoReviewsPage(st, listFilter)
			if err != nil {
				status := http.StatusInternalServerError
				if isInvalidAutoReviewFilterErr(err) {
					status = http.StatusBadRequest
				}
				writeAutoReviewError(w, status, err.Error())
				return
			}
			total = tot
			if list != nil {
				items = list
			}
		}
		summaryFilter := autoreview.ListFilter{
			Repo:       repoFilter,
			Runner:     runnerFilter,
			Model:      modelFilter,
			EmptyModel: emptyModel,
			Query:      queryFilter,
			SinceUnix:  sinceUnix,
		}
		if rollupsOnly {
			summaryFilter.PRNumber = prFilter
			summaryFilter.HeadSHA = shaFilter
			summaryFilter.Status = statusFilter
		}
		s, err := summarizeAutoReviews(st, summaryFilter)
		if err != nil {
			if isInvalidAutoReviewFilterErr(err) {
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
			if rollupsOnly {
				total = summary.Counts.Total
			}
		}
	}
	hasMore := !rollupsOnly && offset+len(items) < total
	allowlist := cfg.Allowlist
	if allowlist == nil {
		allowlist = []string{}
	}
	denylist := cfg.Denylist
	if denylist == nil {
		denylist = []string{}
	}
	highPriorityRepos := cfg.HighPriorityRepos
	if highPriorityRepos == nil {
		highPriorityRepos = []string{}
	}
	lowPriorityRepos := cfg.LowPriorityRepos
	if lowPriorityRepos == nil {
		lowPriorityRepos = []string{}
	}
	lowMaxConc := cfg.EffectiveLowPriorityMaxConcurrency()
	if mgr != nil && quotaSnap.LowMaxConcurrency > 0 {
		lowMaxConc = quotaSnap.LowMaxConcurrency
	}
	queuedTotal := quotaSnap.QueuedHigh + quotaSnap.QueuedNormal + quotaSnap.QueuedLow
	resp := map[string]any{
		"enabled":                      cfg.Enabled,
		"running_manager":              mgr != nil,
		"paused":                       quotaSnap.Paused,
		"quota_paused":                 quotaSnap.QuotaPaused,
		"quota_cooldown_until":         quotaSnap.QuotaCooldownUntil,
		"queue_paused":                 quotaSnap.Paused,
		"mode":                         cfg.EffectiveMode(),
		"allowlist":                    allowlist,
		"denylist":                     denylist,
		"high_priority_repos":          highPriorityRepos,
		"low_priority_repos":           lowPriorityRepos,
		"low_priority_max_concurrency": lowMaxConc,
		"queued_high":                  quotaSnap.QueuedHigh,
		"queued_normal":                quotaSnap.QueuedNormal,
		"queued_low":                   quotaSnap.QueuedLow,
		"queued_pinned":                quotaSnap.QueuedPinned,
		"deferred_count":               quotaSnap.DeferredCount,
		"queued_total":                 queuedTotal,
		"queue_cap":                    quotaSnap.QueueCap,
		"low_pending_cap":              quotaSnap.LowPendingCap,
		"parked_count":                 quotaSnap.ParkedCount,
		"indeterminate_count":          quotaSnap.IndeterminateCount,
		"running_low":                  quotaSnap.RunningLow,
		"runner":                       cfg.EffectiveRunner(),
		"runner_bin":                   cfg.RunnerBin,
		"runner_prefix_args":           redactAutoReviewCLIArgs(cfg.RunnerPrefixArgs),
		"runner_args":                  redactAutoReviewCLIArgs(cfg.RunnerArgs),
		"runner_provider":              cfg.RunnerProvider,
		"runner_model":                 cfg.RunnerModel,
		"runner_effort":                cfg.RunnerEffort,
		"webhook_secret_env":           cfg.WebhookSecretEnv,
		"max_followup_rounds":          cfg.MaxFollowupRounds,
		"skip_existing_before":         cfg.SkipExistingBefore,
		"counts":                       summary.Counts,
		"rollups":                      summary,
		"rollups_available":            rollupsAvailable,
		"items":                        items,
		"total":                        total,
		"offset":                       offset,
		"limit":                        limit,
		"has_more":                     hasMore,
	}
	if !rollupsOnly {
		reg := h.md.RegistryConfigSnapshot()
		if strings.TrimSpace(reg.HTTPAddr) == "" {
			if bound := strings.TrimSpace(h.md.BoundHTTPAddr()); bound != "" {
				reg.HTTPAddr = bound
			}
		}
		runners, warnings, cfgSummary := buildAutoReviewPreflightPayload(&reg)
		resp["runner_readiness"] = runners
		resp["preflight_warnings"] = warnings
		resp["config_summary"] = cfgSummary
	}
	if includeQueueMatches {
		matches := []autoreview.QueueEntrySnapshot{}
		if !emptyQueueMatches && mgr != nil {
			if found := mgr.QueueMatchesForPR(matchQueueRepo, matchQueuePR); found != nil {
				matches = found
			}
		}
		resp["queue_matches"] = matches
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
		if errors.Is(err, autoreview.ErrQueueSyncIndeterminate) {
			if status <= 0 {
				status = http.StatusServiceUnavailable
			}
			writeJSON(w, status, map[string]any{
				"error":         err.Error(),
				"indeterminate": true,
				"id":            rec.ID,
				"status":        rec.Status,
				"repo":          rec.Repo,
				"pr":            rec.PRNumber,
				"head_sha":      rec.HeadSHA,
				"mode":          rec.Mode,
			})
			return
		}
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
	resp := map[string]any{
		"id":       rec.ID,
		"status":   rec.Status,
		"repo":     rec.Repo,
		"pr":       rec.PRNumber,
		"head_sha": rec.HeadSHA,
		"mode":     rec.Mode,
	}
	if rec.Status == "queued" || rec.Status == "already_queued" {
		if mgr := h.md.AutoReviewManager(); mgr != nil {
			snap := mgr.QueueSnapshot()
			for _, entry := range snap.Queued {
				if entry.ID == rec.ID {
					resp["position"] = entry.Position
					resp["priority"] = entry.Priority
					resp["pinned_top"] = entry.PinnedTop
					resp["wait_reason"] = entry.WaitReason
					break
				}
			}
		}
	}
	writeJSON(w, status, resp)
}

type autoReviewQueueEntryResponse struct {
	autoreview.QueueEntrySnapshot
	QueueCounts autoreview.QueueCountsSnapshot `json:"queue_counts"`
}

func (h *Handler) requireAutoReviewQueueAdminPost(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Method != http.MethodPost {
		writeAutoReviewError(w, http.StatusMethodNotAllowed, "method not allowed")
		return nil, false
	}
	if h == nil || h.md == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, "auto-review manager is unavailable")
		return nil, false
	}
	if !h.md.RegistryConfigSnapshot().AllowRepoAdmin {
		writeAutoReviewError(w, http.StatusForbidden, "auto-review queue controls require allow_repo_admin = true in repos.toml")
		return nil, false
	}
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if mediaType, _, err := mime.ParseMediaType(ct); err != nil || mediaType != "application/json" {
		writeAutoReviewError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return nil, false
	}
	if r.Body == nil {
		return nil, true
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAutoReviewRunBodyBytes+1))
	if err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "read request body: "+err.Error())
		return nil, false
	}
	if len(body) > maxAutoReviewRunBodyBytes {
		writeAutoReviewError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return nil, false
	}
	return body, true
}

func writeAutoReviewQueueMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, autoreview.ErrQueueItemNotFound):
		writeAutoReviewError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, autoreview.ErrQueueItemRunning):
		writeAutoReviewError(w, http.StatusConflict, err.Error())
	case errors.Is(err, autoreview.ErrQueueFull):
		writeAutoReviewError(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, autoreview.ErrQueueSyncIndeterminate):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":         err.Error(),
			"indeterminate": true,
		})
	case errors.Is(err, autoreview.ErrStoreClosed):
		writeAutoReviewError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeAutoReviewError(w, http.StatusInternalServerError, err.Error())
	}
}

func decodeAutoReviewQueueID(body []byte) (string, error) {
	var (
		id      string
		scratch []byte
	)
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "id":
			id, dErr = jsoncodec.String(val, dt, &scratch)
		default:
			return errors.New("unknown field " + string(key))
		}
		return dErr
	}); err != nil {
		return "", err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("id is required")
	}
	return id, nil
}

func decodeAutoReviewQueueEmptyObject(body []byte) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		return errors.New("expected JSON object")
	}
	return jsoncodec.DecodeObjectStrict(trimmed, func(key, _ []byte, _ jsonparser.ValueType) error {
		return errors.New("unknown field " + string(key))
	})
}

type autoReviewQueueResponse struct {
	autoreview.QueueSnapshotResult
	CompletedPerHour  int     `json:"completed_per_hour"`
	WorkerUtilization float64 `json:"worker_utilization"`
}

func (h *Handler) computeAutoReviewCompletedPerHour(now time.Time) int {
	if h == nil || h.md == nil {
		return 0
	}
	st := h.md.AutoReviewStore()
	if st == nil {
		return 0
	}
	count, err := st.CountCompletedSince(now.Add(-time.Hour))
	if err != nil {
		return 0
	}
	return count
}

func (h *Handler) handleAutoReviewsQueue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAutoReviewError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var md *daemon.MultiDaemon
	if h != nil {
		md = h.md
	}
	snap := md.AutoReviewQueueSnapshot()
	completedPerHour := h.computeAutoReviewCompletedPerHour(time.Now().UTC())
	if snap.Running == nil {
		snap.Running = []autoreview.RunningEntrySnapshot{}
	}
	if snap.Queued == nil {
		snap.Queued = []autoreview.QueueEntrySnapshot{}
	}
	var util float64
	if snap.MaxConcurrency > 0 {
		util = float64(snap.RunningCount) / float64(snap.MaxConcurrency)
	}
	writeJSON(w, http.StatusOK, autoReviewQueueResponse{
		QueueSnapshotResult: snap,
		CompletedPerHour:    completedPerHour,
		WorkerUtilization:   util,
	})
}

func isAutoReviewHeadUpToDateStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case autoreview.StatusCompleted, autoreview.StatusShadow, autoreview.StatusDryRun, autoreview.StatusSkippedAlreadyPosted:
		return true
	default:
		return false
	}
}

func (h *Handler) handleAutoReviewsCheckHead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAutoReviewError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	if len(q["repo"]) > 1 || len(q["pr"]) > 1 {
		writeAutoReviewError(w, http.StatusBadRequest, "duplicate repo or pr parameter")
		return
	}
	rawRepo := strings.TrimSpace(q.Get("repo"))
	normRepo := autoreview.NormalizeRepoPattern(rawRepo)
	if !daemon.IsValidGitHubRepoSlug(normRepo) {
		writeAutoReviewError(w, http.StatusBadRequest, "repo must be a valid two-segment owner/repo slug")
		return
	}
	prNum, err := strconv.Atoi(strings.TrimSpace(q.Get("pr")))
	if err != nil || prNum <= 0 {
		writeAutoReviewError(w, http.StatusBadRequest, "pr must be a positive integer")
		return
	}
	if h == nil || h.md == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, daemon.ErrAutoReviewUnavailable.Error())
		return
	}
	mgr := h.md.AutoReviewManager()
	if mgr == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, daemon.ErrAutoReviewUnavailable.Error())
		return
	}
	head, status, err := h.md.CheckAutoReviewPRHead(r.Context(), normRepo, prNum)
	if err != nil {
		switch {
		case errors.Is(err, daemon.ErrAutoReviewUnavailable):
			writeAutoReviewError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, daemon.ErrAutoReviewPRNotFound) || status == http.StatusNotFound:
			writeAutoReviewError(w, http.StatusNotFound, err.Error())
		case status == http.StatusBadRequest:
			writeAutoReviewError(w, http.StatusBadRequest, err.Error())
		case status == http.StatusForbidden:
			writeAutoReviewError(w, http.StatusForbidden, err.Error())
		case status == http.StatusBadGateway:
			writeAutoReviewError(w, http.StatusBadGateway, err.Error())
		case status <= 0 || status >= 500 || status == http.StatusServiceUnavailable:
			writeAutoReviewError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeAutoReviewError(w, status, err.Error())
		}
		return
	}

	var (
		latestReviewedSHA  string
		latestReviewStatus string
		headStatus         string
		upToDate           bool
		queuedPosition     int
		running            bool
		deferredRetry      bool
		waitReason         string
		deferredUntil      int64
	)
	if st := h.md.AutoReviewStore(); st != nil {
		if recs, _, lErr := listAutoReviewsPage(st, autoreview.ListFilter{
			Repo:     normRepo,
			PRNumber: prNum,
		}); lErr == nil && len(recs) > 0 {
			for _, rec := range recs {
				if latestReviewedSHA == "" && isAutoReviewHeadUpToDateStatus(rec.Status) {
					latestReviewedSHA = rec.HeadSHA
					latestReviewStatus = rec.Status
				}
				if strings.EqualFold(rec.HeadSHA, head.HeadSHA) {
					if headStatus == "" {
						headStatus = rec.Status
					}
					if isAutoReviewHeadUpToDateStatus(rec.Status) {
						upToDate = true
					}
				}
				if latestReviewedSHA != "" && upToDate && headStatus != "" {
					break
				}
			}
		}
	}
	snap := mgr.QueueSnapshot()
	for _, entry := range snap.Running {
		if strings.EqualFold(entry.Repo, normRepo) && entry.PRNumber == prNum && strings.EqualFold(entry.HeadSHA, head.HeadSHA) {
			running = true
			break
		}
	}
	for _, entry := range snap.Queued {
		if !strings.EqualFold(entry.Repo, normRepo) || entry.PRNumber != prNum || !strings.EqualFold(entry.HeadSHA, head.HeadSHA) {
			continue
		}
		reason := strings.ToLower(strings.TrimSpace(entry.WaitReason))
		if reason == "retry_backoff" || reason == "retry_timer_capacity" || entry.DeferredUntil > 0 {
			deferredRetry = true
			waitReason = entry.WaitReason
			deferredUntil = entry.DeferredUntil
			continue
		}
		if entry.Position <= 0 {
			continue
		}
		deferredRetry = false
		deferredUntil = 0
		queuedPosition = entry.Position
		waitReason = entry.WaitReason
		break
	}

	resp := map[string]any{
		"repo":                 head.Repo,
		"pr":                   head.PR,
		"pr_state":             head.PRState,
		"head_sha":             head.HeadSHA,
		"latest_reviewed_sha":  latestReviewedSHA,
		"latest_review_status": latestReviewStatus,
		"queued_position":      queuedPosition,
		"running":              running,
		"up_to_date":           upToDate,
	}
	if headStatus != "" {
		resp["head_status"] = headStatus
	}
	if deferredRetry {
		resp["deferred_retry"] = true
	}
	if waitReason != "" {
		resp["wait_reason"] = waitReason
	}
	if deferredUntil > 0 {
		resp["deferred_until"] = deferredUntil
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleAutoReviewsQueueMoveTop(w http.ResponseWriter, r *http.Request) {
	body, ok := h.requireAutoReviewQueueAdminPost(w, r)
	if !ok {
		return
	}
	id, err := decodeAutoReviewQueueID(body)
	if err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}
	mgr := h.md.AutoReviewManager()
	if mgr == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, "auto-review manager is unavailable")
		return
	}
	entry, err := mgr.MoveToTop(id)
	if err != nil {
		writeAutoReviewQueueMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, autoReviewQueueEntryResponse{
		QueueEntrySnapshot: entry,
		QueueCounts:        mgr.QueueSnapshot().Counts,
	})
}

func (h *Handler) handleAutoReviewsQueuePriority(w http.ResponseWriter, r *http.Request) {
	body, ok := h.requireAutoReviewQueueAdminPost(w, r)
	if !ok {
		return
	}
	var (
		id       string
		priority string
		scratch  []byte
	)
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var dErr error
		switch string(key) {
		case "id":
			id, dErr = jsoncodec.String(val, dt, &scratch)
		case "priority":
			priority, dErr = jsoncodec.String(val, dt, &scratch)
		default:
			return errors.New("unknown field " + string(key))
		}
		return dErr
	}); err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		writeAutoReviewError(w, http.StatusBadRequest, "id is required")
		return
	}
	var prio autoreview.ReviewPriority
	switch strings.ToLower(strings.TrimSpace(priority)) {
	case string(autoreview.ReviewPriorityHigh):
		prio = autoreview.ReviewPriorityHigh
	case string(autoreview.ReviewPriorityNormal):
		prio = autoreview.ReviewPriorityNormal
	case string(autoreview.ReviewPriorityLow):
		prio = autoreview.ReviewPriorityLow
	default:
		writeAutoReviewError(w, http.StatusBadRequest, "invalid priority (want high, normal, or low)")
		return
	}
	mgr := h.md.AutoReviewManager()
	if mgr == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, "auto-review manager is unavailable")
		return
	}
	entry, err := mgr.SetQueuePriority(id, prio)
	if err != nil {
		writeAutoReviewQueueMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, autoReviewQueueEntryResponse{
		QueueEntrySnapshot: entry,
		QueueCounts:        mgr.QueueSnapshot().Counts,
	})
}

func (h *Handler) handleAutoReviewsQueueCancel(w http.ResponseWriter, r *http.Request) {
	body, ok := h.requireAutoReviewQueueAdminPost(w, r)
	if !ok {
		return
	}
	id, err := decodeAutoReviewQueueID(body)
	if err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}
	mgr := h.md.AutoReviewManager()
	if mgr == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, "auto-review manager is unavailable")
		return
	}
	if err := mgr.CancelQueued(id); err != nil {
		writeAutoReviewQueueMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

func (h *Handler) handleAutoReviewsQueuePause(w http.ResponseWriter, r *http.Request) {
	h.handleAutoReviewsQueueSetPaused(w, r, true)
}

func (h *Handler) handleAutoReviewsQueueResume(w http.ResponseWriter, r *http.Request) {
	h.handleAutoReviewsQueueSetPaused(w, r, false)
}

func (h *Handler) handleAutoReviewsQueueSetPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	body, ok := h.requireAutoReviewQueueAdminPost(w, r)
	if !ok {
		return
	}
	if err := decodeAutoReviewQueueEmptyObject(body); err != nil {
		writeAutoReviewError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}
	mgr := h.md.AutoReviewManager()
	if mgr == nil {
		writeAutoReviewError(w, http.StatusServiceUnavailable, "auto-review manager is unavailable")
		return
	}
	if err := mgr.SetQueuePaused(paused); err != nil {
		writeAutoReviewQueueMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"paused": paused,
	})
}
