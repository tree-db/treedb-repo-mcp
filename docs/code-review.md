# Automated PR Code Review (`review_context` & `[auto_review]`)

`treedb-repo-mcp` includes a self-hosted, model-agnostic PR code-review engine that runs locally in your IDE (`--profile=review`) or autonomously across a GitHub organization (`[auto_review]`). It combines a commit-exact, sub-second structural context-assembly workflow (`review_context` plus a batched `get_file_context` caller-source fetch when caller spans are present: `52.0–253.1 ms` p50 across `treedb-repo-mcp`, `grafana/grafana`, and `sentry`) with a single canonical review pipeline (`single` + Turn-0 `<treedb-review-dossier>` + warm follow-up rounds `confirm` → `cross_file` across `pi`, `codex`, and `codex-alpha`) and `[STALE CODE]`-checked invariant memory.

> **Using OpenAI Codex?** See the dedicated **[Codex Code Review Guide (`docs/codex-code-review.md`)](codex-code-review.md)** for ChatGPT subscription vs. OpenAI API billing, interactive Codex CLI setup, the copy-pasteable [`repos.codex.example.toml`](../examples/pr-review-demo/repos.codex.example.toml) starter config, and `/dashboard?view=reviews` management.

For measured benchmarks, billed-USD prefix-cache forensics, and honest negative results across iterations, see **[`benchmarks/code-review/RESULTS.md`](../benchmarks/code-review/RESULTS.md)**. For the website overview, see **[`treedb.ai/code-review`](https://treedb.ai/code-review)**.

---

## Design Principles

1. **Zero test execution (CI-complementary):** TreeDB code review **never executes tests** and **never blocks on CI**. It runs fast, read-only, and simultaneously with CI—complementing CI by auditing cross-file invariants, untouched callers, error/concurrency paths, and edge cases without waiting on test runners.
2. **Commit-exact, zero-reindex context (`drift: false`):** Instead of re-indexing a repository per PR push, TreeDB overlays `git diff-tree` and `git cat-file` blobs in memory against the indexed base commit, failing closed if the requested `base_ref`/`ref` pair cannot be verified.
3. **Model- and harness-agnostic:** The same local MCP server powers interactive reviews in Claude Code, Codex, Cursor, Gemini, OpenCode, Pi, and Antigravity, as well as autonomous daemon reviews across **8 CLI harnesses** (`pi`, `codex-alpha`, `codex`, `claude`, `gemini`, `opencode`, `agy`, and custom `command`).
4. **Go-first deep static analysis, multi-language extensible:** Core AST symbol/callee overlays (`go/parser` + `gotreesitter`) and single-pass LLM review work across Go, Rust, Python, TypeScript, JavaScript, Java, C, and C++. Deep compile/vet/type-resolution and escape/lifecycle analyzers are Go-first behind a pluggable `StaticAnalyzer` interface (`internal/autoreview/static_analyzer.go`), with explicit Developer Preview capability notices on non-Go PRs (`internal/autoreview/lang_capabilities.go`).
5. **Prefix-cache and turn-count discipline:** Empirical billed-USD forensics (`#556` / `#560`) showed that turn count × growing append-only prompt prefix dominates real LLM review cost. TreeDB therefore bounds review views to `<= 16 KiB` pages, pre-gathers a Turn-0 `<treedb-review-dossier>` for `pi`, `codex`, and `codex-alpha`, and preserves prompt-prefix stability rather than rewriting prior tool turns.

---

## Architecture Overview

```text
GitHub PR (Webhook / Org Discovery) or IDE MCP Client (--profile=review)
                         │
                         ▼
┌──────────────────────────────────────────────────────────────────────┐
│ 1. Commit-Exact Structural Context (review_context + batched fetch,  │
│    52.0–253.1 ms p50 end-to-end context-assembly workflow)           │
│  • Diff hunks & AST symbol / signature / callee deltas               │
│  • Untouched callers (same-file, cross-file & cross-repo fleet)      │
│  • Cross-package boundary diff & public-API tagging (#537)           │
│  • Static test-reachability & uncovered-branch gap map (#538)        │
│  • Cached .github/workflows/*.yml CI-gate topology (#539)            │
│  • Evolutionary co-change "forgotten sibling" detector (#547)        │
│  • Vector semantic clone / duplicate-helper detector (#548)          │
│  • Living Invariant Twin & [STALE CODE] drift-checked memory (#546)  │
└──────────────────────────────────────────────────────────────────────┘
                         │
                         ▼
┌──────────────────────────────────────────────────────────────────────┐
│ 2. Opt-In Read-Only Static Analyzers (Go-First, Zero Test Execution) │
│  • Net-new go vet diff & go/types interface disambiguation (#541)    │
│  • -gcflags=-m escape/inlining diff & resource-lifecycle taint (#550)│
└──────────────────────────────────────────────────────────────────────┘
                         │
                         ▼
┌──────────────────────────────────────────────────────────────────────┐
│ 3. Canonical Single-Pass Review Pipeline (`single`: `pi` / `codex`)  │
│  • Turn-0 <treedb-review-dossier> pre-gather (`pi` & `codex`)        │
│  • Single warm-cached session with bounded follow-up rounds          │
│    (`max_followup_rounds = 2`: `confirm` → `cross_file`)             │
└──────────────────────────────────────────────────────────────────────┘
                         │
                         ▼
┌──────────────────────────────────────────────────────────────────────┐
│ 4. Grounded Output & Closed-Loop Telemetry                           │
│  • Deterministic head_sha line grounding (0 inline threads if clean) │
│  • Collapsible Before/After Mermaid architecture diff (#551)         │
│  • Machine-actionable Agent Remediation Packet via agent_message     │
│  • Durable control.db dedup + traces-db Pi/MCP span correlation      │
└──────────────────────────────────────────────────────────────────────┘
```

---

## Single-Call & Paged `review_context` (`internal/search/review_context*.go`)

`review_context(repo, base_ref, ref)`—paired with a batched `get_file_context` caller-source fetch when caller spans are present—assembles a commit-exact PR bundle in `52.0–253.1 ms` p50 across `treedb-repo-mcp`, `grafana/grafana`, and `sentry` (`279.4×–6,987.7×` smaller than naive `git diff` / `git grep` + full-file caller reads).

For clients with bounded tool-output windows (such as Pi’s 20 KiB window), `review_context` exposes **strict `<= 16,384 B` UTF-8 paged views** (see [`docs/review-pages.md`](review-pages.md)):

| View | Purpose |
| --- | --- |
| `outline` | Changed files & hunk ranges, touched symbol locations/flags, boundary/CI-gate/co-change/clone outline signals (`#634`), memory titles with `[STALE CODE]` flags, and truncation metadata. |
| `evidence` | Ranked caller/wrapper relations (including **unchanged call sites inside changed files**, `#566`) paired with deduplicated, commit-verified exact source excerpts (`<= 16` coalesced windows per fetch). |
| `hunks` | Bounded `ExactSource` changed-hunk windows with overlap-trim cursor pagination (`#629`). |
| `symbols` | Full AST signature and callee deltas for touched symbols. |
| `callers` / `tests` | Untouched 1–2 hop same-repo callers and untouched test files / uncovered branch targets. *(For cross-repo `fleet_impact` callers across mounted sibling repos, call `review_context` with the same `base_ref`/`ref` and no `view` in multi-repo mode; `include_fleet_impact` defaults to `true`.)* |
| `memories` | Full code-linked `agent_memories` entries and drift warnings. |

Use `--profile=review` (or HTTP `?profile=review` / `X-TreeDB-Profile: review`) to expose a compact `<8.5 KB` single-repo (`<9 KB` multi-repo) read-only surface of **10 tools** (`review_context`, `find_symbol`, `code_graph`, `search_code`, `phrase_search`, `get_file_context`, `batch_query`, `memory_pack`, `search_github`, `get_github_thread`, plus `list_repos` in multi-repo mode — 11 tools). Isolated Pi cost evaluations (`#556`) optionally narrow `--tools` further to the 6 core code/review tools.

---

## Canonical Single-Pass Review Pipeline (`internal/autoreview/`)

`[auto_review]` runs one canonical single-pass review architecture (`pipeline_mode = "single"`, the default and only supported mode):

- **Turn-0 `<treedb-review-dossier>` (`pi_dossier.go`):** Before the first LLM turn, the `pi`, `codex`, and `codex-alpha` harnesses deterministically pre-gather bounded `review_context` (`outline`, `evidence`, `hunks`) and caller spans at `head_sha` at zero LLM token cost, so the reviewer starts with verified cross-file structure immediately.
- **Warm-Cached Follow-Up Rounds (`pi_harness.go`, `codex_followup.go`, `delta.go`):** With `max_followup_rounds = 2`, both `pi` and `codex`/`codex-alpha` (via `codex exec resume` inside an isolated temporary `CODEX_HOME`) execute bounded follow-up rounds (`confirm` → `cross_file`) inside the same warm prompt-cache session—re-verifying candidate defects and auditing untouched cross-file callers while maintaining high prefix-cache hit rates.
- **Architecture Diff & Agent Remediation Packets (`mermaid_diff.go`, `remediation_packet.go`):** Optionally attaches a collapsible Before/After Mermaid package-boundary diff to the PR summary and dispatches a structured remediation packet (enriched with matched touched invariants) to active coding agents via `agent_message`.

> **Retired experimental mode (`#954` / `#955`):** The earlier multi-pass orchestrator (`pipeline_mode = "multipass"` / `MultiPassRunner`) was retired after empirical head-to-head evaluation (`#954`) showed that single-pass `pi` follow-up rounds with the Turn-0 dossier delivered higher verified defect recall, lower wall time, and zero clean-PR false positives. Setting `pipeline_mode = "multipass"` or legacy `pass1_*` / `pass2_*` keys now fails closed at config validation time.

---

## Interactive IDE Setup (`--profile=review`)

1. Install and sync your repository (or multiple sibling repositories for cross-repo verification):
   ```sh
   curl -fsSL https://treedb.ai/install.sh | sh
   treedb-repo-mcp repo add /path/to/your/repo
   treedb-repo-mcp sync --config ~/.config/treedb-mcp/repos.toml
   ```
2. Connect your MCP client with `--profile=review` (or point an HTTP client at `http://127.0.0.1:7337/mcp?profile=review`):
   ```json
   {
     "mcpServers": {
       "treedb-review": {
         "command": "treedb-repo-mcp",
         "args": ["mcp", "--config", "~/.config/treedb-mcp/repos.toml", "--profile=review"]
       }
     }
   }
   ```
   For Pi users, `@snissn/pi-treedb` adds bounded source-range validation, duplicate-span reuse (`TREEDB_REVIEW_REUSE=1`), and the bundled [`skills/treedb-code-review/SKILL.md`](../skills/treedb-code-review/SKILL.md) playbook.
3. Review prompt:
   ```text
   Call review_context(repo="<OWNER/REPO>", base_ref="<BASE_SHA>", ref="<HEAD_SHA>", view="outline")
   and review_context(..., view="evidence") in parallel first.
   Inspect changed hunks via review_context(..., view="hunks") and read relevant changed source,
   untouched callers, and test gaps via batched get_file_context at <HEAD_SHA> (use <BASE_SHA> for deletions/before-and-after checks).
   For sibling-repo callers, resolve and pin a commit ref in the caller's own repository before calling get_file_context.
   Verify every stale_code_warning memory against <HEAD_SHA> before reporting.
   ```

---

## Autonomous GitHub Org Auto-Review (`[auto_review]`)

Run `treedb-repo-mcp daemon --config ~/.config/treedb-mcp/repos.toml --http 127.0.0.1:7337` with `[auto_review]` configured in `~/.config/treedb-mcp/repos.toml`.

### Supported Harnesses (8)
`pi`, `codex`, `codex-alpha`, `claude`, `gemini`, `opencode`, `agy`, and custom `command`. Built-in harnesses default to read-only flags where supported; `pi`, `codex`, and `codex-alpha` automatically inject a Turn-0 `<treedb-review-dossier>` (`pi_dossier.go`) and support bounded warm-session follow-up delta rounds (`delta.go`, via `codex exec resume` in an isolated temp `CODEX_HOME` for Codex). `pi` additionally persists correlated Pi + MCP spans into `traces-db` (`#697`, `#701`, `#801`). See **[`docs/codex-code-review.md`](codex-code-review.md)** for a full Codex walkthrough and starter template.

### Recommended Production Config (GitHub App + Webhooks + Shadow-First Rollout)

Start in `mode = "shadow"` (runs the full pipeline and stores grounded JSON findings in `control.db` without posting to GitHub), inspect results via `GET /api/auto-reviews` or `/dashboard`, then flip to `mode = "comment"`.

> **Prerequisite:** This snippet extends an existing `repos.toml` that already has at least one registered `[[repos]]` entry (for a first-time setup, register a seed repository with `treedb-repo-mcp repo add /path/to/your/repo` before starting the daemon; multi-repo startup rejects an empty repository list before `org_discovery` runs even when `allow_repo_admin = true`).

```toml
allow_repo_admin = true # required for org_discovery auto-mount and POST /api/auto-reviews/run

[github_auth]
mode = "github_app"
app_id = 123456
installation_id = 98765432
private_key_file = "/home/<user>/.config/treedb-mcp/github-app.pem" # absolute path (or use private_key_env)

[auto_review]
enabled = true
mode = "shadow" # switch to "comment" after verifying findings on /dashboard
allowlist = ["github.com/<your-org>/*"]
poll_interval = "15m" # recurring discovery poll interval (webhooks trigger immediately between polls)
webhook_secret_env = "TREEDB_GITHUB_WEBHOOK_SECRET"
max_concurrency = 2
timeout = "12m"
runner = "pi" # pi | codex-alpha | codex | claude | gemini | opencode | agy | command
runner_provider = "openai-codex"
runner_model = "gpt-6.2-sol"
runner_effort = "medium"
max_followup_rounds = 2
mcp_profile = "review"
org_discovery = true

# Optional Go static analyzers (zero test execution):
# static_analysis_enabled = true
```

- **Dedicated GitHub App & HMAC webhooks:** Isolate auto-review API limits (`5,000+` req/hr) from personal `GITHUB_TOKEN` limits and trigger reviews from webhook deliveries without waiting for the next poll, while configured discovery polling continues (subject to the quota governor). See **[`docs/github-app-and-webhooks.md`](github-app-and-webhooks.md)** and **[`examples/pr-review-demo/repos.github-app.example.toml`](../examples/pr-review-demo/repos.github-app.example.toml)**.
- **Built-in quota & noise safety:** Conditional ETag (`If-None-Match` / `304 Not Modified`) caching (`etag_cache.go`), an adaptive process-wide quota governor (`quota_governor.go`), exact-`head_sha` deduplication (`<!-- treedb-code-review:v1 ... -->`), and **0 inline review threads on clean PRs** (keeping PR merge gates clean).
- **Observability & manual retry:** Inspect live runs, host runner readiness, interactive TOML config setup, queue controls (`Check HEAD`, pause/resume, priority), and cost/token/cache rollups in `/dashboard?view=reviews` (plus correlated MCP span waterfalls in `/dashboard?view=telemetry`), or trigger a manual re-run via `POST /api/auto-reviews/run` (with optional `force: true`, `#841`).

---

## Related Docs & Runnable Kits

- **[`docs/codex-code-review.md`](codex-code-review.md)** — End-to-end OpenAI Codex code-review guide (ChatGPT subscription vs. API billing, interactive CLI setup, self-hosted `runner = "codex"` quickstart, and `/dashboard?view=reviews` operations) + starter config [`examples/pr-review-demo/repos.codex.example.toml`](../examples/pr-review-demo/repos.codex.example.toml).
- **[`benchmarks/code-review/RESULTS.md`](../benchmarks/code-review/RESULTS.md)** — Consolidated empirical measurements, billed-USD forensics, model ablations, and negative results.
- **[`benchmarks/code-review/README.md`](../benchmarks/code-review/README.md)** — Reproducible 3-track benchmark harness, `review_cost.py`, `review_turns.py`, and quota-bounded `qualify_models.py`.
- **[`docs/review-pages.md`](review-pages.md)** — Contract for `<= 16 KiB` paged `review_context` views (`outline`, `evidence`, `hunks`, `symbols`, `callers`, `tests`, `memories`).
- **[`docs/github-app-and-webhooks.md`](github-app-and-webhooks.md)** — Step-by-step GitHub App + Cloudflare Tunnel / reverse-proxy webhook setup.
- **[`examples/pr-review-demo/README.md`](../examples/pr-review-demo/README.md)** — Zero-network local PR review demo generating a synthetic repo with untouched callers and a `[STALE CODE]` memory warning.
