# Benchmarks: `treedb-repo-mcp` vs. XERJ

Head-to-head benchmark suite comparing **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`, single-store embedded TreeDB + Streamable HTTP MCP) against **`xerj v1.0.0-rc.105`** across five workloads spanning public academic IR benchmarks, XERJ's own benchmark harnesses, Linux kernel scale-up (`v6.12`), and real-world repository + GitHub archaeology.

> **Methodology & Fairness Guarantees**
> - **Same bare-metal host (`host111`):** `mikers-MS-7E71` (x86_64, 16 CPUs, 29.9 GiB RAM, real `ext4` NVMe — never `tmpfs`, one engine running at a time).
> - **Durable WAL-on TreeDB:** Every TreeDB run uses `ProfileCommandWALDurable` (`--durability-profile command_wal_durable`), reporting both WAL-excluded durable storage (`index.db` + `leaf_vlog` + `value_vlog` + `column_assets`) and WAL-included total disk.
> - **Identical GPU embedder for hybrid/vector runs:** Both engines hit the exact same local NVIDIA RTX 5060 `BAAI/bge-m3` (`1024` dims, `8192` max context tokens) OpenAI-compatible server.
> - **Frozen benchmark binary (`3a9af51b`) & post-benchmark updates:** All results below were measured on `treedb-repo-mcp@3a9af51b` (`gomap@0d8e25581`, tracked in [#36](https://github.com/snissn/treedb-repo-mcp/issues/36)). Two follow-up capabilities motivated by these benchmarks — focused passage projection ([#56](https://github.com/snissn/treedb-repo-mcp/issues/56)) and a pure-Go AST symbol-definition index ([#57](https://github.com/snissn/treedb-repo-mcp/issues/57)) — have since merged to `main` and are noted explicitly below without altering any historical measurement.

## Suite Map & Executive Summary

| Suite | Corpus & Workload | Key Headline Result (`treedb-repo-mcp` WAL-on vs. `xerj v1.0.0-rc.105`) | Report |
| --- | --- | --- | --- |
| **1. Exact Phrase & Code Search** | XERJ's own `xerj-org/xerj` Rust repo (`537` `.rs` files, `21.4 MiB`, `300` frozen queries) | TreeDB **faster ingest** (`5.21 s` vs `5.43 s`), **`2.31×` higher `B_words_of_symbol` MRR@10** (`0.9215` vs `0.3990`), **`0.9808` vs `0.6023`** exact-phrase MRR@10, **`62×` faster cold queries** (`2.7 ms` vs `167 ms`), **`26×` less daemon RSS** (`204 MiB` vs `5.21 GiB`). | [search-exact-phrase/README.md](./search-exact-phrase/README.md) |
| **2. Perf-Gate & 120s Idle Budget** | XERJ's `gen_corpus.py` `200 MiB` (`8,772` files, `60` uncached queries, `120 s` idle) | On strict code+markdown parity (`100.4 MiB`): TreeDB **`1.76×` faster ingest** (`30.2 s` vs `53.2 s`), **`31%` smaller disk** (`133.6` vs `192.9 MiB`), **`4.1×` faster queries** (`8.4 ms` vs `34.0 ms`), **`7.3×` less idle RSS** (`47–48 MiB` vs `346 MiB`). XERJ tripped its `2 GiB` memory breaker on the `200 MiB` tier. | [perf-gate/README.md](./perf-gate/README.md) |
| **3. BEIR Public Retrieval** | `NFCorpus` (`3.6k`), `SciFact` (`5.2k`), `FiQA-2018` (`57.6k`), shared `bge-m3`, `pytrec_eval` | **6-for-6 Lexical + Hybrid nDCG@10 sweep** (`NFCorpus` `0.3261/0.3513` vs `0.3016/0.3386`; `SciFact` `0.6960/0.7030` vs `0.6537/0.7016`; `FiQA` `0.2433/0.3660` vs `0.2390/0.3616`). On FiQA (`57.6k` docs): **`24.4×` faster hybrid p50** (`65.1 ms` vs `1,588 ms`) and **`+10.9%` vector-only nDCG@10** (`0.4116` vs `0.3710`). | [beir/README.md](./beir/README.md) |
| **4. Linux Kernel Gauntlet (`v6.12`)** | `torvalds/linux` `v6.12`: Featherweight (`7.08 MiB`, 5 rounds + 100 live commits) & Welterweight (`182.6 MiB`, `21,584` files) | Featherweight: TreeDB **`3.35×` faster ingest**, **`-37.1%` disk**, **`200×` faster exact phrase** (`2.27 ms` vs `454 ms`), **`23.6×` fresher live `fsnotify` updates** (`255 ms` vs `6,005 ms`), **`1.000` vs `0.762`** conceptual MRR@10. Welterweight: TreeDB **`5.59×` less peak ingest RSS** (`1.66` vs `9.30 GiB`) and **`479×` faster exact phrase** (`25.4 ms` vs `12.2 s`); XERJ hybrid **DNF under `6–8 GiB` caps** (`16.43 GiB` peak query RSS uncapped). | [linux-kernel/README.md](./linux-kernel/README.md) |
| **5. Home Turf (Repo + GitHub)** | `snissn/gomap` (`1,062.6 MiB` tracked) + `500` recent GitHub issues/PRs + `2,274` comments | TreeDB **`6.19×` faster ingest** (`37.9 s` vs `234.6 s`; XERJ DNF'd at `4 GiB` cap), **`4.80×` / `8.99×` smaller disk** (`181.5/185.5` vs `871.4/1,668.4 MiB`), **`18.3×` less daemon RSS** (`153 MiB` vs `2.73 GiB`), **`18.3×` faster code p50** (`6.58` vs `120.3 ms`), **`176×` tighter GitHub p95** (`15.8` vs `2,786 ms`), **`0%` vs `20.8%` bot leaks**, **`11.3×` leaner context**. | [home-turf/README.md](./home-turf/README.md) |

## Where Each Engine Wins (Honest Trade-Offs)

### Where `treedb-repo-mcp` Leads
- **Memory & Storage Efficiency:** `3×–26×` lower steady-state daemon RSS across all suites (`47–1,050 MiB` vs `346–8,457 MiB`) and `2×–9×` smaller durable disk on real repositories and hybrid indexes, with zero OOM/circuit-breaker failures under scale-up.
- **Exact Phrase & Hybrid Latency:** Native Block-Max WAND positional phrase search runs `200×–479×` faster on Linux kernel code (`2.3–25.4 ms` vs `454 ms–12.2 s`); hybrid search with `scalar_u8` quantized candidate generation runs `24.4×` faster on FiQA (`65 ms` vs `1.59 s`) and `1.3×–1.4×` faster on filtered kernel scopes.
- **Retrieval Quality on Public IR & Conceptual Code:** Sweeps all 6 BEIR Lexical + Hybrid nDCG@10 arms (`NFCorpus`, `SciFact`, `FiQA`) and leads Linux kernel `conceptual_flow` (`1.000` vs `0.762`).
- **Live Freshness & GitHub Ergonomics:** Sub-second `fsnotify` updates (`255 ms` vs `6,005 ms` manual reindex), native single-store GitHub issues/PRs/reviews/threads with `exclude_bots` (`0%` bot leaks vs `20.8%`), and `11×–58×` leaner agent context payloads.

### Where XERJ Leads (and What Changed After the Benchmarks)
- **Tiny-corpus lexical cold ingest & disk (`BEIR`):** On small 3k–57k short-doc JSONL corpora, XERJ's Rust/Tantivy lexical pipeline ingests faster (`1.1–2.8 s` vs `2.3–23.0 s`) and stores smaller lexical-only indexes (`4.5–32.9 MiB` vs `13.9–122.6 MiB`).
- **Warm cached / high-QPS lexical BM25 on large single-index corpora:** XERJ caches exact HTTP requests (`0.0 ms` warm `took`) and led warm multi-term BM25 concurrency on Welterweight (`434/801/1121` vs `106/594/702` QPS), whereas TreeDB led Featherweight `c=8`/`c=32` QPS (`1,903/1,979` vs `1,617/1,491`).
- **Structured tabular/log dumps (`perf-gate` Slice 2 `--include-ext all`):** XERJ's schema inference indexes numeric CSV/JSONL dumps more compactly (`298 MiB` vs `402 MiB`) than forcing positional FTS across every numeric log file; `treedb-repo-mcp` intentionally excludes numeric/log dumps by default.
- **Symbol-definition ranking (`symbol_def`, measured pre-#57):** On the frozen `3a9af51b` benchmark binary, XERJ beat TreeDB on Linux kernel `symbol_def` MRR@10 (`1.000` vs `0.6548`, though both hit `100%` Recall@5) and edged ahead `5/5` vs `4/5` Recall@5 on Home Turf Go symbol queries because XERJ used an AST symbol index (`xerj def`). **Since merged on `main`:** [#57](https://github.com/snissn/treedb-repo-mcp/issues/57) added a pure-Go (`CGO_ENABLED=0`, MIT-only) AST symbol-definition index (`repo_symbols`, `find_symbol`, single-identifier def-boost, `0` new embeddings) and [#56](https://github.com/snissn/treedb-repo-mcp/issues/56) added AST-clamped `response_mode="passage"` — directly closing that gap without XERJ's `~6×` chunk/embedding inflation.

## Directory Layout

- [`search-exact-phrase/`](./search-exact-phrase/README.md) — XERJ's 300-query Rust exact-phrase & identifier suite (`run_compare.py`, `results_post_opt.json`, `results.json`).
- [`perf-gate/`](./perf-gate/README.md) — XERJ's `200 MiB` synthetic perf-gate & 120s idle-budget suite (`run_compare.py`, `results_post_opt.json`).
- [`beir/`](./beir/README.md) — Public BEIR IR suite (`NFCorpus`, `SciFact`, `FiQA-2018`, `pytrec_eval`, `results_post_opt.json`).
- [`linux-kernel/`](./linux-kernel/README.md) — `torvalds/linux` `v6.12` Featherweight (`7.08 MiB`, 5 rounds) + Welterweight (`182.6 MiB`) scale-up (`run_compare.py`, verified ground-truth `questions_*.json`, `results_*.json`).
- [`home-turf/`](./home-turf/README.md) — `snissn/gomap` + 500 recent GitHub issues/PRs/comments end-to-end suite (`run_compare.py`, `results.json`).
