# Home Turf Benchmark: `snissn/gomap` + 500 GitHub Items

[← Back to Benchmark Hub](../README.md) · Provenance: [#35](https://github.com/snissn/treedb-repo-mcp/issues/35) / [#36](https://github.com/snissn/treedb-repo-mcp/issues/36)

Head-to-head real-world benchmark comparing **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`, single-store native repo + GitHub MCP server with `exclude_bots` and `get_github_thread`) against **`xerj v1.0.0-rc.105`**'s documented workflow (`gh` CLI JSONL export + 2× `xerj autoindex` over repo + exported GitHub JSONL).

## Environment & Corpus

- **Host:** `mikers-MS-7E71` (`host111`, x86_64, 16 CPUs, real `ext4` NVMe — one engine at a time; throwaway DB dirs deleted immediately after run, `594 GiB` NVMe free verified)
- **Target Repo:** `snissn/gomap` pinned at `3faf77be04ac155e7c9428b06bd8c02a5e26596d` (**`1,062.55 MiB`** tracked files, including benchmark artifacts)
- **GitHub Window:** Recent **500 items** (`250` issues + `250` PRs) + **`1,148` human comments** + **`1,126` bot comments** (`9.42 MiB` JSONL, `30.241 s` shared GraphQL export)
- **Query Suite:** `15` grounded archaeology queries (`5` Go symbol/code queries + `5` human GitHub PR/issue title searches + `5` PR/issue thread reconstructions with mixed bot & human comments)
- **Harness & Raw Results:** [run_compare.py](./run_compare.py), [results.json](./results.json)
- **Optional 3-Arm Agent Token-Diet A/B:** Explicitly **deferred** (not authorized; Required Home-Turf comparison completed in full).

## Reproduction

```bash
python3 benchmarks/vs-xerj/home-turf/run_compare.py \
  --gomap-repo /path/to/gomap \
  --github-repo snissn/gomap \
  --github-max-items 500 \
  --xerj-bin /path/to/xerj \
  --treedb-bin /path/to/treedb-repo-mcp \
  --work-dir /path/to/nvme/work-node6 \
  --out-dir /path/to/out-node6
```

## End-to-End Scorecard

| Metric | XERJ `v1.0.0-rc.105` (`gh` JSONL + 2× `autoindex`) | TreeDB WAL-on (native single-store MCP) | Winner |
| --- | ---: | ---: | --- |
| Index wall time (excl. GraphQL fetch) | `234.641 s` (`code rc=3`, `gh rc=0`) | **`37.925 s`** | **TreeDB (`6.19×` faster)** |
| Durable disk (`WAL-excl` / `WAL-incl`) | `871.40 / 1,668.38 MiB` [+ state `9.47 MiB`] | **`181.50 / 185.51 MiB`** [+ `gh-cache 9.47 MiB`] | **TreeDB (`4.80×` smaller WAL-excl, `8.99×` smaller WAL-incl)** |
| Peak ingest RSS (`VmHWM`) | `9,972.84 MiB` (`9.74 GiB`) | **`1,290.25 MiB` (`1.26 GiB`)** | **TreeDB (`7.73×` less peak RAM)** |
| Post-query daemon RSS | `2,800.41 MiB` (`2.73 GiB`) | **`152.66 MiB`** | **TreeDB (`18.3×` less resident RAM)** |
| Code search p50 / p95 (Recall@5) | `120.26 / 178.78 ms` (**`5/5`**) | **`6.58 / 10.59 ms`** (`4/5`) | **TreeDB `18.3×` faster p50; XERJ `5/5` vs `4/5` Recall@5** |
| GitHub search p50 / p95 (Recall@5) | **`6.78`** / `2,786.35 ms` (`5/5`) | `11.07` / **`15.83 ms`** (`5/5`) | **Tie `5/5` R@5; TreeDB `176×` tighter p95 tail** |
| Thread reconstruction p50 / p95 (Hits) | `0.76 / 2.13 ms` (`5/5`) | **`0.60 / 0.96 ms`** (`5/5`) | **TreeDB (`2.2×` tighter p95, native `get_github_thread`)** |
| Bot comments leaked (`exclude_bots=true`) | `15/72` (`20.8%` bot noise; no native bot filter) | **`0/62` (`0%`)** (native `is_bot` index) | **TreeDB (zero bot leaks)** |
| Mean returned context bytes / query | `118,041 B` | **`10,416 B`** | **TreeDB (`11.3×` leaner agent context)** |

## Honest Workflow & Memory Notes

1. **XERJ 4 GiB Circuit-Breaker DNF on Live Repo Artifacts:** On the initial run with `XERJ_MAX_PROCESS_MEMORY_MB=4096`, XERJ `autoindex` unpacked compressed benchmark logs (`docs/benchmarks/.../stdout.json.gz`) into bulk items and tripped its real-memory circuit breaker (`HTTP 429`: `rss=3885 MiB` plus `21 MiB` incoming batch exceeded the `3891 MiB` watermark, `rc=1`). Raising the cap to `12,288 MiB` allowed XERJ to finish with partial-file warning `code rc=3` at **`9,972.84 MiB` peak RSS** (`871.40 MiB` WAL-excl / `1,668.38 MiB` WAL-incl disk). TreeDB's default code/prose file filter skips binary/compressed benchmark dumps automatically, indexing the live repo + 500 GitHub items in `37.93 s` at `1,290.25 MiB` peak RSS (`152.66 MiB` steady daemon RSS).
2. **Code Symbol Recall (`4/5` vs `5/5`, measured pre-#57):** On the frozen `3a9af51b` binary, XERJ achieved `5/5` Recall@5 on the 5 Go symbol queries while TreeDB scored `4/5` (answering `18.3×` faster: `6.58 ms` vs `120.26 ms` p50). The pure-Go AST symbol-definition index ([#57](https://github.com/snissn/treedb-repo-mcp/issues/57)) has since merged on `main` to address this gap directly.
3. **Sync & Thread Ergonomics:** `treedb-repo-mcp` handles live GitHub GraphQL incremental polling, `gh-cache/items.jsonl` replay, `is_bot` classification, `exclude_bots=true`, and chronological `get_github_thread` pagination natively in one single-store daemon (`fsnotify` + `--git-poll` + `--gh-poll`), whereas XERJ requires custom `gh` CLI export scripts, two separate `autoindex` prefixes (`code-*`, `gh-*`), and manual client-side bot/thread filtering.
