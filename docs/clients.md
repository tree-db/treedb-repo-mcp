# MCP Client Setup Guide

Configure **`treedb-repo-mcp`** across Claude Code, OpenAI Codex, Cursor, Pi, or any MCP client supporting stdio or Streamable HTTP.

## 1. Install & Auto-Configure "The Right Way" (Recommended)

Static `CGO_ENABLED=0` binary (Linux/macOS, `amd64`/`arm64`, SHA-256 verified) + 1-command client setup that wires MCP **and** installs the bundled **`treedb-repo-mcp-search`** and **`treedb-agent-memory`** skills plus client directives (`CLAUDE.md`, `AGENTS.md`, `GEMINI.md`, and `~/.cursor/rules/treedb.mdc`):

```sh
curl -fsSL https://treedb.dev/install.sh | sh
treedb-repo-mcp setup          # auto-detects Claude Code, Codex, Cursor, Antigravity, Pi (MCP + skills + directive)
treedb-repo-mcp repo add "$(pwd)"
treedb-repo-mcp sync
treedb-repo-mcp repos status
```

> **Why `treedb-repo-mcp setup` matters:** In our end-to-end benchmarks, pairing TreeDB MCP with the bundled search & scoped-memory skills lifted ORCA-Bench RCA from `65.2%` to **`87.0%`** (`0%` path hallucinations) and SWE-bench Verified gold-file hit from `50.0%` to **`75.0%`** (`0` regressions, `-27.3%` fewer tokens per solved issue) compared to raw MCP without skills. Existing custom `SKILL.md` files are preserved unless you pass `--force-skills`.

Target a specific client with `--client claude|codex|cursor|antigravity|pi|all`, or point at a shared daemon with `--url http://127.0.0.1:7337/mcp`. Manual per-client configs below are for reference if you manage configs by hand:

---

## 2. Claude Code

See **[TreeDB with Claude Code](claude-code.md)** for the plugin (dashboard presence and live peer messages), verification, good practice and troubleshooting.

### Shared Streamable HTTP Daemon

```sh
claude mcp add --transport http --scope user treedb http://127.0.0.1:7337/mcp
```

### CLI One-Liner (Multi-Repo Stdio)

```sh
claude mcp add --transport stdio treedb -- treedb-repo-mcp mcp --config ~/.config/treedb-mcp/repos.toml
```

### Project `.mcp.json` (Single Repo or Multi-Repo)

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

---

## 3. OpenAI Codex CLI (`~/.codex/config.toml`)

### Multi-Repo Stdio

```toml
[mcp_servers.treedb]
command = "treedb-repo-mcp"
args = ["mcp", "--config", "~/.config/treedb-mcp/repos.toml"]
```

### Shared Streamable HTTP Daemon

```toml
[mcp_servers.treedb]
url = "http://127.0.0.1:7337/mcp"
```

### PR Code Review with Codex

`treedb-repo-mcp setup --client codex` automatically installs the bundled `treedb-code-review` skill into `~/.codex/skills/treedb-code-review/SKILL.md`. For a lean read-only PR review toolset (`< 9 KB` `tools/list`), add a dedicated `--profile=review` entry in `~/.codex/config.toml` (or `url = "http://127.0.0.1:7337/mcp?profile=review"` against a shared daemon):

```toml
[mcp_servers.treedb_review]
command = "treedb-repo-mcp"
args = ["mcp", "--config", "/absolute/path/to/.config/treedb-mcp/repos.toml", "--profile=review"]
```

For full interactive prompts, ChatGPT subscription (`codex login`) vs. OpenAI API billing, autonomous GitHub PR auto-review (`runner = "codex"` with Turn-0 `<treedb-review-dossier>` and warm `codex exec resume` follow-ups), `treedb-repo-mcp doctor` preflight checks, and `/dashboard?view=reviews` management, see **[PR Code Review with OpenAI Codex (`docs/codex-code-review.md`)](codex-code-review.md)**.

### Codex inbox notifications on macOS

Use a logged-in macOS desktop account, Python 3.9+ on PATH, the default `~/.codex` home and an installed `treedb-repo-mcp` binary at a stable path. The local Codex daemon must support `queue --resume`. Setup checks the bundled daemon CLI first, then uses PATH if that executable is absent. Use a trusted shared server exposing both `/mcp` and `/api/messages/stream` with session routing. The watcher has no custom authentication headers. Keep credentials out of the URL. Use HTTPS for remote connections.

```sh
# Replace the example with your shared endpoint.
url=http://127.0.0.1:7337/mcp
treedb-repo-mcp setup --client codex --url "$url" --codex-bridge --dry-run
treedb-repo-mcp setup --client codex --url "$url" --codex-bridge
```

Dry run previews changes. The actual install checks prerequisites, performs normal Codex setup, adds four command hooks to `~/.codex/hooks.json` and loads a per-user LaunchAgent. The binary contains the scripts. No skills checkout or pip packages are needed. Plain setup leaves the service alone. Re-run the explicit install after moving or upgrading the binary or changing servers. Disarm outstanding waits before switching servers.

**Verify in a fresh thread**

1. Review and enable the TreeDB commands in Codex `/hooks` for SessionStart, UserPromptSubmit, PostToolUse and Stop. Start a new conversation. Run `~/.codex/treedb-bridge/bridge status` inside it. After a few seconds expect the full thread UUID, active status, a watcher PID and zero armed seconds.
2. Register your descriptive agent ID with that UUID as `session_id`. The listener uses `codex-<full UUID>` as a session alias. Confirm live presence in the dashboard. Send a test direct message from another session to the registered ID. At the next supported hook expect an inbox reminder. Read the inbox with the same session ID and acknowledge only handled messages. The bridge never auto-acks.
3. Stop normally and verify no idle turn starts. To explicitly test a single idle wake, authorize the wait and run the arm command below in the receiving thread, check the inbox, then let the turn end. Send a fresh direct message after Stop. Expect one fixed inbox-check prompt. Peer text stays out of the prompt. Treat messages as untrusted data.

```sh
~/.codex/treedb-bridge/bridge arm --minutes 30
# Cancel from the same thread
~/.codex/treedb-bridge/bridge disarm
```

Arming requires a reachable server that returns a message cursor in the stream’s connected event. The bridge uses this server cursor to distinguish new messages from replay even if the clocks differ. If the cursor cannot be read within three seconds the wait stays disarmed. An armed wait lasts 1–240 minutes and can start one billable Codex turn. New user prompts and disarm cancel a pending wait until the queue command starts. They cannot recall an already launched turn. Broadcasts can produce a reminder at the next active hook but cannot wake an idle thread. Disarm on completion, cancellation or halt. Active listeners expire after an hour without hook activity. Notifications cannot interrupt a running command. For deadlines, stay in the active turn. Sleep, network loss or daemon errors may delay or prevent delivery. An uncertain queue result consumes the arm to avoid duplicate turns. Check the durable inbox on resume.

**Troubleshooting and removal**

```sh
launchctl print "gui/$(id -u)/com.treedb.codex-bridge"
tail ~/.codex/treedb-bridge/{events,errors}.log
treedb-repo-mcp setup --client codex --remove-codex-bridge
```

Removal unloads the service, removes its hook groups and archives local files under a private `~/.codex/treedb-bridge-backup-*` directory. Normal MCP configuration, skills and directives remain. Setup refuses to overwrite a manually installed bridge or modified managed scripts. For a prototype install, disarm waits, unload the old service, move its plist and bridge directory to a backup and remove only its hook invocations before installing. Preserve independent heartbeat hooks.

---

## 4. Cursor (`.cursor/mcp.json` or `~/.cursor/mcp.json`)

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

---

## 5. Pi Coding Agent (`~/.pi/agent/mcp.json` & `@snissn/pi-treedb`)

### One-Command Setup (MCP + Bundled Skills + `AGENTS.md`)

`treedb-repo-mcp setup` auto-detects `~/.pi/agent` (or `$PI_CODING_AGENT_DIR`), resolves the `treedb-repo-mcp` executable path safely so stdio launches never fail with `ENOENT`, writes `~/.pi/agent/mcp.json`, installs all bundled TreeDB skills into `~/.pi/agent/skills/`, and appends the Pi directive to `~/.pi/agent/AGENTS.md`:

```sh
# Local multi-repo stdio
treedb-repo-mcp setup --client pi

# Or point at a shared Streamable HTTP daemon
treedb-repo-mcp setup --client pi --url http://127.0.0.1:7337/mcp
```

### Manual `~/.pi/agent/mcp.json` (Hybrid `codemode` + `toolExposure`)

By default, `setup --client pi` configures `"exposure": "codemode"` while promoting the 5 highest-frequency tools to `"direct"` so hot lookups skip sandbox overhead while the remaining ~25 tools stay compact behind `codemode`:

```json
{
  "mcpServers": {
    "treedb": {
      "command": "~/.local/bin/treedb-repo-mcp",
      "args": ["mcp", "--config", "~/.config/treedb-mcp/repos.toml"],
      "exposure": "codemode",
      "description": "TreeDB commit-exact code search, AST call graph, PR review, scoped memory, traces, and multi-agent coordination.",
      "toolExposure": {
        "batch_query": "direct",
        "find_symbol": "direct",
        "search_code": "direct",
        "code_graph": "direct",
        "memory_pack": "direct"
      }
    }
  }
}
```

For a shared Streamable HTTP daemon, replace `"command"` and `"args"` with `"url": "http://127.0.0.1:7337/mcp"`.

### Native Pi Extension (`@snissn/pi-treedb`)

Pair with the native Pi extension for automatic `HEAD` commit pinning, prompt-cache-safe first-turn `<treedb_memories>` recall, `/treedb-stats`, `/treedb-status`, `/treedb-refresh`, and `pi-otel`-compatible OpenTelemetry spans (already available in the published `0.2.0` release). The upcoming `@snissn/pi-treedb` `v0.3.0+` release (tracked in [#495](https://github.com/tree-db/treedb-repo-mcp/issues/495)) adds native `~/.pi/agent/mcp.json` reuse, live SSE multi-agent coordination push wakeups, and `/treedb-inbox` + `/treedb-peers` slash commands. Note that `treedb-repo-mcp setup --client pi` already exposes all 34 native MCP tools immediately today via `~/.pi/agent/mcp.json`, while the prior `0.2.x` npm release (`0.2.0`) provides basic `treedb_*` search/memory wrappers, defaults to local stdio, and only requires `TREEDB_MCP_URL` or `--treedb-url` when connecting to a shared HTTP daemon:

```sh
pi install npm:@snissn/pi-treedb
```

Or load directly from the current local checkout (`packages/pi-treedb` `0.2.0`). Because `0.2.0` does not read `~/.pi/agent/mcp.json` (and does not yet include live SSE coordination — both arrive with `@snissn/pi-treedb` `0.3.0`, tracked in [#495](https://github.com/tree-db/treedb-repo-mcp/issues/495)), pass `--treedb-url` or set `TREEDB_MCP_URL` when using a shared HTTP daemon so the extension does not spawn a separate local stdio server:

```sh
# Local stdio (default)
pi -e ./packages/pi-treedb

# Shared Streamable HTTP daemon (required in 0.2.0 to avoid spawning a separate stdio server)
pi -e ./packages/pi-treedb --treedb-url http://127.0.0.1:7337/mcp
```

See [`packages/pi-treedb/README.md`](../packages/pi-treedb/README.md) for flags (`--treedb-url`, `--treedb-config`, `--treedb-no-auto-ref`, `--treedb-no-auto-memory`) and environment variables.

---

## 6. Shared Streamable HTTP Daemon (Multi-Client / Remote)

Run one multiplexed realtime daemon serving all registered repositories over Unix socket and Streamable HTTP:

```sh
treedb-repo-mcp daemon \
  --config ~/.config/treedb-mcp/repos.toml \
  --http 127.0.0.1:7337
```

Health and freshness endpoints:

```sh
curl -s http://127.0.0.1:7337/health
curl -s http://127.0.0.1:7337/status | jq .
curl -s "http://127.0.0.1:7337/status?repo=snissn/gomap" | jq .
```

Any Streamable HTTP client connects to:

```json
{
  "mcpServers": {
    "treedb": {
      "url": "http://127.0.0.1:7337/mcp"
    }
  }
}
```

Streamable HTTP transport details:
- **Session-bound `GET /mcp` SSE push:** Clients may open `GET /mcp` with `Mcp-Session-Id` (or `X-Session-Id` / `agent_id`) to receive zero-polling JSON-RPC `notifications/message` pushes; once any `POST /mcp` tool call identifies the session's `agent_id`, the open SSE stream automatically rebinds and replays unread messages.
- **Official MCP tool annotations:** All 27 exposed tools declare standard MCP `annotations` (`readOnlyHint`, `destructiveHint`, `idempotentHint`, `openWorldHint`) so clients can auto-approve read-only search/listing tools (`search`, `search_code`, `search_github`, `list_github_open`, `find_symbol`, `code_graph`, `doc_graph`, `get_file_context`, `get_github_thread`, `memory_recall`, `memory_pack`, etc.).
- **TreeDB-indexed GitHub listing:** Use `list_github_open` (with optional `max_age_sec` single-flight refresh) or empty-query filtered `search_github` to inspect open issues/PRs without shelling out to `gh`.
- **Recommended GitHub App & Webhook Setup (`[auto_review]` / org discovery):** Configure `[github_auth]` (`mode = "github_app"`) for an isolated installation quota and `auto_review.webhook_secret_env` for HMAC-SHA256 verified `POST /webhooks/github` triggers (exposing **only** `^/webhooks/github$` publicly, never `/mcp` or `/dashboard`). See [`github-app-and-webhooks.md`](github-app-and-webhooks.md) for the step-by-step App setup and verification checklist.

---

## 7. Local PDF & Document Corpora (`--profile=docs` & `--pack`)

Use `--profile=docs` to expose a lean document-focused MCP tool surface (`< 6 KB` `tools/list`: `search`, `phrase_search`, `get_file_context`, `doc_graph`, `list_repos`, `status`, plus `register_repo` in multi-repo mode) with O(1) outline & page/sheet/slide reads across PDFs and pure-Go rich documents (`.docx`, `.xlsx`, `.pptx`, `.html`/`.htm`, `.epub`), TreeDB-native document citation graph queries (`doc_graph` `summary`/`citations`/`cited_by`/`path`), PDF-only `include_image=true` rendering, and `author` / `page_min` / `page_max` filters.

### Index or Pack a Local Document Directory

```sh
# Index a non-git document directory (auto-detects source_kind=corpus, index_pdfs=true, index_rich_docs=true)
treedb-repo-mcp sync --dir /path/to/docs --data-dir /path/to/treedb-papers-data

# Opt into rich docs (.docx, .xlsx, .pptx, .html/.htm, .epub) on a git repository
treedb-repo-mcp sync --repo /path/to/git-repo --index-rich-docs

# Or build and verify a zero-clone portable PDF pack (serve without raw PDFs)
treedb-repo-mcp pack --dir /path/to/pdfs --sync --out /tmp/papers-pack
treedb-repo-mcp verify-pack --dir /tmp/papers-pack --smoke-query "scaled dot-product"
```

### Claude Code (Local PDF Corpus & Zero-Clone Pack)

```sh
# Local PDF corpus (stdio, lean docs profile; use an absolute --data-dir path)
claude mcp add --transport stdio papers -- \
  treedb-repo-mcp mcp --dir /path/to/pdfs --data-dir /path/to/treedb-papers-data --profile=docs

# Zero-clone portable PDF pack (local unpacked pack dir or published owner/repo)
# Try pre-built public zero-server HTTP Range packs (no clone, no full download):
claude mcp add --transport stdio rfcs -- \
  treedb-repo-mcp mcp --pack snissn/treedb-repo-mcp@treedb-pack-ietf-rfcs --remote-range --profile=docs
claude mcp add --transport stdio arxiv-classics -- \
  treedb-repo-mcp mcp --pack snissn/treedb-repo-mcp@treedb-pack-arxiv-classics --remote-range --profile=docs
claude mcp add --transport stdio papers-pack -- \
  treedb-repo-mcp mcp --pack /path/to/unpacked-pack --profile=docs
```

Or in `.mcp.json` (also works in Cursor `.cursor/mcp.json`; use absolute paths because JSON/TOML MCP launchers do not shell-expand `~`):

```json
{
  "mcpServers": {
    "papers": {
      "command": "treedb-repo-mcp",
      "args": [
        "mcp",
        "--dir", "/path/to/pdfs",
        "--data-dir", "/path/to/treedb-papers-data",
        "--profile=docs"
      ]
    },
    "papers-pack": {
      "command": "treedb-repo-mcp",
      "args": [
        "mcp",
        "--pack", "/path/to/unpacked-pack",
        "--profile=docs"
      ]
    }
  }
}
```

### OpenAI Codex CLI (`~/.codex/config.toml`)

```toml
[mcp_servers.papers]
command = "treedb-repo-mcp"
args = ["mcp", "--dir", "/path/to/pdfs", "--data-dir", "/path/to/treedb-papers-data", "--profile=docs"]

[mcp_servers.papers_pack]
command = "treedb-repo-mcp"
args = ["mcp", "--pack", "/path/to/unpacked-pack", "--profile=docs"]
```

### Zero-Server HTTP / S3 / R2 Document Packs (`--emit-remote-layout` + `--remote-range`)

Publish a static PDF/document corpus pack to any HTTP/S3/R2 bucket—no search server required. Passing an `https://` URL to `--pack` automatically enables `--remote-range`, downloads only the tiny `treedb-index-meta-*.tar.zst` index archive, keeps `0` local `.log`/`.tca` segment files on disk, and caches fetched blocks under `<cache-dir>/.../.range-blocks` (`--range-disk-cache-bytes`, default `256 MiB`) for `0` HTTP Range requests on warm repeats:

```sh
# 1. Build and verify the remote-layout pack (meta archive + flat segment assets + manifest)
treedb-repo-mcp pack --dir /path/to/pdfs --sync --emit-remote-layout=true --out /tmp/papers-remote-pack
treedb-repo-mcp verify-pack --dir /tmp/papers-remote-pack

# 2. Upload treedb-index-manifest.json, treedb-index-meta-*.tar.zst, and treedb-seg-* to S3 / R2 / static HTTP
aws s3 sync /tmp/papers-remote-pack s3://my-bucket/packs/papers/ --exclude "treedb-index-snapshot.tar.zst"

# 3. Connect any MCP client directly to the static HTTPS prefix (auto-enables --remote-range)
claude mcp add --transport stdio papers-remote -- \
  treedb-repo-mcp mcp --pack https://cdn.example.com/packs/papers --profile=docs
```

### Multi-Source `repos.toml` (`[[sources]]` Alias)

Combine local PDF corpora and git repositories in one config served with `treedb-repo-mcp mcp --config ~/.config/treedb-mcp/repos.toml --profile=docs`:

```toml
[[sources]]
name = "research-papers"
path = "/path/to/pdfs"
source_kind = "corpus"
pdf_ocr = "auto" # auto | all | off | cmd
# Optional zero-VRAM external OCR CLI (local repos.toml or CLI --pdf-ocr-cmd only;
# blocked on remote MCP / Dashboard register_repo for security; runs in an isolated
# temp dir with TREEDB_PDF_OCR_CHILD=1 recursion guard and {{image}}/{{page}} args):
# pdf_ocr = "cmd"
# pdf_ocr_cmd = "my-ocr-cli {{image}} --page {{page}}"
```

---

## 8. Opt-In Elasticsearch-Compatible `/_search` & `/_bulk` Subset

Enable the opt-in ES-compatible HTTP endpoints on a single-repo daemon without shadowing `/mcp`, `/health`, `/status`, `/cli/*`, or `/dashboard`:

```sh
treedb-repo-mcp daemon --repo /path/to/repo --http 127.0.0.1:7337 --enable-es-compat
```

Example queries:

```sh
# Minimal cluster/version stub
curl -s http://127.0.0.1:7337/ | jq .

# simple_query_string + _source filter + _passage field
curl -s -X POST http://127.0.0.1:7337/repo/_search \
  -H 'Content-Type: application/json' \
  -d '{
    "query": {"simple_query_string": {"query": "(alpha | beta) + consensus -legacy"}},
    "_source": ["path", "lang"],
    "fields": ["_passage"],
    "size": 5
  }' | jq .
```

To allow NDJSON `/_bulk` and `/{index}/_bulk` writes (strictly limited to user-managed `es_*` collections with a `16 MiB` request body cap; managed collections such as `repo_chunks`, `gh_*`, `repo_symbols`, `facts`, `agent_memories`, and `doc_*` are rejected with HTTP `403`), pass both flags:

```sh
treedb-repo-mcp daemon --repo /path/to/repo --http 127.0.0.1:7337 --enable-es-compat --enable-es-write
```

---

## 9. Registry Metadata & Agent Setup Manifest

- Official MCP Registry metadata: [`server.json`](../server.json) (`io.github.snissn/treedb-repo-mcp`)
- One-prompt agent setup manifest: [`llms.txt`](../llms.txt)
- Reproducible self-contained local demo: [`scripts/demo.sh`](../scripts/demo.sh)
