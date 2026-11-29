# Bench Node 4 (#33): Linux Kernel Gauntlet — Featherweight (`torvalds/linux` `v6.12`)

Head-to-head benchmark comparing **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`, commit `3a9af51b`, live Streamable HTTP MCP) against **`xerj v1.0.0-rc.105`** on a pinned Featherweight slice of `torvalds/linux` (`v6.12`, commit `adc218676eef25575469234709c2d87185ca223a`).

## Environment & Corpus

- **Host:** `mikers-MS-7E71` (`host111`, x86_64, 16 CPUs, real `ext4` NVMe — one engine at a time; throwaway DB directories deleted immediately after each run, `588 GiB` NVMe free verified)
- **Pinned Kernel Slice (`--tier featherweight`):** `mm/`, `kernel/sched/`, `Documentation/mm/` — **284 files, 7.08 MiB** raw text/code (note: `#33` originally estimated `~45 MB`; actual `v6.12` size of those exact three directories is `7.08 MiB` across `284` files, and Node 5 scales this up to Welterweight `182.62 MiB` and full `v6.12` Heavyweight `~1.5 GiB`)
- **Shared GPU Embedding Endpoint (Round 3):** Local NVIDIA RTX 5060 serving `BAAI/bge-m3` (`1024` dims, `8192` max context tokens, `chunk-size 3000` on TreeDB; `mode = "proxy"` on XERJ)
- **Harness & Ground Truth:**
  - Parameterized runner: [run_compare.py](./run_compare.py) (`--tier featherweight|welterweight|heavyweight`)
  - 20 verified `v6.12` questions (exact function/line `ground_truth_locations` verified on `adc218676eef`): [questions_featherweight.json](./questions_featherweight.json) (7 `symbol_def`, 6 `exact_trace`, 7 `conceptual_flow`)
  - 10 verified cross-subsystem Scale-Up questions for Node 5: [questions_scaleup.json](./questions_scaleup.json)
  - Raw JSON output: [results_featherweight.json](./results_featherweight.json)
  - Auto-generated tier report: [report_featherweight.md](./report_featherweight.md)

## Reproduction

```bash
python3 benchmarks/vs-xerj/linux-kernel/run_compare.py \
  --tier featherweight \
  --linux-repo /path/to/linux-v6.12 \
  --xerj-bin /path/to/xerj \
  --treedb-bin /path/to/treedb-repo-mcp \
  --questions benchmarks/vs-xerj/linux-kernel/questions_featherweight.json \
  --embed-url http://127.0.0.1:8089/v1 \
  --embed-model BAAI/bge-m3 \
  --work-dir /path/to/nvme/work-node4 \
  --out-dir /path/to/out-node4
```

## Full 5-Round Scorecard (Featherweight `v6.12`)

### Round 1 — Weigh-In (Lexical Ingest, Disk & Lifecycle)

| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (`command_wal_durable`) | Winner |
| --- | ---: | ---: | --- |
| Cold ingest wall time | `5.96 s` (`1.19 MiB/s`) | **`1.777 s` (`3.98 MiB/s`)** | **TreeDB (`3.35×` faster)** |
| Indexed / skipped | `29,547` docs (`1` index, `rc=0`) | `279` files / `3,052` chunks (`5` skipped) | Parity (5 non-code/build files excluded by TreeDB default filter) |
| Durable disk (WAL-excl) | `19.66 MiB` (`2.777×` raw) | **`12.37 MiB` (`1.747×` raw)** | **TreeDB (`-37.1%` smaller)** |
| Total disk (WAL-incl) | `19.66 MiB` [+ state `0.17 MiB`] | **`16.38 MiB`** | **TreeDB (`-16.7%` smaller)** |
| Peak ingest RSS (`VmHWM`) | `1,066.97 MiB` | **`523.64 MiB`** | **TreeDB (`-50.9%` RAM)** |
| Cold restart time | `0.248 s` | **`0.106 s`** | **TreeDB (`2.34×` faster)** |
| Post-query daemon RSS | `484.93 MiB` | **`155.08 MiB`** | **TreeDB (`3.13×` less RAM)** |

### Round 2 — Block-Max WAND Showdown (Cold/Warm Latency & Concurrency QPS)

*(100 requests per concurrency level, `rounds_per_c=10` across the 10 High-DF queries.)*

| Workload | XERJ p50 / p95 / p99 & QPS | TreeDB WAL-on p50 / p95 / p99 & QPS | Winner |
| --- | ---: | ---: | --- |
| High-DF Cold (`10 q`) | `13.65 / 31.59 / 31.59 ms` | **`2.88 / 6.27 / 6.27 ms`** | **TreeDB (`4.73×` faster cold)** |
| High-DF Warm (`10 q`) | **`0.41 / 4.41 / 4.41 ms`** | `2.78 / 3.34 / 3.34 ms` | **XERJ (`6.8×` faster warm p50)** |
| Exact Phrase + Slop (`5 q`) | `454.08 / 596.30 / 596.30 ms` | **`2.27 / 5.25 / 5.25 ms`** | **TreeDB (`200×` faster)** |
| Concurrency `c=1` (`100 q`) | **`0.33 / 3.76 / 4.26 ms` (`766.2 QPS`)** | `2.62 / 3.51 / 3.64 ms` (`364.1 QPS`) | **XERJ (`2.10×` QPS; TreeDB lower p99)** |
| Concurrency `c=8` (`100 q`) | `4.26 / 7.81 / 9.54 ms` (`1,616.9 QPS`) | **`3.75 / 5.41 / 5.92 ms` (`1,902.6 QPS`)** | **TreeDB (`1.18×` QPS, lower p50 & p99)** |
| Concurrency `c=32` (`100 q`) | `10.71 / 23.01 / 27.68 ms` (`1,491.2 QPS`) | **`13.94 / 21.88 / 24.69 ms` (`1,979.2 QPS`)** | **TreeDB (`1.33×` QPS, lower p99)** |

### Round 3 — Filtered Hybrid Trap (Shared GPU `BAAI/bge-m3`)

- **Hybrid Ingest Efficiency:**
  - **TreeDB WAL-on:** **`82.054 s`**, `3,052` chunks embedded, **`39.78 MiB`** durable disk (`WAL-excl`), **`436.40 MiB`** peak ingest RSS, **`141.39 MiB`** post-query daemon RSS.
  - **XERJ `v1.0.0-rc.105`:** `91.274 s`, `17,774` sub-chunks/symbol docs embedded, `86.23 MiB` disk (`2.17×` larger), `1,237.66 MiB` peak ingest RSS (`2.84×` more RAM), `1,488.86 MiB` post-query daemon RSS (`10.5×` more RAM).

| Scope | XERJ Hybrid MRR@10 / R@10 (p50 / p95 / p99) | TreeDB Hybrid MRR@10 / R@10 (p50 / p95 / p99) | Notes |
| --- | ---: | ---: | --- |
| `unfiltered` (`20 q`) | **`0.9500`** / `1.0` (`47.50 / 88.20 / 789.54 ms`) | `0.8917` / `1.0` (`50.76 / 52.91 / 53.18 ms`) | XERJ wins MRR@10 & p50; TreeDB `14.8×` tighter p99 |
| `top_dir=mm` (`14 q`) | **`0.9643`** / `1.0` (`80.31 / 92.68 / 266.46 ms`) | `0.8571` / `1.0` (**`65.14 / 67.05 / 67.35 ms`**) | XERJ wins MRR@10; TreeDB faster p50 & `3.96×` tighter p99 |
| `sub_dir=kernel/sched` (`6 q`) | **`0.9167`** / `1.0` (`82.99 / 88.02 / 88.02 ms`) | `0.8889` / `1.0` (**`61.14 / 62.69 / 62.69 ms`**) | XERJ wins MRR@10; TreeDB `1.36×` faster p50 & `1.40×` tighter p99 |
| `ext=c` (`20 q`) | **`0.9750`** / `1.0` (`82.09 / 90.08 / 90.21 ms`) | `0.8667` / `1.0` (**`61.01 / 62.71 / 63.94 ms`**) | XERJ wins MRR@10; TreeDB `1.35×` faster p50 & `1.41×` tighter p99 |

> **Honest root-cause analysis of Round 3 MRR@10:** Both engines hit **100% Recall@10** on every scope, and TreeDB beats XERJ on every filtered scope's latency (`61.0–65.1 ms` p50 vs `80.3–83.0 ms` p50; `1.40×–3.96×` tighter filtered p99, plus `14.8×` tighter unfiltered p99) while using **`2.17×` less disk** and **`10.5×` less post-query RAM**. Looking at the per-category breakdown in `results_featherweight.json`, TreeDB actually **tied or beat XERJ on `symbol_def` across all 4 hybrid scopes** (`0.9286` vs `0.8571` unfiltered, `0.9000` vs `0.9000` `top_dir=mm`, `1.0000` vs `0.7500` `sub_dir=kernel/sched`, `0.9286` vs `0.9286` `ext=c`). XERJ's Round 3 Hybrid MRR@10 advantage (`+0.028` to `+0.108`) came from **`exact_trace`** (`1.0000` across all 4 scopes vs TreeDB `0.6667–0.7500`, because hybrid RRF evaluates unquoted bag-of-words + dense vectors rather than exact phrase matching), plus `conceptual_flow` on `top_dir=mm` (`1.0` vs `0.9`) and `ext=c` (`1.0` vs `0.9286`).

### Round 4 — Live Kernel Patch (100 Consecutive Real `v6.12` Commits)

| Metric | XERJ (incremental `xerj autoindex` re-run) | TreeDB WAL-on (live `fsnotify`) | Winner |
| --- | ---: | ---: | --- |
| Replay wall time (100 commits) | `65.284 s` | **`5.183 s`** | **TreeDB (`12.6×` faster)** |
| Freshness SLA p50 / p95 / max | `6,005.0 / 7,520.7 / 7,520.7 ms` (`0` timeouts) | **`254.5 / 356.8 / 356.8 ms`** (`0` timeouts) | **TreeDB (`23.6×` fresher)** |
| Concurrent read p50 / p99 (`100 ms` ticker) | `7.33 / 128.88 ms` (`n=530`, `err=0`) | **`4.09 / 21.53 ms`** (`n=49`, `err=1`) | **TreeDB (`5.99×` tighter read p99; note 1 transient read error during rapid write churn)** |
| Disk pre → post-churn → post-maint (`WAL-excl`) | `19.65 → 15.71 → 15.71 MiB` (`_forcemerge` HTTP 200 in `0.0 s`; WAL-incl `212.69 MiB`) | `12.37 → 72.07 → 15.80 MiB` (`sync_now(maintain=true)` HTTP 200 in `1.305 s`; WAL-incl `35.83 MiB`) | WAL-excl parity (`15.80` vs `15.71 MiB`); TreeDB `5.94×` smaller WAL-incl total after maintenance |

> Note: `xerj autoindex --watch` only supports `s3://`/`r2://` object storage (not local filesystems), so XERJ's documented local reindex path is incremental `xerj autoindex <folder>`.

### Round 5 — Kernel Archaeology Quality (20 Verified `v6.12` Questions, Lexical Mode)

*(Both engines execute exact phrase queries on the 5 `prefer_phrase: true` `exact_trace` questions; XERJ uses dedicated `xerj def` on `symbol_def` while TreeDB uses `search_code`.)*

| Category | XERJ MRR@10 / R@5 / R@10 (Mean Ctx) | TreeDB WAL-on MRR@10 / R@5 / R@10 (Mean Ctx) | Winner |
| --- | ---: | ---: | --- |
| **Overall (`20 q`)** | **`0.9167`** / `1.00` / `1.00` (`322,021 B`) | `0.8792` / `1.00` / `1.00` (**`5,510 B`**) | **XERJ (`+0.0375` MRR@10); TreeDB `58.4×` less context** |
| `conceptual_flow` (`7 q`) | `0.7619` / `1.00` / `1.00` | **`1.0000` / `1.00` / `1.00`** | **TreeDB (`+31.3%`)** |
| `exact_trace` (`6 q`) | `1.0000` / `1.00` / `1.00` | `1.0000` / `1.00` / `1.00` | **Tie (`1.0000` both)** |
| `symbol_def` (`7 q`) | **`1.0000` / `1.00` / `1.00`** (`xerj def`) | `0.6548` / `1.00` / `1.00` (`search_code`) | **XERJ (`xerj def` dedicated AST index)** |

## Reassessment Decision Before Node 5 (#34)

1. **Disk & RSS Scaling — GO:** TreeDB WAL-on holds `1.75×` raw disk (`12.37 MiB` lexical, `39.78 MiB` hybrid) and `436–524 MiB` peak ingest RSS (`141–155 MiB` post-query), vs XERJ's `2.78×` lexical / `12.2×` hybrid disk and `1,067–1,238 MiB` peak RSS (`485–1,489 MiB` post-query). No storage or memory blocker before scaling to Welterweight (`182.62 MiB`) and Heavyweight (`~1.5 GiB`).
2. **Filtered Hybrid Latency — GO:** TreeDB beats XERJ on every filtered hybrid scope (`61.0–65.1 ms` p50 vs `80.3–83.0 ms` p50, and `1.40×–3.96×` tighter filtered p99; `14.8×` tighter unfiltered p99) with zero filter degradation.
3. **Symbol-Definition Index Gap — QUANTIFIED & DEFERRED TO POST-GAUNTLET:** In lexical Round 5, the **entire** gap between TreeDB (`0.8792`) and XERJ (`0.9167`) is the `symbol_def` category (`0.6548` vs `1.0000`, though TreeDB still achieves `100%` Recall@5) because XERJ extracts C AST definitions for `xerj def`. Adding a dedicated AST symbol-definition index to `treedb-repo-mcp` (without exploding chunk/embedding counts `6×` like XERJ) is queued as a high-leverage post-gauntlet feature rather than blocking Node 5, keeping the `3a9af51b` binary frozen for apples-to-apples scaling curves from `7.08 MiB → 182.62 MiB → ~1.5 GiB`.
4. **Churn Bloat & Concurrent Read Note:** Under 100 rapid uncompacted live writes (Round 4), TreeDB expanded temporarily (`12.37 → 72.07 MiB`) before `sync_now(maintain=true)` reclaimed it to `15.80 MiB` (`35.83 MiB` WAL-incl vs XERJ's `212.69 MiB` WAL-incl), and logged 1 transient error out of 49 concurrent reads (`n=49, err=1`). Worth monitoring under Node 5 scale-up.

**Decision:** Proceed directly to **Node 5 (#34) Welterweight → Heavyweight Scale-Up** on the frozen `3a9af51b` binary.
