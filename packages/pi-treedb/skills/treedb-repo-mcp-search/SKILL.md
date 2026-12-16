---
name: treedb-repo-mcp-search
description: "Use the local or shared treedb-repo-mcp server FIRST before running slow recursive grep/rg scans or GitHub API pagination. Covers list_repos/register_repo, canonical repo alias routing, AST find_symbol(defs_only=true), code_graph(callers|callees|blast_radius|call_path), passage-mode search_code, Block-Max WAND phrase_search, commit-pinned ref='HEAD' verification, and TreeDB-indexed list_github_open / search_github."
---
<!-- treedb-managed-skill: v1 -->

# TreeDB Code Search & AST Call-Graph Playbook

Use `treedb` MCP tools **first** whenever navigating, debugging, or researching any registered or GitHub repository instead of running broad recursive `grep`/`rg` loops, reading whole files, or paginating the GitHub API.

## 3-Step Token-Efficient Workflow (Follow Automatically)

1. **Check mounted repositories (`list_repos`) & canonical repo routing:**
   - Call `list_repos` first. If a needed GitHub repository is not mounted yet, call `register_repo(github_repo="owner/repo", pinned=false, wait_lexical_sec=15)` so lexical and AST symbol search are ready in seconds (unused unpinned repos auto-evict after 14 days).
   - Passing a registered repo alias or unambiguous short name in `repo` automatically routes and normalizes to the canonical `owner/repo` across search, memory, and coordination tools.
2. **Step 1 — Discover & Graph in Parallel (compact unique-file payloads):**
   - Call `find_symbol(name=...|names=[...], defs_only=true, include_body=true, top_k=8)` to locate exact definitions with inline source bodies in one hop (inline bodies are truncated to 45 lines and attached for the top 4 hits — use `get_file_context` for full source or hits beyond the top 4; `caller_files` is attached only on unpinned single-repo calls, so in Pi where workspace calls auto-pin `ref="HEAD"`, use `code_graph` below for caller discovery).
   - Call `code_graph(symbols=[...], mode="call_tree", path_prefix=...)` (or `mode="summary"|"callers"|"callees"|"blast_radius"|"call_path"`) to trace BOTH 2-hop upstream callers and 2-hop downstream callees with resolved `Receiver.Method` targets in one call.
   - Call `phrase_search(phrase=...|phrases=[...], response_mode="locations", top_k=20)` and `search_code(query=..., response_mode="locations", top_k=12)` for compact unique-file discovery, or omit `query` and pass `search_code(path_prefix=..., path_glob="*pat1*,*pat2*", exclude_tests=true)` for fast TreeDB B-tree prefix/glob file listing without shell `find`/`rg --files`.
3. **Step 2 — Batch File Outlines & Targeted Reads (`find_symbol(paths=[...])` + `get_file_context(paths=[...])`):**
   - Call `find_symbol(paths=[...])` on candidate files to get complete AST symbol outlines (`QualifiedName`, `kind`, `start_line..end_line`, `sig`) in one call without reading whole files.
   - Then batch only the needed line spans into **one** `get_file_context(paths=[{"path": "...", "start_line": ..., "end_line": ...}, ...])` call (~60–100 lines per window).
4. **Step 3 — Verify & Stop (plus Commit-Pinned `ref` & GitHub):**
   - Conclude as soon as target files, symbols, and call chains are verified.
   - Pass `ref="HEAD"` (or any commit SHA, branch, or tag) whenever verifying claims against a specific commit or unindexed feature branch.
   - For GitHub issue/PR queues, prefer **`list_github_open(repo=..., state="open", scope="all"|"issues"|"prs", exclude_bots=true, max_age_sec=...)`** to list directly from TreeDB secondary indexes (with optional single-flight read-through refresh via `max_age_sec`) without `gh` CLI pagination.
   - For filtered GitHub queries (`search_github`, `get_github_thread`), always pass `exclude_bots=true`; `search_github` also supports omitting `query` when filtering issues/PRs by `state`, `scope`, `label`, `author`, `exclude_bots`, `number_min`/`number_max`, or `updated_after`/`updated_before`.

## When NOT to Use a Remote MCP Server

- Do not rely on a **remote/shared** MCP server for uncommitted local working-tree edits, untracked files, or unpushed commits (remote mirrors only index pushed commits), or for exact lines of a single local file you already have open for editing — read the local file directly (a local stdio `treedb-repo-mcp` daemon with `fsnotify` indexes live local edits automatically).

## Pairing with Agent Memory & Multi-Agent Coordination

- Pair this search playbook with the **`treedb-agent-memory`** skill (`memory_pack`, `memory_retain`, issue/incident-scoped `memory_handoff` → `memory_pack`, plus multi-agent `agent_activity`, `agent_message`, and optional heartbeat `agent_lease`) so multi-step investigations compact cleanly and parallel agents avoid duplicate or colliding edits.

## Pi `codemode` Tip

When invoking `mcp__treedb__*` tools from Pi's `codemode` sandbox, scripts run inside an async QuickJS function where top-level `await` and `return` work directly, and MCP calls resolve to a `CallToolResult` (`{ content, structuredContent, isError }`). Parse JSON payloads with `JSON.parse(r.content[0].text)` and filter before returning:

```js
const r = await tools.mcp__treedb__find_symbol({ names: ["Open", "Close"], defs_only: true });
const data = JSON.parse(r.content[0].text);
return data.hits?.map((h) => `${h.path}:${h.start_line} ${h.qualified_name ?? h.name}`);
```
