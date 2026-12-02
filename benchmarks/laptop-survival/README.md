# 2-Tier Memory-Cap Survival & Scaling Benchmark (`4 GiB` Laptop vs. `24 GiB` Workstation, No Swap)

Bare-metal Linux NVMe survival and scaling benchmark comparing five local code-search / code-graph engines on two mega-monorepos:
- **`treedb-repo-mcp` `v0.9.0`** (`ae30014`, 100% native TreeDB, zero sidecar indexes)
- **`colbymchenry/codegraph` `v1.6.7`** (Rust + SQLite)
- **`justrach/codedb` `v0.2.5864`** (Zig)
- **`XERJ` `v1.0.0-rc.105`** (lexical mode, no AST call graph)
- **`DeusData/codebase-memory-mcp` `v0.12.1`** (C + SQLite WAL, measured with full cgroup v2 containment across its detached worker daemon)

Corpora:
- **`kubernetes/kubernetes`** (`32,101` tracked files, commit `4738781f`)
- **`torvalds/linux`** (`97,390` tracked files, commit `19cc08c1a`)

Every indexing run is strictly bounded by Linux cgroup v2 with **swap disabled**:

```sh
systemd-run --user --scope --quiet -p MemoryMax=<TIER> -p MemorySwapMax=0
```

across two tiers:
1. **`4 GiB` Laptop Cap** (`MemoryMax=4G, MemorySwapMax=0`) — models a real developer laptop where a code-indexing daemon cannot consume the whole machine.
2. **`24 GiB` Workstation Cap** (`MemoryMax=24G, MemorySwapMax=0`) — lets memory-hungry engines finish (when they can) so true unconstrained peak memory, disk footprint, and warm query latencies can be measured fairly side by side.

Raw machine-readable output: [`results.json`](results.json) (recorded on `mikers-B560-DS3H-AC-Y1`, `Linux 6.8.0-138-generic x86_64`, `12` CPU cores, `--iters 10`, `--index-timeout 1800`, NVMe `/mnt/fast4tb`; `codebase-memory-mcp 0.12.1` merged incrementally via `--engines codebase_memory --merge-into` on the exact same pinned commits without re-running the other 4 engines).

---

## Executive Summary

- **Under the `4 GiB` Laptop Cap (No Swap), TreeDB is the ONLY engine out of ALL FIVE to survive `2/2` corpora (and the ONLY engine to survive `torvalds/linux` `97,390` files):**
  - On **`kubernetes` (`32,101` files)**: **TreeDB** finishes in `74.30 s` using **`1,743.77 MiB`** cgroup peak (`1,022.40 MiB` private `RssAnon`), **`366.16 MiB`** compacted disk, and **`126.17 MiB`** steady daemon RSS. **`codebase-memory-mcp`** also survives `4G` Kubernetes in **`39.36 s`** (`1.89×` faster index), but uses **`1.83×` more cgroup RAM** (`3,191.63 MiB`, `2,899.38 MiB` `RssAnon`) and **`3.17×` more disk** (`1,159.96 MiB`), with `114×–677×` slower warm RPC structural queries (`54.9–318.1 ms` vs. TreeDB's `0.34–0.69 ms`). CodeGraph (`rc=137`, `87.22 s`) and CodeDB (`rc=137`, `5.82 s`) are OOM-killed at `4,096.0 MiB`; XERJ aborts (`rc=3`, `92.98 s`) at `4,096.07 MiB`.
  - On **`torvalds/linux` (`97,390` files)**: **TreeDB** finishes cleanly in `895.31 s` (including automatic end-of-sync `auto:compact`), keeping private heap (`RssAnon`) at **`3,586.02 MiB`** inside the `4,096 MiB` cgroup cap, **`2,433.20 MiB`** compacted disk, and **`93.97 MiB`** steady daemon RSS. **All four competitors fail / OOM-kill**: `codebase-memory-mcp` (`rc=1`, OOM at **`9.71 s`**, `4,096.0 MiB` cgroup peak, `3,882.8 MiB` `RssAnon`), CodeDB (`rc=137`, `9.83 s`), CodeGraph (`rc=137`, `185.05 s`), and XERJ (`rc=-9`, `286.73 s`).
- **Under the `24 GiB` Workstation Cap (No Swap), TreeDB leads in private heap (`RssAnon`), durable disk, steady daemon RSS, structural query latency, and live branch freshness:**
  - **`kubernetes` (`32,101` files)**: TreeDB uses **`984.92 MiB`** `RssAnon` (**`2.92×` lower** than `codebase-memory-mcp` `2,877.24 MiB`, **`5.58×` lower** than CodeGraph, **`6.83×` lower** than CodeDB) and **`365.60 MiB`** disk (**`3.17×` smaller** than `codebase-memory-mcp` `1,160.77 MiB`, **`3.32×` smaller** than CodeGraph, **`1.48×` smaller** than CodeDB).
  - **`torvalds/linux` (`97,390` files)**: TreeDB (`3,385.68 MiB` `RssAnon`, `9,222.84 MiB` cgroup peak, **`2,404.73 MiB`** disk, **`92.26 MiB`** daemon RSS) uses **`3.86×` less private heap** than CodeDB (`13,052.50 MiB`) and **`5.64×` less private heap** than `codebase-memory-mcp` (`19,101.93 MiB` `RssAnon`, **`23,323.74 MiB`** cgroup peak — barely under `24 GiB`), **`5.65×` less disk** than `codebase-memory-mcp` (**`13,578.14 MiB` / `13.26 GiB`**), and **`7,231×–38,386×` faster** warm AST graph queries (`0.14–0.15 ms` vs. `codebase-memory-mcp`'s `1,084.7–5,374.0 ms`). CodeGraph times out at `1,800.09 s`; XERJ aborts (`rc=3`).
- **Live Unindexed Feature-Branch Freshness:** Across all 5 engines, both tiers, and both corpora, **only TreeDB passes** (`drift: false` in `12.02–34.32 ms` first query / `2.58–7.82 ms` cached overlay).

---

## Tier 1: `4 GiB` Laptop Cap (`MemoryMax=4G, MemorySwapMax=0`)

### `kubernetes/kubernetes` (`32,101` tracked files, `4738781f`)

| Engine | Survived `4G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Steady Daemon RSS | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | 74.30 s | **1,743.77 MiB** | **1,022.40 MiB** | **366.16 MiB** | **126.17 MiB** (`78.38` anon) | **PASS** (`29.70 ms` / `7.82 ms`) |
| **`codebase-memory-mcp` `v0.12.1`** | **YES** | **39.36 s** | 3,191.63 MiB (`1.83×`) | 2,899.38 MiB (`2.84×`) | 1,159.96 MiB (`3.17×`) | 14.95 MiB\* | **FAIL** (stale) |
| **CodeGraph `v1.6.7`** | **NO (OOM `rc=137`)** | 87.22 s | 4,096.00 MiB | 3,980.67 MiB | 1,909.19 MiB *(partial)* | — | — |
| **CodeDB `v0.2.5864`** | **NO (OOM `rc=137`)** | 5.82 s | 4,096.00 MiB | 3,943.58 MiB | 309.57 MiB *(partial)* | — | — |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (`rc=3`)** | 92.98 s | 4,096.07 MiB | 3,008.15 MiB | 224.96 MiB *(partial)* | — | — |

### `torvalds/linux` (`97,390` tracked files, `19cc08c1a`)

| Engine | Survived `4G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Steady Daemon RSS | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | **895.31 s** *(incl. `auto:compact`)* | **4,096.04 MiB** *(reclaimable mmap)* | **3,586.02 MiB** | **2,433.20 MiB** | **93.97 MiB** (`46.69` anon) | **PASS** (`32.76 ms` / `2.62 ms`) |
| **`codebase-memory-mcp` `v0.12.1`** | **NO (OOM `rc=1`)** | 9.71 s | 4,096.00 MiB | 3,882.75 MiB | 2.03 MiB *(partial)* | — | — |
| **CodeGraph `v1.6.7`** | **NO (OOM `rc=137`)** | 185.05 s | 4,096.00 MiB | 3,865.27 MiB | 4,580.79 MiB *(partial)* | — | — |
| **CodeDB `v0.2.5864`** | **NO (OOM `rc=137`)** | 9.83 s | 4,096.00 MiB | 3,802.26 MiB | 0.00 MiB *(partial)* | — | — |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (OOM `rc=-9`)** | 286.73 s | 4,096.07 MiB | 3,358.09 MiB | 469.76 MiB *(partial)* | — | — |

---

## Tier 2: `24 GiB` Workstation Cap (`MemoryMax=24G, MemorySwapMax=0`)

### `kubernetes/kubernetes` (`32,101` tracked files, `4738781f`)

| Engine | Survived `24G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | 72.08 s | **1,762.48 MiB** | **984.92 MiB** | **365.60 MiB** | **PASS** (`12.02 ms` / `2.58 ms`) |
| **`codebase-memory-mcp` `v0.12.1`** | **YES** | 39.34 s | 3,169.27 MiB (`1.80×`) | 2,877.24 MiB (`2.92×`) | 1,160.77 MiB (`3.17×`) | **FAIL** (stale) |
| **CodeGraph `v1.6.7`** | **YES** | 90.39 s | 7,642.03 MiB (`4.34×`) | 5,494.42 MiB (`5.58×`) | 1,214.20 MiB (`3.32×`) | **FAIL** (stale) |
| **CodeDB `v0.2.5864`** | **YES** | **11.03 s** | 7,154.00 MiB (`4.06×`) | 6,726.00 MiB (`6.83×`) | 539.52 MiB (`1.48×`) | **FAIL** (stale) |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (`rc=3`)** | 90.55 s | 6,779.45 MiB (`3.85×`) | 5,246.74 MiB (`5.33×`) | 237.54 MiB *(partial)* | — |

### `torvalds/linux` (`97,390` tracked files, `19cc08c1a`)

| Engine | Survived `24G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | 1,224.48 s *(incl. `auto:compact`)* | **9,222.84 MiB** | **3,385.68 MiB** | **2,404.73 MiB** | **PASS** (`34.32 ms` / `2.61 ms`) |
| **CodeDB `v0.2.5864`** | **YES** | **105.47 s** | 13,216.58 MiB (`1.43×`) | 13,052.50 MiB (`3.86×`) | 3,531.16 MiB (`1.47×`) | **FAIL** (stale) |
| **`codebase-memory-mcp` `v0.12.1`** | **YES** | 646.39 s | 23,323.74 MiB (`2.53×`) | 19,101.93 MiB (`5.64×`) | 13,578.14 MiB (`5.65×`, `13.26 GiB`) | **FAIL** (stale) |
| **CodeGraph `v1.6.7`** | **NO (Timeout `rc=124`)** | >1,800.09 s | 17,873.77 MiB (`1.94×`) | 16,015.36 MiB (`4.73×`) | 5,129.00 MiB *(partial)* | — |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (`rc=3`)** | 1,042.63 s | 16,245.55 MiB (`1.76×`) | 13,551.86 MiB (`4.00×`) | 3,348.74 MiB *(partial)* | — |

---

## Warm Query Latency (`p50 ms`, `--iters 10`)

### `kubernetes/kubernetes` (`32,101` files)

| Query | TreeDB Warm RPC (`4G` / `24G`) | TreeDB Thin C CLI (`4G` / `24G`) | CodeDB `v0.2.5864` (`24G` only) | `codebase-memory-mcp` `v0.12.1` MCP RPC (`4G` / `24G`) | CodeGraph `v1.6.7` (`24G` only) |
| --- | ---: | ---: | ---: | ---: | ---: |
| `symbol` (`NewSharedIndexInformer`) | **0.48 ms** / **0.15 ms** | 4.0 ms / **1.0 ms** | 5.0 ms | 54.93 ms / 54.90 ms | 120.5 ms |
| `callers` | **0.34 ms** / **0.13 ms** | 3.5 ms / **1.0 ms** | 6.0 ms | 11.55 ms / 11.45 ms | 106.0 ms |
| `impact` / `explain` | **0.69 ms** / **0.28 ms** | 5.5 ms / **1.0 ms** | 6.0 ms | 11.66 ms / 11.70 ms | 105.0 ms |
| `callpath` | **0.47 ms** / **0.11 ms** | 4.0 ms / **1.0 ms** | 6.0 ms | 318.09 ms / 321.12 ms | 1,990.5 ms |
| `search` | 20.19 ms / 10.85 ms | 22.0 ms / 12.0 ms | **5.0 ms** | 323.27 ms / 330.17 ms | 100.5 ms |

### `torvalds/linux` (`97,390` files)

| Query | TreeDB Warm RPC (`4G` / `24G`) | TreeDB Thin C CLI (`4G` / `24G`) | CodeDB `v0.2.5864` (`24G` only) | `codebase-memory-mcp` `v0.12.1` MCP RPC (`24G` only) | CodeGraph `v1.6.7` (`24G`) |
| --- | ---: | ---: | ---: | ---: | ---: |
| `symbol` (`vfs_read`) | **0.18 ms** / **0.15 ms** | **1.0 ms** / **1.0 ms** | 6.0 ms | 1,084.66 ms | *Timed out* |
| `callers` | **0.12 ms** / **0.11 ms** | **1.0 ms** / **1.0 ms** | 5.0 ms | 12.21 ms | *Timed out* |
| `impact` / `explain` | **0.26 ms** / **0.27 ms** | **1.0 ms** / **1.0 ms** | 5.0 ms | 12.49 ms | *Timed out* |
| `callpath` (`ksys_read -> vfs_read`) | **0.15 ms** / **0.14 ms** | **1.0 ms** / **1.0 ms** | 13.5 ms | 5,374.04 ms | *Timed out* |
| `search` (`EXPORT_SYMBOL(vfs_read)`) | 7.46 ms / 7.43 ms | 8.0 ms / 8.0 ms | **5.0 ms** | 2,775.86 ms | *Timed out* |

---

## Honest Caveats & Incremental Reproduction

- **Where competitors win:** On `24 GiB`, **CodeDB `v0.2.5864`** is the fastest cold indexer (`11.03 s` on `kubernetes`, `105.47 s` on `linux`) and fastest warm phrase search (`5.0 ms`). On `kubernetes`, **`codebase-memory-mcp v0.12.1`** survives `4 GiB` in `39.36 s` (`1.89×` faster than TreeDB's `74.30 s`) before OOM-killing in `9.71 s` on `4 GiB` Linux and requiring `23.3 GiB` cgroup peak / `13.26 GiB` disk / `1.1–5.4 s` queries on `24 GiB` Linux.
- **\*Detached worker accounting:** `codebase-memory-mcp` spawns a detached background worker; our cgroup v2 `memory.peak` and `cgroup.procs` polling captures the full worker RSS during indexing (`3,191.6 MiB` on `kubernetes`, `23,323.7 MiB` on `24G` `linux`).

```sh
# Incremental single-engine reproduction (preserves unselected engines in results.json):
python3 -u benchmarks/laptop-survival/run_laptop_survival.py \
  --engines codebase_memory \
  --codebase-memory-bin /path/to/codebase-memory-mcp \
  --merge-into benchmarks/laptop-survival/results.json \
  --k8s-src /path/to/kubernetes \
  --linux-src /path/to/linux \
  --mem-limits 4G,24G \
  --iters 10 \
  --out benchmarks/laptop-survival/results.json
```
