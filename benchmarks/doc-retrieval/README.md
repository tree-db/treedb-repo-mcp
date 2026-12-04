# Mixed-Format Document Retrieval & Footprint Benchmark

Self-contained, pure-Python (stdlib only) benchmark harness for `treedb-repo-mcp` across all 6 rich document formats (`.pdf`, `.docx`, `.xlsx`, `.pptx`, `.html`, `.epub`) plus `.md` and `.tex` cross-references.

## One-Command Reproduction

From the repository root (requires Go 1.24+ and Python 3.10+; `pdftotext` or `lit` recommended for PDF text extraction):

```bash
python3 benchmarks/doc-retrieval/run_bench.py
```

The script automatically:
1. Compiles `treedb-repo-mcp` (`CGO_ENABLED=0`, `GOWORK=off`) into a temporary directory.
2. Generates a deterministic 22-document / 102-unit mixed-format corpus (`.pdf`, `.docx`, `.xlsx`, `.pptx`, `.html`, `.epub`, `.md`, `.tex`) with figure/table captions and cross-document `arXiv:`, `doi:`, `RFC`, and path citations.
3. Benchmarks cold `sync`, unchanged resync, and `pack --emit-remote-layout=true` + `verify-pack` (wall time, peak RSS via `/usr/bin/time`, disk footprint, archive & meta-archive sizes).
4. Evaluates all 26 labeled queries in [`queries.json`](queries.json) over live MCP stdio (`--profile=docs`, `--readonly`) for Recall@1, Recall@5, MRR, and p50/p95 latency across `search`, `phrase_search`, O(1) `get_file_context(outline=true)`, and `doc_graph` (`summary`, `citations`, `cited_by`, `path`), plus cold CLI `query --direct` latency.
5. Serves the remote-layout pack over a local stdlib HTTP `Range` server and benchmarks `--pack http://127.0.0.1:<port>/ --remote-range --profile=docs` cold vs warm repeat queries (asserting `0` full-archive downloads, `0` warm Range requests, and `0` local `.log`/`.tca` files).
6. Runs a pure-stdlib Python + SQLite FTS5 baseline on the exact same corpus and ranked queries.
7. Writes structured output to [`results.json`](results.json) and cleans up all temporary files on exit.

### Useful Flags

```bash
# Reuse an existing binary
python3 benchmarks/doc-retrieval/run_bench.py --binary /path/to/treedb-repo-mcp

# Write results to a custom JSON path and keep temp artifacts for inspection
python3 benchmarks/doc-retrieval/run_bench.py --out-json /tmp/doc_bench.json --keep-temp
```

## Files

- [`run_bench.py`](run_bench.py) — Deterministic mixed-format corpus generator and benchmark runner (Python stdlib only).
- [`queries.json`](queries.json) — 26 labeled ground-truth queries spanning PDF, DOCX, XLSX, PPTX, HTML, EPUB, captions, exact phrases, O(1) outlines, and `doc_graph`.
- [`results.json`](results.json) — Latest measured benchmark output.
- [`RESULTS.md`](RESULTS.md) — Human-readable tables and analysis matching `results.json` verbatim.
