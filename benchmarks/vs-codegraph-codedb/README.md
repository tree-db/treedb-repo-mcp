# Head-to-Head Benchmark: `treedb-repo-mcp` (100% Pure TreeDB) vs. CodeGraph (`v1.6.7`) vs. CodeDB (`v0.2.5864`) vs. XERJ (`v1.0.0-rc.105`)

Reproducible bare-metal Linux NVMe comparison on `mikers-B560-DS3H-AC-Y1` (Intel Core i5-11400F, 12 threads, Linux 6.8 `x86_64`, `15` measured iterations per query after warmup) comparing four local code-search / code-graph engines:

- **`treedb-repo-mcp`** (`0.9.0` at `ae30014`, pure Go `CGO_ENABLED=0`, **100% pure TreeDB native storage — zero in-RAM sidecar indexes**, persistent TreeDB COW B+Tree + grouped BSON `code_graph_adj` adjacency collection + native `text_v2` phrase/position indexes with `snissn/gomap#6012` and `snissn/gomap#6021`, served purely through TreeDB's bounded `LeafPageReadCache` and `GroupedFrameCache`)
  - Measured across **all four operating modes** transparently:
    1. **Warm RPC** (`/cli/query`, `/cli/graph` over persistent Unix socket — directly comparable to persistent MCP server / XERJ HTTP RPC / CodeDB's daemon-backed CLI)
    2. **Thin C CLI** (`treedb-cli`, zero-dependency POSIX C99 Unix-socket shim — `1.5–1.6 MiB` client RSS, no Go runtime startup)
    3. **Warm Go CLI** (`treedb-repo-mcp query`/`graph` auto-proxying over the daemon Unix socket — `~21 MiB` client RSS)
    4. **Cold Direct** (`treedb-repo-mcp query`/`graph --direct`, opening TreeDB fresh per invocation)
- **CodeGraph** (`colbymchenry/codegraph` `v1.6.7`, Rust kernel + SQLite, bundled Node.js runtime)
- **CodeDB** (`justrach/codedb` `v0.2.5864`, pure Zig, startup in-memory index + background daemon)
- **XERJ** (`xerj-org/xerj` `v1.0.0-rc.105`, Rust Elasticsearch-compatible search server, run in `--embed-mode lexical --disable-feedback` with `?request_cache=false` on warm HTTP `/_search` queries; **no AST call graph** — reports `N/A` on `callers`, `impact`, and `callpath`)

Raw machine-readable output: [`results.json`](results.json) · Harness: [`run_compare.py`](run_compare.py) · Large-monorepo two-tier (`4 GiB` + `24 GiB` no-swap) survival proof (`kubernetes` 32k & `linux` 97k files): [`../laptop-survival/`](../laptop-survival/).

---

## 1. Corpus 1 — Medium Go Repo (`snissn/treedb-repo-mcp`, `187` tracked files, `ae30014`)

| Metric | TreeDB Warm RPC | TreeDB Thin C CLI | TreeDB Cold `--direct` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | XERJ `v1.0.0-rc.105` (HTTP / CLI) | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **0.91 s** (`0.912 s`) | 0.91 s | 0.91 s | 3.09 s (`3.085 s`) | **0.20 s** (`0.203 s`) | 6.44 s (`6.435 s`) | TreeDB **`3.38×` faster** than CodeGraph, **`7.06×` faster** than XERJ |
| **Index Disk (`du`)** | 12.01 MiB | 12.01 MiB | 12.01 MiB | 18.77 MiB | 11.97 MiB | **6.58 MiB** | XERJ smallest on 187 files (no AST call graph); TreeDB `1.56×` < CodeGraph |
| **Index Peak RSS (`ru_maxrss` / `RssAnon`)** | 196.6 MiB (`156.4 MiB` anon) | 196.6 MiB | 196.6 MiB | 568.8 MiB (`493.3 MiB` anon) | **82.5 MiB** (`66.4 MiB` anon) | 556.0 MiB (`334.3 MiB` srv anon) | TreeDB **`2.89×` lower** than CodeGraph, **`2.83×` lower** than XERJ |
| **Steady Daemon RSS (`VmRSS` / `RssAnon`)** | **83.1 MiB** (`47.4 MiB` anon) | 83.1 MiB | N/A | N/A | N/A\* | 170.8 MiB (`135.7 MiB` anon) | TreeDB daemon **`2.05×` lower** than XERJ |
| **Symbol Lookup (`p50`)** | **0.13 ms** | 1.43 ms (`1.5 MiB`) | 17.00 ms (`41.0 MiB`) | 111.82 ms (`79.0 MiB`) | 1.02 ms\* (`1.0 MiB`) | 0.36 ms / 24.50 ms (`29.1 MiB`) | **TreeDB Warm RPC #1** (`2.77×` < XERJ HTTP, `7.85×` < CodeDB, `860×` < CodeGraph) |
| **Callers (`p50`)** | **0.17 ms** | 1.47 ms (`1.6 MiB`) | 16.66 ms (`41.4 MiB`) | 95.94 ms (`74.1 MiB`) | 1.14 ms\* | N/A (no AST call graph) | **TreeDB Warm RPC #1** (`6.71×` < CodeDB, `564×` < CodeGraph) |
| **Blast Radius / Impact / Explain (`p50`)** | **0.28 ms** | 1.63 ms (`1.6 MiB`) | 16.30 ms (`42.3 MiB`) | 93.37 ms (`74.6 MiB`) | 1.13 ms\* | N/A (no AST call graph) | **TreeDB Warm RPC #1** (`4.04×` < CodeDB, `333×` < CodeGraph) |
| **Call Path `SearchUnified -> SearchCode` (`p50`)** | 1.49 ms | 2.92 ms (`1.5 MiB`) | 18.77 ms (`44.0 MiB`) | 254.91 ms (`191.5 MiB`) | **1.18 ms\*** | N/A (no AST call graph) | TreeDB Warm RPC **`171×` faster** than CodeGraph |
| **Exact Phrase / Search (`p50`)** | 2.62 ms | 4.08 ms (`1.6 MiB`) | 25.48 ms (`51.9 MiB`) | 94.05 ms (`71.7 MiB`) | **1.16 ms\*** | 1.60 ms / 27.62 ms (`32.6 MiB`) | TreeDB Warm RPC **`35.9×` faster** than CodeGraph, `100%` native `text_v2` |
| **Unindexed Feature-Branch Freshness** | **PASS (`9.23 ms` 1st / `3.02 ms` cached, `drift: false`)** | **PASS (`10.30 ms`, `drift: false`)** | **PASS (`25.02 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | No git overlay\*\* | **Only TreeDB proves `drift: false` without re-indexing** |

*(TreeDB Warm Go CLI on `treedb-repo-mcp`: `7.06 ms` symbol, `7.05 ms` callers, `7.24 ms` blast radius, `8.26 ms` call path, `9.65 ms` phrase, `15.53 ms` freshness PASS, `~20.8 MiB` client RSS.)*

---

## 2. Corpus 2 — Large Systems Repo (`snissn/gomap`, `13,346` tracked files, `af7b10e`)

| Metric | TreeDB Warm RPC | TreeDB Thin C CLI | TreeDB Cold `--direct` | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | XERJ `v1.0.0-rc.105` (HTTP / CLI) | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **26.46 s** (`26.462 s`) | 26.46 s | 26.46 s | 77.51 s (`77.505 s`) | **5.33 s** (`5.332 s`) | 437.17 s (`7.3 min`)\*\*\* | TreeDB **`2.93×` faster** than CodeGraph, **`16.5×` faster** than XERJ |
| **Index Disk (`du`)** | **331.73 MiB** | 331.73 MiB | 331.73 MiB | 736.39 MiB | 705.58 MiB | 1,395.60 MiB | **TreeDB #1 smallest** (`2.13×` < CodeDB, `2.22×` < CodeGraph, **`4.21×` < XERJ**) |
| **Index Peak RSS (`ru_maxrss` / `RssAnon`)** | **1,106.8 MiB** (`969.0 MiB` anon) | 1,106.8 MiB | 1,106.8 MiB | 4,437.5 MiB (`4,113.4 MiB` anon) | 2,279.4 MiB (`2,277.6 MiB` anon) | 7,247.2 MiB (`6,138.5 MiB` srv anon) | **TreeDB #1 lowest RSS** (`2.06×` < CodeDB, `4.01×` < CodeGraph, **`6.55×` < XERJ**) |
| **Steady Daemon RSS (`VmRSS` / `RssAnon`)** | **179.4 MiB** (`110.4 MiB` anon) | 179.4 MiB | N/A | N/A | N/A\* | 3,270.4 MiB (`3,008.6 MiB` anon) | TreeDB daemon **`18.2×` lower RAM** than XERJ (`27.2×` lower `RssAnon`) |
| **Symbol Lookup (`p50`)** | **0.48 ms** | 3.56 ms (`1.5 MiB`) | 28.00 ms (`43.8 MiB`) | 130.51 ms (`130.0 MiB`) | 0.94 ms\* (`1.0 MiB`) | 3.30 ms / 732.17 ms (`108.7 MiB`) | **TreeDB Warm RPC #1** (`1.96×` < CodeDB, `6.88×` < XERJ HTTP, `272×` < CodeGraph) |
| **Callers (`p50`)** | **0.40 ms** | 3.22 ms (`1.6 MiB`) | 28.14 ms (`42.4 MiB`) | 116.70 ms (`124.1 MiB`) | 1.00 ms\* | N/A (no AST call graph) | **TreeDB Warm RPC #1** (`2.50×` < CodeDB, `292×` < CodeGraph) |
| **Blast Radius / Impact / Explain (`p50`)** | 7.28 ms (`57.4 KB`) | 11.33 ms (`1.6 MiB`) | 39.99 ms (`53.4 MiB`, `66.3 KB`) | 150.52 ms (**1.44 MB** dump) | **1.21 ms\*** (`8.8 KB`) | N/A (no AST call graph) | TreeDB Warm RPC **`20.7×` faster** & **`25.1×` smaller payload** than CodeGraph |
| **Call Path `Open -> Checkpoint` (`p50`)** | 4.72 ms | 8.10 ms (`1.5 MiB`) | 35.10 ms (`46.9 MiB`) | 1,379.49 ms (`543.4 MiB`) | **1.13 ms\*** | N/A (no AST call graph) | TreeDB Warm RPC **`292×` faster** than CodeGraph; Cold `--direct` **`39.3×` faster** |
| **Exact Phrase / Search (`p50`)** | 25.48 ms | 28.37 ms (`1.6 MiB`) | 97.76 ms (`110.0 MiB`) | 80.75 ms (`70.7 MiB`) | **0.90 ms\*** | 6.39 ms / 711.04 ms (`110.9 MiB`) | TreeDB Warm RPC **`3.17×` faster** than CodeGraph (`100%` native `text_v2`) |
| **Unindexed Feature-Branch Freshness** | **PASS (`23.62 ms` 1st / `8.33 ms` cached, `drift: false`)** | **PASS (`30.37 ms`, `drift: false`)** | **PASS (`52.15 ms`, `drift: false`)** | FAIL (stale) | FAIL (stale) | FAIL (stale) | **Only TreeDB proves `drift: false` on `13.3k` files without re-indexing** |

*(TreeDB Warm Go CLI on `gomap`: `12.51 ms` symbol, `12.43 ms` callers, `21.13 ms` blast radius, `15.60 ms` call path, `40.15 ms` phrase, `38.81 ms` freshness PASS, `~20.8 MiB` client RSS.)*

---

## 3. Capabilities & Honest Trade-Offs

| Capability | `treedb-repo-mcp` (Pure TreeDB) | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | XERJ `v1.0.0-rc.105` |
| --- | :---: | :---: | :---: | :---: |
| AST Symbols + Callers + Callees + Blast Radius + Call Path | **Yes** (`code_graph` + `find_symbol`) | Yes | Yes (`explain`/`callers`/`callpath`) | Symbols only (no AST call graph) |
| **Commit-Pinned Fail-Closed `ref=<sha>` Branch Overlay** | **Yes (`drift: false`)** | No | No | No |
| **Zero In-RAM Sidecar Indexes (Bounded Native Cache Only)** | **Yes (`179.4 MiB` steady RSS on `13.3k` files)** | No (`4.33 GiB` index RSS) | No (in-RAM daemon grows with repo) | No (`3.19 GiB` steady RSS on `13.3k` files) |
| **GitHub Issues / PRs / Reviews + Bot Filtering** | **Yes (`0%` bot leaks)** | No | No | No |
| **Code-Linked Agent Memory + `[STALE CODE]` Drift Warning** | **Yes (8 memory tools)** | No | No | No |
| **100% Local Privacy by Default** | **Yes** | Yes | Hybrid `context` defaults to hosted embeddings (`--local` required) | Requires `--disable-feedback` to opt out of auto field-report |
| **Persistent Compressed Disk Footprint (`13.3k` files)** | **331.7 MiB** | 736.4 MiB | 705.6 MiB | 1,395.6 MiB |
| **Indexing Peak RSS (`13.3k` files)** | **1,106.8 MiB** | 4,437.5 MiB | 2,279.4 MiB | 7,247.2 MiB |

### Honest Caveats
- **\*Daemon-backed vs. cold CLI opens:** CodeDB's CLI talks to a persistent in-memory background daemon (`~0.9–1.2 ms` CLI latency on `gomap`, `1.0 MiB` client RSS; the daemon holds the full index in RAM). CodeGraph opens SQLite fresh per invocation. XERJ runs a persistent HTTP server (`3,270.4 MiB` `VmRSS` on `gomap`), so we report both XERJ Warm HTTP RPC (`?request_cache=false`, `_source: false, fields: ["_passage"]`) and XERJ CLI (`xerj def` / `xerj search`). For `treedb-repo-mcp`, we report all four modes side-by-side: **Warm RPC**, **Thin C CLI** (`treedb-cli`), **Warm Go CLI**, and **Cold `--direct`**.
- **\*\*XERJ branch freshness on `treedb-repo-mcp`:** XERJ has no git-overlay freshness (confirmed `FAIL` on `gomap`). On `treedb-repo-mcp`, `run_compare.py` itself is tracked in the repo and contains the literal string `"bench_freshness_tmp.go"`, causing `xerj search` to match `run_compare.py` rather than the newly committed branch file.
- **\*\*\*XERJ `autoindex` on `gomap`:** XERJ indexed `1.36 GiB` of data in `437.17 s` (`7.08 GiB` combined peak RSS) and served all symbol and phrase queries cleanly (`ok: true`), though `xerj autoindex` exited non-zero (`index_ok: false`) due to skipped/errored files in the `13.3k`-file repo.
- **Where each engine shines:**
  - **CodeDB** shines on pure Zig indexing speed (`0.20 s` / `5.33 s`) and sub-millisecond in-RAM queries (`0.90–1.21 ms`) on repos that fit comfortably in RAM.
  - **XERJ** shines on Elasticsearch-compatible full-text HTTP search (`1.60 ms` / `6.39 ms` warm HTTP with `?request_cache=false`) when RAM (`3.19 GiB` daemon RSS on `13.3k` files) and disk (`1.36 GiB`) are unconstrained and AST call-graph traversal is not needed.
  - **CodeGraph** shines on single-tool `codegraph_explore` UX and framework-aware route tracing.
  - **TreeDB (`treedb-repo-mcp`)** wins decisively on **disk footprint** (`331.7 MiB` on `13.3k` files — `2.13×` < CodeDB, `2.22×` < CodeGraph, `4.21×` < XERJ), **indexing peak RSS** (`1,106.8 MiB` — `2.06×` < CodeDB, `4.01×` < CodeGraph, `6.55×` < XERJ), **steady daemon RAM** (`179.4 MiB` vs XERJ's `3,270.4 MiB` — **`18.2×` lower**), **#1 fastest warm `symbol` (`0.13–0.48 ms`) and `callers` (`0.17–0.40 ms`)**, **only engine passing commit-exact `drift: false` branch freshness**, and **the only engine surviving 32k–97k-file monorepos inside a `4 GiB` no-swap cap** (see [`../laptop-survival/`](../laptop-survival/)).

---

## Reproduction

```sh
make cli-shim
python3 benchmarks/vs-codegraph-codedb/run_compare.py \
  --treedb-bin /path/to/treedb-repo-mcp \
  --treedb-cli-bin ./bin/treedb-cli \
  --codegraph-bin /path/to/codegraph \
  --codedb-bin /path/to/codedb \
  --xerj-bin /path/to/xerj \
  --repo-mcp-src /path/to/treedb-repo-mcp-repo \
  --gomap-src /path/to/gomap-repo \
  --iters 15 \
  --out benchmarks/vs-codegraph-codedb/results.json
```
