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
| 1,000 | TreeDB (`--compat=server-memory`) | 0.34 s | 22.80 / 28.66 ms | 1.74 / 4.11 ms | 0.15 / 0.21 ms | 133.9 | 8.09 | PASS (50/50, 50/50) |
| 1,000 | `@modelcontextprotocol/server-memory` | 0.27 s | 3.21 / 4.47 ms | 2.21 / 3.10 ms | 1.88 / 3.00 ms | 210.6 | 0.30 | PASS (50/50, 50/50) |
| 10,000 | TreeDB (`--compat=server-memory`) | 7.70 s | 23.89 / 38.22 ms | 17.27 / 21.02 ms | 0.31 / 0.74 ms | 435.2 | 77.41 | PASS (50/50, 50/50) |
| 10,000 | `@modelcontextprotocol/server-memory` | 5.26 s | 41.90 / 103.49 ms | 21.48 / 41.62 ms | 24.23 / 50.42 ms | 242.4 | 3.03 | PASS (50/50, 50/50) |
| 25,000 | TreeDB (`--compat=server-memory`) | 16.45 s | 24.64 / 34.32 ms | 45.66 / 54.70 ms | 0.16 / 0.18 ms | 736.5 | 287.46 | PASS (50/50, 50/50) |
| 25,000 | `@modelcontextprotocol/server-memory` | TIMEOUT (>90s) | — | — | — | — | — | — |

### Key Takeaways

- **100% TreeDB-native (zero Go-heap sidecar indexes):** All entity, edge, and search operations run directly against TreeDB's bounded caches with crash-durable `SyncDurable()` checkpoints on every write and exact non-truncating case-insensitive substring matching (`ScanDocumentsFunc` + zero-alloc raw-JSON prefilter).
- **10,000 entities / relations**: TreeDB is **1.75x faster** on incremental `add_observations` p50 (`23.89 ms` vs `41.90 ms`, **2.71x faster p95**), **1.24x faster** on exact substring `search_nodes` p50 (`17.27 ms` vs `21.48 ms`, **2.0x faster p95**), and **78x faster** on `open_nodes` p50 (`0.31 ms` vs `24.23 ms`), with 100% result accuracy.
- **25,000 entities / relations**: TreeDB completes bulk ingest in `16.45 s` and maintains flat O(1)/O(log N) `open_nodes` (`0.16 ms` p50) and crash-durable `add_observations` (`24.64 ms` p50), while `@modelcontextprotocol/server-memory` exceeds the 90s per-scale budget rewriting its JSON file.
- **Storage tradeoff**: TreeDB maintains persistent B-tree indexes, secondary edge indexes (`src_entity`), and an inverted lexical BM25 index on disk, trading larger initial disk allocation for crash durability and indexed point lookups as graph size grows.
