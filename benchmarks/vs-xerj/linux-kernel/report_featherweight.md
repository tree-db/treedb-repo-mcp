# Kernel Gauntlet (Featherweight): `torvalds/linux` `adc218676eef` (`v6.12`)

- **Host:** `mikers-MS-7E71` (x86_64, 16 CPUs, `ext4`)
- **Corpus:** `featherweight` (284 files, 7.08 MiB, subdirs: `mm, kernel/sched, Documentation/mm`)
- **TreeDB:** WAL-on (`--durability-profile command_wal_durable`), live HTTP MCP
- **XERJ:** `v1.0.0-rc.105`, default lexical + shared GPU `BAAI/bge-m3` proxy

## Round 1 — Weigh-In (Lexical Ingest, Disk & Lifecycle)

| Metric | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (`command_wal_durable`) |
| --- | ---: | ---: |
| Cold ingest wall time | 5.96 s (1.19 MiB/s) | 1.777 s (3.98 MiB/s) |
| Indexed / skipped | 29,547 docs (1 indices, rc=0) | 279 files / 3,052 chunks (5 skipped) |
| Durable disk (WAL-excl) | 19.66 MiB (2.777×) | 12.37 MiB (1.747×) |
| Total disk (WAL-incl) | 19.66 MiB [+ state 0.17 MiB] | 16.38 MiB |
| Peak ingest RSS (VmHWM) | 1066.97 MiB | 523.64 MiB |
| Cold restart time | 0.248 s | 0.106 s |
| Post-query daemon RSS | 484.93 MiB | 155.08 MiB |

## Round 2 — Block-Max WAND Showdown (Cold/Warm Latency & Concurrency QPS)

| Workload | XERJ p50 / p95 / p99 (ms) & QPS | TreeDB WAL-on p50 / p95 / p99 (ms) & QPS |
| --- | ---: | ---: |
| High-DF Cold (10 q) | 13.652 / 31.594 / 31.594 ms | 2.884 / 6.274 / 6.274 ms |
| High-DF Warm (10 q) | 0.411 / 4.409 / 4.409 ms | 2.778 / 3.336 / 3.336 ms |
| Exact Phrase + Slop (5 q) | 454.076 / 596.297 / 596.297 ms | 2.273 / 5.251 / 5.251 ms |
| Concurrency `c1` | 0.332 / 3.757 / 4.257 ms (**766.18 QPS**) | 2.621 / 3.51 / 3.639 ms (**364.06 QPS**) |
| Concurrency `c8` | 4.261 / 7.814 / 9.536 ms (**1616.85 QPS**) | 3.749 / 5.408 / 5.922 ms (**1902.62 QPS**) |
| Concurrency `c32` | 10.707 / 23.011 / 27.683 ms (**1491.16 QPS**) | 13.935 / 21.878 / 24.686 ms (**1979.18 QPS**) |

## Round 3 — Filtered Hybrid Trap (Shared `BAAI/bge-m3`)

- **Hybrid Ingest:** XERJ `91.274 s` (17,774 embeds, 86.23 MiB disk, 1237.66 MiB peak RSS) vs TreeDB `82.054 s` (3,052 embeds, 39.78 MiB disk, 436.4 MiB peak RSS).

| Scope | XERJ Hybrid MRR@10 / R@10 & p50/p95/p99 | TreeDB Hybrid MRR@10 / R@10 & p50/p95/p99 |
| --- | ---: | ---: |
| `unfiltered` | 0.95 / 1.0 (47.499 / 88.204 / 789.536 ms) | 0.8917 / 1.0 (50.764 / 52.914 / 53.18 ms) |
| `top_dir=mm` | 0.9643 / 1.0 (80.313 / 92.678 / 266.46 ms) | 0.8571 / 1.0 (65.135 / 67.045 / 67.353 ms) |
| `sub_dir=kernel/sched` | 0.9167 / 1.0 (82.991 / 88.018 / 88.018 ms) | 0.8889 / 1.0 (61.135 / 62.691 / 62.691 ms) |
| `ext=c` | 0.975 / 1.0 (82.087 / 90.081 / 90.214 ms) | 0.8667 / 1.0 (61.007 / 62.709 / 63.941 ms) |

## Round 4 — Live Kernel Patch (100 Consecutive Commits)

| Metric | XERJ (`xerj autoindex` re-run) | TreeDB WAL-on (live `fsnotify`) |
| --- | ---: | ---: |
| Commits replayed / wall time | 100 (65.284 s) | 100 (5.183 s) |
| Freshness SLA p50 / p95 / max | 6005.02 / 7520.673 / 7520.673 ms (timeouts=0) | 254.53 / 356.829 / 356.829 ms (timeouts=0) |
| Concurrent read p50 / p99 (100ms ticker) | 7.327 / 128.876 ms (n=530, err=0) | 4.092 / 21.53 ms (n=49, err=1) |
| Disk pre -> post-churn -> post-maint (WAL-excl) | 19.65 -> 15.71 -> 15.71 MiB | 12.37 -> 72.07 -> 15.8 MiB |

## Round 5 — Kernel Archaeology Quality

| Question Set / Category | XERJ MRR@10 / R@5 / R@10 (Ctx B) | TreeDB WAL-on MRR@10 / R@5 / R@10 (Ctx B) |
| --- | ---: | ---: |
| **featherweight_20 (overall)** | **0.9167** / 1.0 / 1.0 (322021 B) | **0.8792** / 1.0 / 1.0 (5510 B) |
| `featherweight_20:conceptual_flow` | 0.7619 / 1.0 / 1.0 | 1.0 / 1.0 / 1.0 |
| `featherweight_20:exact_trace` | 1.0 / 1.0 / 1.0 | 1.0 / 1.0 / 1.0 |
| `featherweight_20:symbol_def` | 1.0 / 1.0 / 1.0 | 0.6548 / 1.0 / 1.0 |

