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

Captured on idle `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X, Go `1.26.3`, OpenSearch `2.19.0` Docker) at `snissn/treedb-repo-mcp@71afbab8` (`snissn/gomap@9ed97158`) with `track_total_hits: true`. Both engines matched with 100% hit parity across all harness checks.

| Scale (Config) | Engine | `/_bulk` Throughput (Wall) | `match_filter` p50 / p95 | `bigint_range` p50 / p95 | `array_range` p50 / p95 | Memory (MiB)¹ | Disk Uncompacted (MiB)² | Disk WAL-Excl (MiB)² | Disk Compacted (MiB)³ | Compact Time | Count Parity |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|
| 10,000 (`1×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | **33,601 docs/s** | **0.58 / 0.95 ms** | **0.13 / 0.17 ms** | **0.28 / 0.31 ms** (`total=3950`) | **251.6** | 3.41 | 3.41 | 3.42 | 0.14 s | 100% |
| 10,000 (`1×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 31,234 docs/s | 1.50 / 3.01 ms | 0.99 / 1.47 ms | 0.87 / 1.18 ms (`total=3950`) | 2,661.4 | 0.86 | 0.86 | — | — | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | 38,292 docs/s | **1.65 / 2.06 ms** | **0.13 / 0.14 ms** | 1.49 / 1.87 ms (`total=39500`) | **660.7** | 29.54 | 29.54 | 28.80 | 0.70 s | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 75,522 docs/s | 1.75 / 4.06 ms | 0.95 / 1.39 ms | 0.99 / 1.73 ms (`total=39500`) | 2,710.5 | 8.47 | 8.47 | — | — | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | TreeDB (`--enable-es-compat`) | 39,908 docs/s (25.06 s) | 15.97 / 16.93 ms | **0.13 / 0.22 ms** | 25.84 / 30.65 ms (`total=395000`) | **1,128.0** | 289.06 | 289.06 | 291.31 | 3.75 s | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | OpenSearch 2.19.0 | 91,507 docs/s (10.93 s) | 5.84 / 7.73 ms | 1.11 / 1.41 ms | 2.58 / 8.79 ms (`total=395000`) | 4,918.3 | 93.00 | 93.00 | — | — | 100% |

<sub>¹ Memory is measured via `ps` process RSS for TreeDB and `docker stats` container memory usage for OpenSearch; ratios reflect those two harness metrics rather than an identical measurement method.</sub><br>
<sub>² Disk Uncompacted is the full TreeDB `--data-dir` (B-tree indexes, secondary indexes, and WAL) vs OpenSearch's `_stats` index store size (which excludes the translog). Disk WAL-Excl excludes WAL files from `--data-dir` (identical to Uncompacted here because `--enable-es-compat` writes through TreeDB's WAL-less bulk path or checkpoints cleanly before measurement).</sub><br>
<sub>³ Disk Compacted and Compact Time reflect running offline `treedb-repo-mcp db compact --db <data-dir> --json` after stopping the daemon.</sub>

### Key Takeaways & Honest Tradeoffs

- **Memory footprint (`4.1×–10.6×` lower harness memory):** TreeDB stays at **`251.6 MiB`** process RSS at 10k (vs OpenSearch's `2,661.4 MiB` container memory, **10.6× lower**), **`660.7 MiB`** at 100k (vs `2,710.5 MiB`, **4.1× lower**), and **`1,128.0 MiB`** at 1M (vs `4,918.3 MiB` on a 4 GiB JVM heap, **4.4× lower**, saving `3,790 MiB`) with zero JVM overhead.
- **Exact `> 2^53` `bigint_range` (`7.3×–8.5×` faster):** TreeDB delivers **`0.13 / 0.17 ms`** at 10k (**7.6× faster** p50), **`0.13 / 0.14 ms`** at 100k (**7.3× faster** p50), and **`0.13 / 0.22 ms`** at 1M (**8.5× faster** p50) with flat sub-millisecond latency across a 100× increase in document count.
- **Small-to-mid scale search wins (10k–100k):** At 10k, TreeDB edges out OpenSearch on `/_bulk` throughput (`33,601` vs `31,234 docs/s`) while beating OpenSearch on `match_filter` (**2.6× faster** p50: `0.58` vs `1.50 ms`) and `array_range` (**3.1× faster** p50: `0.28` vs `0.87 ms`). At 100k, TreeDB remains faster on `match_filter` (**1.1× faster** p50, **2.0× faster** p95: `1.65 / 2.06 ms` vs `1.75 / 4.06 ms`), while OpenSearch pulls ahead on `array_range` (`0.99 / 1.73 ms` vs `1.49 / 1.87 ms`).
- **1M-doc high-selectivity & bulk-ingest tradeoffs:** At 100k–1M docs, OpenSearch ingests `/_bulk` roughly `2.0×–2.3×` faster (`75,522` vs `38,292 docs/s` at 100k; `91,507` vs `39,908 docs/s` at 1M). At 1M docs, OpenSearch's Lucene BKD/inverted indexes are faster on broad-match queries: `match_filter` (`5.84 / 7.73 ms` vs `15.97 / 16.93 ms`) and high-cardinality `array_range` (`total=395000`, `2.58 / 8.79 ms` vs `25.84 / 30.65 ms`).
- **On-disk footprint tradeoff:** TreeDB's full data directory (persistent B-tree indexes, secondary indexes, and WAL) is `3.1×–4.0×` larger than OpenSearch's `_stats` index store size (`3.42` vs `0.86 MiB` at 10k; `28.80` vs `8.47 MiB` at 100k; `291.31` vs `93.00 MiB` at 1M after `db compact`; note that OpenSearch's `_stats` store size excludes the translog, and append-only bulk ingest without updates leaves minimal dead space for `db compact` to reclaim).
