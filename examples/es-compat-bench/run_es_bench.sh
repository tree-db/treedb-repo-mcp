#!/usr/bin/env bash
set -euo pipefail

# 1-command ES-to-TreeDB migration benchmark script.
# Measures RAM RSS, on-disk storage, /_bulk ingest throughput, and /_search
# p50/p95 latency against TreeDB (--enable-es-compat), and optionally compares
# side-by-side against a live Elasticsearch/OpenSearch endpoint (--es-url) or
# an ephemeral local OpenSearch 2.19.0 Docker container (--with-opensearch).

DOCS="${DOCS:-2000}"
QUERIES="${QUERIES:-50}"
PORT="${PORT:-19200}"
OPENSEARCH_PORT="${OPENSEARCH_PORT:-19201}"
OPENSEARCH_IMAGE="${OPENSEARCH_IMAGE:-opensearchproject/opensearch:2.19.0}"
ES_HEAP="${ES_HEAP:-2g}"
ES_URL="${ES_URL:-}"
WITH_OPENSEARCH="${WITH_OPENSEARCH:-0}"
BIN="${BIN:-}"
KEEP_DIR="${KEEP_DIR:-0}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --docs) DOCS="$2"; shift 2 ;;
    --queries|--iters) QUERIES="$2"; shift 2 ;;
    --port) PORT="$2"; shift 2 ;;
    --opensearch-port) OPENSEARCH_PORT="$2"; shift 2 ;;
    --es-heap) ES_HEAP="$2"; shift 2 ;;
    --es-url) ES_URL="$2"; shift 2 ;;
    --with-opensearch) WITH_OPENSEARCH=1; shift ;;
    --bin) BIN="$2"; shift 2 ;;
    --keep-dir) KEEP_DIR=1; shift ;;
    -h|--help)
      cat <<'EOF'
Usage: run_es_bench.sh [options]
  --docs N            Number of synthetic JSON documents to bulk-index (default: 2000)
  --queries N         Number of /_search queries per pattern (default: 50)
  --iters N           Alias for --queries N
  --port PORT         Local port for TreeDB --enable-es-compat server (default: 19200)
  --es-url URL        Optional Elasticsearch/OpenSearch URL for side-by-side comparison
  --with-opensearch   Launch an ephemeral OpenSearch 2.19.0 Docker container for comparison
  --opensearch-port P Local port for ephemeral OpenSearch container (default: 19201)
  --es-heap SIZE      JVM heap size for ephemeral OpenSearch container (default: 2g)
  --bin PATH          Path to prebuilt treedb-repo-mcp binary (builds from source if omitted)
  --keep-dir          Preserve temporary benchmark directory on exit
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
OS_CONTAINER=""

cleanup() {
  if [[ -n "${SERVER_PID}" ]] && kill -0 "${SERVER_PID}" 2>/dev/null; then
    kill "${SERVER_PID}" 2>/dev/null || true
    wait "${SERVER_PID}" 2>/dev/null || true
  fi
  if [[ -n "${OS_CONTAINER}" ]]; then
    docker rm -f "${OS_CONTAINER}" >/dev/null 2>&1 || true
  fi
  if [[ "${KEEP_DIR}" != "1" ]]; then
    rm -rf "${WORK_DIR}"
  else
    echo "Preserved benchmark workspace: ${WORK_DIR}"
  fi
}
trap cleanup EXIT INT TERM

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

if [[ "${WITH_OPENSEARCH}" == "1" ]]; then
  OS_CONTAINER="treedb_es_bench_os_$$"
  echo "[2b/4] Starting ephemeral OpenSearch (${OPENSEARCH_IMAGE}) on 127.0.0.1:${OPENSEARCH_PORT}..."
  docker run -d --rm \
    --name "${OS_CONTAINER}" \
    -p "127.0.0.1:${OPENSEARCH_PORT}:9200" \
    -e "discovery.type=single-node" \
    -e "DISABLE_SECURITY_PLUGIN=true" \
    -e "OPENSEARCH_JAVA_OPTS=-Xms${ES_HEAP} -Xmx${ES_HEAP}" \
    "${OPENSEARCH_IMAGE}" >/dev/null
  ES_URL="http://127.0.0.1:${OPENSEARCH_PORT}"
  OS_READY=0
  for _ in $(seq 1 120); do
    if curl -fsS "${ES_URL}" >/dev/null 2>&1; then
      OS_READY=1
      break
    fi
    sleep 0.5
  done
  if [[ "${OS_READY}" != "1" ]]; then
    echo "OpenSearch container failed to become ready; logs:" >&2
    docker logs --tail 50 "${OS_CONTAINER}" >&2 || true
    exit 1
  fi
fi

RESULTS_JSON="${WORK_DIR}/bench_results.json"
echo "[3/4] Running PUT /<index> mappings, /_bulk ingest (${DOCS} docs), and /_search latency (${QUERIES} queries x 3 patterns)..."
python3 - "${TREEDB_URL}" "${ES_URL}" "${DOCS}" "${QUERIES}" "${SERVER_PID}" "${DATA_DIR}" "${OS_CONTAINER}" "${RESULTS_JSON}" <<'PY'
import json
import os
import statistics
import subprocess
import sys
import time
import urllib.request

treedb_url, es_url, docs_n, queries_n, pid_str, data_dir, os_container, results_json_path = (
    sys.argv[1],
    sys.argv[2],
    int(sys.argv[3]),
    int(sys.argv[4]),
    sys.argv[5],
    sys.argv[6],
    sys.argv[7],
    sys.argv[8],
)

CATEGORIES = ["payments", "storage", "auth", "search", "telemetry"]
REGIONS = ["us-east", "us-west", "eu-central", "ap-south"]

INDEX_MAPPING = {
    "mappings": {
        "properties": {
            "snowflake_id": {"type": "long"},
            "latency_ms": {"type": "integer"},
            "category": {"type": "keyword"},
            "region": {"type": "keyword"},
            "title": {"type": "text"},
            "body": {"type": "text"},
        }
    }
}

def make_bulk_payload(index_name: str, start: int, count: int, id_width: int = 6) -> bytes:
    lines = []
    base_id = 9007199254740992  # 2^53 boundary
    for i in range(start, start + count):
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
        lines.append(json.dumps({"index": {"_index": index_name, "_id": f"doc_{i:0{id_width}d}"}}))
        lines.append(json.dumps(doc))
    return ("\n".join(lines) + "\n").encode("utf-8")

def request_json(url: str, body: bytes | None = None, content_type: str = "application/json", method: str = "POST") -> dict:
    headers = {"Content-Type": content_type} if body is not None else {}
    req = urllib.request.Request(url, data=body, headers=headers, method=method)
    with urllib.request.urlopen(req, timeout=120) as resp:
        return json.loads(resp.read().decode("utf-8"))

def rss_mib(pid: int) -> float:
    try:
        out = subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)], text=True).strip()
        return int(out) / 1024.0
    except Exception:
        return 0.0

def container_mem_mib(container: str) -> float | None:
    if not container:
        return None
    try:
        out = subprocess.check_output(
            ["docker", "stats", "--no-stream", "--format", "{{.MemUsage}}", container],
            text=True,
        ).strip()
        used = out.split("/")[0].strip()
        if used.endswith("GiB"):
            return float(used[:-3]) * 1024.0
        if used.endswith("MiB"):
            return float(used[:-3])
        if used.endswith("KiB"):
            return float(used[:-3]) / 1024.0
    except Exception:
        return None
    return None

def dir_mib(path: str) -> float:
    total = 0
    for root, _, files in os.walk(path):
        for f in files:
            p = os.path.join(root, f)
            if os.path.isfile(p):
                total += os.path.getsize(p)
    return total / (1024.0 * 1024.0)

def wal_excl_mib(path: str) -> float:
    total = 0
    for root, _, files in os.walk(path):
        rel = os.path.relpath(root, path)
        dir_parts = [] if rel == "." else rel.replace("\\", "/").split("/")
        if any(part.lower() == "wal" for part in dir_parts):
            continue
        for f in files:
            low = f.lower()
            if "commitlog" in low or low.startswith("commit-"):
                continue
            p = os.path.join(root, f)
            if os.path.isfile(p):
                total += os.path.getsize(p)
    return total / (1024.0 * 1024.0)

def bench_target(label: str, base_url: str, pid: int | None, storage_dir: str | None, container: str = ""):
    index_name = f"es_bench_incidents_{int(time.time())}_{os.getpid()}"
    mapping_bytes = json.dumps(INDEX_MAPPING).encode("utf-8")
    create_resp = request_json(f"{base_url}/{index_name}", mapping_bytes, "application/json", method="PUT")
    if not create_resp.get("acknowledged", False):
        raise RuntimeError(f"{label} PUT /{index_name} failed: {create_resp}")

    bulk_chunk_size = 10000
    id_width = max(6, len(str(max(docs_n - 1, 0))))
    ingest_sec = 0.0
    for chunk_start in range(0, docs_n, bulk_chunk_size):
        chunk_count = min(bulk_chunk_size, docs_n - chunk_start)
        payload = make_bulk_payload(index_name, chunk_start, chunk_count, id_width)
        t0 = time.perf_counter()
        bulk_resp = request_json(f"{base_url}/_bulk", payload, "application/x-ndjson", method="POST")
        ingest_sec += time.perf_counter() - t0
        if bulk_resp.get("errors"):
            raise RuntimeError(f"{label} bulk errors (offset={chunk_start}): {bulk_resp}")

    try:
        # Refresh if external ES/OpenSearch
        disk_mib_val = dir_mib(storage_dir) if storage_dir else None
        wal_excl_mib_val = wal_excl_mib(storage_dir) if storage_dir else None
        if pid is None:
            try:
                urllib.request.urlopen(
                    urllib.request.Request(f"{base_url}/{index_name}/_refresh", method="POST"),
                    timeout=30,
                ).read()
            except Exception:
                pass
            try:
                stats = request_json(f"{base_url}/{index_name}/_stats/store", None, method="GET")
                sz = stats.get("indices", {}).get(index_name, {}).get("total", {}).get("store", {}).get("size_in_bytes")
                if isinstance(sz, (int, float)):
                    disk_mib_val = sz / (1024.0 * 1024.0)
                    wal_excl_mib_val = disk_mib_val
            except Exception:
                pass

        patterns = {
            "match_filter": {
                "size": 10,
                "track_total_hits": True,
                "query": {
                    "bool": {
                        "must": [{"match": {"body": "checkpoint snapshot"}}],
                        "filter": [{"term": {"category": "storage"}}],
                    }
                },
            },
            "bigint_range": {
                "size": 10,
                "track_total_hits": True,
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
                "track_total_hits": True,
                "query": {
                    "range": {
                        "latency_ms": {"gte": 40, "lte": 60}
                    }
                },
            },
        }

        latencies = {}
        hits_seen = {}
        totals_seen = {}
        for name, q in patterns.items():
            q_bytes = json.dumps(q).encode("utf-8")
            samples_ms = []
            last_hits = 0
            last_total = 0
            for _ in range(queries_n):
                qs = time.perf_counter()
                r = request_json(f"{base_url}/{index_name}/_search", q_bytes, "application/json", method="POST")
                samples_ms.append((time.perf_counter() - qs) * 1000.0)
                hits_obj = r.get("hits", {})
                last_hits = len(hits_obj.get("hits", []))
                total_obj = hits_obj.get("total", {})
                last_total = total_obj.get("value", last_hits) if isinstance(total_obj, dict) else int(total_obj or 0)
            samples_ms.sort()
            p50 = statistics.median(samples_ms)
            p95 = samples_ms[min(len(samples_ms) - 1, int(len(samples_ms) * 0.95))]
            latencies[name] = (p50, p95)
            hits_seen[name] = last_hits
            totals_seen[name] = last_total

        rss_val = rss_mib(pid) if pid else container_mem_mib(container)
        return {
            "label": label,
            "ingest_docs_per_sec": docs_n / max(ingest_sec, 1e-6),
            "ingest_sec": ingest_sec,
            "rss_mib": rss_val,
            "disk_mib": disk_mib_val,
            "disk_wal_excl_mib": wal_excl_mib_val,
            "latencies": latencies,
            "hits": hits_seen,
            "totals": totals_seen,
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
    os_label = "OpenSearch 2.19.0 (Docker)" if os_container else "External ES/OpenSearch"
    results.append(bench_target(os_label, es_url.rstrip("/"), None, None, os_container))

with open(results_json_path, "w", encoding="utf-8") as fh:
    json.dump({"docs": docs_n, "results": results}, fh)
PY

if [[ -n "${SERVER_PID}" ]] && kill -0 "${SERVER_PID}" 2>/dev/null; then
  kill -TERM "${SERVER_PID}" 2>/dev/null || true
  wait "${SERVER_PID}" 2>/dev/null || true
  SERVER_PID=""
fi

COMPACT_JSON="${WORK_DIR}/compact.json"
"${BIN}" db compact --db "${DATA_DIR}" --json > "${COMPACT_JSON}"

python3 - "${RESULTS_JSON}" "${COMPACT_JSON}" <<'PY'
import json
import sys

with open(sys.argv[1], "r", encoding="utf-8") as fh:
    data = json.load(fh)
with open(sys.argv[2], "r", encoding="utf-8") as fh:
    compact = json.load(fh)

docs_n = data["docs"]
results = data["results"]

if results:
    after = compact.get("after", {})
    results[0]["disk_compacted_mib"] = after.get("total_bytes", 0) / (1024.0 * 1024.0)
    results[0]["disk_compacted_wal_excl_mib"] = after.get("wal_excluded_bytes", 0) / (1024.0 * 1024.0)
    results[0]["compact_sec"] = compact.get("elapsed_ms", 0.0) / 1000.0

print("\n[4/4] Benchmark Summary")
print("=" * 86)
for res in results:
    print(f"Target: {res['label']}")
    print(f"  Bulk Ingest        : {docs_n} docs in {res['ingest_sec']:.3f}s ({res['ingest_docs_per_sec']:,.0f} docs/s)")
    if res.get("rss_mib") is not None:
        print(f"  Process RSS        : {res['rss_mib']:.1f} MiB")
    if res.get("disk_mib") is not None:
        print(f"  Disk (Uncompacted) : {res['disk_mib']:.2f} MiB")
    if res.get("disk_wal_excl_mib") is not None:
        print(f"  Disk (WAL-Excl)    : {res['disk_wal_excl_mib']:.2f} MiB")
    if res.get("disk_compacted_mib") is not None:
        print(f"  Disk (Compacted)   : {res['disk_compacted_mib']:.2f} MiB (compact time: {res['compact_sec']:.2f}s)")
    for name, (p50, p95) in res["latencies"].items():
        print(f"  /_search [{name:12s}]: p50={p50:6.2f} ms | p95={p95:6.2f} ms | hits={res['hits'][name]} (total={res['totals'][name]})")
    print("-" * 86)

if len(results) == 2:
    t_res, o_res = results[0], results[1]
    mismatches = []
    for name in ("match_filter", "bigint_range", "array_range"):
        th, oh = t_res["hits"][name], o_res["hits"][name]
        tt, ot = t_res["totals"][name], o_res["totals"][name]
        if th != oh:
            mismatches.append(f"{name}: returned hits TreeDB={th} vs OpenSearch={oh}")
        if name in ("bigint_range", "array_range") and tt != ot:
            mismatches.append(f"{name}: total.value TreeDB={tt} vs OpenSearch={ot}")
    if mismatches:
        print("HIT PARITY CHECK FAILED:")
        for m in mismatches:
            print(f"  - {m}")
        sys.exit(1)
    print("Hit Parity Check: PASS (all 3 patterns match returned hits; bigint_range & array_range match exact total.value)")
PY
