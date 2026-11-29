# Exact Phrase & Rust Code Search Benchmark (300 Queries)

[← Back to Benchmark Hub](../README.md) · Provenance: [#30](https://github.com/snissn/treedb-repo-mcp/issues/30) / [#36](https://github.com/snissn/treedb-repo-mcp/issues/36)

Head-to-head benchmark running XERJ's own `search-exact-phrase` suite (`300` frozen Rust queries across `537` `.rs` files in `xerj-org/xerj`) against **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`) and **`xerj v1.0.0-rc.105`**.

## TL;DR (Latest: `treedb-repo-mcp@3a9af51b`, `gomap@0d8e25581`)

- **Faster ingest & compact disk:** TreeDB WAL-on default ingest beats XERJ (`5.21 s` vs `5.43 s`) with `30.51 MiB` (`1.43×` raw) WAL-excluded durable disk.
- **Large quality lead across all 3 query sets:** TreeDB reaches **`0.9808`** vs `0.6023` MRR@10 on `A_exact_string` (`phrase_search`), **`0.9215`** vs `0.3990` (**`2.31×`**) on `B_words_of_symbol` (`TextAnalyzerCode`), and **`0.9282`** vs `0.8200` on `C_identifier`.
- **62× lower cold query latency & 26× less daemon RAM:** `2.70 ms` vs `167.0 ms` cold server p50; `204.3 MiB` vs `5,331.9 MiB` (`5.21 GiB`) post-query daemon RSS.

## Environment & Corpus

- **Host:** `mikers-MS-7E71` (x86_64, 16 CPUs, real `ext4` NVMe)
- **Corpus:** `xerj-org/xerj` commit `f9dcf626a11e1d9512f8ada6c23e038f2a3c60b6` `engine/crates/**/*.rs` (`537` `.rs` files, `21.39 MiB`, `300` frozen queries via [run_compare.py](./run_compare.py))
- **Raw Results:** [results_post_opt.json](./results_post_opt.json) (latest) · [results.json](./results.json) (pre-optimization baseline)

## Latest Scorecard (`treedb-repo-mcp@3a9af51b`, WAL-on vs. `xerj v1.0.0-rc.105`)

| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (Latest) | TreeDB Baseline → Latest |
| --- | ---: | ---: | ---: |
| Cold ingest (default 2 MiB cap) | `5.43 s` (`3.94 MiB/s`) | **`5.21 s` (`4.11 MiB/s`)** | `9.42 s → 5.21 s` (**`-44.7%`**) |
| Cold ingest (8 MiB cap, 0 skipped) | `5.43 s` (`2` skipped) | `6.04 s` (`3.54 MiB/s`) | `10.86 s → 6.04 s` (**`-44.4%`**) |
| Durable disk WAL-excl (2 MiB cap) | **`27.62 MiB`** (`1.29×`) | `30.51 MiB` (`1.43×`) | `46.52 → 30.51 MiB` (**`-34.4%`**) |
| Durable disk WAL-excl (8 MiB cap) | `27.62 MiB` (`2` skipped) | `35.28 MiB` (`1.65×`) | `52.87 → 35.28 MiB` (**`-33.3%`**) |
| Cold restart time | `0.164 s` | **`0.102 s`** | `0.102 s → 0.102 s` |
| Post-query daemon RSS (2 MiB cap) | `5,331.86 MiB` (`5.21 GiB`) | **`204.30 MiB`** (**`26×` less**) | `217.19 → 204.30 MiB` (`-5.9%`) |
| `A_exact_string` `search_code` (8 MiB cap) MRR@10 (R@1/5/10) | `0.6023` (`58/64/66`) | **`0.8839` (`83/96/98`)** | `0.8873 → 0.8839` |
| `A_exact_string` `phrase_search` (8 MiB cap) MRR@10 (R@1/5/10) | `0.6023` (`58/64/66`) | **`0.9808` (`97/100/100`)** | `0.9825 → 0.9808` |
| `B_words_of_symbol` (8 MiB cap) MRR@10 (R@1/5/10) | `0.3990` (`34/49/54`) | **`0.9215` (`88/98/99`)** | `0.7543 → 0.9215` (**`+22.2%`**) |
| `C_identifier` (8 MiB cap) MRR@10 (R@1/5/10) | `0.8200` (`82/82/82`) | **`0.9282` (`89/98/99`)** | `0.9733 → 0.9282` (`-4.6%`) |
| Cold server latency p50 / p95 / p99 (2 MiB cap) | `167.0 / 279.0 / 323.0 ms` | **`2.70 / 5.07 / 6.20 ms`** (**`62×`**) | `2.43 → 2.70 ms` |
| Warm `phrase_search` p50 / p95 (8 MiB cap) | `0.0 ms` *(HTTP req cache)* | **`0.73 / 3.99 ms`** *(uncached)* | `0.56 → 0.73 ms` |

## Methodology & Honest Trade-Offs

- **File-size cap & coverage parity:** XERJ `autoindex` exited with code `3` (partial), skipping the two largest `.rs` files (`crates/xerj-api/src/es_compat.rs` and `crates/xerj-engine/src/index.rs`), which account for all `18/18` of XERJ's `C_identifier` misses and `13/34` `A_exact_string` misses. Both default `treedb-repo-mcp` (`2 MiB` cap, skipping `index.rs`) and full-coverage `8 MiB` cap (`0` skipped) are reported.
- **`TextAnalyzerCode` trade-off:** Splitting `camelCase`/`snake_case` subtokens lifted `B_words_of_symbol` MRR@10 by **`+22.2%`** (`0.7543 → 0.9215`), with a small `-0.045` dip on exact-joined `C_identifier` (`0.9733 → 0.9282`, still `+0.108` ahead of XERJ).
- **Per-file deduplication:** TreeDB `search_code` passes `max_chunks_per_file: 1` (up to `10` distinct files), whereas `xerj search -k 10` deduplicates client-side (matching XERJ's own `benchmarks/search-exact-phrase/run.py`; does not affect Rank-1).
- **Warm caching:** XERJ's warm pass reports `0.0 ms` server `took` via its exact-query HTTP request cache; TreeDB executes every warm query fresh with no query cache.

<details>
<summary><strong>Historical Pre-Optimization Baseline (before Rounds 1–3)</strong></summary>

### Ingest, Footprint & Lifecycle (Baseline)

| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (2 MiB cap) | TreeDB WAL-on (8 MiB cap, 0 skipped) |
| --- | ---: | ---: | ---: |
| Cold ingest wall time | `7.205 s` (`2.97 MiB/s`) | `9.421 s` (`2.27 MiB/s`) | `10.862 s` (`1.97 MiB/s`) |
| Indexed / skipped | `17,293` records | `536` files / `8,683` chunks (`1` skipped) | `537` files / `9,939` chunks (`0` skipped) |
| Durable disk (WAL-excl) | `37.00 MiB` (`1.73×`) | `46.52 MiB` (`2.175×`) | `52.87 MiB` (`2.472×`) |
| Total disk (WAL-incl) | `37.00 MiB` (`1.73×`) | `50.53 MiB` (`2.363×`) | `56.87 MiB` (`2.659×`) |
| Peak ingest RSS (`VmHWM`) | `1,906.77 MiB` | `740.48 MiB` | `758.46 MiB` |
| Cold restart time | `0.234 s` | `0.102 s` | `0.103 s` |
| Post-query daemon RSS | `5,275.55 MiB` | `217.19 MiB` | `225.21 MiB` |

### Retrieval Quality & Query Latency (Baseline)

| Question Set (n=100 each) | XERJ `xerj search` | TreeDB `search_code` (2 MiB) | TreeDB `search_code` (8 MiB) | TreeDB `phrase_search` (8 MiB) |
| --- | --- | --- | --- | --- |
| `A_exact_string` | `58 / 64 / 66` (`0.6023`) | `78 / 92 / 95` (`0.8434`) | `82 / 96 / 100` (`0.8873`) | `97 / 100 / 100` (`0.9825`) |
| `B_words_of_symbol` | `34 / 49 / 54` (`0.3990`) | `65 / 78 / 87` (`0.7154`) | `67 / 84 / 94` (`0.7543`) | — |
| `C_identifier` | `82 / 82 / 82` (`0.8200`) | `88 / 92 / 92` (`0.9000`) | `95 / 100 / 100` (`0.9733`) | — |

| Surface | Cold p50 / p95 / p99 (ms) | Warm p50 / p95 / p99 (ms) |
| --- | ---: | ---: |
| XERJ server `took` | `171.0 / 289.0 / 338.0` | `0.0 / 0.0 / 0.0` |
| XERJ end-to-end CLI (`xerj search`) | `198.1 / 335.9 / 384.8` | `14.9 / 18.7 / 21.1` |
| TreeDB HTTP MCP `search_code` (2 MiB) | `2.83 / 4.93 / 6.41` | `2.65 / 4.70 / 5.35` |
| TreeDB HTTP MCP `search_code` (8 MiB) | `2.97 / 5.51 / 6.77` | `2.96 / 5.11 / 6.17` |
| TreeDB HTTP MCP `phrase_search` (Set A, 8 MiB) | — | `0.82 / 2.08 / 2.75` |

</details>
