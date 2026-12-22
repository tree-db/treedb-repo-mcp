#!/bin/sh
# Runs the shared presence hook with this plugin's settings.
if [ "${CLAUDE_PLUGIN_OPTION_PRESENCE:-true}" != true ]; then
  echo '{}'
  exit 0
fi
export TREEDB_HOOK_CLIENT=claude-code
export TREEDB_HOOK_EVENT="$1"
export TREEDB_MCP_URL="${CLAUDE_PLUGIN_OPTION_SERVER_URL:-http://127.0.0.1:7337/mcp}"
export TREEDB_HOOK_STATE_DIR="${CLAUDE_PLUGIN_DATA:?}/presence"
exec sh "$(dirname "$0")/treedb-agent-hook.sh"
