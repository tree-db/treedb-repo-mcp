---
name: treedb-code-review
description: "High-precision, low-token PR code review workflow backed by treedb-repo-mcp (--profile=review): single-call review_context(base_ref, ref) for diff hunks, changed AST symbols, untouched callers/tests, and drift-checked memories, followed by batched get_file_context reads and a strict zero-false-positive bar on clean PRs."
---
<!-- treedb-managed-skill: treedb-code-review v1 -->

# TreeDB Code Review Playbook

Use `treedb` MCP (`--profile=review` or `?profile=review`) **first** when reviewing pull requests or commit ranges instead of running sequential `git grep`, `find`, or whole-file read loops.

## Before calling search tools

- Pass the full PR head SHA as `ref` on every source lookup, including symbol searches. Confirm `snapshot.verified_commit` before citing source.
- Give `search_code` a nonempty query. Omit it only for an intentional file listing scoped by `path_prefix` or `path_glob`.
- For literal callers, use `phrase_search(phrase="FunctionName(", exact_literal=true, response_mode="locations", max_per_parent=4)`. Check `stats.omitted_by_parent_cap` even if `truncated` is false. Raise the per-file cap when you need additional matches in the same file.
- Track coverage by commit, path and returned chunk ranges. If a requested range ends early, resume at the last returned `end_line + 1`. Reuse earlier reads for overlapping lines.

## 4-Step High-Precision Review Protocol

1. **Step 0 — Load Deferred Review Tools (Claude Code / deferred-MCP clients):**
   - If MCP tools are deferred behind `ToolSearch`, load the compact review set immediately on turn 1 before reading local files:
     ```text
     ToolSearch(query="select:mcp__treedb__review_context,mcp__treedb__get_file_context,mcp__treedb__code_graph,mcp__treedb__memory_pack")
     ```
2. **Step 1 — Single-Call Diff-Aware Context (`review_context`):**
   - Start with **ONE** `review_context(repo="<owner/repo>", base_ref="<merge_base_sha>", ref="<head_sha>")` call.
   - Inspect:
     - `changed_files` and `hunks` (exact added/modified line spans).
     - `changed_symbols` — prioritize `signature_changed: true`, `added_callees`, and `removed_callees`.
     - `impact.untouched_callers` and `impact.untouched_test_files` — callers and tests outside the PR diff whose assumptions may be broken.
     - `memories` — path-linked architectural invariants and `[STALE CODE]` drift alerts.
   - If `impact.truncated: true` (or the PR changes more symbols than `max_symbols`), follow up with targeted `code_graph` / `find_symbol` calls on omitted symbols so large PRs do not miss downstream callers.
3. **Step 2 — Complete Changed Hunks & Targeted Caller Verification (`get_file_context` / `code_graph`):**
   - Because `review_context` returns hunk line coordinates rather than raw source text, read each complete changed hunk plus targeted ~40-line spans around high-risk `untouched_callers` in **ONE** batched `get_file_context(repo=..., ref="<head_sha>", paths=[{"path": ..., "start_line": ..., "end_line": ...}, ...])` call. For any changed hunk longer than 120 lines, pass `full: true` (or split the hunk into `<= 120`-line spans within the 16-path batch limit) so range clamping never drops changed lines.
   - If HTTP routes or clients changed, run `code_graph(repo=..., mode="contracts", ref="<head_sha>")` to verify provider/consumer parity at the exact PR head commit.
   - Never run redundant sequential `find_symbol` or `search_code` calls when `review_context` already answered the question.
4. **Step 3 — Drift-Aware Memory Check (`[STALE CODE]`):**
   - When a surfaced memory has `stale_code_warning: true`, verify whether the invariant still applies at `ref="<head_sha>"` before raising a finding.
   - Never blindly nag on an outdated rule that the PR intentionally superseded or refactored.
5. **Step 4 — Strict High-SNR Reporting Bar:**
   - Report **only** concrete, verified defects: correctness bugs, concurrency/race conditions, security/auth flaws, data corruption, broken caller/API contracts, or material missing tests for risky behavior.
   - Every finding must cite an exact `path` and 1-based `line` verified at `ref="<head_sha>"`.
   - Emit **zero findings** on clean PRs — do not invent style nits, speculative concerns, or redundant summaries of the diff.
