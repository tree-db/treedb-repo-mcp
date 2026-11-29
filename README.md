# treedb-repo-mcp

A lightweight, generic **Model Context Protocol (MCP)** search server and realtime indexer for **any GitHub repository** — indexing both repository prose/source code and GitHub issues, pull requests, reviews, and comments directly into **TreeDB** (`github.com/snissn/gomap/TreeDB`).

## Features

- **Zero external database or model required out of the box**: Full-text BM25F (`text-v2` with Block-Max WAND pruning, code-aware `camelCase`/`snake_case`/acronym tokenization via `TextAnalyzerCode`, Snowball English Porter2 stemming, bounded B-tree lexicon fuzzy expansion `fuzzy: "auto"` by default with optional `"variants"`/`"off"`, bounded analyzer tokens via `MaxTokenBytes` default 256 with phrase-gap preservation, and native streaming Block-Max WAND exact phrase/proximity search with zero app-side fallback) runs locally in embedded TreeDB (`OptionsForSemantic`) with ZSTD `K=32` packed outer B+tree leaves stored in `leaf_vlog` (keeping `index.db` compact with internal nodes only).
- **Optional Semantic Vector + Hybrid RRF search**: Plug in any OpenAI-compatible embedding endpoint (`openai_compat` — OpenAI, Ollama, vLLM, llama.cpp, LiteLLM, TEI) or TreeDB's `hashing` embedder via flags or env vars to unlock `mode: "hybrid"` (weighted RRF: `1.02` lexical vs `1.0` vector, `k=60`, with automatic lexical fallback during transient vector rebuilds) and `mode: "vector"` (running under `ProfileCommandWALDurable` with `ColumnRetainedPayloadNonColumn` zero-JSON-vector storage, default `scalar_u8` `per_granule_alpha` quantized candidate generation + FP32 rerank via `--embed-vector-mode quantized_rerank` or `--embed-vector-mode exact`, optional `--embed-encoding-format base64`, fail-closed chunk↔context validation via `--embed-max-tokens`, asymmetric query instruction prefixes via `--embed-query-prefix`, and full unified `MaintainTextIndexes` posting-block sealing and storage compaction).
- **Smart corpus defaults**: Automatically indexes prose and code (`.md`, `.tex`, `.go`, `.py`, `.lean`, `.rs`, `.ts`, etc.) while excluding numeric data dumps, structured logs, and binaries (`.json`, `.jsonl`, `.csv`, `.tsv`, `.log`, `.npz`, `.f64le`, `.pdf`, `.png`, `.zip`, etc.) by default. Override with `--include-ext` / `--exclude-ext`.
- **First-class GitHub metadata & bot filtering**: Indexes issues, PRs, issue comments, PR reviews, and inline review comments via GitHub GraphQL (auto-detecting `owner/repo` from `git remote origin` and authenticating via `GITHUB_TOKEN`, `GH_TOKEN`, or `gh auth token`). Exposes `exclude_bots`, `state`, `author`, `label`, `comment_kind`, `number_min/max`, and `updated_after/before` filters using TreeDB's `index_state_postfilter` strategy (no 4096-doc cap and zero full document scans).
- **Near-realtime eventually-consistent sync daemon**: Single read-write daemon per repository combines `fsnotify` filesystem watching (with `.git/HEAD` ref watching and automatic fallback polling), automatic periodic remote git fetch + safe fast-forward polling (`--git-poll`, default `60s`, fail-closed on dirty/detached/untracked-branch/diverged checkouts; `--git-poll 0` to disable), periodic incremental GitHub `updatedAt` polling (`--gh-poll`, default `60s`), and unified periodic TreeDB `MaintainTextIndexes` posting-block sealing/compaction across both `ProfileNoWALFast` and `ProfileCommandWALDurable`.
- **Dual MCP transports**:
  - **Streamable HTTP** (`POST /mcp`, plus `GET /health`, `GET /status`, and `GET /status?repo=<name>`) for remote or multi-client access.
  - **Stdio proxy** (`treedb-repo-mcp mcp`) that multiplexes unlimited local MCP clients over a per-repo or multi-repo Unix domain socket (auto-starting the daemon if needed), plus `--readonly` direct stdio mode.
- **Multi-repo control plane (`repos.toml`)**: Register and watch multiple repositories under one multiplexed daemon (`treedb-repo-mcp repo add <path>`, `treedb-repo-mcp repos status`, `daemon --config`, `mcp --config`), route queries by `repo`/`repos` (or cross-repo fan-out), and inspect per-repo commit lag and watcher health via `list_repos` and `status`.
- **Commit-pinned fail-closed overlay search (`ref`)**: Pass any git commit SHA, branch, or tag (`ref`) to `search`, `search_code`, `phrase_search`, `find_symbol`, `get_file_context`, or CLI `query --ref`. When `ref` differs from the clean indexed base commit, `treedb-repo-mcp` masks changed paths and overlays exact `git diff-tree` / `git cat-file` blobs in memory—attaching `snapshot` (`verified_commit`, `base_commit`, `overlay_files`, `drift`) and failing closed on invalid refs, dirty bases, oversized diffs (`>500` files or `>32 MiB`), or any targeted repo failing `ref` verification during multi-repo fan-out so agents never read silently drifted state.
- **Code-linked agent memory (`agent_memories`)**: Persistent, namespace-scoped memories (`memory_retain`, `memory_recall`, `memory_invalidate`) stored durably in TreeDB with immutable versioning (`supersedes_id`), TTLs, a fail-closed secret-scanning gate across all persisted fields, and automatic git `diff-tree` staleness warnings (`stale_code_warning`, `changed_paths`) when linked files change after `linked_commit_sha`.

## Benchmarks (vs. XERJ)

Head-to-head bare-metal NVMe benchmarks comparing **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`) against **`xerj v1.0.0-rc.105`** across five suites (using the exact same local GPU `BAAI/bge-m3` server for optional hybrid/vector runs). See the **[full benchmark hub (`benchmarks/vs-xerj/README.md`)](benchmarks/vs-xerj/README.md)** for complete scorecards, raw JSON artifacts, methodology, and reproduction commands.

### Without Embeddings (Lexical — Default) vs. With Embeddings (Optional Hybrid)

Out of the box, `treedb-repo-mcp` runs **without embeddings** (pure lexical BM25F + Block-Max WAND exact phrase + pure-Go AST symbols). When optional semantic embeddings are enabled, **~95%–98% of hybrid ingest wall time is added hybrid overhead** (dominated by GPU `BAAI/bge-m3` embedding generation plus vector column/graph construction) rather than lexical indexing:

| Corpus | TreeDB Lexical (No Embeds) | TreeDB Hybrid (`bge-m3` GPU) | Hybrid Overhead vs. Lexical | XERJ Lexical → Hybrid |
| --- | ---: | ---: | ---: | ---: |
| **Linux Featherweight** (`7.1 MiB`, `284` files) | **`1.78 s`** (`12.4 MiB`, `2.3–2.9 ms` p50) | **`82.05 s`** (`39.8 MiB`, `3,052` embeds, `50.8 ms` p50) | **`97.8%`** | `5.96 s → 91.27 s` (`17,774` embeds, `86.2 MiB`) |
| **Linux Welterweight** (`182.6 MiB`, `21.6k` files) | **`57.98 s`** (`294.6 MiB`, `6.2–11.7 ms` p50) | **`2,177.7 s`** *(36.3 min, ~1.03 GiB RSS)* | **`97.3%`** | `81.30 s → 2,395.7 s` *(DNF under 6–8 GiB query caps)* |
| **BEIR `NFCorpus`** (`3,633` docs) | `2.26 s` (`13.9 MiB`, `3.1 ms` p50) | **`41.85 s`** (`48.6 MiB`, `4,320` embeds, `52.5 ms` p50) | **`94.6%`** | `1.04 s → 54.39 s` (`15,799` embeds, `90.6 MiB`) |
| **BEIR `SciFact`** (`5,183` docs) | `2.94 s` (`17.7 MiB`, `5.5 ms` p50) | **`58.72 s`** (`68.9 MiB`, `5,859` embeds, `55.3 ms` p50) | **`95.0%`** | `1.12 s → 74.88 s` (`20,988` embeds, `110.4 MiB`) |
| **BEIR `FiQA-2018`** (`57,638` docs) | `23.00 s` (`122.6 MiB`, `18.7 ms` p50) | **`433.41 s`** (`705.4 MiB`, `60,156` embeds, `65.1 ms` p50) | **`94.7%`** | `2.81 s → 451.14 s` (`124,369` embeds, `1,588 ms` p50) |

### Full 5-Suite Scorecard

| Suite | Mode(s) | Corpus | Headline Results (`treedb-repo-mcp` WAL-on vs. `xerj v1.0.0-rc.105`) | Details |
| --- | --- | --- | --- | --- |
| **Exact Phrase & Rust Code** | Lexical only | `xerj-org/xerj` (`537` `.rs` files, `21.4 MiB`, `300` queries) | Faster ingest (`5.21 s` vs `5.43 s`), **`0.9808` vs `0.6023`** exact-phrase MRR@10, **`2.31×`** higher symbol-word MRR@10 (`0.9215` vs `0.3990`), **`62×`** faster cold p50 (`2.7 ms` vs `167 ms`), **`26×`** less daemon RSS (`204 MiB` vs `5.21 GiB`). | [Report](benchmarks/vs-xerj/search-exact-phrase/README.md) |
| **Perf-Gate & 120s Idle** | Lexical only | XERJ `gen_corpus.py` (`100.4 MiB` code+md / `200 MiB` smoke) | On code+md parity: **`1.76×`** faster ingest (`30.2 s` vs `53.2 s`), **`31%`** smaller durable disk (`133.6` vs `192.9 MiB`), **`4.1×`** faster uncached queries (`8.4` vs `34.0 ms`), **`7.3×`** less idle RSS (`47–48` vs `346 MiB`). | [Report](benchmarks/vs-xerj/perf-gate/README.md) |
| **BEIR Public Retrieval** | Lexical + Hybrid | `NFCorpus` (`3.6k`), `SciFact` (`5.2k`), `FiQA-2018` (`57.6k`) | **6-for-6 Lexical + Hybrid nDCG@10 sweep** (`pytrec_eval`). On `FiQA`: **`24.4×`** faster hybrid p50 (`65.1 ms` vs `1,588 ms`), **`+10.9%`** vector-only nDCG@10 (`0.4116` vs `0.3710`), **`3.0×–13.2×`** less hybrid daemon RSS. | [Report](benchmarks/vs-xerj/beir/README.md) |
| **Linux Kernel (`v6.12`)** | Lexical + Hybrid | `torvalds/linux` Featherweight (`7.1 MiB`, 5 rounds) & Welterweight (`182.6 MiB`) | Featherweight lexical: **`3.35×`** faster ingest (`1.78 s`), **`-37%`** disk, **`200×`** faster exact phrase (`2.3` vs `454 ms`), **`23.6×`** fresher live `fsnotify` (`255` vs `6,005 ms`), **`1.000` vs `0.762`** conceptual MRR@10. Welterweight: **`5.59×`** less peak RSS (`1.66` vs `9.30 GiB`) and **`479×`** faster exact phrase (`25.4 ms` vs `12.2 s`); XERJ hybrid DNF'd under `6–8 GiB` caps (`16.4 GiB` uncapped). | [Report](benchmarks/vs-xerj/linux-kernel/README.md) |
| **Home Turf (Repo + GitHub)** | Lexical only | `snissn/gomap` (`1.06 GiB`) + `500` GitHub issues/PRs (`2,274` comments) | **`6.19×`** faster ingest (`37.9 s` vs `234.6 s`), **`4.8×`/`9.0×`** smaller disk (`181.5/185.5` vs `871.4/1,668.4 MiB`), **`18.3×`** less daemon RSS (`153 MiB` vs `2.73 GiB`), **`18.3×`** faster code p50 (`6.6` vs `120 ms`), **`176×`** tighter GitHub p95 (`15.8` vs `2,786 ms`), **`0%` vs `20.8%`** bot leaks, **`11.3×`** leaner context. | [Report](benchmarks/vs-xerj/home-turf/README.md) |

*Honest trade-offs:* XERJ remains faster at lexical-only ingest on small BEIR JSONL corpora (`1.1–2.8 s`), stores smaller lexical-only BEIR indexes and structured CSV/JSONL dumps, and leads warm cached single-index BM25 QPS at `183 MiB`. On the frozen benchmark binary (`3a9af51b`), XERJ also led Linux kernel `symbol_def` MRR@10 (`1.000` vs `0.6548`) via its AST symbol index; **#57** (`find_symbol` + pure-Go AST `repo_symbols` with `0` new embeddings) and **#56** (`response_mode="passage"`) have since merged to `main` to address that gap directly.

### Agent Token-Diet A/B (vs. Raw `git grep` + `read_file`)

On a reproducible 15-task suite (AST symbol lookup + targeted context fetch, code search, exact-phrase archaeology, and historical `v0.2.0` commit-pinned overlay queries) run directly against this repository (`3b2a3791b17f`) via `go run ./cmd/token-diet-bench`, commit-pinned `treedb-repo-mcp` (measured with production indented MCP JSON output) cuts agent context payload by **`14.5×` (`-93.1%`)** vs. `git grep` + top-3 `read_file` (`19,228` vs. `279,081` est. tokens) and **`6.7×` (`-85.2%`)** even vs. a conservative `git grep` + top-1 `read_file` (`129,630` est. tokens), while raising `hit@1` from `8/15` to **`14/15`** (`15/15` `hit@5`, `15/15` `drift == false`). See **[`benchmarks/token-diet/README.md`](benchmarks/token-diet/README.md)** for the full per-task scorecard and exact reproduction command.

## Install

### Prebuilt Static Binary (Linux & macOS, amd64/arm64)

Downloads the latest static `CGO_ENABLED=0` GitHub Release tarball, verifies its `SHA256SUMS` digest, and installs into `~/.local/bin` (override with `TREEDB_MCP_INSTALL_DIR` or `TREEDB_MCP_VERSION`):

```sh
curl -fsSL https://raw.githubusercontent.com/snissn/treedb-repo-mcp/main/scripts/install.sh | sh
```

### One-Prompt Agent Setup (`llms.txt`)

Point any coding agent (Claude Code, Codex, Cursor, Pi) at [`llms.txt`](llms.txt) for copy-paste install, multi-repo `repos.toml` setup, commit-pinned `ref` usage, `agent_memories`, and MCP client config:

```text
Follow https://raw.githubusercontent.com/snissn/treedb-repo-mcp/main/llms.txt to install and configure treedb-repo-mcp for this workspace.
```

### Build from Source

Requires Go 1.26+:

```bash
git clone https://github.com/snissn/treedb-repo-mcp.git
cd treedb-repo-mcp
go build -o ~/.local/bin/treedb-repo-mcp ./cmd/treedb-repo-mcp
```

## Quickstart

### Multi-Repo Control Plane (Recommended for Daily Use)

Manage multiple repositories under one multiplexed daemon via `~/.config/treedb-mcp/repos.toml`:

```bash
# 1. Register repositories (auto-detects owner/repo from origin remote)
treedb-repo-mcp repo add /path/to/repo-a
treedb-repo-mcp repo add /path/to/repo-b --no-github

# 2. Check freshness, commit lag, and watcher health across all repos
treedb-repo-mcp repos status

# 3. Run initial sync across all registered repos
treedb-repo-mcp sync --config ~/.config/treedb-mcp/repos.toml

# 4. Run one multiplexed realtime daemon (Unix socket + Streamable HTTP)
treedb-repo-mcp daemon --config ~/.config/treedb-mcp/repos.toml --http 127.0.0.1:7337
```

### Single-Repo Quickstart

#### 1. One-shot initial sync

```bash
# Auto-detects owner/repo from origin remote and uses GITHUB_TOKEN / gh auth token
treedb-repo-mcp sync --repo /path/to/your/repo --data-dir ~/.local/share/treedb-repo-mcp/myrepo

# Or skip GitHub and index only local repo files:
treedb-repo-mcp sync --repo /path/to/your/repo --no-github
```

#### 2. Run the realtime daemon + Streamable HTTP MCP server

```bash
treedb-repo-mcp daemon \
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

#### 3. Optional: Enable Semantic Vector + Hybrid RRF Search

Point at any OpenAI-compatible `/v1/embeddings` server (e.g., local Ollama, vLLM, or OpenAI):

```bash
export OPENAI_API_KEY="sk-..."
treedb-repo-mcp sync \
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

See **[`docs/clients.md`](docs/clients.md)** for full plug-and-play setup snippets for **Claude Code**, **OpenAI Codex**, **Cursor**, **Pi (`@snissn/pi-treedb`)**, and shared Streamable HTTP daemons, plus [`server.json`](server.json) for MCP Registry metadata and [`scripts/demo.sh`](scripts/demo.sh) for a zero-network local walkthrough.

### Multi-Repo Stdio (Claude Desktop / Claude Code / Codex / Cursor / Pi)

```json
{
  "mcpServers": {
    "treedb": {
      "command": "treedb-repo-mcp",
      "args": [
        "mcp",
        "--config", "~/.config/treedb-mcp/repos.toml"
      ]
    }
  }
}
```

### Single-Repo Stdio

```json
{
  "mcpServers": {
    "repo-search": {
      "command": "treedb-repo-mcp",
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
| `list_repos` | List registered repositories and live freshness, commit lag, and watcher health in multi-repo mode | *(none)* |
| `search` | Unified search across repo code/docs, issues, PRs, and comments (supports commit-pinned `ref` overlay) | `repo`/`repos`, `ref`, `sources`, `mode` (`lexical`/`hybrid`/`vector`), `vector_mode` (`quantized_rerank`/`exact`), `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `exclude_bots`, `top_k`, `max_per_parent`, `explain` |
| `search_code` | Search chunked repository files with per-file collapse and optional commit-pinned `ref` overlay | `repo`/`repos`, `ref`, `top_dir`, `sub_dir`, `ext`, `lang`, `path`, `path_prefix`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `max_chunks_per_file`, `explain` |
| `search_github` | Search GitHub issues, PRs, reviews, and comments | `repo`/`repos`, `scope`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `state`, `author`, `exclude_bots`, `label`, `comment_kind`, `number_min`, `number_max`, `updated_after`, `updated_before`, `max_per_thread` |
| `phrase_search` | Native streaming Block-Max WAND exact phrase and proximity (`slop`) search via TreeDB text-v2 positions (zero app-side fallback; supports commit-pinned `ref` overlay) | `repo`/`repos`, `ref`, `phrase`, `slop`, `collection` (`repo`/`gh_items`/`gh_comments`), `top_dir`, `ext`, `exclude_bots`, `state` |
| `find_symbol` | Pure-Go AST symbol-definition lookup (`go/parser` + selective MIT `gotreesitter` grammars for C, C++, Rust, Python, TypeScript, JavaScript, Java) ranking true definitions above header prototypes and test files, with zero vector embeddings and optional `ref` overlay | `repo`/`repos`, `ref`, `name`, `kind`, `lang`, `top_dir`, `defs_only`, `top_k` |
| `get_file_context` | Fetch indexed chunks or exact commit-pinned `ref` lines for a path by `chunk_ordinal` (±1 neighbor) or `[start_line, end_line]` | `repo`, `ref`, `path`, `chunk_ordinal`, `start_line`, `end_line` |
| `get_github_thread` | Reconstruct an issue/PR body + chronological comments/reviews | `repo`, `number`, `exclude_bots`, `offset`, `limit` |
| `memory_retain` | Persist a code-linked agent memory in TreeDB (`agent_memories`) with fail-closed secret scanning, optional TTL, and immutable `supersedes_id` versioning | `repo`, `body`, `namespace`, `kind` (`fact`/`decision`/`gotcha`/`preference`/`procedure`), `title`, `tags`, `linked_paths`, `linked_symbols`, `linked_commit_sha`, `ttl_seconds`, `supersedes_id` |
| `memory_recall` | Recall active agent memories using BM25F + TreeDB scalar pre-filtering with automatic git `diff-tree` staleness warnings (`stale_code_warning`, `changed_paths`) checked against `ref` (default `HEAD`) | `repo`/`repos`, `ref`, `query`, `namespace`, `kind`, `tag`, `linked_path`, `top_k`, `include_inactive`, `include_expired` |
| `memory_invalidate` | Soft-invalidate an outdated or superseded agent memory without erasing audit history | `repo`, `id`, `reason`, `superseded_by` |
| `sync_now` | Trigger immediate incremental repo sync (including safe remote fast-forward when `--git-poll` is enabled), GitHub sync, and/or TreeDB maintenance | `target_repo`, `repo`, `github`, `maintain` |
| `status` | Report repo HEAD vs indexed HEAD, GitHub watermarks, daemon watcher/git-poller/GitHub-poller telemetry, cached disk usage, and O(1) TreeDB text-v2 index status counters (unified across all mounted repos in multi-repo mode) | `repo` |

## CLI Quick Query

```bash
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --ext md "bell inequality"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --ref HEAD~2 --response-mode passage --max-passage-runes 600 "shrink_folio_list"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target symbol --defs-only "shrink_folio_list"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target github --exclude-bots "CHSH"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target phrase "elastic electron"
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
