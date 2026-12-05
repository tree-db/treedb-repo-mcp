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

Captured on idle `host111` (Linux `linux/amd64`, AMD Ryzen 7 9700X, Go `1.26.3`, OpenSearch `2.19.0` Docker) at `snissn/treedb-repo-mcp@39f4b3d3` (`snissn/gomap@70d4945b`). Both engines matched on all harness count checks (returned hit counts for all three queries, plus `hits.total.value` for `bigint_range` and `array_range`; document IDs and `match_filter` totals are not compared by the harness).

| Scale (Config) | Engine | `/_bulk` Throughput (Wall) | `match_filter` p50 / p95 | `bigint_range` p50 / p95 | `array_range` p50 / p95 | Memory (MiB)¹ | Disk (MiB)² | Count Parity |
|---|---|---:|---:|---:|---:|---:|---:|---|
| 10,000 (`1×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | 30,699 docs/s (0.326 s) | **0.62 / 0.84 ms** | **0.15 / 0.25 ms** | **0.31 / 0.42 ms** (`total=3950`) | **358.0** | 3.41 | 100% |
| 10,000 (`1×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 30,711 docs/s (0.326 s) | 1.56 / 3.32 ms | 1.00 / 1.46 ms | 0.93 / 1.28 ms (`total=3950`) | 2,733.1 | 0.86 | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | TreeDB (`--enable-es-compat`) | 35,240 docs/s (2.838 s) | **1.75 / 2.42 ms** | **0.14 / 0.21 ms** | 1.53 / 2.06 ms (`total=39500`) | **597.5** | 29.55 | 100% |
| 100,000 (`10×`, 200 iters, 2g heap) | OpenSearch 2.19.0 | 72,137 docs/s (1.386 s) | 1.89 / 5.73 ms | 1.00 / 1.50 ms | 1.10 / 1.82 ms (`total=39500`) | 2,731.0 | 8.47 | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | TreeDB (`--enable-es-compat`) | 39,697 docs/s (25.191 s) | 16.93 / 18.25 ms | **0.12 / 0.16 ms** | 25.55 / 30.27 ms (`total=395000`) | **690.6** | 289.02 | 100% |
| 1,000,000 (`100×`, 100 iters, 4g heap) | OpenSearch 2.19.0 | 89,762 docs/s (11.141 s) | 5.85 / 7.77 ms | 1.01 / 1.37 ms | 2.57 / 6.02 ms (`total=395000`) | 4,844.5 | 84.34 | 100% |

<sub>¹ Memory is measured via `ps` process RSS for TreeDB and `docker stats` container memory usage for OpenSearch; ratios reflect those two harness metrics rather than an identical measurement method.</sub><br>
<sub>² Disk is measured as the full TreeDB `--data-dir` (B-tree indexes, secondary indexes, and WAL) vs OpenSearch's `_stats` index store size (which excludes the translog).</sub>

### Key Takeaways & Honest Tradeoffs

- **Memory footprint (`4.6×–7.6×` lower harness memory):** TreeDB stays at **`358.0 MiB`** process RSS at 10k (vs OpenSearch's `2,733.1 MiB` container memory, **7.6× lower**), **`597.5 MiB`** at 100k (vs `2,731.0 MiB`, **4.6× lower**), and **`690.6 MiB`** at 1M (vs `4,844.5 MiB` on a 4 GiB JVM heap, **7.0× lower**) with zero JVM overhead.
- **Exact `> 2^53` `bigint_range` (`6.7×–8.4×` faster):** TreeDB delivers **`0.15 / 0.25 ms`** at 10k (**6.7× faster** p50), **`0.14 / 0.21 ms`** at 100k (**7.1× faster** p50), and **`0.12 / 0.16 ms`** at 1M (**8.4× faster** p50) with flat sub-millisecond latency across a 100× increase in document count.
- **Small-to-mid scale search wins (10k–100k):** At 10k, TreeDB matches OpenSearch `/_bulk` throughput (`30,699` vs `30,711 docs/s`) while beating OpenSearch on `match_filter` (**2.5× faster** p50: `0.62` vs `1.56 ms`) and `array_range` (**3.0× faster** p50: `0.31` vs `0.93 ms`). At 100k, TreeDB remains faster on `match_filter` (**1.1× faster** p50, **2.4× faster** p95: `1.75 / 2.42 ms` vs `1.89 / 5.73 ms`), while OpenSearch pulls ahead slightly on `array_range` (`1.10 / 1.82 ms` vs `1.53 / 2.06 ms`).
- **1M-doc high-selectivity & bulk-ingest tradeoffs:** At 100k–1M docs, OpenSearch ingests `/_bulk` roughly `2.0×–2.3×` faster (`72,137` vs `35,240 docs/s` at 100k; `89,762` vs `39,697 docs/s` at 1M). At 1M docs, OpenSearch's Lucene BKD/inverted indexes are faster on broad-match queries: `match_filter` (`5.85 / 7.77 ms` vs `16.93 / 18.25 ms`) and high-cardinality `array_range` (`total=395000`, `2.57 / 6.02 ms` vs `25.55 / 30.27 ms`).
- **On-disk footprint tradeoff:** TreeDB's full data directory (persistent B-tree indexes, secondary indexes, and WAL) is `3.4×–4.0×` larger than OpenSearch's `_stats` index store size (`3.41` vs `0.86 MiB` at 10k; `29.55` vs `8.47 MiB` at 100k; `289.02` vs `84.34 MiB` at 1M; note that OpenSearch's `_stats` store size excludes the translog).
