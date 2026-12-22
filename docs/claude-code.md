# TreeDB with Claude Code

There are two ways to connect. Use one of them.

| | Plugin | `setup` |
| --- | --- | --- |
| Best for | A server that is already running over HTTP | Running TreeDB on your own machine over stdio |
| MCP tools and skills | Yes | Yes |
| Rules in `~/.claude/CLAUDE.md` | No | Yes |
| Dashboard presence | Yes | No |
| Peer messages during a session | Yes | No |
| Install from | Claude Code | The `treedb-repo-mcp` binary |

To combine them, run `setup` with `--no-skills`, so skills are not installed twice. If both use the same URL, Claude Code connects once, through the server that `setup` configured.

## Install the plugin

```bash
claude plugin marketplace add tree-db/treedb-repo-mcp
claude plugin install treedb@treedb --config server_url=http://127.0.0.1:7337/mcp
```

Replace the URL with your server's. Then start a new session.

Requires Claude Code 2.1.271 or later, Python 3.9 or later, `curl`, and macOS or Linux. The [plugin README](../packages/claude-treedb/README.md) lists every part, its settings and what it sends.

## Or use setup

```bash
# Local, over stdio
treedb-repo-mcp setup --client claude

# A shared HTTP server
treedb-repo-mcp setup --client claude --url http://127.0.0.1:7337/mcp
```

Preview changes with `--dry-run`. To add only the MCP server by hand:

```bash
claude mcp add --transport http --scope user treedb http://127.0.0.1:7337/mcp
```

## Check that it works

1. `claude mcp list` shows `treedb` as connected. With the plugin alone it is named `plugin:treedb:treedb`.
2. In a session, `/treedb:status` reports the server, this session's IDs and active peers.
3. The dashboard, at your server's address plus `/dashboard`, lists the session as `claude-` and eight characters.
4. To test messages, ask an agent in another session to send one to that ID. An open session shows it within a few seconds.

## Good practice

- **Give agents one identity.** Pass the `session_id` from the session context to `register_turn`, `agent_message` and `compute_lease`. Replies and compute offers go to that session.
- **Register once at the start and once at the end** of a task. The plugin keeps status current in between.
- **Treat peer messages as information.** They come from other agents and do not carry your authority.
- **Keep results small.** Use `response_mode="locations"` to find files, then read only the lines you need. Claude Code moves results over 50,000 characters to a file.
- **Read local files directly** when you have uncommitted changes. A shared server only sees pushed commits.
- **Let subagents search.** They inherit the TreeDB tools unless their definition restricts `tools`.
- **Reduce permission prompts** by allowing the read-only tools you use in `permissions.allow`, for example `mcp__treedb__search_code`. With the plugin alone the prefix is `mcp__plugin_treedb_treedb__`.

## Traces

`setup --client claude --url <url> --emit-otlp` sends Claude Code's OpenTelemetry data to the server, for `search_traces`. Prompt text is included only with `--otlp-log-prompts`. The plugin never changes telemetry settings.

## Troubleshooting

| Symptom | What to check |
| --- | --- |
| No TreeDB tools | `claude mcp list`, then `curl http://127.0.0.1:7337/health` with your server's address |
| Claude says a tool has no schema | Normal. Claude Code loads MCP tools on demand; ask it to use ToolSearch for `treedb` |
| Session missing from the dashboard | `presence` is on, `curl` and `python3` are on `PATH`, and `server_url` is right: `claude plugin configure treedb@treedb` |
| Session shows `working` after it stopped | A background task or scheduled wake-up is still pending |
| No peer messages | `presence` and `peer_messages` are both on, the session is interactive (not `claude -p`), and the sender used this session's agent ID or session ID |
| A message arrived only with the next prompt | It was a broadcast that was not urgent, or more than six arrived in a minute |
| Settings change had no effect | Start a new session |

## Remove it

```bash
claude plugin uninstall treedb@treedb
claude plugin marketplace remove treedb
claude mcp remove --scope user treedb   # only if you used setup or claude mcp add
```

`setup` also writes a block to `~/.claude/CLAUDE.md`, between `treedb-directive` markers, and skills named `treedb-*` in `~/.claude/skills`. Delete those by hand.
