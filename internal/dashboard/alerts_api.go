package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/alerts"
	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const (
	alertErrorPeriod = 24 * time.Hour
	alertRatePeriod  = time.Hour
	alertRateSteps   = 50  // fewer steps say little about a rate
	alertRateEnds    = 0.8 // of the limit, so that a rate close to it does not ring again and again
	alertRunPeriod   = 24 * time.Hour
	maxAlertIssues   = 1000
)

// StartAlerts checks the rules of the [alerts] section until ctx ends. The returned
// function waits for that. Without a section it does nothing.
func (h *Handler) StartAlerts(ctx context.Context, logf func(string, ...any)) (wait func()) {
	reg := h.md.RegistryConfigSnapshot()
	if reg.Alerts == nil {
		return func() {}
	}
	path := ""
	if dir := h.md.ControlDir(); dir != "" {
		path = filepath.Join(dir, "alerts", "state.json")
	}
	h.alerts = newAlertManager(h, *reg.Alerts, path, logf)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.alerts.Run(ctx)
	}()
	return func() { <-done }
}

func newAlertManager(h *Handler, cfg config.AlertsConfig, path string, logf func(string, ...any)) *alerts.Manager {
	return alerts.New(alerts.Target{
		URL:             strings.TrimSpace(os.Getenv(cfg.WebhookURLEnv)),
		Format:          cfg.Format,
		DashboardURL:    cfg.DashboardURL,
		AllowPrivate:    cfg.AllowPrivateTargets,
		IncludeMessages: cfg.IncludeMessages,
	}, path, func(ctx context.Context, now time.Time) []alerts.Check { return h.checkAlerts(ctx, cfg, now) }, logf)
}

// checkAlerts runs the rules that are turned on. It sees the data of all callers.
func (h *Handler) checkAlerts(ctx context.Context, cfg config.AlertsConfig, now time.Time) []alerts.Check {
	var out []alerts.Check
	ts := h.traceStoreRef()
	if cfg.NewErrorsOn() && ts != nil {
		out = append(out, checkNewErrors(ctx, ts))
	}
	if cfg.ErrorRatePercent > 0 && ts != nil {
		out = append(out, checkErrorRate(ctx, ts, cfg.ErrorRatePercent, now))
	}
	if cfg.DailyCostUSD > 0 && ts != nil {
		out = append(out, checkDailyCost(ctx, ts, cfg.DailyCostUSD, now))
	}
	if cfg.QuietRuns {
		out = append(out, h.checkQuietRuns(ctx, now))
	}
	return out
}

func checkNewErrors(ctx context.Context, ts *traces.TraceStore) alerts.Check {
	c := alerts.Check{Rule: alerts.RuleNewError, Once: true, SkipFirst: true}
	for _, state := range []string{traces.IssueNew, traces.IssueReturned} {
		for offset := 0; offset < maxAlertIssues; offset += traces.MaxIssueLimit {
			list, err := ts.ListIssues(ctx, traces.IssueQuery{RollupQuery: traces.RollupQuery{Window: alertErrorPeriod}, State: state, Limit: traces.MaxIssueLimit, Offset: offset})
			if err != nil || !list.Complete || !list.FirstSeenComplete {
				return c
			}
			for _, issue := range list.Issues {
				f := alerts.Finding{
					Key:     issue.Fingerprint,
					Title:   "New error: " + issue.ErrorType,
					Detail:  countOf(issue.Count, "time") + " in 24 hours",
					Path:    "?" + url.Values{"view": {"issues"}, "issue": {issue.Fingerprint}}.Encode(),
					Message: issue.SampleMessage,
				}
				if state == traces.IssueReturned {
					f.Key += " " + issue.ResolvedAt
					f.Title = "Error is back: " + issue.ErrorType
				}
				c.Findings = append(c.Findings, f)
			}
			if offset+len(list.Issues) >= list.Total {
				break
			}
		}
	}
	c.Complete = true
	return c
}

func checkErrorRate(ctx context.Context, ts *traces.TraceStore, limit float64, now time.Time) alerts.Check {
	c := alerts.Check{Rule: alerts.RuleErrorRate}
	sum, err := ts.ComputeRollups(ctx, traces.RollupQuery{SinceNs: now.Add(-alertRatePeriod).UnixNano(), UntilNs: now.UnixNano()})
	if err != nil || !sum.Complete {
		return c
	}
	c.Complete = true
	if sum.TotalSpans < alertRateSteps {
		return c
	}
	const key = "all"
	switch rate := 100 * float64(sum.ErrorSpans) / float64(sum.TotalSpans); {
	case rate >= limit:
		c.Findings = []alerts.Finding{{
			Key:    key,
			Title:  fmt.Sprintf("Error rate is above %g%%", limit),
			Detail: fmt.Sprintf("%.1f%% of %d steps failed in the last hour", rate, sum.TotalSpans),
			Path:   "?view=issues&window=24h",
		}}
	case rate >= limit*alertRateEnds:
		c.Holds = []string{key}
	}
	return c
}

func checkDailyCost(ctx context.Context, ts *traces.TraceStore, limit float64, now time.Time) alerts.Check {
	c := alerts.Check{Rule: alerts.RuleDailyCost, Once: true}
	day := now.UTC().Truncate(24 * time.Hour)
	sum, err := ts.ComputeRollups(ctx, traces.RollupQuery{SinceNs: day.UnixNano(), UntilNs: now.UnixNano()})
	if err != nil {
		return c
	}
	if sum.CostUSD < limit {
		c.Complete = sum.Complete // the rest of the day may cost more
		return c
	}
	c.Complete = true
	about := ""
	if sum.CostEstimated {
		about = "about "
	}
	c.Findings = []alerts.Finding{{
		Key:    day.Format(time.DateOnly),
		Title:  fmt.Sprintf("Cost today is above $%.2f", limit),
		Detail: fmt.Sprintf("%s$%.2f since 00:00 UTC", about, sum.CostUSD),
		Path:   "?view=home&window=24h",
	}}
	return c
}

func (h *Handler) checkQuietRuns(ctx context.Context, now time.Time) alerts.Check {
	c := alerts.Check{Rule: alerts.RuleQuietRun}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "/api/runs", nil)
	if err != nil {
		return c
	}
	since := now.Add(-alertRunPeriod)
	src := h.readRunSources(r, nil, since, now)
	if !src.showQuiet(now) {
		return c
	}
	c.Complete = true
	partial := slices.ContainsFunc(src.states[:], func(s runSource) bool { return s.State == "partial" })
	for _, row := range joinRuns(src.agents, src.spans, src.calls, joinOptions{
		Now: now, Since: since, Until: now, Canonical: h.runRepoNamer(nil), CallsRead: src.states[2].State != "missing", CheckQuiet: true,
	}) {
		if !row.Quiet {
			if partial && row.Status == "working" && row.LastActivityAt == 0 {
				c.Holds = append(c.Holds, row.Key) // its last event is older than what was read
			}
			continue
		}
		name := row.SessionID
		if len(row.Agents) > 0 {
			name = row.Agents[0].AgentID
		}
		f := alerts.Finding{Key: row.Key, Title: "Quiet agent: " + name, Path: "?view=runs&status=working"}
		if row.LastActivityAt > 0 {
			f.Detail = "no model or tool event since " + time.Unix(row.LastActivityAt, 0).UTC().Format("15:04 UTC")
		}
		c.Findings = append(c.Findings, f)
	}
	return c
}

func countOf(n int64, what string) string {
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("%d %s", n, what)
}

type alertRule struct {
	Rule  string  `json:"rule"`
	On    bool    `json:"on"`
	Limit float64 `json:"limit,omitempty"`
}

// handleAlerts serves GET /api/alerts, POST /api/alerts/test and /api/alerts/mute.
func (h *Handler) handleAlerts(w http.ResponseWriter, r *http.Request, action string) {
	fail := func(status int, msg string) { writeJSON(w, status, map[string]string{"error": msg}) }
	if h.traceScopeForRequest(r) != nil {
		fail(http.StatusForbidden, "alerts cover all data of this server, and your access does not")
		return
	}
	var reg config.RegistryConfig
	if h.md != nil {
		reg = h.md.RegistryConfigSnapshot()
	}
	if action == "" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body := struct {
			Configured bool        `json:"configured"` // there is an [alerts] section
			CanChange  bool        `json:"can_change"`
			Rules      []alertRule `json:"rules"`
			alerts.Status
		}{Configured: h.alerts != nil, CanChange: reg.AllowRepoAdmin, Rules: []alertRule{}}
		if h.alerts != nil {
			body.Status = h.alerts.Status()
			if env := reg.Alerts.WebhookURLEnv; body.Problem != "" && env == "" {
				body.Problem = "webhook_url_env is not set"
			} else if body.Problem != "" && strings.TrimSpace(os.Getenv(env)) == "" {
				body.Problem = "the environment variable " + env + " is empty"
			}
			body.Rules = []alertRule{
				{Rule: alerts.RuleNewError, On: reg.Alerts.NewErrorsOn()},
				{Rule: alerts.RuleErrorRate, On: reg.Alerts.ErrorRatePercent > 0, Limit: reg.Alerts.ErrorRatePercent},
				{Rule: alerts.RuleDailyCost, On: reg.Alerts.DailyCostUSD > 0, Limit: reg.Alerts.DailyCostUSD},
				{Rule: alerts.RuleQuietRun, On: reg.Alerts.QuietRuns},
			}
		} else {
			body.Status = alerts.Status{Incomplete: []string{}, Active: []alerts.Alert{}, Deliveries: []alerts.Delivery{}}
		}
		writeJSON(w, http.StatusOK, body)
		return
	}

	if action != "test" && action != "mute" {
		fail(http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !reg.AllowRepoAdmin {
		fail(http.StatusForbidden, "this needs allow_repo_admin = true in repos.toml")
		return
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))), "application/json") {
		fail(http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	if h.alerts == nil {
		fail(http.StatusConflict, alerts.ErrNotConfigured.Error())
		return
	}
	if action == "test" {
		d, err := h.alerts.Test(r.Context())
		switch {
		case errors.Is(err, alerts.ErrTooSoon):
			fail(http.StatusTooManyRequests, err.Error())
		case err != nil:
			fail(http.StatusConflict, err.Error())
		default:
			writeJSON(w, http.StatusOK, map[string]any{"delivery": d})
		}
		return
	}
	hours := -1
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	raw, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err == nil {
		err = jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) (err error) {
			if string(key) == "hours" {
				hours, err = jsoncodec.Int(val, dt)
			}
			return err
		})
	}
	if maxHours := int(alerts.MaxMute.Hours()); err != nil || hours < 0 || hours > maxHours {
		fail(http.StatusBadRequest, fmt.Sprintf("hours must be a number from 0 to %d", maxHours))
		return
	}
	if err := h.alerts.Mute(time.Duration(hours) * time.Hour); err != nil {
		fail(http.StatusInternalServerError, "the change could not be saved")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"muted_until": h.alerts.Status().MutedUntil})
}
