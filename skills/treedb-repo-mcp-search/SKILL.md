---
name: treedb-repo-mcp-search
description: "Use the local or shared treedb-repo-mcp server FIRST before running slow recursive grep/rg scans or GitHub API pagination. Covers list_repos/register_repo, AST find_symbol(defs_only=true), code_graph(callers|callees|blast_radius|call_path), passage-mode search_code, Block-Max WAND phrase_search, commit-pinned ref='HEAD' verification, and GitHub issue/PR archaeology."
---
<!-- treedb-managed-skill: v1 -->

# TreeDB Code Search & AST Call-Graph Playbook

Use `treedb` MCP tools **first** whenever navigating, debugging, or researching any registered or GitHub repository instead of running broad recursive `grep`/`rg` loops, reading whole files, or paginating the GitHub API.

## Tool Order (Follow Automatically)

1. **Check mounted repositories (`list_repos`):**
   - Call `list_repos` first. If a needed GitHub repository is not mounted yet, call `register_repo(github_repo="owner/repo", pinned=false, wait_lexical_sec=15)` so lexical and AST symbol search are ready in seconds (unused unpinned repos auto-evict after 14 days).
2. **Jump straight to definitions (`find_symbol`):**
   - Call `find_symbol(name=..., defs_only=true, include_body=true)` to locate exact function, method, struct, class, or type definitions across Go, C, C++, Rust, Python, TypeScript, JavaScript, and Java without grepping test noise.
3. **Trace call chains and blast radius (`code_graph`):**
   - Call `code_graph(symbol=..., mode="summary"|"callers"|"callees"|"blast_radius"|"call_path", target=..., depth=2)` for sub-millisecond AST call-graph and impact traversal.
4. **Search passages and exact literals (`search_code`, `phrase_search`):**
   - Call `search_code(query=..., response_mode="passage")` for compact line-snapped code/doc excerpts.
   - Call `phrase_search(phrase=...)` for exact error strings, log templates, or multi-word literals (native Block-Max WAND positional search).
5. **Read only the lines you need (`get_file_context`):**
   - Call `get_file_context(path=..., start_line=..., end_line=...)` (or batch `paths=[...]`) to inspect only the relevant ~40–80 line window.
6. **Verify exact branch/commit state (`ref`):**
   - Pass `ref="HEAD"` (or any commit SHA, branch, or tag) whenever verifying claims against a specific commit or unindexed feature branch. TreeDB computes an in-memory `git diff-tree` + `git cat-file` overlay and proves `drift: false` (failing closed instead of serving stale code).
7. **GitHub issues, PRs, and reviews (`search_github`, `get_github_thread`):**
   - Always pass `exclude_bots=true` and reconstruct full discussion threads with `get_github_thread` before citing.

## When NOT to Use a Remote MCP Server

- Do not rely on a **remote/shared** MCP server for uncommitted local working-tree edits, untracked files, or unpushed commits (remote mirrors only index pushed commits), or for exact lines of a single local file you already have open for editing — read the local file directly (a local stdio `treedb-repo-mcp` daemon with `fsnotify` indexes live local edits automatically).

## Pairing with Agent Memory & Multi-Agent Coordination

- Pair this search playbook with the **`treedb-agent-memory`** skill (`memory_pack`, `memory_retain`, issue/incident-scoped `memory_handoff` → `memory_pack`, plus multi-agent `agent_activity`, `agent_message`, and optional heartbeat `agent_lease`) so multi-step investigations compact cleanly and parallel agents avoid duplicate or colliding edits.
