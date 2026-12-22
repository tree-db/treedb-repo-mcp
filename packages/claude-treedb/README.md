# TreeDB for Claude Code

Connects Claude Code to a [`treedb-repo-mcp`](../../README.md) server you already run.

```bash
claude plugin marketplace add tree-db/treedb-repo-mcp
claude plugin install treedb@treedb --config server_url=http://127.0.0.1:7337/mcp
```

Requires Claude Code 2.1.271 or later, `python3` 3.9 or later, and `curl`. macOS and Linux.

## What it adds

| Part | What it does |
| --- | --- |
| MCP server | The TreeDB search, memory and coordination tools. If you already configured the same URL, Claude Code keeps yours and skips this one |
| Skills | Search, code review, dependency search, document search and agent memory. `/treedb:status` and `/treedb:inbox` run only when you type them |
| Session context | Tells Claude the session's TreeDB IDs, so peer replies reach it |
| Presence | Shows the session on the TreeDB dashboard as working, idle or offline |
| Peer messages | Tells Claude when another agent sends it a message, while the session is open |

## Settings

Change these with `claude plugin configure treedb@treedb`, then start a new session.

| Option | Default | Meaning |
| --- | --- | --- |
| `server_url` | `http://127.0.0.1:7337/mcp` | Your server's MCP endpoint |
| `presence` | `true` | Report session status to the server. `false` also turns off peer messages |
| `peer_messages` | `true` | Listen for messages while a session is open. Needs `presence`, because the server lists every listening session |

## What is sent

**Presence** sends the session ID, host name, repository, branch, status, model, the name of the last tool used, and token totals read from the local transcript. It never sends prompts, replies or tool arguments. With `presence` off, the plugin sends nothing in the background. A server without TLS receives this unencrypted, so use one on your machine or a network you trust.

**Tool calls** send whatever Claude puts in them, as with any MCP server.

## Peer messages and cost

Each message shown to Claude can start a turn, which uses tokens. To limit that:

- Direct messages and urgent broadcasts are shown at once, up to six a minute.
- Everything else is listed once, with your next prompt.
- Only the sender, priority and message ID are shown. Claude fetches the text itself, knowing it came from another agent.

Live messages need an interactive session. With `claude -p`, call `agent_message(action="inbox")` instead.

## Development

```bash
python3 -m unittest discover -s packages/claude-treedb/tests
claude plugin validate --strict packages/claude-treedb
claude --plugin-dir packages/claude-treedb
```

The bundled skills and `scripts/treedb-agent-hook.sh` are copies of the originals in this repository. `TestClaudePluginParity` in `skills/` fails if they differ.
