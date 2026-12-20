package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/skills"
)

func TestRedactDiagnosticText_StripsAllSensitiveData(t *testing.T) {
	raw := strings.Join([]string{
		"token=ghp_1234567890abcdefghij",
		"pat=github_pat_11ABCDEFGH_secretvalue",
		"openai=sk-abcdef1234567890xyz",
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig",
		"user=alice@example.com",
		"path1=/Users/alice/dev/secret-repo/file.go",
		"path2=/home/bob/private/key.pem",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQE...\n-----END RSA PRIVATE KEY-----",
	}, "\n")

	got := redactDiagnosticText(raw)
	for _, leaked := range []string{
		"ghp_1234567890abcdefghij",
		"github_pat_11ABCDEFGH_secretvalue",
		"sk-abcdef1234567890xyz",
		"eyJhbGciOiJIUzI1NiJ9",
		"alice@example.com",
		"/Users/alice",
		"/home/bob",
		"MIIEowIBAAKCAQE",
	} {
		if strings.Contains(got, leaked) {
			t.Fatalf("redacted text leaked %q:\n%s", leaked, got)
		}
	}
}

func TestBuildDoctorAndBugReport_AndURLCap(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "repos.toml")
	if err := config.SaveRegistry(cfgPath, config.RegistryConfig{
		Repos: []config.RepoEntry{
			{Name: "private-org/secret-repo", Path: filepath.Join(home, "secret-repo")},
		},
	}); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}

	rep := buildDoctorReport(home, cfgPath)
	if rep.HasFailures {
		t.Fatalf("expected no failures for minimal valid registry, got %+v", rep)
	}

	bundle := buildBugReportBundle(home, cfgPath, "hit error in /home/mikers/secret with ghp_1234567890abcdefghij")
	for _, forbidden := range []string{"private-org/secret-repo", "ghp_1234567890abcdefghij", "/home/mikers"} {
		if strings.Contains(bundle, forbidden) {
			t.Fatalf("bug report bundle leaked %q:\n%s", forbidden, bundle)
		}
	}

	longURL := buildGitHubIssueURL("Test", strings.Repeat("x", 20000))
	if !strings.HasPrefix(longURL, "https://github.com/tree-db/treedb-repo-mcp/issues/new?") {
		t.Fatalf("unexpected issue URL prefix: %s", longURL[:80])
	}
	if len(longURL) > 7000 {
		t.Fatalf("expected URL capped <= 7000 bytes, got %d", len(longURL))
	}
}

func TestSetupUninstall_PreservesCustomConfigAndSkills(t *testing.T) {
	home := t.TempDir()

	// Seed Claude config with treedb + another MCP server.
	claudeJSON := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(claudeJSON, []byte(`{"mcpServers":{"treedb":{"command":"treedb-repo-mcp"},"other":{"command":"foo"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed CLAUDE.md with user note + managed directive block.
	claudeMD := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(claudeMD), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeMD, []byte("# My Custom Rules\n\n"+buildIDEDirectiveProfile("claude", "", "solo")), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed one managed skill and one custom skill sharing the same folder name.
	managedSkill := filepath.Join(home, ".claude", "skills", "treedb-repo-mcp-search", "SKILL.md")
	customSkill := filepath.Join(home, ".claude", "skills", "treedb-agent-memory", "SKILL.md")
	_ = os.MkdirAll(filepath.Dir(managedSkill), 0o755)
	_ = os.MkdirAll(filepath.Dir(customSkill), 0o755)
	_ = os.WriteFile(managedSkill, []byte(skills.SearchSkillMD), 0o644)
	_ = os.WriteFile(customSkill, []byte("# My custom memory skill without marker\n"), 0o644)

	if err := runSetupUninstall(home, []string{"claude"}, false); err != nil {
		t.Fatalf("runSetupUninstall: %v", err)
	}

	gotJSON, _ := os.ReadFile(claudeJSON)
	if strings.Contains(string(gotJSON), `"treedb"`) || !strings.Contains(string(gotJSON), `"other"`) {
		t.Fatalf("unexpected claude.json after uninstall:\n%s", string(gotJSON))
	}
	gotMD, _ := os.ReadFile(claudeMD)
	if !strings.Contains(string(gotMD), "# My Custom Rules") || strings.Contains(string(gotMD), setupDirectiveStart) {
		t.Fatalf("unexpected CLAUDE.md after uninstall:\n%s", string(gotMD))
	}
	if _, err := os.Stat(managedSkill); !os.IsNotExist(err) {
		t.Fatalf("expected managed skill removed")
	}
	if _, err := os.Stat(customSkill); err != nil {
		t.Fatalf("expected custom skill preserved: %v", err)
	}
}
