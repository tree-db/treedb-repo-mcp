# TreeDB Multi-Repo MCP Tool Reference

All 26 MCP tools exposed by `treedb-repo-mcp` over Streamable HTTP (`POST /mcp` + session-bound `GET /mcp` SSE push) and stdio. Every tool declares official MCP annotations (`readOnlyHint`, `destructiveHint`, `idempotentHint`, `openWorldHint`).

## Multi-Repo, Canonical Alias Routing & Commit Pinning

- **`repo`** (`string`): Target a single mounted repository (e.g. `"snissn/gomap"`). Registered repo aliases and unambiguous short names automatically resolve and normalize to canonical `owner/repo` across search, GitHub, memory, telemetry, and coordination tools. On multi-repo servers with `default_repo` configured, single-repo tools fall back to `default_repo` when omitted; pass `repo` explicitly for clarity.
- **`repos`** (`string[]`): Fan out search, GitHub listing, symbol, and memory queries across multiple mounted repositories in parallel.
- **`ref`** (`string`): Optional git commit SHA, branch, or `"HEAD"` for commit-exact fail-closed overlay search (`search`, `search_code`, `phrase_search`, `find_symbol`, `code_graph`, `get_file_context`, `memory_recall`, `memory_pack`).
- **Telemetry & Push Headers (HTTP)**: `Mcp-Session-Id`, `X-Agent-Id`, `X-Session-Id`, `X-Agent-Host` bind Streamable HTTP sessions (including `GET /mcp` SSE notifications) and attribute passive tool calls on `/dashboard`.

## Repository Lifecycle, Coordination & Telemetry Tools

1. **`list_repos`** — Returns `multi_repo`, `default_repo`, `repo_count`, `overall_health`, `backfill_queue`, and per-repo summaries (`head_sha`, `indexed_sha`, `lag_commits`, `files_indexed`, `symbol_count`, `disk_mib`, `pinned`, `auto_managed`, `idle_days`, `queries_24h`, `embedding_state`, `embedding_progress_pct`).
2. **`register_repo`** — Dynamically clones (or hydrates a published physical release pack) and mounts an arbitrary GitHub repo (`github_repo: "owner/repo"`) or local `path` (`aliases`, `include_extensions`, `pinned`, `disable_github`, `added_by`, `wait_lexical_sec`).
3. **`remove_repo`** — Unmounts a repo, stops its watchers/pollers, and optionally deletes its managed mirror + TreeDB data dir (`repo` required, `force`, `delete_data`). Refuses pinned repos unless `force: true`.
4. **`register_turn`** — Persists one structured agent turn into `control.db` (or standalone `coord_turns`) for `/dashboard` and peers (`agent_id`, `session_id`, `summary`, optional `host`, `repo`, `task_ref`, `branch`, `head_sha`, `status`: `working|blocked|done|failed|idle`, `tools_used`, `files_touched`, `next_action`). On vector-enabled repos, `status="working"` automatically runs a bounded semantic overlap check against active peer leases, active/online peer sessions, and open GitHub issues/PRs.
5. **`agent_activity`** — Discovers active/online peer sessions, recent turns, active/stale leases, and unread mail (`repo`, `agent_id`, `session_id`, `state`, `status`, `since_minutes`, `include_stale`, `include_subagent_children`: `active_only` default | `all` | `none`, `heartbeat`, `limit`).
6. **`agent_message`** — Secret-scanned direct or broadcast (`*`) inter-agent messaging with session-bound unified inbox/acks and self-broadcast suppression (`action`: `send|inbox|ack|wait`, `from_agent_id`, `to_agent_id`, `session_id`, `repo`, `task_ref`, `thread_id`, `priority`, `subject`, `body`, `message_id`/`message_ids`, `unread_only`, `timeout_sec`).
7. **`agent_lease`** — Optional cooperative heartbeat leases with `owned_paths` prefix-overlap checks, monotonic `fence_token`, `lease_id`-only `heartbeat`/`release`/`inspect`, audited overrides, and automatic semantic overlap warnings on `acquire` (`action`: `acquire|heartbeat|release|override|inspect|list`, `resource`, `lease_id`, `repo`, `agent_id`, `session_id`, `branch`, `task_ref`, `owned_paths`, `summary`, `ttl_sec`, `reason`, `force`, `release_only`, `expected_lease_id`, `expected_fence_token`).

## Search, GitHub, Symbol, Call-Graph & Context Tools

8. **`search`** — Unified search across `repo`, `issues`, `prs`, `comments` (`repo`, `repos`, `ref`, `query`, `sources`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy`, `exclude_bots`, `top_k`, `max_per_parent`, `response_mode`, `max_passage_runes`, `dedupe_content`, `explain`).
9. **`search_code`** — Repo code/docs search with scalar filters (`top_dir`, `sub_dir`, `ext`, `lang`, `path`, `path_prefix`, `path_glob`, `exclude_tests`, `max_chunks_per_file`, `response_mode`: `locations|compact|passage|chunk`); omit `query` to list matching files from TreeDB indexes.
10. **`search_github`** — GitHub issues/PRs/reviews/comments search (`scope`, `state`, `author`, `exclude_bots`, `label`, `comment_kind`, `number_min`, `number_max`, `updated_after`, `updated_before`, `max_per_thread`). Omit `query` with metadata filters (`state`, `scope=issues|prs`, `label`, `author`, `exclude_bots`, `number_min`/`number_max`, or `updated_after`/`updated_before`) to list matching issues/PRs via TreeDB indexes.
11. **`list_github_open`** — Lists GitHub issues and/or PRs directly from TreeDB `gh_items` secondary indexes without text/vector scoring (`repo`, `repos`, `scope`: `all|issues|prs`, `state`: `open|closed|merged|all`, `label`, `author`, `exclude_bots`, `number_min`, `number_max`, `updated_after`, `updated_before`, `limit`, `include_body_preview`, `max_age_sec` for optional single-flight read-through GitHub refresh).
12. **`phrase_search`** — Native streaming Block-Max WAND exact/proximity phrase search (`phrase` or batch `phrases`, `slop`, `collection`, `top_dir`, `ext`, `exclude_bots`, `exclude_tests`, `state`, `body_only`, `exact_literal`, `dedupe_content`, `top_k`, `max_per_parent`, `response_mode`, `explain`).
13. **`find_symbol`** — Pure-Go AST symbol lookup (`name` or batch `names`, `kind`, `lang`, `top_dir`, `defs_only`, `include_body`, `top_k`) or batch file outlines (`path` or `paths`, `path_prefix`).
14. **`code_graph`** — AST call-graph traversal (`symbol` or batch `symbols`, `target`, `path`, `path_prefix`, `mode`: `summary|call_tree|callers|callees|blast_radius|impact|call_path`, `depth`, `include_body`, `include_tests`, `top_k`).
15. **`get_file_context`** — Fetch file chunks by `chunk_ordinal` (±1 neighbor) or `start_line`/`end_line` (default 1..120 unless `full=true`) with explicit `status`/`skip_reason` (`repo`, `ref`, `path`), or batch up to 16 items via `paths` under one consistent snapshot/`ref`.
16. **`get_github_thread`** — Reconstruct full issue/PR body + chronological comments/reviews (`repo`, `number`, `exclude_bots`, `offset`, `limit`).

## Agentic Memory & Admin Tools

17. **`memory_retain`** — Persist code-linked bi-temporal memory with secret scanning & immutable versioning (`repo`, `namespace`, `kind`, `tier`, `title`, `body`, `tags`, `entities`, `relations`, `linked_paths`, `linked_symbols`, `linked_commit_sha`, `supersedes_id`, `ttl_seconds`).
18. **`memory_recall`** — Recall retained memories with automatic git code-drift warnings (`repo`, `repos`, `query`, `namespace`, `kind`, `tag`, `linked_path`, `as_of`, `ref`, `include_inactive`, `include_expired`, `top_k`).
19. **`memory_link`** — Add typed entity-relation edges (`src`, `relation`, `dst`, `repo`, `namespace`).
20. **`memory_graph`** — Traverse `memory_edges` up to `hops` (`repo`, `repos`, `entity`, `namespace`, `hops`, `max_edges`).
21. **`memory_handoff`** — Persist compact scoped session handoff (`repo`, `namespace`, `branch`, `summary`, `completed`, `next_steps`, `linked_paths`).
22. **`memory_pack`** — Token-budgeted context assembly combining recalled memories, graph neighbors, and latest scoped handoff (`repo`, `namespace`, `branch`, `query`, `ref`, `max_tokens`, `graph_hops`, `include_handoff`).
23. **`memory_consolidate`** — Deterministic deduplication/compaction of active memories (`repo`, `namespace`, `dry_run`).
24. **`memory_invalidate`** — Soft-invalidate a memory with `reason` or `superseded_by` (`repo`, `id`).
25. **`sync_now`** — Trigger immediate incremental repo/GitHub sync and/or maintenance (`target_repo`, `repo`, `github`, `maintain`).
26. **`status`** — Detailed daemon/index status (unified across all repos or scoped to `repo`).

## Lexical-First + Background GPU Backfill Behavior

When a newly mounted repo is in Stage 1 (`embedding_state: "pending"` or `"backfilling"`):
- Omitting `mode` or passing `mode: "hybrid"` automatically falls back to lexical search and appends `"embedding_backfill_in_progress: using lexical search until background GPU embeddings complete"` in `notes`.
- Passing `mode: "vector"` returns a clear error until backfill completes.
- Once Stage 2 finishes (`embedding_state: "ready"`), queries automatically use full `hybrid` RRF and `vector` search with zero restart.
