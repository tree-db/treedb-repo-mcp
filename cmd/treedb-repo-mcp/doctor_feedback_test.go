package main

import (
	"net/url"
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
		"secret-repo",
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

	// Title redaction + strict encoded URL cap including percent-encoding & Unicode.
	longURL := buildGitHubIssueURL("Error for alice@example.com "+strings.Repeat("T", 500), strings.Repeat("%🔥", 5000))
	if !strings.HasPrefix(longURL, "https://github.com/tree-db/treedb-repo-mcp/issues/new?") {
		t.Fatalf("unexpected issue URL prefix: %s", longURL[:80])
	}
	if len(longURL) > 7000 {
		t.Fatalf("expected encoded URL capped <= 7000 bytes, got %d", len(longURL))
	}
	parsed, err := url.Parse(longURL)
	if err != nil {
		t.Fatalf("parse issue URL: %v", err)
	}
	if strings.Contains(parsed.Query().Get("title"), "alice@example.com") {
		t.Fatalf("issue URL title leaked email: %s", parsed.Query().Get("title"))
	}
}

func TestSetupUninstall_PreservesCustomConfigAndSkills(t *testing.T) {
	home := t.TempDir()

	// Seed Claude config with treedb + another MCP server.
	claudeJSON := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(claudeJSON, []byte(`{"mcpServers":{"treedb":{"command":"treedb-repo-mcp"},"other":{"command":"foo"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed Cursor config with a CUSTOM server named treedb (must be preserved!).
	cursorJSON := filepath.Join(home, ".cursor", "mcp.json")
	_ = os.MkdirAll(filepath.Dir(cursorJSON), 0o755)
	if err := os.WriteFile(cursorJSON, []byte(`{"mcpServers":{"treedb":{"command":"my-custom-server"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed Codex config.toml with [mcp_servers.treedb] + unrelated section.
	codexTOML := filepath.Join(home, ".codex", "config.toml")
	_ = os.MkdirAll(filepath.Dir(codexTOML), 0o755)
	if err := os.WriteFile(codexTOML, []byte("[mcp_servers.treedb]\ncommand = \"treedb-repo-mcp\"\n\n[mcp_servers.other]\ncommand = \"bar\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seed CLAUDE.md with user note + managed directive block.
	claudeMD := filepath.Join(home, ".claude", "CLAUDE.md")
	_ = os.MkdirAll(filepath.Dir(claudeMD), 0o755)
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

	if err := runSetupUninstall(home, []string{"claude", "cursor", "codex"}, false); err != nil {
		t.Fatalf("runSetupUninstall: %v", err)
	}

	gotJSON, _ := os.ReadFile(claudeJSON)
	if strings.Contains(string(gotJSON), `"treedb"`) || !strings.Contains(string(gotJSON), `"other"`) {
		t.Fatalf("unexpected claude.json after uninstall:\n%s", string(gotJSON))
	}
	gotCursor, _ := os.ReadFile(cursorJSON)
	if !strings.Contains(string(gotCursor), `"my-custom-server"`) {
		t.Fatalf("custom cursor server named treedb was removed:\n%s", string(gotCursor))
	}
	gotCodex, _ := os.ReadFile(codexTOML)
	if strings.Contains(string(gotCodex), "[mcp_servers.treedb]") || !strings.Contains(string(gotCodex), "[mcp_servers.other]") {
		t.Fatalf("unexpected codex config.toml after uninstall:\n%s", string(gotCodex))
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

func TestRemoveCodexTOML_OwnershipAndInlineComments(t *testing.T) {
	dir := t.TempDir()
	// 1. Managed [mcp_servers.treedb] followed by section with inline comment must keep the next section.
	p1 := filepath.Join(dir, "config1.toml")
	src1 := "[mcp_servers.treedb]\ncommand = \"treedb-repo-mcp\"\n\n[mcp_servers.other] # user comment\ncommand = \"keep\"\n"
	if err := os.WriteFile(p1, []byte(src1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeCodexTOMLMCPSection(p1, "treedb", false); err != nil {
		t.Fatal(err)
	}
	got1, _ := os.ReadFile(p1)
	if strings.Contains(string(got1), "[mcp_servers.treedb]") || !strings.Contains(string(got1), "[mcp_servers.other] # user comment") {
		t.Fatalf("inline-commented next section lost:\n%s", string(got1))
	}

	// 2. Custom [mcp_servers.treedb] must be preserved untouched.
	p2 := filepath.Join(dir, "config2.toml")
	src2 := "[mcp_servers.treedb]\ncommand = \"my-custom-binary\"\n"
	if err := os.WriteFile(p2, []byte(src2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeCodexTOMLMCPSection(p2, "treedb", false); err != nil {
		t.Fatal(err)
	}
	got2, _ := os.ReadFile(p2)
	if !strings.Contains(string(got2), "my-custom-binary") {
		t.Fatalf("custom codex treedb section was deleted:\n%s", string(got2))
	}
}

func TestDoctor_ReportsMissingGitHubAppPrivateKeyEnv(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "repos.toml")
	if err := config.SaveRegistry(cfgPath, config.RegistryConfig{
		GitHubAuth: &config.GitHubAuthConfig{
			Mode:           config.GitHubAuthModeGitHubApp,
			AppID:          123,
			InstallationID: 456,
			PrivateKeyEnv:  "MISSING_TREEDB_APP_KEY_ENV",
		},
		Repos: []config.RepoEntry{{Name: "a/b", Path: home}},
	}); err != nil {
		t.Fatal(err)
	}
	rep := buildDoctorReport(home, cfgPath)
	if !rep.HasFailures {
		t.Fatalf("expected failure for missing private_key_env, got %+v", rep)
	}
}

func TestRemoveCodexTOML_ArrayOfTablesAndWritePrivate(t *testing.T) {
	dir := t.TempDir()
	// Array-of-tables [[skills.config]] immediately after [mcp_servers.treedb] must be preserved!
	p := filepath.Join(dir, "config.toml")
	src := "[mcp_servers.treedb]\ncommand = \"treedb-repo-mcp\"\n\n[[skills.config]]\nname = \"keep-me\"\n"
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeCodexTOMLMCPSection(p, "treedb", false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if strings.Contains(string(got), "[mcp_servers.treedb]") || !strings.Contains(string(got), "[[skills.config]]") || !strings.Contains(string(got), "keep-me") {
		t.Fatalf("array-of-tables lost:\n%s", string(got))
	}

	// writePrivateFileAtomic must overwrite an existing 0644 file with 0600 atomically.
	out := filepath.Join(dir, "report.md")
	if err := os.WriteFile(out, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(out, []byte("secret-redacted")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("got mode %o, want 0600", info.Mode().Perm())
	}

	// Configured repo name redaction in free text.
	bundle := buildBugReportBundleWithRepos(dir, filepath.Join(dir, "missing.toml"), "failed on acme/top-secret", []string{"acme/top-secret"})
	if strings.Contains(bundle, "acme/top-secret") {
		t.Fatalf("repo name leaked into bundle:\n%s", bundle)
	}
}

func TestDoctorMissingRegistryAndUninstallPrecision(t *testing.T) {
	home := t.TempDir()
	// 1. Missing registry must be WARN (not FAIL) even though LoadRegistry wraps os.ErrNotExist.
	rep := buildDoctorReport(home, filepath.Join(home, "does-not-exist.toml"))
	if rep.HasFailures {
		t.Fatalf("missing registry should not fail doctor: %+v", rep)
	}

	// 2. Large integer in unrelated JSON setting must survive uninstall verbatim (no float64 rounding).
	claudeJSON := filepath.Join(home, ".claude.json")
	orig := `{"bigId":9007199254740993,"mcpServers":{"treedb":{"command":"treedb-repo-mcp"},"keep":{"command":"x"}}}`
	if err := os.WriteFile(claudeJSON, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeJSONMCPServerEntry(claudeJSON, "treedb", false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(claudeJSON)
	if !strings.Contains(string(got), "9007199254740993") {
		t.Fatalf("unrelated 64-bit integer corrupted during uninstall:\n%s", string(got))
	}

	// 3. Managed Codex command with inline comment must still be recognized and removed.
	codexTOML := filepath.Join(home, "config.toml")
	src := "[mcp_servers.treedb]\ncommand = \"treedb-repo-mcp\" # local server\n\n[mcp_servers.keep]\ncommand = \"keep\"\n"
	if err := os.WriteFile(codexTOML, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeCodexTOMLMCPSection(codexTOML, "treedb", false); err != nil {
		t.Fatal(err)
	}
	gotCodex, _ := os.ReadFile(codexTOML)
	if strings.Contains(string(gotCodex), "[mcp_servers.treedb]") || !strings.Contains(string(gotCodex), "[mcp_servers.keep]") {
		t.Fatalf("commented managed codex command not removed cleanly:\n%s", string(gotCodex))
	}
}

func TestRemoveJSONMCPServerEntry_PreservesOrderedToolExposure(t *testing.T) {
	dir := t.TempDir()
	piJSON := filepath.Join(dir, "mcp.json")
	orig := `{"mcpServers":{"treedb":{"command":"treedb-repo-mcp"},"other":{"toolExposure":{"delete_*":"hidden","*":"direct"},"big":9007199254740993}}}`
	if err := os.WriteFile(piJSON, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeJSONMCPServerEntry(piJSON, "treedb", false); err != nil {
		t.Fatal(err)
	}
	gotBytes, err := os.ReadFile(piJSON)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	delIdx := strings.Index(got, `"delete_*"`)
	starIdx := strings.Index(got, `"*"`)
	if delIdx < 0 || starIdx < 0 || delIdx > starIdx {
		t.Fatalf("toolExposure key order changed during uninstall:\n%s", got)
	}
	if !strings.Contains(got, "9007199254740993") {
		t.Fatalf("large integer corrupted:\n%s", got)
	}
}
