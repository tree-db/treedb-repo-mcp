# ES-to-TreeDB Migration Benchmark (`--enable-es-compat`)

A 1-command local benchmark measuring RAM RSS, on-disk footprint, `/_bulk` ingest throughput, and `/_search` p50/p95 latency on TreeDB's opt-in zero-dependency Elasticsearch-compatible HTTP surface (`--enable-es-compat`), with optional side-by-side comparison against a single-node Elasticsearch or OpenSearch instance.

## Quickstart

```bash
# Run TreeDB standalone (builds CGO_ENABLED=0 binary automatically)
bash examples/es-compat-bench/run_es_bench.sh

# Customize scale or compare side-by-side against Elasticsearch / OpenSearch
bash examples/es-compat-bench/run_es_bench.sh \
  --docs 5000 \
  --queries 100 \
  --es-url http://127.0.0.1:9200
```

## What It Benchmarks

1. **`/_bulk` NDJSON Ingest**: Indexes synthetic incident documents containing text fields, categorical filters, exact `> 2^53` 64-bit `snowflake_id` integers, and multivalued `latency_ms` arrays.
2. **Resource Footprint**: Measures live TreeDB process RSS (`ps -o rss=`) and on-disk storage directory size.
3. **`/_search` Latency (`p50` / `p95`)**:
   - `match_filter`: `bool.must` full-text `match` + `bool.filter` `term`
   - `bigint_range`: exact `> 2^53` `range` comparison (`big.Rat`, zero `float64` precision loss)
   - `array_range`: multivalued numeric array `range` matching

## Measured Results (`1× / 10× / 100×` — 10k / 100k / 1M Docs)

Captured on exclusive `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X, OpenSearch `2.19.0` Docker) at `snissn/treedb-repo-mcp@f0f5a32` (`snissn/gomap@8926faf7b4c5`, including L2-resident dense-ID bitset dedup from `snissn/gomap#6445`) with `track_total_hits: true`. Both engines matched with 100% hit parity across all harness checks.

| Scale (Config) | Engine | `/_bulk` Throughput (Wall) | `match_filter` p50 / p95 | `bigint_range` p50 / p95 | `array_range` p50 / p95 | Memory (MiB)¹ | Disk Uncompacted (MiB)² | Disk WAL-Excl (MiB)² | Disk Compacted (MiB)³ | Compact Time | Count Parity |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|
| 10,000 (`1×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | 32,561 docs/s (0.31 s) | **0.49 / 0.63 ms** | **0.17 / 0.31 ms** | **0.26 / 0.45 ms** (`total=3950`) | **255.6** | 3.43 | 3.43 | 3.43 | 0.06 s | 100% |
| 10,000 (`1×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 40,149 docs/s (0.25 s) | 1.43 / 3.23 ms | 0.98 / 1.48 ms | 0.89 / 1.20 ms (`total=3950`) | 2,735.1 | 0.86 | 0.86 | — | — | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | 38,246 docs/s (2.62 s) | **1.48 / 1.84 ms** | **0.13 / 0.17 ms** | 1.23 / **1.44 ms** (`total=39500`) | **642.2** | 28.32 | 28.32 | 27.82 | 0.28 s | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 73,998 docs/s (1.35 s) | 1.79 / 4.41 ms | 0.97 / 1.45 ms | **1.03** / 1.78 ms (`total=39500`) | 2,727.9 | 8.46 | 8.46 | — | — | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | TreeDB (`--enable-es-compat`) | 38,403 docs/s (26.04 s) | 13.57 / 14.78 ms | **0.13 / 0.21 ms** | 11.23 / 12.00 ms (`total=395000`) | **1,123.3** | 279.29 | 279.29 | 279.73 | 0.59 s | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | OpenSearch 2.19.0 | 96,389 docs/s (10.38 s) | **5.84 / 8.57 ms** | 1.04 / 1.39 ms | **2.36 / 7.72 ms** (`total=395000`) | 4,855.8 | 84.31 | 84.31 | — | — | 100% |

<sub>¹ Memory is measured via `ps` process RSS for TreeDB and `docker stats` container memory usage for OpenSearch; ratios reflect those two harness metrics rather than an identical measurement method.</sub><br>
<sub>² Disk Uncompacted is the full TreeDB `--data-dir` (B-tree indexes, secondary indexes, and WAL) vs OpenSearch's `_stats` index store size (which excludes the translog). Disk WAL-Excl excludes WAL files from `--data-dir` (identical to Uncompacted here because `--enable-es-compat` writes through TreeDB's WAL-less bulk path or checkpoints cleanly before measurement).</sub><br>
<sub>³ Disk Compacted and Compact Time reflect running offline `treedb-repo-mcp db compact --db <data-dir> --json` after stopping the daemon.</sub>

### Key Takeaways & Honest Tradeoffs

- **Memory footprint (`4.25×–10.7×` lower harness memory):** TreeDB stays at **`255.6 MiB`** process RSS at 10k (vs OpenSearch's `2,735.1 MiB` container memory, **10.7× lower**), **`642.2 MiB`** at 100k (vs `2,727.9 MiB`, **4.25× lower**), and **`1,123.3 MiB`** at 1M (vs `4,855.8 MiB` on a 4 GiB JVM heap, **4.32× lower**, **`3.65 GiB` saved**) with zero JVM overhead.
- **Exact `> 2^53` `bigint_range` (`5.8×–8.0×` faster p50):** TreeDB delivers **`0.17 / 0.31 ms`** at 10k (**5.8× faster** p50), **`0.13 / 0.17 ms`** at 100k (**7.5× faster** p50), and **`0.13 / 0.21 ms`** at 1M (**8.0× faster** p50 / **6.6× faster** p95) with flat sub-millisecond latency across a 100× increase in document count.
- **1M `array_range` speedup (`1.81×` faster p50 / `3.97×` faster p95 vs. Wave 11):** With `snissn/gomap#6445`'s L2-resident dense-ID bitset dedup (`4baa97d4`), 1M `array_range` (`total=395,000`) dropped from `20.35 / 47.59 ms` to **`11.23 / 12.00 ms`**, and 100k `array_range` p95 (`1.44 ms`) now beats OpenSearch (`1.78 ms`).
- **Small-to-mid scale search wins (10k–100k):** At 10k, TreeDB beats OpenSearch on `match_filter` (**2.9× faster** p50 / **5.1× faster** p95: `0.49 / 0.63 ms` vs `1.43 / 3.23 ms`) and `array_range` (**3.4× faster** p50: `0.26 / 0.45 ms` vs `0.89 / 1.20 ms`). At 100k, TreeDB remains faster on `match_filter` (**1.21× faster** p50 / **2.4× faster** p95: `1.48 / 1.84 ms` vs `1.79 / 4.41 ms`).
- **Bulk-ingest & 1M-doc broad-match tradeoffs:** OpenSearch ingests `/_bulk` faster at every scale (`40,149` vs `32,561 docs/s` at 10k; `73,998` vs `38,246 docs/s` at 100k; `96,389` vs `38,403 docs/s` at 1M). At 1M docs, OpenSearch's Lucene BKD/inverted indexes remain faster on broad-match queries: `match_filter` (`5.84 / 8.57 ms` vs `13.57 / 14.78 ms`) and high-cardinality `array_range` (`total=395000`, `2.36 / 7.72 ms` vs `11.23 / 12.00 ms`).
- **On-disk footprint tradeoff:** TreeDB's full data directory (persistent B-tree indexes, secondary indexes, and WAL) is `3.3×–4.0×` larger than OpenSearch's `_stats` index store size (`3.43` vs `0.86 MiB` at 10k; `27.82` vs `8.46 MiB` at 100k; `279.73` vs `84.31 MiB` at 1M after `db compact`; note that OpenSearch's `_stats` store size excludes the translog, and append-only bulk ingest without updates leaves minimal dead space for `db compact` to reclaim).
