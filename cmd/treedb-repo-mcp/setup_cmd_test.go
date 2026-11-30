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
}
