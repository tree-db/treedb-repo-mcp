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

Captured on idle `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X, OpenSearch `2.19.0` Docker) at `snissn/treedb-repo-mcp@6a62d934` (`snissn/gomap@caefd342`) with `track_total_hits: true`. Both engines matched with 100% hit parity across all harness checks.

| Scale (Config) | Engine | `/_bulk` Throughput (Wall) | `match_filter` p50 / p95 | `bigint_range` p50 / p95 | `array_range` p50 / p95 | Memory (MiB)¹ | Disk Uncompacted (MiB)² | Disk WAL-Excl (MiB)² | Disk Compacted (MiB)³ | Compact Time | Count Parity |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|
| 10,000 (`1×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | 31,705 docs/s | **0.54 / 0.83 ms** | **0.13 / 0.20 ms** | **0.28 / 0.35 ms** (`total=3950`) | **279.6** | 3.41 | 3.41 | 3.42 | 0.16 s | 100% |
| 10,000 (`1×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 38,305 docs/s | 1.58 / 3.43 ms | 1.03 / 1.70 ms | 0.98 / 1.33 ms (`total=3950`) | 2,586.6 | 0.86 | 0.86 | — | — | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | 31,160 docs/s | **1.44 / 2.12 ms** | **0.16 / 0.22 ms** | 1.62 / 2.25 ms (`total=39500`) | **569.3** | 29.55 | 29.55 | 28.81 | 0.64 s | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 75,598 docs/s | 1.88 / 4.97 ms | 1.05 / 1.49 ms | 1.11 / 2.12 ms (`total=39500`) | 2,714.6 | 8.46 | 8.46 | — | — | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | TreeDB (`--enable-es-compat`) | 35,791 docs/s (27.94 s) | 13.91 / 17.20 ms | **0.13 / 0.20 ms** | 20.35 / 47.59 ms (`total=395000`) | **1,016.6** | 289.06 | 289.06 | 291.76 | 5.09 s | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | OpenSearch 2.19.0 | 74,459 docs/s (13.43 s) | 6.45 / 9.47 ms | 1.13 / 1.99 ms | 5.12 / 20.25 ms (`total=395000`) | 4,959.2 | 104.85 | 104.85 | — | — | 100% |

<sub>¹ Memory is measured via `ps` process RSS for TreeDB and `docker stats` container memory usage for OpenSearch; ratios reflect those two harness metrics rather than an identical measurement method.</sub><br>
<sub>² Disk Uncompacted is the full TreeDB `--data-dir` (B-tree indexes, secondary indexes, and WAL) vs OpenSearch's `_stats` index store size (which excludes the translog). Disk WAL-Excl excludes WAL files from `--data-dir` (identical to Uncompacted here because `--enable-es-compat` writes through TreeDB's WAL-less bulk path or checkpoints cleanly before measurement).</sub><br>
<sub>³ Disk Compacted and Compact Time reflect running offline `treedb-repo-mcp db compact --db <data-dir> --json` after stopping the daemon.</sub>

### Key Takeaways & Honest Tradeoffs

- **Memory footprint (`4.8×–9.3×` lower harness memory):** TreeDB stays at **`279.6 MiB`** process RSS at 10k (vs OpenSearch's `2,586.6 MiB` container memory, **9.3× lower**), **`569.3 MiB`** at 100k (vs `2,714.6 MiB`, **4.8× lower**), and **`1,016.6 MiB`** at 1M (vs `4,959.2 MiB` on a 4 GiB JVM heap, **4.9× lower**, **`3.85 GiB` saved**) with zero JVM overhead.
- **Exact `> 2^53` `bigint_range` (`6.6×–8.7×` faster p50):** TreeDB delivers **`0.13 / 0.20 ms`** at 10k (**7.9× faster** p50), **`0.16 / 0.22 ms`** at 100k (**6.6× faster** p50), and **`0.13 / 0.20 ms`** at 1M (**8.7× faster** p50 / **10.0× faster** p95) with flat sub-millisecond latency across a 100× increase in document count.
- **Small-to-mid scale search wins (10k–100k):** At 10k, TreeDB beats OpenSearch on `match_filter` (**2.9× faster** p50 / **4.1× faster** p95: `0.54 / 0.83 ms` vs `1.58 / 3.43 ms`) and `array_range` (**3.5× faster** p50: `0.28 / 0.35 ms` vs `0.98 / 1.33 ms`). At 100k, TreeDB remains faster on `match_filter` (**1.3× faster** p50 / **2.3× faster** p95: `1.44 / 2.12 ms` vs `1.88 / 4.97 ms`), while OpenSearch pulls ahead on `array_range` (`1.11 / 2.12 ms` vs `1.62 / 2.25 ms`).
- **Bulk-ingest & 1M-doc broad-match tradeoffs:** OpenSearch ingests `/_bulk` faster at every scale (`38,305` vs `31,705 docs/s` at 10k; `75,598` vs `31,160 docs/s` at 100k; `74,459` vs `35,791 docs/s` at 1M). At 1M docs, OpenSearch's Lucene BKD/inverted indexes are faster on broad-match queries: `match_filter` (`6.45 / 9.47 ms` vs `13.91 / 17.20 ms`) and high-cardinality `array_range` (`total=395000`, `5.12 / 20.25 ms` vs `20.35 / 47.59 ms`).
- **On-disk footprint tradeoff:** TreeDB's full data directory (persistent B-tree indexes, secondary indexes, and WAL) is `2.8×–4.0×` larger than OpenSearch's `_stats` index store size (`3.42` vs `0.86 MiB` at 10k; `28.81` vs `8.46 MiB` at 100k; `291.76` vs `104.85 MiB` at 1M after `db compact`; note that OpenSearch's `_stats` store size excludes the translog, and append-only bulk ingest without updates leaves minimal dead space for `db compact` to reclaim).
