# Head-to-Head Benchmark: `treedb-repo-mcp` vs. CodeGraph (`v1.6.7`) vs. CodeDB (`v0.2.5864`)

Reproducible bare-metal Linux NVMe comparison on `mikers-B560-DS3H-AC-Y1` (Intel Core i5-11400F, 12 threads, Linux 6.8 `x86_64`, `15` measured iterations per query after warmup) comparing:

- **`treedb-repo-mcp`** (`0.9.0` at `ad3516b`, pure Go `CGO_ENABLED=0`, persistent TreeDB COW B+Tree + packed v2 call graph + lazy CSR daemon cache)
  - Measured across **all three operating modes** transparently:
    1. **Warm RPC** (`/cli/query`, `/cli/graph` over persistent Unix socket — directly comparable to persistent MCP server / CodeDB's daemon-backed CLI)
    2. **Warm CLI** (`treedb-repo-mcp query`/`graph` auto-proxying over the daemon Unix socket)
    3. **Cold Direct** (`treedb-repo-mcp query`/`graph --direct`, opening TreeDB fresh per invocation)
- **CodeGraph** (`colbymchenry/codegraph` `v1.6.7`, Rust kernel + SQLite, bundled Node.js runtime)
- **CodeDB** (`justrach/codedb` `v0.2.5864`, pure Zig, startup in-memory index + background daemon)

Raw machine-readable output: [`results.json`](results.json) · Harness: [`run_compare.py`](run_compare.py).

---

## 1. Corpus 1 — Medium Go Repo (`snissn/treedb-repo-mcp`, `180` tracked files, `ad3516b`)

| Metric | TreeDB Warm RPC | TreeDB Warm CLI | TreeDB Cold `--direct` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **0.83 s** | **0.83 s** | **0.83 s** | 2.53 s | **0.14 s** | TreeDB **`3.05×` faster** than CodeGraph; CodeDB Zig fastest |
| **Index Disk (`du`)** | **9.37 MiB** | **9.37 MiB** | **9.37 MiB** | 17.06 MiB | 11.28 MiB | **TreeDB #1 smallest** (`1.82×` < CodeGraph, `1.20×` < CodeDB) |
| **Index Peak RSS** | 274.0 MiB | 274.0 MiB | 274.0 MiB | 432.1 MiB | **79.8 MiB** | TreeDB `1.58×` lower than CodeGraph; daemon steady RSS `89.4 MiB` |
| **Symbol Lookup (`p50`)** | **0.13 ms** | 6.04 ms (`20.9 MiB`) | 13.93 ms (`40.6 MiB`) | 103.57 ms (`79.2 MiB`) | 0.91 ms\* | **TreeDB Warm RPC #1** (`7.0×` < CodeDB, `797×` < CodeGraph) |
| **Callers (`p50`)** | **0.11 ms** | 6.01 ms (`20.9 MiB`) | 19.64 ms (`45.8 MiB`) | 86.86 ms (`73.9 MiB`) | 0.94 ms\* | **TreeDB Warm RPC #1** (`8.5×` < CodeDB, `790×` < CodeGraph) |
| **Blast Radius / Impact / Explain (`p50`)** | **0.20 ms** | 6.14 ms (`20.9 MiB`) | 21.18 ms (`46.5 MiB`) | 86.20 ms (`74.6 MiB`) | 0.95 ms\* | **TreeDB Warm RPC #1** (`4.8×` < CodeDB, `431×` < CodeGraph) |
| **Call Path `A -> B` (`p50`)** | **0.43 ms** | 6.30 ms (`20.9 MiB`) | 32.30 ms (`54.4 MiB`) | 219.34 ms (`186.3 MiB`) | 0.93 ms\* | **TreeDB Warm RPC #1** (`2.2×` < CodeDB, `510×` < CodeGraph) |
| **Exact Phrase / Search (`p50`)** | 2.27 ms | 8.47 ms (`20.8 MiB`) | 21.37 ms (`49.4 MiB`) | 82.36 ms (`71.8 MiB`) | **0.92 ms\*** | TreeDB Warm RPC `36.3×` faster than CodeGraph; CodeDB fastest |
| **Unindexed Feature-Branch Freshness** | **PASS (`7.93 ms` first-query / `2.54 ms` cached, `drift: false`)** | **PASS (`14.07 ms`, `drift: false`)** | **PASS (`27.65 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | **Only TreeDB finds new branch caller without re-indexing** |

---

## 2. Corpus 2 — Large Systems Repo (`snissn/gomap`, `13,320` tracked files, `8215e1cf`)

| Metric | TreeDB Warm RPC | TreeDB Warm CLI | TreeDB Cold `--direct` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **21.69 s** | **21.69 s** | **21.69 s** | 52.19 s | **7.01 s** | TreeDB **`2.41×` faster** than CodeGraph; CodeDB Zig fastest |
| **Index Disk (`du`)** | **292.23 MiB** | **292.23 MiB** | **292.23 MiB** | 732.67 MiB | 705.46 MiB | **TreeDB #1 smallest** (`2.51×` < CodeGraph, `2.41×` < CodeDB) |
| **Index Peak RSS** | **1,262.9 MiB** | **1,262.9 MiB** | **1,262.9 MiB** | 4,334.4 MiB | 2,265.2 MiB | **TreeDB #1 lowest RSS** (`3.43×` < CodeGraph, `1.79×` < CodeDB); daemon steady RSS `603.3 MiB` |
| **Symbol Lookup (`p50`)** | **0.21 ms** | 6.14 ms (`20.8 MiB`) | 16.20 ms (`43.5 MiB`) | 123.96 ms (`129.2 MiB`) | 0.93 ms\* | **TreeDB Warm RPC #1** (`4.4×` < CodeDB, `590×` < CodeGraph) |
| **Callers (`p50`)** | **0.13 ms** | 6.04 ms (`21.0 MiB`) | 31.72 ms (`57.4 MiB`) | 110.16 ms (`122.8 MiB`) | 1.01 ms\* | **TreeDB Warm RPC #1** (`7.8×` < CodeDB, `847×` < CodeGraph) |
| **Blast Radius / Impact / Explain (`p50`)** | 2.45 ms (`57.1 KB`) | 9.33 ms (`66.0 KB`) | 354.54 ms (`66.0 KB`) | 141.21 ms (**1.43 MB** dump) | **1.22 ms\*** (`8.8 KB`) | TreeDB Warm RPC `57.6×` faster & `25.0×` smaller payload than CodeGraph |
| **Call Path `Open -> Checkpoint` (`p50`)** | 1.69 ms | 8.26 ms (`21.0 MiB`) | 395.77 ms (`195.1 MiB`) | 1,281.57 ms (`559.8 MiB`) | **1.14 ms\*** | TreeDB Warm RPC `758×` faster than CodeGraph; Warm CLI `155×` faster |
| **Exact Phrase / Search (`p50`)** | 15.06 ms | 22.60 ms (`20.9 MiB`) | 61.11 ms (`109.6 MiB`) | 82.46 ms (`71.1 MiB`) | **0.93 ms\*** | TreeDB beats CodeGraph **even cold** (`1.35×`) and `5.5×` faster warm |
| **Unindexed Feature-Branch Freshness** | **PASS (`10.04 ms` first-query / `2.52 ms` cached, `drift: false`)** | **PASS (`16.04 ms`, `drift: false`)** | **PASS (`41.32 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | **Only TreeDB proves `drift: false` on a `13.3k`-file repo without re-indexing** |

---

## 3. Optimization Progression on `snissn/gomap` (`13.3k` files)

Comparing the initial v0.9.0 baseline (`16ae629`) against `ad3516b` (packed v2 call-graph edges `#92`, upstream parallel `text_v2` analysis `gomap#6008`, `OpenForSync` + zero-alloc streaming cursor + bounded GC `#97`, and warm Unix-socket daemon CLI proxy + compact lazy CSR cache `#101`):

| Metric (`gomap`) | Baseline (`16ae629`) | Current Cold `--direct` (`ad3516b`) | Current Warm RPC (`ad3516b`) | Improvement |
| --- | ---: | ---: | ---: | --- |
| **Cold Index Time** | 54.33 s | **21.69 s** | — | **`2.50×` faster** (`-60.1%`) |
| **Index Peak RSS** | 3,232.3 MiB | **1,262.9 MiB** | — | **`2.56×` lower** (`-60.9%`) |
| **Symbol Lookup (`p50`)** | 15.92 ms | 16.20 ms | **0.21 ms** | **`75.8×` faster** warm |
| **Callers (`p50`)** | 75.24 ms | **31.72 ms** | **0.13 ms** | **`2.37×` faster** cold / **`579×` faster** warm |
| **Blast Radius / Impact (`p50`)** | 160.88 ms | 354.54 ms | **2.45 ms** | **`65.7×` faster** warm |
| **Call Path `Open -> Checkpoint` (`p50`)** | 575.66 ms | **395.77 ms** | **1.69 ms** | **`1.45×` faster** cold / **`341×` faster** warm |
| **Exact Phrase Search (`p50`)** | 146.92 ms | **61.11 ms** | **15.06 ms** | **`2.40×` faster** cold / **`9.76×` faster** warm |
| **Unindexed Branch Freshness (1st query)** | 86.35 ms | **41.32 ms** | **10.04 ms** (`2.52 ms` cached) | **`2.09×` faster** cold / **`8.60×` faster** warm first-query |

---

## 4. Capabilities & Honest Trade-Offs

| Capability | `treedb-repo-mcp` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` |
| --- | :---: | :---: | :---: |
| AST Symbols + Callers + Callees + Blast Radius + Call Path | **Yes** (`code_graph` + `find_symbol`) | Yes | Yes (`explain`/`callers`/`callpath`) |
| **Commit-Pinned Fail-Closed `ref=<sha>` Branch Overlay** | **Yes (`drift: false`)** | No | No |
| **GitHub Issues / PRs / Reviews + Bot Filtering** | **Yes (`0%` bot leaks)** | No | No |
| **Code-Linked Agent Memory + `[STALE CODE]` Drift Warning** | **Yes (8 memory tools)** | No | No |
| **100% Local Privacy by Default** | **Yes** | Yes | Hybrid `context` defaults to hosted embeddings (`--local` required) |
| **Persistent Compressed Disk Footprint (`13.3k` files)** | **292.2 MiB** | 732.7 MiB | 705.5 MiB |
| **Indexing Peak RSS (`13.3k` files)** | **1,262.9 MiB** | 4,334.4 MiB | 2,265.2 MiB |

### Honest Caveats
- **\*Daemon-backed vs. cold CLI opens:** CodeDB's CLI communicates with a persistent in-memory background daemon (hence `~0.9–1.2 ms` CLI latency and `1.0 MiB` client RSS; the daemon itself holds the in-memory index in RAM). CodeGraph opens SQLite fresh per invocation. For `treedb-repo-mcp`, we report all three modes side-by-side: **Cold `--direct`** (no daemon), **Warm CLI** (Go CLI process spawning and proxying over the daemon Unix socket — `~6–23 ms`, `21 MiB` client RSS), and **Warm RPC** (direct persistent Unix-socket JSON-RPC, matching MCP server latency — `0.11–15.1 ms`, `89.4 MiB` / `603.3 MiB` steady daemon RSS).
- **Uncached new-commit freshness methodology:** Both Warm RPC (`7.93 ms` / `10.04 ms`) and Warm CLI (`14.07 ms` / `16.04 ms`) are measured on distinct newly committed unindexed feature-branch commits with zero prior warmup for that commit, so each reflects true first-query commit-overlay discovery and AST analysis; subsequent cached-overlay RPC queries against the same commit are reported separately (`2.54 ms` / `2.52 ms`).
- **Where CodeDB shines:** Pure Zig cold indexing (`0.14 s` / `7.01 s`) and sub-millisecond full-text/impact/callpath queries on `13.3k` files (`0.93–1.22 ms`) are genuinely fast for single-repo structural navigation.
- **Where CodeGraph shines:** Single-tool `codegraph_explore` UX and framework-aware web-route tracing.
- **Where TreeDB wins decisively:** `#1` smallest compressed disk footprint (`2.41×–2.51×` smaller at `13.3k` files), `#1` lowest indexing peak RSS at `13.3k` files (`1.79×` lower than CodeDB, `3.43×` lower than CodeGraph), `#1` fastest warm symbol (`0.13–0.21 ms`) and callers (`0.11–0.13 ms`) queries (`4.4×–8.5×` faster than CodeDB, `590×–847×` faster than CodeGraph), `2.41×–3.05×` faster cold indexing than CodeGraph, `25×` smaller bounded impact payloads than CodeGraph (no 1.43 MB token bomb), the **only** engine passing live unindexed feature-branch commit freshness (`10.04 ms` first-query warm RPC, `2.52 ms` cached, `drift: false`), plus native GitHub PR/issue archaeology and drift-checked agentic memory in one static binary.

---

## Reproduction

```sh
python3 benchmarks/vs-codegraph-codedb/run_compare.py \
  --treedb-bin /path/to/treedb-repo-mcp \
  --codegraph-bin /path/to/codegraph \
  --codedb-bin /path/to/codedb \
  --repo-mcp-src /path/to/treedb-repo-mcp-repo \
  --gomap-src /path/to/gomap-repo \
  --iters 15 \
  --out benchmarks/vs-codegraph-codedb/results.json
```
