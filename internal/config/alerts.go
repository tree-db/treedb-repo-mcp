package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// AlertsConfig is the [alerts] section of repos.toml. The webhook address is a
// secret, so the file only names the environment variable that holds it.
type AlertsConfig struct {
	WebhookURLEnv       string  `json:"webhook_url_env,omitempty"`
	Format              string  `json:"format,omitempty"`        // "slack" (default) or "json"
	DashboardURL        string  `json:"dashboard_url,omitempty"` // for links in messages
	AllowPrivateTargets bool    `json:"allow_private_targets,omitempty"`
	IncludeMessages     bool    `json:"include_messages,omitempty"` // send the text of errors
	NewErrors           *bool   `json:"new_errors,omitempty"`       // default true
	ErrorRatePercent    float64 `json:"error_rate_percent,omitempty"`
	DailyCostUSD        float64 `json:"daily_cost_usd,omitempty"`
	QuietRuns           bool    `json:"quiet_runs,omitempty"`
}

// NewErrorsOn reports whether new and returned errors send an alert.
func (a *AlertsConfig) NewErrorsOn() bool { return a != nil && (a.NewErrors == nil || *a.NewErrors) }

// Validate checks the values. A nil section is valid.
func (a *AlertsConfig) Validate() error {
	if a == nil {
		return nil
	}
	if strings.Contains(a.WebhookURLEnv, "/") {
		// Do not repeat the value: it is probably the address itself.
		return errors.New("webhook_url_env must be the name of an environment variable, not the address")
	}
	if a.Format != "" && a.Format != "slack" && a.Format != "json" {
		return fmt.Errorf("format must be slack or json, got %q", a.Format)
	}
	if a.DashboardURL != "" {
		if u, err := url.Parse(a.DashboardURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("dashboard_url must be an http or https address without a query, got %q", a.DashboardURL)
		}
	}
	if !(a.ErrorRatePercent >= 0 && a.ErrorRatePercent <= 100) {
		return errors.New("error_rate_percent must be between 0 and 100")
	}
	if !(a.DailyCostUSD >= 0) || math.IsInf(a.DailyCostUSD, 0) {
		return errors.New("daily_cost_usd must be 0 or more")
	}
	return nil
}

func decodeAlertsConfigJSON(data []byte) (*AlertsConfig, error) {
	var a AlertsConfig
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) (err error) {
		switch string(key) {
		case "webhook_url_env":
			a.WebhookURLEnv, err = jsoncodec.String(val, dt, &scratch)
		case "format":
			a.Format, err = jsoncodec.String(val, dt, &scratch)
		case "dashboard_url":
			a.DashboardURL, err = jsoncodec.String(val, dt, &scratch)
		case "allow_private_targets":
			a.AllowPrivateTargets, err = jsoncodec.Bool(val, dt)
		case "include_messages":
			a.IncludeMessages, err = jsoncodec.Bool(val, dt)
		case "new_errors":
			a.NewErrors, err = jsoncodec.BoolPtr(val, dt)
		case "error_rate_percent":
			a.ErrorRatePercent, err = jsoncodec.Float64(val, dt)
		case "daily_cost_usd":
			a.DailyCostUSD, err = jsoncodec.Float64(val, dt)
		case "quiet_runs":
			a.QuietRuns, err = jsoncodec.Bool(val, dt)
		}
		if err != nil {
			err = fmt.Errorf("alerts.%s: %w", key, err)
		}
		return err
	})
	return &a, err
}

func setAlertsTOMLKey(a *AlertsConfig, key, raw string) (err error) {
	switch key {
	case "webhook_url_env":
		a.WebhookURLEnv, err = parseTOMLString(raw)
	case "format":
		a.Format, err = parseTOMLString(raw)
	case "dashboard_url":
		a.DashboardURL, err = parseTOMLString(raw)
	case "allow_private_targets":
		a.AllowPrivateTargets, err = parseTOMLBool(raw)
	case "include_messages":
		a.IncludeMessages, err = parseTOMLBool(raw)
	case "new_errors":
		var on bool
		on, err = parseTOMLBool(raw)
		a.NewErrors = &on
	case "error_rate_percent":
		a.ErrorRatePercent, err = parseTOMLFloat(raw)
	case "daily_cost_usd":
		a.DailyCostUSD, err = parseTOMLFloat(raw)
	case "quiet_runs":
		a.QuietRuns, err = parseTOMLBool(raw)
	default:
		return fmt.Errorf("unknown [alerts] key %q", key)
	}
	if err != nil {
		return fmt.Errorf("alerts.%s: %w", key, err)
	}
	return nil
}

func parseTOMLFloat(raw string) (float64, error) {
	return strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(raw), "_", ""), 64)
}

func writeAlertsTOML(b *strings.Builder, a AlertsConfig) {
	for _, kv := range []struct{ key, val string }{
		{"webhook_url_env", a.WebhookURLEnv}, {"format", a.Format}, {"dashboard_url", a.DashboardURL},
	} {
		if kv.val != "" {
			fmt.Fprintf(b, "%s = %s\n", kv.key, strconv.Quote(kv.val))
		}
	}
	if a.NewErrors != nil {
		fmt.Fprintf(b, "new_errors = %t\n", *a.NewErrors)
	}
	for _, kv := range []struct {
		key string
		val float64
	}{{"error_rate_percent", a.ErrorRatePercent}, {"daily_cost_usd", a.DailyCostUSD}} {
		if kv.val != 0 {
			fmt.Fprintf(b, "%s = %s\n", kv.key, strconv.FormatFloat(kv.val, 'f', -1, 64))
		}
	}
	for _, kv := range []struct {
		key string
		on  bool
	}{{"quiet_runs", a.QuietRuns}, {"include_messages", a.IncludeMessages}, {"allow_private_targets", a.AllowPrivateTargets}} {
		if kv.on {
			fmt.Fprintf(b, "%s = true\n", kv.key)
		}
	}
}
