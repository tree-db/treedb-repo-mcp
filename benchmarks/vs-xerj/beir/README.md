# BEIR Public Retrieval Benchmark (NFCorpus, SciFact, FiQA-2018)

[← Back to Benchmark Hub](../README.md) · Provenance: [#32](https://github.com/snissn/treedb-repo-mcp/issues/32) / [#36](https://github.com/snissn/treedb-repo-mcp/issues/36)

Standard academic information-retrieval benchmark scored with `pytrec_eval` (`ndcg_cut_10`, `recall_10`), comparing **WAL-on `treedb-repo-mcp`** (`--durability-profile command_wal_durable`) against **`xerj v1.0.0-rc.105`** using the exact same GPU `BAAI/bge-m3` embedding endpoint.

## TL;DR (Latest: `treedb-repo-mcp@3a9af51b`, `gomap@0d8e25581`)

- **6-for-6 Lexical + Hybrid nDCG@10 sweep over XERJ:** TreeDB wins both Lexical BM25F and Shared `bge-m3` Hybrid on **all three** BEIR datasets (`NFCorpus`, `SciFact`, and `FiQA-2018`).
- **24.4× faster hybrid queries at scale (`FiQA-2018`, `57.6k` docs):** TreeDB hybrid p50 is **`65.1 ms`** vs XERJ **`1,588.4 ms`**, while also winning `FiQA` vector-only nDCG@10 by **`+10.9%`** (`0.4116` vs `0.3710`).
- **3.0×–13.2× lower hybrid post-query daemon RAM & big Round 1–3 gains:** FiQA lexical ingest dropped **`-59.5%`** (`56.8 → 23.0 s`), FiQA lexical durable disk dropped **`-39.3%`** (`202.1 → 122.6 MiB`), and FiQA lexical peak RSS dropped **`-48.0%`** (`1,988 → 1,035 MiB`).

## Environment & Methodology

- **Host:** `mikers-MS-7E71` (x86_64, 16 CPUs, real `ext4` NVMe)
- **Shared Embedder:** Local NVIDIA RTX 5060 serving `BAAI/bge-m3` (`1024` dims, `max_length=8192`) at `http://127.0.0.1:8089/v1`
- **TreeDB Profile:** WAL-on (`command_wal_durable`), hybrid/vector via `--embed-encoding-format base64 --embed-vector-mode quantized_rerank`
- **XERJ Profile:** `xerj v1.0.0-rc.105` default lexical (`multi_match`) and `--embed-mode proxy` (`hybrid` RRF + `semantic`)
- **Raw Results:** [results_post_opt.json](./results_post_opt.json) (latest) · [results.json](./results.json) (pre-optimization baseline)

## Latest Quality Scorecard (`pytrec_eval` nDCG@10 — 6-for-6 Lexical + Hybrid Sweep)

*(NFCorpus and SciFact run fresh on both engines; FiQA run fresh on TreeDB against the unchanged same-host `xerj v1.0.0-rc.105` baseline.)*

| Dataset (Docs / Test Q) | Arm | XERJ `v1.0.0-rc.105` | TreeDB WAL-on (Latest) | TreeDB vs. XERJ | TreeDB Baseline → Latest |
| --- | --- | ---: | ---: | ---: | ---: |
| **NFCorpus** (`3,633` / `323`) | Lexical BM25F | `0.3016` | **`0.3261`** | **`+0.0245 (+8.1%)`** | `0.3042 → 0.3261` (`+7.2%`) |
| **NFCorpus** (`3,633` / `323`) | Shared `bge-m3` Hybrid | `0.3386` | **`0.3513`** | **`+0.0127 (+3.8%)`** | `0.3344 → 0.3513` (`+5.1%`) |
| **NFCorpus** (`3,633` / `323`) | Shared `bge-m3` Vector-Only | **`0.3243`** | `0.3156` | `-0.0087` | `0.3128 → 0.3156` (`+0.9%`) |
| **SciFact** (`5,183` / `300`) | Lexical BM25F | `0.6537` | **`0.6960`** | **`+0.0423 (+6.5%)`** | `0.6661 → 0.6960` (`+4.5%`) |
| **SciFact** (`5,183` / `300`) | Shared `bge-m3` Hybrid | `0.7016` | **`0.7030`** | **`+0.0014 (+0.2%)`** | `0.6972 → 0.7030` (`+0.8%`) |
| **SciFact** (`5,183` / `300`) | Shared `bge-m3` Vector-Only | **`0.6689`** | `0.6368` | `-0.0321` | `0.6328 → 0.6368` (`+0.6%`) |
| **FiQA-2018** (`57,638` / `648`) | Lexical BM25F | `0.2390` | **`0.2433`** | **`+0.0043 (+1.8%)`** | `0.2398 → 0.2433` (`+1.5%`) |
| **FiQA-2018** (`57,638` / `648`) | Shared `bge-m3` Hybrid | `0.3616` | **`0.3660`** | **`+0.0044 (+1.2%)`** | `0.3372 → 0.3660` (`+8.5%`) |
| **FiQA-2018** (`57,638` / `648`) | Shared `bge-m3` Vector-Only | `0.3710` | **`0.4116`** | **`+0.0406 (+10.9%)`** | `0.4096 → 0.4116` (`+0.5%`) |

## Latest Ingest, Durable Disk (`WAL-excl`), Peak RSS & Query Latency

> **Hybrid-ingest overhead (~95% of hybrid wall time):** Comparing the lexical (no-embedding) and hybrid (`BAAI/bge-m3`) rows below shows that **~94.6%–95.0%** of TreeDB's hybrid ingest wall time (`41.85 s` vs `2.26 s` on NFCorpus, `58.72 s` vs `2.94 s` on SciFact, `433.41 s` vs `23.00 s` on FiQA) is added hybrid overhead (primarily GPU embedding generation plus vector column/graph construction). TreeDB finishes hybrid ingest faster than XERJ on all three datasets (`41.9 s` vs `54.4 s`, `58.7 s` vs `74.9 s`, `433.4 s` vs `451.1 s`) while embedding `2.1×–3.7×` fewer chunks than XERJ's chunker (`4,320` vs `15,799`; `5,859` vs `20,988`; `60,156` vs `124,369`).

| Dataset | Arm | TreeDB Ingest (Before → After) | TreeDB Disk `WAL-excl` (Before → After) | TreeDB Peak RSS (Before → After) | Query Total p50 (TreeDB vs. XERJ) |
| --- | --- | ---: | ---: | ---: | ---: |
| **NFCorpus** | Lexical | `4.05 s →` **`2.26 s` (`-44.2%`)** | `19.50 →` **`13.92 MiB` (`-28.6%`)** | `441.5 → 624.4 MiB` | `3.06 ms` vs `1.29 ms` |
| **NFCorpus** | Hybrid | `44.00 s →` **`41.85 s` (`-4.9%`)** | `51.65 →` **`48.63 MiB` (`-5.8%`)** | `481.4 → 486.8 MiB` | **`52.5 ms`** vs `74.6 ms` |
| **SciFact** | Lexical | `5.33 s →` **`2.94 s` (`-45.0%`)** | `27.23 →` **`17.69 MiB` (`-35.0%`)** | `524.0 → 702.9 MiB` | `5.52 ms` vs `1.57 ms` |
| **SciFact** | Hybrid | `61.96 s →` **`58.72 s` (`-5.2%`)** | `73.19 →` **`68.87 MiB` (`-5.9%`)** | `482.5 → 634.6 MiB` | **`55.3 ms`** vs `120.4 ms` |
| **FiQA-2018** | Lexical | `56.76 s →` **`23.00 s` (`-59.5%`)** | `202.06 →` **`122.55 MiB` (`-39.3%`)** | `1,988 →` **`1,035 MiB` (`-48.0%`)** | `18.74 ms` vs `2.74 ms` |
| **FiQA-2018** | Hybrid | `422.58 s → 433.41 s` (`+2.6%`) | `727.27 →` **`705.38 MiB` (`-3.0%`)** | `2,021 →` **`1,648 MiB` (`-18.5%`)** | **`65.1 ms`** vs `1,588.4 ms` (**`24.4×`**) |

## Honest Trade-Offs & Parity Notes

- **Where XERJ still leads on BEIR:** Tiny-corpus lexical cold ingest (`1.1–2.8 s` vs `2.3–23.0 s`), lexical-only disk size (`4.5–32.9 MiB` vs `13.9–122.6 MiB`), lexical p50 (`1.3–2.7 ms` vs `3.1–18.7 ms`), and NFCorpus/SciFact vector-only nDCG@10 (where XERJ's `semantic_text` chunker embeds `3.6×` more sub-chunks: `15,799` vs `4,320` on NFCorpus and `20,988` vs `5,859` on SciFact).
- **FiQA document parity:** BEIR `fiqa` contains `38` empty-body source documents (`57,638` total, `57,600` non-empty); TreeDB skips empty files by design (`57,600` indexed), while XERJ counts all `57,638`. All `648` test queries and qrels are scored identically via `pytrec_eval`.
- **Query request shapes:** XERJ requests `size: 100, _source: false`; TreeDB MCP `search_code` requests `top_k: 30` with default snippet fields; both are evaluated strictly at `@10` (`ndcg_cut_10`, `recall_10`).

## Reproduction

```bash
python3 benchmarks/vs-xerj/beir/run_compare.py \
  --xerj-bin /path/to/xerj \
  --treedb-bin /path/to/treedb-repo-mcp \
  --beir-dir /path/to/beir \
  --datasets nfcorpus,scifact,fiqa \
  --embed-url http://127.0.0.1:8089/v1 \
  --embed-model BAAI/bge-m3 \
  --work-dir /path/to/nvme-work \
  --out-dir benchmarks/vs-xerj/beir
```

<details>
<summary><strong>Historical Pre-Optimization Baseline & Full Memory/Parity Table</strong></summary>

### Baseline Quality (`pytrec_eval` nDCG@10 / Recall@10)

| Dataset | Arm | XERJ nDCG@10 / R@10 | TreeDB nDCG@10 / R@10 |
| --- | --- | ---: | ---: |
| **NFCorpus** | Lexical | `0.3016 / 0.1493` | `0.3042 / 0.1471` |
| **NFCorpus** | Hybrid | `0.3386 / 0.1585` | `0.3344 / 0.1580` |
| **NFCorpus** | Vector-Only | `0.3243 / 0.1534` | `0.3128 / 0.1453` |
| **SciFact** | Lexical | `0.6537 / 0.7843` | `0.6661 / 0.7874` |
| **SciFact** | Hybrid | `0.7016 / 0.8301` | `0.6972 / 0.8184` |
| **SciFact** | Vector-Only | `0.6689 / 0.7957` | `0.6328 / 0.7759` |
| **FiQA-2018** | Lexical | `0.2390 / 0.3004` | `0.2398 / 0.3039` |
| **FiQA-2018** | Hybrid | `0.3616 / 0.4447` | `0.3372 / 0.4007` |
| **FiQA-2018** | Vector-Only | `0.3710 / 0.4358` | `0.4096 / 0.4718` |

### Baseline Footprint, Memory & Embedding Count Parity

| Dataset | Arm | XERJ Ingest / Disk (`WAL-excl`) | TreeDB Ingest / Disk (`WAL-excl`) | XERJ Post-Query RSS | TreeDB Post-Query RSS | Embed Texts (XERJ / TreeDB) |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| **NFCorpus** | Lexical | `1.09 s` / `4.46 MiB` | `4.05 s` / `19.50 MiB` | `262.2 MiB` | `87.0 MiB` | `0 / 0` |
| **NFCorpus** | Hybrid | `54.42 s` / `90.58 MiB` | `44.00 s` / `51.65 MiB` | `2,046.3 MiB` | `132.2 MiB` | `15,799 / 4,320` |
| **SciFact** | Lexical | `1.14 s` / `5.93 MiB` | `5.33 s` / `27.23 MiB` | `280.5 MiB` | `113.5 MiB` | `0 / 0` |
| **SciFact** | Hybrid | `74.38 s` / `110.39 MiB` | `61.96 s` / `73.19 MiB` | `2,522.5 MiB` | `175.0 MiB` | `20,988 / 5,859` |
| **FiQA-2018** | Lexical | `2.81 s` / `32.88 MiB` | `56.76 s` / `202.06 MiB` | `455.2 MiB` | `384.1 MiB` | `0 / 0` |
| **FiQA-2018** | Hybrid | `451.14 s` / `651.04 MiB` | `422.58 s` / `727.27 MiB` | `3,118.3 MiB` | `924.8 MiB` | `124,369 / 60,156` |

</details>
