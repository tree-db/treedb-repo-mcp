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

Captured on idle `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X) at `snissn/treedb-repo-mcp@6a62d934` (`snissn/gomap@caefd342`), comparing TreeDB (`--compat=server-memory`) against `@modelcontextprotocol/server-memory` `v2.2.2` (`--batch-size 250 --ops 50 --scale-timeout 240 --compact-mode auto` for `1k–250k`; `--batch-size 1000 --skip-official --compact-mode auto` with an increased `--scale-timeout` above the 90s default for `1,000,000`). With `--compact-mode auto`, the harness runs `treedb-repo-mcp db compact --maintain` for `<=250k` scales and storage-only `treedb-repo-mcp db compact` at `1,000,000`. Note: the official reference server returned `FAIL` on the harness `search_nodes`/`open_nodes` correctness checks at every completed scale (`1k–100k`), so latency comparisons against it compare TreeDB's `PASS` runs against `FAIL` official-server runs rather than equivalent verified outputs (per-scale official hit counts were not retained in this summary).

| Scale (Entities / Rels) | Server | Bulk Populate | add_observations p50 / p95 | search_nodes p50 / p95 | open_nodes p50 / p95 | RSS (MiB) | Disk Uncompacted (MiB)¹ | Disk WAL-Excl (MiB)¹ | Disk Compacted (MiB)² | Compact Time | Correctness |
|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|
| 1,000 | TreeDB (`--compat=server-memory`) | 0.16 s | 8.24 / 12.97 ms | **0.53 / 0.84 ms** | **0.11 / 0.13 ms** | **199.6** | 32.06 | 28.05 | **4.80** | 1.18 s | PASS |
| 1,000 | `@modelcontextprotocol/server-memory` v2.2.2 | **0.14 s** | 2.74 / 3.91 ms | 1.80 / 2.20 ms | 1.66 / 1.87 ms | 216.8 | 0.30 | 0.30 | — | — | FAIL |
| 10,000 | TreeDB (`--compat=server-memory`) | **1.29 s** | **8.16 / 16.05 ms** | **0.42 / 0.86 ms** | **0.10 / 0.12 ms** | **222.2** | 37.29 | 33.29 | **6.04** | 1.45 s | PASS |
| 10,000 | `@modelcontextprotocol/server-memory` v2.2.2 | 2.03 s | 26.52 / 30.18 ms | 17.65 / 27.17 ms | 16.68 / 22.99 ms | 300.1 | 3.03 | 3.03 | — | — | FAIL |
| 25,000 | TreeDB (`--compat=server-memory`) | **3.26 s** | **5.35 / 12.90 ms** | **0.82 / 1.11 ms** | **0.11 / 0.18 ms** | **264.7** | 80.28 | 68.27 | **8.33** | 2.47 s | PASS |
| 25,000 | `@modelcontextprotocol/server-memory` v2.2.2 | 9.28 s | 71.05 / 122.42 ms | 44.93 / 47.08 ms | 42.50 / 44.51 ms | 332.7 | 7.58 | 7.58 | — | — | FAIL |
| 100,000 | TreeDB (`--compat=server-memory`) | **12.86 s** | **5.91 / 20.97 ms** | **2.20 / 3.12 ms** | **0.12 / 0.21 ms** | **337.4** | 221.83 | 193.80 | **19.43** | 8.96 s | PASS |
| 100,000 | `@modelcontextprotocol/server-memory` v2.2.2 | 123.01 s | 275.60 / 324.19 ms | 173.44 / 208.10 ms | 163.28 / 195.58 ms | 607.9 | 30.34 | 30.34 | — | — | FAIL |
| 250,000 | TreeDB (`--compat=server-memory`) | **37.13 s** | **6.47 / 30.16 ms** | **4.29 / 5.25 ms** | **0.11 / 0.12 ms** | **424.7** | 444.08 | 384.01 | **40.83** | 24.77 s | PASS |
| 250,000 | `@modelcontextprotocol/server-memory` v2.2.2 | TIMEOUT (>240s) | — | — | — | — | — | — | — | — | — |
| 1,000,000 (`--batch-size 1000 --skip-official`) | TreeDB (`--compat=server-memory`) | **146.57 s** | **7.97 / 81.44 ms** | **20.58 / 38.50 ms** | **0.12 / 0.22 ms** | **532.0** | 1,278.03 | 1,089.96 | **238.62** | 24.34 s | PASS (50/50, 50/50) |

<sub>¹ Disk Uncompacted is total `--data-dir` size immediately after the workload (including Command WAL segments and uncompacted value/leaf logs); Disk WAL-Excl excludes WAL files. Official server disk is the plain JSONL file size.</sub><br>
<sub>² Disk Compacted and Compact Time reflect offline `treedb-repo-mcp db compact` via `--compact-mode auto` (`--maintain` for `1k–250k`; storage-only for `1,000,000`).</sub>

### Key Takeaways & Honest Tradeoffs

- **100% TreeDB-native (zero Go-heap sidecar indexes):** All entity, edge, and search operations run directly against TreeDB's right-sized bounded caches (`LeafPageReadCacheEntries=4096`, `GroupedFrameCacheMaxBytes=16 MiB`) with crash-durable `ProfileCommandWALDurable` (`SyncForStandaloneWriteConcern`) writes, lean `--compat=server-memory` schema (`agent_memories` + `memory_edges` only, `namespace` + `sm_trigrams`), batched existence checks, and native TreeDB `TextAnalyzerTrigram` (`sm_trigrams`) `text_v2` posting-block pruning + exact case-insensitive substring verification (with automatic `ScanDocumentsFunc` fallback for `< 3`-rune or JSON-escaped queries).
- **10,000 entities / relations**: TreeDB is **1.57× faster** on bulk populate (`1.29 s` vs `2.03 s`), **3.3× faster** on incremental `add_observations` p50 (`8.16 ms` vs `26.52 ms`), **42.0× faster** on `search_nodes` p50 (`0.42 ms` vs `17.65 ms`), and **167× faster** on `open_nodes` p50 (`0.10 ms` vs `16.68 ms`), using **1.35× less RSS** (`222.2` vs `300.1 MiB`) with `PASS` correctness (vs `FAIL` on the official server).
- **25,000 entities / relations**: TreeDB is **2.85× faster** on bulk ingest (`3.26 s` vs `9.28 s`), **13.3× faster** on crash-durable `add_observations` p50 (`5.35 ms` vs `71.05 ms`), **54.8× faster** on `search_nodes` p50 (`0.82 ms` vs `44.93 ms`), and **386× faster** on `open_nodes` p50 (`0.11 ms` vs `42.50 ms`), using **1.26× less RSS** (`264.7` vs `332.7 MiB`) with `PASS` correctness (vs `FAIL` on the official server).
- **100,000 entities / relations**: TreeDB is **9.57× faster** on bulk ingest (`12.86 s` vs `123.01 s`), **46.6× faster** on `add_observations` p50 (`5.91 ms` vs `275.60 ms`), **78.8× faster** on `search_nodes` p50 (`2.20 ms` vs `173.44 ms`), and **1,361× faster** on `open_nodes` p50 (`0.12 ms` vs `163.28 ms`), using **1.80× less RSS** (`337.4` vs `607.9 MiB`) with `PASS` correctness (vs `FAIL` on the official server, so read-latency ratios do not compare equivalent passing outputs). After offline `db compact --maintain` (`8.96 s`), TreeDB's indexed, crash-durable database shrinks **11.4×** (`221.83 → 19.43 MiB`) — **1.56× smaller** than the official server's unindexed `30.34 MiB` JSONL file.
- **250,000 → 1,000,000 entities / relations**: The official JSON-file server times out (`>240s`) at 250k entities. TreeDB completes 250k in `37.13 s` (`424.7 MiB` RSS; **`40.83 MiB`** compacted in `24.77 s`, **10.9× smaller**) and scales to **1,000,000 entities + 1,000,000 relations** in `146.57 s` (`532.0 MiB` RSS; **`238.62 MiB`** compacted in `24.34 s`, **5.4× smaller**), keeping `open_nodes` flat at `0.12 / 0.22 ms` and `add_observations` p50 at `7.97 ms` (`PASS 50/50, 50/50`).
- **Storage & write-tail tradeoffs**: Immediately after heavy write workloads, TreeDB's uncompacted on-disk footprint is substantially larger than a plain JSON file (`32.06 MiB` at 1k, `221.83 MiB` at 100k, `1,278.03 MiB` at 1M) due to persistent B-tree indexes, secondary edge indexes (`src_entity`), native trigram inverted indexes (`sm_trigrams`), Command WAL segments, and append-only value/leaf logs. Offline `treedb-repo-mcp db compact` reclaims `5.4×–11.4×` of that space (`4.80 MiB` at 1k, `19.43 MiB` at 100k, `40.83 MiB` at 250k, `238.62 MiB` at 1M) in `1.18–24.77 s`. At 250k–1M entities, `add_observations` p95 rises to `30.16 ms` / `81.44 ms` while p50 remains `6.47 ms` / `7.97 ms` (this capture does not record server-side flush or checkpoint telemetry, so the tail latency is not attributed to a specific background phase).
