# `treedb-mem0` — Unified Vector + Graph Store Adapter for `mem0ai/mem0`

Replace a 2-container vector DB + graph DB stack (e.g. Qdrant + Neo4j) with a **single local TreeDB binary** (`treedb-repo-mcp memory-serve --enable-mem0-api`) serving both:

- **Native TreeDB HNSW + SQ8 Vector Store** (`mem0_vec_<col>` collections with online delta + secondary metadata indexes on `scope_key`, `user_id`, `agent_id`, `run_id`, `actor_id`)
- **Native TreeDB Indexed Graph Store** (`mem0_graph_edges` collection with composite secondary indexes on `scope`, `source`, `destination`, `scope_source`, `scope_destination`)

Zero external Python dependencies (stdlib-only HTTP/1.1 keep-alive client).

## 1. Start TreeDB Unified Server

```bash
treedb-repo-mcp memory-serve \
  --data-dir ~/.local/share/treedb-mem0 \
  --http 127.0.0.1:7338 \
  --enable-mem0-api
```

You can also enable the gateway via `TREEDB_MEMORY_ENABLE_MEM0_API=true`.

## 2. Install & Use in Python

```bash
pip install -e adapters/mem0
```

```python
from treedb_mem0 import TreeDBVectorStore, TreeDBGraphStore, register_with_mem0

vec = TreeDBVectorStore(
    collection_name="mem0",
    url="http://127.0.0.1:7338",
    embedding_model_dims=1536,
    metric="cosine",
)
graph = TreeDBGraphStore(url="http://127.0.0.1:7338")

vec.insert(
    vectors=[[0.1] * 1536],
    payloads=[{"user_id": "alice", "data": "Prefers espresso"}],
    ids=["m1"],
)
hits = vec.search("coffee", vectors=[0.1] * 1536, limit=5, filters={"user_id": "alice"})

graph.add(
    relations=[{"source": "Alice", "relationship": "prefers", "destination": "Espresso"}],
    filters={"user_id": "alice"},
)
rels = graph.search(filters={"user_id": "alice"}, entities=["Alice"])
```

If `mem0ai` is installed, call `register_with_mem0()` before instantiating `Memory.from_config(...)` with `vector_store.provider = "treedb"`.

## 3. Run End-to-End Tests

```bash
TREEDB_MCP_BIN=./bin/treedb-repo-mcp \
  python3 -m unittest discover -s adapters/mem0/tests -v
```

## 4. Run 1-Command Benchmark (TreeDB Unified vs. 2-Store SQLite+JSON)

```bash
python3 adapters/mem0/bench_mem0.py \
  --binary ./bin/treedb-repo-mcp \
  --scales 1000,10000 \
  --ops 50
```

Supports `--scales 1000,10000,50000`, `--dims 128`, `--top-k 5`, and `--json-out results.json`.

## 5. Measured Results (`1k / 10k / 50k`)

Captured on idle `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X) at `snissn/treedb-repo-mcp@6a62d934` (`snissn/gomap@caefd342`) using `bench_mem0.py --scales 1000,10000,50000 --ops 50`.

| Scale | Engine | Ingest Wall | Vec Search p50 / p95 (Self-Hit)¹ | Graph Search p50 / p95 (Expected-Hit)¹ | RSS (MiB) | Disk Uncompacted (MiB)² | Disk WAL-Excl (MiB)² | Disk Compacted (MiB)³ | Compact Time |
|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 1,000 | TreeDB Unified (1 binary) | 0.527 s | 1.27 / 2.03 ms (100%) | **0.10 / 0.15 ms** (100%) | 139.3 | 14.88 | 10.88 | 2.07 | 474.1 ms |
| 1,000 | 2-Store Baseline (in-process SQLite+JSON) | 0.015 s | 0.10 / 0.11 ms (100%) | 0.35 / 0.36 ms (100%) | 33.9 | 0.82 | 0.82 | — | — |
| 10,000 | TreeDB Unified (1 binary) | 6.267 s | 4.08 / 5.54 ms (100%) | **0.42 / 0.53 ms** (100%) | 225.9 | 101.66 | 97.66 | 22.20 | 1,846.7 ms |
| 10,000 | 2-Store Baseline (in-process SQLite+JSON) | 0.084 s | 0.42 / 0.44 ms (100%) | 3.05 / 3.90 ms (100%) | 106.3 | 8.07 | 8.07 | — | — |
| 50,000 | TreeDB Unified (1 binary) | 127.545 s | 20.61 / 23.67 ms (100%) | **3.12 / 3.98 ms** (100%) | 2,179.3 | 1,290.93 | 1,286.93 | 110.45 | 8,835.8 ms |
| 50,000 | 2-Store Baseline (in-process SQLite+JSON) | 0.346 s | 2.17 / 2.25 ms (100%) | 18.82 / 23.05 ms (100%) | 418.3 | 40.39 | 40.39 | — | — |

<sub>¹ `bench_mem0.py` verifies hit checks rather than full ground-truth top-k / full-set recall: vector search checks whether the query vector's own ID appears in the returned top-k (`vec_hits_ok`), and graph search checks whether the expected destination entity appears in the returned edges (`graph_hits_ok`).</sub><br>
<sub>² Disk Uncompacted is total TreeDB `--data-dir` size immediately after ingest (including WAL segments and uncompacted value/leaf logs); Disk WAL-Excl excludes WAL files.</sub><br>
<sub>³ Disk Compacted and Compact Time reflect offline `treedb-repo-mcp db compact` after stopping the server.</sub>

### Key Takeaways & Honest Tradeoffs

- **Scoped graph traversal (`3.5×–7.3×` faster):** TreeDB's composite secondary indexes (`scope_source`, `scope_destination`) outperform the 2-store baseline at every scale with `100%` expected-hit checks: **3.5× faster** p50 at 1k (`0.10` vs `0.35 ms`), **7.3× faster** p50 at 10k (`0.42` vs `3.05 ms`), and **6.0× faster** p50 at 50k (`3.12` vs `18.82 ms`).
- **Compaction reclaims `4.6×–11.7×` disk:** Immediately after bulk ingest, TreeDB's uncompacted `--data-dir` is larger than the SQLite+JSON baseline (`14.88 MiB` at 1k, `101.66 MiB` at 10k, `1,290.93 MiB` at 50k), and offline `db compact` shrinks it to `2.07 MiB` (`7.2×` smaller in `474.1 ms`), `22.20 MiB` (`4.6×` smaller in `1,846.7 ms`), and `110.45 MiB` (**11.7× smaller** in `8,835.8 ms`).
- **Honest baseline caveat (in-process brute-force vs. persistent HTTP server):** The 2-store Python baseline runs in-process brute-force without HTTP/JSON transport or persistent HNSW/WAL indexing, so it leads on raw ingest (`0.015–0.346 s` vs `0.527–127.545 s`) and small-scale vector scan latency/RAM (`0.10–2.17 ms` p50 and `33.9–418.3 MiB` RSS vs TreeDB's `1.27–20.61 ms` p50 and `139.3–2,179.3 MiB` RSS). TreeDB trades that overhead to collapse vector + graph storage into a single persistent HTTP binary while leading `3.5×–7.3×` on scoped graph traversal.
