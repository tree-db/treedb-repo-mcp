package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRunSetupAllClientsIdempotentAndPreservesExisting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")

	// Pre-populate existing configs & memories to ensure setup preserves them.
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"), []byte(`{"mcpServers":{"other":{"url":"http://example.com"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", "GEMINI.md"), []byte("# Existing Notes\nkeep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("[mcp_servers.other]\nurl = \"http://example.com\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"theme":"dark","mcpServers":{"other":{"command":"foo"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".pi", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".pi", "agent", "mcp.json"), []byte(`{"settings":{"keep":true},"mcpServers":{"other":{"url":"http://example.com"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".pi", "agent", "AGENTS.md"), []byte("# Existing Pi Notes\nkeep pi notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run writes nothing new.
	if err := runSetup([]string{"--client", "cursor", "--dry-run"}); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor", "mcp.json")); !os.IsNotExist(err) {
		t.Fatalf("expected --dry-run not to create cursor mcp.json")
	}

	// 2. Run setup --client all (stdio mode) twice to verify idempotency.
	for i := 0; i < 2; i++ {
		if err := runSetup([]string{"--client", "all"}); err != nil {
			t.Fatalf("runSetup(pass %d): %v", i, err)
		}
	}

	// Verify Antigravity preserved "other" + added "treedb" + appended directive once.
	rawAgy, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var agyCfg map[string]any
	if err := json.Unmarshal(rawAgy, &agyCfg); err != nil {
		t.Fatal(err)
	}
	servers := agyCfg["mcpServers"].(map[string]any)
	if servers["other"] == nil || servers["treedb"] == nil {
		t.Fatalf("expected both other and treedb in agy mcp_config.json: %s", string(rawAgy))
	}
	gemMD, _ := os.ReadFile(filepath.Join(home, ".gemini", "GEMINI.md"))
	if !strings.Contains(string(gemMD), "keep me") || strings.Count(string(gemMD), setupDirectiveHeader) != 1 {
		t.Fatalf("unexpected GEMINI.md: %s", string(gemMD))
	}

	// Verify Codex TOML preserved [mcp_servers.other] + has exactly one [mcp_servers.treedb].
	codexTOML, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(string(codexTOML), "[mcp_servers.other]") || strings.Count(string(codexTOML), "[mcp_servers.treedb]") != 1 {
		t.Fatalf("unexpected codex config.toml: %s", string(codexTOML))
	}

	// Verify Claude preserved top-level "theme" and "other".
	rawClaude, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	var claudeCfg map[string]any
	if err := json.Unmarshal(rawClaude, &claudeCfg); err != nil {
		t.Fatal(err)
	}
	if claudeCfg["theme"] != "dark" {
		t.Fatalf("expected claude.json theme=dark preserved")
	}

	// 3. Re-run with --url to verify HTTP mode replaces stdio cleanly.
	if err := runSetup([]string{"--client", "codex,claude", "--url", "http://127.0.0.1:7337/mcp"}); err != nil {
		t.Fatalf("runSetup HTTP: %v", err)
	}
	codexTOML2, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(string(codexTOML2), `url = "http://127.0.0.1:7337/mcp"`) || strings.Count(string(codexTOML2), "[mcp_servers.treedb]") != 1 {
		t.Fatalf("unexpected codex HTTP config.toml: %s", string(codexTOML2))
	}

	// Verify Pi preserved top-level "settings", "other", and existing AGENTS.md + wrote codemode/toolExposure.
	rawPi, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var piCfg map[string]any
	if err := json.Unmarshal(rawPi, &piCfg); err != nil {
		t.Fatal(err)
	}
	if piSettings, ok := piCfg["settings"].(map[string]any); !ok || piSettings["keep"] != true {
		t.Fatalf("expected pi mcp.json top-level settings preserved: %s", string(rawPi))
	}
	piServers := piCfg["mcpServers"].(map[string]any)
	if piServers["other"] == nil || piServers["treedb"] == nil {
		t.Fatalf("expected both other and treedb in pi mcp.json: %s", string(rawPi))
	}
	piTreeDB := piServers["treedb"].(map[string]any)
	if piTreeDB["exposure"] != "codemode" {
		t.Fatalf("expected pi exposure=codemode, got %v", piTreeDB["exposure"])
	}
	piAgentsMD, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(piAgentsMD), "keep pi notes") ||
		strings.Count(string(piAgentsMD), setupDirectiveHeader) != 1 ||
		!strings.Contains(string(piAgentsMD), "pi-<repo-or-feature>") ||
		!strings.Contains(string(piAgentsMD), "JSON.parse(r.content[0].text)") {
		t.Fatalf("unexpected Pi AGENTS.md: %s", string(piAgentsMD))
	}

	// 4. Verify bundled skills installed for claude, codex, antigravity, pi, and Cursor rule created.
	for _, skillDir := range []string{
		filepath.Join(home, ".gemini", "skills"),
		filepath.Join(home, ".codex", "skills"),
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".pi", "agent", "skills"),
	} {
		for _, sname := range []string{"treedb-repo-mcp-search", "treedb-agent-memory", "treedb-doc-corpus", "treedb-dependency-search", "treedb-code-review"} {
			raw, err := os.ReadFile(filepath.Join(skillDir, sname, "SKILL.md"))
			if err != nil {
				t.Fatalf("expected bundled skill %s in %s: %v", sname, skillDir, err)
			}
			if !strings.Contains(string(raw), "treedb-managed-skill:") {
				t.Fatalf("expected managed marker in %s/%s", skillDir, sname)
			}
			if sname == "treedb-doc-corpus" && !strings.Contains(string(raw), "<!-- treedb-managed-skill: treedb-doc-corpus v1 -->") {
				t.Fatalf("expected treedb-doc-corpus v1 managed marker in %s/%s", skillDir, sname)
			}
		}
	}
	cursorRule, err := os.ReadFile(filepath.Join(home, ".cursor", "rules", "treedb.mdc"))
	if err != nil {
		t.Fatalf("expected Cursor rule treedb.mdc: %v", err)
	}
	if !strings.Contains(string(cursorRule), "alwaysApply: true") || !strings.Contains(string(cursorRule), "code_graph") {
		t.Fatalf("unexpected Cursor rule: %s", string(cursorRule))
	}
}

func TestRunSetupPreservesCustomSkillAndUpgradesLegacyDirective(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	customSkillPath := filepath.Join(home, ".codex", "skills", "treedb-repo-mcp-search", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(customSkillPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(customSkillPath, []byte("# Custom User Skill\nkeep custom LAN settings\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	legacyAgents := filepath.Join(home, ".codex", "AGENTS.md")
	if err := os.WriteFile(legacyAgents, []byte("# Intro\n\n## TreeDB MCP Search & Memory Directive\n\n- old line without code_graph\n\n## Other Section\nkeep other\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runSetup([]string{"--client", "codex"}); err != nil {
		t.Fatalf("runSetup: %v", err)
	}
	gotSkill, _ := os.ReadFile(customSkillPath)
	if !strings.Contains(string(gotSkill), "keep custom LAN settings") {
		t.Fatalf("expected custom skill preserved without --force-skills, got: %s", string(gotSkill))
	}
	gotAgents, _ := os.ReadFile(legacyAgents)
	if !strings.Contains(string(gotAgents), "code_graph") || !strings.Contains(string(gotAgents), "keep other") || strings.Contains(string(gotAgents), "old line without code_graph") {
		t.Fatalf("expected legacy directive upgraded cleanly, got: %s", string(gotAgents))
	}

	if err := runSetup([]string{"--client", "codex", "--force-skills"}); err != nil {
		t.Fatalf("runSetup --force-skills: %v", err)
	}
	gotSkill2, _ := os.ReadFile(customSkillPath)
	if !strings.Contains(string(gotSkill2), "treedb-managed-skill:") {
		t.Fatalf("expected --force-skills to overwrite custom skill")
	}

	// Verify treedb-doc-corpus managed skill upgrades in place without clobbering custom files.
	docSkillPath := filepath.Join(home, ".codex", "skills", "treedb-doc-corpus", "SKILL.md")
	if err := os.WriteFile(docSkillPath, []byte("<!-- treedb-managed-skill: treedb-doc-corpus v0 -->\nold managed body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{"--client", "codex"}); err != nil {
		t.Fatalf("runSetup upgrade managed doc-corpus skill: %v", err)
	}
	upgradedDocSkill, err := os.ReadFile(docSkillPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(upgradedDocSkill), "<!-- treedb-managed-skill: treedb-doc-corpus v1 -->") || !strings.Contains(string(upgradedDocSkill), "doc_graph") {
		t.Fatalf("expected managed treedb-doc-corpus skill to upgrade cleanly, got: %s", string(upgradedDocSkill))
	}

	// Custom treedb-doc-corpus without ManagedSkillMarker must be preserved unless --force-skills.
	if err := os.WriteFile(docSkillPath, []byte("# Custom Doc Corpus Skill\nkeep user customization\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{"--client", "codex"}); err != nil {
		t.Fatalf("runSetup preserve custom doc-corpus skill: %v", err)
	}
	preservedDocSkill, err := os.ReadFile(docSkillPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(preservedDocSkill), "keep user customization") {
		t.Fatalf("expected custom treedb-doc-corpus skill preserved, got: %s", string(preservedDocSkill))
	}
}

func TestRunSetupEmitTemplatesIdempotentAndDryRun(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	outDir := filepath.Join(t.TempDir(), "project-templates")

	// 1. Dry-run writes nothing to outDir or HOME.
	if err := runSetup([]string{"--emit-templates", outDir, "--dry-run"}); err != nil {
		t.Fatalf("runSetup --emit-templates --dry-run: %v", err)
	}
	for _, p := range []string{
		filepath.Join(outDir, ".cursor", "rules", "treedb.mdc"),
		filepath.Join(outDir, "CLAUDE.md"),
		filepath.Join(outDir, "AGENTS.md"),
		filepath.Join(home, ".gemini", "config", "mcp_config.json"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected --dry-run not to create %s", p)
		}
	}

	// Pre-populate CLAUDE.md and AGENTS.md with existing project notes to verify preservation.
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "CLAUDE.md"), []byte("# Project Claude Notes\nkeep claude project rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "AGENTS.md"), []byte("# Project Agents Notes\nkeep codex project rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Emit templates twice to verify idempotency and that HOME is untouched without --client.
	for pass := 0; pass < 2; pass++ {
		if err := runSetup([]string{"--emit-templates", outDir}); err != nil {
			t.Fatalf("runSetup --emit-templates (pass %d): %v", pass, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini", "config", "mcp_config.json")); !os.IsNotExist(err) {
		t.Fatalf("expected --emit-templates alone not to modify HOME client configs")
	}

	requiredSnippets := []string{
		setupDirectiveStart,
		setupDirectiveEnd,
		"memory_pack",
		"agent_activity(limit=20)",
		"agent_message",
		"search_code",
		"find_symbol",
		"register_turn",
		"memory_handoff",
		"Goal: ... | Repos: ... | Owned Paths: ... | Non-Overlap: ...",
	}

	cursorRaw, err := os.ReadFile(filepath.Join(outDir, ".cursor", "rules", "treedb.mdc"))
	if err != nil {
		t.Fatalf("read emitted Cursor rule: %v", err)
	}
	cursorStr := string(cursorRaw)
	if !strings.Contains(cursorStr, "alwaysApply: true") || !strings.Contains(cursorStr, "cursor-vlog-gc") {
		t.Fatalf("unexpected Cursor template: %s", cursorStr)
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(cursorStr, want) {
			t.Fatalf("Cursor template missing %q", want)
		}
	}

	claudeRaw, err := os.ReadFile(filepath.Join(outDir, "CLAUDE.md"))
	if err != nil {
		t.Fatalf("read emitted CLAUDE.md: %v", err)
	}
	claudeStr := string(claudeRaw)
	if !strings.Contains(claudeStr, "keep claude project rule") || strings.Count(claudeStr, setupDirectiveHeader) != 1 || !strings.Contains(claudeStr, "claude-dashboard-ui") {
		t.Fatalf("unexpected CLAUDE.md template: %s", claudeStr)
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(claudeStr, want) {
			t.Fatalf("CLAUDE.md template missing %q", want)
		}
	}

	agentsRaw, err := os.ReadFile(filepath.Join(outDir, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read emitted AGENTS.md: %v", err)
	}
	agentsStr := string(agentsRaw)
	if !strings.Contains(agentsStr, "keep codex project rule") || strings.Count(agentsStr, setupDirectiveHeader) != 1 || !strings.Contains(agentsStr, "codex-es-compat") {
		t.Fatalf("unexpected AGENTS.md template: %s", agentsStr)
	}
	for _, want := range requiredSnippets {
		if !strings.Contains(agentsStr, want) {
			t.Fatalf("AGENTS.md template missing %q", want)
		}
	}

	// 3. Re-run with --url and explicit --client codex: updates template URL in place AND configures Codex in HOME.
	if err := runSetup([]string{"--emit-templates", outDir, "--url", "http://127.0.0.1:7337/mcp", "--client", "codex"}); err != nil {
		t.Fatalf("runSetup --emit-templates with --url and --client: %v", err)
	}
	claudeUpdated, _ := os.ReadFile(filepath.Join(outDir, "CLAUDE.md"))
	if !strings.Contains(string(claudeUpdated), "http://127.0.0.1:7337/mcp") || strings.Count(string(claudeUpdated), setupDirectiveHeader) != 1 {
		t.Fatalf("expected CLAUDE.md updated cleanly with URL, got: %s", string(claudeUpdated))
	}
	codexCfg, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil || !strings.Contains(string(codexCfg), "http://127.0.0.1:7337/mcp") {
		t.Fatalf("expected explicit --client codex to also configure HOME codex config: err=%v content=%s", err, string(codexCfg))
	}
}

func TestSetupCmd_OTLPTemplatesIdempotentAndMalformedGuard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}

	claudeSettingsPath := filepath.Join(claudeDir, "settings.json")
	codexConfigPath := filepath.Join(codexDir, "config.toml")

	// Seed existing valid configs with unrelated keys to verify non-destructive merge.
	initClaude := "{\n  \"theme\": \"dark\",\n  \"env\": {\n    \"CUSTOM_FLAG\": \"keep\"\n  }\n}\n"
	initCodex := "model = \"gpt-5-codex\"\n\n[mcp_servers.other]\nurl = \"http://example.com\"\n"
	if err := os.WriteFile(claudeSettingsPath, []byte(initClaude), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexConfigPath, []byte(initCodex), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run writes nothing to either file.
	if err := runSetup([]string{
		"--client", "claude,codex",
		"--url", "http://192.168.0.185:7337/mcp",
		"--emit-otlp",
		"--no-directive",
		"--no-skills",
		"--dry-run",
	}); err != nil {
		t.Fatalf("runSetup --emit-otlp --dry-run: %v", err)
	}
	gotClaudeDry, _ := os.ReadFile(claudeSettingsPath)
	if string(gotClaudeDry) != initClaude {
		t.Fatalf("--dry-run modified Claude settings.json: %s", string(gotClaudeDry))
	}
	gotCodexDry, _ := os.ReadFile(codexConfigPath)
	if string(gotCodexDry) != initCodex {
		t.Fatalf("--dry-run modified Codex config.toml: %s", string(gotCodexDry))
	}

	// 2. Real run twice -> verify idempotency and exact OTLP keys for both Claude & Codex.
	for pass := 1; pass <= 2; pass++ {
		if err := runSetup([]string{
			"--client", "claude,codex",
			"--url", "http://192.168.0.185:7337/mcp",
			"--emit-otlp",
			"--no-directive",
			"--no-skills",
		}); err != nil {
			t.Fatalf("runSetup --emit-otlp pass %d: %v", pass, err)
		}
	}

	rawClaude, err := os.ReadFile(claudeSettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var claudeObj map[string]any
	if err := json.Unmarshal(rawClaude, &claudeObj); err != nil {
		t.Fatalf("parse merged Claude settings.json: %v", err)
	}
	if claudeObj["theme"] != "dark" {
		t.Fatalf("expected Claude theme=dark preserved, got %v", claudeObj["theme"])
	}
	envMap, ok := claudeObj["env"].(map[string]any)
	if !ok {
		t.Fatalf("expected Claude env object, got %T", claudeObj["env"])
	}
	if envMap["CUSTOM_FLAG"] != "keep" {
		t.Fatalf("expected CUSTOM_FLAG=keep preserved, got %v", envMap["CUSTOM_FLAG"])
	}
	if envMap["OTEL_EXPORTER_OTLP_ENDPOINT"] != "http://192.168.0.185:7337" {
		t.Fatalf("OTEL_EXPORTER_OTLP_ENDPOINT = %v, want http://192.168.0.185:7337", envMap["OTEL_EXPORTER_OTLP_ENDPOINT"])
	}
	if envMap["OTEL_EXPORTER_OTLP_PROTOCOL"] != "http/protobuf" {
		t.Fatalf("OTEL_EXPORTER_OTLP_PROTOCOL = %v, want http/protobuf", envMap["OTEL_EXPORTER_OTLP_PROTOCOL"])
	}
	if envMap["OTEL_LOGS_EXPORTER"] != "otlp" {
		t.Fatalf("OTEL_LOGS_EXPORTER = %v, want otlp", envMap["OTEL_LOGS_EXPORTER"])
	}
	if envMap["CLAUDE_CODE_ENABLE_TELEMETRY"] != "1" {
		t.Fatalf("CLAUDE_CODE_ENABLE_TELEMETRY = %v, want 1", envMap["CLAUDE_CODE_ENABLE_TELEMETRY"])
	}

	rawCodex, err := os.ReadFile(codexConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	codexStr := string(rawCodex)
	if !strings.Contains(codexStr, `model = "gpt-5-codex"`) || !strings.Contains(codexStr, "[mcp_servers.other]") {
		t.Fatalf("expected existing Codex config preserved: %s", codexStr)
	}
	if strings.Count(codexStr, "[otel]") != 1 {
		t.Fatalf("expected exactly one [otel] block, got:\n%s", codexStr)
	}
	wantExporter := `exporter = { otlp-http = { endpoint = "http://192.168.0.185:7337/v1/logs", protocol = "json" } }`
	wantTraceExporter := `trace_exporter = { otlp-http = { endpoint = "http://192.168.0.185:7337/v1/traces", protocol = "json" } }`
	if !strings.Contains(codexStr, wantExporter) {
		t.Fatalf("Codex config missing logs exporter %q:\n%s", wantExporter, codexStr)
	}
	if !strings.Contains(codexStr, wantTraceExporter) {
		t.Fatalf("Codex config missing trace_exporter %q:\n%s", wantTraceExporter, codexStr)
	}

	// 3. Malformed Claude settings.json fails closed and leaves file unmodified.
	badClaude := `{"theme": "dark", "env": [broken`
	if err := os.WriteFile(claudeSettingsPath, []byte(badClaude), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{
		"--client", "claude",
		"--url", "http://192.168.0.185:7337/mcp",
		"--emit-otlp",
		"--no-directive",
		"--no-skills",
	}); err == nil {
		t.Fatalf("expected error on malformed Claude settings.json")
	}
	afterBadClaude, _ := os.ReadFile(claudeSettingsPath)
	if string(afterBadClaude) != badClaude {
		t.Fatalf("malformed Claude settings.json was modified! got: %s", string(afterBadClaude))
	}

	// 4. Malformed Codex config.toml fails closed and leaves file unmodified.
	badCodex := "[otel\nexporter = \"unclosed\n"
	if err := os.WriteFile(codexConfigPath, []byte(badCodex), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{
		"--client", "codex",
		"--url", "http://192.168.0.185:7337/mcp",
		"--emit-otlp",
		"--no-directive",
		"--no-skills",
	}); err == nil {
		t.Fatalf("expected error on malformed Codex config.toml")
	}
	afterBadCodex, _ := os.ReadFile(codexConfigPath)
	if string(afterBadCodex) != badCodex {
		t.Fatalf("malformed Codex config.toml was modified! got: %s", string(afterBadCodex))
	}
}

func TestSetupCmd_CodexTOMLOtelMergeCommentsSubtablesAndMultilineStrings(t *testing.T) {
	const otlpURL = "http://192.168.0.185:7337/mcp"
	const wantExporter = `exporter = { otlp-http = { endpoint = "http://192.168.0.185:7337/v1/logs", protocol = "json" } }`
	const wantTraceExporter = `trace_exporter = { otlp-http = { endpoint = "http://192.168.0.185:7337/v1/traces", protocol = "json" } }`

	t.Run("inline_comment_on_otel_header", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		codexConfigPath := filepath.Join(home, ".codex", "config.toml")
		if err := os.MkdirAll(filepath.Dir(codexConfigPath), 0o755); err != nil {
			t.Fatal(err)
		}
		initial := strings.Join([]string{
			`model = "gpt-5-codex"`,
			``,
			`[otel] # telemetry`,
			`environment = "dev"`,
			`exporter = "none"`,
			``,
			`[mcp_servers.other]`,
			`url = "http://example.com"`,
			``,
		}, "\n")
		if err := os.WriteFile(codexConfigPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		for pass := 1; pass <= 2; pass++ {
			if err := runSetup([]string{
				"--client", "codex",
				"--url", otlpURL,
				"--emit-otlp",
				"--no-directive",
				"--no-skills",
			}); err != nil {
				t.Fatalf("pass %d failed: %v", pass, err)
			}
		}

		raw, err := os.ReadFile(codexConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(raw)
		if err := validateCodexTOML(got); err != nil {
			t.Fatalf("merged TOML failed validation: %v\n%s", err, got)
		}
		if strings.Count(got, "[otel]") != 1 {
			t.Fatalf("expected exactly one [otel] header (no duplicate appended), got:\n%s", got)
		}
		if !strings.Contains(got, "[otel] # telemetry") {
			t.Fatalf("expected [otel] # telemetry header preserved, got:\n%s", got)
		}
		if !strings.Contains(got, `environment = "dev"`) || !strings.Contains(got, wantExporter) || !strings.Contains(got, wantTraceExporter) {
			t.Fatalf("missing expected [otel] keys:\n%s", got)
		}
		if strings.Contains(got, `exporter = "none"`) {
			t.Fatalf("old exporter line should be replaced:\n%s", got)
		}
	})

	t.Run("existing_otel_exporter_and_trace_exporter_subtables", func(t *testing.T) {
		cases := []struct {
			name    string
			initial string
		}{
			{
				name: "with_otel_header_and_subtables",
				initial: strings.Join([]string{
					`model = "gpt-5-codex"`,
					``,
					`[otel] # telemetry`,
					`environment = "prod"`,
					``,
					`[otel.exporter.otlp-http]`,
					`endpoint = "http://old.local:4318/v1/logs"`,
					`protocol = "json"`,
					``,
					`[otel.trace_exporter.otlp-http]`,
					`endpoint = "http://old.local:4318/v1/traces"`,
					`protocol = "json"`,
					``,
					`[otel.resource]`,
					`service = "codex-cli"`,
					``,
				}, "\n"),
			},
			{
				name: "only_subtables_without_otel_header",
				initial: strings.Join([]string{
					`model = "gpt-5-codex"`,
					``,
					`[otel.exporter.otlp-http]`,
					`endpoint = "http://old.local:4318/v1/logs"`,
					``,
					`[otel.trace_exporter.otlp-http]`,
					`endpoint = "http://old.local:4318/v1/traces"`,
					``,
					`[otel.resource]`,
					`service = "codex-cli"`,
					``,
				}, "\n"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				codexConfigPath := filepath.Join(home, ".codex", "config.toml")
				if err := os.MkdirAll(filepath.Dir(codexConfigPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(codexConfigPath, []byte(tc.initial), 0o644); err != nil {
					t.Fatal(err)
				}

				for pass := 1; pass <= 2; pass++ {
					if err := runSetup([]string{
						"--client", "codex",
						"--url", otlpURL,
						"--emit-otlp",
						"--no-directive",
						"--no-skills",
					}); err != nil {
						t.Fatalf("pass %d failed: %v", pass, err)
					}
				}

				raw, err := os.ReadFile(codexConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				got := string(raw)
				if err := validateCodexTOML(got); err != nil {
					t.Fatalf("merged TOML failed validation: %v\n%s", err, got)
				}
				if strings.Count(got, "[otel]") != 1 {
					t.Fatalf("expected exactly one [otel] header, got:\n%s", got)
				}
				if strings.Contains(got, "[otel.exporter") || strings.Contains(got, "[otel.trace_exporter") {
					t.Fatalf("conflicting exporter subtables were not removed:\n%s", got)
				}
				if !strings.Contains(got, "[otel.resource]") || !strings.Contains(got, `service = "codex-cli"`) {
					t.Fatalf("unrelated [otel.resource] subtable should be preserved:\n%s", got)
				}
				if !strings.Contains(got, wantExporter) || !strings.Contains(got, wantTraceExporter) {
					t.Fatalf("missing expected inline exporters:\n%s", got)
				}
			})
		}
	})

	t.Run("multiline_developer_instructions_string", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		codexConfigPath := filepath.Join(home, ".codex", "config.toml")
		if err := os.MkdirAll(filepath.Dir(codexConfigPath), 0o755); err != nil {
			t.Fatal(err)
		}
		initial := strings.Join([]string{
			`model = "gpt-5-codex"`,
			`developer_instructions = """`,
			`Always follow repo conventions.`,
			`Do not be fooled by a fake header inside a multiline string:`,
			`[otel]`,
			`exporter = "fake"`,
			`"""`,
			`literal_note = '''`,
			`Line 1`,
			`[otel.exporter.otlp-http]`,
			`'''`,
			``,
		}, "\n")
		if err := os.WriteFile(codexConfigPath, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		for pass := 1; pass <= 2; pass++ {
			if err := runSetup([]string{
				"--client", "codex",
				"--url", otlpURL,
				"--emit-otlp",
				"--no-directive",
				"--no-skills",
			}); err != nil {
				t.Fatalf("pass %d failed on valid multiline TOML: %v", pass, err)
			}
		}

		raw, err := os.ReadFile(codexConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		got := string(raw)
		if err := validateCodexTOML(got); err != nil {
			t.Fatalf("merged TOML failed validation: %v\n%s", err, got)
		}
		// The fake [otel] inside developer_instructions must remain untouched AND a real [otel] section must be appended.
		if !strings.Contains(got, "Do not be fooled by a fake header inside a multiline string:\n[otel]\nexporter = \"fake\"\n\"\"\"") {
			t.Fatalf("multiline developer_instructions was corrupted:\n%s", got)
		}
		if !strings.Contains(got, "'''\n") || !strings.Contains(got, "Line 1\n[otel.exporter.otlp-http]\n'''") {
			t.Fatalf("multiline literal_note was corrupted:\n%s", got)
		}
		if !strings.Contains(got, wantExporter) || !strings.Contains(got, wantTraceExporter) {
			t.Fatalf("expected real [otel] exporters appended:\n%s", got)
		}
	})

	t.Run("unclosed_multiline_string_fails_closed", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		codexConfigPath := filepath.Join(home, ".codex", "config.toml")
		if err := os.MkdirAll(filepath.Dir(codexConfigPath), 0o755); err != nil {
			t.Fatal(err)
		}
		bad := "developer_instructions = \"\"\"\nunclosed multiline string\n"
		if err := os.WriteFile(codexConfigPath, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{
			"--client", "codex",
			"--url", otlpURL,
			"--emit-otlp",
			"--no-directive",
			"--no-skills",
		}); err == nil {
			t.Fatalf("expected error on unclosed multiline string")
		}
		after, _ := os.ReadFile(codexConfigPath)
		if string(after) != bad {
			t.Fatalf("unclosed multiline config.toml was modified:\n%s", string(after))
		}
	})

	t.Run("validator_rejects_duplicate_and_conflicting_otel_tables", func(t *testing.T) {
		dupOtel := "[otel]\nenvironment = \"dev\"\n\n[otel]\n" + wantExporter + "\n"
		if err := validateCodexTOML(dupOtel); err == nil {
			t.Fatalf("expected validateCodexTOML to reject duplicate [otel] tables")
		}
		conflictSubtable := "[otel]\n" + wantExporter + "\n\n[otel.exporter.otlp-http]\nendpoint = \"http://x\"\n"
		if err := validateCodexTOML(conflictSubtable); err == nil {
			t.Fatalf("expected validateCodexTOML to reject conflicting inline exporter + [otel.exporter.otlp-http]")
		}
	})
}

func TestSetupCmd_OTLPPreservesRestrictivePermissions(t *testing.T) {
	const otlpURL = "http://192.168.0.185:7337/mcp"

	t.Run("existing_0600_preserved_and_missing_logs_exporter_repaired", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		claudePath := filepath.Join(home, ".claude", "settings.json")
		codexPath := filepath.Join(home, ".codex", "config.toml")
		if err := os.MkdirAll(filepath.Dir(claudePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(codexPath), 0o700); err != nil {
			t.Fatal(err)
		}

		// Seed Claude with the other 3 OTLP vars already set (missing OTEL_LOGS_EXPORTER)
		// and restrictive 0600 permissions to verify both idempotency check and perm preservation.
		initClaude := "{\n  \"env\": {\n    \"OTEL_EXPORTER_OTLP_ENDPOINT\": \"http://192.168.0.185:7337\",\n    \"OTEL_EXPORTER_OTLP_PROTOCOL\": \"http/protobuf\",\n    \"CLAUDE_CODE_ENABLE_TELEMETRY\": \"1\"\n  }\n}\n"
		if err := os.WriteFile(claudePath, []byte(initClaude), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(claudePath, 0o600); err != nil {
			t.Fatal(err)
		}

		initCodex := "model = \"gpt-5-codex\"\n"
		if err := os.WriteFile(codexPath, []byte(initCodex), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(codexPath, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := runSetup([]string{
			"--client", "claude,codex",
			"--url", otlpURL,
			"--emit-otlp",
			"--no-directive",
			"--no-skills",
		}); err != nil {
			t.Fatalf("runSetup --emit-otlp: %v", err)
		}

		claudeFI, err := os.Stat(claudePath)
		if err != nil {
			t.Fatal(err)
		}
		if got := claudeFI.Mode().Perm(); got != 0o600 {
			t.Fatalf("Claude settings.json perm = %04o, want 0600", got)
		}
		rawClaude, err := os.ReadFile(claudePath)
		if err != nil {
			t.Fatal(err)
		}
		var claudeObj map[string]any
		if err := json.Unmarshal(rawClaude, &claudeObj); err != nil {
			t.Fatal(err)
		}
		envMap, _ := claudeObj["env"].(map[string]any)
		if envMap["OTEL_LOGS_EXPORTER"] != "otlp" {
			t.Fatalf("expected OTEL_LOGS_EXPORTER=otlp to be added when missing, got %v", envMap["OTEL_LOGS_EXPORTER"])
		}

		codexFI, err := os.Stat(codexPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := codexFI.Mode().Perm(); got != 0o600 {
			t.Fatalf("Codex config.toml perm = %04o, want 0600", got)
		}
	})

	t.Run("newly_created_configs_default_to_0600", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)

		claudePath := filepath.Join(home, ".claude", "settings.json")
		codexPath := filepath.Join(home, ".codex", "config.toml")

		if err := runSetup([]string{
			"--client", "claude,codex",
			"--url", otlpURL,
			"--emit-otlp",
			"--no-directive",
			"--no-skills",
		}); err != nil {
			t.Fatalf("runSetup --emit-otlp on fresh HOME: %v", err)
		}

		claudeFI, err := os.Stat(claudePath)
		if err != nil {
			t.Fatal(err)
		}
		if got := claudeFI.Mode().Perm(); got != 0o600 {
			t.Fatalf("new Claude settings.json perm = %04o, want 0600", got)
		}

		codexFI, err := os.Stat(codexPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := codexFI.Mode().Perm(); got != 0o600 {
			t.Fatalf("new Codex config.toml perm = %04o, want 0600", got)
		}
	})
}

func TestSetupCmd_OTLPLogPromptsOptInAndIdempotent(t *testing.T) {
	const otlpURL = "http://192.168.0.185:7337/mcp"

	home := t.TempDir()
	t.Setenv("HOME", home)

	claudePath := filepath.Join(home, ".claude", "settings.json")
	codexPath := filepath.Join(home, ".codex", "config.toml")

	// 1. Default --emit-otlp (without --otlp-log-prompts) omits prompt capture keys.
	if err := runSetup([]string{
		"--client", "claude,codex",
		"--url", otlpURL,
		"--emit-otlp",
		"--no-directive",
		"--no-skills",
	}); err != nil {
		t.Fatalf("default --emit-otlp failed: %v", err)
	}

	rawClaude, err := os.ReadFile(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	var claudeObj map[string]any
	if err := json.Unmarshal(rawClaude, &claudeObj); err != nil {
		t.Fatal(err)
	}
	envMap, _ := claudeObj["env"].(map[string]any)
	if _, exists := envMap["OTEL_LOG_USER_PROMPTS"]; exists {
		t.Fatalf("default --emit-otlp should omit OTEL_LOG_USER_PROMPTS, got %v", envMap["OTEL_LOG_USER_PROMPTS"])
	}

	rawCodex, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawCodex), "log_user_prompt") {
		t.Fatalf("default --emit-otlp should omit log_user_prompt, got:\n%s", string(rawCodex))
	}

	// 2. --emit-otlp --otlp-log-prompts (run twice for idempotency) emits prompt capture keys
	//    while preserving 0600 permissions and valid TOML/JSON structure.
	for pass := 1; pass <= 2; pass++ {
		if err := runSetup([]string{
			"--client", "claude,codex",
			"--url", otlpURL,
			"--emit-otlp",
			"--otlp-log-prompts",
			"--no-directive",
			"--no-skills",
		}); err != nil {
			t.Fatalf("--emit-otlp --otlp-log-prompts pass %d failed: %v", pass, err)
		}
	}

	claudeFI, err := os.Stat(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := claudeFI.Mode().Perm(); got != 0o600 {
		t.Fatalf("Claude settings.json perm = %04o, want 0600", got)
	}
	rawClaude2, err := os.ReadFile(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	var claudeObj2 map[string]any
	if err := json.Unmarshal(rawClaude2, &claudeObj2); err != nil {
		t.Fatal(err)
	}
	envMap2, _ := claudeObj2["env"].(map[string]any)
	if envMap2["OTEL_LOG_USER_PROMPTS"] != "1" {
		t.Fatalf("OTEL_LOG_USER_PROMPTS = %v, want \"1\"", envMap2["OTEL_LOG_USER_PROMPTS"])
	}

	codexFI, err := os.Stat(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := codexFI.Mode().Perm(); got != 0o600 {
		t.Fatalf("Codex config.toml perm = %04o, want 0600", got)
	}
	rawCodex2, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	codexStr2 := string(rawCodex2)
	if err := validateCodexTOML(codexStr2); err != nil {
		t.Fatalf("merged Codex config.toml invalid: %v\n%s", err, codexStr2)
	}
	if strings.Count(codexStr2, "log_user_prompt = true") != 1 {
		t.Fatalf("expected exactly one log_user_prompt = true under [otel], got:\n%s", codexStr2)
	}

	// 3. Updating an existing log_user_prompt = false under [otel] replaces it cleanly.
	withFalse := strings.Replace(codexStr2, "log_user_prompt = true", "log_user_prompt = false", 1)
	if err := os.WriteFile(codexPath, []byte(withFalse), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runSetup([]string{
		"--client", "codex",
		"--url", otlpURL,
		"--emit-otlp",
		"--otlp-log-prompts",
		"--no-directive",
		"--no-skills",
	}); err != nil {
		t.Fatalf("upgrade log_user_prompt=false failed: %v", err)
	}
	rawCodex3, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	codexStr3 := string(rawCodex3)
	if err := validateCodexTOML(codexStr3); err != nil {
		t.Fatalf("upgraded Codex config.toml invalid: %v\n%s", err, codexStr3)
	}
	if strings.Contains(codexStr3, "log_user_prompt = false") || strings.Count(codexStr3, "log_user_prompt = true") != 1 {
		t.Fatalf("expected log_user_prompt upgraded to true cleanly, got:\n%s", codexStr3)
	}
}

func assertPiTreeDBEntryCommon(t *testing.T, entry map[string]any) {
	t.Helper()
	if got := entry["exposure"]; got != "codemode" {
		t.Fatalf("exposure = %v, want codemode", got)
	}
	const wantDesc = "TreeDB commit-exact code search, AST call graph, PR review, scoped memory, traces, and multi-agent coordination."
	if got := entry["description"]; got != wantDesc {
		t.Fatalf("description = %q, want %q", got, wantDesc)
	}
	te, ok := entry["toolExposure"].(map[string]any)
	if !ok {
		t.Fatalf("expected toolExposure object, got %T", entry["toolExposure"])
	}
	wantDirect := []string{"batch_query", "find_symbol", "search_code", "code_graph", "memory_pack"}
	if len(te) != len(wantDirect) {
		t.Fatalf("toolExposure len = %d, want %d (%v)", len(te), len(wantDirect), te)
	}
	for _, tool := range wantDirect {
		if te[tool] != "direct" {
			t.Fatalf("toolExposure[%q] = %v, want direct", tool, te[tool])
		}
	}
}

func TestRunSetupPiClient(t *testing.T) {
	t.Run("auto_detect_default_pi_dirs", func(t *testing.T) {
		for _, relDir := range []string{filepath.Join(".pi", "agent"), ".pi"} {
			t.Run(relDir, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("PI_CODING_AGENT_DIR", "")
				t.Setenv("PATH", t.TempDir())

				if err := os.MkdirAll(filepath.Join(home, relDir), 0o755); err != nil {
					t.Fatal(err)
				}
				clients, err := resolveSetupClients(home, "auto")
				if err != nil {
					t.Fatalf("resolveSetupClients(auto): %v", err)
				}
				if len(clients) != 1 || clients[0] != "pi" {
					t.Fatalf("auto-detected clients = %v, want [pi]", clients)
				}
				if err := runSetup(nil); err != nil {
					t.Fatalf("runSetup(auto): %v", err)
				}
				raw, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "mcp.json"))
				if err != nil {
					t.Fatalf("read pi mcp.json: %v", err)
				}
				var cfg map[string]any
				if err := json.Unmarshal(raw, &cfg); err != nil {
					t.Fatal(err)
				}
				treedb := cfg["mcpServers"].(map[string]any)["treedb"].(map[string]any)
				assertPiTreeDBEntryCommon(t, treedb)
				if got := treedb["command"]; got != "~/.local/bin/treedb-repo-mcp" {
					t.Fatalf("fallback command = %v, want ~/.local/bin/treedb-repo-mcp", got)
				}
				args, ok := treedb["args"].([]any)
				if !ok || len(args) != 3 || args[0] != "mcp" || args[1] != "--config" || args[2] != "~/.config/treedb-mcp/repos.toml" {
					t.Fatalf("unexpected stdio args: %#v", treedb["args"])
				}
				if _, hasURL := treedb["url"]; hasURL {
					t.Fatalf("stdio entry should omit url: %#v", treedb)
				}
			})
		}
	})

	t.Run("pi_coding_agent_dir_override_and_tilde", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PATH", t.TempDir())

		// Test tilde expansion via PI_CODING_AGENT_DIR.
		customDir := filepath.Join(home, "custom-pi-agent")
		if err := os.MkdirAll(customDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PI_CODING_AGENT_DIR", "~/custom-pi-agent")

		clients, err := resolveSetupClients(home, "auto")
		if err != nil {
			t.Fatalf("resolveSetupClients(auto) with PI_CODING_AGENT_DIR: %v", err)
		}
		if len(clients) != 1 || clients[0] != "pi" {
			t.Fatalf("auto-detected clients = %v, want [pi]", clients)
		}

		// Pre-populate unrelated server + AGENTS.md notes.
		if err := os.WriteFile(filepath.Join(customDir, "mcp.json"), []byte(`{"mcpServers":{"keepme":{"url":"http://other.local/mcp"}}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(customDir, "AGENTS.md"), []byte("# Custom Pi Rules\nkeep custom pi rule\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Run twice to verify idempotency.
		for pass := 1; pass <= 2; pass++ {
			if err := runSetup([]string{"--client", "pi"}); err != nil {
				t.Fatalf("runSetup --client pi pass %d: %v", pass, err)
			}
		}

		// Default ~/.pi/agent must NOT be created when PI_CODING_AGENT_DIR is set.
		if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "mcp.json")); !os.IsNotExist(err) {
			t.Fatalf("expected default ~/.pi/agent/mcp.json not to be created when PI_CODING_AGENT_DIR is set")
		}

		raw, err := os.ReadFile(filepath.Join(customDir, "mcp.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		servers := cfg["mcpServers"].(map[string]any)
		if servers["keepme"] == nil || servers["treedb"] == nil {
			t.Fatalf("expected both keepme and treedb in custom mcp.json: %s", string(raw))
		}
		assertPiTreeDBEntryCommon(t, servers["treedb"].(map[string]any))

		agentsRaw, err := os.ReadFile(filepath.Join(customDir, "AGENTS.md"))
		if err != nil {
			t.Fatal(err)
		}
		agentsStr := string(agentsRaw)
		if !strings.Contains(agentsStr, "keep custom pi rule") ||
			strings.Count(agentsStr, setupDirectiveHeader) != 1 ||
			!strings.Contains(agentsStr, "pi-<repo-or-feature>") ||
			!strings.Contains(agentsStr, "top-level `await`") ||
			!strings.Contains(agentsStr, "JSON.parse(r.content[0].text)") {
			t.Fatalf("unexpected custom Pi AGENTS.md:\n%s", agentsStr)
		}

		for _, sname := range []string{"treedb-repo-mcp-search", "treedb-agent-memory", "treedb-doc-corpus", "treedb-dependency-search", "treedb-code-review"} {
			if _, err := os.Stat(filepath.Join(customDir, "skills", sname, "SKILL.md")); err != nil {
				t.Fatalf("expected bundled skill %s in %s: %v", sname, customDir, err)
			}
		}
	})

	t.Run("stdio_binary_resolution_order", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PI_CODING_AGENT_DIR", "")

		// 1. Neither PATH nor ~/.local/bin has executable (and os.Executable is a .test binary) -> fallback "~/.local/bin/treedb-repo-mcp".
		emptyBin := t.TempDir()
		t.Setenv("PATH", emptyBin)
		if got := piMCPEntry(home, "", "~/.config/treedb-mcp/repos.toml")["command"]; got != "~/.local/bin/treedb-repo-mcp" {
			t.Fatalf("fallback command = %v, want ~/.local/bin/treedb-repo-mcp", got)
		}

		// 1b. Renamed/versioned executable outside PATH and ~/.local/bin is preserved.
		optDir := t.TempDir()
		renamedBin := filepath.Join(optDir, "treedb-v1")
		if err := os.WriteFile(renamedBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := resolveTreeDBBinaryPathWith(home, func() (string, error) { return renamedBin, nil }); got != renamedBin {
			t.Fatalf("renamed executable command = %q, want %q", got, renamedBin)
		}

		// 1c. Test binaries (.test / .test.exe) are still rejected in favor of the fallback.
		for _, testBinName := range []string{"treedb-repo-mcp.test", "treedb-repo-mcp.test.exe"} {
			fakeTestBin := filepath.Join(optDir, testBinName)
			if err := os.WriteFile(fakeTestBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if got := resolveTreeDBBinaryPathWith(home, func() (string, error) { return fakeTestBin, nil }); got != "~/.local/bin/treedb-repo-mcp" {
				t.Fatalf("test binary %q command = %q, want ~/.local/bin/treedb-repo-mcp", testBinName, got)
			}
		}

		// 2. Non-executable ~/.local/bin/treedb-repo-mcp is ignored -> still fallback (or renamed executable).
		localBin := filepath.Join(home, ".local", "bin", "treedb-repo-mcp")
		if err := os.MkdirAll(filepath.Dir(localBin), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(localBin, []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := piMCPEntry(home, "", "~/.config/treedb-mcp/repos.toml")["command"]; got != "~/.local/bin/treedb-repo-mcp" {
			t.Fatalf("non-executable local bin command = %v, want ~/.local/bin/treedb-repo-mcp", got)
		}
		if got := resolveTreeDBBinaryPathWith(home, func() (string, error) { return renamedBin, nil }); got != renamedBin {
			t.Fatalf("non-executable local bin should fall through to renamed executable = %q, want %q", got, renamedBin)
		}

		// 3. Executable ~/.local/bin/treedb-repo-mcp -> resolved absolute path (takes precedence over os.Executable).
		if err := os.Chmod(localBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if got := piMCPEntry(home, "", "~/.config/treedb-mcp/repos.toml")["command"]; got != localBin {
			t.Fatalf("executable local bin command = %v, want %s", got, localBin)
		}
		if got := resolveTreeDBBinaryPathWith(home, func() (string, error) { return renamedBin, nil }); got != localBin {
			t.Fatalf("executable local bin should beat renamed executable: got %q, want %q", got, localBin)
		}

		// 4. Executable on PATH takes precedence over ~/.local/bin/treedb-repo-mcp.
		pathBinDir := t.TempDir()
		pathBin := filepath.Join(pathBinDir, "treedb-repo-mcp")
		if err := os.WriteFile(pathBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", pathBinDir)
		if got := piMCPEntry(home, "", "~/.config/treedb-mcp/repos.toml")["command"]; got != pathBin {
			t.Fatalf("PATH bin command = %v, want %s", got, pathBin)
		}
	})

	t.Run("http_url_dry_run_flags_and_comma_list", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PI_CODING_AGENT_DIR", "")

		// Dry-run must not create any files.
		if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--dry-run"}); err != nil {
			t.Fatalf("dry-run pi: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "mcp.json")); !os.IsNotExist(err) {
			t.Fatalf("expected --dry-run not to create pi mcp.json")
		}
		if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "AGENTS.md")); !os.IsNotExist(err) {
			t.Fatalf("expected --dry-run not to create pi AGENTS.md")
		}

		// --no-directive --no-skills writes only mcp.json.
		if err := runSetup([]string{"--client", "pi,cursor", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("runSetup --client pi,cursor --url: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "mcp.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		treedb := cfg["mcpServers"].(map[string]any)["treedb"].(map[string]any)
		assertPiTreeDBEntryCommon(t, treedb)
		if got := treedb["url"]; got != "http://192.168.0.185:7337/mcp" {
			t.Fatalf("url = %v, want http://192.168.0.185:7337/mcp", got)
		}
		if _, hasCmd := treedb["command"]; hasCmd {
			t.Fatalf("HTTP entry should omit command: %#v", treedb)
		}
		if _, hasArgs := treedb["args"]; hasArgs {
			t.Fatalf("HTTP entry should omit args: %#v", treedb)
		}
		if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "AGENTS.md")); !os.IsNotExist(err) {
			t.Fatalf("expected --no-directive to skip Pi AGENTS.md")
		}
		if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "skills")); !os.IsNotExist(err) {
			t.Fatalf("expected --no-skills to skip Pi skills")
		}
		if _, err := os.Stat(filepath.Join(home, ".cursor", "mcp.json")); err != nil {
			t.Fatalf("expected comma-separated cursor config to also be created: %v", err)
		}

		// Verify unsupported --client error lists pi.
		_, err = resolveSetupClients(home, "bogus")
		if err == nil || !strings.Contains(err.Error(), "pi") {
			t.Fatalf("expected unsupported --client error mentioning pi, got %v", err)
		}
	})

	t.Run("unreadable_existing_files_fail_closed", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0200 read-permission check requires non-root POSIX environment")
		}

		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PI_CODING_AGENT_DIR", "")

		piDir := filepath.Join(home, ".pi", "agent")
		if err := os.MkdirAll(piDir, 0o755); err != nil {
			t.Fatal(err)
		}

		// 1. Unreadable mcp.json (0200) must fail closed without clobbering.
		mcpPath := filepath.Join(piDir, "mcp.json")
		const origMCP = `{"mcpServers":{"other":{"url":"http://keep.local"}}}`
		if err := os.WriteFile(mcpPath, []byte(origMCP), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(mcpPath, 0o200); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(mcpPath, 0o600) })

		if err := runSetup([]string{"--client", "pi", "--no-directive", "--no-skills"}); err == nil {
			t.Fatalf("expected error on unreadable mcp.json")
		}
		if err := os.Chmod(mcpPath, 0o600); err != nil {
			t.Fatal(err)
		}
		gotMCP, err := os.ReadFile(mcpPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotMCP) != origMCP {
			t.Fatalf("unreadable mcp.json was clobbered! got: %s", string(gotMCP))
		}

		// 2. Unreadable AGENTS.md (0200) must fail closed without clobbering.
		agentsPath := filepath.Join(piDir, "AGENTS.md")
		const origAgents = "# Keep Me\nimportant local instructions\n"
		if err := os.WriteFile(agentsPath, []byte(origAgents), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(agentsPath, 0o200); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(agentsPath, 0o600) })

		if err := runSetup([]string{"--client", "pi", "--no-skills"}); err == nil {
			t.Fatalf("expected error on unreadable AGENTS.md")
		}
		if err := os.Chmod(agentsPath, 0o600); err != nil {
			t.Fatal(err)
		}
		gotAgents, err := os.ReadFile(agentsPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotAgents) != origAgents {
			t.Fatalf("unreadable AGENTS.md was clobbered! got: %s", string(gotAgents))
		}
	})

	t.Run("preserve_user_settings_and_auth_across_reruns_and_transport_switches", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("PATH", t.TempDir())

		piDir := filepath.Join(home, ".pi", "agent")
		if err := os.MkdirAll(piDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mcpPath := filepath.Join(piDir, "mcp.json")

		readTreeDBEntry := func(t *testing.T) map[string]any {
			t.Helper()
			raw, err := os.ReadFile(mcpPath)
			if err != nil {
				t.Fatalf("read %s: %v", mcpPath, err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatalf("unmarshal %s: %v", mcpPath, err)
			}
			return cfg["mcpServers"].(map[string]any)["treedb"].(map[string]any)
		}

		// 1. Seed existing HTTP treedb entry with auth headers, oauth, disabled state, timeout, custom key, and stale toolExposure.
		initialHTTP := `{
  "mcpServers": {
    "treedb": {
      "url": "http://192.168.0.185:7337/mcp",
      "type": "http",
      "enabled": false,
      "timeout": 30000,
      "customTag": "keep-me",
      "headers": {
        "Authorization": "Bearer secret-token"
      },
      "oauth": {
        "clientId": "pi-client"
      },
      "auth": {
        "type": "bearer"
      }
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(initialHTTP), 0o600); err != nil {
			t.Fatal(err)
		}

		// Same HTTP URL rerun must preserve headers, oauth, auth, enabled=false, timeout, customTag AND populate default toolExposure.
		if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("same-URL rerun failed: %v", err)
		}
		entry := readTreeDBEntry(t)
		assertPiTreeDBEntryCommon(t, entry)
		if entry["url"] != "http://192.168.0.185:7337/mcp" {
			t.Fatalf("url = %v, want http://192.168.0.185:7337/mcp", entry["url"])
		}
		if entry["enabled"] != false {
			t.Fatalf("enabled = %v, want false preserved", entry["enabled"])
		}
		if entry["customTag"] != "keep-me" {
			t.Fatalf("customTag = %v, want keep-me preserved", entry["customTag"])
		}
		if hdrs, ok := entry["headers"].(map[string]any); !ok || hdrs["Authorization"] != "Bearer secret-token" {
			t.Fatalf("same-URL headers were not preserved: %#v", entry["headers"])
		}
		if oauth, ok := entry["oauth"].(map[string]any); !ok || oauth["clientId"] != "pi-client" {
			t.Fatalf("same-URL oauth was not preserved: %#v", entry["oauth"])
		}
		if auth, ok := entry["auth"].(map[string]any); !ok || auth["type"] != "bearer" {
			t.Fatalf("same-URL auth was not preserved: %#v", entry["auth"])
		}

		// 2. Different HTTP URL must strip all auth/credential keys while preserving enabled=false and custom non-auth keys.
		if err := runSetup([]string{"--client", "pi", "--url", "http://other-host:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("different-URL rerun failed: %v", err)
		}
		entry2 := readTreeDBEntry(t)
		assertPiTreeDBEntryCommon(t, entry2)
		if entry2["url"] != "http://other-host:7337/mcp" {
			t.Fatalf("url = %v, want http://other-host:7337/mcp", entry2["url"])
		}
		if entry2["enabled"] != false || entry2["customTag"] != "keep-me" {
			t.Fatalf("non-auth user settings not preserved across URL change: %#v", entry2)
		}
		for _, authKey := range piHTTPAuthKeys {
			if _, exists := entry2[authKey]; exists {
				t.Fatalf("expected auth key %q stripped when changing HTTP endpoint, got %#v", authKey, entry2)
			}
		}

		// 2b. Switching between encoded and literal path separators (e.g. /a%2Fb/mcp vs /a/b/mcp)
		// must be treated as distinct endpoints and strip all auth keys while preserving enabled=false.
		initialEncodedPath := `{
  "mcpServers": {
    "treedb": {
      "url": "https://example.org/a%2Fb/mcp",
      "enabled": false,
      "customTag": "keep-encoded-check",
      "headers": {
        "Authorization": "Bearer encoded-secret"
      },
      "oauth": {
        "clientId": "encoded-client"
      },
      "auth": {
        "type": "bearer"
      }
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(initialEncodedPath), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{"--client", "pi", "--url", "https://example.org/a/b/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("encoded->literal path rerun failed: %v", err)
		}
		entry2b := readTreeDBEntry(t)
		assertPiTreeDBEntryCommon(t, entry2b)
		if entry2b["url"] != "https://example.org/a/b/mcp" {
			t.Fatalf("url = %v, want https://example.org/a/b/mcp", entry2b["url"])
		}
		if entry2b["enabled"] != false || entry2b["customTag"] != "keep-encoded-check" {
			t.Fatalf("non-auth settings not preserved on encoded->literal path change: %#v", entry2b)
		}
		for _, authKey := range piHTTPAuthKeys {
			if _, exists := entry2b[authKey]; exists {
				t.Fatalf("expected auth key %q stripped when path encoding differs, got %#v", authKey, entry2b)
			}
		}

		// 2c. Non-ASCII Unicode hostname case-folding (e.g. i.example vs İ.example) must NOT
		// treat distinct hostnames as equal — must strip all auth keys while preserving enabled=false.
		initialUnicodeHost := `{
  "mcpServers": {
    "treedb": {
      "url": "https://i.example/mcp",
      "enabled": false,
      "customTag": "keep-idn-check",
      "headers": {
        "Authorization": "Bearer idn-secret"
      },
      "oauth": {
        "clientId": "idn-client"
      },
      "auth": {
        "type": "bearer"
      }
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(initialUnicodeHost), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{"--client", "pi", "--url", "https://İ.example/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("unicode hostname rerun failed: %v", err)
		}
		entry2c := readTreeDBEntry(t)
		assertPiTreeDBEntryCommon(t, entry2c)
		if entry2c["url"] != "https://İ.example/mcp" {
			t.Fatalf("url = %v, want https://İ.example/mcp", entry2c["url"])
		}
		if entry2c["enabled"] != false || entry2c["customTag"] != "keep-idn-check" {
			t.Fatalf("non-auth settings not preserved on unicode hostname change: %#v", entry2c)
		}
		for _, authKey := range piHTTPAuthKeys {
			if _, exists := entry2c[authKey]; exists {
				t.Fatalf("expected auth key %q stripped for distinct unicode host İ.example, got %#v", authKey, entry2c)
			}
		}

		// 2d. Migrating an existing entry with stale/non-canonical transport type ("sse", "HTTP", "streamable_http")
		// to Streamable HTTP must strip "type" so Pi infers Streamable HTTP cleanly while preserving same-endpoint auth and user settings.
		for _, staleType := range []string{"sse", "HTTP", "streamable_http"} {
			initialTyped := `{
  "mcpServers": {
    "treedb": {
      "url": "http://192.168.0.185:7337/mcp",
      "type": "` + staleType + `",
      "enabled": false,
      "customTag": "keep-type-migration",
      "headers": {
        "Authorization": "Bearer sse-token"
      }
    }
  }
}`
			if err := os.WriteFile(mcpPath, []byte(initialTyped), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
				t.Fatalf("type=%s -> HTTP migration failed: %v", staleType, err)
			}
			entry2d := readTreeDBEntry(t)
			assertPiTreeDBEntryCommon(t, entry2d)
			if _, hasType := entry2d["type"]; hasType {
				t.Fatalf("expected stale type=%q stripped on Streamable HTTP setup, got %#v", staleType, entry2d)
			}
			if entry2d["enabled"] != false || entry2d["customTag"] != "keep-type-migration" {
				t.Fatalf("user settings not preserved on type=%q migration: %#v", staleType, entry2d)
			}
			if hdrs, ok := entry2d["headers"].(map[string]any); !ok || hdrs["Authorization"] != "Bearer sse-token" {
				t.Fatalf("same-URL headers not preserved on type=%q migration: %#v", staleType, entry2d["headers"])
			}
		}

		// 3. Switching HTTP (with auth + type=http) -> stdio strips url, auth keys, and type=http, sets command/args, preserves enabled=false & customTag.
		if err := os.WriteFile(mcpPath, []byte(initialHTTP), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{"--client", "pi", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("HTTP->stdio switch failed: %v", err)
		}
		entry3 := readTreeDBEntry(t)
		assertPiTreeDBEntryCommon(t, entry3)
		if entry3["command"] != "~/.local/bin/treedb-repo-mcp" {
			t.Fatalf("command = %v, want ~/.local/bin/treedb-repo-mcp", entry3["command"])
		}
		if entry3["enabled"] != false || entry3["customTag"] != "keep-me" {
			t.Fatalf("non-auth user settings not preserved on HTTP->stdio: %#v", entry3)
		}
		for _, badKey := range append([]string{"url", "type"}, piHTTPAuthKeys...) {
			if _, exists := entry3[badKey]; exists {
				t.Fatalf("expected HTTP key %q stripped on HTTP->stdio switch, got %#v", badKey, entry3)
			}
		}

		// 4. Switching stdio (with cwd, env, type=stdio) -> HTTP strips command/args/cwd/env/type=stdio, sets url, preserves enabled=false & customTag.
		initialStdio := `{
  "mcpServers": {
    "treedb": {
      "command": "/usr/local/bin/treedb-repo-mcp",
      "args": ["mcp"],
      "cwd": "/tmp/work",
      "env": {"FOO": "bar"},
      "type": "stdio",
      "enabled": false,
      "customTag": "keep-stdio-meta"
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(initialStdio), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("stdio->HTTP switch failed: %v", err)
		}
		entry4 := readTreeDBEntry(t)
		assertPiTreeDBEntryCommon(t, entry4)
		if entry4["url"] != "http://192.168.0.185:7337/mcp" {
			t.Fatalf("url = %v, want http://192.168.0.185:7337/mcp", entry4["url"])
		}
		if entry4["enabled"] != false || entry4["customTag"] != "keep-stdio-meta" {
			t.Fatalf("user settings not preserved on stdio->HTTP: %#v", entry4)
		}
		for _, badKey := range append([]string{"type"}, piStdioTransportKeys...) {
			if _, exists := entry4[badKey]; exists {
				t.Fatalf("expected stdio key %q stripped on stdio->HTTP switch, got %#v", badKey, entry4)
			}
		}
	})

	t.Run("preserve_hidden_tool_and_hidden_server_restrictions", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("PATH", t.TempDir())

		piDir := filepath.Join(home, ".pi", "agent")
		if err := os.MkdirAll(piDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mcpPath := filepath.Join(piDir, "mcp.json")

		readTreeDBEntry := func(t *testing.T) map[string]any {
			t.Helper()
			raw, err := os.ReadFile(mcpPath)
			if err != nil {
				t.Fatalf("read %s: %v", mcpPath, err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatalf("unmarshal %s: %v", mcpPath, err)
			}
			return cfg["mcpServers"].(map[string]any)["treedb"].(map[string]any)
		}

		// 1. Explicit hidden tool + wildcard hidden rule ("memory_*") must be preserved
		//    and must block auto-exposing matching default tools (memory_pack), while
		//    still adding non-hidden default hot tools (e.g. search_code).
		hiddenToolsCfg := `{
  "mcpServers": {
    "treedb": {
      "url": "http://192.168.0.185:7337/mcp",
      "exposure": "codemode",
      "toolExposure": {
        "memory_invalidate": "hidden",
        "memory_*": "hidden"
      }
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(hiddenToolsCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("rerun with hidden tools failed: %v", err)
		}
		entry1 := readTreeDBEntry(t)
		if entry1["exposure"] != "codemode" {
			t.Fatalf("exposure = %v, want codemode", entry1["exposure"])
		}
		te1, ok := entry1["toolExposure"].(map[string]any)
		if !ok {
			t.Fatalf("expected toolExposure map, got %T", entry1["toolExposure"])
		}
		if te1["memory_invalidate"] != "hidden" || te1["memory_*"] != "hidden" {
			t.Fatalf("hidden tool restrictions lost: %#v", te1)
		}
		if _, leaked := te1["memory_pack"]; leaked {
			t.Fatalf("wildcard memory_* hidden rule should block adding memory_pack=direct, got %#v", te1)
		}
		for _, wantTool := range []string{"batch_query", "find_symbol", "search_code", "code_graph"} {
			if te1[wantTool] != "direct" {
				t.Fatalf("expected non-hidden default tool %q=direct, got %#v", wantTool, te1)
			}
		}

		// 2. Wildcard "*": "hidden" blocks all default hot tool promotions.
		wildcardAllHidden := `{
  "mcpServers": {
    "treedb": {
      "url": "http://192.168.0.185:7337/mcp",
      "toolExposure": {
        "*": "hidden",
        "search_code": "direct"
      }
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(wildcardAllHidden), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("rerun with wildcard * hidden failed: %v", err)
		}
		entry2 := readTreeDBEntry(t)
		te2 := entry2["toolExposure"].(map[string]any)
		if len(te2) != 2 || te2["*"] != "hidden" || te2["search_code"] != "direct" {
			t.Fatalf("expected wildcard * hidden allowlist preserved verbatim, got %#v", te2)
		}

		// 3. Server configured with exposure="hidden" and explicit allowlist must keep
		//    exposure="hidden" and NOT auto-expose any other default hot tools.
		hiddenServerCfg := `{
  "mcpServers": {
    "treedb": {
      "url": "http://192.168.0.185:7337/mcp",
      "exposure": "hidden",
      "toolExposure": {
        "search_code": "direct"
      }
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(hiddenServerCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("rerun with hidden server failed: %v", err)
		}
		entry3 := readTreeDBEntry(t)
		if entry3["exposure"] != "hidden" {
			t.Fatalf("expected exposure=hidden preserved, got %v", entry3["exposure"])
		}
		te3, ok := entry3["toolExposure"].(map[string]any)
		if !ok || len(te3) != 1 || te3["search_code"] != "direct" {
			t.Fatalf("expected hidden server allowlist preserved without adding defaults, got %#v", entry3["toolExposure"])
		}
	})

	t.Run("preserve_tool_exposure_pattern_order_for_treedb_and_unrelated_servers", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("PATH", t.TempDir())

		piDir := filepath.Join(home, ".pi", "agent")
		if err := os.MkdirAll(piDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mcpPath := filepath.Join(piDir, "mcp.json")

		// Both servers have overlapping wildcard rules where first-match wins:
		// "*" sorts alphabetically before "memory_*" and "delete_*", so map-based
		// serialization would invert semantics.
		orderedCfg := `{
  "mcpServers": {
    "other": {
      "url": "http://other.local/mcp",
      "toolExposure": {
        "delete_*": "hidden",
        "*": "direct"
      }
    },
    "treedb": {
      "url": "http://192.168.0.185:7337/mcp",
      "exposure": "codemode",
      "toolExposure": {
        "memory_*": "hidden",
        "*": "codemode"
      }
    }
  }
}`
		if err := os.WriteFile(mcpPath, []byte(orderedCfg), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := runSetup([]string{"--client", "pi", "--url", "http://192.168.0.185:7337/mcp", "--no-directive", "--no-skills"}); err != nil {
			t.Fatalf("setup rerun with ordered toolExposure failed: %v", err)
		}

		raw, err := os.ReadFile(mcpPath)
		if err != nil {
			t.Fatal(err)
		}

		// Parse into orderedJSONObject to verify exact key order on BOTH servers.
		doc, err := decodeOrderedJSONObject(raw)
		if err != nil {
			t.Fatalf("decodeOrderedJSONObject: %v\n%s", err, string(raw))
		}
		serversRaw, _ := doc.get("mcpServers")
		servers := serversRaw.(*orderedJSONObject)

		otherRaw, _ := servers.get("other")
		otherTE := func() *orderedJSONObject {
			v, _ := otherRaw.(*orderedJSONObject).get("toolExposure")
			return v.(*orderedJSONObject)
		}()
		if len(otherTE.fields) != 2 ||
			otherTE.fields[0].Key != "delete_*" || otherTE.fields[0].Value != "hidden" ||
			otherTE.fields[1].Key != "*" || otherTE.fields[1].Value != "direct" {
			t.Fatalf("unrelated server toolExposure order/contents corrupted: %#v\nraw:\n%s", otherTE.fields, string(raw))
		}

		treedbRaw, _ := servers.get("treedb")
		treedbTE := func() *orderedJSONObject {
			v, _ := treedbRaw.(*orderedJSONObject).get("toolExposure")
			return v.(*orderedJSONObject)
		}()
		if len(treedbTE.fields) != 2 ||
			treedbTE.fields[0].Key != "memory_*" || treedbTE.fields[0].Value != "hidden" ||
			treedbTE.fields[1].Key != "*" || treedbTE.fields[1].Value != "codemode" {
			t.Fatalf("treedb toolExposure order/contents corrupted (expected no defaults overriding *): %#v\nraw:\n%s", treedbTE.fields, string(raw))
		}

		// Also verify raw JSON text ordering directly (independent of decodeOrderedJSONObject).
		rawStr := string(raw)
		idxDelete := strings.Index(rawStr, `"delete_*"`)
		idxOtherStar := strings.Index(rawStr[idxDelete:], `"*"`)
		if idxDelete < 0 || idxOtherStar < 0 {
			t.Fatalf("expected delete_* before * in raw mcp.json:\n%s", rawStr)
		}
		idxMem := strings.Index(rawStr, `"memory_*"`)
		idxTreedbStar := strings.Index(rawStr[idxMem:], `"*"`)
		if idxMem < 0 || idxTreedbStar < 0 {
			t.Fatalf("expected memory_* before * in raw mcp.json:\n%s", rawStr)
		}
	})

	t.Run("strip_url_credentials_query_and_fragment_from_agents_md", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("PI_CODING_AGENT_DIR", "")
		t.Setenv("PATH", t.TempDir())

		const fullURL = "https://alice:s3cr3t@example.org:7337/mcp?token=topsecret#frag"
		if err := runSetup([]string{"--client", "pi", "--url", fullURL, "--no-skills"}); err != nil {
			t.Fatalf("runSetup with credentialed URL failed: %v", err)
		}

		// mcp.json retains the complete URL verbatim.
		rawMCP, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "mcp.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(rawMCP, &cfg); err != nil {
			t.Fatal(err)
		}
		treedb := cfg["mcpServers"].(map[string]any)["treedb"].(map[string]any)
		if treedb["url"] != fullURL {
			t.Fatalf("mcp.json url = %v, want %q", treedb["url"], fullURL)
		}

		// AGENTS.md must contain only the sanitized URL and NEVER leak userinfo, query, or fragment.
		agentsRaw, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "AGENTS.md"))
		if err != nil {
			t.Fatal(err)
		}
		agentsStr := string(agentsRaw)
		if !strings.Contains(agentsStr, "https://example.org:7337/mcp") {
			t.Fatalf("AGENTS.md missing sanitized URL https://example.org:7337/mcp:\n%s", agentsStr)
		}
		for _, secret := range []string{"alice", "s3cr3t", "token=topsecret", "frag"} {
			if strings.Contains(agentsStr, secret) {
				t.Fatalf("AGENTS.md leaked %q from --url:\n%s", secret, agentsStr)
			}
		}
	})
}

func TestBridgeSetupOptions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, raw := range []string{"", "https://example.org", "https://u:p@example.org/mcp", "https://example.org/mcp?token=test", "file:///mcp"} {
		if err := runSetup([]string{"--client", "codex", "--codex-bridge", "--url", raw, "--dry-run"}); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, args := range [][]string{{"--client", "codex", "--codex-bridge", "--url", "https://example.org/mcp", "--dry-run"}, {"--client", "codex", "--remove-codex-bridge", "--dry-run"}} {
		if err := runSetup(args); err != nil {
			t.Fatal(err)
		}
	}
	if files, err := os.ReadDir(home); err != nil || len(files) > 0 {
		t.Fatalf("dry run wrote files: %v %v", files, err)
	}
}
