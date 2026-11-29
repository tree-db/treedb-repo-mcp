# treedb-repo-mcp

A lightweight, generic **Model Context Protocol (MCP)** search server and realtime indexer for **any GitHub repository** — indexing both repository prose/source code and GitHub issues, pull requests, reviews, and comments directly into **TreeDB** (`github.com/snissn/gomap/TreeDB`).

## Features

- **Zero external database or model required out of the box**: Full-text BM25F (`text-v2` with Block-Max WAND pruning, code-aware `camelCase`/`snake_case`/acronym tokenization via `TextAnalyzerCode`, Snowball English Porter2 stemming, bounded B-tree lexicon fuzzy expansion `fuzzy: "auto"` by default with optional `"variants"`/`"off"`, bounded analyzer tokens via `MaxTokenBytes` default 256 with phrase-gap preservation, and native streaming Block-Max WAND exact phrase/proximity search with zero app-side fallback) runs locally in embedded TreeDB (`OptionsForSemantic`) with ZSTD `K=32` packed outer B+tree leaves stored in `leaf_vlog` (keeping `index.db` compact with internal nodes only).
- **Optional Semantic Vector + Hybrid RRF search**: Plug in any OpenAI-compatible embedding endpoint (`openai_compat` — OpenAI, Ollama, vLLM, llama.cpp, LiteLLM, TEI) or TreeDB's `hashing` embedder via flags or env vars to unlock `mode: "hybrid"` (weighted RRF: `1.02` lexical vs `1.0` vector, `k=60`, with automatic lexical fallback during transient vector rebuilds) and `mode: "vector"` (running under `ProfileCommandWALDurable` with `ColumnRetainedPayloadNonColumn` zero-JSON-vector storage, default `scalar_u8` `per_granule_alpha` quantized candidate generation + FP32 rerank via `--embed-vector-mode quantized_rerank` or `--embed-vector-mode exact`, optional `--embed-encoding-format base64`, fail-closed chunk↔context validation via `--embed-max-tokens`, asymmetric query instruction prefixes via `--embed-query-prefix`, and full unified `MaintainTextIndexes` posting-block sealing and storage compaction).
- **Smart corpus defaults**: Automatically indexes prose and code (`.md`, `.tex`, `.go`, `.py`, `.lean`, `.rs`, `.ts`, etc.) while excluding numeric data dumps, structured logs, and binaries (`.json`, `.jsonl`, `.csv`, `.tsv`, `.log`, `.npz`, `.f64le`, `.pdf`, `.png`, `.zip`, etc.) by default. Override with `--include-ext` / `--exclude-ext`.
- **First-class GitHub metadata & bot filtering**: Indexes issues, PRs, issue comments, PR reviews, and inline review comments via GitHub GraphQL (auto-detecting `owner/repo` from `git remote origin` and authenticating via `GITHUB_TOKEN`, `GH_TOKEN`, or `gh auth token`). Exposes `exclude_bots`, `state`, `author`, `label`, `comment_kind`, `number_min/max`, and `updated_after/before` filters using TreeDB's `index_state_postfilter` strategy (no 4096-doc cap and zero full document scans).
- **Near-realtime eventually-consistent sync daemon**: Single read-write daemon per repository combines `fsnotify` filesystem watching (with `.git/HEAD` ref watching and automatic fallback polling), automatic periodic remote git fetch + safe fast-forward polling (`--git-poll`, default `60s`, fail-closed on dirty/detached/untracked-branch/diverged checkouts; `--git-poll 0` to disable), periodic incremental GitHub `updatedAt` polling (`--gh-poll`, default `60s`), and unified periodic TreeDB `MaintainTextIndexes` posting-block sealing/compaction across both `ProfileNoWALFast` and `ProfileCommandWALDurable`.
- **Dual MCP transports**:
  - **Streamable HTTP** (`POST /mcp`, plus `GET /health` and `GET /status`) for remote or multi-client access.
  - **Stdio proxy** (`treedb-repo-mcp mcp`) that multiplexes unlimited local MCP clients over a per-repo Unix domain socket (auto-starting the daemon if needed), plus `--readonly` direct stdio mode.

## Install

Requires Go 1.26+.

```bash
git clone https://github.com/snissn/treedb-repo-mcp.git
cd treedb-repo-mcp
go build -o treedb-repo-mcp ./cmd/treedb-repo-mcp
```

## Quickstart (Any GitHub Repository)

### 1. One-shot initial sync

```bash
# Auto-detects owner/repo from origin remote and uses GITHUB_TOKEN / gh auth token
./treedb-repo-mcp sync --repo /path/to/your/repo --data-dir ~/.local/share/treedb-repo-mcp/myrepo

# Or skip GitHub and index only local repo files:
./treedb-repo-mcp sync --repo /path/to/your/repo --no-github
```

### 2. Run the realtime daemon + Streamable HTTP MCP server

```bash
./treedb-repo-mcp daemon \
  --repo /path/to/your/repo \
  --data-dir ~/.local/share/treedb-repo-mcp/myrepo \
  --http 127.0.0.1:7337
```

By default the daemon polls the checked-out branch's upstream remote every `60s` (`--git-poll 1m`), safely fast-forwarding clean checkouts (`git merge --ff-only`) and immediately indexing new commits while skipping dirty, detached, unpushed-branch, or diverged checkouts without modifying local work. Pass `--git-remote` / `--git-branch` to pin a specific target, or `--git-poll 0` to disable remote git polling.

Check health & status:
```bash
curl -s http://127.0.0.1:7337/health
curl -s http://127.0.0.1:7337/status | jq .
```

### 3. Optional: Enable Semantic Vector + Hybrid RRF Search

Point at any OpenAI-compatible `/v1/embeddings` server (e.g., local Ollama, vLLM, or OpenAI):

```bash
export OPENAI_API_KEY="sk-..."
./treedb-repo-mcp sync \
  --repo /path/to/your/repo \
  --embed-provider openai_compat \
  --embed-url https://api.openai.com \
  --embed-model text-embedding-3-small \
  --embed-dims 1536 \
  --embed-api-key-env OPENAI_API_KEY \
  --embed-encoding-format base64 \
  --embed-vector-mode quantized_rerank \
  --embed-max-tokens 8192 \
  --embed-query-prefix "Represent this sentence for searching relevant passages: "
```

Or via environment variables (`TREEDB_MCP_EMBED_PROVIDER`, `TREEDB_MCP_EMBED_DIMS`, `TREEDB_MCP_EMBED_URL`, `TREEDB_MCP_EMBED_MODEL`, `TREEDB_MCP_EMBED_API_KEY_ENV`, `TREEDB_MCP_EMBED_BATCH_SIZE` [default `128`], `TREEDB_MCP_EMBED_ENCODING_FORMAT` [`float` or `base64`], `TREEDB_MCP_EMBED_VECTOR_MODE` [`quantized_rerank` default or `exact`], `TREEDB_MCP_EMBED_MAX_TOKENS` [write-open chunk-size validation & ingest telemetry; `0` disables], `TREEDB_MCP_EMBED_QUERY_PREFIX` [asymmetric prefix prepended only to search queries]).

## Connecting MCP Clients

### Stdio (Claude Desktop / Claude Code / Codex / Cursor)

```json
{
  "mcpServers": {
    "repo-search": {
      "command": "/path/to/treedb-repo-mcp",
      "args": [
        "mcp",
        "--repo", "/path/to/your/repo",
        "--data-dir", "/path/to/your/data-dir"
      ]
    }
  }
}
```

### Streamable HTTP (Remote or Shared Server)

```json
{
  "mcpServers": {
    "repo-search": {
      "url": "http://127.0.0.1:7337/mcp"
    }
  }
}
```

## MCP Tools

| Tool | Description | Key Filters / Parameters |
| --- | --- | --- |
| `search` | Unified search across repo code/docs, issues, PRs, and comments | `sources`, `mode` (`lexical`/`hybrid`/`vector`), `vector_mode` (`quantized_rerank`/`exact`), `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `exclude_bots`, `top_k`, `max_per_parent`, `explain` |
| `search_code` | Search chunked repository files with per-file collapse | `top_dir`, `sub_dir`, `ext`, `lang`, `path`, `path_prefix`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `max_chunks_per_file`, `explain` |
| `search_github` | Search GitHub issues, PRs, reviews, and comments | `scope`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `state`, `author`, `exclude_bots`, `label`, `comment_kind`, `number_min`, `number_max`, `updated_after`, `updated_before`, `max_per_thread` |
| `phrase_search` | Native streaming Block-Max WAND exact phrase and proximity (`slop`) search via TreeDB text-v2 positions (zero app-side fallback) | `phrase`, `slop`, `collection` (`repo`/`gh_items`/`gh_comments`), `top_dir`, `ext`, `exclude_bots`, `state` |
| `find_symbol` | Pure-Go AST symbol-definition lookup (`go/parser` + selective MIT `gotreesitter` grammars for C, C++, Rust, Python, TypeScript, JavaScript, Java) ranking true definitions above header prototypes and test files, with zero vector embeddings | `name`, `kind`, `lang`, `top_dir`, `defs_only`, `top_k` |
| `get_file_context` | Fetch indexed chunks for a path by `chunk_ordinal` (±1 neighbor) or `[start_line, end_line]` | `path`, `chunk_ordinal`, `start_line`, `end_line` |
| `get_github_thread` | Reconstruct an issue/PR body + chronological comments/reviews | `number`, `exclude_bots`, `offset`, `limit` |
| `sync_now` | Trigger immediate incremental repo sync (including safe remote fast-forward when `--git-poll` is enabled), GitHub sync, and/or TreeDB maintenance | `repo`, `github`, `maintain` |
| `status` | Report repo HEAD vs indexed HEAD, GitHub watermarks, daemon watcher/git-poller/GitHub-poller telemetry, cached disk usage, and O(1) TreeDB text-v2 index status counters (`live_documents`, `deleted_documents`, `posting_blocks`, `sealed_posting_blocks`, `micro_posting_blocks`, `delta_posting_blocks`, `stale_postings`, `root_generation`; no full-scan `encoded_bytes`) | *(none)* |

## CLI Quick Query

```bash
./treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --ext md "bell inequality"
./treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --response-mode passage --max-passage-runes 600 "shrink_folio_list"
./treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target symbol --defs-only "shrink_folio_list"
./treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target github --exclude-bots "CHSH"
./treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target phrase "elastic electron"
```

## Agent Skills

This repository bundles two portable agent skills under `skills/` (compatible with Antigravity, Codex, Claude Code, and Pi):

- [`skills/treedb-repo-mcp-search`](skills/treedb-repo-mcp-search/SKILL.md) — How to search any repository and its GitHub issues, PRs, reviews, and comments through `treedb-repo-mcp` (tool selection, O(1) `status` checks, native Block-Max WAND `phrase_search`, filters, context reconstruction, plus a zero-dependency HTTP/Unix-socket helper script [`scripts/mcp_call.py`](skills/treedb-repo-mcp-search/scripts/mcp_call.py)).
- [`skills/treedb-repo-mcp-ops`](skills/treedb-repo-mcp-ops/SKILL.md) — How to install, build, index, configure optional semantic embeddings, wire MCP clients, supervise the realtime daemon, safely regenerate TreeDB stores (preserving `gh-cache/items.jsonl`), and troubleshoot `treedb-repo-mcp`.

### Installing the Bundled Skills

Copy or symlink either skill directory into your shared skills path (for example `~/.codex/skills/` for Codex/Antigravity/Pi, or `.agents/skills/` inside a workspace):

```bash
cp -R skills/treedb-repo-mcp-search skills/treedb-repo-mcp-ops ~/.codex/skills/
```
