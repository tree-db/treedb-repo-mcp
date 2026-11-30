# CPU / GitHub-Runner Code-Embedder Benchmark Results

- **Corpus:** 200 real code chunks from `snissn/treedb-repo-mcp` (Go + Markdown)
- **Queries:** 25 natural-language + architecture code-search queries
- **CPU Cap:** 4 vCPUs (`taskset -c 0-3`, `OMP_NUM_THREADS=4`, `llama-server -t 4`, `onnxruntime intra_op=4`) on x86_64 Intel Core i5-11400F (GitHub `ubuntu-latest` 4-vCPU equivalent)

## Retrieval Quality & 4-vCPU Performance

| Model / Preset | Runtime | Dims | Size (MB) | Cold Load (s) | Index (ch/s) | 20-ch PR (s) | Query p50 (ms) | Vec MRR@10 | Vec R@5 | Hyb MRR@10 | Hyb R@5 | Peak RSS (MB) |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **bm25-lexical (baseline)** | pure CPU | - | 0 | 0.0 | - | <0.1 | <1 | 0.720 | 0.960 | 0.720 | 0.960 | - |
| `embeddinggemma-2-q8` | llama.cpp (-t 4) | 768 | 296 | 1.0 | 1.06 | 18.9 | 34 | **0.729** | 0.920 | **0.800** | 0.960 | 667 |
| `embeddinggemma-2-q8-mrl256` | llama.cpp (-t 4) | 256 | 296 | 1.0 | 1.06 | 18.9 | 34 | **0.763** | 0.960 | **0.770** | 0.960 | 667 |
| `embeddinggemma-2-q4` | llama.cpp (-t 4) | 768 | 168 | 1.0 | 1.39 | 14.3 | 22 | **0.761** | 0.920 | **0.797** | 0.960 | 603 |
| `embeddinggemma-2-q4-mrl256` | llama.cpp (-t 4) | 256 | 168 | 1.0 | 1.39 | 14.3 | 22 | **0.760** | 0.920 | **0.780** | 0.960 | 603 |
| `jina-code-v2-gguf-q4` | llama.cpp (-t 4) | 768 | 104 | 0.2 | 2.14 | 9.4 | 14 | **0.691** | 0.880 | **0.731** | 0.880 | 322 |
| `qwen3-embedding-0.6b-q8` | llama.cpp (-t 4) | 1024 | 610 | 0.8 | 0.51 | 39.0 | 89 | **0.669** | 0.880 | **0.730** | 0.920 | 1255 |
| `qwen3-embedding-0.6b-q8-mrl512` | llama.cpp (-t 4) | 512 | 610 | 0.8 | 0.51 | 39.0 | 89 | **0.686** | 0.880 | **0.708** | 0.920 | 1255 |
| `jina-code-v2-onnx-int8` | onnxruntime CPU (4t) | 768 | 154 | 0.3 | 1.85 | 10.8 | 7 | **0.698** | 0.840 | **0.739** | 0.920 | 1822 |
| `bge-m3-gpu-ref` | GPU ref (RTX 5060 Ti) | 1024 | 2270 | 0.0 | 13.50 | 1.5 | 1451 | **0.696** | 0.880 | **0.743** | 0.920 | 0 |
