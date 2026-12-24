#!/bin/sh
# Self-contained local demo of treedb-repo-mcp (zero external network required):
#   1. Multi-repo registry (repos.toml) + repos status
#   2. Commit-pinned fail-closed overlay AST symbol search (ref=HEAD over base v1)
#   3. Code-linked agent_memories (memory_retain at v1 -> memory_recall drift warning at v2)
#
# Usage:
#   sh scripts/demo.sh
#   TREEDB_MCP_BIN=/path/to/treedb-repo-mcp sh scripts/demo.sh

set -eu

WORK=""
SOCK_DIR=""
SOCK=""
DAEMON_PID=""

cleanup() {
  if [ -n "$DAEMON_PID" ]; then
    kill "$DAEMON_PID" 2>/dev/null || true
    wait "$DAEMON_PID" 2>/dev/null || true
  fi
  if [ -n "$SOCK_DIR" ] && [ -d "$SOCK_DIR" ]; then
    rm -rf "$SOCK_DIR"
  fi
  if [ -n "$WORK" ] && [ -d "$WORK" ]; then
    rm -rf "$WORK"
  fi
}

trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

say() {
  printf '\n==> %s\n' "$*"
}

resolve_bin() {
  if [ -n "${TREEDB_MCP_BIN:-}" ]; then
    if [ -f "$TREEDB_MCP_BIN" ] && [ -x "$TREEDB_MCP_BIN" ]; then
      printf '%s' "$TREEDB_MCP_BIN"
      return
    fi
    printf 'error: TREEDB_MCP_BIN=%s is not an executable file\n' "$TREEDB_MCP_BIN" >&2
    exit 1
  fi
  if command -v treedb-repo-mcp >/dev/null 2>&1; then
    command -v treedb-repo-mcp
    return
  fi
  if [ -f "${HOME}/.local/bin/treedb-repo-mcp" ] && [ -x "${HOME}/.local/bin/treedb-repo-mcp" ]; then
    printf '%s' "${HOME}/.local/bin/treedb-repo-mcp"
    return
  fi
  if [ -f "./cmd/treedb-repo-mcp/main.go" ] && command -v go >/dev/null 2>&1; then
    if [ ! -s "./internal/dashboard/dist/index.html" ] && [ -f "./web/dashboard/package.json" ] && command -v npm >/dev/null 2>&1; then
      if [ ! -f "./web/dashboard/node_modules/.package-lock.json" ] || [ -n "$(find ./web/dashboard/package-lock.json -newer ./web/dashboard/node_modules/.package-lock.json 2>/dev/null)" ]; then
        npm --prefix web/dashboard ci --ignore-scripts >&2
      fi
      npm --prefix web/dashboard run build >&2
    fi
    built="${WORK}/treedb-repo-mcp"
    GOWORK=off go build -o "$built" ./cmd/treedb-repo-mcp
    printf '%s' "$built"
    return
  fi
  printf 'error: treedb-repo-mcp binary not found (set TREEDB_MCP_BIN or run scripts/install.sh)\n' >&2
  exit 1
}

git_init_commit() {
  dir="$1"
  msg="$2"
  git -C "$dir" -c user.name="TreeDB Demo" -c user.email="demo@example.com" -c commit.gpgsign=false add .
  git -C "$dir" -c user.name="TreeDB Demo" -c user.email="demo@example.com" -c commit.gpgsign=false commit -q -m "$msg"
}

main() {
  WORK="$(mktemp -d 2>/dev/null || mktemp -d -t treedb-demo)"
  # Private 0700 short directory under /tmp keeps the Unix socket path well below
  # macOS's 104-byte sun_path limit without predictable /tmp filenames.
  SOCK_DIR="$(mktemp -d /tmp/td-XXXXXX)"
  SOCK="${SOCK_DIR}/d.sock"
  BIN="$(resolve_bin)"

  say "Using binary: ${BIN} ($("$BIN" version))"

  # 1. Create two temporary git repositories
  REPO_A="${WORK}/repo-alpha"
  REPO_B="${WORK}/repo-beta"
  DATA_A="${WORK}/data-alpha"
  DATA_B="${WORK}/data-beta"
  CFG="${WORK}/repos.toml"

  mkdir -p "$REPO_A" "$REPO_B"
  git -C "$REPO_A" init -q -b main
  cat >"${REPO_A}/engine.go" <<'EOF'
package alpha

// ApplyDelta applies a verified commit delta on top of the TreeDB base index.
func ApplyDelta(baseSHA, targetSHA string) error {
	return nil
}
EOF
  git_init_commit "$REPO_A" "v1: add ApplyDelta"
  V1_SHA="$(git -C "$REPO_A" rev-parse HEAD)"

  git -C "$REPO_B" init -q -b main
  cat >"${REPO_B}/README.md" <<'EOF'
# Repo Beta

Secondary repository indexed simultaneously in one multi-repo TreeDB daemon.
EOF
  git_init_commit "$REPO_B" "v1: add docs"

  # 2. Register both repos in repos.toml and sync
  say "1. Multi-Repo Control Plane (repo add + sync + repos status)"
  "$BIN" repo add "$REPO_A" --name demo/alpha --data-dir "$DATA_A" --no-github --no-watch --git-poll 0s --config "$CFG"
  "$BIN" repo add "$REPO_B" --name demo/beta --data-dir "$DATA_B" --no-github --no-watch --git-poll 0s --config "$CFG"
  "$BIN" sync --config "$CFG"
  "$BIN" repos status --config "$CFG"

  # 3. Advance repo-alpha to commit v2 WITHOUT re-syncing, then run a commit-pinned overlay query
  say "2. Commit-Pinned Fail-Closed Overlay Search (HEAD=v2 over base=v1 without re-indexing)"
  cat >>"${REPO_A}/engine.go" <<'EOF'

// OverlayTargetV2 exists only in commit v2 (not yet in the v1 base index).
func OverlayTargetV2(ref string) string {
	return ref
}
EOF
  git_init_commit "$REPO_A" "v2: add OverlayTargetV2"
  V2_SHA="$(git -C "$REPO_A" rev-parse HEAD)"

  printf 'Indexed base commit: %s\nTarget HEAD commit:  %s\n' "$V1_SHA" "$V2_SHA"
  "$BIN" query --repo "$REPO_A" --data-dir "$DATA_A" --no-github --target symbol --defs-only --ref "$V2_SHA" "OverlayTargetV2"

  # 4. Live MCP daemon demo: retain a code-linked memory at v1 and recall at v2 -> stale_code_warning
  say "3. Code-Linked Agent Memory + Automatic Git Drift Warning (via live multi-repo MCP)"
  "$BIN" daemon --config "$CFG" --socket "$SOCK" --skip-initial-sync >"${WORK}/daemon.log" 2>&1 &
  DAEMON_PID="$!"

  waited=0
  while [ ! -S "$SOCK" ]; do
    if ! kill -0 "$DAEMON_PID" 2>/dev/null; then
      printf 'error: daemon exited early before creating socket %s\n' "$SOCK" >&2
      cat "${WORK}/daemon.log" >&2 || true
      exit 1
    fi
    waited=$((waited + 1))
    if [ "$waited" -gt 100 ]; then
      printf 'error: daemon did not create socket %s\n' "$SOCK" >&2
      cat "${WORK}/daemon.log" >&2 || true
      exit 1
    fi
    sleep 0.1
  done

  MCP_INPUT="${WORK}/mcp_requests.jsonl"
  cat >"$MCP_INPUT" <<EOF
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"demo","version":"0.2.0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_retain","arguments":{"repo":"demo/alpha","kind":"gotcha","title":"ApplyDelta invariant","body":"Always verify baseSHA before applying commit overlays.","linked_paths":["engine.go"],"linked_commit_sha":"${V1_SHA}"}}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_recall","arguments":{"repo":"demo/alpha","query":"ApplyDelta invariant","ref":"${V2_SHA}"}}}
EOF

  "$BIN" mcp --config "$CFG" --socket "$SOCK" --no-autostart <"$MCP_INPUT"

  say "Demo complete (all temporary repos, indexes, and daemon cleaned up automatically)."
}

main "$@"
