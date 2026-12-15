#!/usr/bin/env bash
set -euo pipefail

# 1-command Vendor-Neutral PR Review Bot Demo Kit:
# Single-call diff-aware review_context(base_ref, ref) over --profile=review
# (Streamable HTTP POST /mcp?profile=review) surfacing changed AST symbols,
# untouched 1-2 hop callers, and [STALE CODE] architectural drift alerts.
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

echo "==> [4/4] Seeding main-branch rule & running single-call review_context via --profile=review..."
python3 - "$MCP_URL" "$META_JSON" <<'PY'
import json
import sys
import time
import urllib.request
from pathlib import Path

mcp_url = sys.argv[1]
review_url = f"{mcp_url}?profile=review"
meta = json.loads(Path(sys.argv[2]).read_text(encoding="utf-8"))

base_sha = meta["base_sha"]
pr_sha = meta["pr_sha"]
pr_branch = meta["pr_branch"]
target_symbol = meta["target_symbol"]

req_id = 1

def mcp_call(url, method, params=None, extra_headers=None):
    global req_id
    req_id += 1
    payload = json.dumps({
        "jsonrpc": "2.0",
        "id": req_id,
        "method": method,
        "params": params or {},
    }).encode("utf-8")
    headers = {
        "Content-Type": "application/json",
        "Accept": "application/json",
    }
    if extra_headers:
        headers.update(extra_headers)
    req = urllib.request.Request(url, data=payload, headers=headers, method="POST")
    with urllib.request.urlopen(req, timeout=20) as resp:
        return json.loads(resp.read().decode("utf-8"))

def call_tool_json(url, name, arguments, extra_headers=None):
    t0 = time.perf_counter()
    resp = mcp_call(url, "tools/call", {"name": name, "arguments": arguments}, extra_headers=extra_headers)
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

# Step A: Seed an architectural review rule anchored to main (base_sha) on the full profile.
call_tool_json(mcp_url, "memory_retain", {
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

# Step B: Single-call PR Review Context via compact read-only --profile=review.
review_headers = {"X-TreeDB-Profile": "review"}
tools_resp = mcp_call(review_url, "tools/list", {}, extra_headers=review_headers)
review_tools = [t["name"] for t in tools_resp.get("result", {}).get("tools", [])]
if "review_context" not in review_tools or "memory_retain" in review_tools:
    raise SystemExit(f"FAIL: unexpected review profile tools: {review_tools}")

rc, rc_ms = call_tool_json(review_url, "review_context", {
    "base_ref": base_sha,
    "ref": pr_sha,
    "depth": 2,
    "include_tests": True,
    "include_memory": True,
    "max_memory_tokens": 1500,
}, extra_headers=review_headers)

# --- Strict Verification Assertions ---
changed_syms = rc.get("changed_symbols") or []
has_calc = any(
    s.get("name") == target_symbol and s.get("path") == "pricing/pricing.go"
    for s in changed_syms
)
if not has_calc:
    raise SystemExit(f"FAIL: review_context did not identify modified {target_symbol}: {changed_syms}")

impact = rc.get("impact") or {}
untouched_callers = impact.get("untouched_callers") or []
untouched_files = sorted({c.get("path", "") for c in untouched_callers if c.get("path")})
if "api/handler.go" not in untouched_files or "invoice/invoice.go" not in untouched_files:
    raise SystemExit(
        f"FAIL: expected untouched callers including api/handler.go and invoice/invoice.go, got {untouched_files}\n"
        f"raw impact: {json.dumps(impact, indent=2)[:800]}"
    )

memories = rc.get("memories") or []
has_rule = any(
    "Pricing Rounding & Invoice Parity Invariant" in (m.get("title", "") + m.get("body", ""))
    for m in memories
)
has_stale = any(bool(m.get("stale_code_warning")) for m in memories)
if not has_rule or not has_stale:
    raise SystemExit(
        f"FAIL: expected retained review rule with stale_code_warning=true in review_context memories:\n"
        f"{json.dumps(memories, indent=2)[:800]}"
    )

print("")
print("================================================================================")
print("## Automated PR Review Report (treedb-repo-mcp --profile=review)")
print("")
print(f"- **Branch:** `{pr_branch}` (`{pr_sha[:12]}` vs base `{base_sha[:12]}`)")
print(f"- **Profile Tools:** {len(review_tools)} read-only review tools (`POST /mcp?profile=review`)")
print(f"- **Single-Call Latency:** `review_context` {rc_ms:.2f}ms")
print("")
print("### 1. Changed Symbols (`review_context`)")
for s in changed_syms:
    sig = " (signature_changed)" if s.get("signature_changed") else ""
    added = ", ".join(s.get("added_callees") or [])
    extra = f" | added_callees: `{added}`" if added else ""
    print(f"- `{s.get('name')}` at `{s.get('path')}:{s.get('start_line', 0)}` [{s.get('change_kind', 'modified')}]{sig}{extra}")
print("")
print("### 2. Untouched Downstream Callers (1-2 hops)")
print(f"- **Untouched Caller Files ({len(untouched_files)}):** " + ", ".join(f"`{f}`" for f in untouched_files))
for c in untouched_callers[:6]:
    cname = c.get("caller_name") or c.get("caller_qualified_name") or "unknown"
    print(f"  - hop {c.get('hop', 1)}: `{cname}` at `{c.get('path')}:{c.get('line', 0)}`")
print("")
print("### 3. Architectural Invariants & Drift Alerts")
for m in memories:
    stale_tag = " **[STALE CODE]**" if m.get("stale_code_warning") else ""
    print(f"- **{m.get('title', 'Rule')}**{stale_tag}: {m.get('body', '').strip()}")
print("")
print("### Verdict")
print("- **CHANGES REQUESTED:** PR modifies `pricing/pricing.go` (drifting from a linked architectural invariant) and impacts untouched downstream callers (`invoice/invoice.go`, `api/handler.go`).")
print("================================================================================")
print(f"VERIFIED: review_context OK ({rc_ms:.2f}ms), untouched_callers={len(untouched_files)} files ({', '.join(untouched_files)}), review_rule=HIT, stale_code_warning=TRUE")
PY
