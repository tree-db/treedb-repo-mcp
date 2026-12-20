package config

import (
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
