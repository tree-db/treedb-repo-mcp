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
