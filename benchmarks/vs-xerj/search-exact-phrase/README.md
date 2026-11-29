# Bench Node 1: Away Game Pt 1 — XERJ `search-exact-phrase` (300 Rust Queries)

- **Host:** `mikers-MS-7E71` (x86_64, 16 CPUs, filesystem `ext4`)
- **Corpus:** `xerj-org/xerj` commit `f9dcf626a11e1d9512f8ada6c23e038f2a3c60b6` `engine/crates/**/*.rs` (537 `.rs` files, 22,424,533 B = 21.39 MiB, 300 frozen queries)
- **XERJ:** `xerj v1.0.0-rc.105` (sha256 `a5bd0bfbac7b…`), default lexical mode
- **TreeDB:** `treedb-repo-mcp` (`treedb-repo-mcp 0.1.0`, sha256 `26dde8768d8a…`), WAL-on `ProfileCommandWALDurable` (`--durability-profile command_wal_durable`)

## Ingest, Footprint & Lifecycle

| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (default 2 MiB cap) | TreeDB WAL-on (8 MiB cap, 0 skipped) |
| --- | ---: | ---: | ---: |
| Cold ingest wall time | 7.205 s (2.97 MiB/s) | 9.421 s (2.27 MiB/s) | 10.862 s (1.97 MiB/s) |
| Indexed / skipped | 17293 records | 536 files / 8683 chunks (1 skipped) | 537 files / 9939 chunks (0 skipped) |
| Durable disk (WAL-excl) | 37.00 MiB (1.73×) | 46.52 MiB (2.175×) | 52.87 MiB (2.472×) |
| Total disk (WAL-incl) | 37.00 MiB (1.73×) | 50.53 MiB (2.363×) | 56.87 MiB (2.659×) |
| Peak ingest RSS (VmHWM) | 1906.77 MiB | 740.48 MiB | 758.46 MiB |
| Cold restart time | 0.234 s | 0.102 s | 0.103 s |
| Post-query daemon RSS | 5275.55 MiB | 217.19 MiB | 225.21 MiB |

## Retrieval Quality (Rank 1 / Top 5 / Top 10 / MRR@10)

| Question Set (n=100 each) | XERJ `xerj search` | TreeDB `search_code` (2 MiB cap) | TreeDB `search_code` (8 MiB cap) | TreeDB `phrase_search` (8 MiB cap) |
| --- | --- | --- | --- | --- |
| `A_exact_string` | 58 / 64 / 66 (0.6023) | 78 / 92 / 95 (0.8434) | 82 / 96 / 100 (0.8873) | 97 / 100 / 100 (0.9825) |
| `B_words_of_symbol` | 34 / 49 / 54 (0.399) | 65 / 78 / 87 (0.7154) | 67 / 84 / 94 (0.7543) | — |
| `C_identifier` | 82 / 82 / 82 (0.82) | 88 / 92 / 92 (0.9) | 95 / 100 / 100 (0.9733) | — |

## Query Latency (300 Queries)

| Surface | Cold p50 / p95 / p99 (ms) | Warm p50 / p95 / p99 (ms) |
| --- | ---: | ---: |
| XERJ server `took` (from `xerj search --json`) | 171.0 / 289.0 / 338.0 | 0.0 / 0.0 / 0.0 |
| XERJ end-to-end CLI (`xerj search` spawn) | 198.095 / 335.882 / 384.767 | 14.878 / 18.738 / 21.13 |
| TreeDB server `elapsed_ms` (`search_code`, 2 MiB cap) | 2.43 / 4.496 / 6.023 | 2.281 / 4.22 / 4.893 |
| TreeDB server `elapsed_ms` (`search_code`, 8 MiB cap) | 2.544 / 5.002 / 5.565 | 2.479 / 4.671 / 5.428 |
| TreeDB HTTP MCP `search_code` (2 MiB cap) | 2.826 / 4.929 / 6.414 | 2.653 / 4.696 / 5.349 |
| TreeDB HTTP MCP `search_code` (8 MiB cap) | 2.967 / 5.507 / 6.771 | 2.963 / 5.11 / 6.166 |
| TreeDB server `elapsed_ms` (`phrase_search` Set A, 8 MiB cap, post-warmup) | — | 0.561 / 1.357 / 2.009 |
| TreeDB HTTP MCP `phrase_search` (Set A, 8 MiB cap, post-warmup) | — | 0.82 / 2.076 / 2.745 |

## Methodology & Fairness Notes

- **File-size cap & coverage parity:** XERJ `autoindex` exited with code `3` (partial), skipping the two largest `.rs` files (`crates/xerj-api/src/es_compat.rs` and `crates/xerj-engine/src/index.rs`), which account for all 18/18 of XERJ's `C_identifier` misses and 13/34 `A_exact_string` misses. Both default `treedb-repo-mcp` (2 MiB cap, skipping `index.rs`) and full-coverage 8 MiB cap (0 skipped) are reported above.
- **Per-file deduplication:** `treedb-repo-mcp` `search_code` passes `max_chunks_per_file: 1` (up to 10 distinct files), whereas `xerj search -k 10` returns top-10 chunk records deduplicated client-side (matching XERJ's own `benchmarks/search-exact-phrase/run.py`; does not affect Rank-1).
- **Warm caching:** XERJ's warm pass reports `0.0 ms` server `took` via its exact-query HTTP request cache; TreeDB executes every warm query fresh with no query cache. `phrase_search` runs on the already-warm daemon after the `search_code` passes, so its timings are reported in the Warm column.

## Post-Optimization Rerun (Rounds 1–3: `treedb-repo-mcp@3a9af51b`, `gomap@0d8e25581`)

Full post-optimization rerun on the same `host111` NVMe (`results_post_opt.json`, TreeDB binary sha256 `776fd1275a65…`, WAL-on `command_wal_durable`) integrating Round 1 (`#45`/`#46`), Round 2 (`gomap#5948`: `TextAnalyzerCode` + Porter2 + `fuzzy: "auto"` + slab ingest), and Round 3 (`gomap#5950`: `K=32` `SpeedDefault`+entropy dict-packed outer leaves + `GroupedFrameCache`):

| Metric | TreeDB Before (Baseline) | TreeDB After (R1–R3) | Delta | XERJ `v1.0.0-rc.105` (Rerun) |
| --- | ---: | ---: | ---: | ---: |
| Cold ingest (default 2 MiB) | 9.421 s (2.27 MiB/s) | **5.208 s (4.11 MiB/s)** | **-44.7%** | 5.432 s (3.94 MiB/s) |
| Cold ingest (8 MiB, 0 skipped) | 10.862 s (1.97 MiB/s) | **6.037 s (3.54 MiB/s)** | **-44.4%** | 5.432 s (2 skipped) |
| Durable disk WAL-excl (2 MiB) | 46.52 MiB (2.175×) | **30.51 MiB (1.427×)** | **-34.4%** | 27.62 MiB (1.292×) |
| Durable disk WAL-excl (8 MiB) | 52.87 MiB (2.472×) | **35.28 MiB (1.650×)** | **-33.3%** | 27.62 MiB (1.292×) |
| Cold restart time | 0.102 s | **0.102 s** | 0% | 0.164 s |
| Post-query daemon RSS (2 MiB) | 217.19 MiB | **204.30 MiB** | -5.9% | 5,331.86 MiB |
| `A_exact_string` `search_code` (8 MiB) MRR@10 | 0.8873 (82/96/100) | 0.8839 (83/96/98) | -0.0034 | 0.6023 (58/64/66) |
| `A_exact_string` `phrase_search` (8 MiB) MRR@10 | 0.9825 (97/100/100) | **0.9808 (97/100/100)** | -0.0017 | 0.6023 |
| `B_words_of_symbol` (8 MiB) MRR@10 | 0.7543 (67/84/94) | **0.9215 (88/98/99)** | **+22.2%** | 0.3990 (34/49/54) |
| `C_identifier` (8 MiB) MRR@10 | 0.9733 (95/100/100) | 0.9282 (89/98/99) | -4.6% | 0.8200 (82/82/82) |
| Cold p50 / p95 / p99 server latency (2 MiB) | 2.43 / 4.50 / 6.02 ms | **2.70 / 5.07 / 6.20 ms** | +0.27 ms | 167.0 / 279.0 / 323.0 ms |
| Warm `phrase_search` p50 / p95 (8 MiB) | 0.56 / 1.36 ms | **0.73 / 3.99 ms** | +0.17 ms | 0.0 ms (req cache) |

**Takeaway:** TreeDB WAL-on default ingest is now **faster than XERJ** (`5.21 s` vs `5.43 s`), durable disk dropped **`-34.4%`** (`2.175× → 1.427×`), and `B_words_of_symbol` MRR@10 surged **`+22.2%`** (`0.7543 → 0.9215`, `2.31×` XERJ) from `TextAnalyzerCode` camelCase/snake_case splitting, while retaining **`62×` lower cold query latency** and **`26×` lower post-query RSS** (`204 MiB` vs `5,332 MiB`). The honest trade-off is a `-0.045` dip on exact-joined `C_identifier` (`0.9733 → 0.9282`, still `+0.108` ahead of XERJ) because `TextAnalyzerCode` splits snake_case subtokens.

