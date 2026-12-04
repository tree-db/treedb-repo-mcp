#!/usr/bin/env bash
set -euo pipefail

# 1-command Vendor-Neutral PR Review Bot Demo Kit:
# Commit-exact PR inspection (ref=<pr_sha>) + AST blast radius (code_graph)
# + code-linked architectural drift detection (memory_pack [STALE CODE])
# over Streamable HTTP POST /mcp.
#
# Usage:
#   ./examples/pr-review-demo/run_pr_review_demo.sh [--bin /path/to/treedb-repo-mcp]

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/../.." && pwd)
BIN="${TREEDB_BIN:-}"

while [ $# -gt 0 ]; do
  case "$1" in
    --bin)
      if [ $# -lt 2 ]; then
        echo "ERROR: --bin requires a path argument" >&2
        exit 2
      fi
      BIN="$2"
      shift 2
      ;;
    --bin=*)
      BIN="${1#*=}"
      shift
      ;;
    -h|--help)
      echo "Usage: $0 [--bin /path/to/treedb-repo-mcp]"
      exit 0
      ;;
    *)
      if [ -z "$BIN" ]; then
        BIN="$1"
        shift
      else
        echo "ERROR: unexpected argument: $1" >&2
        exit 2
      fi
      ;;
  esac
done

WORK_DIR=$(mktemp -d "${TMPDIR:-/tmp}/treedb-pr-review-demo.XXXXXX")
MCP_PID=""

cleanup() {
  if [ -n "$MCP_PID" ]; then
    kill "$MCP_PID" 2>/dev/null || true
    wait "$MCP_PID" 2>/dev/null || true
  fi
  if [ "${KEEP_DEMO_DIR:-0}" != "1" ]; then
    rm -rf "$WORK_DIR"
  else
    echo "KEEP_DEMO_DIR=1 set; artifacts preserved at: $WORK_DIR"
  fi
}
trap cleanup EXIT INT TERM

if [ -z "$BIN" ]; then
  if command -v treedb-repo-mcp >/dev/null 2>&1; then
    BIN=$(command -v treedb-repo-mcp)
  else
    echo "==> Building treedb-repo-mcp (CGO_ENABLED=0) into $WORK_DIR/treedb-repo-mcp ..."
    BIN="$WORK_DIR/treedb-repo-mcp"
    (cd "$REPO_ROOT" && CGO_ENABLED=0 GOWORK=off go build -o "$BIN" ./cmd/treedb-repo-mcp)
  fi
fi

REPO_DIR="$WORK_DIR/demo-billing-repo"
DB_DIR="$WORK_DIR/treedb-data"
META_JSON="$WORK_DIR/repo_meta.json"

echo "==> [1/4] Generating synthetic git repo (main + feature PR modifying CalculatePricing)..."
python3 "$SCRIPT_DIR/generate_demo_repo.py" --out "$REPO_DIR" --meta-out "$META_JSON" >/dev/null

echo "==> [2/4] Indexing main branch into TreeDB (--no-github --embed-preset lexical)..."
"$BIN" sync \
  --dir "$REPO_DIR" \
  --data-dir "$DB_DIR" \
  --no-github \
  --embed-preset lexical

PORT=$(python3 - <<'PY'
import socket
s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
)
MCP_URL="http://127.0.0.1:${PORT}/mcp"

echo "==> [3/4] Starting treedb-repo-mcp Streamable HTTP daemon on ${MCP_URL}..."
"$BIN" daemon \
  --dir "$REPO_DIR" \
  --data-dir "$DB_DIR" \
  --http "127.0.0.1:${PORT}" \
  --no-github \
  --no-watch \
  --embed-preset lexical \
  >"$WORK_DIR/mcp.log" 2>&1 &
MCP_PID=$!

# Wait for Streamable HTTP POST /mcp to accept JSON-RPC initialize via curl.
READY=0
for _ in $(seq 1 60); do
  if curl -fsS -X POST "$MCP_URL" \
    -H "Content-Type: application/json" \
    -H "Accept: application/json" \
    -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"pr-review-bot-demo","version":"1.0"}}}' \
    >/dev/null 2>&1; then
    READY=1
    break
  fi
  sleep 0.1
done

if [ "$READY" -ne 1 ]; then
  echo "ERROR: treedb-repo-mcp HTTP daemon did not become ready in time" >&2
  cat "$WORK_DIR/mcp.log" >&2 || true
  exit 1
fi

echo "==> [4/4] Seeding main-branch architectural rule & running PR Review Bot at ref=<pr_sha>..."
python3 - "$MCP_URL" "$META_JSON" <<'PY'
import json
import sys
import time
import urllib.request
from pathlib import Path

mcp_url = sys.argv[1]
meta = json.loads(Path(sys.argv[2]).read_text(encoding="utf-8"))

base_sha = meta["base_sha"]
pr_sha = meta["pr_sha"]
pr_branch = meta["pr_branch"]
target_symbol = meta["target_symbol"]
changed_files = meta["changed_files"]

req_id = 1

def mcp_call(method, params=None):
    global req_id
    req_id += 1
    payload = json.dumps({
        "jsonrpc": "2.0",
        "id": req_id,
        "method": method,
        "params": params or {},
    }).encode("utf-8")
    req = urllib.request.Request(
        mcp_url,
        data=payload,
        headers={
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=20) as resp:
        return json.loads(resp.read().decode("utf-8"))

def call_tool_json(name, arguments):
    t0 = time.perf_counter()
    resp = mcp_call("tools/call", {"name": name, "arguments": arguments})
    dt_ms = (time.perf_counter() - t0) * 1000.0
    if "error" in resp:
        raise RuntimeError(f"tool {name} JSON-RPC error: {resp['error']}")
    res = resp.get("result", {})
    if res.get("isError"):
        raise RuntimeError(f"tool {name} returned error: {res}")
    text = "\n".join(
        c.get("text", "")
        for c in res.get("content", [])
        if c.get("type") == "text"
    )
    return json.loads(text), dt_ms

# Step A: Seed an architectural review rule anchored to main (base_sha).
retain_res, retain_ms = call_tool_json("memory_retain", {
    "kind": "decision",
    "title": "Pricing Rounding & Invoice Parity Invariant",
    "body": (
        "CalculatePricing in pricing/pricing.go MUST preserve half-up integer cent rounding "
        "parity between checkout quotes (checkout/checkout.go) and monthly invoices "
        "(invoice/invoice.go). Any change to pricing/pricing.go requires auditing all downstream "
        "callers before merge."
    ),
    "tags": ["pr-review-rule", "billing", "invariant"],
    "linked_paths": ["pricing/pricing.go"],
    "linked_symbols": ["CalculatePricing"],
    "linked_commit_sha": base_sha,
})

# Step B: PR Review Bot — 1) Commit-exact symbol definition at ref=<pr_sha>.
sym_res, sym_ms = call_tool_json("find_symbol", {
    "name": target_symbol,
    "defs_only": True,
    "include_body": True,
    "ref": pr_sha,
})

# Step C: PR Review Bot — 2) AST blast-radius analysis at ref=<pr_sha>.
graph_res, graph_ms = call_tool_json("code_graph", {
    "symbol": target_symbol,
    "mode": "blast_radius",
    "depth": 2,
    "include_tests": False,
    "ref": pr_sha,
})

# Step D: PR Review Bot — 3) Architectural rule & [STALE CODE] drift check at ref=<pr_sha>.
pack_res, pack_ms = call_tool_json("memory_pack", {
    "query": "CalculatePricing pricing rounding invoice parity invariant",
    "ref": pr_sha,
    "max_tokens": 1500,
})

# --- Strict Verification Assertions ---
sym_hits = sym_res.get("hits") or sym_res.get("symbols") or []
if not sym_hits:
    raise SystemExit(f"FAIL: find_symbol returned no hits at ref={pr_sha}: {sym_res}")

sym_blob = json.dumps(sym_res)
if "pricing/pricing.go" not in sym_blob or "NormalizeSeatCount" not in sym_blob:
    raise SystemExit(
        f"FAIL: find_symbol at ref={pr_sha} did not reflect PR commit body:\n{sym_blob[:600]}"
    )

callers = graph_res.get("blast_radius") or graph_res.get("callers") or []
caller_files = sorted({
    e.get("path", "")
    for e in callers
    if isinstance(e, dict) and e.get("path")
})
impact_summary = graph_res.get("impact") or {}
if isinstance(impact_summary, dict):
    for f in impact_summary.get("impacted_files") or []:
        if f and f not in caller_files:
            caller_files.append(f)
caller_files = sorted(set(caller_files))

if len(caller_files) < 2 or "api/handler.go" not in caller_files:
    raise SystemExit(
        f"FAIL: expected blast radius across >=2 caller files including 2nd-hop api/handler.go, got {caller_files}\n"
        f"raw code_graph response: {json.dumps(graph_res, indent=2)[:800]}"
    )

memories = pack_res.get("memories") or []
drift_warnings = pack_res.get("drift_warnings") or []
packed_md = pack_res.get("packed_markdown") or ""
has_rule = any(
    "Pricing Rounding & Invoice Parity Invariant" in (m.get("title", "") + m.get("body", ""))
    for m in memories
)
has_stale = (
    any(m.get("stale_code_warning") for m in memories)
    or bool(drift_warnings)
    or "[STALE CODE]" in packed_md
)

if not has_rule:
    raise SystemExit(f"FAIL: memory_pack did not surface retained review rule:\n{json.dumps(pack_res, indent=2)[:800]}")
if not has_stale:
    raise SystemExit(f"FAIL: memory_pack did not surface [STALE CODE] drift warning at ref={pr_sha}:\n{json.dumps(pack_res, indent=2)[:800]}")

# Identify downstream callers NOT modified in the PR (high-priority review risk).
untouched_impacted = [f for f in caller_files if f not in changed_files]

# --- Render Clean Deterministic Markdown PR Review Comment ---
print("")
print("================================================================================")
print("## Automated PR Review Report (treedb-repo-mcp)")
print("")
print(f"- **Branch:** `{pr_branch}` (`{pr_sha[:12]}` vs base `{base_sha[:12]}`)")
print(f"- **Inspected Symbol:** `{target_symbol}` (`pricing/pricing.go`)")
print(f"- **MCP Latencies:** `find_symbol` {sym_ms:.2f}ms | `code_graph` {graph_ms:.2f}ms | `memory_pack` {pack_ms:.2f}ms")
print("")
print("### 1. Commit-Exact Symbol Inspection (`find_symbol`, `ref=<pr_sha>`)")
first_hit = sym_hits[0]
def_path = first_hit.get("path", "pricing/pricing.go")
def_line = first_hit.get("start_line") or first_hit.get("line") or 0
print(f"- Verified `{target_symbol}` definition at `{def_path}:{def_line}` on commit `{pr_sha[:12]}`.")
print("- Detected PR-specific changes inside function body (`NormalizeSeatCount` + floor-division discount calculation).")
print("")
print("### 2. Downstream Blast Radius (`code_graph`, `mode=blast_radius`, `depth=2`)")
print(f"- **Impacted Caller Files ({len(caller_files)}):** " + ", ".join(f"`{f}`" for f in caller_files))
if untouched_impacted:
    print("- **Review Alert (Untouched Downstream Callers):** " + ", ".join(f"`{f}`" for f in untouched_impacted) + " were not updated in this PR.")
for edge in callers[:6]:
    c_name = edge.get("caller_name") or edge.get("caller_qualified_name") or "unknown"
    c_path = edge.get("path", "")
    c_line = edge.get("line", 0)
    hop = edge.get("hop", 1)
    print(f"  - hop {hop}: `{c_name}` at `{c_path}:{c_line}`")
print("")
print("### 3. Architectural Invariants & Drift Alerts (`memory_pack`, `ref=<pr_sha>`)")
for m in memories:
    stale_tag = " **[STALE CODE]**" if m.get("stale_code_warning") else ""
    print(f"- **{m.get('title', 'Rule')}**{stale_tag}: {m.get('body', '').strip()}")
for w in drift_warnings:
    print(f"- Drift Warning: `{w}`")
print("")
print("### Verdict")
print("- **CHANGES REQUESTED:** PR modifies `pricing/pricing.go` (violating/drifting from a linked architectural invariant) and impacts untouched downstream callers (`invoice/invoice.go`, `api/handler.go`).")
print("================================================================================")
print(f"VERIFIED: find_symbol OK, blast_radius={len(caller_files)} files ({', '.join(caller_files)}), review_rule=HIT, stale_code_warning=TRUE")
PY
