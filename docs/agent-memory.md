# TreeDB Embedded Agentic Memory

`treedb-repo-mcp` includes a full-featured, **zero-container, single-binary** Agentic Memory engine backed natively by TreeDB:

- **Hybrid BM25F + Vector Recall** (`ColumnStore` + HNSW + quantized rerank, or zero-dependency lexical fallback)
- **Bi-Temporal Validity (`valid_from` / `valid_until` / `as_of`)** with immutable supersede audit trails
- **Native Embedded Entity-Relation Graph (`memory_edges`)** with **<1 ms 2-hop traversal over 10,000 edges** — zero Neo4j
- **Automatic Git Code-Drift Warnings (`stale_code_warning`)** when `linked_paths` change after `linked_commit_sha`
- **Anti-Poisoning Gates:** Built-in secret rejection (`ScanSecrets`), prompt-injection detection (`injection_warning` + `untrusted_data_notice`), and soft verification ranking (`owner_confirmed` > `pr_merged` > `test_verified` > `unverified`)
- **Session Continuity & Hygiene:** `memory_handoff`, token-budgeted `memory_pack`, deterministic idempotent `memory_consolidate`, and the zero-motion `/dashboard` **Memory & Drift Explorer**

---

## 1. Standalone Zero-Repo Server (`memory-serve`)

Run a general-purpose Agentic Memory MCP server with **no git repository required**:

```bash
# Stdio MCP (Claude Desktop, Cursor, Codex, Pi)
treedb-repo-mcp memory-serve --data-dir ~/.local/share/treedb-memory

# Streamable HTTP MCP (/mcp + /health) with optional CPU EmbeddingGemma 2 preset
treedb-repo-mcp memory-serve \
  --data-dir ~/.local/share/treedb-memory \
  --http 127.0.0.1:7338 \
  --embed-preset embeddinggemma-2
```

`memory-serve` exposes the 8 pure Agentic Memory tools:
`memory_retain`, `memory_recall`, `memory_invalidate`, `memory_link`, `memory_graph`, `memory_handoff`, `memory_pack`, `memory_consolidate`.

---

## 2. Embed in Any Go App (`pkg/agentmemory`)

```go
eng, err := agentmemory.Open(agentmemory.Options{
    DataDir:     "./agent-memory-db",
    EmbedPreset: "lexical", // or "embeddinggemma-2" with local llama-server
})
if err != nil {
    log.Fatal(err)
}
defer eng.Close()

_, _ = eng.Retain(ctx, agentmemory.RetainInput{
    Namespace: "global",
    Kind:      "decision",
    Title:     "Retry budget policy",
    Body:      "Cap outbound retries at 3 with exponential backoff.",
    Entities:  []string{"http-client", "retry-policy"},
    Relations: []agentmemory.RelationInput{{Src: "http-client", Relation: "enforces", Dst: "retry-policy"}},
})

pack, _ := eng.Pack(ctx, agentmemory.PackOptions{
    Query:     "retry backoff policy",
    MaxTokens: 1500,
})
fmt.Println(pack.PackedMarkdown)
```

---

## 3. Reproducible Benchmarks

Run the self-contained 4-suite benchmark (LoCoMo-style multi-session & multi-hop QA, LongMemEval-style temporal supersede & `as_of`, coding-agent git drift & anti-poisoning, and 10k-edge scale/footprint):

```bash
go run ./cmd/memory-bench \
  --out benchmarks/agent-memory/RESULTS.md \
  --json benchmarks/agent-memory/results.json
```

See [`benchmarks/agent-memory/RESULTS.md`](../benchmarks/agent-memory/RESULTS.md) for measured results.
