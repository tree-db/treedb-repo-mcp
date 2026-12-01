# treedb-repo-mcp · TreeDB for Agents

[![CI](https://github.com/snissn/treedb-repo-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/snissn/treedb-repo-mcp/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/snissn/treedb-repo-mcp)](https://github.com/snissn/treedb-repo-mcp/releases)
[![npm](https://img.shields.io/npm/v/@snissn/pi-treedb?label=%40snissn%2Fpi-treedb)](https://www.npmjs.com/package/@snissn/pi-treedb)
[![License: MIT](https://img.shields.io/badge/License-MIT-emerald.svg)](LICENSE)

Commit-exact local code search, pure-Go AST symbols & call-graph/blast-radius (`code_graph`), GitHub issue/PR history, and code-linked agent memory in one static Go binary backed by **[TreeDB](https://treedb.dev)** — no JVM, no external database cluster, and zero stale-branch drift.

**[Website (`treedb.dev/agents`)](https://treedb.dev/agents)** · **[Benchmarks (`treedb.dev/benchmarks`)](https://treedb.dev/benchmarks)** · **[Client Setup (`docs/clients.md`)](docs/clients.md)** · **[`llms.txt`](https://treedb.dev/llms.txt)**

## Highlights

- **Commit-pinned fail-closed overlay search (`ref`):** Pass any commit SHA, branch, or tag (`ref="HEAD"`) to verify exact feature-branch state via in-memory `git diff-tree` / `git cat-file` delta overlays (`verified_commit`, `drift: false`).
- **Zero external models or services required:** Native TreeDB `text-v2` BM25F with Block-Max WAND pruning, streaming exact-phrase/proximity search, pure-Go AST symbol definitions (`go/parser` + `gotreesitter`), and packed v2 AST call-graph / blast-radius traversal (`code_graph`) run out of the box in ~`47 MiB` idle RAM.
- **Optional zero-dependency C99 CLI shim (`treedb-cli`):** Build via `make cli-shim` (`~30 KB` binary, `1.5–1.6 MiB` client RSS) for `1.11–1.83 ms` warm Unix-socket CLI queries without Go runtime startup overhead.
- **Code-linked agent memory (`agent_memories`):** Persist namespace-scoped decisions and gotchas (`memory_retain`, `memory_recall`, `memory_invalidate`) with a fail-closed secret-scanning gate and automatic `stale_code_warning` flags when linked files change.
- **Multi-repo control plane (`repos.toml`):** Watch and query multiple repositories under one multiplexed daemon (`repo add`, `repos status`, cross-repo fan-out, safe `--git-poll` fast-forwards, and incremental GitHub GraphQL sync with bot filtering).
- **Optional semantic vector & hybrid RRF search:** Plug in any OpenAI-compatible `/v1/embeddings` endpoint (Ollama, vLLM, TEI, llama.cpp, OpenAI) for quantized `scalar_u8` + FP32 rerank hybrid retrieval.

## Install

### Prebuilt Static Binary (Linux & macOS, `amd64`/`arm64`)

Downloads the latest static `CGO_ENABLED=0` GitHub Release tarball, verifies its `SHA256SUMS` digest, and installs into `~/.local/bin` (override with `TREEDB_MCP_INSTALL_DIR` or `TREEDB_MCP_VERSION`):

```sh
curl -fsSL https://treedb.dev/install.sh | sh
```

### One-Prompt Agent Setup (`llms.txt`)

Paste into Claude Code, Codex, Cursor, or Pi to install and configure `treedb-repo-mcp` automatically:

```text
Follow https://treedb.dev/llms.txt to install and configure treedb-repo-mcp for this workspace.
```

### Pi Coding Agent Extension (`@snissn/pi-treedb`)

Adds workspace-scoped auto-`HEAD` commit pinning, prompt-cache-safe first-turn `<treedb_memories>` recall with `[STALE CODE]` badges, `/treedb-stats`, and `pi-otel` OpenTelemetry spans:

```sh
pi install npm:@snissn/pi-treedb
```

### Build from Source (Go 1.26+)

```bash
git clone https://github.com/snissn/treedb-repo-mcp.git
cd treedb-repo-mcp
go build -o ~/.local/bin/treedb-repo-mcp ./cmd/treedb-repo-mcp
# Optional: build zero-dependency POSIX C99 Unix-socket CLI shim (~1.1–1.8 ms warm CLI, 1.5 MiB RSS)
make cli-shim && cp bin/treedb-cli ~/.local/bin/treedb-cli
```

## Quickstart

### Multi-Repo Control Plane (Recommended)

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

```bash
# Initial sync (uses GITHUB_TOKEN / gh auth token, or pass --no-github for local-only)
treedb-repo-mcp sync --repo /path/to/your/repo --data-dir ~/.local/share/treedb-repo-mcp/myrepo

# Start realtime fsnotify + git-poll + GitHub-poll daemon
treedb-repo-mcp daemon \
  --repo /path/to/your/repo \
  --data-dir ~/.local/share/treedb-repo-mcp/myrepo \
  --http 127.0.0.1:7337
```

By default the daemon polls the checked-out branch's upstream remote every `60s` (`--git-poll 1m`), safely fast-forwarding clean checkouts (`git merge --ff-only`) while skipping dirty, detached, unpushed-branch, or diverged checkouts without modifying local work (`--git-poll 0` disables remote git polling).

### Optional: Enable Semantic Vector + Hybrid RRF Search

Point both `sync` and `daemon` (or `mcp`) at any OpenAI-compatible `/v1/embeddings` server (Ollama, vLLM, TEI, or OpenAI). Because embedding endpoint settings are runtime-configured rather than persisted inside the database directory, pass the same `--embed-*` flags—or export `TREEDB_MCP_EMBED_*` once for both `sync` and `daemon`:

```bash
export OPENAI_API_KEY="sk-..."
export TREEDB_MCP_EMBED_PROVIDER="openai_compat"
export TREEDB_MCP_EMBED_URL="https://api.openai.com"
export TREEDB_MCP_EMBED_MODEL="text-embedding-3-small"
export TREEDB_MCP_EMBED_DIMS="1536"
export TREEDB_MCP_EMBED_API_KEY_ENV="OPENAI_API_KEY"
export TREEDB_MCP_EMBED_ENCODING_FORMAT="base64"
export TREEDB_MCP_EMBED_VECTOR_MODE="quantized_rerank"
export TREEDB_MCP_EMBED_MAX_TOKENS="8192"
export TREEDB_MCP_EMBED_QUERY_PREFIX="Represent this sentence for searching relevant passages: "

treedb-repo-mcp sync --repo /path/to/your/repo --data-dir ~/.local/share/treedb-repo-mcp/myrepo
treedb-repo-mcp daemon --repo /path/to/your/repo --data-dir ~/.local/share/treedb-repo-mcp/myrepo --http 127.0.0.1:7337
```

Supported embedding environment variables (matching `--embed-*` flags): `TREEDB_MCP_EMBED_PROVIDER`, `TREEDB_MCP_EMBED_DIMS`, `TREEDB_MCP_EMBED_URL`, `TREEDB_MCP_EMBED_MODEL`, `TREEDB_MCP_EMBED_API_KEY_ENV`, `TREEDB_MCP_EMBED_BATCH_SIZE` (default `128`), `TREEDB_MCP_EMBED_ENCODING_FORMAT` (`float` or `base64`), `TREEDB_MCP_EMBED_VECTOR_MODE` (`quantized_rerank` default or `exact`), `TREEDB_MCP_EMBED_MAX_TOKENS` (`0` disables), and `TREEDB_MCP_EMBED_QUERY_PREFIX`.

## Connecting MCP Clients

See **[`docs/clients.md`](docs/clients.md)** for full setup snippets across **Claude Code**, **OpenAI Codex**, **Cursor**, **Pi (`@snissn/pi-treedb`)**, and shared Streamable HTTP daemons, plus [`server.json`](server.json) for Official MCP Registry metadata and [`scripts/demo.sh`](scripts/demo.sh) for a zero-network local walkthrough.

### Multi-Repo Stdio (Claude Code / Codex / Cursor / Pi)

```json
{
  "mcpServers": {
    "treedb": {
      "command": "treedb-repo-mcp",
      "args": ["mcp", "--config", "~/.config/treedb-mcp/repos.toml"]
    }
  }
}
```

### Streamable HTTP (Shared Daemon)

```json
{
  "mcpServers": {
    "treedb": {
      "url": "http://127.0.0.1:7337/mcp"
    }
  }
}
```

## Benchmarks

### Agent Token-Diet A/B (vs. Raw `git grep` + `read_file`)

On a reproducible 15-task suite (AST symbol lookup + targeted context fetch, code search, exact-phrase archaeology, and historical `v0.2.0` commit-pinned overlay queries) run via `go run ./cmd/token-diet-bench`, commit-pinned `treedb-repo-mcp` (measured with exact production indented MCP JSON output) cuts agent context payload by **`14.5×` (`-93.1%`)** vs. `git grep` + top-3 `read_file` (`19,228` vs. `279,081` est. tokens) and **`6.7×` (`-85.2%`)** vs. `git grep` + top-1 `read_file` (`129,630` est. tokens), while raising `hit@1` from `8/15` to **`14/15`** (`15/15` `hit@5`, `15/15` `drift == false`). See **[`benchmarks/token-diet/README.md`](benchmarks/token-diet/README.md)**.

### Bare-Metal NVMe Comparison (vs. CodeGraph `v1.6.7` & CodeDB `v0.2.5864`)

Head-to-head bare-metal Linux NVMe benchmarks (`--iters 15`) comparing `treedb-repo-mcp` (Warm RPC, Thin C CLI `treedb-cli`, Warm Go CLI, and Cold `--direct`) against **`colbymchenry/codegraph` `v1.6.7`** (Rust kernel + SQLite) and **`justrach/codedb` `v0.2.5864`** (Zig) across `snissn/treedb-repo-mcp` (`185` files) and `snissn/gomap` (`13,320` files). See **[`benchmarks/vs-codegraph-codedb/README.md`](benchmarks/vs-codegraph-codedb/README.md)** for full tables, raw JSON, and caveats:

- **Compressed Disk (`13,320` files):** **`292.36 MiB`** (**#1 smallest**: **`2.51×` smaller** than CodeGraph `732.44 MiB` and **`2.41×` smaller** than CodeDB `705.48 MiB`).
- **Cold Index & Peak RSS (`13,320` files):** **`19.00 s`** (`3.16×` faster than CodeGraph `60.10 s`) and **`1,202.7 MiB` peak RSS** (**#1 lowest**: **`3.66×` lower** than CodeGraph `4,396.0 MiB` and **`1.88×` lower** than CodeDB `2,265.0 MiB`).
- **Warm RPC & Thin C CLI (`13,320` files):** Warm RPC hits **`0.20 ms`** symbol (`5.0×` < CodeDB, `664×` < CodeGraph), **`0.11 ms`** callers (`10.6×` < CodeDB, `1,101×` < CodeGraph), **`0.84 ms`** exact-phrase search (**#1**, `1.23×` < CodeDB `1.03 ms`, `97.2×` < CodeGraph `81.7 ms`), **`1.69 ms`** call path (`782×` < CodeGraph), and **`2.37 ms`** bounded impact (`57.1 KB` vs. CodeGraph's `1.43 MB` dump). Optional `treedb-cli` (`1.5–1.6 MiB` RSS) hits `1.11–1.83 ms` on symbol/callers/search (beating CodeDB callers on `gomap` and sweeping all 5 queries on `treedb-repo-mcp`).
- **Live Unindexed Feature-Branch Freshness:** **Only `treedb-repo-mcp` passes (`ref=HEAD`, `drift: false` in `10.23 ms` first-query warm RPC / `2.68 ms` cached / `11.07 ms` `treedb-cli`)** — both CodeGraph and CodeDB return stale results until re-indexed. *(Honest caveat: CodeDB's Zig cold indexer `0.26 s` / `7.36 s` and `13.3k`-file warm `impact`/`callpath` `1.45` / `1.42 ms` remain fastest for single-repo structural lookups.)*

### Bare-Metal NVMe Comparison (vs. XERJ)

Head-to-head bare-metal NVMe benchmarks comparing **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`) against **`xerj v1.0.0-rc.105`** across five suites (sharing the identical local GPU `BAAI/bge-m3` server for optional hybrid/vector runs). See **[`benchmarks/vs-xerj/README.md`](benchmarks/vs-xerj/README.md)** for full scorecards, raw JSON artifacts, and reproduction commands.

#### Without Embeddings (Lexical — Default) vs. With Embeddings (Optional Hybrid)

Out of the box, `treedb-repo-mcp` runs **without embeddings**. When optional semantic embeddings are enabled, **~95%–98% of hybrid ingest wall time is added hybrid overhead** (dominated by GPU `BAAI/bge-m3` embedding generation plus vector column/graph construction) rather than lexical indexing:

| Corpus | TreeDB Lexical (No Embeds) | TreeDB Hybrid (`bge-m3` GPU) | Hybrid Overhead vs. Lexical | XERJ Lexical → Hybrid |
| --- | ---: | ---: | ---: | ---: |
| **Linux Featherweight** (`7.1 MiB`, `284` files) | **`1.78 s`** (`12.4 MiB`, `2.3–2.9 ms` p50) | **`82.05 s`** (`39.8 MiB`, `3,052` embeds, `50.8 ms` p50) | **`97.8%`** | `5.96 s → 91.27 s` (`17,774` embeds, `86.2 MiB`) |
| **Linux Welterweight** (`182.6 MiB`, `21.6k` files) | **`57.98 s`** (`294.6 MiB`, `6.2–11.7 ms` p50) | **`2,177.7 s`** *(36.3 min, ~1.03 GiB RSS)* | **`97.3%`** | `81.30 s → 2,395.7 s` *(DNF under 6–8 GiB query caps)* |
| **BEIR `NFCorpus`** (`3,633` docs) | `2.26 s` (`13.9 MiB`, `3.1 ms` p50) | **`41.85 s`** (`48.6 MiB`, `4,320` embeds, `52.5 ms` p50) | **`94.6%`** | `1.04 s → 54.39 s` (`15,799` embeds, `90.6 MiB`) |
| **BEIR `SciFact`** (`5,183` docs) | `2.94 s` (`17.7 MiB`, `5.5 ms` p50) | **`58.72 s`** (`68.9 MiB`, `5,859` embeds, `55.3 ms` p50) | **`95.0%`** | `1.12 s → 74.88 s` (`20,988` embeds, `110.4 MiB`) |
| **BEIR `FiQA-2018`** (`57,638` docs) | `23.00 s` (`122.6 MiB`, `18.7 ms` p50) | **`433.41 s`** (`705.4 MiB`, `60,156` embeds, `65.1 ms` p50) | **`94.7%`** | `2.81 s → 451.14 s` (`124,369` embeds, `1,588 ms` p50) |

#### Full 5-Suite Scorecard

| Suite | Mode(s) | Corpus | Headline Results (`treedb-repo-mcp` WAL-on vs. `xerj v1.0.0-rc.105`) | Details |
| --- | --- | --- | --- | --- |
| **Exact Phrase & Rust Code** | Lexical only | `xerj-org/xerj` (`537` `.rs` files, `21.4 MiB`, `300` queries) | Faster ingest (`5.21 s` vs `5.43 s`), **`0.9808` vs `0.6023`** exact-phrase MRR@10, **`2.31×`** higher symbol-word MRR@10 (`0.9215` vs `0.3990`), **`62×`** faster cold p50 (`2.7 ms` vs `167 ms`), **`26×`** less daemon RSS (`204 MiB` vs `5.21 GiB`). | [Report](benchmarks/vs-xerj/search-exact-phrase/README.md) |
| **Perf-Gate & 120s Idle** | Lexical only | XERJ `gen_corpus.py` (`100.4 MiB` code+md / `200 MiB` smoke) | On code+md parity: **`1.76×`** faster ingest (`30.2 s` vs `53.2 s`), **`31%`** smaller durable disk (`133.6` vs `192.9 MiB`), **`4.1×`** faster uncached queries (`8.4` vs `34.0 ms`), **`7.3×`** less idle RSS (`47–48` vs `346 MiB`). | [Report](benchmarks/vs-xerj/perf-gate/README.md) |
| **BEIR Public Retrieval** | Lexical + Hybrid | `NFCorpus` (`3.6k`), `SciFact` (`5.2k`), `FiQA-2018` (`57.6k`) | **6-for-6 Lexical + Hybrid nDCG@10 sweep** (`pytrec_eval`). On `FiQA`: **`24.4×`** faster hybrid p50 (`65.1 ms` vs `1,588 ms`), **`+10.9%`** vector-only nDCG@10 (`0.4116` vs `0.3710`), **`3.0×–13.2×`** less hybrid daemon RSS. | [Report](benchmarks/vs-xerj/beir/README.md) |
| **Linux Kernel (`v6.12`)** | Lexical + Hybrid | `torvalds/linux` Featherweight (`7.1 MiB`, 5 rounds) & Welterweight (`182.6 MiB`) | Featherweight lexical: **`3.35×`** faster ingest (`1.78 s`), **`-37%`** disk, **`200×`** faster exact phrase (`2.3` vs `454 ms`), **`23.6×`** fresher live `fsnotify` (`255` vs `6,005 ms`), **`1.000` vs `0.762`** conceptual MRR@10. Welterweight: **`5.59×`** less peak RSS (`1.66` vs `9.30 GiB`) and **`479×`** faster exact phrase (`25.4 ms` vs `12.2 s`); XERJ hybrid DNF'd under `6–8 GiB` caps (`16.4 GiB` uncapped). | [Report](benchmarks/vs-xerj/linux-kernel/README.md) |
| **Home Turf (Repo + GitHub)** | Lexical only | `snissn/gomap` (`1.06 GiB`) + `500` GitHub issues/PRs (`2,274` comments) | **`6.19×`** faster ingest (`37.9 s` vs `234.6 s`), **`4.8×`/`9.0×`** smaller disk (`181.5/185.5` vs `871.4/1,668.4 MiB`), **`18.3×`** less daemon RSS (`153 MiB` vs `2.73 GiB`), **`18.3×`** faster code p50 (`6.6` vs `120 ms`), **`176×`** tighter GitHub p95 (`15.8` vs `2,786 ms`), **`0%` vs `20.8%`** bot leaks, **`11.3×`** leaner context. | [Report](benchmarks/vs-xerj/home-turf/README.md) |

*Honest trade-offs:* XERJ remains faster at lexical-only ingest on small BEIR JSONL corpora (`1.1–2.8 s`), stores smaller lexical-only BEIR indexes and structured CSV/JSONL dumps, and leads warm cached single-index BM25 QPS at `183 MiB`. On the earlier pre-AST benchmark snapshot (`3a9af51b`), XERJ also led Linux kernel `symbol_def` MRR@10 (`1.000` vs `0.6548`); pure-Go AST `find_symbol` (`repo_symbols`, zero vector embeddings) and `response_mode="passage"` have since shipped on `main` to address symbol-definition lookup and compact passage extraction directly.

## MCP Tools (13 Total)

| Tool | Description | Key Filters / Parameters |
| --- | --- | --- |
| `list_repos` | List registered repositories and live freshness, commit lag, and watcher health in multi-repo mode | *(none)* |
| `search` | Unified search across repo code/docs, issues, PRs, and comments (supports commit-pinned `ref` overlay) | `repo`/`repos`, `ref`, `sources`, `mode` (`lexical`/`hybrid`/`vector`), `vector_mode` (`quantized_rerank`/`exact`), `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `exclude_bots`, `top_k`, `max_per_parent`, `explain` |
| `search_code` | Search chunked repository files with per-file collapse and optional commit-pinned `ref` overlay | `repo`/`repos`, `ref`, `top_dir`, `sub_dir`, `ext`, `lang`, `path`, `path_prefix`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `max_chunks_per_file`, `explain` |
| `search_github` | Search GitHub issues, PRs, reviews, and comments | `repo`/`repos`, `scope`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `state`, `author`, `exclude_bots`, `label`, `comment_kind`, `number_min`, `number_max`, `updated_after`, `updated_before`, `max_per_thread` |
| `phrase_search` | Native streaming Block-Max WAND exact phrase and proximity (`slop`) search via TreeDB text-v2 positions | `repo`/`repos`, `ref`, `phrase`, `slop`, `collection` (`repo`/`gh_items`/`gh_comments`), `top_dir`, `ext`, `exclude_bots`, `state` |
| `find_symbol` | Pure-Go AST symbol-definition lookup (`go/parser` + MIT `gotreesitter` grammars for C, C++, Rust, Python, TypeScript, JavaScript, Java) | `repo`/`repos`, `ref`, `name`, `kind`, `lang`, `top_dir`, `defs_only`, `include_body`, `top_k` |
| `code_graph` | AST call-graph traversal: callers, callees, multi-hop blast-radius/impact, shortest call path (`A -> B`), and one-shot summary with commit-pinned `ref` overlay | `repo`, `ref`, `symbol`, `target`, `path`, `mode`, `depth`, `include_body`, `include_tests`, `top_k` |
| `get_file_context` | Fetch indexed chunks or exact commit-pinned `ref` lines for a path by `chunk_ordinal` (±1 neighbor) or `[start_line, end_line]` | `repo`, `ref`, `path`, `chunk_ordinal`, `start_line`, `end_line` |
| `get_github_thread` | Reconstruct an issue/PR body + chronological comments/reviews | `repo`, `number`, `exclude_bots`, `offset`, `limit` |
| `memory_retain` | Persist a code-linked agent memory in TreeDB (`agent_memories`) with fail-closed secret scanning, optional TTL, and immutable `supersedes_id` versioning | `repo`, `body`, `namespace`, `kind` (`fact`/`decision`/`gotcha`/`preference`/`procedure`), `title`, `tags`, `linked_paths`, `linked_symbols`, `linked_commit_sha`, `ttl_seconds`, `supersedes_id` |
| `memory_recall` | Recall active agent memories using BM25F + TreeDB scalar pre-filtering with automatic git `diff-tree` staleness warnings (`stale_code_warning`, `changed_paths`) checked against `ref` | `repo`/`repos`, `ref`, `query`, `namespace`, `kind`, `tag`, `linked_path`, `top_k`, `include_inactive`, `include_expired` |
| `memory_invalidate` | Soft-invalidate an outdated or superseded agent memory without erasing audit history | `repo`, `id`, `reason`, `superseded_by` |
| `sync_now` | Trigger immediate incremental repo sync, GitHub sync, and/or TreeDB maintenance | `target_repo`, `repo`, `github`, `maintain` |
| `status` | Report repo HEAD vs indexed HEAD, GitHub watermarks, watcher/poller telemetry, disk usage, and O(1) TreeDB text-v2 status counters | `repo` |

## CLI Quick Query

```bash
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --ext md "bell inequality"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --ref HEAD~2 --response-mode passage --max-passage-runes 600 "shrink_folio_list"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target symbol --defs-only "shrink_folio_list"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target github --exclude-bots "CHSH"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target phrase "elastic electron"
```

## Bundled Agent Skills

Portable agent skills under `skills/` (compatible with Antigravity, Codex, Claude Code, and Pi):

- [`skills/treedb-repo-mcp-search`](skills/treedb-repo-mcp-search/SKILL.md) — Search playbook, O(1) `status` checks, native Block-Max WAND `phrase_search`, filters, context reconstruction, and helper script [`scripts/mcp_call.py`](skills/treedb-repo-mcp-search/scripts/mcp_call.py).
- [`skills/treedb-repo-mcp-ops`](skills/treedb-repo-mcp-ops/SKILL.md) — Installation, indexing, optional semantic embeddings, MCP client wiring, daemon supervision, and safe store regeneration.

```bash
cp -R skills/treedb-repo-mcp-search skills/treedb-repo-mcp-ops ~/.codex/skills/
```

## License

[MIT](LICENSE)
