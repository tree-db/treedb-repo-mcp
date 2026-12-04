# Mixed-Format Document Retrieval & Footprint Benchmark Results

All numbers below are recorded directly from [`results.json`](results.json) produced by running `python3 benchmarks/doc-retrieval/run_bench.py` against a `CGO_ENABLED=0` binary compiled from `HEAD` (`9d3edb4f60b97b24f0fa13dd7fa69f38f121690b`).

## Test Environment & Deterministic Corpus

- **Commit:** `9d3edb4f60b97b24f0fa13dd7fa69f38f121690b`
- **Toolchain:** `go version go1.26.3 darwin/arm64` (`CGO_ENABLED=0`), Python `3.15.2` (stdlib only)
- **Hardware / OS:** Apple M3, 16.0 GiB RAM (`Darwin-25.2.0-arm64`)
- **PDF Extractor:** `pdftotext` (`--pdf-ocr off`)
- **Deterministic Corpus:** **22 documents**, **102 logical units** (pages/sections/sheets/slides/chapters), **95,821 B** raw on disk across 8 formats:
  - `.pdf`: 4 files (28 pages)
  - `.docx`: 3 files (18 sections)
  - `.xlsx`: 3 files (12 sheets)
  - `.pptx`: 3 files (18 slides + speaker notes)
  - `.html`: 3 files (12 sections)
  - `.epub`: 2 files (10 chapters)
  - `.md`: 2 files (2 cross-reference notes)
  - `.tex`: 2 files (2 LaTeX cross-reference sources)
- **Labeled Query Suite (`queries.json`):** 26 ground-truth queries across 10 classes: 20 ranked retrieval queries (`pdf`, `docx`, `xlsx`, `pptx`, `html`, `epub`, `caption`, `phrase`), 2 O(1) `get_file_context(outline=true)` queries, and 4 `doc_graph` queries (`summary`, `citations`, `cited_by`, `path`).

---

## 1. Ingest, Resync & Storage Footprint

| Engine / Operation | Wall Time | Peak RSS | Disk Footprint | Notes |
|---|---:|---:|---:|---|
| **`treedb-repo-mcp sync` (cold)** | 2.493 s (`2493.02 ms`) | 61.17 MiB | 4,488,063 B (WAL-excl & total) | 22 files, 124 chunks, `doc_outlines`, `doc_edges` (47 edges) |
| **`treedb-repo-mcp sync` (unchanged resync)** | 0.4771 s (`477.11 ms`) | 58.75 MiB | 4,488,063 B | Incremental no-op verification |
| **`treedb-repo-mcp pack --emit-remote-layout=true`** | 0.4711 s (`471.08 ms`) | — | **247,569 B** full `.tar.zst` | Unpacked pack: 867,813 B (`verify_ok=true`, `remote_layout_verified=true`) |
| **Remote-Range Meta Archive (`treedb-index-meta-snapshot.tar.zst`)** | — | — | **6,129 B** | Plus 12 immutable `.log` segments totaling 331,936 B served via HTTP `Range` |
| **SQLite FTS5 Baseline (stdlib Python)** | 0.2161 s (`216.05 ms`) | 35.66 MiB | 151,552 B | Flat FTS5 table only; no `doc_outlines`, `doc_graph`, or remote packs |

**MCP Docs Profile Surface (`--profile=docs`):**
- Tool count: **6** (`list_repos`, `search`, `phrase_search`, `doc_graph`, `get_file_context`, `status`)
- `tools/list` payload: **4,420 B** (`initialize`: `40.25 ms`, `tools/list`: `4.15 ms`)

---

## 2. Retrieval Quality (Recall@1, Recall@5, MRR)

Evaluated across all 20 ranked retrieval queries (`search` + `phrase_search`) over live MCP stdio (`--profile=docs`, `--readonly`) and the local SQLite FTS5 baseline:

| Query Class | Queries | TreeDB R@1 | TreeDB R@5 | TreeDB MRR | TreeDB p50 (ms) | SQLite FTS5 R@1 | SQLite FTS5 R@5 | SQLite FTS5 MRR | SQLite FTS5 p50 (ms) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `pdf` | 4 | 1.0000 | 1.0000 | 1.0000 | 3.60 | 1.0000 | 1.0000 | 1.0000 | 0.09 |
| `docx` | 3 | 1.0000 | 1.0000 | 1.0000 | 2.68 | 1.0000 | 1.0000 | 1.0000 | 0.09 |
| `xlsx` | 2 | 1.0000 | 1.0000 | 1.0000 | 1.80 | 1.0000 | 1.0000 | 1.0000 | 0.04 |
| `pptx` | 2 | 1.0000 | 1.0000 | 1.0000 | 2.01 | 1.0000 | 1.0000 | 1.0000 | 0.08 |
| `html` | 2 | 1.0000 | 1.0000 | 1.0000 | 1.39 | 1.0000 | 1.0000 | 1.0000 | 0.05 |
| `epub` | 2 | 1.0000 | 1.0000 | 1.0000 | 1.38 | 1.0000 | 1.0000 | 1.0000 | 0.07 |
| `caption` | 3 | 1.0000 | 1.0000 | 1.0000 | 2.46 | 1.0000 | 1.0000 | 1.0000 | 0.10 |
| `phrase` | 2 | 1.0000 | 1.0000 | 1.0000 | 2.34 | 1.0000 | 1.0000 | 1.0000 | 0.02 |
| **Overall Ranked** | **20** | **1.0000** | **1.0000** | **1.0000** | **2.00** (`p95: 6.09`) | **1.0000** | **1.0000** | **1.0000** | **0.06** (`p95: 0.17`) |

---

## 3. Latency Breakdown: O(1) Outlines, `doc_graph` & CLI

| Capability / Tool | Queries | Passed | p50 Latency (ms) | Details |
|---|---:|---:|---:|---|
| **MCP `search` + `phrase_search` (live stdio)** | 20 | 20 / 20 | 2.00 | `p95: 6.09 ms` (includes JSON-RPC stdio round-trip) |
| **O(1) `get_file_context(outline=true)`** | 2 | 2 / 2 | 1.22 | PDF (`2.30 ms`, 8 pages, `Figure 1`, `Table 1`, `arxiv:2401.10412`); HTML (`0.14 ms`, `Figure 6`, `Table 7`) |
| **`doc_graph` (`summary`, `citations`, `cited_by`, `path`)** | 4 | 4 / 4 | 0.74 | `summary`: `4.31 ms` (47 edges, 20 top-cited); `citations`: `1.26 ms`; `cited_by`: `0.17 ms` (7 citing docs across 7 formats); `path`: `0.22 ms` (2-hop BFS) |
| **CLI `treedb-repo-mcp query --direct` (cold process)** | 3 | — | 41.70 | One-shot process startup + RO open + search |
| **SQLite FTS5 (`outline` / `doc_graph`)** | — | N/A | N/A | Not supported natively by SQLite FTS5 |

---

## 4. Zero-Server HTTP `Range` (`--pack http://... --remote-range --profile=docs`)

Measured from an empty working directory (zero local corpus, zero local DB) against a local HTTP `Range`-capable static file server serving the `--emit-remote-layout=true` pack output (5 probe queries: 2× `search`, 1× `phrase_search`, 1× `get_file_context(outline=true)`, 1× `doc_graph(mode="cited_by")`):

| Run | Total Wall (ms) | Query p50 (ms) | HTTP `Range` GETs | HTTP `Range` Bytes | Meta GETs / Bytes | Full Archive GETs | Local `.log`/`.tca` Files |
|---|---:|---:|---:|---:|---:|---:|---:|
| **Cold (empty cache)** | 172.77 | 2.51 | 13 | 331,936 B | 2 / 14,814 B | **0** | **0** |
| **Warm repeat (cached)** | 57.37 | 1.74 | **0** | **0 B** | 1 / 8,685 B | **0** | **0** |

---

## 5. Honest Caveats & Trade-offs

1. **In-process SQLite FTS5 is faster on tiny local lexical-only corpora:** On a 22-document / 95.8 KB corpus queried directly inside the same Python process, SQLite FTS5 achieves `0.06 ms` p50 vs `2.00 ms` p50 for `treedb-repo-mcp` over JSON-RPC stdio (which includes process IPC, MCP JSON-RPC framing, structured passage formatting, and TreeDB template decoding), and ingests faster (`0.2161 s` vs `2.493 s`) with a smaller raw DB (`151,552 B` vs `4,488,063 B`).
2. **Active TreeDB disk vs packed size on small corpora:** TreeDB's active data directory (`4.49 MB`) reflects fixed initial page/segment allocation overhead across multiple collections (`repo_chunks`, `doc_outlines`, `doc_edges`, `sync_state`, inverted indexes). Once checkpointed and packed via `treedb-repo-mcp pack`, the portable archive compresses to **247,569 B** and the zero-server remote-range metadata bootstrap archive is **6,129 B**.
3. **What SQLite FTS5 lacks natively:** The baseline provides only flat full-text BM25 matching over raw extracted chunks. It does not provide O(1) `doc_outlines` with `Figure N` / `Table N` caption anchors, `doc_graph` canonical citation extraction (`arXiv:`, `doi:`, `RFC`, relative paths) and bounded BFS traversal, zero-server HTTP `Range` remote packs with `0` local segment downloads, or a token-budgeted `--profile=docs` MCP server.
4. **Synthetic deterministic corpus:** The 22-document corpus is generated deterministically in Python stdlib so anyone can reproduce the benchmark offline in ~10 seconds without downloading external copyrighted datasets or installing `pip` dependencies. For real academic PDF retrieval quality ablations with neural embeddings and `lit`, see [`benchmarks/pdf-retrieval/RESULTS.md`](../pdf-retrieval/RESULTS.md).
