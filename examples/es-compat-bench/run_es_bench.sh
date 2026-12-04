#!/usr/bin/env bash
set -euo pipefail

# 1-command ES-to-TreeDB migration benchmark script.
# Measures RAM RSS, on-disk storage, /_bulk ingest throughput, and /_search
# p50/p95 latency against TreeDB (--enable-es-compat), and optionally compares
# side-by-side against a live Elasticsearch/OpenSearch endpoint (--es-url).

DOCS="${DOCS:-2000}"
QUERIES="${QUERIES:-50}"
PORT="${PORT:-19200}"
ES_URL="${ES_URL:-}"
BIN="${BIN:-}"
KEEP_DIR="${KEEP_DIR:-0}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --docs) DOCS="$2"; shift 2 ;;
    --queries) QUERIES="$2"; shift 2 ;;
    --port) PORT="$2"; shift 2 ;;
    --es-url) ES_URL="$2"; shift 2 ;;
    --bin) BIN="$2"; shift 2 ;;
    --keep-dir) KEEP_DIR=1; shift ;;
    -h|--help)
      cat <<'EOF'
Usage: run_es_bench.sh [options]
  --docs N        Number of synthetic JSON documents to bulk-index (default: 2000)
  --queries N     Number of /_search queries per pattern (default: 50)
  --port PORT     Local port for TreeDB --enable-es-compat server (default: 19200)
  --es-url URL    Optional Elasticsearch/OpenSearch URL for side-by-side comparison
  --bin PATH      Path to prebuilt treedb-repo-mcp binary (builds from source if omitted)
  --keep-dir      Preserve temporary benchmark directory on exit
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
WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/treedb_es_bench_XXXXXX")"
SERVER_PID=""

cleanup() {
  if [[ -n "${SERVER_PID}" ]] && kill -0 "${SERVER_PID}" 2>/dev/null; then
    kill "${SERVER_PID}" 2>/dev/null || true
    wait "${SERVER_PID}" 2>/dev/null || true
  fi
  if [[ "${KEEP_DIR}" != "1" ]]; then
    rm -rf "${WORK_DIR}"
  else
    echo "Preserved benchmark workspace: ${WORK_DIR}"
  fi
}
trap cleanup EXIT

if [[ -z "${BIN}" ]]; then
  BIN="${WORK_DIR}/treedb-repo-mcp"
  echo "[1/4] Building treedb-repo-mcp (CGO_ENABLED=0)..."
  (cd "${REPO_ROOT}" && GOWORK=off CGO_ENABLED=0 go build -o "${BIN}" ./cmd/treedb-repo-mcp)
fi

DATA_DIR="${WORK_DIR}/data"
CORPUS_DIR="${WORK_DIR}/corpus"
mkdir -p "${DATA_DIR}" "${CORPUS_DIR}"

echo "[2/4] Starting TreeDB MCP server with --enable-es-compat --enable-es-write on 127.0.0.1:${PORT}..."
"${BIN}" daemon \
  --dir "${CORPUS_DIR}" \
  --data-dir "${DATA_DIR}" \
  --http "127.0.0.1:${PORT}" \
  --enable-es-compat \
  --enable-es-write \
  --embed-preset lexical \
  --no-github \
  --no-watch \
  >"${WORK_DIR}/server.log" 2>&1 &
SERVER_PID=$!

TREEDB_URL="http://127.0.0.1:${PORT}"
for _ in $(seq 1 60); do
  if curl -fsS "${TREEDB_URL}/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.25
done
if ! curl -fsS "${TREEDB_URL}/health" >/dev/null 2>&1; then
  echo "TreeDB server failed to start; log:" >&2
  cat "${WORK_DIR}/server.log" >&2
  exit 1
fi

echo "[3/4] Running /_bulk ingest (${DOCS} docs) and /_search latency (${QUERIES} queries x 3 patterns)..."
python3 - "${TREEDB_URL}" "${ES_URL}" "${DOCS}" "${QUERIES}" "${SERVER_PID}" "${DATA_DIR}" <<'PY'
import json
import os
import statistics
import subprocess
import sys
import time
import urllib.request

treedb_url, es_url, docs_n, queries_n, pid_str, data_dir = (
    sys.argv[1],
    sys.argv[2],
    int(sys.argv[3]),
    int(sys.argv[4]),
    sys.argv[5],
    sys.argv[6],
)

CATEGORIES = ["payments", "storage", "auth", "search", "telemetry"]
REGIONS = ["us-east", "us-west", "eu-central", "ap-south"]

def make_bulk_payload(index_name: str, count: int) -> bytes:
    lines = []
    base_id = 9007199254740992  # 2^53 boundary
    for i in range(count):
        cat = CATEGORIES[i % len(CATEGORIES)]
        reg = REGIONS[i % len(REGIONS)]
        doc = {
            "snowflake_id": base_id + i,
            "category": cat,
            "region": reg,
            "latency_ms": [12 + (i % 40), 50 + (i % 100)],
            "title": f"Incident {i} in {cat} service ({reg})",
            "body": (
                f"Service {cat} in {reg} recorded durable checkpoint verification "
                f"batch {i} with snapshot isolation and range scan telemetry."
            ),
        }
        lines.append(json.dumps({"index": {"_index": index_name, "_id": f"doc_{i:06d}"}}))
        lines.append(json.dumps(doc))
    return ("\n".join(lines) + "\n").encode("utf-8")

def post_json(url: str, body: bytes, content_type: str = "application/json") -> dict:
    req = urllib.request.Request(
        url, data=body, headers={"Content-Type": content_type}, method="POST"
    )
    with urllib.request.urlopen(req, timeout=30) as resp:
        return json.loads(resp.read().decode("utf-8"))

def rss_mib(pid: int) -> float:
    try:
        out = subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)], text=True).strip()
        return int(out) / 1024.0
    except Exception:
        return 0.0

def dir_mib(path: str) -> float:
    total = 0
    for root, _, files in os.walk(path):
        for f in files:
            p = os.path.join(root, f)
            if os.path.isfile(p):
                total += os.path.getsize(p)
    return total / (1024.0 * 1024.0)

def bench_target(label: str, base_url: str, pid: int | None, storage_dir: str | None):
    index_name = f"es_bench_incidents_{int(time.time())}_{os.getpid()}"
    payload = make_bulk_payload(index_name, docs_n)
    t0 = time.perf_counter()
    bulk_resp = post_json(f"{base_url}/_bulk", payload, "application/x-ndjson")
    ingest_sec = time.perf_counter() - t0
    if bulk_resp.get("errors"):
        raise RuntimeError(f"{label} bulk errors: {bulk_resp}")

    try:
        # Refresh if external ES/OpenSearch
        if pid is None:
            try:
                urllib.request.urlopen(
                    urllib.request.Request(f"{base_url}/{index_name}/_refresh", method="POST"),
                    timeout=10,
                ).read()
            except Exception:
                pass

        patterns = {
            "match_filter": {
                "size": 10,
                "query": {
                    "bool": {
                        "must": [{"match": {"body": "checkpoint snapshot"}}],
                        "filter": [{"term": {"category": "storage"}}],
                    }
                },
            },
            "bigint_range": {
                "size": 10,
                "query": {
                    "range": {
                        "snowflake_id": {
                            "gte": 9007199254740992 + (docs_n // 2),
                            "lte": 9007199254740992 + (docs_n // 2) + 25,
                        }
                    }
                },
            },
            "array_range": {
                "size": 10,
                "query": {
                    "range": {
                        "latency_ms": {"gte": 40, "lte": 60}
                    }
                },
            },
        }

        latencies = {}
        hits_seen = {}
        for name, q in patterns.items():
            q_bytes = json.dumps(q).encode("utf-8")
            samples_ms = []
            last_hits = 0
            for _ in range(queries_n):
                qs = time.perf_counter()
                r = post_json(f"{base_url}/{index_name}/_search", q_bytes)
                samples_ms.append((time.perf_counter() - qs) * 1000.0)
                last_hits = len(r.get("hits", {}).get("hits", []))
            samples_ms.sort()
            p50 = statistics.median(samples_ms)
            p95 = samples_ms[min(len(samples_ms) - 1, int(len(samples_ms) * 0.95))]
            latencies[name] = (p50, p95)
            hits_seen[name] = last_hits

        return {
            "label": label,
            "ingest_docs_per_sec": docs_n / max(ingest_sec, 1e-6),
            "ingest_sec": ingest_sec,
            "rss_mib": rss_mib(pid) if pid else None,
            "disk_mib": dir_mib(storage_dir) if storage_dir else None,
            "latencies": latencies,
            "hits": hits_seen,
        }
    finally:
        if pid is None:
            try:
                urllib.request.urlopen(
                    urllib.request.Request(f"{base_url}/{index_name}", method="DELETE"),
                    timeout=10,
                ).read()
            except Exception:
                pass

results = [bench_target("TreeDB (--enable-es-compat)", treedb_url, int(pid_str), data_dir)]
if es_url:
    results.append(bench_target("External ES/OpenSearch", es_url.rstrip("/"), None, None))

print("\n[4/4] Benchmark Summary")
print("=" * 78)
for res in results:
    print(f"Target: {res['label']}")
    print(f"  Bulk Ingest : {docs_n} docs in {res['ingest_sec']:.3f}s ({res['ingest_docs_per_sec']:,.0f} docs/s)")
    if res["rss_mib"] is not None:
        print(f"  Process RSS : {res['rss_mib']:.1f} MiB")
    if res["disk_mib"] is not None:
        print(f"  On-Disk Dir : {res['disk_mib']:.2f} MiB")
    for name, (p50, p95) in res["latencies"].items():
        print(f"  /_search [{name:12s}]: p50={p50:6.2f} ms | p95={p95:6.2f} ms | hits={res['hits'][name]}")
    print("-" * 78)
PY
