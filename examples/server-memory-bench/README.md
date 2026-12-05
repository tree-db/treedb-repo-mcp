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

Captured on Apple Silicon (`darwin/arm64`), Go `1.26.3` (`CGO_ENABLED=0`), Node `v25.2.1`, `@modelcontextprotocol/server-memory` `v2.2.2` with `--scales 1000,10000,25000 --batch-size 250 --ops 50 --scale-timeout 90`:

| Scale (Entities / Rels) | Server | Bulk Populate | add_observations p50 / p95 | search_nodes p50 / p95 | open_nodes p50 / p95 | RSS (MiB) | Disk (MiB) | Correctness |
|---:|---|---:|---:|---:|---:|---:|---:|---|
| 1,000 | TreeDB (`--compat=server-memory`) | 0.30 s | 7.83 / 21.85 ms | 0.56 / 0.99 ms | 0.14 / 0.16 ms | 223.5 | 43.14 | PASS (50/50, 50/50) |
| 1,000 | `@modelcontextprotocol/server-memory` | 0.24 s | 3.17 / 4.59 ms | 1.88 / 2.04 ms | 1.75 / 1.83 ms | 270.3 | 0.30 | FAIL (0/50, 0/50) |
| 10,000 | TreeDB (`--compat=server-memory`) | 3.56 s | 6.93 / 15.47 ms | 2.48 / 3.42 ms | 0.15 / 0.18 ms | 438.0 | 154.61 | PASS (50/50, 50/50) |
| 10,000 | `@modelcontextprotocol/server-memory` | 4.16 s | 25.34 / 28.00 ms | 17.21 / 31.91 ms | 15.23 / 15.71 ms | 507.4 | 3.03 | FAIL (0/50, 0/50) |
| 25,000 | TreeDB (`--compat=server-memory`) | 9.63 s | 7.73 / 23.43 ms | 5.52 / 7.24 ms | 0.15 / 0.16 ms | 514.2 | 457.64 | PASS (50/50, 50/50) |
| 25,000 | `@modelcontextprotocol/server-memory` | 18.28 s | 58.84 / 65.08 ms | 42.32 / 45.22 ms | 38.92 / 40.97 ms | 838.4 | 7.58 | FAIL (0/50, 0/50) |

### Key Takeaways

- **100% TreeDB-native (zero Go-heap sidecar indexes):** All entity, edge, and search operations run directly against TreeDB's bounded caches with crash-durable `ProfileCommandWALDurable` (`SyncForStandaloneWriteConcern`) writes and native TreeDB `TextAnalyzerTrigram` (`sm_trigrams`) candidate pruning + exact case-insensitive substring verification (with automatic `ScanDocumentsFunc` fallback for `< 3`-rune or JSON-escaped queries).
- **10,000 entities / relations**: TreeDB is faster on bulk populate (`3.56 s` vs `4.16 s`), **3.66x faster** on incremental `add_observations` p50 (`6.93 ms` vs `25.34 ms`), **6.94x faster** on exact substring `search_nodes` p50 (`2.48 ms` vs `17.21 ms`), and **101x faster** on `open_nodes` p50 (`0.15 ms` vs `15.23 ms`), with lower RSS (`438.0` vs `507.4 MiB`) and 100% result accuracy.
- **25,000 entities / relations**: TreeDB is **1.90x faster** on bulk ingest (`9.63 s` vs `18.28 s`), **7.61x faster** on crash-durable `add_observations` p50 (`7.73 ms` vs `58.84 ms`), **7.67x faster** on `search_nodes` p50 (`5.52 ms` vs `42.32 ms`), and **259x faster** on `open_nodes` p50 (`0.15 ms` vs `38.92 ms`), using **1.63x less RSS** (`514.2` vs `838.4 MiB`) with 100% result accuracy.
- **Storage tradeoff**: TreeDB maintains persistent B-tree indexes, secondary edge indexes (`src_entity`), lexical BM25 + native trigram inverted indexes, and Command WAL segments on disk, trading larger initial disk allocation for crash durability and indexed point/substring lookups as graph size grows.
