# `server-memory` Drop-In Benchmark (`memory-serve --compat=server-memory`)

A 1-command local benchmark comparing TreeDB's drop-in `memory-serve --compat=server-memory` MCP server (single `CGO_ENABLED=0` binary over stdio JSON-RPC 2.0) against the official `@modelcontextprotocol/server-memory` reference server (JSON-file backend via `npx -y @modelcontextprotocol/server-memory`).

## Quickstart

```bash
# Run the full 1k / 10k / 25k scale bake-off (builds CGO_ENABLED=0 binary automatically)
bash examples/server-memory-bench/run_server_memory_bench.sh --scales 1000,10000,25000

# Customize batch size, query/mutation count, timeout, or write raw JSON
bash examples/server-memory-bench/run_server_memory_bench.sh \
  --scales 1000,10000,25000 \
  --batch-size 250 \
  --ops 50 \
  --scale-timeout 90 \
  --json-out /tmp/server_memory_bench.json

# Run TreeDB standalone if Node.js / npx is unavailable
bash examples/server-memory-bench/run_server_memory_bench.sh --skip-official
```

If `npx` is not installed on `PATH`, the script falls back automatically to running TreeDB standalone and prints a warning.

## What It Benchmarks

For each scale `N` (`1,000`, `10,000`, `25,000` entities and `N` relations), both servers receive the **exact same deterministic synthetic dataset** over stdio JSON-RPC 2.0:

1. **Bulk Populate (`create_entities` + `create_relations`)**: Inserts `N` entities (each with 3 observations including a unique searchable token) and `N` relations in batches of `250`, measuring total wall time.
2. **Incremental `add_observations` (`p50` / `p95`)**: Executes 50 single-entity observation mutations spread evenly across the graph. The JSON-file reference server rewrites the entire file on every mutation, whereas TreeDB performs indexed updates.
3. **`search_nodes` (`p50` / `p95`)**: Executes 50 targeted token queries and verifies 100% exact entity hits.
4. **`open_nodes` (`p50` / `p95`)**: Executes 50 point lookups and verifies 100% exact entity hits including the newly added observations from step 2.
5. **Resource Footprint**: Measures live process-tree RSS (`ps -eo pid=,ppid=,rss=`) and total on-disk storage size (`--data-dir` vs `MEMORY_FILE_PATH` directory).
6. **Per-Scale Timeout**: Caps each server at `--scale-timeout` (default `90s`) per scale so runs stay bounded even when the JSON-file reference server stalls at larger graph sizes.

## Measured Results

Captured on Linux (`linux/amd64`, AMD Ryzen 7 9700X 8-Core / 16 threads, kernel `7.0.0-31-generic`), Go `1.26.3` (`CGO_ENABLED=0`), Node `v22.22.1`, Python `3.14.4`, `@modelcontextprotocol/server-memory` with `--scales 1000,10000,25000 --batch-size 250 --ops 50 --scale-timeout 90`:

| Scale (Entities / Rels) | Server | Bulk Populate | add_observations p50 / p95 | search_nodes p50 / p95 | open_nodes p50 / p95 | RSS (MiB) | Disk (MiB) | Correctness |
|---:|---|---:|---:|---:|---:|---:|---:|---|
| 1,000 | TreeDB (`--compat=server-memory`) | 0.18 s | 3.22 / 7.43 ms | 0.28 / 0.81 ms | 0.08 / 0.09 ms | 167.1 | 35.53 | PASS (50/50, 50/50) |
| 1,000 | `@modelcontextprotocol/server-memory` | 0.16 s | 2.76 / 3.58 ms | 1.78 / 2.25 ms | 1.68 / 1.78 ms | 264.2 | 0.30 | FAIL (0/50, 0/50) |
| 10,000 | TreeDB (`--compat=server-memory`) | 1.58 s | 3.71 / 10.35 ms | 0.61 / 1.21 ms | 0.09 / 0.10 ms | 204.2 | 108.79 | PASS (50/50, 50/50) |
| 10,000 | `@modelcontextprotocol/server-memory` | 2.65 s | 25.84 / 28.03 ms | 17.85 / 27.16 ms | 16.66 / 26.11 ms | 302.9 | 3.03 | FAIL (0/50, 0/50) |
| 25,000 | TreeDB (`--compat=server-memory`) | 4.64 s | 5.09 / 14.26 ms | 1.26 / 2.02 ms | 0.09 / 0.09 ms | 283.7 | 285.45 | PASS (50/50, 50/50) |
| 25,000 | `@modelcontextprotocol/server-memory` | 13.31 s | 69.90 / 95.72 ms | 45.06 / 47.70 ms | 42.64 / 44.29 ms | 321.9 | 7.58 | FAIL (0/50, 0/50) |

### Key Takeaways

- **100% TreeDB-native (zero Go-heap sidecar indexes):** All entity, edge, and search operations run directly against TreeDB's right-sized bounded caches (`LeafPageReadCacheEntries=4096`, `GroupedFrameCacheMaxBytes=16 MiB`) with crash-durable `ProfileCommandWALDurable` (`SyncForStandaloneWriteConcern`) writes, lean `--compat=server-memory` schema (`agent_memories` + `memory_edges` only, `namespace` + `sm_trigrams`), batched existence checks, and native TreeDB `TextAnalyzerTrigram` (`sm_trigrams`) `text_v2` posting-block pruning + exact case-insensitive substring verification (with automatic `ScanDocumentsFunc` fallback for `< 3`-rune or JSON-escaped queries).
- **10,000 entities / relations**: TreeDB is **1.68x faster** on bulk populate (`1.58 s` vs `2.65 s`), **6.96x faster** on incremental `add_observations` p50 (`3.71 ms` vs `25.84 ms`), **29.3x faster** on exact substring `search_nodes` p50 (`0.61 ms` vs `17.85 ms`), and **185x faster** on `open_nodes` p50 (`0.09 ms` vs `16.66 ms`), using **1.48x less RSS** (`204.2` vs `302.9 MiB`) with 100% result accuracy.
- **25,000 entities / relations**: TreeDB is **2.87x faster** on bulk ingest (`4.64 s` vs `13.31 s`), **13.7x faster** on crash-durable `add_observations` p50 (`5.09 ms` vs `69.90 ms`), **35.8x faster** on `search_nodes` p50 (`1.26 ms` vs `45.06 ms`), and **474x faster** on `open_nodes` p50 (`0.09 ms` vs `42.64 ms`), using **less RSS** (`283.7` vs `321.9 MiB`) with 100% result accuracy.
- **Storage tradeoff**: TreeDB maintains persistent B-tree indexes, secondary edge indexes (`src_entity`), native trigram inverted indexes (`sm_trigrams`), and Command WAL segments on disk, trading larger initial disk allocation for crash durability and indexed point/substring lookups as graph size grows.
