# TreeDB Embedded Agentic Memory

`treedb-repo-mcp` includes a full-featured, **zero-container, single-binary** Agentic Memory engine backed natively by TreeDB:

- **Hybrid BM25F + Vector Recall** (`ColumnStore` + HNSW + quantized rerank, or zero-dependency lexical fallback)
- **Bi-Temporal Validity (`valid_from` / `valid_until` / `as_of`)** with immutable supersede audit trails
- **Native Embedded Entity-Relation Graph (`memory_edges`)** with **<1 ms 2-hop traversal over 10,000 edges** — zero Neo4j
- **Automatic Git Code-Drift Warnings (`stale_code_warning`)** when `linked_paths` change after `linked_commit_sha`
- **Anti-Poisoning Gates:** Built-in secret rejection (`ScanSecrets`), prompt-injection detection (`injection_warning` + `untrusted_data_notice`), and soft verification ranking (`owner_confirmed` > `pr_merged` > `test_verified` > `unverified`)
- **Session Continuity & Hygiene:** `memory_handoff`, token-budgeted `memory_pack`, deterministic idempotent `memory_consolidate`, and the zero-motion unified `/dashboard` **TreeDB.ai Control Plane** (Knowledge Base & Drift Explorer, Agents, Compute & Leases, and Messages in both multi-repo and standalone `memory-serve` modes)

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

`memory-serve` exposes 12 tools: the 8 pure Agentic Memory tools (`memory_retain`, `memory_recall`, `memory_invalidate`, `memory_link`, `memory_graph`, `memory_handoff`, `memory_pack`, `memory_consolidate`) plus the 4 built-in multi-agent coordination tools (`register_turn`, `agent_activity`, `agent_message`, `agent_lease`).

---

## 2. Multi-Agent Coordination & Semantic Overlap Detection

Both full `treedb-repo-mcp` and standalone `memory-serve` include TreeDB-native coordination collections (`agent_messages`, `agent_leases`, `coord_turns`, `agent_presence`) exposed via MCP and `/dashboard`:

- **Canonical Repo Alias Normalization:** Registered repo aliases and unambiguous short names normalize to canonical `owner/repo` across `register_turn`, `agent_activity`, `agent_message`, and `agent_lease`, while indexed reads union canonical and legacy alias rows transparently.
- **Session-Bound Unified Inbox & Self-Broadcast Suppression:** Agent aliases sharing a canonical `session_id` read and acknowledge a single unified mailbox, and broadcast messages (`*`) suppress self-echo across the sender's session aliases.
- **Streamable HTTP `GET /mcp` Session-Bound SSE Push:** Clients opening `GET /mcp` with `Mcp-Session-Id` (or `X-Session-Id`) receive live JSON-RPC `notifications/message` pushes; once `POST /mcp` binds the session's `agent_id`, the SSE stream rebinds automatically and replays unread messages.
- **Compact `agent_activity`:** `include_subagent_children` defaults to `"active_only"` (also accepts `"all"` or `"none"`) alongside `active_subagent_count` / `historical_subagent_count` summaries so peer discovery stays token-efficient.
- **`lease_id`-Only Lease Ops:** `agent_lease` `heartbeat`, `release`, and `inspect` accept `lease_id` alone (resolved via TreeDB's `lease_id` secondary index) without repeating `resource`, and honor canonical session ownership across agent aliases.
- **Automatic Semantic Overlap Warnings:** On vector-enabled repositories, `agent_lease(action="acquire")` and `register_turn(status="working")` embed the task summary alongside active peer leases, active/online peer sessions, and open GitHub issues/PRs in the same canonical repo in a single cached batched RPC (`512`-entry bounded LRU, `500ms` fail-open budget). High-similarity matches (`cosine >= 0.78`, excluding self/session aliases and explicitly referenced `#<number>` issues) are returned in `semantic_overlaps` plus a `[TREEDB SEMANTIC OVERLAP: ...]` notice block (zero-cost no-op on lexical-only repos).

---

## 3. Embed in Any Go App (`pkg/agentmemory`)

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

## 4. Reproducible Benchmarks

Run the self-contained 4-suite benchmark (LoCoMo-style multi-session & multi-hop QA, LongMemEval-style temporal supersede & `as_of`, coding-agent git drift & anti-poisoning, and 10k-edge scale/footprint):

```bash
go run ./cmd/memory-bench \
  --out benchmarks/agent-memory/RESULTS.md \
  --json benchmarks/agent-memory/results.json
```

See [`benchmarks/agent-memory/RESULTS.md`](../benchmarks/agent-memory/RESULTS.md) for measured results.
