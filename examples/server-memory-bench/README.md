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

## Measured Results (`1k → 1M` Entities & Relations)

Captured on idle `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X, Go `1.26.3` `CGO_ENABLED=0`, Node `v22.22.1`) at `snissn/treedb-repo-mcp@39f4b3d3` (`snissn/gomap@70d4945b`), comparing TreeDB (`--compat=server-memory`) against `@modelcontextprotocol/server-memory` (`--batch-size 250 --ops 50 --scale-timeout 240` for `1k–250k`; `--batch-size 1000 --skip-official` with an increased `--scale-timeout` above the 90s default for `1,000,000`). Note: the official reference server returned `FAIL` on the harness `search_nodes`/`open_nodes` correctness checks at every completed scale (`1k–100k`), so latency comparisons against it compare TreeDB's `PASS` runs against `FAIL` official-server runs rather than equivalent verified outputs (per-scale official hit counts were not retained in this summary).

| Scale (Entities / Rels) | Server | Bulk Populate | add_observations p50 / p95 | search_nodes p50 / p95 | open_nodes p50 / p95 | RSS (MiB) | Disk (MiB) | Correctness |
|---:|---|---:|---:|---:|---:|---:|---:|---|
| 1,000 | TreeDB (`--compat=server-memory`) | 0.15 s | 2.60 / 5.89 ms | 0.23 / 0.72 ms | 0.09 / 0.09 ms | 149.8 | 28.10 | PASS |
| 1,000 | `@modelcontextprotocol/server-memory` | 0.14 s | 2.69 / 3.64 ms | 1.77 / 2.08 ms | 1.67 / 1.90 ms | 217.3 | 0.30 | FAIL |
| 10,000 | TreeDB (`--compat=server-memory`) | 1.25 s | 3.07 / 4.65 ms | 0.47 / 0.92 ms | 0.10 / 0.11 ms | 253.9 | 53.11 | PASS |
| 10,000 | `@modelcontextprotocol/server-memory` | 2.65 s | 26.55 / 29.79 ms | 17.75 / 27.18 ms | 16.79 / 26.30 ms | 298.3 | 3.03 | FAIL |
| 25,000 | TreeDB (`--compat=server-memory`) | 3.22 s | 3.63 / 6.34 ms | 0.72 / 1.28 ms | 0.11 / 0.13 ms | 263.2 | 104.53 | PASS |
| 25,000 | `@modelcontextprotocol/server-memory` | 13.84 s | 70.10 / 73.61 ms | 44.77 / 51.91 ms | 42.27 / 45.03 ms | 320.0 | 7.58 | FAIL |
| 100,000 | TreeDB (`--compat=server-memory`) | 12.17 s | 4.54 / 6.86 ms | 2.19 / 3.03 ms | 0.12 / 0.15 ms | 327.7 | 221.83 | PASS |
| 100,000 | `@modelcontextprotocol/server-memory` | 137.88 s | 270.81 / 306.67 ms | 172.97 / 203.62 ms | 161.75 / 193.03 ms | 573.7 | 30.34 | FAIL |
| 250,000 | TreeDB (`--compat=server-memory`) | 41.55 s | 7.22 / 108.06 ms | 4.74 / 6.61 ms | 0.12 / 0.20 ms | 381.2 | 440.08 | PASS |
| 250,000 | `@modelcontextprotocol/server-memory` | TIMEOUT (>240s) | — | — | — | — | — | — |
| 1,000,000 (`--batch-size 1000 --skip-official`) | TreeDB (`--compat=server-memory`) | 153.01 s | 7.74 / 101.03 ms | 22.54 / 41.62 ms | 0.12 / 0.16 ms | 519.1 | 1282.00 | PASS |

### Key Takeaways & Honest Tradeoffs

- **100% TreeDB-native (zero Go-heap sidecar indexes):** All entity, edge, and search operations run directly against TreeDB's right-sized bounded caches (`LeafPageReadCacheEntries=4096`, `GroupedFrameCacheMaxBytes=16 MiB`) with crash-durable `ProfileCommandWALDurable` (`SyncForStandaloneWriteConcern`) writes, lean `--compat=server-memory` schema (`agent_memories` + `memory_edges` only, `namespace` + `sm_trigrams`), batched existence checks, and native TreeDB `TextAnalyzerTrigram` (`sm_trigrams`) `text_v2` posting-block pruning + exact case-insensitive substring verification (with automatic `ScanDocumentsFunc` fallback for `< 3`-rune or JSON-escaped queries).
- **10,000 entities / relations**: TreeDB is **2.12× faster** on bulk populate (`1.25 s` vs `2.65 s`), **8.65× faster** on incremental `add_observations` p50 (`3.07 ms` vs `26.55 ms`), **37.8× faster** on `search_nodes` p50 (`0.47 ms` vs `17.75 ms`), and **168× faster** on `open_nodes` p50 (`0.10 ms` vs `16.79 ms`), using **1.17× less RSS** (`253.9` vs `298.3 MiB`) with `PASS` correctness (vs `FAIL` on the official server).
- **25,000 entities / relations**: TreeDB is **4.30× faster** on bulk ingest (`3.22 s` vs `13.84 s`), **19.3× faster** on crash-durable `add_observations` p50 (`3.63 ms` vs `70.10 ms`), **62.2× faster** on `search_nodes` p50 (`0.72 ms` vs `44.77 ms`), and **384× faster** on `open_nodes` p50 (`0.11 ms` vs `42.27 ms`), using **1.22× less RSS** (`263.2` vs `320.0 MiB`) with `PASS` correctness (vs `FAIL` on the official server).
- **100,000 entities / relations**: TreeDB is **11.3× faster** on bulk ingest (`12.17 s` vs `137.88 s`), **59.7× faster** on `add_observations` p50 (`4.54 ms` vs `270.81 ms`), **79.0× faster** on `search_nodes` p50 (`2.19 ms` vs `172.97 ms`), and **1,348× faster** on `open_nodes` p50 (`0.12 ms` vs `161.75 ms`), using **1.75× less RSS** (`327.7` vs `573.7 MiB`) with `PASS` correctness (vs `FAIL` on the official server, so read-latency ratios do not compare equivalent passing outputs).
- **250,000 → 1,000,000 entities / relations**: The official JSON-file server times out (`>240s`) at 250k entities. TreeDB completes 250k in `41.55 s` (`381.2 MiB` RSS) and scales to **1,000,000 entities + 1,000,000 relations** in `153.01 s` (`519.1 MiB` RSS), keeping `open_nodes` flat at `0.12 / 0.16 ms` and `add_observations` p50 at `7.74 ms` (`PASS`).
- **Storage & write-tail tradeoffs**: TreeDB maintains persistent B-tree indexes, secondary edge indexes (`src_entity`), native trigram inverted indexes (`sm_trigrams`), and Command WAL segments on disk, trading substantially larger on-disk size (`28.10 MiB` at 1k, `221.83 MiB` at 100k, `1282.00 MiB` at 1M vs `0.30–30.34 MiB` for the official plain JSON file) for crash durability and indexed lookups. At 250k–1M entities, `add_observations` p95 rises to `108.06 ms` / `101.03 ms` while p50 remains `7.22 ms` / `7.74 ms` (this capture does not record server-side flush or checkpoint telemetry, so the tail latency is not attributed to a specific background phase).
