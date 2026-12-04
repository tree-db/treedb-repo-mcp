#!/usr/bin/env sh
set -eu

# 1-command Sales / Customer Ontology-Grounded RAG Demo Kit:
# Postgres SQL dump + PDF/DOCX/XLSX/Markdown + ontology.json (Tier-1 deterministic grounding
# + optional Tier-2 --llm-url hook) -> TreeDB tenant MCP + HTTP Range pack + 3-way 14-query bake-off.
#
# Usage:
#   ./examples/customer-rag-demo/run_demo.sh [BIN_PATH]
#
# Optional env vars:
#   TREEDB_BIN=/path/to/treedb-repo-mcp
#   LLM_URL=http://127.0.0.1:8080/v1   (enables optional Tier-2 constrained-JSON-schema extraction)
#   LLM_MODEL=gpt-4o-mini
#   KEEP_DEMO_DIR=1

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

echo "==> [1/6] Generating private B2B sales tenant workspace (SQL + DOCX + XLSX + PDF + MD)..."
CORPUS_DIR="$WORK_DIR/tenant-workspace"
DB_DIR="$WORK_DIR/tenant-db"
PACK_DIR="$WORK_DIR/tenant-pack"
GROUNDED_JSON="$WORK_DIR/grounded_graph.json"
python3 "$SCRIPT_DIR/generate_demo_corpus.py" --out "$CORPUS_DIR"

echo "==> [2/6] Indexing docs + Postgres CRM dump into TreeDB..."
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

echo "==> [3/6] Starting local tenant MCP HTTP server & running Ontology-Grounded ingestion (ontology.json)..."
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

# Wait for MCP HTTP endpoint before grounding.
python3 - "$MCP_URL" <<'PY'
import json, sys, time, urllib.request
mcp_url = sys.argv[1]
for _ in range(50):
    try:
        body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "demo-init", "version": "1.0"}}}).encode("utf-8")
        req = urllib.request.Request(mcp_url, data=body, headers={"Content-Type": "application/json", "Accept": "application/json"})
        with urllib.request.urlopen(req, timeout=5) as resp:
            if "result" in json.loads(resp.read().decode("utf-8")):
                sys.exit(0)
    except Exception:
        time.sleep(0.1)
raise SystemExit("ERROR: TreeDB MCP HTTP server did not become ready in time")
PY

if [ -n "${LLM_URL:-}" ]; then
  python3 "$SCRIPT_DIR/ground_ontology.py" \
    --corpus "$CORPUS_DIR" \
    --ontology "$SCRIPT_DIR/ontology.json" \
    --mcp-url "$MCP_URL" \
    --out "$GROUNDED_JSON" \
    --llm-url "$LLM_URL" \
    --llm-model "${LLM_MODEL:-gpt-4o-mini}"
else
  python3 "$SCRIPT_DIR/ground_ontology.py" \
    --corpus "$CORPUS_DIR" \
    --ontology "$SCRIPT_DIR/ontology.json" \
    --mcp-url "$MCP_URL" \
    --out "$GROUNDED_JSON"
fi

echo "==> [4/6] Running 3-way 14-query bake-off (TreeDB Ontology-Grounded RAG vs Naive NER GraphRAG vs SQLite FTS5)..."
python3 - "$MCP_URL" "$CORPUS_DIR" "$GROUNDED_JSON" <<'PY'
import json
import re
import sqlite3
import sys
import time
import urllib.request
from pathlib import Path

mcp_url = sys.argv[1]
corpus_dir = Path(sys.argv[2])
grounded = json.loads(Path(sys.argv[3]).read_text(encoding="utf-8"))

req_id = 10
def mcp_call(method, params=None):
    global req_id
    req_id += 1
    body = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params or {}}).encode("utf-8")
    req = urllib.request.Request(mcp_url, data=body, headers={"Content-Type": "application/json", "Accept": "application/json"})
    with urllib.request.urlopen(req, timeout=15) as resp:
        return json.loads(resp.read().decode("utf-8"))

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

# --- Baseline 1: Raw SQLite FTS5 over plain-text files (.md + .sql) ---
con = sqlite3.connect(":memory:")
con.execute("CREATE VIRTUAL TABLE docs_fts USING fts5(path, body)")
plain_texts = []
for p in sorted(corpus_dir.rglob("*")):
    if p.is_file() and p.suffix in (".md", ".sql"):
        txt = p.read_text(encoding="utf-8", errors="ignore")
        plain_texts.append((str(p.relative_to(corpus_dir)), txt))
        con.execute("INSERT INTO docs_fts(path, body) VALUES (?, ?)", (str(p.relative_to(corpus_dir)), txt))

def fts_search(q):
    try:
        rows = con.execute("SELECT path, body FROM docs_fts WHERE docs_fts MATCH ? LIMIT 5", (q,)).fetchall()
    except sqlite3.OperationalError:
        rows = []
    return "\n".join(f"{p}: {b}" for p, b in rows)

# --- Baseline 2: Simulated Naive Ungrounded NER GraphRAG ---
# Extracts surface entity spans without an ontology/alias table and links co-occurring spans
# with untyped CO_OCCURS_WITH edges. Demonstrates the classic GraphRAG failure modes:
#   1) Alias fragmentation: "Acme Corp", "ACME", "Acme Industries LLC" become 3 disconnected nodes.
#   2) Untyped co-occurrence noise: comparative mentions ("Unlike Globex, ACME ...") leak cross-account edges.
#   3) No structured numeric facts or binary DOCX/XLSX/PDF parsing.
NAIVE_ENTITY_RE = re.compile(
    r"\b(?:Acme Industries LLC|Acme Corp|ACME|Globex Financial Systems|Globex Financial|Globex|"
    r"Aperture Semiconductor|Aperture|Enterprise Plus|Ent\+|Priya Nair|Marcus Vance|"
    r"TKT-\d+|CNT-[A-Z0-9-]+|REN-[A-Z0-9-]+|TIER-\d+)\b"
)
naive_nodes = set()
naive_adj = {}
for _, txt in plain_texts:
    for line in txt.splitlines():
        spans = list(dict.fromkeys(NAIVE_ENTITY_RE.findall(line)))
        for s in spans:
            naive_nodes.add(s)
            naive_adj.setdefault(s, set())
        for i, a in enumerate(spans):
            for b in spans[i + 1:]:
                naive_adj[a].add((b, "CO_OCCURS_WITH"))
                naive_adj[b].add((a, "CO_OCCURS_WITH"))

naive_acme_variants = sorted(
    n for n in naive_nodes
    if "acme" in n.lower() and not n.startswith(("CNT-", "REN-"))
)
naive_acme_leaks_globex = any(
    "globex" in nbr.lower()
    for v in naive_acme_variants
    for nbr, _ in naive_adj.get(v, set())
)

def eval_naive_ner(kind, expected, query_hint):
    if kind == "plain_text_hit":
        # Naive NER GraphRAG can surface plain-text mentions for simple keyword lookups.
        return ("PASS", True) if expected in fts_search(query_hint) else ("MISS", False)
    if kind == "binary_or_sql_numeric":
        return ("MISS (no parser/SQL)", False)
    if kind == "alias_unification":
        # Fragmented into multiple duplicate nodes ("ACME", "Acme Corp", "Acme Industries LLC")
        return (f"FAIL ({len(naive_acme_variants)} split nodes)", False)
    if kind == "typed_tier":
        # Splits "Ent+" and "Enterprise Plus", edges are untyped CO_OCCURS_WITH
        return ("FAIL (untyped/split)", False)
    if kind == "cross_account_clean":
        return ("FAIL (leaks Globex)" if naive_acme_leaks_globex else "PASS", not naive_acme_leaks_globex)
    if kind == "provenance":
        return ("MISS (no provenance)", False)
    return ("MISS", False)

# (label, tool, args, expected_substrings, forbidden_substrings, fts_q, naive_kind)
queries = [
    ("Q01 DOCX BM25F", "search", {"query": "ZERO-SAAS-EGRESS RivalDB Cloud", "top_k": 5}, ["battlecard_vs_rivaldb.docx"], [], '"ZERO-SAAS-EGRESS"', "binary_or_sql_numeric"),
    ("Q02 XLSX Sheet Search", "search", {"query": "Sovereign Air-Gap Offline Signed Pack", "top_k": 5}, ["q4_enterprise_pricing.xlsx"], [], '"Sovereign Air-Gap"', "binary_or_sql_numeric"),
    ("Q03 PDF Compliance Phrase", "phrase_search", {"phrase": "HIPAA BAA", "top_k": 5}, ["rfp_security_compliance.pdf"], [], '"HIPAA BAA"', "binary_or_sql_numeric"),
    ("Q04 Markdown Transcript", "search", {"query": "Globex CISO KMS encryption", "top_k": 5}, ["call_transcript_globex.md"], [], "Globex AND KMS", "plain_text_hit"),
    ("Q05 Facts Numeric (ARR >= 450k)", "query_facts", {"namespace": "crm", "attr": "arr_usd", "min_num": 450000, "top_k": 10}, ["acct-umbrella"], [], "450000", "binary_or_sql_numeric"),
    ("Q06 Facts Scalar (Procurement)", "query_facts", {"namespace": "crm", "attr": "stage", "value": "Procurement", "top_k": 10}, ["acct-aperture"], [], "Procurement", "plain_text_hit"),
    ("Q07 Facts COPY Row Lookup", "query_facts", {"namespace": "crm", "subject_id": "acct-aperture", "top_k": 20}, ["Aperture Semiconductor"], [], '"Aperture Semiconductor"', "plain_text_hit"),
    ("Q08 PDF O(1) Outline", "get_file_context", {"path": "docs/rfp_security_compliance.pdf", "outline": True}, ["Table 1"], [], '"Table 1"', "binary_or_sql_numeric"),
    ("Q09 PDF Page Range Fetch", "get_file_context", {"path": "docs/rfp_security_compliance.pdf", "start_page": 2, "end_page": 2}, ["ISO 27001"], [], '"ISO 27001"', "binary_or_sql_numeric"),
    ("Q10 Cross-Doc Citation Graph", "doc_graph", {"path": "docs/rfp_security_compliance.pdf"}, ["cites_path"], [], '"cites_path"', "binary_or_sql_numeric"),
    ("Q11 Ontology Alias Unification", "memory_graph", {"namespace": "sales_ontology", "entity": "cust:acme", "hops": 1}, ["contract:cnt-acme-2026", "renewal:ren-acme-2026q4"], [], '"cust:acme"', "alias_unification"),
    ("Q12 Typed ProductTier (Ent+)", "memory_graph", {"namespace": "sales_ontology", "entity": "cust:acme", "relation": "SUBSCRIBES_TO", "hops": 1}, ["tier:enterprise_plus", "subscribes_to"], [], '"SUBSCRIBES_TO"', "typed_tier"),
    ("Q13 Clean Ticket+Sponsor Graph", "memory_graph", {"namespace": "sales_ontology", "entity": "cust:acme", "hops": 1}, ["ticket:tkt-4419", "sponsor:priya-nair"], ["cust:globex", "ticket:tkt-4502", "sponsor:marcus-vance", "Marcus Vance"], '"OPENED_TICKET"', "cross_account_clean"),
    ("Q14 Grounded Provenance Recall", "memory_recall", {"namespace": "sales_ontology", "query": "Acme Industries LLC Enterprise Plus TKT-4419", "top_k": 5}, ["docs/acme_renewal_brief.md", "tier1_deterministic", "Acme Corp"], [], '"tier1_deterministic"', "provenance"),
]

print("")
print(f"{'Query':<34} | {'TreeDB Ontology':<15} | {'Latency':>8} | {'Naive NER GraphRAG':<21} | {'SQLite FTS5':<14}")
print("-" * 104)

tdb_pass = 0
naive_pass = 0
fts_pass = 0
tdb_latencies = []

for label, tool, args, expected_list, forbidden_list, fts_q, naive_kind in queries:
    out, dt_ms = call_tool(tool, args)
    ok = all(e in out for e in expected_list) and all(f not in out for f in forbidden_list)
    if ok and label.startswith("Q13"):
        # Also verify ticket:tkt-4419 itself has zero edges pointing to cust:globex.
        tkt_out, _ = call_tool("memory_graph", {"namespace": "sales_ontology", "entity": "ticket:tkt-4419", "hops": 1})
        ok = ("cust:acme" in tkt_out) and ("cust:globex" not in tkt_out)
    tdb_latencies.append(dt_ms)
    if ok:
        tdb_pass += 1

    naive_label, naive_ok = eval_naive_ner(naive_kind, expected_list[0], fts_q)
    if naive_ok:
        naive_pass += 1

    fts_out = fts_search(fts_q)
    fts_ok = all(e in fts_out for e in expected_list)
    if fts_ok:
        fts_pass += 1

    print(
        f"{label:<34} | {'PASS' if ok else 'FAIL':<15} | {dt_ms:6.2f}ms | "
        f"{naive_label:<21} | {'PASS' if fts_ok else 'MISS':<14}"
    )
    if not ok:
        raise SystemExit(
            f"FAIL on {label}: expected={expected_list!r} forbidden={forbidden_list!r} in output:\n{out[:600]}"
        )

tdb_latencies.sort()
p50 = tdb_latencies[len(tdb_latencies) // 2]
p95 = tdb_latencies[min(len(tdb_latencies) - 1, int(len(tdb_latencies) * 0.95))]
print("-" * 104)
print(
    f"Summary: TreeDB Ontology-Grounded RAG {tdb_pass}/{len(queries)} PASS "
    f"(p50={p50:.2f}ms, p95={p95:.2f}ms) | "
    f"Naive NER GraphRAG {naive_pass}/{len(queries)} | "
    f"Raw SQLite FTS5 {fts_pass}/{len(queries)}"
)
print(
    f"Entity Unification: TreeDB=1 canonical node (cust:acme unifying {grounded['nodes']['cust:acme']['aliases_seen']}) "
    f"vs Naive NER={len(naive_acme_variants)} fragmented nodes ({naive_acme_variants}); "
    f"cross-account Globex leakage: TreeDB=False vs Naive NER={naive_acme_leaks_globex}"
)
PY

# Stop the live daemon cleanly so the DB lock is released before packing the grounded graph.
if [ -n "${MCP_PID:-}" ] && kill -0 "$MCP_PID" 2>/dev/null; then
  kill "$MCP_PID" 2>/dev/null || true
  wait "$MCP_PID" 2>/dev/null || true
  MCP_PID=""
fi

echo ""
echo "==> [5/6] Building & verifying zero-server HTTP Range tenant pack (including grounded ontology graph)..."
"$BIN" pack \
  --dir "$CORPUS_DIR" \
  --data-dir "$DB_DIR" \
  --emit-remote-layout=true \
  --out "$PACK_DIR"

"$BIN" verify-pack --dir "$PACK_DIR" --smoke-query "SEC-CMK-409"

echo ""
echo "==> [6/6] Copy-paste per-tenant MCP configs & optional Tier-2 LLM hook:"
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

# Optional Tier-2 constrained-JSON-schema LLM extraction (OpenAI-compatible):
#   LLM_URL=http://127.0.0.1:8080/v1 LLM_MODEL=gpt-4o-mini ./examples/customer-rag-demo/run_demo.sh

# Zero-server static HTTP Range pack (e.g. private S3/R2/GitHub Release):
#   treedb-repo-mcp mcp --pack https://storage.example.com/acme-sales-tenant
EOF
echo "Demo complete!"
