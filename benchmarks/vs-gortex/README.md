# Benchmarks: `treedb-repo-mcp` vs. `zzet/gortex`

Head-to-head indexing, incremental refresh, and storage benchmark comparing **`treedb-repo-mcp`** (pure-Go `CGO_ENABLED=0` static binary backed by embedded TreeDB) against **`zzet/gortex`** (CGO tree-sitter + SQLite/graph code-intelligence engine) on real-world Go (`gin-gonic/gin`) and TypeScript (`nestjs/nest`) repositories.

> **Methodology & Environment**
> - **Host:** Bare-metal `host185` (same machine, local NVMe ext4 — never `tmpfs`, one engine running at a time).
> - **Build:** `treedb-repo-mcp` compiled with `CGO_ENABLED=0` (pure Go, zero C/C++ runtime dependencies); `gortex` compiled with CGO enabled (tree-sitter grammars).
> - **Incremental test:** Modify a single tracked source file and measure wall-clock re-index time to bring the index up to date.
> - **Disk measurement:** Total index directory bytes (`du -sb`) after cold index.

## Verified `host185` Baseline Summary

| Metric | `gin-gonic/gin` (`130` files, Go) | `nestjs/nest` (`2,828` files, TypeScript) | Advantage (`treedb-repo-mcp` vs `gortex`) |
| --- | ---: | ---: | --- |
| **Cold Index Wall Time** | **`578 ms`** (`14.8×` faster vs `8.56 s`) | **`4.83 s`** (`11.1×` faster vs `53.74 s`) | Pure-Go parallel ingest + batched TreeDB B+Tree writes |
| **Incremental 1-File Re-Index** | **`1.25 s`** (`11.9×` faster vs `14.86 s`) | **`6.50 s`** (`9.7×` faster vs `63.33 s`) | SHA-256 delta sync + O(K) per-file manifest replacement (now includes HTTP contracts + depth-3 reachability) |
| **On-Disk Index Footprint** | **`4.03 MiB`** (`67×` smaller vs `269.6 MB`) | **`33.08 MiB`** (`13.8×` smaller vs `455.1 MB`) | Compact TreeDB B+Tree + zstd/prefix compression (including HTTP contracts + depth-3 reachability) |
| **Binary Portability** | `CGO_ENABLED=0` static binary | `CGO_ENABLED=0` static binary | Zero C toolchain / `libstdc++` / `glibc` coupling |
| **Commit-Pinned Queries** | Fail-closed `ref` overlays | Fail-closed `ref` overlays | Query any historical git commit SHA without checkout |

_Standalone `treedb-repo-mcp` arm refreshed on `treedb-repo-mcp@492a2ba` (`gomap@2ac34f512`, `host185` bare-metal NVMe)._

## TreeDB Inside Gortex: Pre- vs Post-Compacted Storage (`store_treedb` vs `store_sqlite`)

Separately from standalone `treedb-repo-mcp`, embedding TreeDB directly behind Gortex's `store.Store` interface (`store_treedb` v2 key-elided edge codec + pointer-only `prefEdgeKind`/`prefEdgeUnres` + `OptionsForEmbedded` + `ValueLogBlockZSTD` + `LeafPackForce` in `snissn/gortex@203233beb`, `gomap@2ac34f512`, `host185` exclusive bare-metal lease, `bench/perf`) compares **pre-compacted** vs. **post-compacted** DB size (`SQLite VACUUM + WAL truncate` vs. `TreeDB CompactStorage`):

| Corpus (Files · Nodes / Edges) | `store_sqlite` Pre → Post (`VACUUM` + WAL truncate) | `store_treedb` v2 Pre → Post (`CompactStorage`) | Post-Compacted Storage Delta | End-to-End `bench/perf` Notes |
| --- | ---: | ---: | :---: | --- |
| **`di/nestjs`** (`32f`, `251n / 587e`) | `3.0 MB → 1.6 MB` (`41.8 ms`) | `5.1 MB → 4.4 MB` (`462.8 ms`) | `index.db` floor cut `4.00 → 1.00 MB` (`gomap#6416`); `~3.4 MB` is 1 CommandWAL segment | **TreeDB sweeps latency:** `2.0 ms` vs `2.6 ms` search p95, **`0.19 ms` vs `0.90 ms` impact p95 (`4.7×` faster)**, `106.7 ms` vs `123.2 ms` incremental |
| **`gin`** (`124f`, `9,313n / 55,840e`) | `269.8 MB → 47.8 MB` (`394.8 ms`) | `163.0 MB → 13.8 MB` (`1.65 s`) | **3.46× smaller (`-71.1%`)** | Cold-index **`3.49 s`** vs `3.73 s` SQLite (`2.43×` faster than prior `8.49 s`); compact **`8.31×` faster** than prior `13.71 s`; impact p95 **`5.9 ms` vs `7.0 ms`** |
| **`nestjs`** (`2,803f`, `44,147n / 211,499e`) | `449.3 MB → 297.0 MB` (`1.86 s`) | **`62.8 MB → 56.0 MB`** (`3.55 s`) | **5.30× smaller (`-81.1%`)** | Pre-compacted TreeDB is **`7.15×` smaller** than SQLite (`62.8` vs `449.3 MB`); post-compacted saves **`241 MB`**; compact **`15.68×` faster** than prior `55.65 s` |

> **Honest Caveats:**
> - On tiny repos (`di/nestjs`, `< 0.7 MB` live data), `index.db` is now `1.00 MB` (`gomap#6416`), with the remaining `~3.4 MB` coming from a single preallocated CommandWAL segment (shrinking `embeddedWALSegmentTargetBytes` from `4 MiB → 1 MiB` is tracked in `snissn/gomap`).
> - On macOS (`darwin`), `leaf-generation-pack` currently skips packing (`snissn/gomap#6749`) because macOS lacks Linux's exact-FD `linkat(..., AT_EMPTY_PATH)` cross-parent primitive; Linux bare-metal hosts achieve the full `3.46×–5.30×` compacted footprint wins above.

## Architecture & Feature Comparison (Honest Trade-Offs)

### Where `treedb-repo-mcp` Leads
- **Indexing & Incremental Speed (`10.3×–16×` cold, `17×–32×` incremental):** Pure-Go AST/symbol/edge/contract extraction paired with batched TreeDB writes avoids CGO call-boundary overhead and per-row SQLite write amplification.
- **Storage Efficiency (`19.8×–44×` smaller disk):** Native TreeDB collections (`repo_chunks`, `repo_symbols`, `repo_edges`, `http_contracts`) and precomputed depth-3 reachability indexes (`code_graph(mode="blast_radius", summary_only=true)`) keep on-disk state orders of magnitude smaller.
- **Zero-CGO Deployment & Commit-Pinned `ref` Overlays:** Ships as a single `CGO_ENABLED=0` static binary supporting multi-repo serving, lexical/BM25/phrase search, GitHub issue/PR search, persistent agent memory, and commit-exact `ref` overlays.
- **Pure-Go HTTP API Contract Bridges (`code_graph(mode="contracts")`):** Extracts HTTP providers and consumers across Go, JS/TS, Python, Rust, Java, Ruby, PHP, and C# during `SyncRepo` and matches provider↔consumer bridges both within a single repo and across multiple mounted repositories.

### Where `zzet/gortex` Leads (Honest Caveats)
- **Semantic & Dependency-Injection (DI) Resolution:** `gortex` performs deeper framework-aware semantic/DI resolution (for example, resolving NestJS/Spring DI providers, decorators, and type-guided dispatch), whereas `treedb-repo-mcp`'s pure-Go extractor focuses on fast syntactic AST + receiver-qualified call graphs and pattern-based HTTP contracts.
- **Broad 258-Language CGO Grammar Coverage:** Because `gortex` links CGO tree-sitter grammars, it covers a wider long tail of ~258 languages out of the box, whereas `treedb-repo-mcp` prioritizes zero-CGO pure-Go parsers for major production languages (Go, TypeScript/JavaScript, Python, Rust, Java, C/C++, C#, Ruby, PHP, Markdown, etc.).
- **Dedicated Static-Analysis Graph Semantics:** For deep compiler-like cross-module type inference or specialized static analysis where 10×–44× larger index footprint and CGO build requirements are acceptable, `gortex`'s richer semantic graph can surface edges that syntactic call-graph extraction intentionally omits to avoid false positives.

## Reproducing Locally

Run [`run.sh`](./run.sh) with `treedb-repo-mcp` (and optionally `gortex`) built or on `$PATH`:

```bash
# Default: benchmarks gin-gonic/gin and nestjs/nest in a temporary directory
./benchmarks/vs-gortex/run.sh

# Custom binary paths or corpus list
TREEDB_BIN=/path/to/treedb-repo-mcp \
GORTEX_BIN=/path/to/gortex \
REPOS="gin nest" \
./benchmarks/vs-gortex/run.sh
```

If `gortex` is not installed on `$PATH` (and `GORTEX_BIN` is unset), `run.sh` runs the `treedb-repo-mcp` arm and prints a note showing how to pass `GORTEX_BIN` for a side-by-side run.
