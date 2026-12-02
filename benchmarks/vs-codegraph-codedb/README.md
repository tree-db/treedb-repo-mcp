# Head-to-Head Benchmark: `treedb-repo-mcp` (100% Pure TreeDB) vs. CodeGraph (`v1.6.7`) vs. CodeDB (`v0.2.5864`) vs. XERJ (`v1.0.0-rc.105`) vs. `codebase-memory-mcp` (`v0.12.1`)

Reproducible bare-metal Linux NVMe comparison on `mikers-B560-DS3H-AC-Y1` (Intel Core i5-11400F, 12 threads, Linux 6.8 `x86_64`, `15` measured iterations per query after warmup) comparing five local code-search / code-graph engines:

- **`treedb-repo-mcp`** (`0.9.0` at `ae30014`, pure Go `CGO_ENABLED=0`, **100% pure TreeDB native storage — zero in-RAM sidecar indexes**, persistent TreeDB COW B+Tree + grouped BSON `code_graph_adj` adjacency collection + native `text_v2` phrase/position indexes with `snissn/gomap#6012` and `snissn/gomap#6021`, served purely through TreeDB's bounded `LeafPageReadCache` and `GroupedFrameCache`)
  - Measured across **all four operating modes** transparently:
    1. **Warm RPC** (`/cli/query`, `/cli/graph` over persistent Unix socket — directly comparable to persistent MCP server / `codebase-memory-mcp` MCP stdio / XERJ HTTP RPC / CodeDB's daemon-backed CLI)
    2. **Thin C CLI** (`treedb-cli`, zero-dependency POSIX C99 Unix-socket shim — `1.5–1.6 MiB` client RSS, no Go runtime startup)
    3. **Warm Go CLI** (`treedb-repo-mcp query`/`graph` auto-proxying over the daemon Unix socket — `~21 MiB` client RSS)
    4. **Cold Direct** (`treedb-repo-mcp query`/`graph --direct`, opening TreeDB fresh per invocation)
- **CodeGraph** (`colbymchenry/codegraph` `v1.6.7`, Rust kernel + SQLite, bundled Node.js runtime)
- **CodeDB** (`justrach/codedb` `v0.2.5864`, pure Zig, startup in-memory index + background daemon)
- **XERJ** (`xerj-org/xerj` `v1.0.0-rc.105`, Rust Elasticsearch-compatible search server, run in `--embed-mode lexical --disable-feedback` with `?request_cache=false` on warm HTTP `/_search` queries; **no AST call graph** — reports `N/A` on `callers`, `impact`, and `callpath`)
- **`codebase-memory-mcp`** (`DeusData/codebase-memory-mcp` `v0.12.1`, C + SQLite WAL, measured in both **Warm MCP stdio JSON-RPC** and **Warm CLI** modes with full `systemd-run --user --scope` cgroup peak accounting to capture its detached background worker)

Raw machine-readable output: [`results.json`](results.json) · Harness: [`run_compare.py`](run_compare.py) (supports incremental `--engines <list> --merge-into results.json` so adding an engine or re-benchmarking TreeDB never re-runs other engines) · Large-monorepo two-tier (`4 GiB` + `24 GiB` no-swap) survival proof (`kubernetes` 32k & `linux` 97k files): [`../laptop-survival/`](../laptop-survival/).

---

## 1. Corpus 1 — Medium Go Repo (`snissn/treedb-repo-mcp`, `187` tracked files, `ae30014`)

| Metric | TreeDB Warm RPC | TreeDB Thin C CLI | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | XERJ `v1.0.0-rc.105` (HTTP) | `codebase-memory-mcp` `v0.12.1` (MCP RPC / CLI) | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **0.91 s** (`0.912 s`) | 0.91 s | 3.09 s | **0.20 s** | 6.44 s | 2.82 s (`2.817 s`) | TreeDB **`3.09×` faster** than `codebase-memory-mcp`, **`3.38×` faster** than CodeGraph, **`7.06×` faster** than XERJ |
| **Index Disk (`du`)** | 12.01 MiB | 12.01 MiB | 18.77 MiB | 11.97 MiB | **6.58 MiB** | 25.47 MiB | TreeDB **`2.12×` smaller** than `codebase-memory-mcp`, `1.56×` < CodeGraph |
| **Index Peak RSS / Cgroup Peak** | 196.6 MiB | 196.6 MiB | 568.8 MiB | **82.5 MiB** | 556.0 MiB | 385.2 MiB *(cg peak)* | TreeDB **`1.96×` lower** than `codebase-memory-mcp`, **`2.89×` lower** than CodeGraph |
| **Symbol Lookup (`p50`)** | **0.13 ms** | 1.43 ms (`1.5 MiB`) | 111.82 ms | 1.02 ms\* | 0.36 ms | 11.87 ms / 577.78 ms | **TreeDB Warm RPC #1** (`91×` < `codebase-memory-mcp`, `7.85×` < CodeDB, `860×` < CodeGraph) |
| **Callers (`p50`)** | **0.17 ms** | 1.47 ms (`1.6 MiB`) | 95.94 ms | 1.14 ms\* | N/A | 10.99 ms / 584.14 ms | **TreeDB Warm RPC #1** (`64.6×` < `codebase-memory-mcp`, `6.71×` < CodeDB, `564×` < CodeGraph) |
| **Blast Radius / Impact (`p50`)** | **0.28 ms** | 1.63 ms (`1.6 MiB`) | 93.37 ms | 1.13 ms\* | N/A | 11.04 ms / 580.87 ms | **TreeDB Warm RPC #1** (`39.4×` < `codebase-memory-mcp`, `4.04×` < CodeDB, `333×` < CodeGraph) |
| **Call Path `SearchUnified -> SearchCode` (`p50`)** | 1.49 ms | 2.92 ms (`1.5 MiB`) | 254.91 ms | **1.18 ms\*** | N/A | 16.34 ms / 580.01 ms | TreeDB Warm RPC **`11.0×` faster** than `codebase-memory-mcp`, **`171×` faster** than CodeGraph |
| **Exact Phrase / Search (`p50`)** | 2.62 ms | 4.08 ms (`1.6 MiB`) | 94.05 ms | **1.16 ms\*** | 1.60 ms | 22.76 ms / 581.28 ms | TreeDB Warm RPC **`8.69×` faster** than `codebase-memory-mcp`, **`35.9×` faster** than CodeGraph |
| **Unindexed Feature-Branch Freshness** | **PASS (`9.23 ms` / `3.02 ms`, `drift: false`)** | **PASS (`10.30 ms`)** | FAIL (stale) | FAIL (stale) | No git overlay\*\* | FAIL (stale) | **Only TreeDB proves `drift: false` without re-indexing** |

*(TreeDB Cold `--direct` on `treedb-repo-mcp`: `17.00 ms` symbol, `16.66 ms` callers, `16.30 ms` blast radius, `18.77 ms` call path, `25.48 ms` phrase; Warm Go CLI: `7.06–9.65 ms`.)*

---

## 2. Corpus 2 — Large Systems Repo (`snissn/gomap`, `13,346` tracked files, `af7b10e`)

| Metric | TreeDB Warm RPC | TreeDB Thin C CLI | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | XERJ `v1.0.0-rc.105` (HTTP) | `codebase-memory-mcp` `v0.12.1` (MCP RPC / CLI) | Takeaway |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| **Cold Index Time** | **26.46 s** (`26.462 s`) | 26.46 s | 77.51 s | **5.33 s** | 437.17 s (`7.3 min`)\*\*\* | 57.24 s (`57.241 s`) | TreeDB **`2.16×` faster** than `codebase-memory-mcp`, **`2.93×` faster** than CodeGraph, **`16.5×` faster** than XERJ |
| **Index Disk (`du`)** | **331.73 MiB** | 331.73 MiB | 736.39 MiB | 705.58 MiB | 1,395.60 MiB | 3,012.27 MiB (`2.94 GiB`) | **TreeDB #1 smallest** (`2.13×` < CodeDB, `2.22×` < CodeGraph, `4.21×` < XERJ, **`9.08×` < `codebase-memory-mcp`**) |
| **Index Peak RSS / Cgroup Peak** | **1,106.8 MiB** (`969.0` anon) | 1,106.8 MiB | 4,437.5 MiB | 2,279.4 MiB | 7,247.2 MiB | 8,076.5 MiB *(cg peak)* | **TreeDB #1 lowest RAM** (`2.06×` < CodeDB, `4.01×` < CodeGraph, `6.55×` < XERJ, **`7.30×` < `codebase-memory-mcp`**) |
| **Symbol Lookup (`p50`)** | **0.48 ms** | 3.56 ms (`1.5 MiB`) | 130.51 ms | 0.94 ms\* | 3.30 ms | 85.50 ms / 577.96 ms | **TreeDB Warm RPC #1** (`1.96×` < CodeDB, `6.88×` < XERJ, **`178×` < `codebase-memory-mcp`**, `272×` < CodeGraph) |
| **Callers (`p50`)** | **0.40 ms** | 3.22 ms (`1.6 MiB`) | 116.70 ms | 1.00 ms\* | N/A | 11.28 ms / 578.72 ms | **TreeDB Warm RPC #1** (`2.50×` < CodeDB, **`28.2×` < `codebase-memory-mcp`**, `292×` < CodeGraph) |
| **Blast Radius / Impact (`p50`)** | 7.28 ms (`57.4 KB`) | 11.33 ms (`1.6 MiB`) | 150.52 ms (`1.44 MB`) | **1.21 ms\*** (`8.8 KB`) | N/A | 11.24 ms / 577.84 ms | TreeDB Warm RPC **`1.54×` faster** than `codebase-memory-mcp`, **`20.7×` faster** than CodeGraph |
| **Call Path `Open -> Checkpoint` (`p50`)** | 4.72 ms | 8.10 ms (`1.5 MiB`) | 1,379.49 ms | **1.13 ms\*** | N/A | 638.43 ms / 1,079.02 ms | TreeDB Warm RPC **`135×` faster** than `codebase-memory-mcp`, **`292×` faster** than CodeGraph |
| **Exact Phrase / Search (`p50`)** | 25.48 ms | 28.37 ms (`1.6 MiB`) | 80.75 ms | **0.90 ms\*** | 6.39 ms | 426.46 ms / 829.31 ms | TreeDB Warm RPC **`16.7×` faster** than `codebase-memory-mcp`, **`3.17×` faster** than CodeGraph |
| **Unindexed Feature-Branch Freshness** | **PASS (`23.62 ms` / `8.33 ms`, `drift: false`)** | **PASS (`30.37 ms`)** | FAIL (stale) | FAIL (stale) | FAIL (stale) | FAIL (stale) | **Only TreeDB proves `drift: false` on `13.3k` files without re-indexing** |

*(TreeDB Cold `--direct` on `gomap`: `28.00 ms` symbol, `28.14 ms` callers, `39.99 ms` blast radius, `35.10 ms` call path, `97.76 ms` phrase; Warm Go CLI: `12.51–40.15 ms`; Steady Daemon RSS: `179.4 MiB` vs XERJ `3,270.4 MiB`.)*

---

## 3. Capabilities & Honest Trade-Offs

| Capability | `treedb-repo-mcp` (Pure TreeDB) | CodeGraph `v1.6.7` | CodeDB `v0.2.5864` | XERJ `v1.0.0-rc.105` | `codebase-memory-mcp` `v0.12.1` |
| --- | :---: | :---: | :---: | :---: | :---: |
| AST Symbols + Callers + Blast Radius + Call Path | **Yes** (`code_graph` + `find_symbol`) | Yes | Yes | Symbols only (no AST call graph) | Yes (`search_graph` + `trace_path` + Cypher `query_graph`) |
| **Commit-Pinned Fail-Closed `ref=<sha>` Branch Overlay** | **Yes (`drift: false`)** | No | No | No | No |
| **Zero In-RAM Sidecar Indexes (Bounded Native Cache Only)** | **Yes (`179.4 MiB` steady RSS on `13.3k` files)** | No (`4.33 GiB` index RSS) | No (in-RAM daemon grows with repo) | No (`3.19 GiB` steady RSS) | No (`7.89 GiB` index cgroup peak on `13.3k` files) |
| **GitHub Issues / PRs / Reviews + Bot Filtering** | **Yes (`0%` bot leaks)** | No | No | No | No |
| **Code-Linked Agent Memory + `[STALE CODE]` Drift Warning** | **Yes (8 memory tools)** | No | No | No | ADR notes only (`manage_adr`), no code-drift check |
| **Persistent Compressed Disk Footprint (`13.3k` files)** | **331.7 MiB** | 736.4 MiB | 705.6 MiB | 1,395.6 MiB | 3,012.3 MiB (`2.94 GiB`) |
| **Indexing Peak RAM (`13.3k` files)** | **1,106.8 MiB** | 4,437.5 MiB | 2,279.4 MiB | 7,247.2 MiB | 8,076.5 MiB (`7.89 GiB`) |

### Honest Caveats
- **\*Daemon-backed vs. cold CLI opens:** CodeDB's CLI talks to a persistent in-memory background daemon (`~0.9–1.2 ms` CLI latency on `gomap`, `1.0 MiB` client RSS). CodeGraph opens SQLite fresh per invocation. `codebase-memory-mcp` spawns a detached background worker/daemon; we report its **Warm MCP stdio JSON-RPC** latency (`11.2–638.4 ms` on `gomap`, the exact path used by Claude Code / Codex / Cursor) alongside Warm CLI (`578–1,079 ms`) and capture its true worker+CLI indexing RAM (`8,076.5 MiB` on `gomap`) via `systemd-run --user --scope` cgroup `memory.peak`.
- **\*\*XERJ branch freshness on `treedb-repo-mcp`:** XERJ has no git-overlay freshness (confirmed `FAIL` on `gomap`). On `treedb-repo-mcp`, `run_compare.py` itself is tracked in the repo and contains the literal string `"bench_freshness_tmp.go"`, causing `xerj search` to match `run_compare.py` rather than the newly committed branch file.
- **\*\*\*XERJ `autoindex` on `gomap`:** XERJ indexed `1.36 GiB` of data in `437.17 s` (`7.08 GiB` combined peak RSS) and served all symbol and phrase queries cleanly (`ok: true`), though `xerj autoindex` exited non-zero (`index_ok: false`) due to skipped/errored files.
- **Where each engine shines:**
  - **CodeDB** shines on pure Zig indexing speed (`0.20 s` / `5.33 s`) and sub-millisecond in-RAM queries (`0.90–1.21 ms`) on repos that fit comfortably in RAM.
  - **`codebase-memory-mcp`** shines on broad 66-language / 45-IDE auto-install polish, Cypher `query_graph` flexibility, and fast `kubernetes` indexing (`39.4 s`), at the cost of `7.3×` higher indexing RAM and `9.1×` larger SQLite disk on `gomap` (`2.94 GiB` vs. `331.7 MiB`), no unindexed branch freshness, and OOM-kill under `4 GiB` on Linux (`97k` files).
  - **XERJ** shines on Elasticsearch-compatible full-text HTTP search when RAM and disk are unconstrained and AST call-graph traversal is not needed.
  - **CodeGraph** shines on single-tool `codegraph_explore` UX and framework-aware route tracing.
  - **TreeDB (`treedb-repo-mcp`)** wins decisively on **disk footprint** (`331.7 MiB` — `2.13×–9.08×` smaller than all 4 competitors), **indexing peak RAM** (`1,106.8 MiB` — `2.06×–7.30×` lower than all 4 competitors), **#1 fastest warm `symbol` (`0.13–0.48 ms`) and `callers` (`0.17–0.40 ms`)**, **only engine passing commit-exact `drift: false` branch freshness**, and **the only engine surviving 32k–97k-file monorepos inside a `4 GiB` no-swap cap** (see [`../laptop-survival/`](../laptop-survival/)).

---

## Incremental Reproduction (Run Only One Engine Without Re-Running Others)

```sh
# Re-benchmark only treedb (or add a single new engine) and merge into existing results.json:
python3 benchmarks/vs-codegraph-codedb/run_compare.py \
  --engines codebase_memory \
  --codebase-memory-bin /path/to/codebase-memory-mcp \
  --merge-into benchmarks/vs-codegraph-codedb/results.json \
  --out benchmarks/vs-codegraph-codedb/results.json \
  --iters 15
```
