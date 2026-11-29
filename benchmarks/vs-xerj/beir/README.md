# Bench Node 3 (#32): Away Game Pt 3 — BEIR Public Retrieval (SciFact, NFCorpus, FiQA)

- **Host:** `mikers-MS-7E71` (x86_64, 16 CPUs, filesystem `ext4`)
- **Shared Embedder:** `BAAI/bge-m3` (`1024d`, `max_length=8192`, CUDA `cuda` at `http://127.0.0.1:8089/v1`)
- **Scoring:** `pytrec_eval` (`ndcg_cut_10`, `recall_10`) with verified 100% non-empty document parity across both engines (see FiQA parity note).
- **TreeDB Profile:** WAL-on (`--durability-profile command_wal_durable`), hybrid/vector via `--embed-encoding-format base64 --embed-vector-mode quantized_rerank`.
- **XERJ Profile:** `xerj v1.0.0-rc.105` default lexical (`multi_match`) and `--embed-mode proxy` (`hybrid` RRF + `semantic`).

## Quality Scorecard (`pytrec_eval` nDCG@10 / Recall@10)

| Dataset (Docs / Test Q) | Arm | XERJ nDCG@10 | TreeDB nDCG@10 | XERJ Recall@10 | TreeDB Recall@10 | XERJ Empty Q | TreeDB Empty Q |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **nfcorpus** (3,633 / 323) | Lexical BM25/BM25F | 0.3016 | 0.3042 | 0.1493 | 0.1471 | 25 | 25 |
| **nfcorpus** (3,633 / 323) | Shared `bge-m3` Hybrid | 0.3386 | 0.3344 | 0.1585 | 0.1580 | 0 | 0 |
| **nfcorpus** (3,633 / 323) | Shared `bge-m3` Vector-Only | 0.3243 | 0.3128 | 0.1534 | 0.1453 | 0 | 0 |
| **scifact** (5,183 / 300) | Lexical BM25/BM25F | 0.6537 | 0.6661 | 0.7843 | 0.7874 | 0 | 0 |
| **scifact** (5,183 / 300) | Shared `bge-m3` Hybrid | 0.7016 | 0.6972 | 0.8301 | 0.8184 | 0 | 0 |
| **scifact** (5,183 / 300) | Shared `bge-m3` Vector-Only | 0.6689 | 0.6328 | 0.7957 | 0.7759 | 0 | 0 |
| **fiqa** (57,638 / 648) | Lexical BM25/BM25F | 0.2390 | 0.2398 | 0.3004 | 0.3039 | 0 | 0 |
| **fiqa** (57,638 / 648) | Shared `bge-m3` Hybrid | 0.3616 | 0.3372 | 0.4447 | 0.4007 | 0 | 0 |
| **fiqa** (57,638 / 648) | Shared `bge-m3` Vector-Only | 0.3710 | 0.4096 | 0.4358 | 0.4718 | 0 | 0 |

## Latency (p50 / p95 / p99 ms) & Storage / Ingest Footprint

| Dataset | Arm | Query Embed p50/p95 | XERJ Total p50/p95/p99 (Est Engine p50) | TreeDB Total p50/p95/p99 (Est Engine p50) | XERJ Ingest | TreeDB Ingest | XERJ Disk (WAL-excl / incl) | TreeDB Disk (WAL-excl / incl) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **nfcorpus** | Lexical | — | 1.347 / 1.824 / 4.363 ms (0.0 ms) | 2.542 / 4.386 / 4.895 ms (2.093 ms) | 1.086 s (3345.3 d/s) | 4.047 s (897.7 d/s) | 4.46 MiB / 4.46 MiB | 19.50 MiB / 23.51 MiB |
| **nfcorpus** | Hybrid (`bge-m3`) | 3.721 / 4.342 ms | 74.7 / 80.025 / 82.558 ms (69.279 ms) | 51.742 / 53.855 / 54.969 ms (46.617 ms) | 54.419 s (66.8 d/s) | 44.003 s (82.6 d/s) | 90.58 MiB / 90.58 MiB | 51.65 MiB / 55.66 MiB |
| **scifact** | Lexical | — | 1.567 / 2.083 / 5.965 ms (1.0 ms) | 4.899 / 7.518 / 9.039 ms (4.326 ms) | 1.135 s (4566.5 d/s) | 5.333 s (971.9 d/s) | 5.93 MiB / 5.93 MiB | 27.23 MiB / 31.24 MiB |
| **scifact** | Hybrid (`bge-m3`) | 4.067 / 4.743 ms | 119.683 / 124.99 / 128.523 ms (113.933 ms) | 54.521 / 58.105 / 60.092 ms (49.027 ms) | 74.377 s (69.7 d/s) | 61.962 s (83.6 d/s) | 110.39 MiB / 110.39 MiB | 73.19 MiB / 77.19 MiB |
| **fiqa** | Lexical | — | 2.741 / 3.808 / 24.509 ms (2.0 ms) | 18.021 / 34.947 / 41.2 ms (17.165 ms) | 2.812 s (20497.2 d/s) | 56.761 s (1015.5 d/s) | 32.88 MiB / 32.88 MiB | 202.06 MiB / 206.06 MiB |
| **fiqa** | Hybrid (`bge-m3`) | 3.946 / 4.556 ms | 1588.355 / 1614.966 / 1634.468 ms (1583.054 ms) | 64.586 / 82.065 / 89.598 ms (59.553 ms) | 451.139 s (127.8 d/s) | 422.579 s (136.4 d/s) | 651.04 MiB / 651.05 MiB | 727.27 MiB / 731.27 MiB |

## Memory & Parity Verification

| Dataset | Arm | Parity (Docs) | XERJ Peak Ingest / Post-Query RSS | TreeDB Peak Ingest / Post-Query RSS | XERJ Embed Texts | TreeDB Embed Texts |
| --- | --- | --- | ---: | ---: | ---: | ---: |
| **nfcorpus** | Lexical | XERJ 3,633 / TreeDB 3,633 (3,674 chunks) | N/A / 262.2 MiB | 441.49 / 86.96 MiB | 0 | 0 |
| **nfcorpus** | Hybrid (`bge-m3`) | XERJ 3,633 / TreeDB 3,633 (3,674 chunks) | N/A / 2046.25 MiB | 481.37 / 132.17 MiB | 15,799 | 4,320 |
| **scifact** | Lexical | XERJ 5,183 / TreeDB 5,183 (5,259 chunks) | N/A / 280.47 MiB | 524.02 / 113.48 MiB | 0 | 0 |
| **scifact** | Hybrid (`bge-m3`) | XERJ 5,183 / TreeDB 5,183 (5,259 chunks) | N/A / 2522.5 MiB | 482.51 / 174.97 MiB | 20,988 | 5,859 |
| **fiqa** | Lexical | XERJ 57,638 / TreeDB 57,600 (58,860 chunks) | N/A / 455.2 MiB | 1988.38 / 384.11 MiB | 0 | 0 |
| **fiqa** | Hybrid (`bge-m3`) | XERJ 57,638 / TreeDB 57,600 (58,860 chunks) | N/A / 3118.31 MiB | 2021.25 / 924.78 MiB | 124,369 | 60,156 |

## Key Takeaways (Pre-Optimization Baseline)

1. **3-for-3 Lexical Quality Win for TreeDB WAL-on:** Even prior to English stemming or code-aware tokenization (#48), TreeDB BM25F outperformed XERJ default lexical `multi_match` on all three BEIR corpora (`NFCorpus` `0.3042` vs `0.3016`, `SciFact` `0.6661` vs `0.6537`, `FiQA-2018` `0.2398` vs `0.2390`).
2. **Scale-Up Breakout on FiQA-2018 (57,638 docs / 648 test queries):**
   - **Shared `bge-m3` Vector-Only Quality:** TreeDB achieved **`0.4096` nDCG@10** (`0.4718` Recall@10) vs XERJ `0.3710` (`0.4358`) — **`+0.0386` (+10.4%)**.
   - **Hybrid Query Latency (p50 / p95 / p99):** TreeDB **`64.6 / 82.1 / 89.6 ms`** vs XERJ **`1,588.4 / 1,615.0 / 1,634.5 ms`** (**`24.6×` faster** than XERJ under 57.6k docs).
   - **Hybrid Ingest & Memory:** TreeDB finished hybrid ingest faster on all three datasets (`44.0 s` vs `54.4 s`, `62.0 s` vs `74.4 s`, `422.6 s` vs `451.1 s` — note that XERJ's default `semantic_text` chunker embedded `2.1×–3.7×` as many text chunks: `15,799` vs `4,320`, `20,988` vs `5,859`, and `124,369` vs `60,156`) while using **`3.4×–15.5×` less post-query RSS** (`132 MiB` vs `2,046 MiB` NFCorpus, `175 MiB` vs `2,523 MiB` SciFact, `925 MiB` vs `3,118 MiB` FiQA).
3. **Honest Gaps Surfaced for Rounds 1–3 (#50):**
   - **Lexical Cold Ingest:** XERJ's Rust/Tantivy ingest was `4×–20×` faster on lexical-only corpora (`2.81 s` vs `56.76 s` on FiQA) — directly targeted by Round 1 (#45) and Round 2 (#47).
   - **Lexical Durable Disk & FiQA Hybrid Disk:** TreeDB's WAL-excluded lexical footprint (`202.06 MiB` vs XERJ `32.88 MiB` on FiQA, `6.1×`) and FiQA hybrid disk (`727.27 MiB` vs `651.04 MiB`) reflect LZ4 block compression and uncompacted leaf generations — directly targeted by Round 3 (#49).
   - **Hybrid nDCG@10 & SciFact Vector-Only (`0.6328` vs `0.6689`):** XERJ held a small Hybrid nDCG@10 lead on all three datasets (`0.3386` vs `0.3344` NFCorpus, `0.7016` vs `0.6972` SciFact, `0.3616` vs `0.3372` FiQA). SciFact vector recall suffered from legacy `[-1, +1]` `scalar_u8` quantization (addressed in Round 1 #45 via `per_granule_alpha` + `M=24, EfConstruction=200`), and FiQA hybrid fusion shows lexical RRF weighting diluting strong semantic vectors (`0.4096` vector-only → `0.3372` hybrid, tracked for Round 2 tuning).
4. **Methodology & Measurement Notes:**
   - **FiQA Parity:** BEIR `fiqa` contains `38` empty-body source documents (`57,638` total, `57,600` non-empty); TreeDB skips empty files by design (`files_indexed=57,600`, `58,860` chunks), while XERJ counts all `57,638` documents. All `648` test queries and qrels were scored identically via `pytrec_eval`.
   - **XERJ Peak Ingest RSS (`N/A` in this baseline run):** The initial capture overwrote `srv.pid` on cold restart before looking up `PeakRSSMonitor` (`peaks.get(srv.pid)`), so XERJ peak ingest RSS was not recorded for this baseline run and is marked `null` / `N/A`. Fixed in `run_compare.py` (`ingest_pid = srv.pid`) for the post-optimization rerun.
   - **Query Request Shapes:** XERJ queries request `size: 100, _source: false`; TreeDB MCP `search_code` requests `top_k: 30` with default snippet fields; both are evaluated strictly at `@10` (`ndcg_cut_10`, `recall_10`).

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

## Post-Optimization Rerun (Rounds 1–3: `treedb-repo-mcp@3a9af51b`, `gomap@0d8e25581`)

Full post-optimization rerun on the same `host111` NVMe + RTX 5060 GPU (`results_post_opt.json`, WAL-on `command_wal_durable`; NFCorpus and SciFact run fresh on both engines, FiQA run fresh on TreeDB against the unchanged same-host `xerj v1.0.0-rc.105` baseline):

### Quality Before vs After (`pytrec_eval` nDCG@10 — 6-for-6 Lexical + Hybrid Sweep Over XERJ)

| Dataset | Arm | TreeDB Before | TreeDB After (R1–R3) | Delta | XERJ `v1.0.0-rc.105` | TreeDB vs XERJ |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| **nfcorpus** | Lexical BM25F | 0.3042 | **0.3261** | **+7.2%** | 0.3016 | **+0.0245 (+8.1%)** |
| **nfcorpus** | Shared `bge-m3` Hybrid | 0.3344 | **0.3513** | **+5.1%** | 0.3386 | **+0.0127 (+3.8%)** |
| **nfcorpus** | Shared `bge-m3` Vector-Only | 0.3128 | 0.3156 | +0.9% | **0.3243** | -0.0087 |
| **scifact** | Lexical BM25F | 0.6661 | **0.6960** | **+4.5%** | 0.6537 | **+0.0423 (+6.5%)** |
| **scifact** | Shared `bge-m3` Hybrid | 0.6972 | **0.7030** | **+0.8%** | 0.7016 | **+0.0014 (+0.2%)** |
| **scifact** | Shared `bge-m3` Vector-Only | 0.6328 | 0.6368 | +0.6% | **0.6689** | -0.0321 |
| **fiqa** | Lexical BM25F | 0.2398 | **0.2433** | **+1.5%** | 0.2390 | **+0.0043 (+1.8%)** |
| **fiqa** | Shared `bge-m3` Hybrid | 0.3372 | **0.3660** | **+8.5%** | 0.3616 | **+0.0044 (+1.2%)** |
| **fiqa** | Shared `bge-m3` Vector-Only | 0.4096 | **0.4116** | **+0.5%** | 0.3710 | **+0.0406 (+10.9%)** |

### Ingest, Durable Disk (WAL-excl), Peak RSS & Latency Before vs After

| Dataset | Arm | TreeDB Ingest (Before → After) | TreeDB Disk WAL-excl (Before → After) | TreeDB Peak RSS (Before → After) | TreeDB Total p50 vs XERJ |
| --- | --- | ---: | ---: | ---: | ---: |
| **nfcorpus** | Lexical | 4.047 s → **2.257 s (-44.2%)** | 19.50 → **13.92 MiB (-28.6%)** | 441.5 → 624.4 MiB | 3.06 ms vs 1.29 ms |
| **nfcorpus** | Hybrid | 44.003 s → **41.850 s (-4.9%)** | 51.65 → **48.63 MiB (-5.8%)** | 481.4 → 486.8 MiB | **52.5 ms** vs 74.6 ms |
| **scifact** | Lexical | 5.333 s → **2.935 s (-45.0%)** | 27.23 → **17.69 MiB (-35.0%)** | 524.0 → 702.9 MiB | 5.52 ms vs 1.57 ms |
| **scifact** | Hybrid | 61.962 s → **58.719 s (-5.2%)** | 73.19 → **68.87 MiB (-5.9%)** | 482.5 → 634.6 MiB | **55.3 ms** vs 120.4 ms |
| **fiqa** | Lexical | 56.761 s → **22.998 s (-59.5%)** | 202.06 → **122.55 MiB (-39.3%)** | 1,988.4 → **1,034.9 MiB (-48.0%)** | 18.74 ms vs 2.74 ms |
| **fiqa** | Hybrid | 422.579 s → 433.413 s (+2.6%) | 727.27 → **705.38 MiB (-3.0%)** | 2,021.3 → **1,647.8 MiB (-18.5%)** | **65.1 ms** vs 1,588.4 ms (**24.4× faster**) |

**Takeaway:** Rounds 1–3 flipped **all three Hybrid nDCG@10 scores from losses to wins over XERJ** (`NFCorpus 0.3513 vs 0.3386`, `SciFact 0.7030 vs 0.7016`, `FiQA 0.3660 vs 0.3616`), pushed **all three Lexical nDCG@10 scores further ahead** (cutting NFCorpus empty queries from `25 → 9`), cut FiQA lexical ingest by **`-59.5%`** (`56.8 s → 23.0 s`), cut FiQA lexical durable disk by **`-39.3%`** (`202.1 → 122.6 MiB`), and cut FiQA lexical peak RSS by **`-48.0%`** (`1,988 → 1,035 MiB`). Honest remaining gaps: XERJ still leads on tiny-corpus lexical ingest (`1.0–2.8 s`), lexical-only disk size (`4.5–32.9 MiB`), and NFCorpus/SciFact vector-only nDCG@10 (where XERJ's chunker embeds `3.6×` more sub-chunks).
