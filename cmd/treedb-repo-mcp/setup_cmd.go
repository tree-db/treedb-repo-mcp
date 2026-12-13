package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/skills"
)

const (
	setupDirectiveHeader = "## TreeDB MCP Search & Memory Directive"
	setupDirectiveStart  = "<!-- treedb-directive:start -->"
	setupDirectiveEnd    = "<!-- treedb-directive:end -->"
)

func buildSetupDirective(httpURL string) string {
	return buildIDEDirective("", httpURL)
}

func buildIDEDirective(client, httpURL string) string {
	endpointNote := "the local `treedb` MCP server"
	if strings.TrimSpace(httpURL) != "" {
		endpointNote = fmt.Sprintf("the `treedb` MCP server (`%s`)", strings.TrimSpace(httpURL))
	}
	agentIDExamples := "`agy-wave5-coordinator`, `codex-es-compat`, `claude-dashboard-ui`, `cursor-vlog-gc`"
	switch strings.ToLower(strings.TrimSpace(client)) {
	case "cursor":
		agentIDExamples = "`cursor-<repo-or-feature>` (e.g. `cursor-vlog-gc`)"
	case "claude":
		agentIDExamples = "`claude-<repo-or-feature>` (e.g. `claude-dashboard-ui`)"
	case "codex":
		agentIDExamples = "`codex-<repo-or-feature>` (e.g. `codex-es-compat`)"
	}
	return setupDirectiveStart + "\n" +
		setupDirectiveHeader + "\n\n" +
		"- For ANY registered or GitHub repository, **prefer " + endpointNote + "** BEFORE running slow recursive local `grep`/`rg` scans or GitHub API pagination.\n" +
		"- Start by calling `list_repos` (and `register_repo(github_repo=\"owner/repo\", pinned=false, wait_lexical_sec=15)` if a needed GitHub repo is not mounted).\n" +
		"- Follow the 3-Step workflow: (1 — Discover & Graph) `find_symbol(defs_only=true, include_body=true)`, `code_graph(symbols=[...], mode=\"call_tree\", path_prefix=...)` for 2-hop upstream callers + downstream callees with resolved `Receiver.Method` targets, and `phrase_search(response_mode=\"locations\", top_k=20)` / `search_code(response_mode=\"locations\", top_k=12)` for unique-file discovery; (2 — Batch Outlines & Reads) `find_symbol(paths=[...])` for complete AST file outlines without reading whole files, then one batched `get_file_context(paths=[{\"path\":...,\"start_line\":...,\"end_line\":...}])` call; (3 — GitHub & Commit Verification) `search_github(exclude_bots=true)` + `get_github_thread` and `ref=\"HEAD\"` for commit-exact verification.\n" +
		"- **When NOT to use remote MCP:** Do not rely on a remote/shared MCP server for uncommitted local working-tree edits, untracked files, or unpushed commits (remote mirrors only index pushed git commits) or for reading exact lines of a single local file you already have open for editing — use local file reads directly (or run a local stdio daemon with `fsnotify` for live dirty-tree indexing).\n" +
		"- Use embedded Agentic Memory the right way: call `memory_pack` at task start, `memory_retain` (with `linked_paths`/`linked_symbols`) for timeless repo invariants/decisions (verify `[STALE CODE]` warnings against `HEAD`), and scope active bug/incident handoffs (`memory_handoff` → `memory_pack`) to the current branch or `namespace=\"incident:<id>\"` when compacting context or handing off to a subagent (never leak transient fault state across unrelated incidents).\n" +
		"- **Peer Overlap Handshake & Live Presence (mandatory at task start):** Always use a distinct, descriptive `agent_id` (" + agentIDExamples + " — never generic `agent`, `claude`, or `codex`). Call `agent_activity(limit=20)` first and inspect active peers' descriptions and owned paths; if any peer might overlap on repo, files, or roadmap, send a direct `agent_message` asking for (a) non-overlap confirmation and (b) quick feedback on your tentative plan before editing. Call `register_turn(status=\"working\", summary=\"Goal: ... | Repos: ... | Owned Paths: ... | Non-Overlap: ...\")` once at task start (and `status=\"done\"|\"idle\"|\"blocked\"|\"failed\"` at task end) so `/dashboard` renders your structured plan cleanly; use optional `agent_lease` (`acquire`/`heartbeat`/`release`/`override`) for shared-file claims.\n" +
		"- **Hardware Compute Leasing & Trace Search:** Before heavy builds, `-race` tests, or benchmarks, call `compute_lease(action=\"acquire\", agent_id=<id>, auto_pick=true, workload=\"go-test-race\"|\"go-build\"|\"bench\", repo=<owner/repo>, reason=...)`, run on the assigned host with `recommended_go_p`, and call `compute_lease(action=\"release\", lease_id=...)` when done. Use `search_traces(q=...)` and `get_trace(trace_id=..., op_name=\"chat\", tail=5)` to inspect peer agent sessions without blowing up context. When defining/spawning subagents, enable MCP tool access (`EnableMCPTools=true`) and pass their assigned remote host or `treedb` MCP instructions explicitly.\n" +
		setupDirectiveEnd + "\n"
}

func buildCursorRuleTemplate(httpURL string) string {
	return "---\ndescription: TreeDB MCP commit-exact code search, AST call graph, scoped agent memory, and peer overlap handshake\nalwaysApply: true\n---\n\n" + buildIDEDirective("cursor", httpURL)
}

func emitIDETemplates(dir, httpURL string, dryRun bool) error {
	cursorPath := filepath.Join(dir, ".cursor", "rules", "treedb.mdc")
	if _, err := os.Stat(cursorPath); os.IsNotExist(err) {
		if err := ensureCursorRuleContent(cursorPath, buildCursorRuleTemplate(httpURL), dryRun); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		if err := ensureDirectiveFile(cursorPath, buildIDEDirective("cursor", httpURL), dryRun); err != nil {
			return err
		}
	}
	if err := ensureDirectiveFile(filepath.Join(dir, "CLAUDE.md"), buildIDEDirective("claude", httpURL), dryRun); err != nil {
		return err
	}
	if err := ensureDirectiveFile(filepath.Join(dir, "AGENTS.md"), buildIDEDirective("codex", httpURL), dryRun); err != nil {
		return err
	}
	return nil
}

func runSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	clientSel := fs.String("client", "auto", "Target client(s): auto, all, antigravity, codex, claude, cursor (comma-separated allowed)")
	httpURL := fs.String("url", "", "Optional Streamable HTTP MCP URL (e.g. http://192.168.0.185:7337/mcp); omit for local stdio auto-start")
	cfgPath := fs.String("config", "~/.config/treedb-mcp/repos.toml", "Multi-repo registry path passed to stdio `treedb-repo-mcp mcp --config`")
	noDirective := fs.Bool("no-directive", false, "Skip adding the TreeDB MCP directive to GEMINI.md / AGENTS.md / CLAUDE.md / Cursor rules")
	noSkills := fs.Bool("no-skills", false, "Skip installing bundled treedb-repo-mcp-search, treedb-agent-memory & treedb-doc-corpus skills")
	forceSkills := fs.Bool("force-skills", false, "Overwrite existing user-customized SKILL.md files with bundled TreeDB skills")
	emitTemplatesDir := fs.String("emit-templates", "", "Emit drop-in IDE rule templates (.cursor/rules/treedb.mdc, CLAUDE.md, AGENTS.md) into <dir>")
	emitOTLP := fs.Bool("emit-otlp", false, "Non-destructively configure OTLP trace/log export for Claude Code (~/.claude/settings.json) and Codex CLI (~/.codex/config.toml)")
	otlpLogPrompts := fs.Bool("otlp-log-prompts", false, "When used with --emit-otlp, also enable prompt capture (OTEL_LOG_USER_PROMPTS=1 for Claude Code, log_user_prompt = true for Codex CLI)")
	dryRun := fs.Bool("dry-run", false, "Print planned configuration changes without writing files")
	if err := fs.Parse(args); err != nil {
		return err
	}

	clientExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "client" {
			clientExplicit = true
		}
	})

	url := strings.TrimSpace(*httpURL)
	if emitDir := strings.TrimSpace(*emitTemplatesDir); emitDir != "" {
		resolvedEmitDir := config.ExpandHomePath(emitDir)
		if err := emitIDETemplates(resolvedEmitDir, url, *dryRun); err != nil {
			return err
		}
		if !clientExplicit {
			if *dryRun {
				fmt.Printf("Dry run complete: would emit TreeDB IDE rule templates into %s (no files modified)\n", resolvedEmitDir)
			} else {
				fmt.Printf("Emitted TreeDB IDE rule templates into %s (.cursor/rules/treedb.mdc, CLAUDE.md, AGENTS.md)\n", resolvedEmitDir)
			}
			return nil
		}
	}

	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return fmt.Errorf("resolve home directory: %w", err)
	}

	clients, err := resolveSetupClients(home, *clientSel)
	if err != nil {
		return err
	}

	regArg := strings.TrimSpace(*cfgPath)
	if regArg == "" {
		regArg = "~/.config/treedb-mcp/repos.toml"
	}
	directive := buildSetupDirective(url)

	for _, c := range clients {
		switch c {
		case "antigravity":
			p := filepath.Join(home, ".gemini", "config", "mcp_config.json")
			entry := jsonMCPEntry(url, regArg, false)
			if err := upsertJSONMCPServer(p, "treedb", entry, *dryRun); err != nil {
				return err
			}
			if !*noDirective {
				if err := ensureDirectiveFile(filepath.Join(home, ".gemini", "GEMINI.md"), directive, *dryRun); err != nil {
					return err
				}
			}
			if !*noSkills {
				if err := installBundledSkills(filepath.Join(home, ".gemini", "skills"), *forceSkills, *dryRun); err != nil {
					return err
				}
			}
		case "codex":
			p := filepath.Join(home, ".codex", "config.toml")
			if *emitOTLP {
				if raw, err := os.ReadFile(p); err == nil {
					if err := validateCodexTOML(string(raw)); err != nil {
						return fmt.Errorf("malformed Codex config %s: %w (fix or back up the file before re-running --emit-otlp)", p, err)
					}
				} else if !os.IsNotExist(err) {
					return err
				}
			}
			if err := upsertCodexTOMLMCP(p, url, regArg, *dryRun); err != nil {
				return err
			}
			if *emitOTLP {
				if err := upsertCodexTOMLOTLP(p, resolveOTLPBaseURL(url), *otlpLogPrompts, *dryRun); err != nil {
					return err
				}
			}
			if !*noDirective {
				if err := ensureDirectiveFile(filepath.Join(home, ".codex", "AGENTS.md"), directive, *dryRun); err != nil {
					return err
				}
			}
			if !*noSkills {
				if err := installBundledSkills(filepath.Join(home, ".codex", "skills"), *forceSkills, *dryRun); err != nil {
					return err
				}
			}
		case "claude":
			p := filepath.Join(home, ".claude.json")
			entry := jsonMCPEntry(url, regArg, true)
			if *emitOTLP {
				settingsPath := filepath.Join(home, ".claude", "settings.json")
				if err := upsertClaudeOTLPSettings(settingsPath, resolveOTLPBaseURL(url), *otlpLogPrompts, *dryRun); err != nil {
					return err
				}
			}
			if err := upsertJSONMCPServer(p, "treedb", entry, *dryRun); err != nil {
				return err
			}
			if !*noDirective {
				if err := ensureDirectiveFile(filepath.Join(home, ".claude", "CLAUDE.md"), directive, *dryRun); err != nil {
					return err
				}
			}
			if !*noSkills {
				if err := installBundledSkills(filepath.Join(home, ".claude", "skills"), *forceSkills, *dryRun); err != nil {
					return err
				}
			}
		case "cursor":
			p := filepath.Join(home, ".cursor", "mcp.json")
			entry := jsonMCPEntry(url, regArg, false)
			if err := upsertJSONMCPServer(p, "treedb", entry, *dryRun); err != nil {
				return err
			}
			if !*noDirective {
				if err := ensureCursorRuleFile(filepath.Join(home, ".cursor", "rules", "treedb.mdc"), directive, *dryRun); err != nil {
					return err
				}
			}
		}
	}

	if *dryRun {
		fmt.Printf("Dry run complete for client(s): %s (no files modified)\n", strings.Join(clients, ", "))
	} else {
		fmt.Printf("Configured TreeDB MCP for client(s): %s\n", strings.Join(clients, ", "))
		if url == "" {
			resolvedReg := config.ExpandHomePath(regArg)
			if _, err := os.Stat(resolvedReg); os.IsNotExist(err) {
				fmt.Printf("Next step: register a repository with `treedb-repo-mcp repo add \"$(pwd)\"`\n")
			}
		}
	}
	return nil
}

func resolveSetupClients(home, raw string) ([]string, error) {
	sel := strings.ToLower(strings.TrimSpace(raw))
	if sel == "" || sel == "auto" {
		var detected []string
		if pathExists(filepath.Join(home, ".gemini")) {
			detected = append(detected, "antigravity")
		}
		if pathExists(filepath.Join(home, ".codex")) {
			detected = append(detected, "codex")
		}
		if pathExists(filepath.Join(home, ".claude")) || pathExists(filepath.Join(home, ".claude.json")) {
			detected = append(detected, "claude")
		}
		if pathExists(filepath.Join(home, ".cursor")) {
			detected = append(detected, "cursor")
		}
		if len(detected) == 0 {
			detected = []string{"antigravity"}
		}
		return detected, nil
	}
	if sel == "all" {
		return []string{"antigravity", "codex", "claude", "cursor"}, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, tok := range strings.Split(sel, ",") {
		c := strings.ToLower(strings.TrimSpace(tok))
		if c == "agy" {
			c = "antigravity"
		}
		switch c {
		case "antigravity", "codex", "claude", "cursor":
			if !seen[c] {
				seen[c] = true
				out = append(out, c)
			}
		default:
			return nil, fmt.Errorf("unsupported --client %q (want auto, all, antigravity, codex, claude, cursor)", tok)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no valid --client specified")
	}
	return out, nil
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func jsonMCPEntry(httpURL, cfgPath string, claudeHTTPType bool) map[string]any {
	if httpURL != "" {
		m := map[string]any{"url": httpURL}
		if claudeHTTPType {
			m["type"] = "http"
		}
		return m
	}
	return map[string]any{
		"command": "treedb-repo-mcp",
		"args":    []string{"mcp", "--config", cfgPath},
	}
}

func upsertJSONMCPServer(path, serverName string, entry map[string]any, dryRun bool) error {
	if dryRun {
		fmt.Printf("[dry-run] upsert mcpServers.%s in %s\n", serverName, path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	root := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		parsed, err := jsoncodec.DecodeMap(raw)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		if parsed != nil {
			root = parsed
		}
	}
	servers, ok := root["mcpServers"].(map[string]any)
	if !ok || servers == nil {
		servers = map[string]any{}
		root["mcpServers"] = servers
	}
	servers[serverName] = entry
	out, err := jsoncodec.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return err
	}
	fmt.Printf("  updated %s (mcpServers.%s)\n", path, serverName)
	return nil
}

func upsertCodexTOMLMCP(path, httpURL, cfgPath string, dryRun bool) error {
	if dryRun {
		fmt.Printf("[dry-run] ensure [mcp_servers.treedb] in %s\n", path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	existing := ""
	if raw, err := os.ReadFile(path); err == nil {
		existing = string(raw)
	}
	var block string
	if httpURL != "" {
		block = fmt.Sprintf("[mcp_servers.treedb]\nurl = %q\n", httpURL)
	} else {
		block = fmt.Sprintf("[mcp_servers.treedb]\ncommand = \"treedb-repo-mcp\"\nargs = [\"mcp\", \"--config\", %q]\n", cfgPath)
	}
	if strings.Contains(existing, "[mcp_servers.treedb]") {
		// Replace existing [mcp_servers.treedb] section cleanly up to next [section] or EOF.
		lines := strings.Split(existing, "\n")
		var out []string
		skipping := false
		replaced := false
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "[mcp_servers.treedb]" {
				skipping = true
				if !replaced {
					out = append(out, strings.TrimRight(block, "\n"))
					replaced = true
				}
				continue
			}
			if skipping && strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
				skipping = false
			}
			if !skipping {
				out = append(out, line)
			}
		}
		updated := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
		if err := writeFileAtomic(path, []byte(updated), 0o600); err != nil {
			return err
		}
		fmt.Printf("  updated %s ([mcp_servers.treedb])\n", path)
		return nil
	}
	sep := ""
	if strings.TrimSpace(existing) != "" {
		sep = "\n\n"
	}
	updated := strings.TrimRight(existing, "\n") + sep + block
	if err := writeFileAtomic(path, []byte(updated), 0o600); err != nil {
		return err
	}
	fmt.Printf("  added [mcp_servers.treedb] to %s\n", path)
	return nil
}

func installBundledSkills(skillsDir string, force, dryRun bool) error {
	bundled := skills.BundledSkills()
	names := make([]string, 0, len(bundled))
	for name := range bundled {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		dst := filepath.Join(skillsDir, name, "SKILL.md")
		content := bundled[name]
		if existing, err := os.ReadFile(dst); err == nil {
			if !force && !strings.Contains(string(existing), skills.ManagedSkillMarker) {
				if dryRun {
					fmt.Printf("[dry-run] preserve custom skill %s (pass --force-skills to overwrite)\n", dst)
				} else {
					fmt.Printf("  preserved custom skill %s (pass --force-skills to overwrite)\n", dst)
				}
				continue
			}
			if string(existing) == content {
				continue
			}
		}
		if dryRun {
			fmt.Printf("[dry-run] install skill %s -> %s\n", name, dst)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			return err
		}
		fmt.Printf("  installed skill %s -> %s\n", name, dst)
	}
	return nil
}

func ensureCursorRuleFile(path, directive string, dryRun bool) error {
	content := "---\ndescription: TreeDB MCP commit-exact code search, AST call graph, scoped agent memory, and peer overlap handshake\nalwaysApply: true\n---\n\n" + directive
	return ensureCursorRuleContent(path, content, dryRun)
}

func ensureCursorRuleContent(path, content string, dryRun bool) error {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == content {
		return nil
	}
	if dryRun {
		fmt.Printf("[dry-run] write Cursor rule %s\n", path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return err
	}
	fmt.Printf("  wrote Cursor rule %s\n", path)
	return nil
}

func ensureDirectiveFile(path, directive string, dryRun bool) error {
	existing := ""
	if raw, err := os.ReadFile(path); err == nil {
		existing = string(raw)
	}
	// Preserve custom multi-repo fleet directives verbatim.
	if strings.Contains(existing, "## TreeDB Multi-Repo MCP & Agentic Memory Directive") {
		if dryRun {
			fmt.Printf("[dry-run] custom fleet directive already present in %s\n", path)
		} else {
			fmt.Printf("  custom fleet directive already present in %s\n", path)
		}
		return nil
	}
	// Idempotently replace managed directive block (with or without explicit markers).
	if sIdx := strings.Index(existing, setupDirectiveStart); sIdx >= 0 {
		if eIdx := strings.Index(existing[sIdx:], setupDirectiveEnd); eIdx >= 0 {
			endPos := sIdx + eIdx + len(setupDirectiveEnd)
			if endPos < len(existing) && existing[endPos] == '\n' {
				endPos++
			}
			updated := existing[:sIdx] + directive + existing[endPos:]
			if updated == existing {
				return nil
			}
			if dryRun {
				fmt.Printf("[dry-run] update TreeDB directive in %s\n", path)
				return nil
			}
			if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
				return err
			}
			fmt.Printf("  updated TreeDB directive in %s\n", path)
			return nil
		}
	}
	if hIdx := strings.Index(existing, setupDirectiveHeader); hIdx >= 0 {
		rest := existing[hIdx+len(setupDirectiveHeader):]
		endPos := len(existing)
		if nextH := strings.Index(rest, "\n## "); nextH >= 0 {
			endPos = hIdx + len(setupDirectiveHeader) + nextH + 1
		}
		updated := existing[:hIdx] + directive + existing[endPos:]
		if dryRun {
			fmt.Printf("[dry-run] upgrade legacy TreeDB directive in %s\n", path)
			return nil
		}
		if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
			return err
		}
		fmt.Printf("  upgraded legacy TreeDB directive in %s\n", path)
		return nil
	}
	if dryRun {
		fmt.Printf("[dry-run] append TreeDB directive to %s\n", path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	sep := ""
	if strings.TrimSpace(existing) != "" {
		sep = "\n\n"
	}
	updated := strings.TrimRight(existing, "\n") + sep + directive
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		return err
	}
	fmt.Printf("  added TreeDB directive to %s\n", path)
	return nil
}

func resolveOTLPBaseURL(httpURL string) string {
	u := strings.TrimSpace(httpURL)
	if u == "" {
		return "http://127.0.0.1:7337"
	}
	u = strings.TrimRight(u, "/")
	u = strings.TrimSuffix(u, "/mcp")
	return strings.TrimRight(u, "/")
}

func writeFileAtomic(path string, data []byte, defaultPerm os.FileMode) error {
	perm := defaultPerm
	if perm == 0 {
		perm = 0o600
	}
	if fi, err := os.Stat(path); err == nil {
		perm = fi.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".treedb-setup-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func upsertClaudeOTLPSettings(path, otlpBase string, logPrompts, dryRun bool) error {
	root := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil {
		if strings.TrimSpace(string(raw)) != "" {
			parsed, pErr := jsoncodec.DecodeMap(raw)
			if pErr != nil {
				return fmt.Errorf("malformed Claude settings %s: %w (fix or back up the file before re-running --emit-otlp)", path, pErr)
			}
			if parsed != nil {
				root = parsed
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	var envMap map[string]any
	if existingEnv, exists := root["env"]; exists && existingEnv != nil {
		m, ok := existingEnv.(map[string]any)
		if !ok {
			return fmt.Errorf("malformed Claude settings %s: \"env\" must be a JSON object, got %T (fix or back up the file before re-running --emit-otlp)", path, existingEnv)
		}
		envMap = m
	} else {
		envMap = map[string]any{}
		root["env"] = envMap
	}

	if envMap["OTEL_EXPORTER_OTLP_ENDPOINT"] == otlpBase &&
		envMap["OTEL_EXPORTER_OTLP_PROTOCOL"] == "http/protobuf" &&
		envMap["OTEL_LOGS_EXPORTER"] == "otlp" &&
		envMap["CLAUDE_CODE_ENABLE_TELEMETRY"] == "1" &&
		(!logPrompts || envMap["OTEL_LOG_USER_PROMPTS"] == "1") {
		if dryRun {
			fmt.Printf("[dry-run] Claude OTLP env already up to date in %s\n", path)
		}
		return nil
	}
	if dryRun {
		fmt.Printf("[dry-run] merge Claude OTLP env (OTEL_EXPORTER_OTLP_ENDPOINT=%s) in %s\n", otlpBase, path)
		return nil
	}

	envMap["OTEL_EXPORTER_OTLP_ENDPOINT"] = otlpBase
	envMap["OTEL_EXPORTER_OTLP_PROTOCOL"] = "http/protobuf"
	envMap["OTEL_LOGS_EXPORTER"] = "otlp"
	envMap["CLAUDE_CODE_ENABLE_TELEMETRY"] = "1"
	if logPrompts {
		envMap["OTEL_LOG_USER_PROMPTS"] = "1"
	}

	out, err := jsoncodec.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := writeFileAtomic(path, out, 0o600); err != nil {
		return err
	}
	fmt.Printf("  updated %s (Claude OTLP env -> %s)\n", path, otlpBase)
	return nil
}

type tomlLineScanner struct {
	inMultilineDouble bool
	inMultilineSingle bool
	bracketDepth      int
	braceDepth        int
}

type tomlScannedLine struct {
	startedInMultiline bool
	startedDepth       int
	clean              string
	closedMultiline    bool
}

func (s *tomlLineScanner) scanLine(line string) (tomlScannedLine, error) {
	line = strings.TrimSuffix(line, "\r")
	res := tomlScannedLine{
		startedInMultiline: s.inMultilineDouble || s.inMultilineSingle,
		startedDepth:       s.bracketDepth + s.braceDepth,
	}
	var b strings.Builder
	inDouble := false
	inSingle := false
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]
		if s.inMultilineDouble {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' && i+2 < len(line) && line[i+1] == '"' && line[i+2] == '"' {
				run := 3
				for i+run < len(line) && line[i+run] == '"' {
					run++
				}
				if run > 5 {
					return res, fmt.Errorf("too many consecutive quotes in multiline basic string")
				}
				s.inMultilineDouble = false
				if !res.startedInMultiline {
					b.WriteString(`"""`)
				} else {
					res.closedMultiline = true
				}
				i += run - 1
			}
			continue
		}
		if s.inMultilineSingle {
			if c == '\'' && i+2 < len(line) && line[i+1] == '\'' && line[i+2] == '\'' {
				run := 3
				for i+run < len(line) && line[i+run] == '\'' {
					run++
				}
				if run > 5 {
					return res, fmt.Errorf("too many consecutive quotes in multiline literal string")
				}
				s.inMultilineSingle = false
				if !res.startedInMultiline {
					b.WriteString(`'''`)
				} else {
					res.closedMultiline = true
				}
				i += run - 1
			}
			continue
		}
		if inDouble {
			b.WriteByte(c)
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			b.WriteByte(c)
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '#':
			res.clean = b.String()
			return res, nil
		case '"':
			if i+2 < len(line) && line[i+1] == '"' && line[i+2] == '"' {
				s.inMultilineDouble = true
				b.WriteString(`"""`)
				i += 2
				continue
			}
			inDouble = true
			b.WriteByte(c)
		case '\'':
			if i+2 < len(line) && line[i+1] == '\'' && line[i+2] == '\'' {
				s.inMultilineSingle = true
				b.WriteString(`'''`)
				i += 2
				continue
			}
			inSingle = true
			b.WriteByte(c)
		case '[':
			s.bracketDepth++
			b.WriteByte(c)
		case ']':
			s.bracketDepth--
			if s.bracketDepth < 0 {
				return res, fmt.Errorf("unexpected ']'")
			}
			b.WriteByte(c)
		case '{':
			s.braceDepth++
			b.WriteByte(c)
		case '}':
			s.braceDepth--
			if s.braceDepth < 0 {
				return res, fmt.Errorf("unexpected '}'")
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	if inDouble || inSingle {
		return res, fmt.Errorf("unclosed string literal")
	}
	res.clean = b.String()
	return res, nil
}

func splitTOMLKeyPath(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty TOML key path")
	}
	var segs []string
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			return nil, fmt.Errorf("trailing '.' in TOML key path %q", raw)
		}
		var seg strings.Builder
		switch s[i] {
		case '"':
			i++
			escaped := false
			closed := false
			for i < len(s) {
				c := s[i]
				i++
				if escaped {
					seg.WriteByte(c)
					escaped = false
					continue
				}
				if c == '\\' {
					escaped = true
					continue
				}
				if c == '"' {
					closed = true
					break
				}
				seg.WriteByte(c)
			}
			if !closed {
				return nil, fmt.Errorf("unclosed quoted key in %q", raw)
			}
		case '\'':
			i++
			closed := false
			for i < len(s) {
				c := s[i]
				i++
				if c == '\'' {
					closed = true
					break
				}
				seg.WriteByte(c)
			}
			if !closed {
				return nil, fmt.Errorf("unclosed literal key in %q", raw)
			}
		default:
			start := i
			for i < len(s) && s[i] != '.' && s[i] != ' ' && s[i] != '\t' {
				c := s[i]
				if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
					return nil, fmt.Errorf("invalid bare key character %q in %q", c, raw)
				}
				i++
			}
			if i == start {
				return nil, fmt.Errorf("empty key segment in %q", raw)
			}
			seg.WriteString(s[start:i])
		}
		segs = append(segs, seg.String())
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i < len(s) {
			if s[i] != '.' {
				return nil, fmt.Errorf("expected '.' in TOML key path %q", raw)
			}
			i++
			if i >= len(s) {
				return nil, fmt.Errorf("trailing '.' in TOML key path %q", raw)
			}
		}
	}
	return segs, nil
}

func parseTOMLTableHeader(trimmed string) (segs []string, isArray bool, ok bool, err error) {
	if !strings.HasPrefix(trimmed, "[") {
		return nil, false, false, nil
	}
	if strings.HasPrefix(trimmed, "[[") {
		if !strings.HasSuffix(trimmed, "]]") {
			return nil, true, true, fmt.Errorf("malformed TOML array table header %q", trimmed)
		}
		inner := strings.TrimSpace(trimmed[2 : len(trimmed)-2])
		segs, err = splitTOMLKeyPath(inner)
		if err != nil {
			return nil, true, true, fmt.Errorf("malformed TOML array table header %q: %w", trimmed, err)
		}
		return segs, true, true, nil
	}
	if !strings.HasSuffix(trimmed, "]") {
		return nil, false, true, fmt.Errorf("malformed TOML table header %q", trimmed)
	}
	inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	segs, err = splitTOMLKeyPath(inner)
	if err != nil {
		return nil, false, true, fmt.Errorf("malformed TOML table header %q: %w", trimmed, err)
	}
	return segs, false, true, nil
}

func findTopLevelTOMLEquals(s string) int {
	inDouble := false
	inSingle := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '=':
			return i
		}
	}
	return -1
}

func canonicalTOMLPath(segs []string) string {
	return strings.Join(segs, "\x00")
}

func isOtelRootSection(segs []string) bool {
	return len(segs) == 1 && segs[0] == "otel"
}

func isConflictingOtelSubtable(segs []string) bool {
	return len(segs) >= 2 && segs[0] == "otel" && (segs[1] == "exporter" || segs[1] == "trace_exporter")
}

// validateCodexTOML performs strict structural validation of a Codex config.toml
// so malformed files fail closed without modification.
func validateCodexTOML(raw string) error {
	lines := strings.Split(raw, "\n")
	var scanner tomlLineScanner
	var currentTable []string
	currentScope := ""
	definedTables := make(map[string]bool)
	arrayCounts := make(map[string]int)
	scopeKeys := make(map[string]map[string]bool)
	assignedFullKeys := make(map[string]bool)

	for i, line := range lines {
		lineNo := i + 1
		scanned, err := scanner.scanLine(line)
		if err != nil {
			return fmt.Errorf("line %d: %w", lineNo, err)
		}
		trimmed := strings.TrimSpace(scanned.clean)
		if scanned.startedInMultiline {
			if scanned.startedDepth == 0 && scanned.closedMultiline && trimmed != "" {
				return fmt.Errorf("line %d: unexpected trailing content %q after multiline string", lineNo, trimmed)
			}
			continue
		}
		if trimmed == "" || scanned.startedDepth > 0 {
			continue
		}
		if segs, isArray, ok, hErr := parseTOMLTableHeader(trimmed); ok {
			if hErr != nil {
				return fmt.Errorf("line %d: %w", lineNo, hErr)
			}
			canon := canonicalTOMLPath(segs)
			if isArray {
				if definedTables[canon] {
					return fmt.Errorf("line %d: array table %s conflicts with existing table", lineNo, trimmed)
				}
				idx := arrayCounts[canon]
				arrayCounts[canon] = idx + 1
				currentTable = segs
				currentScope = fmt.Sprintf("%s#%d", canon, idx)
				continue
			}
			if definedTables[canon] {
				return fmt.Errorf("line %d: duplicate TOML table header %s", lineNo, trimmed)
			}
			for prefixLen := 1; prefixLen <= len(segs); prefixLen++ {
				prefix := canonicalTOMLPath(segs[:prefixLen])
				if assignedFullKeys[prefix] {
					return fmt.Errorf("line %d: TOML table %s conflicts with existing key %s", lineNo, trimmed, strings.Join(segs[:prefixLen], "."))
				}
			}
			definedTables[canon] = true
			currentTable = segs
			currentScope = canon
			continue
		}

		eqIdx := findTopLevelTOMLEquals(trimmed)
		if eqIdx <= 0 {
			return fmt.Errorf("line %d: expected key = value assignment, got %q", lineNo, trimmed)
		}
		keyRaw := strings.TrimSpace(trimmed[:eqIdx])
		val := strings.TrimSpace(trimmed[eqIdx+1:])
		if keyRaw == "" || val == "" {
			return fmt.Errorf("line %d: incomplete TOML assignment %q", lineNo, trimmed)
		}
		keySegs, kErr := splitTOMLKeyPath(keyRaw)
		if kErr != nil {
			return fmt.Errorf("line %d: %w", lineNo, kErr)
		}
		relCanon := canonicalTOMLPath(keySegs)
		if scopeKeys[currentScope] == nil {
			scopeKeys[currentScope] = make(map[string]bool)
		}
		if scopeKeys[currentScope][relCanon] {
			return fmt.Errorf("line %d: duplicate TOML key %q", lineNo, keyRaw)
		}
		scopeKeys[currentScope][relCanon] = true

		fullSegs := make([]string, 0, len(currentTable)+len(keySegs))
		fullSegs = append(fullSegs, currentTable...)
		fullSegs = append(fullSegs, keySegs...)
		fullCanon := canonicalTOMLPath(fullSegs)
		if !strings.Contains(currentScope, "#") {
			if definedTables[fullCanon] {
				return fmt.Errorf("line %d: TOML key %s conflicts with table [%s]", lineNo, strings.Join(fullSegs, "."), strings.Join(fullSegs, "."))
			}
			prefixWithSep := fullCanon + "\x00"
			for tbl := range definedTables {
				if strings.HasPrefix(tbl, prefixWithSep) {
					return fmt.Errorf("line %d: TOML key %s conflicts with subtable [%s]", lineNo, strings.Join(fullSegs, "."), strings.ReplaceAll(tbl, "\x00", "."))
				}
			}
			assignedFullKeys[fullCanon] = true
		}
	}
	if scanner.inMultilineDouble || scanner.inMultilineSingle {
		return fmt.Errorf("unclosed multiline string literal")
	}
	if scanner.bracketDepth != 0 || scanner.braceDepth != 0 {
		return fmt.Errorf("unclosed TOML delimiter (brackets=%d braces=%d)", scanner.bracketDepth, scanner.braceDepth)
	}
	return nil
}

func upsertCodexTOMLOTLP(path, otlpBase string, logPrompts, dryRun bool) error {
	existing := ""
	if raw, err := os.ReadFile(path); err == nil {
		existing = string(raw)
	} else if !os.IsNotExist(err) {
		return err
	}
	if strings.TrimSpace(existing) != "" {
		if err := validateCodexTOML(existing); err != nil {
			return fmt.Errorf("malformed Codex config %s: %w (fix or back up the file before re-running --emit-otlp)", path, err)
		}
	}

	exporterLine := fmt.Sprintf("exporter = { otlp-http = { endpoint = %q, protocol = \"json\" } }", otlpBase+"/v1/logs")
	traceExporterLine := fmt.Sprintf("trace_exporter = { otlp-http = { endpoint = %q, protocol = \"json\" } }", otlpBase+"/v1/traces")

	updated, err := mergeCodexTOMLOTLP(existing, exporterLine, traceExporterLine, logPrompts)
	if err != nil {
		return fmt.Errorf("failed to merge [otel] into Codex config %s: %w", path, err)
	}
	if err := validateCodexTOML(updated); err != nil {
		return fmt.Errorf("refusing to write invalid Codex config %s: %w", path, err)
	}

	if dryRun {
		fmt.Printf("[dry-run] ensure [otel] exporter (/v1/logs) and trace_exporter (/v1/traces) in %s\n", path)
		return nil
	}

	if updated == existing {
		return nil
	}
	if err := writeFileAtomic(path, []byte(updated), 0o600); err != nil {
		return err
	}
	fmt.Printf("  updated %s ([otel] -> %s/v1/logs & %s/v1/traces)\n", path, otlpBase, otlpBase)
	return nil
}

func mergeCodexTOMLOTLP(existing, exporterLine, traceExporterLine string, logPrompts bool) (string, error) {
	otelKeys := []string{exporterLine, traceExporterLine}
	if logPrompts {
		otelKeys = append(otelKeys, "log_user_prompt = true")
	}
	otelBlock := "[otel]\n" + strings.Join(otelKeys, "\n") + "\n"
	if strings.TrimSpace(existing) == "" {
		return otelBlock, nil
	}

	lines := strings.Split(existing, "\n")
	out := make([]string, 0, len(lines)+4)
	var scanner tomlLineScanner
	inOtel := false
	skipSection := false
	skipAssignment := false
	sawOtelSection := false
	wroteOtelKeys := false

	flushOtelKeys := func() {
		if wroteOtelKeys {
			return
		}
		// Keep any trailing blank lines after the inserted keys so section spacing stays clean.
		trailingBlanks := 0
		for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			out = out[:len(out)-1]
			trailingBlanks++
		}
		out = append(out, otelKeys...)
		for i := 0; i < trailingBlanks; i++ {
			out = append(out, "")
		}
		wroteOtelKeys = true
	}

	for _, line := range lines {
		scanned, err := scanner.scanLine(line)
		if err != nil {
			return "", err
		}
		if skipAssignment {
			if !scanner.inMultilineDouble && !scanner.inMultilineSingle && scanner.bracketDepth == 0 && scanner.braceDepth == 0 {
				skipAssignment = false
			}
			continue
		}
		if !scanned.startedInMultiline && scanned.startedDepth == 0 {
			trimmed := strings.TrimSpace(scanned.clean)
			if segs, isArray, ok, hErr := parseTOMLTableHeader(trimmed); ok {
				if hErr != nil {
					return "", hErr
				}
				if inOtel {
					flushOtelKeys()
					inOtel = false
				}
				if !isArray && isOtelRootSection(segs) {
					skipSection = false
					inOtel = true
					sawOtelSection = true
					out = append(out, line)
					continue
				}
				if isConflictingOtelSubtable(segs) {
					skipSection = true
					continue
				}
				skipSection = false
				out = append(out, line)
				continue
			}
			if skipSection {
				continue
			}
			if inOtel && trimmed != "" {
				if eq := findTopLevelTOMLEquals(trimmed); eq > 0 {
					keySegs, kErr := splitTOMLKeyPath(trimmed[:eq])
					if kErr == nil && len(keySegs) > 0 && (keySegs[0] == "exporter" || keySegs[0] == "trace_exporter" || (logPrompts && keySegs[0] == "log_user_prompt")) {
						if scanner.inMultilineDouble || scanner.inMultilineSingle || scanner.bracketDepth > 0 || scanner.braceDepth > 0 {
							skipAssignment = true
						}
						continue
					}
				}
			}
			if strings.TrimSpace(line) == "" && len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
				continue
			}
		}
		if skipSection {
			continue
		}
		out = append(out, line)
	}
	if inOtel {
		flushOtelKeys()
	}

	joined := strings.TrimRight(strings.Join(out, "\n"), "\n")
	if sawOtelSection {
		return joined + "\n", nil
	}
	if strings.TrimSpace(joined) == "" {
		return otelBlock, nil
	}
	return joined + "\n\n" + otelBlock, nil
}
