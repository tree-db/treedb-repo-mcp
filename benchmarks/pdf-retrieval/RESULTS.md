# PDF Chunking, Vector Embedding Formatting & Hybrid Retrieval Optimization Results (#203)

## Test Environment & Corpus

- **Measurement Baseline Commit:** `ec9a7b2616b6dcb2f0b38c8de49f462b5594416b` (rebased cleanly onto `origin/main` `080a762561240fd1d24c7b4ab88ba495b72f7ac2` after #211 & #212 merged)
- **Hardware:** Apple M3, 16 GiB RAM (`Darwin-25.2.0-arm64`), Apple Metal GPU acceleration
- **PDF Extractor:** LiteParse `lit` `crates-v2.21.5` (`--pdf-ocr=off`, digital extraction)
- **Embedding Model:** `embeddinggemma-2` (`embeddinggemma-2-UD-Q4_K_XL.gguf`, 768d, mean pooling via `llama.cpp` `llama-b12857` Metal)
- **Corpus (`corpus.json`):** 5 real open-access arXiv PDFs (130 total pages):
  - `attention.pdf` (15p — Vaswani et al., ML prose, Tables 1–4, attention equations, references, attention visualizations)
  - `ligo_gw150914.pdf` (16p — Abbott et al., 2-column PRL physics paper, chirp mass equation, Table I, Figures 1–4, unlabeled PRL references, collaboration author list)
  - `maldacena_adscft.pdf` (22p — Maldacena, heavy LaTeX AdS/CFT equations, D3/M5/M2/D1+D5 near-horizon metrics, appendix, references)
  - `deepseekmath.pdf` (30p — Shao et al., dense GSM8K/MATH Tables 1–9, GRPO objective & KL estimator equations, references, post-references Appendix A)
  - `witten_chern_simons.pdf` (47p — Itzykson & Zuber `hep-th/9201001`, Kontsevich integrals, Schur functions, Grassmannians/KdV, matrix Airy, Virasoro, Tables I–II, references)
- **Evaluation Set (`queries.json`):** 35 natural-language queries with exact physical `(pdf, pages)` gold labels across 5 categories:
  - `factual_prose` (8), `dense_table` (7), `math_equation` (7), `figure_disambiguation` (8), `bibliography_collision` (5)
- **Storage Accounting:** TreeDB disk bytes are measured **WAL-excluded** (durable `index.db` + `leaf_vlog` + `value_vlog` + `column_assets`, excluding ephemeral `wal/`).

---

## Executive Summary: Before (`ec9a7b2`) vs After (#203) at `1500/220`

Inspecting real `lit crates-v2.21.5` output on the 5 arXiv PDFs revealed that digital PDF extraction emits plain-text academic layout headings (e.g., `3.2.1 Scaled Dot-Product Attention`, `References`, `A. Appendix`) without Markdown `#` prefixes and without embedded PDF TOC metadata. Prior to #203, `doc_title` fell back to the bare filename, `heading` was empty on 100% of digital chunks, and `is_references` was `false` on 100% of digital chunks.

Adding plain-text academic title/section heading extraction, labeled + unlabeled (PRL-style) bibliography detection (`internal/ingest/chunk_pdf.go`), and gentle `is_references` down-weighting (`0.70` multiplier with whole-word explicit-query bypass and deferred per-file collapse in `internal/search/search.go`) produced the following end-to-end gains on the identical 35-query natural-language benchmark:

| Stage (`1500/220`, `embeddinggemma-2`) | Mode | MRR@10 | Recall@1 | Recall@5 | nDCG@10 | Bib-Collision MRR@10 | Ref Hits in Top-5 |
|---|---|---:|---:|---:|---:|---:|---:|
| **Before (`ec9a7b2` baseline)** | Lexical | 0.8571 | 0.8286 | 0.8857 | 0.7512 | 0.7000 | *(untagged)* |
| **Before (`ec9a7b2` baseline)** | Vector | 0.9143 | 0.8571 | 0.9714 | 0.8089 | 0.7000 | *(untagged)* |
| **Before (`ec9a7b2` baseline)** | Hybrid | 0.9000 | 0.8571 | 0.9429 | 0.8089 | 0.7000 | *(untagged)* |
| **After (#203, plain-text headers + `is_references=0.70`)** | **Lexical** | **0.9714 (+0.1143)** | **0.9714** | **0.9714** | **0.8720 (+0.1208)** | **1.0000 (+0.3000)** | **1 (-90%)** |
| **After (#203, plain-text headers + `is_references=0.70`)** | **Vector** | **0.9429 (+0.0286)** | **0.9143** | **0.9714** | **0.8259 (+0.0170)** | **0.9000 (+0.2000)** | **1 (-92%)** |
| **After (#203, plain-text headers + `is_references=0.70`)** | **Hybrid** | **0.9571 (+0.0571)** | **0.9429** | **0.9714 (+0.0285)** | **0.8434 (+0.0345)** | **1.0000 (+0.3000)** | **1 (-92%)** |

---

## Ablation 1: PDF Chunk Size & Overlap (`1200/180` vs `1500/220` vs `2200/250` vs `3000/300`)

All runs use `lit crates-v2.21.5`, `embeddinggemma-2` (`"task: search result | query: "`), and `is_references=0.70`.

| Chunk Size / Overlap | Chunks | TreeDB Disk (WAL-excl) | Sync+Embed Wall | Lex MRR@10 | Lex R@5 | Vec MRR@10 | Vec R@5 | Hyb MRR@10 | Hyb R@1 | Hyb R@5 | Hyb nDCG@10 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `1200 / 180` | 554 | 9.90 MB | 36.9s | 0.9571 | **1.0000** | 0.9429 | **1.0000** | **0.9714** | **0.9429** | **1.0000** | 0.8504 |
| **`1500 / 220` (default)** | **443** | **8.98 MB** | **80.0s** | **0.9714** | 0.9714 | 0.9429 | 0.9714 | 0.9571 | **0.9429** | 0.9714 | 0.8434 |
| `2200 / 250` | 313 | 7.86 MB | 50.6s | **0.9714** | **1.0000** | **0.9571** | **1.0000** | 0.9571 | 0.9143 | **1.0000** | 0.8398 |
| `3000 / 300` (code default) | 233 | 7.18 MB | 56.3s | 0.9429 | 0.9714 | 0.9429 | **1.0000** | 0.9429 | 0.9143 | 0.9714 | **0.8509** |

**Takeaways:**
- `3000/300` (the git code-repo default) is the weakest retrieval configuration on PDFs across all three modes (`0.9429` Lex/Vec/Hyb MRR@10), confirming that PDFs require smaller Small-to-Big chunks while git code repos stay untouched at `3000/300`.
- `1500/220` sits on the balanced Small-to-Big Pareto frontier: peak Lexical MRR@10 (`0.9714`) and Lexical R@1 (`0.9714`), peak Hybrid R@1 (`0.9429`, 33/35 rank-1), 20% fewer chunks and 10% smaller TreeDB disk than `1200/180`, and crisp single-page localization (~375 tokens/chunk) for token-budgeted MCP agents. Users optimizing strictly for maximum Hybrid recall on smaller corpora can tune `--pdf-chunk-size 1200 --pdf-chunk-overlap 180` (`0.9714` Hyb MRR@10, `1.0000` R@5); users optimizing for embedding speed & disk on large corpora can tune `--pdf-chunk-size 2200 --pdf-chunk-overlap 250` (-29% chunks, `1.0000` R@5).
- **Locked Default:** `DefaultPDFChunkSizeRunes = 1500`, `DefaultPDFChunkOverlapRunes = 220` (`ChunkSizeRunes = 3000`, `ChunkOverlapRunes = 300` unchanged for `git_repo`).

---

## Ablation 2: `QueryPrefix` on `embeddinggemma-2`

Comparing code vs document asymmetric prefixes at `1500/220`:

| QueryPrefix | Vec MRR@10 | Vec R@5 | Vec nDCG@10 | Hyb MRR@10 | Hyb R@5 | Hyb nDCG@10 |
|---|---:|---:|---:|---:|---:|---:|
| `"task: code retrieval \| query: "` | 0.9286 | 0.9429 | 0.8148 | 0.9571 | 0.9714 | 0.8213 |
| **`"task: search result \| query: "` (corpus default)** | **0.9429 (+0.0143)** | **0.9714 (+0.0285)** | **0.8259 (+0.0111)** | **0.9571** | **0.9714** | **0.8434 (+0.0221)** |

- **Locked Default:** `CorpusQueryPrefix = "task: search result | query: "` for `embeddinggemma-2` (and `q8`/`256` variants), while `git_repo` keeps `"task: code retrieval | query: "` unchanged.

---

## Ablation 3: `embedText` Formatting (Raw Body vs Contextual Header + HTML Table Flattening)

Measured directly with `embeddinggemma-2` (`"task: search result | query: "`) on the exact 443 exported `1500/220` chunks (pure cosine similarity, before `is_references` reranking):

| Embedding Input Format | Vec MRR@10 | Vec R@1 | Vec R@5 | Vec nDCG@10 |
|---|---:|---:|---:|---:|
| Raw chunk body only | 0.8714 | 0.8286 | 0.9143 | 0.7471 |
| **Contextual header (`Title \| Section \| Pages`)** | **0.9143 (+0.0429)** | **0.8857 (+0.0571)** | **0.9429 (+0.0286)** | **0.8083 (+0.0612)** |

LightOnOCR-style HTML `<table>` flattening probe (`FlattenHTMLTablesForEmbed` vs raw HTML tags):

| Table Probe | Raw HTML Chars | Flattened + Header Chars | Cosine (Raw HTML) | Cosine (Flattened + Header) | Delta |
|---|---:|---:|---:|---:|---:|
| Attention Table 2 (WMT14 BLEU / FLOPs) | 362 | 240 (-33.7%) | 0.7044 | **0.7293** | **+0.0249** |
| DeepSeekMath Table 5 (GSM8K / MATH) | 387 | 319 (-17.6%) | 0.7558 | **0.7760** | **+0.0202** |

---

## Ablation 4: Ranking Modes & `is_references` Down-Weighting Multiplier Sweep

Evaluated end-to-end against one shared `1500/220` TreeDB index (443 chunks, 41 `is_references=true` chunks across all 5 papers):

| `is_references` Multiplier | Lex MRR@10 | Lex Bib MRR@10 | Lex Refs in Top-5 | Vec MRR@10 | Vec Bib MRR@10 | Vec Refs in Top-5 | Hyb MRR@10 | Hyb R@5 | Hyb nDCG@10 | Hyb Bib MRR@10 | Hyb Refs in Top-5 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `1.00` (OFF) | 0.9286 | 0.7000 | 10 | 0.9143 | 0.7000 | 12 | 0.9286 | 0.9714 | 0.8304 | 0.8000 | 12 |
| `0.85` | 0.9714 | 1.0000 | 3 | 0.9429 | 0.9000 | 1 | 0.9571 | 0.9714 | 0.8434 | 1.0000 | 3 |
| `0.80` | 0.9714 | 1.0000 | 3 | 0.9429 | 0.9000 | 1 | 0.9571 | 0.9714 | 0.8434 | 1.0000 | 2 |
| `0.75` | 0.9714 | 1.0000 | 3 | 0.9429 | 0.9000 | 1 | 0.9571 | 0.9714 | 0.8434 | 1.0000 | 1 |
| **`0.70` (winner)** | **0.9714** | **1.0000** | **1** | **0.9429** | **0.9000** | **1** | **0.9571** | **0.9714** | **0.8434** | **1.0000** | **1** |
| `0.65` | 0.9714 | 1.0000 | 1 | 0.9429 | 0.9000 | 1 | 0.9571 | 0.9714 | 0.8434 | 1.0000 | 1 |

**Key findings:**
- `0.70` is the gentlest multiplier that achieves minimum bibliography pollution across **all three** retrieval modes (`10 -> 1` in Lexical, `12 -> 1` in Vector, `12 -> 1` in Hybrid; -90% to -92%), pushing `bibliography_collision` MRR@10 from `0.70 -> 1.00` (Lexical) and `0.80 -> 1.00` (Hybrid).
- Deferring strict per-file collapse until after `applyReferencesDownWeight` when PDFs are indexed is critical: without it, queries like `q35` where 2 bibliography chunks initially outrank main body under `max_chunks_per_file=2` drop the main-body chunk before down-weighting runs.
- Queries explicitly containing whole words `reference(s)`, `bibliography`/`bibliographies`, `citation(s)`, `cited`, `citing`, or `bibtex` bypass the penalty automatically (while substrings such as `preference` do not bypass it).

---

## Reproducing

Run the full chunk-size, `QueryPrefix`, and `embedText` ablation suites:

```bash
GOWORK=off CGO_ENABLED=0 go build -trimpath -o /tmp/treedb-repo-mcp ./cmd/treedb-repo-mcp
python3 benchmarks/pdf-retrieval/run_eval.py \
  --binary /tmp/treedb-repo-mcp \
  --corpus-dir /tmp/treedb-pdf-corpus \
  --out-json /tmp/pdf_eval_results.json
```

Temporary TreeDB directories created by `run_eval.py` are deleted automatically on exit unless `--keep-dbs` is passed.

### Reproducing the Ablation 4 `is_references` Multiplier Sweep

To reproduce all 6 sweep points (`1.00`, `0.85`, `0.80`, `0.75`, `0.70`, `0.65`) against one shared `1500/220` TreeDB index without adding dead runtime config knobs:

1. Sync and retain the shared `1500/220` index once in a dedicated work directory:
   ```bash
   python3 benchmarks/pdf-retrieval/run_eval.py \
     --binary /tmp/treedb-repo-mcp \
     --corpus-dir /tmp/treedb-pdf-corpus \
     --work-dir /tmp/treedb-pdf-sweep \
     --suite default --keep-dbs \
     --out-json /tmp/pdf_eval_mult_0.70.json
   ```
2. For each candidate multiplier `M` in `{1.00, 0.85, 0.80, 0.75, 0.70, 0.65}`, set `referencesChunkScoreMultiplier` in `internal/search/search.go`, rebuild `/tmp/treedb-repo-mcp`, and re-run with `--suite default --work-dir /tmp/treedb-pdf-sweep --keep-dbs --out-json /tmp/pdf_eval_mult_${M}.json`. (`run_eval.py` reuses the shared `db_chunk_1500_220` directory after an incremental `sync` freshness check, so only search ranking changes across sweep points.)
