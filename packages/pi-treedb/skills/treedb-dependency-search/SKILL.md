---
name: treedb-dependency-search
description: "Resolve exact pinned dependency versions from project lockfiles (go.mod, package-lock.json, pnpm-lock.yaml, yarn.lock, Cargo.lock, uv.lock, poetry.lock, requirements.txt) and query their source code locally via TreeDB release packs without cloning vendor/ or node_modules."
---
<!-- treedb-managed-skill: treedb-dependency-search v1 -->

# TreeDB Version-Aware Dependency Source Search

Use `treedb-repo-mcp resolve` whenever you need to inspect the exact implementation, types, or behavior of a third-party dependency pinned in the current project—**without** cloning upstream repos, grepping `vendor/` or `node_modules/`, or guessing from outdated web docs.

## Workflow

1. **Inspect pinned lockfile dependencies (read-only, zero network):**
   ```sh
   treedb-repo-mcp resolve --dir . --package <pkg> --no-registry
   ```
   - Supported ecosystems & lockfiles:
     - **Go:** `go.mod` (direct/indirect `require`, `replace`, `+incompatible`, pseudo-versions, submodules)
     - **npm / JS / TS:** `package-lock.json` (v1/v2/v3), `pnpm-lock.yaml`, `yarn.lock` (v1 & Berry), `package.json` fallback
     - **Rust:** `Cargo.lock`, `Cargo.toml` fallback
     - **Python:** `uv.lock`, `poetry.lock`, `pyproject.toml`, `requirements.txt`
   - Pass `--ecosystem go|npm|cargo|pypi` to narrow multi-language repos.
   - Pass `--map <pkg>=<owner>/<repo>` (repeatable) if a private or unmapped package needs an explicit GitHub repository mapping.

2. **Fetch the exact version-matched release pack on demand (`--fetch --remote-range`):**
   ```sh
   treedb-repo-mcp resolve --dir . --package <pkg> --fetch --remote-range
   ```
   - Automatically tries exact version tags and handles `v`-prefix tag fallback (`1.2.3` <-> `v1.2.3`) on HTTP 404.
   - With `--remote-range`, downloads only `index.db` + small metadata locally and streams value-log blocks via HTTP Range requests on demand (near-zero disk footprint, idempotent local cache).
   - Emits ready-to-run `treedb-repo-mcp mcp --pack ...` and `treedb-repo-mcp query --pack ...` commands.

3. **Query exact dependency source code locally:**
   - One-shot CLI search against the resolved pack:
     ```sh
     treedb-repo-mcp query --pack <owner>/<repo>@<tag> --remote-range "<symbol or query>"
     ```
   - Or attach an ephemeral read-only MCP server for AST symbol definitions (`find_symbol`), call graphs (`code_graph`), and targeted line reads (`get_file_context`):
     ```sh
     treedb-repo-mcp mcp --pack <owner>/<repo>@<tag> --remote-range
     ```
   - Use `--json` on `resolve` when scripting or parsing resolved tags, `pack_dir`, `mcp_command`, and `query_command` programmatically.
