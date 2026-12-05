#!/usr/bin/env bash
set -euo pipefail

# 1-command benchmark comparing TreeDB `memory-serve --compat=server-memory`
# against the official `@modelcontextprotocol/server-memory` (JSON file backend)
# over stdio JSON-RPC 2.0.

SCALES="${SCALES:-1000,10000,25000}"
BATCH_SIZE="${BATCH_SIZE:-250}"
OPS="${OPS:-50}"
SCALE_TIMEOUT="${SCALE_TIMEOUT:-90}"
BIN="${BIN:-}"
SKIP_OFFICIAL="${SKIP_OFFICIAL:-0}"
JSON_OUT="${JSON_OUT:-}"
KEEP_DIR="${KEEP_DIR:-0}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --scales) SCALES="$2"; shift 2 ;;
    --batch-size) BATCH_SIZE="$2"; shift 2 ;;
    --ops) OPS="$2"; shift 2 ;;
    --scale-timeout) SCALE_TIMEOUT="$2"; shift 2 ;;
    --bin) BIN="$2"; shift 2 ;;
    --skip-official) SKIP_OFFICIAL=1; shift ;;
    --json-out) JSON_OUT="$2"; shift 2 ;;
    --keep-dir) KEEP_DIR=1; shift ;;
    -h|--help)
      cat <<'EOF'
Usage: run_server_memory_bench.sh [options]
  --scales LIST        Comma-separated entity counts (default: 1000,10000,25000)
  --batch-size N       Entities/relations per bulk call (default: 250)
  --ops N              Queries/mutations per latency phase (default: 50)
  --scale-timeout SEC  Per-server timeout per scale in seconds (default: 90)
  --bin PATH           Prebuilt treedb-repo-mcp binary (builds CGO_ENABLED=0 if omitted)
  --skip-official      Skip @modelcontextprotocol/server-memory comparison
  --json-out PATH      Optional path to write raw JSON benchmark results
  --keep-dir           Preserve temporary benchmark directory on exit
EOF
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 2
      ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/treedb_sm_bench_XXXXXX")"

cleanup() {
  if [[ "${KEEP_DIR}" != "1" ]]; then
    rm -rf "${WORK_DIR}"
  else
    echo "Preserved benchmark workspace: ${WORK_DIR}"
  fi
}
trap cleanup EXIT

if [[ -z "${BIN}" ]]; then
  BIN="${WORK_DIR}/treedb-repo-mcp"
  echo "[1/2] Building treedb-repo-mcp (GOWORK=off CGO_ENABLED=0)..."
  (cd "${REPO_ROOT}" && GOWORK=off CGO_ENABLED=0 go build -o "${BIN}" ./cmd/treedb-repo-mcp)
fi

ARGS=(
  "${SCRIPT_DIR}/bench_server_memory.py"
  --treedb-bin "${BIN}"
  --work-dir "${WORK_DIR}"
  --scales "${SCALES}"
  --batch-size "${BATCH_SIZE}"
  --ops "${OPS}"
  --scale-timeout "${SCALE_TIMEOUT}"
)

if [[ "${SKIP_OFFICIAL}" == "1" ]]; then
  ARGS+=(--skip-official)
fi
if [[ -n "${JSON_OUT}" ]]; then
  ARGS+=(--json-out "${JSON_OUT}")
fi

echo "[2/2] Running server-memory benchmark (scales=${SCALES}, batch=${BATCH_SIZE}, ops=${OPS}, timeout=${SCALE_TIMEOUT}s)..."
python3 "${ARGS[@]}"
