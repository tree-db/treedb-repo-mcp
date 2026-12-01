# Head-to-Head Benchmark: `treedb-repo-mcp` vs. CodeGraph (`v1.6.7`) vs. CodeDB (`v0.2.5864`)

Reproducible bare-metal Linux NVMe comparison on `mikers-B560-DS3H-AC-Y1` (Intel Core i5-11400F, 12 threads, Linux 6.8 `x86_64`, `15` measured iterations per query after warmup) comparing:

- **`treedb-repo-mcp`** (`0.9.0` at `cdbf5db`, pure Go `CGO_ENABLED=0`, persistent TreeDB COW B+Tree + packed v2 call graph + lazy CSR daemon cache + pointer-free lazy hot text/phrase cache + parallel `text_v2` position encoding)
  - Measured across **all four operating modes** transparently:
    1. **Warm RPC** (`/cli/query`, `/cli/graph` over persistent Unix socket — directly comparable to persistent MCP server / CodeDB's daemon-backed CLI)
    2. **Thin C CLI** (`treedb-cli`, zero-dependency POSIX C99 Unix-socket shim — `~1.5–1.6 MiB` client RSS, no Go runtime startup)
    3. **Warm Go CLI** (`treedb-repo-mcp query`/`graph` auto-proxying over the daemon Unix socket — `~21 MiB` client RSS)
    4. **Cold Direct** (`treedb-repo-mcp query`/`graph --direct`, opening TreeDB fresh per invocation)
- **CodeGraph** (`colbymchenry/codegraph` `v1.6.7`, Rust kernel + SQLite, bundled Node.js runtime)
- **CodeDB** (`justrach/codedb` `v0.2.5864`, pure Zig, startup in-memory index + background daemon)

Raw machine-readable output: [`results.json`](results.json) · Harness: [`run_compare.py`](run_compare.py).

---

## 1. Corpus 1 — Medium Go Repo (`snissn/treedb-repo-mcp`, `185` tracked files, `cdbf5db`)

| Metric | TreeDB Warm RPC | TreeDB Thin C CLI | TreeDB Warm Go CLI | TreeDB Cold `--direct` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **1.29 s** (`1.293 s`) | **1.29 s** | **1.29 s** | **1.29 s** | 3.31 s | **0.26 s** (`0.264 s`) | TreeDB **`2.56×` faster** than CodeGraph; CodeDB Zig fastest |
| **Index Disk (`du`)** | **9.63 MiB** | **9.63 MiB** | **9.63 MiB** | **9.63 MiB** | 17.97 MiB | 11.68 MiB | **TreeDB #1 smallest** (`1.87×` < CodeGraph, `1.21×` < CodeDB) |
| **Index Peak RSS** | 276.5 MiB | 276.5 MiB | 276.5 MiB | 276.5 MiB | 601.7 MiB | **81.8 MiB** | TreeDB `2.18×` lower than CodeGraph; daemon steady RSS `88.8 MiB` |
| **Symbol Lookup (`p50`)** | **0.12 ms** | 1.23 ms (`1.5 MiB`) | 15.31 ms (`21.0 MiB`) | 24.37 ms (`41.9 MiB`) | 180.10 ms (`79.4 MiB`) | 1.85 ms\* (`1.0 MiB`) | **TreeDB Warm RPC #1** (`15.4×` < CodeDB, `1,501×` < CodeGraph); Thin C CLI `1.50×` < CodeDB |
| **Callers (`p50`)** | **0.11 ms** | 1.20 ms (`1.6 MiB`) | 14.19 ms (`21.0 MiB`) | 34.21 ms (`46.6 MiB`) | 146.83 ms (`74.3 MiB`) | 2.21 ms\* | **TreeDB Warm RPC #1** (`20.1×` < CodeDB, `1,335×` < CodeGraph); Thin C CLI `1.84×` < CodeDB |
| **Blast Radius / Impact / Explain (`p50`)** | **0.18 ms** | 1.28 ms (`1.6 MiB`) | 6.44 ms (`21.1 MiB`) | 38.83 ms (`47.8 MiB`) | 141.15 ms (`75.1 MiB`) | 3.17 ms\* | **TreeDB Warm RPC #1** (`17.6×` < CodeDB, `784×` < CodeGraph); Thin C CLI `2.48×` < CodeDB |
| **Call Path `SearchUnified -> SearchCode` (`p50`)** | **0.42 ms** | 1.51 ms (`1.5 MiB`) | 6.38 ms (`21.2 MiB`) | 58.74 ms (`54.8 MiB`) | 398.36 ms (`188.2 MiB`) | 2.59 ms\* | **TreeDB Warm RPC #1** (`6.17×` < CodeDB, `948×` < CodeGraph); Thin C CLI `1.72×` < CodeDB |
| **Exact Phrase / Search (`p50`)** | **2.36 ms** | 3.52 ms (`1.5 MiB`) | 8.50 ms (`21.0 MiB`) | 39.11 ms (`50.6 MiB`) | 149.02 ms (`72.8 MiB`) | 3.58 ms\* | **TreeDB Warm RPC #1** (`1.52×` < CodeDB, `63.1×` < CodeGraph); Thin C CLI `1.02×` < CodeDB |
| **Unindexed Feature-Branch Freshness** | **PASS (`8.06 ms` 1st-query / `2.56 ms` cached, `drift: false`)** | **PASS (`9.04 ms`, `drift: false`)** | **PASS (`13.92 ms`, `drift: false`)** | **PASS (`30.14 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | **Only TreeDB finds new branch caller without re-indexing** |

> On `snissn/treedb-repo-mcp`, **both** TreeDB Warm RPC (`1.52×–20.1×` faster) **and** TreeDB Thin C CLI (`treedb-cli`, `1.20–3.52 ms` vs. `1.85–3.58 ms`) beat CodeDB across all 5 queries.

---

## 2. Corpus 2 — Large Systems Repo (`snissn/gomap`, `13,320` tracked files, `b016a56e`)

| Metric | TreeDB Warm RPC | TreeDB Thin C CLI | TreeDB Warm Go CLI | TreeDB Cold `--direct` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **19.00 s** (`18.995 s`) | **19.00 s** | **19.00 s** | **19.00 s** | 60.10 s | **7.36 s** (`7.362 s`) | TreeDB **`3.16×` faster** than CodeGraph; CodeDB Zig fastest |
| **Index Disk (`du`)** | **292.36 MiB** | **292.36 MiB** | **292.36 MiB** | **292.36 MiB** | 732.44 MiB | 705.48 MiB | **TreeDB #1 smallest** (`2.51×` < CodeGraph, `2.41×` < CodeDB) |
| **Index Peak RSS** | **1,202.7 MiB** | **1,202.7 MiB** | **1,202.7 MiB** | **1,202.7 MiB** | 4,396.0 MiB | 2,265.0 MiB | **TreeDB #1 lowest RSS** (`3.66×` < CodeGraph, `1.88×` < CodeDB); daemon steady `614.9 MiB` `VmRSS` (`770.3 MiB` `VmHWM`) |
| **Symbol Lookup (`p50`)** | **0.20 ms** | 1.26 ms (`1.5 MiB`) | 6.08 ms (`21.2 MiB`) | 15.12 ms (`44.1 MiB`) | 132.71 ms (`128.6 MiB`) | 1.00 ms\* | **TreeDB Warm RPC #1** (`5.0×` < CodeDB, `664×` < CodeGraph) |
| **Callers (`p50`)** | **0.11 ms** | **1.11 ms** (`1.6 MiB`) | 5.94 ms (`21.0 MiB`) | 30.28 ms (`57.2 MiB`) | 121.15 ms (`122.9 MiB`) | 1.17 ms\* | **TreeDB Warm RPC #1** (`10.6×` < CodeDB, `1,101×` < CodeGraph); Thin C CLI beats CodeDB (`1.11` vs. `1.17 ms`) |
| **Blast Radius / Impact / Explain (`p50`)** | 2.37 ms (`57.1 KB`) | 3.90 ms (`1.6 MiB`) | 9.33 ms (`66.0 KB`) | 350.95 ms (`179.5 MiB`, `66.0 KB`) | 147.74 ms (**1.43 MB** dump) | **1.45 ms\*** (`8.8 KB`) | TreeDB Warm RPC `62.3×` faster & `25.0×` smaller payload than CodeGraph |
| **Call Path `Open -> Checkpoint` (`p50`)** | 1.69 ms | 2.89 ms (`1.5 MiB`) | 7.90 ms (`20.9 MiB`) | 394.38 ms (`190.5 MiB`) | 1,321.37 ms (`544.3 MiB`) | **1.42 ms\*** | TreeDB Warm RPC `782×` faster than CodeGraph; Thin C CLI `457×` faster |
| **Exact Phrase / Search (`p50`)** | **0.84 ms** | 1.83 ms (`1.6 MiB`) | 6.70 ms (`21.0 MiB`) | 62.02 ms (`110.1 MiB`) | 81.67 ms (`70.8 MiB`) | 1.03 ms\* | **TreeDB Warm RPC #1** (`1.23×` < CodeDB, `97.2×` < CodeGraph); beats CodeGraph **even cold** (`1.32×`) |
| **Unindexed Feature-Branch Freshness** | **PASS (`10.23 ms` 1st-query / `2.68 ms` cached, `drift: false`)** | **PASS (`11.07 ms`, `drift: false`)** | **PASS (`16.23 ms`, `drift: false`)** | **PASS (`40.97 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | **Only TreeDB proves `drift: false` on a `13.3k`-file repo without re-indexing** |

---

## 3. Optimization Progression on `snissn/gomap` (`13.3k` files)

Comparing the initial v0.9.0 baseline (`07a1b9d` / `16ae629`) against `cdbf5db` (Wave 1: packed v2 call-graph edges `#92`, upstream parallel `text_v2` analysis `gomap#6008`, `OpenForSync` + zero-alloc streaming cursor + bounded GC `#97`, warm Unix-socket daemon CLI proxy + compact lazy CSR cache `#101`; Wave 2: parallel `text_v2` position encoding `gomap#6011` / `#111`, zero-dependency C99 `treedb-cli` shim `#109`, and pointer-free lazy hot text/phrase cache `#110`):

| Metric (`gomap`) | Baseline (`16ae629`) | Current Cold `--direct` (`cdbf5db`) | Current Thin C CLI (`cdbf5db`) | Current Warm RPC (`cdbf5db`) | Improvement |
| --- | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | 54.33 s | **19.00 s** | — | — | **`2.86×` faster** (`-65.0%`) |
| **Index Peak RSS** | 3,232.3 MiB | **1,202.7 MiB** | — | — | **`2.69×` lower** (`-62.8%`) |
| **Symbol Lookup (`p50`)** | 15.92 ms | 15.12 ms | 1.26 ms (`12.6×`) | **0.20 ms** | **`79.6×` faster** warm |
| **Callers (`p50`)** | 75.24 ms | **30.28 ms** (`2.48×`) | 1.11 ms (`67.8×`) | **0.11 ms** | **`684×` faster** warm |
| **Blast Radius / Impact (`p50`)** | 160.88 ms | 350.95 ms | 3.90 ms (`41.3×`) | **2.37 ms** | **`67.9×` faster** warm |
| **Call Path `Open -> Checkpoint` (`p50`)** | 575.66 ms | **394.38 ms** (`1.46×`) | 2.89 ms (`199×`) | **1.69 ms** | **`341×` faster** warm |
| **Exact Phrase Search (`p50`)** | 146.92 ms | **62.02 ms** (`2.37×`) | 1.83 ms (`80.3×`) | **0.84 ms** | **`175×` faster** warm |
| **Unindexed Branch Freshness (1st query)** | 86.35 ms | **40.97 ms** (`2.11×`) | 11.07 ms (`7.80×`) | **10.23 ms** (`2.68 ms` cached) | **`8.44×` faster** warm first-query |

---

## 4. Capabilities & Honest Trade-Offs

| Capability | `treedb-repo-mcp` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` |
| --- | :---: | :---: | :---: |
| AST Symbols + Callers + Callees + Blast Radius + Call Path | **Yes** (`code_graph` + `find_symbol`) | Yes | Yes (`explain`/`callers`/`callpath`) |
| **Commit-Pinned Fail-Closed `ref=<sha>` Branch Overlay** | **Yes (`drift: false`)** | No | No |
| **GitHub Issues / PRs / Reviews + Bot Filtering** | **Yes (`0%` bot leaks)** | No | No |
| **Code-Linked Agent Memory + `[STALE CODE]` Drift Warning** | **Yes (8 memory tools)** | No | No |
| **100% Local Privacy by Default** | **Yes** | Yes | Hybrid `context` defaults to hosted embeddings (`--local` required) |
| **Persistent Compressed Disk Footprint (`13.3k` files)** | **292.4 MiB** | 732.4 MiB | 705.5 MiB |
| **Indexing Peak RSS (`13.3k` files)** | **1,202.7 MiB** | 4,396.0 MiB | 2,265.0 MiB |

### Honest Caveats
- **\*Daemon-backed vs. cold CLI opens:** CodeDB's CLI communicates with a persistent in-memory background daemon (hence `~1.0–1.5 ms` CLI latency on `gomap` and `1.0 MiB` client RSS; the daemon itself holds the in-memory index in RAM). CodeGraph opens SQLite fresh per invocation. For `treedb-repo-mcp`, we report all four modes side-by-side: **Cold `--direct`** (no daemon), **Warm Go CLI** (Go binary proxying over the daemon Unix socket — `~6–15 ms`, `21 MiB` client RSS), **Thin C CLI** (`treedb-cli`, zero-dependency POSIX C99 Unix-socket shim — `1.11–3.90 ms`, `1.5–1.6 MiB` client RSS), and **Warm RPC** (direct persistent Unix-socket JSON-RPC, matching MCP server latency — `0.11–2.37 ms`, `88.8 MiB` / `614.9 MiB` steady daemon `VmRSS`).
- **Uncached new-commit freshness methodology:** Warm RPC (`8.06 ms` / `10.23 ms`), Thin C CLI (`9.04 ms` / `11.07 ms`), and Warm Go CLI (`13.92 ms` / `16.23 ms`) are each measured on three **distinct** newly committed unindexed feature-branch commits with zero prior warmup for that commit, so each reflects true first-query commit-overlay discovery and AST analysis; subsequent cached-overlay RPC queries against the same commit are reported separately (`2.56 ms` / `2.68 ms`).
- **Where CodeDB shines:** Pure Zig cold indexing (`0.26 s` / `7.36 s`) and warm `impact`/`callpath` queries on `13.3k` files (`1.45 ms` / `1.42 ms`) are genuinely fast for single-repo structural navigation.
- **Where CodeGraph shines:** Single-tool `codegraph_explore` UX and framework-aware web-route tracing.
- **Where TreeDB wins decisively:** `#1` smallest compressed disk footprint (`2.41×–2.51×` smaller at `13.3k` files), `#1` lowest indexing peak RSS at `13.3k` files (`1.88×` lower than CodeDB, `3.66×` lower than CodeGraph), `#1` fastest warm symbol (`0.12–0.20 ms`), callers (`0.11 ms`), and exact-phrase search (`0.84 ms` on `13.3k` files — beating CodeDB `1.03 ms` by `1.23×` and CodeGraph `81.67 ms` by `97.2×`), `treedb-cli` (`1.5–1.6 MiB` RSS) beating CodeDB across all 5 queries on `treedb-repo-mcp` and on `callers` on `gomap` (`1.11` vs. `1.17 ms`), `2.56×–3.16×` faster cold indexing than CodeGraph, `25.0×` smaller bounded impact payloads than CodeGraph (no `1.43 MB` token bomb), the **only** engine passing live unindexed feature-branch commit freshness (`10.23 ms` first-query warm RPC, `2.68 ms` cached, `drift: false`), plus native GitHub PR/issue archaeology and drift-checked agentic memory in one static binary.

---

## Reproduction

```sh
make cli-shim
python3 benchmarks/vs-codegraph-codedb/run_compare.py \
  --treedb-bin /path/to/treedb-repo-mcp \
  --treedb-cli-bin ./bin/treedb-cli \
  --codegraph-bin /path/to/codegraph \
  --codedb-bin /path/to/codedb \
  --repo-mcp-src /path/to/treedb-repo-mcp-repo \
  --gomap-src /path/to/gomap-repo \
  --iters 15 \
  --out benchmarks/vs-codegraph-codedb/results.json
```
