# Apple Silicon Metal GPU Code-Embedder Benchmark Results

- **Hardware:** Apple M3, 10-core Metal GPU, 16 GB unified memory (`arm64`)
- **Runtime:** `llama.cpp` `b12857` (`llama-server --embedding -ngl 99 -fa on`)
- **Corpus:** 200 real code chunks from `snissn/treedb-repo-mcp` (same dataset as `benchmarks/ci-embedders/RESULTS.md`)
- **Queries:** 25 natural-language + architecture code-search queries

## Retrieval Quality & Apple M3 Metal GPU Performance

| Model / Preset | Dims | Size (MB) | Cold Wake (s) | Index (ch/s) | 1k-ch Repo (s) | 20-ch PR (s) | Query p50 (ms) | Query p95 (ms) | Vec MRR@10 | Hyb MRR@10 | Hyb R@5 | Peak RSS (MB) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **bm25-lexical (baseline)** | - | 0 | 0.0 | - | <0.5 | <0.1 | <1 | <1 | 0.690 | 0.690 | 0.960 | - |
| `embeddinggemma-2-q4` | 768 | 168 | 12.76 | 6.2 | 161.6 | 3.23 | 14.5 | 15.6 | **0.744** | **0.688** | 0.880 | 409 |
| `embeddinggemma-2-q4-mrl256` | 256 | 168 | 12.76 | 6.2 | 161.6 | 3.23 | 14.5 | 15.6 | **0.808** | **0.700** | 0.920 | 409 |
| `embeddinggemma-2-q8` | 768 | 296 | 1.24 | 6.0 | 166.4 | 3.33 | 16.0 | 19.0 | **0.739** | **0.713** | 0.880 | 517 |
| `embeddinggemma-2-q8-mrl256` | 256 | 296 | 1.24 | 6.0 | 166.4 | 3.33 | 16.0 | 19.0 | **0.733** | **0.713** | 0.920 | 517 |
| `jina-code-v2-q4` | 768 | 104 | 0.38 | 8.5 | 117.2 | 2.34 | 10.4 | 11.5 | **0.682** | **0.672** | 0.920 | 262 |
| `qwen3-embedding-0.6b-q8` | 1024 | 610 | 1.77 | 3.2 | 314.5 | 6.29 | 22.4 | 31.7 | **0.582** | **0.690** | 0.920 | 1214 |
| `qwen3-embedding-0.6b-q8-mrl512` | 512 | 610 | 1.77 | 3.2 | 314.5 | 6.29 | 22.4 | 31.7 | **0.608** | **0.718** | 0.880 | 1214 |
