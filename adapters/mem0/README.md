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
