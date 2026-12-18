# @snissn/pi-treedb

Pi 1.9.0+ native-MCP + live SSE coordination companion for **[`treedb-repo-mcp`](https://github.com/tree-db/treedb-repo-mcp)** — zero split-brain `mcp.json` reuse, hybrid `codemode` + direct tool exposure across all 34+ `mcp__treedb__*` tools, automatic `HEAD` commit-pinning & coordination-identity middleware, zero-token live SSE push steering/follow-up delivery, prompt-cache-safe first-turn `memory_pack`, OpenTelemetry span instrumentation, and all 5 official TreeDB skills bundled.

## Prerequisites

Install the static `treedb-repo-mcp` binary (Linux/macOS, `amd64`/`arm64`):

```sh
curl -fsSL https://treedb.ai/install.sh | sh
```

## Install in Pi

```sh
pi install npm:@snissn/pi-treedb
```

Or test locally from a checkout of this repository:

```sh
npm ci --prefix ./packages/pi-treedb
pi -e ./packages/pi-treedb
```

### Isolated PR review

Configure the isolated Pi agent directory's `mcp.json` with a multi-repository
`treedb` HTTP endpoint ending in `/mcp?profile=review`. Check that `list_repos`
identifies the target checkout's GitHub origin. Run Pi in a separate, clean
checkout of the **reviewed project** detached at the PR head SHA. Load the
extension from the MCP checkout by absolute path.

```sh
npm ci --prefix "$MCP_CHECKOUT/packages/pi-treedb" || exit 1
cd "$REVIEW_CHECKOUT" || exit 1
test "$(git rev-parse HEAD)" = "$PR_HEAD_SHA" || exit 1
PI_CODING_AGENT_DIR="$REVIEW_AGENT_DIR" TREEDB_PI_AUTO_MEMORY=0 \
  TREEDB_PI_AUTO_PRESENCE=0 TREEDB_PI_PUSH=0 \
  pi -e "$MCP_CHECKOUT/packages/pi-treedb"
```

Use the bundled `treedb-code-review` skill. To check automatic pinning, inspect
a `get_file_context` call made without an explicit `ref`. The outgoing request
should include the head SHA and the response should report it in
`snapshot.verified_commit`. If the endpoint cannot match the workspace (for
example, a single-repository review endpoint without `list_repos`), pass the
SHA explicitly as `ref`. On a multi-repository endpoint also pass the target
`repo` explicitly. Verify the returned commit before relying on the source.

### Opt-in source range reuse

Use an endpoint that supports `review_context` views and `get_file_context` with
`max_bytes`. For an isolated Pi review, put the following in
`$REVIEW_AGENT_DIR/mcp.json` with your review endpoint URL. Keep any existing
per-tool overrides when editing an existing configuration.

```json
{
  "mcpServers": {
    "treedb": {
      "url": "http://127.0.0.1:7337/mcp?profile=review",
      "exposure": "codemode",
      "toolExposure": {
        "get_file_context": "direct",
        "review_context": "direct",
        "batch_query": "direct",
        "find_symbol": "direct",
        "search_code": "direct",
        "phrase_search": "direct",
        "code_graph": "direct",
        "memory_pack": "direct"
      }
    }
  }
}
```

Add `TREEDB_REVIEW_REUSE=1` to the isolated Pi command above. Use the direct
`mcp__treedb__get_file_context` tool with the exact `repo`, full commit SHA as
`ref`, explicit line ranges, and `max_bytes: 16384`. A direct request can reuse
previously visible lines at the same repo, commit, and path when the remaining
range is contiguous. The result names the omitted lines. Apply any cursor
against the narrowed ranges. For an exact reread, request only the omitted lines
with `max_bytes` or restart with reuse disabled. Omit `max_bytes` only for
legacy servers and check the actual returned end line. Fully covered ranges still execute
as requested. Coverage is cleared on session changes, history navigation, and
compaction, and nested codemode results are ineligible for reuse.

#### Pinned evidence view consumption (`review_context(view="evidence")`)

When `TREEDB_REVIEW_REUSE=1` is set and the connected server advertises
`"evidence"` in `mcp__treedb__review_context`'s `view` enum (feature-negotiated
via Pi tool schema introspection), direct `review_context(view="evidence")` calls
with explicit full-SHA `base_ref` and `ref` also seed verified coverage for
returned `status="indexed"` intervals:

- Only single-block, visible responses (`<= 16384` UTF-8 bytes, non-error, no
  spill file) whose `repo`, `base_ref`, `head_ref`, `snapshot` (`drift: false`,
  matching `base_commit` and `verified_commit`), continuation (`offset`,
  `next_offset`, `page_token`), and per-file `status="indexed"`, `ref`, canonical
  relative text path, and exact line count all validate enter coverage.
- Subsequent overlapping `get_file_context` reads skip only the already visible
  edge while preserving full intentional rereads and interior overlaps; errored,
  truncated, or omitted evidence entries never enter coverage.
- On older servers whose `review_context` schema lacks `"evidence"` (or when
  `TREEDB_REVIEW_REUSE` is unset), behavior is unchanged and the skill falls back
  to existing `outline`/`callers`/`symbols` views or legacy `review_context` plus
  bounded `get_file_context` reads. Keep at least one separate direct verified
  head `get_file_context` read for audit before reporting findings.

#### Opt-in bounded range defaulting (`TREEDB_REVIEW_BOUND_RANGES=1`)

Add `TREEDB_REVIEW_BOUND_RANGES=1` alongside `TREEDB_REVIEW_REUSE=1` on a
confirmed bounded-read server (verified via the `mcp__treedb__get_file_context`
tool schema exposing `max_bytes`, or `supportsBoundedSourceReads: true` in
programmatic runner setup) to keep direct commit-pinned text range reads bounded:

- Defaults `max_bytes: 16384` when `max_bytes` is omitted on direct,
  commit-pinned (`ref` = full 40-hex SHA) canonical relative text requests with
  explicit inclusive `start_line`/`end_line` bounds (single path or `paths` up
  to 16 items).
- Leaves valid explicit `max_bytes` (`4096..16384`) unchanged and rejects
  invalid explicit `max_bytes` without silent coercion.
- Rejects malformed line ranges (such as missing `end_line`, missing
  `start_line`, inverted bounds, or typos like `end_line_suffix`) locally with a
  short actionable diagnostic naming the failing path index and showing
  `{"path":"pkg/x.go","start_line":10,"end_line":40}`, logging the failure in
  session telemetry with no false coverage.
- Preserves legacy servers, disabled mode, unpinned/named refs, intentional
  unbounded single-path reads (no `start_line`/`end_line`/`max_bytes`),
  document/page/outline/full/chunk requests, non-canonical paths, mixed batches,
  and codemode/nested calls without normalizing or partially rewriting inputs.
- **Oversized single-line escape:** if a single line cannot fit in `16384`
  bytes, the error appends an opt-out hint explaining how to restart with
  `TREEDB_REVIEW_BOUND_RANGES` unset or `0` for an isolated explicit
  single-line retry without `max_bytes` (marking unresolved evidence if the line
  still fails or is truncated).

## What's New in v0.3.1

The bundled `treedb-code-review` skill now explains how to pin source reads
to the PR head, scope file listings, check per-file search limits and resume
partial reads. See [Isolated PR review](#isolated-pr-review) for setup.

## What's New in v0.3.0

- **Native Pi 1.9.0 MCP integration (zero split-brain)**:
  - Reuses an existing `"treedb"` entry in `$PI_CODING_AGENT_DIR/mcp.json` (`~/.pi/agent/mcp.json`) or trusted `.pi/mcp.json` without registering a conflicting server (notifies once via `ctx.ui.notify` if `--treedb-url` differs from `mcp.json`). In HTTP daemon mode (`mcp.json` configures `url`), the companion shares the HTTP endpoint with zero stdio child processes. In local stdio mode (`mcp.json` configures `command`), Pi runs `treedb-repo-mcp mcp` for model tool calls while the companion lazily opens at most one session-scoped stdio helper client (`treedb-repo-mcp mcp`, which multiplexes cleanly over the local Unix socket daemon so index and memory state stay unified) for first-turn `memory_pack`, presence heartbeats, and slash commands, closing it on `session_shutdown`.
  - When `"treedb"` is not configured in `mcp.json`, auto-registers `"treedb"` via `pi.registerMcpServer("treedb", ...)` over Streamable HTTP (`--treedb-url` / `TREEDB_MCP_URL`) or resolved stdio (`--treedb-bin` / `TREEDB_MCP_BIN` / `PATH` / `~/.local/bin/treedb-repo-mcp`) using hybrid exposure (`exposure: "codemode"` with `batch_query`, `find_symbol`, `search_code`, `code_graph`, and `memory_pack` exposed `"direct"`).
  - Removes stale manual `treedb_*` wrapper tools so the model uses the complete, drift-free 34+ `mcp__treedb__*` surface (including `review_context`, `batch_query`, `doc_graph`, `search_traces`, `get_trace`, and all 6 coordination tools).
- **Mutable `tool_call` + `tool_result` middleware (direct AND `codemode`-nested)**:
  - Auto-pins `ref: git.headSha` on commit-aware tools (`search`, `search_code`, `find_symbol`, `phrase_search`, `code_graph`, `get_file_context`, `memory_recall`, `memory_pack`, `review_context`, `batch_query`) when targeting the workspace repo (opt out with `ref: ""` or `--treedb-no-auto-ref`).
  - Auto-selects the workspace `repo` in multi-repo mode and auto-links `linked_commit_sha` on `memory_retain`.
  - Injects a deterministic, prompt-cache-safe 1-line `<treedb_session agent_id="..." session_id="..." ... />` hint on `before_agent_start`. Callers **must** pass `agent_id` and `session_id` explicitly on direct `mcp__treedb__register_turn` calls because Pi validates required JSON-schema arguments before `tool_call` runs; `tool_call` middleware retains `agent_id`/`session_id` auto-injection as defense-in-depth for optional-arg tools (`agent_activity`, `agent_message`, `agent_lease`, `compute_lease`) and `codemode` calls, plus provenance overrides (`host`, workspace `branch`/`head_sha`).
  - Records latency, response bytes, estimated tokens, `verified_commit`, `overlay_files`, and `stale_memories` into `SessionTelemetry` and emits `pi-otel`-compatible OpenTelemetry spans.
- **Zero-token live SSE push coordination bridge**:
  - Subscribes via `fetch` SSE to `<httpBase>/api/messages/stream?agent_id=<id>&session_id=<sid>&deliver_unread=false` (omitting `transport` so `treedb-repo-mcp` marks the session as an active `"sse"` watcher and suppresses `[WATCHER OFFLINE]` nudges).
  - Reconnects with exponential backoff (`1s..30s`), `after_id` / `Last-Event-ID` cursor catch-up, bounded LRU deduplication, and self-echo filtering.
  - Injects incoming messages via `pi.sendMessage({ customType: "treedb-push", ... }, { triggerTurn: true, deliverAs })` — routing urgent alerts, `treedb-compute-scheduler` 60s lease offers, and 20m lease check-ins as `"steer"`, and normal peer messages as `"followUp"`.
- **Prompt-cache-safe `memory_pack` + real session presence**:
  - Prefers `memory_pack` (falling back to `memory_recall`) on the first turn, keeping `<treedb_memories>` byte-identical across turns until `session_compact` or `/treedb-refresh`.
  - Emits lifecycle presence (`online` / `working` / `idle` / `offline`) with `client: "pi"`, real `session_id`, `repo`, and `branch` on `session_start`, `before_agent_start`, `agent_end`, and `session_shutdown` (omitting `summary` so task summaries from `register_turn` are preserved).
- **5 bundled official TreeDB skills**:
  - `treedb-repo-mcp-search` (with Pi `codemode` usage tip)
  - `treedb-agent-memory`
  - `treedb-code-review`
  - `treedb-doc-corpus`
  - `treedb-dependency-search`

## Configuration

| Flag | Environment Variable | Purpose |
| --- | --- | --- |
| `--treedb-url` | `TREEDB_MCP_URL` | Streamable HTTP URL for `treedb-repo-mcp` (e.g. `http://127.0.0.1:7337/mcp`) |
| `--treedb-config` | `TREEDB_MCP_CONFIG` | Multi-repo `repos.toml` path (auto-detected at `~/.config/treedb-mcp/repos.toml` if present) |
| `--treedb-bin` | `TREEDB_MCP_BIN` | Explicit path to `treedb-repo-mcp` binary |
| *(none)* | `TREEDB_MCP_REPO` | Default target repo name in multi-repo mode |
| *(none)* | `TREEDB_AGENT_ID` | Override persistent coordination `agent_id` (default `pi-<repo>-<sid8>`) |
| `--treedb-no-auto-ref` | `TREEDB_PI_AUTO_PIN_REF=0` | Disable automatic `HEAD` commit pinning |
| `--treedb-no-auto-memory` | `TREEDB_PI_AUTO_MEMORY=0` | Disable automatic first-turn `memory_pack` recall |
| `--treedb-no-push` | `TREEDB_PI_PUSH=0` | Disable the live zero-token SSE push coordination bridge |
| *(none)* | `TREEDB_PI_AUTO_PRESENCE=0` | Disable automatic `agent_activity` presence heartbeats |
| *(none)* | `TREEDB_REVIEW_REUSE=1` | Opt into isolated review source range reuse for direct commit-pinned `get_file_context` calls |
| *(none)* | `TREEDB_REVIEW_BOUND_RANGES=1` | Opt into defaulting `max_bytes=16384` and validating paired line ranges on direct commit-pinned text reads (requires `TREEDB_REVIEW_REUSE=1` and a confirmed bounded server) |

## Slash Commands

- `/treedb-stats` — Show local TreeDB MCP latency (`p50`/`p95`), commit-pinning, token estimates, and SSE push bridge counters.
- `/treedb-status [repo]` — Inspect resolved MCP transport source, identity, push bridge state, and live `treedb-repo-mcp` index freshness.
- `/treedb-inbox [all]` — Inspect unread (or all) TreeDB coordination inbox messages for this Pi session.
- `/treedb-peers [repo]` — List active peer agents and open leases across the TreeDB coordination plane.
- `/treedb-refresh` — Clear cached `memory_pack` and mounted repo metadata so fresh context reloads on the next turn.
