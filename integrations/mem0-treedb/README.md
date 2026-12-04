# mem0-treedb

Pure Python standard-library **Mem0** `VectorStore` and `GraphStore` adapters backed by **TreeDB MCP** (`treedb-repo-mcp memory-serve`) over Streamable HTTP (`POST /mcp`, JSON-RPC 2.0).

- **Zero external dependencies** — uses only Python stdlib (`urllib.request`, `json`, `dataclasses`).
- **Single-binary local backend** — replaces Qdrant + Neo4j with one embedded TreeDB `memory-serve` process.
- **Native hybrid search & 1–2 hop graph** — maps Mem0 CRUD/search operations to `memory_retain`, `memory_recall`, `memory_invalidate`, `memory_link`, and `memory_graph`.

## Quickstart

### 1. Start TreeDB standalone memory server

```bash
treedb-repo-mcp memory-serve \
  --data-dir ~/.local/share/treedb-memory \
  --http 127.0.0.1:7338
```

### 2. Use `TreeDBVectorStore` and `TreeDBGraphStore` in Python

```python
from treedb_mem0 import TreeDBVectorStore, TreeDBGraphStore

# Vector / semantic memory store (maps to TreeDB agent_memories)
vstore = TreeDBVectorStore(
    collection_name="mem0",
    url="http://127.0.0.1:7338/mcp",
)

vstore.insert(
    vectors=[[0.0]],  # TreeDB embeds/indexes natively on the server
    payloads=[{"data": "User prefers concise markdown reports.", "user_id": "alice"}],
    ids=["pref-1"],
)

hits = vstore.search(query="markdown preference", limit=5, filters={"user_id": "alice"})
for h in hits:
    print(h.id, h.score, h.payload)

vstore.update("pref-1", payload={"data": "User prefers concise markdown with file links.", "user_id": "alice"})
vstore.delete("pref-1")

# Entity-relation graph store (maps to TreeDB memory_edges)
gstore = TreeDBGraphStore(
    namespace="mem0_graph",
    url="http://127.0.0.1:7338/mcp",
)

gstore.add(
    [{"source": "Alice", "relationship": "maintains", "destination": "TreeDB"}],
    filters={"user_id": "alice"},
)
print(gstore.search("Alice", filters={"user_id": "alice"}))
```

## Drop-in `@modelcontextprotocol/server-memory` Mode

If you want to drop TreeDB directly into any MCP client configured for `@modelcontextprotocol/server-memory` (Claude Desktop, Cursor, Windsurf, etc.), run:

```bash
treedb-repo-mcp memory-serve --compat=server-memory --data-dir ~/.local/share/treedb-memory
```

This exposes all 9 standard `@modelcontextprotocol/server-memory` tools (`create_entities`, `create_relations`, `add_observations`, `delete_entities`, `delete_observations`, `delete_relations`, `read_graph`, `search_nodes`, `open_nodes`) backed durably by TreeDB `agent_memories` + `memory_edges`.

## Running Tests

```bash
python3 -m unittest discover -s integrations/mem0-treedb -v
```
