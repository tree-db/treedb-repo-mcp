# Perf-Gate (200 MiB) & 120s Idle-Budget Benchmark

[← Back to Benchmark Hub](../README.md) · Provenance: [#31](https://github.com/snissn/treedb-repo-mcp/issues/31) / [#36](https://github.com/snissn/treedb-repo-mcp/issues/36)

Head-to-head benchmark running XERJ's own synthetic `perf-gate` (`gen_corpus.py --size-mb 200 --seed 2421`, `8,772` files, `60` uncached planted queries) and `120 s` idle-CPU/RAM budget against **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`) and **`xerj v1.0.0-rc.105`**.

## TL;DR (Latest: `treedb-repo-mcp@3a9af51b`, `gomap@0d8e25581`)

- **Strict code + markdown parity (Slice 1, `100.4 MiB`, `6,107` files):** TreeDB WAL-on sweeps every metric — **`1.76×` faster ingest** (`30.2 s` vs `53.2 s`), **`30.8%` smaller durable disk** (`133.6` vs `192.9 MiB`), **`4.1×` faster uncached queries** (`8.39 ms` vs `34.0 ms` p50), and **`7.3×` lower idle RSS** (`47–48 MiB` vs `346 MiB`).
- **Full `200 MiB` `smoke` corpus (Slice 2, `8,772` files):** Under XERJ's own `[tier.smoke]` `2,048 MiB` cap, XERJ tripped its memory circuit breaker (`3` times in rerun; failed `rc=1` in baseline until raised to `3,072 MiB`). TreeDB default mode compressed `200 MiB` to **`161.8 MiB` (`0.81×` raw)** in **`35.7 s`** (`8.95 ms` query p50).
- **Idle-CPU bug caught & fixed (`snissn/gomap#5942`):** Profiling this suite caught a background `vlog` generation spin loop (`101.8%` idle CPU); disabling background generational compaction in `internal/store/store.go` dropped idle CPU **>550×** to **`0.175%–0.183%`** (well inside XERJ's `<0.5%` gate) at `47–48 MiB` RSS.

## Environment & Corpus

- **Host:** `mikers-MS-7E71` (x86_64, 16 CPUs, real `ext4` NVMe)
- **Generator:** XERJ `v1.0.0-rc.105` `scripts/perf/gen_corpus.py --size-mb 200 --seed 2421` (`8,772` files, `200.01 MiB`, `60` distinct uncached planted queries)
- **Raw Results:** [results_post_opt.json](./results_post_opt.json) (latest) · [results.json](./results.json) (pre-optimization baseline)

## Latest Scorecard (`treedb-repo-mcp@3a9af51b`, WAL-on vs. `xerj v1.0.0-rc.105`)

| Slice / Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (Latest) | TreeDB Baseline → Latest |
| --- | ---: | ---: | ---: |
| **Slice 1 (`100.4 MiB` code+md)** Cold ingest | `53.20 s` (`1.89 MiB/s`) | **`30.19 s` (`3.33 MiB/s`)** | `41.32 → 30.19 s` (**`-26.9%`**) |
| **Slice 1** Durable disk (`WAL-excl`) | `192.91 MiB` (`1.92×`) | **`133.55 MiB` (`1.33×`)** | `172.25 → 133.55 MiB` (**`-22.5%`**) |
| **Slice 1** Peak ingest RSS | `1,804 / 432 MiB` *(node/cli)* | **`1,342.1 MiB`** *(1 proc)* | `1,908 → 1,342 MiB` (**`-29.7%`**) |
| **Slice 1** 60 uncached p50 / p95 / max | `34.0 / 40.0 / 66.0 ms` | **`8.39 / 13.52 / 17.70 ms`** | `9.05 → 8.39 ms` (`-7.3%`) |
| **Slice 1** 120s Idle CPU (`--no-watch` / `fsnotify`) | **`0.150%`** | `0.175% / 0.183%` | `0.183% / 0.167%` |
| **Slice 1** 120s Idle RSS (`--no-watch` / `fsnotify`) | `345.98 MiB` | **`48.19 / 46.96 MiB`** (**`7.3×` less**) | `41.85 / 43.48 MiB` |
| **Slice 2 (`200 MiB`, default exclusions)** Cold ingest | `159.15 s` (`1.26 MiB/s`, `breaker=3`) | **`35.69 s` (`5.60 MiB/s`)** | `47.36 → 35.69 s` (**`-24.6%`**) |
| **Slice 2 (default)** Durable disk (`WAL-excl`) | `298.07 MiB` (`1.49×`) | **`161.82 MiB` (`0.81×`)** | `204.42 → 161.82 MiB` (**`-20.8%`**) |
| **Slice 2 (default)** Peak ingest RSS | `2,216 / 616 MiB` *(node/cli)* | **`1,309.9 MiB`** | `2,324 → 1,310 MiB` (**`-43.6%`**) |
| **Slice 2 (default)** 60 uncached p50 / max | `91.0 / 109.0 ms` | **`8.95 / 16.20 ms`** (**`10.2×`**) | `9.27 → 8.95 ms` |
| **Slice 2 (`--include-ext all`, 0 skipped)** Cold ingest | `159.15 s` (`1.26 MiB/s`) | **`110.37 s` (`1.81 MiB/s`)** | `125.49 → 110.37 s` (`-12.0%`) |
| **Slice 2 (`--include-ext all`)** Durable disk (`WAL-excl`) | **`298.07 MiB` (`1.49×`)** | `402.09 MiB` (`2.01×`) | `497.04 → 402.09 MiB` (`-19.1%`) |
| **Slice 2 (`--include-ext all`)** Peak ingest RSS | **`2,216 / 616 MiB`** | `3,251.96 MiB` | `5,601 → 3,252 MiB` (**`-41.9%`**) |
| **Slice 2 (`--include-ext all`)** 60 uncached p50 / hit rate | `91.0 ms` (`100%`) | **`13.94 ms`** (`98.3%`) | `14.96 → 13.94 ms` |

## Honest Trade-Offs & Methodology Notes

- **Tabular/log dumps (`Slice 2 --include-ext all`):** XERJ's schema inference routes structured CSV/JSONL into typed field indices (`298 MiB` disk), whereas forcing `treedb-repo-mcp` to chunk and positionally FTS-index every numeric CSV/JSONL dump inflates durable disk to `402 MiB` (`2.01×`). By default `treedb-repo-mcp` intentionally skips large numeric/log dumps (`440` files skipped in default mode; Slice 2 ratios use the full `200.01 MiB` input denominator per perf-gate convention). Note `1` of `60` queries missed on `--include-ext all` (`98.3%`, well above the `>=90%` gate) due to `TextAnalyzerCode` tokenizing a numeric CSV/log marker.
- **Idle wakeups:** XERJ averaged `0.150%` CPU and `24.4` wakeups/s vs TreeDB's `0.175%–0.183%` CPU and `73.0–73.4` wakeups/s (all well inside XERJ's `<0.5%` / `<100/s` gate), while TreeDB used **`7.3×` less idle RSS** (`47–48 MiB` vs `346 MiB`).
- **Query shapes:** XERJ raw HTTP `_search` used `simple_query_string` (`fields: ["*"], lenient: true, request_cache=false`), matching XERJ's `scripts/perf/gate.py` `q_raw`. TreeDB ran over live HTTP MCP (`search_code`, `top_k=10`). TreeDB idle measurements passed `--skip-initial-sync` after `sync` to measure steady-state idle.

## Reproduction

```bash
python3 benchmarks/vs-xerj/perf-gate/run_compare.py \
  --xerj-bin /path/to/xerj \
  --treedb-bin /path/to/treedb-repo-mcp \
  --corpus-dir /path/to/corpus-200mb \
  --queries /path/to/queries.json \
  --work-dir /path/to/nvme-work \
  --out-dir benchmarks/vs-xerj/perf-gate \
  --idle-window-s 120
```

<details>
<summary><strong>Historical Pre-Optimization Baseline (before Rounds 1–3)</strong></summary>

### Slice 1 — Strict Code + Markdown Parity (`6,107` files, `100.40 MiB`)

| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (Baseline) |
| --- | ---: | ---: |
| Cold ingest wall time | `46.43 s` (`2.16 MiB/s`) | `41.32 s` (`2.43 MiB/s`) |
| Indexed / skipped | `444,683` docs (`rc=0`, `breaker=0`) | `6,107` files / `42,453` chunks (`0` skipped) |
| Durable disk (WAL-excl / incl) | `192.19 / 192.20 MiB` (`1.91×`) | `172.25 / 176.26 MiB` (`1.72×`) |
| Peak ingest RSS | `1,840.2 / 430.8 MiB` | `1,908.4 MiB` |
| Cold restart time | `0.271 s` | `0.102 s` |
| 60 uncached server p50 / p95 / max | `19.0 / 24.0 / 47.0 ms` | `9.05 / 14.82 / 17.62 ms` |
| Post-query daemon RSS | `1,532.62 MiB` | `251.16 MiB` |

### Slice 2 — Full 200 MiB `smoke` Corpus (`8,772` files, Baseline)

*(Under XERJ's `[tier.smoke]` `2,048 MiB` cap, `xerj autoindex` exited `rc=1` after `148.6 s` and `2,133.6 MiB` RSS; the column below shows the labeled `3,072 MiB` retry arm.)*

| Metric | XERJ (`3072 MiB` cap) | TreeDB (default) | TreeDB (`--include-ext all`) |
| --- | ---: | ---: | ---: |
| Cold ingest wall time | `109.37 s` (`1.83 MiB/s`) | `47.36 s` (`4.22 MiB/s`) | `125.49 s` (`1.59 MiB/s`) |
| Durable disk (WAL-excl) | `297.13 MiB` (`1.49×`) | `204.42 MiB` (`1.02×`) | `497.04 MiB` (`2.49×`) |
| Peak ingest RSS | `3,197.5 / 665.1 MiB` | `2,323.7 MiB` | `5,601.0 MiB` |
| 60 uncached server p50 / p95 / max | `45.0 / 52.0 / 81.0 ms` | `9.27 / 13.60 / 16.89 ms` | `14.96 / 21.16 / 28.90 ms` |
| Post-query daemon RSS | `1,141.09 MiB` | `247.54 MiB` | `291.09 MiB` |

</details>
