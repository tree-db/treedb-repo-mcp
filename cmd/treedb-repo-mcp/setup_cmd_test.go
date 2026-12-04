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
		for _, sname := range []string{"treedb-repo-mcp-search", "treedb-agent-memory", "treedb-doc-corpus"} {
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
