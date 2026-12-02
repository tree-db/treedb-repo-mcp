---
name: treedb-agent-memory
description: "Use TreeDB (treedb-repo-mcp) as your persistent agent memory, knowledge graph, and scoped handoff brain. Activate at task start to recall verified repo invariants via memory_pack, whenever discovering timeless architecture facts/gotchas to retain them with linked_paths and [STALE CODE] drift checks, and when compacting context or handing off an active bug/incident using namespace-scoped memory_handoff -> memory_pack."
---
<!-- treedb-managed-skill: v1 -->

# TreeDB Scoped & Drift-Checked Agent Memory

Use TreeDB's embedded bi-temporal `agent_memories` collection and `<1 ms` `memory_edges` graph (inside `treedb-repo-mcp`) so coding agents retain verified engineering knowledge and execute clean context-compaction handoffs without external databases or bloated `AGENTS.md`/`CLAUDE.md` files.

## Core Scoping Rule (Critical)

1. **Timeless repository knowledge → repo-wide memory (`memory_retain`):**
   - Store durable architectural invariants, build/test commands, design decisions, and non-obvious gotchas in `repo="<owner/repo>"` (or `repo="global"` for user preferences).
   - **Always attach `linked_paths` / `linked_symbols`** so TreeDB checks git drift on recall and automatically emits `stale_code_warning: true` (`[STALE CODE]`) if linked files changed.
2. **Active debugging, incident, or issue working state → strictly scoped (`namespace` / `branch`):**
   - **NEVER** store transient fault hypotheses or active incident root-cause guesses in global repo memory (`namespace="default"`), which causes cross-incident confirmation bias when two distinct bugs hit the same service.
   - Always isolate active bug/incident/PR working memory to **`namespace="incident:<id>"`** or **`branch="<issue-branch>"`** using `memory_handoff` → `memory_pack`.

## Workflow

### 1. Cold-Start Context Assembly (`memory_pack`)

At the start of a substantive task (or in a fresh context window after compaction / subagent handoff), call `memory_pack` with a strict token budget:

```json
{
  "repo": "<owner/repo>",
  "branch": "<current-branch-or-incident-branch>",
  "namespace": "<optional incident:<id> scope>",
  "query": "<concise task topic or error signature>",
  "max_tokens": 1200,
  "graph_hops": 1,
  "include_handoff": true
}
```

### 2. Git Code-Drift & Anti-Poisoning Gate

Recalled memories are **historical notes**, not blind ground truth:

- **Verify `[STALE CODE]` hits:** Whenever a recalled memory carries `stale_code_warning: true`, inspect `changed_paths` against `ref="HEAD"` via `get_file_context` before relying on it.
- **Supersede outdated facts:** Pass `supersedes_id` on `memory_retain` (or call `memory_invalidate`) when code refactors invalidate an older note.
- **Honest verification tags:** Never set `verification_status: "test_verified"` or `"pr_merged"` unless tests actually ran or the PR merged; keep unconfirmed hypotheses `"unverified"`.
- **Never store secrets:** API keys, tokens, passwords, and private keys are forbidden (and rejected by TreeDB's secret-scanning gate).

### 3. Context Compaction & Subagent Handoff (`memory_handoff`)

Before compacting context, ending a session, or handing off an active investigation on a large codebase to a fresh-context resolver, persist a compact scoped handoff:

```json
{
  "repo": "<owner/repo>",
  "namespace": "incident:<id>",
  "branch": "incident/<id>",
  "summary": "Verified suspect service, key symbols, and exact file/line anchors.",
  "completed": ["Checked telemetry and located suspect handler"],
  "next_steps": ["Verify exact fix in path/to/file.go:120-165"],
  "linked_paths": ["path/to/file.go"]
}
```

The fresh-context continuation then calls `memory_pack` with the same `namespace`/`branch` (`max_tokens: 600–1200`) to resume immediately without re-reading raw logs or grep dumps.
