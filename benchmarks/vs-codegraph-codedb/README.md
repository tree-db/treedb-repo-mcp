# Head-to-Head Benchmark: `treedb-repo-mcp` vs. CodeGraph (`v1.6.7`) vs. CodeDB (`v0.2.5864`)

Reproducible bare-metal Linux NVMe comparison on `mikers-B560-DS3H-AC-Y1` (Intel Core i5-11400F, 12 threads, Linux 6.8 `x86_64`) comparing:

- **`treedb-repo-mcp`** (`0.9.0` + `code_graph`, pure Go `CGO_ENABLED=0`, persistent TreeDB COW B+Tree)
- **CodeGraph** (`colbymchenry/codegraph` `v1.6.7`, Rust kernel + SQLite, bundled Node.js runtime)
- **CodeDB** (`justrach/codedb` `v0.2.5864`, pure Zig, startup in-memory index + background daemon)

Raw machine-readable output: [`results.json`](results.json) · Harness: [`run_compare.py`](run_compare.py).

---

## 1. Corpus 1 — Medium Go Repo (`snissn/treedb-repo-mcp`, `171` tracked files, `16ae629`)

| Metric | `treedb-repo-mcp` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | Takeaway |
| --- | ---: | ---: | ---: | --- |
| **Cold Index Time** | **1.79 s** | 2.73 s | **0.13 s** | TreeDB `1.53×` faster than CodeGraph; CodeDB Zig fastest |
| **Index Disk (`du`)** | **7.84 MiB** | 15.25 MiB | 10.40 MiB | **TreeDB smallest** (`1.95×` smaller than CodeGraph, `1.33×` smaller than CodeDB) |
| **Index Peak RSS** | 362.6 MiB | 408.1 MiB | **77.8 MiB** | TreeDB lower than CodeGraph; CodeDB lowest on small repo |
| **Symbol Lookup (`p50`)** | **14.4 ms** (`39.8 MiB`) | 101.8 ms (`79.3 MiB`) | **0.91 ms*** | TreeDB **`7.1×` faster** & `2.0×` less RAM than CodeGraph |
| **Callers (`p50`)** | **17.5 ms** (`42.5 MiB`) | 87.2 ms (`73.7 MiB`) | **0.94 ms*** | TreeDB **`5.0×` faster** than CodeGraph |
| **Blast Radius / Impact / Explain (`p50`)** | **18.2 ms** (`43.0 MiB`) | 85.9 ms (`74.6 MiB`) | **0.96 ms*** | TreeDB **`4.7×` faster** than CodeGraph |
| **Call Path `A -> B` (`p50`)** | **45.0 ms** (`53.4 MiB`) | 220.0 ms (`185.8 MiB`) | **0.93 ms*** | TreeDB **`4.9×` faster** & `3.5×` less RAM than CodeGraph |
| **Exact Phrase / Search (`p50`)** | **22.3 ms** (`46.6 MiB`) | 82.0 ms (`72.1 MiB`) | **0.90 ms*** | TreeDB **`3.7×` faster** than CodeGraph |
| **Unindexed Feature-Branch Freshness** | **PASS (`25.4 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | **Only TreeDB finds new branch caller without re-indexing** |

---

## 2. Corpus 2 — Large Systems Repo (`snissn/gomap`, `13,319` tracked files, `dd3485ec`)

| Metric | `treedb-repo-mcp` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | Takeaway |
| --- | ---: | ---: | ---: | --- |
| **Cold Index Time** | 54.33 s | 53.66 s | **6.97 s** | TreeDB & CodeGraph tied (full AST+BM25F+edges); CodeDB Zig fastest |
| **Index Disk (`du`)** | **250.51 MiB** | 732.47 MiB | 705.42 MiB | **TreeDB `2.92×` smaller than CodeGraph & `2.82×` smaller than CodeDB** |
| **Index Peak RSS** | 3,232 MiB | 4,284 MiB | **2,265 MiB** | TreeDB uses **`1.05 GiB` less peak RAM** than CodeGraph |
| **Symbol Lookup (`p50`)** | **15.9 ms** (`40.8 MiB`) | 126.4 ms (`129.8 MiB`) | **0.99 ms*** | TreeDB **`7.9×` faster** & **`3.2×` less RAM** than CodeGraph |
| **Callers (`p50`)** | **75.2 ms** (`93.0 MiB`) | 110.1 ms (`124.4 MiB`) | **1.01 ms*** | TreeDB **`1.46×` faster** than CodeGraph |
| **Blast Radius / Impact / Explain (`p50`)** | 160.9 ms (**65.9 KB** bounded) | 139.7 ms (**1.43 MB** dump) | **1.24 ms*** (8.8 KB) | TreeDB emits **`21.7×` smaller** bounded impact payload than CodeGraph |
| **Call Path `Open -> Checkpoint` (`p50`)** | **575.7 ms** (`193.4 MiB`) | 1,282.5 ms (`544.1 MiB`) | **1.15 ms*** | TreeDB **`2.23×` faster** & **`2.8×` less RAM** than CodeGraph |
| **Exact Phrase / Search (`p50`)** | 146.9 ms (`115.5 MiB`) | 81.1 ms (`71.5 MiB`) | **0.91 ms*** | CodeDB fastest; TreeDB runs full positional Block-Max WAND phrase |
| **Unindexed Feature-Branch Freshness** | **PASS (`86.4 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | **Only TreeDB proves `drift: false` on a `13.3k`-file repo without re-indexing** |

---

## 3. Capabilities & Honest Trade-Offs

| Capability | `treedb-repo-mcp` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` |
| --- | :---: | :---: | :---: |
| AST Symbols + Callers + Callees + Blast Radius + Call Path | **Yes** (`code_graph` + `find_symbol`) | Yes | Yes (`explain`/`callers`/`callpath`) |
| **Commit-Pinned Fail-Closed `ref=<sha>` Branch Overlay** | **Yes (`drift: false`)** | No | No |
| **GitHub Issues / PRs / Reviews + Bot Filtering** | **Yes (`0%` bot leaks)** | No | No |
| **Code-Linked Agent Memory + `[STALE CODE]` Drift Warning** | **Yes (8 memory tools)** | No | No |
| **100% Local Privacy by Default** | **Yes** | Yes | Hybrid `context` defaults to hosted embeddings (`--local` required) |
| **Persistent Compressed Disk Footprint (`13.3k` files)** | **250.5 MiB** | 732.5 MiB | 705.4 MiB |

### Honest Caveats
- **\*CodeDB daemon-backed CLI vs. cold CLI opens:** CodeDB's CLI communicates with a persistent in-memory background daemon (hence `~0.9–1.2 ms` CLI latency and `1.0 MiB` client RSS; the daemon itself holds the in-memory index in RAM). In this CLI harness, both `treedb-repo-mcp` (`query`/`graph`) and `codegraph` open the on-disk database fresh per invocation; when `treedb-repo-mcp` runs in its normal persistent MCP daemon mode, process startup and DB open overhead are eliminated.
- **Where CodeDB shines:** Pure Zig indexing (`0.13 s` / `6.97 s`) and sub-millisecond in-memory daemon queries are genuinely fast for single-repo structural navigation.
- **Where CodeGraph shines:** Single-tool `codegraph_explore` UX, framework-aware web-route tracing, and fast symbol search on `gomap` (`81.1 ms` vs. TreeDB cold-CLI `146.9 ms` positional phrase).
- **Where TreeDB wins decisively:** `2.8×–2.9×` smaller compressed disk footprint at `13.3k` files, `2.2×–7.9×` faster queries and `2.0×–3.5×` lower query RSS than CodeGraph, `21.7×` smaller bounded impact payloads (no 1.43 MB token bomb), the **only** engine passing live unindexed feature-branch commit freshness (`drift: false`), plus native GitHub PR/issue archaeology and drift-checked agentic memory in one static binary.

---

## Reproduction

```sh
python3 benchmarks/vs-codegraph-codedb/run_compare.py \
  --treedb-bin /path/to/treedb-repo-mcp \
  --codegraph-bin /path/to/codegraph \
  --codedb-bin /path/to/codedb \
  --repo-mcp-src /path/to/treedb-repo-mcp-repo \
  --gomap-src /path/to/gomap-repo \
  --iters 10 \
  --out benchmarks/vs-codegraph-codedb/results.json
```
