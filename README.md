# treedb-repo-mcp · TreeDB for Agents

[![CI](https://github.com/tree-db/treedb-repo-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/tree-db/treedb-repo-mcp/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/tree-db/treedb-repo-mcp)](https://github.com/tree-db/treedb-repo-mcp/releases)
[![npm](https://img.shields.io/npm/v/@snissn/pi-treedb?label=%40snissn%2Fpi-treedb)](https://www.npmjs.com/package/@snissn/pi-treedb)
[![License: MIT](https://img.shields.io/badge/License-MIT-emerald.svg)](LICENSE)

Commit-exact local code search, pure-Go AST symbols & call-graph/blast-radius (`code_graph`), GitHub issue/PR history, and code-linked agent memory in one static Go binary backed by **[TreeDB](https://treedb.dev)** — no JVM, no external database cluster, and zero stale-branch drift.

**[Website (`treedb.ai`)](https://treedb.ai)** · **[Code Review (`treedb.ai/code-review`)](https://treedb.ai/code-review)** · **[Benchmarks (`treedb.ai/benchmarks`)](https://treedb.ai/benchmarks)** · **[Client Setup (`docs/clients.md`)](docs/clients.md)** · **[`llms.txt`](https://treedb.ai/llms.txt)**

## Highlights

- **Commit-pinned fail-closed overlay search (`ref`):** Pass any commit SHA, branch, or tag (`ref="HEAD"`) to verify exact feature-branch state via in-memory `git diff-tree` / `git cat-file` delta overlays (`verified_commit`, `drift: false`).
- **Automated PR code review (`review_context` & `[auto_review]`):** Commit-exact PR context-assembly workflow (`review_context` + batched `get_file_context` caller-source fetch when caller spans are present: `52.0–253.1 ms` p50, `279.4×–6,987.7×` smaller payload than grep/read, `0` drift) with `<= 16 KiB` paged views (`outline`, `evidence`, `hunks`), cross-package boundaries, static test-reachability, cached CI-gate topology, co-change siblings, semantic clones, cross-repo fleet callers, opt-in Go `go/types` / `-gcflags=-m` static analyzers, and a single-pass review pipeline (`max_followup_rounds = 2` `confirm` → `cross_file` + Turn-0 `<treedb-review-dossier>` on `pi`, `codex`, and `codex-alpha`). Runs locally in your IDE (`--profile=review`) or autonomously across your GitHub org via 8 CLI harnesses (`pi`, `codex`, `codex-alpha`, `claude`, `gemini`, `opencode`, `agy`, `command`) with GitHub App auth + HMAC webhooks. See **[`docs/code-review.md`](docs/code-review.md)**, **[`docs/codex-code-review.md`](docs/codex-code-review.md)**, and **[`benchmarks/code-review/RESULTS.md`](benchmarks/code-review/RESULTS.md)**.
- **Zero external models or services required:** Native TreeDB `text-v2` BM25F with Block-Max WAND pruning, streaming exact-phrase/proximity search, pure-Go AST symbol definitions (`go/parser` + `gotreesitter`), and packed v2 AST call-graph / blast-radius traversal (`code_graph`) run out of the box in ~`47 MiB` idle RAM.
- **Optional zero-dependency C99 CLI shim (`treedb-cli`):** Build via `make cli-shim` (`~30 KB` binary, `1.5–1.6 MiB` client RSS) for `1.11–1.83 ms` warm Unix-socket CLI queries without Go runtime startup overhead.
- **Code-linked agent memory & multi-agent coordination (`agent_memories`, `agent_leases`, `agent_messages`):** Persist namespace-scoped decisions, handoffs, and entity graphs (`memory_pack`, `memory_retain`, `memory_recall`, `memory_handoff`, `memory_graph`, `memory_invalidate`) with a fail-closed secret-scanning gate and automatic `stale_code_warning` flags when linked files change — plus canonical repo-alias normalization, compact peer discovery (`agent_activity`), session-bound unified inbox & `GET /mcp` Streamable HTTP SSE push (`agent_message`), optional cooperative heartbeat leases with `lease_id`-only ops, path-overlap checks, audited overrides, and automatic semantic overlap warnings on vector-enabled repos (`agent_lease`, `register_turn`), and an embedded web `/dashboard` UI (in both multi-repo `daemon --http` and standalone `memory-serve --http`).
- **Multi-repo control plane (`repos.toml`):** Watch and query multiple repositories under one multiplexed daemon (`repo add`, `repos status`, cross-repo fan-out, safe `--git-poll` fast-forwards, incremental GitHub GraphQL sync with bot filtering, and automatic physical release-pack hydration on `register_repo`).
- **Zero-clone physical release packs (CI publish → instant MCP):** Publish verified, SHA-versioned physical TreeDB packs (`.tar.zst` + manifest + `.sha256`) from GitHub Actions via [`action.yml`](action.yml) and query any repo with zero `git clone` (`treedb-repo-mcp mcp --pack owner/repo --refresh-interval 60s`, `query --pack`, `fetch`, `cache`). See [`docs/ci-indexing.md`](docs/ci-indexing.md).
- **Local PDF & rich document corpora (`--dir`, `--profile=docs`):** Index non-git folders of PDFs and rich office/web/ebook formats (`.docx`, `.xlsx`, `.pptx`, `.html`/`.htm`, `.epub` via pure-Go zero-dependency extractors; opt in on git repos via `--index-pdfs` / `--index-rich-docs`), with auto-provisioned LiteParse (`lit` `crates-v2.21.5`) + selective local `LightOnOCR-3-0.8B` OCR for PDFs, O(1) outline & page/sheet/slide MCP reads, SHA-256 `[STALE_DOC_DRIFT]` page anchors (`paper.pdf#p4`), and zero-clone portable packs.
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

### Codex inbox notifications on macOS

For a shared HTTP daemon, opt in once per Mac. Substitute your daemon URL and review the four new hooks in Codex with `/hooks` before starting a new thread.

```sh
treedb-repo-mcp setup --client codex --url http://127.0.0.1:7337/mcp --codex-bridge
```

Active threads get inbox reminders for direct messages and broadcasts at the next supported hook. Idle wakeups require a separate, explicit one-shot wait. See [requirements, verification and removal](docs/clients.md#codex-inbox-notifications-on-macos).

### Pi Coding Agent (`setup --client pi` & `@snissn/pi-treedb`)

Configure `~/.pi/agent/mcp.json` (with hybrid `codemode` + `toolExposure` promoting `batch_query`, `find_symbol`, `search_code`, `code_graph`, and `memory_pack` to `"direct"`), bundled skills (`~/.pi/agent/skills/`), and `~/.pi/agent/AGENTS.md` in one command — then optionally install `@snissn/pi-treedb` for workspace-scoped auto-`HEAD` commit pinning, prompt-cache-safe first-turn `<treedb_memories>` recall with `[STALE CODE]` badges, `/treedb-stats` / `/treedb-status` / `/treedb-refresh`, and `pi-otel` OpenTelemetry spans (`0.2.0` defaults to local stdio and requires `--treedb-url` or `TREEDB_MCP_URL` for shared HTTP daemons; native `mcp.json` reuse, live SSE coordination push, and `/treedb-inbox` + `/treedb-peers` arrive with `@snissn/pi-treedb` `0.3.0`, tracked in [#495](https://github.com/tree-db/treedb-repo-mcp/issues/495)):

```sh
treedb-repo-mcp setup --client pi                              # or add --url http://127.0.0.1:7337/mcp
pi install npm:@snissn/pi-treedb                               # in 0.2.0, pass --treedb-url or TREEDB_MCP_URL for a shared HTTP daemon
```

### Build from Source (Go 1.26+)

```bash
git clone https://github.com/tree-db/treedb-repo-mcp.git
cd treedb-repo-mcp
go build -o ~/.local/bin/treedb-repo-mcp ./cmd/treedb-repo-mcp
# Optional: build zero-dependency POSIX C99 Unix-socket CLI shim (~1.1–1.8 ms warm CLI, 1.5 MiB RSS)
make cli-shim && cp bin/treedb-cli ~/.local/bin/treedb-cli
```

## Quickstart

### Zero-Clone Physical Release Packs (CI Publish → Instant MCP)

1. **Publish verified physical packs in CI:** Add the workflow from **[`docs/ci-indexing.md`](docs/ci-indexing.md)** (`uses: tree-db/treedb-repo-mcp@main`; see this repo's dogfood example in [`.github/workflows/treedb-index.yml`](.github/workflows/treedb-index.yml), which uses local `uses: ./`) to incrementally sync, run fail-closed `verify-pack`, and non-clobberingly publish generation-versioned `treedb-index-<shortsha>-r<run>-<attempt>.tar.zst` + `treedb-index-manifest.json` + checksum sidecars to a rolling GitHub Release (with automatic cache-miss release bootstrap and `pack-format: legacy` opt-in fallback). The rolling release preflight plans by default and protects the live pack, prior publications, reader pins, assets younger than 48 hours, and foreign assets. See [capacity and dry runs](docs/ci-indexing.md#capacity-and-dry-runs) for serialization, preview and opt-in orphan recovery.
2. **Query with zero `git clone`:**

```bash
# Serve MCP over stdio (or add --http 127.0.0.1:7337) with automatic 60s hot-swap refresh
treedb-repo-mcp mcp --pack tree-db/treedb-repo-mcp --refresh-interval 60s

# One-shot zero-clone CLI queries and pack status
treedb-repo-mcp query --pack tree-db/treedb-repo-mcp --target code "PackPhysicalStore"
treedb-repo-mcp query --pack tree-db/treedb-repo-mcp --target symbol --defs-only "VerifyPack"
treedb-repo-mcp status --pack tree-db/treedb-repo-mcp

# Try pre-built public zero-server HTTP Range document packs (zero clone, zero local .log/.tca segments)
treedb-repo-mcp query --pack tree-db/treedb-repo-mcp@treedb-pack-ietf-rfcs --remote-range "HTTP conditional validator If-Range 206 Partial Content"
treedb-repo-mcp query --pack tree-db/treedb-repo-mcp@treedb-pack-arxiv-classics --remote-range "scaled dot-product attention multi-head transformer"
treedb-repo-mcp mcp --pack tree-db/treedb-repo-mcp@treedb-pack-arxiv-classics --remote-range --profile=docs

# Pre-fetch into the local pack cache or inspect / prune cached generations
treedb-repo-mcp fetch tree-db/treedb-repo-mcp@treedb-index-latest
treedb-repo-mcp cache ls
treedb-repo-mcp cache prune --budget-bytes 4294967296
```

Multi-repo daemons calling `register_repo(github_repo="owner/repo")` also auto-hydrate published physical packs before falling back to local indexing.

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

For automated PR review (`[auto_review]`) or org discovery, the **recommended configuration** uses a dedicated **GitHub App** (`[github_auth]`, isolated `5,000+` req/hr quota) plus **HMAC-verified webhooks** (`POST /webhooks/github`, `webhook_secret_env`) to avoid sharing your personal `GITHUB_TOKEN` rate limit. See **[`docs/github-app-and-webhooks.md`](docs/github-app-and-webhooks.md)** and the starter template **[`examples/pr-review-demo/repos.github-app.example.toml`](examples/pr-review-demo/repos.github-app.example.toml)**.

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

### Local PDF & Document Corpora

Index any local folder of PDFs and rich documents (`.docx`, `.xlsx`, `.pptx`, `.html`/`.htm`, `.epub`, plus Markdown/code) without a `.git` repository — passing `--dir /path/to/docs` automatically detects `source_kind=corpus`, enables PDF indexing and pure-Go rich-document extraction (`1500/220` Small-to-Big page/sheet/slide-aware chunks + `doc_outlines` + `is_references` down-weighting; see [`benchmarks/pdf-retrieval/RESULTS.md`](benchmarks/pdf-retrieval/RESULTS.md)), and skips GitHub polling. On git repositories, pass `--index-pdfs` and/or `--index-rich-docs` to opt in without re-indexing code files, or declare corpora in `repos.toml` using the `[[sources]]` alias:

- **Minimal 2-piece extraction stack:** Auto-provisions pinned LiteParse (`lit` `crates-v2.21.5`, SHA-256 verified, windowed 32-page `--no-ocr` extraction + `is-complex` triage) and routes only flagged complex/scanned pages to selective local GPU OCR (**`LightOnOCR-3-0.8B`** via managed `llama-server`, auto-sleeping to `0 MB` after `5m` idle). The managed server reads up to four pages at once, each with its own context, and a page that fails is asked for again a limited number of times. A page that still cannot be read keeps its own text and costs only itself; the file is read again after 10 minutes, 1 hour and 6 hours (hourly while the OCR server is down). A file without any usable result keeps what was indexed before; if that is not its present content, `sync` ends with an error that counts such files, and `snapshot` and `pack` refuse to publish. Control OCR with `--pdf-ocr=auto|all|off|cmd` or plug in a zero-VRAM external CLI via `--pdf-ocr-cmd` (local CLI flags or local `repos.toml` only — blocked on remote MCP / Dashboard `register_repo` for security; supports `{{image}}`/`{image}` and `{{page}}`/`{page}` placeholders inside an isolated temp dir with `TREEDB_PDF_OCR_CHILD=1` recursion guard).
- **Lean MCP doc surface (`--profile=docs`):** Exposes a compact `tools/list` (`< 6 KB`: `search`, `phrase_search`, `get_file_context`, `doc_graph`, `list_repos`, `status`, plus `register_repo` in multi-repo mode) with `author` / `page_min` / `page_max` filters, inline collision-free OKF v0.3 qualifiers (`okf:type=`, `okf:tag=`, `okf:trust=human|machine|unverified`, `okf:status=stable|draft|deprecated|any`, `okf:fresh`, `okf:bundle=`) + automatic deprecation down-ranking, O(1) outline & page-range reads (`get_file_context` `outline=true`, `start_page`, `end_page`), TreeDB-native document citation & OKF bundle graph queries (`doc_graph` `summary`/`citations`/`cited_by`/`path`/`okf` across arXiv/DOI/RFC/relative/OKF paths), on-demand page PNG rendering (`include_image=true`, failing closed to text + diagnostic note when raw PDFs are absent), and non-git SHA-256 `[STALE_DOC_DRIFT]` memory anchors (`paper.pdf#p4` / `paper.pdf#page=12`).
- **Zero-clone portable & zero-server HTTP Range PDF packs:** Pack a PDF corpus into a single verified `.tar.zst` physical TreeDB snapshot—or emit a static HTTP/S3/R2 remote-range layout (`--emit-remote-layout=true`) so clients download only the tiny `treedb-index-meta-*.tar.zst` metadata archive and fetch `.log`/`.tca` blocks on demand via HTTP `Range` requests (with `0` local segment files and `0` HTTP Range requests on warm cached repeats):

```bash
# 1. Index a local document directory (auto-detects source_kind=corpus, index_pdfs=true, index_rich_docs=true)
treedb-repo-mcp sync --dir /path/to/docs --data-dir /path/to/treedb-docs-data

# 2. Serve with the lean docs MCP profile (stdio, or `daemon --dir ... --http 127.0.0.1:7337 --profile=docs`)
treedb-repo-mcp mcp --dir /path/to/docs --data-dir /path/to/treedb-docs-data --profile=docs

# 3. Optional: override OCR mode (auto | all | off | cmd) or opt into PDFs/rich docs on a git repo
treedb-repo-mcp sync --dir /path/to/docs --pdf-ocr off
treedb-repo-mcp sync --dir /path/to/docs --pdf-ocr cmd --pdf-ocr-cmd "my-ocr-cli {{image}} --page {{page}}"
treedb-repo-mcp sync --repo /path/to/git-repo --index-pdfs --index-rich-docs

# 4. Build, verify, and serve a zero-clone portable PDF pack (works after raw PDFs are removed)
treedb-repo-mcp pack --dir /path/to/pdfs --sync --out /tmp/papers-pack
treedb-repo-mcp verify-pack --dir /tmp/papers-pack --smoke-query "scaled dot-product"
treedb-repo-mcp mcp --pack /path/to/unpacked-pack --profile=docs

# 5. Zero-server HTTP/S3/R2 remote-range document pack (publish static files, query over HTTP Range)
treedb-repo-mcp pack --dir /path/to/pdfs --sync --emit-remote-layout=true --out /tmp/papers-remote-pack
treedb-repo-mcp verify-pack --dir /tmp/papers-remote-pack
# Upload /tmp/papers-remote-pack/{treedb-index-manifest.json,treedb-index-meta-*.tar.zst,treedb-seg-*} to S3/R2/HTTP, then query directly:
treedb-repo-mcp mcp --pack https://cdn.example.com/packs/papers --profile=docs
```

Multi-source `repos.toml` (`[[sources]]` alias alongside `[[repos]]`):

```toml
[[sources]]
name = "research-papers"
path = "/path/to/pdfs"
source_kind = "corpus"
pdf_ocr = "auto"
```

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

See **[`docs/clients.md`](docs/clients.md)** for full setup snippets across **Claude Code**, **OpenAI Codex**, **Cursor**, **Pi (`setup --client pi` with hybrid `toolExposure` + `@snissn/pi-treedb`)**, and shared Streamable HTTP daemons, plus [`server.json`](server.json) for Official MCP Registry metadata and [`scripts/demo.sh`](scripts/demo.sh) for a zero-network local walkthrough.

**Claude Code** also has a plugin that adds dashboard presence and live peer messages. See **[`docs/claude-code.md`](docs/claude-code.md)**:

```sh
claude plugin marketplace add tree-db/treedb-repo-mcp
claude plugin install treedb@treedb --config server_url=http://127.0.0.1:7337/mcp
```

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

### Automated PR Code Review (`review_context`, Model Ablation & Billed-USD Forensics)

Reproducible 3-track evaluation suite plus matched provider-USD prefix-cache forensics across `treedb-repo-mcp`, `grafana/grafana`, `sentry`, and live `tree-db/*` PRs. See **[`benchmarks/code-review/RESULTS.md`](benchmarks/code-review/RESULTS.md)** and **[`docs/code-review.md`](docs/code-review.md)**:

- **Deterministic PR-review context (`run_systems_bench.py`, `host185` NVMe, `0` drift):** The `review_context` + batched `get_file_context` caller-source workflow cuts PR context payloads **`279.4×–6,987.7×`** vs. `git diff`/`git grep` + full-file reads (`28.5–35.1 KB` vs. `9.81–217.66 MB`) and runs **`9.1×–88.3×` faster** (`52.0–253.1 ms` p50).
- **Clean-PR false-positive control (`fresh_and_clean_n20.json`, plus separate Wave 5 / `#556` controls):** On the Wave 2 ten-control cohort (`claude-sonnet-5-5`), diff-only review (`arm0`) flagged `50%–70%` of clean PRs, vanilla repo-aware `arm1` flagged `20%` (`2/10`), and TreeDB-configured `arm2`/`arm3` flagged **`10%`** (`1/10`)—with `0.0` organic MCP calls/PR because Claude deferred MCP tools behind `ToolSearch` (`1.4–1.6` local calls), so that cohort compares configurations rather than isolating MCP context calls. Separately, targeted Wave 5 (`arm4_treedb_review_v2` calling `review_context`) and `#556` clean-control repeats held **`0%`** FP.
- **Live 5-PR ablation vs. hosted Codex & CodeRabbit (`#256, #247, #480, #478, #152`):** With identical `review_context` + `--profile=review`, all **10/10** `gpt-6.3-astra (medium)` findings (`4` `HIGH`, `100%` precision, `78.7 s` median) and all **14/14** older `gpt-6.2-sol (medium)` findings (`100%` precision; recall not measured in this 5-PR comparison) were verified, vs. hosted Codex (`4` exact-head / `9` all pushes) and CodeRabbit (`7` exact-head / `32` all pushes, `78%` Minor nits). All 5 TreeDB configs caught a cross-repo `HIGH` sandbox-bypass bug on `tree-db/treedb-site#152` missed by both hosted bots.
- **Billed-USD & prefix-cache forensics (`#556` / `#560`, `review_cost.py` + `review_turns.py`):** Pairing `<= 16 KiB` `review_context(view="evidence")` with Turn-1 parallel kickoff (Phase A `#588`) cut aggregate requests **`-33.3%`**, cached input **`-37.9%`**, and actual provider USD **`-39.7%`** (`100%` verified MCP calls, `0` spills) while retaining `2/2` required defects; Phase B (`#590`/`#592`) 3× cold repeats cut `#490` mean requests **`-34.2%`** and cached input **`-43.0%`**, and separate Turn-0 `<treedb-review-dossier>` pre-gather (`#634`/`#724`, `PREGATHER=1`) lifted `mistral-5-nano (low)` recall on `treedb#490` from `1/3` to **`3/3` real defects** at `$0.0382`.

### Realistic LLM-in-the-Loop Agent Evals (`ORCA-Bench`, `SWE-bench Verified`, & `Token-Diet v2`)

End-to-end agent evaluations with exact API token accounting (no `len/4` estimates) across `gemini-3-flash-preview` and Claude Code CLI. See **[`benchmarks/agent-evals/README.md`](benchmarks/agent-evals/README.md)**:

- **ORCA-Bench Active-Fault SRE Pilot (`N=23`, `115` trials on `opentelemetry-demo@2.2.0`, zero-leakage sanitized telemetry):** Preloaded TreeDB MCP + `treedb-repo-mcp-search` skill (`arm4`) boosts exact root-cause accuracy from **`52.2%` → `87.0%` (`+34.8 pp`)**, hits **`100.0%` (`8/8`) on Hard incidents**, improves file localization (`82.6% → 91.3%`), and eliminates path hallucinations (**`17.4% → 0.0%`**). Incident-scoped 2-phase working memory (`arm5_scoped`, `namespace="incident:<id>"`) cuts tokens **`-28.8%`** vs. unscoped cross-incident memory and **`-15.7%`** vs. single-context `arm4` while eliminating cross-incident confirmation bias.
- **SWE-bench Verified Multi-Repo Pilot (`N=20`, `80` trials across `astropy`, `requests`, `xarray`, `pylint`, `pytest`, pinned to exact `base_commit` via `ref=<sha>`):** Issue-scoped 2-phase TreeDB handoff (`arm5_scoped`: `memory_handoff` → fresh-context `memory_pack`) lifts gold-file hit rate from **`50.0%` → `75.0%` (`+25.0 pp`)**, gold-file recall **`0.475 → 0.650` (`+36.8%`)**, and hunk-symbol recall **`0.460 → 0.535`** while using **`-31.5%` fewer tokens** than single-context `arm4` (`58.6k` vs. `85.7k`).
- **Token-Diet A/B (`cmd/token-diet-bench` + `Token-Diet v2`):** On the 15-task deterministic payload suite (`go run ./cmd/token-diet-bench`), commit-pinned `treedb-repo-mcp` cuts context payload by **`14.5×` (`-93.1%`)** while raising `hit@1` from `8/15` to **`14/15`** (`15/15` `drift == false`). On the live LLM-in-the-loop `Token-Diet v2` suite (`gemini-3-flash-preview`, `N=8`), `arm4` raises pass rate `75.0% → 87.5%` (`1.000` symbol recall) with `-13.3%` fewer turns (`9.0` vs `10.38`) and `-16.7%` faster wall-clock (`18.7s` vs `22.4s`).

### Bare-Metal NVMe 5-Way Comparison (vs. CodeGraph `v1.6.7`, CodeDB `v0.2.5864`, XERJ `v1.0.0-rc.105`, & `codebase-memory-mcp` `v0.12.1`)

Head-to-head bare-metal Linux NVMe benchmarks (`--iters 15`, supporting incremental `--engines <list> --merge-into results.json`) comparing `treedb-repo-mcp` `v0.9.0` (`ae30014`, 100% native TreeDB, zero sidecar indexes) against **`colbymchenry/codegraph` `v1.6.7`**, **`justrach/codedb` `v0.2.5864`**, **`XERJ` `v1.0.0-rc.105`**, and **`DeusData/codebase-memory-mcp` `v0.12.1`** on `tree-db/treedb-repo-mcp` (`187` files) and `snissn/gomap` (`13,346` files). See **[`benchmarks/vs-codegraph-codedb/README.md`](benchmarks/vs-codegraph-codedb/README.md)**:

- **Compressed Disk (`13,346` files):** **`331.73 MiB`** (**#1 smallest**: `2.13×` < CodeDB `705.58 MiB`, `2.22×` < CodeGraph `736.39 MiB`, `4.21×` < XERJ `1,395.60 MiB`, and **`9.08×` smaller** than `codebase-memory-mcp` `3,012.27 MiB`).
- **Cold Index & Peak RAM (`13,346` files):** **`26.46 s`** (`2.16×` faster than `codebase-memory-mcp` `57.24 s`, `2.93×` faster than CodeGraph `77.51 s`, `16.5×` faster than XERJ `437.17 s`), **`1,106.8 MiB` peak RAM** (**#1 lowest**: `2.06×` < CodeDB, `4.01×` < CodeGraph, `6.55×` < XERJ, and **`7.30×` lower** than `codebase-memory-mcp` `8,076.5 MiB` cgroup peak).
- **Warm RPC (`13,346` files):** **`0.48 ms`** symbol (**#1**: `1.96×` < CodeDB, `6.88×` < XERJ, **`178×` < `codebase-memory-mcp` `85.50 ms`**, `272×` < CodeGraph), **`0.40 ms`** callers (**#1**: `28.2×` < `codebase-memory-mcp`), **`4.72 ms`** call path (**`135×` < `codebase-memory-mcp` `638.43 ms`**, `292×` < CodeGraph), and **`25.48 ms`** native `text_v2` phrase search (**`16.7×` < `codebase-memory-mcp` `426.46 ms`**).
- **Live Unindexed Feature-Branch Freshness:** **Only `treedb-repo-mcp` passes (`ref=HEAD`, `drift: false` in `9.23 ms` / `23.62 ms`, `3.02 ms` / `8.33 ms` cached)** — CodeGraph, CodeDB, XERJ, and `codebase-memory-mcp` all return stale results until re-indexed.

### 2-Tier Memory-Cap Survival (`4 GiB` Laptop vs. `24 GiB` Workstation, No Swap)

Strict Linux cgroup v2 (`MemoryMax=4G` and `MemoryMax=24G`, `MemorySwapMax=0`) scaling benchmark across all **5 engines** on **`kubernetes/kubernetes`** (`32,101` files) and **`torvalds/linux`** (`97,390` files). See **[`benchmarks/laptop-survival/README.md`](benchmarks/laptop-survival/README.md)**:

- **`4 GiB` Laptop Cap (No Swap):** **TreeDB is the ONLY engine of all 5 to survive `2/2` corpora (and the ONLY engine to survive `torvalds/linux` `97,390` files)** — `kubernetes` finishes in `74.30 s` (`1,743.77 MiB` cgroup peak, `366.16 MiB` disk) and `torvalds/linux` finishes in `895.31 s` (`3,586.02 MiB` `RssAnon`, `2,433.20 MiB` disk, `93.97 MiB` daemon RSS). `codebase-memory-mcp` survives `4G` Kubernetes (`39.36 s`, `3,191.6 MiB` cgroup peak, `1,160.0 MiB` disk) but **OOM-kills on `4G` Linux in `9.71 s`**; CodeGraph, CodeDB, and XERJ fail on both `4G` corpora.
- **`24 GiB` Workstation Cap (No Swap):** On `torvalds/linux`, TreeDB uses **`3,385.68 MiB`** `RssAnon` (`3.86×` < CodeDB `13,052.5 MiB`, **`5.64×` < `codebase-memory-mcp` `19,101.9 MiB` / `23,323.7 MiB` cgroup peak**), **`2,404.73 MiB`** disk (**`5.65×` smaller** than `codebase-memory-mcp` `13,578.1 MiB` / `13.26 GiB`), and **`0.11–0.27 ms`** warm AST RPC (**`7,231×–38,386×` faster** than `codebase-memory-mcp` `1,084.7–5,374.0 ms`). CodeGraph times out (`>1,800 s`) and XERJ aborts (`rc=3`).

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

## MCP Tools (26 Total; 12 in Standalone `memory-serve`)

All 26 tools declare official MCP `annotations` (`readOnlyHint`, `destructiveHint`, `idempotentHint`, `openWorldHint`), resolve registered repo aliases/short names to canonical `owner/repo`, and support Streamable HTTP (`POST /mcp` + session-bound `GET /mcp` SSE push) as well as stdio.

| Tool | Description | Key Filters / Parameters |
| --- | --- | --- |
| `list_repos` | List registered repositories and live freshness, commit lag, and watcher health in multi-repo mode | *(none)* |
| `register_repo` / `remove_repo` | Dynamically mount or remove a GitHub repository in multi-repo mode | `github_repo`, `pinned`, `wait_lexical_sec`, `repo`, `force`, `delete_data` |
| `register_turn` | Log structured agent progress/session telemetry visible to peers and `/dashboard` (surfaces semantic overlap warnings on `status="working"` for vector-enabled repos) | `agent_id`, `session_id`, `repo`, `task_ref`, `branch`, `status`, `summary`, `files_touched`, `next_action` |
| `agent_activity` | Discover live peer activity: active sessions, recent turns, active/stale leases, and unread inbox | `repo`, `agent_id`, `session_id`, `state`, `status`, `since_minutes`, `include_stale`, `include_subagent_children` (`active_only`/`all`/`none`), `heartbeat`, `limit` |
| `agent_message` | Send, read, wait, or acknowledge direct or broadcast (`*`) inter-agent messages with session-bound unified inbox, self-broadcast suppression, and `GET /mcp` SSE push (secret-scanned) | `action` (`send`/`inbox`/`ack`/`wait`), `from_agent_id`, `to_agent_id`, `session_id`, `subject`, `body`, `repo`, `task_ref`, `thread_id`, `priority`, `ttl_sec`, `unread_only`, `timeout_sec`, `message_id`/`message_ids` |
| `agent_lease` | Optional cooperative heartbeat lease service with path-overlap checks, `lease_id`-only `heartbeat`/`release`/`inspect`, monotonic `fence_token`, audited overrides, and semantic overlap warnings on `acquire` | `action` (`acquire`/`heartbeat`/`release`/`override`/`inspect`/`list`), `resource`, `lease_id`, `repo`, `agent_id`, `session_id`, `branch`, `task_ref`, `owned_paths`, `summary`, `ttl_sec`, `reason`, `force`, `release_only`, `expected_lease_id`, `expected_fence_token` |
| `search` | Unified search across repo code/docs, PDF corpora, issues, PRs, and comments (supports commit-pinned `ref` overlay) | `repo`/`repos`, `ref`, `sources`, `mode` (`lexical`/`hybrid`/`vector`), `vector_mode` (`quantized_rerank`/`exact`), `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`locations`/`compact`/`passage`/`chunk`), `max_passage_runes`, `author`, `page_min`, `page_max`, `exclude_bots`, `top_k`, `max_per_parent`, `explain` |
| `search_code` | Search chunked repository files with per-file collapse and optional commit-pinned `ref` overlay (omit `query` to list matching files) | `repo`/`repos`, `ref`, `top_dir`, `sub_dir`, `ext`, `lang`, `path`, `path_prefix`, `path_glob`, `exclude_tests`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`locations`/`compact`/`passage`/`chunk`), `max_passage_runes`, `max_chunks_per_file`, `explain` |
| `search_github` | Search GitHub issues, PRs, reviews, and comments (omit `query` with metadata filters to list issues/PRs) | `repo`/`repos`, `scope`, `mode`, `vector_mode`, `operator`, `query_mode`, `fuzzy` (`auto`/`off`/`variants`), `response_mode` (`compact`/`passage`/`chunk`), `max_passage_runes`, `state`, `author`, `exclude_bots`, `label`, `comment_kind`, `number_min`, `number_max`, `updated_after`, `updated_before`, `max_per_thread` |
| `list_github_open` | List GitHub issues and/or PRs directly from TreeDB secondary indexes with optional single-flight read-through refresh | `repo`/`repos`, `scope` (`all`/`issues`/`prs`), `state` (`open`/`closed`/`merged`/`all`), `label`, `author`, `exclude_bots`, `number_min`, `number_max`, `updated_after`, `updated_before`, `limit`, `include_body_preview`, `max_age_sec` |
| `phrase_search` | Native streaming Block-Max WAND exact phrase and proximity (`slop`) search via TreeDB text-v2 positions | `repo`/`repos`, `ref`, `phrase`, `slop`, `collection` (`repo`/`gh_items`/`gh_comments`), `top_dir`, `ext`, `exclude_bots`, `state` |
| `find_symbol` | Pure-Go AST symbol-definition lookup (`go/parser` + MIT `gotreesitter` grammars for C, C++, Rust, Python, TypeScript, JavaScript, Java) | `repo`/`repos`, `ref`, `name`, `kind`, `lang`, `top_dir`, `defs_only`, `include_body`, `top_k` |
| `code_graph` | AST call-graph traversal: callers, callees, multi-hop blast-radius/impact, shortest call path (`A -> B`), and one-shot summary with commit-pinned `ref` overlay | `repo`, `ref`, `symbol`, `target`, `path`, `mode`, `depth`, `include_body`, `include_tests`, `top_k` |
| `review_context` | Commit-pinned PR hunks, AST symbol deltas, blast-radius callers/tests, memories, and 16 KiB paged views (`outline`, `symbols`, `callers`, `tests`, `memories`, `evidence` with exact source excerpts) | `repo`, `base_ref`, `ref`, `view`, `offset`, `page_token`, `depth`, `max_symbols`, `max_callers`, `include_tests`, `include_memory`, `max_memory_tokens` |
| `doc_graph` | TreeDB-native document citation & OKF v0.3 bundle graph across PDFs, rich docs, and corpus Markdown/LaTeX (`summary`, `okf` zero-FS bundle conformance/health, outgoing `citations`, incoming `cited_by` by path or arXiv/DOI/RFC ID, and bounded BFS `path`) | `repo`, `mode`, `path`, `target`, `target_path`, `depth`, `top_k` |
| `query_facts` | Query structured facts ingested via `sync --facts <file>` (`.csv`, `.tsv`, `.jsonl`/`.ndjson`, `.xlsx`, safe `.sql` dumps) by exact scalar filters, numeric range (`min_num`/`max_num`), or BM25F text | `repo`, `repos`, `query`, `namespace`, `source`, `subject_id`, `attr`, `value`, `min_num`, `max_num`, `top_k` |
| `get_file_context` | Fetch indexed chunks, exact commit-pinned `ref` lines (`[start_line, end_line]`), or PDF outlines/page slices/PNG renders | `repo`, `ref`, `path`, `paths`, `chunk_ordinal`, `start_line`, `end_line`, `outline`, `start_page`, `end_page`, `include_image` |
| `get_github_thread` | Reconstruct an issue/PR body + chronological comments/reviews | `repo`, `number`, `exclude_bots`, `offset`, `limit` |
| `memory_retain` / `memory_recall` / `memory_pack` | Persist, recall, or token-budgeted assemble code-linked bi-temporal memories with automatic git `diff-tree` staleness warnings (`stale_code_warning`) | `repo`/`repos`, `ref`, `query`, `namespace`, `kind`, `tier`, `linked_paths`, `linked_symbols`, `max_tokens`, `graph_hops`, `supersedes_id` |
| `memory_handoff` / `memory_link` / `memory_graph` / `memory_consolidate` / `memory_invalidate` | Scoped compaction handoffs, entity-relation knowledge graph traversal, deduplication/consolidation, and audited soft-invalidation | `repo`, `namespace`, `branch`, `summary`, `completed`, `next_steps`, `src`/`relation`/`dst`, `entity`, `hops`, `dry_run`, `id`, `reason` |
| `search_traces` | Search recent LLM/agent traces from `traces-db` and return compact trace summaries (no raw payloads) | `agent_id`, `session_id`, `repo`, `client`, `model`, `tool_name`, `status`, `q`, `since`, `limit` (default `20`, cap `100`) |
| `get_trace` | Fetch the cycle-safe nested span tree for a `trace_id` with optional truncated payloads (`include_payloads=false` by default) | `trace_id`, `include_payloads`, `max_payload_runes` |
| `sync_now` | Trigger immediate incremental repo sync, GitHub sync, and/or TreeDB maintenance | `target_repo`, `repo`, `github`, `maintain` |
| `status` | Report repo HEAD vs indexed HEAD, GitHub watermarks, watcher/poller telemetry, disk usage, and O(1) TreeDB text-v2 status counters | `repo` |

### Embedded Web Dashboard (`/dashboard`)

When running with `--http` (`treedb-repo-mcp daemon --config ... --http 127.0.0.1:7337` or `treedb-repo-mcp memory-serve --http 127.0.0.1:7338`), open `http://<addr>/dashboard` for the unified zero-motion **TreeDB.ai Control Plane** across six workspaces (the `/dashboard/operations` compatibility route and legacy `?repo=` / `?window=` / `#hash` bookmarks open directly in the matching view):

- **Agents (`?view=agents`):** Live fleet grouped by project with nested subagent trees, inline **Quick Push** messaging, lazy **Inactive / Recent** drawer, and on-demand **Completed Checkpoints** (`/api/turns?status=done&limit=101&window=24h`) with measured-result extraction and subsystem grouping.
- **Compute & Leases (`?view=compute`, default for `/dashboard/operations`):** Compute host pool (drain/activate/remove, active & stale lease release), FIFO waitlist cancel/offer controls, and cooperative leases with monotonic fence tokens, TTL countdowns, and **Override** / **Retire** / **Release All Stale** flows.
- **Messages (`?view=messages`):** Full inbox and broadcast (`*`) feed with priority/ack filtering and an inline compose form (`GET/POST /api/messages`, `POST /api/messages/ack`).
- **Knowledge (`?view=knowledge`):** **Knowledge Base** & Drift Explorer (search/filter retained memories, see when linked code has changed, verify/consolidate/invalidate in one click) alongside the **Activity Log** (`GET /api/activity-log`).
- **Repos (`?view=repos`, multi-repo mode):** Registered repositories, local folder mount & OCR runtime status, PR **Auto Reviews** (`GET /api/auto-reviews`), GPU embedding backfill throughput, and **Storage Hygiene** (`7d`/`30d` SVG sparklines, Auto-Compact badges, and TreeDB schema health).
- **Telemetry (`?view=telemetry`, multi-repo mode):** 6-tab MCP analytics suite (Call Log, Tool Health, Failure Groups, Clients & Models, Sessions drawer, and cycle-safe interactive **Trace Explorer** span waterfall).

The persistent command bar provides **global search** (`/`), **repository & time-window scope**, shareable URLs (**Copy link**), **live-sync auto-refresh** (15s cadence that automatically pauses while hidden or editing forms, plus manual **Refresh**), and light/dark theme switching. In standalone `memory-serve` mode, `Repos` and `Telemetry` are hidden automatically while `Agents`, `Compute & Leases`, `Messages`, and `Knowledge` remain active.

#### Shared TreeDB.ai design

The embedded shell imports the site stylesheet, brand, licensed fonts, and both Cyber Neon themes. To refresh, update the matching site revision in `scripts/sync-agent-site.mjs` and the dashboard CI job, then run `node scripts/sync-agent-site.mjs ../treedb-site` from the repository root with a clean checkout of that revision. CI runs the same command with `--check`. Avoid manual changes in `internal/dashboard/site`. The running service needs no external fonts, scripts, or Node installation.

For browser verification, install Playwright Core in a parent directory and run `node scripts/check-agent-page.mjs` with Chrome installed.

#### HTTP views

`GET /api/agents?view=now&limit=100` returns current presence (up to 300), including online agents, active leases, and live connections, using the six-minute activity cutoff without running session history or opportunistic pruning. `GET /api/dashboard?compact=1&memory=skip` returns a compact snapshot without running memory recall. Active views batch their API reads via `POST /api/batch` and wait for in-flight refreshes to settle before scheduling the next tick.

#### TreeDB Web App Framework v1 (`#734`, opt-in)

Backward-compatible, opt-in building blocks mounted via `(*dashboard.Handler).SetWebAppConfig` (`/auth/*`, `/admin/*`, `/api/v2/stream`, `/api/v2/rpc/`, `/api/v2/meta`):

- `internal/webapp/auth/` — login providers, hashed sessions/tokens, CSRF, RBAC/ACL, `RLSScope`, and admin API.
- `internal/webapp/push/` — generic RLS-filtered SSE push hub with `Last-Event-ID` resume and revocation.
- `internal/webapp/rpc/` — typed RPC/HTTP router, uniform error envelope, and TypeScript client generator.
- `internal/dashboard/app/core/` — reusable zero-dependency `tokens.css`, `auth.js`, `rpc.js`, `push.js`, and `shell.js`.
- `internal/releasepack/objstore_backend.go` — R2/S3/Express/MinIO/GCS snapshot adapter.

## CLI Quick Query

```bash
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --ext md "bell inequality"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target code --ref HEAD~2 --response-mode passage --max-passage-runes 600 "shrink_folio_list"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target symbol --defs-only "shrink_folio_list"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target github --exclude-bots "CHSH"
treedb-repo-mcp query --repo /path/to/repo --data-dir /path/to/data --target phrase "elastic electron"
```

## Storage Format, Compaction & JSONL Migration CLI

Newly created stores use TreeDB's slotted binary `template-v1` document format (`DocumentFormatTemplateV1`) for all 12 eligible collections (`repo_symbols`, `repo_edges`, `repo_files_meta`, `sync_state`, `memory_edges`, `agent_turns`, `mcp_events`, `repo_usage`, `agent_messages`, `agent_leases`, `coord_turns`, `agent_presence`)—eliminating repeated JSON field keys on disk while preserving `bson` for `code_graph_adj` and `json` for the 4 hybrid-searchable / vector-capable collections (`repo_chunks`, `gh_items`, `gh_comments`, `agent_memories`, which rely on `IndexStatePostfilter` and optional `ColumnStore` float32 vector projection). Existing legacy `json` databases remain fully backward-compatible on open, read, write, and search.

Stop the daemon before running offline storage compaction, JSONL exports, or in-place format migrations (built on TreeDB's first-class compaction and JSONL migration APIs; see [`tree-db/treedb/docs/guides/jsonl-migration.md`](https://github.com/tree-db/treedb/blob/main/docs/guides/jsonl-migration.md)):

```bash
# Offline storage compaction (reclaim dead vlog/leaf-vlog space and report before/after disk breakdown)
treedb-repo-mcp db compact --db ~/.local/share/treedb-repo-mcp/myrepo --json
# Full text-index maintenance + storage compaction
treedb-repo-mcp db compact --db ~/.local/share/treedb-repo-mcp/myrepo --maintain --json

# Safe in-place migration (export -> stage import -> reopen count/format verification -> atomic swap + timestamped .bak)
treedb-repo-mcp db migrate-format --db ~/.local/share/treedb-repo-mcp/control.db --target-format template-v1
treedb-repo-mcp db migrate-format --db ~/.local/share/treedb-repo-mcp/myrepo --target-format template-v1

# Standalone checksummed JSONL export & import (zstd, gzip, or none)
treedb-repo-mcp db export-jsonl --db ~/.local/share/treedb-repo-mcp/control.db --out /tmp/control.jsonl.zst --compression zstd
treedb-repo-mcp db import-jsonl --db /tmp/control-migrated.db --in /tmp/control.jsonl.zst --target-format template-v1
```

`db migrate-format` automatically preserves `bson` collections (`--preserve-bson=true`), preserves the 4 hybrid-searchable collections (`repo_chunks`, `gh_items`, `gh_comments`, `agent_memories`) and typed-storage/`ColumnStore` vector collections (`--preserve-typed-storage=true`) on `json` (rebuilding vector indexes without re-embedding), verifies exact per-collection document counts and formats on a fresh reopen before swapping, and keeps a timestamped `.bak.<timestamp>` backup of the original database.

## Opt-In Elasticsearch-Compatible HTTP Subset (`/_search` & `/_bulk`)

Single-repo daemons can opt into a zero-dependency Elasticsearch-compatible HTTP subset on both Unix socket and `--http` TCP listeners (never shadowing `/mcp`, `/health`, `/status`, `/cli/*`, or `/dashboard`):

```bash
# Read-only ES-compatible /_search (GET / stub + POST /_search + POST /{index}/_search)
treedb-repo-mcp daemon --repo /path/to/repo --http 127.0.0.1:7337 --enable-es-compat

# Opt-in /_bulk writes restricted strictly to user-managed es_* indices (16 MiB NDJSON cap)
treedb-repo-mcp daemon --repo /path/to/repo --http 127.0.0.1:7337 --enable-es-compat --enable-es-write
```

- **Supported indices:** `repo` / `repo_chunks`, `gh_items`, `gh_comments`, `repo_symbols`, `facts`, user-managed `es_*` collections, and `_all` (absent optional indices return ES-shaped HTTP `404 index_not_found_exception`).
- **Supported Query DSL:** `match_all`, `match`, `multi_match`, `simple_query_string` (`+`, `|`, `-`, `"phrase"`, `"phrase"~N`, `(...)`, `default_operator`, `fields`), `match_phrase` (with `slop`), single-level `bool` (`must`/`should`/`filter`/`must_not` with `term`, `terms`, `range`, `prefix`), `knn` (when embeddings are enabled), `hybrid` (`fusion: "rrf"`) / `rank.rrf`, `from`/`size` (`from + size <= 1000`), `_source`, `fields: ["_passage"]`, and `highlight`.
- **Fail-closed safety:** `--enable-es-write` fails closed if `--enable-es-compat` is false; `/_bulk` returns HTTP `403` when writes are disabled or when targeting managed collections (`repo_chunks`, `gh_*`, `repo_symbols`, `facts`, `agent_memories`, `doc_*`); unsupported features (`aggs`, `script`, `nested`, `has_child`/`has_parent`, `scroll`, `pit`, `percolate`, nested `bool`, and cluster/mapping admin APIs) return ES-shaped HTTP `400 parsing_exception`.

## Opt-In OTLP/HTTP Observability Receiver (`/v1/traces`, `/v1/logs`, `/v1/metrics`)

Multi-repo daemons can opt into a zero-dependency OTLP/HTTP receiver mounted on `--http` (never shadowing `/mcp`, `/dashboard`, `/api/`, or `/` → `/dashboard`), normalizing OpenTelemetry GenAI (`gen_ai.*`), OpenInference (`llm.*`/`tool.*`/`retriever.*`), and Codex CLI (`codex.*`) spans/logs into the dedicated `traces-db` store:

```bash
# Enable via CLI flag (or env TREEDB_OTLP_HTTP=1; CLI flag takes precedence)
treedb-repo-mcp daemon --config ~/.config/treedb-repo-mcp/repos.toml --http 127.0.0.1:7337 \
  --otlp-http \
  --otlp-queue-size 4096 \
  --traces-raw-ttl 14d \
  --traces-meta-ttl 90d
```

- **Endpoints:** `POST /v1/traces` and `POST /v1/logs` accept `application/json` and `application/x-protobuf` with optional `Content-Encoding: gzip` (16 MiB decompressed body cap). `POST /v1/metrics` is a deterministic Phase-1 no-op returning `200 OK` `{}` so OTel SDKs sharing one base URL do not fail with `404`.
- **Backpressure & Retention:** Spans are buffered in a strictly bounded async queue (`--otlp-queue-size`, default `4096`, batched at `256` spans / `250ms`) returning `429 Too Many Requests` when saturated and draining cleanly on daemon shutdown. Two-tier retention strips heavy payloads after `--traces-raw-ttl` (default `14d`) and deletes expired span metadata after `--traces-meta-ttl` (default `90d`).
- **Alerts:** new errors, error rate, cost per day and quiet agents, sent to Slack or another webhook. See **[`docs/alerts.md`](docs/alerts.md)**.
- **Columnar `typed_column_part` Rollups & Opt-In `text_v2` BM25 Search:** `traces-db` maintains 18 non-nullable `typed_column_part` columns for parallel columnar rollups (`ComputeRollups`, with honest per-metric execution path stats and Stage 0 RLS `Scope` enforcement) plus opt-in `text_v2` BM25 indexing (`EnableBM25`) on `input_text`, `output_text`, and `error_message` (automatically bypassed when `PayloadCipher != nil` or `Scope.RedactPayloads == true`). On a 50,000-span (~125 MiB raw JSON, 30-day) Apple M3 benchmark (`BenchmarkTracesWedge`, `-count=3`), **`typed_column_part` speeds up 30-day rollups `14.5×` (`346.3 ms → 23.81 ms`, `4` vs `50,000` doc fetches, `10.6×` fewer allocs)** and **`text_v2` BM25 speeds up prompt/error search `867×–1,013×` (`510.7–572.8 ms → 0.565–0.589 ms`, `1,138×–1,202×` fewer allocs)** in **`19.12 MiB` WAL-excluded disk (`401.1 B/span`)**. See **[`docs/traces-storage.md`](docs/traces-storage.md)** for full 4-axis scorecards, reproduction commands, and caveats.
- **Tier-2 Envelope Field-Level Encryption & Per-Tenant Crypto-Shredding:** Opt-in `crypto.EnvelopeCipher` (ZSTD compress-then-encrypt for payloads `>= 512 B` + AES-256-GCM with fresh 12-byte CSPRNG nonces, header + `tenant_id|trace_id|span_id|field` AAD, `EnvKeyProvider` / `0600`-checked `FileKeyProvider`, bounded `512`-entry / `5m`-TTL DEK cache, zero-downtime `RewrapAllDEKs` KEK rotation, and instant `RevokeTenantDEK` crypto-shredding) plugs directly into `TraceStoreOptions.PayloadCipher` while keeping `ComputeRollups` at `0` decrypt calls for redacted and metadata-only rollups (lazily decrypting at most one `SampleMessage` per top error group when `!RedactPayloads`). See **[`docs/encryption.md`](docs/encryption.md)**.
- **Fleet Capture (Antigravity, Claude Code, Codex CLI):**
  - **AGY `transcript.jsonl` incremental tailer:** `treedb-repo-mcp trace-tail --brain-dir ~/.gemini/antigravity-cli/brain --endpoint http://127.0.0.1:7337 --cursor-file ~/.local/share/treedb-repo-mcp/trace-tail-cursors.json --poll-interval 2s` (add `--once` for a single incremental pass). Persists a byte-offset + inode/mtime cursor (partial-line safe, resets on truncation/rotation), streams line-by-line with a bounded buffer, ships client-side redacted OTLP JSON spans to `POST /v1/traces`, and syncs non-fatal presence heartbeats (`display_name`, redacted `latest_prompt_preview`, `active_repo`, `resume_command`) to `POST /api/agents/heartbeat`.
  - **Claude Code & Codex CLI OTLP setup templates:** `treedb-repo-mcp setup --client claude,codex --url http://127.0.0.1:7337/mcp --emit-otlp` (honors `--dry-run`, fail-closed on malformed configs with atomic writes) merges `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf` / `CLAUDE_CODE_ENABLE_TELEMETRY=1` into `~/.claude/settings.json` and writes both `exporter` (`/v1/logs`) and `trace_exporter` (`/v1/traces`) under `[otel]` in `~/.codex/config.toml`.
  - **Self-diagnosis MCP tools:** Agents can query `search_traces` (compact summaries, default `limit=20`, cap `100`) and `get_trace` (nested span tree, `include_payloads=false` default with `max_payload_runes` cap) directly over MCP.

## Bundled Agent Skills (Installed Automatically by `treedb-repo-mcp setup`)

Portable agent skills embedded in the binary and stored under `skills/` (compatible with Antigravity, Codex, Claude Code, Cursor, and Pi):

- [`skills/treedb-repo-mcp-search`](skills/treedb-repo-mcp-search/SKILL.md) — Search & AST call-graph playbook (`find_symbol` → `code_graph` → `search_code(passage)` → `phrase_search` → `get_file_context` + commit-pinned `ref="HEAD"`).
- [`skills/treedb-agent-memory`](skills/treedb-agent-memory/SKILL.md) — Scoped & drift-checked memory playbook (`memory_pack`, `memory_retain` with `linked_paths` for timeless invariants, and `namespace="incident:<id>"` / `branch` scoped `memory_handoff` → `memory_pack` for active debugging/compaction handoffs).
- [`skills/treedb-repo-mcp-ops`](skills/treedb-repo-mcp-ops/SKILL.md) — Installation, indexing, optional semantic embeddings, MCP client wiring, daemon supervision, and safe store regeneration.

```bash
treedb-repo-mcp setup   # installs MCP config + bundled search, memory, and ops skills + client directives automatically
```

## License

[MIT](LICENSE)
