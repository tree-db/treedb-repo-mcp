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

Captured on idle `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X, Go `1.26.3` `CGO_ENABLED=0`, Node `v22.22.1`) at `snissn/treedb-repo-mcp@71afbab8` (`snissn/gomap@9ed97158`), comparing TreeDB (`--compat=server-memory`) against `@modelcontextprotocol/server-memory` `v2.2.2` (`--batch-size 250 --ops 50 --scale-timeout 240 --compact-mode auto` for `1k–250k`; `--batch-size 1000 --skip-official --compact-mode auto` with an increased `--scale-timeout` above the 90s default for `1,000,000`). With `--compact-mode auto`, the harness runs `treedb-repo-mcp db compact --maintain` for `<=250k` scales and storage-only `treedb-repo-mcp db compact` at `1,000,000`. Note: the official reference server returned `FAIL` on the harness `search_nodes`/`open_nodes` correctness checks at every completed scale (`1k–100k`), so latency comparisons against it compare TreeDB's `PASS` runs against `FAIL` official-server runs rather than equivalent verified outputs (per-scale official hit counts were not retained in this summary).

| Scale (Entities / Rels) | Server | Bulk Populate | add_observations p50 / p95 | search_nodes p50 / p95 | open_nodes p50 / p95 | RSS (MiB) | Disk Uncompacted (MiB)¹ | Disk WAL-Excl (MiB)¹ | Disk Compacted (MiB)² | Compact Time | Correctness |
|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|
| 1,000 | TreeDB (`--compat=server-memory`) | **0.12 s** | 4.01 / 6.72 ms | **0.40 / 0.62 ms** | **0.09 / 0.10 ms** | **194.7** | 32.06 | 28.05 | **4.79** | 0.57 s | PASS |
| 1,000 | `@modelcontextprotocol/server-memory` v2.2.2 | 0.13 s | 2.85 / 4.73 ms | 1.92 / 2.32 ms | 1.65 / 1.89 ms | 216.4 | 0.30 | 0.30 | — | — | FAIL |
| 10,000 | TreeDB (`--compat=server-memory`) | **1.31 s** | **4.52 / 9.42 ms** | **0.56 / 0.93 ms** | **0.11 / 0.12 ms** | **250.2** | 45.29 | 41.29 | **6.04** | 1.23 s | PASS |
| 10,000 | `@modelcontextprotocol/server-memory` v2.2.2 | 2.12 s | 27.08 / 34.48 ms | 19.57 / 31.32 ms | 18.53 / 28.49 ms | 282.5 | 3.03 | 3.03 | — | — | FAIL |
| 25,000 | TreeDB (`--compat=server-memory`) | **4.65 s** | **5.64 / 49.44 ms** | **0.84 / 1.24 ms** | **0.12 / 0.15 ms** | **233.2** | 76.28 | 64.27 | **8.32** | 3.01 s | PASS |
| 25,000 | `@modelcontextprotocol/server-memory` v2.2.2 | 10.47 s | 73.10 / 81.27 ms | 51.36 / 58.10 ms | 45.02 / 52.63 ms | 312.6 | 7.58 | 7.58 | — | — | FAIL |
| 100,000 | TreeDB (`--compat=server-memory`) | **13.54 s** | **6.16 / 12.56 ms** | **2.27 / 2.91 ms** | **0.12 / 0.19 ms** | **316.4** | 217.83 | 189.80 | **19.43** | 9.80 s | PASS |
| 100,000 | `@modelcontextprotocol/server-memory` v2.2.2 | 122.28 s | 270.63 / 291.11 ms | 171.30 / 203.12 ms | 165.99 / 186.71 ms | 575.8 | 30.34 | 30.34 | — | — | FAIL |
| 250,000 | TreeDB (`--compat=server-memory`) | **39.31 s** | **6.62 / 53.20 ms** | **4.56 / 5.90 ms** | **0.12 / 0.22 ms** | **392.5** | 436.09 | 376.01 | **40.80** | 26.61 s | PASS |
| 250,000 | `@modelcontextprotocol/server-memory` v2.2.2 | TIMEOUT (>240s) | — | — | — | — | — | — | — | — | — |
| 1,000,000 (`--batch-size 1000 --skip-official`) | TreeDB (`--compat=server-memory`) | **144.93 s** | **8.60 / 284.97 ms** | **22.18 / 41.56 ms** | **0.12 / 0.14 ms** | **547.1** | 1,281.98 | 1,093.91 | **238.61** | 26.44 s | PASS (50/50, 50/50) |

<sub>¹ Disk Uncompacted is total `--data-dir` size immediately after the workload (including Command WAL segments and uncompacted value/leaf logs); Disk WAL-Excl excludes WAL files. Official server disk is the plain JSONL file size.</sub><br>
<sub>² Disk Compacted and Compact Time reflect offline `treedb-repo-mcp db compact` via `--compact-mode auto` (`--maintain` for `1k–250k`; storage-only for `1,000,000`).</sub>

### Key Takeaways & Honest Tradeoffs

- **100% TreeDB-native (zero Go-heap sidecar indexes):** All entity, edge, and search operations run directly against TreeDB's right-sized bounded caches (`LeafPageReadCacheEntries=4096`, `GroupedFrameCacheMaxBytes=16 MiB`) with crash-durable `ProfileCommandWALDurable` (`SyncForStandaloneWriteConcern`) writes, lean `--compat=server-memory` schema (`agent_memories` + `memory_edges` only, `namespace` + `sm_trigrams`), batched existence checks, and native TreeDB `TextAnalyzerTrigram` (`sm_trigrams`) `text_v2` posting-block pruning + exact case-insensitive substring verification (with automatic `ScanDocumentsFunc` fallback for `< 3`-rune or JSON-escaped queries).
- **10,000 entities / relations**: TreeDB is **1.62× faster** on bulk populate (`1.31 s` vs `2.12 s`), **6.0× faster** on incremental `add_observations` p50 (`4.52 ms` vs `27.08 ms`), **34.9× faster** on `search_nodes` p50 (`0.56 ms` vs `19.57 ms`), and **168× faster** on `open_nodes` p50 (`0.11 ms` vs `18.53 ms`), using **1.13× less RSS** (`250.2` vs `282.5 MiB`) with `PASS` correctness (vs `FAIL` on the official server).
- **25,000 entities / relations**: TreeDB is **2.25× faster** on bulk ingest (`4.65 s` vs `10.47 s`), **13.0× faster** on crash-durable `add_observations` p50 (`5.64 ms` vs `73.10 ms`), **61.1× faster** on `search_nodes` p50 (`0.84 ms` vs `51.36 ms`), and **375× faster** on `open_nodes` p50 (`0.12 ms` vs `45.02 ms`), using **1.34× less RSS** (`233.2` vs `312.6 MiB`) with `PASS` correctness (vs `FAIL` on the official server).
- **100,000 entities / relations**: TreeDB is **9.03× faster** on bulk ingest (`13.54 s` vs `122.28 s`), **43.9× faster** on `add_observations` p50 (`6.16 ms` vs `270.63 ms`), **75.5× faster** on `search_nodes` p50 (`2.27 ms` vs `171.30 ms`), and **1,383× faster** on `open_nodes` p50 (`0.12 ms` vs `165.99 ms`), using **1.82× less RSS** (`316.4` vs `575.8 MiB`) with `PASS` correctness (vs `FAIL` on the official server, so read-latency ratios do not compare equivalent passing outputs). After offline `db compact --maintain` (`9.80 s`), TreeDB's indexed, crash-durable database shrinks **11.2×** (`217.83 → 19.43 MiB`) — **1.56× smaller** than the official server's unindexed `30.34 MiB` JSONL file.
- **250,000 → 1,000,000 entities / relations**: The official JSON-file server times out (`>240s`) at 250k entities. TreeDB completes 250k in `39.31 s` (`392.5 MiB` RSS; **`40.80 MiB`** compacted in `26.61 s`, **10.7× smaller**) and scales to **1,000,000 entities + 1,000,000 relations** in `144.93 s` (`547.1 MiB` RSS; **`238.61 MiB`** compacted in `26.44 s`, **5.4× smaller**), keeping `open_nodes` flat at `0.12 / 0.14 ms` and `add_observations` p50 at `8.60 ms` (`PASS 50/50, 50/50`).
- **Storage & write-tail tradeoffs**: Immediately after heavy write workloads, TreeDB's uncompacted on-disk footprint is substantially larger than a plain JSON file (`32.06 MiB` at 1k, `217.83 MiB` at 100k, `1,281.98 MiB` at 1M) due to persistent B-tree indexes, secondary edge indexes (`src_entity`), native trigram inverted indexes (`sm_trigrams`), Command WAL segments, and append-only value/leaf logs. Offline `treedb-repo-mcp db compact` reclaims `5.4×–11.2×` of that space (`4.79 MiB` at 1k, `19.43 MiB` at 100k, `40.80 MiB` at 250k, `238.61 MiB` at 1M) in `0.57–26.61 s`. At 250k–1M entities, `add_observations` p95 rises to `53.20 ms` / `284.97 ms` while p50 remains `6.62 ms` / `8.60 ms` (this capture does not record server-side flush or checkpoint telemetry, so the tail latency is not attributed to a specific background phase).
