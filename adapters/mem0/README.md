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

## 4. Run 1-Command Benchmark (TreeDB Unified vs. 2-Store SQLite+JSON & Optional Qdrant)

```bash
python3 adapters/mem0/bench_mem0.py \
  --binary ./bin/treedb-repo-mcp \
  --scales 1000,10000 \
  --ops 50
```

Supports `--scales 1000,10000,50000`, `--dims 128`, `--top-k 5`, `--json-out results.json`, and an optional ephemeral Qdrant Docker comparison via `--with-qdrant` (configurable with `--qdrant-image`, default `qdrant/qdrant:latest`, and `--qdrant-port`, default `16333`):

```bash
python3 adapters/mem0/bench_mem0.py \
  --binary ./bin/treedb-repo-mcp \
  --scales 1000 \
  --ops 30 \
  --with-qdrant \
  --qdrant-image qdrant/qdrant:latest \
  --qdrant-port 16333
```

## 5. Measured Results (`1k / 10k / 50k` — TreeDB Unified vs. 2-Store Baseline & Qdrant Docker)

Captured on exclusive `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X, `qdrant/qdrant:latest` Docker) at `snissn/treedb-repo-mcp@f0f5a32` (`snissn/gomap@8926faf7b4c5`, post-`W12-2`) using `bench_mem0.py --with-qdrant --scales 1000,10000,50000 --ops 50`:

| Scale | Engine | Ingest Wall | Vec Search p50 / p95 (Self-Hit)¹ | Graph Search p50 / p95 (Expected-Hit)¹ | Peak RSS (MiB) | Disk Uncompacted (MiB)² | Disk WAL-Excl (MiB)² | Disk Compacted (MiB)³ | Compact Time |
|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 1,000 | TreeDB Unified (1 binary) | 0.494 s | 0.28 / 0.43 ms (100%) | **0.14 / 0.19 ms** (100%) | **136.5** | 9.88 | 5.88 | **2.60** | 430.5 ms |
| 1,000 | Qdrant (Docker) + JSON Graph | 0.057 s | **0.16 / 0.21 ms** (100%) | 0.36 / 0.37 ms (100%) | 175.3 | 648.63 | 648.63 | — | — |
| 1,000 | 2-Store Baseline (SQLite+JSON) | 0.015 s | 0.10 / 0.11 ms (100%) | 0.35 / 0.36 ms (100%) | 34.1 | 0.82 | 0.82 | — | — |
| 10,000 | TreeDB Unified (1 binary) | 1.759 s | 0.74 / 1.10 ms (100%) | **0.50 / 0.61 ms** (100%) | 262.4 | 50.18 | 46.17 | **21.12** | 1,165.1 ms |
| 10,000 | Qdrant (Docker) + JSON Graph | 0.476 s | **0.12 / 0.26 ms** (100%) | 2.80 / 3.09 ms (100%) | 220.9 | 649.71 | 649.71 | — | — |
| 10,000 | 2-Store Baseline (SQLite+JSON) | 0.084 s | 0.42 / 0.43 ms (100%) | 3.04 / 4.02 ms (100%) | 106.8 | 8.07 | 8.07 | — | — |
| 50,000 | TreeDB Unified (1 binary) | 7.778 s | 3.96 / 4.63 ms (100%) | **4.12 / 5.32 ms** (100%) | **416.9** | 202.38 | 198.37 | **106.11** | 4,005.9 ms |
| 50,000 | Qdrant (Docker) + JSON Graph | 2.372 s | **0.13 / 0.22 ms** (100%) | 18.59 / 22.80 ms (100%) | 593.6 | 686.63 | 686.63 | — | — |
| 50,000 | 2-Store Baseline (SQLite+JSON) | 0.358 s | 2.15 / 2.20 ms (100%) | 18.47 / 22.43 ms (100%) | 418.8 | 40.39 | 40.39 | — | — |

<sub>¹ `bench_mem0.py` verifies hit checks rather than full ground-truth top-k / full-set recall: vector search checks whether the query vector's own ID appears in the returned top-k (`vec_hits_ok`), and graph search checks whether the expected destination entity appears in the returned edges (`graph_hits_ok`).</sub><br>
<sub>² Disk Uncompacted is total TreeDB `--data-dir` size immediately after ingest (including WAL segments and uncompacted value/leaf logs); Disk WAL-Excl excludes WAL files. For Qdrant, disk reflects combined apparent size of Qdrant's Docker storage directory (including preallocated WAL segments) plus `graph.json`.</sub><br>
<sub>³ Disk Compacted and Compact Time reflect offline `treedb-repo-mcp db compact` after stopping the server.</sub>

### Key Takeaways & Honest Tradeoffs

- **Scoped graph traversal (`2.6×–5.6×` faster than Qdrant+JSON Graph and SQLite+JSON):** TreeDB's composite secondary indexes (`scope_source`, `scope_destination`) beat both baselines at every scale with `100%` expected-hit parity: **`0.14 ms`** vs `0.36 ms` at 1k (`2.6×`), **`0.50 ms`** vs `2.80 ms` at 10k (**`5.6×` faster**), and **`4.12 ms`** vs `18.59 ms` at 50k (**`4.5×` faster**).
- **`16.4×` faster 50k ingest & `5.2×` lower RSS vs. Wave 11:** Lazy single-flight HNSW builds + batched existence checks + `scalar_u8` `quantized_rerank` dropped 50k TreeDB Unified ingest from `127.545 s → 7.778 s` (**`16.4×`**), filtered vector search from `20.61 → 3.96 ms` (**`5.2×`**), peak RSS from `2,179.3 → 416.9 MiB` (**`5.2×`** lower, **`1.42×` lower** than Qdrant Docker's `593.6 MiB` at 50k), and uncompacted disk from `1,290.93 → 202.38 MiB` (**`6.4×`** smaller).
- **Compact unified disk (`6.5×–249×` smaller than Qdrant Docker):** After offline `db compact`, TreeDB's unified `--data-dir` (storing both vectors and graph edges) occupies **`2.60 MiB`** at 1k (`249.5×` smaller than Qdrant's `648.63 MiB`), **`21.12 MiB`** at 10k (`30.8×` smaller than `649.71 MiB`), and **`106.11 MiB`** at 50k (**`6.47×` smaller** than Qdrant's `686.63 MiB`).
- **Honest baseline caveats:**
  - **Qdrant Docker leads on raw vector ingest and pure vector search latency:** Qdrant is a dedicated Rust vector engine (`0.12–0.16 ms` p50 vector search across 1k–50k vs TreeDB's `0.28–3.96 ms`, and `2.372 s` vs `7.778 s` ingest at 50k), while TreeDB collapses both persistent vector + indexed graph storage into a single zero-Docker binary with `4.5×–5.6×` faster scoped graph traversal, `1.42×` lower 50k RSS, and `6.5×–249×` smaller disk.
  - **In-process Python SQLite+JSON baseline:** Runs in-process brute-force without HTTP/JSON transport or persistent HNSW/WAL indexing, so it leads on raw ingest and small-scale disk/RSS while lagging `4.5×–6.1×` on scoped graph traversal at 10k–50k.
