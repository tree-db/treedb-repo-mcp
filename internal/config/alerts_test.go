package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAlertsConfig_SurvivesSaving(t *testing.T) {
	no := false
	want := &AlertsConfig{WebhookURLEnv: "ALERT_URL", Format: "json", DashboardURL: "https://example.com/dashboard", AllowPrivateTargets: true,
		IncludeMessages: true, NewErrors: &no, ErrorRatePercent: 12.5, DailyCostUSD: 1000000, QuietRuns: true}
	for _, name := range []string{"repos.toml", "repos.json"} {
		path := filepath.Join(t.TempDir(), name)
		if err := SaveRegistry(path, RegistryConfig{Alerts: want, Repos: []RepoEntry{{Name: "a/b", Path: "/tmp/b"}}}); err != nil {
			t.Fatal(err)
		}
		reg, err := LoadRegistry(path)
		if err != nil || !reflect.DeepEqual(reg.Alerts, want) || len(reg.Repos) != 1 {
			t.Fatalf("%s: %+v, %v", name, reg.Alerts, err)
		}
	}
}

func TestAlertsConfig_Rejects(t *testing.T) {
	for _, bad := range []string{
		`webhook_url_env = "https://example.com/top-secret"`, `format = "xml"`, `dashboard_url = "example.com"`, `dashboard_url = "https://example.com/?a=1"`,
		"error_rate_percent = 101", "error_rate_percent = nan", "daily_cost_usd = -1", "daily_cost_usd = inf", "unknown = 1", `quiet_runs = "yes"`,
	} {
		path := filepath.Join(t.TempDir(), "repos.toml")
		if err := os.WriteFile(path, []byte("[alerts]\n"+bad+"\n\n[[repos]]\nname = \"a/b\"\npath = \"/tmp/b\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		reg, err := LoadRegistry(path)
		if err == nil {
			_, _, _, err = ResolveRepoConfigs(reg, path)
		}
		if err == nil || !strings.Contains(err.Error(), "alerts") || strings.Contains(err.Error(), "top-secret") {
			t.Errorf("%s: err = %v", bad, err)
		}
	}
	if !(&AlertsConfig{}).NewErrorsOn() || (*AlertsConfig)(nil).NewErrorsOn() {
		t.Error("new errors are on by default, but only with a section")
	}
}
