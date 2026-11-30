# GitHub CI Automatic Incremental Indexing & CPU Code-Embedder Presets

`treedb-repo-mcp` includes a reusable GitHub Action ([`action.yml`](../action.yml)) and portable snapshot commands (`snapshot` / `pull`) so repositories automatically maintain up-to-date hybrid TreeDB indexes on every push — and multi-repo MCP servers can auto-hydrate them in seconds via `register_repo`.

## Quick Start (GitHub Actions)

Add `.github/workflows/treedb-index.yml` to any repository:

```yaml
name: TreeDB Incremental Index
on:
  push:
    branches: [main]
  workflow_dispatch:

permissions:
  contents: write

jobs:
  index:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - uses: snissn/treedb-repo-mcp@main
        with:
          embed-preset: embeddinggemma-2   # default; or jina-code-v2, qwen3-embedding-0.6b, lexical
          release-tag: treedb-index-latest
```

### How Incremental Indexing Works
1. **Cache restore:** `actions/cache` restores the previous TreeDB `data-dir` from the last commit on `main`.
2. **Model cache:** `actions/cache` caches the quantized GGUF/ONNX weights (`~/.cache/treedb-embed-models/`), so warm runs have ~0s model download time.
3. **Incremental diff:** `treedb-repo-mcp snapshot` diffs `indexed_sha..HEAD` and only re-chunks and re-embeds modified files (typically **~14 seconds** for a 20-chunk PR diff on a 4-vCPU runner with `embeddinggemma-2`!).
4. **Atomic release publish:** Uploads `treedb-index.tar.gz` and SHA-256-verified `treedb-snapshot-manifest.json` to the rolling `treedb-index-latest` GitHub Release.
5. **Instant hydration:** Any `treedb-repo-mcp` multi-repo daemon calling `register_repo` (or CLI `treedb-repo-mcp pull`) automatically checks `treedb-index-latest`, verifies SHA-256 + embedding fingerprint compatibility, and hydrates the TreeDB index in seconds.

## Supported CPU/CI Embedding Presets

Run `treedb-repo-mcp embed-presets` to inspect all built-in presets, or see [`benchmarks/ci-embedders/RESULTS.md`](../benchmarks/ci-embedders/RESULTS.md) for the full 4-vCPU benchmark table:

| Preset | Model & Quant | Runtime | Dims | Size | 4-vCPU 20-ch PR | Query p50 | Hyb MRR@10 | Best For |
|---|---|---|---:|---:|---:|---:|---:|---|
| **`embeddinggemma-2`** *(default)* | EmbeddingGemma 2 UD-Q4_K_XL | `llama.cpp` | 768 | 168 MB | 14.3 s | 22 ms | **0.797** | Best overall CI/CPU default |
| `embeddinggemma-2-q8` | EmbeddingGemma 2 Q8_0 | `llama.cpp` | 768 | 296 MB | 18.9 s | 34 ms | **0.800** | Highest precision on CPU |
| `embeddinggemma-2-256` | EmbeddingGemma 2 UD-Q4_K_XL | `llama.cpp` | 256 (MRL) | 168 MB | 14.3 s | 22 ms | **0.780** | 3× smaller vector storage |
| `jina-code-v2` | Jina Code V2 Q4_K_M | `llama.cpp` | 768 | 104 MB | **9.4 s** | 14 ms | 0.731 | Fastest ultra-light CPU |
| `jina-code-v2-onnx` | Jina Code V2 INT8 ONNX | `onnxruntime` | 768 | 154 MB | 10.8 s | **7 ms** | 0.739 | Pure ONNX CPU (zero PyTorch) |
| `qwen3-embedding-0.6b` | Qwen3-Embedding-0.6B Q8_0 | `llama.cpp` | 1024 | 610 MB | 39.0 s | 89 ms | 0.730 | 32K long-context retrieval |
| `bge-m3` | BAAI/bge-m3 | `openai_compat` | 1024 | 2.3 GB | 1.5 s (GPU) | - | 0.743 | Dedicated GPU servers |
| `lexical` | None (BM25F + AST symbols) | none | 0 | 0 MB | <0.1 s | <1 ms | 0.720 | Zero-dependency instant CI |
