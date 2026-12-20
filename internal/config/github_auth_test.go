package config

import (
	"os"
	"strings"
	"testing"
)

func TestRegistryGitHubAuthTOMLRoundTrip(t *testing.T) {
	input := `
[github_auth]
mode = "github_app"
app_id = 123456
installation_id = 78901234
private_key_file = "/etc/treedb/app.pem"

[[repos]]
name = "org/repo"
path = "/tmp/repo"
`
	reg, err := ParseRegistryTOML(input)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.GitHubAuth == nil || reg.GitHubAuth.EffectiveMode() != GitHubAuthModeGitHubApp {
		t.Fatalf("unexpected GitHubAuth: %+v", reg.GitHubAuth)
	}
	if reg.GitHubAuth.AppID != 123456 || reg.GitHubAuth.InstallationID != 78901234 || reg.GitHubAuth.PrivateKeyFile != "/etc/treedb/app.pem" {
		t.Fatalf("unexpected fields: %+v", reg.GitHubAuth)
	}
	out := FormatRegistryTOML(reg)
	if !strings.Contains(out, "[github_auth]") || !strings.Contains(out, "app_id = 123456") {
		t.Fatalf("serialized TOML missing [github_auth]:\n%s", out)
	}
}

func TestExampleGitHubAppTOML_ParsesAndValidates(t *testing.T) {
	b, err := os.ReadFile("../../examples/pr-review-demo/repos.github-app.example.toml")
	if err != nil {
		t.Fatalf("read example TOML: %v", err)
	}
	reg, err := ParseRegistryTOML(string(b))
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.GitHubAuth == nil || reg.GitHubAuth.EffectiveMode() != GitHubAuthModeGitHubApp {
		t.Fatalf("unexpected GitHubAuth: %+v", reg.GitHubAuth)
	}
	if reg.AutoReview == nil || reg.AutoReview.WebhookSecretEnv != "TREEDB_GITHUB_WEBHOOK_SECRET" {
		t.Fatalf("unexpected AutoReview: %+v", reg.AutoReview)
	}
	if err := reg.AutoReview.Validate(); err != nil {
		t.Fatalf("AutoReview.Validate: %v", err)
	}
	if !reg.AllowRepoAdmin {
		t.Fatalf("expected allow_repo_admin = true for org_discovery auto-mount")
	}
	if reg.AutoReview.Runner == "" {
		t.Fatalf("expected explicit auto_review.runner in starter template")
	}
	if _, _, _, err := ResolveRepoConfigs(reg, "/tmp/repos.toml"); err != nil {
		t.Fatalf("ResolveRepoConfigs: %v", err)
	}
}
