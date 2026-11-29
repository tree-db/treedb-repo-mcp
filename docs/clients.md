# MCP Client Setup Guide

Configure **`treedb-repo-mcp`** across Claude Code, OpenAI Codex, Cursor, Pi, or any MCP client supporting stdio or Streamable HTTP.

## 1. Install `treedb-repo-mcp`

Static `CGO_ENABLED=0` binary (Linux/macOS, `amd64`/`arm64`, SHA-256 verified):

```sh
curl -fsSL https://raw.githubusercontent.com/snissn/treedb-repo-mcp/main/scripts/install.sh | sh
```

Register your repositories once in `~/.config/treedb-mcp/repos.toml`:

```sh
treedb-repo-mcp repo add /path/to/repo-a
treedb-repo-mcp repo add /path/to/repo-b --no-github
treedb-repo-mcp sync --config ~/.config/treedb-mcp/repos.toml
treedb-repo-mcp repos status
```

---

## 2. Claude Code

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

## 5. Pi Coding Agent (`@snissn/pi-treedb`)

Install the native Pi extension for automatic `HEAD` commit pinning, prompt-cache-safe first-turn `<treedb_memories>` recall, `/treedb-stats`, and `pi-otel`-compatible OpenTelemetry spans:

```sh
pi install npm:@snissn/pi-treedb
```

Or load directly from a local checkout:

```sh
pi -e ./packages/pi-treedb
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

---

## 7. Registry Metadata & Agent Setup Manifest

- Official MCP Registry metadata: [`server.json`](../server.json) (`io.github.snissn/treedb-repo-mcp`)
- One-prompt agent setup manifest: [`llms.txt`](../llms.txt)
- Reproducible self-contained local demo: [`scripts/demo.sh`](../scripts/demo.sh)
