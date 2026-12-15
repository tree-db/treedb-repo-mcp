package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunSetupAllClientsIdempotentAndPreservesExisting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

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

	// 4. Verify bundled skills installed for claude, codex, antigravity, and Cursor rule created.
	for _, skillDir := range []string{
		filepath.Join(home, ".gemini", "skills"),
		filepath.Join(home, ".codex", "skills"),
		filepath.Join(home, ".claude", "skills"),
	} {
		for _, sname := range []string{"treedb-repo-mcp-search", "treedb-agent-memory", "treedb-doc-corpus", "treedb-code-review"} {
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
