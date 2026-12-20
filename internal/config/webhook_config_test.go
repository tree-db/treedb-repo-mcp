package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAutoReviewWebhookSecretEnv_TOMLAndJSONRoundTrip(t *testing.T) {
	input := `
[auto_review]
enabled = true
mode = "shadow"
allowlist = ["tree-db/*"]
webhook_secret_env = "TREEDB_GITHUB_WEBHOOK_SECRET"
`
	reg, err := ParseRegistryTOML(input)
	if err != nil {
		t.Fatalf("ParseRegistryTOML: %v", err)
	}
	if reg.AutoReview == nil {
		t.Fatalf("expected AutoReview config")
	}
	if reg.AutoReview.WebhookSecretEnv != "TREEDB_GITHUB_WEBHOOK_SECRET" {
		t.Fatalf("got WebhookSecretEnv=%q, want TREEDB_GITHUB_WEBHOOK_SECRET", reg.AutoReview.WebhookSecretEnv)
	}

	out := FormatRegistryTOML(reg)
	if !strings.Contains(out, `webhook_secret_env = "TREEDB_GITHUB_WEBHOOK_SECRET"`) {
		t.Fatalf("serialized TOML missing webhook_secret_env:\n%s", out)
	}

	reg2, err := ParseRegistryTOML(out)
	if err != nil {
		t.Fatalf("re-parse TOML: %v", err)
	}
	if reg2.AutoReview == nil || reg2.AutoReview.WebhookSecretEnv != "TREEDB_GITHUB_WEBHOOK_SECRET" {
		t.Fatalf("round-trip TOML mismatch: %+v", reg2.AutoReview)
	}

	raw, err := json.Marshal(reg.AutoReview)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded AutoReviewConfig
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.WebhookSecretEnv != "TREEDB_GITHUB_WEBHOOK_SECRET" {
		t.Fatalf("JSON round-trip mismatch: %q", decoded.WebhookSecretEnv)
	}
}
