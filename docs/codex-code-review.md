# PR Code Review with OpenAI Codex (`treedb-repo-mcp`)

Run commit-exact, cross-file PR code reviews using OpenAI Codex and `treedb-repo-mcp` — either **interactively inside Codex CLI** or **autonomously across GitHub pull requests** from a self-hosted daemon.

`treedb-repo-mcp` never executes your test suite and never blocks on CI. Instead, it overlays exact PR commits in memory (`drift: false`) to feed Codex bounded diff hunks, AST symbol/callee deltas, untouched 1–2 hop callers, test-gap maps, and `[STALE CODE]`-checked architectural memories in milliseconds.

---

## 1. Which Codex Setup Should You Choose?

| Setup | Best for | How it runs | Key capabilities |
| --- | --- | --- | --- |
| **Interactive Codex CLI** (`setup --client codex` + `--profile=review`) | Reviewing a PR on demand from your terminal or IDE | Local Codex CLI session connected to `treedb-repo-mcp` over stdio or Streamable HTTP | Installs `~/.codex/skills/treedb-code-review/SKILL.md`, exposes the lean read-only `--profile=review` toolset, and pins reads to exact `base_ref`/`ref` SHAs. |
| **Self-hosted daemon: `runner = "codex"`** *(Recommended for Codex users)* | Automatic reviews on GitHub PRs with native Codex CLI | Daemon spawns `codex exec` (read-only sandbox, stdin prompt) against local loopback MCP | Zero-LLM-token Turn-0 `<treedb-review-dossier>`, `runner_effort` wiring, `max_followup_rounds = 2` warm-session `confirm` → `cross_file` via `codex exec resume` in an isolated temp `CODEX_HOME`, `cached_input_tokens` / `Turns` / `ToolCalls` telemetry, and automatic quota circuit breaking. |
| **Self-hosted daemon: `runner = "pi"` + `runner_provider = "openai-codex"`** | Teams wanting full OpenTelemetry span waterfalls | Daemon spawns Pi coding agent using Pi's `openai-codex` OAuth provider (`~/.pi/agent/auth.json`) | Uses the same Turn-0 dossier + warm follow-up pipeline and persists correlated Pi + MCP trace spans into `traces-db` for `/dashboard?view=telemetry`. Requires Pi's own OAuth `~/.pi/agent/auth.json` under the daemon account (`openai-codex` has no API-key fallback; `codex login` or `OPENAI_API_KEY` alone does not satisfy it). |

> **Need the prerelease Codex CLI?** Set `runner = "codex-alpha"` to invoke `npx --yes @openai/codex@alpha --no-daemon` (requires Node.js/`npx` on `PATH`); it shares the same Turn-0 dossier, `runner_effort`, stdin delivery, and `exec resume` follow-up pipeline as `runner = "codex"`.

---

## 2. Authentication & Billing ("What is the cost?")

**`treedb-repo-mcp` itself is MIT-licensed, self-hosted, and free** — there is no per-seat SaaS subscription or hosted proxy fee. You only pay for the Codex usage you already authorize with OpenAI:

### Option A: ChatGPT Subscription (`codex login` — Zero Per-Token API Bill)

If you already have **ChatGPT Plus, Pro, Team, or Enterprise**, sign in once on the machine running Codex (or the daemon host):

```sh
codex login
```

Codex stores your OAuth session in `~/.codex/auth.json` (or `$CODEX_HOME/auth.json` when `CODEX_HOME` is set). Reviews count against your existing ChatGPT plan usage quota with **no separate OpenAI API billing**.

### Option B: Pay-As-You-Go OpenAI API (`OPENAI_API_KEY` or `CODEX_API_KEY`)

For automated servers or organizations preferring usage-based API billing, export an API key in the daemon environment:

```sh
export OPENAI_API_KEY="sk-..."
# Or Codex-specific:
# export CODEX_API_KEY="sk-..."
```

**How TreeDB minimizes billed tokens:**
- **Zero-token Turn-0 `<treedb-review-dossier>`:** Before Codex's first LLM turn, the daemon deterministically pre-gathers bounded `review_context` (`outline`, `hunks`, and `evidence` with exact caller excerpts, capped at `40,000` chars) over local MCP at zero LLM token cost — eliminating redundant turn-1 repo exploration.
- **Bounded `<= 16 KiB` paged views:** `review_context` pages (`outline`, `evidence`, `hunks`, `symbols`, `callers`, `tests`, `memories`) prevent context-window bloat from huge diffs or full-file dumps.
- **Warm-session prompt caching:** With `max_followup_rounds = 2`, follow-up rounds (`confirm` → `cross_file`) resume the same Codex thread via `codex exec resume` so the shared prefix hits OpenAI's prompt cache (`cached_input_tokens`, tracked in `/dashboard?view=reviews`).

---

## 3. Quickstart 1 — Interactive PR Review Inside Codex CLI

### Step 1: Install, Register, and Wire Codex

```sh
# 1. Install treedb-repo-mcp (static binary, Linux/macOS)
curl -fsSL https://treedb.dev/install.sh | sh

# 2. Register and sync your repository
treedb-repo-mcp repo add /path/to/your/repo
treedb-repo-mcp sync --config ~/.config/treedb-mcp/repos.toml

# 3. Auto-configure Codex (~/.codex/config.toml, ~/.codex/AGENTS.md, and bundled skills
#    including ~/.codex/skills/treedb-code-review/SKILL.md)
treedb-repo-mcp setup --client codex
```

*(If you already run a shared daemon, pass `--url http://127.0.0.1:7337/mcp` to `setup --client codex`.)*

### Step 2: Optional Lean Read-Only `--profile=review` Server Entry

For dedicated review sessions with a compact read-only tool surface (`< 9 KB` `tools/list`, 10–11 tools), add a `treedb_review` server to `~/.codex/config.toml`:

```toml
# Local multi-repo stdio (read-only review profile)
[mcp_servers.treedb_review]
command = "treedb-repo-mcp"
args = ["mcp", "--config", "/absolute/path/to/.config/treedb-mcp/repos.toml", "--profile=review"]
```

Or point at a running Streamable HTTP daemon:

```toml
[mcp_servers.treedb_review]
url = "http://127.0.0.1:7337/mcp?profile=review"
```

### Step 3: Run a Commit-Pinned PR Review in Codex

First obtain a **candidate** merge base of the PR target branch and head (for example, `MERGE_BASE_SHA=$(git merge-base <target> <head>)` and `HEAD_SHA=$(git rev-parse <head>)`), then launch `codex` inside your workspace and invoke the bundled `treedb-code-review` workflow:

```text
Use the treedb-code-review skill to review <OWNER/REPO> from base_ref=<MERGE_BASE_SHA> to ref=<HEAD_SHA>.
Unless trusted metadata already attests that <MERGE_BASE_SHA> is verified, run the skill's fail-closed
merge-base verification first (trusted target/head SHAs, unique merge base, no active grafts, and no
reachable shallow boundary) before relying on base_ref for the first paged review_context call.
Call review_context(repo="<OWNER/REPO>", base_ref="<MERGE_BASE_SHA>", ref="<HEAD_SHA>", view="outline")
and review_context(..., view="evidence") in parallel first.
Inspect changed hunks via review_context(..., view="hunks") and read relevant changed code,
untouched callers, and uncovered test paths via batched get_file_context at <HEAD_SHA>
(use <MERGE_BASE_SHA> for deletions or before/after comparisons).
Verify every stale_code_warning memory against <HEAD_SHA> before reporting.
```

---

## 4. Quickstart 2 — Self-Hosted Autonomous PR Auto-Review (`runner = "codex"`)

Start with the minimal polling setup (zero webhook tunnel required), verify a single PR in `mode = "shadow"`, and optionally upgrade to a GitHub App + webhooks for organization scale.

### Step 1: Authenticate Codex and GitHub on the Daemon Host

```sh
# 1. Authenticate Codex (choose ONE):
codex login                       # ChatGPT Plus/Pro/Team/Enterprise (~/.codex/auth.json)
# OR: export OPENAI_API_KEY="sk-..."

# 2. Authenticate GitHub for polling (choose ONE):
gh auth login                     # Local gh CLI token (zero tunnel needed)
# OR: export GITHUB_TOKEN="ghp_..."
```

> **Private repositories:** `gh auth login` / `GITHUB_TOKEN` authenticates GitHub API requests, while PR source fetches separately run `git fetch --no-tags origin` using the Git credentials available to the daemon account. For private repositories, configure an HTTPS Git credential helper or SSH credentials for `origin` under the daemon account (see the private-repository prerequisite in [`docs/github-app-and-webhooks.md`](github-app-and-webhooks.md)).

### Step 2: Configure `repos.toml` (Starter Template: `repos.codex.example.toml`)

Use the test-validated starter template [`examples/pr-review-demo/repos.codex.example.toml`](../examples/pr-review-demo/repos.codex.example.toml) from a `treedb-repo-mcp` repository checkout (or copy its contents directly from GitHub):

- **Starting fresh** (no existing `~/.config/treedb-mcp/repos.toml`), or keeping an isolated review config:
  ```sh
  install -d -m 700 ~/.config/treedb-mcp
  # From a treedb-repo-mcp checkout (`cp -n` refuses to overwrite an existing repos.toml):
  cp -n examples/pr-review-demo/repos.codex.example.toml ~/.config/treedb-mcp/repos.toml
  # Or save to a dedicated file and pass `--config ~/.config/treedb-mcp/repos.codex.toml` to doctor/sync/daemon:
  # cp examples/pr-review-demo/repos.codex.example.toml ~/.config/treedb-mcp/repos.codex.toml
  ```
- **Already have `~/.config/treedb-mcp/repos.toml`** (for example, created earlier via `treedb-repo-mcp repo add`): merge the `http_addr`, `allow_repo_admin`, and `[auto_review]` block below into your existing file instead of overwriting it.

Edit `your-org/your-repo` and `/path/to/your-repo`. Key settings in the starter template:

```toml
http_addr = "127.0.0.1:7337"
allow_repo_admin = true # required for POST /api/auto-reviews/run and org_discovery auto-mount

[auto_review]
enabled = true
mode = "shadow" # verify findings locally first; flip to "comment" when ready
allowlist = ["github.com/your-org/your-repo"]
poll_interval = "5m"
max_concurrency = 2
timeout = "12m"
min_severity = "medium"
runner = "codex"
runner_effort = "medium" # low | medium | high | xhigh ("max" normalizes to "xhigh")
max_followup_rounds = 2  # warm confirm -> cross_file via `codex exec resume`
mcp_profile = "review"

[[repos]]
name = "your-org/your-repo"
path = "/path/to/your-repo"
github_repo = "your-org/your-repo"
```

> **Production org setup (GitHub App + HMAC webhooks):** Uncomment `[github_auth]` and `webhook_secret_env = "TREEDB_GITHUB_WEBHOOK_SECRET"`, widen `allowlist = ["github.com/your-org/*"]`, set `org_discovery = true`, and slow `poll_interval = "15m"` as a safety-net fallback. Follow **[`docs/github-app-and-webhooks.md`](github-app-and-webhooks.md)** to isolate your org rate limit (`5,000+` req/hr) and expose only `POST /webhooks/github`.
>
> **Want correlated Pi + MCP trace waterfalls in `traces-db`?** Switch `runner = "pi"` and add `runner_provider = "openai-codex"`. Note that Pi's `openai-codex` provider requires Pi's own OAuth session in `~/.pi/agent/auth.json` (or `$PI_CODING_AGENT_DIR/auth.json`) under the daemon account — it has no API-key fallback, so `codex login` (`~/.codex/auth.json`) or `OPENAI_API_KEY` alone does not satisfy Pi's `openai-codex` provider.

### Step 3: Run Preflight Verification (`treedb-repo-mcp doctor`)

Before starting the daemon, verify your binary, auth, and config without printing any secret material:

```sh
treedb-repo-mcp doctor --config ~/.config/treedb-mcp/repos.toml
```

`doctor` checks four `[auto_review]` gates automatically:
- `auto_review_http` — confirms `http_addr` is configured in `repos.toml` (warns if unset, reminding you to pass `--http 127.0.0.1:7337`).
- `auto_review_runner` — confirms `codex` (or your configured `runner_bin`) is executable on `PATH`.
- `auto_review_auth` — selects one Codex home (nonblank `CODEX_HOME`, otherwise `~/.codex`), checks for a non-empty `auth.json` in that selected directory (without retrying `~/.codex/auth.json` when `CODEX_HOME` is set), and otherwise checks `OPENAI_API_KEY` / `CODEX_API_KEY` (reporting only a non-secret source label such as `codex_oauth_file` or `env:OPENAI_API_KEY`).
- `auto_review_config` — catches misconfigurations such as setting `runner_provider` on `runner = "codex"` or enabling `org_discovery` without `allow_repo_admin = true`.

### Step 4: Start the Daemon and Run a 1-PR Shadow Smoke Test

```sh
# Initial sync (if not already synced)
treedb-repo-mcp sync --config ~/.config/treedb-mcp/repos.toml

# Start the daemon (uses http_addr from repos.toml, or pass --http 127.0.0.1:7337 explicitly)
treedb-repo-mcp daemon --config ~/.config/treedb-mcp/repos.toml
```

Trigger a single PR review in `shadow` mode (nothing is posted to GitHub; requires `allow_repo_admin = true`):

```sh
curl -sS -X POST http://127.0.0.1:7337/api/auto-reviews/run \
  -H 'Content-Type: application/json' \
  -d '{"repo":"your-org/your-repo","pr":123,"mode":"shadow","force":true}' | jq .
```

Inspect the completed review record, grounded findings, and token/cache telemetry:

```sh
curl -sS "http://127.0.0.1:7337/api/auto-reviews?repo=your-org/your-repo&pr=123" | jq .
```

Once you are happy with the individual shadow findings returned in `items[].findings` by the API query above (the reviews dashboard displays finding counts and a summary rather than rendering individual findings), change `mode = "comment"` in `repos.toml` and restart the daemon.

---

## 5. Managing Runs Day-to-Day in `/dashboard?view=reviews`

Open **`http://127.0.0.1:7337/dashboard?view=reviews`** to operate and inspect Codex reviews from the embedded local UI:

- **Live Host Runner Readiness Badges:** See at a glance which CLI runners (`codex`, `pi`, `claude`, `gemini`, `opencode`, `agy`) are `Ready`, `Needs auth`, or `Missing binary` on the daemon host, along with non-secret auth sources (`codex_oauth_file`, `env:OPENAI_API_KEY`, etc.) and actionable setup hints.
- **Collapsible "Configure & Setup" Panel:** Auto-expanded when `[auto_review]` is disabled and tucked behind a header toggle once active. Interactively switch runner, model, `runner_effort`, `mode`, `max_followup_rounds`, `min_severity`, `max_concurrency`, and `allowlist` to copy a validated `[auto_review]` TOML snippet plus the `treedb-repo-mcp doctor` preflight command.
- **Queue Operations & Freshness Controls:** Inspect active and queued PRs, **Pause / Resume** the queue, **Move-to-Top** urgent PRs or tune `high_priority_repos` / `low_priority_repos`, **Cancel** queued runs, and use **`Check HEAD`** / **`Queue HEAD`** to detect stale reviewed SHAs and enqueue the latest commit.
- **Shadow → Comment Promotion & Telemetry Rollups:** Inspect finding counts and summaries stored in `shadow` mode (fetch individual findings via `/api/auto-reviews` `items[].findings`) before enabling GitHub comments, and monitor per-runner/model rollups including `input_tokens`, `cache_read_tokens` (Codex `cached_input_tokens`), `output_tokens`, `turns`, and `tool_calls`.

---

## 6. Troubleshooting

### Auto-review starts disabled (`http_addr` / `--http` missing)
`StartAutoReview` fails closed when the daemon has no HTTP listener because the Codex subprocess connects to loopback Streamable HTTP MCP (`/mcp?profile=review`). Fix by setting `http_addr = "127.0.0.1:7337"` in `repos.toml` or starting the daemon with `--http 127.0.0.1:7337`.

### `CODEX_HOME` and session isolation
- Preflight and the warm-session runner select **one** Codex home: a nonblank `CODEX_HOME`, otherwise `~/.codex`. When `CODEX_HOME` is set, they do **not** fall back to `~/.codex/auth.json` — place a non-empty `auth.json` in that selected directory, unset `CODEX_HOME`, or supply `OPENAI_API_KEY` / `CODEX_API_KEY`.
- When `max_followup_rounds = 0`, the daemon runs `codex exec --ephemeral` without writing session files.
- When `max_followup_rounds > 0`, the daemon creates a temporary `0700` `CODEX_HOME` per review, symlinks your `auth.json` (and `config.toml` only when you explicitly pass `-p`/`--profile` in `runner_args`), runs `codex exec` + `codex exec resume`, and deletes the temp directory on exit so daemon reviews never clutter your personal `~/.codex` history.
- If running under `systemd`, ensure the service user's `HOME` points to its home directory (so Codex reads `$HOME/.codex/auth.json`), or set `CODEX_HOME` directly to the directory containing `auth.json` (for example `CODEX_HOME=/var/lib/treedb-mcp/.codex`), or pass `OPENAI_API_KEY` / `CODEX_API_KEY` via `EnvironmentFile=`.

### `runner_provider` is ignored on `runner = "codex"`
`runner_provider` (such as `"openai-codex"`) is only consumed by `runner = "pi"`. Remove `runner_provider` when using `runner = "codex"` or `runner = "codex-alpha"` so `treedb-repo-mcp doctor` reports zero config warnings.

### Sandbox flags, user config, and effort values
- By default, the daemon runs Codex with `--ignore-user-config` (unless you pass `-p`/`--profile` or `--ignore-user-config` in `runner_args`) and `-s read-only` (translated automatically to `-c sandbox_mode="read-only"` on `codex exec resume`).
- Prompts are always delivered over stdin (`-- -`) rather than argv to avoid OS `ARG_MAX` limits and keep diffs out of process listings.
- `runner_effort` maps to `-c model_reasoning_effort="..."` (`"max"` automatically normalizes to Codex's `"xhigh"`). Explicit `-c model_reasoning_effort=...` in `runner_args` is respected without duplication.

### mTLS (`tls.require_client_cert = true`) blocks auto-review
`StartAutoReview` fails closed with `auto_review cannot connect to loopback MCP when tls.require_client_cert = true` because the spawned Codex subprocess does not present a client TLS certificate on loopback. Keep `tls.require_client_cert = false` on loopback (or protect MCP with bearer token auth — the Codex harness forwards bearer tokens strictly via `TREEDB_MCP_BEARER_TOKEN` in subprocess env, never in argv).

### Quota circuit breaker (`quota_paused: true`)
When Codex hits a ChatGPT plan usage limit or OpenAI API quota cap, the daemon extracts the structured `turn.failed` / `error` JSONL message from stdout (even if stderr is empty) and trips the provider quota circuit breaker. Pending reviews pause instead of storming subprocesses, `/dashboard?view=reviews` displays `quota_paused` with the cooldown timestamp, and the daemon resumes automatically via a single probe once the cooldown clears.

---

## Related Docs

- **[`docs/code-review.md`](code-review.md)** — Full `review_context` architecture, `<= 16 KiB` paged views, static analyzers, and `[auto_review]` reference.
- **[`docs/clients.md`](clients.md)** — MCP client setup across Codex CLI (including macOS `--codex-bridge` notifications), Claude Code, Cursor, and Pi.
- **[`docs/github-app-and-webhooks.md`](github-app-and-webhooks.md)** — Production GitHub App authentication and HMAC-verified `POST /webhooks/github` setup.
- **[`examples/pr-review-demo/repos.codex.example.toml`](../examples/pr-review-demo/repos.codex.example.toml)** — Test-validated starter config for `runner = "codex"`.
