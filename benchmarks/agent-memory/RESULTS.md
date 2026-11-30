# TreeDB Agentic Memory Benchmark Results

- **Generated:** `2026-11-30T17:39:48Z`
- **Reproduce:** `go run ./cmd/memory-bench --out benchmarks/agent-memory/RESULTS.md --json benchmarks/agent-memory/results.json`
- **External Containers Required:** `0` (single embedded TreeDB Go binary — zero Neo4j, Redis, Qdrant, or Postgres)

## Suite 1 — LoCoMo-Style Multi-Session Episodic & Multi-Hop QA

| Mode | Graph Hops | Recall@1 | Recall@5 | MRR@10 | p50 (ms) | p95 (ms) |
|---|---:|---:|---:|---:|---:|---:|
| `lexical` | 0 | 0.333 | 0.800 | **0.556** | 0.22 | 0.34 |
| `hybrid` | 0 | 0.533 | 0.867 | **0.680** | 4.20 | 4.68 |
| `hybrid` | 2 | 0.533 | 0.933 | **0.705** | 4.67 | 4.99 |

## Suite 2 — LongMemEval-Style Knowledge Updates & Bi-Temporal `as_of`

- **Supersede Chains Tested:** 20
- **Current-Truth Accuracy:** **100.0%**
- **Historical Point-in-Time `as_of` Accuracy:** **100.0%**
- **Recall Latency (p50):** `0.03 ms`

## Suite 3 — Coding-Agent Code-Drift & Anti-Poisoning Gates

- **Git Code-Drift Detection (`stale_code_warning`):** **100.0%** (5/5 mutated files detected)
- **Secret-Leak Rejection (`ScanSecrets`):** **100.0%** (5/5 secrets blocked)
- **Prompt-Injection Exclusion in `memory_pack`:** **100.0%** (5/5 flagged notes excluded by default)

## Suite 4 — Scale & Footprint (1,000 Memories + 10,000 Graph Edges)

| Metric | Measured TreeDB Embedded |
|---|---:|
| 2-Hop Graph Traversal (`10,000` edges, p50 / p95) | **0.08 ms / 0.11 ms** |
| Token-Budgeted `memory_pack` (`1,500` tok, p50 / p95) | **5.49 ms / 6.31 ms** |
| Deterministic `memory_consolidate` (`1,000` memories) | **14.71 ms** |
| Total On-Disk Footprint (`1k` memories + `10k` edges) | **5.16 MiB** |
| External Docker Containers / Daemons | **0** |

## Architectural Comparison vs. Popular Agentic Memory Stacks

| Capability | TreeDB Embedded (`treedb-repo-mcp`) | Mem0 (Self-Hosted) | Zep / Graphiti | Letta (MemGPT) |
|---|---|---|---|---|
| External Containers Required | **0 (single Go binary)** | 2–3 (Vector DB + Graph DB + API) | 2 (Neo4j/FalkorDB + server) | 2 (Postgres/pgvector + server) |
| LLM API Key Required for Core Ops | **No (zero-LLM deterministic core)** | Yes (extraction LLM) | Yes (entity extraction LLM) | Yes (agent loop LLM) |
| Hybrid BM25F + Vector Recall | **Yes (native TreeDB)** | Vector-first | Hybrid | Vector + SQL |
| Bi-Temporal `as_of` Validity | **Yes (100% tested)** | Partial | Yes | No |
| Native 1–2 Hop Entity Graph | **Yes (<1 ms on 10k edges)** | Optional Neo4j | Yes (Neo4j) | No |
| Automatic Git Code-Drift Warnings | **Yes (100% tested)** | No | No | No |
| Built-In Secret & Prompt-Injection Gates | **Yes (100% tested)** | No | No | No |
