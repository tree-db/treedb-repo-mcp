#!/usr/bin/env sh
set -eu

# 1-command Sales / Customer RAG Demo Kit:
# Postgres SQL dump + PDF/DOCX/XLSX/Markdown -> TreeDB tenant MCP + HTTP Range pack + 10-query bake-off.
#
# Usage:
#   ./examples/customer-rag-demo/run_demo.sh [BIN_PATH]
#
# If BIN_PATH is omitted, uses $TREEDB_BIN, `treedb-repo-mcp` on PATH, or builds from repo root.

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(CDPATH= cd -- "$SCRIPT_DIR/../.." && pwd)
WORK_DIR=$(mktemp -d "${TMPDIR:-/tmp}/treedb-customer-rag-demo.XXXXXX")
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

BIN="${1:-${TREEDB_BIN:-}}"
if [ -z "$BIN" ]; then
  if command -v treedb-repo-mcp >/dev/null 2>&1; then
    BIN=$(command -v treedb-repo-mcp)
  else
    echo "==> Building treedb-repo-mcp (CGO_ENABLED=0) into $WORK_DIR/treedb-repo-mcp ..."
    BIN="$WORK_DIR/treedb-repo-mcp"
    (cd "$REPO_ROOT" && CGO_ENABLED=0 GOWORK=off go build -o "$BIN" ./cmd/treedb-repo-mcp)
  fi
fi

echo "==> [1/5] Generating private B2B sales tenant workspace (SQL + DOCX + XLSX + PDF + MD)..."
CORPUS_DIR="$WORK_DIR/tenant-workspace"
DB_DIR="$WORK_DIR/tenant-db"
PACK_DIR="$WORK_DIR/tenant-pack"
python3 "$SCRIPT_DIR/generate_demo_corpus.py" --out "$CORPUS_DIR"

echo "==> [2/5] Indexing docs + Postgres CRM dump into TreeDB..."
"$BIN" sync \
  --dir "$CORPUS_DIR" \
  --data-dir "$DB_DIR" \
  --embed-preset lexical \
  --pdf-ocr=off \
  --no-github \
  --facts "$CORPUS_DIR/crm_accounts.sql" \
  --facts-namespace crm \
  --facts-key account_id \
  --facts-table accounts

echo "==> [3/5] Building & verifying zero-server HTTP Range tenant pack (--emit-remote-layout=true)..."
"$BIN" pack \
  --dir "$CORPUS_DIR" \
  --data-dir "$DB_DIR" \
  --emit-remote-layout=true \
  --out "$PACK_DIR"

"$BIN" verify-pack --dir "$PACK_DIR" --smoke-query "SEC-CMK-409"

echo "==> [4/5] Starting local tenant MCP HTTP server & running 10-query retrieval bake-off vs SQLite FTS5..."
PORT=$(python3 - <<'PY'
import socket
s = socket.socket()
s.bind(("127.0.0.1", 0))
print(s.getsockname()[1])
s.close()
PY
)
MCP_URL="http://127.0.0.1:${PORT}/mcp"
"$BIN" daemon --dir "$CORPUS_DIR" --data-dir "$DB_DIR" --no-github --no-watch --embed-preset lexical --pdf-ocr=off --http "127.0.0.1:${PORT}" >"$WORK_DIR/mcp.log" 2>&1 &
MCP_PID=$!

python3 - "$MCP_URL" "$CORPUS_DIR" <<'PY'
import json
import sqlite3
import sys
import time
import urllib.request
from pathlib import Path

mcp_url = sys.argv[1]
corpus_dir = Path(sys.argv[2])

# Wait for MCP HTTP endpoint to accept connections.
req_id = 0
def mcp_call(method, params=None):
    global req_id
    req_id += 1
    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params or {}}).encode("utf-8")
    req = urllib.request.Request(mcp_url, data=body, headers={"Content-Type": "application/json", "Accept": "application/json"})
    with urllib.request.urlopen(req, timeout=15) as resp:
        return json.loads(resp.read().decode("utf-8"))

ready = False
for _ in range(50):
    try:
        r = mcp_call("initialize", {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "demo", "version": "1.0"}})
        if "result" in r:
            ready = True
            break
    except Exception:
        time.sleep(0.1)
if not ready:
    raise SystemExit("ERROR: TreeDB MCP HTTP server did not become ready in time")

def call_tool(name, arguments):
    t0 = time.perf_counter()
    resp = mcp_call("tools/call", {"name": name, "arguments": arguments})
    dt_ms = (time.perf_counter() - t0) * 1000.0
    if "error" in resp:
        raise RuntimeError(f"tool {name} returned JSON-RPC error: {resp['error']}")
    res = resp.get("result", {})
    if res.get("isError"):
        raise RuntimeError(f"tool {name} returned tool error: {res}")
    text = "\n".join(c.get("text", "") for c in res.get("content", []) if c.get("type") == "text")
    return text, dt_ms

# Build naive local SQLite FTS5 keyword baseline over plain-text files only (.md + .sql).
# Note: out-of-the-box SQLite FTS5 cannot parse binary DOCX/XLSX/PDF, outlines, doc_graph, or typed numeric ranges.
con = sqlite3.connect(":memory:")
con.execute("CREATE VIRTUAL TABLE docs_fts USING fts5(path, body)")
for p in sorted(corpus_dir.rglob("*")):
    if p.is_file() and p.suffix in (".md", ".sql"):
        con.execute("INSERT INTO docs_fts(path, body) VALUES (?, ?)", (str(p.relative_to(corpus_dir)), p.read_text(encoding="utf-8", errors="ignore")))

def fts_search(q):
    t0 = time.perf_counter()
    try:
        rows = con.execute("SELECT path, body FROM docs_fts WHERE docs_fts MATCH ? LIMIT 5", (q,)).fetchall()
    except sqlite3.OperationalError:
        rows = []
    dt_ms = (time.perf_counter() - t0) * 1000.0
    return "\n".join(f"{p}: {b}" for p, b in rows), dt_ms

queries = [
    ("Q01 DOCX BM25F", "search", {"query": "ZERO-SAAS-EGRESS RivalDB Cloud", "top_k": 5}, "battlecard_vs_rivaldb.docx", '"ZERO-SAAS-EGRESS"'),
    ("Q02 XLSX Sheet Search", "search", {"query": "Sovereign Air-Gap Offline Signed Pack", "top_k": 5}, "q4_enterprise_pricing.xlsx", '"Sovereign Air-Gap"'),
    ("Q03 PDF Compliance Phrase", "phrase_search", {"phrase": "HIPAA BAA", "top_k": 5}, "rfp_security_compliance.pdf", '"HIPAA BAA"'),
    ("Q04 Markdown Transcript", "search", {"query": "Globex CISO KMS encryption", "top_k": 5}, "call_transcript_globex.md", "Globex AND KMS"),
    ("Q05 Facts Numeric Filter (ARR >= 450k)", "query_facts", {"namespace": "crm", "attr": "arr_usd", "min_num": 450000, "top_k": 10}, "acct-umbrella", "450000"),
    ("Q06 Facts Scalar Filter (Stage=Procurement)", "query_facts", {"namespace": "crm", "attr": "stage", "value": "Procurement", "top_k": 10}, "acct-aperture", "Procurement"),
    ("Q07 Facts COPY Row Lookup", "query_facts", {"namespace": "crm", "subject_id": "acct-aperture", "top_k": 20}, "Aperture Semiconductor", '"Aperture Semiconductor"'),
    ("Q08 PDF O(1) Outline", "get_file_context", {"path": "docs/rfp_security_compliance.pdf", "outline": True}, "Table 1", '"Table 1"'),
    ("Q09 PDF Page Range Fetch", "get_file_context", {"path": "docs/rfp_security_compliance.pdf", "start_page": 2, "end_page": 2}, "ISO 27001", '"ISO 27001"'),
    ("Q10 Cross-Doc Citation Graph", "doc_graph", {"path": "docs/rfp_security_compliance.pdf"}, "cites_path", '"cites_path"'),
]

print("")
print(f"{'Query':<42} | {'TreeDB':<6} | {'Latency':>8} | {'SQLite FTS5 (raw text)':<22}")
print("-" * 88)
tdb_pass = 0
fts_pass = 0
tdb_latencies = []

for label, tool, args, expected, fts_q in queries:
    out, dt_ms = call_tool(tool, args)
    ok = expected in out
    tdb_latencies.append(dt_ms)
    if ok:
        tdb_pass += 1
    fts_out, _ = fts_search(fts_q)
    fts_ok = expected in fts_out
    if fts_ok:
        fts_pass += 1
    print(f"{label:<42} | {'PASS' if ok else 'FAIL':<6} | {dt_ms:6.2f}ms | {'PASS' if fts_ok else 'MISS (needs ETL/parser)':<22}")
    if not ok:
        raise SystemExit(f"FAIL on {label}: expected {expected!r} in output:\n{out[:400]}")

tdb_latencies.sort()
p50 = tdb_latencies[len(tdb_latencies) // 2]
p95 = tdb_latencies[min(len(tdb_latencies) - 1, int(len(tdb_latencies) * 0.95))]
print("-" * 88)
print(f"Summary: TreeDB {tdb_pass}/{len(queries)} PASS (p50={p50:.2f}ms, p95={p95:.2f}ms) vs SQLite FTS5 baseline {fts_pass}/{len(queries)}")
PY

echo ""
echo "==> [5/5] Copy-paste per-tenant MCP configs (Claude Code / Codex / Cursor):"
cat <<'EOF'
# Claude Code / Cursor (.mcp.json) — local tenant DB:
{
  "mcpServers": {
    "acme-sales-tenant": {
      "command": "treedb-repo-mcp",
      "args": ["mcp", "--dir", "/path/to/tenant-workspace", "--data-dir", "/path/to/tenant-db", "--no-github"]
    }
  }
}

# Zero-server static HTTP Range pack (e.g. private S3/R2/GitHub Release):
#   treedb-repo-mcp mcp --pack https://storage.example.com/acme-sales-tenant
EOF
echo "Demo complete!"
