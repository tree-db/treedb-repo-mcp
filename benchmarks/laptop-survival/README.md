# 2-Tier Memory-Cap Survival & Scaling Benchmark (`4 GiB` Laptop vs. `24 GiB` Workstation, No Swap)

Bare-metal Linux NVMe survival and scaling benchmark comparing **`treedb-repo-mcp` `v0.9.0`** (`ae30014`, 100% native TreeDB, zero sidecar indexes) against **`colbymchenry/codegraph` `v1.6.7`** (Rust + SQLite), **`justrach/codedb` `v0.2.5864`** (Zig), and **`XERJ` `v1.0.0-rc.105`** (lexical mode, no AST call graph) on two mega-monorepos:

- **`kubernetes/kubernetes`** (`32,101` tracked files, commit `4738781f`)
- **`torvalds/linux`** (`97,390` tracked files, commit `19cc08c1a`)

Every indexing run is strictly bounded by Linux cgroup v2 with **swap disabled**:

```sh
systemd-run --user --scope --quiet -p MemoryMax=<TIER> -p MemorySwapMax=0
```

across two tiers:
1. **`4 GiB` Laptop Cap** (`MemoryMax=4G, MemorySwapMax=0`) — models a real developer laptop where a code-indexing daemon cannot consume the whole machine.
2. **`24 GiB` Workstation Cap** (`MemoryMax=24G, MemorySwapMax=0`) — lets memory-hungry engines finish (when they can) so true unconstrained peak memory, disk footprint, and warm query latencies can be measured fairly side by side.

Raw machine-readable output: [`results.json`](results.json) (recorded `2026-12-01T21:44:55Z` on `mikers-B560-DS3H-AC-Y1`, `Linux 6.8.0-138-generic x86_64`, `12` CPU cores, `--iters 10`, `--index-timeout 1800`, NVMe `/mnt/fast4tb`).

---

## Executive Summary

- **Under the `4 GiB` Laptop Cap (No Swap), TreeDB is the ONLY engine to survive (`2/2` corpora; `0/2` for CodeGraph, CodeDB, and XERJ):**
  - On **`kubernetes` (`32,101` files)**: TreeDB finishes in **`74.30 s`** using **`1,743.77 MiB`** cgroup peak (`1,022.40 MiB` private `RssAnon`), **`366.16 MiB`** compacted disk, and **`126.17 MiB`** steady daemon RSS. CodeGraph (`rc=137`, `87.22 s`) and CodeDB (`rc=137`, `5.82 s`) are OOM-killed at `4,096.0 MiB`; XERJ aborts (`rc=3`, `92.98 s`) at `4,096.07 MiB`.
  - On **`torvalds/linux` (`97,390` files)**: TreeDB finishes in **`895.31 s`** (including automatic end-of-sync `auto:compact`), keeping private heap (`RssAnon`) at **`3,586.02 MiB`** inside the `4,096 MiB` cgroup cap, **`2,433.20 MiB`** compacted disk, and **`93.97 MiB`** steady daemon RSS (`46.69 MiB` `RssAnon`). CodeGraph (`rc=137`, `185.05 s`), CodeDB (`rc=137`, `9.83 s`), and XERJ (`rc=-9`, `286.73 s`) are all OOM-killed at `4,096 MiB`.
- **Under the `24 GiB` Workstation Cap (No Swap), TreeDB leads in private heap (`RssAnon`), durable disk, steady daemon RSS, structural query latency, and live branch freshness:**
  - **`kubernetes` (`32,101` files)**: TreeDB uses **`984.92 MiB`** `RssAnon` (**`5.58×` lower** than CodeGraph `5,494.42 MiB`, **`6.83×` lower** than CodeDB `6,726.00 MiB`, **`5.33×` lower** than XERJ `5,246.74 MiB`) and **`1,762.48 MiB`** cgroup peak (**`4.34×` lower** than CodeGraph `7,642.03 MiB`, **`4.06×` lower** than CodeDB `7,154.00 MiB`). Durable disk is **`365.60 MiB`** (**`3.32×` smaller** than CodeGraph `1,214.20 MiB`, **`1.48×` smaller** than CodeDB `539.52 MiB`). Warm RPC hits **`0.11–0.28 ms`** on all 4 AST graph queries (**`21×–55×` faster** than CodeDB `5.0–6.0 ms` and **`375×–18,095×` faster** than CodeGraph `105–1,990.5 ms`).
  - **`torvalds/linux` (`97,390` files)**: TreeDB (`1,224.48 s`, `3,385.68 MiB` `RssAnon`, **`2,404.73 MiB`** disk, **`92.26 MiB`** daemon RSS) and CodeDB (`105.47 s`, `13,052.50 MiB` `RssAnon`, `3,531.16 MiB` disk) are the only two engines to finish. TreeDB uses **`3.86×` less private heap** (`3,385.68` vs `13,052.50 MiB`), **`1.47×` less disk** (`2,404.73` vs `3,531.16 MiB`), and **`18.5×–96×` faster** warm AST graph queries (`0.11–0.27 ms` vs `5.0–13.5 ms`). CodeGraph times out at `1,800.09 s` (`rc=124`, `17,873.77 MiB` cg peak, `5,129.00 MiB` partial disk); XERJ aborts (`rc=3`, `1,042.63 s`, `16,245.55 MiB` cg peak, `3,348.74 MiB` partial disk).
- **Live Unindexed Feature-Branch Freshness:** Across both tiers and both corpora, **only TreeDB passes** (`drift: false` in `12.02–34.32 ms` first query / `2.58–7.82 ms` cached overlay). Both CodeGraph and CodeDB return stale results until re-indexed.

---

## Tier 1: `4 GiB` Laptop Cap (`MemoryMax=4G, MemorySwapMax=0`)

### `kubernetes/kubernetes` (`32,101` tracked files, `4738781f`)

| Engine | Survived `4G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Steady Daemon RSS | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | **74.30 s** | **1,743.77 MiB** | **1,022.40 MiB** | **366.16 MiB** | **126.17 MiB** (`78.38` anon) | **PASS** (`29.70 ms` / `7.82 ms`) |
| **CodeGraph `v1.6.7`** | **NO (OOM `rc=137`)** | 87.22 s | 4,096.00 MiB | 3,980.67 MiB | 1,909.19 MiB *(partial)* | — | — |
| **CodeDB `v0.2.5864`** | **NO (OOM `rc=137`)** | 5.82 s | 4,096.00 MiB | 3,943.58 MiB | 309.57 MiB *(partial)* | — | — |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (`rc=3`)** | 92.98 s | 4,096.07 MiB | 3,008.15 MiB | 224.96 MiB *(partial)* | — | — |

### `torvalds/linux` (`97,390` tracked files, `19cc08c1a`)

| Engine | Survived `4G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Steady Daemon RSS | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | **895.31 s** *(incl. `auto:compact`)* | **4,096.04 MiB** *(reclaimable mmap)* | **3,586.02 MiB** | **2,433.20 MiB** | **93.97 MiB** (`46.69` anon) | **PASS** (`32.76 ms` / `2.62 ms`) |
| **CodeGraph `v1.6.7`** | **NO (OOM `rc=137`)** | 185.05 s | 4,096.00 MiB | 3,865.27 MiB | 4,580.79 MiB *(partial)* | — | — |
| **CodeDB `v0.2.5864`** | **NO (OOM `rc=137`)** | 9.83 s | 4,096.00 MiB | 3,802.26 MiB | 0.00 MiB *(partial)* | — | — |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (OOM `rc=-9`)** | 286.73 s | 4,096.07 MiB | 3,358.09 MiB | 469.76 MiB *(partial)* | — | — |

---

## Tier 2: `24 GiB` Workstation Cap (`MemoryMax=24G, MemorySwapMax=0`)

### `kubernetes/kubernetes` (`32,101` tracked files, `4738781f`)

| Engine | Survived `24G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Steady Daemon RSS | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | 72.08 s | **1,762.48 MiB** | **984.92 MiB** | **365.60 MiB** | **127.40 MiB** (`79.68` anon) | **PASS** (`12.02 ms` / `2.58 ms`) |
| **CodeGraph `v1.6.7`** | **YES** | 90.39 s | 7,642.03 MiB (`4.34×`) | 5,494.42 MiB (`5.58×`) | 1,214.20 MiB (`3.32×`) | CLI (`70–511 MiB`/call) | **FAIL** (`107.0 ms`, stale) |
| **CodeDB `v0.2.5864`** | **YES** | **11.03 s** | 7,154.00 MiB (`4.06×`) | 6,726.00 MiB (`6.83×`) | 539.52 MiB (`1.48×`) | CLI + `cli-daemon` | **FAIL** (`10,431 ms`, stale) |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (`rc=3`)** | 90.55 s | 6,779.45 MiB (`3.85×`) | 5,246.74 MiB (`5.33×`) | 237.54 MiB *(partial)* | — | — |

### `torvalds/linux` (`97,390` tracked files, `19cc08c1a`)

| Engine | Survived `24G`? | Cold Index | Cgroup Peak (`memory.peak`) | Private Heap (`RssAnon`) | Durable Disk | Steady Daemon RSS | Live Freshness |
| --- | :---: | ---: | ---: | ---: | ---: | ---: | :---: |
| **TreeDB `v0.9.0` (native)** | **YES** | 1,224.48 s *(incl. `auto:compact`)* | **9,222.84 MiB** | **3,385.68 MiB** | **2,404.73 MiB** | **92.26 MiB** (`47.21` anon) | **PASS** (`34.32 ms` / `2.61 ms`) |
| **CodeGraph `v1.6.7`** | **NO (Timeout `rc=124`)** | >1,800.09 s | 17,873.77 MiB (`1.94×`) | 16,015.36 MiB (`4.73×`) | 5,129.00 MiB *(partial)* | — | — |
| **CodeDB `v0.2.5864`** | **YES** | **105.47 s** | 13,216.58 MiB (`1.43×`) | 13,052.50 MiB (`3.86×`) | 3,531.16 MiB (`1.47×`) | CLI + `cli-daemon` | **FAIL** (`988 ms`, stale) |
| **XERJ `v1.0.0-rc.105`** *(lexical)* | **NO (`rc=3`)** | 1,042.63 s | 16,245.55 MiB (`1.76×`) | 13,551.86 MiB (`4.00×`) | 3,348.74 MiB *(partial)* | — | — |

---

## Warm Query Latency (`p50 ms`, `--iters 10`)

### `kubernetes/kubernetes` (`32,101` files)

| Query | TreeDB Warm RPC (`4G` / `24G`) | TreeDB Thin C CLI (`4G` / `24G`, `1.5–1.6 MiB` RSS) | CodeDB `v0.2.5864` (`24G` only) | CodeGraph `v1.6.7` (`24G` only) |
| --- | ---: | ---: | ---: | ---: |
| `symbol` (`NewSharedIndexInformer`) | **0.48 ms** / **0.15 ms** | 4.0 ms / **1.0 ms** | 5.0 ms | 120.5 ms |
| `callers` | **0.34 ms** / **0.13 ms** | 3.5 ms / **1.0 ms** | 6.0 ms | 106.0 ms |
| `impact` / `explain` | **0.69 ms** / **0.28 ms** | 5.5 ms / **1.0 ms** | 6.0 ms | 105.0 ms |
| `callpath` (`NewSharedIndexInformer -> NewSharedIndexInformerWithOptions`) | **0.47 ms** / **0.11 ms** | 4.0 ms / **1.0 ms** | 6.0 ms | 1,990.5 ms |
| `search` (`NewSharedIndexInformerWithOptions`) | 20.19 ms / 10.85 ms | 22.0 ms / 12.0 ms | **5.0 ms** | 100.5 ms |

### `torvalds/linux` (`97,390` files)

| Query | TreeDB Warm RPC (`4G` / `24G`) | TreeDB Thin C CLI (`4G` / `24G`, `1.5 MiB` RSS) | CodeDB `v0.2.5864` (`24G` only) | CodeGraph `v1.6.7` (`24G`) |
| --- | ---: | ---: | ---: | ---: |
| `symbol` (`vfs_read`) | **0.18 ms** / **0.15 ms** | **1.0 ms** / **1.0 ms** | 6.0 ms | *Timed out* |
| `callers` | **0.12 ms** / **0.11 ms** | **1.0 ms** / **1.0 ms** | 5.0 ms | *Timed out* |
| `impact` / `explain` | **0.26 ms** / **0.27 ms** | **1.0 ms** / **1.0 ms** | 5.0 ms | *Timed out* |
| `callpath` (`ksys_read -> vfs_read`) | **0.15 ms** / **0.14 ms** | **1.0 ms** / **1.0 ms** | 13.5 ms | *Timed out* |
| `search` (`EXPORT_SYMBOL(vfs_read)`) | 7.46 ms / 7.43 ms | 8.0 ms / 8.0 ms | **5.0 ms** | *Timed out* |

---

## Memory Accounting Notes (`memory.peak` vs. `RssAnon` vs. `RssFile` / `ru_maxrss`)

Because TreeDB uses memory-mapped (`mmap`) B-tree pages and value-log segments while CodeGraph, CodeDB, and XERJ hold large private heap structures, we record **all four** Linux memory counters in `results.json`:

1. **`cgroup_peak_mib` (`memory.peak`)**: The exact kernel-enforced cgroup v2 peak across anonymous heap + file page cache + kernel slabs. Under `MemoryMax=4G, MemorySwapMax=0`, any process whose non-reclaimable memory exceeds `4,096 MiB` is immediately OOM-killed (`rc=137` / `rc=-9`).
2. **`proc_peaks_mib.rss_anon_mib` (`/proc/<pid>/status` `RssAnon`)**: True non-reclaimable private heap. On `torvalds/linux`, TreeDB's `RssAnon` stays at **`3,586.02 MiB`** (`4G`) and **`3,385.68 MiB`** (`24G`), compared to CodeDB's **`13,052.50 MiB`** (`3.86×`), XERJ's **`13,551.86 MiB`** (`4.00×`), and CodeGraph's **`16,015.36 MiB`** (`4.73×`).
3. **`proc_peaks_mib.rss_file_mib` & `vm_hwm_mib` / `ru_maxrss_mib`**: On Linux, `RssFile` and `VmHWM` (`ru_maxrss`) count clean, kernel-reclaimable `mmap` file PTEs across the process address space (e.g., `7,431.85 MiB` `RssFile` / `8,974.36 MiB` `VmHWM` on `4G` `linux` and `23,546.14 MiB` `RssFile` / `25,150.79 MiB` `VmHWM` on `24G` `linux` during `auto:compact` when the kernel has free RAM). These pages are transparently evicted by the kernel under memory pressure, which is why TreeDB completes cleanly inside `MemoryMax=4G, MemorySwapMax=0` with zero OOMs while the other three engines die.
4. **Automatic End-of-Sync Compaction (`auto:compact`)**: On large repos where `leaf_vlog` exceeds `256 MiB` and `2×` `value_vlog`, `treedb-repo-mcp` automatically runs `CompactStorage` once at end of sync, bringing `kubernetes` to `365.6–366.2 MiB` and `torvalds/linux` to `2,404.7–2,433.2 MiB` (`2.45×` smaller than uncompacted `5,953 MiB`) with zero manual tuning.

## Honest Caveats

- **Cold Index Speed on `24 GiB` Workstation**: When given enough RAM (`>= 14 GiB`), **CodeDB `v0.2.5864`** (Zig) is the fastest cold indexer (`11.03 s` on `kubernetes`, `105.47 s` on `torvalds/linux`) and has the fastest warm exact-phrase search (`5.0 ms` vs. TreeDB's `7.43–10.85 ms` warm RPC), at the cost of `3.86×–6.83×` higher private heap (`RssAnon`), `1.47×–1.48×` larger disk, `18.5×–96×` slower structural AST queries, OOM-kills under `4 GiB`, and no live unindexed branch freshness.
- **XERJ `v1.0.0-rc.105` Scope & Failures**: XERJ is a lexical/BM25+vector search engine without an AST call graph (`callers`, `impact`, `callpath` are `N/A`). On `kubernetes` (`4G` and `24G`) and `torvalds/linux` (`24G`), `xerj autoindex --yes` exited with status `3` during cold indexing (`6,779.45 MiB` and `16,245.55 MiB` cgroup peaks); on `4G` `linux`, it was OOM-killed (`rc=-9`) at `4,096.07 MiB`.

## Reproduction

```sh
python3 -u benchmarks/laptop-survival/run_laptop_survival.py \
  --treedb-bin /path/to/treedb-repo-mcp \
  --treedb-cli-bin /path/to/treedb-cli \
  --codegraph-bin /path/to/codegraph \
  --codedb-bin /path/to/codedb \
  --xerj-bin /path/to/xerj \
  --k8s-src /path/to/kubernetes \
  --linux-src /path/to/linux \
  --work-dir /mnt/fast4tb/bench_survival \
  --out benchmarks/laptop-survival/results.json \
  --mem-limits 4G,24G \
  --iters 10 \
  --index-timeout 1800
```
